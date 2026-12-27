package tool

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	_115_open "github.com/OpenListTeam/OpenList/v4/drivers/115_open"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/tache"
)

type open115Batch struct {
	once                 sync.Once
	transferOnce         sync.Once
	mu                   sync.Mutex
	dispatchMu           sync.Mutex
	dispatchStarted      bool
	tasks                []*DownloadTask
	results              map[string]error
	transferErr          error
	transferSafe         bool
	completed            map[string]bool
	transferState        string
	persistTransferState func(string) error
	transfer             func(*DownloadTask) error
}

func (t *DownloadTask) IsOpen115BatchTask() bool {
	return t != nil && t.open115BatchID != ""
}

func ConfigureOpen115Batch(tasks []*DownloadTask, indexes []int, batchID string, size int) error {
	if batchID == "" || len(tasks) < 2 || size != len(tasks) {
		return errors.New("115 Open offline download batch is invalid")
	}
	for _, download := range tasks {
		if download == nil || !download.Is115Open() || download.GetID() == "" {
			return errors.New("115 Open offline download batch contains an invalid task")
		}
	}
	if len(indexes) != len(tasks) {
		return errors.New("115 Open offline download batch indexes are invalid")
	}
	for index, download := range tasks {
		download.open115BatchID = batchID
		download.open115BatchIndex = indexes[index]
		download.open115BatchSize = size
	}
	return nil
}

func ResizeOpen115Batch(tasks []*DownloadTask, batchID string, size int) error {
	if len(tasks) == 0 {
		return nil
	}
	if err := db.ResizeOfflineDownload115Batch(batchID, size); err != nil {
		return err
	}
	for _, download := range tasks {
		download.open115BatchSize = size
		if download.open115 != nil {
			download.open115.BatchSize = size
			if size == 0 {
				download.open115.BatchID = ""
				download.open115.BatchIndex = 0
				download.open115BatchID = ""
				download.open115BatchIndex = 0
			}
		}
	}
	return nil
}

func EnqueueOpen115Batch(tasks []*DownloadTask) error {
	if len(tasks) < 2 {
		return errors.New("at least two 115 Open tasks are required for a batch")
	}
	batchID := tasks[0].open115BatchID
	batchSize := tasks[0].open115BatchSize
	if batchID == "" || batchSize != len(tasks) {
		return errors.New("115 Open offline download batch is incomplete")
	}
	for _, download := range tasks {
		if download == nil || download.open115BatchID != batchID || download.open115BatchSize != batchSize {
			return errors.New("115 Open offline download batch membership is inconsistent")
		}
	}
	batch := &open115Batch{tasks: append([]*DownloadTask(nil), tasks...)}
	for _, download := range tasks {
		download.open115Batch = batch
	}
	for _, download := range tasks {
		if err := EnqueueDownloadTask(download); err != nil {
			return err
		}
	}
	return nil
}

func restore115Batches(tasks []*DownloadTask) error {
	batches := make(map[string][]*DownloadTask)
	for _, download := range tasks {
		if download.open115BatchID != "" {
			batches[download.open115BatchID] = append(batches[download.open115BatchID], download)
		}
	}
	for batchID, members := range batches {
		batchSize := members[0].open115BatchSize
		indexes := make(map[int]struct{}, len(members))
		valid := batchSize == len(members) && batchSize > 1
		ownerID := uint(0)
		storageID, accountID := uint(0), ""
		transferState := ""
		completed := make(map[string]bool, len(members))
		for _, member := range members {
			if member.open115 == nil || member.open115BatchID != batchID {
				valid = false
				continue
			}
			if member.open115BatchSize != batchSize || member.open115BatchIndex < 0 {
				valid = false
			}
			if _, exists := indexes[member.open115BatchIndex]; exists {
				valid = false
			}
			indexes[member.open115BatchIndex] = struct{}{}
			if member.TempDir != members[0].TempDir {
				valid = false
			}
			if member.Creator == nil {
				valid = false
			} else if ownerID == 0 {
				ownerID = member.Creator.ID
			} else if member.Creator.ID != ownerID {
				valid = false
			}
			if member.DstDirPath != members[0].DstDirPath || member.DeletePolicy != members[0].DeletePolicy {
				valid = false
			}
			if transferState == "" {
				transferState = member.open115.BatchTransferState
			} else if member.open115.BatchTransferState != transferState {
				valid = false
			}
			if member.open115.BatchCloudComplete {
				completed[member.GetID()] = true
			}
			if member.Open115SubmissionState() == SubmissionAccepted {
				reference := member.Open115Reference()
				if reference.StorageID == 0 || reference.AccountID == "" {
					valid = false
				} else if storageID == 0 {
					storageID, accountID = reference.StorageID, reference.AccountID
				} else if reference.StorageID != storageID || reference.AccountID != accountID {
					valid = false
				}
			}
		}
		batch := &open115Batch{
			tasks: append([]*DownloadTask(nil), members...), transferState: transferState, completed: completed,
		}
		if !valid {
			if err := mark115BatchInterrupted(batchID, members); err != nil {
				return err
			}
		}
		if transferState == "completed" {
			for _, member := range members {
				if batchTransferMemberActive(member) && !completed[member.GetID()] {
					valid = false
				}
			}
		}
		if !valid && (transferState == "completed" || transferState == "transferring") {
			if err := batch.setTransferState("unknown"); err != nil {
				return fmt.Errorf("failed to preserve interrupted 115 Open transfer %s: %w", batchID, err)
			}
			transferState = "unknown"
		}
		if transferState == "transferring" {
			if err := batch.setTransferState("unknown"); err != nil {
				return fmt.Errorf("failed to preserve interrupted 115 Open transfer %s: %w", batchID, err)
			}
			transferState = "unknown"
		}
		inFlightSubmission := slices.ContainsFunc(members, func(download *DownloadTask) bool {
			return download.Open115SubmissionState() == SubmissionSubmitting || download.Open115SubmissionState() == SubmissionUnknown
		})
		if inFlightSubmission {
			if err := mark115BatchInterrupted(batchID, members); err != nil {
				return err
			}
		} else if valid && transferState != "unknown" {
			batch.transferSafe = true
		}
		for _, member := range members {
			member.open115Batch = batch
		}
		if transferState == "unknown" {
			for _, member := range members {
				if member.Open115SubmissionState() != SubmissionAccepted {
					continue
				}
				member.SetState(tache.StateFailed)
				member.SetErr(errors.New("115 Open batch transfer outcome is unknown; files were not copied again"))
				if err := member.save115(); err != nil {
					return fmt.Errorf("failed to preserve interrupted 115 Open transfer %s: %w", batchID, err)
				}
			}
		}
	}
	return nil
}

func mark115BatchInterrupted(batchID string, members []*DownloadTask) error {
	for _, download := range members {
		state := download.Open115SubmissionState()
		if state == SubmissionAccepted || state == SubmissionFailed {
			continue
		}
		if err := download.set115Submission(SubmissionUnknown, "", Open115Reference{}); err != nil {
			return fmt.Errorf("failed to preserve interrupted 115 Open batch %s: %w", batchID, err)
		}
		download.SetState(tache.StateFailed)
		download.SetErr(errors.New("115 Open batch submission was interrupted; cloud tasks were not resent"))
	}
	return nil
}

func (batch *open115Batch) submit(current *DownloadTask) error {
	batch.once.Do(func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				batch.results = fail115Batch(batch.tasks, fmt.Errorf("115 Open batch processing panicked: %v", recovered))
			}
		}()
		batch.results = batch.submitOnce()
	})
	return batch.results[current.GetID()]
}

func (batch *open115Batch) submitOnce() map[string]error {
	results := make(map[string]error, len(batch.tasks))
	if len(batch.tasks) < 2 || batch.tasks[0].open115BatchSize != len(batch.tasks) {
		return fail115Batch(batch.tasks, errors.New("115 Open offline download batch is incomplete"))
	}
	allFinal := true
	for _, download := range batch.tasks {
		state := download.Open115SubmissionState()
		if state != SubmissionAccepted && state != SubmissionFailed {
			allFinal = false
		}
		if state == SubmissionFailed {
			results[download.GetID()] = errors.New("115 Open rejected this batch item")
		}
	}
	if allFinal {
		batch.transferSafe = true
		return results
	}
	active := make([]*DownloadTask, 0, len(batch.tasks))
	if batch.tasks[0].Creator == nil {
		return fail115Batch(batch.tasks, errors.New("115 Open batch creator is unavailable"))
	}
	ownerID := batch.tasks[0].Creator.ID
	for _, download := range batch.tasks {
		download.mu.RLock()
		state := SubmissionLegacy
		if download.open115 != nil {
			state = download.open115.SubmissionState
		}
		hasRecord := download.open115 != nil
		deleted := hasRecord && download.open115.DeletedAt != nil
		localState := download.Base.GetState()
		cancelled := download.Base.Ctx().Err() != nil || !hasRecord || deleted || localState == tache.StateCanceling || localState == tache.StateCanceled
		err := download.run115AllowedLocked()
		download.mu.RUnlock()
		if download.Creator == nil || download.Creator.ID != ownerID {
			return fail115Batch(batch.tasks, errors.New("115 Open batch tasks have different owners"))
		}
		if download.DstDirPath != batch.tasks[0].DstDirPath || download.DeletePolicy != batch.tasks[0].DeletePolicy {
			return fail115Batch(batch.tasks, errors.New("115 Open batch tasks have different local destinations or delete policies"))
		}
		if cancelled {
			if download.Ctx().Err() != nil {
				err = download.Ctx().Err()
			} else {
				err = fmt.Errorf("%w: 115 Open task was removed", ErrTaskConflict)
			}
			results[download.GetID()] = err
			if hasRecord && !deleted {
				_ = download.set115Submission(SubmissionFailed, "", Open115Reference{})
			}
			continue
		}
		if err != nil || state != SubmissionPending {
			interrupted := mark115BatchInterrupted(download.open115BatchID, batch.tasks)
			results[download.GetID()] = fmt.Errorf("115 Open batch task %s cannot be submitted from state %s: %w", download.GetID(), state, err)
			if interrupted != nil {
				results[download.GetID()] = errors.Join(results[download.GetID()], interrupted)
			}
			return results
		}
		active = append(active, download)
	}
	if len(active) == 0 {
		return results
	}
	for _, download := range active[1:] {
		if download.TempDir != active[0].TempDir {
			return fail115Batch(batch.tasks, errors.New("115 Open batch tasks have different destination directories"))
		}
	}
	client, err := active[0].durable115Tool()
	if err != nil {
		return fail115Batch(batch.tasks, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), open115Timeout)
	prepared, err := client.Prepare(ctx, active[0].TempDir)
	cancel()
	if err != nil {
		return fail115Batch(batch.tasks, err)
	}
	if prepared == nil || prepared.Reference.StorageID == 0 || prepared.Reference.AccountID == "" || prepared.Submit == nil || prepared.SubmitBatch == nil {
		return fail115Batch(batch.tasks, errors.New("115 Open batch preparation returned an incomplete storage binding"))
	}
	unlock, err := lock115AccountContext(context.Background(), prepared.Reference.AccountID)
	if err != nil {
		return fail115Batch(batch.tasks, err)
	}
	defer unlock()
	ready := active[:0]
	for _, download := range active {
		if err := download.Ctx().Err(); err != nil {
			_ = download.set115Submission(SubmissionFailed, "", prepared.Reference)
			results[download.GetID()] = err
			continue
		}
		ready = append(ready, download)
	}
	active = ready
	if len(active) == 0 {
		return results
	}
	for _, download := range active {
		if err := download.set115Submission(SubmissionSubmitting, "", prepared.Reference); err != nil {
			return fail115Batch(batch.tasks, fmt.Errorf("failed to persist 115 Open batch submission state: %w", err))
		}
	}
	batch.dispatchMu.Lock()
	ready = active[:0]
	for _, download := range active {
		download.mu.RLock()
		cancelled := download.Base.Ctx().Err() != nil || download.Base.GetState() == tache.StateCanceling || download.Base.GetState() == tache.StateCanceled ||
			download.open115 == nil || download.open115.DeletedAt != nil
		download.mu.RUnlock()
		if cancelled {
			_ = download.set115Submission(SubmissionFailed, "", prepared.Reference)
			results[download.GetID()] = context.Canceled
			continue
		}
		ready = append(ready, download)
	}
	active = ready
	if len(active) == 0 {
		batch.dispatchMu.Unlock()
		return results
	}
	batch.dispatchStarted = true
	batch.dispatchMu.Unlock()
	urls := make([]string, len(active))
	for index, download := range active {
		urls[index] = download.Url
	}
	ctx, cancel = context.WithTimeout(context.Background(), open115Timeout)
	var receipts []Open115Receipt
	if len(active) == 1 {
		hash, submitErr := prepared.Submit(ctx, active[0].Url)
		if submitErr != nil {
			err = submitErr
		} else {
			receipts = []Open115Receipt{{State: boolPointer(hash != ""), InfoHash: hash, URL: active[0].Url}}
		}
	} else {
		receipts, err = prepared.SubmitBatch(ctx, urls)
	}
	cancel()
	if err != nil {
		state := SubmissionUnknown
		var rejected *SubmissionRejectedError
		if errors.As(err, &rejected) {
			state = SubmissionFailed
		}
		for _, download := range active {
			if saveErr := download.set115Submission(state, "", prepared.Reference); saveErr != nil {
				err = errors.Join(err, saveErr)
			}
			results[download.GetID()] = err
		}
		return results
	}
	assignments := map115Receipts(active, receipts)
	transferSafe := true
	for _, download := range active {
		assignment := assignments[download.GetID()]
		if assignment.err != nil {
			state := SubmissionUnknown
			if assignment.rejected {
				state = SubmissionFailed
			}
			if saveErr := download.set115Submission(state, "", prepared.Reference); saveErr != nil {
				assignment.err = errors.Join(assignment.err, saveErr)
			}
			results[download.GetID()] = assignment.err
			if !assignment.rejected {
				transferSafe = false
			}
			continue
		}
		state := SubmissionAccepted
		if !assignment.accepted {
			state = SubmissionFailed
		}
		if saveErr := download.set115Submission(state, assignment.hash, prepared.Reference); saveErr != nil {
			assignment.err = fmt.Errorf("115 Open returned a receipt but it could not be saved: %w", saveErr)
			results[download.GetID()] = assignment.err
		} else if !assignment.accepted {
			results[download.GetID()] = assignment.err
		}
	}
	batch.transferSafe = transferSafe
	return results
}

func (batch *open115Batch) transferCompleted(download *DownloadTask) error {
	batch.mu.Lock()
	defer batch.mu.Unlock()
	if !batch.transferSafe {
		return errors.New("115 Open batch receipt is ambiguous; files were not copied again")
	}
	if err := download.mark115BatchCloudComplete(); err != nil {
		return err
	}
	if batch.completed == nil {
		batch.completed = make(map[string]bool)
	}
	batch.completed[download.GetID()] = true
	for _, member := range batch.tasks {
		if batchTransferMemberActive(member) && !batch.completed[member.GetID()] {
			return nil
		}
	}
	if batch.transferState == "completed" {
		return nil
	}
	if batch.transferState == "transferring" || batch.transferState == "unknown" {
		return errors.New("115 Open batch transfer outcome is unknown and will not be repeated")
	}
	if err := batch.setTransferState("transferring"); err != nil {
		return err
	}
	batch.transferOnce.Do(func() {
		if batch.transfer != nil {
			batch.transferErr = batch.transfer(download)
			return
		}
		source, actualPath, err := op.GetStorageAndActualPath(download.TempDir)
		if err != nil {
			batch.transferErr = err
			return
		}
		reference := download.Open115Reference()
		bound, ok := source.(*_115_open.Open115)
		if !ok || source.GetStorage().ID != reference.StorageID {
			batch.transferErr = errors.New("115 Open temporary path no longer belongs to the original storage")
			return
		}
		batch.transferErr = bound.WithOfflineAccount(download.Ctx(), reference.AccountID, func() error {
			return transferObjFrom(download.Ctx(), source, actualPath, download.DstDirPath, download.DeletePolicy)
		})
	})
	if batch.transferErr != nil {
		stateErr := batch.setTransferState("unknown")
		return errors.Join(batch.transferErr, stateErr)
	}
	if err := batch.setTransferState("completed"); err != nil {
		return fmt.Errorf("115 Open batch transferred files but could not persist completion: %w", err)
	}
	return nil
}

func batchTransferMemberActive(download *DownloadTask) bool {
	download.mu.RLock()
	defer download.mu.RUnlock()
	return download.open115 != nil && download.open115.DeletedAt == nil && download.open115.CloudDeleteState == CloudDeleteNone &&
		download.open115.SubmissionState == SubmissionAccepted && download.Base.GetState() != tache.StateCanceled && download.Base.GetState() != tache.StateCanceling
}

func (batch *open115Batch) setTransferState(state string) error {
	var err error
	if batch.persistTransferState != nil {
		err = batch.persistTransferState(state)
	} else {
		if len(batch.tasks) == 0 {
			return errors.New("115 Open batch has no transfer members")
		}
		err = db.SetOfflineDownload115BatchTransferState(batch.tasks[0].open115BatchID, state)
	}
	if err != nil {
		return err
	}
	for _, download := range batch.tasks {
		download.mu.Lock()
		if download.open115 != nil {
			download.open115.BatchTransferState = state
		}
		download.mu.Unlock()
	}
	batch.transferState = state
	return nil
}

type mapped115Receipt struct {
	accepted bool
	rejected bool
	hash     string
	err      error
}

func map115Receipts(tasks []*DownloadTask, receipts []Open115Receipt) map[string]mapped115Receipt {
	result := make(map[string]mapped115Receipt, len(tasks))
	if len(receipts) > len(tasks) {
		for _, download := range tasks {
			result[download.GetID()] = mapped115Receipt{err: errors.New("115 Open returned more receipts than submitted URLs")}
		}
		return result
	}
	expected := make(map[string][]*DownloadTask, len(tasks))
	for _, download := range tasks {
		expected[download.Url] = append(expected[download.Url], download)
	}
	provided := make(map[string][]Open115Receipt, len(receipts))
	var unbound []Open115Receipt
	for _, receipt := range receipts {
		if receipt.URL == "" {
			unbound = append(unbound, receipt)
			continue
		}
		if _, exists := expected[receipt.URL]; !exists {
			for _, download := range tasks {
				result[download.GetID()] = mapped115Receipt{err: errors.New("115 Open returned a receipt for an unexpected URL")}
			}
			return result
		}
		provided[receipt.URL] = append(provided[receipt.URL], receipt)
	}
	var unmatched []*DownloadTask
	for url, downloads := range expected {
		matches := provided[url]
		if len(downloads) > 1 {
			for _, download := range downloads {
				result[download.GetID()] = mapped115Receipt{err: errors.New("115 Open returned ambiguous receipts for duplicate URLs")}
			}
			continue
		}
		if len(matches) == 0 {
			unmatched = append(unmatched, downloads...)
			continue
		}
		if len(downloads) != len(matches) {
			for _, download := range downloads {
				result[download.GetID()] = mapped115Receipt{err: errors.New("115 Open returned an incomplete or ambiguous batch receipt")}
			}
			continue
		}
		receipt := matches[0]
		download := downloads[0]
		if receipt.State == nil {
			result[download.GetID()] = mapped115Receipt{err: errors.New("115 Open returned a receipt without a result state")}
		} else if *receipt.State && strings.TrimSpace(receipt.InfoHash) != "" {
			result[download.GetID()] = mapped115Receipt{accepted: true, hash: receipt.InfoHash}
		} else if !*receipt.State && receipt.InfoHash == "" {
			result[download.GetID()] = mapped115Receipt{
				rejected: true, err: fmt.Errorf("115 Open rejected the offline task (code %d): %s", receipt.Code, receipt.Message),
			}
		} else {
			result[download.GetID()] = mapped115Receipt{err: errors.New("115 Open returned an invalid batch receipt")}
		}
	}
	if len(unmatched) == 1 && len(unbound) == 1 {
		receipt, download := unbound[0], unmatched[0]
		if receipt.State != nil && *receipt.State && strings.TrimSpace(receipt.InfoHash) != "" {
			result[download.GetID()] = mapped115Receipt{accepted: true, hash: receipt.InfoHash}
		} else if receipt.State != nil && !*receipt.State && receipt.InfoHash == "" {
			result[download.GetID()] = mapped115Receipt{
				rejected: true, err: fmt.Errorf("115 Open rejected the offline task (code %d): %s", receipt.Code, receipt.Message),
			}
		} else {
			result[download.GetID()] = mapped115Receipt{err: errors.New("115 Open returned an invalid batch receipt")}
		}
	} else if len(unmatched) != 0 || len(unbound) != 0 {
		for _, download := range unmatched {
			result[download.GetID()] = mapped115Receipt{err: errors.New("115 Open returned an incomplete or ambiguous batch receipt")}
		}
	}
	seenHashes := make(map[string]string)
	for taskID, receipt := range result {
		if !receipt.accepted {
			continue
		}
		if previous, exists := seenHashes[receipt.hash]; exists {
			message := errors.New("115 Open returned a duplicate batch task hash")
			result[previous] = mapped115Receipt{err: message}
			result[taskID] = mapped115Receipt{err: message}
		} else {
			seenHashes[receipt.hash] = taskID
		}
	}
	for _, download := range tasks {
		if _, exists := result[download.GetID()]; !exists {
			result[download.GetID()] = mapped115Receipt{err: errors.New("115 Open did not return an unambiguous receipt for this task")}
		}
	}
	return result
}

func fail115Batch(tasks []*DownloadTask, err error) map[string]error {
	result := make(map[string]error, len(tasks))
	for _, download := range tasks {
		state := download.Open115SubmissionState()
		if state != SubmissionAccepted && state != SubmissionFailed {
			terminal := SubmissionFailed
			if state == SubmissionSubmitting || state == SubmissionUnknown {
				terminal = SubmissionUnknown
			}
			_ = download.set115Submission(terminal, "", Open115Reference{})
		}
		result[download.GetID()] = err
	}
	return result
}

func boolPointer(value bool) *bool { return &value }

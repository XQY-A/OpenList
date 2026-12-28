package tool

import (
	"context"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"

	_115_open "github.com/OpenListTeam/OpenList/v4/drivers/115_open"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/tache"
)

type open115Batch struct {
	once                 sync.Once
	ready                chan struct{}
	enqueueErr           error
	mu                   sync.Mutex
	dispatchMu           sync.Mutex
	tasks                []*DownloadTask
	results              map[string]error
	manifest             transferManifest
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
	if len(tasks) < 2 || tasks[0] == nil {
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
	batch := &open115Batch{tasks: slices.Clone(tasks), ready: make(chan struct{})}
	defer close(batch.ready)
	for _, download := range tasks {
		download.open115Batch = batch
	}
	for _, download := range tasks {
		if err := EnqueueDownloadTask(download); err != nil {
			batch.enqueueErr = err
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
		metadataValid := batchSize > 1 && len(members) <= batchSize
		complete := len(members) == batchSize
		allFinal := true
		ownerID := uint(0)
		storageID, accountID := uint(0), ""
		if members[0].open115 == nil {
			return fmt.Errorf("115 Open batch %s is missing its durable record", batchID)
		}
		transferState := members[0].open115.BatchTransferState
		manifest := members[0].open115.BatchTransferManifest
		completed := make(map[string]bool, len(members))
		for _, member := range members {
			if member.open115 == nil || member.open115BatchID != batchID {
				metadataValid = false
				allFinal = false
				continue
			}
			if member.open115BatchSize != batchSize || member.open115BatchIndex < 0 {
				metadataValid = false
			}
			if _, exists := indexes[member.open115BatchIndex]; exists {
				metadataValid = false
			}
			indexes[member.open115BatchIndex] = struct{}{}
			if member.TempDir != members[0].TempDir {
				metadataValid = false
			}
			if member.Creator == nil {
				metadataValid = false
			} else if ownerID == 0 {
				ownerID = member.Creator.ID
			} else if member.Creator.ID != ownerID {
				metadataValid = false
			}
			if member.DstDirPath != members[0].DstDirPath || member.DeletePolicy != members[0].DeletePolicy {
				metadataValid = false
			}
			if member.open115.BatchTransferState != transferState || member.open115.BatchTransferManifest != manifest {
				metadataValid = false
			}
			if member.open115.BatchCloudComplete {
				completed[member.GetID()] = true
			}
			subState := member.Open115SubmissionState()
			if subState != SubmissionAccepted && subState != SubmissionFailed && subState != SubmissionNotSent {
				allFinal = false
			}
			if subState == SubmissionAccepted || subState == SubmissionNotSent {
				reference := member.Open115Reference()
				if reference.StorageID == 0 || reference.AccountID == "" {
					metadataValid = false
				} else if storageID == 0 {
					storageID, accountID = reference.StorageID, reference.AccountID
				} else if reference.StorageID != storageID || reference.AccountID != accountID {
					metadataValid = false
				}
			}
		}
		batch := &open115Batch{
			tasks: append([]*DownloadTask(nil), members...), transferState: transferState, completed: completed,
		}
		transferValid := metadataValid && (complete || allFinal)
		if !transferValid {
			if err := mark115BatchInterrupted(batchID, members); err != nil {
				return err
			}
		}
		if manifest != "" {
			if err := json.Unmarshal([]byte(manifest), &batch.manifest); err != nil || batch.manifest == nil {
				transferValid = false
			}
		} else if transferState == "completed" {
			batch.manifest = make(transferManifest)
			for id := range completed {
				batch.manifest[id] = map[string]string{}
			}
		}
		if !transferValid && (transferState == "completed" || transferState == "transferring") {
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
		} else if transferValid && transferState != "unknown" {
			batch.transferSafe = true
			if !allFinal {
				batch.ready = make(chan struct{})
				close(batch.ready)
			}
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
		if state == SubmissionAccepted || state == SubmissionFailed || state == SubmissionNotSent {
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
		batch.mu.Lock()
		tasks := slices.Clone(batch.tasks)
		batch.mu.Unlock()
		defer func() {
			if recovered := recover(); recovered != nil {
				batch.results = fail115Batch(tasks, fmt.Errorf("115 Open batch processing panicked: %v", recovered))
			}
		}()
		batch.results = batch.submitOnce(tasks)
	})
	return batch.results[current.GetID()]
}

func (batch *open115Batch) submitOnce(tasks []*DownloadTask) map[string]error {
	results := make(map[string]error, len(tasks))
	if len(tasks) < 2 || tasks[0].open115BatchSize != len(tasks) {
		return fail115Batch(tasks, errors.New("115 Open offline download batch is incomplete"))
	}
	allFinal := true
	for _, download := range tasks {
		state := download.Open115SubmissionState()
		if state != SubmissionAccepted && state != SubmissionFailed {
			allFinal = false
		}
		if state == SubmissionFailed {
			results[download.GetID()] = errors.New("115 Open rejected this batch item")
		}
	}
	if allFinal {
		batch.mu.Lock()
		batch.transferSafe = true
		batch.mu.Unlock()
		return results
	}
	active := make([]*DownloadTask, 0, len(tasks))
	if tasks[0].Creator == nil {
		return fail115Batch(tasks, errors.New("115 Open batch creator is unavailable"))
	}
	ownerID := tasks[0].Creator.ID
	for _, download := range tasks {
		if download.Open115SubmissionState() == SubmissionNotSent {
			results[download.GetID()] = errors.New("115 Open batch item was not sent; retry to submit it")
			continue
		}
		download.mu.RLock()
		state := SubmissionLegacy
		if download.open115 != nil {
			state = download.open115.SubmissionState
		}
		hasRecord := download.open115 != nil
		deleted := hasRecord && download.open115.DeletedAt != nil
		localState := download.Base.GetState()
		ctx := download.Base.Ctx()
		err := download.run115AllowedLocked()
		download.mu.RUnlock()
		if ctx == nil {
			return fail115Batch(tasks, errors.New("115 Open batch member is not initialized"))
		}
		cancelled := ctx.Err() != nil || !hasRecord || deleted || localState == tache.StateCanceling || localState == tache.StateCanceled
		if download.Creator == nil || download.Creator.ID != ownerID {
			return fail115Batch(tasks, errors.New("115 Open batch tasks have different owners"))
		}
		if download.DstDirPath != tasks[0].DstDirPath || download.DeletePolicy != tasks[0].DeletePolicy {
			return fail115Batch(tasks, errors.New("115 Open batch tasks have different local destinations or delete policies"))
		}
		if cancelled {
			if ctx.Err() != nil {
				err = ctx.Err()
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
			interrupted := mark115BatchInterrupted(download.open115BatchID, tasks)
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
			return fail115Batch(tasks, errors.New("115 Open batch tasks have different destination directories"))
		}
	}
	client, err := active[0].durable115Tool()
	if err != nil {
		return fail115Batch(tasks, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), open115Timeout)
	prepared, err := client.Prepare(ctx, active[0].TempDir)
	cancel()
	if err != nil {
		return fail115Batch(tasks, err)
	}
	if prepared == nil || prepared.Reference.StorageID == 0 || prepared.Reference.AccountID == "" || prepared.Submit == nil || prepared.SubmitBatch == nil {
		return fail115Batch(tasks, errors.New("115 Open batch preparation returned an incomplete storage binding"))
	}
	unlock, err := lock115AccountContext(context.Background(), prepared.Reference.AccountID)
	if err != nil {
		return fail115Batch(tasks, err)
	}
	defer unlock()
	for _, member := range active[min(len(active), _115_open.OfflineBatchChunkSize):] {
		if err := member.set115Submission(SubmissionNotSent, "", prepared.Reference); err != nil {
			return fail115Batch(tasks, err)
		}
	}
	assignments := make(map[string]mapped115Receipt)
	for chunk := range slices.Chunk(active, _115_open.OfflineBatchChunkSize) {
		if err := batch.submitChunk(prepared, chunk, results, assignments); err != nil {
			for _, member := range active {
				if member.Open115SubmissionState() == SubmissionNotSent {
					results[member.GetID()] = fmt.Errorf("115 Open batch item was not sent: %w", err)
				}
			}
			break
		}
	}
	rejectDuplicate115Hashes(assignments)
	for _, download := range tasks {
		assignment, exists := assignments[download.GetID()]
		if !exists {
			continue
		}
		if assignment.err != nil {
			state := SubmissionUnknown
			if assignment.rejected {
				state = SubmissionFailed
			}
			if saveErr := download.set115Submission(state, "", prepared.Reference); saveErr != nil {
				assignment.err = errors.Join(assignment.err, saveErr)
			}
			results[download.GetID()] = assignment.err
			continue
		}
		if saveErr := download.set115Submission(SubmissionAccepted, assignment.hash, prepared.Reference); saveErr != nil {
			assignment.err = fmt.Errorf("115 Open returned a receipt but it could not be saved: %w", saveErr)
			results[download.GetID()] = assignment.err
		}
	}
	safe := !slices.ContainsFunc(tasks, func(member *DownloadTask) bool {
		return member.Open115SubmissionState() == SubmissionUnknown
	})
	batch.mu.Lock()
	batch.transferSafe = safe
	batch.mu.Unlock()
	return results
}

func (batch *open115Batch) filterDispatch(members []*DownloadTask, reference Open115Reference, results map[string]error) []*DownloadTask {
	batch.dispatchMu.Lock()
	defer batch.dispatchMu.Unlock()
	ready := make([]*DownloadTask, 0, len(members))
	for _, member := range members {
		member.mu.RLock()
		state := member.Base.GetState()
		ctx := member.Base.Ctx()
		canceled := state == tache.StateCanceling || state == tache.StateCanceled ||
			member.retired || member.open115 == nil || member.open115.DeletedAt != nil
		member.mu.RUnlock()
		if canceled || ctx == nil || ctx.Err() != nil {
			results[member.GetID()] = errors.Join(context.Canceled, member.set115Submission(SubmissionFailed, "", reference))
			continue
		}
		ready = append(ready, member)
	}
	return ready
}

func (batch *open115Batch) submitChunk(prepared *Open115Submission, chunk []*DownloadTask, results map[string]error, assignments map[string]mapped115Receipt) error {
	active := batch.filterDispatch(chunk, prepared.Reference, results)
	for _, member := range active {
		if err := member.set115Submission(SubmissionSubmitting, "", prepared.Reference); err != nil {
			for _, unsent := range active {
				results[unsent.GetID()] = errors.Join(err, unsent.set115Submission(SubmissionNotSent, "", prepared.Reference))
			}
			return err
		}
	}
	active = batch.filterDispatch(active, prepared.Reference, results)
	if len(active) == 0 {
		return nil
	}
	urls := make([]string, len(active))
	for index, download := range active {
		urls[index] = download.Url
	}
	ctx, cancel := context.WithTimeout(context.Background(), open115Timeout)
	defer cancel()
	beforeLimit := active
	ctx = _115_open.WithOfflineDispatch(ctx, func(index int) bool {
		if index == 0 {
			active = batch.filterDispatch(beforeLimit, prepared.Reference, results)
		}
		return results[beforeLimit[index].GetID()] == nil
	})
	var err error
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
	if len(active) == 0 {
		return nil
	}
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
		return err
	}
	for id, assignment := range match115Receipts(active, receipts) {
		assignments[id] = assignment
	}
	return nil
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
	return batch.transferReady()
}

func Resume115BatchTransfers(downloads []*DownloadTask) {
	seen := make(map[*open115Batch]bool)
	for _, member := range downloads {
		batch := member.open115Batch
		if batch != nil && !seen[batch] && member.TempDir != member.DstDirPath {
			seen[batch] = true
			batch.resumeTransfer()
		}
	}
}

func (batch *open115Batch) resumeTransfer() {
	batch.mu.Lock()
	defer batch.mu.Unlock()
	if !batch.transferSafe {
		return
	}
	if err := batch.transferReady(); err != nil {
		for _, member := range batch.tasks {
			if batch.completed[member.GetID()] && member.GetState() == tache.StateSucceeded && batch.manifest[member.GetID()] == nil {
				member.mu.Lock()
				member.Base.SetState(tache.StateFailed)
				member.Base.SetErr(err)
				member.mu.Unlock()
				member.Persist()
			}
		}
	}
}

func (batch *open115Batch) transferReady() error {
	var pending []*DownloadTask
	for _, member := range batch.tasks {
		id := member.GetID()
		if !batch.completed[id] {
			if batchTransferMemberActive(member) {
				return nil
			}
			continue
		}
		if batch.manifest[id] == nil && batchTransferMemberActive(member) {
			pending = append(pending, member)
		}
	}
	if batch.transferState == "transferring" || batch.transferState == "unknown" {
		return errors.New("115 Open batch transfer outcome is unknown and will not be repeated")
	}
	if len(pending) == 0 {
		return nil
	}
	if batch.manifest == nil {
		batch.manifest = make(transferManifest)
	}
	if batch.transfer == nil {
		return batch.enqueueTransfers(pending)
	}
	if err := batch.setTransferState("transferring"); err != nil {
		return err
	}
	if err := batch.transfer(pending[0]); err != nil {
		return errors.Join(err, batch.setTransferState("unknown"))
	}
	for _, member := range pending {
		batch.manifest[member.GetID()] = map[string]string{}
	}
	return batch.setTransferState("completed")
}

func (batch *open115Batch) replaceTask(oldTask, newTask *DownloadTask) {
	if batch == nil || oldTask == nil || newTask == nil {
		return
	}
	batch.mu.Lock()
	defer batch.mu.Unlock()
	for index, member := range batch.tasks {
		if member == oldTask || (member != nil && member.GetID() == oldTask.GetID()) {
			batch.tasks[index] = newTask
			return
		}
	}
}

func (batch *open115Batch) hasReceipt(hash string) bool {
	batch.mu.Lock()
	defer batch.mu.Unlock()
	for _, member := range batch.tasks {
		if member.Open115Reference().InfoHash == hash {
			return true
		}
	}
	return false
}

func batchTransferMemberActive(download *DownloadTask) bool {
	download.mu.RLock()
	defer download.mu.RUnlock()
	if download.retired || download.open115 == nil || download.open115.DeletedAt != nil ||
		download.open115.CloudDeleteState != CloudDeleteNone || download.open115.SubmissionState != SubmissionAccepted {
		return false
	}
	state := download.Base.GetState()
	return state != tache.StateCanceled && state != tache.StateCanceling && state != tache.StateFailed
}

func (batch *open115Batch) setTransferState(state string) error {
	manifest := ""
	if len(batch.manifest) > 0 {
		encoded, err := json.Marshal(batch.manifest)
		if err != nil {
			return err
		}
		manifest = string(encoded)
	}
	var err error
	if batch.persistTransferState != nil {
		err = batch.persistTransferState(state)
	} else {
		if len(batch.tasks) == 0 {
			return errors.New("115 Open batch has no transfer members")
		}
		err = db.SaveOfflineDownload115BatchTransfer(batch.tasks[0].open115BatchID, state, manifest)
	}
	if err != nil {
		return err
	}
	for _, download := range batch.tasks {
		download.mu.Lock()
		if download.open115 != nil {
			download.open115.BatchTransferState = state
			download.open115.BatchTransferManifest = manifest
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

// ExtractMagnetBTIH extracts a normalized lowercase BTIH from a magnet URI
// without failing on bare '%' characters in display names or other parameters.
func ExtractMagnetBTIH(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) <= len("magnet:") || !strings.EqualFold(trimmed[:len("magnet:")], "magnet:") {
		return "", false
	}
	query := trimmed[len("magnet:"):]
	if idx := strings.IndexByte(query, '#'); idx >= 0 {
		query = query[:idx]
	}
	query = strings.TrimPrefix(query, "?")
	for _, part := range strings.Split(query, "&") {
		key, val, ok := strings.Cut(part, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "xt") {
			continue
		}
		if unescaped, err := url.QueryUnescape(val); err == nil {
			val = unescaped
		}
		val = strings.TrimSpace(val)
		if len(val) <= len("urn:btih:") || !strings.EqualFold(val[:len("urn:btih:")], "urn:btih:") {
			continue
		}
		hash := strings.TrimSpace(val[len("urn:btih:"):])
		if hash == "" {
			continue
		}
		if len(hash) == 32 {
			if decoded, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(hash)); err == nil && len(decoded) == 20 {
				return hex.EncodeToString(decoded), true
			}
		}
		return strings.ToLower(hash), true
	}
	return "", false
}

func normalize115OfflineURL(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	if btih, ok := ExtractMagnetBTIH(trimmed); ok {
		return "magnet:" + btih, true
	}
	if len(trimmed) > len("ed2k://") && strings.EqualFold(trimmed[:len("ed2k://")], "ed2k://") {
		rest := trimmed[len("ed2k://"):]
		parts := strings.Split(rest, "|")
		for index := 0; index+3 < len(parts); index++ {
			if strings.EqualFold(strings.TrimSpace(parts[index]), "file") {
				size := strings.TrimSpace(parts[index+2])
				hash := strings.ToLower(strings.TrimSpace(parts[index+3]))
				if size != "" && hash != "" {
					return "ed2k:" + size + ":" + hash, true
				}
				break
			}
		}
	}
	return "", false
}

func sameOfflineURLScheme(a, b string) bool {
	first, firstKnown := normalize115OfflineURL(a)
	second, secondKnown := normalize115OfflineURL(b)
	if firstKnown && secondKnown && first != second {
		return false
	}
	scheme := func(raw string) string {
		trimmed := strings.TrimSpace(raw)
		if len(trimmed) > len("ed2k://") && strings.EqualFold(trimmed[:len("ed2k://")], "ed2k://") {
			return "ed2k"
		}
		if len(trimmed) > len("magnet:") && strings.EqualFold(trimmed[:len("magnet:")], "magnet:") {
			return "magnet"
		}
		if idx := strings.IndexByte(trimmed, ':'); idx > 0 {
			return strings.ToLower(trimmed[:idx])
		}
		return ""
	}
	sa, sb := scheme(a), scheme(b)
	return sa != "" && sa == sb
}

func classify115Receipt(receipt Open115Receipt) mapped115Receipt {
	if receipt.State == nil {
		return mapped115Receipt{err: errors.New("115 Open returned a receipt without a result state")}
	}
	if *receipt.State && strings.TrimSpace(receipt.InfoHash) != "" {
		return mapped115Receipt{accepted: true, hash: receipt.InfoHash}
	}
	if !*receipt.State {
		if strings.TrimSpace(receipt.InfoHash) == "" || receipt.Code != 0 || strings.TrimSpace(receipt.Message) != "" {
			return mapped115Receipt{
				rejected: true,
				err:      fmt.Errorf("115 Open rejected the offline task (code %d): %s", receipt.Code, receipt.Message),
			}
		}
	}
	return mapped115Receipt{err: errors.New("115 Open returned an invalid batch receipt")}
}

func map115Receipts(tasks []*DownloadTask, receipts []Open115Receipt) map[string]mapped115Receipt {
	result := match115Receipts(tasks, receipts)
	rejectDuplicate115Hashes(result)
	return result
}

func match115Receipts(tasks []*DownloadTask, receipts []Open115Receipt) map[string]mapped115Receipt {
	result := make(map[string]mapped115Receipt, len(tasks))
	if len(receipts) > len(tasks) {
		for _, download := range tasks {
			result[download.GetID()] = mapped115Receipt{err: errors.New("115 Open returned more receipts than submitted URLs")}
		}
		return result
	}
	matchedTask := make([]bool, len(tasks))
	usedReceipt := make([]bool, len(receipts))

	exactTasks := make(map[string][]int, len(tasks))
	for index, download := range tasks {
		exactTasks[download.Url] = append(exactTasks[download.Url], index)
	}
	for urlStr, taskIdxs := range exactTasks {
		if len(taskIdxs) <= 1 {
			continue
		}
		for _, taskIdx := range taskIdxs {
			matchedTask[taskIdx] = true
			result[tasks[taskIdx].GetID()] = mapped115Receipt{err: errors.New("115 Open returned ambiguous receipts for duplicate URLs")}
		}
		for receiptIdx, receipt := range receipts {
			if receipt.URL == urlStr {
				usedReceipt[receiptIdx] = true
			}
		}
	}

	// Stage 1: Exact URL match.
	exactReceipts := make(map[string][]int, len(receipts))
	for receiptIdx, receipt := range receipts {
		if usedReceipt[receiptIdx] || receipt.URL == "" {
			continue
		}
		exactReceipts[receipt.URL] = append(exactReceipts[receipt.URL], receiptIdx)
	}
	for taskIdx, download := range tasks {
		if matchedTask[taskIdx] {
			continue
		}
		matches := exactReceipts[download.Url]
		if len(matches) == 0 {
			continue
		}
		if len(matches) == 1 {
			receiptIdx := matches[0]
			matchedTask[taskIdx] = true
			usedReceipt[receiptIdx] = true
			result[download.GetID()] = classify115Receipt(receipts[receiptIdx])
			continue
		}
		matchedTask[taskIdx] = true
		for _, receiptIdx := range matches {
			usedReceipt[receiptIdx] = true
		}
		result[download.GetID()] = mapped115Receipt{err: errors.New("115 Open returned an incomplete or ambiguous batch receipt")}
	}

	// Stage 2: Normalized URL match (ed2k size+hash, magnet lowercase BTIH).
	normTasks := make(map[string][]int)
	for taskIdx, download := range tasks {
		if matchedTask[taskIdx] {
			continue
		}
		if key, ok := normalize115OfflineURL(download.Url); ok {
			normTasks[key] = append(normTasks[key], taskIdx)
		}
	}
	normReceipts := make(map[string][]int)
	for receiptIdx, receipt := range receipts {
		if usedReceipt[receiptIdx] || receipt.URL == "" {
			continue
		}
		if key, ok := normalize115OfflineURL(receipt.URL); ok {
			normReceipts[key] = append(normReceipts[key], receiptIdx)
		}
	}
	for key, taskIdxs := range normTasks {
		receiptIdxs := normReceipts[key]
		if len(receiptIdxs) == 0 {
			continue
		}
		if len(taskIdxs) == 1 && len(receiptIdxs) == 1 {
			taskIdx, receiptIdx := taskIdxs[0], receiptIdxs[0]
			matchedTask[taskIdx] = true
			usedReceipt[receiptIdx] = true
			result[tasks[taskIdx].GetID()] = classify115Receipt(receipts[receiptIdx])
			continue
		}
		for _, taskIdx := range taskIdxs {
			matchedTask[taskIdx] = true
			result[tasks[taskIdx].GetID()] = mapped115Receipt{err: errors.New("115 Open returned an incomplete or ambiguous batch receipt")}
		}
		for _, receiptIdx := range receiptIdxs {
			usedReceipt[receiptIdx] = true
		}
	}

	// Stage 3: Unique unambiguous fallback (single missing URL or matching request index).
	var remTasks, remReceipts []int
	for taskIdx := range tasks {
		if !matchedTask[taskIdx] {
			remTasks = append(remTasks, taskIdx)
		}
	}
	for receiptIdx := range receipts {
		if !usedReceipt[receiptIdx] {
			remReceipts = append(remReceipts, receiptIdx)
		}
	}
	if len(remTasks) == 1 && len(remReceipts) == 1 {
		taskIdx, receiptIdx := remTasks[0], remReceipts[0]
		receipt := receipts[receiptIdx]
		if receipt.URL == "" || (len(receipts) == len(tasks) && receiptIdx == taskIdx && sameOfflineURLScheme(tasks[taskIdx].Url, receipt.URL)) {
			matchedTask[taskIdx] = true
			usedReceipt[receiptIdx] = true
			result[tasks[taskIdx].GetID()] = classify115Receipt(receipt)
		}
	}

	for _, download := range tasks {
		if _, exists := result[download.GetID()]; !exists {
			result[download.GetID()] = mapped115Receipt{err: errors.New("115 Open did not return an unambiguous receipt for this task")}
		}
	}
	return result
}

func rejectDuplicate115Hashes(result map[string]mapped115Receipt) {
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
}

func fail115Batch(tasks []*DownloadTask, err error) map[string]error {
	result := make(map[string]error, len(tasks))
	for _, download := range tasks {
		state := download.Open115SubmissionState()
		if state != SubmissionAccepted && state != SubmissionFailed && state != SubmissionNotSent {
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

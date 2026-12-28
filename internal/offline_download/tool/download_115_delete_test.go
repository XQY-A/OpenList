package tool

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/tache"
)

type cloudDelete115TestTool struct {
	*download115TestTool
	delete            func(context.Context, Open115Reference) error
	validateErr       error
	deleteSourceFiles []bool
}

func (f *cloudDelete115TestTool) ValidateReference(Open115Reference) error {
	return f.validateErr
}

func (f *cloudDelete115TestTool) Delete(ctx context.Context, reference Open115Reference, deleteSourceFile bool) error {
	f.mu.Lock()
	f.cloudDeletions++
	f.deleteSourceFiles = append(f.deleteSourceFiles, deleteSourceFile)
	f.mu.Unlock()
	if f.delete != nil {
		return f.delete(ctx, reference)
	}
	return nil
}

func (f *cloudDelete115TestTool) calls() (lookups, deletions int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.lookups), f.cloudDeletions
}

func newCloudDelete115TestTask(t *testing.T, id string) (*DownloadTask, *download115TestStore, *cloudDelete115TestTool) {
	t.Helper()
	download, store, base := newDownload115TestTask(t)
	client := &cloudDelete115TestTool{download115TestTool: base}
	download.tool = client
	if err := download.init115(t.Name() + "/" + id); err != nil {
		t.Fatal(err)
	}
	if err := download.set115Submission(SubmissionAccepted, "Original-Hash:+/=", base.reference); err != nil {
		t.Fatal(err)
	}
	download.SetState(tache.StateSucceeded)
	return download, store, client
}

func assertCloudDelete115Preserved(t *testing.T, store *download115TestStore) {
	t.Helper()
	record := store.snapshot()
	if record == nil || record.DeletedAt != nil || record.InfoHash != "Original-Hash:+/=" {
		t.Fatalf("failed cleanup lost its recovery record: %+v", record)
	}
}

func TestDownload115CancelLostReplyAfterRestart(t *testing.T) {
	_, owner := setupDownloadManagerDB(t)
	download, store, client := newCloudDelete115TestTask(t, "cancel")
	download.SetState(tache.StateRunning)
	client.delete = func(context.Context, Open115Reference) error {
		if state := store.snapshot().CloudDeleteState; state != CloudDeleteDeleting {
			t.Errorf("before dispatch state=%s", state)
		}
		return context.DeadlineExceeded
	}
	download.Cancel()
	if err := download.Run(); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	record := *store.snapshot()
	if record.CloudDeleteState != CloudDeleteUnknown || record.DeletedAt != nil {
		t.Errorf("after lost reply state=%s deleted=%v", record.CloudDeleteState, record.DeletedAt)
	}
	record.CreatorID = owner.ID
	createManager115Record(t, record)
	restored, err := restore115Download(record)
	if err != nil {
		t.Fatal(err)
	}
	restored.tool = client
	if _, err := restored.DeleteCloudRecord(context.Background(), false); err == nil {
		t.Fatal("reappeared hash allowed deletion")
	}
	client.lookup = func(context.Context, Open115Reference) (*Open115TaskStatus, error) { return nil, nil }
	result, err := restored.DeleteCloudRecord(context.Background(), false)
	queries, deletes := client.calls()
	if err != nil || !result.LocalDeleted || queries != 2 || deletes != 1 {
		t.Fatalf("queries=%d deletes=%d result=%+v err=%v", queries, deletes, result, err)
	}
}

func TestDownload115CloudDeletionAllowsAllLocalStatesWithoutLookup(t *testing.T) {
	for _, tc := range []struct {
		name       string
		localState tache.State
	}{
		{name: "completed"},
		{name: "locally failed", localState: tache.StateFailed},
		{name: "locally canceled", localState: tache.StateCanceled},
		{name: "locally pending", localState: tache.StatePending},
		{name: "locally running", localState: tache.StateRunning},
		{name: "locally waiting retry", localState: tache.StateWaitingRetry},
		{name: "locally canceling", localState: tache.StateCanceling},
	} {
		t.Run(tc.name, func(t *testing.T) {
			download, store, client := newCloudDelete115TestTask(t, "task")
			activeLocal := tc.localState != 0 && !isDownloadTerminal(tc.localState)
			if tc.localState != 0 {
				download.SetState(tc.localState)
			}
			client.delete = func(_ context.Context, reference Open115Reference) error {
				if reference != download.Open115Reference() {
					return errors.New("delete did not use the persisted cloud reference")
				}
				if activeLocal && download.Ctx().Err() == nil {
					return errors.New("active local task was not canceled before cloud deletion")
				}
				return nil
			}
			result, err := download.DeleteCloudRecord(context.Background(), false)
			if err != nil || !result.LocalDeleted {
				t.Fatalf("result = %+v, error = %v", result, err)
			}
			lookups, deletions := client.calls()
			if lookups != 0 || deletions != 1 {
				t.Fatalf("cloud calls = %d lookups, %d deletions; want 0 and 1", lookups, deletions)
			}
			record := store.snapshot()
			if result.CloudState != "deleted" || record.CloudDeleteState != "deleted" || record.CloudDeletedAt == nil || record.DeletedAt == nil {
				t.Fatalf("successful cleanup was not durably completed: %+v, %+v", result, record)
			}
			if len(client.deleteSourceFiles) != 1 || client.deleteSourceFiles[0] {
				t.Fatalf("record-only deletion unexpectedly requested source file removal: %v", client.deleteSourceFiles)
			}
		})
	}
}

func TestDownload115CloudDeletionCancelsRunningWorkerWithoutDuplicateDelete(t *testing.T) {
	for _, deleteFiles := range []bool{false, true} {
		t.Run(fmt.Sprintf("delete_source_file=%t", deleteFiles), func(t *testing.T) {
			download, store, client := newCloudDelete115TestTask(t, "running")
			download.SetState(tache.StateRunning)
			polled := make(chan struct{})
			var pollOnce sync.Once
			client.lookup = func(context.Context, Open115Reference) (*Open115TaskStatus, error) {
				pollOnce.Do(func() { close(polled) })
				return &Open115TaskStatus{
					State:  1,
					Status: Status{Progress: 69.2703, Status: "Offline task downloading"},
				}, nil
			}
			runDone := make(chan error, 1)
			go func() {
				runDone <- download.Run()
			}()
			select {
			case <-polled:
			case <-time.After(3 * time.Second):
				t.Fatal("running task did not poll cloud status")
			}

			result, err := download.DeleteCloudRecord(context.Background(), deleteFiles)
			if err != nil || !result.LocalDeleted || result.CloudState != CloudDeleteDeleted {
				t.Fatalf("active deletion = %+v, %v", result, err)
			}
			select {
			case runErr := <-runDone:
				if !errors.Is(runErr, context.Canceled) {
					t.Fatalf("running worker returned %v, want context.Canceled", runErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("running worker did not stop after cloud deletion")
			}
			if _, deletions := client.calls(); deletions != 1 {
				t.Fatalf("cloud deletions = %d, want 1 (worker must not issue a duplicate delete)", deletions)
			}
			if len(client.deleteSourceFiles) != 1 || client.deleteSourceFiles[0] != deleteFiles {
				t.Fatalf("deleteSourceFile options = %v, want [%t]", client.deleteSourceFiles, deleteFiles)
			}
			if record := store.snapshot(); record == nil || record.DeletedAt == nil || record.CloudDeleteState != CloudDeleteDeleted {
				t.Fatalf("durable record = %+v", record)
			}
		})
	}
}

func TestDownload115CloudDeletionRejectsUnsafeLocalMetadata(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*DownloadTask, *cloudDelete115TestTool)
	}{
		{name: "legacy", change: func(d *DownloadTask, _ *cloudDelete115TestTool) { d.open115.SubmissionState = SubmissionLegacy }},
		{name: "missing hash", change: func(d *DownloadTask, _ *cloudDelete115TestTool) { d.open115.InfoHash = "" }},
		{name: "missing storage", change: func(d *DownloadTask, _ *cloudDelete115TestTool) { d.open115.StorageID = 0 }},
		{name: "missing account", change: func(d *DownloadTask, _ *cloudDelete115TestTool) { d.open115.AccountID = "" }},
		{name: "account replaced", change: func(_ *DownloadTask, c *cloudDelete115TestTool) {
			c.validateErr = errors.New("storage account changed")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			download, store, client := newCloudDelete115TestTask(t, "task")
			tc.change(download, client)
			result, err := download.DeleteCloudRecord(context.Background(), false)
			if err == nil || result.LocalDeleted {
				t.Fatalf("unsafe cleanup was accepted: %+v, %v", result, err)
			}
			if lookups, deletions := client.calls(); lookups != 0 || deletions != 0 {
				t.Fatalf("unsafe metadata triggered cloud calls: %d/%d", lookups, deletions)
			}
			assertCloudDelete115Preserved(t, store)
		})
	}
}

func TestDownload115CloudDeletionAllowsMissingCreator(t *testing.T) {
	download, store, _ := newCloudDelete115TestTask(t, "task")
	download.Creator = nil
	result, err := download.DeleteCloudRecord(context.Background(), false)
	if err != nil || !result.LocalDeleted || store.snapshot().DeletedAt == nil {
		t.Fatalf("administrator cleanup lost access to a deleted creator's task: %+v, %v", result, err)
	}
}

func TestDownload115CloudDeletionIntentFailurePreventsDispatch(t *testing.T) {
	download, store, client := newCloudDelete115TestTask(t, "task")
	store.saveError = func(record model.OfflineDownload115Task) error {
		if record.CloudDeleteState == "deleting" {
			return errors.New("intent write failed")
		}
		return nil
	}
	result, err := download.DeleteCloudRecord(context.Background(), false)
	if err == nil || result.LocalDeleted {
		t.Fatalf("intent persistence failure reported success: %+v, %v", result, err)
	}
	if lookups, deletions := client.calls(); lookups != 0 || deletions != 0 {
		t.Fatalf("cloud calls preceded the durable intent: %d lookups, %d deletions", lookups, deletions)
	}
	assertCloudDelete115Preserved(t, store)
	if store.snapshot().CloudDeleteState != "none" {
		t.Fatal("failed intent changed the durable cloud state")
	}
	store.saveError = nil
	result, err = download.DeleteCloudRecord(context.Background(), false)
	if err != nil || !result.LocalDeleted {
		t.Fatalf("retry after a pre-dispatch failure could not finish: %+v, %v", result, err)
	}
	if _, deletions := client.calls(); deletions != 1 {
		t.Fatalf("retry dispatched %d deletions, want one", deletions)
	}
}

func TestDownload115CloudDeletionUnknownResponseRechecksBeforeRecovery(t *testing.T) {
	download, store, client := newCloudDelete115TestTask(t, "task")
	client.delete = func(context.Context, Open115Reference) error { return context.DeadlineExceeded }
	result, err := download.DeleteCloudRecord(context.Background(), false)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || result.LocalDeleted || result.CloudState != "unknown" {
		t.Fatalf("unknown response = %+v, %v", result, err)
	}
	assertCloudDelete115Preserved(t, store)
	if store.snapshot().CloudDeleteState != "unknown" {
		t.Fatal("unknown cloud outcome was not persisted")
	}
	for _, state := range []int{2, -1, 0, 1, 3} {
		client.lookup = func(context.Context, Open115Reference) (*Open115TaskStatus, error) {
			return &Open115TaskStatus{State: state}, nil
		}
		result, err = download.DeleteCloudRecord(context.Background(), false)
		var conflict *CloudDeleteError
		if !errors.Is(err, ErrTaskConflict) || !errors.As(err, &conflict) || conflict.Reason != "cloud_delete_unknown" || result.LocalDeleted {
			t.Fatalf("unknown outcome with cloud state %d was not refused: %+v, %v", state, result, err)
		}
		if result.CloudState != CloudDeleteUnknown || store.snapshot().CloudDeleteState != CloudDeleteUnknown {
			t.Fatal("querying an existing record discarded the unknown deletion outcome")
		}
		if _, deletions := client.calls(); deletions != 1 {
			t.Fatalf("unknown outcome repeated the cloud deletion %d times", deletions)
		}
	}
	client.lookup = func(context.Context, Open115Reference) (*Open115TaskStatus, error) { return nil, nil }
	result, err = download.DeleteCloudRecord(context.Background(), false)
	if err != nil || !result.LocalDeleted || result.CloudState != "deleted" {
		t.Fatalf("reliable absence did not complete recovery: %+v, %v", result, err)
	}
	if lookups, deletions := client.calls(); lookups != 6 || deletions != 1 {
		t.Fatalf("recovery repeated the cloud write: %d lookups, %d deletions", lookups, deletions)
	}
}

func TestDownload115CloudDeletionPreservesConfirmedDeletionAfterStoreFailure(t *testing.T) {
	for _, phase := range []string{"cloud receipt", "local tombstone"} {
		t.Run(phase, func(t *testing.T) {
			download, store, client := newCloudDelete115TestTask(t, "task")
			if phase == "cloud receipt" {
				store.saveError = func(record model.OfflineDownload115Task) error {
					if record.CloudDeleteState == "deleted" {
						return errors.New("receipt write failed")
					}
					return nil
				}
			} else {
				store.deleteErr = errors.New("tombstone write failed")
			}
			result, err := download.DeleteCloudRecord(context.Background(), false)
			if err == nil || result.LocalDeleted || result.CloudState != "deleted" {
				t.Fatalf("post-cloud persistence failure = %+v, %v", result, err)
			}
			assertCloudDelete115Preserved(t, store)
			store.saveError, store.deleteErr = nil, nil
			result, err = download.DeleteCloudRecord(context.Background(), false)
			if err == nil || result.LocalDeleted {
				t.Fatalf("a reappeared hash was treated as the deleted task: %+v, %v", result, err)
			}
			var conflict *CloudDeleteError
			if !errors.As(err, &conflict) || conflict.Reason != "cloud_record_reappeared" || !errors.Is(err, ErrTaskConflict) {
				t.Fatalf("reappeared cloud record did not return its stable conflict reason: %v", err)
			}
			if _, deletions := client.calls(); deletions != 1 {
				t.Fatalf("confirmed deletion was repeated %d times", deletions)
			}
			assertCloudDelete115Preserved(t, store)
			client.lookup = func(context.Context, Open115Reference) (*Open115TaskStatus, error) { return nil, nil }
			result, err = download.DeleteCloudRecord(context.Background(), false)
			if err != nil || !result.LocalDeleted || store.snapshot().DeletedAt == nil {
				t.Fatalf("recovery did not persist the final tombstone: %+v, %v", result, err)
			}
			if _, deletions := client.calls(); deletions != 1 {
				t.Fatal("recovery sent another cloud deletion")
			}
		})
	}
}

type cloudDelete115Outcome struct {
	result CloudDeleteResult
	err    error
}

func waitCloudDelete115(t *testing.T, result <-chan cloudDelete115Outcome) cloudDelete115Outcome {
	t.Helper()
	select {
	case outcome := <-result:
		return outcome
	case <-time.After(3 * time.Second):
		t.Fatal("cloud cleanup did not finish")
		return cloudDelete115Outcome{}
	}
}

func cleanupCloudDelete115Worker(t *testing.T, exited <-chan struct{}, release func()) {
	t.Helper()
	t.Cleanup(func() {
		release()
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
			t.Error("cloud cleanup test worker did not exit")
		}
	})
}

func TestDownload115CloudDeletionSerializesTaskRetryAndMetadataReads(t *testing.T) {
	download, store, client := newCloudDelete115TestTask(t, "task")
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	client.delete = func(ctx context.Context, _ Open115Reference) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	done := make(chan cloudDelete115Outcome, 1)
	exited := make(chan struct{})
	cleanupCloudDelete115Worker(t, exited, unblock)
	go func() {
		defer close(exited)
		result, err := download.DeleteCloudRecord(context.Background(), false)
		done <- cloudDelete115Outcome{result, err}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first deletion did not reach the cloud")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	result, err := download.DeleteCloudRecord(ctx, false)
	if !errors.Is(err, context.DeadlineExceeded) || result.LocalDeleted {
		t.Fatalf("same-task lock ignored request cancellation: %+v, %v", result, err)
	}
	var enqueued atomic.Int32
	retryDone := make(chan error, 1)
	retryExited := make(chan struct{})
	cleanupCloudDelete115Worker(t, retryExited, unblock)
	go func() {
		defer close(retryExited)
		retryDone <- download.RetryWith(func(*DownloadTask) { enqueued.Add(1) })
	}()
	readDone := make(chan struct{})
	cleanupCloudDelete115Worker(t, readDone, unblock)
	go func() {
		for i := 0; i < 100; i++ {
			_ = download.Get115TaskInfo()
			_ = download.Open115Reference()
			_ = download.GetState()
		}
		close(readDone)
	}()
	unblock()
	outcome := waitCloudDelete115(t, done)
	if outcome.err != nil || !outcome.result.LocalDeleted || store.snapshot().DeletedAt == nil {
		t.Fatalf("first deletion failed: %+v, %v", outcome.result, outcome.err)
	}
	select {
	case err := <-retryDone:
		if !errors.Is(err, ErrTaskConflict) || enqueued.Load() != 0 {
			t.Fatalf("concurrent retry escaped cloud deletion: %v, queued %d", err, enqueued.Load())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("retry did not release the operation lock")
	}
	select {
	case <-readDone:
	case <-time.After(3 * time.Second):
		t.Fatal("metadata reads blocked indefinitely")
	}
	if lookups, deletions := client.calls(); lookups != 0 || deletions != 1 {
		t.Fatalf("metadata or duplicate operations touched the cloud: %d/%d", lookups, deletions)
	}
}

func TestDownload115CloudDeletionWaitsForSameAccountSubmission(t *testing.T) {
	pending, _, submitting := newDownload115TestTask(t)
	initDownload115TestTask(t, pending)
	download, store, client := newCloudDelete115TestTask(t, "cleanup")
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	submitting.submit = func(ctx context.Context, _ string, _ int) (string, error) {
		close(entered)
		select {
		case <-release:
			return "submitted-hash", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	runDone := make(chan error, 1)
	runExited := make(chan struct{})
	cleanupCloudDelete115Worker(t, runExited, unblock)
	go func() {
		defer close(runExited)
		runDone <- pending.run115()
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("submission did not acquire the account lock")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	result, err := download.DeleteCloudRecord(ctx, false)
	if !errors.Is(err, context.DeadlineExceeded) || result.LocalDeleted {
		t.Fatalf("account-lock wait ignored cancellation: %+v, %v", result, err)
	}
	if lookups, deletions := client.calls(); lookups != 0 || deletions != 0 {
		t.Fatalf("cleanup overlapped another submission: %d/%d", lookups, deletions)
	}
	assertCloudDelete115Preserved(t, store)
	unblock()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("submission did not release its account lock")
	}
	result, err = download.DeleteCloudRecord(context.Background(), false)
	if err != nil || !result.LocalDeleted {
		t.Fatalf("canceled waiter leaked the account lock: %+v, %v", result, err)
	}
}

func TestDownload115CloudDeletionHonorsTombstoneWrittenDuringDelete(t *testing.T) {
	download, store, client := newCloudDelete115TestTask(t, "task")
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	client.delete = func(ctx context.Context, _ Open115Reference) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	done := make(chan cloudDelete115Outcome, 1)
	exited := make(chan struct{})
	cleanupCloudDelete115Worker(t, exited, unblock)
	go func() {
		defer close(exited)
		result, err := download.DeleteCloudRecord(context.Background(), false)
		done <- cloudDelete115Outcome{result, err}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("cleanup did not reach delete")
	}
	if err := store.Delete(download.GetID(), time.Now()); err != nil {
		t.Fatal(err)
	}
	unblock()
	_ = waitCloudDelete115(t, done)
	if _, deletions := client.calls(); deletions != 1 {
		t.Fatal("first cleanup did not dispatch its cloud deletion")
	}
	if err := download.save115(); err != nil {
		t.Fatal(err)
	}
	record := store.snapshot()
	if record.DeletedAt == nil || record.CloudDeleteState != CloudDeleteDeleting {
		t.Fatalf("late cleanup resurrected or rewrote the tombstone: %+v", record)
	}
	if download.Retryable() {
		t.Fatal("removed task remained retryable")
	}
}

func TestDownload115CloudDeletionTimeoutBudget(t *testing.T) {
	download, _, client := newCloudDelete115TestTask(t, "timeout-budget")
	var deleteRemaining, lookupRemaining time.Duration
	client.delete = func(ctx context.Context, _ Open115Reference) error {
		deadline, ok := ctx.Deadline()
		if !ok {
			return errors.New("first-attempt delete lacked a deadline")
		}
		deleteRemaining = time.Until(deadline)
		return errors.New("simulated transport failure")
	}
	client.lookup = func(ctx context.Context, _ Open115Reference) (*Open115TaskStatus, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			return nil, errors.New("reconciliation lookup lacked a deadline")
		}
		lookupRemaining = time.Until(deadline)
		return nil, nil
	}

	if _, err := download.DeleteCloudRecord(context.Background(), false); err == nil {
		t.Fatal("first attempt unexpectedly succeeded")
	}
	if deleteRemaining <= 0 || deleteRemaining > open115Timeout+time.Second {
		t.Fatalf("first-attempt delete deadline = %s, want within %s", deleteRemaining, open115Timeout)
	}

	result, err := download.DeleteCloudRecord(context.Background(), false)
	if err != nil || !result.LocalDeleted {
		t.Fatalf("reconciliation failed: %+v, %v", result, err)
	}
	if lookupRemaining <= open115Timeout || lookupRemaining > open115DeleteReconcileTimeout+time.Second {
		t.Fatalf("reconciliation lookup deadline = %s, want (%s, %s]", lookupRemaining, open115Timeout, open115DeleteReconcileTimeout)
	}
}

func TestDownload115CloudDeletionPassesLookupAddedAtHint(t *testing.T) {
	download, _, client := newCloudDelete115TestTask(t, "lookup-hint")
	wantAddedAt := download.Open115LookupTime().Unix()
	if wantAddedAt <= 0 {
		t.Fatalf("expected positive lookup timestamp, got %d", wantAddedAt)
	}
	client.delete = func(context.Context, Open115Reference) error {
		return errors.New("simulated transport failure")
	}
	var gotAddedAt int64
	client.lookup = func(ctx context.Context, _ Open115Reference) (*Open115TaskStatus, error) {
		gotAddedAt = Open115LookupAddedAt(ctx)
		return nil, nil
	}
	if _, err := download.DeleteCloudRecord(context.Background(), false); err == nil {
		t.Fatal("first attempt unexpectedly succeeded")
	}
	result, err := download.DeleteCloudRecord(context.Background(), false)
	if err != nil || !result.LocalDeleted {
		t.Fatalf("reconciliation failed: %+v, %v", result, err)
	}
	if gotAddedAt != wantAddedAt {
		t.Fatalf("lookup hint = %d, want %d", gotAddedAt, wantAddedAt)
	}
}

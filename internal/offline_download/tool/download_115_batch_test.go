package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/task"
	"github.com/OpenListTeam/tache"
)

type batchSubmissionStub struct {
	*download115TestTool
	receipts    []Open115Receipt
	err         error
	calls       int
	panicVal    any
	submitted   []string
	singleCalls int
	onBatch     func([]string) ([]Open115Receipt, error)
}

func (stub *batchSubmissionStub) Prepare(context.Context, string) (*Open115Submission, error) {
	return &Open115Submission{
		Reference: stub.reference,
		Submit: func(context.Context, string) (string, error) {
			stub.singleCalls++
			return "single-cloud-hash", nil
		},
		SubmitBatch: func(_ context.Context, urls []string) ([]Open115Receipt, error) {
			stub.calls++
			stub.submitted = append([]string(nil), urls...)
			if stub.onBatch != nil {
				return stub.onBatch(urls)
			}
			if stub.panicVal != nil {
				panic(stub.panicVal)
			}
			return stub.receipts, stub.err
		},
	}, nil
}

func dispatchFixture(size int) ([]*DownloadTask, *batchSubmissionStub) {
	cloud := &batchSubmissionStub{download115TestTool: &download115TestTool{reference: Open115Reference{StorageID: 12, AccountID: "dispatch"}}}
	tasks := make([]*DownloadTask, size)
	batch := &open115Batch{tasks: tasks}
	for index := range tasks {
		uri := fmt.Sprintf("magnet:?xt=urn:btih:%040x", index+1)
		if index%2 == 1 {
			uri = fmt.Sprintf("ed2k://|file|episode-%d|1024|%032x|/", index, index+1)
		}
		member, _ := new115BatchTask(fmt.Sprintf("worker-%d", index), index, uri, SubmissionPending, size)
		member.TempDir = member.DstDirPath
		member.tool, member.open115Batch = cloud, batch
		tasks[index] = member
		cloud.receipts = append(cloud.receipts, Open115Receipt{State: boolPointer(true), InfoHash: "hash-" + member.GetID(), URL: uri})
	}
	return tasks, cloud
}

func TestOpen115BatchOnlineEnqueue(t *testing.T) {
	newDownload115TestTask(t)
	previous := DownloadTaskManager
	defer func() { DownloadTaskManager = previous }()
	synctest.Test(t, func(t *testing.T) {
		tasks, cloud := dispatchFixture(30)
		for _, member := range tasks {
			member.Base.SetCtx(nil)
		}
		writes := 0
		options := tache.DefaultOptions()
		options.PersistDebounce = nil
		options.PersistReadFunction = func() ([]byte, error) { return []byte("[]"), nil }
		options.PersistWriteFunction = func([]byte) error {
			writes++
			if writes == 2 {
				synctest.Wait()
				if cloud.calls != 0 || tasks[0].GetState() != tache.StateRunning {
					t.Errorf("during partial Add: state=%v submissions=%d", tasks[0].GetState(), cloud.calls)
				}
			}
			return nil
		}
		DownloadTaskManager = tache.NewManager[*DownloadTask](tache.WithOptions(*options))
		if err := EnqueueOpen115Batch(tasks); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		for _, member := range tasks {
			if member.GetState() != tache.StateSucceeded {
				t.Fatalf("%s state=%v err=%v", member.GetID(), member.GetState(), member.GetErr())
			}
		}
		if cloud.calls != 1 || len(cloud.submitted) != 30 || len(cloud.lookups) != 30 {
			t.Fatalf("calls=%d urls=%d lookups=%d", cloud.calls, len(cloud.submitted), len(cloud.lookups))
		}
	})
}

func TestOpen115BatchOnlineGateExits(t *testing.T) {
	newDownload115TestTask(t)
	previous := DownloadTaskManager
	defer func() { DownloadTaskManager = previous }()
	for _, fail := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			tasks, cloud := dispatchFixture(3)
			for _, member := range tasks {
				member.Base.SetCtx(nil)
			}
			writes := 0
			options := tache.DefaultOptions()
			options.PersistDebounce = nil
			options.PersistReadFunction = func() ([]byte, error) { return []byte("[]"), nil }
			options.PersistWriteFunction = func([]byte) error {
				writes++
				if writes == 2 {
					synctest.Wait()
					if fail {
						DownloadTaskManager = nil
					} else {
						tasks[0].Cancel()
						cloud.receipts = cloud.receipts[1:]
						synctest.Wait()
					}
				}
				return nil
			}
			DownloadTaskManager = tache.NewManager[*DownloadTask](tache.WithOptions(*options))
			err := EnqueueOpen115Batch(tasks)
			synctest.Wait()
			if fail {
				if err == nil || cloud.calls != 0 || tasks[0].GetState() != tache.StateFailed || tasks[1].GetState() != tache.StateFailed {
					t.Fatalf("enqueue failure err=%v submissions=%d states=%d,%d", err, cloud.calls, tasks[0].GetState(), tasks[1].GetState())
				}
			} else if err != nil || cloud.calls != 1 || len(cloud.submitted) != 2 || tasks[0].GetState() != tache.StateCanceled || tasks[1].GetState() != tache.StateSucceeded || tasks[2].GetState() != tache.StateSucceeded {
				t.Fatalf("enqueue cancellation err=%v submissions=%d urls=%v", err, cloud.calls, cloud.submitted)
			}
		})
	}
}

func TestOpen115BatchLateWorker(t *testing.T) {
	tasks, cloud := dispatchFixture(2)
	entered, release := make(chan struct{}), make(chan struct{})
	cloud.onBatch = func([]string) ([]Open115Receipt, error) {
		close(entered)
		<-release
		return cloud.receipts, nil
	}
	done := make(chan error, 2)
	go func() { done <- tasks[0].Run() }()
	<-entered
	go func() { done <- tasks[1].Run() }()
	select {
	case err := <-done:
		close(release)
		<-done
		t.Fatalf("worker exited before receipt: %v", err)
	case <-time.After(50 * time.Millisecond):
		close(release)
	}
	for range tasks {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if cloud.calls != 1 || len(cloud.lookups) != 2 {
		t.Fatalf("submissions=%d lookups=%v", cloud.calls, cloud.lookups)
	}
}

func TestOpen115BatchChunkBoundary(t *testing.T) {
	for _, timeout := range []bool{true, false} {
		t.Run(fmt.Sprint("timeout-", timeout), func(t *testing.T) {
			tasks, cloud := dispatchFixture(101)
			tail := tasks[100]
			entered, release := make(chan struct{}), make(chan struct{})
			cloud.onBatch = func(urls []string) ([]Open115Receipt, error) {
				close(entered)
				<-release
				if timeout {
					return nil, context.DeadlineExceeded
				}
				return cloud.receipts[:100], nil
			}
			done := make(chan error, 1)
			go func() { done <- tasks[0].Run() }()
			<-entered
			during := tail.Open115SubmissionState()
			if info := tail.Get115TaskInfo(); info.SubmissionState != SubmissionPending || info.CanDeleteCloudRecord {
				t.Errorf("waiting tail exposed as %+v", info)
			}
			if !timeout {
				tail.Cancel()
			}
			close(release)
			err := <-done
			if len(cloud.submitted) != 100 || cloud.calls != 1 || cloud.singleCalls != 0 || slices.Contains(cloud.submitted, tail.Url) || during == SubmissionSubmitting {
				t.Errorf("first chunk=%d tail state=%s calls=%d+%d", len(cloud.submitted), during, cloud.calls, cloud.singleCalls)
			}
			if !timeout {
				if err != nil || tail.Open115SubmissionState() != SubmissionFailed || !errors.Is(tail.open115Batch.submit(tail), context.Canceled) {
					t.Fatalf("err=%v canceled tail=%s", err, tail.Open115SubmissionState())
				}
				return
			}
			if err == nil || tasks[0].Retryable() || tasks[0].Open115SubmissionState() != SubmissionUnknown {
				t.Fatalf("sent chunk err=%v state=%s", err, tasks[0].Open115SubmissionState())
			}
			if tail.Run() == nil || !tail.Retryable() || tail.Open115SubmissionState() == SubmissionUnknown {
				t.Fatalf("unsent tail state=%s retryable=%v", tail.Open115SubmissionState(), tail.Retryable())
			}
			tail.SetState(tache.StateFailed)
			if info := tail.Get115TaskInfo(); info.SubmissionState != SubmissionFailed || info.CanDeleteCloudRecord {
				t.Errorf("terminal tail exposed as %+v", info)
			}
			if err := restore115Batches(tasks); err != nil {
				t.Fatal(err)
			}
			var retry *DownloadTask
			if err := tail.RetryWith(func(next *DownloadTask) { retry = next }); err != nil {
				t.Fatal(err)
			}
			retry.SetCtx(context.Background())
			if info := retry.Get115TaskInfo(); info.SubmissionState != SubmissionPending {
				t.Errorf("retry exposed as %+v", info)
			}
			if err := retry.Run(); err != nil || retry.open115Batch != tasks[0].open115Batch || cloud.calls != 1 || cloud.singleCalls != 1 || retry.Open115Reference().InfoHash == "" {
				t.Fatalf("retry err=%v calls=%d+%d", err, cloud.calls, cloud.singleCalls)
			}
		})
	}
}

func TestOpen115BatchUnsentAutoRetry(t *testing.T) {
	newDownload115TestTask(t)
	tasks, cloud := dispatchFixture(101)
	cloud.err = context.DeadlineExceeded
	if err := tasks[0].Run(); err == nil {
		t.Fatal("expected first chunk timeout")
	}
	tail := tasks[100]
	tail.SetRetry(0, 1)
	worker := tache.Worker[*DownloadTask]{}
	worker.Execute(tail)
	if tail.GetState() != tache.StateSucceeded || tail.Get115TaskInfo().SubmissionState != SubmissionAccepted || cloud.singleCalls != 1 || cloud.calls != 1 {
		t.Fatalf("tail state=%v receipt=%+v calls=%d+%d", tail.GetState(), tail.Get115TaskInfo(), cloud.calls, cloud.singleCalls)
	}
}

func TestOpen115BatchUnsentRetryDuplicateReceipt(t *testing.T) {
	tasks, cloud := dispatchFixture(201)
	cloud.receipts[0].InfoHash = "single-cloud-hash"
	cloud.onBatch = func([]string) ([]Open115Receipt, error) {
		if cloud.calls == 1 {
			return cloud.receipts[:100], nil
		}
		return nil, context.DeadlineExceeded
	}
	if err := tasks[0].Run(); err != nil {
		t.Fatal(err)
	}
	tail := tasks[200]
	tail.SetState(tache.StateFailed)
	var retry *DownloadTask
	if err := tail.RetryWith(func(next *DownloadTask) { retry = next }); err != nil {
		t.Fatal(err)
	}
	retry.SetCtx(context.Background())
	if err := retry.Run(); err == nil || retry.Open115SubmissionState() != SubmissionUnknown || retry.Get115TaskInfo().CanDeleteCloudRecord || retry.Retryable() || len(cloud.lookups) != 1 {
		t.Fatalf("duplicate retry state=%s err=%v lookups=%d", retry.Open115SubmissionState(), err, len(cloud.lookups))
	}
}

func TestOpen115BatchUnsentRestart(t *testing.T) {
	_, creator := setupDownloadManagerDB(t)
	for index, state := range []string{SubmissionSubmitting, "not_sent"} {
		record := manager115Record(t, fmt.Sprint(index), creator.ID, tache.StateRunning, state)
		record.StorageID, record.AccountID = 12, "dispatch"
		record.BatchID, record.BatchIndex, record.BatchSize = "restart-unsent", index, 2
		createManager115Record(t, record)
	}
	manager, err := NewDownloadTaskManager(2, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	first, _ := manager.GetByID("0")
	tail, _ := manager.GetByID("1")
	if first.Retryable() || first.Get115TaskInfo().SubmissionState != SubmissionUnknown || tail.Get115TaskInfo().SubmissionState != SubmissionFailed || !tail.Retryable() || tail.GetState() != tache.StateFailed {
		t.Fatalf("first=%+v tail=%+v", first.Get115TaskInfo(), tail.Get115TaskInfo())
	}
}

func TestOpen115BatchDuplicateAcrossChunks(t *testing.T) {
	tasks, cloud := dispatchFixture(102)
	cloud.receipts[100].InfoHash = cloud.receipts[0].InfoHash
	cloud.onBatch = func(urls []string) ([]Open115Receipt, error) {
		if cloud.calls == 1 {
			return cloud.receipts[:100], nil
		}
		return cloud.receipts[100:], nil
	}
	for _, index := range []int{0, 100} {
		member := tasks[index]
		if err := member.Run(); err == nil || member.Get115TaskInfo().CanDeleteCloudRecord || member.Open115SubmissionState() != SubmissionUnknown || member.Retryable() {
			t.Errorf("duplicate hash index=%d state=%s err=%v", index, member.Open115SubmissionState(), err)
		}
	}
	if cloud.calls != 2 || tasks[1].Open115SubmissionState() != SubmissionAccepted || tasks[101].Open115SubmissionState() != SubmissionAccepted {
		t.Fatalf("unrelated receipts lost; submissions=%d", cloud.calls)
	}
}

func TestOpen115BatchConflictingIdentity(t *testing.T) {
	for _, pair := range [][2]string{
		{"magnet:?xt=urn:btih:1111111111111111111111111111111111111111", "magnet:?xt=urn:btih:2222222222222222222222222222222222222222"},
		{"ed2k://|file|a|123|11111111111111111111111111111111|/", "ed2k://|file|a|456|22222222222222222222222222222222|/"},
	} {
		tasks, cloud := dispatchFixture(2)
		tasks[1].Url, cloud.receipts[1].URL = pair[0], pair[1]
		if err := tasks[1].open115Batch.submit(tasks[1]); err == nil || tasks[1].Open115SubmissionState() != SubmissionUnknown || tasks[1].Open115Reference().InfoHash != "" || tasks[0].Open115SubmissionState() != SubmissionAccepted {
			t.Errorf("conflicting URL %s bound to %+v", pair[1], tasks[1].Open115Reference())
		}
	}
}

func new115BatchTask(id string, index int, url, state string, size int) (*DownloadTask, *download115TestStore) {
	store := &download115TestStore{}
	record := model.OfflineDownload115Task{
		TaskID: id, Version: open115RecordVersion, BatchID: "batch-fixture", BatchIndex: index, BatchSize: size,
		SubmissionState: state, CloudDeleteState: "none", CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	snapshot, err := json.Marshal(download115Snapshot{URL: url, DstDirPath: "/destination", TempDir: "/temporary", DeletePolicy: DeleteNever})
	if err != nil {
		panic(err)
	}
	record.Snapshot = string(snapshot)
	if err := store.Create(&record); err != nil {
		panic(err)
	}
	download := &DownloadTask{
		TaskExtension: task.TaskExtension{Creator: &model.User{ID: 7}},
		Url:           url, DstDirPath: "/destination", TempDir: "/temporary", Toolname: Open115Name,
		open115: &record, open115Store: store,
		open115BatchID: record.BatchID, open115BatchIndex: index, open115BatchSize: size,
	}
	download.SetID(id)
	download.SetCtx(context.Background())
	return download, store
}

func TestOpen115BatchMapsOutOfOrderPartialReceiptsOnce(t *testing.T) {
	urls := []string{"magnet:?xt=urn:btih:first", "magnet:?xt=urn:btih:second", "magnet:?xt=urn:btih:third"}
	tasks := make([]*DownloadTask, len(urls))
	stores := make([]*download115TestStore, len(urls))
	for index, url := range urls {
		tasks[index], stores[index] = new115BatchTask(fmt.Sprintf("task-%d", index), index, url, SubmissionPending, len(urls))
	}
	accepted := true
	rejected := false
	cloud := &batchSubmissionStub{
		download115TestTool: &download115TestTool{reference: Open115Reference{StorageID: 12, AccountID: "account-12"}},
		receipts: []Open115Receipt{
			{State: &accepted, InfoHash: "cloud-third", URL: urls[2]},
			{State: &rejected, Code: 17, Message: "unsupported", URL: urls[1]},
			{State: &accepted, InfoHash: "cloud-first", URL: urls[0]},
		},
	}
	for _, download := range tasks {
		download.tool = cloud
	}
	batch := &open115Batch{tasks: tasks}
	for _, download := range tasks {
		download.open115Batch = batch
	}
	for _, download := range tasks {
		if err := batch.submit(download); (download.open115BatchIndex == 1) != (err != nil) {
			t.Fatalf("task %s receipt error = %v", download.GetID(), err)
		}
	}
	if cloud.calls != 1 {
		t.Fatalf("115 batch requests = %d, want one", cloud.calls)
	}
	wantHashes := []string{"cloud-first", "", "cloud-third"}
	for index, store := range stores {
		record := store.snapshot()
		if index == 1 {
			if record.SubmissionState != SubmissionFailed || record.InfoHash != "" {
				t.Fatalf("rejected task receipt = %+v", record)
			}
			continue
		}
		if record.SubmissionState != SubmissionAccepted || record.InfoHash != wantHashes[index] {
			t.Fatalf("task %d receipt = %+v", index, record)
		}
	}
}

func TestOpen115BatchMapsMixedEd2kAndMagnetReceiptsOnce(t *testing.T) {
	urls := []string{
		"ed2k://|file|episode-01.mkv|1024|0123456789ABCDEF0123456789ABCDEF|/",
		"magnet:?xt=urn:btih:mixed-second",
		"ed2k://|file|episode-03.mkv|2048|FEDCBA9876543210FEDCBA9876543210|/",
	}
	tasks := make([]*DownloadTask, len(urls))
	stores := make([]*download115TestStore, len(urls))
	for index, url := range urls {
		tasks[index], stores[index] = new115BatchTask(fmt.Sprintf("mixed-task-%d", index), index, url, SubmissionPending, len(urls))
	}
	accepted := true
	rejected := false
	cloud := &batchSubmissionStub{
		download115TestTool: &download115TestTool{reference: Open115Reference{StorageID: 12, AccountID: "account-12"}},
		receipts: []Open115Receipt{
			{State: &accepted, InfoHash: "cloud-ed2k-third", URL: urls[2]},
			{State: &rejected, Code: 10008, Message: "unsupported", URL: urls[0]},
			{State: &accepted, InfoHash: "cloud-magnet-second", URL: urls[1]},
		},
	}
	for _, download := range tasks {
		download.tool = cloud
	}
	batch := &open115Batch{tasks: tasks}
	for _, download := range tasks {
		download.open115Batch = batch
	}
	for _, download := range tasks {
		if err := batch.submit(download); (download.open115BatchIndex == 0) != (err != nil) {
			t.Fatalf("task %s receipt error = %v", download.GetID(), err)
		}
	}
	if cloud.calls != 1 || !slices.Equal(cloud.submitted, urls) {
		t.Fatalf("115 batch requests = %d, submitted = %v", cloud.calls, cloud.submitted)
	}
	if record := stores[0].snapshot(); record.SubmissionState != SubmissionFailed || record.InfoHash != "" {
		t.Fatalf("rejected ed2k task receipt = %+v", record)
	}
	if record := stores[1].snapshot(); record.SubmissionState != SubmissionAccepted || record.InfoHash != "cloud-magnet-second" {
		t.Fatalf("magnet task receipt = %+v", record)
	}
	if record := stores[2].snapshot(); record.SubmissionState != SubmissionAccepted || record.InfoHash != "cloud-ed2k-third" {
		t.Fatalf("ed2k task receipt = %+v", record)
	}
}

func TestOpen115BatchUnknownExceptionCannotBeResubmitted(t *testing.T) {
	tasks := make([]*DownloadTask, 2)
	stores := make([]*download115TestStore, len(tasks))
	for index := range tasks {
		tasks[index], stores[index] = new115BatchTask(fmt.Sprintf("unknown-task-%d", index), index, fmt.Sprintf("magnet:%d", index), SubmissionPending, len(tasks))
	}
	cloud := &batchSubmissionStub{
		download115TestTool: &download115TestTool{reference: Open115Reference{StorageID: 12, AccountID: "account-12"}},
		err:                 errors.New("connection closed after request"),
	}
	for _, download := range tasks {
		download.tool = cloud
	}
	batch := &open115Batch{tasks: tasks}
	for _, download := range tasks {
		download.open115Batch = batch
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := batch.submit(tasks[attempt]); err == nil {
			t.Fatal("unknown batch response unexpectedly succeeded")
		}
	}
	if cloud.calls != 1 {
		t.Fatalf("unknown batch was submitted %d times, want one", cloud.calls)
	}
	for _, store := range stores {
		if record := store.snapshot(); record.SubmissionState != SubmissionUnknown {
			t.Fatalf("unknown response state = %s", record.SubmissionState)
		}
	}
}

func TestOpen115BatchPanicCannotResubmit(t *testing.T) {
	tasks := make([]*DownloadTask, 2)
	for index := range tasks {
		tasks[index], _ = new115BatchTask(fmt.Sprintf("panic-task-%d", index), index, fmt.Sprintf("magnet:%d", index), SubmissionPending, len(tasks))
	}
	cloud := &batchSubmissionStub{
		download115TestTool: &download115TestTool{reference: Open115Reference{StorageID: 12, AccountID: "account-12"}},
		panicVal:            "fixture panic",
	}
	for _, download := range tasks {
		download.tool = cloud
	}
	batch := &open115Batch{tasks: tasks}
	for _, download := range tasks {
		download.open115Batch = batch
	}
	for _, download := range tasks {
		if err := batch.submit(download); err == nil {
			t.Fatal("panicked batch unexpectedly succeeded")
		}
	}
	if cloud.calls != 1 {
		t.Fatalf("panicked batch was submitted %d times, want one", cloud.calls)
	}
	for _, download := range tasks {
		if download.Open115SubmissionState() != SubmissionUnknown {
			t.Fatalf("panicked batch state = %s, want unknown", download.Open115SubmissionState())
		}
	}
}

func TestOpen115BatchReceiptMappingRejectsAmbiguousResults(t *testing.T) {
	tests := []struct {
		name     string
		urls     []string
		receipts []Open115Receipt
		unknown  []int
	}{
		{
			name: "missing receipt", urls: []string{"one", "two"},
			receipts: []Open115Receipt{{State: boolPointer(true), InfoHash: "hash-one", URL: "one"}}, unknown: []int{1},
		},
		{
			name: "duplicate URL has mixed outcomes", urls: []string{"duplicate", "duplicate"},
			receipts: []Open115Receipt{
				{State: boolPointer(true), InfoHash: "hash-one", URL: "duplicate"},
				{State: boolPointer(false), Code: 8, URL: "duplicate"},
			}, unknown: []int{0, 1},
		},
		{
			name: "two missing URLs are ambiguous", urls: []string{"one", "two"},
			receipts: []Open115Receipt{
				{State: boolPointer(true), InfoHash: "hash-one"},
				{State: boolPointer(true), InfoHash: "hash-two"},
			}, unknown: []int{0, 1},
		},
		{
			name: "single missing URL maps by unique complement", urls: []string{"one", "two"},
			receipts: []Open115Receipt{
				{State: boolPointer(true), InfoHash: "hash-one", URL: "one"},
				{State: boolPointer(true), InfoHash: "hash-two"},
			}, unknown: nil,
		},
		{
			name: "duplicate cloud hash", urls: []string{"one", "two"},
			receipts: []Open115Receipt{
				{State: boolPointer(true), InfoHash: "same-hash", URL: "one"},
				{State: boolPointer(true), InfoHash: "same-hash", URL: "two"},
			}, unknown: []int{0, 1},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tasks := make([]*DownloadTask, len(test.urls))
			for index, url := range test.urls {
				tasks[index], _ = new115BatchTask(fmt.Sprintf("%s-%d", test.name, index), index, url, SubmissionPending, len(test.urls))
			}
			got := map115Receipts(tasks, test.receipts)
			for index, download := range tasks {
				_, shouldBeUnknown := slices.BinarySearch(test.unknown, index)
				if (got[download.GetID()].err != nil) != shouldBeUnknown {
					t.Errorf("input %d mapping = %+v, want ambiguous=%v", index, got[download.GetID()], shouldBeUnknown)
				}
			}
		})
	}
}

func TestOpen115BatchCancellationExcludesOnePendingTask(t *testing.T) {
	urls := []string{"magnet:first", "magnet:cancelled", "magnet:last"}
	tasks := make([]*DownloadTask, len(urls))
	for index, url := range urls {
		tasks[index], _ = new115BatchTask(fmt.Sprintf("cancel-task-%d", index), index, url, SubmissionPending, len(urls))
	}
	ctx, cancel := context.WithCancel(context.Background())
	tasks[1].SetCtx(ctx)
	cancel()
	receipts := []Open115Receipt{
		{State: boolPointer(true), InfoHash: "last-cloud", URL: urls[2]},
		{State: boolPointer(true), InfoHash: "first-cloud", URL: urls[0]},
	}
	cloud := &batchSubmissionStub{
		download115TestTool: &download115TestTool{reference: Open115Reference{StorageID: 12, AccountID: "account-12"}}, receipts: receipts,
	}
	for _, download := range tasks {
		download.tool = cloud
	}
	batch := &open115Batch{tasks: tasks}
	for _, download := range tasks {
		download.open115Batch = batch
	}
	if err := batch.submit(tasks[0]); err != nil {
		t.Fatal(err)
	}
	if cloud.calls != 1 || tasks[1].Open115SubmissionState() != SubmissionFailed || tasks[0].Open115Reference().InfoHash != "first-cloud" || tasks[2].Open115Reference().InfoHash != "last-cloud" {
		t.Fatalf("cancelled item batch state = %s, submitted calls=%d first=%+v last=%+v", tasks[1].Open115SubmissionState(), cloud.calls, tasks[0].Open115Reference(), tasks[2].Open115Reference())
	}
}

func TestOpen115BatchDoesNotSubmitLocallyCanceledRecoveredMember(t *testing.T) {
	first, _ := new115BatchTask("recovered-canceled-first", 0, "magnet:first", SubmissionPending, 2)
	second, _ := new115BatchTask("recovered-canceled-second", 1, "magnet:second", SubmissionPending, 2)
	first.SetState(tache.StateCanceled)
	cloud := &batchSubmissionStub{
		download115TestTool: &download115TestTool{reference: Open115Reference{StorageID: 12, AccountID: "account-12"}},
	}
	first.tool, second.tool = cloud, cloud
	batch := &open115Batch{tasks: []*DownloadTask{first, second}}
	first.open115Batch, second.open115Batch = batch, batch
	if err := batch.submit(second); err != nil {
		t.Fatal(err)
	}
	if cloud.singleCalls != 1 || cloud.calls != 0 || first.Open115SubmissionState() != SubmissionFailed || second.Open115Reference().InfoHash != "single-cloud-hash" {
		t.Fatalf("recovered cancellation submitted canceled member: single=%d batch=%d first=%s second=%+v", cloud.singleCalls, cloud.calls, first.Open115SubmissionState(), second.Open115Reference())
	}
}

func TestOpen115BatchCancelDuringPersistenceWinsBeforeDispatch(t *testing.T) {
	first, _ := new115BatchTask("dispatch-first", 0, "magnet:first", SubmissionPending, 2)
	second, secondStore := new115BatchTask("dispatch-second", 1, "magnet:second", SubmissionPending, 2)
	enteredSave := make(chan struct{})
	releaseSave := make(chan struct{})
	var once sync.Once
	secondCtx, cancel := context.WithCancel(context.Background())
	second.SetCtx(secondCtx)
	second.SetCancelFunc(cancel)
	secondStore.saveError = func(record model.OfflineDownload115Task) error {
		if record.SubmissionState == SubmissionSubmitting {
			once.Do(func() { close(enteredSave) })
			<-releaseSave
			second.Base.SetState(tache.StateCanceling)
			cancel()
		}
		return nil
	}
	cloud := &batchSubmissionStub{
		download115TestTool: &download115TestTool{reference: Open115Reference{StorageID: 12, AccountID: "account-12"}},
	}
	first.tool, second.tool = cloud, cloud
	batch := &open115Batch{tasks: []*DownloadTask{first, second}}
	first.open115Batch, second.open115Batch = batch, batch
	submitDone := make(chan error, 1)
	go func() { submitDone <- batch.submit(first) }()
	select {
	case <-enteredSave:
	case <-time.After(time.Second):
		t.Fatal("batch did not persist its submitting state")
	}
	close(releaseSave)
	select {
	case err := <-submitDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("batch submission did not finish")
	}
	if cloud.singleCalls != 1 || cloud.calls != 0 || len(cloud.submitted) != 0 || second.Open115SubmissionState() != SubmissionFailed || first.Open115Reference().InfoHash != "single-cloud-hash" {
		t.Fatalf("pre-dispatch cancellation crossed submission boundary: single=%d batch=%d urls=%v canceled=%s first=%+v", cloud.singleCalls, cloud.calls, cloud.submitted, second.Open115SubmissionState(), first.Open115Reference())
	}
}

func TestOpen115BatchPersistsCloudCompletionAndSharedTransfer(t *testing.T) {
	first, firstStore := new115BatchTask("transfer-first", 0, "magnet:first", SubmissionPending, 2)
	second, secondStore := new115BatchTask("transfer-second", 1, "magnet:second", SubmissionPending, 2)
	reference := Open115Reference{StorageID: 12, AccountID: "account-12"}
	for _, download := range []*DownloadTask{first, second} {
		if err := download.set115Submission(SubmissionAccepted, "hash-"+download.GetID(), reference); err != nil {
			t.Fatal(err)
		}
	}
	transferCalls := 0
	batch := &open115Batch{tasks: []*DownloadTask{first, second}, transferSafe: true}
	batch.transfer = func(*DownloadTask) error {
		transferCalls++
		return nil
	}
	batch.persistTransferState = func(state string) error {
		for _, pair := range []struct {
			download *DownloadTask
			store    *download115TestStore
		}{{first, firstStore}, {second, secondStore}} {
			record := pair.store.snapshot()
			record.BatchTransferState = state
			if err := pair.store.Save(record); err != nil {
				return err
			}
			pair.download.open115.BatchTransferState = state
		}
		return nil
	}
	first.open115Batch, second.open115Batch = batch, batch
	if err := batch.transferCompleted(first); err != nil {
		t.Fatal(err)
	}
	if transferCalls != 0 || !firstStore.snapshot().BatchCloudComplete || secondStore.snapshot().BatchCloudComplete {
		t.Fatalf("shared transfer ran before all cloud tasks completed: calls=%d first=%+v second=%+v", transferCalls, firstStore.snapshot(), secondStore.snapshot())
	}
	if err := batch.transferCompleted(second); err != nil {
		t.Fatal(err)
	}
	if transferCalls != 1 {
		t.Fatalf("shared transfers = %d, want one", transferCalls)
	}
	for _, store := range []*download115TestStore{firstStore, secondStore} {
		record := store.snapshot()
		if !record.BatchCloudComplete || record.BatchTransferState != "completed" {
			t.Fatalf("durable transfer receipt = %+v", record)
		}
	}
	firstAgain, firstAgainStore := new115BatchTask("transfer-first", 0, "magnet:first", SubmissionPending, 2)
	secondAgain, secondAgainStore := new115BatchTask("transfer-second", 1, "magnet:second", SubmissionPending, 2)
	for original, restored := range map[*download115TestStore]*download115TestStore{
		firstStore:  firstAgainStore,
		secondStore: secondAgainStore,
	} {
		record := original.snapshot()
		if err := restored.Save(record); err != nil {
			t.Fatal(err)
		}
		if record.TaskID == firstAgain.GetID() {
			firstAgain.open115 = record
			firstAgain.open115BatchID = record.BatchID
		} else {
			secondAgain.open115 = record
			secondAgain.open115BatchID = record.BatchID
		}
	}
	if err := restore115Batches([]*DownloadTask{firstAgain, secondAgain}); err != nil {
		t.Fatal(err)
	}
	restoredBatch := firstAgain.open115Batch
	restoredBatch.transfer = func(*DownloadTask) error {
		transferCalls++
		return nil
	}
	if err := restoredBatch.transferCompleted(firstAgain); err != nil {
		t.Fatal(err)
	}
	if transferCalls != 1 || restoredBatch.transferState != "completed" {
		t.Fatalf("recovery repeated a completed transfer: calls=%d state=%s", transferCalls, restoredBatch.transferState)
	}
}

func TestRestoreInterruptedBatchTransferDoesNotCopyAgain(t *testing.T) {
	_, creator := setupDownloadManagerDB(t)
	const batchID = "interrupted-transfer"
	var tasks []*DownloadTask
	for index, id := range []string{"transfer-recovery-first", "transfer-recovery-second"} {
		record := model.OfflineDownload115Task{
			TaskID: id, Version: open115RecordVersion, CreatorID: creator.ID, BatchID: batchID, BatchIndex: index, BatchSize: 2,
			StorageID: 12, AccountID: "account-12", InfoHash: fmt.Sprintf("receipt-%d", index),
			SubmissionState: SubmissionAccepted, CloudDeleteState: CloudDeleteNone,
			BatchCloudComplete: true, BatchTransferState: "transferring",
			CreatedAt: time.Now(), UpdatedAt: time.Now(),
		}
		snapshot, err := json.Marshal(download115Snapshot{
			URL: fmt.Sprintf("magnet:%d", index), DstDirPath: "/destination", TempDir: "/temporary", DeletePolicy: DeleteNever,
			State: tache.StateRunning,
		})
		if err != nil {
			t.Fatal(err)
		}
		record.Snapshot = string(snapshot)
		if err := db.CreateOfflineDownload115Task(&record); err != nil {
			t.Fatal(err)
		}
		download, err := restore115Download(record)
		if err != nil {
			t.Fatal(err)
		}
		tasks = append(tasks, download)
	}
	if err := restore115Batches(tasks); err != nil {
		t.Fatal(err)
	}
	for _, download := range tasks {
		record, err := db.GetOfflineDownload115Task(download.GetID())
		if err != nil {
			t.Fatal(err)
		}
		if record.BatchTransferState != "unknown" || download.GetState() != tache.StateFailed || download.open115Batch.transferSafe {
			t.Fatalf("recovered partial transfer is retryable: row=%+v state=%v safe=%v", record, download.GetState(), download.open115Batch.transferSafe)
		}
	}
}

func TestRestoreInterrupted115BatchNeverResubmits(t *testing.T) {
	first, firstStore := new115BatchTask("interrupted-first", 0, "magnet:first", SubmissionSubmitting, 2)
	second, secondStore := new115BatchTask("interrupted-second", 1, "magnet:second", SubmissionPending, 2)
	cloud := &batchSubmissionStub{download115TestTool: &download115TestTool{reference: Open115Reference{StorageID: 12, AccountID: "account-12"}}}
	first.tool = cloud
	second.tool = cloud
	if err := restore115Batches([]*DownloadTask{first, second}); err != nil {
		t.Fatal(err)
	}
	for _, download := range []*DownloadTask{first, second} {
		if download.open115Batch == nil || download.Open115SubmissionState() != SubmissionUnknown || download.Retryable() || download.open115Batch.transferSafe {
			t.Fatalf("restored task can resend or transfer its interrupted batch: batch=%v state=%s retryable=%v", download.open115Batch != nil, download.Open115SubmissionState(), download.Retryable())
		}
		if err := download.run115(); err == nil {
			t.Fatal("interrupted task unexpectedly resumed")
		}
	}
	if cloud.calls != 0 || firstStore.snapshot().SubmissionState != SubmissionUnknown || secondStore.snapshot().SubmissionState != SubmissionUnknown {
		t.Fatalf("restored batch was resubmitted: calls=%d first=%+v second=%+v", cloud.calls, firstStore.snapshot(), secondStore.snapshot())
	}
}

func TestOpen115BatchCancelMethodWinsBeforeDispatchWithoutLockInversion(t *testing.T) {
	first, _ := new115BatchTask("cancel-method-first", 0, "magnet:first", SubmissionPending, 3)
	second, secondStore := new115BatchTask("cancel-method-second", 1, "magnet:second", SubmissionPending, 3)
	third, _ := new115BatchTask("cancel-method-third", 2, "magnet:third", SubmissionPending, 3)
	enteredSave := make(chan struct{})
	releaseSave := make(chan struct{})
	var once sync.Once
	secondCtx, cancel := context.WithCancel(context.Background())
	second.SetCtx(secondCtx)
	second.SetCancelFunc(cancel)
	secondStore.saveError = func(record model.OfflineDownload115Task) error {
		if record.SubmissionState == SubmissionSubmitting {
			once.Do(func() { close(enteredSave) })
			<-releaseSave
		}
		return nil
	}
	cloud := &batchSubmissionStub{
		download115TestTool: &download115TestTool{reference: Open115Reference{StorageID: 12, AccountID: "account-12"}},
		receipts: []Open115Receipt{
			{State: boolPointer(true), InfoHash: "first-cloud", URL: "magnet:first"},
			{State: boolPointer(true), InfoHash: "third-cloud", URL: "magnet:third"},
		},
	}
	batch := &open115Batch{tasks: []*DownloadTask{first, second, third}}
	for _, download := range batch.tasks {
		download.tool = cloud
		download.open115Batch = batch
	}
	submitDone := make(chan error, 1)
	go func() { submitDone <- batch.submit(first) }()
	select {
	case <-enteredSave:
	case <-time.After(time.Second):
		t.Fatal("batch did not persist its submitting state")
	}
	cancelDone := make(chan struct{})
	go func() {
		second.Cancel()
		close(cancelDone)
	}()
	deadline := time.Now().Add(time.Second)
	for second.GetState() != tache.StateCanceling && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if second.GetState() != tache.StateCanceling {
		t.Fatal("Cancel did not mark the task canceling before dispatch")
	}
	close(releaseSave)
	select {
	case <-cancelDone:
	case <-time.After(time.Second):
		t.Fatal("Cancel deadlocked with the batch submission")
	}
	select {
	case err := <-submitDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("batch submission deadlocked with Cancel")
	}
	if cloud.calls != 1 || cloud.singleCalls != 0 || len(cloud.submitted) != 2 || slices.Contains(cloud.submitted, "magnet:second") ||
		second.Open115SubmissionState() != SubmissionFailed || secondStore.snapshot().SubmissionState != SubmissionFailed ||
		first.Open115Reference().InfoHash != "first-cloud" || third.Open115Reference().InfoHash != "third-cloud" {
		t.Fatalf("cancellation crossed submission boundary: calls=%d single=%d urls=%v canceled=%s durable=%+v first=%+v third=%+v",
			cloud.calls, cloud.singleCalls, cloud.submitted, second.Open115SubmissionState(), secondStore.snapshot(), first.Open115Reference(), third.Open115Reference())
	}
}

func TestOpen115BatchRecoveredCancellationNeverResendsCanceledURL(t *testing.T) {
	first, _ := new115BatchTask("recover-batch-first", 0, "magnet:first", SubmissionPending, 3)
	second, secondStore := new115BatchTask("recover-batch-second", 1, "magnet:second", SubmissionFailed, 3)
	third, _ := new115BatchTask("recover-batch-third", 2, "magnet:third", SubmissionPending, 3)
	second.SetState(tache.StateCanceled)
	_ = second.set115Submission(SubmissionFailed, "", Open115Reference{})
	cloud := &batchSubmissionStub{
		download115TestTool: &download115TestTool{reference: Open115Reference{StorageID: 12, AccountID: "account-12"}},
		receipts: []Open115Receipt{
			{State: boolPointer(true), InfoHash: "third-cloud", URL: "magnet:third"},
			{State: boolPointer(true), InfoHash: "first-cloud", URL: "magnet:first"},
		},
	}
	for _, download := range []*DownloadTask{first, second, third} {
		download.tool = cloud
	}
	if err := restore115Batches([]*DownloadTask{first, second, third}); err != nil {
		t.Fatal(err)
	}
	if err := first.open115Batch.submit(first); err != nil {
		t.Fatal(err)
	}
	if cloud.calls != 1 || cloud.singleCalls != 0 || len(cloud.submitted) != 2 || slices.Contains(cloud.submitted, "magnet:second") ||
		second.Open115SubmissionState() != SubmissionFailed || secondStore.snapshot().SubmissionState != SubmissionFailed ||
		second.Retryable() || first.Open115Reference().InfoHash != "first-cloud" || third.Open115Reference().InfoHash != "third-cloud" {
		t.Fatalf("recovered cancellation was resent: calls=%d single=%d urls=%v canceled=%s durable=%+v retryable=%v",
			cloud.calls, cloud.singleCalls, cloud.submitted, second.Open115SubmissionState(), secondStore.snapshot(), second.Retryable())
	}
	if err := second.run115(); err == nil {
		t.Fatal("recovered canceled task unexpectedly submitted")
	}
	if cloud.calls != 1 || cloud.singleCalls != 0 {
		t.Fatalf("canceled task dispatched an extra request: batch=%d single=%d", cloud.calls, cloud.singleCalls)
	}
}

func TestOpen115BatchFailurePreservesUnknownSubmissionState(t *testing.T) {
	tasks := make([]*DownloadTask, 2)
	for index := range tasks {
		tasks[index], _ = new115BatchTask(fmt.Sprintf("unknown-preserving-%d", index), index, fmt.Sprintf("magnet:%d", index), SubmissionUnknown, len(tasks))
	}
	fail115Batch(tasks, errors.New("storage binding failed"))
	for _, download := range tasks {
		if download.Open115SubmissionState() != SubmissionUnknown {
			t.Fatalf("unknown submission state was downgraded to %s", download.Open115SubmissionState())
		}
	}
	batch := &open115Batch{tasks: tasks, transferSafe: false}
	calls := 0
	batch.transfer = func(*DownloadTask) error { calls++; return nil }
	if err := batch.transferCompleted(tasks[0]); err == nil || calls != 0 {
		t.Fatalf("ambiguous batch receipt silently succeeded: err=%v transfer calls=%d", err, calls)
	}
}

func TestOpen115BatchRecoveredCompletedTransferWithCanceledMemberDoesNotCopyAgain(t *testing.T) {
	first, firstStore := new115BatchTask("completed-first", 0, "magnet:first", SubmissionAccepted, 3)
	second, secondStore := new115BatchTask("completed-second", 1, "magnet:second", SubmissionFailed, 3)
	third, thirdStore := new115BatchTask("completed-third", 2, "magnet:third", SubmissionAccepted, 3)
	for _, pair := range []struct {
		download *DownloadTask
		store    *download115TestStore
	}{
		{first, firstStore}, {second, secondStore}, {third, thirdStore},
	} {
		record := pair.store.snapshot()
		record.BatchTransferState = "completed"
		if pair.download != second {
			record.SubmissionState = SubmissionAccepted
			record.StorageID = 12
			record.AccountID = "account-12"
			record.InfoHash = "hash-" + pair.download.GetID()
			record.BatchCloudComplete = true
		}
		if err := pair.store.Save(record); err != nil {
			t.Fatal(err)
		}
		pair.download.open115 = record
	}
	second.SetState(tache.StateCanceled)
	if err := restore115Batches([]*DownloadTask{first, second, third}); err != nil {
		t.Fatal(err)
	}
	batch := first.open115Batch
	calls := 0
	batch.transfer = func(*DownloadTask) error { calls++; return nil }
	if !batch.transferSafe || batch.transferState != "completed" {
		t.Fatalf("completed shared transfer was not preserved: safe=%v state=%s", batch.transferSafe, batch.transferState)
	}
	if err := batch.transferCompleted(first); err != nil {
		t.Fatal(err)
	}
	if err := batch.transferCompleted(third); err != nil {
		t.Fatal(err)
	}
	if calls != 0 || batch.transferState != "completed" {
		t.Fatalf("completed shared transfer was repeated: calls=%d state=%s", calls, batch.transferState)
	}
}

func TestMap115ReceiptsNormalizedAndIsolatedFailure(t *testing.T) {
	urls := []string{
		"ed2k://|file|Movie%20Name%20100%25.mkv|4096|0123456789ABCDEF0123456789ABCDEF|/",
		"magnet:?xt=urn:btih:AABBCCDD00112233445566778899AABBCCDD0011&dn=100%Pure&tr=udp://t1",
		"magnet:?xt=urn:btih:1111111111111111111111111111111111111111&dn=unmatched",
	}
	tasks := make([]*DownloadTask, len(urls))
	for i, u := range urls {
		tasks[i], _ = new115BatchTask(fmt.Sprintf("norm-%d", i), i, u, SubmissionPending, len(urls))
	}
	receipts := []Open115Receipt{
		// Rewritten ed2k: decoded spaces, lowercase hash
		{State: boolPointer(true), InfoHash: "hash-ed2k", URL: "ED2K://|file|Movie Name 100%.mkv|4096|0123456789abcdef0123456789abcdef|/"},
		// Rewritten magnet: stripped dn/tr, lowercase BTIH
		{State: boolPointer(true), InfoHash: "hash-magnet", URL: "magnet:?xt=urn:btih:aabbccdd00112233445566778899aabbccdd0011"},
		// Unrelated unexpected URL: must only fail task 2, never discard task 0 & 1 hashes
		{State: boolPointer(true), InfoHash: "hash-other", URL: "https://unexpected.invalid/file"},
	}
	mapped := map115Receipts(tasks, receipts)
	if !mapped[tasks[0].GetID()].accepted || mapped[tasks[0].GetID()].hash != "hash-ed2k" {
		t.Fatalf("task 0 ed2k normalized match failed: %+v", mapped[tasks[0].GetID()])
	}
	if !mapped[tasks[1].GetID()].accepted || mapped[tasks[1].GetID()].hash != "hash-magnet" {
		t.Fatalf("task 1 magnet normalized match failed: %+v", mapped[tasks[1].GetID()])
	}
	if mapped[tasks[2].GetID()].err == nil {
		t.Fatalf("task 2 unexpected URL should fail: %+v", mapped[tasks[2].GetID()])
	}

	// Unique positional fallback when 1 remaining task & 1 remaining receipt share index and scheme.
	receipts[2] = Open115Receipt{State: boolPointer(true), InfoHash: "hash-pos", URL: "magnet:?dn=rewritten-without-btih"}
	mapped = map115Receipts(tasks, receipts)
	if !mapped[tasks[2].GetID()].accepted || mapped[tasks[2].GetID()].hash != "hash-pos" {
		t.Fatalf("task 2 unique positional fallback failed: %+v", mapped[tasks[2].GetID()])
	}
}

func TestOpen115BatchStateFalseWithInfoHashDoesNotPoisonTransferSafe(t *testing.T) {
	urls := []string{
		"magnet:?xt=urn:btih:1111111111111111111111111111111111111111",
		"magnet:?xt=urn:btih:2222222222222222222222222222222222222222",
		"magnet:?xt=urn:btih:3333333333333333333333333333333333333333",
	}
	tasks := make([]*DownloadTask, len(urls))
	for i, u := range urls {
		tasks[i], _ = new115BatchTask(fmt.Sprintf("exists-%d", i), i, u, SubmissionPending, len(urls))
	}
	cloud := &batchSubmissionStub{
		download115TestTool: &download115TestTool{reference: Open115Reference{StorageID: 12, AccountID: "account-12"}},
		receipts: []Open115Receipt{
			{State: boolPointer(true), InfoHash: "hash-0", URL: urls[0]},
			{State: boolPointer(false), Code: 10008, Message: "task already exists", InfoHash: "existing-hash-1", URL: urls[1]},
			{State: boolPointer(true), InfoHash: "hash-2", URL: urls[2]},
		},
	}
	batch := &open115Batch{tasks: tasks}
	for _, download := range tasks {
		download.tool = cloud
		download.open115Batch = batch
	}
	if err := batch.submit(tasks[0]); err != nil {
		t.Fatalf("task 0 submit error = %v", err)
	}
	if err := batch.submit(tasks[1]); err == nil {
		t.Fatal("task 1 rejected item should return error")
	}
	if err := batch.submit(tasks[2]); err != nil {
		t.Fatalf("task 2 submit error = %v", err)
	}
	if tasks[1].Open115SubmissionState() != SubmissionFailed {
		t.Fatalf("rejected task state = %s, want %s", tasks[1].Open115SubmissionState(), SubmissionFailed)
	}
	if !batch.transferSafe {
		t.Fatal("single-item state:false rejection with info_hash poisoned batch.transferSafe")
	}
}

func TestOpen115BatchLastTerminalRechecksTransfer(t *testing.T) {
	for _, state := range []tache.State{tache.StateFailed, tache.StateCanceled} {
		tasks, cloud := dispatchFixture(2)
		for _, member := range tasks {
			member.TempDir = "/shared"
			if err := member.set115Submission(SubmissionAccepted, member.GetID(), cloud.reference); err != nil {
				t.Fatal(err)
			}
		}
		first, last := tasks[0], tasks[1]
		batch := first.open115Batch
		batch.transferSafe = true
		batch.persistTransferState = func(string) error { return nil }
		var transferred []string
		batch.transfer = func(member *DownloadTask) error {
			if member.Ctx().Err() != nil {
				t.Fatal("canceled context")
			}
			transferred = append(transferred, member.GetID())
			return nil
		}
		if err := first.Transfer(); err != nil {
			t.Fatal(err)
		}
		first.SetState(tache.StateSucceeded)
		last.SetState(tache.StateErrored)
		if len(transferred) != 0 {
			t.Fatal("transferred during retry")
		}
		if state == tache.StateCanceled {
			ctx, cancel := context.WithCancel(context.Background())
			last.SetCtx(ctx)
			last.SetCancelFunc(cancel)
			last.Cancel()
			if !slices.Equal(transferred, []string{first.GetID()}) {
				t.Errorf("queued cancellation still waiting for a worker: %v", transferred)
			}
		}
		last.SetState(state)
		last.SetState(state)
		if !slices.Equal(transferred, []string{first.GetID()}) {
			t.Errorf("last state=%v transferred=%v", state, transferred)
		}
	}
}

func TestOpen115BatchAllFailedDoesNotTransfer(t *testing.T) {
	tasks, cloud := dispatchFixture(2)
	batch := tasks[0].open115Batch
	batch.transferSafe = true
	batch.transfer = func(*DownloadTask) error { t.Fatal("no successful member"); return nil }
	batch.persistTransferState = func(string) error { t.Fatal("unexpected transfer"); return nil }
	for _, member := range tasks {
		member.TempDir = "/shared"
		if err := member.set115Submission(SubmissionAccepted, member.GetID(), cloud.reference); err != nil {
			t.Fatal(err)
		}
		member.SetState(tache.StateFailed)
	}
}

func TestOpen115BatchTransferUnblockedByFailedMember(t *testing.T) {
	first, _ := new115BatchTask("failed-member-0", 0, "magnet:first", SubmissionAccepted, 2)
	second, _ := new115BatchTask("failed-member-1", 1, "magnet:second", SubmissionAccepted, 2)
	ref := Open115Reference{StorageID: 12, AccountID: "account-12"}
	_ = first.set115Submission(SubmissionAccepted, "h0", ref)
	_ = second.set115Submission(SubmissionAccepted, "h1", ref)
	first.SetState(tache.StateFailed)

	transferCalls := 0
	batch := &open115Batch{
		tasks:                []*DownloadTask{first, second},
		transferSafe:         true,
		persistTransferState: func(string) error { return nil },
		transfer:             func(*DownloadTask) error { transferCalls++; return nil },
	}
	first.open115Batch, second.open115Batch = batch, batch
	if err := batch.transferCompleted(second); err != nil {
		t.Fatalf("transferCompleted() error = %v", err)
	}
	if transferCalls != 1 {
		t.Fatalf("transferCalls = %d, want 1 (failed sibling must not block transfer)", transferCalls)
	}
}

func TestOpen115BatchRetryWithUpdatesBatchTaskPointer(t *testing.T) {
	first, _ := new115BatchTask("retry-ptr-0", 0, "magnet:first", SubmissionAccepted, 2)
	second, _ := new115BatchTask("retry-ptr-1", 1, "magnet:second", SubmissionAccepted, 2)
	ref := Open115Reference{StorageID: 12, AccountID: "account-12"}
	_ = first.set115Submission(SubmissionAccepted, "h0", ref)
	_ = second.set115Submission(SubmissionAccepted, "h1", ref)
	first.SetState(tache.StateFailed)

	transferCalls := 0
	batch := &open115Batch{
		tasks:                []*DownloadTask{first, second},
		transferSafe:         true,
		persistTransferState: func(string) error { return nil },
		transfer:             func(*DownloadTask) error { transferCalls++; return nil },
	}
	first.open115Batch, second.open115Batch = batch, batch

	var retried *DownloadTask
	if err := first.RetryWith(func(next *DownloadTask) { retried = next }); err != nil {
		t.Fatalf("RetryWith() error = %v", err)
	}
	if retried == nil || batch.tasks[0] != retried {
		t.Fatalf("batch.tasks[0] was not updated to retried task: got=%p want=%p", batch.tasks[0], retried)
	}
	// Second finishes while retried first is still pending -> transfer must wait.
	if err := batch.transferCompleted(second); err != nil {
		t.Fatalf("transferCompleted(second) error = %v", err)
	}
	if transferCalls != 0 {
		t.Fatalf("transfer ran before retried task completed: calls=%d", transferCalls)
	}
	// Retried first finishes -> transfer runs once.
	if err := batch.transferCompleted(retried); err != nil {
		t.Fatalf("transferCompleted(retried) error = %v", err)
	}
	if transferCalls != 1 {
		t.Fatalf("transferCalls = %d, want 1", transferCalls)
	}
}

func TestRestore115BatchWithSoftDeletedMemberAllowsTransfer(t *testing.T) {
	first, _ := new115BatchTask("softdel-0", 0, "magnet:first", SubmissionAccepted, 3)
	third, _ := new115BatchTask("softdel-2", 2, "magnet:third", SubmissionAccepted, 3)
	ref := Open115Reference{StorageID: 12, AccountID: "account-12"}
	_ = first.set115Submission(SubmissionAccepted, "h0", ref)
	_ = third.set115Submission(SubmissionAccepted, "h2", ref)

	// Member 1 was soft-deleted before restart; only 2 of 3 members survive.
	if err := restore115Batches([]*DownloadTask{first, third}); err != nil {
		t.Fatalf("restore115Batches() error = %v", err)
	}
	batch := first.open115Batch
	if !batch.transferSafe {
		t.Fatal("surviving finalized batch members were locked out of transfer after partial soft-delete")
	}
	transferCalls := 0
	batch.persistTransferState = func(string) error { return nil }
	batch.transfer = func(*DownloadTask) error { transferCalls++; return nil }
	if err := batch.transferCompleted(first); err != nil {
		t.Fatalf("transferCompleted(first) error = %v", err)
	}
	if transferCalls != 0 {
		t.Fatalf("transfer ran prematurely: calls=%d", transferCalls)
	}
	if err := batch.transferCompleted(third); err != nil {
		t.Fatalf("transferCompleted(third) error = %v", err)
	}
	if transferCalls != 1 {
		t.Fatalf("transferCalls = %d, want 1", transferCalls)
	}
}

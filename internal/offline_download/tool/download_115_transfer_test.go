package tool

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"sync"
	"testing"

	open115 "github.com/OpenListTeam/OpenList/v4/drivers/115_open"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/tache"
)

type transfer115Fixture struct {
	open115.Open115
	files   map[string][]model.Obj
	removed []string
}

func (storage *transfer115Fixture) Config() driver.Config {
	return driver.Config{Name: "115 transfer fixture"}
}

func (storage *transfer115Fixture) Init(context.Context) error { return nil }
func (storage *transfer115Fixture) Drop(context.Context) error { return nil }
func (storage *transfer115Fixture) WithOfflineAccount(ctx context.Context, account string, run func() error) error {
	if account != "dispatch" || ctx.Err() != nil {
		return errors.New("wrong account or canceled context")
	}
	return run()
}

func (storage *transfer115Fixture) Get(_ context.Context, name string) (model.Obj, error) {
	if name == "/shared" {
		return &model.Object{ID: "shared", Name: "shared", IsFolder: true}, nil
	}
	for _, object := range storage.files[path.Base(path.Dir(name))] {
		if object.GetName() == path.Base(name) {
			return object, nil
		}
	}
	return nil, errors.New("unexpected object")
}

func (storage *transfer115Fixture) List(_ context.Context, dir model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	return slices.Clone(storage.files[dir.GetID()]), nil
}

func (storage *transfer115Fixture) Remove(_ context.Context, object model.Obj) error {
	storage.removed = append(storage.removed, object.GetID())
	return nil
}

func TestOpen115BatchFreshRecursiveRetry(t *testing.T) {
	_, owner := setupDownloadManagerDB(t)
	op.RegisterDriver(func() driver.Driver { return &transfer115Fixture{} })
	ctx := context.Background()
	for _, mount := range []string{"/batch-src", "/batch-dst"} {
		id, err := op.CreateStorage(ctx, model.Storage{MountPath: mount, Driver: "115 transfer fixture", Addition: "{}", CacheExpiration: 10})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := op.DeleteStorageById(ctx, id); err != nil {
				t.Error(err)
			}
		})
	}
	source, err := op.GetStorageByMountPath("/batch-src")
	if err != nil {
		t.Fatal(err)
	}
	storage := source.(*transfer115Fixture)
	file := func(name string) model.Obj { return &model.Object{ID: name, Name: name, Size: 1} }
	storage.files = map[string][]model.Obj{
		"shared": {&model.Object{ID: "show", Name: "show", IsFolder: true}, file("unrelated")},
		"show":   {file("one")},
	}
	for _, name := range []string{"/shared", "/shared/show"} {
		if _, err := op.List(ctx, source, name, model.ListArgs{SkipHook: true}); err != nil {
			t.Fatal(err)
		}
	}
	storage.files["show"] = append(storage.files["show"], file("two"))
	storage.files["shared"] = append(storage.files["shared"], file("early"))
	previous := TransferTaskManager
	defer func() { TransferTaskManager = previous }()
	TransferTaskManager = tache.NewManager[*TransferTask](tache.WithRunning(false))
	tasks, cloud := dispatchFixture(3)
	cloud.reference.StorageID = storage.ID
	for index, member := range tasks {
		member.Creator = owner
		member.SetCtx(ctx)
		member.open115.CreatorID = owner.ID
		member.open115Store = nil
		createManager115Record(t, *member.open115)
		member.TempDir, member.DstDirPath = "/batch-src/shared", "/batch-dst"
		member.cloudName = []string{"show", "early", "late"}[index]
		member.TotalBytes = []int64{2, 1, 1}[index]
		if err := member.set115Submission(SubmissionAccepted, fmt.Sprint(index), cloud.reference); err != nil {
			t.Fatal(err)
		}
	}
	tasks[0].open115Batch.transferSafe = true
	tasks[0].cloudFileID = "show"
	tasks[1].cloudFileID = "early"
	tasks[2].SetState(tache.StateFailed)
	for _, member := range tasks[:2] {
		if err := member.Transfer(); err != nil {
			t.Fatal(err)
		}
		member.SetState(tache.StateSucceeded)
	}
	check := func(want ...string) {
		t.Helper()
		var got []string
		for _, item := range TransferTaskManager.GetAll() {
			if item.SrcStorage != source || item.Creator.ID != owner.ID {
				t.Fatal("source or owner changed")
			}
			got = append(got, item.SrcActualPath)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("enqueued files=%v want=%v", got, want)
		}
	}
	check("/shared/early", "/shared/show/one", "/shared/show/two")
	if err := tasks[2].RetryWith(func(next *DownloadTask) { tasks[2] = next }); err != nil {
		t.Fatal(err)
	}
	manager, err := NewDownloadTaskManager(1, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	late, ok := manager.GetByID(tasks[2].GetID())
	if !ok || late.GetState() != tache.StatePending {
		t.Fatal("late retry was blocked by prior completion")
	}
	late.cloudFileID = "late"
	storage.files["shared"] = append(storage.files["shared"], &model.Object{ID: "other", Name: "late", Size: 1})
	if err := late.Transfer(); err == nil {
		t.Fatal("invisible late file reported as transferred")
	}
	check("/shared/early", "/shared/show/one", "/shared/show/two")
	storage.files["shared"][3] = file("late")
	for range 2 {
		if err := late.Transfer(); err != nil {
			t.Fatal(err)
		}
	}
	check("/shared/early", "/shared/late", "/shared/show/one", "/shared/show/two")
	for _, item := range TransferTaskManager.GetAll() {
		if item.SrcActualPath == "/shared/late" {
			storage.files["shared"][3] = &model.Object{ID: "replacement", Name: "late", Size: 1}
			removeObjTemp(item)
		}
	}
	if len(storage.removed) != 0 {
		t.Fatalf("removed replacement: %v", storage.removed)
	}
}

func TestOpen115BatchResumeLastFailure(t *testing.T) {
	tasks, cloud := dispatchFixture(2)
	for _, member := range tasks {
		member.open115Batch = nil
		member.TempDir = "/shared"
		if err := member.set115Submission(SubmissionAccepted, member.GetID(), cloud.reference); err != nil {
			t.Fatal(err)
		}
	}
	tasks[0].SetState(tache.StateSucceeded)
	if err := tasks[0].mark115BatchCloudComplete(); err != nil {
		t.Fatal(err)
	}
	tasks[1].SetState(tache.StateFailed)
	if err := restore115Batches(tasks); err != nil {
		t.Fatal(err)
	}
	batch := tasks[0].open115Batch
	var transfers int
	batch.transfer = func(member *DownloadTask) error {
		if member != tasks[0] {
			return errors.New("selected failed member")
		}
		transfers++
		return nil
	}
	batch.persistTransferState = func(string) error { return nil }
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() { Resume115BatchTransfers(tasks) })
	}
	workers.Wait()
	if transfers != 1 || batch.transferState != "completed" {
		t.Fatalf("transfers=%d state=%s", transfers, batch.transferState)
	}
}

func TestOpen115BatchAmbiguousSourceOwnership(t *testing.T) {
	storage := &transfer115Fixture{files: map[string][]model.Obj{
		"shared": {&model.Object{ID: "episode", Name: "same", Size: 1}},
	}}
	storage.MountPath = "/ambiguous-source"
	tasks, cloud := dispatchFixture(2)
	for _, member := range tasks {
		member.cloudName = "same"
		if err := member.set115Submission(SubmissionAccepted, member.GetID(), cloud.reference); err != nil {
			t.Fatal(err)
		}
	}
	tasks[1].SetState(tache.StateFailed)
	if _, err := tasks[0].open115Batch.collectTransfers(context.Background(), storage, "/shared", tasks[:1]); err == nil {
		t.Fatal("same name with no file ID could select a failed sibling's file")
	}
}

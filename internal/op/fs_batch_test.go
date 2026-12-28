package op

import (
	"context"
	"errors"
	"path"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

type subtreeDriver struct {
	*batchOperationTestDriver
}

func (storage *subtreeDriver) Config() driver.Config                           { return driver.Config{} }
func (storage *subtreeDriver) Rename(context.Context, model.Obj, string) error { return nil }
func (storage *subtreeDriver) List(_ context.Context, dir model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	return []model.Obj{&model.Object{ID: "kept-id", Name: "episode"}}, nil
}

func TestDirectoryMutationClearsOrphanCache(t *testing.T) {
	for _, operation := range []string{"move", "rename", "remove"} {
		t.Run(operation, func(t *testing.T) {
			storage := &subtreeDriver{newBatchOperationTestDriver()}
			storage.storage.MountPath = "/cache-" + operation
			storage.storage.CacheExpiration = 10
			defer Cache.DeleteDirectoryTree(storage, "/")
			ctx := context.Background()
			for _, name := range []string{"/old", "/old/gap/sub", "/older/gap/sub"} {
				storage.objects[name] = &model.Object{ID: name, Name: path.Base(name), IsFolder: true}
			}
			for _, dir := range []string{"/old/gap/sub", "/older/gap/sub"} {
				if _, err := List(ctx, storage, dir, model.ListArgs{SkipHook: true}); err != nil {
					t.Fatal(err)
				}
				Cache.linkCache.SetType(Key(storage, dir+"/episode"), "proxy", &objWithLink{})
			}
			var err error
			switch operation {
			case "move":
				err = Move(ctx, storage, "/old", "/destination")
			case "rename":
				err = Rename(ctx, storage, "/old", "new")
			case "remove":
				err = Remove(ctx, storage, "/old")
			}
			if err != nil {
				t.Fatal(err)
			}
			delete(storage.objects, "/old/gap/sub")
			before := storage.singleRemoveCalls
			if _, ok := Cache.linkCache.GetType(Key(storage, "/old/gap/sub/episode"), "proxy"); ok {
				t.Error("stale link survived")
			}
			if err := Remove(ctx, storage, "/old/gap/sub/episode"); err != nil || storage.singleRemoveCalls != before {
				t.Errorf("old path reached original ID: calls=%d err=%v", storage.singleRemoveCalls-before, err)
			}
			if _, ok := Cache.linkCache.GetType(Key(storage, "/older/gap/sub/episode"), "proxy"); !ok {
				t.Fatal("sibling link evicted")
			}
			if _, err := Get(ctx, storage, "/older/gap/sub/episode"); err != nil {
				t.Fatal("sibling directory evicted")
			}
		})
	}
}

type batchOperationTestDriver struct {
	storage            model.Storage
	objects            map[string]model.Obj
	moveBatchResults   []error
	moveRequestError   error
	removeBatchResults []error
	removeRequestError error
	moveBatchIDs       []string
	removeBatchIDs     []string
	singleMoveCalls    int
	singleRemoveCalls  int
}

type batchOperationSingleProvider struct {
	driver.Driver
	inner *batchOperationTestDriver
}

func (d *batchOperationSingleProvider) Move(ctx context.Context, srcObj, dstDir model.Obj) error {
	return d.inner.Move(ctx, srcObj, dstDir)
}

func (d *batchOperationSingleProvider) Remove(ctx context.Context, obj model.Obj) error {
	return d.inner.Remove(ctx, obj)
}

func (d *batchOperationSingleProvider) Get(ctx context.Context, path string) (model.Obj, error) {
	return d.inner.Get(ctx, path)
}

func (d *batchOperationTestDriver) Config() driver.Config {
	return driver.Config{NoCache: true}
}

func (d *batchOperationTestDriver) GetStorage() *model.Storage {
	return &d.storage
}

func (d *batchOperationTestDriver) SetStorage(storage model.Storage) {
	d.storage = storage
}

func (d *batchOperationTestDriver) GetAddition() driver.Additional {
	return nil
}

func (d *batchOperationTestDriver) Init(context.Context) error {
	return nil
}

func (d *batchOperationTestDriver) Drop(context.Context) error {
	return nil
}

func (d *batchOperationTestDriver) List(context.Context, model.Obj, model.ListArgs) ([]model.Obj, error) {
	return nil, nil
}

func (d *batchOperationTestDriver) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	return nil, nil
}

func (d *batchOperationTestDriver) Get(_ context.Context, path string) (model.Obj, error) {
	object, ok := d.objects[path]
	if !ok {
		return nil, errs.ObjectNotFound
	}
	return object, nil
}

func (d *batchOperationTestDriver) Move(context.Context, model.Obj, model.Obj) error {
	d.singleMoveCalls++
	return nil
}

func (d *batchOperationTestDriver) MoveBatch(_ context.Context, srcObjs []model.Obj, _ model.Obj) ([]error, error) {
	for _, object := range srcObjs {
		d.moveBatchIDs = append(d.moveBatchIDs, object.GetID())
	}
	return d.moveBatchResults, d.moveRequestError
}

func (d *batchOperationTestDriver) Remove(context.Context, model.Obj) error {
	d.singleRemoveCalls++
	return nil
}

func (d *batchOperationTestDriver) RemoveBatch(_ context.Context, objects []model.Obj) ([]error, error) {
	for _, object := range objects {
		d.removeBatchIDs = append(d.removeBatchIDs, object.GetID())
	}
	return d.removeBatchResults, d.removeRequestError
}

func newBatchOperationTestDriver() *batchOperationTestDriver {
	return &batchOperationTestDriver{
		storage: model.Storage{MountPath: "/batch-test"},
		objects: map[string]model.Obj{
			"/destination":   &model.Object{ID: "destination", Name: "destination", IsFolder: true},
			"/source/first":  &model.Object{ID: "first", Name: "first"},
			"/source/second": &model.Object{ID: "second", Name: "second"},
		},
	}
}

func TestMoveBatchMapsPartialResultToDuplicateIDs(t *testing.T) {
	d := newBatchOperationTestDriver()
	d.moveBatchResults = []error{errors.New("mock partial failure"), nil}
	results := MoveBatch(context.Background(), d, []string{"/source/first", "/source/second", "/source/first"}, "/destination", []bool{true, true, true})
	if len(results) != 3 || results[0] == nil || results[1] != nil || results[2] == nil {
		t.Fatalf("MoveBatch() results = %#v, want the duplicate ID to share the first result", results)
	}
	if len(d.moveBatchIDs) != 2 || d.moveBatchIDs[0] != "first" || d.moveBatchIDs[1] != "second" {
		t.Fatalf("MoveBatch() submitted IDs = %#v, want stable deduplicated IDs", d.moveBatchIDs)
	}
}

func TestMoveBatchStopsBeforeSubmittingAfterValidationError(t *testing.T) {
	d := newBatchOperationTestDriver()
	locked := &model.Object{ID: "locked", Name: "locked", Mask: model.NoMove}
	d.objects["/source/locked"] = locked
	results := MoveBatch(context.Background(), d, []string{"/source/locked", "/source/second"}, "/destination", nil)
	if len(results) != 2 || results[0] == nil || results[1] != nil {
		t.Fatalf("MoveBatch() results = %#v, want the first validation error and no later attempt", results)
	}
	if len(d.moveBatchIDs) != 0 || d.singleMoveCalls != 0 {
		t.Fatalf("move calls = (batch %#v, single %d), want no submitted objects", d.moveBatchIDs, d.singleMoveCalls)
	}
}

func TestRemoveBatchStopsBeforeSubmittingAfterValidationError(t *testing.T) {
	d := newBatchOperationTestDriver()
	locked := &model.Object{ID: "locked", Name: "locked", Mask: model.NoRemove}
	d.objects["/source/locked"] = locked
	results := RemoveBatch(context.Background(), d, []string{"/source/locked", "/source/second"})
	if len(results) != 2 || results[0] == nil || results[1] != nil {
		t.Fatalf("RemoveBatch() results = %#v, want the first validation error and no later attempt", results)
	}
	if len(d.removeBatchIDs) != 0 || d.singleRemoveCalls != 0 {
		t.Fatalf("remove calls = (batch %#v, single %d), want no submitted objects", d.removeBatchIDs, d.singleRemoveCalls)
	}
}

func TestBatchOperationsFallBackForDriversWithoutBatchCapabilities(t *testing.T) {
	inner := newBatchOperationTestDriver()
	d := &batchOperationSingleProvider{Driver: inner, inner: inner}
	moveResults := MoveBatch(context.Background(), d, []string{"/source/first", "/source/second"}, "/destination", []bool{true, true})
	if len(moveResults) != 2 || moveResults[0] != nil || moveResults[1] != nil {
		t.Fatalf("MoveBatch() fallback results = %#v, want both single moves to succeed", moveResults)
	}
	removeResults := RemoveBatch(context.Background(), d, []string{"/source/first", "/source/second"})
	if len(removeResults) != 2 || removeResults[0] != nil || removeResults[1] != nil {
		t.Fatalf("RemoveBatch() fallback results = %#v, want both single removes to succeed", removeResults)
	}
	if inner.singleMoveCalls != 2 || inner.singleRemoveCalls != 2 || len(inner.moveBatchIDs) != 0 || len(inner.removeBatchIDs) != 0 {
		t.Fatalf("calls = move %d, remove %d, batch move %#v, batch remove %#v", inner.singleMoveCalls, inner.singleRemoveCalls, inner.moveBatchIDs, inner.removeBatchIDs)
	}
}

func TestMoveBatchDuplicateIDsWithLeadingEmptyOrPriorDuplicates(t *testing.T) {
	t.Run("leading empty shifts preparedMove index", func(t *testing.T) {
		d := newBatchOperationTestDriver()
		d.moveBatchResults = []error{errors.New("first failed"), nil}
		results := MoveBatch(context.Background(), d, []string{"", "/source/first", "/source/second", "/source/first"}, "/destination", []bool{true, true, true, true})
		if len(results) != 4 || results[0] != nil || results[1] == nil || results[2] != nil || results[3] == nil {
			t.Fatalf("MoveBatch() results = %#v, want [nil err nil err]", results)
		}
	})
	t.Run("second unique item duplicated after earlier duplicate", func(t *testing.T) {
		d := newBatchOperationTestDriver()
		d.moveBatchResults = []error{nil, errors.New("second failed")}
		results := MoveBatch(context.Background(), d, []string{"/source/first", "/source/first", "/source/second", "/source/second"}, "/destination", []bool{true, true, true, true})
		if len(results) != 4 || results[0] != nil || results[1] != nil || results[2] == nil || results[3] == nil {
			t.Fatalf("MoveBatch() results = %#v, want [nil nil err err]", results)
		}
	})
	t.Run("request error propagates to shifted duplicates", func(t *testing.T) {
		d := newBatchOperationTestDriver()
		d.moveRequestError = errors.New("request failed")
		results := MoveBatch(context.Background(), d, []string{"", "/source/first", "/source/first"}, "/destination", []bool{true, true, true})
		if len(results) != 3 || results[0] != nil || results[1] == nil || results[2] == nil {
			t.Fatalf("MoveBatch() results = %#v, want [nil err err]", results)
		}
	})
}

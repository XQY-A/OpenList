package handles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	open115 "github.com/OpenListTeam/OpenList/v4/drivers/115_open"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/fs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/offline_download/tool"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/server/common"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type request115Storage struct {
	open115.Open115
	gets, childGets, lists, moves, removes int
	sourceGets, sourceParents, sourceLists int
	sourceEntries                          []model.Obj
	sourceErr                              error
	submitted                              []string
	urls                                   []string
	results                                []error
	entries                                []model.Obj
	readErr                                error
	ordinary                               atomic.Bool
}

func (storage *request115Storage) Config() driver.Config {
	if storage.ID == 0 || storage.ordinary.Load() {
		return driver.Config{Name: "request test storage"}
	}
	return storage.Open115.Config()
}

func (storage *request115Storage) Init(context.Context) error { return nil }
func (storage *request115Storage) Drop(context.Context) error { return nil }
func (storage *request115Storage) Get(_ context.Context, name string) (model.Obj, error) {
	if name == "/dst" || name == "/src" {
		storage.gets++
		if name == "/src" {
			storage.sourceParents++
		}
		return &model.Object{ID: name, Name: path.Base(name), IsFolder: true}, nil
	}
	if strings.HasPrefix(name, "/dst/") || name == "/src/renamed" {
		storage.childGets++
		if storage.readErr != nil {
			return nil, storage.readErr
		}
		return nil, errs.ObjectNotFound
	}
	storage.sourceGets++
	return &model.Object{ID: name, Name: path.Base(name)}, nil
}

func (storage *request115Storage) List(_ context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	if !args.Refresh {
		return nil, errors.New("expected fresh conflict check")
	}
	if dir.GetID() == "/src" {
		storage.sourceLists++
		return slices.Clone(storage.sourceEntries), storage.sourceErr
	}
	storage.lists++
	return slices.Clone(storage.entries), storage.readErr
}

func (storage *request115Storage) PutURL(_ context.Context, _ model.Obj, _, uri string) error {
	storage.urls = append(storage.urls, uri)
	return nil
}

func (storage *request115Storage) MoveBatch(_ context.Context, objects []model.Obj, _ model.Obj) ([]error, error) {
	storage.moves++
	for _, entry := range objects {
		storage.submitted = append(storage.submitted, entry.GetID())
	}
	if storage.results == nil {
		return make([]error, len(objects)), nil
	}
	return storage.results, nil
}

func (storage *request115Storage) RemoveBatch(_ context.Context, objects []model.Obj) ([]error, error) {
	storage.removes++
	for _, entry := range objects {
		storage.submitted = append(storage.submitted, entry.GetID())
	}
	if storage.results == nil {
		return make([]error, len(objects)), nil
	}
	return storage.results, nil
}

func (storage *request115Storage) Copy(context.Context, model.Obj, model.Obj) error {
	storage.moves++
	return nil
}

func (storage *request115Storage) Rename(context.Context, model.Obj, string) (model.Obj, error) {
	storage.moves++
	return nil, nil
}

func (storage *request115Storage) Move(context.Context, model.Obj, model.Obj) error {
	storage.moves++
	return nil
}

func setup115Requests(t *testing.T) (*request115Storage, *model.User) {
	t.Helper()
	previous := conf.Conf
	conf.Conf = conf.DefaultConfig(t.TempDir())
	t.Cleanup(func() { conf.Conf = previous })
	setup115AddDownload(t, &settingsTool{name: tool.Open115Name})
	op.RegisterDriver(func() driver.Driver { return &request115Storage{} })
	mount := "/request-" + uuid.NewString()
	id, err := op.CreateStorage(context.Background(), model.Storage{Driver: "request test storage", MountPath: mount, Addition: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.DeleteStorageById(context.Background(), id); err != nil {
			t.Error(err)
		}
	})
	storage, err := op.GetStorageByMountPath(mount)
	if err != nil {
		t.Fatal(err)
	}
	return storage.(*request115Storage), &model.User{ID: 42, BasePath: mount, Permission: 255, Role: model.GENERAL}
}

func Test115NativePutURL(t *testing.T) {
	storage, user := setup115Requests(t)
	urls := []string{"https://fixtures.invalid/first", "https://fixtures.invalid/second"}
	response := requestAddDownload(t, user, AddOfflineDownloadReq{Path: "/dst", Tool: "SimpleHttp", Urls: urls})
	if response.Code != 200 || !slices.Equal(storage.urls, urls) || len(tool.DownloadTaskManager.GetAll()) != 0 {
		t.Fatalf("code=%d urls=%v", response.Code, storage.urls)
	}
}

func Test115RequestCounts(t *testing.T) {
	storage, user := setup115Requests(t)
	var links, names []string
	for index := range 30 {
		links = append(links, fmt.Sprintf("magnet:?xt=urn:btih:%040x", index+1))
		names = append(names, fmt.Sprintf("file-%d", index))
		storage.sourceEntries = append(storage.sourceEntries, &model.Object{ID: fmt.Sprintf("id-%d", index), Name: names[index]})
	}
	response := requestAddDownload(t, user, AddOfflineDownloadReq{Path: "/dst", Tool: tool.Open115Name, Urls: links})
	var data struct {
		Tasks   []TaskInfo
		Results []addOfflineDownloadResult
	}
	if err := json.Unmarshal(response.Data, &data); err != nil {
		t.Fatal(err)
	}
	if response.Code != 200 || len(data.Tasks) != 30 || len(data.Results) != 30 || storage.gets != 1 {
		t.Errorf("code=%d tasks=%d results=%d directory reads=%d", response.Code, len(data.Tasks), len(data.Results), storage.gets)
	}
	for index, item := range data.Tasks {
		if item.SubmissionState != tool.SubmissionPending || item.InfoHash != "" || item.ID != data.Results[index].TaskID {
			t.Fatalf("invalid queued task %+v", item)
		}
	}
	slices.Reverse(storage.sourceEntries)
	storage.gets = 0
	recorder := invokeHandler(t, user, MoveCopyReq{SrcDir: "/src", DstDir: "/dst", Names: names}, FsMove)
	if storage.gets != 2 || storage.childGets != 0 || storage.lists != 1 || storage.moves != 1 || !strings.Contains(recorder.Body.String(), `"code":200`) {
		t.Fatalf("child gets=%d lists=%d writes=%d response=%s", storage.childGets, storage.lists, storage.moves, recorder.Body)
	}
	check := func(operation string) {
		t.Helper()
		t.Logf("%s parent Get=%d source List=%d source file Get=%d dst List=%d dst child Get=%d writes=%d", operation, storage.gets, storage.sourceLists, storage.sourceGets, storage.lists, storage.childGets, storage.moves+storage.removes)
		if storage.sourceGets != 0 || storage.sourceParents != 1 || storage.sourceLists != 1 || len(storage.submitted) != 30 {
			t.Errorf("%s per-file reads=%d parent reads=%d lists=%d submitted=%d", operation, storage.sourceGets, storage.sourceParents, storage.sourceLists, len(storage.submitted))
			return
		}
		for index, id := range storage.submitted {
			if id != fmt.Sprintf("id-%d", index) {
				t.Fatalf("%s index=%d id=%q", operation, index, id)
			}
		}
	}
	check("move")
	op.Cache.DeleteDirectoryTree(storage, "/")
	storage.gets, storage.sourceParents, storage.sourceLists, storage.sourceGets, storage.lists, storage.moves = 0, 0, 0, 0, 0, 0
	storage.submitted = nil
	recorder = invokeHandler(t, user, RemoveReq{Dir: "/src", Names: names}, FsRemove)
	if storage.gets != 1 || storage.removes != 1 || !strings.Contains(recorder.Body.String(), `"code":200`) {
		t.Fatalf("removes=%d response=%s", storage.removes, recorder.Body)
	}
	check("remove")
}

func Test115RequestSourceValidation(t *testing.T) {
	storage, user := setup115Requests(t)
	first := &model.Object{ID: "1", Name: "first"}
	second := &model.Object{ID: "2", Name: "second"}
	names := []string{"first", "second"}
	move := MoveCopyReq{SrcDir: "/src", DstDir: "/dst", Names: names, Overwrite: true}
	remove := RemoveReq{Dir: "/src", Names: names}
	check := func() {
		t.Helper()
		for _, recorder := range []string{invokeHandler(t, user, move, FsMove).Body.String(), invokeHandler(t, user, remove, FsRemove).Body.String()} {
			if strings.Contains(recorder, `"code":200`) || storage.moves+storage.removes != 0 {
				t.Errorf("invalid source wrote %d times: %s", storage.moves+storage.removes, recorder)
			}
		}
	}
	storage.sourceErr = errors.New("partial listing")
	storage.sourceEntries = []model.Obj{first, second}
	check()
	storage.sourceErr = nil
	storage.sourceEntries = []model.Obj{first, second, &model.Object{ID: "3", Name: "second"}}
	check()
	storage.sourceEntries = []model.Obj{first, &model.Object{ID: "2", Name: "second", Mask: model.NoMove | model.NoRemove}}
	check()
	storage.sourceEntries = []model.Obj{first}
	if recorder := invokeHandler(t, user, move, FsMove); storage.moves != 0 || !strings.Contains(recorder.Body.String(), `"code":500`) {
		t.Errorf("missing source moved: %s", recorder.Body)
	}
	storage.sourceEntries = []model.Obj{first, second}
	id, err := op.CreateStorage(context.Background(), model.Storage{Driver: "request test storage", MountPath: user.BasePath + "/src/second/nested", Addition: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	defer op.DeleteStorageById(context.Background(), id)
	check()
	direct, err := op.CreateStorage(context.Background(), model.Storage{Driver: "request test storage", MountPath: user.BasePath + "/src/second", Addition: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	defer op.DeleteStorageById(context.Background(), direct)
	check()
}

func Test115RequestPartialTaskIDs(t *testing.T) {
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	created := &fs.FileTransferTask{}
	created.Base.SetID("queued-id")
	outcome := newMutationOutcome(4)
	outcome.record(0, created, nil)
	outcome.record(1, nil, &errs.BatchStopped{Err: errs.PermissionDenied})
	outcome.record(2, nil, nil)
	if !outcome.respondError(ctx) {
		t.Fatal("expected partial response")
	}
	var response common.Resp[struct {
		Tasks   []TaskInfo
		Results []mutationResult
	}]
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	data := response.Data
	if response.Code != 500 || len(data.Tasks) != 1 || data.Tasks[0].ID != "queued-id" || len(data.Results) != 4 ||
		data.Results[0].TaskID != "queued-id" || data.Results[1].Status != "failed" || data.Results[2].Status != "not_sent" || data.Results[3].Status != "not_sent" {
		t.Fatalf("partial task response: %s", recorder.Body)
	}
}

func Test115RequestConflictAndLookupFailure(t *testing.T) {
	storage, user := setup115Requests(t)
	req := MoveCopyReq{SrcDir: "/src", DstDir: "/dst", Names: []string{"one", "two"}}
	check := func(handler gin.HandlerFunc, body any, code int) {
		t.Helper()
		recorder := invokeHandler(t, user, body, handler)
		if !strings.Contains(recorder.Body.String(), fmt.Sprintf(`"code":%d`, code)) || storage.moves != 0 {
			t.Errorf("writes=%d response=%s", storage.moves, recorder.Body)
		}
	}
	storage.entries = []model.Obj{&model.Object{ID: "hidden", Name: "one", Mask: model.NoWrite}}
	check(FsMove, req, 403)
	storage.entries = nil
	id, err := op.CreateStorage(context.Background(), model.Storage{Driver: "request test storage", MountPath: user.BasePath + "/dst/one/nested", Addition: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	defer op.DeleteStorageById(context.Background(), id)
	check(FsMove, req, 403)
	req.Names = []string{"three", "four"}
	storage.readErr = errors.New("query failed")
	check(FsMove, req, 500)
	storage.ordinary.Store(true)
	check(FsMove, req, 500)
	check(FsCopy, req, 500)
	check(FsRename, RenameReq{Path: "/src/one", Name: "renamed"}, 500)
	if storage.childGets != 3 {
		t.Errorf("ordinary lookups=%d", storage.childGets)
	}
}

type request115Failure string

func (failure request115Failure) Error() string       { return "fixture failure" }
func (failure request115Failure) BatchStatus() string { return string(failure) }

func Test115RequestPartialOutcomes(t *testing.T) {
	storage, user := setup115Requests(t)
	storage.results = []error{nil, request115Failure("failed"), request115Failure("unknown"), request115Failure("not_sent"), nil}
	names := []string{"one", "two", "three", "four", "five"}
	for _, name := range names {
		storage.sourceEntries = append(storage.sourceEntries, &model.Object{ID: name, Name: name})
	}
	for _, recorder := range []string{
		invokeHandler(t, user, MoveCopyReq{SrcDir: "/src", DstDir: "/dst", Names: names, Overwrite: true}, FsMove).Body.String(),
		invokeHandler(t, user, RemoveReq{Dir: "/src", Names: names}, FsRemove).Body.String(),
	} {
		var response common.Resp[struct {
			Tasks   []TaskInfo
			Results []struct {
				Index         int
				Status, Error string
			}
		}]
		if err := json.Unmarshal([]byte(recorder), &response); err != nil {
			t.Fatal(err)
		}
		if response.Code != 500 || response.Data.Tasks == nil || len(response.Data.Results) != 5 {
			t.Errorf("missing partial outcomes: %s", recorder)
			continue
		}
		for index, want := range []string{"success", "failed", "unknown", "not_sent", "success"} {
			item := response.Data.Results[index]
			if item.Index != index || item.Status != want || (want != "success" && item.Error == "") {
				t.Errorf("index=%d got=%+v", index, item)
			}
		}
	}
	if storage.moves != 1 || storage.removes != 1 {
		t.Fatal("expected one move and one remove")
	}
}

package handles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/offline_download/tool"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
	"github.com/OpenListTeam/OpenList/v4/server/common"
	"github.com/OpenListTeam/tache"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Other tests in this package replace the global db with short-lived in-memory
// SQLite databases. Keep one schema-backed database open for the 115 handler
// fixtures so they never query a dropped in-memory schema.
var handles115TestDB *gorm.DB

func activate115TestDB(t *testing.T) {
	t.Helper()
	if handles115TestDB == nil {
		database, err := gorm.Open(sqlite.Open("file:openlist-handles-115?mode=memory&cache=shared"), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		sqlDB, err := database.DB()
		if err != nil {
			t.Fatal(err)
		}
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(1)
		handles115TestDB = database
	}
	if db.GetDb() != handles115TestDB {
		db.Init(handles115TestDB)
	}
}

func setup115AddDownload(t *testing.T, downloadTool tool.Tool) (string, *tache.Manager[*tool.DownloadTask]) {
	t.Helper()
	activate115TestDB(t)
	addition, err := json.Marshal(map[string]string{"root_folder_path": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	mount := "/offline-add-" + uuid.NewString()
	storageID, err := op.CreateStorage(context.Background(), model.Storage{
		Driver: "Local", MountPath: mount, Addition: string(addition),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.DeleteStorageById(context.Background(), storageID); err != nil {
			t.Errorf("delete fixture storage: %v", err)
		}
	})
	previousTool, existed := tool.Tools[downloadTool.Name()]
	tool.Tools[downloadTool.Name()] = downloadTool
	t.Cleanup(func() {
		if existed {
			tool.Tools[downloadTool.Name()] = previousTool
		} else {
			delete(tool.Tools, downloadTool.Name())
		}
	})
	previousManager := tool.DownloadTaskManager
	manager := tache.NewManager[*tool.DownloadTask](tache.WithRunning(false), tache.WithWorks(0))
	tool.DownloadTaskManager = manager
	t.Cleanup(func() {
		for _, download := range manager.GetAll() {
			if err := db.GetDb().Where("task_id = ?", download.GetID()).Delete(&model.OfflineDownload115Task{}).Error; err != nil {
				t.Errorf("delete fixture task: %v", err)
			}
		}
		tool.DownloadTaskManager = previousManager
	})
	return mount, manager
}

func requestAddDownload(t *testing.T, user *model.User, req AddOfflineDownloadReq) common.Resp[json.RawMessage] {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	ctx, engine := gin.CreateTestContext(response)
	engine.ContextWithFallback = true
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/fs/add_offline_download", strings.NewReader(string(body)))
	ctx.Request.Header.Set("Content-Type", "application/json")
	ctx.Request = ctx.Request.WithContext(context.WithValue(ctx.Request.Context(), conf.UserKey, user))
	AddOfflineDownload(ctx)
	if response.Code != http.StatusOK {
		t.Fatalf("HTTP code = %d, response = %s", response.Code, response.Body)
	}
	var result common.Resp[json.RawMessage]
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func fail115TaskCreation(t *testing.T, shouldFail func(string) bool, failure error) *int {
	t.Helper()
	name := "test:115-create-" + uuid.NewString()
	callbacks := db.GetDb().Callback().Create()
	attempts := new(int)
	if err := callbacks.Before("gorm:create").Register(name, func(tx *gorm.DB) {
		record, ok := tx.Statement.Dest.(*model.OfflineDownload115Task)
		if !ok {
			return
		}
		(*attempts)++
		var snapshot struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal([]byte(record.Snapshot), &snapshot); err != nil {
			t.Errorf("decode created snapshot: %v", err)
			tx.AddError(err)
			return
		}
		if shouldFail(snapshot.URL) {
			tx.AddError(failure)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := callbacks.Remove(name); err != nil {
			t.Errorf("remove create callback: %v", err)
		}
	})
	return attempts
}

func Test115AddDownloadBatchResults(t *testing.T) {
	for _, test := range []struct {
		name     string
		urls     []string
		failURL  string
		code     int
		created  int
		attempts int
	}{
		{
			name: "all accepted locally", urls: []string{" magnet:?xt=urn:btih:first ", "magnet:?xt=urn:btih:second"},
			code: 200, created: 2, attempts: 2,
		},
		{
			name:    "partial success continues past failed insert",
			urls:    []string{"magnet:?xt=urn:btih:first", " \t ", "magnet:?xt=urn:btih:fail", "magnet:?xt=urn:btih:last"},
			failURL: "magnet:?xt=urn:btih:fail", code: 200, created: 2, attempts: 3,
		},
		{
			name: "all inserts fail", urls: []string{"magnet:?xt=urn:btih:fail", "magnet:?xt=urn:btih:fail"},
			failURL: "magnet:?xt=urn:btih:fail", code: 500, attempts: 2,
		},
		{name: "all blank", urls: []string{"", " \t\n"}, code: 400},
		{name: "empty array", urls: []string{}, code: 400},
	} {
		t.Run(test.name, func(t *testing.T) {
			mount, manager := setup115AddDownload(t, &settingsTool{name: tool.Open115Name})
			previousPrivacy := conf.PrivacyReg
			conf.PrivacyReg = []*regexp.Regexp{regexp.MustCompile(`access_token=[^ &]+`)}
			t.Cleanup(func() { conf.PrivacyReg = previousPrivacy })
			attempts := fail115TaskCreation(t, func(url string) bool { return url == test.failURL }, errors.New("insert failed: access_token=fixture-secret"))
			owner := &model.User{ID: 101, Username: "batch owner", Role: model.GENERAL, Permission: 1 << 2, BasePath: "/"}
			result := requestAddDownload(t, owner, AddOfflineDownloadReq{
				Urls: test.urls, Path: mount, Tool: tool.Open115Name, DeletePolicy: string(tool.DeleteNever),
			})
			if result.Code != test.code {
				t.Fatalf("response = %#v, want code %d", result, test.code)
			}
			if strings.Contains(string(result.Data), "fixture-secret") || strings.Contains(result.Message, "fixture-secret") {
				t.Fatal("private error details leaked into the response")
			}
			var data struct {
				Tasks   []map[string]json.RawMessage `json:"tasks"`
				Results []map[string]json.RawMessage `json:"results"`
			}
			if err := json.Unmarshal(result.Data, &data); err != nil {
				t.Fatal(err)
			}
			if data.Tasks == nil || data.Results == nil || len(data.Tasks) != test.created || len(data.Results) != len(test.urls) {
				t.Fatalf("unexpected batch data: %s", result.Data)
			}
			if *attempts != test.attempts || len(manager.GetAll()) != test.created {
				t.Fatalf("insert attempts = %d, manager tasks = %d; want %d and %d", *attempts, len(manager.GetAll()), test.attempts, test.created)
			}
			infos := make(map[string]map[string]json.RawMessage, len(data.Tasks))
			for _, info := range data.Tasks {
				assert115TaskInfo(t, info, tool.SubmissionPending, "")
				var id string
				if err := json.Unmarshal(info["id"], &id); err != nil {
					t.Fatal(err)
				}
				infos[id] = info
			}
			for index, item := range data.Results {
				var gotIndex int
				if err := json.Unmarshal(item["index"], &gotIndex); err != nil || gotIndex != index {
					t.Fatalf("result index = %s, want %d", item["index"], index)
				}
				trimmedURL := strings.TrimSpace(test.urls[index])
				_, failed := item["error"]
				if trimmedURL == "" || trimmedURL == test.failURL {
					if !failed || len(item["task_id"]) != 0 {
						t.Errorf("failed result = %v", item)
					}
					continue
				}
				var id string
				if err := json.Unmarshal(item["task_id"], &id); err != nil || id == "" || failed {
					t.Fatalf("successful result = %v", item)
				}
				download, exists := manager.GetByID(id)
				if !exists || download.Url != trimmedURL || download.GetCreator() == nil || download.GetCreator().ID != owner.ID || infos[id] == nil {
					t.Fatalf("result %d is not associated with the created task %s", index, id)
				}
				record, err := db.GetOfflineDownload115Task(id)
				if err != nil || record.SubmissionState != tool.SubmissionPending || record.InfoHash != "" {
					t.Fatalf("durable task = %#v, error = %v", record, err)
				}
			}
		})
	}
}

type addOfflineBatch115Tool struct {
	settingsTool
	mu           sync.Mutex
	preparedPath string
	urls         []string
	batchCalls   atomic.Int32
	lookups      atomic.Int32
	submitted    chan struct{}
	submitOnce   sync.Once
	hashForURL   func(string) string
}

type addOfflineBatchDrainTool struct {
	settingsTool
	drained chan struct{}
}

func (f *addOfflineBatchDrainTool) Run(*tool.DownloadTask) error {
	close(f.drained)
	return errors.New("offline batch test queue drained")
}

func (f *addOfflineBatch115Tool) Prepare(ctx context.Context, path string) (*tool.Open115Submission, error) {
	storage, actualPath, err := op.GetStorageAndActualPath(path)
	if err != nil {
		return nil, err
	}
	if err := op.MakeDir(ctx, storage, actualPath); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.preparedPath = path
	f.mu.Unlock()
	reference := tool.Open115Reference{StorageID: 99115, AccountID: "same-account"}
	return &tool.Open115Submission{
		Reference: reference,
		Submit: func(context.Context, string) (string, error) {
			return "", errors.New("single task submission was used for a batch")
		},
		SubmitBatch: func(_ context.Context, urls []string) ([]tool.Open115Receipt, error) {
			f.batchCalls.Add(1)
			f.mu.Lock()
			f.urls = append([]string(nil), urls...)
			f.mu.Unlock()
			f.submitOnce.Do(func() { close(f.submitted) })
			receipts := make([]tool.Open115Receipt, 0, len(urls))
			for index := len(urls) - 1; index >= 0; index-- {
				accepted := true
				hash := "batch-hash-" + urls[index][len(urls[index])-2:]
				if f.hashForURL != nil {
					hash = f.hashForURL(urls[index])
				}
				receipts = append(receipts, tool.Open115Receipt{
					State: &accepted, InfoHash: hash, URL: urls[index],
				})
			}
			return receipts, nil
		},
	}, nil
}

func (f *addOfflineBatch115Tool) ValidateReference(tool.Open115Reference) error { return nil }
func (f *addOfflineBatch115Tool) Delete(context.Context, tool.Open115Reference, bool) error {
	return nil
}
func (f *addOfflineBatch115Tool) Lookup(context.Context, tool.Open115Reference) (*tool.Open115TaskStatus, error) {
	f.lookups.Add(1)
	return &tool.Open115TaskStatus{
		Status: tool.Status{Progress: 10, Status: "running"}, State: 1,
	}, nil
}

func Test115AddDownloadBatchUsesOneMapped115Submission(t *testing.T) {
	cloud := &addOfflineBatch115Tool{
		settingsTool: settingsTool{name: tool.Open115Name}, submitted: make(chan struct{}),
	}
	mount, manager := setup115AddDownload(t, cloud)
	previousTempDir := setting.GetStr(conf.Pan115OpenTempDir)
	if err := op.SaveSettingItems([]model.SettingItem{{
		Key: conf.Pan115OpenTempDir, Value: mount, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
	}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.SaveSettingItems([]model.SettingItem{{
			Key: conf.Pan115OpenTempDir, Value: previousTempDir, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
		}}); err != nil {
			t.Errorf("restore 115 Open temporary directory: %v", err)
		}
	})
	owner := &model.User{ID: 101, Username: "batch owner", Role: model.GENERAL, Permission: 1 << 2, BasePath: "/"}
	urls := make([]string, 30)
	for index := range urls {
		urls[index] = "magnet:?xt=urn:btih:" + string(rune('a'+index/26)) + string(rune('a'+index%26))
	}
	result := requestAddDownload(t, owner, AddOfflineDownloadReq{
		Urls: urls, Path: mount, Tool: tool.Open115Name, DeletePolicy: string(tool.DeleteNever),
	})
	if result.Code != 200 {
		t.Fatalf("batch add response = %#v", result)
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(result.Data, &data); err != nil {
		t.Fatal(err)
	}
	var taskInfos []map[string]json.RawMessage
	if err := json.Unmarshal(data["tasks"], &taskInfos); err != nil {
		t.Fatal(err)
	}
	var rawResults []map[string]json.RawMessage
	if err := json.Unmarshal(data["results"], &rawResults); err != nil {
		t.Fatal(err)
	}
	if len(taskInfos) != len(urls) || len(rawResults) != len(urls) {
		t.Fatalf("batch response has %d tasks and %d item results", len(taskInfos), len(rawResults))
	}
	manager.SetWorkersNumActive(4)
	manager.Start()
	select {
	case <-cloud.submitted:
	case <-time.After(5 * time.Second):
		t.Fatal("115 Open batch was not submitted")
	}
	if cloud.batchCalls.Load() != 1 {
		t.Fatalf("115 batch submissions = %d, want one", cloud.batchCalls.Load())
	}
	cloud.mu.Lock()
	gotPath := cloud.preparedPath
	gotURLs := append([]string(nil), cloud.urls...)
	cloud.mu.Unlock()
	if !strings.HasPrefix(gotPath, mount+"/") || gotPath == mount || len(gotURLs) != len(urls) {
		t.Fatalf("prepared path = %q, submitted %d URLs", gotPath, len(gotURLs))
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		allAccepted := true
		for _, raw := range rawResults {
			var taskID string
			if err := json.Unmarshal(raw["task_id"], &taskID); err != nil {
				t.Fatal(err)
			}
			record, err := db.GetOfflineDownload115Task(taskID)
			if err != nil || record.SubmissionState != tool.SubmissionAccepted {
				allAccepted = false
				break
			}
		}
		if allAccepted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("all 30 cloud receipts were not persisted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	ids := make(map[string]bool, len(urls))
	for index, raw := range rawResults {
		var itemIndex int
		var taskID string
		var itemError string
		if err := json.Unmarshal(raw["index"], &itemIndex); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw["task_id"], &taskID); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw["error"], &itemError); err != nil && len(raw["error"]) != 0 {
			t.Fatal(err)
		}
		if itemIndex != index || itemError != "" || taskID == "" || ids[taskID] {
			t.Fatalf("input result %d has index=%d task_id=%q error=%q", index, itemIndex, taskID, itemError)
		}
		ids[taskID] = true
		record, err := db.GetOfflineDownload115Task(taskID)
		if err != nil || record.BatchID == "" || record.BatchSize != len(urls) || record.BatchIndex != index || record.SubmissionState != tool.SubmissionAccepted || record.InfoHash != "batch-hash-"+urls[index][len(urls[index])-2:] {
			t.Fatalf("input %d durable task = %+v, error = %v", index, record, err)
		}
	}
	manager.CancelAll()
	drainTool := &addOfflineBatchDrainTool{
		settingsTool: settingsTool{name: "offline-batch-drain-" + uuid.NewString()}, drained: make(chan struct{}),
	}
	previousDrain, hadDrain := tool.Tools[drainTool.Name()]
	tool.Tools[drainTool.Name()] = drainTool
	queuedDrain := &tool.DownloadTask{Toolname: drainTool.Name()}
	manager.Add(queuedDrain)
	select {
	case <-drainTool.drained:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled offline batch workers did not drain")
	}
	manager.Pause()
	manager.Remove(queuedDrain.GetID())
	if hadDrain {
		tool.Tools[drainTool.Name()] = previousDrain
	} else {
		delete(tool.Tools, drainTool.Name())
	}
}

func Test115AddDownloadSingleURLKeepsIndependentTask(t *testing.T) {
	mount, manager := setup115AddDownload(t, &settingsTool{name: tool.Open115Name})
	owner := &model.User{ID: 101, Username: "single owner", Role: model.GENERAL, Permission: 1 << 2, BasePath: "/"}
	result := requestAddDownload(t, owner, AddOfflineDownloadReq{
		Urls: []string{"magnet:?xt=urn:btih:single"}, Path: mount, Tool: tool.Open115Name,
	})
	if result.Code != 200 || len(manager.GetAll()) != 1 {
		t.Fatalf("single URL response = %#v, tasks = %d", result, len(manager.GetAll()))
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(result.Data, &data); err != nil {
		t.Fatal(err)
	}
	var results []map[string]json.RawMessage
	if err := json.Unmarshal(data["results"], &results); err != nil || len(results) != 1 {
		t.Fatalf("single URL item results = %s, error = %v", data["results"], err)
	}
	var index int
	var taskID string
	if err := json.Unmarshal(results[0]["index"], &index); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(results[0]["task_id"], &taskID); err != nil {
		t.Fatal(err)
	}
	record, err := db.GetOfflineDownload115Task(taskID)
	if index != 0 || err != nil || record.BatchID != "" || record.BatchSize != 0 {
		t.Fatalf("single URL durable task = %+v, index=%d, error=%v", record, index, err)
	}
}

func Test115AddDownloadKeepsRequestBatchesSeparate(t *testing.T) {
	mount, manager := setup115AddDownload(t, &settingsTool{name: tool.Open115Name})
	previousTempDir := setting.GetStr(conf.Pan115OpenTempDir)
	if err := op.SaveSettingItems([]model.SettingItem{{
		Key: conf.Pan115OpenTempDir, Value: mount, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
	}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.SaveSettingItems([]model.SettingItem{{
			Key: conf.Pan115OpenTempDir, Value: previousTempDir, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
		}}); err != nil {
			t.Errorf("restore 115 Open temporary directory: %v", err)
		}
	})
	owner := &model.User{ID: 101, Username: "batch owner", Role: model.GENERAL, Permission: 1 << 2, BasePath: "/"}
	var batchIDs []string
	for _, urls := range [][]string{{"magnet:first-a", "magnet:first-b"}, {"magnet:second-a", "magnet:second-b"}} {
		response := requestAddDownload(t, owner, AddOfflineDownloadReq{Urls: urls, Path: mount, Tool: tool.Open115Name})
		var data map[string]json.RawMessage
		if err := json.Unmarshal(response.Data, &data); err != nil {
			t.Fatal(err)
		}
		var results []map[string]json.RawMessage
		if err := json.Unmarshal(data["results"], &results); err != nil || len(results) != len(urls) {
			t.Fatalf("request item results = %s, error = %v", data["results"], err)
		}
		for _, item := range results {
			var taskID string
			if err := json.Unmarshal(item["task_id"], &taskID); err != nil {
				t.Fatal(err)
			}
			record, err := db.GetOfflineDownload115Task(taskID)
			if err != nil || record.BatchSize != 2 {
				t.Fatalf("request task = %+v, error = %v", record, err)
			}
			batchIDs = append(batchIDs, record.BatchID)
		}
	}
	if len(manager.GetAll()) != 4 || batchIDs[0] != batchIDs[1] || batchIDs[2] != batchIDs[3] || batchIDs[0] == batchIDs[2] {
		t.Fatalf("request groups crossed: tasks=%d batch IDs=%v", len(manager.GetAll()), batchIDs)
	}
}

func Test115AddDownloadDuplicateMagnetsStayIndependentlyTracked(t *testing.T) {
	mount, manager := setup115AddDownload(t, &settingsTool{name: tool.Open115Name})
	previousTempDir := setting.GetStr(conf.Pan115OpenTempDir)
	if err := op.SaveSettingItems([]model.SettingItem{{
		Key: conf.Pan115OpenTempDir, Value: mount, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
	}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.SaveSettingItems([]model.SettingItem{{
			Key: conf.Pan115OpenTempDir, Value: previousTempDir, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
		}}); err != nil {
			t.Errorf("restore 115 Open temporary directory: %v", err)
		}
	})
	owner := &model.User{ID: 101, Username: "duplicate owner", Role: model.GENERAL, Permission: 1 << 2, BasePath: "/"}
	response := requestAddDownload(t, owner, AddOfflineDownloadReq{
		Urls: []string{"magnet:?xt=urn:btih:duplicate", "magnet:?xt=urn:btih:duplicate"}, Path: mount, Tool: tool.Open115Name,
	})
	var data map[string]json.RawMessage
	if err := json.Unmarshal(response.Data, &data); err != nil {
		t.Fatal(err)
	}
	var results []map[string]json.RawMessage
	if err := json.Unmarshal(data["results"], &results); err != nil || len(results) != 2 || len(manager.GetAll()) != 2 {
		t.Fatalf("duplicate magnet results = %s, error = %v, tasks = %d", data["results"], err, len(manager.GetAll()))
	}
	var firstID, secondID string
	if err := json.Unmarshal(results[0]["task_id"], &firstID); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(results[1]["task_id"], &secondID); err != nil {
		t.Fatal(err)
	}
	first, firstErr := db.GetOfflineDownload115Task(firstID)
	second, secondErr := db.GetOfflineDownload115Task(secondID)
	if firstErr != nil || secondErr != nil || first.BatchID != "" || second.BatchID != "" || first.TaskID == second.TaskID {
		t.Fatalf("duplicate tasks were grouped: first=%+v (%v), second=%+v (%v)", first, firstErr, second, secondErr)
	}
}

func Test115AddDownloadBatchesEligibleMagnetsAroundExceptions(t *testing.T) {
	cloud := &addOfflineBatch115Tool{
		settingsTool: settingsTool{name: tool.Open115Name}, submitted: make(chan struct{}),
	}
	mount, manager := setup115AddDownload(t, cloud)
	previousTempDir := setting.GetStr(conf.Pan115OpenTempDir)
	if err := op.SaveSettingItems([]model.SettingItem{{
		Key: conf.Pan115OpenTempDir, Value: mount, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
	}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.SaveSettingItems([]model.SettingItem{{
			Key: conf.Pan115OpenTempDir, Value: previousTempDir, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
		}}); err != nil {
			t.Errorf("restore 115 Open temporary directory: %v", err)
		}
	})
	owner := &model.User{ID: 101, Username: "mixed owner", Role: model.GENERAL, Permission: 1 << 2, BasePath: "/"}
	urls := []string{
		"magnet:?xt=urn:btih:unique-one",
		"magnet:?xt=urn:btih:duplicate",
		"https://example.invalid/archive.torrent",
		"magnet:?xt=urn:btih:unique-two",
		"magnet:?xt=urn:btih:duplicate",
	}
	response := requestAddDownload(t, owner, AddOfflineDownloadReq{Urls: urls, Path: mount, Tool: tool.Open115Name})
	var data map[string]json.RawMessage
	if err := json.Unmarshal(response.Data, &data); err != nil {
		t.Fatal(err)
	}
	var results []map[string]json.RawMessage
	if err := json.Unmarshal(data["results"], &results); err != nil || len(results) != len(urls) || len(manager.GetAll()) != len(urls) {
		t.Fatalf("mixed request results = %s, error = %v, tasks = %d", data["results"], err, len(manager.GetAll()))
	}
	batchIDs := make(map[string]int)
	for _, item := range results {
		var taskID string
		if err := json.Unmarshal(item["task_id"], &taskID); err != nil {
			t.Fatal(err)
		}
		record, err := db.GetOfflineDownload115Task(taskID)
		if record.BatchID != "" {
			if err != nil {
				t.Fatalf("batch task = %+v, error = %v", record, err)
			}
			batchIDs[record.BatchID]++
		}
	}
	if len(batchIDs) != 1 {
		t.Fatalf("eligible magnets were not isolated into one batch: %v", batchIDs)
	}
	for _, size := range batchIDs {
		if size != 2 {
			t.Fatalf("batch contains %d tasks, want only the two unique magnets", size)
		}
	}
}

func drain115BatchManager(t *testing.T, manager *tache.Manager[*tool.DownloadTask]) {
	t.Helper()
	manager.CancelAll()
	drainTool := &addOfflineBatchDrainTool{
		settingsTool: settingsTool{name: "offline-batch-drain-" + uuid.NewString()}, drained: make(chan struct{}),
	}
	previousDrain, hadDrain := tool.Tools[drainTool.Name()]
	tool.Tools[drainTool.Name()] = drainTool
	queuedDrain := &tool.DownloadTask{Toolname: drainTool.Name()}
	manager.Add(queuedDrain)
	select {
	case <-drainTool.drained:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled offline batch workers did not drain")
	}
	manager.Pause()
	manager.Remove(queuedDrain.GetID())
	if hadDrain {
		tool.Tools[drainTool.Name()] = previousDrain
	} else {
		delete(tool.Tools, drainTool.Name())
	}
}

func TestIsBatchable115OfflineURL(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{name: "magnet lowercase", raw: "magnet:?xt=urn:btih:0123456789abcdef", want: true},
		{name: "magnet uppercase", raw: "MAGNET:?xt=urn:btih:0123456789abcdef", want: true},
		{name: "magnet with bare percent in dn", raw: "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=100%Pure Movie", want: true},
		{name: "magnet bare prefix", raw: "magnet:", want: false},
		{name: "magnet empty query", raw: "magnet:?", want: false},
		{name: "magnet empty btih", raw: "magnet:?xt=urn:btih:&dn=foo", want: false},
		{name: "magnet with newline", raw: "magnet:?xt=urn:btih:0123456789abcdef\n&dn=foo", want: false},
		{name: "ed2k with pipes", raw: "ed2k://|file|movie.mkv|1024|0123456789ABCDEF0123456789ABCDEF|/", want: true},
		{name: "ed2k uppercase", raw: "ED2K://|file|movie.mkv|1024|0123456789ABCDEF0123456789ABCDEF|/", want: true},
		{name: "ed2k bare prefix", raw: "ed2k://", want: false},
		{name: "ed2k with newline", raw: "ed2k://|file|a\nb|1024|0123456789ABCDEF0123456789ABCDEF|/", want: false},
		{name: "ed2k with carriage return", raw: "ed2k://|file|a\rb|1024|0123456789ABCDEF0123456789ABCDEF|/", want: false},
		{name: "http url", raw: "https://example.invalid/archive.torrent", want: false},
		{name: "empty", raw: "", want: false},
		{name: "invalid url", raw: "://broken", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isBatchable115OfflineURL(tt.raw); got != tt.want {
				t.Fatalf("isBatchable115OfflineURL(%q) = %v, want %v", tt.raw, got, tt.want)
			}
		})
	}
}

func Test115AddDownloadEd2kBatchUsesOneMapped115Submission(t *testing.T) {
	urls := make([]string, 20)
	wantHashes := make(map[string]string, len(urls))
	for index := range urls {
		urls[index] = fmt.Sprintf("ed2k://|file|episode-%02d.mkv|%d|%032X|/", index+1, 1024*(index+1), index+1)
		wantHashes[urls[index]] = fmt.Sprintf("ed2k-batch-hash-%02d", index)
	}
	cloud := &addOfflineBatch115Tool{
		settingsTool: settingsTool{name: tool.Open115Name},
		submitted:    make(chan struct{}),
		hashForURL:   func(raw string) string { return wantHashes[raw] },
	}
	mount, manager := setup115AddDownload(t, cloud)
	previousTempDir := setting.GetStr(conf.Pan115OpenTempDir)
	if err := op.SaveSettingItems([]model.SettingItem{{
		Key: conf.Pan115OpenTempDir, Value: mount, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
	}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.SaveSettingItems([]model.SettingItem{{
			Key: conf.Pan115OpenTempDir, Value: previousTempDir, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
		}}); err != nil {
			t.Errorf("restore 115 Open temporary directory: %v", err)
		}
	})
	owner := &model.User{ID: 101, Username: "ed2k batch owner", Role: model.GENERAL, Permission: 1 << 2, BasePath: "/"}
	result := requestAddDownload(t, owner, AddOfflineDownloadReq{
		Urls: urls, Path: mount, Tool: tool.Open115Name, DeletePolicy: string(tool.DeleteNever),
	})
	if result.Code != 200 {
		t.Fatalf("ed2k batch add response = %#v", result)
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(result.Data, &data); err != nil {
		t.Fatal(err)
	}
	var taskInfos []map[string]json.RawMessage
	if err := json.Unmarshal(data["tasks"], &taskInfos); err != nil {
		t.Fatal(err)
	}
	var rawResults []map[string]json.RawMessage
	if err := json.Unmarshal(data["results"], &rawResults); err != nil {
		t.Fatal(err)
	}
	if len(taskInfos) != len(urls) || len(rawResults) != len(urls) {
		t.Fatalf("ed2k batch response has %d tasks and %d item results", len(taskInfos), len(rawResults))
	}
	manager.SetWorkersNumActive(4)
	manager.Start()
	defer drain115BatchManager(t, manager)
	select {
	case <-cloud.submitted:
	case <-time.After(5 * time.Second):
		t.Fatal("115 Open ed2k batch was not submitted")
	}
	if cloud.batchCalls.Load() != 1 {
		t.Fatalf("115 ed2k batch submissions = %d, want one", cloud.batchCalls.Load())
	}
	cloud.mu.Lock()
	gotURLs := append([]string(nil), cloud.urls...)
	cloud.mu.Unlock()
	if len(gotURLs) != len(urls) {
		t.Fatalf("submitted %d ed2k URLs, want %d", len(gotURLs), len(urls))
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		allAccepted := true
		for _, raw := range rawResults {
			var taskID string
			if err := json.Unmarshal(raw["task_id"], &taskID); err != nil {
				t.Fatal(err)
			}
			record, err := db.GetOfflineDownload115Task(taskID)
			if err != nil || record.SubmissionState != tool.SubmissionAccepted {
				allAccepted = false
				break
			}
		}
		if allAccepted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("all 20 ed2k cloud receipts were not persisted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	ids := make(map[string]bool, len(urls))
	batchID := ""
	for index, raw := range rawResults {
		var itemIndex int
		var taskID string
		if err := json.Unmarshal(raw["index"], &itemIndex); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw["task_id"], &taskID); err != nil {
			t.Fatal(err)
		}
		if itemIndex != index || taskID == "" || ids[taskID] {
			t.Fatalf("input result %d has index=%d task_id=%q", index, itemIndex, taskID)
		}
		ids[taskID] = true
		record, err := db.GetOfflineDownload115Task(taskID)
		if err != nil || record.BatchID == "" || record.BatchSize != len(urls) || record.BatchIndex != index || record.SubmissionState != tool.SubmissionAccepted || record.InfoHash != wantHashes[urls[index]] {
			t.Fatalf("input %d durable task = %+v, error = %v", index, record, err)
		}
		if batchID == "" {
			batchID = record.BatchID
		} else if record.BatchID != batchID {
			t.Fatalf("input %d batch ID = %q, want %q", index, record.BatchID, batchID)
		}
	}
}

func Test115AddDownloadMixedMagnetAndEd2kBatch(t *testing.T) {
	urls := []string{
		"magnet:?xt=urn:btih:mixed-01",
		"ed2k://|file|mixed-02.mkv|2048|0123456789ABCDEF0123456789ABCDEF|/",
		"MAGNET:?xt=urn:btih:mixed-03",
		"ED2K://|file|mixed-04.mkv|4096|FEDCBA9876543210FEDCBA9876543210|/",
	}
	wantHashes := make(map[string]string, len(urls))
	for index, raw := range urls {
		wantHashes[raw] = fmt.Sprintf("mixed-hash-%02d", index)
	}
	cloud := &addOfflineBatch115Tool{
		settingsTool: settingsTool{name: tool.Open115Name},
		submitted:    make(chan struct{}),
		hashForURL:   func(raw string) string { return wantHashes[raw] },
	}
	mount, manager := setup115AddDownload(t, cloud)
	previousTempDir := setting.GetStr(conf.Pan115OpenTempDir)
	if err := op.SaveSettingItems([]model.SettingItem{{
		Key: conf.Pan115OpenTempDir, Value: mount, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
	}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.SaveSettingItems([]model.SettingItem{{
			Key: conf.Pan115OpenTempDir, Value: previousTempDir, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
		}}); err != nil {
			t.Errorf("restore 115 Open temporary directory: %v", err)
		}
	})
	owner := &model.User{ID: 101, Username: "mixed batch owner", Role: model.GENERAL, Permission: 1 << 2, BasePath: "/"}
	result := requestAddDownload(t, owner, AddOfflineDownloadReq{
		Urls: urls, Path: mount, Tool: tool.Open115Name, DeletePolicy: string(tool.DeleteNever),
	})
	if result.Code != 200 {
		t.Fatalf("mixed batch add response = %#v", result)
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(result.Data, &data); err != nil {
		t.Fatal(err)
	}
	var rawResults []map[string]json.RawMessage
	if err := json.Unmarshal(data["results"], &rawResults); err != nil || len(rawResults) != len(urls) {
		t.Fatalf("mixed batch item results = %s, error = %v", data["results"], err)
	}
	manager.SetWorkersNumActive(4)
	manager.Start()
	defer drain115BatchManager(t, manager)
	select {
	case <-cloud.submitted:
	case <-time.After(5 * time.Second):
		t.Fatal("115 Open mixed batch was not submitted")
	}
	if cloud.batchCalls.Load() != 1 {
		t.Fatalf("115 mixed batch submissions = %d, want one", cloud.batchCalls.Load())
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		allAccepted := true
		for _, raw := range rawResults {
			var taskID string
			if err := json.Unmarshal(raw["task_id"], &taskID); err != nil {
				t.Fatal(err)
			}
			record, err := db.GetOfflineDownload115Task(taskID)
			if err != nil || record.SubmissionState != tool.SubmissionAccepted {
				allAccepted = false
				break
			}
		}
		if allAccepted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("all mixed cloud receipts were not persisted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	batchID := ""
	for index, raw := range rawResults {
		var taskID string
		if err := json.Unmarshal(raw["task_id"], &taskID); err != nil {
			t.Fatal(err)
		}
		record, err := db.GetOfflineDownload115Task(taskID)
		if err != nil || record.BatchID == "" || record.BatchSize != len(urls) || record.BatchIndex != index || record.InfoHash != wantHashes[urls[index]] {
			t.Fatalf("mixed input %d durable task = %+v, error = %v", index, record, err)
		}
		if batchID == "" {
			batchID = record.BatchID
		} else if record.BatchID != batchID {
			t.Fatalf("mixed input %d batch ID = %q, want %q", index, record.BatchID, batchID)
		}
	}
}

func Test115AddDownloadBatchesEligibleEd2kAroundDuplicatesAndInvalidURLs(t *testing.T) {
	cloud := &addOfflineBatch115Tool{
		settingsTool: settingsTool{name: tool.Open115Name}, submitted: make(chan struct{}),
	}
	mount, manager := setup115AddDownload(t, cloud)
	previousTempDir := setting.GetStr(conf.Pan115OpenTempDir)
	if err := op.SaveSettingItems([]model.SettingItem{{
		Key: conf.Pan115OpenTempDir, Value: mount, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
	}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.SaveSettingItems([]model.SettingItem{{
			Key: conf.Pan115OpenTempDir, Value: previousTempDir, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
		}}); err != nil {
			t.Errorf("restore 115 Open temporary directory: %v", err)
		}
	})
	owner := &model.User{ID: 101, Username: "ed2k mixed owner", Role: model.GENERAL, Permission: 1 << 2, BasePath: "/"}
	urls := []string{
		"ed2k://|file|unique-one.mkv|1024|0123456789ABCDEF0123456789ABCDEF|/",
		"ed2k://|file|dup.mkv|2048|AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA|/",
		"ed2k://",
		"ed2k://|file|bad\nline.mkv|1024|BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB|/",
		"https://example.invalid/archive.torrent",
		"ed2k://|file|unique-two.mkv|3072|FEDCBA9876543210FEDCBA9876543210|/",
		"ed2k://|file|dup.mkv|2048|AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA|/",
	}
	response := requestAddDownload(t, owner, AddOfflineDownloadReq{Urls: urls, Path: mount, Tool: tool.Open115Name})
	var data map[string]json.RawMessage
	if err := json.Unmarshal(response.Data, &data); err != nil {
		t.Fatal(err)
	}
	var results []map[string]json.RawMessage
	if err := json.Unmarshal(data["results"], &results); err != nil || len(results) != len(urls) || len(manager.GetAll()) != len(urls) {
		t.Fatalf("ed2k exception results = %s, error = %v, tasks = %d", data["results"], err, len(manager.GetAll()))
	}
	batchIDs := make(map[string]int)
	for index, item := range results {
		var taskID string
		if err := json.Unmarshal(item["task_id"], &taskID); err != nil {
			t.Fatal(err)
		}
		record, err := db.GetOfflineDownload115Task(taskID)
		if err != nil {
			t.Fatalf("task %d durable lookup failed: %v", index, err)
		}
		wantBatched := index == 0 || index == 5
		if (record.BatchID != "") != wantBatched {
			t.Fatalf("input %d (%q) BatchID = %q, want batched=%v", index, urls[index], record.BatchID, wantBatched)
		}
		if record.BatchID != "" {
			batchIDs[record.BatchID]++
		}
	}
	if len(batchIDs) != 1 {
		t.Fatalf("eligible ed2k URLs were not isolated into one batch: %v", batchIDs)
	}
	for _, size := range batchIDs {
		if size != 2 {
			t.Fatalf("batch contains %d tasks, want only the two unique valid ed2k URLs", size)
		}
	}
}

func Test115AddDownloadPermissions(t *testing.T) {
	mount, manager := setup115AddDownload(t, &settingsTool{name: tool.Open115Name})
	owner := &model.User{ID: 101, Permission: 1 << 2, BasePath: "/"}
	meta := &model.Meta{Path: mount, WriteUsers: []uint{owner.ID + 1}}
	if err := op.CreateMeta(meta); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.DeleteMetaById(meta.ID); err != nil {
			t.Errorf("delete fixture meta: %v", err)
		}
	})
	for _, test := range []struct {
		name string
		user *model.User
		code int
	}{
		{name: "invalid user", code: 401},
		{name: "no add permission", user: &model.User{ID: 102}, code: 403},
		{name: "no write permission", user: owner, code: 403},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := requestAddDownload(t, test.user, AddOfflineDownloadReq{
				Urls: []string{"magnet:?xt=urn:btih:test"}, Path: mount, Tool: tool.Open115Name,
			})
			if result.Code != test.code || string(result.Data) != "null" || len(manager.GetAll()) != 0 {
				t.Fatalf("permission rejection = %#v, created tasks = %d", result, len(manager.GetAll()))
			}
		})
	}
}

type addDownloadFailingTool struct {
	settingsTool
}

func (*addDownloadFailingTool) IsReady() bool { return false }
func (t *addDownloadFailingTool) Init() (string, error) {
	t.initCalls++
	if t.initCalls == 2 {
		return "", errors.New("injected initialization failure")
	}
	return "test", nil
}

func TestOtherAddDownloadKeepsBatchBehavior(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "success"
		if fail {
			name = "first error still stops batch"
		}
		t.Run(name, func(t *testing.T) {
			fake := &addDownloadFailingTool{settingsTool: settingsTool{name: "aria2"}}
			var downloadTool tool.Tool = &settingsTool{name: "aria2"}
			if fail {
				downloadTool = fake
			}
			mount, manager := setup115AddDownload(t, downloadTool)
			owner := &model.User{ID: 101, Permission: 1 << 2, BasePath: "/"}
			result := requestAddDownload(t, owner, AddOfflineDownloadReq{
				Urls: []string{"https://example.com/first", " ", "https://example.com/second", "https://example.com/third"},
				Path: mount, Tool: "aria2",
			})
			if fail {
				if result.Code != 500 || string(result.Data) != "null" || fake.initCalls != 2 || len(manager.GetAll()) != 1 {
					t.Fatalf("existing failure behavior changed: %#v, init calls %d, created %d", result, fake.initCalls, len(manager.GetAll()))
				}
				return
			}
			var data map[string]json.RawMessage
			if err := json.Unmarshal(result.Data, &data); err != nil {
				t.Fatal(err)
			}
			if result.Code != 200 || len(data) != 1 || data["tasks"] == nil || len(manager.GetAll()) != 3 {
				t.Fatalf("existing success behavior changed: %#v, created %d", result, len(manager.GetAll()))
			}
		})
	}
}

func Test115AddDownloadDeduplicatesMagnetByBTIHAndAllowsBarePercent(t *testing.T) {
	mount, manager := setup115AddDownload(t, &settingsTool{name: tool.Open115Name})
	previousTempDir := setting.GetStr(conf.Pan115OpenTempDir)
	if err := op.SaveSettingItems([]model.SettingItem{{
		Key: conf.Pan115OpenTempDir, Value: mount, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
	}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = op.SaveSettingItems([]model.SettingItem{{
			Key: conf.Pan115OpenTempDir, Value: previousTempDir, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
		}})
	})
	owner := &model.User{ID: 101, Username: "btih dedup", Role: model.GENERAL, Permission: 1 << 2, BasePath: "/"}
	urls := []string{
		"magnet:?xt=urn:btih:AABBCCDD00112233445566778899AABBCCDD0011&dn=Copy1",
		"magnet:?xt=urn:btih:aabbccdd00112233445566778899aabbccdd0011&dn=Copy2&tr=udp://tracker",
		"magnet:?xt=urn:btih:1111111111111111111111111111111111111111&dn=100%Pure",
		"magnet:?xt=urn:btih:2222222222222222222222222222222222222222&dn=Clean",
	}
	response := requestAddDownload(t, owner, AddOfflineDownloadReq{Urls: urls, Path: mount, Tool: tool.Open115Name})
	if response.Code != 200 || len(manager.GetAll()) != 4 {
		t.Fatalf("response = %#v, tasks = %d", response, len(manager.GetAll()))
	}
	var data struct {
		Results []addOfflineDownloadResult `json:"results"`
	}
	if err := json.Unmarshal(response.Data, &data); err != nil {
		t.Fatal(err)
	}
	rec0, err := db.GetOfflineDownload115Task(data.Results[0].TaskID)
	if err != nil {
		t.Fatal(err)
	}
	rec1, err := db.GetOfflineDownload115Task(data.Results[1].TaskID)
	if err != nil {
		t.Fatal(err)
	}
	rec2, err := db.GetOfflineDownload115Task(data.Results[2].TaskID)
	if err != nil {
		t.Fatal(err)
	}
	rec3, err := db.GetOfflineDownload115Task(data.Results[3].TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if rec0.BatchID != "" || rec1.BatchID != "" {
		t.Fatalf("same-BTIH magnets should not be batched: rec0=%q rec1=%q", rec0.BatchID, rec1.BatchID)
	}
	if rec2.BatchID == "" || rec2.BatchID != rec3.BatchID || rec2.BatchSize != 2 || rec3.BatchSize != 2 {
		t.Fatalf("unique magnets (including bare %%) should be batched together: rec2=%+v rec3=%+v", rec2, rec3)
	}
}

func Test115AddDownloadEnqueueFailureClearsTaskIDAndSetsError(t *testing.T) {
	mount, _ := setup115AddDownload(t, &settingsTool{name: tool.Open115Name})
	previousTempDir := setting.GetStr(conf.Pan115OpenTempDir)
	if err := op.SaveSettingItems([]model.SettingItem{{
		Key: conf.Pan115OpenTempDir, Value: mount, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
	}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = op.SaveSettingItems([]model.SettingItem{{
			Key: conf.Pan115OpenTempDir, Value: previousTempDir, Type: conf.TypeString, Group: model.OFFLINE_DOWNLOAD, Flag: model.PRIVATE,
		}})
	})
	// Nil manager forces EnqueueOpen115Batch and EnqueueDownloadTask to fail.
	tool.DownloadTaskManager = nil
	before, err := db.GetOfflineDownload115Tasks()
	if err != nil {
		t.Fatal(err)
	}
	owner := &model.User{ID: 101, Username: "enqueue fail", Role: model.GENERAL, Permission: 1 << 2, BasePath: "/"}
	response := requestAddDownload(t, owner, AddOfflineDownloadReq{
		Urls: []string{
			"magnet:?xt=urn:btih:1111111111111111111111111111111111111111",
			"magnet:?xt=urn:btih:2222222222222222222222222222222222222222",
		},
		Path: mount, Tool: tool.Open115Name,
	})
	if response.Code != 500 {
		t.Fatalf("response code = %d, want 500", response.Code)
	}
	var data struct {
		Tasks   []json.RawMessage          `json:"tasks"`
		Results []addOfflineDownloadResult `json:"results"`
	}
	if err := json.Unmarshal(response.Data, &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Tasks) != 0 || len(data.Results) != 2 {
		t.Fatalf("unexpected data: tasks=%d results=%+v", len(data.Tasks), data.Results)
	}
	for i, res := range data.Results {
		if res.TaskID != "" || res.Error == "" {
			t.Fatalf("results[%d] = %+v, want empty task_id and non-empty error", i, res)
		}
	}
	after, err := db.GetOfflineDownload115Tasks()
	if err != nil || len(after) != len(before) {
		t.Fatalf("recovery set after failed enqueue: before=%d after=%d err=%v", len(before), len(after), err)
	}
}

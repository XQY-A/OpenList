package _115_open

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/OpenListTeam/115-sdk-go"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

type offlineTestTransport func(*http.Request) (*http.Response, error)

func (f offlineTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func newOfflineTestDriver(handler http.HandlerFunc) *Open115 {
	d := &Open115{client: sdk.New(sdk.WithAccessToken("test-access"))}
	d.accountID.Store(12345)
	d.client.SetHttpClient(&http.Client{Transport: offlineTestTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
		return w.Result(), nil
	})})
	return d
}

func TestAddOfflineTaskReceipts(t *testing.T) {
	const uri = "ed2k://|file|example.mkv|123|0123456789ABCDEF0123456789ABCDEF|/"
	tests := []struct {
		name     string
		body     string
		hash     string
		rejected bool
	}{
		{"accepted", `{"state":true,"data":[{"state":true,"info_hash":"Cloud-ORIGINAL-hash","url":` + strconv.Quote(uri) + `}]}`, "Cloud-ORIGINAL-hash", false},
		{"accepted unique without URL", `{"state":true,"data":[{"state":true,"info_hash":"raw-hash"}]}`, "raw-hash", false},
		{"refused URL", `{"state":true,"data":[{"state":false,"code":10008,"message":"unsupported link","url":` + strconv.Quote(uri) + `}]}`, "", true},
		{"refused envelope", `{"state":false,"code":10008,"message":"quota exceeded"}`, "", true},
		{"empty array", `{"state":true,"data":[]}`, "", false},
		{"null receipt", `{"state":true,"data":null}`, "", false},
		{"multiple receipts", `{"state":true,"data":[{"state":true,"info_hash":"a"},{"state":true,"info_hash":"b"}]}`, "", false},
		{"accepted without hash", `{"state":true,"data":[{"state":true,"url":` + strconv.Quote(uri) + `}]}`, "", false},
		{"missing item state", `{"state":true,"data":[{"url":` + strconv.Quote(uri) + `}]}`, "", false},
		{"refusal without URL", `{"state":true,"data":[{"state":false,"code":10008}]}`, "", false},
		{"refusal for another URL", `{"state":true,"data":[{"state":false,"code":10008,"url":"another"}]}`, "", false},
		{"acceptance for another URL", `{"state":true,"data":[{"state":true,"info_hash":"another","url":"another"}]}`, "", false},
		{"contradictory receipt", `{"state":true,"data":[{"state":false,"info_hash":"already-there","url":` + strconv.Quote(uri) + `}]}`, "", false},
		{"zero value SDK error", `{}`, "", false},
		{"malformed JSON", `{"state":true,"data":`, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls int
			d := newOfflineTestDriver(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.String() != sdk.ApiAddOffline || r.Method != http.MethodPost {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				if err := r.ParseForm(); err != nil {
					t.Fatal(err)
				}
				if r.Form.Get("urls") != uri || r.Form.Get("wp_path_id") != "987" {
					t.Errorf("submission form = %v", r.Form)
				}
				_, _ = io.WriteString(w, tt.body)
			})
			got, err := d.AddOfflineTaskForAccount(context.Background(), "12345", uri, &model.Object{ID: "987", IsFolder: true})
			if got != tt.hash || (err == nil) != (tt.hash != "") {
				t.Fatalf("hash = %q, error = %v, want hash %q", got, err, tt.hash)
			}
			var rejected *OfflineTaskRejectedError
			if errors.As(err, &rejected) != tt.rejected {
				t.Fatalf("rejection classification = %v, want %v: %v", rejected != nil, tt.rejected, err)
			}
			if calls != 1 {
				t.Fatalf("submission requests = %d, want one", calls)
			}
		})
	}
}

func TestAddOfflineTaskTransportErrorIsUnknown(t *testing.T) {
	d := newOfflineTestDriver(nil)
	lostReceipt := errors.New("connection closed after request")
	d.client.SetHttpClient(&http.Client{Transport: offlineTestTransport(func(*http.Request) (*http.Response, error) {
		return nil, lostReceipt
	})})
	hash, err := d.AddOfflineTask(context.Background(), "magnet:?xt=urn:btih:original", &model.Object{ID: "1"})
	var rejected *OfflineTaskRejectedError
	if hash != "" || !errors.Is(err, lostReceipt) || errors.As(err, &rejected) {
		t.Fatalf("lost receipt classified as hash=%q, error=%v", hash, err)
	}
}

func TestAddOfflineTasksForAccountReceipts(t *testing.T) {
	uris := make([]string, 30)
	for index := range uris {
		uris[index] = fmt.Sprintf("magnet:?xt=urn:btih:%02d", index)
	}
	var calls atomic.Int32
	d := newOfflineTestDriver(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.String() != sdk.ApiAddOffline {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if got := r.Form.Get("urls"); got != strings.Join(uris, "\n") {
			t.Errorf("submitted URLs do not preserve the batch inputs: %q", got)
		}
		if got := r.Form.Get("wp_path_id"); got != "987" {
			t.Errorf("destination ID = %q, want 987", got)
		}
		response := make([]map[string]any, 0, len(uris))
		for index := len(uris) - 1; index >= 0; index-- {
			state := index != 12
			item := map[string]any{"state": state, "url": uris[index]}
			if state {
				item["info_hash"] = fmt.Sprintf("cloud-hash-%02d", index)
			} else {
				item["code"] = 10008
				item["message"] = "rejected"
			}
			response = append(response, item)
		}
		body, err := json.Marshal(map[string]any{"state": true, "data": response})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(body)
	})
	receipts, err := d.AddOfflineTasksForAccount(context.Background(), "12345", uris, &model.Object{ID: "987", IsFolder: true})
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || len(receipts) != len(uris) {
		t.Fatalf("request count = %d, receipts = %d; want one request and 30 receipts", calls.Load(), len(receipts))
	}
	if receipts[0].URL != uris[29] || receipts[0].InfoHash != "cloud-hash-29" || receipts[17].State == nil || *receipts[17].State || receipts[17].URL != uris[12] || receipts[17].Code != 10008 {
		t.Fatalf("out-of-order partial receipt was not retained: first=%+v rejected=%+v", receipts[0], receipts[17])
	}
}

func TestAddOfflineTasksForAccountEd2kBatchReceipts(t *testing.T) {
	uris := make([]string, 20)
	for index := range uris {
		uris[index] = fmt.Sprintf("ed2k://|file|episode-%02d.mkv|%d|%032X|/", index+1, 1024*(index+1), index+1)
	}
	var calls atomic.Int32
	d := newOfflineTestDriver(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.String() != sdk.ApiAddOffline {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if got := r.Form.Get("urls"); got != strings.Join(uris, "\n") {
			t.Errorf("submitted ed2k URLs do not preserve batch inputs: %q", got)
		}
		if got := r.Form.Get("wp_path_id"); got != "987" {
			t.Errorf("destination ID = %q, want 987", got)
		}
		response := make([]map[string]any, 0, len(uris))
		for index := len(uris) - 1; index >= 0; index-- {
			state := index != 7
			item := map[string]any{"state": state, "url": uris[index]}
			if state {
				item["info_hash"] = fmt.Sprintf("ed2k-cloud-hash-%02d", index)
			} else {
				item["code"] = 10008
				item["message"] = "rejected"
			}
			response = append(response, item)
		}
		body, err := json.Marshal(map[string]any{"state": true, "data": response})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(body)
	})
	receipts, err := d.AddOfflineTasksForAccount(context.Background(), "12345", uris, &model.Object{ID: "987", IsFolder: true})
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || len(receipts) != len(uris) {
		t.Fatalf("request count = %d, receipts = %d; want one request and 20 receipts", calls.Load(), len(receipts))
	}
	if receipts[0].URL != uris[19] || receipts[0].InfoHash != "ed2k-cloud-hash-19" || receipts[12].State == nil || *receipts[12].State || receipts[12].URL != uris[7] || receipts[12].Code != 10008 {
		t.Fatalf("ed2k out-of-order partial receipt was not retained: first=%+v rejected=%+v", receipts[0], receipts[12])
	}
}

func TestAddOfflineTasksForAccountTransportErrorIsUnknown(t *testing.T) {
	var calls atomic.Int32
	d := newOfflineTestDriver(nil)
	lostReceipt := errors.New("connection closed after request")
	d.client.SetHttpClient(&http.Client{Transport: offlineTestTransport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, lostReceipt
	})})
	_, err := d.AddOfflineTasksForAccount(context.Background(), "12345", []string{"magnet:first", "magnet:second"}, &model.Object{ID: "987", IsFolder: true})
	var rejected *OfflineTaskRejectedError
	if !errors.Is(err, lostReceipt) || errors.As(err, &rejected) || calls.Load() != 1 {
		t.Fatalf("transport failure classification = %v, rejected=%v, calls=%d", err, rejected != nil, calls.Load())
	}
}

func TestAddOfflineTaskValidationDoesNotSend(t *testing.T) {
	d := newOfflineTestDriver(func(http.ResponseWriter, *http.Request) { t.Fatal("invalid task was sent") })
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		ctx context.Context
		uri string
		dir model.Obj
	}{
		{context.Background(), "", &model.Object{ID: "1"}},
		{context.Background(), "first\nsecond", &model.Object{ID: "1"}},
		{context.Background(), "first", nil},
		{canceled, "first", &model.Object{ID: "1"}},
	} {
		_, err := d.AddOfflineTask(tc.ctx, tc.uri, tc.dir)
		var rejected *OfflineTaskRejectedError
		if !errors.As(err, &rejected) {
			t.Errorf("pre-send failure must be definite: %v", err)
		}
	}
}

func TestOfflineRequestsRejectChangedAccount(t *testing.T) {
	d := newOfflineTestDriver(func(http.ResponseWriter, *http.Request) { t.Fatal("request sent with mismatched account") })
	for _, expected := range []string{"", "another-account"} {
		if _, err := d.AddOfflineTaskForAccount(context.Background(), expected, "https://example.invalid/file", &model.Object{ID: "1"}); err == nil {
			t.Error("submission accepted mismatched account")
		}
		if _, err := d.GetOfflineTaskForAccount(context.Background(), expected, "hash"); err == nil {
			t.Error("query accepted mismatched account")
		}
		if err := d.DeleteOfflineTaskForAccount(context.Background(), expected, "hash", false); err == nil {
			t.Error("deletion accepted mismatched account")
		}
		if err := d.WithOfflineAccount(context.Background(), expected, func() error {
			t.Error("directory preparation accepted mismatched account")
			return nil
		}); err == nil {
			t.Error("directory preparation did not report mismatched account")
		}
	}
	d.accountID.Store(0)
	if _, err := d.GetOfflineTaskForAccount(context.Background(), "12345", "hash"); err == nil {
		t.Error("query accepted an uninitialized account")
	}
	if err := d.WithOfflineAccount(context.Background(), "12345", func() error {
		t.Error("directory preparation accepted an uninitialized account")
		return nil
	}); err == nil {
		t.Error("directory preparation did not report uninitialized account")
	}
}

func TestWithOfflineAccountValidatesContextAndCallback(t *testing.T) {
	d := newOfflineTestDriver(func(http.ResponseWriter, *http.Request) { t.Error("unexpected cloud request") })
	callbackErr := errors.New("directory preparation failed")
	if err := d.WithOfflineAccount(context.Background(), "12345", func() error {
		if d.offlineMu.semaphore().TryAcquire(math.MaxInt64) {
			d.offlineMu.Unlock()
			t.Error("account was not protected during directory preparation")
		}
		return callbackErr
	}); !errors.Is(err, callbackErr) {
		t.Fatalf("callback error was lost: %v", err)
	}
	if err := d.WithOfflineAccount(context.Background(), "12345", nil); err == nil {
		t.Error("nil callback was accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := d.WithOfflineAccount(ctx, "12345", func() error {
		t.Error("directory preparation continued after cancellation")
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation was lost: %v", err)
	}
	// A canceled caller must not wait for an already-held initialization lock.
	if err := d.offlineMu.Lock(context.Background()); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		result <- d.WithOfflineAccount(ctx, "12345", func() error { return nil })
	}()
	select {
	case err := <-result:
		d.offlineMu.Unlock()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled operation returned %v", err)
		}
	case <-time.After(time.Second):
		d.offlineMu.Unlock()
		t.Fatal("canceled operation waited for the account lock")
	}
}

func TestDeleteOfflineTaskForAccountSourceFileOption(t *testing.T) {
	for _, deleteFiles := range []bool{false, true} {
		t.Run(strconv.FormatBool(deleteFiles), func(t *testing.T) {
			d := newOfflineTestDriver(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.String() != sdk.ApiDeleteOffline || r.Method != http.MethodPost {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				if err := r.ParseForm(); err != nil {
					t.Fatal(err)
				}
				option := "0"
				if deleteFiles {
					option = "1"
				}
				if r.Form.Get("info_hash") != "Cloud-ORIGINAL-hash" || r.Form.Get("del_source_file") != option {
					t.Fatalf("incorrect delete form: %v", r.Form)
				}
				_, _ = io.WriteString(w, `{"state":true,"data":[]}`)
			})
			if err := d.DeleteOfflineTaskForAccount(context.Background(), "12345", "Cloud-ORIGINAL-hash", deleteFiles); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDeleteOfflineTaskForAccountRequiresConfirmation(t *testing.T) {
	for _, response := range []string{`{}`, `{"state":false,"code":10001}`, `{"state":true,"data":`, `{"state":true,"data":{}}`} {
		t.Run(response, func(t *testing.T) {
			d := newOfflineTestDriver(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, response)
			})
			if err := d.DeleteOfflineTaskForAccount(context.Background(), "12345", "original", true); err == nil {
				t.Fatal("missing or invalid cloud confirmation was accepted")
			}
		})
	}
}

func TestGetOfflineTaskSendsPageQuery(t *testing.T) {
	var pages []int
	d := newOfflineTestDriver(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/open/offline/get_task_list" || r.Method != http.MethodGet {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		page, err := strconv.Atoi(r.URL.Query().Get("page"))
		if err != nil {
			t.Fatalf("page must be sent in query parameters: %s", r.URL)
		}
		pages = append(pages, page)
		var tasks []OfflineTask
		switch page {
		case 1:
			tasks = []OfflineTask{{InfoHash: "a"}, {InfoHash: "b"}}
		case 2:
			tasks = []OfflineTask{{InfoHash: "c"}, {InfoHash: "d"}}
		case 3:
			tasks = []OfflineTask{{InfoHash: "wanted", Status: 2, PercentDone: 100, Size: 123}}
		default:
			t.Fatalf("unexpected page %d", page)
		}
		_ = json.NewEncoder(w).Encode(sdk.Resp[OfflineTaskListResp]{State: true, Data: OfflineTaskListResp{
			Page: page, PageCount: 3, Count: 5, Tasks: tasks,
		}})
	})
	got, err := d.GetOfflineTaskForAccount(context.Background(), "12345", "wanted")
	if err != nil || got == nil || got.InfoHash != "wanted" || got.Status != 2 || got.Size != 123 {
		t.Fatalf("lookup = %+v, error = %v", got, err)
	}
	if !reflect.DeepEqual(pages, []int{1, 3}) {
		t.Fatalf("queried pages = %v", pages)
	}
}

func TestOfflineTaskListRespUnmarshalPercentDone(t *testing.T) {
	raw := `{
		"page": 1,
		"page_count": 1,
		"count": 6,
		"tasks": [
			{"info_hash": "float-num", "status": 1, "percentDone": 69.2703},
			{"info_hash": "int-num", "status": 2, "percentDone": 100},
			{"info_hash": "float-str", "status": 1, "percentDone": " 42.5 "},
			{"info_hash": "int-str", "status": 2, "percentDone": "100"},
			{"info_hash": "empty-str", "status": 0, "percentDone": ""},
			{"info_hash": "null-val", "status": 0, "percentDone": null}
		]
	}`
	var resp OfflineTaskListResp
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	want := []float64{69.2703, 100, 42.5, 100, 0, 0}
	if len(resp.Tasks) != len(want) {
		t.Fatalf("tasks len = %d, want %d", len(resp.Tasks), len(want))
	}
	for i, w := range want {
		if math.Abs(float64(resp.Tasks[i].PercentDone)-w) > 1e-9 {
			t.Errorf("task[%d] (%s) percentDone = %v, want %v", i, resp.Tasks[i].InfoHash, resp.Tasks[i].PercentDone, w)
		}
	}

	for _, invalid := range []string{
		`{"percentDone":"abc"}`,
		`{"percentDone":"NaN"}`,
		`{"percentDone":"Inf"}`,
		`{"percentDone":true}`,
		`{"percentDone":{}}`,
		`{"percentDone":[]}`,
	} {
		var task OfflineTask
		if err := json.Unmarshal([]byte(invalid), &task); err == nil {
			t.Errorf("invalid payload %s unmarshaled to %+v", invalid, task)
		}
	}
}

func TestGetOfflineTaskHandlesFractionalPercentDone(t *testing.T) {
	d := newOfflineTestDriver(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{
			"state": true,
			"data": {
				"page": 1,
				"page_count": 1,
				"count": 2,
				"tasks": [
					{"info_hash": "downloading", "status": 1, "percentDone": 69.2703, "size": 2048, "name": "active.mkv"},
					{"info_hash": "completed", "status": 2, "percentDone": 100, "size": 4096, "name": "done.mkv"}
				]
			}
		}`)
	})

	downloading, err := d.GetOfflineTaskForAccount(context.Background(), "12345", "downloading")
	if err != nil || downloading == nil {
		t.Fatalf("downloading lookup = %+v, error = %v", downloading, err)
	}
	if math.Abs(float64(downloading.PercentDone)-69.2703) > 1e-9 || !downloading.IsRunning() {
		t.Fatalf("unexpected downloading task: %+v", downloading)
	}

	completed, err := d.GetOfflineTaskForAccount(context.Background(), "12345", "completed")
	if err != nil || completed == nil {
		t.Fatalf("completed lookup = %+v, error = %v", completed, err)
	}
	if float64(completed.PercentDone) != 100 || !completed.IsDone() {
		t.Fatalf("unexpected completed task: %+v", completed)
	}

	listResp, err := d.OfflineList(context.Background())
	if err != nil || listResp == nil || len(listResp.Tasks) != 2 {
		t.Fatalf("offline list = %+v, error = %v", listResp, err)
	}
	if math.Abs(float64(listResp.Tasks[0].PercentDone)-69.2703) > 1e-9 {
		t.Fatalf("unexpected first task percentDone: %v", listResp.Tasks[0].PercentDone)
	}
}

func TestFindOfflineTaskRequiresCompletePages(t *testing.T) {
	page := func(n, pages, count int, hashes ...string) *OfflineTaskListResp {
		resp := &OfflineTaskListResp{Page: n, PageCount: pages, Count: count}
		for _, hash := range hashes {
			resp.Tasks = append(resp.Tasks, OfflineTask{InfoHash: hash})
		}
		return resp
	}
	tests := []struct {
		name    string
		pages   []*OfflineTaskListResp
		wantErr bool
		found   bool
	}{
		{"empty account", []*OfflineTaskListResp{page(1, 0, 0)}, false, false},
		{"empty page one", []*OfflineTaskListResp{page(1, 1, 0)}, false, false},
		{"complete absence", []*OfflineTaskListResp{page(1, 2, 3, "a", "b"), page(2, 2, 3, "c")}, false, false},
		{"found early", []*OfflineTaskListResp{page(1, 2, 3, "wanted", "b")}, false, true},
		{"nil page", []*OfflineTaskListResp{nil}, true, false},
		{"zero value page", []*OfflineTaskListResp{{}}, true, false},
		{"wrong page number", []*OfflineTaskListResp{page(2, 2, 2, "a")}, true, false},
		{"negative count", []*OfflineTaskListResp{page(1, 1, -1)}, true, false},
		{"negative pages", []*OfflineTaskListResp{page(1, -1, 0)}, true, false},
		{"contradictory empty count", []*OfflineTaskListResp{page(1, 1, 0, "a")}, true, false},
		{"zero pages with data", []*OfflineTaskListResp{page(1, 0, 1, "a")}, true, false},
		{"empty intermediate page", []*OfflineTaskListResp{page(1, 2, 2, "a"), page(2, 2, 2)}, true, false},
		{"count changed", []*OfflineTaskListResp{page(1, 2, 2, "a"), page(2, 2, 3, "b")}, true, false},
		{"page count changed", []*OfflineTaskListResp{page(1, 2, 2, "a"), page(2, 3, 2, "b")}, true, false},
		{"repeated page", []*OfflineTaskListResp{page(1, 2, 2, "a"), page(2, 2, 2, "a")}, true, false},
		{"empty item hash", []*OfflineTaskListResp{page(1, 1, 1, "")}, true, false},
		{"too few items", []*OfflineTaskListResp{page(1, 1, 2, "a")}, true, false},
		{"too many items", []*OfflineTaskListResp{page(1, 1, 1, "a", "b")}, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			got, err := findOfflineTask(context.Background(), "wanted", func(_ context.Context, p int64) (*OfflineTaskListResp, error) {
				calls++
				if p < 1 || int(p) > len(tt.pages) {
					t.Fatalf("unnecessary query of page %d", p)
				}
				return tt.pages[p-1], nil
			})
			if (err != nil) != tt.wantErr || (got != nil) != tt.found {
				t.Fatalf("task=%+v error=%v; want found=%v error=%v", got, err, tt.found, tt.wantErr)
			}
			if !tt.wantErr && calls != len(tt.pages) {
				t.Fatalf("only queried %d of %d expected pages", calls, len(tt.pages))
			}
		})
	}
}

func TestFindOfflineTaskFindsRecentTaskWithoutFullScan(t *testing.T) {
	const pages = 31
	list := make([]*OfflineTaskListResp, pages)
	for i := range list {
		page := i + 1
		hash := fmt.Sprintf("old-%02d", page)
		if page == pages {
			hash = "wanted"
		}
		list[i] = &OfflineTaskListResp{Page: page, PageCount: pages, Count: pages,
			Tasks: []OfflineTask{{InfoHash: hash}}}
	}
	var queried []int64
	found, err := findOfflineTask(context.Background(), "wanted", func(_ context.Context, page int64) (*OfflineTaskListResp, error) {
		queried = append(queried, page)
		return list[page-1], nil
	})
	if err != nil || found == nil || found.InfoHash != "wanted" {
		t.Fatalf("last-page task = %+v, error = %v", found, err)
	}
	if !reflect.DeepEqual(queried, []int64{1, pages}) {
		t.Fatalf("recent task scanned pages in unexpected order: %v", queried)
	}
}

func makeTimedOfflinePages(pages int, ascending bool, baseTime, step int64) []*OfflineTaskListResp {
	list := make([]*OfflineTaskListResp, pages)
	for i := range pages {
		page := i + 1
		pos := i
		if !ascending {
			pos = pages - 1 - i
		}
		t0 := baseTime + int64(pos*2)*step
		t1 := baseTime + int64(pos*2+1)*step
		list[i] = &OfflineTaskListResp{
			Page: page, PageCount: pages, Count: pages * 2,
			Tasks: []OfflineTask{
				{InfoHash: fmt.Sprintf("hash-%03d-a", page), AddTime: t0},
				{InfoHash: fmt.Sprintf("hash-%03d-b", page), AddTime: t1},
			},
		}
	}
	return list
}

func TestFindOfflineTaskPrunesAbsentRecentTaskByAddTime(t *testing.T) {
	const (
		pages    = 200
		baseTime = 1_700_000_000
		step     = 2 * 24 * 60 * 60 // 2 days per task so each page spans >24h
	)
	for _, tc := range []struct {
		name      string
		ascending bool
		wantPages []int64
	}{
		{name: "ascending", ascending: true, wantPages: []int64{1, pages, pages - 1}},
		{name: "descending", ascending: false, wantPages: []int64{1, pages, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := makeTimedOfflinePages(pages, tc.ascending, baseTime, step)
			newestTime := baseTime + int64(pages*2)*step
			var queried []int64
			found, err := findOfflineTask(context.Background(), "deleted-recent", func(_ context.Context, page int64) (*OfflineTaskListResp, error) {
				queried = append(queried, page)
				return list[page-1], nil
			}, newestTime)
			if err != nil || found != nil {
				t.Fatalf("absent recent task = %+v, error = %v", found, err)
			}
			if !reflect.DeepEqual(queried, tc.wantPages) {
				t.Fatalf("queried pages = %v, want %v", queried, tc.wantPages)
			}
		})
	}
}

func TestFindOfflineTaskBinarySearchesMiddlePageByAddTime(t *testing.T) {
	const (
		pages    = 200
		baseTime = 1_700_000_000
		step     = 2 * 24 * 60 * 60
	)
	for _, ascending := range []bool{true, false} {
		name := "ascending"
		if !ascending {
			name = "descending"
		}
		t.Run(name+"/present", func(t *testing.T) {
			list := makeTimedOfflinePages(pages, ascending, baseTime, step)
			targetPage := 117
			target := list[targetPage-1].Tasks[0]
			var queried int
			found, err := findOfflineTask(context.Background(), target.InfoHash, func(_ context.Context, page int64) (*OfflineTaskListResp, error) {
				queried++
				return list[page-1], nil
			}, target.AddTime+3600)
			if err != nil || found == nil || found.InfoHash != target.InfoHash {
				t.Fatalf("middle task = %+v, error = %v", found, err)
			}
			if queried > 16 {
				t.Fatalf("binary search queried %d pages on %d-page list", queried, pages)
			}
		})
		t.Run(name+"/absent", func(t *testing.T) {
			list := makeTimedOfflinePages(pages, ascending, baseTime, step)
			targetTime := list[116].Tasks[0].AddTime
			var queried int
			found, err := findOfflineTask(context.Background(), "deleted-middle", func(_ context.Context, page int64) (*OfflineTaskListResp, error) {
				queried++
				return list[page-1], nil
			}, targetTime)
			if err != nil || found != nil {
				t.Fatalf("absent middle task = %+v, error = %v", found, err)
			}
			if queried > 16 {
				t.Fatalf("absent binary search queried %d pages on %d-page list", queried, pages)
			}
		})
	}
}

func TestFindOfflineTaskFallsBackToFullScanWhenAddTimeUnordered(t *testing.T) {
	const (
		pages    = 12
		baseTime = 1_700_000_000
		step     = 2 * 24 * 60 * 60
	)
	list := makeTimedOfflinePages(pages, true, baseTime, step)
	// Break monotonicity on page 11 and place the target on page 5 outside the
	// recent time window; the search must detect the disorder and still find it.
	list[10].Tasks[0].AddTime = baseTime + int64(pages*4)*step
	list[4].Tasks[1].InfoHash = "out-of-order-target"
	newestTime := baseTime + int64(pages*2)*step
	found, err := findOfflineTask(context.Background(), "out-of-order-target", func(_ context.Context, page int64) (*OfflineTaskListResp, error) {
		return list[page-1], nil
	}, newestTime)
	if err != nil || found == nil || found.InfoHash != "out-of-order-target" {
		t.Fatalf("unordered fallback lost target: found=%+v err=%v", found, err)
	}
}

func TestFindOfflineTaskDoesNotTurnQueryFailureIntoAbsence(t *testing.T) {
	queryErr := errors.New("page unavailable")
	_, err := findOfflineTask(context.Background(), "wanted", func(_ context.Context, p int64) (*OfflineTaskListResp, error) {
		if p == 1 {
			return &OfflineTaskListResp{Page: 1, PageCount: 2, Count: 2, Tasks: []OfflineTask{{InfoHash: "a"}}}, nil
		}
		return nil, queryErr
	})
	if !errors.Is(err, queryErr) {
		t.Fatalf("missing page error lost: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = findOfflineTask(ctx, "wanted", func(context.Context, int64) (*OfflineTaskListResp, error) {
		t.Fatal("query sent after cancellation")
		return nil, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled query returned %v", err)
	}
}

func TestOfflineAccountChangeWaitsForBoundOperation(t *testing.T) {
	for _, test := range []struct{ action, operation string }{
		{"drop", "query"}, {"init", "query"},
		{"drop", "prepare"}, {"init", "prepare"},
	} {
		t.Run(test.action+"/"+test.operation, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			var calls atomic.Int32
			d := newOfflineTestDriver(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				close(started)
				<-release
				_, _ = io.WriteString(w, `{"state":true,"data":{"page":1,"page_count":1,"count":1,"tasks":[{"info_hash":"wanted","status":2}]}}`)
			})
			queryDone := make(chan error, 1)
			go func() {
				if test.operation == "query" {
					_, err := d.GetOfflineTaskForAccount(context.Background(), "12345", "wanted")
					queryDone <- err
					return
				}
				queryDone <- d.WithOfflineAccount(context.Background(), "12345", func() error {
					close(started)
					<-release
					return nil
				})
			}()
			<-started
			actionStarted := make(chan struct{})
			actionDone := make(chan error, 1)
			go func() {
				close(actionStarted)
				if test.action == "drop" {
					actionDone <- d.Drop(context.Background())
				} else {
					// Missing credentials fail before Init can make any request.
					actionDone <- d.Init(context.Background())
				}
			}()
			<-actionStarted
			select {
			case err := <-actionDone:
				close(release)
				t.Fatalf("account changed while its operation was in flight: %v", err)
			case <-time.After(25 * time.Millisecond):
			}
			if d.AccountID() != "12345" {
				t.Error("account ID changed before the bound request completed")
			}
			close(release)
			if err := <-queryDone; err != nil {
				t.Fatal(err)
			}
			if err := <-actionDone; (err != nil) != (test.action == "init") {
				t.Fatalf("%s returned %v", test.action, err)
			}
			if got := d.AccountID(); got != "" {
				t.Fatalf("%s left stale account ID %q", test.action, got)
			}
			if _, err := d.GetOfflineTaskForAccount(context.Background(), "12345", "wanted"); err == nil {
				t.Error("new request accepted stale account binding")
			}
			if err := d.WithOfflineAccount(context.Background(), "12345", func() error {
				t.Error("directory preparation accepted stale account binding")
				return nil
			}); err == nil {
				t.Error("directory preparation did not report stale account binding")
			}
			var wantCalls int32
			if test.operation == "query" {
				wantCalls = 1
			}
			if calls.Load() != wantCalls {
				t.Fatalf("requests = %d, want %d", calls.Load(), wantCalls)
			}
		})
	}
}

func TestOfflineLookupRejectsMalformedHTTPResponse(t *testing.T) {
	for _, body := range []string{`{}`, `{"state":true,"data":{}}`, `{"state":true,"data":null}`} {
		t.Run(fmt.Sprintf("response-%d", len(body)), func(t *testing.T) {
			d := newOfflineTestDriver(func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(w, strings.NewReader(body)) })
			got, err := d.GetOfflineTask(context.Background(), "wanted")
			if err == nil || got != nil {
				t.Fatalf("invalid response declared absence: task=%+v error=%v", got, err)
			}
		})
	}
}

func TestOfflineAddReceiptFlexibleCodeUnmarshal(t *testing.T) {
	raw := `[
		{"state":false,"code":10008,"message":"num","url":"magnet:?xt=urn:btih:1"},
		{"state":false,"code":"10008","message":"str-num","url":"magnet:?xt=urn:btih:2"},
		{"state":false,"code":"","message":"empty-str","url":"magnet:?xt=urn:btih:3"},
		{"state":false,"code":"ERR_QUOTA","message":"non-numeric","url":"magnet:?xt=urn:btih:4"},
		{"state":true,"code":null,"info_hash":"h5","url":"magnet:?xt=urn:btih:5"}
	]`
	var receipts []OfflineAddReceipt
	if err := json.Unmarshal([]byte(raw), &receipts); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	wantCodes := []FlexibleInt64{10008, 10008, 0, 0, 0}
	if len(receipts) != len(wantCodes) {
		t.Fatalf("receipts len = %d, want %d", len(receipts), len(wantCodes))
	}
	for i, want := range wantCodes {
		if receipts[i].Code != want {
			t.Errorf("receipts[%d].Code = %d, want %d", i, receipts[i].Code, want)
		}
	}
}

func TestAddOfflineTasksForAccountDispatchFilter(t *testing.T) {
	var sent string
	storage := newOfflineTestDriver(func(writer http.ResponseWriter, request *http.Request) {
		sent = request.FormValue("urls")
		_, _ = io.WriteString(writer, `{"state":true,"data":[]}`)
	})
	uris := []string{"magnet:first", "magnet:canceled", "magnet:last"}
	ctx := WithOfflineDispatch(context.Background(), func(index int) bool { return index != 1 })
	_, err := storage.AddOfflineTasksForAccount(ctx, "12345", uris, &model.Object{ID: "987", IsFolder: true})
	if err != nil || sent != "magnet:first\nmagnet:last" {
		t.Fatalf("outgoing urls=%q err=%v", sent, err)
	}
}

func TestAddOfflineTasksForAccountCancellationBetweenChunks(t *testing.T) {
	uris := make([]string, 101)
	for index := range uris {
		uris[index] = fmt.Sprintf("magnet:?xt=urn:btih:%040x", index+1)
	}
	var requests []string
	entered, release := make(chan struct{}), make(chan struct{})
	storage := newOfflineTestDriver(func(writer http.ResponseWriter, request *http.Request) {
		requests = append(requests, request.FormValue("urls"))
		if len(requests) == 1 {
			close(entered)
			<-release
		}
		_, _ = io.WriteString(writer, `{"state":true,"data":[]}`)
	})
	tail, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := WithOfflineDispatch(context.Background(), func(index int) bool {
		return index != 100 || tail.Err() == nil
	})
	done := make(chan error, 1)
	go func() {
		_, err := storage.AddOfflineTasksForAccount(ctx, "12345", uris, &model.Object{ID: "987", IsFolder: true})
		done <- err
	}()
	<-entered
	cancel()
	close(release)
	if err := <-done; err != nil || len(requests) != 1 || requests[0] != strings.Join(uris[:100], "\n") {
		t.Fatalf("outgoing requests=%d sent tail=%v err=%v", len(requests), strings.Contains(requests[0], uris[100]), err)
	}
}

func TestAddOfflineTasksForAccountChunksLargeBatches(t *testing.T) {
	const total = 250
	uris := make([]string, total)
	for i := range total {
		uris[i] = fmt.Sprintf("magnet:?xt=urn:btih:%040x", i+1)
	}
	var chunkSizes []int
	d := newOfflineTestDriver(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(r.Form.Get("urls"), "\n")
		chunkSizes = append(chunkSizes, len(lines))
		resp := make([]map[string]any, 0, len(lines))
		for _, u := range lines {
			resp = append(resp, map[string]any{
				"state":     true,
				"info_hash": "hash-" + u[len(u)-8:],
				"url":       u,
			})
		}
		body, _ := json.Marshal(map[string]any{"state": true, "data": resp})
		_, _ = w.Write(body)
	})
	receipts, err := d.AddOfflineTasksForAccount(context.Background(), "12345", uris, &model.Object{ID: "987", IsFolder: true})
	if err != nil {
		t.Fatalf("AddOfflineTasksForAccount() error = %v", err)
	}
	if !reflect.DeepEqual(chunkSizes, []int{100, 100, 50}) {
		t.Fatalf("chunk sizes = %v, want [100 100 50]", chunkSizes)
	}
	if len(receipts) != total {
		t.Fatalf("receipts len = %d, want %d", len(receipts), total)
	}

	// Refusal on chunk 2 preserves chunk 1 receipts and synthesizes rejections for remaining URIs.
	var calls int
	d2 := newOfflineTestDriver(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(r.Form.Get("urls"), "\n")
		if calls == 1 {
			resp := make([]map[string]any, 0, len(lines))
			for _, u := range lines {
				resp = append(resp, map[string]any{"state": true, "info_hash": "h-" + u[len(u)-8:], "url": u})
			}
			body, _ := json.Marshal(map[string]any{"state": true, "data": resp})
			_, _ = w.Write(body)
			return
		}
		_, _ = io.WriteString(w, `{"state":false,"code":10008,"message":"quota exceeded"}`)
	})
	receipts, err = d2.AddOfflineTasksForAccount(context.Background(), "12345", uris, &model.Object{ID: "987", IsFolder: true})
	if err != nil {
		t.Fatalf("chunk 2 refusal returned aggregate error: %v", err)
	}
	if calls != 2 || len(receipts) != total {
		t.Fatalf("calls = %d, receipts = %d; want 2 and %d", calls, len(receipts), total)
	}
	if receipts[99].State == nil || !*receipts[99].State || receipts[100].State == nil || *receipts[100].State || receipts[100].Code != 10008 {
		t.Fatalf("unexpected chunk boundary receipts: [99]=%+v [100]=%+v", receipts[99], receipts[100])
	}
}

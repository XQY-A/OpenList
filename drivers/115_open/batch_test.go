package _115_open

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	sdk "github.com/OpenListTeam/115-sdk-go"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"golang.org/x/time/rate"
)

func Test115PathLookupErrors(t *testing.T) {
	for _, fixture := range []struct {
		name, response string
		missing        bool
	}{
		{"limited", `{"state":false,"code":429001,"message":"slow down"}`, false},
		{"missing", `{"state":false,"code":430004,"message":"missing"}`, true},
		{"empty", `{"state":true,"data":[]}`, true},
		{"malformed", `{"state":true,"data":{}}`, false},
		{"network", "", false},
		{"found", `{"state":true,"data":{"file_id":"42","file_name":"episode","file_category":"1","utime":"1700000000"}}`, false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			writes := 0
			storage := newOfflineTestDriver(func(writer http.ResponseWriter, request *http.Request) {
				switch {
				case request.Method == http.MethodGet:
					_, _ = io.WriteString(writer, `{"state":true,"count":0,"data":[]}`)
				case request.FormValue("path") != "":
					_, _ = io.WriteString(writer, fixture.response)
				default:
					writes++
					_, _ = io.WriteString(writer, `{"state":true,"data":[]}`)
				}
			})
			storage.parentPath = "/"
			storage.PageSize = 100
			if fixture.name == "network" {
				storage.client.SetHttpClient(&http.Client{Transport: offlineTestTransport(func(*http.Request) (*http.Response, error) {
					return nil, context.DeadlineExceeded
				})})
			}
			_, err := storage.Get(context.Background(), "/episode")
			if errs.IsObjectNotFound(err) != fixture.missing {
				t.Errorf("missing=%v err=%v", fixture.missing, err)
			}
			var refusal *sdk.Error
			if fixture.name == "limited" && (!errors.As(err, &refusal) || refusal.Code != 429001) {
				t.Errorf("lost SDK rejection: %v", err)
			}
			err = op.Remove(context.Background(), storage, "/episode")
			if fixture.name == "found" {
				if err != nil || writes != 1 {
					t.Fatalf("normal removal err=%v writes=%d", err, writes)
				}
			} else if (err == nil) != fixture.missing || writes != 0 {
				t.Fatalf("removal err=%v writes=%d", err, writes)
			}
		})
	}
}

func Test115ListRejectsIncompletePages(t *testing.T) {
	calls := 0
	storage := newOfflineTestDriver(func(writer http.ResponseWriter, request *http.Request) {
		calls++
		if calls == 1 {
			_, _ = io.WriteString(writer, `{"state":true,"count":2,"data":[{"fid":"1","fn":"one","fc":"1"}]}`)
		} else {
			if request.URL.Query().Get("offset") != "1" {
				t.Error("skipped an unlisted file")
			}
			_, _ = io.WriteString(writer, `{"state":true,"count":2,"offset":1,"data":[{"fid":"1","fn":"one","fc":"1"}]}`)
		}
	})
	storage.PageSize = 100
	if _, err := storage.List(context.Background(), &Obj{Fid: "0"}, model.ListArgs{Refresh: true}); err == nil {
		t.Fatal("duplicate page treated as complete")
	}
}

func Test115MutationChunkOutcome(t *testing.T) {
	for _, operation := range []string{"move", "remove"} {
		for _, refused := range []bool{true, false} {
			calls := 0
			storage := newOfflineTestDriver(func(writer http.ResponseWriter, request *http.Request) {
				calls++
				if calls == 1 {
					_, _ = io.WriteString(writer, `{"state":true,"data":[]}`)
				} else if refused {
					_, _ = io.WriteString(writer, `{"state":false,"code":9901,"message":"rejected"}`)
				} else {
					_, _ = io.WriteString(writer, "{")
				}
			})
			objects := make([]model.Obj, 201)
			for index := range objects {
				objects[index] = &Obj{Fid: fmt.Sprint(index + 1), Pid: "parent"}
			}
			var results []error
			var err error
			if operation == "move" {
				results, err = storage.MoveBatch(context.Background(), objects, &Obj{Fid: "dst"})
			} else {
				results, err = storage.RemoveBatch(context.Background(), objects)
			}
			if err != nil || calls != 2 || len(results) != 201 || results[99] != nil {
				t.Fatalf("%s err=%v calls=%d len=%d", operation, err, calls, len(results))
			}
			status := "unknown"
			if refused {
				status = "failed"
			}
			for index, want := range map[int]string{100: status, 199: status, 200: "not_sent"} {
				var outcome interface{ BatchStatus() string }
				if !errors.As(results[index], &outcome) || outcome.BatchStatus() != want {
					t.Errorf("%s index=%d err=%v want=%s", operation, index, results[index], want)
				}
			}
		}
	}
}

type open115BatchRoundTripper func(*http.Request) (*http.Response, error)

func (roundTripper open115BatchRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTripper(request)
}

func useOpen115BatchResponse(t *testing.T, d *Open115, response func(*http.Request) string) {
	t.Helper()
	d.client.SetHttpClient(&http.Client{Transport: open115BatchRoundTripper(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(response(request))),
			Request:    request,
		}, nil
	})})
}

func TestMoveBatchSubmitsIDsAndMapsPartialResults(t *testing.T) {
	d := newTestDriver(t, "", "")
	requestCount := 0
	useOpen115BatchResponse(t, d, func(request *http.Request) string {
		requestCount++
		if request.URL.Path != "/open/ufile/move" {
			t.Errorf("request path = %q, want /open/ufile/move", request.URL.Path)
		}
		if err := request.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		if got := request.Form.Get("file_ids"); got != "move-a,move-b" {
			t.Errorf("file_ids = %q, want move-a,move-b", got)
		}
		if got := request.Form.Get("to_cid"); got != "destination" {
			t.Errorf("to_cid = %q, want destination", got)
		}
		return "{\"state\":true,\"data\":[\"move-a\"]}"
	})
	results, err := d.MoveBatch(context.Background(), []model.Obj{
		&Obj{Fid: "move-a"},
		&Obj{Fid: "move-b"},
		&Obj{Fid: "move-a"},
	}, &Obj{Fid: "destination"})
	if err != nil {
		t.Fatalf("MoveBatch() error = %v", err)
	}
	if requestCount != 1 {
		t.Fatalf("request count = %d, want 1", requestCount)
	}
	if len(results) != 3 || results[0] != nil || results[1] == nil || results[2] != nil {
		t.Fatalf("MoveBatch() results = %#v, want success, partial failure, duplicate success", results)
	}
}

func TestMoveBatchOfficialEmptyDataMeansAccepted(t *testing.T) {
	d := newTestDriver(t, "", "")
	useOpen115BatchResponse(t, d, func(*http.Request) string {
		return "{\"state\":true,\"data\":[]}"
	})
	results, err := d.MoveBatch(context.Background(), []model.Obj{
		&Obj{Fid: "move-a"},
		&Obj{Fid: "move-b"},
	}, &Obj{Fid: "destination"})
	if err != nil || len(results) != 2 || results[0] != nil || results[1] != nil {
		t.Fatalf("MoveBatch() = (%#v, %v), want both items accepted", results, err)
	}
}

func TestMoveBatchRequestErrorAppliesToEveryObject(t *testing.T) {
	d := newTestDriver(t, "", "")
	useOpen115BatchResponse(t, d, func(*http.Request) string {
		return "{\"state\":false,\"message\":\"mock rejection\"}"
	})
	results, err := d.MoveBatch(context.Background(), []model.Obj{
		&Obj{Fid: "move-a"},
		&Obj{Fid: "move-b"},
	}, &Obj{Fid: "destination"})
	if err == nil {
		t.Fatal("MoveBatch() error = nil, want API request error")
	}
	if len(results) != 0 {
		t.Fatalf("MoveBatch() results = %#v, want no per-object confirmation", results)
	}
}

func TestMoveBatchMapsRecordFailuresAndIDKeyedResults(t *testing.T) {
	for _, tt := range []struct {
		name     string
		response string
	}{
		{
			name:     "record message",
			response: "{\"state\":true,\"data\":[{\"file_id\":\"move-a\",\"message\":\"denied\"},{\"file_id\":\"move-b\",\"success\":true}]}",
		},
		{
			name:     "per ID state",
			response: "{\"state\":true,\"data\":{\"move-a\":{\"state\":false,\"message\":\"denied\"},\"move-b\":{\"state\":true}}}",
		},
		{
			name:     "single object record",
			response: "{\"state\":true,\"data\":{\"file_id\":\"move-a\",\"message\":\"denied\"}}",
		},
		{
			name:     "unrecognized result",
			response: "{\"state\":true,\"data\":{\"unexpected\":true}}",
		},
		{
			name:     "request success without per ID confirmation",
			response: "{\"state\":true,\"data\":true}",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := newTestDriver(t, "", "")
			useOpen115BatchResponse(t, d, func(*http.Request) string {
				return tt.response
			})
			results, err := d.MoveBatch(context.Background(), []model.Obj{
				&Obj{Fid: "move-a"},
				&Obj{Fid: "move-b"},
			}, &Obj{Fid: "destination"})
			if err != nil {
				t.Fatalf("MoveBatch() request error = %v", err)
			}
			if len(results) != 2 || results[0] == nil {
				t.Fatalf("MoveBatch() results = %#v, want an error for any unrecognized response item", results)
			}
			if tt.name == "unrecognized result" || tt.name == "request success without per ID confirmation" || tt.name == "single object record" {
				if results[1] == nil {
					t.Fatalf("MoveBatch() results = %#v, want an error for the unconfirmed item", results)
				}
			} else if results[1] != nil {
				t.Fatalf("MoveBatch() results = %#v, want second item success", results)
			}
		})
	}
}

func TestMoveBatchEmptyInputMakesNoRequests(t *testing.T) {
	d := newTestDriver(t, "", "")
	requestCount := 0
	useOpen115BatchResponse(t, d, func(*http.Request) string {
		requestCount++
		return "{\"state\":true,\"data\":[]}"
	})
	results, err := d.MoveBatch(context.Background(), nil, &Obj{Fid: "destination"})
	if err != nil || len(results) != 0 {
		t.Fatalf("MoveBatch(nil) = (%#v, %v), want empty results and nil error", results, err)
	}
	if requestCount != 0 {
		t.Fatalf("request count = %d, want 0", requestCount)
	}
}

func TestRemoveBatchGroupsParentsAndPreservesDuplicateResults(t *testing.T) {
	d := newTestDriver(t, "", "")
	requests := make([]url.Values, 0, 2)
	useOpen115BatchResponse(t, d, func(request *http.Request) string {
		if request.URL.Path != "/open/ufile/delete" {
			t.Errorf("request path = %q, want /open/ufile/delete", request.URL.Path)
		}
		if err := request.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		form := request.Form
		requests = append(requests, url.Values{
			"file_ids":  []string{form.Get("file_ids")},
			"parent_id": []string{form.Get("parent_id")},
		})
		if form.Get("parent_id") == "parent-a" {
			return "{\"state\":true,\"data\":[\"remove-a\"]}"
		}
		return "{\"state\":true,\"data\":[\"remove-c\"]}"
	})
	results, err := d.RemoveBatch(context.Background(), []model.Obj{
		&Obj{Fid: "remove-a", Pid: "parent-a"},
		&Obj{Fid: "remove-b", Pid: "parent-a"},
		&Obj{Fid: "remove-c", Pid: "parent-b"},
		&Obj{Fid: "remove-a", Pid: "parent-a"},
	})
	if err != nil {
		t.Fatalf("RemoveBatch() request error = %v", err)
	}
	if len(requests) != 2 {
		t.Fatalf("request count = %d, want 2 parent groups", len(requests))
	}
	if got := requests[0].Get("file_ids"); got != "remove-a,remove-b" {
		t.Errorf("first file_ids = %q, want remove-a,remove-b", got)
	}
	if got := requests[0].Get("parent_id"); got != "parent-a" {
		t.Errorf("first parent_id = %q, want parent-a", got)
	}
	if got := requests[1].Get("file_ids"); got != "remove-c" {
		t.Errorf("second file_ids = %q, want remove-c", got)
	}
	if got := requests[1].Get("parent_id"); got != "parent-b" {
		t.Errorf("second parent_id = %q, want parent-b", got)
	}
	if len(results) != 4 || results[0] != nil || results[1] == nil || results[2] != nil || results[3] != nil {
		t.Fatalf("RemoveBatch() results = %#v, want success, partial failure, confirmed group, duplicate success", results)
	}
}

func TestRemoveBatchEmptyInputMakesNoRequests(t *testing.T) {
	d := newTestDriver(t, "", "")
	requestCount := 0
	useOpen115BatchResponse(t, d, func(*http.Request) string {
		requestCount++
		return "{\"state\":true,\"data\":[]}"
	})
	results, err := d.RemoveBatch(context.Background(), nil)
	if err != nil || len(results) != 0 {
		t.Fatalf("RemoveBatch(nil) = (%#v, %v), want empty results and nil error", results, err)
	}
	if requestCount != 0 {
		t.Fatalf("request count = %d, want 0", requestCount)
	}
}

func TestRemoveBatchRequestErrorMapsToParentGroup(t *testing.T) {
	d := newTestDriver(t, "", "")
	useOpen115BatchResponse(t, d, func(*http.Request) string {
		return "{\"state\":false,\"message\":\"mock rejection\"}"
	})
	results, err := d.RemoveBatch(context.Background(), []model.Obj{
		&Obj{Fid: "remove-a", Pid: "parent-a"},
		&Obj{Fid: "remove-b", Pid: "parent-a"},
	})
	if err != nil {
		t.Fatalf("RemoveBatch() aggregate error = %v, want per-object results", err)
	}
	if len(results) != 2 || results[0] == nil || results[1] == nil {
		t.Fatalf("RemoveBatch() results = %#v, want request error for both items", results)
	}
}

func TestRemoveBatchRequestFailureMarksPendingParentGroups(t *testing.T) {
	d := newTestDriver(t, "", "")
	requestCount := 0
	useOpen115BatchResponse(t, d, func(*http.Request) string {
		requestCount++
		return "{\"state\":false,\"message\":\"mock rejection\"}"
	})
	results, err := d.RemoveBatch(context.Background(), []model.Obj{
		&Obj{Fid: "remove-a", Pid: "parent-a"},
		&Obj{Fid: "remove-b", Pid: "parent-b"},
		&Obj{Fid: "remove-c", Pid: "parent-b"},
	})
	if err != nil {
		t.Fatalf("RemoveBatch() aggregate error = %v, want per-object results", err)
	}
	if requestCount != 1 {
		t.Fatalf("request count = %d, want only the failed first group to be submitted", requestCount)
	}
	if len(results) != 3 || results[0] == nil || results[1] == nil || results[2] == nil {
		t.Fatalf("RemoveBatch() results = %#v, want current and pending groups to fail", results)
	}
}

func TestRemoveBatchLaterRequestFailurePreservesCompletedGroups(t *testing.T) {
	d := newTestDriver(t, "", "")
	requestCount := 0
	useOpen115BatchResponse(t, d, func(request *http.Request) string {
		requestCount++
		if err := request.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		if request.Form.Get("parent_id") == "parent-a" {
			return "{\"state\":true,\"data\":[\"remove-a\"]}"
		}
		return "{\"state\":false,\"message\":\"mock rejection\"}"
	})
	results, err := d.RemoveBatch(context.Background(), []model.Obj{
		&Obj{Fid: "remove-a", Pid: "parent-a"},
		&Obj{Fid: "remove-b", Pid: "parent-b"},
		&Obj{Fid: "remove-c", Pid: "parent-c"},
	})
	if err != nil {
		t.Fatalf("RemoveBatch() aggregate error = %v, want per-object results", err)
	}
	if requestCount != 2 {
		t.Fatalf("request count = %d, want success group and failing group only", requestCount)
	}
	if len(results) != 3 || results[0] != nil || results[1] == nil || results[2] == nil {
		t.Fatalf("RemoveBatch() results = %#v, want prior success preserved and current and pending groups failed", results)
	}
}

func TestRemoveBatchLimitFailureMarksPendingParentGroups(t *testing.T) {
	d := newTestDriver(t, "", "")
	d.limiter = rate.NewLimiter(rate.Limit(0), 0)
	requestCount := 0
	useOpen115BatchResponse(t, d, func(*http.Request) string {
		requestCount++
		return "{\"state\":true,\"data\":[\"remove-a\"]}"
	})
	results, err := d.RemoveBatch(context.Background(), []model.Obj{
		&Obj{Fid: "remove-a", Pid: "parent-a"},
		&Obj{Fid: "remove-b", Pid: "parent-b"},
	})
	if err != nil {
		t.Fatalf("RemoveBatch() aggregate error = %v, want per-object results", err)
	}
	if requestCount != 0 {
		t.Fatalf("request count = %d, want no API request after WaitLimit failure", requestCount)
	}
	if len(results) != 2 || results[0] == nil || results[1] == nil {
		t.Fatalf("RemoveBatch() results = %#v, want current and pending groups to fail", results)
	}
}

func TestRemoveBatchOfficialEmptyDataMeansAccepted(t *testing.T) {
	d := newTestDriver(t, "", "")
	useOpen115BatchResponse(t, d, func(*http.Request) string {
		return "{\"state\":true,\"data\":[]}"
	})
	results, err := d.RemoveBatch(context.Background(), []model.Obj{
		&Obj{Fid: "remove-a", Pid: "parent-a"},
		&Obj{Fid: "remove-b", Pid: "parent-a"},
	})
	if err != nil || len(results) != 2 || results[0] != nil || results[1] != nil {
		t.Fatalf("RemoveBatch() = (%#v, %v), want both items accepted", results, err)
	}
}

func TestMoveBatchCompatibleEmptyResponses(t *testing.T) {
	for _, tt := range []struct {
		name     string
		response string
	}{
		{name: "null data", response: `{"state":true,"data":null}`},
		{name: "empty object", response: `{"state":true,"data":{}}`},
		{name: "empty string", response: `{"state":true,"data":""}`},
		{name: "empty failed_ids", response: `{"state":true,"data":{"failed_ids":[]}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := newTestDriver(t, "", "")
			useOpen115BatchResponse(t, d, func(*http.Request) string {
				return tt.response
			})
			results, err := d.MoveBatch(context.Background(), []model.Obj{
				&Obj{Fid: "move-a"},
				&Obj{Fid: "move-b"},
			}, &Obj{Fid: "destination"})
			if err != nil || len(results) != 2 || results[0] != nil || results[1] != nil {
				t.Fatalf("MoveBatch(%s) = (%#v, %v), want both items accepted", tt.name, results, err)
			}
		})
	}
}

func TestMoveBatchChunksLargeRequests(t *testing.T) {
	d := newTestDriver(t, "", "")
	const total = 250
	objs := make([]model.Obj, total)
	for i := range total {
		objs[i] = &Obj{Fid: fmt.Sprintf("move-%03d", i)}
	}
	var chunkSizes []int
	useOpen115BatchResponse(t, d, func(request *http.Request) string {
		if err := request.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		ids := strings.Split(request.Form.Get("file_ids"), ",")
		chunkSizes = append(chunkSizes, len(ids))
		return `{"state":true,"data":[]}`
	})
	results, err := d.MoveBatch(context.Background(), objs, &Obj{Fid: "destination"})
	if err != nil {
		t.Fatalf("MoveBatch() error = %v", err)
	}
	if len(chunkSizes) != 3 || chunkSizes[0] != 100 || chunkSizes[1] != 100 || chunkSizes[2] != 50 {
		t.Fatalf("chunk sizes = %v, want [100 100 50]", chunkSizes)
	}
	for i, itemErr := range results {
		if itemErr != nil {
			t.Fatalf("results[%d] = %v, want nil", i, itemErr)
		}
	}

	// Failure on second chunk preserves first chunk results and marks remaining items failed.
	calls := 0
	useOpen115BatchResponse(t, d, func(*http.Request) string {
		calls++
		if calls == 1 {
			return `{"state":true,"data":[]}`
		}
		return `{"state":false,"message":"chunk 2 rejected"}`
	})
	results, err = d.MoveBatch(context.Background(), objs, &Obj{Fid: "destination"})
	if err != nil {
		t.Fatalf("MoveBatch() aggregate error = %v, want nil with per-item errors", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
	if results[99] != nil || results[100] == nil || results[249] == nil {
		t.Fatalf("unexpected chunk failure results: [99]=%v [100]=%v [249]=%v", results[99], results[100], results[249])
	}
}

func TestRemoveBatchChunksLargeParentGroup(t *testing.T) {
	d := newTestDriver(t, "", "")
	const total = 250
	objs := make([]model.Obj, total)
	for i := range total {
		objs[i] = &Obj{Fid: fmt.Sprintf("del-%03d", i), Pid: "parent-big"}
	}
	var chunkSizes []int
	useOpen115BatchResponse(t, d, func(request *http.Request) string {
		if err := request.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		ids := strings.Split(request.Form.Get("file_ids"), ",")
		chunkSizes = append(chunkSizes, len(ids))
		return `{"state":true,"data":[]}`
	})
	results, err := d.RemoveBatch(context.Background(), objs)
	if err != nil {
		t.Fatalf("RemoveBatch() error = %v", err)
	}
	if len(chunkSizes) != 3 || chunkSizes[0] != 100 || chunkSizes[1] != 100 || chunkSizes[2] != 50 {
		t.Fatalf("chunk sizes = %v, want [100 100 50]", chunkSizes)
	}
	for i, itemErr := range results {
		if itemErr != nil {
			t.Fatalf("results[%d] = %v, want nil", i, itemErr)
		}
	}

	// Failure on second chunk preserves chunk 1 and marks chunks 2 & 3 failed.
	calls := 0
	useOpen115BatchResponse(t, d, func(*http.Request) string {
		calls++
		if calls == 1 {
			return `{"state":true,"data":[]}`
		}
		return `{"state":false,"message":"chunk 2 rejected"}`
	})
	results, err = d.RemoveBatch(context.Background(), objs)
	if err != nil {
		t.Fatalf("RemoveBatch() aggregate error = %v", err)
	}
	if calls != 2 || results[99] != nil || results[100] == nil || results[249] == nil {
		t.Fatalf("unexpected chunk failure: calls=%d [99]=%v [100]=%v [249]=%v", calls, results[99], results[100], results[249])
	}
}

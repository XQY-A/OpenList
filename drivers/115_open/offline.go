package _115_open

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	sdk "github.com/OpenListTeam/115-sdk-go"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

// FlexibleFloat64 unmarshals numeric JSON values whether 115 Open returns
// integers, decimals, quoted numeric strings, empty strings, or null.
type FlexibleFloat64 float64

func (f *FlexibleFloat64) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if s[0] == '"' {
		var raw string
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		raw = strings.TrimSpace(raw)
		if raw == "" {
			*f = 0
			return nil
		}
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("invalid float value %q", raw)
		}
		*f = FlexibleFloat64(v)
		return nil
	}
	var v float64
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("invalid float value %s", s)
	}
	*f = FlexibleFloat64(v)
	return nil
}

// FlexibleInt64 unmarshals integer JSON values whether 115 Open returns
// numbers, quoted numeric strings, empty strings, non-numeric strings, or null.
type FlexibleInt64 int64

func (v *FlexibleInt64) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*v = 0
		return nil
	}
	if s[0] == '"' {
		var raw string
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		raw = strings.TrimSpace(raw)
		if raw == "" {
			*v = 0
			return nil
		}
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			*v = FlexibleInt64(n)
			return nil
		}
		if f, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			*v = FlexibleInt64(int64(f))
			return nil
		}
		*v = 0
		return nil
	}
	var n int64
	if err := json.Unmarshal(data, &n); err == nil {
		*v = FlexibleInt64(n)
		return nil
	}
	var f float64
	if err := json.Unmarshal(data, &f); err != nil {
		return err
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return fmt.Errorf("invalid integer value %s", s)
	}
	*v = FlexibleInt64(int64(f))
	return nil
}

// OfflineTaskListResp mirrors sdk.OfflineTaskListResp while tolerating
// fractional or string-encoded percentDone values returned by 115 Open.
type OfflineTaskListResp struct {
	Page      int           `json:"page"`
	PageCount int           `json:"page_count"`
	Count     int           `json:"count"`
	Tasks     []OfflineTask `json:"tasks"`
}

// OfflineTask mirrors sdk.OfflineTask with FlexibleFloat64 for PercentDone
// because 115 Open returns fractional percentages (e.g. 69.2703) while a task
// is downloading.
type OfflineTask struct {
	InfoHash     string          `json:"info_hash"`
	AddTime      int64           `json:"add_time"`
	PercentDone  FlexibleFloat64 `json:"percentDone"`
	Size         int64           `json:"size"`
	Name         string          `json:"name"`
	LastUpdate   int64           `json:"last_update"`
	FileID       string          `json:"file_id"`
	DeleteFileID string          `json:"delete_file_id"`
	Status       int             `json:"status"`
	URL          string          `json:"url"`
	WpPathID     string          `json:"wp_path_id"`
	Def2         int             `json:"def2"`
	PlayLong     int             `json:"play_long"`
	CanAppeal    int             `json:"can_appeal"`
}

func (t *OfflineTask) IsTodo() bool {
	return t.Status == 0
}

func (t *OfflineTask) IsRunning() bool {
	return t.Status == 1
}

func (t *OfflineTask) IsDone() bool {
	return t.Status == 2
}

func (t *OfflineTask) IsFailed() bool {
	return t.Status == -1
}

func (t *OfflineTask) GetStatus() string {
	if t.IsTodo() {
		return "Ready to start offline download"
	}
	if t.IsDone() {
		return "Offline download completed"
	}
	if t.IsFailed() {
		return "Offline download failed"
	}
	if t.IsRunning() {
		return "Offline task downloading"
	}
	return fmt.Sprintf("Unknown status: %d", t.Status)
}

// OfflineTaskRejectedError means this attempt is known not to have been
// accepted. Other submission errors may have lost a successful cloud receipt
// and must not be retried by submitting the URL again.
type OfflineTaskRejectedError struct {
	Err error
}

const OfflineBatchChunkSize = 100

type offlineDispatchKey struct{}

func WithOfflineDispatch(ctx context.Context, filter func(int) bool) context.Context {
	return context.WithValue(ctx, offlineDispatchKey{}, filter)
}

type OfflineAddReceipt struct {
	State    *bool         `json:"state"`
	Code     FlexibleInt64 `json:"code"`
	Message  string        `json:"message"`
	InfoHash string        `json:"info_hash"`
	URL      string        `json:"url"`
}

func (e *OfflineTaskRejectedError) Error() string { return e.Err.Error() }
func (e *OfflineTaskRejectedError) Unwrap() error { return e.Err }

// ErrOfflineAccountChanged identifies a lost account binding, including a
// concurrent Drop or failed Init, without requiring callers to parse messages.
var ErrOfflineAccountChanged = errors.New("115 Open offline account changed")

// AccountID identifies the account from the last successful initialization.
// An empty value means initialization has not completed or the driver was dropped.
func (d *Open115) AccountID() string {
	uid := d.accountID.Load()
	if uid <= 0 {
		return ""
	}
	return strconv.FormatInt(uid, 10)
}

// checkOfflineAccount is called with offlineMu held, so Init cannot replace
// the client between this check and the associated cloud request.
func (d *Open115) checkOfflineAccount(accountID string) error {
	current := d.AccountID()
	if current == "" || d.client == nil {
		return fmt.Errorf("%w: account is not initialized", ErrOfflineAccountChanged)
	}
	if accountID == "" || current != accountID {
		return fmt.Errorf("%w: account no longer matches the offline task", ErrOfflineAccountChanged)
	}
	return nil
}

// WithOfflineAccount keeps directory preparation on the verified account while
// preventing Drop or Init from replacing its client. The callback must honor
// ctx and must not call methods that acquire offlineMu, including this method
// and the bound offline task methods.
func (d *Open115) WithOfflineAccount(ctx context.Context, accountID string, callback func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if callback == nil {
		return errors.New("115 Open account operation is required")
	}
	if err := d.offlineMu.RLock(ctx); err != nil {
		return err
	}
	defer d.offlineMu.RUnlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOfflineAccount(accountID); err != nil {
		return err
	}
	return callback()
}

func (d *Open115) OfflineDownload(ctx context.Context, uris []string, dstDir model.Obj) ([]string, error) {
	if err := d.offlineMu.RLock(ctx); err != nil {
		return nil, err
	}
	defer d.offlineMu.RUnlock()
	if err := d.checkOfflineAccount(d.AccountID()); err != nil {
		return nil, err
	}
	if err := d.WaitLimit(ctx); err != nil {
		return nil, err
	}
	return d.client.AddOfflineTaskURIs(ctx, uris, dstDir.GetID())
}

// AddOfflineTask preserves a single URL's receipt, including definite rejection.
// Persistent tasks should use AddOfflineTaskForAccount to retain their binding.
func (d *Open115) AddOfflineTask(ctx context.Context, uri string, dstDir model.Obj) (string, error) {
	return d.AddOfflineTaskForAccount(ctx, d.AccountID(), uri, dstDir)
}

func (d *Open115) AddOfflineTaskForAccount(ctx context.Context, accountID, uri string, dstDir model.Obj) (string, error) {
	if err := d.offlineMu.RLock(ctx); err != nil {
		return "", &OfflineTaskRejectedError{Err: err}
	}
	defer d.offlineMu.RUnlock()
	if err := d.checkOfflineAccount(accountID); err != nil {
		return "", &OfflineTaskRejectedError{Err: err}
	}
	return d.addOfflineTask(ctx, uri, dstDir)
}

func (d *Open115) AddOfflineTasksForAccount(ctx context.Context, accountID string, uris []string, dstDir model.Obj) ([]OfflineAddReceipt, error) {
	if err := d.offlineMu.RLock(ctx); err != nil {
		return nil, &OfflineTaskRejectedError{Err: err}
	}
	defer d.offlineMu.RUnlock()
	if err := d.checkOfflineAccount(accountID); err != nil {
		return nil, &OfflineTaskRejectedError{Err: err}
	}
	if len(uris) < 2 {
		return nil, &OfflineTaskRejectedError{Err: errors.New("at least two offline URLs are required")}
	}
	return d.addOfflineTaskURIs(ctx, uris, dstDir)
}

func (d *Open115) addOfflineTask(ctx context.Context, uri string, dstDir model.Obj) (string, error) {
	receipts, err := d.addOfflineTaskURIs(ctx, []string{uri}, dstDir)
	if err != nil {
		return "", err
	}
	if len(receipts) != 1 {
		return "", errors.New("115 Open returned no unambiguous offline task receipt")
	}
	receipt := receipts[0]
	if receipt.State == nil || (receipt.URL != "" && receipt.URL != uri) {
		return "", errors.New("115 Open returned an invalid offline task receipt")
	}
	if *receipt.State && strings.TrimSpace(receipt.InfoHash) != "" {
		// The request contains one URL; a unique accepted receipt can omit its
		// URL. Preserve the cloud identifier verbatim rather than deriving it.
		return receipt.InfoHash, nil
	}
	if !*receipt.State && receipt.URL == uri && receipt.InfoHash == "" {
		return "", &OfflineTaskRejectedError{Err: fmt.Errorf("115 Open rejected the offline task (code %d): %s", receipt.Code, receipt.Message)}
	}
	return "", errors.New("115 Open did not return an accepted offline task hash; submission outcome is unknown")
}

func (d *Open115) addOfflineTaskURIs(ctx context.Context, uris []string, dstDir model.Obj) ([]OfflineAddReceipt, error) {
	if len(uris) == 0 {
		return nil, &OfflineTaskRejectedError{Err: errors.New("offline download URLs are required")}
	}
	for _, uri := range uris {
		if strings.TrimSpace(uri) == "" || strings.ContainsAny(uri, "\r\n") {
			return nil, &OfflineTaskRejectedError{Err: errors.New("offline URLs must be non-empty single lines")}
		}
	}
	if dstDir == nil || dstDir.GetID() == "" {
		return nil, &OfflineTaskRejectedError{Err: errors.New("offline download directory ID is required")}
	}
	if err := ctx.Err(); err != nil {
		return nil, &OfflineTaskRejectedError{Err: err}
	}
	allReceipts := make([]OfflineAddReceipt, 0, len(uris))
	rejectedState := false
	appendRejected := func(remURIs []string, code int64, message string) {
		for _, uri := range remURIs {
			state := rejectedState
			allReceipts = append(allReceipts, OfflineAddReceipt{
				State:   &state,
				Code:    FlexibleInt64(code),
				Message: message,
				URL:     uri,
			})
		}
	}
	for start := 0; start < len(uris); start += OfflineBatchChunkSize {
		end := min(start+OfflineBatchChunkSize, len(uris))
		chunk := uris[start:end]
		if err := d.WaitLimit(ctx); err != nil {
			if start == 0 {
				return nil, &OfflineTaskRejectedError{Err: err}
			}
			appendRejected(uris[start:], 0, err.Error())
			return allReceipts, nil
		}
		if filter, ok := ctx.Value(offlineDispatchKey{}).(func(int) bool); ok {
			selected := make([]string, 0, len(chunk))
			for index, uri := range chunk {
				if filter(start + index) {
					selected = append(selected, uri)
				}
			}
			chunk = selected
			if len(chunk) == 0 {
				continue
			}
		}
		var receipts []OfflineAddReceipt
		_, err := d.client.AuthRequest(ctx, sdk.ApiAddOffline, http.MethodPost, &receipts, sdk.ReqWithForm(sdk.Form{
			"urls":       strings.Join(chunk, "\n"),
			"wp_path_id": dstDir.GetID(),
		}))
		if err != nil {
			var refusal *sdk.Error
			if errors.As(err, &refusal) && refusal.Code != 0 {
				if start == 0 {
					return nil, &OfflineTaskRejectedError{Err: err}
				}
				appendRejected(uris[start:], int64(refusal.Code), refusal.Message)
				return allReceipts, nil
			}
			if start == 0 {
				return nil, err
			}
			// Preserve already-accepted receipts from earlier chunks; leave the
			// failed chunk without receipts (unknown) and mark unsent tail chunks
			// as definitely rejected so they are not misclassified as unknown.
			if end < len(uris) {
				appendRejected(uris[end:], 0, err.Error())
			}
			return allReceipts, nil
		}
		allReceipts = append(allReceipts, receipts...)
	}
	return allReceipts, nil
}

func (d *Open115) DeleteOfflineTask(ctx context.Context, infoHash string, deleteFiles bool) error {
	if err := d.offlineMu.RLock(ctx); err != nil {
		return err
	}
	defer d.offlineMu.RUnlock()
	if err := d.checkOfflineAccount(d.AccountID()); err != nil {
		return err
	}
	return d.deleteOfflineTask(ctx, infoHash, deleteFiles)
}

// DeleteOfflineTaskForAccount validates the saved account before deleting the
// cloud record and, when explicitly requested, its downloaded files.
func (d *Open115) DeleteOfflineTaskForAccount(ctx context.Context, accountID, infoHash string, deleteFiles bool) error {
	if err := d.offlineMu.RLock(ctx); err != nil {
		return err
	}
	defer d.offlineMu.RUnlock()
	if err := d.checkOfflineAccount(accountID); err != nil {
		return err
	}
	return d.deleteOfflineTask(ctx, infoHash, deleteFiles)
}

func (d *Open115) deleteOfflineTask(ctx context.Context, infoHash string, deleteFiles bool) error {
	if strings.TrimSpace(infoHash) == "" {
		return errors.New("offline task hash is required")
	}
	if err := d.WaitLimit(ctx); err != nil {
		return err
	}
	return d.client.DeleteOfflineTask(ctx, infoHash, deleteFiles)
}

func (d *Open115) OfflineList(ctx context.Context) (*OfflineTaskListResp, error) {
	if err := d.offlineMu.RLock(ctx); err != nil {
		return nil, err
	}
	defer d.offlineMu.RUnlock()
	if err := d.checkOfflineAccount(d.AccountID()); err != nil {
		return nil, err
	}
	return d.offlineListPage(ctx, 1)
}

func (d *Open115) offlineListPage(ctx context.Context, page int64) (*OfflineTaskListResp, error) {
	if err := d.WaitLimit(ctx); err != nil {
		return nil, err
	}
	// SDK v0.2.6 sends page as GET form data, which Resty omits, and defines
	// OfflineTask.PercentDone as int even though 115 Open returns floats. Use a
	// query parameter and local response types so all pages unmarshal cleanly.
	var resp OfflineTaskListResp
	_, err := d.client.AuthRequest(ctx, sdk.ApiOfflineList, http.MethodGet, &resp, sdk.ReqWithQuery(sdk.Form{
		"page": strconv.FormatInt(page, 10),
	}))
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

const (
	// offlineAddTimeWindow tolerates clock skew, queueing delay, and page
	// boundary ties while pruning out-of-range pages on large 115 lists.
	offlineAddTimeWindow int64 = 24 * 60 * 60
	// offlineAddTimeSkew permits minor multi-node clock skew across adjacent
	// pages without mistaking it for an unsorted list.
	offlineAddTimeSkew int64 = 60
)

// GetOfflineTask returns nil only after a consistent list check proves the hash
// is absent. A changed or malformed page must not authorize cloud cleanup.
func (d *Open115) GetOfflineTask(ctx context.Context, infoHash string) (*OfflineTask, error) {
	return d.GetOfflineTaskForAccount(ctx, d.AccountID(), infoHash)
}

func (d *Open115) GetOfflineTaskForAccount(ctx context.Context, accountID, infoHash string, addedAt ...int64) (*OfflineTask, error) {
	if err := d.offlineMu.RLock(ctx); err != nil {
		return nil, err
	}
	defer d.offlineMu.RUnlock()
	if err := d.checkOfflineAccount(accountID); err != nil {
		return nil, err
	}
	return findOfflineTask(ctx, infoHash, d.offlineListPage, addedAt...)
}

type offlinePageBounds struct {
	minAddTime int64
	maxAddTime int64
	hasAddTime bool
}

type offlinePageSearcher struct {
	ctx       context.Context
	infoHash  string
	listPage  func(context.Context, int64) (*OfflineTaskListResp, error)
	seen      map[string]struct{}
	visited   map[int]offlinePageBounds
	count     int
	pageCount int
}

func (s *offlinePageSearcher) query(page int) (*OfflineTask, error) {
	if _, ok := s.visited[page]; ok {
		return nil, nil
	}
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	resp, err := s.listPage(s.ctx, int64(page))
	if err != nil {
		return nil, fmt.Errorf("failed to query 115 Open offline page %d: %w", page, err)
	}
	if resp == nil || resp.Page != page || resp.Count < 0 || resp.PageCount < 0 {
		return nil, fmt.Errorf("115 Open returned invalid offline pagination at page %d", page)
	}
	if page == 1 {
		s.count, s.pageCount = resp.Count, resp.PageCount
		if s.count == 0 {
			if s.pageCount <= 1 && len(resp.Tasks) == 0 {
				s.visited[page] = offlinePageBounds{}
				return nil, nil
			}
			return nil, errors.New("115 Open returned inconsistent empty offline pagination")
		}
	} else if resp.Count != s.count || resp.PageCount != s.pageCount {
		return nil, errors.New("115 Open offline list changed during pagination; retry the query")
	}
	if s.pageCount < 1 || s.pageCount < page || s.pageCount > s.count || len(resp.Tasks) == 0 {
		return nil, fmt.Errorf("115 Open returned incomplete offline pagination at page %d", page)
	}
	var found *OfflineTask
	bounds := offlinePageBounds{hasAddTime: true}
	for i, item := range resp.Tasks {
		if item.InfoHash == "" {
			return nil, errors.New("115 Open returned an offline task without a hash")
		}
		if _, duplicate := s.seen[item.InfoHash]; duplicate {
			return nil, errors.New("115 Open repeated an offline task during pagination; retry the query")
		}
		s.seen[item.InfoHash] = struct{}{}
		if item.AddTime <= 0 {
			bounds.hasAddTime = false
		} else if i == 0 || item.AddTime < bounds.minAddTime {
			bounds.minAddTime = item.AddTime
		}
		if item.AddTime > bounds.maxAddTime {
			bounds.maxAddTime = item.AddTime
		}
		if item.InfoHash == s.infoHash {
			found = &item
		}
	}
	if len(s.seen) > s.count {
		return nil, errors.New("115 Open offline task count does not match its pages")
	}
	s.visited[page] = bounds
	return found, nil
}

func (s *offlinePageSearcher) detectDirection() int {
	first, ok1 := s.visited[1]
	last, ok2 := s.visited[s.pageCount]
	if !ok1 || !ok2 || !first.hasAddTime || !last.hasAddTime {
		return 0
	}
	if first.maxAddTime <= last.minAddTime+offlineAddTimeSkew && first.minAddTime < last.maxAddTime {
		return 1
	}
	if first.minAddTime+offlineAddTimeSkew >= last.maxAddTime && first.maxAddTime > last.minAddTime {
		return -1
	}
	return 0
}

func (s *offlinePageSearcher) logicalToPhysical(dir, logical int) int {
	if dir > 0 {
		return logical
	}
	return s.pageCount + 1 - logical
}

func (s *offlinePageSearcher) logicalBounds(dir, logical int) (offlinePageBounds, bool) {
	b, ok := s.visited[s.logicalToPhysical(dir, logical)]
	return b, ok
}

func (s *offlinePageSearcher) orderedAt(dir, logical int) bool {
	current, ok := s.logicalBounds(dir, logical)
	if !ok || !current.hasAddTime {
		return false
	}
	for prev := logical - 1; prev >= 1; prev-- {
		if b, ok := s.logicalBounds(dir, prev); ok {
			if !b.hasAddTime || b.maxAddTime > current.minAddTime+offlineAddTimeSkew {
				return false
			}
			break
		}
	}
	for next := logical + 1; next <= s.pageCount; next++ {
		if b, ok := s.logicalBounds(dir, next); ok {
			if !b.hasAddTime || current.maxAddTime > b.minAddTime+offlineAddTimeSkew {
				return false
			}
			break
		}
	}
	return true
}

func (s *offlinePageSearcher) visitLogical(dir, logical int) (*OfflineTask, bool, error) {
	found, err := s.query(s.logicalToPhysical(dir, logical))
	if err != nil || found != nil {
		return found, true, err
	}
	return nil, s.orderedAt(dir, logical), nil
}

func (s *offlinePageSearcher) searchAddTimeWindow(dir int, targetAddTime int64) (*OfflineTask, bool, error) {
	lowTime := targetAddTime - offlineAddTimeWindow
	highTime := targetAddTime + offlineAddTimeWindow
	oldest, _ := s.logicalBounds(dir, 1)
	newest, _ := s.logicalBounds(dir, s.pageCount)

	if newest.minAddTime < lowTime {
		found, ok, err := s.visitLogical(dir, s.pageCount-1)
		if err != nil || found != nil || !ok {
			return found, ok, err
		}
		if prev, _ := s.logicalBounds(dir, s.pageCount-1); prev.maxAddTime < lowTime {
			return nil, true, nil
		}
	}
	if oldest.minAddTime > highTime {
		found, ok, err := s.visitLogical(dir, 2)
		if err != nil || found != nil || !ok {
			return found, ok, err
		}
		if next, _ := s.logicalBounds(dir, 2); next.minAddTime > highTime {
			return nil, true, nil
		}
	}

	start := 1
	if oldest.maxAddTime < lowTime {
		lo, hi := 1, s.pageCount
		if newest.maxAddTime < lowTime {
			hi = s.pageCount - 1
		}
		if newest.minAddTime <= highTime && hi > 1 {
			for step := 1; hi-step > 1; step *= 2 {
				candidate := hi - step
				found, ok, err := s.visitLogical(dir, candidate)
				if err != nil || found != nil || !ok {
					return found, ok, err
				}
				if b, _ := s.logicalBounds(dir, candidate); b.maxAddTime < lowTime {
					lo = candidate
					break
				}
				hi = candidate
			}
		}
		for lo+1 < hi {
			mid := lo + (hi-lo)/2
			found, ok, err := s.visitLogical(dir, mid)
			if err != nil || found != nil || !ok {
				return found, ok, err
			}
			if b, _ := s.logicalBounds(dir, mid); b.maxAddTime < lowTime {
				lo = mid
			} else {
				hi = mid
			}
		}
		start = hi
	}

	for i := start; i <= s.pageCount; i++ {
		found, ok, err := s.visitLogical(dir, i)
		if err != nil || found != nil || !ok {
			return found, ok, err
		}
		if b, _ := s.logicalBounds(dir, i); b.minAddTime > highTime {
			return nil, true, nil
		}
	}
	return nil, true, nil
}

func (s *offlinePageSearcher) scanRemaining() (*OfflineTask, error) {
	high, low := s.pageCount, 2
	takeHigh := true
	for low <= high {
		page := low
		if takeHigh {
			page = high
			high--
		} else {
			low++
		}
		takeHigh = !takeHigh
		found, err := s.query(page)
		if err != nil || found != nil {
			return found, err
		}
	}
	if s.count > 0 && len(s.seen) != s.count {
		return nil, errors.New("115 Open offline task count does not match its pages")
	}
	return nil, nil
}

// findOfflineTask checks both ends of the paginated list first so recent tasks
// are found in two requests. When an addedAt timestamp hint is provided and
// observed pages are monotonically ordered by add_time, it proves absence by
// searching only the pages intersecting [addedAt-24h, addedAt+24h] and their
// bounding neighbors, falling back to a full scan if timestamps are missing or
// out of order.
func findOfflineTask(ctx context.Context, infoHash string, listPage func(context.Context, int64) (*OfflineTaskListResp, error), addedAt ...int64) (*OfflineTask, error) {
	if strings.TrimSpace(infoHash) == "" {
		return nil, errors.New("offline task hash is required")
	}
	s := &offlinePageSearcher{
		ctx:      ctx,
		infoHash: infoHash,
		listPage: listPage,
		seen:     make(map[string]struct{}),
		visited:  make(map[int]offlinePageBounds),
	}
	found, err := s.query(1)
	if err != nil || found != nil {
		return found, err
	}
	if s.count == 0 || s.pageCount <= 1 {
		if s.count > 0 && len(s.seen) != s.count {
			return nil, errors.New("115 Open offline task count does not match its pages")
		}
		return nil, nil
	}
	found, err = s.query(s.pageCount)
	if err != nil || found != nil {
		return found, err
	}
	if s.pageCount == 2 {
		if len(s.seen) != s.count {
			return nil, errors.New("115 Open offline task count does not match its pages")
		}
		return nil, nil
	}
	var targetAddTime int64
	if len(addedAt) > 0 && addedAt[0] > 0 {
		targetAddTime = addedAt[0]
	}
	if targetAddTime > 0 {
		if dir := s.detectDirection(); dir != 0 {
			found, decided, err := s.searchAddTimeWindow(dir, targetAddTime)
			if err != nil || found != nil || decided {
				return found, err
			}
		}
	}
	return s.scanRemaining()
}

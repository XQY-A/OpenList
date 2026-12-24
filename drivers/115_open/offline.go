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

func (d *Open115) addOfflineTask(ctx context.Context, uri string, dstDir model.Obj) (string, error) {
	if strings.TrimSpace(uri) == "" || strings.ContainsAny(uri, "\r\n") {
		return "", &OfflineTaskRejectedError{Err: errors.New("exactly one offline URL is required")}
	}
	if dstDir == nil || dstDir.GetID() == "" {
		return "", &OfflineTaskRejectedError{Err: errors.New("offline download directory ID is required")}
	}
	if err := ctx.Err(); err != nil {
		return "", &OfflineTaskRejectedError{Err: err}
	}
	if err := d.WaitLimit(ctx); err != nil {
		return "", &OfflineTaskRejectedError{Err: err}
	}
	// Pointer fields distinguish an explicit refusal from a malformed zero-value
	// item. The SDK's bulk helper discards these individual failure receipts.
	var receipts []struct {
		State    *bool  `json:"state"`
		Code     int64  `json:"code"`
		Message  string `json:"message"`
		InfoHash string `json:"info_hash"`
		URL      string `json:"url"`
	}
	_, err := d.client.AuthRequest(ctx, sdk.ApiAddOffline, http.MethodPost, &receipts, sdk.ReqWithForm(sdk.Form{
		"urls":       uri,
		"wp_path_id": dstDir.GetID(),
	}))
	if err != nil {
		var refusal *sdk.Error
		if errors.As(err, &refusal) && refusal.Code != 0 {
			return "", &OfflineTaskRejectedError{Err: err}
		}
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

// GetOfflineTask returns nil only after a complete, consistent list proves the
// hash is absent. A changed or malformed page must not authorize cloud cleanup.
func (d *Open115) GetOfflineTask(ctx context.Context, infoHash string) (*OfflineTask, error) {
	return d.GetOfflineTaskForAccount(ctx, d.AccountID(), infoHash)
}

func (d *Open115) GetOfflineTaskForAccount(ctx context.Context, accountID, infoHash string) (*OfflineTask, error) {
	if err := d.offlineMu.RLock(ctx); err != nil {
		return nil, err
	}
	defer d.offlineMu.RUnlock()
	if err := d.checkOfflineAccount(accountID); err != nil {
		return nil, err
	}
	return findOfflineTask(ctx, infoHash, d.offlineListPage)
}

// findOfflineTask searches both ends of the paginated list instead of walking
// forward only. 115 keeps newly added tasks at the end of the list while each
// page costs one rate-limited request; recent tasks are found in two requests
// even on accounts with dozens of pages. Complete absence still requires
// visiting every page.
func findOfflineTask(ctx context.Context, infoHash string, listPage func(context.Context, int64) (*OfflineTaskListResp, error)) (*OfflineTask, error) {
	if strings.TrimSpace(infoHash) == "" {
		return nil, errors.New("offline task hash is required")
	}
	seen := make(map[string]struct{})
	var count, pageCount int
	query := func(page int) (*OfflineTask, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resp, err := listPage(ctx, int64(page))
		if err != nil {
			return nil, fmt.Errorf("failed to query 115 Open offline page %d: %w", page, err)
		}
		if resp == nil || resp.Page != page || resp.Count < 0 || resp.PageCount < 0 {
			return nil, fmt.Errorf("115 Open returned invalid offline pagination at page %d", page)
		}
		if page == 1 {
			count, pageCount = resp.Count, resp.PageCount
			if count == 0 {
				if pageCount <= 1 && len(resp.Tasks) == 0 {
					return nil, nil
				}
				return nil, errors.New("115 Open returned inconsistent empty offline pagination")
			}
		} else if resp.Count != count || resp.PageCount != pageCount {
			return nil, errors.New("115 Open offline list changed during pagination; retry the query")
		}
		if pageCount < 1 || pageCount < page || pageCount > count || len(resp.Tasks) == 0 {
			return nil, fmt.Errorf("115 Open returned incomplete offline pagination at page %d", page)
		}
		var found *OfflineTask
		for _, item := range resp.Tasks {
			if item.InfoHash == "" {
				return nil, errors.New("115 Open returned an offline task without a hash")
			}
			if _, duplicate := seen[item.InfoHash]; duplicate {
				return nil, errors.New("115 Open repeated an offline task during pagination; retry the query")
			}
			seen[item.InfoHash] = struct{}{}
			if item.InfoHash == infoHash {
				found = &item
			}
		}
		if len(seen) > count {
			return nil, errors.New("115 Open offline task count does not match its pages")
		}
		return found, nil
	}
	found, err := query(1)
	if err != nil || found != nil {
		return found, err
	}
	high, low := pageCount, 2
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
		found, err = query(page)
		if err != nil {
			return nil, err
		}
		if found != nil {
			return found, nil
		}
	}
	if count > 0 && len(seen) != count {
		return nil, errors.New("115 Open offline task count does not match its pages")
	}
	return nil, nil
}

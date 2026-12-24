package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/db"
)

const (
	CloudDeleteNone     = "none"
	CloudDeleteDeleting = "deleting"
	CloudDeleteUnknown  = "unknown"
	CloudDeleteDeleted  = "deleted"

	SourceFileDeleteNone     = "none"
	SourceFileDeleteDeleting = "deleting"
	SourceFileDeleteUnknown  = "unknown"
	SourceFileDeleteDeleted  = "deleted"
)

// CloudDeleteResult separates a confirmed cloud outcome from local cleanup.
// The cloud record may already be deleted even if saving that fact or the
// local tombstone fails. Callers must retain the manager entry on any error.
type CloudDeleteResult struct {
	CloudState            string `json:"cloud_state"`
	SourceFileDeleteState string `json:"source_file_delete_state"`
	LocalDeleted          bool   `json:"local_deleted"`
}

// CloudDeleteError carries a stable reason for API clients while preserving
// the underlying conflict, cancellation or persistence error.
type CloudDeleteError struct {
	Reason string
	Err    error
}

func (e *CloudDeleteError) Error() string { return e.Err.Error() }
func (e *CloudDeleteError) Unwrap() error { return e.Err }

func cloudDeleteConflict(reason, message string) *CloudDeleteError {
	return &CloudDeleteError{Reason: reason, Err: fmt.Errorf("%w: %s", ErrTaskConflict, message)}
}

func cloudDeleteReferenceError(err error) *CloudDeleteError {
	reason := "storage_unavailable"
	var referenceErr *Open115ReferenceError
	if errors.As(err, &referenceErr) {
		reason = referenceErr.Reason
	}
	return &CloudDeleteError{Reason: reason, Err: err}
}

func cloudDeleteRequestError(reason string, err error) *CloudDeleteError {
	var referenceErr *Open115ReferenceError
	if errors.As(err, &referenceErr) {
		return cloudDeleteReferenceError(err)
	}
	return &CloudDeleteError{Reason: reason, Err: err}
}

func (t *DownloadTask) cloudDeleteStateLocked() string {
	if t.open115 == nil || t.open115.CloudDeleteState == "" {
		return CloudDeleteNone
	}
	return t.open115.CloudDeleteState
}

func (t *DownloadTask) sourceFileDeleteStateLocked() string {
	if t.sourceFileDeleteState == "" {
		return SourceFileDeleteNone
	}
	return t.sourceFileDeleteState
}

// Only task-local checks belong under mu. Driver lookup and binding validation
// run after releasing it, because resolving the tool can acquire the same lock.
func (t *DownloadTask) cloudDeleteAllowedLocked() *CloudDeleteError {
	if !t.Is115Open() {
		return cloudDeleteConflict("unsupported_tool", "only 115 Open tasks support cloud record deletion")
	}
	if t.retired {
		return cloudDeleteConflict("task_retried", "the task has already been retried")
	}
	if t.open115 != nil && t.open115.DeletedAt != nil {
		return cloudDeleteConflict("task_removed", "the local task has already been removed")
	}
	if t.open115 == nil || t.open115.SubmissionState == SubmissionLegacy {
		return cloudDeleteConflict("legacy_task", "historical 115 Open task has no reliable cloud reference")
	}
	if t.open115.SubmissionState != SubmissionAccepted || t.open115.InfoHash == "" || t.open115.StorageID == 0 || t.open115.AccountID == "" {
		return cloudDeleteConflict("cloud_reference_missing", "115 Open task has no reliable cloud receipt and account binding")
	}
	switch t.cloudDeleteStateLocked() {
	case CloudDeleteNone, CloudDeleteDeleting, CloudDeleteUnknown, CloudDeleteDeleted:
	default:
		return cloudDeleteConflict("cleanup_state_invalid", "115 Open task has an unsupported cleanup state")
	}
	fileState := t.sourceFileDeleteStateLocked()
	switch fileState {
	case SourceFileDeleteNone, SourceFileDeleteDeleting, SourceFileDeleteUnknown, SourceFileDeleteDeleted:
	default:
		return cloudDeleteConflict("cleanup_state_invalid", "115 Open task has an unsupported source file deletion state")
	}
	if t.deleteSourceFile != (fileState != SourceFileDeleteNone) ||
		(t.deleteSourceFile && t.cloudDeleteStateLocked() == CloudDeleteNone) {
		return cloudDeleteConflict("cleanup_state_invalid", "115 Open task has inconsistent source file deletion intent")
	}
	return nil
}

func (t *DownloadTask) cloudDeleteResult() CloudDeleteResult {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return CloudDeleteResult{
		CloudState: t.cloudDeleteStateLocked(), SourceFileDeleteState: t.sourceFileDeleteStateLocked(),
	}
}

// setCloudDeleteState publishes an intent or its rollback only after saving
// it. Failed confirmation writes must instead preserve the cloud evidence in
// memory. The caller holds operation and account locks.
func (t *DownloadTask) setCloudDeleteState(state string, deleteSourceFile bool, fileState string) error {
	t.persistMu.Lock()
	defer t.persistMu.Unlock()
	t.mu.Lock()
	if t.open115 == nil {
		err := t.cloudDeleteAllowedLocked()
		t.mu.Unlock()
		return err
	}
	record := *t.open115
	record.CloudDeleteState = state
	if state == CloudDeleteDeleted && record.CloudDeletedAt == nil {
		now := time.Now()
		record.CloudDeletedAt = &now
	}
	publish := func() {
		t.open115.CloudDeleteState = state
		t.open115.CloudDeletedAt = record.CloudDeletedAt
		t.deleteSourceFile = deleteSourceFile
		t.sourceFileDeleteState = fileState
	}
	if err := t.cloudDeleteAllowedLocked(); err != nil {
		if state == CloudDeleteDeleted || state == CloudDeleteUnknown {
			publish()
		}
		t.mu.Unlock()
		return err
	}
	snapshot := t.snapshot115Locked()
	snapshot.DeleteSourceFile = deleteSourceFile
	snapshot.SourceFileDeleteState = fileState
	encoded, err := json.Marshal(snapshot)
	if err == nil {
		record.Snapshot = string(encoded)
		record.UpdatedAt = time.Now()
	}
	t.mu.Unlock()
	if err == nil {
		err = t.store115().Save(&record)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if state == CloudDeleteDeleted || state == CloudDeleteUnknown {
		// Keep confirmed or unknown cloud evidence even if a concurrent local
		// tombstone prevents saving it. This never authorizes another mutation.
		publish()
	}
	if errors.Is(err, db.ErrOfflineDownload115TaskDeleted) {
		// A different instance may have removed this task during Lookup.
		// Unlike ordinary late snapshots, deletion cannot absorb this error
		// and then treat it as permission to dispatch a cloud mutation.
		now := time.Now()
		t.open115.DeletedAt = &now
		t.persistErr = nil
		return t.cloudDeleteAllowedLocked()
	}
	if err != nil {
		t.persistErr = fmt.Errorf("failed to persist 115 Open task: %w", err)
		return &CloudDeleteError{Reason: "persistence_failed", Err: t.persistErr}
	}
	publish()
	t.open115.Snapshot = record.Snapshot
	t.open115.UpdatedAt = record.UpdatedAt
	t.persistErr = nil
	if err := t.cloudDeleteAllowedLocked(); err != nil {
		return err
	}
	return nil
}

// DeleteCloudRecord deletes the saved 115 download record and optionally its
// source files. Permissions are checked by the caller, which supplies a task ID
// rather than accepting a cloud hash or account identity from the request.
func (t *DownloadTask) DeleteCloudRecord(ctx context.Context, deleteSourceFile bool) (CloudDeleteResult, error) {
	ctx, cancel := context.WithTimeout(ctx, open115Timeout)
	defer cancel()
	unlock, err := t.lockOperationContext(ctx)
	if err != nil {
		return t.cloudDeleteResult(), &CloudDeleteError{Reason: "operation_canceled", Err: err}
	}
	defer unlock()

	t.mu.RLock()
	allowedErr := t.cloudDeleteAllowedLocked()
	t.mu.RUnlock()
	if allowedErr != nil {
		return t.cloudDeleteResult(), allowedErr
	}
	client, err := t.durable115Tool()
	if err != nil {
		return t.cloudDeleteResult(), cloudDeleteReferenceError(err)
	}
	reference := t.Open115Reference()
	unlockAccount, err := lock115AccountContext(ctx, reference.AccountID)
	if err != nil {
		return t.cloudDeleteResult(), &CloudDeleteError{Reason: "operation_canceled", Err: err}
	}
	defer unlockAccount()
	t.mu.RLock()
	allowedErr = t.cloudDeleteAllowedLocked()
	t.mu.RUnlock()
	if allowedErr != nil {
		return t.cloudDeleteResult(), allowedErr
	}
	if err := client.ValidateReference(reference); err != nil {
		return t.cloudDeleteResult(), cloudDeleteReferenceError(err)
	}
	if err := ctx.Err(); err != nil {
		return t.cloudDeleteResult(), &CloudDeleteError{Reason: "operation_canceled", Err: err}
	}
	initial := t.cloudDeleteResult()
	initialState := initial.CloudState
	firstAttempt := initialState == CloudDeleteNone
	t.mu.RLock()
	optionChanged := !firstAttempt && t.deleteSourceFile != deleteSourceFile
	t.mu.RUnlock()
	if optionChanged {
		return t.cloudDeleteResult(), cloudDeleteConflict("delete_option_conflict", "keep the source file deletion option of the previous cleanup request")
	}
	fileState := initial.SourceFileDeleteState
	if firstAttempt {
		// Even a reliable absence is evidence about one point in time. Save
		// the intent before looking it up, so a crash or failed confirmation
		// write cannot authorize deletion of a later record with this hash.
		if deleteSourceFile {
			fileState = SourceFileDeleteDeleting
		}
		if err := t.setCloudDeleteState(CloudDeleteDeleting, deleteSourceFile, fileState); err != nil {
			return t.cloudDeleteResult(), err
		}
	}
	// Cancel any active local execution after persisting cleanup ownership so
	// run115 exits without dispatching a competing cloud deletion.
	t.cancelForCloudDelete()
	beforeDispatchError := func(cause *CloudDeleteError) (CloudDeleteResult, error) {
		// No cloud delete has been dispatched yet. A durable rollback lets a
		// later request try normally. Failure keeps the intent and therefore
		// requires reconciliation.
		if firstAttempt {
			if err := t.setCloudDeleteState(CloudDeleteNone, false, SourceFileDeleteNone); err != nil {
				return t.cloudDeleteResult(), err
			}
		}
		return t.cloudDeleteResult(), cause
	}
	// Record-only deletion does not need the task list: 115's offline delete
	// API accepts the persisted info_hash directly. Source-file deletion and
	// uncertain reconciliation still use Lookup to establish record evidence.
	if firstAttempt && !deleteSourceFile {
		// 115's offline delete API accepts info_hash directly, so the first
		// cleanup does not scan the paginated offline list. Lookup is only
		// used to reconcile a previously uncertain outcome below.
		if err := ctx.Err(); err != nil {
			return beforeDispatchError(&CloudDeleteError{Reason: "operation_canceled", Err: err})
		}
		// Recheck the durable row right before dispatch, since another process
		// may have written a local tombstone while this request was waiting.
		if err := t.setCloudDeleteState(CloudDeleteDeleting, deleteSourceFile, fileState); err != nil {
			return t.cloudDeleteResult(), err
		}
		if err := client.Delete(ctx, reference, deleteSourceFile); err != nil {
			// A failed response does not prove whether 115 applied the delete.
			// Later attempts may only reconcile absence, never delete again.
			if deleteSourceFile {
				fileState = SourceFileDeleteUnknown
			}
			saveErr := t.setCloudDeleteState(CloudDeleteUnknown, deleteSourceFile, fileState)
			return t.cloudDeleteResult(), cloudDeleteRequestError("cloud_delete_unknown", errors.Join(err, saveErr))
		}
		if deleteSourceFile {
			fileState = SourceFileDeleteDeleted
		}
	} else {
		status, err := client.Lookup(ctx, reference)
		if err != nil {
			if firstAttempt {
				return beforeDispatchError(cloudDeleteRequestError("cloud_query_failed", err))
			}
			return t.cloudDeleteResult(), cloudDeleteRequestError("cloud_query_failed", err)
		}
		if status != nil {
			// A prior successful deletion is durable evidence about the old
			// record. The same hash appearing again may belong to a new download.
			if initialState == CloudDeleteDeleted {
				return t.cloudDeleteResult(), cloudDeleteConflict("cloud_record_reappeared", "the previously deleted cloud record has reappeared; refusing to delete a new download")
			}
			if !firstAttempt {
				return t.cloudDeleteResult(), cloudDeleteConflict("cloud_delete_unknown", "the previous cloud deletion outcome is unknown; refusing to delete a record that may belong to a new download")
			}
			// Recheck the durable row after Lookup, since another process may
			// have written a local tombstone while this request was querying.
			if err := t.setCloudDeleteState(CloudDeleteDeleting, deleteSourceFile, fileState); err != nil {
				return t.cloudDeleteResult(), err
			}
			if err := ctx.Err(); err != nil {
				return beforeDispatchError(&CloudDeleteError{Reason: "operation_canceled", Err: err})
			}
			if err := client.Delete(ctx, reference, deleteSourceFile); err != nil {
				if deleteSourceFile {
					fileState = SourceFileDeleteUnknown
				}
				saveErr := t.setCloudDeleteState(CloudDeleteUnknown, deleteSourceFile, fileState)
				return t.cloudDeleteResult(), cloudDeleteRequestError("cloud_delete_unknown", errors.Join(err, saveErr))
			}
			if deleteSourceFile {
				fileState = SourceFileDeleteDeleted
			}
		} else if deleteSourceFile && fileState != SourceFileDeleteDeleted {
			// Absence confirms only the cloud record. A lost response or a record
			// removed by another client cannot confirm that source files were deleted.
			fileState = SourceFileDeleteUnknown
		}
	}
	// Complete these synchronous writes even if the request was canceled just
	// after cloud confirmation. Losing that evidence would make retry unsafe.
	if err := t.setCloudDeleteState(CloudDeleteDeleted, deleteSourceFile, fileState); err != nil {
		return t.cloudDeleteResult(), err
	}
	if deleteSourceFile && fileState != SourceFileDeleteDeleted {
		return t.cloudDeleteResult(), cloudDeleteConflict("source_file_delete_unconfirmed", "the cloud record is absent but source file deletion has not been confirmed")
	}
	if err := t.removeLocal115(); err != nil {
		return t.cloudDeleteResult(), &CloudDeleteError{Reason: "persistence_failed", Err: err}
	}
	result := t.cloudDeleteResult()
	result.LocalDeleted = true
	return result, nil
}

package _115_open

import (
	"errors"
	"fmt"
	"strings"

	sdk "github.com/OpenListTeam/115-sdk-go"
)

type mutationError struct {
	status string
	err    error
}

func (failure *mutationError) Error() string       { return failure.err.Error() }
func (failure *mutationError) Unwrap() error       { return failure.err }
func (failure *mutationError) BatchStatus() string { return failure.status }

func mutationRequestError(err error) error {
	if err == nil {
		return nil
	}
	var refusal *sdk.Error
	if errors.As(err, &refusal) && (refusal.Code != 0 || refusal.Message != "") {
		return &mutationError{"failed", err}
	}
	return &mutationError{"unknown", err}
}

func moveBatchResultStatus(value any) (bool, bool) {
	switch current := value.(type) {
	case bool:
		return current, true
	case float64:
		return current == 1, true
	case string:
		switch strings.ToLower(strings.TrimSpace(current)) {
		case "1", "true", "success", "succeeded", "ok", "done", "成功":
			return true, true
		case "0", "false", "fail", "failed", "failure", "error", "失败":
			return false, true
		}
	}
	return false, false
}

const (
	open115MoveBatchChunkSize   = 100
	open115RemoveBatchChunkSize = 100
)

func isEmptyMoveBatchFailureMap(fields map[string]any) bool {
	if len(fields) == 0 {
		return true
	}
	for key, val := range fields {
		switch key {
		case "failed_ids", "failed", "fail", "errors":
			if val == nil {
				continue
			}
			switch v := val.(type) {
			case []any:
				if len(v) != 0 {
					return false
				}
			case []string:
				if len(v) != 0 {
					return false
				}
			case map[string]any:
				if len(v) != 0 {
					return false
				}
			default:
				return false
			}
		default:
			return false
		}
	}
	return true
}

func moveBatchResponseErrors(response any, ids []string) map[string]error {
	if response == nil {
		return map[string]error{}
	}
	if records, ok := response.([]any); ok && len(records) == 0 {
		return map[string]error{}
	}
	if records, ok := response.([]string); ok && len(records) == 0 {
		return map[string]error{}
	}
	if text, ok := response.(string); ok && strings.TrimSpace(text) == "" {
		return map[string]error{}
	}
	if fields, ok := response.(map[string]any); ok && isEmptyMoveBatchFailureMap(fields) {
		return map[string]error{}
	}
	knownIDs := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		knownIDs[id] = struct{}{}
	}
	confirmed := make(map[string]struct{}, len(ids))
	itemErrors := make(map[string]error)
	explicitResult := false
	confirmID := func(id string) {
		if _, exists := knownIDs[id]; exists {
			confirmed[id] = struct{}{}
			explicitResult = true
		}
	}
	var parseRecord func(string, map[string]any)
	failID := func(id, message string) {
		if _, exists := knownIDs[id]; exists {
			if message == "" {
				message = fmt.Sprintf("115 API reported that file %s failed to move", id)
			}
			itemErrors[id] = &mutationError{"failed", errors.New(message)}
			confirmed[id] = struct{}{}
			explicitResult = true
		}
	}
	applyStatus := func(id string, value any, failureByShape bool) {
		if success, known := moveBatchResultStatus(value); known {
			if success {
				confirmID(id)
			} else {
				failID(id, "")
			}
			return
		}
		if message, ok := value.(string); ok && message != "" {
			failID(id, message)
			return
		}
		if fields, ok := value.(map[string]any); ok {
			idField, _ := fields["file_id"].(string)
			if idField == "" {
				idField, _ = fields["id"].(string)
			}
			if idField == "" {
				idField, _ = fields["fid"].(string)
			}
			if idField == "" {
				idField = id
			}
			parseRecord(idField, fields)
			return
		}
		if failureByShape {
			failID(id, "")
		}
	}
	parseRecord = func(id string, fields map[string]any) {
		if message, _ := fields["error"].(string); message != "" {
			failID(id, message)
			return
		}
		for _, key := range []string{"success", "state", "ok", "status"} {
			if success, known := moveBatchResultStatus(fields[key]); known {
				if success {
					confirmID(id)
				} else {
					message, _ := fields["message"].(string)
					failID(id, message)
				}
				return
			}
		}
		if message, _ := fields["message"].(string); message != "" {
			if success, known := moveBatchResultStatus(message); known && success {
				confirmID(id)
			} else {
				failID(id, message)
			}
		}
	}
	parseRecords := func(value any) {
		var records []any
		switch current := value.(type) {
		case []any:
			records = current
		case map[string]any:
			id, _ := current["file_id"].(string)
			if id == "" {
				id, _ = current["id"].(string)
			}
			if id == "" {
				id, _ = current["fid"].(string)
			}
			if id != "" {
				parseRecord(id, current)
			}
			return
		default:
			return
		}
		for _, record := range records {
			fields, ok := record.(map[string]any)
			if !ok {
				continue
			}
			id, _ := fields["file_id"].(string)
			if id == "" {
				id, _ = fields["id"].(string)
			}
			if id == "" {
				id, _ = fields["fid"].(string)
			}
			if id != "" {
				parseRecord(id, fields)
			}
		}
	}
	parseIDs := func(value any, fail bool) {
		var values []any
		switch current := value.(type) {
		case []any:
			values = current
		case []string:
			values = make([]any, len(current))
			for index, id := range current {
				values[index] = id
			}
		default:
			return
		}
		for _, current := range values {
			id, ok := current.(string)
			if !ok {
				continue
			}
			if fail {
				failID(id, "")
			} else {
				confirmID(id)
			}
		}
	}
	parseIDMap := func(value any, fail bool) {
		fields, ok := value.(map[string]any)
		if !ok {
			return
		}
		for id, current := range fields {
			if _, exists := knownIDs[id]; !exists {
				continue
			}
			if fail {
				message, _ := current.(string)
				failID(id, message)
			} else {
				applyStatus(id, current, false)
			}
		}
	}
	parseIDs(response, false)
	parseRecords(response)
	if fields, ok := response.(map[string]any); ok {
		for _, key := range []string{"success_ids", "succeeded", "success"} {
			parseIDs(fields[key], false)
			parseIDMap(fields[key], false)
		}
		for _, key := range []string{"failed_ids", "failed", "fail", "errors"} {
			parseIDs(fields[key], true)
			parseIDMap(fields[key], true)
		}
		for _, key := range []string{"results", "items", "files", "data"} {
			parseRecords(fields[key])
			parseIDMap(fields[key], false)
		}
		for id, value := range fields {
			if _, exists := knownIDs[id]; exists {
				applyStatus(id, value, true)
			}
		}
	}
	if !explicitResult {
		for _, id := range ids {
			itemErrors[id] = fmt.Errorf("115 API returned an unrecognized batch move result for file %s", id)
		}
		return itemErrors
	}
	for _, id := range ids {
		if _, exists := confirmed[id]; !exists {
			itemErrors[id] = fmt.Errorf("115 API did not confirm the move of file %s", id)
		}
	}
	return itemErrors
}

func batchResponseErrorForIDs(ids []string, confirmedIDs []string, operation string) map[string]error {
	if len(confirmedIDs) == 0 {
		return map[string]error{}
	}
	confirmed := make(map[string]struct{}, len(confirmedIDs))
	for _, id := range confirmedIDs {
		confirmed[id] = struct{}{}
	}
	results := make(map[string]error)
	for _, id := range ids {
		if _, exists := confirmed[id]; !exists {
			results[id] = fmt.Errorf("115 API did not confirm %s of file %s", operation, id)
		}
	}
	return results
}

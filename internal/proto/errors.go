package proto

import (
	"fmt"
	"net/http"
)

// BatchChildError identifies the child to name in error.task.
type BatchChildError struct {
	Task string
	Err  error
}

func (e *BatchChildError) Error() string { return fmt.Sprintf("task %q: %v", e.Task, e.Err) }
func (e *BatchChildError) Unwrap() error { return e.Err }

type ErrorCode string

const (
	BadRequest   ErrorCode = "bad_request"
	Unauthorized ErrorCode = "unauthorized"
	NotFound     ErrorCode = "not_found"
	Conflict     ErrorCode = "conflict"
	QuoteInvalid ErrorCode = "quote_invalid"
	Unsupported  ErrorCode = "unsupported"
	Busy         ErrorCode = "busy"
	StorageFull  ErrorCode = "storage_full"
	Internal     ErrorCode = "internal"
)

func (c ErrorCode) HTTPStatus() int {
	switch c {
	case BadRequest:
		return http.StatusBadRequest
	case Unauthorized:
		return http.StatusUnauthorized
	case NotFound:
		return http.StatusNotFound
	case Conflict, QuoteInvalid:
		return http.StatusConflict
	case Unsupported:
		return http.StatusUnprocessableEntity
	case Busy:
		return http.StatusServiceUnavailable
	case StorageFull:
		return http.StatusInsufficientStorage
	default:
		return http.StatusInternalServerError
	}
}

type ConflictReason string

const (
	IdempotencyDeleted         ConflictReason = "idempotency_deleted"
	IdempotencyPayloadMismatch ConflictReason = "idempotency_payload_mismatch"
	VersionMismatch            ConflictReason = "version_mismatch"
	NotTerminal                ConflictReason = "not_terminal"
	UpstreamTerminal           ConflictReason = "upstream_terminal"
)

type ErrorResponse struct {
	Error RequestError `json:"error"`
	Task  *Task        `json:"task,omitempty"` // current object on version_mismatch
}

type RequestError struct {
	Code    ErrorCode      `json:"code"`
	Message string         `json:"message"`
	Reason  ConflictReason `json:"reason,omitempty"`
	Task    string         `json:"task,omitempty"` // batch child name only
}

type TaskErrorCode string

const (
	InvalidInput   TaskErrorCode = "invalid_input"
	RunFailed      TaskErrorCode = "run_failed"
	LimitExceeded  TaskErrorCode = "limit_exceeded"
	UpstreamFailed TaskErrorCode = "upstream_failed"
	SystemError    TaskErrorCode = "system_error"
)

type TaskError struct {
	Code      TaskErrorCode `json:"code"`
	Message   string        `json:"message"`
	Retryable bool          `json:"retryable"`
}

package protocol

import (
	"errors"
	"fmt"
	"net/http"
)

// ErrorCode is a stable machine-readable error code returned across daemon
// HTTP responses, MCP tool errors, and JSON CLI outputs.
type ErrorCode string

const (
	ErrInvalidArgument        ErrorCode = "invalid_argument"
	ErrNotFound               ErrorCode = "not_found"
	ErrConflict               ErrorCode = "conflict"
	ErrUnauthorized           ErrorCode = "unauthorized"
	ErrForbidden              ErrorCode = "forbidden"
	ErrProfileNotFound        ErrorCode = "profile_not_found"
	ErrProfileNotAllowed      ErrorCode = "profile_not_allowed"
	ErrPermissionDenied       ErrorCode = "permission_denied"
	ErrApprovalNotDelegated   ErrorCode = "approval_not_delegated"
	ErrNonDelegablePermission ErrorCode = "non_delegable_permission"
	ErrMergeNotAuthorized     ErrorCode = "merge_not_authorized"
	ErrMergeConflict          ErrorCode = "merge_conflict"
	ErrDirtyWorktree          ErrorCode = "dirty_worktree"
	ErrSHADrift               ErrorCode = "sha_drift"
	ErrReworkLimitReached     ErrorCode = "rework_limit_reached"
	ErrQuotaExhausted         ErrorCode = "quota_exhausted"
	ErrDriverUnavailable      ErrorCode = "driver_unavailable"
	ErrDaemonUnavailable      ErrorCode = "daemon_unavailable"
	ErrTimeout                ErrorCode = "timeout"
	ErrInternal               ErrorCode = "internal"
)

// Error is the structured wire error shared by open-swarmd, CLI, MCP, and GUI.
type Error struct {
	Code      ErrorCode      `json:"code"`
	Message   string         `json:"message"`
	Details   map[string]any `json:"details,omitempty"`
	Retryable bool           `json:"retryable,omitempty"`
	Cause     error          `json:"-"`
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Cause)
	}
	if e.Code == "" {
		return e.Message
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is allows errors.Is comparisons against another *protocol.Error by Code.
func (e *Error) Is(target error) bool {
	if e == nil {
		return target == nil
	}
	var other *Error
	if errors.As(target, &other) {
		return other.Code != "" && e.Code == other.Code
	}
	return false
}

// WithDetails attaches structured key-value context and returns the same Error.
func (e *Error) WithDetails(details map[string]any) *Error {
	if e == nil {
		return nil
	}
	if e.Details == nil {
		e.Details = make(map[string]any, len(details))
	}
	for k, v := range details {
		e.Details[k] = v
	}
	return e
}

// WithRetryable sets Retryable and returns the same Error.
func (e *Error) WithRetryable(retryable bool) *Error {
	if e == nil {
		return nil
	}
	e.Retryable = retryable
	return e
}

// HTTPStatus maps an ErrorCode to an appropriate HTTP status code.
func (e *Error) HTTPStatus() int {
	if e == nil {
		return http.StatusOK
	}
	return HTTPStatusForCode(e.Code)
}

// HTTPStatusForCode returns the HTTP status corresponding to an ErrorCode.
func HTTPStatusForCode(code ErrorCode) int {
	switch code {
	case ErrInvalidArgument:
		return http.StatusBadRequest
	case ErrNotFound, ErrProfileNotFound:
		return http.StatusNotFound
	case ErrUnauthorized:
		return http.StatusUnauthorized
	case ErrForbidden,
		ErrProfileNotAllowed,
		ErrPermissionDenied,
		ErrApprovalNotDelegated,
		ErrNonDelegablePermission,
		ErrMergeNotAuthorized:
		return http.StatusForbidden
	case ErrConflict,
		ErrMergeConflict,
		ErrDirtyWorktree,
		ErrSHADrift,
		ErrReworkLimitReached:
		return http.StatusConflict
	case ErrQuotaExhausted:
		return http.StatusTooManyRequests
	case ErrTimeout:
		return http.StatusGatewayTimeout
	case ErrDriverUnavailable, ErrDaemonUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// NewError creates a new structured *Error.
func NewError(code ErrorCode, message string) *Error {
	return &Error{Code: code, Message: message}
}

// Errorf creates a new structured *Error with a formatted message.
func Errorf(code ErrorCode, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// WrapError wraps an underlying error with a structured ErrorCode.
func WrapError(code ErrorCode, message string, cause error) *Error {
	return &Error{Code: code, Message: message, Cause: cause}
}

// IsCode reports whether err is (or wraps) a *protocol.Error with the given code.
func IsCode(err error, code ErrorCode) bool {
	var pe *Error
	return errors.As(err, &pe) && pe.Code == code
}

// CodeOf extracts the ErrorCode from err, or ErrInternal if err is non-nil and
// not a *protocol.Error.
func CodeOf(err error) ErrorCode {
	if err == nil {
		return ""
	}
	var pe *Error
	if errors.As(err, &pe) && pe.Code != "" {
		return pe.Code
	}
	return ErrInternal
}

// ErrorEnvelope is the standard HTTP JSON error body returned by open-swarmd.
type ErrorEnvelope struct {
	Error *Error `json:"error"`
}

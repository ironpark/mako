package plugin

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrorCode is the stable, machine-readable category of a Host API failure.
type ErrorCode string

const (
	ErrPermissionDenied ErrorCode = "permission_denied"
	ErrRateLimited      ErrorCode = "rate_limited"
	ErrInvalidArgument  ErrorCode = "invalid_argument"
	ErrNotFound         ErrorCode = "not_found"
	ErrUnavailable      ErrorCode = "unavailable"
	ErrTimeout          ErrorCode = "timeout"
	ErrQuotaExceeded    ErrorCode = "quota_exceeded"
	ErrGestureRequired  ErrorCode = "gesture_required"
	ErrCanceled         ErrorCode = "canceled"
	ErrInternal         ErrorCode = "internal"
)

// HostError preserves a diagnostic and its Go cause alongside the SDK error code.
// Reason is an optional, open-ended identifier within Code.
type HostError struct {
	Code         ErrorCode
	Reason       string
	Message      string
	RetryAfterMs uint32
	Cause        error
}

func (e *HostError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return string(e.Code)
}

func (e *HostError) HostErrorCode() string         { return string(e.Code) }
func (e *HostError) HostErrorReason() string       { return e.Reason }
func (e *HostError) HostErrorMessage() string      { return e.Message }
func (e *HostError) HostErrorRetryAfterMs() uint32 { return e.RetryAfterMs }

func (e *HostError) Unwrap() error { return e.Cause }

// ClassifyHostError maps a Go error to its SDK representation.
func ClassifyHostError(err error) *HostError {
	if err == nil {
		return nil
	}
	if e, ok := errors.AsType[*HostError](err); ok {
		return e
	}
	code := ErrInternal
	switch {
	case errors.Is(err, context.Canceled):
		code = ErrCanceled
	case errors.Is(err, context.DeadlineExceeded):
		code = ErrTimeout
	}
	return &HostError{Code: code, Message: err.Error(), Cause: err}
}

func hostErrorf(code ErrorCode, format string, args ...any) *HostError {
	err := fmt.Errorf(format, args...)
	return &HostError{Code: code, Message: err.Error(), Cause: errors.Unwrap(err)}
}

func rateLimited(retry time.Duration, message string) *HostError {
	// Round up so retrying after the advertised interval can make progress.
	ms := retry / time.Millisecond
	if retry%time.Millisecond > 0 {
		ms++
	}
	return &HostError{Code: ErrRateLimited, RetryAfterMs: uint32(min(ms, 1<<32-1)), Message: message}
}

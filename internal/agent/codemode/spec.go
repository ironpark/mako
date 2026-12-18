// Package codemode runs short-lived, sandboxed JavaScript/TypeScript scripts
// inside an ephemeral QuickJS-in-WebAssembly VM (qngg) so agents can compose
// multiple Mako host operations in a single tool turn.
package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
)

// Sentinel errors returned by Host implementations or enforced by Runner.
var (
	ErrPermissionDenied = errors.New("permission denied")
	ErrRateLimited      = errors.New("too many concurrent scripts for session")
	ErrUnknownOp        = errors.New("unknown operation")
)

// ErrorKind classifies script execution failures into stable machine-readable categories.
type ErrorKind string

const (
	ErrSyntax               ErrorKind = "syntax_error"
	ErrJS                   ErrorKind = "js_error"
	ErrCPUBudget            ErrorKind = "cpu_budget"
	ErrWallTimeout          ErrorKind = "wall_timeout"
	ErrMemoryLimit          ErrorKind = "memory_limit"
	ErrHostCallLimit        ErrorKind = "host_call_limit"
	ErrRateLimitedKind      ErrorKind = "rate_limited"
	ErrPermissionDeniedKind ErrorKind = "permission_denied"
	ErrHostError            ErrorKind = "host_error"
	ErrCancelled            ErrorKind = "cancelled"
)

// MethodSpec describes one callable host method under mako.<Namespace>.<Method>.
// The same slice of MethodSpecs drives TypeScript API generation (search_mako_api),
// prelude stub synthesis, and Go-side dispatch allowlisting.
type MethodSpec struct {
	Namespace  string
	Method     string
	ToolName   string
	Summary    string
	Notes      string
	ReadOnly   bool
	Approval   string
	ArgsType   reflect.Type
	ResultType reflect.Type
}

// Op returns the canonical "<namespace>.<method>" identifier.
func (m MethodSpec) Op() string {
	return m.Namespace + "." + m.Method
}

// SelfInfo is exposed to scripts as the frozen mako.self object.
type SelfInfo struct {
	SessionID  string `json:"session_id"`
	ProjectID  string `json:"project_id"`
	ProjectDir string `json:"project_dir"`
	AgentID    string `json:"agent_id"`
	Profile    string `json:"profile,omitempty"`
	Sandboxed  bool   `json:"sandboxed"`
}

// ImageAttachment carries raw image bytes returned by a host operation (such as
// mako.browser.screenshot). Bytes stay on the Go host side and are exposed to
// QuickJS only as a lightweight ImageHandle.
type ImageAttachment struct {
	MIMEType string
	Data     []byte
}

// ImageHandle is the JSON object surfaced to QuickJS when a host call produces
// an image attachment. Returning the handle (at top level or nested in any
// object/array) or passing it to mako.attachImage(handle) promotes the image
// into RunResult.Images.
type ImageHandle struct {
	ID       string `json:"__mako_image_id"`
	MIMEType string `json:"mime_type"`
	Bytes    int    `json:"bytes"`
}

// CallResult is the host return value for a single mako.<ns>.<method> call.
type CallResult struct {
	JSON   any
	Images []ImageAttachment
}

// Host executes a single authorized Mako operation on behalf of a script.
type Host interface {
	Call(ctx context.Context, op string, rawArgs json.RawMessage) (CallResult, error)
}

// HostFunc adapts a plain function into a Host.
type HostFunc func(ctx context.Context, op string, rawArgs json.RawMessage) (CallResult, error)

// Call implements Host.
func (f HostFunc) Call(ctx context.Context, op string, rawArgs json.RawMessage) (CallResult, error) {
	return f(ctx, op, rawArgs)
}

// ScriptError describes a structured script failure returned in RunResult.
type ScriptError struct {
	Kind    ErrorKind `json:"kind"`
	Message string    `json:"message"`
	Stack   string    `json:"stack,omitempty"`
}

// RunRequest configures a single ephemeral script execution.
type RunRequest struct {
	// SessionKey identifies the calling session for per-session concurrency limiting.
	// Empty skips per-session limiting.
	SessionKey string
	// Code is the JavaScript or TypeScript body to execute inside an async function.
	Code string
	// Filename is the virtual or source filename reported in syntax errors and stack traces.
	// Defaults to "script.ts".
	Filename string
	// Args is an optional JSON-serializable object exposed to scripts as the frozen mako.args object.
	Args map[string]any
	// TimeoutMs optionally overrides the wall-clock timeout in milliseconds,
	// clamped to [1000, MaxWallTimeout].
	TimeoutMs int
	// Specs lists the exact permitted methods for this session.
	Specs []MethodSpec
	// Self populates the frozen mako.self metadata object.
	Self SelfInfo
	// Host serves authorized mako.<ns>.<method> calls.
	Host Host
}

// RunResult is the structured outcome of Runner.Run.
type RunResult struct {
	OK             bool              `json:"ok"`
	Value          json.RawMessage   `json:"value,omitempty"`
	ValueTruncated bool              `json:"value_truncated,omitempty"`
	Logs           []string          `json:"logs,omitempty"`
	LogsTruncated  bool              `json:"logs_truncated,omitempty"`
	Images         []ImageAttachment `json:"-"`
	ImagesDropped  int               `json:"images_dropped,omitempty"`
	HostCalls      int               `json:"host_calls"`
	DurationMs     int64             `json:"duration_ms"`
	Error          *ScriptError      `json:"error,omitempty"`
}

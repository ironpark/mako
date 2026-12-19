package codemode

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/ironpark/qngg/typescript"

	"github.com/ironpark/mako/internal/sys/qnggcache"
)

//go:embed prelude.js
var preludeJS string

// Default resource bounds for ephemeral Code Mode script executions.
const (
	DefaultMemoryLimit                    = 128 << 20 // 128 MiB
	DefaultStackLimit                     = 2 << 20   // 2 MiB
	DefaultCPUBudget                      = 10 * time.Second
	DefaultWallTimeout                    = 30 * time.Second
	MinWallTimeout                        = 1 * time.Second
	DefaultMaxWallTimeout                 = 180 * time.Second
	DefaultMaxHostCalls                   = 64
	DefaultMaxConcurrentHostCalls         = 16
	DefaultMaxConcurrentScriptsPerSession = 2
	DefaultMaxCodeBytes                   = 64 << 10  // 64 KiB
	DefaultMaxReturnBytes                 = 128 << 10 // 128 KiB
	DefaultMaxLogLines                    = 100
	DefaultMaxLogBytes                    = 16 << 10 // 16 KiB
	DefaultMaxImages                      = 4
	DefaultMaxImageBytes                  = 16 << 20 // 16 MiB
)

// Config configures a Runner. Zero fields use the corresponding Default* constants.
type Config struct {
	CacheDir                       string
	MemoryLimit                    int
	StackLimit                     int
	CPUBudget                      time.Duration
	DefaultWallTimeout             time.Duration
	MaxWallTimeout                 time.Duration
	MaxHostCalls                   int
	MaxConcurrentHostCalls         int
	MaxConcurrentScriptsPerSession int
	MaxCodeBytes                   int
	MaxReturnBytes                 int
	MaxLogLines                    int
	MaxLogBytes                    int
	MaxImages                      int
	MaxImageBytes                  int
	DisableAOT                     bool
}

func (c Config) withDefaults() Config {
	if c.MemoryLimit <= 0 {
		c.MemoryLimit = DefaultMemoryLimit
	}
	if c.StackLimit <= 0 {
		c.StackLimit = DefaultStackLimit
	}
	if c.CPUBudget <= 0 {
		c.CPUBudget = DefaultCPUBudget
	}
	if c.DefaultWallTimeout <= 0 {
		c.DefaultWallTimeout = DefaultWallTimeout
	}
	if c.MaxWallTimeout <= 0 {
		c.MaxWallTimeout = DefaultMaxWallTimeout
	}
	if c.DefaultWallTimeout > c.MaxWallTimeout {
		c.DefaultWallTimeout = c.MaxWallTimeout
	}
	if c.MaxHostCalls <= 0 {
		c.MaxHostCalls = DefaultMaxHostCalls
	}
	if c.MaxConcurrentHostCalls <= 0 {
		c.MaxConcurrentHostCalls = DefaultMaxConcurrentHostCalls
	}
	if c.MaxConcurrentScriptsPerSession <= 0 {
		c.MaxConcurrentScriptsPerSession = DefaultMaxConcurrentScriptsPerSession
	}
	if c.MaxCodeBytes <= 0 {
		c.MaxCodeBytes = DefaultMaxCodeBytes
	}
	if c.MaxReturnBytes <= 0 {
		c.MaxReturnBytes = DefaultMaxReturnBytes
	}
	if c.MaxLogLines <= 0 {
		c.MaxLogLines = DefaultMaxLogLines
	}
	if c.MaxLogBytes <= 0 {
		c.MaxLogBytes = DefaultMaxLogBytes
	}
	if c.MaxImages <= 0 {
		c.MaxImages = DefaultMaxImages
	}
	if c.MaxImageBytes <= 0 {
		c.MaxImageBytes = DefaultMaxImageBytes
	}
	return c
}

// Runner executes ephemeral QuickJS/TypeScript scripts against a session's
// permitted Mako API. A Runner is safe for concurrent use across sessions.
type Runner struct {
	cfg     Config
	limiter *sessionLimiter
}

// NewRunner constructs a Runner with defaults applied.
func NewRunner(cfg Config) *Runner {
	cfg = cfg.withDefaults()
	return &Runner{
		cfg:     cfg,
		limiter: newSessionLimiter(cfg.MaxConcurrentScriptsPerSession),
	}
}

// Run executes req.Code in a fresh, disposable QuickJS WebAssembly instance and
// returns a structured RunResult.
func (r *Runner) Run(ctx context.Context, req RunRequest) RunResult {
	start := time.Now()
	finish := func(res RunResult) RunResult {
		res.DurationMs = time.Since(start).Milliseconds()
		return res
	}

	if len(req.Code) > r.cfg.MaxCodeBytes {
		return finish(RunResult{
			Error: &ScriptError{
				Kind:    ErrSyntax,
				Message: fmt.Sprintf("script exceeds maximum size (%d bytes > %d bytes)", len(req.Code), r.cfg.MaxCodeBytes),
			},
		})
	}
	if strings.TrimSpace(req.Code) == "" {
		return finish(RunResult{
			Error: &ScriptError{
				Kind:    ErrSyntax,
				Message: "script code must not be empty",
			},
		})
	}

	if !r.limiter.acquire(req.SessionKey) {
		return finish(RunResult{
			Error: &ScriptError{
				Kind:    ErrRateLimitedKind,
				Message: ErrRateLimited.Error(),
			},
		})
	}
	defer r.limiter.release(req.SessionKey)

	filename := strings.TrimSpace(req.Filename)
	if filename == "" {
		filename = "script.ts"
	}
	jsBody, err := transpileUserCode(filename, req.Code)
	if err != nil {
		return finish(RunResult{
			Error: &ScriptError{
				Kind:    ErrSyntax,
				Message: err.Error(),
			},
		})
	}

	wall := r.resolveWallTimeout(req.TimeoutMs)
	budget := newScriptBudget(ctx, r.cfg.CPUBudget, wall)
	defer budget.release()

	// Runtime creation and prelude compilation do not consume JS CPU budget.
	budget.pauseSync()
	resumed := false
	resume := func() {
		if !resumed {
			resumed = true
			budget.resumeSync()
		}
	}
	defer resume()

	rt, err := r.newRuntime()
	if err != nil {
		return finish(RunResult{
			Error: &ScriptError{
				Kind:    ErrHostError,
				Message: fmt.Sprintf("start QuickJS runtime: %v", err),
			},
		})
	}
	defer func() {
		_ = rt.Close()
	}()

	allowedOps := make(map[string]struct{}, len(req.Specs))
	opList := make([]string, 0, len(req.Specs))
	for _, s := range req.Specs {
		if s.Namespace == "" || s.Method == "" {
			continue
		}
		op := s.Op()
		if _, dup := allowedOps[op]; dup {
			continue
		}
		allowedOps[op] = struct{}{}
		opList = append(opList, op)
	}

	logs := newLogBuffer(r.cfg.MaxLogLines, r.cfg.MaxLogBytes)
	images := newImageStore(r.cfg.MaxImages, r.cfg.MaxImageBytes)

	hostCtx, cancelHost := context.WithCancel(budget)
	var (
		hostWG        sync.WaitGroup
		evalFinishing atomic.Bool
		evalDone      atomic.Bool
		hostCalls     atomic.Int64
		limitHit      atomic.Bool
		permDenied    atomic.Bool
	)
	stopHostCalls := func() {
		evalFinishing.Store(true)
		evalDone.Store(true)
		cancelHost()
		hostWG.Wait()
	}
	defer stopHostCalls()

	sem := make(chan struct{}, r.cfg.MaxConcurrentHostCalls)
	if err := rt.SetFunc("__makoCall", func(call *qngg.FunctionCall) (*qngg.Value, error) {
		args := call.Args()
		var op, payload string
		if len(args) > 0 {
			op = args[0].String()
		}
		if len(args) > 1 {
			payload = args[1].String()
		}
		promise, res := rt.NewPromise()
		if evalFinishing.Load() {
			res.Resolve("0")
			return promise, nil
		}
		if _, ok := allowedOps[op]; !ok {
			permDenied.Store(true)
			res.Resolve("1" + fmt.Sprintf("%s: operation mako.%s is not permitted in this session", ErrPermissionDenied, op))
			return promise, nil
		}
		if req.Host == nil {
			res.Resolve("1mako." + op + ": host is not available")
			return promise, nil
		}
		if int(hostCalls.Add(1)) > r.cfg.MaxHostCalls {
			hostCalls.Add(-1)
			limitHit.Store(true)
			res.Resolve("1" + fmt.Sprintf("host call limit exceeded (max %d calls per script)", r.cfg.MaxHostCalls))
			return promise, nil
		}

		budget.beginHostCall()
		hostWG.Go(func() {
			var (
				out     []byte
				callErr error
			)
			defer func() {
				if rec := recover(); rec != nil {
					callErr = fmt.Errorf("mako.%s panic: %v", op, rec)
				}
				budget.endHostCall()
				if evalDone.Load() {
					return
				}
				if evalFinishing.Load() {
					res.Resolve("0")
					return
				}
				if callErr != nil {
					if errors.Is(callErr, ErrPermissionDenied) {
						permDenied.Store(true)
					}
					res.Resolve("1" + callErr.Error())
				} else {
					res.Resolve("0" + string(out))
				}
			}()

			if hostCtx.Err() != nil {
				callErr = hostCtx.Err()
				return
			}
			select {
			case sem <- struct{}{}:
			case <-hostCtx.Done():
				callErr = hostCtx.Err()
				return
			}
			defer func() { <-sem }()

			callRes, err := req.Host.Call(hostCtx, op, json.RawMessage(payload))
			if err != nil {
				callErr = err
				return
			}
			out, callErr = marshalHostCallResult(callRes, images)
		})
		return promise, nil
	}); err != nil {
		return finish(RunResult{
			Error: &ScriptError{Kind: ErrHostError, Message: err.Error()},
		})
	}

	if err := rt.SetFunc("__makoSleep", func(call *qngg.FunctionCall) (*qngg.Value, error) {
		args := call.Args()
		var ms int64
		if len(args) > 0 {
			ms = args[0].Int64()
		}
		if ms < 0 {
			ms = 0
		}
		if ms > 30_000 {
			ms = 30_000
		}
		promise, res := rt.NewPromise()
		if evalFinishing.Load() {
			res.Resolve("0")
			return promise, nil
		}
		if ms == 0 {
			res.Resolve("0")
			return promise, nil
		}
		budget.beginHostCall()
		hostWG.Go(func() {
			var sleepErr error
			defer func() {
				budget.endHostCall()
				if evalDone.Load() {
					return
				}
				if evalFinishing.Load() {
					res.Resolve("0")
					return
				}
				if sleepErr != nil {
					res.Resolve("1" + sleepErr.Error())
				} else {
					res.Resolve("0")
				}
			}()
			timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-hostCtx.Done():
				sleepErr = hostCtx.Err()
			}
		})
		return promise, nil
	}); err != nil {
		return finish(RunResult{
			Error: &ScriptError{Kind: ErrHostError, Message: err.Error()},
		})
	}

	if err := rt.Set("__makoLog", func(level, msg string) {
		logs.append(level, msg)
	}); err != nil {
		return finish(RunResult{Error: &ScriptError{Kind: ErrHostError, Message: err.Error()}})
	}
	if err := rt.Set("__makoAttachImage", func(id string) string {
		if err := images.attach(id); err != nil {
			return err.Error()
		}
		return ""
	}); err != nil {
		return finish(RunResult{Error: &ScriptError{Kind: ErrHostError, Message: err.Error()}})
	}
	if err := rt.Set("__makoActive", func() { budget.markActive() }); err != nil {
		return finish(RunResult{Error: &ScriptError{Kind: ErrHostError, Message: err.Error()}})
	}
	if err := rt.Set("__makoIdle", func(ep int64) int { return budget.markIdle(ep) }); err != nil {
		return finish(RunResult{Error: &ScriptError{Kind: ErrHostError, Message: err.Error()}})
	}
	if err := rt.Set("__makoPing", func(ep int64) bool { return budget.pingIdle(ep) }); err != nil {
		return finish(RunResult{Error: &ScriptError{Kind: ErrHostError, Message: err.Error()}})
	}
	if err := rt.Set("__makoIdleEpoch", func() int64 { return budget.idleEpoch() }); err != nil {
		return finish(RunResult{Error: &ScriptError{Kind: ErrHostError, Message: err.Error()}})
	}
	if err := rt.Set("__makoFinish", func() {
		evalFinishing.Store(true)
		cancelHost()
	}); err != nil {
		return finish(RunResult{Error: &ScriptError{Kind: ErrHostError, Message: err.Error()}})
	}

	argsMap := req.Args
	if argsMap == nil {
		argsMap = map[string]any{}
	}
	cfgBytes, err := json.Marshal(struct {
		Ops  []string       `json:"ops"`
		Self SelfInfo       `json:"self"`
		Args map[string]any `json:"args"`
	}{
		Ops:  opList,
		Self: req.Self,
		Args: argsMap,
	})
	if err != nil {
		return finish(RunResult{Error: &ScriptError{Kind: ErrHostError, Message: err.Error()}})
	}
	if err := rt.Set("__makoConfig", string(cfgBytes)); err != nil {
		return finish(RunResult{Error: &ScriptError{Kind: ErrHostError, Message: err.Error()}})
	}

	if err := rt.WithScope(func(_ *qngg.Scope) error {
		_, err := rt.Eval(budget, preludeJS, qngg.WithFilename("mako-codemode-prelude.js"))
		return err
	}); err != nil {
		logLines, logsTrunc := logs.snapshot()
		return finish(RunResult{
			Logs:          logLines,
			LogsTruncated: logsTrunc,
			HostCalls:     int(hostCalls.Load()),
			Error:         classifyScriptError(err, budget, limitHit.Load(), permDenied.Load()),
		})
	}

	driver := jsBody + "\n" + `
await (async () => {
  try {
    const __res = await __mako_user__();
    return __makoStringify(__res);
  } finally {
    __makoFinish();
  }
})()
`

	resume()
	val, evalErr := rt.Eval(budget, driver, qngg.WithFilename(filename), qngg.WithTopLevelAwait())
	stopHostCalls()

	logLines, logsTrunc := logs.snapshot()
	calls := int(hostCalls.Load())

	if evalErr != nil {
		if val != nil {
			val.Free()
		}
		imgs, dropped := images.collect(nil)
		return finish(RunResult{
			Logs:          logLines,
			LogsTruncated: logsTrunc,
			Images:        imgs,
			ImagesDropped: dropped,
			HostCalls:     calls,
			Error:         classifyScriptError(evalErr, budget, limitHit.Load(), permDenied.Load()),
		})
	}

	var rawOut string
	if val != nil {
		rawOut = val.String()
		val.Free()
	}

	var rawJSON json.RawMessage
	valueTruncated := false
	if rawOut != "" {
		rawBytes := []byte(rawOut)
		// Harvest any image handles BEFORE truncating oversized JSON values so
		// screenshots attached alongside large payloads are not silently lost.
		imgs, dropped := images.collect(rawBytes)
		if len(rawBytes) > r.cfg.MaxReturnBytes {
			valueTruncated = true
			preview := trimUTF8Bytes(rawOut, min(r.cfg.MaxReturnBytes, 1024))
			truncEnvelope, _ := json.Marshal(map[string]any{
				"truncated":     true,
				"total_bytes":   len(rawBytes),
				"max_bytes":     r.cfg.MaxReturnBytes,
				"preview":       preview,
				"truncation_ok": "filter or summarize data inside the script before returning",
			})
			rawJSON = truncEnvelope
		} else {
			rawJSON = rawBytes
		}
		return finish(RunResult{
			OK:             true,
			Value:          rawJSON,
			ValueTruncated: valueTruncated,
			Logs:           logLines,
			LogsTruncated:  logsTrunc,
			Images:         imgs,
			ImagesDropped:  dropped,
			HostCalls:      calls,
		})
	}

	imgs, dropped := images.collect(nil)
	return finish(RunResult{
		OK:            true,
		Logs:          logLines,
		LogsTruncated: logsTrunc,
		Images:        imgs,
		ImagesDropped: dropped,
		HostCalls:     calls,
	})
}

func (r *Runner) newRuntime() (*qngg.Runtime, error) {
	opts := []qngg.Option{
		qngg.WithMemoryLimit(r.cfg.MemoryLimit),
		qngg.WithMaxStackSize(r.cfg.StackLimit),
	}
	if r.cfg.CacheDir != "" {
		cache, err := qnggcache.Get(r.cfg.CacheDir)
		if err != nil {
			return nil, err
		}
		if cache != nil {
			opts = append(opts, qngg.WithCache(cache))
		}
	}
	if !r.cfg.DisableAOT {
		opts = append(opts, aot.WithAOT())
	}
	return qngg.New(opts...)
}

func (r *Runner) resolveWallTimeout(timeoutMs int) time.Duration {
	if timeoutMs <= 0 {
		return r.cfg.DefaultWallTimeout
	}
	d := time.Duration(timeoutMs) * time.Millisecond
	if d < MinWallTimeout {
		return MinWallTimeout
	}
	if d > r.cfg.MaxWallTimeout {
		return r.cfg.MaxWallTimeout
	}
	return d
}

// transpileUserCode wraps the script body in an async function without adding a
// leading newline so syntax errors and stack traces preserve 1:1 line numbers,
// then strips any TypeScript annotations via qngg/typescript.
func transpileUserCode(filename, code string) (string, error) {
	wrapped := "async function __mako_user__() {" + code + "\n}\n"
	out, err := typescript.Transpile(filename, wrapped)
	if err != nil {
		return "", fmt.Errorf("TypeScript/JavaScript syntax error: %w", err)
	}
	return out, nil
}

func marshalHostCallResult(res CallResult, images *imageStore) ([]byte, error) {
	if len(res.Images) == 0 {
		if res.JSON == nil {
			return nil, nil
		}
		return json.Marshal(res.JSON)
	}

	handles := make([]ImageHandle, 0, len(res.Images))
	for _, img := range res.Images {
		if h, ok := images.add(img); ok {
			handles = append(handles, h)
		}
	}
	if res.JSON == nil {
		if len(handles) == 1 {
			return json.Marshal(handles[0])
		}
		return json.Marshal(map[string]any{"images": handles})
	}

	// Merge handles into JSON object when res.JSON serializes to an object.
	b, err := json.Marshal(res.JSON)
	if err != nil {
		return nil, err
	}
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err == nil && obj != nil {
		if len(handles) == 1 {
			obj["__mako_image_id"] = handles[0].ID
			obj["mime_type"] = handles[0].MIMEType
			obj["bytes"] = handles[0].Bytes
		} else if len(handles) > 1 {
			obj["images"] = handles
		}
		return json.Marshal(obj)
	}
	return json.Marshal(map[string]any{
		"result": res.JSON,
		"images": handles,
	})
}

func classifyScriptError(err error, budget *scriptBudget, limitHit, permDenied bool) *ScriptError {
	if reason := budget.reason(); reason != nil {
		switch {
		case errors.Is(reason, errCPUBudget):
			return &ScriptError{Kind: ErrCPUBudget, Message: reason.Error()}
		case errors.Is(reason, errWallTimeout):
			return &ScriptError{Kind: ErrWallTimeout, Message: reason.Error()}
		case errors.Is(reason, context.Canceled), errors.Is(reason, context.DeadlineExceeded):
			return &ScriptError{Kind: ErrCancelled, Message: reason.Error()}
		}
	}

	msg := err.Error()
	var stack string
	var qerr *qngg.Error
	if errors.As(err, &qerr) {
		if qerr.Message != "" {
			if qerr.Name != "" {
				msg = qerr.Name + ": " + qerr.Message
			} else {
				msg = qerr.Message
			}
		}
		stack = strings.TrimSpace(qerr.Stack)
		switch {
		case qerr.Name == "SyntaxError":
			return &ScriptError{Kind: ErrSyntax, Message: msg, Stack: stack}
		case isMemoryLimitError(msg):
			return &ScriptError{Kind: ErrMemoryLimit, Message: msg, Stack: stack}
		}
	}

	if isMemoryLimitError(msg) {
		return &ScriptError{Kind: ErrMemoryLimit, Message: msg, Stack: stack}
	}
	if limitHit && strings.Contains(msg, "host call limit exceeded") {
		return &ScriptError{Kind: ErrHostCallLimit, Message: msg, Stack: stack}
	}
	if permDenied && strings.Contains(msg, ErrPermissionDenied.Error()) {
		return &ScriptError{Kind: ErrPermissionDeniedKind, Message: msg, Stack: stack}
	}
	return &ScriptError{
		Kind:    ErrJS,
		Message: msg,
		Stack:   stack,
	}
}

func isMemoryLimitError(msg string) bool {
	low := strings.ToLower(msg)
	return strings.Contains(low, "out of memory") ||
		strings.Contains(low, "memory limit") ||
		strings.Contains(low, "maximum call stack size exceeded") ||
		strings.Contains(low, "stack overflow")
}

package zedhost

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/mako/internal/dev/zed"
)

// WorkerEnv is set to "1" in the environment of a killable child worker
// subprocess spawned by RunIsolatedCommand / RunIsolatedConfiguration.
const WorkerEnv = "MAKO_ZEDHOST_WORKER"

// runningInWorker is set by MaybeRunWorker before unsetting WorkerEnv so
// platform subprocess helpers know they are executing inside a dedicated
// worker process group.
var runningInWorker atomic.Bool

const (
	workerOpCommand       = "command"
	workerOpConfiguration = "configuration"

	workerInstallBudget = 2 * time.Minute
	workerDefaultBudget = defaultCallTimeout

	maxWorkerRequestBytes  = 16 << 20
	maxWorkerResponseBytes = 16 << 20
	maxWorkerStderrBytes   = 64 << 10
)

var errWorkerRequestTooLarge = errors.New("worker request exceeds size limit")

// processTreeRegistry tracks active child process trees spawned by zedhost so
// an isolated worker whose parent dies (stdin EOF) can immediately kill all
// child process groups / Windows Job Objects before exiting.
type processTreeRegistry struct {
	mu     sync.Mutex
	closed bool
	nextID uint64
	kills  map[uint64]func()
}

var activeProcessTrees processTreeRegistry

func (r *processTreeRegistry) register(kill func()) func() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		kill()
		return func() {}
	}
	r.nextID++
	id := r.nextID
	if r.kills == nil {
		r.kills = map[uint64]func(){}
	}
	r.kills[id] = kill
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		delete(r.kills, id)
		r.mu.Unlock()
	}
}

func (r *processTreeRegistry) killAll() {
	r.mu.Lock()
	r.closed = true
	kills := make([]func(), 0, len(r.kills))
	for _, fn := range r.kills {
		kills = append(kills, fn)
	}
	r.kills = nil
	r.mu.Unlock()
	for _, fn := range kills {
		fn()
	}
}

func readBoundedLine(br *bufio.Reader, maxBytes int) (line []byte, hitEOF bool, err error) {
	for {
		frag, rerr := br.ReadSlice('\n')
		if rerr == nil {
			if len(line)+len(frag) > maxBytes {
				return nil, false, errWorkerRequestTooLarge
			}
			line = append(line, frag...)
			return line, false, nil
		}
		if errors.Is(rerr, bufio.ErrBufferFull) {
			if len(line)+len(frag) > maxBytes {
				return nil, false, errWorkerRequestTooLarge
			}
			line = append(line, frag...)
			continue
		}
		if errors.Is(rerr, io.EOF) {
			if len(line)+len(frag) > maxBytes {
				return nil, true, errWorkerRequestTooLarge
			}
			line = append(line, frag...)
			return line, true, nil
		}
		return nil, false, rerr
	}
}

// IsolatedRequest configures a single WASM extension operation executed in a
// killable worker subprocess so blocking WASI host calls (such as
// pollable.block) can always be preempted on context cancellation.
type IsolatedRequest struct {
	WorkDir   string        `json:"work_dir"`
	Extension zed.Extension `json:"extension"`
	ServerID  string        `json:"server_id"`
	// Settings maps server ID to the JSON string returned for get-settings in
	// the "context_servers" category.
	Settings map[string]string `json:"settings,omitempty"`
	// DefaultContextServerSettings, when non-empty, is returned for
	// "context_servers" keys absent from Settings.
	DefaultContextServerSettings string `json:"default_context_server_settings,omitempty"`
	AllowInstall                 bool   `json:"allow_install,omitempty"`
	AllowExec                    bool   `json:"allow_exec,omitempty"`
}

type workerRequest struct {
	Op        string          `json:"op"`
	Request   IsolatedRequest `json:"request"`
	TimeoutNS int64           `json:"timeout_ns,omitempty"`
}

type workerResponse struct {
	Command       *Command                    `json:"command,omitempty"`
	Configuration *ContextServerConfiguration `json:"configuration,omitempty"`
	Error         string                      `json:"error,omitempty"`
	ErrKind       string                      `json:"err_kind,omitempty"`
}

// MaybeRunWorker checks whether the current process was started as a zedhost
// isolated worker subprocess. When MAKO_ZEDHOST_WORKER=1 is set, it reads a
// JSON request from stdin, executes the extension call, writes the JSON
// response to stdout, and returns true (exiting non-zero only on unrecoverable
// protocol I/O failures). Otherwise it returns false immediately.
func MaybeRunWorker() bool {
	if os.Getenv(WorkerEnv) != "1" {
		return false
	}
	runningInWorker.Store(true)
	defer runningInWorker.Store(false)
	_ = os.Unsetenv(WorkerEnv)
	out := os.Stdout
	os.Stdout = os.Stderr
	code := runWorker(os.Stdin, out, true)
	os.Stdout = out
	if code != 0 {
		os.Exit(code)
	}
	return true
}

func runWorker(in io.Reader, out io.Writer, watchStdinEOF bool) int {
	br := bufio.NewReader(in)
	raw, hitEOF, err := readBoundedLine(br, maxWorkerRequestBytes)
	if err != nil {
		if errors.Is(err, errWorkerRequestTooLarge) {
			fmt.Fprintf(os.Stderr, "zedhost worker: request exceeds %d bytes\n", maxWorkerRequestBytes)
		} else {
			fmt.Fprintf(os.Stderr, "zedhost worker: reading request: %v\n", err)
		}
		return 2
	}
	var wreq workerRequest
	if err := json.Unmarshal(bytes.TrimSpace(raw), &wreq); err != nil {
		fmt.Fprintf(os.Stderr, "zedhost worker: decoding request: %v\n", err)
		return 2
	}

	ctx, cancel := context.WithCancel(context.Background())
	if wreq.TimeoutNS > 0 {
		var timeoutCancel context.CancelFunc
		ctx, timeoutCancel = context.WithTimeout(ctx, time.Duration(wreq.TimeoutNS))
		defer timeoutCancel()
	}
	defer cancel()

	var finished atomic.Bool
	if watchStdinEOF && !hitEOF {
		go func() {
			_, _ = io.Copy(io.Discard, br)
			if finished.Load() {
				return
			}
			cancel()
			activeProcessTrees.killAll()
			if !finished.Load() {
				os.Exit(1)
			}
		}()
	}

	var settingsFn func(category, key string) (string, error)
	if len(wreq.Request.Settings) > 0 || wreq.Request.DefaultContextServerSettings != "" {
		settingsMap := wreq.Request.Settings
		def := wreq.Request.DefaultContextServerSettings
		settingsFn = func(category, key string) (string, error) {
			if category != "context_servers" {
				return "", nil
			}
			if s, ok := settingsMap[key]; ok {
				return s, nil
			}
			return def, nil
		}
	}

	h := &Host{
		WorkDir:      wreq.Request.WorkDir,
		Settings:     settingsFn,
		AllowInstall: wreq.Request.AllowInstall,
		AllowExec:    wreq.Request.AllowExec,
		Log:          slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
	}

	var resp workerResponse
	ext, err := h.Load(ctx, wreq.Request.Extension)
	if err != nil {
		resp = workerErrorResponse(err)
	} else {
		defer ext.Close()
		switch wreq.Op {
		case workerOpCommand:
			cmd, callErr := ext.ContextServerCommand(ctx, wreq.Request.ServerID)
			if callErr != nil {
				resp = workerErrorResponse(callErr)
			} else {
				resp.Command = &cmd
			}
		case workerOpConfiguration:
			cfg, callErr := ext.ContextServerConfiguration(ctx, wreq.Request.ServerID)
			if callErr != nil {
				resp = workerErrorResponse(callErr)
			} else {
				resp.Configuration = cfg
			}
		default:
			resp = workerResponse{Error: fmt.Sprintf("zedhost worker: unknown op %q", wreq.Op)}
		}
	}

	encoded, err := json.Marshal(resp)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zedhost worker: encoding response: %v\n", err)
		return 2
	}
	if _, err := out.Write(encoded); err != nil {
		fmt.Fprintf(os.Stderr, "zedhost worker: writing response: %v\n", err)
		return 2
	}
	finished.Store(true)
	return 0
}

func workerErrorResponse(err error) workerResponse {
	resp := workerResponse{Error: err.Error()}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		resp.ErrKind = "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		resp.ErrKind = "canceled"
	}
	return resp
}

// RunIsolatedCommand loads the extension and calls ContextServerCommand in a
// killable worker subprocess.
func RunIsolatedCommand(ctx context.Context, req IsolatedRequest) (Command, error) {
	resp, err := runIsolated(ctx, workerOpCommand, req)
	if err != nil {
		return Command{}, err
	}
	if resp.Command == nil {
		return Command{}, errors.New("zedhost: worker returned no command")
	}
	return *resp.Command, nil
}

// RunIsolatedConfiguration loads the extension and calls
// ContextServerConfiguration in a killable worker subprocess.
func RunIsolatedConfiguration(ctx context.Context, req IsolatedRequest) (*ContextServerConfiguration, error) {
	resp, err := runIsolated(ctx, workerOpConfiguration, req)
	if err != nil {
		return nil, err
	}
	return resp.Configuration, nil
}

func runIsolated(ctx context.Context, op string, req IsolatedRequest) (workerResponse, error) {
	if !validExtID(req.Extension.ID) {
		return workerResponse{}, fmt.Errorf("zedhost: invalid extension ID %q", req.Extension.ID)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var cancel context.CancelFunc = func() {}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		budget := workerDefaultBudget
		if req.AllowInstall {
			budget = workerInstallBudget
		}
		ctx, cancel = context.WithTimeout(ctx, budget)
	}
	defer cancel()
	if err := ctx.Err(); err != nil {
		return workerResponse{}, fmt.Errorf("zedhost: %s: %w", req.Extension.ID, err)
	}

	var timeoutNS int64
	if dl, ok := ctx.Deadline(); ok {
		rem := time.Until(dl)
		if rem <= 0 {
			return workerResponse{}, fmt.Errorf("zedhost: %s: %w", req.Extension.ID, context.DeadlineExceeded)
		}
		timeoutNS = int64(rem)
	}

	payload, err := json.Marshal(workerRequest{
		Op:        op,
		Request:   req,
		TimeoutNS: timeoutNS,
	})
	if err != nil {
		return workerResponse{}, fmt.Errorf("zedhost: %s: encoding worker request: %w", req.Extension.ID, err)
	}

	exe, err := os.Executable()
	if err != nil {
		return workerResponse{}, fmt.Errorf("zedhost: %s: locating executable: %w", req.Extension.ID, err)
	}
	var args []string
	if strings.HasSuffix(exe, ".test") || strings.HasSuffix(exe, ".test.exe") {
		args = []string{"-test.run=^$"}
	}

	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = setEnvVar(os.Environ(), WorkerEnv, "1")
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return workerResponse{}, fmt.Errorf("zedhost: %s: opening worker stdin pipe: %w", req.Extension.ID, err)
	}

	outBudget := newOutputBudget(maxWorkerResponseBytes, cancel)
	stdout := &limitedBuffer{budget: outBudget}
	stderr := &cappedBuffer{max: maxWorkerStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err = runWorkerProcessTree(cmd, stdinPipe, payload)
	if outBudget.exceeded.Load() {
		return workerResponse{}, fmt.Errorf("zedhost: %s: worker response exceeds %d bytes limit", req.Extension.ID, maxWorkerResponseBytes)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return workerResponse{}, fmt.Errorf("zedhost: %s: %w", req.Extension.ID, ctxErr)
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return workerResponse{}, fmt.Errorf("zedhost: %s: worker failed: %v: %s", req.Extension.ID, err, msg)
		}
		return workerResponse{}, fmt.Errorf("zedhost: %s: worker failed: %w", req.Extension.ID, err)
	}

	var resp workerResponse
	if err := json.Unmarshal(stdout.buf.Bytes(), &resp); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return workerResponse{}, fmt.Errorf("zedhost: %s: decoding worker response: %v (stderr: %s)", req.Extension.ID, err, msg)
		}
		return workerResponse{}, fmt.Errorf("zedhost: %s: decoding worker response: %w", req.Extension.ID, err)
	}
	if resp.Error != "" {
		switch resp.ErrKind {
		case "deadline_exceeded":
			return workerResponse{}, fmt.Errorf("%s: %w", resp.Error, context.DeadlineExceeded)
		case "canceled":
			return workerResponse{}, fmt.Errorf("%s: %w", resp.Error, context.Canceled)
		default:
			return workerResponse{}, errors.New(resp.Error)
		}
	}
	return resp, nil
}

// cappedBuffer retains up to max bytes and silently discards the remainder so
// noisy stderr diagnostics never fail or OOM the parent process.
type cappedBuffer struct {
	max int
	buf bytes.Buffer
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if rem := c.max - c.buf.Len(); rem > 0 {
		if len(p) <= rem {
			_, _ = c.buf.Write(p)
		} else {
			_, _ = c.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	return c.buf.String()
}

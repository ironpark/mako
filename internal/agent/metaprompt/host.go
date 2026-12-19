package metaprompt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/qngg"

	"github.com/ironpark/mako/internal/dev/codesearch"
)

const (
	// MaxUseDepth bounds nested {@use} / mako.use meta prompt calls.
	MaxUseDepth = 4

	// DefaultGitDiffMaxBytes is the default output size limit for mako.git.diff.
	DefaultGitDiffMaxBytes = 128 << 10

	// DefaultGitLogLimit and MaxGitLogLimit bound mako.git.log commit counts.
	DefaultGitLogLimit = 10
	MaxGitLogLimit     = 100

	// DefaultFSReadMaxBytes, MaxFSReadBytes, and MaxFSGlobResults bound mako.fs calls.
	DefaultFSReadMaxBytes = 256 << 10
	MaxFSReadBytes        = 1 << 20
	MaxFSGlobResults      = 500

	// DefaultFSGrepMaxMatches and MaxFSGrepMatches bound mako.fs.grep calls.
	DefaultFSGrepMaxMatches = codesearch.DefaultMaxMatches
	MaxFSGrepMatches        = codesearch.MaxMatchesLimit
	MaxFSGrepContext        = codesearch.MaxContextLines

	// DefaultSessionRecentLimit and MaxSessionRecentLimit bound mako.session.recent calls.
	DefaultSessionRecentLimit = 6
	MaxSessionRecentLimit     = 30
)

var (
	errScriptCPU  = errors.New("its JavaScript ran too long")
	errScriptWall = errors.New("its meta prompt script ran too long")
)

type (
	useStackKey       struct{}
	useFramePushedKey struct{}
)

func pendingUseFrame(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	name, _ := ctx.Value(useFramePushedKey{}).(string)
	return name
}

func clearUseFrameMarker(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	if pendingUseFrame(ctx) == "" {
		return ctx
	}
	return context.WithValue(ctx, useFramePushedKey{}, "")
}

// UseStack returns a copy of the active meta-prompt use call stack stored in ctx.
func UseStack(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	stack, _ := ctx.Value(useStackKey{}).([]string)
	if len(stack) == 0 {
		return nil
	}
	return slices.Clone(stack)
}

// UseDepth returns the current nesting depth of meta-prompt use calls in ctx.
func UseDepth(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	stack, _ := ctx.Value(useStackKey{}).([]string)
	return len(stack)
}

// WithUseFrame pushes name onto the meta-prompt use stack in ctx, rejecting
// cycles (a -> b -> a) and nesting depths >= MaxUseDepth. If name was already
// pushed as the pending transition for the current use hop, ctx is returned
// unchanged so Host.Use implementations that also call WithUseFrame do not
// double-push the same hop.
func WithUseFrame(ctx context.Context, name string) (context.Context, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("meta prompt use: name is required")
	}
	if pending := pendingUseFrame(ctx); pending != "" {
		if pending == name {
			return ctx, nil
		}
		ctx = context.WithValue(ctx, useFramePushedKey{}, "")
	}
	stack := UseStack(ctx)
	if slices.Contains(stack, name) {
		chain := append(stack, name)
		return nil, fmt.Errorf("meta prompt use cycle detected: %s", strings.Join(chain, " -> "))
	}
	if len(stack) >= MaxUseDepth {
		return nil, fmt.Errorf("meta prompt use depth limit (%d) exceeded calling %q (stack: %s)", MaxUseDepth, name, strings.Join(stack, " -> "))
	}
	next := make([]string, len(stack)+1)
	copy(next, stack)
	next[len(stack)] = name
	return context.WithValue(ctx, useStackKey{}, next), nil
}

// ensurePendingUseFrame pushes name onto ctx's use stack if not already pushed
// for this use hop, and records it as pending until the child FillWith starts.
func ensurePendingUseFrame(ctx context.Context, name string) (context.Context, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("meta prompt use: name is required")
	}
	if pendingUseFrame(ctx) == name {
		return ctx, nil
	}
	next, err := WithUseFrame(ctx, name)
	if err != nil {
		return nil, err
	}
	return context.WithValue(next, useFramePushedKey{}, name), nil
}

// enterUseFrame records a meta prompt as actively executing in ctx. When name
// matches the pending use frame pushed for this hop, it consumes the marker
// without double-pushing; otherwise it pushes name via WithUseFrame.
func enterUseFrame(ctx context.Context, name string) (context.Context, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	name = strings.TrimSpace(name)
	pending := pendingUseFrame(ctx)
	cleared := clearUseFrameMarker(ctx)
	if name == "" {
		return cleared, nil
	}
	if pending != "" && pending == name {
		return cleared, nil
	}
	return WithUseFrame(cleared, name)
}

// AgentCatalog lists agents, profiles, and models available on the node.
type AgentCatalog struct {
	NodeID string       `json:"nodeId"`
	Agents []AgentEntry `json:"agents"`
}

// AgentEntry describes an agent available to meta prompt scripts.
type AgentEntry struct {
	Name            string         `json:"name"`
	Command         string         `json:"command,omitempty"`
	Profiles        []ProfileEntry `json:"profiles"`
	Models          []ModelEntry   `json:"models"`
	Yolo            bool           `json:"yolo"`
	SupportsYolo    bool           `json:"supportsYolo"`
	SupportsModel   bool           `json:"supportsModel"`
	SupportsEffort  bool           `json:"supportsEffort"`
	SupportsOneShot bool           `json:"supportsOneShot"`
	SupportsSpawn   bool           `json:"supportsSpawn"`
	AllowAgent      bool           `json:"allowAgent"`
	AllowMetaPrompt bool           `json:"allowMetaPrompt"`
}

// ProfileEntry describes one configured profile of an agent.
type ProfileEntry struct {
	Name            string `json:"name"`
	Description     string `json:"description,omitempty"`
	Model           string `json:"model,omitempty"`
	Effort          string `json:"effort,omitempty"`
	Yolo            bool   `json:"yolo"`
	Spawnable       bool   `json:"spawnable"`
	AllowAgent      bool   `json:"allowAgent"`
	AllowMetaPrompt bool   `json:"allowMetaPrompt"`
}

// ModelEntry describes a model offered by an agent and its supported efforts.
type ModelEntry struct {
	ID      string   `json:"id"`
	Name    string   `json:"name,omitempty"`
	Efforts []string `json:"efforts,omitempty"`
}

// SpawnRequest configures a Mako sub-agent session launched from a meta prompt.
type SpawnRequest struct {
	Target  string `json:"target,omitempty"`
	Agent   string `json:"agent,omitempty"`
	Profile string `json:"profile,omitempty"`
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	Yolo    *bool  `json:"yolo,omitempty"`
	Name    string `json:"name,omitempty"`
	Project string `json:"project,omitempty"`
	Prompt  string `json:"prompt"`
}

// SpawnResult describes the child Mako session started by Spawn.
type SpawnResult struct {
	SessionID string `json:"sessionId"`
	Agent     string `json:"agent"`
	Profile   string `json:"profile,omitempty"`
	Name      string `json:"name,omitempty"`
	Project   string `json:"project,omitempty"`
}

// AskRequest configures a single non-interactive agent prompt execution.
type AskRequest struct {
	Target  string `json:"target,omitempty"`
	Agent   string `json:"agent,omitempty"`
	Profile string `json:"profile,omitempty"`
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	Yolo    *bool  `json:"yolo,omitempty"`
	Project string `json:"project,omitempty"`
	Prompt  string `json:"prompt"`
	Format  string `json:"format,omitempty"` // "text" or "json"
	Schema  any    `json:"schema,omitempty"`
}

// AskResult returns the output from a one-off prompt call.
type AskResult struct {
	Output string `json:"output"`
	Format string `json:"format"`
}

// GitStatus summarizes repository branch, HEAD, cleanliness, and changed files.
type GitStatus struct {
	Branch string          `json:"branch"`
	Head   string          `json:"head"`
	Clean  bool            `json:"clean"`
	Files  []GitFileStatus `json:"files"`
}

// GitFileStatus describes one changed path in GitStatus.
type GitFileStatus struct {
	Path     string `json:"path"`
	Index    string `json:"index"`
	Worktree string `json:"worktree"`
}

// GitDiffRequest configures mako.git.diff.
type GitDiffRequest struct {
	Staged   bool     `json:"staged,omitempty"`
	Base     string   `json:"base,omitempty"`
	Paths    []string `json:"paths,omitempty"`
	MaxBytes int      `json:"maxBytes,omitempty"`
}

// GitLogRequest configures mako.git.log.
type GitLogRequest struct {
	Limit int    `json:"limit,omitempty"`
	Base  string `json:"base,omitempty"`
	Path  string `json:"path,omitempty"`
}

// GitCommit describes one commit entry returned by mako.git.log.
type GitCommit struct {
	Hash      string `json:"hash"`
	ShortHash string `json:"shortHash"`
	Author    string `json:"author"`
	Date      string `json:"date"`
	Subject   string `json:"subject"`
}

// SessionContext describes the active Mako session invoking a meta prompt.
type SessionContext struct {
	SessionID string `json:"sessionId"`
	NodeID    string `json:"nodeId"`
	Agent     string `json:"agent"`
	Profile   string `json:"profile,omitempty"`
	Model     string `json:"model,omitempty"`
	Project   string `json:"project,omitempty"`
	Branch    string `json:"branch,omitempty"`
}

// SessionTurn represents one recent conversation turn in the active session.
type SessionTurn struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// FSGrepRequest configures mako.fs.grep.
type FSGrepRequest struct {
	Pattern       string   `json:"pattern"`
	Paths         []string `json:"paths,omitempty"`
	Types         []string `json:"types,omitempty"`
	TypesNot      []string `json:"typesNot,omitempty"`
	Globs         []string `json:"globs,omitempty"`
	FixedStrings  bool     `json:"fixedStrings,omitempty"`
	IgnoreCase    bool     `json:"ignoreCase,omitempty"`
	CaseSensitive bool     `json:"caseSensitive,omitempty"`
	WordRegexp    bool     `json:"wordRegexp,omitempty"`
	Hidden        bool     `json:"hidden,omitempty"`
	NoIgnore      bool     `json:"noIgnore,omitempty"`
	Context       int      `json:"context,omitempty"`
	Before        int      `json:"before,omitempty"`
	After         int      `json:"after,omitempty"`
	MaxMatches    int      `json:"maxMatches,omitempty"`
	MaxPerFile    int      `json:"maxPerFile,omitempty"`
	FilesOnly     bool     `json:"filesOnly,omitempty"`
}

// ToCodesearch converts FSGrepRequest into a codesearch.Request.
func (r FSGrepRequest) ToCodesearch() codesearch.Request {
	return codesearch.Request{
		Pattern:       r.Pattern,
		Paths:         r.Paths,
		Types:         r.Types,
		TypesNot:      r.TypesNot,
		Globs:         r.Globs,
		FixedStrings:  r.FixedStrings,
		IgnoreCase:    r.IgnoreCase,
		CaseSensitive: r.CaseSensitive,
		WordRegexp:    r.WordRegexp,
		Hidden:        r.Hidden,
		NoIgnore:      r.NoIgnore,
		Context:       r.Context,
		Before:        r.Before,
		After:         r.After,
		MaxMatches:    r.MaxMatches,
		MaxPerFile:    r.MaxPerFile,
		FilesOnly:     r.FilesOnly,
	}
}

// FSGrepContextLine is a non-matching context line around an FSGrepMatch.
type FSGrepContextLine = codesearch.ContextLine

// FSGrepSpan is a byte offset span within FSGrepMatch.Text.
type FSGrepSpan = codesearch.Span

// FSGrepMatch is a single matching line returned by mako.fs.grep.
type FSGrepMatch = codesearch.Match

// FSGrepResult is the structured result returned by mako.fs.grep.
type FSGrepResult = codesearch.Result

// ErrUnsupported is returned by UnimplementedHost and by Services when a
// domain capability is not configured.
var ErrUnsupported = errors.New("metaprompt host operation not supported")

// AgentHost backs mako.agents, mako.spawn, mako.ask, and mako.decide.
type AgentHost interface {
	Agents(ctx context.Context, agentName string, refresh bool) (AgentCatalog, error)
	Spawn(ctx context.Context, req SpawnRequest) (SpawnResult, error)
	Ask(ctx context.Context, req AskRequest) (AskResult, error)
	Decide(ctx context.Context, rawJSON []byte) ([]byte, error)
}

// GitHost backs mako.git.status, mako.git.diff, and mako.git.log.
type GitHost interface {
	GitStatus(ctx context.Context) (GitStatus, error)
	GitDiff(ctx context.Context, req GitDiffRequest) (string, error)
	GitLog(ctx context.Context, req GitLogRequest) ([]GitCommit, error)
}

// FSHost backs mako.fs.read, mako.fs.glob, and mako.fs.grep.
type FSHost interface {
	FSRead(ctx context.Context, path string, maxBytes int) (string, error)
	FSGlob(ctx context.Context, pattern string) ([]string, error)
	FSGrep(ctx context.Context, req FSGrepRequest) (FSGrepResult, error)
}

// SessionHost backs mako.session.info and mako.session.recent.
type SessionHost interface {
	SessionInfo(ctx context.Context) (SessionContext, error)
	SessionRecent(ctx context.Context, limit int) ([]SessionTurn, error)
}

// RuntimeHost backs mako.use, mako.status, and mako.tool.
type RuntimeHost interface {
	Use(ctx context.Context, name string, args map[string]any) (string, error)
	Status(ctx context.Context, message string)
	Tool(ctx context.Context, name string, args map[string]any) (any, error)
}

// Host connects meta prompt JavaScript (`mako.*`) to a live Mako node.
// Implementations that only serve a subset of domains can compose them via
// Services or embed UnimplementedHost.
type Host interface {
	AgentHost
	GitHost
	FSHost
	SessionHost
	RuntimeHost
}

// SplitTarget resolves "agent:profile" shorthand across target, agentName, and profile.
func SplitTarget(target, agentName, profile string) (string, string) {
	if target != "" {
		a, p, hasColon := strings.Cut(target, ":")
		if agentName == "" {
			agentName = a
		}
		if hasColon && profile == "" {
			profile = p
		}
	}
	if profile == "" && strings.Contains(agentName, ":") {
		a, p, _ := strings.Cut(agentName, ":")
		agentName, profile = a, p
	}
	return strings.TrimSpace(agentName), strings.TrimSpace(profile)
}

// SchemaJSON normalizes an AskRequest.Schema value (string or JSON object) to a JSON string.
func SchemaJSON(schema any) (string, error) {
	if schema == nil {
		return "", nil
	}
	switch s := schema.(type) {
	case string:
		return strings.TrimSpace(s), nil
	default:
		b, err := json.Marshal(s)
		if err != nil {
			return "", fmt.Errorf("schema: %w", err)
		}
		return string(b), nil
	}
}

type scriptBudget struct {
	parent        context.Context
	done          chan struct{}
	deadline      time.Time
	cpu           time.Duration
	pingInterval  time.Duration
	watchdogGrace time.Duration

	mu            sync.Mutex
	err           error
	released      bool
	left          time.Duration
	started       time.Time
	jsActive      bool
	syncPaused    int
	inFlight      int
	epoch         int64
	timer         *time.Timer
	wall          *time.Timer
	watchdog      *time.Timer
	lastPing      time.Time
	watchdogEpoch int64
	stop          func() bool
}

func watchdogIntervals(cpu time.Duration) (pingInterval, watchdogGrace time.Duration) {
	if cpu <= 0 {
		return 10 * time.Millisecond, 30 * time.Millisecond
	}
	pingInterval = min(max(cpu/6, 10*time.Millisecond), 50*time.Millisecond)
	watchdogGrace = min(max(pingInterval*3, 75*time.Millisecond), 200*time.Millisecond)
	if capGrace := max(cpu/2, 30*time.Millisecond); watchdogGrace > capGrace {
		watchdogGrace = capGrace
		pingInterval = max(watchdogGrace/3, 5*time.Millisecond)
	}
	return pingInterval, watchdogGrace
}

func newBudget(parent context.Context, cpu, wall time.Duration) *scriptBudget {
	if parent == nil {
		parent = context.Background()
	}
	deadline := time.Now().Add(wall)
	if pd, ok := parent.Deadline(); ok && pd.Before(deadline) {
		deadline = pd
	}
	b := &scriptBudget{
		parent:   parent,
		done:     make(chan struct{}),
		deadline: deadline,
		cpu:      cpu,
		left:     cpu,
		started:  time.Now(),
		jsActive: true,
	}
	b.pingInterval, b.watchdogGrace = watchdogIntervals(b.cpu)
	b.mu.Lock()
	if err := parent.Err(); err != nil {
		b.endLocked(err)
	} else {
		b.timer = time.AfterFunc(cpu, b.endCPU)
		b.wall = time.AfterFunc(wall, func() { b.end(errScriptWall) })
		b.stop = context.AfterFunc(parent, func() { b.end(parent.Err()) })
	}
	b.mu.Unlock()
	return b
}

func (b *scriptBudget) endCPU() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.jsActive || b.syncPaused > 0 || b.err != nil || b.released {
		return
	}
	if elapsed := time.Since(b.started); elapsed < b.left {
		if b.timer != nil {
			b.timer.Reset(b.left - elapsed)
		}
		return
	}
	b.endLocked(errScriptCPU)
}

func (b *scriptBudget) endLocked(err error) {
	if b.err != nil {
		return
	}
	b.err = err
	b.stopWatchdogLocked()
	if b.timer != nil {
		b.timer.Stop()
	}
	close(b.done)
}

func (b *scriptBudget) end(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.endLocked(err)
}

func (b *scriptBudget) stopWatchdogLocked() {
	if b.watchdog != nil {
		b.watchdog.Stop()
		b.watchdog = nil
	}
	b.watchdogEpoch = 0
}

func (b *scriptBudget) armWatchdogLocked(ep int64) {
	b.stopWatchdogLocked()
	b.lastPing = time.Now()
	b.watchdogEpoch = ep
	b.watchdog = time.AfterFunc(b.watchdogGrace, func() {
		b.onWatchdog(ep)
	})
}

func (b *scriptBudget) pingMs() int {
	return max(int(b.pingInterval/time.Millisecond), 1)
}

func (b *scriptBudget) setIdleLocked() {
	if !b.jsActive || b.err != nil || b.released {
		return
	}
	b.jsActive = false
	if b.timer != nil {
		b.timer.Stop()
	}
	b.left -= time.Since(b.started)
}

func (b *scriptBudget) setActiveLocked() {
	b.stopWatchdogLocked()
	if b.jsActive || b.syncPaused > 0 || b.err != nil || b.released {
		return
	}
	b.jsActive = true
	b.started = time.Now()
	if b.left <= 0 {
		b.endLocked(errScriptCPU)
		return
	}
	if b.timer != nil {
		b.timer.Reset(b.left)
	}
}

func (b *scriptBudget) pauseSync() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.syncPaused++
	if b.syncPaused == 1 {
		b.stopWatchdogLocked()
		b.setIdleLocked()
	}
}

func (b *scriptBudget) resumeSync() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.syncPaused > 0 {
		b.syncPaused--
	}
	if b.syncPaused == 0 {
		b.epoch++
		b.setActiveLocked()
	}
}

func (b *scriptBudget) beginHostCall() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.inFlight++
	b.epoch++
	b.setActiveLocked()
	return b.epoch
}

func (b *scriptBudget) endHostCall() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.inFlight > 0 {
		b.inFlight--
	}
	b.epoch++
	b.setActiveLocked()
}

func (b *scriptBudget) markActive() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.epoch++
	b.setActiveLocked()
}

func (b *scriptBudget) markIdle(expectedEpoch int64) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.jsActive || b.syncPaused > 0 || b.err != nil || b.released || b.inFlight == 0 || b.epoch != expectedEpoch {
		return 0
	}
	b.setIdleLocked()
	if b.left <= 0 {
		b.endLocked(errScriptCPU)
		return 0
	}
	b.armWatchdogLocked(expectedEpoch)
	return b.pingMs()
}

func (b *scriptBudget) pingIdle(expectedEpoch int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.jsActive || b.syncPaused > 0 || b.err != nil || b.released || b.inFlight == 0 || b.epoch != expectedEpoch || b.watchdogEpoch != expectedEpoch {
		return false
	}
	b.lastPing = time.Now()
	if b.watchdog != nil {
		b.watchdog.Reset(b.watchdogGrace)
	} else {
		b.armWatchdogLocked(expectedEpoch)
	}
	return true
}

func (b *scriptBudget) onWatchdog(expectedEpoch int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.jsActive || b.syncPaused > 0 || b.err != nil || b.released || b.inFlight == 0 || b.epoch != expectedEpoch || b.watchdogEpoch != expectedEpoch {
		return
	}
	if elapsed := time.Since(b.lastPing); elapsed < b.watchdogGrace {
		if b.watchdog != nil {
			b.watchdog.Reset(b.watchdogGrace - elapsed)
		}
		return
	} else {
		b.left -= elapsed
	}
	b.epoch++
	b.setActiveLocked()
}

func (b *scriptBudget) idleEpoch() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.inFlight == 0 {
		return 0
	}
	return b.epoch
}

func (b *scriptBudget) release() {
	b.mu.Lock()
	b.released = true
	b.stopWatchdogLocked()
	timer := b.timer
	wall := b.wall
	stop := b.stop
	b.mu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	if wall != nil {
		wall.Stop()
	}
	if stop != nil {
		stop()
	}
}

func (b *scriptBudget) exceeded() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if errors.Is(b.err, errScriptCPU) || errors.Is(b.err, errScriptWall) {
		return b.err
	}
	return nil
}

// cancelled is the caller's context error the budget ended with, or nil
// when it has not ended, or ran out of time on its own.
func (b *scriptBudget) cancelled() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err == nil || errors.Is(b.err, errScriptCPU) || errors.Is(b.err, errScriptWall) {
		return nil
	}
	return b.err
}

func (b *scriptBudget) Deadline() (time.Time, bool) { return b.deadline, true }
func (b *scriptBudget) Done() <-chan struct{}       { return b.done }
func (b *scriptBudget) Value(key any) any           { return b.parent.Value(key) }

func (b *scriptBudget) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err == nil {
		return nil
	}
	if errors.Is(b.err, errScriptCPU) || errors.Is(b.err, errScriptWall) {
		return context.DeadlineExceeded
	}
	return b.err
}

const makoPreludeJS = `const [mako, __makoReportErr, __makoFinish] = (() => {
  const __call = globalThis.__makoCall;
  delete globalThis.__makoCall;
  const __status = globalThis.__makoStatus;
  delete globalThis.__makoStatus;
  const __rawActive = globalThis.__makoActive;
  delete globalThis.__makoActive;
  const __idle = globalThis.__makoIdle;
  delete globalThis.__makoIdle;
  const __ping = globalThis.__makoPing;
  delete globalThis.__makoPing;
  const __idleEpoch = globalThis.__makoIdleEpoch;
  delete globalThis.__makoIdleEpoch;
  const __reportErrRaw = globalThis.__makoReportErr;
  delete globalThis.__makoReportErr;
  const __finishRaw = globalThis.__makoFinish;
  delete globalThis.__makoFinish;

  const __hostErrSym = Symbol("makoHostErr");
  const __hasOwn = Object.prototype.hasOwnProperty;
  let __finished = false;
  function __reportErr(err) {
    const id = (err && typeof err === "object" && __hasOwn.call(err, __hostErrSym)) ? err[__hostErrSym] : 0;
    __reportErrRaw(typeof id === "number" ? id : 0);
  }
  function __finish() {
    __finished = true;
    __clearIdleTimer();
    __finishRaw();
  }

  const __rawSetTimeout = globalThis.setTimeout;
  const __rawClearTimeout = globalThis.clearTimeout;
  const __rawSetInterval = globalThis.setInterval;

  let __idleTimer = 0;
  let __pingTimer = 0;
  function __clearIdleTimer() {
    if (__idleTimer) {
      __rawClearTimeout(__idleTimer);
      __idleTimer = 0;
    }
    if (__pingTimer) {
      __rawClearTimeout(__pingTimer);
      __pingTimer = 0;
    }
  }
  function __active() {
    __clearIdleTimer();
    __rawActive();
  }
  function __schedulePing(ep, pingMs) {
    if (__pingTimer) {
      __rawClearTimeout(__pingTimer);
      __pingTimer = 0;
    }
    __pingTimer = __rawSetTimeout(() => {
      __pingTimer = 0;
      if (__ping(ep)) {
        __schedulePing(ep, pingMs);
      } else {
        __scheduleIdle();
      }
    }, pingMs);
  }
  function __scheduleIdle() {
    __clearIdleTimer();
    if (__finished) {
      return;
    }
    const ep = __idleEpoch();
    if (ep > 0) {
      __idleTimer = __rawSetTimeout(() => {
        __idleTimer = 0;
        const pingMs = __idle(ep);
        if (pingMs > 0) {
          __schedulePing(ep, pingMs);
        }
      }, 0);
    }
  }

  function __wrapTimer(rawFn) {
    if (typeof rawFn !== "function") {
      return rawFn;
    }
    return function(cb, delay, ...args) {
      if (typeof cb !== "function") {
        return rawFn(cb, delay, ...args);
      }
      return rawFn(() => {
        __active();
        try {
          return cb(...args);
        } finally {
          __scheduleIdle();
        }
      }, delay);
    };
  }

  globalThis.setTimeout = __wrapTimer(__rawSetTimeout);
  globalThis.setInterval = __wrapTimer(__rawSetInterval);
  if (globalThis.os && typeof globalThis.os === "object") {
    const __origOs = globalThis.os;
    const __wrappedOs = Object.create(null);
    for (const k of Object.keys(__origOs)) {
      __wrappedOs[k] = __origOs[k];
    }
    __wrappedOs.setTimeout = globalThis.setTimeout;
    __wrappedOs.setInterval = globalThis.setInterval;
    if (typeof __origOs.sleepAsync === "function") {
      const __rawSleepAsync = __origOs.sleepAsync;
      __wrappedOs.sleepAsync = function(...args) {
        return Promise.resolve(__rawSleepAsync(...args)).finally(() => {
          __active();
          __scheduleIdle();
        });
      };
    }
    globalThis.os = Object.freeze(__wrappedOs);
  }

  async function __callHost(op, payload) {
    const p = __call(op, payload);
    __scheduleIdle();
    let raw;
    try {
      raw = await p;
    } finally {
      __active();
      __scheduleIdle();
    }
    if (typeof raw === "string" && raw.length > 0) {
      if (raw[0] === "0") {
        return raw.slice(1);
      }
      if (raw[0] === "1") {
        const sep = raw.indexOf(":");
        const id = sep > 1 ? Number(raw.slice(1, sep)) : 0;
        const msg = sep >= 0 ? raw.slice(sep + 1) : raw.slice(1);
        const e = new Error(msg);
        if (id > 0) {
          e[__hostErrSym] = id;
        }
        throw e;
      }
    }
    return raw;
  }

  function normalizeSpawnOrAsk(arg0, arg1, extra) {
    let opts;
    if (typeof arg0 === "string") {
      if (typeof arg1 === "string") {
        opts = Object.assign({}, extra || {}, { target: arg0, prompt: arg1 });
      } else if (arg1 && typeof arg1 === "object") {
        opts = Object.assign({ target: arg0 }, arg1, extra || {});
      } else {
        opts = { prompt: arg0 };
      }
    } else if (arg0 && typeof arg0 === "object") {
      opts = Object.assign({}, arg0);
    } else {
      throw new TypeError("expected prompt string or options object");
    }
    return opts;
  }

  async function agents(arg) {
    let opts = {};
    if (typeof arg === "string") {
      opts = { agent: arg };
    } else if (arg && typeof arg === "object") {
      opts = arg;
    }
    return JSON.parse(await __callHost("agents", JSON.stringify(opts)));
  }

  async function spawn(arg0, arg1, extra) {
    const opts = normalizeSpawnOrAsk(arg0, arg1, extra);
    return JSON.parse(await __callHost("spawn", JSON.stringify(opts)));
  }

  async function ask(arg0, arg1, extra) {
    const opts = normalizeSpawnOrAsk(arg0, arg1, extra);
    if (!opts.format && opts.schema !== undefined && opts.schema !== null) {
      opts.format = "json";
    }
    const res = JSON.parse(await __callHost("ask", JSON.stringify(opts)));
    if (res.format === "json") {
      return JSON.parse(res.output);
    }
    return res.output;
  }

  async function decide(opts) {
    if (!opts || typeof opts !== "object") {
      throw new TypeError("mako.decide expects an options object");
    }
    return JSON.parse(await __callHost("decide", JSON.stringify(opts)));
  }

  decide.choice = async (state, optionsOrCriteria, extra) => {
    const req = Object.assign({}, extra || {}, { type: "choice", state });
    if (Array.isArray(optionsOrCriteria)) {
      req.options = optionsOrCriteria;
    } else {
      req.criteria = optionsOrCriteria;
    }
    const res = await decide(req);
    return res.choice;
  };

  decide.yes = async (state, instructionsOrExtra, extra) => {
    let req;
    if (instructionsOrExtra && typeof instructionsOrExtra === "object") {
      req = Object.assign({}, instructionsOrExtra, { type: "noul", state });
    } else {
      req = Object.assign({}, extra || {}, { type: "noul", state, instructions: instructionsOrExtra });
    }
    const res = await decide(req);
    return Boolean(res.yes);
  };

  decide.noul = decide.yes;

  decide.score = async (state, levelsOrCriteria, extra) => {
    const req = Object.assign({}, extra || {}, { type: "score", state });
    if (Array.isArray(levelsOrCriteria)) {
      req.levels = levelsOrCriteria;
    } else {
      req.criteria = levelsOrCriteria;
    }
    return decide(req);
  };

  const git = Object.freeze({
    async status() {
      return JSON.parse(await __callHost("git.status", "{}"));
    },
    async diff(opts) {
      let req = {};
      if (opts !== undefined && opts !== null) {
        if (typeof opts !== "object" || Array.isArray(opts)) {
          throw new TypeError("mako.git.diff expects an options object");
        }
        req = opts;
      }
      return JSON.parse(await __callHost("git.diff", JSON.stringify(req)));
    },
    async log(opts) {
      let req = {};
      if (typeof opts === "number") {
        req = { limit: opts };
      } else if (opts !== undefined && opts !== null) {
        if (typeof opts !== "object" || Array.isArray(opts)) {
          throw new TypeError("mako.git.log expects a limit number or options object");
        }
        req = opts;
      }
      return JSON.parse(await __callHost("git.log", JSON.stringify(req)));
    },
  });

  const fs = Object.freeze({
    async read(path, opts) {
      if (typeof path !== "string") {
        throw new TypeError("mako.fs.read expects a path string");
      }
      let req = { path };
      if (typeof opts === "number") {
        req.maxBytes = opts;
      } else if (opts !== undefined && opts !== null) {
        if (typeof opts !== "object" || Array.isArray(opts)) {
          throw new TypeError("mako.fs.read expects maxBytes or an options object");
        }
        req = Object.assign({}, opts, { path });
      }
      return JSON.parse(await __callHost("fs.read", JSON.stringify(req)));
    },
    async glob(pattern) {
      if (typeof pattern !== "string") {
        throw new TypeError("mako.fs.glob expects a pattern string");
      }
      return JSON.parse(await __callHost("fs.glob", JSON.stringify({ pattern })));
    },
    async grep(patternOrOpts, opts) {
      let req;
      if (typeof patternOrOpts === "string") {
        if (opts !== undefined && opts !== null) {
          if (typeof opts !== "object" || Array.isArray(opts)) {
            throw new TypeError("mako.fs.grep expects an options object");
          }
          req = Object.assign({}, opts, { pattern: patternOrOpts });
        } else {
          req = { pattern: patternOrOpts };
        }
      } else if (patternOrOpts && typeof patternOrOpts === "object" && !Array.isArray(patternOrOpts)) {
        req = Object.assign({}, patternOrOpts);
      } else {
        throw new TypeError("mako.fs.grep expects a pattern string or options object");
      }
      return JSON.parse(await __callHost("fs.grep", JSON.stringify(req)));
    },
  });

  const session = Object.freeze({
    async info() {
      return JSON.parse(await __callHost("session.info", "{}"));
    },
    async recent(limit) {
      let req = {};
      if (typeof limit === "number") {
        req = { limit };
      } else if (limit !== undefined && limit !== null) {
        if (typeof limit !== "object" || Array.isArray(limit)) {
          throw new TypeError("mako.session.recent expects a limit number or options object");
        }
        req = limit;
      }
      return JSON.parse(await __callHost("session.recent", JSON.stringify(req)));
    },
  });

  async function use(name, args) {
    if (typeof name !== "string") {
      throw new TypeError("mako.use expects a meta prompt name string");
    }
    let argObj = {};
    if (args !== undefined && args !== null) {
      if (typeof args !== "object" || Array.isArray(args)) {
        throw new TypeError("mako.use expects an args object");
      }
      argObj = args;
    }
    return JSON.parse(await __callHost("use", JSON.stringify({ name, args: argObj })));
  }

  function status(message) {
    __status(message === undefined || message === null ? "" : String(message));
    __scheduleIdle();
    return Promise.resolve();
  }

  async function tool(name, args) {
    if (typeof name !== "string") {
      throw new TypeError("mako.tool expects a tool name string");
    }
    let argObj = {};
    if (args !== undefined && args !== null) {
      if (typeof args !== "object" || Array.isArray(args)) {
        throw new TypeError("mako.tool expects an args object");
      }
      argObj = args;
    }
    return JSON.parse(await __callHost("tool", JSON.stringify({ name, args: argObj })));
  }

  return [Object.freeze({
    agents,
    spawn,
    ask,
    decide: Object.freeze(decide),
    git,
    fs,
    session,
    use,
    status,
    tool,
  }), __reportErr, __finish];
})();
`

func evalMetaPromptJS(b *scriptBudget, m *MetaPrompt, program string, prog *qngg.Program, raw map[string]string, typed map[string]any, builtins map[string]string, host Host) (_ string, err error) {
	defer trappedScript(&err)

	b.pauseSync()
	resumed := false
	resume := func() {
		if !resumed {
			resumed = true
			b.resumeSync()
		}
	}
	defer resume()

	rt, err := newJSRuntime(true)
	if err != nil {
		return "", fmt.Errorf("JavaScript: %w", err)
	}
	defer closeQuietly(rt)

	hostCtx, cancelHost := context.WithCancel(b)
	var (
		hostWG        sync.WaitGroup
		evalFinishing atomic.Bool
		evalDone      atomic.Bool
	)
	stopHostCalls := func() {
		evalFinishing.Store(true)
		evalDone.Store(true)
		cancelHost()
		hostWG.Wait()
	}
	defer stopHostCalls()

	var (
		hostErrMu      sync.Mutex
		hostErrs       = map[int]error{}
		nextErrID      int
		unhandledErrID int
	)
	recordHostErr := func(callErr error) int {
		hostErrMu.Lock()
		defer hostErrMu.Unlock()
		nextErrID++
		id := nextErrID
		hostErrs[id] = callErr
		return id
	}
	reportUnhandledHostErr := func(id int) {
		hostErrMu.Lock()
		unhandledErrID = id
		hostErrMu.Unlock()
	}
	takeUnhandledHostErr := func() error {
		hostErrMu.Lock()
		defer hostErrMu.Unlock()
		if unhandledErrID == 0 {
			return nil
		}
		return hostErrs[unhandledErrID]
	}

	if raw == nil {
		raw = map[string]string{}
	}
	if typed == nil {
		typed = map[string]any{}
	}
	if builtins == nil {
		builtins = map[string]string{}
	}
	for name, v := range map[string]any{"args": typed, "vars": builtins, "__raw": raw} {
		if err := rt.Set(name, v); err != nil {
			return "", err
		}
	}
	sem := make(chan struct{}, effectiveRuntimeLimits().MaxConcurrent)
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
			res.Resolve("0{}")
			return promise, nil
		}
		if host == nil {
			res.Reject(fmt.Errorf("mako.%s requires an active Mako session", op))
			return promise, nil
		}
		b.beginHostCall()
		hostWG.Go(func() {
			var (
				out     []byte
				callErr error
			)
			defer func() {
				if r := recover(); r != nil {
					callErr = fmt.Errorf("mako.%s panic: %v", op, r)
				}
				b.endHostCall()
				if evalDone.Load() {
					return
				}
				if evalFinishing.Load() {
					res.Resolve("0{}")
					return
				}
				if callErr != nil {
					errID := recordHostErr(callErr)
					res.Resolve("1" + strconv.Itoa(errID) + ":" + callErr.Error())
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
			out, callErr = dispatchHostCall(hostCtx, host, op, []byte(payload))
		})
		return promise, nil
	}); err != nil {
		return "", err
	}
	if err := rt.Set("__makoStatus", func(msg string) {
		if host == nil {
			return
		}
		b.pauseSync()
		defer b.resumeSync()
		host.Status(hostCtx, msg)
	}); err != nil {
		return "", err
	}
	if err := rt.Set("__makoActive", func() {
		b.markActive()
	}); err != nil {
		return "", err
	}
	if err := rt.Set("__makoIdle", func(expectedEpoch int64) int {
		return b.markIdle(expectedEpoch)
	}); err != nil {
		return "", err
	}
	if err := rt.Set("__makoPing", func(expectedEpoch int64) bool {
		return b.pingIdle(expectedEpoch)
	}); err != nil {
		return "", err
	}
	if err := rt.Set("__makoIdleEpoch", func() int64 {
		return b.idleEpoch()
	}); err != nil {
		return "", err
	}
	if err := rt.Set("__makoReportErr", reportUnhandledHostErr); err != nil {
		return "", err
	}
	if err := rt.Set("__makoFinish", func() {
		evalFinishing.Store(true)
		cancelHost()
	}); err != nil {
		return "", err
	}

	if err := rt.WithScope(func(_ *qngg.Scope) error {
		_, err := rt.Eval(b, makoPreludeJS, qngg.WithFilename("mako-prelude.js"))
		return err
	}); err != nil {
		return "", scriptErrorWithBudget(b, err)
	}

	resume()
	var v *qngg.Value
	if prog != nil {
		v, err = rt.Run(b, prog)
	} else {
		v, err = rt.Eval(b, wrapMetaPromptProgram(program), qngg.WithFilename(m.Name+".md"), qngg.WithTopLevelAwait())
	}
	stopHostCalls()
	if err != nil {
		baseErr := scriptErrorWithBudget(b, err)
		if unhandledErr := takeUnhandledHostErr(); unhandledErr != nil {
			return "", &causedError{err: baseErr, cause: unhandledErr}
		}
		return "", baseErr
	}
	out := strings.TrimRight(v.String(), "\n")
	v.Free()
	return out, nil
}

func dispatchHostCall(ctx context.Context, host Host, op string, raw []byte) ([]byte, error) {
	switch op {
	case "agents":
		var in struct {
			Agent   string `json:"agent"`
			Refresh bool   `json:"refresh"`
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, fmt.Errorf("mako.agents: %w", err)
			}
		}
		res, err := host.Agents(ctx, strings.TrimSpace(in.Agent), in.Refresh)
		if err != nil {
			return nil, err
		}
		if res.Agents == nil {
			res.Agents = []AgentEntry{}
		} else {
			agents := slices.Clone(res.Agents)
			for i := range agents {
				if agents[i].Profiles == nil {
					agents[i].Profiles = []ProfileEntry{}
				}
				if agents[i].Models == nil {
					agents[i].Models = []ModelEntry{}
				}
			}
			res.Agents = agents
		}
		return json.Marshal(res)
	case "spawn":
		var req SpawnRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, fmt.Errorf("mako.spawn: %w", err)
		}
		res, err := host.Spawn(ctx, req)
		if err != nil {
			return nil, err
		}
		return json.Marshal(res)
	case "ask":
		var req AskRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, fmt.Errorf("mako.ask: %w", err)
		}
		res, err := host.Ask(ctx, req)
		if err != nil {
			return nil, err
		}
		return json.Marshal(res)
	case "decide":
		return host.Decide(ctx, raw)
	case "git.status":
		res, err := host.GitStatus(ctx)
		if err != nil {
			return nil, err
		}
		if res.Files == nil {
			res.Files = []GitFileStatus{}
		}
		return json.Marshal(res)
	case "git.diff":
		var req GitDiffRequest
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, fmt.Errorf("mako.git.diff: %w", err)
			}
		}
		base, err := validateGitBase("mako.git.diff", req.Base)
		if err != nil {
			return nil, err
		}
		req.Base = base
		for _, p := range req.Paths {
			if err := validateGitPath("mako.git.diff", p); err != nil {
				return nil, err
			}
		}
		if req.MaxBytes <= 0 {
			req.MaxBytes = DefaultGitDiffMaxBytes
		} else if req.MaxBytes > MaxFSReadBytes {
			req.MaxBytes = MaxFSReadBytes
		}
		res, err := host.GitDiff(ctx, req)
		if err != nil {
			return nil, err
		}
		return json.Marshal(res)
	case "git.log":
		var req GitLogRequest
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, fmt.Errorf("mako.git.log: %w", err)
			}
		}
		base, err := validateGitBase("mako.git.log", req.Base)
		if err != nil {
			return nil, err
		}
		req.Base = base
		if req.Path != "" {
			if err := validateGitPath("mako.git.log", req.Path); err != nil {
				return nil, err
			}
		}
		if req.Limit <= 0 {
			req.Limit = DefaultGitLogLimit
		} else if req.Limit > MaxGitLogLimit {
			req.Limit = MaxGitLogLimit
		}
		res, err := host.GitLog(ctx, req)
		if err != nil {
			return nil, err
		}
		if res == nil {
			res = []GitCommit{}
		}
		return json.Marshal(res)
	case "fs.read":
		var in struct {
			Path     string `json:"path"`
			MaxBytes int    `json:"maxBytes"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("mako.fs.read: %w", err)
		}
		maxBytes := in.MaxBytes
		if maxBytes <= 0 {
			maxBytes = DefaultFSReadMaxBytes
		} else if maxBytes > MaxFSReadBytes {
			maxBytes = MaxFSReadBytes
		}
		res, err := host.FSRead(ctx, in.Path, maxBytes)
		if err != nil {
			return nil, err
		}
		return json.Marshal(res)
	case "fs.glob":
		var in struct {
			Pattern string `json:"pattern"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("mako.fs.glob: %w", err)
		}
		res, err := host.FSGlob(ctx, in.Pattern)
		if err != nil {
			return nil, err
		}
		if res == nil {
			res = []string{}
		} else if len(res) > MaxFSGlobResults {
			res = res[:MaxFSGlobResults]
		}
		return json.Marshal(res)
	case "fs.grep":
		var req FSGrepRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, fmt.Errorf("mako.fs.grep: %w", err)
		}
		if req.Pattern == "" {
			return nil, errors.New("mako.fs.grep: pattern is required")
		}
		if req.MaxMatches <= 0 {
			req.MaxMatches = DefaultFSGrepMaxMatches
		} else if req.MaxMatches > MaxFSGrepMatches {
			req.MaxMatches = MaxFSGrepMatches
		}
		if req.Context < 0 {
			req.Context = 0
		} else if req.Context > MaxFSGrepContext {
			req.Context = MaxFSGrepContext
		}
		if req.Before < 0 {
			req.Before = 0
		} else if req.Before > MaxFSGrepContext {
			req.Before = MaxFSGrepContext
		}
		if req.After < 0 {
			req.After = 0
		} else if req.After > MaxFSGrepContext {
			req.After = MaxFSGrepContext
		}
		res, err := host.FSGrep(ctx, req)
		if err != nil {
			return nil, err
		}
		if res.Matches == nil {
			res.Matches = []FSGrepMatch{}
		}
		if res.Files == nil {
			res.Files = []string{}
		}
		return json.Marshal(res)
	case "session.info":
		res, err := host.SessionInfo(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(res)
	case "session.recent":
		var in struct {
			Limit int `json:"limit"`
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &in); err != nil {
				return nil, fmt.Errorf("mako.session.recent: %w", err)
			}
		}
		limit := in.Limit
		if limit <= 0 {
			limit = DefaultSessionRecentLimit
		} else if limit > MaxSessionRecentLimit {
			limit = MaxSessionRecentLimit
		}
		res, err := host.SessionRecent(ctx, limit)
		if err != nil {
			return nil, err
		}
		if res == nil {
			res = []SessionTurn{}
		}
		return json.Marshal(res)
	case "use":
		var in struct {
			Name string         `json:"name"`
			Args map[string]any `json:"args"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("mako.use: %w", err)
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			return nil, errors.New("mako.use: meta prompt name is required")
		}
		useCtx, err := ensurePendingUseFrame(ctx, name)
		if err != nil {
			return nil, err
		}
		res, err := host.Use(useCtx, name, in.Args)
		if err != nil {
			return nil, err
		}
		return json.Marshal(res)
	case "tool":
		var in struct {
			Name string         `json:"name"`
			Args map[string]any `json:"args"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("mako.tool: %w", err)
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			return nil, errors.New("mako.tool: tool name is required")
		}
		res, err := host.Tool(ctx, name, in.Args)
		if err != nil {
			return nil, err
		}
		return json.Marshal(res)
	default:
		return nil, fmt.Errorf("unknown mako call %q", op)
	}
}

func validateGitBase(op, base string) (string, error) {
	base = strings.TrimSpace(base)
	if base == "" {
		return "", nil
	}
	if strings.HasPrefix(base, "-") {
		return "", fmt.Errorf("%s: base %q must not start with \"-\"", op, base)
	}
	for _, r := range base {
		if r == 0 || r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%s: base contains invalid control character", op)
		}
	}
	return base, nil
}

func validateGitPath(op, p string) error {
	if strings.TrimSpace(p) == "" {
		return fmt.Errorf("%s: path must not be empty", op)
	}
	if strings.IndexByte(p, 0) >= 0 {
		return fmt.Errorf("%s: path contains NUL byte", op)
	}
	if strings.HasPrefix(p, "-") || strings.HasPrefix(strings.TrimSpace(p), "-") {
		return fmt.Errorf("%s: path %q must not start with \"-\"", op, p)
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") || filepath.IsAbs(p) || filepath.VolumeName(p) != "" {
		return fmt.Errorf("%s: path %q must be relative to project root", op, p)
	}
	if slices.Contains(strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }), "..") {
		return fmt.Errorf("%s: path %q must not traverse parent directories", op, p)
	}
	clean := filepath.Clean(filepath.FromSlash(p))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%s: path %q must not traverse parent directories", op, p)
	}
	return nil
}

func scriptErrorWithBudget(b *scriptBudget, err error) error {
	if over := b.exceeded(); over != nil {
		return over
	}
	if cause := b.cancelled(); cause != nil {
		// The caller's context ended, and a mako call the script awaited
		// failed with it. The script saw that as a JavaScript error, which
		// is only text: the error keeps the cause for errors.Is.
		return &causedError{err: scriptError(err), cause: cause}
	}
	return scriptError(err)
}

// causedError says err and unwraps to cause, the caller's context error the
// script failed after.
type causedError struct {
	err   error
	cause error
}

func (e *causedError) Error() string   { return e.err.Error() }
func (e *causedError) Unwrap() []error { return []error{e.err, e.cause} }

func trappedScript(err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("JavaScript runtime trapped: %v", r)
	}
}

func closeQuietly(rt *qngg.Runtime) {
	defer func() { _ = recover() }()
	if err := rt.Close(); err != nil && onJSCloseErr != nil {
		onJSCloseErr(err)
	}
}

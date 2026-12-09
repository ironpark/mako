package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	codexServerBootTimeout   = 10 * time.Second
	codexRPCTimeout          = 10 * time.Second
	codexStartupQueueTimeout = 60 * time.Second
	codexStartupMaxAttempts  = 3
	codexStderrTailMaxBytes  = 8192
	codexBGCommandMaxLen     = 1000
	codexTurnLookupTimeout   = 500 * time.Millisecond
)

var (
	codexBGPollInterval   = 5 * time.Second
	codexAbortGracePeriod = 3 * time.Second
)

// stderrTail retains the last codexStderrTailMaxBytes written to it so startup
// failures can inspect Codex's stderr (e.g. SQLite runtime initialization errors).
type stderrTail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *stderrTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > codexStderrTailMaxBytes {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-codexStderrTailMaxBytes:]...)
	}
	t.mu.Unlock()
	return len(p), nil
}

func (t *stderrTail) String() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

func isCodexSQLiteStartupError(stderrText string) bool {
	return strings.Contains(strings.ToLower(stderrText), "failed to initialize sqlite state runtime")
}

func isCodexArchivedThreadError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "is archived") || strings.Contains(msg, "archived thread")
}

func isCodexNoArchivedRolloutError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "no archived rollout found")
}

func isCodexTurnBusyError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "busy") ||
		strings.Contains(msg, "in progress") ||
		strings.Contains(msg, "active turn") ||
		strings.Contains(msg, "turn already")
}

func threadSettingsHasServiceTier(rawParams json.RawMessage) bool {
	var env struct {
		ThreadSettings map[string]json.RawMessage `json:"threadSettings"`
	}
	if json.Unmarshal(rawParams, &env) != nil || env.ThreadSettings == nil {
		return false
	}
	_, ok := env.ThreadSettings["serviceTier"]
	return ok
}

func codexStateDirKey(env map[string]string) string {
	if h := strings.TrimSpace(env["CODEX_HOME"]); h != "" {
		return filepath.Clean(h)
	}
	if h := strings.TrimSpace(os.Getenv("CODEX_HOME")); h != "" {
		return filepath.Clean(h)
	}
	home := strings.TrimSpace(env["HOME"])
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home != "" {
		return filepath.Clean(filepath.Join(home, ".codex"))
	}
	return ".codex"
}

// codexStartupCoordinator serializes `codex app-server` startup per CODEX_HOME
// so concurrent session boots do not race on Codex's shared SQLite state DB.
type codexStartupCoordinator struct {
	mu    sync.Mutex
	tails map[string]chan struct{}
}

func (c *codexStartupCoordinator) acquire(ctx context.Context, key string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.tails == nil {
		c.tails = map[string]chan struct{}{}
	}
	prev := c.tails[key]
	mine := make(chan struct{})
	c.tails[key] = mine
	c.mu.Unlock()

	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(mine)
			c.mu.Lock()
			if c.tails[key] == mine {
				delete(c.tails, key)
			}
			c.mu.Unlock()
		})
	}
	if prev != nil {
		select {
		case <-prev:
		case <-ctx.Done():
			// Chain release only after prev completes so a cancelled waiter never
			// lets later waiters bypass the active owner.
			go func() {
				<-prev
				release()
			}()
			return nil, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// resumeCodexThread calls thread/resume and, if Codex reports the thread is
// archived, calls thread/unarchive (ignoring "no archived rollout found") and
// retries thread/resume once.
func resumeCodexThread(ctx context.Context, client *appserver.AppServerClient, params appserver.ThreadResumeParams) (appserver.ThreadResumeResult, error) {
	res, err := client.ThreadResume(ctx, params)
	if err == nil || !isCodexArchivedThreadError(err) {
		return res, err
	}
	if unarchErr := client.ThreadUnarchive(ctx, params.ThreadID); unarchErr != nil && !isCodexNoArchivedRolloutError(unarchErr) {
		return appserver.ThreadResumeResult{}, unarchErr
	}
	return client.ThreadResume(ctx, params)
}

type codexServerLaunchConfig struct {
	runDir          string
	sessionID       string
	project         string
	split           appserver.RemoteLaunchSplit
	serverEnv       map[string]string
	stateDirKey     string
	CoreBinary      string
	BuildHash       string
	CodexRunID      string
	WriteAheadRunID func(codexRunID string) error
	// checked is the validated launchgate.CheckedLaunch used by buildCodexServerCommand
	// (Invariant I9, #184-5).
	checked launchgate.CheckedLaunch
	// sandbox is the workspace sandbox the app-server runs in, which runs
	// the session's tools; nil for none.
	sandbox *sandbox.Spec
	// sandboxed is the authoritative sandbox flag derived from Record.Def.Sandbox
	// / Run.Persist().Launch.Sandbox so reattached sessions never fall back to
	// unsandboxed controls when sandbox == nil (#184-4).
	sandboxed bool
	// savedOverrides carries persisted RunPersist.Exec.CodexOverrides across
	// daemon restart reattachment (#184-4).
	savedOverrides json.RawMessage
	// run attaches the active sessionstore.Run before attachCodexBridge runs.
	run *sessionstore.Run
	// usageReporter shares the session's codexUsageReporter between restorePTY
	// and reattachCodexBridge so boot auth binds before initUsage is reported.
	usageReporter *codexUsageReporter
}

type codexStartedServer struct {
	tr         *codexAppServerTransport
	coreClient *core.Client
	codexRunID string
	cmd        *exec.Cmd
	exited     chan struct{}
	client     *appserver.AppServerClient
	remoteAddr string
	initRes    appserver.InitializeResult
}

type codexAbortOptions struct {
	GracePeriod           time.Duration
	ForceRestartOnTimeout *bool // nil defaults to true
}

type codexAbortResult struct {
	HadActiveTurn bool
	Aborted       bool
	ForcedRestart bool
	ResumedThread bool
	Err           error
}

type inFlightAbort struct {
	done   chan struct{}
	result codexAbortResult
}

// codexRestartOutcome holds the newly started server and TUI launch spec
// produced during force-recovery restart.
type codexRestartOutcome struct {
	client        *appserver.AppServerClient
	coreClient    *core.Client
	codexRunID    string
	cmd           *exec.Cmd
	exited        chan struct{}
	cleanupFiles  func()
	userAgent     string
	initUsage     *protocol.Usage
	bootAuth      appserver.EffectiveAuth
	modelProvider string
	initGoal      *protocol.GoalStatus
	initFastMode  bool
	initModels    []agent.ModelInfo
	initEntries   []appserver.ModelListEntry
	initModel     string
	initEffort    string
	initMode      string
	initCollab    string
	initApproval  string
	initSandbox   string
	threadID      string
	threadPath    string
	resumedThread bool
	tuiCmd        []string
	tuiEnv        map[string]string
}

// codexBridge owns a session's managed `codex app-server` subprocess and its
// WebSocket JSON-RPC observer/controller connection.
type codexBridge struct {
	d         *Daemon
	run       *sessionstore.Run
	sessionID string

	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once

	launchCfg     *codexServerLaunchConfig
	restartServer func(ctx context.Context, prevThreadID string) (*codexRestartOutcome, error)
	sandboxed     bool // authoritative sandbox state derived from Record/Run (#184-4)

	mu                        sync.Mutex
	closed                    bool
	epoch                     uint64
	session                   *session.Session
	taskEpoch                 uint64
	onTaskRelease             func()
	restarting                bool
	swapped                   chan struct{} // closed and replaced on client/restart state changes
	cmd                       *exec.Cmd
	coreClient                *core.Client
	exited                    chan struct{}
	client                    *appserver.AppServerClient
	cleanupFiles              func()
	serverUserAgent           string
	tid                       string
	pendingPath               string // rollout path reported by app-server, bound once written on disk
	subscribed                bool
	bound                     bool            // true once ConversationId + verified rollout path are bound
	ignored                   map[string]bool // ephemeral / subagent thread IDs to ignore
	abandoned                 map[string]bool // previous top-level thread IDs switched away from
	initUsage                 *protocol.Usage
	bootAuth                  appserver.EffectiveAuth
	modelProvider             string
	usageReporter             *codexUsageReporter
	initGoal                  *protocol.GoalStatus
	goalUnsupported           bool
	fastMode                  bool
	initFastMode              bool
	serviceTierOverride       string
	serviceTierDirty          bool
	model                     string
	effort                    string
	permissionMode            string
	collabMode                string
	approvalPolicy            string
	sandboxMode               string
	modelOverride             string
	modelDirty                bool
	effortOverride            string
	effortDirty               bool
	modeOverride              string
	modeDirty                 bool
	settingsUpdateUnsupported bool
	modelCatalog              []agent.ModelInfo
	modelEntries              []appserver.ModelListEntry
	lastSeq                   int64
	activeTurn                string          // active liveHub step label
	activeTurnID              string          // server-assigned turn ID when known
	turnActive                bool            // true while a turn is in flight
	turnDone                  chan struct{}   // closed when active turn settles
	completedTurns            map[string]bool // dedup turn/completed and codex/event completions
	aborting                  *inFlightAbort  // non-nil while an abort is in progress
	itemIndices               map[string]int32
	nextBlock                 int32
	thinkingSeen              map[string]bool
	fgItems                   map[string]bool
	fgProcesses               map[string]bool
	bgUnsupported             bool
	bgInFlight                bool
	bgDirty                   bool
	bgWorker                  uint64
	bgTimer                   *time.Timer
	bgStarted                 map[string]int64
	bgHasTasks                bool
	sideWaiters               map[string]*codexSideWaiter
	sideForking               int
	sideForkDone              chan struct{}
}

type codexSideWaiter struct {
	mu     sync.Mutex
	turnID string
	chunks strings.Builder
	final  string
	err    error
	done   chan struct{}
	closed bool
}

func newCodexSideWaiter() *codexSideWaiter {
	return &codexSideWaiter{done: make(chan struct{})}
}

func (w *codexSideWaiter) setTurnID(id string) {
	if id == "" {
		return
	}
	w.mu.Lock()
	if w.turnID == "" {
		w.turnID = id
	}
	w.mu.Unlock()
}

func (w *codexSideWaiter) getTurnID() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.turnID
}

func (w *codexSideWaiter) appendDelta(delta string) {
	w.mu.Lock()
	if !w.closed {
		w.chunks.WriteString(delta)
	}
	w.mu.Unlock()
}

func (w *codexSideWaiter) setFinal(text string) {
	w.mu.Lock()
	if !w.closed && strings.TrimSpace(text) != "" {
		w.final = text
	}
	w.mu.Unlock()
}

func (w *codexSideWaiter) finish(err error) {
	w.mu.Lock()
	if !w.closed {
		w.err = err
		w.closed = true
		close(w.done)
	}
	w.mu.Unlock()
}

func (w *codexSideWaiter) recordedErr() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

func (w *codexSideWaiter) result() (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return "", w.err
	}
	if s := strings.TrimSpace(w.final); s != "" {
		return s, nil
	}
	return strings.TrimSpace(w.chunks.String()), nil
}

func newCodexBridge(parent context.Context, sessionID string, client *appserver.AppServerClient, cmd *exec.Cmd, exited chan struct{}, cleanupFiles func()) *codexBridge {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	b := &codexBridge{
		sessionID:      sessionID,
		epoch:          1,
		swapped:        make(chan struct{}),
		cmd:            cmd,
		exited:         exited,
		client:         client,
		cleanupFiles:   cleanupFiles,
		ctx:            ctx,
		cancel:         cancel,
		ignored:        map[string]bool{},
		abandoned:      map[string]bool{},
		completedTurns: map[string]bool{},
		itemIndices:    map[string]int32{},
		thinkingSeen:   map[string]bool{},
		fgItems:        map[string]bool{},
		fgProcesses:    map[string]bool{},
		bgStarted:      map[string]int64{},
		sideWaiters:    map[string]*codexSideWaiter{},
	}
	if exited != nil {
		b.watchProcessExit(exited, 1)
	}
	b.attachSideRequestHandler(client)
	return b
}

func (b *codexBridge) setUsageReporter(r *codexUsageReporter) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.usageReporter = r
	b.mu.Unlock()
}

func (b *codexBridge) getUsageReporter() *codexUsageReporter {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.usageReporter
}

func (b *codexBridge) initialAuth() appserver.EffectiveAuth {
	if b == nil {
		return appserver.EffectiveAuth{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bootAuth
}

func (b *codexBridge) getModelProvider() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.modelProvider
}

func (b *codexBridge) getLaunchSplitAndEnv() (appserver.RemoteLaunchSplit, map[string]string) {
	if b == nil {
		return appserver.RemoteLaunchSplit{}, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.launchCfg == nil {
		return appserver.RemoteLaunchSplit{}, nil
	}
	return b.launchCfg.split, b.launchCfg.serverEnv
}

func (b *codexBridge) ensureInitLocked() {
	if b.epoch == 0 {
		b.epoch = 1
	}
	if b.swapped == nil {
		b.swapped = make(chan struct{})
	}
	if b.ignored == nil {
		b.ignored = map[string]bool{}
	}
	if b.abandoned == nil {
		b.abandoned = map[string]bool{}
	}
	if b.completedTurns == nil {
		b.completedTurns = map[string]bool{}
	}
	if b.itemIndices == nil {
		b.itemIndices = map[string]int32{}
	}
	if b.thinkingSeen == nil {
		b.thinkingSeen = map[string]bool{}
	}
	if b.fgItems == nil {
		b.fgItems = map[string]bool{}
	}
	if b.fgProcesses == nil {
		b.fgProcesses = map[string]bool{}
	}
	if b.bgStarted == nil {
		b.bgStarted = map[string]int64{}
	}
}

func (b *codexBridge) watchProcessExit(done <-chan struct{}, gen uint64) {
	go func() {
		select {
		case <-done:
			b.onProcessExit(gen)
		case <-b.ctx.Done():
		}
	}()
}

// onProcessExit handles a managed app-server process exiting. Exits belonging
// to superseded epochs or occurring during an intentional restart are ignored
// so stale process exits cannot corrupt a newly started generation.
func (b *codexBridge) onProcessExit(gen uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.restarting || b.epoch != gen {
		return
	}
	b.settleTurnLocked()
	b.failSideWaitersLocked(errors.New("codex app-server: exited"))
}

func (b *codexBridge) signalSwapLocked() {
	if b.swapped != nil {
		close(b.swapped)
	}
	b.swapped = make(chan struct{})
}

func (b *codexBridge) currentClient() *appserver.AppServerClient {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.client
}

func (b *codexBridge) activeStream() (*appserver.AppServerClient, uint64, <-chan struct{}, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ensureInitLocked()
	return b.client, b.epoch, b.swapped, b.restarting
}

func (b *codexBridge) isCurrentEpoch(gen uint64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.closed && b.epoch == gen
}

func (b *codexBridge) shouldContinueAfterEOF(gen uint64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.ctx.Err() != nil {
		return false
	}
	return b.restarting || b.epoch != gen
}

func (b *codexBridge) threadID() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tid
}

func (b *codexBridge) setThread(id string, subscribed bool) {
	b.mu.Lock()
	b.tid = id
	b.subscribed = subscribed
	b.mu.Unlock()
}

func (b *codexBridge) seqFor(emittedAtMs int64) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	ts := time.Now().UnixNano()
	if emittedAtMs > 0 {
		ts = emittedAtMs * int64(time.Millisecond)
	}
	seq := max(ts, b.lastSeq+1)
	b.lastSeq = seq
	return seq
}

func (b *codexBridge) advanceSeq(watermark int64) {
	b.mu.Lock()
	if watermark > b.lastSeq {
		b.lastSeq = watermark
	}
	b.mu.Unlock()
}

func (b *codexBridge) resetTurnLocked(turnID string) {
	b.activeTurn = turnID
	b.itemIndices = map[string]int32{}
	b.nextBlock = 0
	b.thinkingSeen = map[string]bool{}
	b.fgItems = map[string]bool{}
	b.fgProcesses = map[string]bool{}
}

func (b *codexBridge) noteTurnStartedLocked(turnID string) {
	b.turnActive = true
	if turnID != "" {
		b.activeTurnID = turnID
		delete(b.completedTurns, turnID)
	}
	if b.turnDone == nil {
		b.turnDone = make(chan struct{})
	}
}

func (b *codexBridge) settleTurnLocked() {
	b.turnActive = false
	b.activeTurnID = ""
	if b.turnDone != nil {
		close(b.turnDone)
		b.turnDone = nil
	}
}

func (b *codexBridge) isStaleTurnLocked(turnID string) bool {
	return b.turnActive && b.activeTurnID != "" && turnID != "" && b.activeTurnID != turnID
}

func (b *codexBridge) markTurnCompletedLocked(turnID string) bool {
	if turnID == "" {
		return true
	}
	if b.completedTurns == nil {
		b.completedTurns = map[string]bool{}
	}
	if b.completedTurns[turnID] {
		return false
	}
	if len(b.completedTurns) >= 64 {
		b.completedTurns = map[string]bool{}
	}
	b.completedTurns[turnID] = true
	return true
}

func (b *codexBridge) waitAbort(ctx context.Context) error {
	for {
		b.mu.Lock()
		inFlight := b.aborting
		b.mu.Unlock()
		if inFlight == nil {
			return nil
		}
		select {
		case <-inFlight.done:
		case <-ctx.Done():
			return ctx.Err()
		case <-b.ctx.Done():
			return b.ctx.Err()
		}
	}
}

func (b *codexBridge) blockIndexLocked(itemID string) int32 {
	if b.itemIndices == nil {
		b.itemIndices = map[string]int32{}
	}
	if idx, ok := b.itemIndices[itemID]; ok {
		return idx
	}
	idx := b.nextBlock
	b.nextBlock++
	b.itemIndices[itemID] = idx
	return idx
}

func (b *codexBridge) userAgent() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.serverUserAgent
}

func (b *codexBridge) hasCore() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.coreClient != nil
}

func (b *codexBridge) beginTeardownLocked() (*appserver.AppServerClient, *core.Client, *exec.Cmd, chan struct{}, func(), *session.Session, uint64) {
	b.closed = true
	b.epoch++
	b.restarting = false
	if b.bgTimer != nil {
		b.bgTimer.Stop()
		b.bgTimer = nil
	}
	b.settleTurnLocked()
	b.failSideWaitersLocked(errors.New("codex app-server: disconnected"))
	client := b.client
	coreClient := b.coreClient
	cmd := b.cmd
	exited := b.exited
	cleanupFiles := b.cleanupFiles
	sess := b.session
	taskEpoch := b.taskEpoch
	b.client = nil
	b.coreClient = nil
	b.cmd = nil
	b.cleanupFiles = nil
	b.session = nil
	b.taskEpoch = 0
	b.signalSwapLocked()
	return client, coreClient, cmd, exited, cleanupFiles, sess, taskEpoch
}

func (b *codexBridge) releaseTaskBridge(fallback *session.Session) {
	if b == nil {
		return
	}
	b.mu.Lock()
	sess := b.session
	if sess == nil {
		sess = fallback
	}
	taskEpoch := b.taskEpoch
	b.taskEpoch = 0
	b.mu.Unlock()
	if sess != nil && taskEpoch != 0 {
		sess.ReleaseTaskBridge(taskEpoch)
	}
}

func (b *codexBridge) rebindTaskBridge(s *session.Session, epoch uint64) {
	if b == nil || s == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.epoch != epoch || b.bgUnsupported {
		return
	}
	b.bgStarted = map[string]int64{}
	b.bgHasTasks = false
	b.taskEpoch = s.BindTaskBridge()
}

// Detach disconnects from the WebSocket client and core control socket without
// terminating the managed app-server process or deleting its transport files.
// Safe to call multiple times; once detached, a subsequent Close is a no-op.
func (b *codexBridge) Detach() {
	if b == nil {
		return
	}
	b.mu.Lock()
	directProc := b.cmd != nil && b.coreClient == nil
	b.mu.Unlock()
	if directProc {
		// Direct app-server process (no core) cannot survive daemon exit;
		// tear it down cleanly instead of leaking an orphan process.
		b.Close()
		return
	}
	b.closeOnce.Do(func() {
		b.cancel()
		b.mu.Lock()
		client, coreClient, _, _, _, sess, taskEpoch := b.beginTeardownLocked()
		b.mu.Unlock()
		if sess != nil && taskEpoch != 0 {
			sess.ReleaseTaskBridge(taskEpoch)
		}
		if client != nil {
			_ = client.Close()
		}
		if coreClient != nil {
			_ = coreClient.Detach()
		}
	})
}

// Close tears down the WebSocket client, terminates the managed app-server
// process group (or closes its core), and removes socket/token files. Safe to
// call multiple times.
func (b *codexBridge) Close() {
	if b == nil {
		return
	}
	b.closeOnce.Do(func() {
		b.cancel()
		b.mu.Lock()
		client, coreClient, cmd, exited, cleanupFiles, sess, taskEpoch := b.beginTeardownLocked()
		b.mu.Unlock()
		if sess != nil && taskEpoch != 0 {
			sess.ReleaseTaskBridge(taskEpoch)
		}
		if client != nil {
			_ = client.Close()
		}
		if coreClient != nil {
			_ = coreClient.Close(2 * time.Second)
		} else {
			stopCodexServerCmd(cmd, exited)
		}
		if cleanupFiles != nil {
			cleanupFiles()
		}
	})
}

func (b *codexBridge) scheduleBackgroundRefresh(s *session.Session) {
	if b == nil || s == nil {
		return
	}
	b.mu.Lock()
	if b.closed || b.client == nil || b.bgUnsupported || b.tid == "" || b.ctx.Err() != nil {
		b.mu.Unlock()
		return
	}
	if b.bgTimer != nil {
		b.bgTimer.Stop()
		b.bgTimer = nil
	}
	if b.bgInFlight {
		b.bgDirty = true
		b.mu.Unlock()
		return
	}
	b.bgInFlight = true
	b.bgDirty = false
	b.bgWorker++
	worker := b.bgWorker
	b.mu.Unlock()

	go b.runBackgroundRefresh(s, worker)
}

func (b *codexBridge) runBackgroundRefresh(s *session.Session, worker uint64) {
	clearWorkerLocked := func() {
		if b.bgWorker == worker {
			b.bgInFlight = false
			b.bgDirty = false
		}
	}
	for {
		b.mu.Lock()
		tid := b.tid
		unsupported := b.bgUnsupported
		client := b.client
		epoch := b.epoch
		taskEpoch := b.taskEpoch
		if b.closed || unsupported || tid == "" || client == nil || taskEpoch == 0 || b.ctx.Err() != nil {
			clearWorkerLocked()
			b.mu.Unlock()
			return
		}
		// Any refresh scheduled prior to this RPC is satisfied by the fetch we
		// are about to run; clear bgDirty now so only requests arriving after we
		// snapshot (tid, taskEpoch) trigger another pass.
		b.bgDirty = false
		b.mu.Unlock()

		rows, err := b.listBackgroundTerminals(client, tid)

		b.mu.Lock()
		if b.epoch != epoch || b.closed {
			clearWorkerLocked()
			b.mu.Unlock()
			return
		}
		if b.taskEpoch != taskEpoch || b.tid != tid {
			// Task epoch rotated or active thread switched while RPC was in
			// flight: discard stale rows and re-loop for the new tid/taskEpoch,
			// preserving bgDirty.
			b.mu.Unlock()
			continue
		}
		if err != nil {
			if appserver.IsMethodNotFound(err) {
				b.bgUnsupported = true
				clearWorkerLocked()
				b.taskEpoch = 0
				onRelease := b.onTaskRelease
				b.mu.Unlock()
				s.ReleaseTaskBridge(taskEpoch)
				if onRelease != nil {
					onRelease()
				}
				return
			}
			// Transient error: re-poll immediately if dirty, or later if we previously saw live tasks.
			if b.bgDirty && b.ctx.Err() == nil {
				b.bgDirty = false
				b.mu.Unlock()
				continue
			}
			retry := b.bgHasTasks && b.ctx.Err() == nil
			clearWorkerLocked()
			if retry && b.bgWorker == worker {
				if b.bgTimer != nil {
					b.bgTimer.Stop()
				}
				b.bgTimer = time.AfterFunc(codexBGPollInterval, func() {
					b.scheduleBackgroundRefresh(s)
				})
			}
			b.mu.Unlock()
			return
		}

		// Filter out commands currently executing in the active foreground turn.
		now := time.Now().Unix()
		seen := make(map[string]bool, len(rows))
		var tasks []*protocol.BackgroundTask
		for _, row := range rows {
			if row.ProcessID == "" {
				continue
			}
			if (row.ItemID != "" && b.fgItems[row.ItemID]) || b.fgProcesses[row.ProcessID] {
				continue
			}
			seen[row.ProcessID] = true
			started := b.bgStarted[row.ProcessID]
			if started == 0 {
				started = now
				b.bgStarted[row.ProcessID] = started
			}
			cmd := row.Command
			if len(cmd) > codexBGCommandMaxLen {
				cmd = cmd[:codexBGCommandMaxLen]
			}
			tasks = append(tasks, &protocol.BackgroundTask{
				Id:      row.ProcessID,
				CallId:  row.ItemID,
				Command: cmd,
				Running: true,
				Started: started,
			})
		}
		for pid := range b.bgStarted {
			if !seen[pid] {
				delete(b.bgStarted, pid)
			}
		}
		b.bgHasTasks = len(tasks) > 0
		b.mu.Unlock()

		// Keep bgInFlight == true until ReportBridgeTasks commits so a
		// concurrent scheduleBackgroundRefresh cannot spawn a second worker
		// and commit snapshots out of order on the same taskEpoch.
		s.ReportBridgeTasks(tid, taskEpoch, tasks)

		b.mu.Lock()
		if b.epoch != epoch || b.closed {
			clearWorkerLocked()
			b.mu.Unlock()
			return
		}
		if b.taskEpoch != taskEpoch || b.tid != tid {
			b.mu.Unlock()
			continue
		}
		if b.bgDirty && b.ctx.Err() == nil {
			b.bgDirty = false
			b.mu.Unlock()
			continue
		}
		clearWorkerLocked()
		if b.bgHasTasks && !b.bgUnsupported && b.ctx.Err() == nil && b.bgWorker == worker {
			if b.bgTimer != nil {
				b.bgTimer.Stop()
			}
			b.bgTimer = time.AfterFunc(codexBGPollInterval, func() {
				b.scheduleBackgroundRefresh(s)
			})
		}
		b.mu.Unlock()
		return
	}
}

func (b *codexBridge) listBackgroundTerminals(client *appserver.AppServerClient, tid string) ([]appserver.BackgroundTerminal, error) {
	if client == nil {
		return nil, errors.New("codex app-server: disconnected")
	}
	tctx, cancel := context.WithTimeout(b.ctx, codexRPCTimeout)
	defer cancel()
	return client.ThreadBackgroundTerminalsList(tctx, tid)
}

func (b *codexBridge) resolveThreadID(ctx context.Context, client *appserver.AppServerClient) (string, error) {
	tid := b.threadID()
	if tid == "" && client != nil {
		// On a brand-new session where the TUI creates the thread, ThreadLoadedList
		// can discover the active thread even before the thread/started notification
		// has been processed by runCodexBridge.
		if res, err := client.ThreadLoadedList(ctx); err == nil && len(res.Data) == 1 && res.Data[0] != "" {
			b.mu.Lock()
			if b.tid == "" && !b.ignored[res.Data[0]] {
				b.tid = res.Data[0]
			}
			tid = b.tid
			b.mu.Unlock()
		}
	}
	if tid == "" {
		return "", errors.New("codex app-server: no active thread")
	}
	return tid, nil
}

func (b *codexBridge) goalActionCapabilities() (canEdit, canClear bool) {
	b.mu.Lock()
	supported := !b.goalUnsupported
	b.mu.Unlock()
	return supported, supported
}

func (b *codexBridge) markGoalUnsupported(s *session.Session) {
	b.mu.Lock()
	b.goalUnsupported = true
	b.mu.Unlock()
	if s == nil {
		return
	}
	if cur := s.Info().GetGoal(); cur != nil && cur.Active() && (cur.GetCanEdit() || cur.GetCanClear()) {
		cur.CanEdit = false
		cur.CanClear = false
		s.ReportBridgeGoal(cur)
	}
}

func isCodexGoalUnsupportedError(err error) bool {
	if appserver.IsMethodNotFound(err) {
		return true
	}
	if rpcErr, ok := errors.AsType[*appserver.RPCError](err); ok {
		msg := strings.ToLower(rpcErr.Message)
		return strings.Contains(msg, "unknown method") || strings.Contains(msg, "method not found") || strings.Contains(msg, "unsupported")
	}
	return false
}

// setGoal updates or sets the active Codex thread's goal via `thread/goal/set`.
func (b *codexBridge) setGoal(ctx context.Context, s *session.Session, objective string) error {
	if ctx == nil {
		ctx = b.ctx
	}
	tctx, cancel := context.WithTimeout(ctx, codexRPCTimeout)
	defer cancel()

	if err := b.waitAbort(tctx); err != nil {
		return err
	}
	client := b.currentClient()
	if client == nil {
		return errors.New("codex app-server: disconnected")
	}
	if canEdit, _ := b.goalActionCapabilities(); !canEdit {
		return &protocol.CodedError{Code: protocol.CodeUnsupported, Message: "this Codex version does not support thread goal RPCs"}
	}
	tid, err := b.resolveThreadID(tctx, client)
	if err != nil {
		return err
	}
	res, err := client.ThreadGoalSet(tctx, appserver.ThreadGoalSetParams{
		ThreadID:  tid,
		Objective: &objective,
	})
	if err != nil {
		if isCodexGoalUnsupportedError(err) {
			b.markGoalUnsupported(s)
			return &protocol.CodedError{Code: protocol.CodeUnsupported, Message: "this Codex version does not support thread goal RPCs"}
		}
		return err
	}
	if s != nil && res.Goal != nil {
		canEdit, canClear := b.goalActionCapabilities()
		if goal := appserver.MapThreadGoal(res.Goal, tid, canEdit, canClear, time.Now()); goal != nil {
			s.ReportBridgeGoal(goal)
		}
	}
	return nil
}

// clearGoal clears the active Codex thread's goal via `thread/goal/clear`.
func (b *codexBridge) clearGoal(ctx context.Context, s *session.Session) error {
	if ctx == nil {
		ctx = b.ctx
	}
	tctx, cancel := context.WithTimeout(ctx, codexRPCTimeout)
	defer cancel()

	if err := b.waitAbort(tctx); err != nil {
		return err
	}
	client := b.currentClient()
	if client == nil {
		return errors.New("codex app-server: disconnected")
	}
	if _, canClear := b.goalActionCapabilities(); !canClear {
		return &protocol.CodedError{Code: protocol.CodeUnsupported, Message: "this Codex version does not support thread goal RPCs"}
	}
	tid, err := b.resolveThreadID(tctx, client)
	if err != nil {
		return err
	}
	res, err := client.ThreadGoalClear(tctx, tid)
	if err != nil {
		if isCodexGoalUnsupportedError(err) {
			b.markGoalUnsupported(s)
			return &protocol.CodedError{Code: protocol.CodeUnsupported, Message: "this Codex version does not support thread goal RPCs"}
		}
		return err
	}
	if s != nil && (res.Cleared == nil || *res.Cleared) {
		if goal := appserver.MapGoalCleared(appserver.ThreadGoalClearedNotification{ThreadID: tid}, tid, time.Now()); goal != nil {
			s.ReportBridgeGoal(goal)
		}
	}
	return nil
}

// setFastMode toggles session/thread-scoped Codex Fast Mode via thread/resume
// when idle on a materialized thread, or defers the serviceTier override to the
// next turn/start when a turn is active, no thread is bound yet, or the thread
// has no rollout yet (-32600). Global Codex config is never modified.
func (b *codexBridge) setFastMode(ctx context.Context, s *session.Session, enabled bool) error {
	if ctx == nil {
		ctx = b.ctx
	}
	tctx, cancel := context.WithTimeout(ctx, codexRPCTimeout)
	defer cancel()

	if err := b.waitAbort(tctx); err != nil {
		return err
	}

	b.mu.Lock()
	client := b.client
	epoch := b.epoch
	tid := b.tid
	turnActive := b.turnActive
	closed := b.closed
	b.mu.Unlock()
	if closed || client == nil {
		return errors.New("codex app-server: disconnected")
	}

	tier := appserver.ServiceTierForFastMode(enabled)
	dirty := true
	if tid != "" && !turnActive {
		_, err := resumeCodexThread(tctx, client, appserver.ThreadResumeParams{
			ThreadID:     tid,
			ExcludeTurns: true,
			ServiceTier:  tier,
		})
		switch {
		case err == nil:
			dirty = false
		case appserver.IsInvalidRequest(err):
			// 0-turn unmaterialized rollout (-32600): defer to the next turn/start.
			dirty = true
		default:
			return err
		}
	}

	b.mu.Lock()
	if b.closed || b.epoch != epoch {
		b.mu.Unlock()
		return errors.New("codex app-server: disconnected")
	}
	if !dirty && b.tid != tid {
		// Active thread switched while thread/resume was in flight: keep dirty
		// so the tier is still applied to the new thread on its next turn.
		dirty = true
	}
	b.fastMode = enabled
	b.serviceTierOverride = tier
	b.serviceTierDirty = dirty
	b.mu.Unlock()

	b.persistOverrides()

	if s != nil {
		s.ReportFastMode(enabled)
		s.Report(&protocol.Usage{FastMode: new(enabled)})
	}
	if b.d != nil && b.run != nil {
		b.d.storeSessions().RunReportProvider(b.run, sessionstore.ProviderUpdate{
			FastMode: &enabled,
		})
	}
	return nil
}

// deliverMessage injects text into the active Codex thread via `thread/queue/add`
// (which immediately starts a turn if idle and auto-drains FIFO after the current
// turn if busy), falling back to `turn/start` on `-32600` (e.g. ephemeral thread
// or server without queue support). When a deferred serviceTier override is
// pending and idle, `turn/start` is attempted first so the tier override takes
// effect for this and subsequent turns.
func (b *codexBridge) deliverMessage(ctx context.Context, text string) error {
	_, err := b.deliverMessageStatus(ctx, text)
	return err
}

func (b *codexBridge) deliverMessageStatus(ctx context.Context, text string) (DeliveryStatus, error) {
	if ctx == nil {
		ctx = b.ctx
	}
	tctx, cancel := context.WithTimeout(ctx, codexRPCTimeout)
	defer cancel()

	// Serialize behind any in-flight abort/restart so a stale interrupt cannot
	// race past and abort the newly delivered turn.
	if err := b.waitAbort(tctx); err != nil {
		return DeliveryUnsentError, err
	}

	client := b.currentClient()
	if client == nil {
		return DeliveryUnsentError, errors.New("codex app-server: disconnected")
	}

	tid, err := b.resolveThreadID(tctx, client)
	if err != nil {
		return DeliveryUnsentError, err
	}

	input := []appserver.UserInput{{Type: "text", Text: text}}

	b.mu.Lock()
	hasDirty := b.hasPendingSettingsLocked()
	turnActive := b.turnActive
	var turnParams appserver.TurnStartParams
	var sentModel, sentEffort, sentMode, sentTier string
	if hasDirty {
		turnParams = appserver.TurnStartParams{
			ThreadID: tid,
			Input:    input,
		}
		sentModel, sentEffort, sentMode, sentTier = b.applyTurnStartOverridesLocked(&turnParams)
	}
	b.mu.Unlock()

	triedTurnStart := false
	if hasDirty && !turnActive {
		triedTurnStart = true
		res, startErr := client.TurnStart(tctx, turnParams)
		if startErr == nil || errors.Is(startErr, appserver.ErrResponseDecode) {
			b.mu.Lock()
			b.clearSentOverridesLocked(sentModel, sentEffort, sentMode, sentTier)
			if res.Turn.ID != "" {
				b.noteTurnStartedLocked(res.Turn.ID)
			}
			b.mu.Unlock()
			b.persistOverrides()
			return DeliveryAccepted, nil
		}
		if errors.Is(startErr, appserver.ErrResponseUncertain) {
			return DeliveryUncertain, startErr
		}
		if !appserver.IsInvalidRequest(startErr) && !isCodexTurnBusyError(startErr) {
			return DeliveryUnsentError, startErr
		}
		// Busy or -32600: fall back to thread/queue/add keeping pending overrides dirty.
	}

	_, err = client.ThreadQueueAdd(tctx, appserver.ThreadQueueAddParams{
		ThreadID:            tid,
		ClientUserMessageID: conversationUUID(),
		Input:               input,
	})
	if err == nil || errors.Is(err, appserver.ErrResponseDecode) {
		return DeliveryAccepted, nil
	}
	if errors.Is(err, appserver.ErrResponseUncertain) {
		return DeliveryUncertain, err
	}
	if appserver.IsInvalidRequest(err) && !triedTurnStart {
		params := appserver.TurnStartParams{
			ThreadID: tid,
			Input:    input,
		}
		b.mu.Lock()
		sentModel, sentEffort, sentMode, sentTier = b.applyTurnStartOverridesLocked(&params)
		b.mu.Unlock()
		res, startErr := client.TurnStart(tctx, params)
		if startErr == nil || errors.Is(startErr, appserver.ErrResponseDecode) {
			b.mu.Lock()
			b.clearSentOverridesLocked(sentModel, sentEffort, sentMode, sentTier)
			if res.Turn.ID != "" {
				b.noteTurnStartedLocked(res.Turn.ID)
			}
			b.mu.Unlock()
			b.persistOverrides()
			return DeliveryAccepted, nil
		}
		if errors.Is(startErr, appserver.ErrResponseUncertain) {
			return DeliveryUncertain, startErr
		}
		return DeliveryUnsentError, startErr
	}
	return DeliveryUnsentError, err
}

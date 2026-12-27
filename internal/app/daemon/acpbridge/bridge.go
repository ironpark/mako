package acpbridge

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/acphttp"
	"github.com/ironpark/acp-go/router"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	acpproto "github.com/ironpark/mako/internal/agent/acp/proto"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

const (
	acpInitTimeout           = 45 * time.Second
	acpCancelTimeout         = 5 * time.Second
	acpCloseGrace            = 2 * time.Second
	acpMaxStderrTailSize     = 16 << 10
	acpMaxToolOutputSize     = 256 << 10
	acpMaxHydratedRecords    = 4096
	acpMaxHydratedBytes      = 16 << 20
	acpMaxHydratedRecordText = 1 << 20
)

// acpVersionCache remembers the negotiated ACP protocol version ("v1" or "v2")
// per resolved executable path, modification time, and command arguments so
// v1-only agents skip the v2 probe double-start without colliding across shared
// wrapper binaries such as npx, node, uvx, or python3.
var acpVersionCache = acpproto.DefaultVersionCache

func truncateUTF8(s string, maxBytes int) string     { return bridgehost.TruncateUTF8(s, maxBytes) }
func truncateUTF8Tail(s string, maxBytes int) string { return bridgehost.TruncateUTF8Tail(s, maxBytes) }

type acpToolState struct {
	id        string
	name      string
	title     string
	acpKind   string
	makoKind  string
	detail    string
	rawInput  map[string]any
	locations []string
	content   strings.Builder
	emitted   bool
	finished  bool
	termID    string
}

type acpSelectItem struct {
	value string
	name  string
}

type acpConfigChoice struct {
	configID string
	current  string
	items    []acpSelectItem
	values   []string
}

const (
	acpPromptQueued int32 = iota
	acpPromptDispatching
	acpPromptCancelled
)

type acpDispatchResult struct {
	status bridgehost.DeliveryStatus
	err    error
}

type acpQueuedPrompt struct {
	text               string
	resolveAttachments bool
	state              *atomic.Int32
	dispatched         chan acpDispatchResult
}

func (q acpQueuedPrompt) finish(status bridgehost.DeliveryStatus, err error) {
	if q.dispatched == nil {
		return
	}
	select {
	case q.dispatched <- acpDispatchResult{status: status, err: err}:
	default:
	}
}

// acpSessionRef is the agent's ACP session a bridge drives. The bridge
// sets it as it opens, resumes, restores or deletes the session, while the
// connection's callbacks read it to tell the session's updates from
// another's, so it is read and set atomically.
type acpSessionRef struct{ id atomic.Pointer[string] }

// Load is the session's ID, "" for none.
func (r *acpSessionRef) Load() string {
	if id := r.id.Load(); id != nil {
		return *id
	}
	return ""
}

// Store makes id the session's.
func (r *acpSessionRef) Store(id string) { r.id.Store(&id) }

// ownsUpdate reports whether a session/update of ACP session id is the
// bridge's: one of the session it drives, which during session/load and
// session/resume is the one they replay, or of any while it drives none,
// as before session/new answers. Another session's on the same connection,
// as a subagent's or a fork's, is not, and would mix into the session's
// conversation and transcript.
func (b *Bridge) ownsUpdate(id string) bool {
	own := b.acpSessionID.Load()
	return own == "" || own == id
}

// Bridge owns a single Mako session's live ACP subprocess (v2 or v1),
// translates ACP session updates into bridgehost LiveSink, Session
// status/controls, and daemon-owned JSONL transcript, and enforces Mako
// policies & sandbox boundaries on permission requests and opt-in client
// callbacks.
//
// Lock domains (collapsed from 11 original / 10 post-PR-D2 mutexes down to 5)
// and strict acquisition order (outermost -> innermost):
//
//  1. Blocking serialization locks (outermost; held across RPC/UI I/O and
//     never acquired while holding any inner lock or each other):
//     - v2PromptMu: serializes v2 session/prompt RPC submissions (may acquire applyMu).
//     - permMu: serializes interactive approval dialogs via ApprovalBroker
//     (may acquire mu for single-use permission grants).
//  2. Wire-order & checkpoint serialization lock:
//     - applyMu: serializes stdio notification application, turn commits, v1
//     turn completion, prompt-ID tracking, and checkpoint snapshots (may
//     acquire transcriptMu and mu).
//  3. Transcript serialization lock:
//     - transcriptMu: guards replayRecords and serializes logWriter appends,
//     fork boundary stat, and v1Sess.Prompt user-record ordering (leaf; never
//     acquires applyMu or mu).
//  4. Unified short-held in-memory state lock (strict leaf; NEVER held across
//     blocking I/O, RPCs, approval waits, subprocess spawn/wait/kill, or hooks):
//     - mu (sync.RWMutex): absorbs procMu, cfgMu, stateMu, turnMu,
//     permGrantsMu, and termsMu. Guards process/session attachment lifecycle
//     (exec, sess, hasExited, exitedCode), dynamic controls &
//     capability flags (legacyModes, currentMode, userMode, modeOpt,
//     modelOpt, effortOpt, supports*, resumedFallback, lastUsage*), open-turn
//     streaming/tools/v2Terms/commands state, v1 turn cancellation handle &
//     cancelGen, single-use v1 permission grants, opt-in v1 client-hosted
//     terminal registry & closed flag, and transcriptPath overrides.
type Bridge struct {
	mgr             *Manager
	run             *sessionstore.Run
	sessionID       string
	agentName       string
	profile         string
	project         string
	extraDirs       []string
	roots           []string
	hooksPaths      []string
	launch          agentspec.Launch
	box             *sandbox.Spec
	conversationID  string
	transcriptPath  string
	hydrateExternal bool

	protoVersion string // "v1" or "v2"
	agent        *router.Agent
	v1Sess       *acp1.ClientSession
	acpSessionID acpSessionRef

	logWriter atomic.Pointer[acp.Writer]
	stderr    *acpStderrTail

	// Lifecycle & cancellation.
	ctx          context.Context
	cancel       context.CancelFunc
	procExited   chan struct{}
	watchStarted atomic.Bool
	closeOnce    sync.Once

	transport         detachableTransport
	stdio             *core.StdioClient
	execCore          *core.Client
	coreMeta          corewire.ACPMeta
	runID             string
	agentPID          int
	detached          atomic.Bool
	checkpointReady   atomic.Bool
	checkpointWake    chan struct{}
	exitStatus        atomic.Pointer[int64]
	replaying         atomic.Bool
	hydrating         atomic.Bool
	externalHydrated  atomic.Bool
	pendingTranscript atomic.Bool

	// Domain 1a: Blocking v2 session/prompt serialization.
	v2PromptMu sync.Mutex

	// Domain 1b: Blocking interactive permission approval dialog serialization.
	permMu sync.Mutex

	// Domain 2: Wire-order notifications, turn commits, and checkpoints.
	applyMu         sync.Mutex
	promptID        string
	promptReplySeq  uint64
	applied         uint64
	checkpointBytes int

	// Domain 3: Transcript record append / replay deduplication / fork stat.
	transcriptMu      sync.Mutex
	replayRecords     []acp.Record
	hydratedRecords   []acp.Record
	hydratedBytes     int
	hydratedTruncated bool

	// Domain 4: Unified short-held in-memory state lock (strict leaf).
	mu sync.RWMutex

	// Process & session attachment state (guarded by mu).
	exec       *sessionstore.Exec // current process/transport generation
	directProc *acpDirectProcessTransport
	sess       *session.Session
	hasExited  bool
	exitedCode int64
	closed     bool

	// Open-turn streaming, tools, v2 terminal buffers, commands (guarded by mu).
	seq          int64
	stepNum      uint64
	curStep      string
	curUserMsgID string
	curUserText  strings.Builder
	curMsgID     string
	curText      strings.Builder
	curThought   strings.Builder
	curImages    []string
	textIdx      int32
	thoughtIdx   int32
	toolBlockIdx int32
	tools        map[string]*acpToolState
	v2Terms      map[string]*strings.Builder
	v2TermCodes  map[string]*int32
	v2TermOrder  []string
	commands     []*protocol.Command

	// Dynamic config option / mode mappings & capabilities (guarded by mu).
	legacyModes     []string
	currentMode     string
	userMode        string // user-selected mode (launch.Permission or explicit setMode); never overwritten by agent updates
	modeOpt         acpConfigChoice
	modelOpt        acpConfigChoice
	effortOpt       acpConfigChoice
	supportsFork    bool
	supportsRes     bool
	supportsCls     bool
	supportsDel     bool
	resumedFallback bool
	lastUsageModel  string
	lastUsageEffort string
	lastUsageMode   string

	// Single-use v1 permission grants (guarded by mu).
	permGrants []acpPermGrant

	// V1 turn cancellation handle & queue (turnCancel/cancelGen guarded by mu).
	turnCancel       context.CancelFunc
	cancelGen        uint64
	v1Queue          chan acpQueuedPrompt
	restoredTurn     chan struct{}
	restoredTurnDone sync.Once

	// Opt-in v1 client-hosted terminals (guarded by mu).
	terms             map[acp1.TerminalID]*acpManagedTerminal
	releasedTerms     map[acp1.TerminalID]acpTerminalSnapshot
	releasedOrder     []acp1.TerminalID
	terminalWaitDelay time.Duration
}

func (b *Bridge) runtime() bridgehost.RuntimeConfig {
	if b == nil || b.mgr == nil {
		return bridgehost.RuntimeConfig{}
	}
	return b.mgr.runtime()
}

func (b *Bridge) hooks() bridgehost.Hooks {
	if b == nil || b.mgr == nil {
		return bridgehost.Hooks{}
	}
	return b.mgr.hooksVal()
}

func (b *Bridge) store() *sessionstore.Store {
	if b == nil || b.mgr == nil {
		return nil
	}
	return b.mgr.storeVal()
}

func (b *Bridge) resolveExternalServers(ctx context.Context, names *[]string) []agent.Server {
	if b == nil || b.mgr == nil || b.mgr.resolveExternalServersFn == nil || names == nil {
		return nil
	}
	return b.mgr.resolveExternalServersFn(ctx, *names)
}

// Exported accessors for package daemon wiring and tests.

func (b *Bridge) SessionID() string          { return b.sessionID }
func (b *Bridge) AgentName() string          { return b.agentName }
func (b *Bridge) Launch() agentspec.Launch   { return b.launch }
func (b *Bridge) ExtraDirs() []string        { return slices.Clone(b.extraDirs) }
func (b *Bridge) Roots() []string            { return slices.Clone(b.roots) }
func (b *Bridge) ProtoVersion() string       { return b.protoVersion }
func (b *Bridge) ACPSessionID() string       { return b.acpSessionID.Load() }
func (b *Bridge) ConversationID() string     { return b.conversationID }
func (b *Bridge) CoreMeta() corewire.ACPMeta { return b.coreMeta }
func (b *Bridge) RunID() string              { return b.runID }
func (b *Bridge) AgentPID() int              { return b.agentPID }
func (b *Bridge) Session() *session.Session  { return b.session() }
func (b *Bridge) CheckpointReady() bool      { return b.checkpointReady.Load() }
func (b *Bridge) HasV1Session() bool         { return b.v1Sess != nil }
func (b *Bridge) ExternalHydrated() bool     { return b.externalHydrated.Load() }
func (b *Bridge) ResumedFallback() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.resumedFallback
}

// TranscriptPath returns the active JSONL transcript path.
func (b *Bridge) TranscriptPath() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.transcriptPath
}

// SetTranscriptPath overrides the active JSONL transcript path (for tests).
func (b *Bridge) SetTranscriptPath(path string) {
	b.mu.Lock()
	b.transcriptPath = path
	b.mu.Unlock()
}

// SelectedModelEffort returns the current model and effort selections.
func (b *Bridge) SelectedModelEffort() (model, effort string) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.modelOpt.current, b.effortOpt.current
}

// CancelGen returns the monotonic v1 turn cancellation counter.
func (b *Bridge) CancelGen() uint64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.cancelGen
}

// QueuedV1Prompts returns the number of queued ACP v1 prompts.
func (b *Bridge) QueuedV1Prompts() int {
	return len(b.v1Queue)
}

// PopQueuedV1Prompt removes and returns the next queued ACP v1 prompt text, if any.
func (b *Bridge) PopQueuedV1Prompt() (string, bool) {
	select {
	case q := <-b.v1Queue:
		return q.text, true
	default:
		return "", false
	}
}

// SetCurrentExec installs exec as the bridge's active process/transport generation.
func (b *Bridge) SetCurrentExec(exec *sessionstore.Exec) {
	b.mu.Lock()
	b.exec = exec
	b.mu.Unlock()
}

// Cancel cancels the bridge context if non-nil.
func (b *Bridge) Cancel() {
	if b.cancel != nil {
		b.cancel()
	}
}

// Start spawns and initializes an ACP child process (v2 with
// automatic fallback to v1), starts or resumes an ACP session, and opens the
// daemon-owned JSONL transcript writer. When sess is non-nil it is bound
// before spawning so early notifications and unexpected exits are never lost.
// Requires a validated CheckedLaunch (Invariant I9).
func (m *Manager) Start(
	ctx context.Context,
	sess *session.Session,
	run *sessionstore.Run,
	sessionID string,
	cl launchgate.CheckedLaunch,
	mcpServers []agent.Server,
	conversationID, transcriptPath, resumeACPSessionID string,
	requireResume, hydrateExternal bool,
) (*Bridge, error) {
	if !cl.Valid() {
		return nil, errors.New("acp: unchecked launch")
	}
	launch := cl.Launch()
	agentName := cl.Agent()
	profile := cl.Profile()
	project := cl.Dir()
	extraDirs := cl.ExtraDirs()
	box := cl.Box()

	transport, err := launch.ACP.EffectiveTransport()
	if err != nil {
		return nil, err
	}
	verPref, err := launch.ACP.EffectiveVersion()
	if err != nil {
		return nil, err
	}

	b := m.NewBridge(BridgeOptions{
		Session:         sess,
		Run:             run,
		SessionID:       sessionID,
		AgentName:       agentName,
		Profile:         profile,
		Project:         project,
		ExtraDirs:       extraDirs,
		Launch:          launch,
		Box:             box,
		ConversationID:  conversationID,
		TranscriptPath:  transcriptPath,
		HydrateExternal: hydrateExternal,
	})
	if transcriptPath != "" {
		b.pendingTranscript.Store(true)
	}
	b.coreMeta.Transport = MetaTransport(transport)
	if launch.ACP != nil {
		b.coreMeta.Endpoint = launch.ACP.Endpoint
	}
	bridgeCtx, bridgeCancel := b.ctx, b.cancel
	allowFS := launch.ACP != nil && launch.ACP.AllowFS
	allowTerm := launch.ACP != nil && launch.ACP.AllowTerminal

	// Spawn & negotiate protocol version. router.ClientConnector.Spawn binds
	// the child process and JSON-RPC connection lifetime to the context passed
	// to Spawn, so pass bridgeCtx for lifetime and guard initialization with
	// initCtx via context.AfterFunc.
	initCtx, initCancel := context.WithTimeout(ctx, acpInitTimeout)
	defer initCancel()
	stopInitGuard := context.AfterFunc(initCtx, bridgeCancel)

	ra, protoVer, err := b.SpawnAndInitialize(bridgeCtx, verPref, allowFS, allowTerm)
	if err != nil {
		stopInitGuard()
		bridgeCancel()
		b.killTrackedProcess()
		return nil, err
	}
	b.applyMu.Lock()
	b.agent = ra
	b.protoVersion = protoVer
	b.applyMu.Unlock()
	// Selected transport now enters ScopeBootstrap for session/new handshake
	// and Run* bindings; CommitRun promotes it to ScopeLive (Invariant I8, D2).
	b.PromoteBootstrapExec()

	// Optional authentication if configured and advertised.
	if authMethod := strings.TrimSpace(acpAuthMethod(launch.ACP)); authMethod != "" {
		if err := b.authenticate(initCtx, authMethod); err != nil {
			stopInitGuard()
			_ = b.Close()
			return nil, fmt.Errorf("acp authenticate %q: %w", authMethod, err)
		}
	}

	// Open or resume the ACP session.
	if err := b.openOrResumeSession(initCtx, mcpServers, resumeACPSessionID, requireResume); err != nil {
		stopInitGuard()
		_ = b.Close()
		return nil, err
	}
	if !stopInitGuard() {
		_ = b.Close()
		return nil, cmp.Or(initCtx.Err(), context.Canceled)
	}

	// If a normal Sleep/Attach resume fell back to a brand-new ACP session,
	// start a fresh Mako conversation transcript rather than silently appending
	// a blank ACP session onto stale history.
	b.mu.RLock()
	resumedFallback := b.resumedFallback
	b.mu.RUnlock()
	if resumedFallback && transcriptPath != "" {
		b.discardHydratedRecords()
		if makoDir, cerr := m.runtime().GetConfigDir(); cerr == nil && makoDir != "" {
			conversationID = bridgehost.NewUUID()
			transcriptPath = acp.LogPath(makoDir, conversationID)
			b.conversationID = conversationID
			b.SetTranscriptPath(transcriptPath)
			if sess != nil {
				sess.SetConversation(conversationID, transcriptPath)
			}
		}
	}
	if store := m.storeVal(); b.run != nil && store != nil {
		acpID := b.acpSessionID.Load()
		_, _ = store.RunBindConversation(b.run, sessionstore.ConversationUpdate{
			ConversationID: &conversationID,
			TranscriptPath: &transcriptPath,
			ACPSessionID:   &acpID,
		})
	}

	// Open Mako-owned JSONL transcript and publish atomically after flushing
	// any buffered session/load hydration (and pre-writer live) records under
	// transcriptMu so live updates can never land ahead of hydrated history.
	writer, err := acp.OpenWriter(transcriptPath, conversationID, b.acpSessionID.Load(), project, agentName, protoVer)
	if err != nil {
		_ = b.Close()
		return nil, fmt.Errorf("acp transcript: %w", err)
	}
	b.publishTranscriptWriter(writer)
	if b.externalHydrated.Load() {
		if store := m.storeVal(); b.run != nil && store != nil {
			hydrated := true
			_, _ = store.RunBindConversation(b.run, sessionstore.ConversationUpdate{
				ExternalHydrated: &hydrated,
			})
		}
	}

	if b.transport != nil {
		b.coreMeta.AgentSessionID, b.coreMeta.ProtocolVersion = b.acpSessionID.Load(), protoVer
		if http, ok := b.transport.(*acpHTTPTransport); ok {
			b.coreMeta.ConnectionID = http.ConnectionID()
		}
		if b.stdio != nil && sess != nil {
			b.checkpointReady.Store(true)
			if err := b.sendCheckpoint(); err != nil {
				_ = b.Close()
				return nil, err
			}
			go b.runCheckpoints()
		}
		if err := b.publishACPMetadata(initCtx); err != nil {
			_ = b.Close()
			return nil, err
		}
	}
	// Watch subprocess exit so Session exits cleanly if the ACP agent crashes.
	b.watchStarted.Store(true)
	go b.watchProcess()
	if b.protoVersion == "v1" {
		go b.runV1TurnQueue()
	}

	return b, nil
}

func acpAuthMethod(s *agentspec.ACPSettings) string {
	if s == nil {
		return ""
	}
	return s.AuthMethod
}

func (b *Bridge) policyConfigDir() (string, error) {
	return b.runtime().GetConfigDir()
}

func (b *Bridge) appendRecord(rec acp.Record) {
	b.transcriptMu.Lock()
	defer b.transcriptMu.Unlock()
	if len(b.replayRecords) > 0 {
		old := b.replayRecords[0]
		old.At = rec.At
		if rec.Type == "assistant" {
			old.ID = rec.ID
		}
		if reflect.DeepEqual(old, rec) {
			b.replayRecords = b.replayRecords[1:]
			return
		}
	}
	if w := b.logWriter.Load(); w != nil {
		if err := w.Append(rec); err != nil {
			b.runtime().Logger().Warn("acp transcript append failed", "session", b.sessionID, "type", rec.Type, "err", err)
		}
		return
	}
	if b.hydrating.Load() || (!b.replaying.Load() && b.pendingTranscript.Load()) {
		b.bufferHydratedRecordLocked(rec)
	}
}

func estimateHydratedRecordBytes(rec acp.Record) int {
	n := 64 + len(rec.Type) + len(rec.ID) + len(rec.Text) + len(rec.Tool) + len(rec.Kind) + len(rec.Detail) + len(rec.Description)
	for _, img := range rec.Images {
		n += 16 + len(img)
	}
	for _, e := range rec.Entries {
		n += 24 + len(e.Content) + len(e.Priority) + len(e.Status)
	}
	return n
}

func (b *Bridge) bufferHydratedRecordLocked(rec acp.Record) {
	truncated := false
	if len(rec.Text) > acpMaxHydratedRecordText {
		rec.Text = truncateUTF8(rec.Text, acpMaxHydratedRecordText) + "…"
		truncated = true
	}
	sz := estimateHydratedRecordBytes(rec)
	b.hydratedRecords = append(b.hydratedRecords, rec)
	b.hydratedBytes += sz
	evicted := false
	for len(b.hydratedRecords) > acpMaxHydratedRecords || (len(b.hydratedRecords) > 1 && b.hydratedBytes > acpMaxHydratedBytes) {
		b.hydratedBytes -= estimateHydratedRecordBytes(b.hydratedRecords[0])
		b.hydratedRecords[0] = acp.Record{}
		b.hydratedRecords = b.hydratedRecords[1:]
		evicted = true
	}
	if b.hydratedBytes < 0 {
		b.hydratedBytes = 0
	}
	if cap(b.hydratedRecords) > 256 && cap(b.hydratedRecords) > 2*len(b.hydratedRecords) {
		b.hydratedRecords = slices.Clone(b.hydratedRecords)
	}
	if (truncated || evicted) && !b.hydratedTruncated {
		b.hydratedTruncated = true
		b.runtime().Logger().Warn(
			"acp session/load hydration exceeded memory cap; truncating buffered history",
			"session", b.sessionID,
			"max_records", acpMaxHydratedRecords,
			"max_bytes", acpMaxHydratedBytes,
		)
	}
}

func (b *Bridge) discardHydratedRecords() {
	b.transcriptMu.Lock()
	b.hydratedRecords = nil
	b.hydratedBytes = 0
	b.hydratedTruncated = false
	b.transcriptMu.Unlock()
}

func (b *Bridge) publishTranscriptWriter(w *acp.Writer) {
	if w == nil {
		return
	}
	b.transcriptMu.Lock()
	defer b.transcriptMu.Unlock()
	for _, rec := range b.hydratedRecords {
		if err := w.Append(rec); err != nil {
			b.runtime().Logger().Warn("acp transcript hydrate append failed", "session", b.sessionID, "type", rec.Type, "err", err)
		}
	}
	b.hydratedRecords = nil
	b.hydratedBytes = 0
	b.hydratedTruncated = false
	b.logWriter.Store(w)
	b.pendingTranscript.Store(false)
}

// spawnAndInitialize starts the agent's command, or dials its endpoint when
// it is an endpoint-only agent (no command), and negotiates the protocol.
// Interactive sessions, one-shot runs and catalog probes all connect here.
func (b *Bridge) SpawnAndInitialize(ctx context.Context, verPref string, allowFS, allowTerm bool) (*router.Agent, string, error) {
	if !b.launch.Launchable() {
		return nil, "", fmt.Errorf("acp agent %q has an empty command", b.agentName)
	}
	argv := slices.Clone(b.launch.Command)
	switch {
	case len(argv) == 0 && b.box != nil:
		// Fail closed: there is no process of an endpoint to confine.
		return nil, "", fmt.Errorf("acp agent %q: %w", b.agentName, agentspec.ErrSandboxEndpoint)
	case b.box != nil:
		wrapped, err := b.runtime().EffectiveConfinement().Command(*b.box, argv)
		if err != nil {
			return nil, "", fmt.Errorf("acp sandbox: %w", err)
		}
		argv = wrapped
	}
	childEnv := agent.BuildChildEnv(os.Environ(), b.launch.Env)

	var spawnedProcs []*acpDirectProcessTransport
	var procMu sync.Mutex
	closeSpawnedProcs := func(keepLast bool) {
		procMu.Lock()
		procs := slices.Clone(spawnedProcs)
		if keepLast && len(procs) > 0 {
			procs = procs[:len(procs)-1]
			spawnedProcs = spawnedProcs[len(spawnedProcs)-1:]
		} else {
			spawnedProcs = nil
		}
		procMu.Unlock()
		for _, prev := range procs {
			prev.Kill(0)
			_ = prev.Close()
		}
	}
	dialDirect := func(ctx context.Context) (acpgo.Transport, error) {
		// D2: Rotate *Exec with ScopeProbe on every direct child process attempt
		// so rejected negotiation probes and the fallback child never share a generation.
		_, _ = b.BeginProbeExec("")
		closeSpawnedProcs(false)
		proc, err := startACPDirectProcess(ctx, argv, b.project, childEnv, b.stderr)
		if err != nil {
			return nil, err
		}
		procMu.Lock()
		spawnedProcs = append(spawnedProcs, proc)
		procMu.Unlock()
		return proc, nil
	}

	v1Init := b.buildV1InitRequest(allowFS, allowTerm)
	v2Init := b.buildV2InitRequest()

	newV1 := func(_ *acp1.ClientSideConnection) acp1.Client { return b.V1Client(allowFS, allowTerm) }
	spawnWith := func(mode string) (*router.Agent, error) {
		var v1Attempted atomic.Bool
		trackedNewV1 := func(c *acp1.ClientSideConnection) acp1.Client {
			v1Attempted.Store(true)
			return newV1(c)
		}
		conn := acpproto.NewConnector(mode, trackedNewV1, v1Init, b.newV2Client, v2Init)
		// An endpoint-only agent is dialed (startTransport), with or
		// without a core: there is no process for one to own. A session of
		// one needs a core all the same (Daemon.checkLaunch).
		if b.runtime().CoreBinary != "" || len(argv) == 0 {
			var init *acpInitializingTransport
			ra, err := conn.Connect(ctx, func(ctx context.Context) (acpgo.Transport, error) {
				t, err := b.startTransport(ctx, argv, childEnv)
				if err != nil {
					return nil, err
				}
				b.transport = t
				init = &acpInitializingTransport{detachableTransport: t}
				return init, nil
			}, acpgo.WithShutdownTimeout(acpCloseGrace))
			if err == nil {
				err = init.retainInitializeResult(ra)
			}
			if err != nil {
				if ra != nil {
					_ = ra.Close()
				}
				if b.execCore != nil {
					_ = b.execCore.Close(acpCloseGrace)
					b.execCore = nil
				}
				if v1Attempted.Load() {
					err = acpproto.MarkV1Attempted(err)
				}
			}
			return ra, err
		}
		ra, err := conn.Connect(ctx, dialDirect, acpgo.WithShutdownTimeout(acpCloseGrace))
		if err != nil && v1Attempted.Load() {
			err = acpproto.MarkV1Attempted(err)
		}
		return ra, err
	}

	ra, protoVer, err := acpVersionCache.Negotiate(verPref, b.launch.Command, spawnWith)
	if err != nil {
		b.EndCurrentExec(err)
		closeSpawnedProcs(false)
		if diag := b.stderr.String(); diag != "" {
			diag = truncateUTF8Tail(diag, 512)
			return nil, "", fmt.Errorf("acp %s initialize failed: %w: %s", b.agentName, err, diag)
		}
		return nil, "", fmt.Errorf("acp %s initialize failed: %w", b.agentName, err)
	}

	// Clean up any rejected earlier probe processes and capture active tree.
	closeSpawnedProcs(true)
	procMu.Lock()
	if n := len(spawnedProcs); n > 0 && spawnedProcs[n-1] != nil {
		active := spawnedProcs[n-1]
		b.mu.Lock()
		b.directProc = active
		b.mu.Unlock()
	}
	procMu.Unlock()

	return ra, protoVer, nil
}

func (b *Bridge) newV1Client(_ *acp1.ClientSideConnection) acp1.Client {
	return b.V1Client(b.launch.ACP != nil && b.launch.ACP.AllowFS, b.launch.ACP != nil && b.launch.ACP.AllowTerminal)
}
func (b *Bridge) V1Client(allowFS, allowTerm bool) acp1.Client {
	base := &acpV1Client{bridge: b}
	switch {
	case allowFS && allowTerm:
		return &acpV1ClientFSTerm{acpV1Client: base}
	case allowFS:
		return &acpV1ClientFS{acpV1Client: base}
	case allowTerm:
		return &acpV1ClientTerm{acpV1Client: base}
	default:
		return base
	}
}
func (b *Bridge) newV2Client(_ *acp2.ClientSideConnection) acp2.Client {
	return &acpV2Client{bridge: b}
}

func (b *Bridge) buildV1InitRequest(allowFS, allowTerm bool) *acp1.InitializeRequest {
	return acpproto.BuildV1InitRequest("mako", config.Version, allowFS, allowTerm)
}

func (b *Bridge) buildV2InitRequest() *acp2.InitializeRequest {
	return acpproto.BuildV2InitRequest("mako", config.Version)
}

func (b *Bridge) authenticate(ctx context.Context, methodID string) error {
	return acpproto.Authenticate(ctx, b.agent, methodID)
}

// openOrResumeSession opens or resumes the ACP session via the version-neutral
// proto layer. Note: for v2 we deliberately do NOT call b.agent.V2.Session(id)
// on interactive bridges because ClientSession registers an unbounded internal
// update queue that would grow indefinitely when updates arrive on acpV2Client.
func (b *Bridge) openOrResumeSession(ctx context.Context, servers []agent.Server, resumeID string, requireResume bool) error {
	var prevSessionID string
	// Trigger session/load replay hydration ONLY when this session was
	// explicitly imported from an external ACP session and has not yet been
	// hydrated—never merely because a regular Mako session's transcript is
	// empty or missing on resume. Imported external sessions also strictly
	// require resume so a failed or unsupported session/load returns an error
	// instead of silently falling back to session/new and overwriting the
	// imported ACPSessionID.
	hydrateExternal := resumeID != "" && b.hydrateExternal
	if hydrateExternal {
		requireResume = true
	}
	res, err := acpproto.OpenOrResume(ctx, b.agent, acpproto.OpenRequest{
		AgentName:       b.agentName,
		Cwd:             b.project,
		ExtraDirs:       b.extraDirs,
		MCPServers:      servers,
		ResumeSessionID: resumeID,
		RequireResume:   requireResume,
		PreferLoad:      b.coreMeta.AgentSessionID != "" || hydrateExternal,
		OnCapabilities: func(caps acpproto.Capabilities) {
			b.mu.Lock()
			b.supportsRes = caps.SupportsResume
			b.supportsFork = caps.SupportsFork
			b.supportsCls = caps.SupportsClose
			b.supportsDel = caps.SupportsDelete
			b.mu.Unlock()
		},
		OnBeforeResume: func(id string) {
			// The session's history is replayed before the reply.
			prevSessionID = b.acpSessionID.Load()
			b.acpSessionID.Store(id)
			b.replaying.Store(true)
			if hydrateExternal {
				b.pendingTranscript.Store(true)
				b.hydrating.Store(true)
			}
		},
		OnAfterResume: func(resumeErr error) {
			if hydrateExternal {
				b.finishHydration(resumeErr == nil)
				b.hydrating.Store(false)
				if resumeErr == nil {
					b.externalHydrated.Store(true)
				}
			}
			b.replaying.Store(false)
			if resumeErr != nil {
				b.acpSessionID.Store(prevSessionID)
			}
		},
		OnBeforeNew: func() {
			// Whatever the new session says before session/new answers is its.
			b.acpSessionID.Store("")
		},
	})
	if err != nil {
		return err
	}
	if res.ResumedFallback {
		if res.ResumeErr != nil {
			b.runtime().Logger().Warn("acp "+acpproto.VersionOf(b.agent)+" resume failed; starting fresh session", "agent", b.agentName, "acp_session", resumeID, "err", res.ResumeErr)
		}
		b.mu.Lock()
		b.resumedFallback = true
		b.mu.Unlock()
	}
	b.acpSessionID.Store(res.SessionID)
	if b.agent.V1 != nil {
		b.v1Sess = b.agent.V1.Session(acp1.SessionID(res.SessionID))
	}
	if res.HasLegacyModes {
		b.applyLegacyModes(res.LegacyModes, res.CurrentMode)
	}
	if len(res.ConfigOptions) > 0 {
		b.applyConfigOptions(res.ConfigOptions)
	}
	if res.HasCommands {
		b.applyCommands(res.Commands)
	}
	return nil
}

// attach binds the live session.Session to the bridge and pushes discovered
// dynamic controls (models/modes/efforts) without performing blocking RPCs.
func (b *Bridge) Attach(s *session.Session) {
	b.mu.Lock()
	b.sess = s
	alreadyExited := b.hasExited
	code := b.exitedCode
	b.mu.Unlock()

	if alreadyExited {
		s.ExitHeadless(code)
		return
	}

	// Route future stderr lines into the virtual terminal for inspection.
	b.stderr.SetCallback(func(p []byte) {
		s.FeedVirtual(p)
	})
	s.FeedVirtual([]byte(fmt.Sprintf("\x1b[2m[ACP %s · %s · session %s]\x1b[0m\r\n", b.protoVersion, b.agentName, b.acpSessionID.Load())))
	b.syncSessionControls()
	b.hooks().RefreshDynamicCaps(s)
}

func (b *Bridge) RequireStartupModel(ctx context.Context, model string) error {
	current := func() string {
		b.mu.RLock()
		defer b.mu.RUnlock()
		return b.modelOpt.current
	}
	if current() == model {
		return nil
	}
	cfgCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := b.setConfigChoice(cfgCtx, "model", model); err != nil {
		return fmt.Errorf("select startup model %q: %w", model, err)
	}
	if got := current(); got != model {
		return fmt.Errorf("OMP did not select startup model %q (current: %q)", model, got)
	}
	return nil
}

// applyStartupConfig sends any configured startup model, effort, or mode to
// the ACP agent. Must be called without holding store locks.
func (b *Bridge) ApplyStartupConfig(ctx context.Context, model string) {
	wantMode := ""
	if p := strings.TrimSpace(b.launch.Permission); p != "" && p != agentspec.PermissionYOLO && p != agentspec.PermissionDefault {
		wantMode = p
	}
	if wantMode == "" && model == "" && b.launch.Effort == "" {
		return
	}
	cfgCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := b.configureBestEffort(cfgCtx, wantMode, model, b.launch.Effort); err != nil {
		b.runtime().Logger().Debug("acp startup configure skipped", "session", b.sessionID, "err", err)
	}
}

func (b *Bridge) session() *session.Session {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.sess
}

func (b *Bridge) nextSeq() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now().UnixNano()
	if now <= b.seq {
		now = b.seq + 1
	}
	b.seq = now
	return now
}

func (b *Bridge) BeginProbeExec(coreID string) (*sessionstore.Exec, error) {
	store := b.store()
	if b.run == nil || store == nil {
		return nil, nil
	}
	exec, err := store.BeginExec(b.run, sessionstore.ScopeProbe, coreID, bridgehost.ExecOriginForRun(b.run))
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.exec = exec
	b.mu.Unlock()
	return exec, nil
}

func (b *Bridge) EndCurrentExec(cause error) {
	store := b.store()
	if store == nil {
		return
	}
	b.mu.Lock()
	exec := b.exec
	b.exec = nil
	b.mu.Unlock()
	if exec != nil {
		store.EndExec(exec, cause)
	} else if b.run != nil {
		store.EndRunExec(b.run, cause)
	}
}

func (b *Bridge) PromoteBootstrapExec() {
	b.mu.Lock()
	exec := b.exec
	b.mu.Unlock()
	if exec != nil {
		exec.PromoteScope(sessionstore.ScopeBootstrap)
		b.hooks().BindExecTokens(b.sessionID, exec.Ref())
	}
}

func (b *Bridge) watchProcess() {
	err := b.agent.Wait()
	b.mu.RLock()
	dp := b.directProc
	b.mu.RUnlock()
	if dp != nil {
		if werr := dp.WaitErr(); werr != nil {
			err = werr
		}
		_ = dp.Close()
	}
	if b.detached.Load() {
		close(b.procExited)
		return
	}
	// D3: Retire *Exec immediately on process exit observation before output
	// flush or ExitHeadless / plugin listeners.
	b.EndCurrentExec(sessionstore.ErrExecEnded)
	code := int64(0)
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			code = int64(exitErr.ExitCode())
		} else {
			code = 1
		}
	}
	if status := b.exitStatus.Load(); status != nil {
		code = *status
	}
	b.flushOpenMessage()
	b.hooks().ClearLive(b.sessionID)
	b.mu.Lock()
	b.hasExited = true
	b.exitedCode = code
	s := b.sess
	b.mu.Unlock()
	close(b.procExited)
	if s != nil {
		b.hooks().RefreshDynamicCaps(s)
		s.ExitHeadless(code)
	}
	go func() { _ = b.Close() }()
}

func (b *Bridge) killTrackedProcess() {
	b.mu.RLock()
	dp := b.directProc
	b.mu.RUnlock()
	if dp == nil {
		return
	}
	grace := time.Duration(0)
	if b.watchStarted.Load() {
		select {
		case <-b.procExited:
		default:
			grace = acpCloseGrace
		}
	}
	dp.Kill(grace)
	_ = dp.Close()
}

// deleteEphemeralSession removes a temporary probe or one-shot ACP session from
// the agent's persisted session store when session/delete is advertised.
func (b *Bridge) DeleteEphemeralSession() {
	id := b.acpSessionID.Load()
	if b.agent == nil || id == "" {
		return
	}
	b.mu.RLock()
	supportsDel := b.supportsDel
	b.mu.RUnlock()
	if !supportsDel {
		return
	}
	delCtx, cancel := context.WithTimeout(context.Background(), acpCloseGrace)
	defer cancel()
	if b.agent.V2 != nil || b.agent.V1 != nil {
		_ = acpproto.DeleteSession(delCtx, b.agent, id)
		b.acpSessionID.Store("")
	}
}

// Close gracefully closes the ACP session/connection, terminates the entire
// process group (so no grandchildren leak), kills any opt-in v1 terminals,
// and closes the JSONL transcript writer. Safe to call multiple times.
func (b *Bridge) Close() error {
	b.closeOnce.Do(func() {
		b.EndCurrentExec(sessionstore.ErrExecEnded)
		b.mu.Lock()
		b.closed = true
		b.mu.Unlock()

		b.hooks().CancelApprovals(b.sessionID)
		b.hooks().AbortSecretAsks(b.sessionID)
		b.closeAllTerminals()

		// Best-effort protocol session/close BEFORE cancelling bridgeCtx so
		// the agent actually receives session/close over the live connection.
		b.mu.RLock()
		supportsCls := b.supportsCls
		b.mu.RUnlock()
		if supportsCls && b.agent != nil && b.acpSessionID.Load() != "" {
			closeCtx, cancel := context.WithTimeout(context.Background(), acpCloseGrace)
			if b.agent.V2 != nil || b.v1Sess != nil {
				_ = acpproto.CloseSession(closeCtx, b.agent, b.v1Sess, b.acpSessionID.Load())
			}
			cancel()
		}

		b.Cancel()
		if s := b.session(); s != nil {
			b.hooks().RefreshDynamicCaps(s)
		}
		if b.agent != nil && b.agent.Connection != nil {
			_ = b.agent.Close()
		}
		if b.execCore != nil {
			_ = b.execCore.Close(acpCloseGrace)
		}
		b.killTrackedProcess()
		if b.watchStarted.Load() {
			<-b.procExited
		}
		if b.stdio != nil && b.runID != "" {
			b.applyMu.Lock()
			b.checkpointReady.Store(false)
			if path, err := b.spillPath(); err == nil {
				_ = os.Remove(path)
			}
			b.applyMu.Unlock()
		}

		b.flushOpenMessage()
		b.pendingTranscript.Store(false)
		b.discardHydratedRecords()
		b.transcriptMu.Lock()
		w := b.logWriter.Swap(nil)
		if w != nil {
			_ = w.Close()
		}
		b.transcriptMu.Unlock()
	})
	return nil
}

func (b *Bridge) CanResume() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.supportsRes && b.acpSessionID.Load() != ""
}

func (b *Bridge) CanFork() bool {
	if b == nil || (b.ctx != nil && b.ctx.Err() != nil) {
		return false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.hasExited {
		return false
	}
	return b.supportsFork && b.supportsRes && b.acpSessionID.Load() != ""
}

func (b *Bridge) ForkSession(ctx context.Context) (string, error) {
	if !b.CanFork() {
		return "", fmt.Errorf("agent %q does not support ACP session/fork + session/resume", b.agentName)
	}
	b.mu.RLock()
	supportsCls := b.supportsCls
	b.mu.RUnlock()
	return acpproto.ForkSession(ctx, b.agent, b.acpSessionID.Load(), b.project, supportsCls, acpCloseGrace)
}

// startTransport is invoked once per protocol probe. router closes the previous
// transport synchronously before asking for another child.
func (b *Bridge) startTransport(ctx context.Context, argv, env []string) (detachableTransport, error) {
	meta := b.coreMeta
	if meta.Transport == "" {
		transport, err := b.launch.ACP.EffectiveTransport()
		if err != nil {
			return nil, err
		}
		meta.Transport = MetaTransport(transport)
		if b.launch.ACP != nil {
			meta.Endpoint = b.launch.ACP.Endpoint
		}
	}
	b.coreMeta = meta
	if b.execCore != nil {
		if err := b.execCore.Close(acpCloseGrace); err != nil {
			return nil, err
		}
		b.execCore = nil
	}
	if len(argv) == 0 {
		probeExec, err := b.BeginProbeExec("")
		if err != nil {
			return nil, err
		}
		t, err := dialACPEndpoint(ctx, meta)
		if err != nil {
			if store := b.store(); store != nil {
				store.EndExec(probeExec, err)
			}
			return nil, err
		}
		return t, nil
	}
	run, err := b.runtime().GetRunDir()
	if err != nil {
		return nil, err
	}
	// Retire any prior probe's *Exec before write-ahead persisting the next RunID.
	b.EndCurrentExec(sessionstore.ErrExecSuperseded)
	runID := bridgehost.NewRunID()
	if b.session() != nil && b.run != nil && b.store() != nil {
		rp := b.run.Persist()
		if rp.Phase != sessionstore.PhaseStarting {
			return nil, errors.New("missing ACP start intent")
		}
		if b.runID == "" && rp.Exec.RunID != "" {
			runID = rp.Exec.RunID
		} else {
			accepted, err := b.store().RunSetExec(b.run, func(ex *sessionstore.ExecState) {
				ex.RunID = runID
			})
			if err != nil {
				return nil, err
			}
			if !accepted {
				return nil, errors.New("missing ACP start intent")
			}
		}
	}
	probeExec, err := b.BeginProbeExec(runID)
	if err != nil {
		return nil, err
	}
	rt := b.runtime()
	cfg := corewire.BootConfig{
		SessionID:           b.sessionID,
		RunID:               runID,
		Role:                "acp",
		BuildHash:           rt.CoreBuildHash,
		Argv:                argv,
		Env:                 env,
		Dir:                 b.project,
		Scope:               runID,
		SSHAgentSock:        b.launch.SSHAgentSock,
		SSHAgentFallback:    b.launch.SSHAgentFallback,
		ACP:                 &meta,
		MaxDetachedLogBytes: rt.MaxDetachedLogBytes,
	}
	b.runID = runID
	if meta.Transport == "stdio" {
		peer, m, err := core.SpawnStdio(ctx, rt.CoreBinary, run, cfg)
		if err != nil {
			if store := b.store(); store != nil {
				store.EndExec(probeExec, err)
			}
			return nil, err
		}
		if err := peer.Attach(0, false); err != nil {
			_ = peer.Close(acpCloseGrace)
			if store := b.store(); store != nil {
				store.EndExec(probeExec, err)
			}
			return nil, err
		}
		b.agentPID, b.stdio = m.AgentPID, peer
		return b.stdioTransport(peer), nil
	}
	cfg.Mode = corewire.ModeExec
	client, m, err := core.Spawn(ctx, b.runtime().CoreBinary, run, cfg)
	if err != nil {
		if store := b.store(); store != nil {
			store.EndExec(probeExec, err)
		}
		return nil, err
	}
	b.execCore, b.agentPID = client, m.AgentPID
	// Each auto probe may bind a different ephemeral port.
	if b.launch.ACP != nil {
		b.coreMeta.Endpoint = b.launch.ACP.Endpoint
	}
	if err := b.attachExec(ctx, client); err != nil {
		_ = client.Close(acpCloseGrace)
		if store := b.store(); store != nil {
			store.EndExec(probeExec, err)
		}
		return nil, err
	}
	t, err := dialLocalACPEndpoint(ctx, &b.coreMeta, client)
	if err != nil {
		if store := b.store(); store != nil {
			store.EndExec(probeExec, err)
		}
		return nil, err
	}
	return t, nil
}

func (b *Bridge) attachExec(ctx context.Context, client *core.Client) error {
	if err := client.Attach(0, false); err != nil {
		return err
	}
	meta := b.coreMeta
	configured, err := url.Parse(meta.Endpoint)
	if err != nil {
		return err
	}
	discover := (meta.Transport == "acphttp" || meta.Transport == "acpws") && (meta.Endpoint == "" || configured.Port() == "0")
	endpoint := make(chan string, 1)
	go func() {
		defer close(endpoint)
		searching := discover
		var pending string
		for ev := range client.Events() {
			if ev.Type == corewire.FrameOutput {
				_, _ = b.stderr.Write(ev.Data)
				if searching {
					pending += string(ev.Data)
					for {
						line, rest, ok := strings.Cut(pending, "\n")
						if !ok {
							break
						}
						pending = rest
						if addr := AdvertisedEndpoint(line, meta.Transport, configured); addr != "" {
							endpoint <- addr
							searching = false
							break
						}
					}
					if len(pending) > acpMaxStderrTailSize {
						pending = pending[len(pending)-acpMaxStderrTailSize:]
					}
				}
			}
			if ev.Exited != nil {
				b.exitStatus.Store(new(ev.Exited.ExitCode))
				return
			}
		}
	}()
	if discover {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case addr := <-endpoint:
			if addr == "" {
				return errors.New("ACP server exited before advertising its endpoint")
			}
			b.coreMeta.Endpoint = addr
		}
	}
	return nil
}

// UPDATE_META is one-way. The atomic metadata rename is the commit point
// before sessions.json may advance to live and Open may return.
func (b *Bridge) publishACPMetadata(ctx context.Context) error {
	peer := b.execCore
	if b.stdio != nil {
		peer = b.stdio.Client
	}
	if peer == nil {
		return nil
	}
	if err := peer.UpdateMeta(corewire.UpdateMetaPayload{ACP: &b.coreMeta}); err != nil {
		return err
	}
	run, err := b.runtime().GetRunDir()
	if err != nil {
		return err
	}
	path, err := corewire.MetadataPath(run, b.sessionID, b.runID)
	if err != nil {
		return err
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var meta corewire.Metadata
		if err = json.Unmarshal(raw, &meta); err != nil {
			return err
		}
		if meta.ACP != nil && *meta.ACP == b.coreMeta {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-peer.Done():
			return io.ErrClosedPipe
		case <-ticker.C:
		}
	}
}

// requestError reads the error of a reply, whatever the agent put there.
func requestError(raw json.RawMessage) *acpgo.RequestError {
	var e acpgo.RequestError
	if json.Unmarshal(raw, &e) != nil {
		return &acpgo.RequestError{Message: string(raw)}
	}
	return &e
}

// Apply interactive notifications in wire order on the transport reader.
// Reverse calls and replies still go through the SDK's concurrent dispatcher.
// One-shot callers also need the SDK's own turn update stream.
func (b *Bridge) observeStdio(ev core.StdioEvent) (bool, error) {
	b.applyMu.Lock()
	defer b.applyMu.Unlock()
	if b.detached.Load() {
		return false, nil
	}
	switch ev.Type {
	case corewire.FrameRPCRecv:
		var msg struct {
			Method string
			Params json.RawMessage
			ID     json.RawMessage
		}
		if err := json.Unmarshal(ev.Line, &msg); err != nil {
			return true, nil // the SDK reports it and reads on
		}
		if msg.Method == "" && len(msg.ID) > 0 && string(msg.ID) == b.promptID {
			b.promptID = ""
			b.promptReplySeq = ev.Seq
		}
		if msg.Method != "session/update" || len(msg.ID) != 0 || b.session() == nil || b.protoVersion == "" {
			return true, nil
		}
		if ev.Seq <= b.applied {
			return false, nil
		}
		upd, ok, err := acpproto.DecodeUpdateJSON(b.protoVersion, msg.Params)
		if err != nil {
			// The agent and mako take one update differently; the session is
			// as it was without it.
			b.runtime().Logger().Warn("acp session/update not understood", "session", b.sessionID, "err", err)
		}
		if ok {
			if err := b.HandleSessionUpdate(b.ctx, upd); err != nil {
				return false, err
			}
		}
		b.applied = ev.Seq
		b.checkpointBytes += len(msg.Params)
		if b.checkpointBytes >= 128<<10 {
			b.checkpointBytes = 0
			b.requestCheckpoint()
		}
		return false, nil
	case corewire.FrameReplayDone:
		b.requestCheckpoint()
	case corewire.FrameOrphanRPCResult:
		if r := ev.Orphan; r != nil && r.Method == "session/prompt" {
			if b.protoVersion == "v1" {
				if b.restoredTurn == nil {
					break
				}
				opened := false
				b.restoredTurnDone.Do(func() {
					opened = true
					close(b.restoredTurn)
				})
				if !opened {
					break
				}
				if len(r.Error) > 0 && string(r.Error) != "null" {
					b.handlePromptError(requestError(r.Error))
					b.requestCheckpoint()
					break
				}
				b.flushOpenMessage()
				b.finishLiveStep()
				seq := b.nextSeq()
				b.hooks().EndTurn(b.sessionID, seq)
				if s := b.session(); s != nil && s.ReportTurnEnd(seq) && b.box == nil {
					go b.hooks().TurnDone(s)
				}
			} else if len(r.Error) > 0 && string(r.Error) != "null" {
				b.handlePromptError(requestError(r.Error))
			}
			b.requestCheckpoint()
		}
	case corewire.FrameExited:
		if ev.Exited != nil {
			b.exitStatus.Store(new(ev.Exited.ExitCode))
		}
	}
	return true, nil
}

func (b *Bridge) requestCheckpoint() {
	if !b.checkpointReady.Load() {
		return
	}
	select {
	case b.checkpointWake <- struct{}{}:
	default:
	}
}

func (b *Bridge) runCheckpoints() {
	timer := time.NewTicker(15 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-timer.C:
			if s := b.session(); s == nil || s.Info().GetStatus() != protocol.AgentWorking {
				continue
			}
		case <-b.checkpointWake:
		}
		if err := b.sendCheckpoint(); err != nil && !b.detached.Load() {
			b.runtime().Logger().Warn("send ACP checkpoint", "session", b.sessionID, "err", err)
		}
	}
}

func (b *Bridge) finalCheckpoint() (corewire.ACPCheckpointPayload, error) {
	b.applyMu.Lock()
	defer b.applyMu.Unlock()
	return b.checkpointLocked()
}

func (b *Bridge) checkpointLocked() (corewire.ACPCheckpointPayload, error) {
	p, err := b.buildACPCheckpoint(b.applied)
	if err != nil {
		return p, err
	}
	// The offset distinguishes already committed records from bridge state
	// that may still need flushing when a prompt finishes during an outage.
	fi, err := os.Stat(b.TranscriptPath())
	if err != nil {
		return p, err
	}
	var state map[string]json.RawMessage
	if err = json.Unmarshal(p.OpenTurnState, &state); err != nil {
		return p, err
	}
	state["TranscriptOffset"], _ = json.Marshal(fi.Size())
	if s := b.session(); s != nil {
		state["Status"], _ = json.Marshal(s.Info().GetStatus())
	}
	restoredOpen := false
	if b.restoredTurn != nil {
		select {
		case <-b.restoredTurn:
		default:
			restoredOpen = true
		}
	}
	state["PromptActive"], _ = json.Marshal(b.promptID != "" || restoredOpen)
	p.OpenTurnState, err = json.Marshal(state)
	if err == nil {
		var raw []byte
		raw, err = json.Marshal(p)
		if err == nil && len(raw) > corewire.MaxFramePayload {
			path, e := b.spillPath()
			if e != nil {
				return p, e
			}
			if e = fsutil.Write(path, raw); e != nil {
				return p, e
			}
			p.OpenTurnState = json.RawMessage(`{"Spilled":true}`)
			p.ControlState, p.InitRaw = nil, nil
		}
	}
	return p, err
}

func (b *Bridge) sendCheckpoint() error {
	b.applyMu.Lock()
	defer b.applyMu.Unlock()
	if b.detached.Load() || !b.checkpointReady.Load() {
		return nil
	}
	p, err := b.checkpointLocked()
	if err != nil {
		return err
	}
	return b.stdio.SendACPCheckpoint(p)
}

// Detach closes the local controller first. Closing the SDK connection first
// would send CLOSE to a stdio core or DELETE to an HTTP server.
func (b *Bridge) Detach() error {
	if b.transport == nil && b.runtime().CoreBinary == "" {
		return b.Close()
	}
	var err error
	b.closeOnce.Do(func() {
		b.detached.Store(true)
		b.mu.Lock()
		b.closed = true
		b.mu.Unlock()
		if b.transport != nil {
			err = b.transport.Detach()
		}
		if b.execCore != nil {
			err = errors.Join(err, b.execCore.Detach())
		}
		b.Cancel()
		if s := b.session(); s != nil {
			b.hooks().RefreshDynamicCaps(s)
		}
		if b.agent != nil && b.agent.Connection != nil {
			_ = b.agent.Close()
		}
		b.closeAllTerminals()
		b.pendingTranscript.Store(false)
		b.discardHydratedRecords()
		if w := b.logWriter.Swap(nil); w != nil {
			err = errors.Join(err, w.Close())
		}
	})
	return err
}

func dialACPEndpoint(ctx context.Context, m corewire.ACPMeta) (detachableTransport, error) {
	return dialACPEndpointWithClient(ctx, m, acpEndpointClient(m.Endpoint))
}

func dialACPEndpointWithClient(ctx context.Context, m corewire.ACPMeta, client *http.Client) (detachableTransport, error) {
	switch m.Transport {
	case "acphttp", "http":
		return newACPHTTPTransport(m.Endpoint, client), nil
	case "acpws", "ws":
		if client != nil {
			return dialACPWebSocket(ctx, m.Endpoint, acphttp.WithHTTPClient(client))
		}
		return dialACPWebSocket(ctx, m.Endpoint)
	case "unix":
		path, err := agentspec.UnixEndpointPath(m.Endpoint)
		if err != nil {
			return nil, err
		}
		return dialACPUnixNDJSON(ctx, path)
	case "unix-http":
		path, err := agentspec.UnixEndpointPath(m.Endpoint)
		if err != nil {
			return nil, err
		}
		return newACPUnixHTTPTransport(path, "http://localhost/acp"), nil
	}
	return nil, fmt.Errorf("unsupported ACP transport %q", m.Transport)
}

func normalizeLoopbackEndpoint(u *url.URL, remote net.Addr) (string, error) {
	tcpAddr, ok := remote.(*net.TCPAddr)
	if !ok {
		return "", errACPNonLoopback
	}
	ip, ok := netip.AddrFromSlice(tcpAddr.IP)
	if !ok {
		return "", errACPNonLoopback
	}
	ip = ip.Unmap()
	if !ip.IsLoopback() {
		return "", errACPNonLoopback
	}
	if !agentspec.LoopbackURL(u.String()) {
		norm := *u
		port := u.Port()
		if port != "" {
			norm.Host = net.JoinHostPort(ip.String(), port)
		} else if ip.Is6() {
			norm.Host = "[" + ip.String() + "]"
		} else {
			norm.Host = ip.String()
		}
		return norm.String(), nil
	}
	return u.String(), nil
}

func dialLocalACPEndpoint(ctx context.Context, m *corewire.ACPMeta, peer *core.Client) (detachableTransport, error) {
	// HTTP's transport is lazy. Wait for the server's listening socket before
	// submitting initialize. Never retry an RPC which reached the server.
	// Local --mode exec endpoints always enforce a no-proxy, no-redirect
	// loopback HTTP/WS client and normalize advertised "localhost" to the
	// verified literal loopback IP (127.0.0.1 / [::1]).
	for {
		var err error
		switch m.Transport {
		case "acphttp", "http":
			u, e := url.Parse(m.Endpoint)
			if e != nil {
				return nil, e
			}
			port := u.Port()
			if port == "" {
				port = u.Scheme
			}
			addr := net.JoinHostPort(u.Hostname(), port)
			var c net.Conn
			c, err = (&net.Dialer{Control: loopbackDialControl}).DialContext(ctx, "tcp", addr)
			if err == nil {
				remote := c.RemoteAddr()
				_ = c.Close()
				verified, normErr := normalizeLoopbackEndpoint(u, remote)
				if normErr != nil {
					return nil, normErr
				}
				m.Endpoint = verified
				return dialACPEndpointWithClient(ctx, *m, newACPLoopbackHTTPClient())
			}
		case "acpws", "ws":
			u, e := url.Parse(m.Endpoint)
			if e != nil {
				return nil, e
			}
			var connected atomic.Pointer[net.Addr]
			var t detachableTransport
			t, err = dialACPEndpointWithClient(ctx, *m, newACPLoopbackHTTPClientWithPeer(&connected))
			if err == nil {
				if remotePtr := connected.Load(); remotePtr != nil {
					verified, normErr := normalizeLoopbackEndpoint(u, *remotePtr)
					if normErr != nil {
						_ = t.Close()
						return nil, normErr
					}
					m.Endpoint = verified
				}
				return t, nil
			}
		case "unix-http":
			path, e := agentspec.UnixEndpointPath(m.Endpoint)
			if e != nil {
				return nil, e
			}
			var c net.Conn
			c, err = (&net.Dialer{}).DialContext(ctx, "unix", path)
			if err == nil {
				_ = c.Close()
				return dialACPEndpoint(ctx, *m)
			}
		case "unix":
			path, e := agentspec.UnixEndpointPath(m.Endpoint)
			if e != nil {
				return nil, e
			}
			var t detachableTransport
			t, err = dialACPUnixNDJSON(ctx, path)
			if err == nil {
				return t, nil
			}
		default:
			return nil, fmt.Errorf("unsupported ACP transport %q", m.Transport)
		}
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-peer.Done():
			return nil, io.EOF
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Oversized checkpoints use one private atomic file per generation. The core
// carries only the reference and delivery cursor, never a filesystem path.
func (b *Bridge) spillPath() (string, error) {
	run, err := b.runtime().GetRunDir()
	if err != nil {
		return "", err
	}
	key, err := corewire.FileKey(b.sessionID, b.runID)
	if err != nil {
		return "", err
	}
	return filepath.Join(run, "cores", key+".acp-state"), nil
}

type acpPromptPeer struct {
	*core.StdioClient
	bridge *Bridge
}

// Remember which response commits the v1 prompt. Its receipt alone does not
// mean that Wait has applied usage and flushed the open transcript message.
func (p acpPromptPeer) SendRPC(line []byte) error {
	var msg struct {
		Method string
		ID     json.RawMessage
	}
	isV1Prompt := false
	if json.Unmarshal(line, &msg) == nil && msg.Method == "session/prompt" {
		p.bridge.applyMu.Lock()
		if p.bridge.session() != nil && p.bridge.protoVersion == "v1" {
			p.bridge.promptID = string(msg.ID)
			isV1Prompt = true
		}
		p.bridge.applyMu.Unlock()
	}
	err := p.StdioClient.SendRPC(line)
	if isV1Prompt {
		if err != nil {
			p.bridge.applyMu.Lock()
			if p.bridge.promptID == string(msg.ID) {
				p.bridge.promptID = ""
			}
			p.bridge.applyMu.Unlock()
		} else {
			_ = p.bridge.sendCheckpoint()
		}
	}
	return err
}

func (b *Bridge) stdioTransport(c *core.StdioClient) *acpStdioTransport {
	return newACPStdioTransport(acpPromptPeer{c, b}, b.finalCheckpoint, b.observeStdio)
}

func MetaTransport(transport string) string {
	switch transport {
	case agentspec.ACPTransportHTTP:
		return "acphttp"
	case agentspec.ACPTransportWS:
		return "acpws"
	default:
		return transport
	}
}

// acpSpecTransport is the configured transport whose core metadata name
// acpMetaTransport gives.
func SpecTransport(meta string) string {
	switch meta {
	case "acphttp":
		return agentspec.ACPTransportHTTP
	case "acpws":
		return agentspec.ACPTransportWS
	default:
		return meta
	}
}

// A local exec child can advertise a loopback listener. If the configured
// endpoint specified port zero, only substitute its port (preserving a literal
// loopback IP when configured or when reattaching after normalization).
func AdvertisedEndpoint(line, transport string, configured *url.URL) string {
	if (transport != "acphttp" && transport != "acpws") || (configured.Host != "" && configured.Port() != "0") {
		return ""
	}
	for word := range strings.FieldsSeq(line) {
		u, err := url.Parse(strings.Trim(word, "\"'(),"))
		if err != nil || u.Port() == "" || u.Port() == "0" || u.User != nil {
			continue
		}
		host := u.Hostname()
		hostIsLocalhost := strings.EqualFold(host, "localhost")
		hostIP, ipErr := netip.ParseAddr(host)
		hostIsLoopbackIP := ipErr == nil && hostIP.Unmap().IsLoopback()
		if !hostIsLocalhost && !hostIsLoopbackIP {
			continue
		}
		if transport == "acphttp" && u.Scheme != "http" && u.Scheme != "https" || transport == "acpws" && u.Scheme != "ws" && u.Scheme != "wss" {
			continue
		}
		if configured.Host != "" {
			if configured.Scheme != u.Scheme {
				continue
			}
			cfgHost := configured.Hostname()
			switch {
			case strings.EqualFold(cfgHost, host):
				target := *configured
				target.Host = net.JoinHostPort(cfgHost, u.Port())
				return target.String()
			case strings.EqualFold(cfgHost, "localhost") && hostIsLoopbackIP:
				target := *configured
				target.Host = net.JoinHostPort(hostIP.Unmap().String(), u.Port())
				return target.String()
			case hostIsLocalhost && agentspec.LoopbackURL(configured.String()):
				target := *configured
				target.Host = net.JoinHostPort(cfgHost, u.Port())
				return target.String()
			default:
				continue
			}
		}
		return u.String()
	}
	return ""
}

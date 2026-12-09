package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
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
	"unicode/utf8"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/acphttp"
	"github.com/ironpark/acp-go/router"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

const (
	acpInitTimeout       = 45 * time.Second
	acpCancelTimeout     = 5 * time.Second
	acpCloseGrace        = 2 * time.Second
	acpMaxStderrTailSize = 16 << 10
	acpMaxToolOutputSize = 256 << 10
)

// acpVersionCache remembers the negotiated ACP protocol version ("v1" or "v2")
// per resolved executable path, modification time, and command arguments so
// v1-only agents skip the v2 probe double-start without colliding across shared
// wrapper binaries such as npx, node, uvx, or python3.
var acpVersionCache sync.Map // key: resolvedBin + "\x00" + mtime + "\x00" + args -> "v1"|"v2"

func acpBinaryCacheKey(command []string) string {
	if len(command) == 0 || command[0] == "" {
		return ""
	}
	resolved, err := exec.LookPath(command[0])
	if err != nil {
		return ""
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(resolved)
	b.WriteByte(0)
	b.WriteString(fi.ModTime().UTC().Format(time.RFC3339Nano))
	for _, arg := range command[1:] {
		b.WriteByte(0)
		b.WriteString(arg)
	}
	return b.String()
}

// truncateUTF8 trims s to at most maxBytes without splitting a multi-byte
// UTF-8 rune.
func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// truncateUTF8Tail keeps at most maxBytes from the end of s without splitting
// a leading multi-byte UTF-8 rune.
func truncateUTF8Tail(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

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
	status DeliveryStatus
	err    error
}

type acpQueuedPrompt struct {
	text               string
	resolveAttachments bool
	state              *atomic.Int32
	dispatched         chan acpDispatchResult
}

func (q acpQueuedPrompt) finish(status DeliveryStatus, err error) {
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
func (b *acpBridge) ownsUpdate(id string) bool {
	own := b.acpSessionID.Load()
	return own == "" || own == id
}

// acpBridge owns a single Mako session's live ACP subprocess (v2 or v1),
// translates ACP session updates into Mako's liveHub, Session status/controls,
// and daemon-owned JSONL transcript, and enforces Mako policies & sandbox
// boundaries on permission requests and opt-in client callbacks.
type acpBridge struct {
	d              *Daemon
	run            *sessionstore.Run
	sessionID      string
	agentName      string
	profile        string
	project        string
	extraDirs      []string
	roots          []string
	hooksPaths     []string
	launch         agentspec.Launch
	box            *sandbox.Spec
	conversationID string
	transcriptPath string

	protoVersion string // "v1" or "v2"
	agent        *router.Agent
	v1Sess       *acp1.ClientSession
	acpSessionID acpSessionRef

	logWriter atomic.Pointer[acp.Writer]
	stderr    *acpStderrTail

	// Lifecycle & process group tracking.
	ctx          context.Context
	cancel       context.CancelFunc
	procMu       sync.Mutex
	exec         *sessionstore.Exec // current process/transport generation (guarded by procMu)
	activePID    int
	procExited   chan struct{}
	watchStarted atomic.Bool
	closeOnce    sync.Once
	closed       bool

	transport       detachableTransport
	stdio           *core.StdioClient
	execCore        *core.Client
	coreMeta        corewire.ACPMeta
	runID           string
	agentPID        int
	detached        atomic.Bool
	applyMu         sync.Mutex // orders applied notifications, orphan results and checkpoints
	promptID        string
	promptReplySeq  uint64
	applied         uint64
	checkpointReady atomic.Bool
	checkpointWake  chan struct{}
	checkpointBytes int
	exitStatus      atomic.Pointer[int64]
	// Records committed after the restored checkpoint may be replayed once.
	transcriptMu sync.Mutex

	replayRecords []acp.Record

	// Session attachment & early-exit coordination.
	sessMu     sync.Mutex
	sess       *session.Session
	hasExited  bool
	exitedCode int64

	// Streaming & transcript state.
	stateMu      sync.Mutex
	seq          int64
	stepNum      uint64
	curStep      string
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
	replaying    atomic.Bool

	// Dynamic config option / mode mappings.
	cfgMu           sync.RWMutex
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

	// Sequential permission prompt guard so parallel RequestPermission calls
	// queue cleanly instead of superseding/cancelling one another.
	permMu sync.Mutex

	// Short-lived, single-use approval grants recorded when RequestPermission
	// approves a tool call so a legitimate ACP v1 agent that follows up with
	// fs/write_text_file or terminal/create for the exact same target is not
	// double-prompted.
	permGrantsMu sync.Mutex
	permGrants   []acpPermGrant

	// Turn serialization, cancellation generation, and V1 turn queue.
	v2PromptMu       sync.Mutex
	turnMu           sync.Mutex
	turnCancel       context.CancelFunc
	cancelGen        uint64
	v1Queue          chan acpQueuedPrompt
	restoredTurn     chan struct{}
	restoredTurnDone sync.Once

	// Opt-in v1 client-hosted terminals (acp_fs.go).
	termsMu       sync.Mutex
	terms         map[acp1.TerminalID]*acpManagedTerminal
	releasedTerms map[acp1.TerminalID]acpTerminalSnapshot
	releasedOrder []acp1.TerminalID
}

// Daemon bridge registry helpers.

func (d *Daemon) acpBridge(id string) *acpBridge {
	d.acpMu.Lock()
	defer d.acpMu.Unlock()
	return d.acpBridges[id]
}

func (d *Daemon) setACPBridge(id string, b *acpBridge) {
	d.acpMu.Lock()
	if d.acpBridges == nil {
		d.acpBridges = map[string]*acpBridge{}
	}
	d.acpBridges[id] = b
	d.acpMu.Unlock()
}

func (d *Daemon) removeACPBridge(id string, match *acpBridge) {
	d.acpMu.Lock()
	if cur, ok := d.acpBridges[id]; ok && (match == nil || cur == match) {
		delete(d.acpBridges, id)
	}
	d.acpMu.Unlock()
}

func (d *Daemon) closeAllACPBridges() {
	d.stopACPBridges(false)
}

func (d *Daemon) detachAllACPBridges() { d.stopACPBridges(true) }

func (d *Daemon) stopACPBridges(detach bool) {
	d.acpMu.Lock()
	bridges := make([]*acpBridge, 0, len(d.acpBridges))
	for id, b := range d.acpBridges {
		bridges = append(bridges, b)
		delete(d.acpBridges, id)
	}
	d.acpMu.Unlock()
	var wg sync.WaitGroup
	for _, b := range bridges {
		wg.Add(1)
		go func(br *acpBridge) {
			defer wg.Done()
			if detach {
				if err := br.Detach(); err != nil {
					d.log.Warn("detach ACP bridge", "session", br.sessionID, "err", err)
				}
			} else {
				_ = br.Close()
			}
		}(b)
	}
	wg.Wait()
}

func (d *Daemon) acpSessionResumable(id string) bool {
	b := d.acpBridge(id)
	return b != nil && b.canResume()
}

// startACPBridge spawns and initializes an ACP child process (v2 with
// automatic fallback to v1), starts or resumes an ACP session, and opens the
// daemon-owned JSONL transcript writer. When sess is non-nil it is bound
// before spawning so early notifications and unexpected exits are never lost.
// Requires a validated CheckedLaunch (Invariant I9).
func (d *Daemon) startACPBridge(
	ctx context.Context,
	sess *session.Session,
	run *sessionstore.Run,
	sessionID string,
	cl CheckedLaunch,
	mcpServers []agent.Server,
	conversationID, transcriptPath, resumeACPSessionID string,
	requireResume bool,
) (*acpBridge, error) {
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

	b := d.newACPBridge(sess, sessionID, agentName, profile, project, extraDirs, launch, box, conversationID, transcriptPath)
	b.run = run
	b.coreMeta.Transport = acpMetaTransport(transport)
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

	ra, protoVer, err := b.spawnAndInitialize(bridgeCtx, verPref, allowFS, allowTerm)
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
	b.promoteBootstrapExec()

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
	if b.resumedFallback && transcriptPath != "" {
		if makoDir, cerr := d.configDir(); cerr == nil && makoDir != "" {
			conversationID = conversationUUID()
			transcriptPath = acp.LogPath(makoDir, conversationID)
			b.conversationID = conversationID
			b.transcriptPath = transcriptPath
			if sess != nil {
				sess.SetConversation(conversationID, transcriptPath)
			}
		}
	}
	if b.run != nil {
		acpID := b.acpSessionID.Load()
		_, _ = d.storeSessions().RunBindConversation(b.run, sessionstore.ConversationUpdate{
			ConversationID: &conversationID,
			TranscriptPath: &transcriptPath,
			ACPSessionID:   &acpID,
		})
	}

	// Open Mako-owned JSONL transcript and publish atomically.
	writer, err := acp.OpenWriter(transcriptPath, conversationID, b.acpSessionID.Load(), project, agentName, protoVer)
	if err != nil {
		_ = b.Close()
		return nil, fmt.Errorf("acp transcript: %w", err)
	}
	b.logWriter.Store(writer)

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

func (d *Daemon) newACPBridge(sess *session.Session, sessionID, agentName, profile, project string, extraDirs []string, launch agentspec.Launch, box *sandbox.Spec, conversationID, transcriptPath string) *acpBridge {
	parentCtx := d.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if d.coreBinary != "" {
		parentCtx = context.WithoutCancel(parentCtx)
	}
	bridgeCtx, bridgeCancel := context.WithCancel(parentCtx)

	roots := sandboxRoots(project, extraDirs)
	var hooksPaths []string
	if launch.ACP != nil && launch.ACP.AllowFS {
		hooksPaths = discoverGitHooksPaths(roots)
	}

	return &acpBridge{
		checkpointWake: make(chan struct{}, 1),
		d:              d,
		sessionID:      sessionID,
		agentName:      agentName,
		profile:        profile,
		project:        project,
		extraDirs:      slices.Clone(extraDirs),
		roots:          roots,
		hooksPaths:     hooksPaths,
		launch:         launch,
		box:            box,
		conversationID: conversationID,
		transcriptPath: transcriptPath,
		stderr:         newACPStderrTail(acpMaxStderrTailSize, nil),
		ctx:            bridgeCtx,
		cancel:         bridgeCancel,
		procExited:     make(chan struct{}),
		sess:           sess,
		userMode:       strings.TrimSpace(launch.Permission),
		tools:          map[string]*acpToolState{},
		v2Terms:        map[string]*strings.Builder{},
		v2TermCodes:    map[string]*int32{},
		v1Queue:        make(chan acpQueuedPrompt, 32),
	}

}

func acpAuthMethod(s *agentspec.ACPSettings) string {
	if s == nil {
		return ""
	}
	return s.AuthMethod
}

func (b *acpBridge) policyConfigDir() (string, error) {
	if b.d.dir != "" {
		return b.d.dir, nil
	}
	return b.d.configDir()
}

func (b *acpBridge) appendRecord(rec acp.Record) {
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
			b.d.log.Warn("acp transcript append failed", "session", b.sessionID, "type", rec.Type, "err", err)
		}
	}
}

// spawnAndInitialize starts the agent's command, or dials its endpoint when
// it is an endpoint-only agent (no command), and negotiates the protocol.
// Interactive sessions, one-shot runs and catalog probes all connect here.
func (b *acpBridge) spawnAndInitialize(ctx context.Context, verPref string, allowFS, allowTerm bool) (*router.Agent, string, error) {
	if !b.launch.Launchable() {
		return nil, "", fmt.Errorf("acp agent %q has an empty command", b.agentName)
	}
	argv := slices.Clone(b.launch.Command)
	switch {
	case len(argv) == 0 && b.box != nil:
		// Fail closed: there is no process of an endpoint to confine.
		return nil, "", fmt.Errorf("acp agent %q: %w", b.agentName, agentspec.ErrSandboxEndpoint)
	case b.box != nil:
		wrapped, err := b.d.workspaceSandbox().Command(*b.box, argv)
		if err != nil {
			return nil, "", fmt.Errorf("acp sandbox: %w", err)
		}
		argv = wrapped
	}
	childEnv := agent.BuildChildEnv(os.Environ(), b.launch.Env)

	var spawnedCmds []*exec.Cmd
	var cmdMu sync.Mutex
	newCmd := func() *exec.Cmd {
		// D2: Rotate *Exec with ScopeProbe on every direct child process attempt
		// so rejected negotiation probes and the fallback child never share a generation.
		_, _ = b.beginProbeExec("")
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Dir = b.project
		cmd.Env = childEnv
		cmd.Stderr = b.stderr
		prepareACPCommand(cmd)
		cmdMu.Lock()
		// Clean up any previous probe attempt's process group before starting the next.
		for _, prev := range spawnedCmds {
			if prev.Process != nil {
				killACPProcessGroup(prev.Process.Pid, nil, 0)
			}
		}
		spawnedCmds = append(spawnedCmds, cmd)
		cmdMu.Unlock()
		return cmd
	}

	v1Init := b.buildV1InitRequest(allowFS, allowTerm)
	v2Init := b.buildV2InitRequest()
	cacheKey := ""
	if verPref == agentspec.ACPVersionAuto && len(b.launch.Command) > 0 {
		cacheKey = acpBinaryCacheKey(b.launch.Command)
	}

	newV1 := func(_ *acp1.ClientSideConnection) acp1.Client { return b.v1Client(allowFS, allowTerm) }
	spawnWith := func(mode string) (*router.Agent, error) {
		conn := router.NewClient()
		switch mode {
		case agentspec.ACPVersion1:
			conn = conn.WithV1(newV1, v1Init)
		case agentspec.ACPVersion2:
			conn = conn.WithV2(b.newV2Client, v2Init)
		default:
			conn = conn.WithV2(b.newV2Client, v2Init).WithV1(newV1, v1Init)
		}
		// An endpoint-only agent is dialed (startTransport), with or
		// without a core: there is no process for one to own. A session of
		// one needs a core all the same (Daemon.checkLaunch).
		if b.d.coreBinary != "" || len(argv) == 0 {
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
			}
			return ra, err
		}
		return conn.Spawn(ctx, newCmd, acpgo.WithShutdownTimeout(acpCloseGrace))
	}

	mode := verPref
	usedCache := false
	if cacheKey != "" {
		if cached, ok := acpVersionCache.Load(cacheKey); ok {
			mode = cached.(string)
			usedCache = true
		}
	}

	ra, err := spawnWith(mode)
	if err != nil && usedCache {
		// Cached version failed (e.g. wrapper target changed); invalidate and fall back to full negotiation.
		acpVersionCache.Delete(cacheKey)
		ra, err = spawnWith(agentspec.ACPVersionAuto)
	}
	if err != nil {
		b.endCurrentExec(err)
		cmdMu.Lock()
		for _, c := range spawnedCmds {
			if c.Process != nil {
				killACPProcessGroup(c.Process.Pid, nil, 0)
			}
		}
		cmdMu.Unlock()
		if diag := b.stderr.String(); diag != "" {
			diag = truncateUTF8Tail(diag, 512)
			return nil, "", fmt.Errorf("acp %s initialize failed: %w: %s", b.agentName, err, diag)
		}
		return nil, "", fmt.Errorf("acp %s initialize failed: %w", b.agentName, err)
	}

	// Capture active PID from the last spawned command.
	cmdMu.Lock()
	if n := len(spawnedCmds); n > 0 && spawnedCmds[n-1].Process != nil {
		b.procMu.Lock()
		b.activePID = spawnedCmds[n-1].Process.Pid
		b.procMu.Unlock()
	}
	cmdMu.Unlock()

	protoVer := "v1"
	if ra.V2 != nil {
		protoVer = "v2"
	}
	if cacheKey != "" {
		acpVersionCache.Store(cacheKey, protoVer)
	}
	return ra, protoVer, nil
}

func (b *acpBridge) newV1Client(_ *acp1.ClientSideConnection) acp1.Client {
	return b.v1Client(b.launch.ACP != nil && b.launch.ACP.AllowFS, b.launch.ACP != nil && b.launch.ACP.AllowTerminal)
}
func (b *acpBridge) v1Client(allowFS, allowTerm bool) acp1.Client {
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
func (b *acpBridge) newV2Client(_ *acp2.ClientSideConnection) acp2.Client {
	return &acpV2Client{bridge: b}
}

func (b *acpBridge) buildV1InitRequest(allowFS, allowTerm bool) *acp1.InitializeRequest {
	caps := &acp1.ClientCapabilities{
		Session: &acp1.ClientSessionCapabilities{
			Compaction:        &acp1.CompactionCapabilities{},
			Notices:           &acp1.NoticeCapabilities{},
			PromptSuggestions: &acp1.PromptSuggestionsCapabilities{},
		},
		Subagents: &acp1.SubagentCapabilities{},
		Plan:      &acp1.PlanCapabilities{},
	}
	if allowFS {
		t := true
		caps.FS = &acp1.FileSystemCapabilities{
			ReadTextFile:  &t,
			WriteTextFile: &t,
		}
	}
	if allowTerm {
		t := true
		caps.Terminal = &t
	}
	return &acp1.InitializeRequest{
		ProtocolVersion:    acp1.ProtocolVersion,
		ClientCapabilities: caps,
		ClientInfo: &acp1.Implementation{
			Name:    "mako",
			Version: cmp.Or(config.Version, "dev"),
		},
	}
}

func (b *acpBridge) buildV2InitRequest() *acp2.InitializeRequest {
	return &acp2.InitializeRequest{
		ProtocolVersion: acp2.ProtocolVersion,
		Info: acp2.Implementation{
			Name:    "mako",
			Version: cmp.Or(config.Version, "dev"),
		},
		Capabilities: &acp2.ClientCapabilities{
			Session: &acp2.ClientSessionCapabilities{
				PromptSuggestions: &acp2.PromptSuggestionsCapabilities{},
			},
		},
	}
}

func (b *acpBridge) authenticate(ctx context.Context, methodID string) error {
	if b.agent.V2 != nil {
		if len(b.agent.V2Init.AuthMethods) == 0 {
			return nil
		}
		_, err := b.agent.V2.Login(ctx, &acp2.LoginAuthRequest{
			MethodID: acp2.AuthMethodID(methodID),
		})
		return err
	}
	if len(b.agent.V1Init.AuthMethods) == 0 {
		return nil
	}
	_, err := b.agent.V1.Authenticate(ctx, &acp1.AuthenticateRequest{
		MethodID: acp1.AuthMethodID(methodID),
	})
	return err
}

func (b *acpBridge) openOrResumeSession(ctx context.Context, servers []agent.Server, resumeID string, requireResume bool) error {
	if b.agent.V2 != nil {
		return b.openOrResumeV2(ctx, servers, resumeID, requireResume)
	}
	return b.openOrResumeV1(ctx, servers, resumeID, requireResume)
}

func (b *acpBridge) openOrResumeV1(ctx context.Context, servers []agent.Server, resumeID string, requireResume bool) error {
	caps := b.agent.V1Init.GetAgentCapabilities()
	sessCaps := caps.GetSessionCapabilities()
	canResume := sessCaps.GetResume() != nil
	canLoad := caps.GetLoadSession()
	b.cfgMu.Lock()
	b.supportsRes = canResume || canLoad
	b.supportsFork = sessCaps.GetFork() != nil
	b.supportsCls = sessCaps.GetClose() != nil
	b.supportsDel = sessCaps.GetDelete() != nil
	b.cfgMu.Unlock()

	var addDirs []string
	if sessCaps.GetAdditionalDirectories() != nil && len(b.extraDirs) > 0 {
		addDirs = slices.Clone(b.extraDirs)
	}
	mcpList := buildV1MCPServers(servers, caps.GetMCPCapabilities())

	if resumeID != "" {
		if canResume || canLoad {
			// The session's history is replayed before the reply.
			prev := b.acpSessionID.Load()
			b.acpSessionID.Store(resumeID)
			b.replaying.Store(true)
			var (
				modes *acp1.SessionModeState
				opts  []acp1.SessionConfigOption
				err   error
			)
			if canResume && !(canLoad && b.coreMeta.AgentSessionID != "") {
				var resp *acp1.ResumeSessionResponse
				resp, err = b.agent.V1.ResumeSession(ctx, &acp1.ResumeSessionRequest{
					SessionID:             acp1.SessionID(resumeID),
					Cwd:                   b.project,
					AdditionalDirectories: addDirs,
					MCPServers:            mcpList,
				})
				if err == nil && resp != nil {
					modes = resp.Modes
					opts = resp.ConfigOptions
				}
			} else {
				var resp *acp1.LoadSessionResponse
				resp, err = b.agent.V1.LoadSession(ctx, &acp1.LoadSessionRequest{
					SessionID:             acp1.SessionID(resumeID),
					Cwd:                   b.project,
					AdditionalDirectories: addDirs,
					MCPServers:            mcpList,
				})
				if err == nil && resp != nil {
					modes = resp.Modes
					opts = resp.ConfigOptions
				}
			}
			b.replaying.Store(false)
			if err == nil {
				b.v1Sess = b.agent.V1.Session(acp1.SessionID(resumeID))
				b.applyV1Modes(modes)
				b.applyV1ConfigOptions(opts)
				return nil
			}
			b.acpSessionID.Store(prev)
			if requireResume {
				return fmt.Errorf("acp v1 resume session %q: %w", resumeID, err)
			}
			b.d.log.Warn("acp v1 resume failed; starting fresh session", "agent", b.agentName, "acp_session", resumeID, "err", err)
		} else if requireResume {
			return fmt.Errorf("acp v1 agent %q does not support session/resume or session/load", b.agentName)
		}
		b.resumedFallback = true
	}

	// Whatever the new session says before session/new answers is its.
	b.acpSessionID.Store("")
	resp, err := b.agent.V1.NewSession(ctx, &acp1.NewSessionRequest{
		Cwd:                   b.project,
		AdditionalDirectories: addDirs,
		MCPServers:            mcpList,
	})
	if err != nil {
		return fmt.Errorf("acp v1 session/new: %w", err)
	}
	b.acpSessionID.Store(string(resp.SessionID))
	b.v1Sess = b.agent.V1.Session(resp.SessionID)
	b.applyV1Modes(resp.Modes)
	b.applyV1ConfigOptions(resp.ConfigOptions)
	return nil
}

func (b *acpBridge) openOrResumeV2(ctx context.Context, servers []agent.Server, resumeID string, requireResume bool) error {
	caps := b.agent.V2Init.GetCapabilities()
	sessCaps := caps.GetSession()
	// In ACP v2, session/resume and session/close are baseline whenever capabilities.session != nil.
	hasSession := sessCaps != nil
	b.cfgMu.Lock()
	b.supportsRes = hasSession
	b.supportsFork = sessCaps.GetFork() != nil
	b.supportsCls = hasSession
	b.supportsDel = sessCaps.GetDelete() != nil
	b.cfgMu.Unlock()

	var addDirs []acp2.AbsolutePath
	if sessCaps.GetAdditionalDirectories() != nil && len(b.extraDirs) > 0 {
		for _, dir := range b.extraDirs {
			if filepath.IsAbs(dir) {
				addDirs = append(addDirs, acp2.AbsolutePath(dir))
			}
		}
	}
	mcpList := buildV2MCPServers(servers, sessCaps.GetMCP())

	// NOTE: Do NOT call b.agent.V2.Session(id) for interactive bridges because
	// ClientSession registers an unbounded internal update queue that would
	// grow indefinitely when updates are handled via acpV2Client.SessionUpdate.
	if resumeID != "" {
		if hasSession {
			// The session's history is replayed before the reply.
			prev := b.acpSessionID.Load()
			b.acpSessionID.Store(resumeID)
			b.replaying.Store(true)
			resp, err := b.agent.V2.ResumeSession(ctx, &acp2.ResumeSessionRequest{
				SessionID:             acp2.SessionID(resumeID),
				Cwd:                   acp2.AbsolutePath(b.project),
				AdditionalDirectories: addDirs,
				MCPServers:            mcpList,
			})
			b.replaying.Store(false)
			if err == nil {
				if resp != nil {
					b.applyV2ConfigOptions(resp.ConfigOptions)
					b.applyV2Commands(resp.AvailableCommands)
				}
				return nil
			}
			b.acpSessionID.Store(prev)
			if requireResume {
				return fmt.Errorf("acp v2 resume session %q: %w", resumeID, err)
			}
			b.d.log.Warn("acp v2 resume failed; starting fresh session", "agent", b.agentName, "acp_session", resumeID, "err", err)
		} else if requireResume {
			return fmt.Errorf("acp v2 agent %q does not support session/resume", b.agentName)
		}
		b.resumedFallback = true
	}

	// Whatever the new session says before session/new answers is its.
	b.acpSessionID.Store("")
	resp, err := b.agent.V2.NewSession(ctx, &acp2.NewSessionRequest{
		Cwd:                   acp2.AbsolutePath(b.project),
		AdditionalDirectories: addDirs,
		MCPServers:            mcpList,
	})
	if err != nil {
		return fmt.Errorf("acp v2 session/new: %w", err)
	}
	b.acpSessionID.Store(string(resp.SessionID))
	b.applyV2ConfigOptions(resp.ConfigOptions)
	b.applyV2Commands(resp.AvailableCommands)
	return nil
}

func buildV1MCPServers(servers []agent.Server, caps *acp1.MCPCapabilities) []acp1.MCPServer {
	if len(servers) == 0 {
		return nil
	}
	allowHTTP := caps.GetHTTP()
	out := make([]acp1.MCPServer, 0, len(servers))
	seen := map[string]bool{}
	for _, srv := range servers {
		if srv.ID == "" || seen[srv.ID] {
			continue
		}
		seen[srv.ID] = true
		if srv.Command != "" {
			cmdPath := srv.Command
			if !filepath.IsAbs(cmdPath) {
				if resolved, err := exec.LookPath(cmdPath); err == nil {
					cmdPath = resolved
				}
			}
			env := make([]acp1.EnvVariable, 0, len(srv.Env))
			for _, k := range slices.Sorted(maps.Keys(srv.Env)) {
				env = append(env, acp1.EnvVariable{Name: k, Value: srv.Env[k]})
			}
			out = append(out, acp1.NewMCPServer(acp1.MCPServerStdio{
				Name:    srv.ID,
				Command: cmdPath,
				Args:    srv.ArgList(),
				Env:     env,
			}))
		} else if srv.URL != "" && allowHTTP {
			var headers []acp1.HTTPHeader
			if srv.BearerToken != "" {
				headers = append(headers, acp1.HTTPHeader{Name: "Authorization", Value: "Bearer " + srv.BearerToken})
			}
			out = append(out, acp1.NewMCPServer(acp1.MCPServerHTTP{
				Name:    srv.ID,
				URL:     srv.URL,
				Headers: headers,
			}))
		}
	}
	return out
}

func buildV2MCPServers(servers []agent.Server, caps *acp2.MCPCapabilities) []acp2.MCPServer {
	if len(servers) == 0 || caps == nil {
		return nil
	}
	allowStdio := caps.GetStdio() != nil
	allowHTTP := caps.GetHTTP() != nil
	out := make([]acp2.MCPServer, 0, len(servers))
	seen := map[string]bool{}
	for _, srv := range servers {
		if srv.ID == "" || seen[srv.ID] {
			continue
		}
		seen[srv.ID] = true
		if srv.Command != "" && allowStdio {
			cmdPath := srv.Command
			if !filepath.IsAbs(cmdPath) {
				if resolved, err := exec.LookPath(cmdPath); err == nil {
					cmdPath = resolved
				}
			}
			if !filepath.IsAbs(cmdPath) {
				continue // ACP v2 rejects relative stdio commands with -32602
			}
			env := make([]acp2.EnvVariable, 0, len(srv.Env))
			for _, k := range slices.Sorted(maps.Keys(srv.Env)) {
				env = append(env, acp2.EnvVariable{Name: k, Value: srv.Env[k]})
			}
			out = append(out, acp2.NewMCPServer(acp2.MCPServerStdio{
				Name:    srv.ID,
				Command: acp2.AbsolutePath(cmdPath),
				Args:    srv.ArgList(),
				Env:     env,
			}))
		} else if srv.URL != "" && allowHTTP {
			var headers []acp2.HTTPHeader
			if srv.BearerToken != "" {
				headers = append(headers, acp2.HTTPHeader{Name: "Authorization", Value: "Bearer " + srv.BearerToken})
			}
			out = append(out, acp2.NewMCPServer(acp2.MCPServerHTTP{
				Name:    srv.ID,
				URL:     srv.URL,
				Headers: headers,
			}))
		}
	}
	return out
}

// attach binds the live session.Session to the bridge and pushes discovered
// dynamic controls (models/modes/efforts) without performing blocking RPCs.
func (b *acpBridge) attach(s *session.Session) {
	b.sessMu.Lock()
	b.sess = s
	alreadyExited := b.hasExited
	code := b.exitedCode
	b.sessMu.Unlock()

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
	if b.d != nil {
		b.d.refreshSessionDynamicCaps(s)
	}
}

func (b *acpBridge) requireStartupModel(ctx context.Context, model string) error {
	current := func() string {
		b.cfgMu.RLock()
		defer b.cfgMu.RUnlock()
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
func (b *acpBridge) applyStartupConfig(ctx context.Context, model string) {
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
		b.d.log.Debug("acp startup configure skipped", "session", b.sessionID, "err", err)
	}
}

func (b *acpBridge) session() *session.Session {
	b.sessMu.Lock()
	defer b.sessMu.Unlock()
	return b.sess
}

func (b *acpBridge) nextSeq() int64 {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	now := time.Now().UnixNano()
	if now <= b.seq {
		now = b.seq + 1
	}
	b.seq = now
	return now
}

func (b *acpBridge) beginProbeExec(coreID string) (*sessionstore.Exec, error) {
	if b.run == nil || b.d == nil {
		return nil, nil
	}
	exec, err := b.d.storeSessions().BeginExec(b.run, sessionstore.ScopeProbe, coreID, b.d.execOriginForRun(b.run))
	if err != nil {
		return nil, err
	}
	b.procMu.Lock()
	b.exec = exec
	b.procMu.Unlock()
	return exec, nil
}

func (b *acpBridge) endCurrentExec(cause error) {
	if b.d == nil {
		return
	}
	b.procMu.Lock()
	exec := b.exec
	b.exec = nil
	b.procMu.Unlock()
	if exec != nil {
		b.d.storeSessions().EndExec(exec, cause)
	} else if b.run != nil {
		b.d.storeSessions().EndRunExec(b.run, cause)
	}
}

func (b *acpBridge) promoteBootstrapExec() {
	b.procMu.Lock()
	exec := b.exec
	b.procMu.Unlock()
	if exec != nil {
		exec.PromoteScope(sessionstore.ScopeBootstrap)
		if b.d != nil {
			b.d.bindSessionTokensToExec(b.sessionID, exec.Ref())
		}
	}
}

func (b *acpBridge) watchProcess() {
	err := b.agent.Wait()
	close(b.procExited)
	if b.detached.Load() {
		return
	}
	// D3: Retire *Exec immediately on process exit observation before output
	// flush or ExitHeadless / plugin listeners.
	b.endCurrentExec(sessionstore.ErrExecEnded)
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
	b.d.live.clear(b.sessionID)
	b.sessMu.Lock()
	b.hasExited = true
	b.exitedCode = code
	s := b.sess
	b.sessMu.Unlock()
	if s != nil {
		if b.d != nil {
			b.d.refreshSessionDynamicCaps(s)
		}
		s.ExitHeadless(code)
	}
	go func() { _ = b.Close() }()
}

func (b *acpBridge) killTrackedProcess() {
	b.procMu.Lock()
	pid := b.activePID
	b.procMu.Unlock()
	if pid <= 0 {
		return
	}
	var exited <-chan struct{}
	grace := time.Duration(0)
	if b.watchStarted.Load() {
		select {
		case <-b.procExited:
			// Process was already reaped by Wait(); never signal a potentially reused PID.
			return
		default:
		}
		exited = b.procExited
		grace = acpCloseGrace
	}
	killACPProcessGroup(pid, exited, grace)
}

// deleteEphemeralSession removes a temporary probe or one-shot ACP session from
// the agent's persisted session store when session/delete is advertised.
func (b *acpBridge) deleteEphemeralSession() {
	id := b.acpSessionID.Load()
	if b.agent == nil || id == "" {
		return
	}
	b.cfgMu.RLock()
	supportsDel := b.supportsDel
	b.cfgMu.RUnlock()
	if !supportsDel {
		return
	}
	delCtx, cancel := context.WithTimeout(context.Background(), acpCloseGrace)
	defer cancel()
	if b.agent.V2 != nil {
		_, _ = b.agent.V2.DeleteSession(delCtx, &acp2.DeleteSessionRequest{
			SessionID: acp2.SessionID(id),
		})
		b.acpSessionID.Store("")
	} else if b.agent.V1 != nil {
		_, _ = b.agent.V1.DeleteSession(delCtx, &acp1.DeleteSessionRequest{
			SessionID: acp1.SessionID(id),
		})
		b.acpSessionID.Store("")
	}
}

// Close gracefully closes the ACP session/connection, terminates the entire
// process group (so no grandchildren leak), kills any opt-in v1 terminals,
// and closes the JSONL transcript writer. Safe to call multiple times.
func (b *acpBridge) Close() error {
	b.closeOnce.Do(func() {
		b.endCurrentExec(sessionstore.ErrExecEnded)
		b.termsMu.Lock()
		b.closed = true
		b.termsMu.Unlock()

		b.d.approvals.cancelSession(b.sessionID)
		b.d.secretAsks.abortSession(b.sessionID)
		b.closeAllTerminals()

		// Best-effort protocol session/close BEFORE cancelling bridgeCtx so
		// the agent actually receives session/close over the live connection.
		b.cfgMu.RLock()
		supportsCls := b.supportsCls
		b.cfgMu.RUnlock()
		if supportsCls && b.agent != nil && b.acpSessionID.Load() != "" {
			closeCtx, cancel := context.WithTimeout(context.Background(), acpCloseGrace)
			if b.agent.V2 != nil {
				_, _ = b.agent.V2.CloseSession(closeCtx, &acp2.CloseSessionRequest{
					SessionID: acp2.SessionID(b.acpSessionID.Load()),
				})
			} else if b.v1Sess != nil {
				_ = b.v1Sess.Close(closeCtx)
			}
			cancel()
		}

		b.cancel()
		if s := b.session(); s != nil && b.d != nil {
			b.d.refreshSessionDynamicCaps(s)
		}
		if b.agent != nil {
			_ = b.agent.Close()
		}
		if b.execCore != nil {
			_ = b.execCore.Close(acpCloseGrace)
		}
		b.killTrackedProcess()
		if b.stdio != nil && b.runID != "" {
			b.applyMu.Lock()
			b.checkpointReady.Store(false)
			if path, err := b.spillPath(); err == nil {
				_ = os.Remove(path)
			}
			b.applyMu.Unlock()
		}

		b.flushOpenMessage()
		if w := b.logWriter.Swap(nil); w != nil {
			_ = w.Close()
		}
	})
	return nil
}

func (b *acpBridge) canResume() bool {
	b.cfgMu.RLock()
	defer b.cfgMu.RUnlock()
	return b.supportsRes && b.acpSessionID.Load() != ""
}

func (b *acpBridge) canFork() bool {
	if b == nil || (b.ctx != nil && b.ctx.Err() != nil) {
		return false
	}
	b.sessMu.Lock()
	exited := b.hasExited
	b.sessMu.Unlock()
	if exited {
		return false
	}
	b.cfgMu.RLock()
	defer b.cfgMu.RUnlock()
	return b.supportsFork && b.supportsRes && b.acpSessionID.Load() != ""
}

func (b *acpBridge) forkSession(ctx context.Context) (string, error) {
	if !b.canFork() {
		return "", fmt.Errorf("agent %q does not support ACP session/fork + session/resume", b.agentName)
	}
	b.cfgMu.RLock()
	supportsCls := b.supportsCls
	b.cfgMu.RUnlock()
	if b.agent.V2 != nil {
		resp, err := b.agent.V2.ForkSession(ctx, &acp2.ForkSessionRequest{
			SessionID: acp2.SessionID(b.acpSessionID.Load()),
			Cwd:       acp2.AbsolutePath(b.project),
		})
		if err != nil {
			return "", err
		}
		if supportsCls && resp.SessionID != "" {
			closeCtx, cancel := context.WithTimeout(ctx, acpCloseGrace)
			_, _ = b.agent.V2.CloseSession(closeCtx, &acp2.CloseSessionRequest{SessionID: resp.SessionID})
			cancel()
		}
		return string(resp.SessionID), nil
	}
	resp, err := b.agent.V1.ForkSession(ctx, &acp1.ForkSessionRequest{
		SessionID: acp1.SessionID(b.acpSessionID.Load()),
		Cwd:       b.project,
	})
	if err != nil {
		return "", err
	}
	if supportsCls && resp.SessionID != "" {
		closeCtx, cancel := context.WithTimeout(ctx, acpCloseGrace)
		_, _ = b.agent.V1.CloseSession(closeCtx, &acp1.CloseSessionRequest{SessionID: resp.SessionID})
		cancel()
	}
	return string(resp.SessionID), nil
}

// startTransport is invoked once per protocol probe. router closes the previous
// transport synchronously before asking for another child.
func (b *acpBridge) startTransport(ctx context.Context, argv, env []string) (detachableTransport, error) {
	meta := b.coreMeta
	if meta.Transport == "" {
		transport, err := b.launch.ACP.EffectiveTransport()
		if err != nil {
			return nil, err
		}
		meta.Transport = acpMetaTransport(transport)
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
		probeExec, err := b.beginProbeExec("")
		if err != nil {
			return nil, err
		}
		t, err := dialACPEndpoint(ctx, meta)
		if err != nil {
			b.d.storeSessions().EndExec(probeExec, err)
			return nil, err
		}
		return t, nil
	}
	run, err := b.d.runDir()
	if err != nil {
		return nil, err
	}
	// Retire any prior probe's *Exec before write-ahead persisting the next RunID.
	b.endCurrentExec(sessionstore.ErrExecSuperseded)
	runID := newSessionID()
	if b.session() != nil && b.run != nil {
		rp := b.run.Persist()
		if rp.Phase != sessionstore.PhaseStarting {
			return nil, errors.New("missing ACP start intent")
		}
		if b.runID == "" && rp.Exec.RunID != "" {
			runID = rp.Exec.RunID
		} else {
			accepted, err := b.d.storeSessions().RunSetExec(b.run, func(ex *sessionstore.ExecState) {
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
	probeExec, err := b.beginProbeExec(runID)
	if err != nil {
		return nil, err
	}
	cfg := corewire.BootConfig{SessionID: b.sessionID, RunID: runID, Role: "acp", BuildHash: b.d.coreBuildHash, Argv: argv, Env: env, Dir: b.project, Scope: runID, ACP: &meta}
	b.runID = runID
	if meta.Transport == "stdio" {
		peer, m, err := core.SpawnStdio(ctx, b.d.coreBinary, run, cfg)
		if err != nil {
			b.d.storeSessions().EndExec(probeExec, err)
			return nil, err
		}
		if err := peer.Attach(0, false); err != nil {
			_ = peer.Close(acpCloseGrace)
			b.d.storeSessions().EndExec(probeExec, err)
			return nil, err
		}
		b.agentPID, b.stdio = m.AgentPID, peer
		return b.stdioTransport(peer), nil
	}
	cfg.Mode = corewire.ModeExec
	client, m, err := core.Spawn(ctx, b.d.coreBinary, run, cfg)
	if err != nil {
		b.d.storeSessions().EndExec(probeExec, err)
		return nil, err
	}
	b.execCore, b.agentPID = client, m.AgentPID
	// Each auto probe may bind a different ephemeral port.
	if b.launch.ACP != nil {
		b.coreMeta.Endpoint = b.launch.ACP.Endpoint
	}
	if err := b.attachExec(ctx, client); err != nil {
		_ = client.Close(acpCloseGrace)
		b.d.storeSessions().EndExec(probeExec, err)
		return nil, err
	}
	t, err := dialLocalACPEndpoint(ctx, &b.coreMeta, client)
	if err != nil {
		b.d.storeSessions().EndExec(probeExec, err)
		return nil, err
	}
	return t, nil
}

func (b *acpBridge) attachExec(ctx context.Context, client *core.Client) error {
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
						if addr := advertisedACPEndpoint(line, meta.Transport, configured); addr != "" {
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
func (b *acpBridge) publishACPMetadata(ctx context.Context) error {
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
	run, err := b.d.runDir()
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

// Apply interactive notifications in wire order on the transport reader.
// Reverse calls and replies still go through the SDK's concurrent dispatcher.
// One-shot callers also need the SDK's own turn update stream.
func (b *acpBridge) observeStdio(ev core.StdioEvent) (bool, error) {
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
			return false, err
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
		if b.protoVersion == "v1" {
			var n acp1.SessionNotification
			if err := jsonv2.Unmarshal(msg.Params, &n); err != nil {
				return false, err
			}
			if err := (&acpV1Client{bridge: b}).SessionUpdate(b.ctx, &n); err != nil {
				return false, err
			}
		} else {
			var n acp2.UpdateSessionNotification
			if err := jsonv2.Unmarshal(msg.Params, &n); err != nil {
				return false, err
			}
			if err := (&acpV2Client{bridge: b}).SessionUpdate(b.ctx, &n); err != nil {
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
					var failure acpgo.RequestError
					if err := json.Unmarshal(r.Error, &failure); err != nil {
						return false, err
					}
					b.handlePromptError(&failure)
					b.requestCheckpoint()
					break
				}
				b.flushOpenMessage()
				b.finishLiveStep()
				seq := b.nextSeq()
				b.d.turns.end(b.sessionID, seq)
				if s := b.session(); s != nil && s.ReportTurnEnd(seq) && b.box == nil {
					go b.d.turnDoneHooks(s)
				}
			} else if len(r.Error) > 0 && string(r.Error) != "null" {
				var failure acpgo.RequestError
				if err := json.Unmarshal(r.Error, &failure); err != nil {
					return false, err
				}
				b.handlePromptError(&failure)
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

func (b *acpBridge) requestCheckpoint() {
	if !b.checkpointReady.Load() {
		return
	}
	select {
	case b.checkpointWake <- struct{}{}:
	default:
	}
}

func (b *acpBridge) runCheckpoints() {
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
			b.d.log.Warn("send ACP checkpoint", "session", b.sessionID, "err", err)
		}
	}
}

func (b *acpBridge) finalCheckpoint() (corewire.ACPCheckpointPayload, error) {
	b.applyMu.Lock()
	defer b.applyMu.Unlock()
	return b.checkpointLocked()
}

func (b *acpBridge) checkpointLocked() (corewire.ACPCheckpointPayload, error) {
	p, err := b.buildACPCheckpoint(b.applied)
	if err != nil {
		return p, err
	}
	// The offset distinguishes already committed records from bridge state
	// that may still need flushing when a prompt finishes during an outage.
	fi, err := os.Stat(b.transcriptPath)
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

func (b *acpBridge) sendCheckpoint() error {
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
func (b *acpBridge) Detach() error {
	if b.transport == nil && b.d.coreBinary == "" {
		return b.Close()
	}
	var err error
	b.closeOnce.Do(func() {
		b.detached.Store(true)
		b.termsMu.Lock()
		b.closed = true
		b.termsMu.Unlock()
		if b.transport != nil {
			err = b.transport.Detach()
		}
		if b.execCore != nil {
			err = errors.Join(err, b.execCore.Detach())
		}
		b.cancel()
		if s := b.session(); s != nil && b.d != nil {
			b.d.refreshSessionDynamicCaps(s)
		}
		if b.agent != nil {
			_ = b.agent.Close()
		}
		b.closeAllTerminals()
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
func (b *acpBridge) spillPath() (string, error) {
	run, err := b.d.runDir()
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
	bridge *acpBridge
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

func (b *acpBridge) stdioTransport(c *core.StdioClient) *acpStdioTransport {
	return newACPStdioTransport(acpPromptPeer{c, b}, b.finalCheckpoint, b.observeStdio)
}

func acpMetaTransport(transport string) string {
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
func acpSpecTransport(meta string) string {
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
func advertisedACPEndpoint(line, transport string, configured *url.URL) string {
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

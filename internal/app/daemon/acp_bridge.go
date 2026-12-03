package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	"github.com/ironpark/acp-go/router"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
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

type acpQueuedPrompt struct {
	text               string
	resolveAttachments bool
}

// acpBridge owns a single Mako session's live ACP subprocess (v2 or v1),
// translates ACP session updates into Mako's liveHub, Session status/controls,
// and daemon-owned JSONL transcript, and enforces Mako policies & sandbox
// boundaries on permission requests and opt-in client callbacks.
type acpBridge struct {
	d              *Daemon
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
	acpSessionID string

	logWriter atomic.Pointer[acp.Writer]
	stderr    *acpStderrTail

	// Lifecycle & process group tracking.
	ctx          context.Context
	cancel       context.CancelFunc
	procMu       sync.Mutex
	activePID    int
	procExited   chan struct{}
	watchStarted atomic.Bool
	closeOnce    sync.Once
	closed       bool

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

	// Turn serialization, cancellation generation, and V1 turn queue.
	v2PromptMu sync.Mutex
	turnMu     sync.Mutex
	turnCancel context.CancelFunc
	cancelGen  uint64
	v1Queue    chan acpQueuedPrompt

	// Opt-in v1 client-hosted terminals (acp_fs.go).
	termsMu       sync.Mutex
	terms         map[acp1.TerminalID]*acpManagedTerminal
	releasedTerms map[acp1.TerminalID]acpTerminalSnapshot
	releasedOrder []acp1.TerminalID
	nextTerm      int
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
			_ = br.Close()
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
func (d *Daemon) startACPBridge(
	ctx context.Context,
	sess *session.Session,
	sessionID, agentName, profile, project string,
	extraDirs []string,
	launch agentspec.Launch,
	box *sandbox.Spec,
	mcpServers []agent.Server,
	conversationID, transcriptPath, resumeACPSessionID string,
) (*acpBridge, error) {
	if len(launch.Command) == 0 {
		return nil, fmt.Errorf("acp agent %q has an empty command", agentName)
	}
	verPref, err := launch.ACP.EffectiveVersion()
	if err != nil {
		return nil, err
	}

	parentCtx := d.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	bridgeCtx, bridgeCancel := context.WithCancel(parentCtx)

	roots := sandboxRoots(project, extraDirs)
	var hooksPaths []string
	if launch.ACP != nil && launch.ACP.AllowFS {
		hooksPaths = discoverGitHooksPaths(roots)
	}

	b := &acpBridge{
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
		tools:          map[string]*acpToolState{},
		v2Terms:        map[string]*strings.Builder{},
		v2TermCodes:    map[string]*int32{},
		v1Queue:        make(chan acpQueuedPrompt, 32),
	}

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
	b.agent = ra
	b.protoVersion = protoVer

	// Optional authentication if configured and advertised.
	if authMethod := strings.TrimSpace(acpAuthMethod(launch.ACP)); authMethod != "" {
		if err := b.authenticate(initCtx, authMethod); err != nil {
			stopInitGuard()
			_ = b.Close()
			return nil, fmt.Errorf("acp authenticate %q: %w", authMethod, err)
		}
	}

	// Open or resume the ACP session.
	requireResume, _ := ctx.Value(rewindStart{}).(bool)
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

	// Open Mako-owned JSONL transcript and publish atomically.
	writer, err := acp.OpenWriter(transcriptPath, conversationID, b.acpSessionID, project, agentName, protoVer)
	if err != nil {
		_ = b.Close()
		return nil, fmt.Errorf("acp transcript: %w", err)
	}
	b.logWriter.Store(writer)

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

func (b *acpBridge) policyConfigDir() (string, error) {
	if b.d.dir != "" {
		return b.d.dir, nil
	}
	return b.d.configDir()
}

func (b *acpBridge) appendRecord(rec acp.Record) {
	if w := b.logWriter.Load(); w != nil {
		if err := w.Append(rec); err != nil {
			b.d.log.Warn("acp transcript append failed", "session", b.sessionID, "type", rec.Type, "err", err)
		}
	}
}

func (b *acpBridge) spawnAndInitialize(ctx context.Context, verPref string, allowFS, allowTerm bool) (*router.Agent, string, error) {
	argv := slices.Clone(b.launch.Command)
	if b.box != nil {
		wrapped, err := sandbox.Command(*b.box, argv)
		if err != nil {
			return nil, "", fmt.Errorf("acp sandbox: %w", err)
		}
		argv = wrapped
	}
	childEnv := agent.BuildChildEnv(os.Environ(), b.launch.Env)

	var spawnedCmds []*exec.Cmd
	var cmdMu sync.Mutex
	newCmd := func() *exec.Cmd {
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
	newV1 := func(_ *acp1.ClientSideConnection) acp1.Client {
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
	newV2 := func(_ *acp2.ClientSideConnection) acp2.Client {
		return &acpV2Client{bridge: b}
	}

	cacheKey := ""
	if verPref == agentspec.ACPVersionAuto && len(b.launch.Command) > 0 {
		cacheKey = acpBinaryCacheKey(b.launch.Command)
	}

	spawnWith := func(mode string) (*router.Agent, error) {
		conn := router.NewClient()
		switch mode {
		case agentspec.ACPVersion1:
			conn = conn.WithV1(newV1, v1Init)
		case agentspec.ACPVersion2:
			conn = conn.WithV2(newV2, v2Init)
		default:
			conn = conn.WithV2(newV2, v2Init).WithV1(newV1, v1Init)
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
			b.replaying.Store(true)
			var (
				modes *acp1.SessionModeState
				opts  []acp1.SessionConfigOption
				err   error
			)
			if canResume {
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
				b.acpSessionID = resumeID
				b.v1Sess = b.agent.V1.Session(acp1.SessionID(resumeID))
				b.applyV1Modes(modes)
				b.applyV1ConfigOptions(opts)
				return nil
			}
			if requireResume {
				return fmt.Errorf("acp v1 resume forked session %q: %w", resumeID, err)
			}
			b.d.log.Warn("acp v1 resume failed; starting fresh session", "agent", b.agentName, "acp_session", resumeID, "err", err)
		} else if requireResume {
			return fmt.Errorf("acp v1 agent %q does not support session/resume or session/load", b.agentName)
		}
		b.resumedFallback = true
	}

	resp, err := b.agent.V1.NewSession(ctx, &acp1.NewSessionRequest{
		Cwd:                   b.project,
		AdditionalDirectories: addDirs,
		MCPServers:            mcpList,
	})
	if err != nil {
		return fmt.Errorf("acp v1 session/new: %w", err)
	}
	b.acpSessionID = string(resp.SessionID)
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
			b.replaying.Store(true)
			resp, err := b.agent.V2.ResumeSession(ctx, &acp2.ResumeSessionRequest{
				SessionID:             acp2.SessionID(resumeID),
				Cwd:                   acp2.AbsolutePath(b.project),
				AdditionalDirectories: addDirs,
				MCPServers:            mcpList,
			})
			b.replaying.Store(false)
			if err == nil {
				b.acpSessionID = resumeID
				if resp != nil {
					b.applyV2ConfigOptions(resp.ConfigOptions)
					b.applyV2Commands(resp.AvailableCommands)
				}
				return nil
			}
			if requireResume {
				return fmt.Errorf("acp v2 resume forked session %q: %w", resumeID, err)
			}
			b.d.log.Warn("acp v2 resume failed; starting fresh session", "agent", b.agentName, "acp_session", resumeID, "err", err)
		} else if requireResume {
			return fmt.Errorf("acp v2 agent %q does not support session/resume", b.agentName)
		}
		b.resumedFallback = true
	}

	resp, err := b.agent.V2.NewSession(ctx, &acp2.NewSessionRequest{
		Cwd:                   acp2.AbsolutePath(b.project),
		AdditionalDirectories: addDirs,
		MCPServers:            mcpList,
	})
	if err != nil {
		return fmt.Errorf("acp v2 session/new: %w", err)
	}
	b.acpSessionID = string(resp.SessionID)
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
	s.FeedVirtual([]byte(fmt.Sprintf("\x1b[2m[ACP %s · %s · session %s]\x1b[0m\r\n", b.protoVersion, b.agentName, b.acpSessionID)))
	b.syncSessionControls()
}

// applyStartupConfig sends any configured startup model, effort, or mode to
// the ACP agent. Must be called without holding d.sessionMu.
func (b *acpBridge) applyStartupConfig(ctx context.Context) {
	wantMode := ""
	if p := strings.TrimSpace(b.launch.Permission); p != "" && p != agentspec.PermissionYOLO && p != agentspec.PermissionDefault {
		wantMode = p
	}
	if wantMode == "" && b.launch.Model == "" && b.launch.Effort == "" {
		return
	}
	cfgCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := b.configureBestEffort(cfgCtx, wantMode, b.launch.Model, b.launch.Effort); err != nil {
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

func (b *acpBridge) watchProcess() {
	err := b.agent.Wait()
	close(b.procExited)
	code := int64(0)
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			code = int64(exitErr.ExitCode())
		} else {
			code = 1
		}
	}
	b.flushOpenMessage()
	b.d.live.clear(b.sessionID)
	b.sessMu.Lock()
	b.hasExited = true
	b.exitedCode = code
	s := b.sess
	b.sessMu.Unlock()
	if s != nil {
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
	if b.agent == nil || b.acpSessionID == "" {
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
			SessionID: acp2.SessionID(b.acpSessionID),
		})
		b.acpSessionID = ""
	} else if b.agent.V1 != nil {
		_, _ = b.agent.V1.DeleteSession(delCtx, &acp1.DeleteSessionRequest{
			SessionID: acp1.SessionID(b.acpSessionID),
		})
		b.acpSessionID = ""
	}
}

// Close gracefully closes the ACP session/connection, terminates the entire
// process group (so no grandchildren leak), kills any opt-in v1 terminals,
// and closes the JSONL transcript writer. Safe to call multiple times.
func (b *acpBridge) Close() error {
	b.closeOnce.Do(func() {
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
		if supportsCls && b.agent != nil && b.acpSessionID != "" {
			closeCtx, cancel := context.WithTimeout(context.Background(), acpCloseGrace)
			if b.agent.V2 != nil {
				_, _ = b.agent.V2.CloseSession(closeCtx, &acp2.CloseSessionRequest{
					SessionID: acp2.SessionID(b.acpSessionID),
				})
			} else if b.v1Sess != nil {
				_ = b.v1Sess.Close(closeCtx)
			}
			cancel()
		}

		b.cancel()
		if b.agent != nil {
			_ = b.agent.Close()
		}
		b.killTrackedProcess()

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
	return b.supportsRes && b.acpSessionID != ""
}

func (b *acpBridge) canFork() bool {
	b.cfgMu.RLock()
	defer b.cfgMu.RUnlock()
	return b.supportsFork && b.supportsRes && b.acpSessionID != ""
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
			SessionID: acp2.SessionID(b.acpSessionID),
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
		SessionID: acp1.SessionID(b.acpSessionID),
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

package daemon

import (
	"bufio"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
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
	"github.com/ironpark/mako/internal/agentspec"
	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/policy"
	"github.com/ironpark/mako/internal/protocol"
	"github.com/ironpark/mako/internal/sandbox"
	"github.com/ironpark/mako/internal/session"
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

type acpConfigChoice struct {
	configID string
	current  string
	values   []string
}

// acpBridge owns a single Mako session's live ACP subprocess (v2 or v1),
// translates ACP session updates into Mako's liveHub, Session status/controls,
// and daemon-owned JSONL transcript, and enforces Mako policies & sandbox
// boundaries on permission requests and opt-in client callbacks.
type acpBridge struct {
	d              *Daemon
	sessionID      string
	agentName      string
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
	textIdx      int32
	thoughtIdx   int32
	toolBlockIdx int32
	tools        map[string]*acpToolState
	v2Terms      map[string]*strings.Builder
	v2TermCodes  map[string]*int32
	commands     []*protocol.Command
	replaying    atomic.Bool

	// Dynamic config option / mode mappings.
	cfgMu        sync.RWMutex
	legacyModes  []string
	currentMode  string
	modeOpt      acpConfigChoice
	modelOpt     acpConfigChoice
	effortOpt    acpConfigChoice
	supportsFork bool
	supportsRes  bool
	supportsCls  bool

	// Sequential permission prompt guard so parallel RequestPermission calls
	// queue cleanly instead of superseding/cancelling one another.
	permMu sync.Mutex

	// V1 sequential turn queue & active turn cancellation.
	turnMu     sync.Mutex
	turnCancel context.CancelFunc
	v1Queue    chan string

	// Opt-in v1 client-hosted terminals (acp_fs.go).
	termsMu  sync.Mutex
	terms    map[acp1.TerminalID]*acpManagedTerminal
	nextTerm int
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
	for _, b := range bridges {
		_ = b.Close()
	}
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
	sessionID, agentName, project string,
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
		v1Queue:        make(chan string, 32),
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
	if err := b.openOrResumeSession(initCtx, mcpServers, resumeACPSessionID); err != nil {
		stopInitGuard()
		_ = b.Close()
		return nil, err
	}
	if !stopInitGuard() {
		_ = b.Close()
		return nil, cmp.Or(initCtx.Err(), context.Canceled)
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

func (b *acpBridge) openOrResumeSession(ctx context.Context, servers []agent.Server, resumeID string) error {
	if b.agent.V2 != nil {
		return b.openOrResumeV2(ctx, servers, resumeID)
	}
	return b.openOrResumeV1(ctx, servers, resumeID)
}

func (b *acpBridge) openOrResumeV1(ctx context.Context, servers []agent.Server, resumeID string) error {
	caps := b.agent.V1Init.GetAgentCapabilities()
	sessCaps := caps.GetSessionCapabilities()
	canResume := sessCaps.GetResume() != nil
	canLoad := caps.GetLoadSession()
	b.cfgMu.Lock()
	b.supportsRes = canResume || canLoad
	b.supportsFork = sessCaps.GetFork() != nil
	b.supportsCls = sessCaps.GetClose() != nil
	b.cfgMu.Unlock()

	var addDirs []string
	if sessCaps.GetAdditionalDirectories() != nil && len(b.extraDirs) > 0 {
		addDirs = slices.Clone(b.extraDirs)
	}
	mcpList := buildV1MCPServers(servers, caps.GetMCPCapabilities())

	if resumeID != "" && (canResume || canLoad) {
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
		b.d.log.Warn("acp v1 resume failed; starting fresh session", "agent", b.agentName, "acp_session", resumeID, "err", err)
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

func (b *acpBridge) openOrResumeV2(ctx context.Context, servers []agent.Server, resumeID string) error {
	caps := b.agent.V2Init.GetCapabilities()
	sessCaps := caps.GetSession()
	// In ACP v2, session/resume and session/close are baseline whenever capabilities.session != nil.
	hasSession := sessCaps != nil
	b.cfgMu.Lock()
	b.supportsRes = hasSession
	b.supportsFork = sessCaps.GetFork() != nil
	b.supportsCls = hasSession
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
	if resumeID != "" && hasSession {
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
		b.d.log.Warn("acp v2 resume failed; starting fresh session", "agent", b.agentName, "acp_session", resumeID, "err", err)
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
		exited = b.procExited
		grace = acpCloseGrace
	}
	killACPProcessGroup(pid, exited, grace)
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
	return b.supportsFork && b.acpSessionID != ""
}

func (b *acpBridge) forkSession(ctx context.Context) (string, error) {
	if !b.canFork() {
		return "", fmt.Errorf("agent %q does not support ACP session/fork", b.agentName)
	}
	if b.agent.V2 != nil {
		resp, err := b.agent.V2.ForkSession(ctx, &acp2.ForkSessionRequest{
			SessionID: acp2.SessionID(b.acpSessionID),
			Cwd:       acp2.AbsolutePath(b.project),
		})
		if err != nil {
			return "", err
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
	return string(resp.SessionID), nil
}

// Prompt dispatch & turn cancellation ----------------------------------------

func (b *acpBridge) sendPrompt(ctx context.Context, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if b.ctx.Err() != nil {
		return errors.New("acp session is closed")
	}

	if b.protoVersion == "v1" {
		// ACP v1 executes one turn at a time; enqueue FIRST before mutating
		// transcript/streaming buffers so queued prompts never corrupt an
		// in-flight turn's output or write phantom records on full queue.
		select {
		case b.v1Queue <- text:
			return nil
		case <-b.ctx.Done():
			return errors.New("acp session is closed")
		default:
			return errors.New("acp prompt queue is full")
		}
	}

	// ACP v2 accepts prompts asynchronously and reports turn completion via
	// state_update (running -> idle).
	b.beginTurnState(ctx, text)
	promptCtx, cancel := context.WithTimeout(b.ctx, acpInitTimeout)
	defer cancel()
	if _, err := b.agent.V2.Prompt(promptCtx, &acp2.PromptRequest{
		SessionID: acp2.SessionID(b.acpSessionID),
		Prompt:    []acp2.ContentBlock{acp2.TextBlock(text)},
	}); err != nil {
		b.handlePromptError(err)
		return err
	}
	return nil
}

func (b *acpBridge) beginTurnState(ctx context.Context, text string) {
	b.flushOpenMessage()

	s := b.session()
	seq := b.nextSeq()
	if s != nil {
		s.ReportStatus(protocol.AgentWorking, seq)
		s.ClearAuthErrorNow()
		s.FeedVirtual([]byte(fmt.Sprintf("\r\n\x1b[1;36m>\x1b[0m %s\r\n", text)))
		b.d.live.clearSuggestion(b.sessionID)
		b.d.checkpointTurn(ctx, s, seq, agent.Event{Prompt: text})
	}

	b.appendRecord(acp.Record{
		Type: "user",
		ID:   conversationUUID(),
		Text: text,
	})

	b.stateMu.Lock()
	b.stepNum++
	b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	b.textIdx = 0
	b.thoughtIdx = 1
	b.toolBlockIdx = 2
	b.curMsgID = ""
	b.curText.Reset()
	b.curThought.Reset()
	b.stateMu.Unlock()
}

func (b *acpBridge) runV1TurnQueue() {
	for {
		select {
		case <-b.ctx.Done():
			return
		case text := <-b.v1Queue:
			b.executeV1Turn(text)
		}
	}
}

func (b *acpBridge) executeV1Turn(text string) {
	b.beginTurnState(b.ctx, text)

	turnCtx, cancel := context.WithCancel(b.ctx)
	b.turnMu.Lock()
	b.turnCancel = cancel
	b.turnMu.Unlock()
	defer func() {
		cancel()
		b.turnMu.Lock()
		b.turnCancel = nil
		b.turnMu.Unlock()
	}()

	turn, err := b.v1Sess.Prompt(turnCtx, acp1.TextBlock(text))
	if err != nil {
		b.handlePromptError(err)
		return
	}
	resp, err := turn.Wait()
	b.flushOpenMessage()
	b.finishLiveStep()

	seq := b.nextSeq()
	b.d.turns.end(b.sessionID, seq)
	if err != nil {
		if errors.Is(err, context.Canceled) || turnCtx.Err() != nil {
			if s := b.session(); s != nil {
				s.ReportStatus(protocol.AgentIdle, seq)
			}
			return
		}
		b.handlePromptError(err)
		return
	}

	if resp != nil && resp.Usage != nil {
		b.recordTokenUsage(resp.Usage.InputTokens, resp.Usage.GetCachedReadTokens(), resp.Usage.OutputTokens)
	}
	if s := b.session(); s != nil {
		b.d.refreshActivity(s)
		if resp != nil && resp.StopReason == acp1.StopReasonCancelled {
			s.ReportStatus(protocol.AgentIdle, seq)
		} else if s.ReportTurnEnd(seq) && b.box == nil {
			go b.d.turnDoneHooks(s)
		}
	}
}

func (b *acpBridge) cancelTurn(ctx context.Context) {
	// Drain any queued v1 prompts so cancelling aborts pending work cleanly.
	for {
		select {
		case <-b.v1Queue:
		default:
			goto drained
		}
	}
drained:
	// Send session/cancel first, then release any blocked RequestPermission with
	// ACP's cancelled outcome (per spec).
	cancelCtx, cancel := context.WithTimeout(ctx, acpCancelTimeout)
	defer cancel()
	if b.agent != nil && b.agent.V2 != nil {
		_ = b.agent.V2.CancelSession(cancelCtx, &acp2.CancelSessionNotification{
			SessionID: acp2.SessionID(b.acpSessionID),
		})
	} else if b.v1Sess != nil {
		_ = b.v1Sess.Cancel(cancelCtx)
	}
	b.d.approvals.cancelSession(b.sessionID)

	b.turnMu.Lock()
	tc := b.turnCancel
	b.turnMu.Unlock()
	if tc != nil {
		tc()
	}
	b.flushOpenMessage()
	b.d.live.clear(b.sessionID)
	seq := b.nextSeq()
	b.d.turns.end(b.sessionID, seq)
	if s := b.session(); s != nil {
		s.ReportStatus(protocol.AgentIdle, seq)
	}
}

func (b *acpBridge) handlePromptError(err error) {
	b.flushOpenMessage()
	b.d.live.clear(b.sessionID)
	seq := b.nextSeq()
	b.d.turns.end(b.sessionID, seq)
	s := b.session()
	if s == nil {
		return
	}
	var reqErr *acpgo.RequestError
	if errors.As(err, &reqErr) && int(reqErr.Code) == int(acp1.ErrorCodeAuthenticationRequired) {
		s.ReportAuthError(&protocol.AuthError{
			Kind:     "auth",
			Summary:  fmt.Sprintf("%s requires authentication", b.agentName),
			Guidance: cmp.Or(reqErr.Message, "Authenticate the ACP agent and retry."),
		}, seq)
	} else {
		s.PostNotice(fmt.Sprintf("%s error", b.agentName), err.Error())
		s.FeedVirtual([]byte(fmt.Sprintf("\r\n\x1b[31m[error] %s\x1b[0m\r\n", err.Error())))
	}
	s.ReportStatus(protocol.AgentIdle, seq)
}

// Dynamic configuration & slash commands -------------------------------------

func (b *acpBridge) configure(ctx context.Context, mode, model, effort string) error {
	if mode != "" {
		if err := b.setMode(ctx, mode); err != nil {
			return err
		}
	}
	if model != "" {
		if err := b.setConfigChoice(ctx, "model", model); err != nil {
			return err
		}
	}
	if effort != "" {
		if err := b.setConfigChoice(ctx, "effort", effort); err != nil {
			return err
		}
	}
	return nil
}

func (b *acpBridge) configureBestEffort(ctx context.Context, mode, model, effort string) error {
	var errs []error
	if mode != "" {
		if err := b.setMode(ctx, mode); err != nil {
			errs = append(errs, err)
		}
	}
	if model != "" {
		if err := b.setConfigChoice(ctx, "model", model); err != nil {
			errs = append(errs, err)
		}
	}
	if effort != "" {
		if err := b.setConfigChoice(ctx, "effort", effort); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (b *acpBridge) setMode(ctx context.Context, mode string) error {
	b.cfgMu.RLock()
	modeOpt := b.modeOpt
	hasLegacy := len(b.legacyModes) > 0
	b.cfgMu.RUnlock()

	if modeOpt.configID != "" {
		return b.sendSetConfigOption(ctx, modeOpt.configID, mode)
	}
	if b.agent.V1 != nil && hasLegacy {
		if _, err := b.agent.V1.SetSessionMode(ctx, &acp1.SetSessionModeRequest{
			SessionID: acp1.SessionID(b.acpSessionID),
			ModeID:    acp1.SessionModeID(mode),
		}); err != nil {
			return err
		}
		b.cfgMu.Lock()
		b.currentMode = mode
		b.cfgMu.Unlock()
		b.syncSessionControls()
		return nil
	}
	return fmt.Errorf("agent %q does not expose session modes", b.agentName)
}

func (b *acpBridge) setConfigChoice(ctx context.Context, which, value string) error {
	b.cfgMu.RLock()
	var opt acpConfigChoice
	if which == "model" {
		opt = b.modelOpt
	} else {
		opt = b.effortOpt
	}
	b.cfgMu.RUnlock()
	if opt.configID == "" {
		return fmt.Errorf("agent %q does not expose %s selection", b.agentName, which)
	}
	return b.sendSetConfigOption(ctx, opt.configID, value)
}

func (b *acpBridge) sendSetConfigOption(ctx context.Context, configID, value string) error {
	if b.agent.V2 != nil {
		req := acp2.NewSetSessionConfigOptionRequest(acp2.SetSessionConfigOptionRequestID{
			SessionID: acp2.SessionID(b.acpSessionID),
			ConfigID:  acp2.SessionConfigID(configID),
			Value:     acp2.SessionConfigValueID(value),
		})
		resp, err := b.agent.V2.SetSessionConfigOption(ctx, &req)
		if err != nil {
			return err
		}
		if resp != nil {
			b.applyV2ConfigOptions(resp.ConfigOptions)
		}
		return nil
	}
	req := acp1.NewSetSessionConfigOptionRequest(acp1.SetSessionConfigOptionRequestUntagged{
		SessionID: acp1.SessionID(b.acpSessionID),
		ConfigID:  acp1.SessionConfigID(configID),
		Value:     acp1.SessionConfigValueID(value),
	})
	resp, err := b.agent.V1.SetSessionConfigOption(ctx, &req)
	if err != nil {
		return err
	}
	if resp != nil {
		b.applyV1ConfigOptions(resp.ConfigOptions)
	}
	return nil
}

func (b *acpBridge) applyV1Modes(modes *acp1.SessionModeState) {
	if modes == nil {
		return
	}
	ids := make([]string, 0, len(modes.AvailableModes))
	for _, m := range modes.AvailableModes {
		if id := string(m.ID); id != "" {
			ids = append(ids, id)
		}
	}
	b.cfgMu.Lock()
	b.legacyModes = ids
	b.currentMode = string(modes.CurrentModeID)
	b.cfgMu.Unlock()
	b.syncSessionControls()
}

func extractSelectValues(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var flat []struct {
		Value string `json:"value"`
	}
	if json.Unmarshal(raw, &flat) == nil {
		var vals []string
		for _, item := range flat {
			if item.Value != "" {
				vals = append(vals, item.Value)
			}
		}
		if len(vals) > 0 {
			return vals
		}
	}
	var grouped []struct {
		Options []struct {
			Value string `json:"value"`
		} `json:"options"`
	}
	if json.Unmarshal(raw, &grouped) == nil {
		var vals []string
		for _, g := range grouped {
			for _, item := range g.Options {
				if item.Value != "" {
					vals = append(vals, item.Value)
				}
			}
		}
		return vals
	}
	return nil
}

func (b *acpBridge) applyV1ConfigOptions(opts []acp1.SessionConfigOption) {
	if len(opts) == 0 {
		return
	}
	b.cfgMu.Lock()
	for _, opt := range opts {
		sel, ok := opt.Variant().(acp1.SessionConfigOptionSelect)
		if !ok {
			continue
		}
		choice := acpConfigChoice{
			configID: string(sel.ID),
			current:  string(sel.CurrentValue),
			values:   extractSelectValues(sel.Options.RawJSON()),
		}
		switch sel.GetCategory() {
		case acp1.SessionConfigOptionCategoryMode:
			b.modeOpt = choice
			b.currentMode = choice.current
		case acp1.SessionConfigOptionCategoryModel:
			b.modelOpt = choice
		case acp1.SessionConfigOptionCategoryThoughtLevel:
			b.effortOpt = choice
		default:
			lowerID := strings.ToLower(string(sel.ID))
			switch {
			case lowerID == "mode" && b.modeOpt.configID == "":
				b.modeOpt = choice
				b.currentMode = choice.current
			case lowerID == "model" && b.modelOpt.configID == "":
				b.modelOpt = choice
			case (lowerID == "effort" || lowerID == "thought_level" || lowerID == "reasoning_effort") && b.effortOpt.configID == "":
				b.effortOpt = choice
			}
		}
	}
	b.cfgMu.Unlock()
	b.syncSessionControls()
}

func (b *acpBridge) applyV2ConfigOptions(opts []acp2.SessionConfigOption) {
	if len(opts) == 0 {
		return
	}
	b.cfgMu.Lock()
	for _, opt := range opts {
		sel, ok := opt.Variant().(acp2.SessionConfigOptionSelect)
		if !ok {
			continue
		}
		choice := acpConfigChoice{
			configID: string(sel.ConfigID),
			current:  string(sel.CurrentValue),
			values:   extractSelectValues(sel.Options.RawJSON()),
		}
		switch sel.GetCategory() {
		case acp2.SessionConfigOptionCategoryMode:
			b.modeOpt = choice
			b.currentMode = choice.current
		case acp2.SessionConfigOptionCategoryModel:
			b.modelOpt = choice
		case acp2.SessionConfigOptionCategoryThoughtLevel:
			b.effortOpt = choice
		default:
			lowerID := strings.ToLower(string(sel.ConfigID))
			switch {
			case lowerID == "mode" && b.modeOpt.configID == "":
				b.modeOpt = choice
				b.currentMode = choice.current
			case lowerID == "model" && b.modelOpt.configID == "":
				b.modelOpt = choice
			case (lowerID == "effort" || lowerID == "thought_level" || lowerID == "reasoning_effort") && b.effortOpt.configID == "":
				b.effortOpt = choice
			}
		}
	}
	b.cfgMu.Unlock()
	b.syncSessionControls()
}

func (b *acpBridge) syncSessionControls() {
	s := b.session()
	if s == nil {
		return
	}
	b.cfgMu.RLock()
	modes := b.modeOpt.values
	if len(modes) == 0 {
		modes = b.legacyModes
	}
	models := slices.Clone(b.modelOpt.values)
	efforts := slices.Clone(b.effortOpt.values)
	curMode := cmp.Or(b.modeOpt.current, b.currentMode)
	curModel := b.modelOpt.current
	curEffort := b.effortOpt.current
	b.cfgMu.RUnlock()

	if len(modes) > 0 {
		s.SetDynamicModes(slices.Clone(modes))
	}
	if len(models) > 0 {
		s.SetDynamicModels(models)
	}
	if len(efforts) > 0 {
		s.SetDynamicEfforts(efforts)
	}
	if curModel != "" || curEffort != "" || curMode != "" {
		s.Report(&protocol.Usage{
			Model:          curModel,
			Effort:         curEffort,
			PermissionMode: curMode,
		})
	}
}

func (b *acpBridge) applyV1Commands(cmds []acp1.AvailableCommand) {
	out := make([]*protocol.Command, 0, len(cmds))
	for _, c := range cmds {
		if c.Name == "" {
			continue
		}
		args := ""
		if in := c.GetInput(); in != nil {
			args = in.Hint
		}
		out = append(out, &protocol.Command{
			Name:        strings.TrimPrefix(c.Name, "/"),
			Description: c.Description,
			Args:        args,
			Source:      "acp",
		})
	}
	b.stateMu.Lock()
	b.commands = out
	b.stateMu.Unlock()
}

func (b *acpBridge) applyV2Commands(cmds []acp2.AvailableCommand) {
	out := make([]*protocol.Command, 0, len(cmds))
	for _, c := range cmds {
		cmd, ok := c.Variant().(acp2.AvailableCommandCommand)
		if !ok || cmd.Name == "" {
			continue
		}
		args := ""
		if in, ok := cmd.Input.Variant().(acp2.AvailableCommandInputText); ok {
			args = in.Hint
		}
		out = append(out, &protocol.Command{
			Name:        strings.TrimPrefix(cmd.Name, "/"),
			Description: cmd.Description,
			Args:        args,
			Source:      "acp",
		})
	}
	b.stateMu.Lock()
	b.commands = out
	b.stateMu.Unlock()
}

func (b *acpBridge) availableCommands() *protocol.Commands {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	out := &protocol.Commands{Commands: make([]*protocol.Command, len(b.commands))}
	copy(out.Commands, b.commands)
	return out
}

// Streaming & transcript helpers ---------------------------------------------

func (b *acpBridge) appendAssistantDelta(msgID, delta string) {
	if delta == "" || b.replaying.Load() {
		return
	}
	b.stateMu.Lock()
	if msgID != "" && b.curMsgID != "" && msgID != b.curMsgID && b.curText.Len() > 0 {
		prevText := b.curText.String()
		prevID := b.curMsgID
		b.curText.Reset()
		b.stepNum++
		b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
		b.curMsgID = msgID
		b.stateMu.Unlock()
		b.appendRecord(acp.Record{Type: "assistant", ID: prevID, Text: prevText})
		b.stateMu.Lock()
	} else if msgID != "" && b.curMsgID == "" {
		b.curMsgID = msgID
	}
	if b.curStep == "" {
		b.stepNum++
		b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	}
	b.curText.WriteString(delta)
	step := b.curStep
	idx := b.textIdx
	b.stateMu.Unlock()

	b.d.live.take(livePost{
		Session: b.sessionID,
		Step:    step,
		Pieces:  []livePiece{{Kind: "text", Index: idx, Text: delta}},
	})
	if s := b.session(); s != nil {
		s.FeedVirtual([]byte(strings.ReplaceAll(delta, "\n", "\r\n")))
	}
}

func (b *acpBridge) replaceAssistantText(msgID, fullText string) {
	if b.replaying.Load() {
		return
	}
	b.stateMu.Lock()
	if msgID != "" && b.curMsgID != "" && msgID != b.curMsgID && b.curText.Len() > 0 {
		prevText := b.curText.String()
		prevID := b.curMsgID
		b.curText.Reset()
		b.stateMu.Unlock()
		b.appendRecord(acp.Record{Type: "assistant", ID: prevID, Text: prevText})
		b.stateMu.Lock()
	}
	b.curMsgID = msgID
	b.curText.Reset()
	b.curText.WriteString(fullText)
	b.stepNum++
	b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	step := b.curStep
	idx := b.textIdx
	b.stateMu.Unlock()

	if fullText != "" {
		b.d.live.take(livePost{
			Session: b.sessionID,
			Step:    step,
			Pieces:  []livePiece{{Kind: "text", Index: idx, Text: fullText}},
		})
	}
}

func (b *acpBridge) appendThoughtDelta(delta string) {
	if delta == "" || b.replaying.Load() {
		return
	}
	b.stateMu.Lock()
	if b.curStep == "" {
		b.stepNum++
		b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	}
	b.curThought.WriteString(delta)
	snippet := lastNonEmptyLine(b.curThought.String())
	step := b.curStep
	idx := b.thoughtIdx
	b.stateMu.Unlock()

	if snippet != "" {
		b.d.live.take(livePost{
			Session: b.sessionID,
			Step:    step,
			Pieces:  []livePiece{{Kind: "thinking", Index: idx, Text: snippet}},
		})
	}
}

func (b *acpBridge) replaceThoughtText(fullText string) {
	if b.replaying.Load() {
		return
	}
	b.stateMu.Lock()
	if b.curStep == "" {
		b.stepNum++
		b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	}
	b.curThought.Reset()
	b.curThought.WriteString(fullText)
	snippet := lastNonEmptyLine(fullText)
	step := b.curStep
	idx := b.thoughtIdx
	b.stateMu.Unlock()

	if snippet != "" {
		b.d.live.take(livePost{
			Session: b.sessionID,
			Step:    step,
			Pieces:  []livePiece{{Kind: "thinking", Index: idx, Text: snippet}},
		})
	}
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			if len(l) > 240 {
				return truncateUTF8(l, 240) + "…"
			}
			return l
		}
	}
	return ""
}

func (b *acpBridge) flushOpenMessage() {
	b.stateMu.Lock()
	text := b.curText.String()
	msgID := b.curMsgID
	b.curText.Reset()
	b.curThought.Reset()
	b.curMsgID = ""
	b.stateMu.Unlock()

	if strings.TrimSpace(text) != "" {
		b.appendRecord(acp.Record{
			Type: "assistant",
			ID:   cmp.Or(msgID, conversationUUID()),
			Text: text,
		})
	}
}

func (b *acpBridge) finishLiveStep() {
	b.stateMu.Lock()
	step := b.curStep
	b.stateMu.Unlock()
	if step != "" {
		b.d.live.take(livePost{Session: b.sessionID, Step: step, End: true})
	}
}

func (b *acpBridge) emitToolUpdate(
	id, name, title, acpKind, status string,
	rawInput, rawOutput []byte,
	locations []string,
	contentText string,
	termID string,
	appendContent bool,
) {
	if id == "" || b.replaying.Load() {
		return
	}
	// Flush preceding assistant text so transcript ordering preserves text -> tool -> text.
	b.flushOpenMessage()

	b.stateMu.Lock()
	st := b.tools[id]
	if st == nil {
		st = &acpToolState{id: id}
		b.tools[id] = st
	}
	if name != "" {
		st.name = name
	}
	if title != "" {
		st.title = title
	}
	if acpKind != "" {
		st.acpKind = acpKind
	}
	if len(locations) > 0 {
		st.locations = locations
	}
	if len(rawInput) > 0 {
		if m := agent.Fields(rawInput); len(m) > 0 {
			st.rawInput = m
		}
	}
	if termID != "" {
		st.termID = termID
	}
	if contentText != "" {
		if !appendContent {
			st.content.Reset()
		}
		if room := acpMaxToolOutputSize - st.content.Len(); room > 0 {
			if st.content.Len() > 0 && appendContent {
				st.content.WriteByte('\n')
				room--
			}
			if room > 0 {
				if len(contentText) > room {
					contentText = truncateUTF8(contentText, room)
				}
				st.content.WriteString(contentText)
			}
		}
	}

	kind, canon := acp.NormalizeTool(st.acpKind, cmp.Or(st.title, st.name), st.rawInput, st.locations)
	st.makoKind = kind
	detail := acp.DetailForCall(kind, canon, cmp.Or(st.title, st.name), st.locations)
	st.detail = detail
	toolDisplay := cmp.Or(st.name, st.title, st.acpKind, "tool")

	needEmitCall := !st.emitted
	if needEmitCall {
		st.emitted = true
	}
	isTerminalStatus := status == "completed" || status == "failed"
	needEmitResult := isTerminalStatus && !st.finished
	if needEmitResult {
		st.finished = true
	}

	var inputJSON string
	if needEmitCall && len(canon) > 0 {
		if raw, err := json.Marshal(canon); err == nil {
			inputJSON = string(raw)
		}
	}
	accumulatedOut := st.content.String()
	trackedTermID := st.termID
	var v2TermOut string
	var v2TermCode *int32
	if trackedTermID != "" {
		if tb := b.v2Terms[trackedTermID]; tb != nil {
			v2TermOut = tb.String()
		}
		v2TermCode = b.v2TermCodes[trackedTermID]
	}
	if needEmitResult {
		// Release buffered output/input payloads once persisted to avoid unbounded memory growth.
		st.content.Reset()
		st.rawInput = nil
		st.locations = nil
		if trackedTermID != "" {
			delete(b.v2Terms, trackedTermID)
			delete(b.v2TermCodes, trackedTermID)
		}
	}

	if b.curStep == "" {
		b.stepNum++
		b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
	}
	step := b.curStep
	toolIdx := b.toolBlockIdx
	b.toolBlockIdx++
	b.stateMu.Unlock()

	if needEmitCall {
		b.appendRecord(acp.Record{
			Type:   "tool_call",
			ID:     id,
			Tool:   toolDisplay,
			Kind:   kind,
			Detail: detail,
			Text:   inputJSON,
		})
		pieces := []livePiece{{Kind: "tool", Index: toolIdx, Tool: toolDisplay}}
		if detail != "" {
			pieces = append(pieces, livePiece{Kind: "input", Index: toolIdx, Text: detail})
		}
		b.d.live.take(livePost{Session: b.sessionID, Step: step, Pieces: pieces})
		if s := b.session(); s != nil {
			s.FeedVirtual([]byte(fmt.Sprintf("\r\n\x1b[33m[%s]\x1b[0m %s\r\n", toolDisplay, detail)))
		}
	}

	if needEmitResult {
		outText := accumulatedOut
		var exitCode *int32
		if trackedTermID != "" {
			if outText == "" && v2TermOut != "" {
				outText = v2TermOut
			}
			if v2TermCode != nil {
				exitCode = v2TermCode
			} else if tOut, tCode := b.terminalSnapshot(acp1.TerminalID(trackedTermID)); tOut != "" || tCode != nil {
				if outText == "" {
					outText = tOut
				}
				exitCode = tCode
			}
		}
		if outText == "" && len(rawOutput) > 0 {
			outText = formatRawJSON(rawOutput)
		}
		b.appendRecord(acp.Record{
			Type:     "tool_result",
			ID:       id,
			Tool:     toolDisplay,
			Kind:     kind,
			Detail:   detail,
			Text:     outText,
			Error:    status == "failed",
			ExitCode: exitCode,
		})
		b.stateMu.Lock()
		b.stepNum++
		b.curStep = fmt.Sprintf("acp:%d", b.stepNum)
		b.stateMu.Unlock()
		b.d.live.take(livePost{Session: b.sessionID, Step: step, End: true})
	}
}

func formatRawJSON(raw []byte) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if len(s) > acpMaxToolOutputSize {
			return truncateUTF8(s, acpMaxToolOutputSize) + "…"
		}
		return s
	}
	if len(trimmed) > acpMaxToolOutputSize {
		return truncateUTF8(trimmed, acpMaxToolOutputSize) + "…"
	}
	return trimmed
}

func (b *acpBridge) recordTokenUsage(in, cached, out uint64) {
	if in == 0 && cached == 0 && out == 0 {
		return
	}
	b.appendRecord(acp.Record{
		Type:        "usage",
		Input:       int64(in),
		CachedInput: int64(cached),
		Output:      int64(out),
	})
}

func (b *acpBridge) recordContextUsage(used, size uint64, costUSD float64) {
	if b.replaying.Load() {
		return
	}
	b.appendRecord(acp.Record{
		Type:    "usage",
		Context: int64(used),
		Window:  int64(size),
		CostUSD: costUSD,
	})
	if s := b.session(); s != nil {
		s.Report(&protocol.Usage{
			Context: int64(used),
			Window:  int64(size),
			CostUsd: costUSD,
		})
	}
}

func (b *acpBridge) recordPlan(planID string, entries []acp.PlanEntry) {
	if len(entries) == 0 || b.replaying.Load() {
		return
	}
	b.appendRecord(acp.Record{
		Type:    "plan",
		ID:      cmp.Or(planID, "plan"),
		Entries: entries,
	})
}

func (b *acpBridge) recordSubagent(id, title, desc string, running *bool) {
	if id == "" || b.replaying.Load() {
		return
	}
	b.appendRecord(acp.Record{
		Type:        "subagent",
		ID:          id,
		Kind:        title,
		Description: cmp.Or(desc, title),
		Running:     running,
	})
	if s := b.session(); s != nil && running != nil {
		s.ReportSubagent(b.conversationID, id, *running, b.nextSeq())
	}
}

// Shared permission handling (policy + YOLO + interactive approval card) -----

type acpPermOption struct {
	id   string
	name string
	kind string // "allow_once", "allow_always", "reject_once", "reject_always"
}

func (b *acpBridge) resolvePermission(
	ctx context.Context,
	toolName, acpKind, title string,
	rawInput []byte,
	locations []string,
	options []acpPermOption,
) (selectedID string, cancelled bool) {
	fields := agent.Fields(rawInput)
	kind, canon := acp.NormalizeTool(acpKind, cmp.Or(title, toolName), fields, locations)
	displayTool := cmp.Or(toolName, title, acpKind, "tool")
	detail := acp.DetailForCall(kind, canon, cmp.Or(title, toolName), locations)

	// 1. Evaluate Mako cross-agent permission policy rules first (fail closed on allow).
	cfgDir, cfgErr := b.policyConfigDir()
	var (
		dec  policy.Decision
		perr error
	)
	if cfgErr != nil {
		perr = cfgErr
	} else {
		call := policy.Call{
			Agent: b.agentName,
			Tool:  displayTool,
			Kind:  kind,
			Input: canon,
			Dir:   b.project,
		}
		dec, perr = policy.Evaluate(cfgDir, b.project, call)
	}
	if perr != nil {
		b.d.log.Warn("acp permission: policy rules unreadable", "session", b.sessionID, "err", perr)
	}
	if dec.Matched {
		_ = policy.AppendAudit(cfgDir, policy.AuditEntry{
			Session: b.sessionID,
			Agent:   b.agentName,
			Tool:    displayTool,
			Detail:  detail,
			Action:  dec.Action,
			RuleID:  dec.Rule.ID,
			Rule:    dec.Rule.Name,
		})
		if dec.Action == policy.ActionDeny {
			if id := pickOptionByKind(options, "reject_once", "reject_always"); id != "" {
				return id, false
			}
			return "", true
		}
		if dec.Action == policy.ActionAllow {
			if id := pickOptionByKind(options, "allow_once", "allow_always"); id != "" {
				return id, false
			}
		}
	}

	// 2. Honor session YOLO permission only when no policy rule denied and rules were readable.
	if perr == nil && b.launch.Permission == agentspec.PermissionYOLO {
		if id := pickOptionByKind(options, "allow_once", "allow_always"); id != "" {
			return id, false
		}
	}

	// 3. Surface interactive approval card in Mako (serialized so concurrent
	// RequestPermission calls do not supersede and cancel each other).
	s := b.session()
	if s == nil {
		if id := pickOptionByKind(options, "reject_once", "reject_always"); id != "" {
			return id, false
		}
		return "", true
	}

	b.permMu.Lock()
	defer b.permMu.Unlock()
	if ctx.Err() != nil {
		return "", true
	}

	var protoOpts []*protocol.ApprovalOption
	for _, opt := range options {
		// Expose allow_always as an extra option button alongside Mako's default Allow/Deny buttons.
		if opt.kind == "allow_always" {
			protoOpts = append(protoOpts, &protocol.ApprovalOption{
				Id:    opt.id,
				Rules: []string{cmp.Or(opt.name, "Always allow")},
			})
		}
	}
	shownInput := rawInput
	if len(shownInput) == 0 && len(canon) > 0 {
		shownInput, _ = json.Marshal(canon)
	}
	ans := b.d.approvals.askACP(ctx, s, displayTool, kind, detail, shownInput, protoOpts)
	if ans.Cancelled {
		return "", true
	}
	if ans.Option != "" {
		for _, opt := range options {
			if opt.id == ans.Option {
				return opt.id, false
			}
		}
	}
	if ans.Decision == protocol.DecisionAllow {
		if id := pickOptionByKind(options, "allow_once", "allow_always"); id != "" {
			return id, false
		}
		if len(options) > 0 {
			return options[0].id, false
		}
		return "", true
	}
	if id := pickOptionByKind(options, "reject_once", "reject_always"); id != "" {
		return id, false
	}
	return "", true
}

func pickOptionByKind(options []acpPermOption, kinds ...string) string {
	for _, want := range kinds {
		for _, opt := range options {
			if opt.kind == want {
				return opt.id
			}
		}
	}
	return ""
}

// ACP v1 Client callbacks ----------------------------------------------------

type acpV1Client struct {
	bridge *acpBridge
}

func (c *acpV1Client) SessionUpdate(_ context.Context, params *acp1.SessionNotification) error {
	if params == nil {
		return nil
	}
	b := c.bridge
	switch u := params.Update.Variant().(type) {
	case acp1.SessionUpdateAgentMessageChunk:
		if text, ok := acp1.TextOf(u.Content); ok {
			b.appendAssistantDelta(string(u.GetMessageID()), text)
		}
	case acp1.SessionUpdateAgentThoughtChunk:
		if text, ok := acp1.TextOf(u.Content); ok {
			b.appendThoughtDelta(text)
		}
	case acp1.SessionUpdateToolCall:
		locs := make([]string, 0, len(u.Locations))
		for _, loc := range u.Locations {
			locs = append(locs, loc.Path)
		}
		contentText, termID := renderV1ToolContent(u.Content)
		b.emitToolUpdate(
			string(u.ToolCallID), u.GetName(), u.Title, string(u.GetKind()), string(u.GetStatus()),
			u.RawInput, u.RawOutput, locs, contentText, termID, false,
		)
	case acp1.SessionUpdateToolCallUpdate:
		locs := make([]string, 0, len(u.Locations))
		for _, loc := range u.Locations {
			locs = append(locs, loc.Path)
		}
		contentText, termID := renderV1ToolContent(u.Content)
		b.emitToolUpdate(
			string(u.ToolCallID), u.GetName(), u.GetTitle(), string(u.GetKind()), string(u.GetStatus()),
			u.RawInput, u.RawOutput, locs, contentText, termID, false,
		)
	case acp1.SessionUpdatePlan:
		entries := make([]acp.PlanEntry, 0, len(u.Entries))
		for _, e := range u.Entries {
			entries = append(entries, acp.PlanEntry{
				Content:  e.Content,
				Priority: string(e.Priority),
				Status:   string(e.Status),
			})
		}
		b.recordPlan("plan", entries)
	case acp1.SessionUpdatePlanUpdate:
		switch p := u.Plan.Variant().(type) {
		case acp1.PlanUpdateContentItems:
			entries := make([]acp.PlanEntry, 0, len(p.Entries))
			for _, e := range p.Entries {
				entries = append(entries, acp.PlanEntry{
					Content:  e.Content,
					Priority: string(e.Priority),
					Status:   string(e.Status),
				})
			}
			b.recordPlan(string(p.PlanID), entries)
		case acp1.PlanUpdateContentMarkdown:
			if strings.TrimSpace(p.Content) != "" {
				b.recordPlan(string(p.PlanID), []acp.PlanEntry{{Content: p.Content, Status: "in_progress"}})
			}
		}
	case acp1.SessionUpdateAvailableCommandsUpdate:
		b.applyV1Commands(u.AvailableCommands)
	case acp1.SessionUpdateCurrentModeUpdate:
		b.cfgMu.Lock()
		b.currentMode = string(u.CurrentModeID)
		if b.modeOpt.configID != "" {
			b.modeOpt.current = string(u.CurrentModeID)
		}
		b.cfgMu.Unlock()
		b.syncSessionControls()
	case acp1.SessionUpdateConfigOptionUpdate:
		b.applyV1ConfigOptions(u.ConfigOptions)
	case acp1.SessionUpdateSessionInfoUpdate:
		if title := strings.TrimSpace(u.GetTitle()); title != "" {
			if s := b.session(); s != nil {
				s.SetTitle(title)
			}
		}
	case acp1.SessionUpdateUsageUpdate:
		costUSD := 0.0
		if c := u.GetCost(); c != nil && strings.EqualFold(c.Currency, "USD") {
			costUSD = c.Amount
		}
		b.recordContextUsage(u.Used, u.Size, costUSD)
	case acp1.SessionUpdateNotice:
		if s := b.session(); s != nil && !b.replaying.Load() {
			s.PostNotice(u.Title, u.GetDescription())
		}
	case acp1.SessionUpdateCompactionUpdate:
		if s := b.session(); s != nil && !b.replaying.Load() {
			switch u.Status {
			case acp1.CompactionStatusInProgress:
				s.ReportToolStatus(protocol.AgentCompacting, b.nextSeq())
			case acp1.CompactionStatusCompleted, acp1.CompactionStatusFailed, acp1.CompactionStatusCancelled:
				s.ReportToolStatus(protocol.AgentWorking, b.nextSeq())
			}
		}
	case acp1.SessionUpdatePromptSuggestionsUpdate:
		if !b.replaying.Load() {
			if len(u.Suggestions) > 0 {
				b.d.live.setSuggestion(b.sessionID, acp1.JoinTexts(u.Suggestions[0].Prompt))
			} else {
				b.d.live.clearSuggestion(b.sessionID)
			}
		}
	case acp1.SessionUpdateSubagentUpdate:
		var running *bool
		if st, ok := u.State.Get(); ok {
			switch st.Variant().(type) {
			case acp1.StateUpdateRunning:
				v := true
				running = &v
			case acp1.StateUpdateIdle:
				v := false
				running = &v
			}
		}
		b.recordSubagent(string(u.SessionID), u.GetTitle(), u.GetDescription(), running)
	}
	return nil
}

func (c *acpV1Client) RequestPermission(ctx context.Context, params *acp1.RequestPermissionRequest) (*acp1.RequestPermissionResponse, error) {
	if params == nil {
		return acp1.PermissionCancelled(), nil
	}
	tc := params.ToolCall
	locs := make([]string, 0, len(tc.Locations))
	for _, loc := range tc.Locations {
		locs = append(locs, loc.Path)
	}
	opts := make([]acpPermOption, 0, len(params.Options))
	for _, o := range params.Options {
		opts = append(opts, acpPermOption{
			id:   string(o.OptionID),
			name: o.Name,
			kind: string(o.Kind),
		})
	}
	selected, cancelled := c.bridge.resolvePermission(
		ctx, tc.GetName(), string(tc.GetKind()), tc.GetTitle(), tc.RawInput, locs, opts,
	)
	if cancelled || selected == "" {
		return acp1.PermissionCancelled(), nil
	}
	return acp1.PermissionSelected(acp1.PermissionOptionID(selected)), nil
}

func renderV1ToolContent(items []acp1.ToolCallContent) (text string, termID string) {
	var parts []string
	for _, item := range items {
		switch v := item.Variant().(type) {
		case acp1.ToolCallContentContent:
			if t, ok := acp1.TextOf(v.Content); ok && t != "" {
				parts = append(parts, t)
			}
		case acp1.ToolCallContentDiff:
			parts = append(parts, acp.FormatDiff(v.Path, v.GetOldText(), v.NewText))
		case acp1.ToolCallContentTerminal:
			termID = string(v.TerminalID)
		}
	}
	return strings.Join(parts, "\n"), termID
}

// ACP v2 Client callbacks ----------------------------------------------------

type acpV2Client struct {
	bridge *acpBridge
}

func (c *acpV2Client) SessionUpdate(_ context.Context, params *acp2.UpdateSessionNotification) error {
	if params == nil {
		return nil
	}
	b := c.bridge
	switch u := params.Update.Variant().(type) {
	case acp2.SessionUpdateAgentMessageChunk:
		if text, ok := acp2.TextOf(u.Content); ok {
			b.appendAssistantDelta(string(u.MessageID), text)
		}
	case acp2.SessionUpdateAgentMessage:
		if blocks, ok := u.Content.Get(); ok {
			b.replaceAssistantText(string(u.MessageID), acp2.JoinTexts(blocks))
		}
	case acp2.SessionUpdateAgentThoughtChunk:
		if text, ok := acp2.TextOf(u.Content); ok {
			b.appendThoughtDelta(text)
		}
	case acp2.SessionUpdateAgentThought:
		if blocks, ok := u.Content.Get(); ok {
			b.replaceThoughtText(acp2.JoinTexts(blocks))
		}
	case acp2.SessionUpdateStateUpdate:
		b.handleV2StateUpdate(u.Value)
	case acp2.SessionUpdateToolCallUpdate:
		locs := make([]string, 0, len(u.GetLocations()))
		for _, loc := range u.GetLocations() {
			locs = append(locs, string(loc.Path))
		}
		contentText, termID := renderV2ToolContent(u.GetContent())
		b.emitToolUpdate(
			string(u.ToolCallID), u.GetName(), u.GetTitle(), string(u.GetKind()), string(u.GetStatus()),
			u.RawInput, u.RawOutput, locs, contentText, termID, false,
		)
	case acp2.SessionUpdateToolCallContentChunk:
		contentText, termID := renderV2ToolContent([]acp2.ToolCallContent{u.Content})
		b.emitToolUpdate(string(u.ToolCallID), "", "", "", "", nil, nil, nil, contentText, termID, true)
	case acp2.SessionUpdateTerminalUpdate:
		if !b.replaying.Load() {
			b.handleV2TerminalUpdate(u)
		}
	case acp2.SessionUpdateTerminalOutputChunk:
		if !b.replaying.Load() {
			if raw, err := base64.StdEncoding.DecodeString(u.Data); err == nil && len(raw) > 0 {
				b.stateMu.Lock()
				tid := string(u.TerminalID)
				tb := b.v2Terms[tid]
				if tb == nil {
					tb = &strings.Builder{}
					b.v2Terms[tid] = tb
				}
				if room := acpMaxToolOutputSize - tb.Len(); room > 0 {
					if len(raw) > room {
						raw = raw[:room]
					}
					tb.Write(raw)
				}
				b.stateMu.Unlock()
			}
		}
	case acp2.SessionUpdatePlanUpdate:
		switch p := u.Plan.Variant().(type) {
		case acp2.PlanUpdateContentItems:
			entries := make([]acp.PlanEntry, 0, len(p.Entries))
			for _, e := range p.Entries {
				entries = append(entries, acp.PlanEntry{
					Content:  e.Content,
					Priority: string(e.Priority),
					Status:   string(e.Status),
				})
			}
			b.recordPlan(string(p.PlanID), entries)
		case acp2.PlanUpdateContentMarkdown:
			if strings.TrimSpace(p.Content) != "" {
				b.recordPlan(string(p.PlanID), []acp.PlanEntry{{Content: p.Content, Status: "in_progress"}})
			}
		}
	case acp2.SessionUpdateAvailableCommandsUpdate:
		b.applyV2Commands(u.AvailableCommands)
	case acp2.SessionUpdateConfigOptionUpdate:
		b.applyV2ConfigOptions(u.ConfigOptions)
	case acp2.SessionUpdateSessionInfoUpdate:
		if title := strings.TrimSpace(u.GetTitle()); title != "" {
			if s := b.session(); s != nil {
				s.SetTitle(title)
			}
		}
	case acp2.SessionUpdateUsageUpdate:
		costUSD := 0.0
		if cost := u.GetCost(); cost != nil && strings.EqualFold(cost.Currency, "USD") {
			costUSD = cost.Amount
		}
		b.recordContextUsage(u.Used, u.Size, costUSD)
	case acp2.SessionUpdateNotice:
		if s := b.session(); s != nil && !b.replaying.Load() {
			s.PostNotice(u.Title, u.GetDescription())
		}
	case acp2.SessionUpdateCompactionUpdate:
		if s := b.session(); s != nil && !b.replaying.Load() {
			switch u.GetStatus() {
			case acp2.CompactionStatusInProgress:
				s.ReportToolStatus(protocol.AgentCompacting, b.nextSeq())
			case acp2.CompactionStatusCompleted, acp2.CompactionStatusFailed, acp2.CompactionStatusCancelled:
				s.ReportToolStatus(protocol.AgentWorking, b.nextSeq())
			}
		}
	case acp2.SessionUpdatePromptSuggestionsUpdate:
		if !b.replaying.Load() {
			if len(u.Suggestions) > 0 {
				b.d.live.setSuggestion(b.sessionID, acp2.JoinTexts(u.Suggestions[0].Prompt))
			} else {
				b.d.live.clearSuggestion(b.sessionID)
			}
		}
	case acp2.SessionUpdateSubagentUpdate:
		var running *bool
		if st, ok := u.State.Get(); ok {
			switch st.Variant().(type) {
			case acp2.StateUpdateRunning:
				v := true
				running = &v
			case acp2.StateUpdateIdle:
				v := false
				running = &v
			}
		}
		b.recordSubagent(string(u.SessionID), u.GetTitle(), u.GetDescription(), running)
	}
	return nil
}

func (b *acpBridge) handleV2TerminalUpdate(u acp2.SessionUpdateTerminalUpdate) {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	tid := string(u.TerminalID)
	if out := u.GetOutput(); out != nil && out.Data != "" {
		if raw, err := base64.StdEncoding.DecodeString(out.Data); err == nil {
			tb := &strings.Builder{}
			if len(raw) > acpMaxToolOutputSize {
				raw = raw[len(raw)-acpMaxToolOutputSize:]
			}
			tb.Write(raw)
			b.v2Terms[tid] = tb
		}
	}
	if es := u.GetExitStatus(); es != nil && es.ExitCode != nil {
		v := int32(*es.ExitCode)
		b.v2TermCodes[tid] = &v
	}
}

func (b *acpBridge) handleV2StateUpdate(st acp2.StateUpdate) {
	if b.replaying.Load() {
		return
	}
	s := b.session()
	switch v := st.Variant().(type) {
	case acp2.StateUpdateRunning:
		if s != nil {
			s.ReportStatus(protocol.AgentWorking, b.nextSeq())
		}
	case acp2.StateUpdateIdle:
		b.flushOpenMessage()
		b.finishLiveStep()
		seq := b.nextSeq()
		b.d.turns.end(b.sessionID, seq)

		var usage *acp2.Usage
		cancelled := false
		var errObj *acp2.Error
		switch iv := v.Value.Variant().(type) {
		case acp2.IdleStateUpdateEndTurn:
			usage = iv.GetUsage()
		case acp2.IdleStateUpdateMaxTokens:
			usage = iv.GetUsage()
		case acp2.IdleStateUpdateMaxTurnRequests:
			usage = iv.GetUsage()
		case acp2.IdleStateUpdateCancelled:
			usage = iv.GetUsage()
			cancelled = true
		case acp2.IdleStateUpdateError:
			usage = iv.GetUsage()
			errObj = iv.GetError()
		case acp2.IdleStateUpdateRefusal:
			usage = iv.GetUsage()
		}
		if usage != nil {
			b.recordTokenUsage(usage.InputTokens, usage.GetCachedReadTokens(), usage.OutputTokens)
		}
		if s == nil {
			return
		}
		b.d.refreshActivity(s)
		if errObj != nil {
			if errObj.Code == acp2.ErrorCodeAuthenticationRequired {
				s.ReportAuthError(&protocol.AuthError{
					Kind:     "auth",
					Summary:  fmt.Sprintf("%s requires authentication", b.agentName),
					Guidance: cmp.Or(errObj.Message, "Authenticate the ACP agent and retry."),
				}, seq)
			} else if errObj.Message != "" {
				s.PostNotice(fmt.Sprintf("%s error", b.agentName), errObj.Message)
			}
			s.ReportStatus(protocol.AgentIdle, seq)
			return
		}
		if cancelled {
			s.ReportStatus(protocol.AgentIdle, seq)
		} else if s.ReportTurnEnd(seq) && b.box == nil {
			go b.d.turnDoneHooks(s)
		}
	}
}

func (c *acpV2Client) RequestPermission(ctx context.Context, params *acp2.RequestPermissionRequest) (*acp2.RequestPermissionResponse, error) {
	if params == nil {
		return acp2.PermissionCancelled(), nil
	}
	var (
		toolName, acpKind, title string
		rawInput                 []byte
		locs                     []string
	)
	title = params.Title
	if !params.Subject.IsZero() {
		switch subj := params.Subject.Variant().(type) {
		case acp2.RequestPermissionSubjectToolCall:
			tc := subj.ToolCall
			toolName = tc.GetName()
			acpKind = string(tc.GetKind())
			if t := tc.GetTitle(); t != "" {
				title = t
			}
			rawInput = tc.RawInput
			for _, loc := range tc.GetLocations() {
				locs = append(locs, string(loc.Path))
			}
		case acp2.RequestPermissionSubjectCommand:
			toolName = "command"
			acpKind = "execute"
			if title == "" {
				title = subj.Command
			}
			rawInput, _ = json.Marshal(map[string]any{
				"command": subj.Command,
				"cwd":     string(subj.Cwd),
			})
		}
	}
	opts := make([]acpPermOption, 0, len(params.Options))
	for _, o := range params.Options {
		opts = append(opts, acpPermOption{
			id:   string(o.OptionID),
			name: o.Name,
			kind: string(o.Kind),
		})
	}
	selected, cancelled := c.bridge.resolvePermission(ctx, toolName, acpKind, title, rawInput, locs, opts)
	if cancelled || selected == "" {
		return acp2.PermissionCancelled(), nil
	}
	return acp2.PermissionSelected(acp2.PermissionOptionID(selected)), nil
}

func renderV2ToolContent(items []acp2.ToolCallContent) (text string, termID string) {
	var parts []string
	for _, item := range items {
		switch v := item.Variant().(type) {
		case acp2.ToolCallContentContent:
			if t, ok := acp2.TextOf(v.Content); ok && t != "" {
				parts = append(parts, t)
			}
		case acp2.ToolCallContentDiff:
			if patch := v.GetPatch(); patch != nil && patch.Text != "" {
				parts = append(parts, patch.Text)
			} else if len(v.Changes) > 0 {
				var lines []string
				for _, ch := range v.Changes {
					switch c := ch.Variant().(type) {
					case acp2.DiffChangeAdd:
						lines = append(lines, "add "+string(c.Path))
					case acp2.DiffChangeModify:
						lines = append(lines, "modify "+string(c.Path))
					case acp2.DiffChangeDelete:
						lines = append(lines, "delete "+string(c.Path))
					case acp2.DiffChangeMove:
						lines = append(lines, fmt.Sprintf("move %s -> %s", c.OldPath, c.Path))
					case acp2.DiffChangeCopy:
						lines = append(lines, fmt.Sprintf("copy %s -> %s", c.OldPath, c.Path))
					}
				}
				if len(lines) > 0 {
					parts = append(parts, strings.Join(lines, "\n"))
				}
			}
		case acp2.ToolCallContentTerminal:
			termID = string(v.TerminalID)
		}
	}
	return strings.Join(parts, "\n"), termID
}

// Daemon MCP resolution & session startup for ACP ----------------------------

func (d *Daemon) resolveACPMCPServers(ctx context.Context, launch *agentspec.Launch, sessionID, parent string) ([]agent.Server, func()) {
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	servers := d.resolveExternalServers(rctx, launch.ContextServers)
	release := func() {}
	hasAgentMCP := d.projectAgents.url != "" || d.projectAgents.socket != ""
	if hasAgentMCP {
		var builtin agent.Server
		builtin, release = d.projectAgents.server(d.ctx, d.hookBinary, sessionID, parent)
		// Always prefer the stdio bridge for Mako's built-in MCP server on ACP
		// so session bearer tokens stay in the 0600 token file rather than HTTP
		// headers or process environments.
		if builtin.Command != "" {
			builtin.URL, builtin.BearerToken = "", ""
		}
		if d.agentMCPEnabled(launch.ContextServers) {
			servers = append(servers, builtin)
			if d.projectAgents.cliSocket != "" {
				launch.SetEnv("AGENT_MAKO_SOCKET", d.projectAgents.cliSocket)
			}
		}
	}
	if agent.HasLoopbackURL(servers) {
		agent.EnsureLocalProxyBypass(&launch.Launch)
	}
	return servers, release
}

// startACPSession starts a headless session backed by an ACP bridge.
//
// The headless Session and its MCP peer are registered BEFORE calling
// startACPBridge (and rolled back on failure) so ACP agents that connect to
// Mako's built-in MCP server during session/new complete the MCP handshake
// without deadlocking on peer.ready, and so early crash/update events always
// observe a live Session.
func (d *Daemon) startACPSession(
	ctx context.Context,
	id string,
	req *protocol.OpenSession,
	launch *agentspec.Launch,
	previous savedSession,
	existed bool,
	parent, parentNode, pluginID string,
	pinnedRepo, pinnedRemote *string,
	extraDirs []string,
	sandboxHome string,
) (*session.Session, error) {
	if s, err := d.claimStart(ctx, id); s != nil || err != nil {
		return s, err
	}
	defer d.endStart(id)

	if launch.Shown == nil {
		launch.Shown = slices.Clone(launch.Command)
	}
	mcpServers, cleanup := d.resolveACPMCPServers(ctx, launch, id, parent)
	if parentNode != "" {
		d.projectAgents.setParentNode(id, parentNode)
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return nil, err
	}

	var box *sandbox.Spec
	if launch.Sandbox != "" {
		spec, removeTemp, err := d.newSandbox(id, req.GetAgent(), launch.Sandbox, sandboxRoots(req.GetProject(), extraDirs), sandboxHome, &launch.Launch)
		if err != nil {
			cleanup()
			return nil, err
		}
		box = spec
		prevCleanup := cleanup
		cleanup = func() {
			prevCleanup()
			removeTemp()
		}
	}

	makoDir, err := d.configDir()
	if err != nil {
		cleanup()
		return nil, err
	}
	conversationID := previous.Info.GetConversationId()
	if conversationID == "" {
		conversationID = conversationUUID()
	}
	// Only reuse previous.TranscriptPath if it is a Mako-owned .acp.jsonl file
	// so switching a saved agent from PTY to ACP never corrupts a native PTY log.
	transcriptPath := ""
	if acp.IsLogPath(previous.TranscriptPath) {
		transcriptPath = previous.TranscriptPath
	} else {
		transcriptPath = acp.LogPath(makoDir, conversationID)
	}
	resumeACPID := ""
	if existed {
		resumeACPID = previous.ACPSessionID
	}

	var bridgeRef atomic.Pointer[acpBridge]
	s, err := session.StartHeadless(session.Spec{
		ID:       id,
		NodeID:   d.config().NodeID,
		Agent:    req.GetAgent(),
		Profile:  req.GetProfile(),
		Project:  req.GetProject(),
		Command:  launch.Command,
		Shown:    launch.Shown,
		Env:      launch.Env,
		Cols:     uint16(req.GetCols()),
		Rows:     uint16(req.GetRows()),
		Worktree: req.GetWorktree(),
		OnChange: d.pokeStatus,
		Caps:     acp.Caps,
		OnClose: func() error {
			if b := bridgeRef.Load(); b != nil {
				return b.Close()
			}
			return nil
		},
	})
	if err != nil {
		cleanup()
		return nil, err
	}
	s.SetConversation(conversationID, transcriptPath)
	if existed {
		s.SetName(previous.Info.GetName())
		s.SetTitle(previous.Info.GetTitle())
	}

	// Register session and unblock MCP peer readiness before session/new so
	// ACP agents that initialize MCP servers synchronously during session/new
	// can complete the handshake immediately.
	d.sessions.add(s)
	peer := d.projectAgents.activate(s)
	rollbackSession := func() {
		d.sessions.remove(id)
		_ = s.Close()
		cleanup()
	}

	bridge, err := d.startACPBridge(
		ctx, s, id, req.GetAgent(), req.GetProject(), extraDirs, *launch, box,
		mcpServers, conversationID, transcriptPath, resumeACPID,
	)
	if err != nil {
		rollbackSession()
		return nil, err
	}
	bridgeRef.Store(bridge)

	d.sessionMu.Lock()
	curPrev, ok := d.saved[id]
	if ok != existed {
		d.sessionMu.Unlock()
		_ = bridge.Close()
		rollbackSession()
		return nil, fmt.Errorf("session %q changed while it was starting", id)
	}
	if existed {
		s.SetName(curPrev.Info.GetName())
		s.SetTitle(curPrev.Info.GetTitle())
	}
	if d.saved == nil {
		d.saved = map[string]savedSession{}
	}
	info := s.Info()
	info.Command = nil
	d.saved[id] = savedSession{
		Info:           info,
		Request:        req,
		TranscriptPath: transcriptPath,
		ACPSessionID:   bridge.acpSessionID,
		ParentID:       parent,
		ParentNodeID:   parentNode,
		PluginID:       pluginID,
		PinnedRepo:     pinnedRepo,
		PinnedRemote:   pinnedRemote,
		Sandbox:        launch.Sandbox,
	}
	if err := d.saveSessionsLocked(); err != nil {
		if existed {
			d.saved[id] = curPrev
		} else {
			delete(d.saved, id)
		}
		d.sessionMu.Unlock()
		_ = bridge.Close()
		rollbackSession()
		return nil, fmt.Errorf("save session: %w", err)
	}
	d.setACPBridge(id, bridge)
	bridge.attach(s)
	cleanupDone := make(chan struct{})
	if d.sessionCleanups == nil {
		d.sessionCleanups = map[string]chan struct{}{}
	}
	d.sessionCleanups[id] = cleanupDone
	d.sessionMu.Unlock()

	// Apply startup model/effort/mode RPCs strictly OUTSIDE d.sessionMu.
	bridge.applyStartupConfig(ctx)

	if peer != nil {
		go d.deliverAgentMessages(peer)
	}
	d.trackConversation(s)
	if parent != "" && parentNode == "" {
		d.reportProjectAgent(s, parent)
		go d.followProjectAgent(s, parent)
	}
	d.log.Info("acp session started", "id", id, "agent", req.GetAgent(), "protocol", bridge.protoVersion, "project", req.GetProject())

	if startsSession(ctx, existed) && launch.Sandbox == "" {
		d.sessionStartHooks(s)
	}
	go func() {
		defer func() {
			d.sessionMu.Lock()
			if d.sessionCleanups[id] == cleanupDone {
				delete(d.sessionCleanups, id)
			}
			d.sessionMu.Unlock()
			close(cleanupDone)
		}()
		<-s.Done()
		if launch.Sandbox == "" && s.EndUntold() {
			d.sessionEndHooks(s)
		}
		_ = bridge.Close()
		d.removeACPBridge(id, bridge)
		d.live.resetSuggestion(id)
		cleanup()
		d.releaseSession(id)
	}()
	return s, nil
}

// One-shot ACP execution (RunAgentPrompt / mako.ask) -------------------------

func (d *Daemon) runACPOneShot(
	ctx context.Context,
	req *protocol.RunAgentPrompt,
	agentName, format string,
	launch *agentspec.Launch,
	workDir string,
	extraDirs []string,
	runID, sandboxHome string,
) (*protocol.AgentPromptResult, error) {
	if len(launch.Command) == 0 {
		return nil, fmt.Errorf("agent %q has an empty command", agentName)
	}
	runCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, defaultOneShotTimeout)
		defer cancel()
	}

	var box *sandbox.Spec
	if launch.Sandbox != "" {
		spec, removeTemp, err := d.newSandbox(runID, agentName, launch.Sandbox, sandboxRoots(workDir, extraDirs), sandboxHome, &launch.Launch)
		if err != nil {
			return nil, err
		}
		defer removeTemp()
		box = spec
	}

	tempDir, err := os.MkdirTemp("", "mako-acp-oneshot-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tempDir)
	convID := conversationUUID()
	logPath := filepath.Join(tempDir, convID+acp.LogExt)

	// One-shot runs with no interactive UI: policies are evaluated (allow/deny),
	// YOLO is honored unless stripped, and any unapproved interactive prompt is
	// rejected immediately so the call never blocks indefinitely.
	bridge, err := d.startACPBridge(
		runCtx, nil, runID, agentName, workDir, extraDirs, *launch, box,
		nil, convID, logPath, "",
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = bridge.Close() }()

	// Ensure a timeout/cancellation tears down the bridge even if a v1 agent
	// ignores session/cancel.
	stopTimeoutGuard := context.AfterFunc(runCtx, func() { _ = bridge.Close() })
	defer stopTimeoutGuard()

	// Apply requested startup model, effort, or mode if advertised.
	bridge.applyStartupConfig(runCtx)

	promptText := req.GetPrompt()
	if format == "json" {
		if schema := strings.TrimSpace(req.GetJsonSchema()); schema != "" {
			promptText += "\n\nReturn valid JSON matching this schema (no markdown code fences):\n" + schema
		} else {
			promptText += "\n\nReturn valid JSON only (no markdown code fences)."
		}
	}

	var outText string
	if bridge.protoVersion == "v2" {
		v2Sess := bridge.agent.V2.Session(acp2.SessionID(bridge.acpSessionID))
		turn := v2Sess.UntilIdle(runCtx)
		if _, err := v2Sess.Prompt(runCtx, acp2.TextBlock(promptText)); err != nil {
			return nil, d.wrapACPOneShotError(agentName, err)
		}
		text, _, err := turn.Text()
		if err != nil {
			return nil, d.wrapACPOneShotError(agentName, err)
		}
		outText = text
	} else {
		turn, err := bridge.v1Sess.Prompt(runCtx, acp1.TextBlock(promptText))
		if err != nil {
			return nil, d.wrapACPOneShotError(agentName, err)
		}
		text, _, err := turn.Text()
		if err != nil {
			return nil, d.wrapACPOneShotError(agentName, err)
		}
		outText = text
	}
	return &protocol.AgentPromptResult{
		Output: strings.TrimSpace(outText),
		Format: format,
	}, nil
}

func (d *Daemon) wrapACPOneShotError(agentName string, err error) error {
	var reqErr *acpgo.RequestError
	if errors.As(err, &reqErr) && int(reqErr.Code) == int(acp1.ErrorCodeAuthenticationRequired) {
		return &protocol.CodedError{
			Code:    protocol.CodeAuthError,
			Message: fmt.Sprintf("%s requires authentication: %s", agentName, reqErr.Message),
		}
	}
	return fmt.Errorf("%s failed: %w", agentName, err)
}

// rewindACPSession forks an active ACP session that advertises session/fork.
// ACP session/fork forks from the current conversation tip (without mid-turn
// truncation), so userTurnIndex==0 starts a fresh session, tip indices fork
// and copy the Mako transcript records, and mid-conversation rewind indices
// return an explicit error instead of silently retaining later turns.
func (d *Daemon) rewindACPSession(
	ctx context.Context,
	sessionID string,
	info *protocol.SessionInfo,
	saved savedSession,
	userTurnIndex int,
) (forkedConvID, forkedPath, forkedACPSessionID string, zeroTurns bool, err error) {
	if userTurnIndex == 0 {
		return "", "", "", true, nil
	}
	b := d.acpBridge(sessionID)
	if b == nil {
		return "", "", "", false, fmt.Errorf("acp rewind requires a running %q session", info.GetAgent())
	}
	srcPath := cmp.Or(b.transcriptPath, saved.TranscriptPath)
	if srcPath != "" {
		if totalTurns := countACPUserTurns(srcPath); totalTurns > 0 && userTurnIndex < totalTurns {
			return "", "", "", false, fmt.Errorf("acp session/fork only forks from the latest turn (%d); rewind to turn 0 to start fresh", totalTurns)
		}
	}
	forkedACPID, err := b.forkSession(ctx)
	if err != nil {
		return "", "", "", false, err
	}
	makoDir, err := d.configDir()
	if err != nil {
		return "", "", "", false, err
	}
	convID := conversationUUID()
	dstPath := acp.LogPath(makoDir, convID)
	w, err := acp.OpenWriter(dstPath, convID, forkedACPID, info.GetProject(), info.GetAgent(), b.protoVersion)
	if err != nil {
		return "", "", "", false, err
	}
	if srcPath != "" {
		_ = copyACPTranscriptBody(srcPath, w)
	}
	_ = w.Close()
	return convID, dstPath, forkedACPID, false, nil
}

func countACPUserTurns(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	count := 0
	for sc.Scan() {
		var rec struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) == nil && rec.Type == "user" {
			count++
		}
	}
	return count
}

func copyACPTranscriptBody(srcPath string, dst *acp.Writer) error {
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var rec acp.Record
		if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.Type == "header" || rec.Type == "" {
			continue
		}
		if err := dst.Append(rec); err != nil {
			return err
		}
	}
	return sc.Err()
}

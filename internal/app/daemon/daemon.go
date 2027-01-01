package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/agent/decision"
	"github.com/ironpark/mako/internal/agent/policy"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/skills"
	"github.com/ironpark/mako/internal/agent/textgen"
	"github.com/ironpark/mako/internal/agent/usage"
	"github.com/ironpark/mako/internal/app/daemon/acpbridge"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/customactions"
	"github.com/ironpark/mako/internal/dev/codesearch"
	"github.com/ironpark/mako/internal/dev/forge"
	mcpresolver "github.com/ironpark/mako/internal/dev/mcp/resolver"
	"github.com/ironpark/mako/internal/mesh/device"
	"github.com/ironpark/mako/internal/mesh/knownnodes"
	"github.com/ironpark/mako/internal/mesh/meshroute"
	"github.com/ironpark/mako/internal/mesh/meshstate"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/plugin/store"
	"github.com/ironpark/mako/internal/sys/accept"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/providervault"
	"github.com/ironpark/mako/internal/sys/repotrust"
	"github.com/ironpark/mako/internal/sys/secretref"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/internal/wire/uiblock/agentstore"
)

// peerTTL drops a discovered node that has not been seen for this long.
const peerTTL = 5 * time.Minute

// Daemon serves front-ends on its Unix socket, and peers over IVNP.
type Daemon struct {
	// program is run in place of the process of each agent and terminal, nil
	// but in tests.
	program session.Program

	cfgMu   sync.Mutex
	cfgSnap atomic.Pointer[config.Config]
	log     *slog.Logger
	dir     string // the configuration directory; Run sets config.Dir() when empty
	// attachments are the branches files are attached on.
	attachments attachmentStore
	// pullRequestsTold wakes watchPullRequests as an agent tells of one.
	pullRequestsTold chan struct{}
	unkept           unkeptWork // what became of agents' work and is not saved yet

	loggedCommands loggedCommands // the commands agents' logs name
	live           liveHub        // the replies streaming, by session
	mods           modLinks       // the links with the sessions' mods
	followUps      followUps      // see followup.go
	prompting      prompting      // the sessions whose first prompt is being typed
	liveSocket     string         // where they are posted; "" before it listens
	liveTokens     sessionTokens  // per-session 256-bit random tokens for live socket auth
	liveRun        string         // the folder of the live socket and live token files; "" before it listens

	storeInitOnce      sync.Once
	sessionStore       *sessionstore.Store
	auxMu              sync.Mutex  // guards daemon-side auxiliary maps (recoveryErrs, sandboxedWorktrees, ompRPCBridges)
	hosts              hostHub     // the sessions' hosts, for their subscribers
	exitingForShutdown atomic.Bool // set on graceful shutdown before closing sessions so WasRunning is preserved
	hintSaveMu         sync.Mutex
	hintSaveTimer      *time.Timer
	hintSaveDirty      bool
	// recoveryErrs are why boot left sessions as saved, unresolved: each
	// one's opening fails saying so. Guarded by auxMu.
	recoveryErrs map[string]error
	// confinement confines sandboxed launches; nil is the system's
	// workspace sandbox (see workspaceSandbox).
	confinement launchgate.Confinement
	// sandboxedWorktrees remembers canonical paths of worktrees that hosted a
	// sandboxed session even after closeSession removes it from saved, so
	// removeWorktreeLocal and session_close_cmd never run unsandboxed hooks in
	// them. Persisted to sandboxed-worktrees.json. Guarded by auxMu.
	sandboxedWorktrees          map[string]bool
	sandboxedWorktreesPersisted map[string]bool
	sandboxedWorktreesPath      string
	sandboxedWorktreesBroken    bool
	worktreeHooks               worktreeHookManager

	sessions       *registry
	cpuMeter       cpuMeter // what each process ListSessionProcesses listed had used, to measure from
	codexOnce      sync.Once
	codex          *codexbridge.Manager
	acpOnce        sync.Once
	acp            *acpbridge.Manager
	acpImportMu    sync.Mutex
	ompRPCBridges  map[string]*ompRPCBridge // guarded by auxMu
	goalActions    goalActionGuard
	sideQuestions  sideQuestionGuard
	requests       requestStreams // the request streams being served
	cleanupMu      sync.Mutex
	cleanups       map[*session.Session]chan struct{}
	conversations  conversations
	approvals      approvals
	turns          turnCheckpoints    // whether each session's turn has its checkpoint; see checkpoints.go
	layouts        windowLayouts      // the window layouts' changes staged here, and what is node-local of them; see layouts.go
	clientActions  clientRegistry     // connected UI clients and opt-in remote actions; see client_actions.go
	links          agentLinks         // the projects whose agents may message each other; see project_links.go
	metaPromptAsks metaPromptAsks     // the meta prompts agents ask the user to save; see agent_metaprompts.go
	secretAsks     secretAsks         // the secrets agents ask the user for, waiting; see agent_secrets.go
	secrets        sessionSecrets     // the secrets the user gave sessions, held in memory alone; see agent_secrets.go
	closed         closedSessions     // sessions closed lately, to reopen; see closed_sessions.go
	reqEnv         sessionRequestEnvs // ephemeral OpenSession.Env held in memory alone; see req_env.go
	openTargets    openTargetHub      // remote URL/file open subscribers and peer watches; see open_targets.go
	routines       routineRunner      // the routines' files and the runs they start; see routines.go
	peers          *peerTable
	known          *knownnodes.Book // which peer is which node
	ssh            *sshManager

	// ln is the socket front-ends reach the daemon on, at socket; only
	// this user can.
	ln             net.Listener
	socket         string
	dirLock        *DirLock           // exclusive MAKO_HOME lock, when acquired before Run
	ready          chan struct{}      // closed once the listener is up; see Ready
	cancel         context.CancelFunc // cancels Run after the shutdown reply is written
	shutdownMu     sync.Mutex         // serialize local shutdown requests
	limitsMu       sync.Mutex
	limitsOverride config.Limits
	sessionSlotMu  sync.Mutex
	startingSlots  map[string]int
	ahpClients     atomic.Int32

	mu         sync.Mutex
	dynCapsMu  sync.Mutex       // serializes refreshSessionDynamicCaps transitions per daemon
	probes     agent.ProbeCache // binary-stat cached CLI capability probes
	ahpRunner  AHPRunner        // registered by desktop/daemon binaries; nil on mobile
	ahpAddr    string           // bound TCP address of AHP endpoint, "" when off
	ahpStopped bool             // the AHP endpoint stopped or failed to start

	// p2p links this daemon to its peers over IVNP; nil when it is off
	// or could not start, leaving the daemon to itself.
	p2p    *p2p.Host
	p2pPtr atomic.Pointer[p2p.Host]
	p2pErr atomic.Pointer[string]
	// keyPrint and ownerPrint are the fingerprints of the host's own key
	// and of the SSH key vouching for it.
	keyPrint, ownerPrint string
	access               accessRequests            // the peers asking to be let in
	pairing              pairing                   // the pairing code waiting to be read
	heads                heads                     // the projects' branches
	snapCache            snapshotTreeCache         // on-demand temp-index snapshot cache for latest_turn diffs
	remote               peerReports               // what peers say of their sessions and routes; see routes.go
	held                 meshroute.Held            // the mesh\'s sessions as last read; see routes.go
	router               meshroute.Router          // how it reaches the nodes; see routing
	changes              notifier                  // tells watching front-ends what changed
	statusPoke           chan struct{}             // a session's status changed; see watchState
	workspace            workspaces                // the spaces, projects and layouts; see workspace.go
	pluginConfigSync     pluginConfigSync          // plugin registries, installs, disabled & non-secret settings; see plugin_config_sync.go
	agentSync            agentConfigSync           // agent definitions, MCP servers, skills & meta prompts; see agent_sync.go
	configSyncWG         sync.WaitGroup            // background config-sync goroutines awaited on shutdown
	fetching             map[string]bool           // the peers whose workspace is being asked for
	syncingPluginDB      map[string]bool           // the peers whose plugin DB sync is in flight
	syncingPluginConfig  map[string]*peerSyncState // the peers whose plugin config sync is in flight
	syncingAgentConfig   map[string]*peerSyncState // the peers whose agent config sync is in flight
	projects             projectStore              // the projects of several folders; see projects.go
	linking              map[string]*linkTry       // peer ID -> how its link is being made, until one holds
	stateSenders         stateSenders              // coalesced per-peer state senders; see mesh.go
	stateEncoder         *meshstate.Encoder        // what the peers are sent
	ctx                  context.Context           // Run's, for work that outlasts a request

	kinds  map[string]device.Kind // the kinds of device; see devices.go
	claims claims                 // the devices of this node lent to others
	leases leases                 // the devices this node borrows

	agentFile     agentFile
	agentInfoSeen agentInfoSeen
	actionsMu     sync.Mutex
	customActions *customactions.Engine // lightweight QuickJS actions.js runtime; see custom_actions.go
	plugins       *plugin.Manager       // the node's plugins; see plugins.go
	pluginsDir    string                // the folder they are read from
	store         *store.Store          // the registries the plugins are installed from; see pluginstore.go
	// titleJobs tracks each session's in-flight adaptive title refresh so a
	// newer prompt cancels the superseded call before starting its own.
	titleMu          sync.Mutex
	titleTickets     uint64
	titleJobs        map[string]adaptiveTitleJob
	decisionsMu      sync.Mutex
	textModelSetMu   sync.Mutex              // serializes SetTextModel vault + config transitions
	vault            *providervault.Vault    // shared provider API key vault; see decisions.go
	decisions        *decision.Store         // decision models; see decisions.go
	textGen          *textgen.Client         // lightweight text-generation client; see textmodel.go
	textGenSem       chan struct{}           // bounds concurrent async session auto-title calls
	branchBreaker    *textgen.CircuitBreaker // protects sync branch slug generation from cold/dead providers
	textModelWarnKey string                  // last invalid text_model warning key logged once
	usageMu          sync.Mutex
	usage            *usage.Collector        // global account quota collector; see account_usage.go
	analytics        *usage.AnalyticsScanner // time-bucketed usage analytics scanner; see account_usage.go
	agentUI          *agentstore.Store       // the blocks agents show; see agent_ui.go
	codeSearchMu     sync.Mutex
	codeSearch       *codesearch.Pool      // shared cached ggrep index pool for Code Mode & Meta Prompts
	uiWatched        onceSet               // the sessions whose end closes their blocks
	mcp              *mcpresolver.Resolver // nil without a configuration directory
	projectAgents    projectAgents
	sessionInst      sessionInstructions // composed session instructions & native delivery state; see instructions.go
	leads            leadFollows

	// repoTrust keeps the command files of repositories the user trusts,
	// in the configuration directory; see repo_trust.go. nil before Run,
	// which trusts nothing.
	repoTrust *repotrust.Store
	// promotions is the token-keyed COW durable ledger (<makoDir>/promotions.json)
	// tracking in-flight and orphaned worktree promotions (Invariants I4, I5, I6).
	promotions *PromotionLedger
	pprof      pprofServer
	jsRuntime  jsRuntimeState
	// secretRefs reads the secret references of the configuration's
	// environments; see secret_refs.go.
	secretRefs secretref.Resolver
	// mcpExecs counts the launches of each session's MCP servers that read
	// secret references; see secret_refs.go.
	mcpExecs mcpExecLimit
	// hookRuns are the sessions' lifecycle hooks waiting and running; see
	// lifecycle.go.
	hookRuns hookRuns

	coreBinary    string
	coreBuildHash string
	coreSearch    core.BinarySearch
	hookBinary    string // the program agents run as their hook; see HookMain
	hookCommand   string // the shell command agents run as their hook; "" for none
	// hookTokens holds each session's 256-bit random hook token; see hookToken.
	hookTokens     sessionTokens
	hookRun        string                      // the folder of the hook socket and the sessions' token files; "" before it listens
	hookRefusals   hookRefusals                // the hook connections refused, logged now and then
	oneShotHooksMu sync.Mutex                  // guards oneShotHooks
	oneShotHooks   map[string]oneShotHookScope // ephemeral PreTool hook scopes for active RunAgentPrompt runs
	preToolAudit   *policy.AllowCoalescer      // coalesces high-frequency PreTool ActionAllow audit writes
	mcpLeases      sharedMCPLeaseManager       // per-session leases for shared MCP configs (e.g. agy mcp_config.json)
	// statusCommand is the one Claude runs as its status line, which
	// reports the account's limits; "" for none.
	statusCommand string
	// clipTools is the folder of the clipboard tools put first in a
	// session's PATH; see clipboard.go. "" for none.
	clipTools string
	// sshAgentProxy is the daemon's filtered SSH-agent proxy Unix socket path
	// for workspace-ssh sandboxes; "" before listenSSHAgentProxy starts.
	sshAgentProxy    string
	sessionSSHAgents dynamicSSHAgents
	forwards         remoteForwards

	fileWatcher       FileWatcher
	socketControl     func(network, address string, c syscall.RawConn) error
	mdnsAdvRefresh    chan struct{}
	mdnsBrowseRefresh chan struct{}
	tailscaleRefresh  chan struct{}
	staticWake        chan struct{} // closed and replaced under mu to wake keepStatic sleepers
	// resolveStaticInfo stands in for p2p.ResolveInfoWithControl in tests;
	// nil in production.
	resolveStaticInfo func(ctx context.Context, target string) (p2p.ProbeResult, []string, error)
	mobile            bool
	lanOnly           bool
}

// SetMobile marks this daemon as running inside the Android/mobile app so IVNP
// uses ParticipationClient + WithOutboundOnly() with zero listening sockets.
func (d *Daemon) SetMobile(v bool) { d.mobile = v }

// SetSocketControl installs an optional OS socket control hook (such as
// Android Network.bindSocket) on the embedded IVNP router and local probes.
// Must be called before Run.
func (d *Daemon) SetSocketControl(fn func(network, address string, c syscall.RawConn) error) {
	d.socketControl = fn
}

// SetLANOnly restricts IVNP to a single loopback/direct LAN network with no
// internet overlay or reseed traffic, used by in-process test harnesses.
func (d *Daemon) SetLANOnly(v bool) { d.lanOnly = v }

// SetCoreSearch sets how far Run looks for the mako-core executable. A
// daemon looks no further than the one MAKO_CORE_BIN names or the one beside
// its program, and runs its sessions in its own process with neither: the
// mako-core installed on the machine is another build than that of a
// program that carries a daemon, a test's among them, and the sessions it
// hosts outlive that daemon. makod, installed with its core, also takes the
// one on PATH. Must be called before Run.
func (d *Daemon) SetCoreSearch(s core.BinarySearch) { d.coreSearch = s }

// New builds a daemon from configuration.
func New(cfg *config.Config, log *slog.Logger) *Daemon {
	if log == nil {
		log = slog.Default()
	}
	snap := cloneConfig(cfg)
	known := knownnodes.New(log)
	d := &Daemon{
		known:        known,
		log:          log,
		sessionStore: sessionstore.New(snap.NodeID, log),
		sessions:     newRegistry(),
		peers:        newPeerTable(known),
		stateEncoder: meshstate.NewEncoder(log),
		promotions:   newPromotionLedger(),
		linking:      map[string]*linkTry{},
		ctx:          context.Background(),
		ready:        make(chan struct{}),
		mcp:          newResolver(log),
		preToolAudit: policy.NewAllowCoalescer(0),
		fileWatcher:  defaultFileWatcher(),
		// One poke waits however many sessions change before watchState
		// takes it.
		statusPoke:        make(chan struct{}, 1),
		mdnsAdvRefresh:    make(chan struct{}, 1),
		mdnsBrowseRefresh: make(chan struct{}, 1),
		tailscaleRefresh:  make(chan struct{}, 1),
		pullRequestsTold:  make(chan struct{}, 1),
		staticWake:        make(chan struct{}),

		hookBinary: hookProgram,
	}
	d.cfgSnap.Store(snap)
	d.hosts.seq.Store(1 << hostEpochShift) // until Run loads the last run's
	d.kinds = deviceKinds(snap, d.sandboxDenyLoopbackPort)
	d.sessions.afterClose = d.waitAllSessionCleanups
	d.ssh = newSSHManager(d)
	d.agentUI = agentstore.New(d.changes.fireAgentBlocks)
	d.workspace.isSSHSession = d.isLocalSSHSession
	d.projectAgents.messages.isSSHSession = d.isLocalSSHSession
	d.projectAgents.messages.started = d.startedAgent
	d.projectAgents.messages.linkHolds = d.messageLinkHolds
	return d
}

func (d *Daemon) config() *config.Config {
	if cfg := d.cfgSnap.Load(); cfg != nil {
		return cfg
	}
	return config.Default()
}

func (d *Daemon) updateConfig(fn func(*config.Config)) {
	d.cfgMu.Lock()
	defer d.cfgMu.Unlock()
	next := cloneConfig(d.cfgSnap.Load())
	fn(next)
	d.cfgSnap.Store(next)
}

// Ready is closed once Run is listening, after which Addr is valid. A Run
// that fails to listen returns its error without closing it.
func (d *Daemon) Ready() <-chan struct{} { return d.ready }

// Socket is the socket the daemon listens on. Valid after Ready.
func (d *Daemon) Socket() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.socket
}

func (d *Daemon) setSocketPath(s string) {
	d.mu.Lock()
	d.socket = s
	d.mu.Unlock()
}

// Self describes this daemon as a node record for local callers.
func (d *Daemon) Self() *protocol.Node {
	return d.selfForCaller(false)
}

// selfForCaller builds this daemon's node record. Local-only diagnostic fields
// (agent_sync_conflicts and AgentInfo.sync_conflict) are populated exclusively
// for local front-end callers (!forPeer) and omitted for all peer/plugin paths.
func (d *Daemon) selfForCaller(forPeer bool) *protocol.Node {
	return d.selfWithAgents(forPeer, d.agentInfoForCaller(forPeer))
}

func (d *Daemon) selfWithAgents(forPeer bool, agents []*protocol.AgentInfo) *protocol.Node {
	cfg := d.config()
	node := &protocol.Node{
		Id:         cfg.NodeID,
		Name:       cfg.Name,
		Addr:       d.addr(),
		Os:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		Version:    config.Version,
		Source:     "self",
		LastSeen:   timestamppb.Now(),
		Revision:   protocol.Revision,
		Agents:     agents,
		PeerId:     d.peerID(),
		Multiaddrs: d.multiaddrs(),
		Key:        d.keyPrint,
		Owner:      d.ownerPrint,
		// What tells a node that reads the workspace here, without merging
		// it, that it changed: a phone, which lets no one in.
		WorkspaceDigest: d.workspace.currentDigest(),
		Projects:        d.projects.get(),
		P2PError:        d.p2pError(),
	}
	if forPeer && cfg.P2P.RelayedOnly {
		node.Addr, node.Multiaddrs = "", nil
	}
	if !forPeer {
		node.AgentSyncConflicts = d.agentSync.conflictsMap()
	}
	return node
}

func (d *Daemon) p2pError() string {
	if p := d.p2pErr.Load(); p != nil {
		return *p
	}
	return ""
}

// publicSelf is this daemon as it shows itself to a node it does not let
// in: without the agents it can launch, or its workspace's digest.
func (d *Daemon) publicSelf() *protocol.Node {
	self := d.selfWithAgents(true, nil)
	self.Addr, self.Multiaddrs = "", nil
	self.Projects = nil
	self.WorkspaceDigest = nil
	self.P2PError = ""
	return self
}

// HoldLock transfers ownership of an already-acquired MAKO_HOME directory lock
// to the daemon so Run releases it on exit without re-locking.
func (d *Daemon) HoldLock(l *DirLock) {
	d.dirLock = l
}

// Run serves until ctx is cancelled.
func (d *Daemon) Run(ctx context.Context) error {
	dir := d.dir
	if dir == "" {
		var err error
		if dir, err = config.Dir(); err != nil {
			return err
		}
		// Kept, so what reads d.dir later reads the folder this daemon
		// runs on, not "", which reads as none.
		d.dir = dir
	}
	lock := d.dirLock
	d.dirLock = nil
	if lock != nil && lock.Dir() != filepath.Clean(dir) {
		// Taken before the login shell's environment was read, which then
		// named another directory: the lock belongs on the one served.
		lock.Release()
		lock = nil
	}
	if lock == nil {
		var err error
		if lock, err = LockDir(dir); err != nil {
			return err
		}
	}
	defer lock.Release()
	d.repoTrust = repotrust.Open(dir)
	run, err := config.RunDir(dir)
	if err != nil {
		return err
	}
	// Stage 1. Pin the helper executable under the directory lock. Embedded
	// daemons and unit tests without a helper executable use direct sessions.
	dst, hash, err := core.PrepareBinary(run, d.coreSearch)
	if err != nil {
		if !errors.Is(err, exec.ErrNotFound) || (hookProgram != "" && !d.mobile) {
			return err
		}
	} else {
		d.coreBinary, d.hookBinary, d.coreBuildHash = dst, dst, hash
		// Agents keep the helper's path in their own files (hook commands,
		// agy's shared mcp_config.json): name the build-independent link
		// so those files read the same after an update.
		if stable, err := core.LinkStable(dst); err == nil {
			d.hookBinary = stable
		} else {
			d.log.Warn("core: no stable helper link; agents name this build", "err", err)
		}
	}

	// Stage 2. Load all state consumed by session activation.
	if err := d.loadSessions(dir); err != nil {
		return err
	}
	// Runs last: whatever the sessions' ends journaled, and a write that
	// failed, is on disk before the daemon exits.
	defer func() {
		if err := d.flushSessions(); err != nil {
			d.log.Warn("sessions: launch history not saved at exit", "err", err)
		}
	}()
	d.loadSandboxedWorktrees(dir)
	d.worktreeHooks.load(dir)
	if err := d.hosts.load(dir, func(id string) bool { return d.storeSessions().HasRecord(id) }); err != nil {
		return err
	}
	defer func() {
		d.stopHosts()
		if err := d.hosts.flush(); err != nil {
			d.log.Warn("session host: drafts not saved", "err", err)
		}
	}()
	cfg := d.config()
	if err := d.keptLoaded(d.workspace.load(dir, cfg.NodeID)); err != nil {
		return err
	}
	if err := d.keptLoaded(d.pluginConfigSync.load(dir, cfg.NodeID)); err != nil {
		return err
	}
	if err := d.keptLoaded(d.agentSync.load(dir, cfg.NodeID)); err != nil {
		return err
	}
	d.layouts.load(dir)
	d.projects.load(dir)
	d.syncWorkspaceProjects()
	defer func() {
		if d.agentUI != nil {
			d.agentUI.Shutdown()
		}
	}()
	defer d.uiWatched.stopAndWait()
	defer d.waitAllSessionCleanups()
	defer d.sessions.detachAll()
	defer d.detachAllCodexBridges()
	// Runs once the ACP bridges are detached, which record catalogs until
	// then, and is set before Stage 3, so that every return after it waits.
	defer d.acpMgr().CloseCatalog()
	defer d.detachAllACPBridges()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	d.ctx = ctx
	d.cancel = cancel
	// The lifecycle hooks and worktree hooks running end with ctx, and are
	// waited for.
	defer func() {
		cancel()
		d.hookRuns.closeAndWait()
		d.worktreeHooks.closeAndWait()
	}()
	// The requests being served end, and are waited for, before the sessions
	// are detached: a session one of them opens is detached with the rest.
	defer d.sessionSSHAgents.closeAll()
	defer d.forwards.closeAll()
	defer d.closeCodeSearch()
	defer d.requests.closeAndWait()
	if err := d.projectAgents.messages.load(dir); err != nil {
		return err
	}
	d.projectAgents.messages.start(ctx)
	if err := d.keptLoaded(d.links.load(dir)); err != nil {
		return err
	}
	defer func() {
		if err := d.projectAgents.messages.close(); err != nil {
			d.log.Warn("agent messages flush failed", "err", err)
		}
	}()
	if err := d.bindHookTokenDir(run); err != nil {
		return err
	}
	if err := d.bindLiveTokenDir(run); err != nil {
		return err
	}
	if err := d.projectAgents.bindTokenDir(run); err != nil {
		return err
	}
	d.configurePlugins(dir)
	// Stage 3. Recover controllers before collecting any credentials.
	// Also scan the pre-unification $TMPDIR fallback directory if it already
	// exists and is user-owned, so upgrading a running daemon with a long
	// MAKO_HOME never strands live cores.
	legacyRun := ""
	if cand := makoenv.LegacyRunDir(dir); cand != "" && cand != run && makoenv.IsSecureExistingDir(cand) {
		legacyRun = cand
	}
	d.mcpLeases.load(run)
	liveIDs, liveMetas, quarantine, err := d.reattachCoresWithLegacy(ctx, run, legacyRun)
	if err != nil {
		return err
	}

	// Stage 4. Collect only artifacts without a surviving owner.
	plan := newCoreGCPlan(d.coreBuildHash, slices.Collect(maps.Keys(liveIDs)), liveMetas, quarantine)
	if err := plan.run(run); err != nil {
		d.log.Warn("core artifact GC had errors", "err", err)
	}
	d.mcpLeases.gc(run, plan.keepSessionIDs)
	if err := gcOMPRPCMCP(run); err != nil {
		d.log.Warn("OMP RPC MCP artifact cleanup had errors", "err", err)
	}
	if legacyRun != "" {
		if err := plan.run(legacyRun); err != nil {
			d.log.Warn("legacy core artifact GC had errors", "err", err)
		}
	}
	d.reconcilePromotions(ctx)

	// Stage 5. Expose the recovered sessions to helpers and front-ends.
	if len(liveIDs) > 0 {
		d.approvals.setBootWatchGrace(time.Now().Add(10 * time.Second))
	}
	d.listenHooks(ctx, run)
	d.listenLive(ctx, run)
	d.listenSSHAgentProxy(ctx, run)
	if err := d.listenAgentMCP(ctx, run); err != nil {
		return err
	}
	defer func() {
		cancel()
		d.links.closeAndWait()
	}()
	d.resumeLinks()
	d.cleanLegacyInstalls()
	pluginsDone := d.startPlugins(ctx, dir)
	d.startCustomActions(ctx)
	d.captureLocalPluginConfig()
	d.captureLocalAgentConfig()
	d.pluginConfigSync.applyWanted()
	d.configSyncWG.Go(func() { applyWhenWanted(ctx, d.pluginConfigSync.wake, d.applyPluginConfigSync) })
	defer func() {
		cancel()
		d.closeCustomActions()
		<-pluginsDone
		d.configSyncWG.Wait()
		d.conversations.stopAndWait()
	}()
	socket := filepath.Join(run, "daemon.sock")
	d.setSocketPath(socket)
	d.p2pErr.Store(nil)
	if !cfg.P2P.Disabled {
		if err := d.startP2P(ctx, dir); err != nil {
			msg := err.Error()
			d.p2pErr.Store(&msg)
			d.log.Warn("IVNP did not start; this daemon has no peers", "err", err)
		} else {
			defer func() {
				d.p2pPtr.Store(nil)
				_ = d.p2p.Close()
			}()
		}
	}
	if !d.lanOnly && meshRecordStale(cfg.P2P, dir) {
		// A mesh-router.json left from a mesh would hand out a router gone.
		if err := config.RemoveMeshRouterFile(dir); err != nil {
			d.log.Warn("could not remove the mesh RouterInfo of a mesh left", "err", err)
		}
	}
	d.ssh.start(ctx, run, cfg.SSHHosts)
	defer d.ssh.close()
	defer d.openTargets.closeAndWait()
	d.syncPprof()
	defer d.pprof.close()
	d.syncJSRuntime()
	d.ln, err = transport.Listen(socket)
	if err != nil {
		d.setSocketPath("")
		return err
	}
	defer d.ln.Close()
	d.log.Info("daemon listening", "socket", socket, "node", cfg.NodeID, "name", cfg.Name)
	close(d.ready)

	var wg sync.WaitGroup
	wg.Go(func() { d.syncBuiltinSkills(ctx) })
	wg.Go(func() { d.warmContextServers(ctx) })
	wg.Go(func() { d.serve(ctx) })
	wg.Go(func() { d.discover(ctx) })
	wg.Go(func() { d.maintain(ctx) })
	wg.Go(func() { d.watchState(ctx) })
	wg.Go(func() { d.runRoutines(ctx) })
	wg.Go(func() { d.autoRestoreSessions(ctx) })
	wg.Go(func() { d.expireAttachments(ctx) })
	wg.Go(func() { d.watchPullRequests(ctx, forge.PullRequestState) })
	var ahpWG sync.WaitGroup
	if cfg.AHP.Listen != "" {
		ahpWG.Go(func() { d.serveAHP(ctx, dir, run, cfg.AHP) })
	}

	<-ctx.Done()
	d.exitingForShutdown.Store(true)
	d.captureSessionsForShutdown()
	ahpWG.Wait()
	_ = d.ln.Close()
	wg.Wait()
	return nil
}

// serve takes front-ends' connections on the socket, one request stream
// to a connection.
func (d *Daemon) serve(ctx context.Context) {
	accept.Loop(ctx, d.ln, d.log, func(conn net.Conn) {
		go d.serveRequests(ctx, transport.NewStream(conn), false, "stream")
	})
}

// serveStream handles one request stream: from a front-end on the socket,
// which only this user can reach, or from a peer this daemon lets in, on
// IVNP. The first frame must be a hello.
func (d *Daemon) serveStream(ctx context.Context, stream *transport.Stream, fromPeer bool) error {
	env, err := stream.Recv()
	if err != nil {
		return err
	}
	if env.Type() != protocol.TypeHello {
		return protocol.WriteError(stream, env.GetId(), errors.New("expected hello"))
	}
	hello, err := protocol.Body[*protocol.Hello](env)
	if err != nil {
		return protocol.WriteError(stream, env.GetId(), err)
	}
	if fromPeer {
		if hello.GetHops() >= maxHops {
			return protocol.WriteError(stream, env.GetId(), fmt.Errorf("request exceeded maximum mesh hops (%d)", maxHops))
		}
		ctx = withFromPeer(withHops(ctx, hello.GetHops()+1))
	}
	if err := stream.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{Node: d.selfWithAgents(fromPeer, d.recentAgentInfo(fromPeer))}); err != nil {
		return err
	}

	for {
		env, err := stream.Recv()
		if err != nil {
			return err
		}
		if env.Type() == protocol.TypeShutdownDaemon {
			if fromPeer || isExternalFrontEnd(ctx) {
				return protocol.WriteError(stream, env.GetId(), errors.New("shutdown_daemon is only allowed on the local daemon socket"))
			}
			stopped, serr := d.shutdownDaemon(stream, env)
			if serr != nil || stopped {
				return serr
			}
			continue
		}
		endDispatch, ok := d.requests.beginDispatch(stream, !isExternalFrontEnd(ctx))
		if !ok {
			return protocol.WriteError(stream, env.GetId(), sessionstore.ErrShuttingDown)
		}
		err = d.dispatch(ctx, stream, env, fromPeer)
		endDispatch()
		if err != nil {
			if isClosed(err) {
				return err
			}
			if writeErr := protocol.WriteError(stream, env.GetId(), err); writeErr != nil {
				return writeErr
			}
		}
	}
}

func (d *Daemon) shutdownDaemon(stream *transport.Stream, env *protocol.Envelope) (bool, error) {
	d.shutdownMu.Lock()
	defer d.shutdownMu.Unlock()
	if err := d.ctx.Err(); err != nil {
		return true, err
	}
	req := env.GetShutdownDaemon()
	if req.GetIfIdle() {
		busy, activeSessions, activeClients := d.tryBeginIdleShutdown(stream)
		if busy {
			return false, stream.Send(protocol.TypeShutdownDaemonResult, env.GetId(), &protocol.ShutdownDaemonResult{
				Busy:           true,
				ActiveSessions: int32(activeSessions),
				ActiveClients:  int32(activeClients),
			})
		}
	}
	// Send writes the whole response frame synchronously. Cancel even if the
	// requesting process disconnected while its sessions were closing.
	defer d.cancel()
	var closed uint32
	if req.GetKillSessions() && !req.GetIfIdle() {
		var err error
		if closed, err = d.closeShutdownSessions(); err != nil {
			return true, protocol.WriteError(stream, env.GetId(), err)
		}
	} else {
		// Capture running sessions' restore state BEFORE cancelling d.ctx so
		// ACP bridges and child processes do not race with shutdown capture.
		d.exitingForShutdown.Store(true)
		d.captureSessionsForShutdown()
	}
	return true, stream.Send(protocol.TypeShutdownDaemonResult, env.GetId(), &protocol.ShutdownDaemonResult{ClosedSessions: closed})
}

func (d *Daemon) storeSessions() *sessionstore.Store {
	d.storeInitOnce.Do(func() {
		if d.sessionStore == nil {
			d.sessionStore = sessionstore.New(d.config().NodeID, d.log)
		}
	})
	return d.sessionStore
}

func (d *Daemon) flushSessions() error {
	return d.storeSessions().Flush()
}

func (d *Daemon) closeShutdownSessions() (uint32, error) {
	// Reject any new non-close Leases before waiting out already active starts,
	// so no late OpenSession survives --kill-sessions.
	starts := d.storeSessions().BeginShutdown()
	for _, started := range starts {
		select {
		case <-started:
		case <-d.ctx.Done():
			return 0, d.ctx.Err()
		}
	}
	// A session can own both a PTY and a bridge. Count each ID once,
	// including bridges whose session is no longer registered.
	ids := map[string]bool{} // true when closeSession owns a session or journal entry
	for _, id := range d.codexMgr().SessionIDs() {
		ids[id] = false
	}
	for _, id := range d.acpMgr().SessionIDs() {
		ids[id] = false
	}
	d.auxMu.Lock()
	for id := range d.ompRPCBridges {
		ids[id] = true
	}
	d.auxMu.Unlock()
	for _, rp := range d.storeSessions().AllRuns() {
		ids[rp.SessionID] = true
	}
	for _, rec := range d.storeSessions().AllRecords() {
		if _, bridged := ids[rec.ID]; bridged {
			ids[rec.ID] = true
		}
	}
	for _, info := range d.sessions.list() {
		if _, bridged := ids[info.GetId()]; bridged || info.GetState() == protocol.StateRunning {
			ids[info.GetId()] = true
		}
	}

	var closed uint32
	var errs error
	for id, owned := range ids {
		if owned {
			// closeSession acquires LeaseClose and persists PhaseClosing
			// before issuing CLOSE, including for an unattached core.
			if err := d.closeSession(id); err != nil {
				// A concurrent close or a failed start may have removed it.
				saved := d.storeSessions().HasRecord(id) || d.storeSessions().HasRun(id)
				_, live := d.sessions.get(id)
				if saved || live {
					errs = errors.Join(errs, fmt.Errorf("close session %s: %w", id, err))
					continue
				}
				// This session may already have closed with its parent.
			}
		}
		closed++
	}
	// Finish closing bridge controllers before Run's deferred detach.
	d.closeAllCodexBridges()
	d.closeAllACPBridges()
	return closed, errs
}

// peerAllowedMessageType is the explicit fail-closed allowlist of protocol
// message types accepted over IVNP peer streams (fromPeer == true). All
// local-only management, config, policy, provider/secret, plugin-admin,
// SSH-host management, agent-home migration, and daemon-shutdown RPCs fail
// closed when absent from this allowlist.
func peerAllowedMessageType(t protocol.Type) bool {
	switch t {
	case protocol.TypeListNodes,
		protocol.TypeGetWorkspace, protocol.TypeWorkspace,
		protocol.TypeSetProjects,
		protocol.TypeRelayAgentMessage, protocol.TypeRelayPlanStart, protocol.TypeRelaySpawnAgent, protocol.TypeRelayStopAgent,
		protocol.TypeListSess, protocol.TypeWatch, protocol.TypeWatchChat,
		protocol.TypeWatchMessages, protocol.TypeSendAgentMessage,
		protocol.TypeListSessionProcesses, protocol.TypeKillSessionProcess,
		protocol.TypeOpenSession, protocol.TypeCloseSess, protocol.TypeRenameSess,
		protocol.TypeListCommands, protocol.TypeAttach,
		protocol.TypeWatchFiles, protocol.TypeListDir, protocol.TypeReadFile, protocol.TypeWriteFile, protocol.TypeStageFile,
		protocol.TypeTunnel, protocol.TypeOpenTarget, protocol.TypeWatchOpenTargets,
		protocol.TypeForwardDial, protocol.TypeRemoteForwardListen, protocol.TypeRemoteForwardAccept,
		protocol.TypeDetectSessionPorts, protocol.TypeForwardSSHAgent,
		protocol.TypeListDevices, protocol.TypeBorrow, protocol.TypeGiveBack, protocol.TypeListLeases,
		protocol.TypeClaim, protocol.TypeDeviceConn, protocol.TypeDeviceListen, protocol.TypeDeviceAccept,
		protocol.TypeGitStatus, protocol.TypeGitDiff, protocol.TypeFileOp, protocol.TypeGitLog,
		protocol.TypeGitShow, protocol.TypeGitRun, protocol.TypeGitScopedChanges, protocol.TypeGitDiffSearch, protocol.TypeGitSnapshot,
		protocol.TypeRepoTrust,
		protocol.TypeForgeList, protocol.TypeForgeView, protocol.TypeForgeRun, protocol.TypeForgeBranchStatus,
		protocol.TypeReadChat, protocol.TypeReadProjectAgents,
		protocol.TypeAnswerApproval,
		protocol.TypeSend, protocol.TypeCaptureSession, protocol.TypeWaitSession,
		protocol.TypeAnswerQuestion, protocol.TypeAnswerDialog, protocol.TypeSeeSession,
		protocol.TypeConfigureAgent, protocol.TypeSleepSession, protocol.TypeResumeSession,
		protocol.TypeListAgentModels, protocol.TypeListExternalACPSessions, protocol.TypeImportExternalACPSession,
		protocol.TypeReadAccountUsage, protocol.TypeReadUsageAnalytics, protocol.TypeListCoreProcesses, protocol.TypeKillCoreProcess, protocol.TypeRewindSession,
		protocol.TypeGoalAction, protocol.TypeAskSideQuestion, protocol.TypeOMPAction,
		protocol.TypeSetSessionParent,
		protocol.TypeSwitchSessionAgent, protocol.TypeBranchSessionFromTurn, protocol.TypePromoteToWorktree,
		protocol.TypeListWorktreeLeftovers, protocol.TypeResolveWorktreeLeftover,
		protocol.TypeListRoutines, protocol.TypeRoutineAction,
		protocol.TypeSubscribeSession, protocol.TypeSessionAction,
		protocol.TypeRunAgentPrompt,
		protocol.TypeListMetaPrompts, protocol.TypeSaveMetaPrompt, protocol.TypeDeleteMetaPrompt,
		protocol.TypeRunMetaPrompt,
		protocol.TypeListInstructions, protocol.TypeSaveInstruction, protocol.TypeDeleteInstruction,
		protocol.TypePreviewInstructions,
		protocol.TypeListCustomActions, protocol.TypeRunCustomAction,
		protocol.TypeWatchActionPrompts, protocol.TypeAnswerActionPrompt,
		protocol.TypeSearch,
		protocol.TypeWatchBlock, protocol.TypeBlockEvent, protocol.TypeListAgentBlocks, protocol.TypeListPanels,
		protocol.TypeListConnectedClients, protocol.TypeTriggerClientAction,
		protocol.TypeSyncPluginDB, protocol.TypeSyncPluginConfig, protocol.TypeSyncAgentConfig,
		protocol.TypeResize, protocol.TypeInput:
		return true
	default:
		return false
	}
}

func peerRejectedError(t protocol.Type) error {
	switch t {
	case protocol.TypeListPlugins, protocol.TypeInspectPlugin, protocol.TypePluginAction:
		return errPluginPeer
	case protocol.TypeListRegistries, protocol.TypeRegistryAction, protocol.TypeSearchPlugins, protocol.TypeInstallPlugin:
		return errStorePeer
	default:
		return fmt.Errorf("%s is only allowed on the local daemon socket", t)
	}
}

// fromPeer marks a stream from another daemon, on IVNP, rather than from
// a front-end.
func (d *Daemon) dispatch(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer {
		ctx = withFromPeer(ctx)
		if env.Type() == "" {
			return &protocol.CodedError{Code: protocol.CodeUnsupported, Message: "unsupported request"}
		}
		if !peerAllowedMessageType(env.Type()) {
			return peerRejectedError(env.Type())
		}
	}
	switch env.Type() {
	case protocol.TypeListNodes:
		if fromPeer {
			return stream.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{Nodes: d.nodesForPeer()})
		}
		return stream.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{Nodes: d.nodes()})

	case protocol.TypeAccess:
		return d.handleAccess(ctx, stream, env, fromPeer)

	case protocol.TypeGetWorkspace, protocol.TypeWorkspace:
		return d.handleWorkspace(ctx, stream, env, fromPeer)
	case protocol.TypeLayoutDecision:
		return serve(d, ctx, stream, env, protocol.TypeWorkspace, func(*protocol.LayoutDecision) (*protocol.Workspace, error) {
			return d.handleLayoutDecision(ctx, env, fromPeer)
		})

	case protocol.TypeSetProjects:
		return d.handleSetProjects(ctx, stream, env)
	case protocol.TypeRelayAgentMessage:
		return d.handleRelayAgentMessage(ctx, stream, env)
	case protocol.TypeRelaySpawnAgent:
		return d.handleRelaySpawnAgent(ctx, stream, env)
	case protocol.TypeRelayPlanStart:
		return d.handleRelayPlanStart(ctx, stream, env)
	case protocol.TypeRelayStopAgent:
		return d.handleRelayStopAgent(ctx, stream, env)

	case protocol.TypeListSess:
		return d.handleListSessions(ctx, stream, env, fromPeer)

	case protocol.TypeWatch:
		return d.handleWatch(ctx, stream, env, fromPeer)

	case protocol.TypeWatchChat:
		return d.handleWatchChat(ctx, stream, env)

	case protocol.TypeWatchMessages:
		return d.handleWatchMessages(ctx, stream, env)

	case protocol.TypeSendAgentMessage:
		return d.handleSendAgentMessage(ctx, stream, env)

	case protocol.TypeOpenSession:
		return d.handleOpenSession(ctx, stream, env)

	case protocol.TypeCloseSess:
		return d.handleCloseSession(ctx, stream, env)

	case protocol.TypeRenameSess:
		return d.handleRenameSession(ctx, stream, env)

	case protocol.TypeListCommands:
		return d.handleListCommands(ctx, stream, env)

	case protocol.TypeAttach:
		return d.handleAttach(ctx, stream, env)

	case protocol.TypeWatchFiles:
		return d.handleWatchFiles(ctx, stream, env)
	case protocol.TypeListDir:
		return d.handleListDir(ctx, stream, env)

	case protocol.TypeReadFile:
		return d.handleReadFile(ctx, stream, env)

	case protocol.TypeWriteFile:
		return d.handleWriteFile(ctx, stream, env)

	case protocol.TypeStageFile:
		return d.handleStageFile(ctx, stream, env)

	case protocol.TypeTunnel:
		return d.handleTunnel(ctx, stream, env)
	case protocol.TypeForwardDial:
		return d.handleForwardDial(ctx, stream, env)
	case protocol.TypeRemoteForwardListen:
		return d.handleRemoteForwardListen(ctx, stream, env)
	case protocol.TypeRemoteForwardAccept:
		return d.handleRemoteForwardAccept(ctx, stream, env)
	case protocol.TypeDetectSessionPorts:
		return d.handleDetectSessionPorts(ctx, stream, env)
	case protocol.TypeForwardSSHAgent:
		return d.handleForwardSSHAgent(ctx, stream, env)

	case protocol.TypeOpenTarget:
		return d.handleOpenTarget(ctx, stream, env, fromPeer)

	case protocol.TypeWatchOpenTargets:
		return d.handleWatchOpenTargets(ctx, stream, env, fromPeer)

	case protocol.TypeListDevices:
		return d.handleListDevices(ctx, stream, env, fromPeer)

	case protocol.TypeBorrow:
		return d.handleBorrow(ctx, stream, env)

	case protocol.TypeGiveBack:
		return d.handleGiveBack(ctx, stream, env)

	case protocol.TypeListLeases:
		return d.handleListLeases(ctx, stream, env)

	case protocol.TypeClaim:
		return d.handleClaim(ctx, stream, env)

	case protocol.TypeDeviceConn:
		return d.handleDeviceConn(ctx, stream, env)

	case protocol.TypeDeviceListen:
		return d.handleDeviceListen(ctx, stream, env)

	case protocol.TypeDeviceAccept:
		return d.handleDeviceAccept(ctx, stream, env)

	case protocol.TypeGitStatus:
		return d.handleGitStatus(ctx, stream, env)

	case protocol.TypeGitDiff:
		return d.handleGitDiff(ctx, stream, env)

	case protocol.TypeFileOp:
		return d.handleFileOp(ctx, stream, env)

	case protocol.TypeGitLog:
		return d.handleGitLog(ctx, stream, env)

	case protocol.TypeGitShow:
		return d.handleGitShow(ctx, stream, env)

	case protocol.TypeGitRun:
		return d.handleGitRun(ctx, stream, env)

	case protocol.TypeGitScopedChanges:
		return d.handleGitScopedChanges(ctx, stream, env)

	case protocol.TypeGitDiffSearch:
		return d.handleGitDiffSearch(ctx, stream, env)

	case protocol.TypeGitSnapshot:
		return d.handleGitSnapshot(ctx, stream, env)

	case protocol.TypeRepoTrust:
		return d.handleRepoTrust(ctx, stream, env)

	case protocol.TypeForgeList:
		return d.handleGitHubList(ctx, stream, env)

	case protocol.TypeForgeBranchStatus:
		return d.handleForgeBranchStatus(ctx, stream, env)

	case protocol.TypeForgeView:
		return d.handleGitHubView(ctx, stream, env)

	case protocol.TypeForgeRun:
		return d.handleGitHubRun(ctx, stream, env)

	case protocol.TypeReadChat:
		return d.handleReadChat(ctx, stream, env)
	case protocol.TypeReadProjectAgents:
		return d.handleReadProjectAgents(ctx, stream, env)

	case protocol.TypeAnswerApproval:
		return d.handleAnswerApproval(ctx, stream, env, fromPeer)

	case protocol.TypeSend:
		return d.handleSend(ctx, stream, env)
	case protocol.TypeCaptureSession:
		return d.handleCaptureSession(ctx, stream, env)
	case protocol.TypeWaitSession:
		return d.handleWaitSession(ctx, stream, env)
	case protocol.TypeAnswerQuestion:
		return d.handleAnswerQuestion(ctx, stream, env)
	case protocol.TypeAnswerDialog:
		return d.handleAnswerDialog(ctx, stream, env)
	case protocol.TypeSeeSession:
		return d.handleSeeSession(ctx, stream, env)
	case protocol.TypeConfigureAgent:
		return d.handleConfigureAgent(ctx, stream, env)
	case protocol.TypeSleepSession:
		return d.handleSleepSession(ctx, stream, env)
	case protocol.TypeResumeSession:
		return d.handleResumeSession(ctx, stream, env)
	case protocol.TypeListAgentModels:
		return d.handleListAgentModels(ctx, stream, env)
	case protocol.TypeListExternalACPSessions:
		return d.handleListExternalACPSessions(ctx, stream, env)
	case protocol.TypeImportExternalACPSession:
		return d.handleImportExternalACPSession(ctx, stream, env)
	case protocol.TypeReadAccountUsage:
		return d.handleReadAccountUsage(ctx, stream, env)
	case protocol.TypeReadUsageAnalytics:
		return d.handleReadUsageAnalytics(ctx, stream, env)
	case protocol.TypeListCoreProcesses:
		return d.handleListCoreProcesses(ctx, stream, env)
	case protocol.TypeListSessionProcesses:
		return d.handleListSessionProcesses(ctx, stream, env)
	case protocol.TypeKillSessionProcess:
		return d.handleKillSessionProcess(ctx, stream, env)
	case protocol.TypeKillCoreProcess:
		return d.handleKillCoreProcess(ctx, stream, env)
	case protocol.TypeRewindSession:
		return d.handleRewindSession(ctx, stream, env)
	case protocol.TypeGoalAction:
		return d.handleGoalAction(ctx, stream, env)
	case protocol.TypeAskSideQuestion:
		return d.handleAskSideQuestion(ctx, stream, env)
	case protocol.TypeOMPAction:
		return d.handleOMPAction(ctx, stream, env, fromPeer)
	case protocol.TypeSetSessionParent:
		return d.handleSetSessionParent(ctx, stream, env)
	case protocol.TypeSwitchSessionAgent:
		return d.handleSwitchSessionAgent(ctx, stream, env)
	case protocol.TypeBranchSessionFromTurn:
		return d.handleBranchSessionFromTurn(ctx, stream, env)
	case protocol.TypePromoteToWorktree:
		return d.handlePromoteToWorktree(ctx, stream, env)
	case protocol.TypeListWorktreeLeftovers:
		return d.handleListWorktreeLeftovers(ctx, stream, env)
	case protocol.TypeResolveWorktreeLeftover:
		return d.handleResolveWorktreeLeftover(ctx, stream, env)
	case protocol.TypeListRoutines:
		return d.handleListRoutines(ctx, stream, env)
	case protocol.TypeRoutineAction:
		return d.handleRoutineAction(ctx, stream, env)
	case protocol.TypeSubscribeSession:
		return d.handleSubscribeSession(ctx, stream, env)
	case protocol.TypeSessionAction:
		return d.handleSessionAction(ctx, stream, env, fromPeer)
	case protocol.TypeInspectAgentHome:
		return d.handleInspectAgentHome(ctx, stream, env)
	case protocol.TypeMigrateAgentHome:
		return d.handleMigrateAgentHome(ctx, stream, env)
	case protocol.TypeRunAgentPrompt:
		return d.handleRunAgentPrompt(ctx, stream, env)
	case protocol.TypeListProviders:
		return d.handleListProviders(ctx, stream, env, fromPeer)
	case protocol.TypeProviderAction:
		return d.handleProviderAction(ctx, stream, env, fromPeer)
	case protocol.TypeRunDecision:
		return d.handleRunDecision(ctx, stream, env, fromPeer)
	case protocol.TypeGetTextModel:
		return d.handleGetTextModel(ctx, stream, env, fromPeer)
	case protocol.TypeSetTextModel:
		return d.handleSetTextModel(ctx, stream, env, fromPeer)
	case protocol.TypeTestTextModel:
		return d.handleTestTextModel(ctx, stream, env, fromPeer)
	case protocol.TypeListPolicies:
		return d.handleListPolicies(stream, env, fromPeer)
	case protocol.TypeSetPolicies:
		return d.handleSetPolicies(stream, env, fromPeer)
	case protocol.TypeListMCPExtensionConfigs:
		return d.handleListMCPExtensionConfigs(ctx, stream, env, fromPeer)
	case protocol.TypeListMetaPrompts:
		return d.handleListMetaPrompts(ctx, stream, env, fromPeer)
	case protocol.TypeSaveMetaPrompt:
		return d.handleSaveMetaPrompt(ctx, stream, env, fromPeer)
	case protocol.TypeDeleteMetaPrompt:
		return d.handleDeleteMetaPrompt(ctx, stream, env, fromPeer)
	case protocol.TypeRunMetaPrompt:
		return d.handleRunMetaPrompt(ctx, stream, env, fromPeer)
	case protocol.TypeListInstructions:
		return d.handleListInstructions(ctx, stream, env, fromPeer)
	case protocol.TypeSaveInstruction:
		return d.handleSaveInstruction(ctx, stream, env, fromPeer)
	case protocol.TypeDeleteInstruction:
		return d.handleDeleteInstruction(ctx, stream, env, fromPeer)
	case protocol.TypePreviewInstructions:
		return d.handlePreviewInstructions(ctx, stream, env, fromPeer)
	case protocol.TypeListCustomActions:
		return d.handleListCustomActions(ctx, stream, env, fromPeer)
	case protocol.TypeRunCustomAction:
		return d.handleRunCustomAction(ctx, stream, env, fromPeer)
	case protocol.TypeWatchActionPrompts:
		return d.handleWatchActionPrompts(ctx, stream, env, fromPeer)
	case protocol.TypeAnswerActionPrompt:
		return d.handleAnswerActionPrompt(ctx, stream, env)
	case protocol.TypeTestSSHHost:
		return d.handleTestSSHHost(ctx, stream, env, fromPeer)
	case protocol.TypeInstallSSHHost:
		return d.handleInstallSSHHost(ctx, stream, env, fromPeer)
	case protocol.TypeRunDoctor:
		return d.handleRunDoctor(ctx, stream, env, fromPeer)
	case protocol.TypeExportDiagnosticBundle:
		return d.handleExportDiagnosticBundle(ctx, stream, env, fromPeer)

	case protocol.TypeSearch:
		return d.handleSearch(ctx, stream, env)

	case protocol.TypeJSCacheRequest:
		if fromPeer {
			return peerRejectedError(protocol.TypeJSCacheRequest)
		}
		return d.handleJSCache(stream, env)
	case protocol.TypeListPlugins:
		return d.handleListPlugins(ctx, stream, env, fromPeer)
	case protocol.TypeInspectPlugin:
		return d.handleInspectPlugin(stream, env, fromPeer)
	case protocol.TypePluginAction:
		return d.handlePluginAction(ctx, stream, env, fromPeer)
	case protocol.TypeWatchBlock:
		return d.handleWatchBlock(ctx, stream, env, fromPeer)
	case protocol.TypeBlockEvent:
		return d.handleBlockEvent(ctx, stream, env, fromPeer)
	case protocol.TypeListAgentBlocks:
		return d.handleListAgentBlocks(ctx, stream, env)
	case protocol.TypeListPanels:
		return d.handleListPanels(ctx, stream, env)
	case protocol.TypeWatchClientActions:
		return d.handleWatchClientActions(ctx, stream, env, fromPeer)
	case protocol.TypeListConnectedClients:
		return d.handleListConnectedClients(ctx, stream, env)
	case protocol.TypeTriggerClientAction:
		return d.handleTriggerClientAction(ctx, stream, env)
	case protocol.TypeListRegistries, protocol.TypeRegistryAction, protocol.TypeSearchPlugins, protocol.TypeInstallPlugin:
		return d.handlePluginStore(ctx, stream, env, fromPeer)
	case protocol.TypeSyncPluginDB:
		return d.handleSyncPluginDB(ctx, stream, env, fromPeer)
	case protocol.TypeSyncPluginConfig:
		return d.handleSyncPluginConfig(ctx, stream, env, fromPeer)
	case protocol.TypeSyncAgentConfig:
		return d.handleSyncAgentConfig(ctx, stream, env, fromPeer)

	case protocol.TypeResize:
		payload, err := protocol.Body[*protocol.Resize](env)
		if err != nil {
			return err
		}
		if err := d.denyPeerSSHTarget(ctx, "", payload.GetSessionId()); err != nil {
			return err
		}
		s, ok := d.sessions.get(payload.GetSessionId())
		if !ok {
			return fmt.Errorf("unknown session %q", payload.GetSessionId())
		}
		if err := d.denyPeerSession(ctx, "", payload.GetSessionId(), s.Info()); err != nil {
			return err
		}
		if err := resize(s, payload); err != nil {
			return err
		}
		return stream.Send(protocol.TypeSessionInfo, env.GetId(), s.Info())

	case protocol.TypeInput:
		payload, err := protocol.Body[*protocol.Input](env)
		if err != nil {
			return err
		}
		if err := d.denyPeerSSHTarget(ctx, "", payload.GetSessionId()); err != nil {
			return err
		}
		s, ok := d.sessions.get(payload.GetSessionId())
		if !ok {
			return fmt.Errorf("unknown session %q", payload.GetSessionId())
		}
		if err := d.denyPeerSession(ctx, "", payload.GetSessionId(), s.Info()); err != nil {
			return err
		}
		_, err = s.Write(payload.GetData())
		return err

	default:
		return &protocol.CodedError{Code: protocol.CodeUnsupported, Message: fmt.Sprintf("unsupported message %q", env.Type())}
	}
}

func isClosed(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, p2p.ErrReset)
}

// syncBuiltinSkills registers Mako's built-in authoring skills (mako-template,
// mako-plugin) into the skill directories of agents already configured or
// isolated on this node so slash commands and skill loaders find them at once.
func (d *Daemon) syncBuiltinSkills(ctx context.Context) {
	agentsMap := d.agents()
	isolate := d.isolateHome()
	for _, name := range skills.SupportedAgents {
		if ctx.Err() != nil {
			return
		}
		env := agentspec.IsolatedHomeEnvForAgent(name, isolate, agentsMap)
		for _, dir := range skills.AgentSkillsDirs(name, env) {
			if ctx.Err() != nil {
				return
			}
			parent := filepath.Dir(dir)
			if _, err := os.Stat(parent); err != nil {
				continue // skip agents not initialized on this machine
			}
			if err := skills.SyncFromOverridesDir(d.skillsDir(), dir); err != nil {
				d.log.Warn("failed to sync mako built-in skills", "agent", name, "dir", dir, "err", err)
			}
		}
	}
}

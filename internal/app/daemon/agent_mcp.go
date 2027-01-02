package daemon

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codemode"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/accept"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/wire/agentcli"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"google.golang.org/protobuf/proto"
)

const agentMCPName = "mako"
const agentMCPArg = protocol.ArgAgentMCP
const agentMCPTokenEnv = "MAKO_AGENT_MCP_TOKEN"

// agentTokenDir is the folder, beside agents.sock and agent-cli.sock, holding
// each session's agent-MCP / CLI bearer token in a 0600 file rather than in
// the agent's process environment (which any process of the same user can read
// on macOS via KERN_PROCARGS2 even from inside a sandbox).
const agentTokenDir = "agent-tokens"

// agentTokenFile is the file of session's agent-MCP / CLI token under run.
func agentTokenFile(run, session string) string {
	return filepath.Join(run, agentTokenDir, tokenFileKey(session))
}

type projectAgents struct {
	syncMu         sync.Mutex  // serializes live MCP tool and file sync across peers
	resyncNeeded   atomic.Bool // coalesces re-entrant onConfigReloaded sync requests while syncMu is held
	mu             sync.Mutex
	socket         string // the stdio bridge's Unix socket
	cliSocket      string // agent-cli.sock for the mako-msg CLI
	tokenRun       string // run dir holding agent-tokens/ for per-session token files
	peers          map[string]*agentPeer
	messages       agentMessages
	waits          map[agentWait]int       // the agents watched with watch_agent / mako-msg wait, how many times each
	watchSeq       uint64                  // monotonic watch_agent ID counter
	watches        map[string]int          // active watch_agent count per caller session
	cliWaiters     map[string]int          // active `mako-msg wait` / mod long-poll waiters per session (suppress PTY fallback)
	modPollUntil   map[string]time.Time    // grace window between mod long-poll cycles so PTY fallback never races
	remoteChildren map[string]*remoteChild // recently spawned remote children before peer NodeState catches up
	stoppedRemote  map[string]time.Time    // remote children explicitly stopped by their parent
	followedRemote sync.Map                // the remote children being followed, by session ID (followRemoteChild)
	listeners      []net.Listener
	listenerWG     sync.WaitGroup
	codemodeMu     sync.Mutex
	codemode       *codemode.Runner
}

func (p *projectAgents) addListener(ln net.Listener) {
	p.mu.Lock()
	p.listeners = append(p.listeners, ln)
	p.mu.Unlock()
}

// closeListeners closes all agent MCP/CLI listeners synchronously (unlinking
// their Unix sockets) and waits for their accept loops and active handlers to
// exit. Safe to call multiple times.
func (p *projectAgents) closeListeners() {
	p.mu.Lock()
	lns := p.listeners
	p.listeners = nil
	p.mu.Unlock()
	for _, ln := range lns {
		_ = ln.Close()
	}
	p.listenerWG.Wait()
}

type remoteChild struct {
	info      *protocol.SessionInfo
	parentID  string
	spawnedAt time.Time
}

func (p *projectAgents) setParentNode(id, parentNode string) {
	p.mu.Lock()
	if peer := p.peers[id]; peer != nil {
		peer.parentNode = parentNode
	}
	p.mu.Unlock()
}

func (p *projectAgents) recordRemoteChild(info *protocol.SessionInfo, parentID string) {
	if info == nil || info.GetId() == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.remoteChildren == nil {
		p.remoteChildren = map[string]*remoteChild{}
	}
	delete(p.stoppedRemote, info.GetId())
	p.remoteChildren[info.GetId()] = &remoteChild{
		info:      proto.CloneOf(info),
		parentID:  parentID,
		spawnedAt: time.Now(),
	}
}

func (p *projectAgents) remoteChild(id string) (*remoteChild, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rc, ok := p.remoteChildren[id]
	if !ok {
		return nil, false
	}
	return &remoteChild{
		info:      proto.CloneOf(rc.info),
		parentID:  rc.parentID,
		spawnedAt: rc.spawnedAt,
	}, true
}

// justSpawned are the agents spawned on other nodes lately, which the state of
// those may not tell of yet.
func (p *projectAgents) justSpawned() []*protocol.SessionInfo {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []*protocol.SessionInfo
	for id, rc := range p.remoteChildren {
		if now.Sub(rc.spawnedAt) > stateFresh {
			delete(p.remoteChildren, id)
			continue
		}
		out = append(out, proto.CloneOf(rc.info))
	}
	return out
}

func (p *projectAgents) markRemoteStopped(id string) {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.remoteChildren, id)
	if p.stoppedRemote == nil {
		p.stoppedRemote = map[string]time.Time{}
	}
	for sid, at := range p.stoppedRemote {
		if now.Sub(at) > 2*stateFresh {
			delete(p.stoppedRemote, sid)
		}
	}
	p.stoppedRemote[id] = now
}

func (p *projectAgents) wasRemoteStopped(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	at, ok := p.stoppedRemote[id]
	return ok && time.Since(at) <= 2*stateFresh
}

func (p *projectAgents) addCLIWaiter(id string) func() {
	p.mu.Lock()
	if p.cliWaiters == nil {
		p.cliWaiters = map[string]int{}
	}
	p.cliWaiters[id]++
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		if p.cliWaiters[id]--; p.cliWaiters[id] <= 0 {
			delete(p.cliWaiters, id)
		}
		p.mu.Unlock()
	}
}

func (p *projectAgents) markModActive(id string, ttl time.Duration) {
	p.mu.Lock()
	if p.modPollUntil == nil {
		p.modPollUntil = map[string]time.Time{}
	}
	until := time.Now().Add(ttl)
	if until.After(p.modPollUntil[id]) {
		p.modPollUntil[id] = until
	}
	p.mu.Unlock()
}

func (p *projectAgents) hasCLIWaiter(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cliWaiters[id] > 0 {
		return true
	}
	if until, ok := p.modPollUntil[id]; ok {
		if time.Now().Before(until) {
			return true
		}
		delete(p.modPollUntil, id)
	}
	return false
}

const maxWatchesPerSession = 16

func (p *projectAgents) claimWatch(callerID string) (string, func(), bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.watches == nil {
		p.watches = map[string]int{}
	}
	if p.watches[callerID] >= maxWatchesPerSession {
		return "", nil, false
	}
	p.watchSeq++
	id := fmt.Sprintf("w-%d", p.watchSeq)
	p.watches[callerID]++
	released := false
	release := func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if released {
			return
		}
		released = true
		if p.watches[callerID]--; p.watches[callerID] <= 0 {
			delete(p.watches, callerID)
		}
	}
	return id, release, true
}

type agentPeer struct {
	id, token, parent, parentNode string
	execRef                       sessionstore.ExecRef // guarded by projectAgents.mu
	ctx                           context.Context
	cancel                        context.CancelFunc
	ready                         chan struct{}
	delivery                      peerDelivery
	session                       *session.Session                                                         // guarded by projectAgents.mu
	servers                       map[*sdk.Server]string                                                   // live SDK servers -> last synced signature or "disabled"; guarded by projectAgents.mu
	refresh                       func(context.Context, *protocol.SessionInfo)                             // rewrites per-session MCP files on config change; guarded by projectAgents.mu
	leasedRefresh                 func(context.Context, *protocol.SessionInfo) (mcpLeaseRefreshPlan, bool) // computes leased shared MCP update for atomic group refresh; guarded by projectAgents.mu
	pluginAllowSpec               string                                                                   // resolved AGENT_MAKO_PLUGINS / MAKO_PLUGINS allowlist; guarded by projectAgents.mu
	hasPluginAllowSpec            bool                                                                     // whether pluginAllowSpec was explicitly configured on the session; guarded by projectAgents.mu
}

func pluginAllowSpecFromEnv(env map[string]string) (string, bool) {
	if len(env) == 0 {
		return "", false
	}
	return makoenv.LookupPluginAllowSpec(func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
}

func (p *projectAgents) setPluginAllowFromEnv(id string, env map[string]string) {
	spec, ok := pluginAllowSpecFromEnv(env)
	if !ok {
		return
	}
	p.setPluginAllow(id, spec)
}

func (p *projectAgents) setPluginAllow(id, spec string) {
	p.mu.Lock()
	if peer := p.peers[id]; peer != nil {
		peer.pluginAllowSpec = spec
		peer.hasPluginAllowSpec = true
	}
	p.mu.Unlock()
}

func (p *projectAgents) pluginAllowSpec(peer *agentPeer) (string, bool) {
	if peer == nil {
		return "", false
	}
	p.mu.Lock()
	spec, ok := peer.pluginAllowSpec, peer.hasPluginAllowSpec
	p.mu.Unlock()
	return spec, ok
}

func (p *projectAgents) pluginAllowSpecByID(id string) (string, bool) {
	if id == "" {
		return "", false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	peer := p.peers[id]
	if peer == nil {
		return "", false
	}
	return peer.pluginAllowSpec, peer.hasPluginAllowSpec
}

func (p *projectAgents) bindTokenDir(dir string) error {
	if err := ensureTokenDir(dir, agentTokenDir); err != nil {
		return err
	}
	p.mu.Lock()
	p.tokenRun = dir
	p.mu.Unlock()
	return nil
}

func (p *projectAgents) initTokenDir(dir string) error {
	return p.bindTokenDir(dir)
}

func (p *projectAgents) tokenDir() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tokenRun
}

func writeTokenFile(path, token string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".token-*") // 0600
	if err != nil {
		return err
	}
	_, err = f.WriteString(token)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

func (p *projectAgents) removeTokenFile(id string) {
	if run := p.tokenDir(); run != "" && id != "" {
		_ = os.Remove(agentTokenFile(run, id))
	}
}

func (p *projectAgents) server(ctx context.Context, binary, id, parent string) (agent.Server, func()) {
	var secret [32]byte
	_, _ = rand.Read(secret[:])
	token := hex.EncodeToString(secret[:])
	release := p.registerPeer(ctx, id, parent, "", token)
	if run := p.tokenDir(); run != "" {
		_ = writeTokenFile(agentTokenFile(run, id), token)
	}
	server := agent.Server{ID: agentMCPName}
	if p.socket != "" && binary != "" {
		server.Command, server.Args = binary, []string{agentMCPArg, p.socket}
		server.Env = map[string]string{"MAKO_SESSION": id}
	}
	return server, release
}

func (p *projectAgents) registerPeer(ctx context.Context, id, parent, parentNode, token string) func() {
	ctx, cancel := context.WithCancel(ctx)
	peer := &agentPeer{id: id, parent: parent, token: token, parentNode: parentNode, ctx: ctx, cancel: cancel, ready: make(chan struct{})}
	p.mu.Lock()
	if p.peers == nil {
		p.peers = map[string]*agentPeer{}
	}
	if old := p.peers[id]; old != nil {
		old.cancel()
	}
	p.peers[id] = peer
	p.mu.Unlock()
	return func() {
		cancel()
		var remove bool
		p.mu.Lock()
		if p.peers[id] == peer {
			delete(p.peers, id)
			remove = true
		}
		run := p.tokenRun
		p.mu.Unlock()
		if remove && run != "" {
			_ = os.Remove(agentTokenFile(run, id))
		}
	}
}

// activate gives s's peer its session, returning the peer, nil when s
// serves no MCP or already had it.
func (p *projectAgents) activate(s *session.Session) *agentPeer {
	p.mu.Lock()
	defer p.mu.Unlock()
	if peer := p.peers[s.ID()]; peer != nil && peer.session == nil {
		peer.session = s
		close(peer.ready)
		return peer
	}
	return nil
}

func (p *projectAgents) peer(id string) *agentPeer {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.peers[id]
}

func (p *projectAgents) setRefresh(id string, fn func(context.Context, *protocol.SessionInfo)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if peer := p.peers[id]; peer != nil && peer.ctx.Err() == nil {
		peer.refresh = fn
	}
}

func (p *projectAgents) setLeasedRefresh(id string, fn func(context.Context, *protocol.SessionInfo) (mcpLeaseRefreshPlan, bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if peer := p.peers[id]; peer != nil && peer.ctx.Err() == nil {
		peer.leasedRefresh = fn
	}
}

func (p *projectAgents) trackServer(peer *agentPeer, srv *sdk.Server, sig string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if peer.servers == nil {
		peer.servers = map[*sdk.Server]string{}
	}
	peer.servers[srv] = sig
}

func (p *projectAgents) untrackServer(peer *agentPeer, srv *sdk.Server) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(peer.servers, srv)
}

// bindExec binds the session's active peer (if any) to ref so retired
// generations cannot authenticate via MCP/CLI sockets. When rotate is true
// (e.g. replacement process on Session.Restart), a fresh 256-bit token is
// issued and written atomically to agentTokenFile.
func (p *projectAgents) bindExec(id string, ref sessionstore.ExecRef, rotate bool) {
	if id == "" || ref.IsZero() {
		return
	}
	var newTok, run string
	p.mu.Lock()
	if peer := p.peers[id]; peer != nil && peer.ctx.Err() == nil {
		peer.execRef = ref
		if rotate {
			newTok = newRandomToken()
			peer.token = newTok
			run = p.tokenRun
		}
	}
	p.mu.Unlock()
	if newTok != "" && run != "" {
		_ = writeTokenFile(agentTokenFile(run, id), newTok)
	}
}

// byToken is the live session whose token is token, nil for none.
func (p *projectAgents) byToken(token string) *agentPeer {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, peer := range p.peers {
		if subtle.ConstantTimeCompare([]byte(peer.token), []byte(token)) == 1 && peer.ctx.Err() == nil {
			if !peer.execRef.IsZero() && peer.execRef.Check(sessionstore.ScopeBootstrap) != nil {
				continue
			}
			return peer
		}
	}
	return nil
}

type agentMCPHello = agentcli.AgentMCPHello

// listenAgentMCP serves the agents' MCP server on agents.sock for agents
// running Mako's stdio bridge.
func (d *Daemon) listenAgentMCP(ctx context.Context, dir string) error {
	if err := d.projectAgents.bindTokenDir(dir); err != nil {
		return fmt.Errorf("agent MCP tokens: %w", err)
	}
	if err := d.listenAgentCLI(ctx, dir); err != nil {
		d.log.Warn("agent CLI: not listening", "err", err)
	}
	path := filepath.Join(dir, "agents.sock")
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("agent MCP: %w", err)
	}
	ln = transport.OwnListener(ln, path)
	d.projectAgents.socket = path
	d.projectAgents.addListener(ln)
	context.AfterFunc(ctx, func() { _ = ln.Close() })
	d.projectAgents.listenerWG.Go(func() {
		accept.Loop(ctx, ln, d.log, func(conn net.Conn) {
			d.projectAgents.listenerWG.Go(func() { d.serveAgentMCP(ctx, conn) })
		})
	})
	return nil
}

func (d *Daemon) serveAgentMCP(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	reader := bufio.NewReaderSize(conn, 4096)
	line, err := reader.ReadSlice('\n')
	if err != nil {
		return
	}
	var hello agentMCPHello
	if json.Unmarshal(line, &hello) != nil {
		return
	}
	peer := d.projectAgents.peer(hello.Session)
	d.projectAgents.mu.Lock()
	var wantToken string
	var execRef sessionstore.ExecRef
	if peer != nil {
		wantToken = peer.token
		execRef = peer.execRef
	}
	d.projectAgents.mu.Unlock()
	if peer == nil || subtle.ConstantTimeCompare([]byte(wantToken), []byte(hello.Token)) != 1 {
		return
	}
	if !execRef.IsZero() && execRef.Check(sessionstore.ScopeBootstrap) != nil {
		return
	}
	stopPeer := context.AfterFunc(peer.ctx, func() { _ = conn.Close() })
	defer stopPeer()
	if !execRef.IsZero() {
		execCtx, cancelExec := execRef.Context(ctx)
		defer cancelExec()
		stopExec := context.AfterFunc(execCtx, func() { _ = conn.Close() })
		defer stopExec()
	}
	select {
	case <-peer.ready:
	case <-peer.ctx.Done():
		return
	case <-ctx.Done():
		return
	}
	s, err := d.peerRunningSession(peer)
	if err != nil {
		return
	}
	snap := d.agentMCPSnapshot()
	enabled := d.sessionAgentMCPEnabled(s.Info())
	_ = conn.SetReadDeadline(time.Time{})

	d.projectAgents.syncMu.Lock()
	server, sig := d.newProjectAgentServer(peer, snap, enabled)
	d.projectAgents.trackServer(peer, server, sig)
	if d.projectAgents.resyncNeeded.Load() {
		d.syncProjectAgentsLocked()
	}
	d.unlockAndDrainProjectAgents()
	defer d.projectAgents.untrackServer(peer, server)

	ss, err := server.Connect(peer.ctx, &sdk.IOTransport{Reader: io.NopCloser(reader), Writer: conn, MaxLineLength: 1 << 20}, nil)
	if err != nil {
		return
	}
	defer ss.Close()
	_ = ss.Wait()
}

func (d *Daemon) peerRunningSession(peer *agentPeer) (*session.Session, error) {
	d.projectAgents.mu.Lock()
	s := peer.session
	current := d.projectAgents.peers[peer.id] == peer
	d.projectAgents.mu.Unlock()
	if !current || peer.ctx.Err() != nil || s == nil || s.Info().GetState() != protocol.StateRunning {
		return nil, errors.New("the calling session is no longer running")
	}
	return s, nil
}

func (d *Daemon) projectCaller(peer *agentPeer) (*session.Session, error) {
	s, err := d.peerRunningSession(peer)
	if err != nil {
		return nil, err
	}
	if !d.sessionAgentMCPEnabled(s.Info()) {
		return nil, errors.New("the mako MCP server is disabled for this session")
	}
	return s, nil
}

// projectTarget is the session of this daemon's whose agent id is, when it
// takes messages and the agent of session from, in scope, may write to it.
func (d *Daemon) projectTarget(by passage, scope, from, id string) (*session.Session, error) {
	target := d.projectAgents.peer(id)
	if target == nil {
		return nil, errNotInProject
	}
	s, err := d.projectCaller(target)
	if err != nil {
		return nil, errNotInProject
	}
	if err := d.admits(by, scope, from, s.Info()); err != nil {
		return nil, err
	}
	return s, nil
}

// inProject reports whether the session info is an agent of the project
// scope names.
func (d *Daemon) inProject(scope string, info *protocol.SessionInfo) bool {
	return isAgent(info) && d.projectScope(info) == scope
}

// summarizeAgent is a session as list_agents lists it; messaging says
// whether its agent takes messages.
func summarizeAgent(info *protocol.SessionInfo, parent string, messaging bool) agentSummary {
	branch := info.GetBranch()
	if wb := info.GetWorktree().GetBranch(); wb != "" {
		branch = wb
	}
	return agentSummary{
		ID:        info.GetId(),
		Agent:     info.GetAgent(),
		Profile:   info.GetProfile(),
		Name:      info.GetName(),
		State:     info.GetState(),
		Status:    info.GetStatus(),
		ParentID:  parent,
		Messaging: messaging,
		Folder:    info.GetProject(),
		Worktree:  info.GetWorktree().GetPath(),
		Branch:    branch,
	}
}

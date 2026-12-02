package daemon

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/session"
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
	sum := sha256.Sum256([]byte(session))
	return filepath.Join(run, agentTokenDir, hex.EncodeToString(sum[:16]))
}

// readAgentToken reads session's agent-MCP / CLI token from the token file
// beside socket; "" when unreadable.
func readAgentToken(socket, session string) string {
	if socket == "" || session == "" {
		return ""
	}
	f, err := os.Open(agentTokenFile(filepath.Dir(socket), session))
	if err != nil {
		return ""
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, 256))
	return strings.TrimSpace(string(b))
}

type projectAgents struct {
	syncMu         sync.Mutex // serializes live MCP tool and file sync across peers
	mu             sync.Mutex
	socket         string // the stdio bridge's, for an agent that cannot reach url
	cliSocket      string // agent-cli.sock for mako-msg CLI & agy-sidecar
	tokenRun       string // run dir holding agent-tokens/ for per-session token files
	sidecarToken   string // shared secret required for sidecar_subscribe on agent-cli.sock
	url            string // where the agents reach the server over HTTP
	peers          map[string]*agentPeer
	messages       agentMessages
	waits          map[string]int       // the agents watched with watch_agent / mako-msg wait, how many times each
	watchSeq       uint64               // monotonic watch_agent ID counter
	watches        map[string]int       // active watch_agent count per caller session
	cliWaiters     map[string]int       // active `mako-msg wait` / mod long-poll waiters per session (suppress PTY fallback)
	modPollUntil   map[string]time.Time // grace window between mod long-poll cycles so PTY fallback never races
	agySidecar     *agySidecarClient
	remoteChildren map[string]*remoteChild // recently spawned remote children before peer NodeState catches up
	stoppedRemote  map[string]time.Time    // remote children explicitly stopped by their parent
}

type remoteChild struct {
	info      *protocol.SessionInfo
	parentID  string
	scope     string
	spawnedAt time.Time
}

func (p *projectAgents) setParentNode(id, parentNode string) {
	p.mu.Lock()
	if peer := p.peers[id]; peer != nil {
		peer.parentNode = parentNode
	}
	p.mu.Unlock()
}

func (p *projectAgents) recordRemoteChild(info *protocol.SessionInfo, parentID, scope string) {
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
		scope:     scope,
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
		scope:     rc.scope,
		spawnedAt: rc.spawnedAt,
	}, true
}

func (p *projectAgents) remoteChildrenForScope(scope string) []*protocol.SessionInfo {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []*protocol.SessionInfo
	for id, rc := range p.remoteChildren {
		if now.Sub(rc.spawnedAt) > stateFresh {
			delete(p.remoteChildren, id)
			continue
		}
		if rc.scope == scope {
			out = append(out, proto.CloneOf(rc.info))
		}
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
	ctx                           context.Context
	cancel                        context.CancelFunc
	ready                         chan struct{}
	session                       *session.Session                             // guarded by projectAgents.mu
	http                          http.Handler                                 // its sessions over HTTP, made at the first; guarded by projectAgents.mu
	httpServer                    *sdk.Server                                  // backing server for http; guarded by projectAgents.mu
	servers                       map[*sdk.Server]string                       // live SDK servers -> last synced signature or "disabled"; guarded by projectAgents.mu
	refresh                       func(context.Context, *protocol.SessionInfo) // rewrites per-session MCP files on config change; guarded by projectAgents.mu
}

func (p *projectAgents) initTokenDir(dir string) error {
	tokens := filepath.Join(dir, agentTokenDir)
	_ = os.RemoveAll(tokens)
	if err := os.MkdirAll(tokens, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(tokens, 0o700); err != nil {
		return err
	}
	p.mu.Lock()
	p.tokenRun = dir
	p.mu.Unlock()
	return nil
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
	ctx, cancel := context.WithCancel(ctx)
	peer := &agentPeer{id: id, parent: parent, token: hex.EncodeToString(secret[:]), ctx: ctx, cancel: cancel, ready: make(chan struct{})}
	p.mu.Lock()
	if p.peers == nil {
		p.peers = map[string]*agentPeer{}
	}
	if old := p.peers[id]; old != nil {
		old.cancel()
	}
	p.peers[id] = peer
	tokenRun := p.tokenRun
	p.mu.Unlock()
	if tokenRun != "" {
		_ = writeTokenFile(agentTokenFile(tokenRun, id), peer.token)
	}
	server := agent.Server{ID: agentMCPName, URL: p.url, BearerToken: peer.token}
	if p.socket != "" && binary != "" {
		server.Command, server.Args = binary, []string{agentMCPArg, p.socket}
		server.Env = map[string]string{"MAKO_SESSION": id}
	}
	return server, func() {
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

// byToken is the live session whose token is token, nil for none.
func (p *projectAgents) byToken(token string) *agentPeer {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, peer := range p.peers {
		if subtle.ConstantTimeCompare([]byte(peer.token), []byte(token)) == 1 && peer.ctx.Err() == nil {
			return peer
		}
	}
	return nil
}

// The stdio child only bridges MCP bytes. Session identity is authenticated
// once on the private socket and cannot be supplied in a tool argument.
func runAgentMCP(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) != 1 {
		return errors.New("expected the session's MCP socket and credentials")
	}
	sessionID := cmp.Or(os.Getenv("MAKO_SESSION"), os.Getenv("AGENT_MAKO_SESSION"))
	token := cmp.Or(os.Getenv(agentMCPTokenEnv), readAgentToken(args[0], sessionID))
	if sessionID == "" || token == "" {
		return errors.New("expected the session's MCP socket and credentials")
	}
	conn, err := net.DialTimeout("unix", args[0], 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(agentMCPHello{Session: sessionID, Token: token}); err != nil {
		return err
	}
	go func() { _, _ = io.Copy(conn, stdin); _ = conn.Close() }()
	_, err = io.Copy(stdout, conn)
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

type agentMCPHello struct {
	Session string `json:"session"`
	Token   string `json:"token"`
}

// listenAgentMCP serves the agents' MCP server over HTTP on loopback,
// which Claude Code and Codex reach without a process of their own, and,
// where this program can run as the bridge, on agents.sock, for agents
// that run their servers.
func (d *Daemon) listenAgentMCP(ctx context.Context, dir string) error {
	if err := d.projectAgents.initTokenDir(dir); err != nil {
		return fmt.Errorf("agent MCP tokens: %w", err)
	}
	if err := d.listenAgentMCPHTTP(ctx); err != nil {
		return err
	}
	if err := d.listenAgentCLI(ctx, dir); err != nil {
		d.log.Warn("agent CLI: not listening", "err", err)
	}
	if d.hookBinary == "" {
		return nil
	}
	path := filepath.Join(dir, "agents.sock")
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("agent MCP: %w", err)
	}
	ln = transport.OwnListener(ln, path)
	d.projectAgents.socket = path
	context.AfterFunc(ctx, func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go d.serveAgentMCP(ctx, conn)
		}
	}()
	return nil
}

// agentMCPPath is where the agents' MCP server answers over HTTP.
const agentMCPPath = "/mcp"

func (d *Daemon) listenAgentMCPHTTP(ctx context.Context) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("agent MCP over HTTP: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle(agentMCPPath, http.HandlerFunc(d.serveAgentMCPHTTP))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	d.projectAgents.url = "http://" + ln.Addr().String() + agentMCPPath
	context.AfterFunc(ctx, func() { _ = srv.Close() })
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// serveAgentMCPHTTP answers a request of a session's agent, which its
// bearer token names: every request, not only the first, so that one
// session's MCP session cannot be reached with another's token. Each
// session has a handler of its own, and its MCP sessions go with it.
func (d *Daemon) serveAgentMCPHTTP(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	peer := d.projectAgents.byToken(token)
	if !ok || peer == nil {
		http.Error(w, "unknown session", http.StatusUnauthorized)
		return
	}
	select {
	case <-peer.ready:
	case <-peer.ctx.Done():
		http.Error(w, "session ended", http.StatusUnauthorized)
		return
	case <-r.Context().Done():
		return
	}
	if _, err := d.peerRunningSession(peer); err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	h, err := d.ensureHTTPPeerHandler(peer)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	h.ServeHTTP(w, r)
}

func (d *Daemon) ensureHTTPPeerHandler(peer *agentPeer) (http.Handler, error) {
	s, err := d.peerRunningSession(peer)
	if err != nil {
		return nil, err
	}
	snap := d.agentMCPSnapshot()
	enabled := d.sessionAgentMCPEnabled(s.Info())

	d.projectAgents.syncMu.Lock()
	defer d.projectAgents.syncMu.Unlock()

	d.projectAgents.mu.Lock()
	h := peer.http
	srv := peer.httpServer
	d.projectAgents.mu.Unlock()

	if h != nil {
		d.syncPeerServerLocked(peer, srv, snap, enabled)
		return h, nil
	}
	srv, sig := d.newProjectAgentServer(peer, snap, enabled)
	h = sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, &sdk.StreamableHTTPOptions{SessionTimeout: agentMCPIdle})
	// The session's end ends its MCP sessions, as it closes a bridge's.
	context.AfterFunc(peer.ctx, func() {
		for ss := range srv.Sessions() {
			_ = ss.Close()
		}
	})
	d.projectAgents.mu.Lock()
	if peer.http == nil {
		peer.http = h
		peer.httpServer = srv
		if peer.servers == nil {
			peer.servers = map[*sdk.Server]string{}
		}
		peer.servers[srv] = sig
	} else {
		h = peer.http
	}
	d.projectAgents.mu.Unlock()
	return h, nil
}

// agentMCPIdle is how long an MCP session over HTTP lasts unused: an agent
// that went away without saying so leaves it behind.
const agentMCPIdle = 30 * time.Minute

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
	if peer == nil || subtle.ConstantTimeCompare([]byte(peer.token), []byte(hello.Token)) != 1 {
		return
	}
	stopPeer := context.AfterFunc(peer.ctx, func() { _ = conn.Close() })
	defer stopPeer()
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
	d.projectAgents.syncMu.Unlock()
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
// takes messages and is in scope.
func (d *Daemon) projectTarget(scope, id string) (*session.Session, error) {
	target := d.projectAgents.peer(id)
	if target == nil {
		return nil, errNotInProject
	}
	s, err := d.projectCaller(target)
	if err != nil || d.projectScope(s.Info()) != scope {
		return nil, errNotInProject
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

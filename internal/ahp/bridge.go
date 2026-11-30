// Package ahp serves a node's sessions to Agent Host Protocol clients
// (docs/ahp.md). It follows each session's host through the daemon, as any
// front-end does (subscribe_session), and mirrors it into an AHP host of
// gosuda/go-ahp: a session there for each mako session, with its conversation
// as turns. What a client does there goes back to the session as a
// session_action. AHP types do not leave this package.
package ahp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gosuda/go-ahp/host"
	"github.com/gosuda/go-ahp/jsonrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/ironpark/mako/internal/client"
	"github.com/ironpark/mako/internal/protocol"
)

const ClientName = "AHP"

func randomID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// listEvery is how often the bridge lists the sessions, to add the new
// and remove the ended.
const listEvery = 2 * time.Second

const (
	defaultDispatchRate  = 60.0
	defaultDispatchBurst = 120
	actionRetryTimeout   = 30 * time.Second
	draftRetryTimeout    = 5 * time.Second
)

// Options configure a Bridge.
type Options struct {
	// Dial connects to the daemon, as a front-end does.
	Dial func(ctx context.Context) (*client.Client, error)
	// EpochFile keeps the AHP serverSeq epoch across restarts, "" for one
	// kept in memory.
	EpochFile string
	// Version is the daemon's, for initialize.
	Version string
	// NodeID, when non-empty, scopes the bridge to sessions belonging to
	// that node alone (or sessions with an empty NodeId).
	NodeID string
	// ClientID names this bridge to the session hosts it follows. Empty
	// generates a unique ID per Bridge.
	ClientID string
	// MaxDispatchPerSec and MaxDispatchBurst rate-limit inbound
	// dispatchAction notifications per AHP connection. Zero uses defaults.
	MaxDispatchPerSec float64
	MaxDispatchBurst  int
	Log               *slog.Logger
}

type sessionKey struct {
	node string
	id   string
}

// Bridge is an AHP host mirroring the sessions a daemon reaches.
type Bridge struct {
	o        Options
	clientID string
	log      *slog.Logger
	host     *host.Host

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	closed   bool
	c        *client.Client
	sessions map[sessionKey]*mirror // by (nodeID, sessionID)
	byURI    map[string]*mirror     // by AHP session URI
	byChat   map[string]*mirror     // by AHP chat URI
	agents   map[string]bool
	seq      uint64 // the bridge's session_action client_seq
}

// New makes a Bridge. Run starts its mirroring.
func New(o Options) (*Bridge, error) {
	if o.Dial == nil {
		return nil, errors.New("ahp: no dial")
	}
	cid := o.ClientID
	if cid == "" {
		cid = "ahp-" + randomID()
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &Bridge{
		o:        o,
		clientID: cid,
		log:      o.Log,
		ctx:      ctx,
		cancel:   cancel,
		sessions: map[sessionKey]*mirror{},
		byURI:    map[string]*mirror{},
		byChat:   map[string]*mirror{},
		agents:   map[string]bool{},
		seq:      uint64(time.Now().UnixNano()),
	}
	if b.log == nil {
		b.log = slog.New(slog.DiscardHandler)
	}
	cfg := host.Config{
		Backend:    backend{b},
		Agents:     []ahptypes.AgentInfo{agentInfo("mako")},
		ServerInfo: &ahptypes.Implementation{Name: "makod", Version: &o.Version},
		Logger:     b.log,
	}
	if o.EpochFile != "" {
		cfg.EpochStore = &host.FileEpochStore{Path: o.EpochFile}
	}
	h, err := host.New(cfg)
	if err != nil {
		cancel()
		return nil, err
	}
	b.host = h
	return b, nil
}

// ClientID returns this bridge's unique session-host client identifier.
func (b *Bridge) ClientID() string { return b.clientID }

// ServeConn serves one AHP connection.
func (b *Bridge) ServeConn(ctx context.Context, t ahpTransport) error {
	rate := b.o.MaxDispatchPerSec
	if rate <= 0 {
		rate = defaultDispatchRate
	}
	burst := b.o.MaxDispatchBurst
	if burst <= 0 {
		burst = defaultDispatchBurst
	}
	return b.host.ServeConn(ctx, newGuardedTransport(t, rate, burst))
}

// Close stops the host and every mirror, waiting for all background work.
func (b *Bridge) Close() error {
	b.cancel()
	b.mu.Lock()
	b.closed = true
	mirrors := slices.Collect(maps.Values(b.sessions))
	b.sessions = map[sessionKey]*mirror{}
	b.byURI = map[string]*mirror{}
	b.byChat = map[string]*mirror{}
	c := b.c
	b.c = nil
	b.mu.Unlock()
	for _, m := range mirrors {
		m.stop()
	}
	if c != nil {
		_ = c.Close()
	}
	err := b.host.Close()
	b.wg.Wait()
	return err
}

// Run mirrors the sessions until ctx or the bridge ends.
func (b *Bridge) Run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(b.ctx, cancel)
	defer stop()
	defer cancel()

	t := time.NewTicker(listEvery)
	defer t.Stop()
	for {
		if err := b.reconcile(runCtx); err != nil && runCtx.Err() == nil {
			b.log.Debug("ahp: sessions not listed", "err", err)
		}
		select {
		case <-runCtx.Done():
			return runCtx.Err()
		case <-t.C:
		}
	}
}

// client is the bridge's connection to the daemon. Each RPC on client.Client
// dials its own stream, so transient RPC errors do not poison healthy streams.
func (b *Bridge) client(ctx context.Context) (*client.Client, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, host.ErrClosed
	}
	c := b.c
	b.mu.Unlock()
	if c != nil {
		return c, nil
	}
	c, err := b.o.Dial(ctx)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		_ = c.Close()
		return nil, host.ErrClosed
	}
	if b.c == nil {
		b.c = c
	} else {
		_ = c.Close()
		c = b.c
	}
	b.mu.Unlock()
	return c, nil
}

// detachClosedClient forgets a client that was already closed so the next call
// dials a fresh one, without closing a live client that owns active streams.
func (b *Bridge) detachClosedClient(c *client.Client) {
	b.mu.Lock()
	if b.c == c {
		b.c = nil
	}
	b.mu.Unlock()
}

// mirrored reports whether a session is one AHP clients are shown: an
// agent's, running.
func mirrored(s *protocol.SessionInfo) bool {
	switch s.GetState() {
	case protocol.StateRunning, protocol.StateStarting:
	default:
		return false
	}
	return s.GetAgent() != "" && s.GetAgent() != "shell"
}

func (b *Bridge) inScope(s *protocol.SessionInfo) bool {
	if b.o.NodeID == "" {
		return true
	}
	n := s.GetNodeId()
	return n == "" || n == b.o.NodeID
}

// SessionURI is the AHP session of a mako session, and ChatURI its chat.
func SessionURI(id string) string { return "ahp-session:/" + id }
func ChatURI(id string) string    { return "ahp-chat:/" + id }

func sessionURIFor(node, id string) string {
	return "ahp-session:/" + url.PathEscape(node) + "/" + url.PathEscape(id)
}

func chatURIFor(node, id string) string {
	return "ahp-chat:/" + url.PathEscape(node) + "/" + url.PathEscape(id)
}

// reconcile adds a mirror for each new session and removes those of the
// sessions gone.
func (b *Bridge) reconcile(ctx context.Context) error {
	c, err := b.client(ctx)
	if err != nil {
		return err
	}
	lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	list, err := c.Sessions(lctx)
	cancel()
	if err != nil {
		if errors.Is(err, net.ErrClosed) {
			b.detachClosedClient(c)
		}
		return err
	}
	live := map[sessionKey]*protocol.SessionInfo{}
	for _, s := range list {
		if mirrored(s) && b.inScope(s) {
			live[sessionKey{node: s.GetNodeId(), id: s.GetId()}] = s
		}
	}
	b.mu.Lock()
	var gone []*mirror
	for k, m := range b.sessions {
		if live[k] == nil {
			gone = append(gone, m)
			delete(b.sessions, k)
			delete(b.byURI, m.uri)
			delete(b.byChat, m.chat)
		}
	}
	var added []*protocol.SessionInfo
	for k, s := range live {
		if b.sessions[k] == nil {
			added = append(added, s)
		}
	}
	b.mu.Unlock()
	for _, m := range gone {
		m.stop()
		if err := b.host.RemoveSession(m.uri); err != nil {
			b.log.Debug("ahp: session not removed", "session", m.id, "err", err)
		}
	}
	slices.SortFunc(added, func(x, y *protocol.SessionInfo) int {
		// Prefer local node for short URIs on cross-node ID collision.
		xl := x.GetNodeId() == "" || x.GetNodeId() == b.o.NodeID
		yl := y.GetNodeId() == "" || y.GetNodeId() == b.o.NodeID
		if xl != yl {
			if xl {
				return -1
			}
			return 1
		}
		if c := strings.Compare(x.GetNodeId(), y.GetNodeId()); c != 0 {
			return c
		}
		return strings.Compare(x.GetId(), y.GetId())
	})
	for _, s := range added {
		if err := b.add(ctx, s); err != nil {
			b.log.Warn("ahp: session not mirrored", "session", s.GetId(), "node", s.GetNodeId(), "err", err)
		}
	}
	if err := b.advertiseLaunchable(ctx); err != nil && ctx.Err() == nil {
		b.log.Debug("ahp: agents not listed", "err", err)
	}
	// A session's approvals wait for an AHP client while one is active on
	// it (session/activeClientSet), and go to the terminal otherwise.
	b.mu.Lock()
	mirrors := slices.Collect(maps.Values(b.sessions))
	b.mu.Unlock()
	for _, m := range mirrors {
		st, ok := b.host.SessionState(m.uri)
		m.showApprovals(ok && len(st.ActiveClients) > 0)
	}
	return nil
}

// add mirrors session s.
func (b *Bridge) add(ctx context.Context, s *protocol.SessionInfo) error {
	if err := b.advertise(s.GetAgent()); err != nil {
		return err
	}
	key := sessionKey{node: s.GetNodeId(), id: s.GetId()}
	uri, chatURI := SessionURI(s.GetId()), ChatURI(s.GetId())
	// A client can have made a session of the short URI with createSession.
	_, clientMade := b.host.SessionState(uri)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return host.ErrClosed
	}
	if b.sessions[key] != nil {
		b.mu.Unlock()
		return nil
	}
	if clientMade || b.byURI[uri] != nil || b.byChat[chatURI] != nil {
		uri = sessionURIFor(s.GetNodeId(), s.GetId())
		chatURI = chatURIFor(s.GetNodeId(), s.GetId())
	}
	b.mu.Unlock()

	var dirs []string
	var project *ahptypes.ProjectInfo
	if p := s.GetProject(); p != "" {
		u := fileURI(p)
		dirs = []string{u}
		project = &ahptypes.ProjectInfo{Uri: u, DisplayName: lastElem(p)}
	}
	chat, err := b.host.AddSession(host.OwnedSession{
		Session: uri, Chat: chatURI,
		Provider: s.GetAgent(), Title: title(s), WorkingDirectories: dirs, Project: project,
	})
	if err != nil {
		return err
	}
	m := newMirror(b, s, key, uri, chat, ctx)
	b.mu.Lock()
	if b.closed || b.sessions[key] != nil {
		b.mu.Unlock()
		m.stop()
		_ = b.host.RemoveSession(uri)
		if b.closed {
			return host.ErrClosed
		}
		return nil
	}
	b.sessions[key] = m
	b.byURI[uri] = m
	b.byChat[chat] = m
	b.wg.Add(1)
	b.mu.Unlock()
	go func() {
		defer b.wg.Done()
		m.run()
	}()
	return nil
}

// advertise adds agent to the providers the root state lists.
func (b *Bridge) advertise(agent string) error {
	b.mu.Lock()
	if b.agents[agent] {
		b.mu.Unlock()
		return nil
	}
	b.agents[agent] = true
	names := slices.Sorted(maps.Keys(b.agents))
	b.mu.Unlock()
	infos := make([]ahptypes.AgentInfo, 0, len(names))
	for _, n := range names {
		infos = append(infos, agentInfo(n))
	}
	return b.host.SetAgents(infos)
}

// sessionModelID is the one model each agent is listed with: whichever
// model its Mako session runs. A client such as VS Code sends no message
// until the agent has a model to pick. The bridge cannot change the model
// of a running agent, so the model a message names is not used.
const sessionModelID = "session"

func agentInfo(name string) ahptypes.AgentInfo {
	return ahptypes.AgentInfo{
		Provider: name, DisplayName: name, Description: "A " + name + " session in Mako",
		Models: []ahptypes.SessionModelInfo{{Id: sessionModelID, Provider: name, Name: "Session model"}},
	}
}

func title(s *protocol.SessionInfo) string {
	for _, t := range []string{s.GetName(), s.GetTitle()} {
		if t = strings.TrimSpace(t); t != "" {
			return t
		}
	}
	return s.GetAgent() + " " + s.GetId()
}

func fileURI(p string) string {
	slash := strings.ReplaceAll(p, "\\", "/")
	// Windows UNC path: \\server\share\dir -> //server/share/dir
	if strings.HasPrefix(slash, "//") && !strings.HasPrefix(slash, "///") {
		rest := slash[2:]
		hostPart, pathPart, hasPath := strings.Cut(rest, "/")
		u := url.URL{Scheme: "file", Host: hostPart}
		if hasPath {
			u.Path = "/" + pathPart
		}
		return u.String()
	}
	// Windows drive path: C:/Users/... -> /C:/Users/...
	if len(slash) >= 2 && isASCIIAlpha(slash[0]) && slash[1] == ':' {
		slash = "/" + slash
	} else if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash}
	return u.String()
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func lastElem(p string) string {
	p = strings.TrimRight(strings.ReplaceAll(p, "\\", "/"), "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// mirrorOf is the mirror of AHP session uri.
func (b *Bridge) mirrorOf(uri string) *mirror {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.byURI[uri]
}

// mirrorByChat is the mirror of AHP chat uri.
func (b *Bridge) mirrorByChat(uri string) *mirror {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.byChat[uri]
}

// act sends a session_action for session m, as the bridge's next, until
// the host answers or ctx / bridge / mirror ends.
func (b *Bridge) act(ctx context.Context, m *mirror, req *protocol.SessionAction) error {
	return b.actWithTimeout(ctx, m, req, actionRetryTimeout)
}

func (b *Bridge) actWithTimeout(ctx context.Context, m *mirror, req *protocol.SessionAction, timeout time.Duration) error {
	actCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stopBridge := context.AfterFunc(b.ctx, cancel)
	defer stopBridge()
	stopMirror := context.AfterFunc(m.ctx, cancel)
	defer stopMirror()
	if err := actCtx.Err(); err != nil {
		return err
	}

	b.mu.Lock()
	b.seq++
	req.ClientId, req.ClientSeq = b.clientID, b.seq
	b.mu.Unlock()
	req.NodeId, req.SessionId = m.node, m.id

	wait := 250 * time.Millisecond
	for {
		c, err := b.client(actCtx)
		if err == nil {
			if _, err = c.SessionAction(actCtx, req); err == nil {
				return nil
			}
			if actCtx.Err() != nil {
				return actCtx.Err()
			}
			if protocol.HasCode(err, protocol.CodeNotTaken) || protocol.HasCode(err, protocol.CodeUnsupported) {
				return err
			}
			if errors.Is(err, net.ErrClosed) {
				b.detachClosedClient(c)
			}
		}
		if actCtx.Err() != nil {
			return actCtx.Err()
		}
		timer := time.NewTimer(wait)
		select {
		case <-actCtx.Done():
			timer.Stop()
			if err != nil {
				return err
			}
			return actCtx.Err()
		case <-timer.C:
		}
		wait = min(2*wait, 4*time.Second)
	}
}

// backend takes what AHP clients do on the mirrored sessions to them.
type backend struct{ b *Bridge }

// CreateSession starts a Mako session for a client's createSession.
func (be backend) CreateSession(ctx context.Context, s host.SessionInfo) error {
	return be.b.create(ctx, s)
}

// DisposeSession cleans up bridge bookkeeping if a session is ever disposed
// directly on the host, so reconcile can re-mirror it if still running.
func (be backend) DisposeSession(_ context.Context, uri string) {
	be.b.mu.Lock()
	m := be.b.byURI[uri]
	if m != nil {
		delete(be.b.sessions, m.key)
		delete(be.b.byURI, m.uri)
		delete(be.b.byChat, m.chat)
	}
	be.b.mu.Unlock()
	if m != nil {
		m.stop()
	}
}

func (be backend) StartTurn(ctx context.Context, t *host.Turn) error {
	m := be.b.mirrorOf(t.Session)
	if m == nil {
		return fmt.Errorf("ahp: no session %s", t.Session)
	}
	m.clientTurn(t)
	text := t.Message.Text
	queue := m.takeQueueFirst()
	err := be.b.act(ctx, m, &protocol.SessionAction{Action: &protocol.SessionAction_SendPrompt{SendPrompt: &protocol.HostSendPrompt{Text: text, ClearDraft: true, Queue: queue}}})
	if err != nil {
		m.turnEnded(t.ID)
		return err
	}
	return nil
}

func (be backend) CancelTurn(ctx context.Context, t *host.Turn) {
	m := be.b.mirrorOf(t.Session)
	if m == nil {
		return
	}
	m.turnEnded(t.ID)
	if err := be.b.act(ctx, m, &protocol.SessionAction{Action: &protocol.SessionAction_SendPrompt{SendPrompt: &protocol.HostSendPrompt{Keys: []byte{0x1b}}}}); err != nil && ctx.Err() == nil {
		be.b.log.Warn("ahp: turn not stopped", "session", m.id, "err", err)
	}
}

func (be backend) ConfirmToolCall(ctx context.Context, t *host.Turn, c *ahptypes.ChatToolCallConfirmedAction) {
	m := be.b.mirrorOf(t.Session)
	id, ok := strings.CutPrefix(c.ToolCallId, approvalPrefix)
	if m == nil || !ok {
		return
	}
	if !m.approvalAnswered(id, c.Approved) {
		return
	}
	decision := protocol.DecisionDeny
	if c.Approved {
		decision = protocol.DecisionAllow
	}
	if err := be.b.act(ctx, m, &protocol.SessionAction{Action: &protocol.SessionAction_AnswerApproval{AnswerApproval: &protocol.AnswerApproval{ApprovalId: id, Decision: decision}}}); err != nil && ctx.Err() == nil {
		be.b.log.Warn("ahp: approval not answered", "session", m.id, "err", err)
	}
}

func (backend) AnswerInput(context.Context, *host.Turn, *ahptypes.ChatInputCompletedAction) {}

func (be backend) Steer(ctx context.Context, t *host.Turn, msg ahptypes.PendingMessage) {
	m := be.b.mirrorOf(t.Session)
	if m == nil {
		return
	}
	if err := be.b.act(ctx, m, &protocol.SessionAction{Action: &protocol.SessionAction_SendPrompt{SendPrompt: &protocol.HostSendPrompt{Text: msg.Message.Text}}}); err != nil {
		if ctx.Err() == nil {
			be.b.log.Warn("ahp: steering not sent", "session", m.id, "err", err)
		}
		return
	}
	_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{Kind: ahptypes.PendingMessageKindSteering, Id: msg.Id}})
}

// ObserveAction coalesces client draft changes off go-ahp's serial queue.
func (be backend) ObserveAction(_ context.Context, e host.ActionEvent) {
	a, ok := e.Action.Value.(*ahptypes.ChatDraftChangedAction)
	if !ok {
		return
	}
	m := be.b.mirrorByChat(e.Channel)
	if m == nil {
		return
	}
	text := ""
	if a.Draft != nil {
		text = a.Draft.Text
	}
	m.queueDraft(text)
}

var errRateLimited = errors.New("ahp: dispatchAction rate limit exceeded")

// guardedTransport intercepts lifecycle mutations that Mako does not allow
// AHP clients to invoke (disposing a session, making or disposing a chat),
// answers the session configuration commands that go-ahp does not know,
// and enforces per-connection dispatchAction rate limiting. A session that
// a client creates is a Mako session that the bridge starts (create).
type guardedTransport struct {
	inner ahpTransport
	wmu   sync.Mutex
	limit tokenBucket
}

func newGuardedTransport(inner ahpTransport, ratePerSec float64, burst int) *guardedTransport {
	return &guardedTransport{
		inner: inner,
		limit: newTokenBucket(ratePerSec, burst),
	}
}

type rpcEnvelopePeek struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
}

func (g *guardedTransport) ReadMessage(ctx context.Context) ([]byte, error) {
	for {
		data, err := g.inner.ReadMessage(ctx)
		if err != nil {
			return nil, err
		}
		var peek rpcEnvelopePeek
		if json.Unmarshal(data, &peek) != nil || peek.Method == "" {
			return data, nil
		}
		switch peek.Method {
		case "disposeSession", "createChat", "disposeChat":
			if err := g.reply(ctx, peek.ID, nil, jsonrpc.Errorf(int64(ahptypes.ErrorCodeInvalidRequest), "ahp: %s is not supported; manage sessions in Mako", peek.Method)); err != nil {
				return nil, err
			}
			continue
		case "resolveSessionConfig":
			// A Mako session takes no options at its start: the agent's
			// own configuration in Mako applies.
			res := ahptypes.ResolveSessionConfigResult{
				Schema: ahptypes.SessionConfigSchema{Type: "object", Properties: map[string]ahptypes.SessionConfigPropertySchema{}},
				Values: map[string]json.RawMessage{},
			}
			if err := g.reply(ctx, peek.ID, res, nil); err != nil {
				return nil, err
			}
			continue
		case "sessionConfigCompletions":
			if err := g.reply(ctx, peek.ID, ahptypes.SessionConfigCompletionsResult{Items: []ahptypes.SessionConfigValueItem{}}, nil); err != nil {
				return nil, err
			}
			continue
		case "dispatchAction":
			if !g.limit.allow(time.Now()) {
				_ = g.inner.Close()
				return nil, errRateLimited
			}
		}
		return data, nil
	}
}

// reply answers the request id with result, or with rpcErr when it is
// not nil. A notification, with no id, is not answered.
func (g *guardedTransport) reply(ctx context.Context, id json.RawMessage, result any, rpcErr *jsonrpc.Error) error {
	if len(id) == 0 {
		return nil
	}
	resp := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result,omitempty"`
		Error   *jsonrpc.Error  `json:"error,omitempty"`
	}{JSONRPC: "2.0", ID: id, Result: result, Error: rpcErr}
	data, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	return g.WriteMessage(ctx, data)
}

func (g *guardedTransport) WriteMessage(ctx context.Context, data []byte) error {
	g.wmu.Lock()
	defer g.wmu.Unlock()
	return g.inner.WriteMessage(ctx, data)
}

func (g *guardedTransport) Close() error {
	return g.inner.Close()
}

type tokenBucket struct {
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

func newTokenBucket(rate float64, burst int) tokenBucket {
	return tokenBucket{
		rate:   rate,
		burst:  float64(burst),
		tokens: float64(burst),
		last:   time.Now(),
	}
}

func (b *tokenBucket) allow(now time.Time) bool {
	if dt := now.Sub(b.last).Seconds(); dt > 0 {
		b.tokens = min(b.burst, b.tokens+dt*b.rate)
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

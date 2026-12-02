package ahp

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gosuda/go-ahp/jsonrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestFilePathOn(t *testing.T) {
	for _, c := range []struct{ goos, uri, want string }{
		{"darwin", "file:///Users/me/my%20project", "/Users/me/my project"},
		{"linux", "file://localhost/srv/app/", "/srv/app"},
		{"linux", "file:///tmp/a/../b", "/tmp/b"},
		{"windows", "file:///C:/Users/me/my%20project", `C:\Users\me\my project`},
		{"windows", "file:///c%3A/src/../app/", `c:\app`},
		{"windows", "file://localhost/D:/x", `D:\x`},
		{"windows", "file:///C:/../..", `C:\`},
	} {
		if got, err := filePathOn(c.goos, c.uri); err != nil || got != c.want {
			t.Errorf("filePathOn(%s, %q) = %q, %v; want %q", c.goos, c.uri, got, err, c.want)
		}
	}
	for _, c := range []struct{ goos, uri string }{
		{"linux", "vscode-remote://ssh-remote+box/home/me"},
		{"linux", "file://other-host/home/me"},
		{"linux", "file:relative/dir"},
		{"linux", "/no/scheme"},
		{"linux", "%zz"},
		// A UNC path, with the server in the path or as the host.
		{"windows", "file:////server/share/dir"},
		{"windows", "file://server/share/dir"},
		{"windows", "file:///C:relative"},
		{"windows", "file:///C:"},
		{"windows", "file:///no/drive"},
		{"windows", "file:///C:/a%5C..%5C..%5Cb"},
	} {
		if got, err := filePathOn(c.goos, c.uri); err == nil {
			t.Errorf("filePathOn(%s, %q) = %q, want an error", c.goos, c.uri, got)
		}
	}
}

func TestLaunchable(t *testing.T) {
	nodes := []*protocol.Node{
		{Id: "self-id", Source: "self", Agents: []*protocol.AgentInfo{{Name: "claude"}, {Name: "shell"}, {Name: "codex"}, {Name: ""}, {Name: placeholderAgent}}},
		{Id: "peer-id", Source: "mesh", Agents: []*protocol.AgentInfo{{Name: "agy"}}},
	}
	if got := launchable(nodes, ""); !slices.Equal(got, []string{"claude", "codex"}) {
		t.Errorf("unscoped = %v, want the node's own agents but the shell and the placeholder", got)
	}
	if got := launchable(nodes, "peer-id"); !slices.Equal(got, []string{"agy"}) {
		t.Errorf("scoped = %v, want the scoped node's agents", got)
	}
	if got := launchable(nodes, "gone"); len(got) != 0 {
		t.Errorf("unknown node = %v, want none", got)
	}
}

func TestCheckProvider(t *testing.T) {
	launch := []string{"claude", "codex"}
	if err := checkProvider("claude", launch); err != nil {
		t.Errorf("claude: %v", err)
	}
	for _, p := range []string{"", placeholderAgent, "shell", "gemini"} {
		if err := checkProvider(p, launch); err == nil {
			t.Errorf("provider %q: want an error", p)
		}
	}
}

func noDaemon(context.Context) (*client.Client, error) { return nil, errors.New("no daemon") }

// A session a client created after reconcile listed the sessions is not in
// the list, and stays: the next list holds it, or it ended.
func TestReconcileKeepsASessionCreatedSinceItsList(t *testing.T) {
	b, err := New(Options{Dial: noDaemon})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	put := func(id string, gen uint64) *mirror {
		key := sessionKey{id: id}
		m := newMirror(b, &protocol.SessionInfo{Id: id, Agent: "claude"}, key, SessionURI(id), ChatURI(id), b.ctx)
		m.gen = gen
		b.sessions[key], b.byURI[m.uri], b.byChat[m.chat] = m, m, m
		return m
	}
	found := put("found", 0)
	b.gen++
	created := put("created", b.gen)
	live := map[sessionKey]*protocol.SessionInfo{}

	b.mu.Lock()
	gone := b.goneLocked(live, 0)
	b.mu.Unlock()
	if len(gone) != 1 || gone[0] != found {
		t.Fatalf("gone = %v, want only the session found before the list", gone)
	}
	if b.mirrorOf(created.uri) != created {
		t.Fatal("the session created since the list was removed")
	}

	b.mu.Lock()
	gone = b.goneLocked(live, b.gen)
	b.mu.Unlock()
	if len(gone) != 1 || gone[0] != created || b.mirrorOf(created.uri) != nil {
		t.Fatalf("gone = %v, want the created session once a later list lacks it", gone)
	}
}

// The root state lists the agents of the mirrored sessions, and the
// placeholder agent when there is none.
func TestAgentsFollowTheMirroredSessions(t *testing.T) {
	b, err := New(Options{Dial: noDaemon})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	for _, s := range []*protocol.SessionInfo{
		{Id: "a", Agent: "claude", State: protocol.StateRunning},
		{Id: "b", Agent: "codex", State: protocol.StateRunning},
	} {
		if err := b.add(b.ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	agents := func() []string {
		var names []string
		for _, a := range b.host.RootState().Agents {
			names = append(names, a.Provider)
		}
		return names
	}
	if got := agents(); !slices.Equal(got, []string{"claude", "codex"}) {
		t.Fatalf("agents = %v, want claude and codex", got)
	}

	codex := sessionKey{id: "b"}
	b.mu.Lock()
	gone := b.goneLocked(map[sessionKey]*protocol.SessionInfo{{id: "a"}: {Id: "a"}}, b.gen)
	b.mu.Unlock()
	for _, m := range gone {
		m.stop()
	}
	if len(gone) != 1 || gone[0].key != codex {
		t.Fatalf("gone = %v, want codex's session", gone)
	}
	if err := b.refreshAgents(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := agents(); !slices.Equal(got, []string{"claude"}) {
		t.Fatalf("agents = %v, want claude alone once codex has no session", got)
	}

	b.mu.Lock()
	for _, m := range b.goneLocked(nil, b.gen) {
		m.stop()
	}
	b.mu.Unlock()
	if err := b.refreshAgents(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := agents(); !slices.Equal(got, []string{placeholderAgent}) {
		t.Fatalf("agents = %v, want the placeholder alone", got)
	}
}

// rpcPipe is a raw JSON-RPC connection to a bridge.
type rpcPipe struct {
	t  *testing.T
	tr jsonrpc.Transport
	id int
}

func servePipe(t *testing.T, b *Bridge) *rpcPipe {
	cSide, sSide := jsonrpc.Pipe()
	go func() { _ = b.ServeConn(t.Context(), sSide) }()
	t.Cleanup(func() { _ = cSide.Close() })
	return &rpcPipe{t: t, tr: cSide}
}

// call sends a request and returns its answer, skipping notifications.
func (p *rpcPipe) call(method string, params any) (json.RawMessage, *jsonrpc.Error) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(p.t.Context(), 5*time.Second)
	defer cancel()
	p.id++
	req, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": p.id, "method": method, "params": params})
	if err != nil {
		p.t.Fatal(err)
	}
	if err := p.tr.WriteMessage(ctx, req); err != nil {
		p.t.Fatalf("%s: %v", method, err)
	}
	for {
		raw, err := p.tr.ReadMessage(ctx)
		if err != nil {
			p.t.Fatalf("%s: %v", method, err)
		}
		var resp struct {
			ID     *int            `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *jsonrpc.Error  `json:"error"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			p.t.Fatal(err)
		}
		if resp.ID != nil && *resp.ID == p.id {
			return resp.Result, resp.Error
		}
	}
}

// A session a client failed to create is removed after a while, so that
// the client can create it again.
func TestFailedCreateIsRemoved(t *testing.T) {
	b, err := New(Options{Dial: noDaemon, AllowCreate: true})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	b.failedLinger = 50 * time.Millisecond
	if err := b.advertise("tester"); err != nil {
		t.Fatal(err)
	}
	p := servePipe(t, b)
	if _, rerr := p.call("initialize", map[string]any{"channel": ahptypes.RootResourceURI, "protocolVersions": []string{ahptypes.ProtocolVersion}, "clientId": "test"}); rerr != nil {
		t.Fatalf("initialize: %v", rerr)
	}
	uri := "ahp-session:/fails"
	create := map[string]any{"channel": uri, "provider": "tester", "workingDirectories": []string{"file:///tmp"}}
	for try := range 2 {
		if _, rerr := p.call("createSession", create); rerr != nil {
			t.Fatalf("createSession %d: %v", try, rerr)
		}
		// The daemon cannot be reached: the session fails, and goes.
		waitCond(t, 5*time.Second, "the session failed", func() bool {
			st, ok := b.host.SessionState(uri)
			return !ok || st.Lifecycle == ahptypes.SessionLifecycleFailed
		})
		waitCond(t, 5*time.Second, "the failed session removed", func() bool {
			_, ok := b.host.SessionState(uri)
			return !ok
		})
	}
}

// createSession is refused without AllowCreate, and past its rate.
func TestGuardedTransportGatesCreateSession(t *testing.T) {
	create := map[string]any{"channel": "ahp-session:/x", "provider": "tester", "workingDirectories": []string{"file:///tmp"}}
	off, err := New(Options{Dial: noDaemon})
	if err != nil {
		t.Fatal(err)
	}
	defer off.Close()
	if _, rerr := servePipe(t, off).call("createSession", create); rerr == nil || !strings.Contains(rerr.Message, "allow_create") {
		t.Fatalf("createSession without AllowCreate = %v, want a refusal that names ahp.allow_create", rerr)
	}

	on, err := New(Options{Dial: noDaemon, AllowCreate: true})
	if err != nil {
		t.Fatal(err)
	}
	defer on.Close()
	p := servePipe(t, on)
	refused := 0
	for range createBurst + 1 {
		// Not initialized, a request the guard lets through is refused by
		// the host, for another reason.
		if _, rerr := p.call("createSession", create); rerr != nil && strings.Contains(rerr.Message, "too many createSession") {
			refused++
		}
	}
	if refused != 1 {
		t.Fatalf("refused %d of %d createSession, want 1 past the burst of %d", refused, createBurst+1, createBurst)
	}
	if n := len(slices.Collect(maps.Keys(on.sessions))); n != 0 {
		t.Fatalf("sessions = %d, want none", n)
	}
}

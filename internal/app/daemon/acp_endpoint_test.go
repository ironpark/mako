package daemon

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acphttp"

	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/metaprompt"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Endpoint-only ACP agents (#170, #172): an agent configured with only
// acp.endpoint is one mako reaches rather than starts. These tests serve the
// fake ACP agents of acp_bridge_test.go in-process at such an endpoint.

// fakeACPEndpoint is a fake ACP agent served at an endpoint of its own.
type fakeACPEndpoint struct {
	transport, endpoint string
	// accepts counts the connections its listener took: a launch that is
	// refused never dials it, so leaves it at zero.
	accepts atomic.Int64
	// forks counts the session/fork requests it took (HTTP only).
	forks atomic.Int64
}

// agent is an endpoint-only agent of e.
func (e *fakeACPEndpoint) agent() agentspec.Agent {
	return agentspec.Agent{Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{Transport: e.transport, Endpoint: e.endpoint}}
}

// countingListener counts the connections it accepts.
type countingListener struct {
	net.Listener
	n *atomic.Int64
}

func (l countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.n.Add(1)
	}
	return c, err
}

// serveFakeACPEndpoint serves the fake ACP agent of version ("v1" or "v2")
// over transport ("http", "ws", or "unix") until the test ends. Call it before
// the daemon is made, so the daemon's sessions close before the server does.
func serveFakeACPEndpoint(t *testing.T, transport, version string) *fakeACPEndpoint {
	t.Helper()
	e := &fakeACPEndpoint{transport: transport}
	serve := func(ctx context.Context, tr acpgo.Transport) error { return serveACPTestPeer(ctx, tr, version) }
	switch transport {
	case agentspec.ACPTransportHTTP, agentspec.ACPTransportWS:
		srv := acphttp.NewServer(serve)
		h := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil {
				body, _ := io.ReadAll(r.Body)
				if bytes.Contains(body, []byte(`"session/fork"`)) {
					e.forks.Add(1)
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
			}
			srv.ServeHTTP(w, r)
		}))
		h.Listener = countingListener{h.Listener, &e.accepts}
		h.Start()
		t.Cleanup(func() {
			srv.Close()
			h.CloseClientConnections()
			h.Close()
		})
		e.endpoint = h.URL
		if transport == agentspec.ACPTransportWS {
			e.endpoint = "ws" + strings.TrimPrefix(h.URL, "http")
		}
	case agentspec.ACPTransportUnix:
		if runtime.GOOS == "windows" {
			t.Skip("unix listener")
		}
		dir, err := os.MkdirTemp("", "acps-") // short: socket paths are limited
		if err != nil {
			t.Fatal(err)
		}
		e.endpoint = filepath.Join(dir, "a.sock")
		l, err := net.Listen("unix", e.endpoint)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var (
			mu    sync.Mutex
			conns []net.Conn
		)
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				e.accepts.Add(1)
				mu.Lock()
				conns = append(conns, c)
				mu.Unlock()
				go func() { _ = serve(ctx, acpgo.NewStdioTransport(c, c)) }()
			}
		}()
		t.Cleanup(func() {
			cancel()
			_ = l.Close()
			mu.Lock()
			for _, c := range conns {
				_ = c.Close()
			}
			mu.Unlock()
			_ = os.RemoveAll(dir)
		})
	default:
		t.Fatalf("no fake ACP endpoint for transport %q", transport)
	}
	return e
}

// withEndpointCore gives d a core binary, as every daemon but an embedded
// one has: a session of an endpoint-only agent needs one to keep its
// connection, though it spawns none.
func withEndpointCore(d *Daemon) { d.coreBinary = "unused" }

// newEndpointTestDaemon is newACPTestDaemon with a core (withEndpointCore)
// and a fresh MAKO_HOME, under which the test looks for homes made.
func newEndpointTestDaemon(t *testing.T, agentsCfg map[string]agentspec.Agent) (*Daemon, string) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	d, project := newACPTestDaemon(t, agentsCfg)
	withEndpointCore(d)
	return d, project
}

// sandboxSession marks session id as one that runs in the sandbox, as a
// session started in it is, whether or not this platform has one.
func sandboxSession(d *Daemon, id string) {
	if run, ok := d.storeSessions().Run(id); ok {
		rp := run.Persist()
		rp.Launch.Sandbox = agentspec.SandboxWorkspace
		d.storeSessions().ReattachRun(id, rp, run.Session())
		_, _ = d.storeSessions().BeginExec(run, sessionstore.ScopeLive, rp.Exec.RunID, sessionstore.ExecOrigin{
			SandboxFloor: agentspec.SandboxWorkspace,
			ParentID:     rp.Launch.ParentID,
			ParentNodeID: rp.Launch.ParentNodeID,
		})
	}
	d.storeSessions().Update(func(records map[string]*sessionstore.Record) bool {
		rec := records[id]
		if rec == nil {
			rec = &sessionstore.Record{ID: id}
		} else {
			rec = rec.Clone()
		}
		rec.Def.Sandbox = agentspec.SandboxWorkspace
		records[id] = rec
		return true
	})
}

// noHomesFor fails t if a sandbox home, or an isolated home, was made for
// agent name.
func noHomesFor(t *testing.T, name string) {
	t.Helper()
	_, acpHome, err := agentspec.ACPSandboxHomeEnv(name)
	if err != nil {
		t.Fatal(err)
	}
	homes := []string{acpHome}
	if iso, err := agentspec.IsolatedHomeDir(name); err == nil {
		homes = append(homes, iso)
	}
	if base, err := agentspec.SandboxHomeBase(); err == nil {
		homes = append(homes, filepath.Join(base, name))
	}
	for _, home := range homes {
		if _, err := os.Stat(home); !os.IsNotExist(err) {
			t.Errorf("a home was made for %q: %s (%v)", name, home, err)
		}
	}
}

// An endpoint-only agent is offered to spawn, as this node lists it and as
// other nodes see it, and spawn_agent starts it and hands it its task.
func TestEndpointACPAgentIsSpawnable(t *testing.T) {
	for _, transport := range []string{agentspec.ACPTransportHTTP, agentspec.ACPTransportUnix} {
		t.Run(transport, func(t *testing.T) {
			lead := serveFakeACPEndpoint(t, transport, "v2")
			e := serveFakeACPEndpoint(t, transport, "v2")
			d, project := newEndpointTestDaemon(t, map[string]agentspec.Agent{"lead": lead.agent(), "remote": e.agent()})
			parent, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "lead", Project: project})
			if err != nil {
				t.Fatal(err)
			}
			peer := d.projectAgents.peer(parent.ID())
			listed, err := d.listProjectAgents(peer)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(listed.Available, func(a availableAgent) bool { return a.Name == "remote" && a.Spawnable }) {
				t.Fatalf("list_agents does not offer the endpoint-only agent: %+v", listed.Available)
			}
			if !slices.ContainsFunc(d.spawnablePresets(), func(p spawnablePreset) bool { return p.Target == "remote" }) {
				t.Fatalf("list_agent_profiles does not offer the endpoint-only agent: %+v", d.spawnablePresets())
			}
			if !slices.ContainsFunc(d.agentInfo(), func(a *protocol.AgentInfo) bool { return a.GetName() == "remote" && a.GetSpawnable() }) {
				t.Fatal("the node record other nodes spawn from marks the endpoint-only agent unspawnable")
			}

			// The endpoint is on this machine, so it may work in a folder of it.
			child, err := d.spawnProjectAgent(t.Context(), peer, spawnAgentArgs{Agent: "remote", Folder: project, Prompt: "do subtask"})
			if err != nil {
				t.Fatalf("spawn_agent(remote): %v", err)
			}
			if child.ParentID != parent.ID() || child.Agent != "remote" {
				t.Fatalf("unexpected child: %+v", child)
			}
			waitForChatReply(t, d, child.ID, "do subtask")
		})
	}
}

// An agent behind an endpoint mako can't place on this machine can't see
// its folders, so a spawn that picks a folder or makes a worktree is
// refused, before any worktree is made or the endpoint dialed: one off it,
// and one named by a host name (localhost too), which a resolver or proxy
// may send anywhere. In place, the latter is spawned.
func TestEndpointACPAgentOffThisMachineSpawnsOnlyInPlace(t *testing.T) {
	lead := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	named := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	byName := named.agent()
	byName.ACP.Endpoint = strings.Replace(named.endpoint, "127.0.0.1", "localhost", 1)
	faraway := agentspec.Agent{Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{
		Transport: agentspec.ACPTransportHTTP, Endpoint: "http://192.0.2.1:9/acp", // TEST-NET-1: never dialed
	}}
	d, _ := newEndpointTestDaemon(t, map[string]agentspec.Agent{"lead": lead.agent(), "faraway": faraway, "byname": byName})
	repo, git := gitRepo(t)
	parent, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "lead", Project: repo})
	if err != nil {
		t.Fatal(err)
	}
	peer := d.projectAgents.peer(parent.ID())
	worktrees := git("worktree", "list")
	for _, agentName := range []string{"faraway", "byname"} {
		for _, args := range []spawnAgentArgs{
			{Agent: agentName, Prompt: "p", Folder: repo},
			{Agent: agentName, Prompt: "p", Worktree: true},
			{Agent: agentName, Prompt: "p", Branch: "feat/" + agentName},
		} {
			if _, err := d.spawnProjectAgent(t.Context(), peer, args); !errors.Is(err, errSpawnFolderEndpoint) {
				t.Errorf("spawn_agent(%+v) = %v, want errSpawnFolderEndpoint", args, err)
			}
		}
	}
	if got := git("worktree", "list"); got != worktrees {
		t.Fatalf("a refused spawn made a worktree:\n%s", got)
	}
	if n := named.accepts.Load(); n != 0 {
		t.Fatalf("refused spawns dialed the endpoint %d times", n)
	}
	if got := len(d.listSessions()); got != 1 {
		t.Fatalf("a refused spawn left sessions: %d", got)
	}
	child, err := d.spawnProjectAgent(t.Context(), peer, spawnAgentArgs{Agent: "byname", Prompt: "in place"})
	if err != nil {
		t.Fatalf("spawn_agent(byname) in place: %v", err)
	}
	waitForChatReply(t, d, child.ID, "in place")
}

// mako.ask and the like run a one-shot prompt on an endpoint-only agent,
// with a core or without: it has no lifecycle to keep.
func TestEndpointACPAgentOneShot(t *testing.T) {
	for _, transport := range []string{agentspec.ACPTransportHTTP, agentspec.ACPTransportUnix} {
		t.Run(transport, func(t *testing.T) {
			e := serveFakeACPEndpoint(t, transport, "v2")
			d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"remote": e.agent()})
			res, err := d.runAgentPrompt(t.Context(), &protocol.RunAgentPrompt{Agent: "remote", Project: project, Prompt: "summarize"})
			if err != nil {
				t.Fatalf("one-shot: %v", err)
			}
			if !strings.Contains(res.GetOutput(), "Hello from ACP v2: summarize") {
				t.Fatalf("one-shot output = %q", res.GetOutput())
			}
		})
	}
}

// A session of an endpoint-only agent needs mako-core, which keeps its
// connection across daemon restarts: a daemon without one refuses it,
// before dialing.
func TestEndpointACPAgentSessionNeedsACore(t *testing.T) {
	e := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"remote": e.agent()})
	if _, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "remote", Project: project}); !errors.Is(err, errEndpointSessionCore) {
		t.Fatalf("open without a core: %v, want errEndpointSessionCore", err)
	}
	if n := e.accepts.Load(); n != 0 {
		t.Fatalf("the refused session dialed the endpoint %d times", n)
	}
	if got := len(d.listSessions()); got != 0 {
		t.Fatalf("the refused session left sessions: %d", got)
	}
}

// A loopback endpoint's client goes through no proxy and follows no
// redirect: an agent at 127.0.0.1 is taken for one on this machine, so the
// connection must reach it and nothing else (both HTTP and WebSocket).
func TestLoopbackACPEndpointFollowsNoRedirectOrProxy(t *testing.T) {
	var elsewhere atomic.Int64
	away := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		elsewhere.Add(1)
		http.Error(w, "not here", http.StatusTeapot)
	}))
	t.Cleanup(away.Close)
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, away.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirecting.Close)

	// HTTP loopback redirect refusal.
	agent := agentspec.Agent{Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: redirecting.URL}}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"remote": agent})
	if _, err := d.runAgentPrompt(t.Context(), &protocol.RunAgentPrompt{Agent: "remote", Project: project, Prompt: "p"}); err == nil {
		t.Fatal("a one-shot through a redirecting loopback HTTP endpoint succeeded")
	}
	if n := elsewhere.Load(); n != 0 {
		t.Fatalf("the HTTP client followed the redirect %d times", n)
	}

	// WebSocket loopback redirect refusal.
	wsRedirect := "ws" + strings.TrimPrefix(redirecting.URL, "http")
	if _, err := dialACPEndpoint(t.Context(), corewire.ACPMeta{Transport: "acpws", Endpoint: wsRedirect}); err == nil {
		t.Fatal("dialing a redirecting loopback WebSocket endpoint succeeded")
	}
	if n := elsewhere.Load(); n != 0 {
		t.Fatalf("the WebSocket client followed the redirect %d times", n)
	}

	// Proxy bypass on loopback HTTP and WebSocket endpoints.
	var proxyHits atomic.Int64
	trapProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		http.Error(w, "proxy should never be used", http.StatusTeapot)
	}))
	t.Cleanup(trapProxy.Close)
	t.Setenv("HTTP_PROXY", trapProxy.URL)
	t.Setenv("http_proxy", trapProxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	wsEndpoint := serveFakeACPEndpoint(t, agentspec.ACPTransportWS, "v2")
	tr, err := dialACPEndpoint(t.Context(), corewire.ACPMeta{Transport: "acpws", Endpoint: wsEndpoint.endpoint})
	if err != nil {
		t.Fatalf("dial loopback WS with HTTP_PROXY set: %v", err)
	}
	_ = tr.Close()
	if n := proxyHits.Load(); n != 0 {
		t.Fatalf("loopback WS dial hit HTTP_PROXY %d times", n)
	}

	for _, endpoint := range []string{"http://127.0.0.1:9/acp", "ws://[::1]:9/acp"} {
		c := acpEndpointClient(endpoint)
		if c == nil || c.CheckRedirect == nil {
			t.Fatalf("%s: client %+v follows redirects", endpoint, c)
		}
		if tr, ok := c.Transport.(*http.Transport); !ok || tr.Proxy != nil {
			t.Fatalf("%s: client transport %+v may use a proxy", endpoint, c.Transport)
		}
	}
	if c := acpEndpointClient("https://agents.example/acp"); c != nil {
		t.Fatalf("an endpoint elsewhere got the loopback client: %+v", c)
	}
}

// Hardening #1 (§6.2): local --mode exec endpoints enforce a no-proxy,
// no-redirect, loopback-verified HTTP/WS client even when "localhost" is
// advertised, and normalize "localhost" to the verified literal loopback IP.
func TestLocalExecACPEndpointLoopbackHardening(t *testing.T) {
	var proxyHits, redirectHits atomic.Int64
	trapProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		http.Error(w, "proxy trap", http.StatusTeapot)
	}))
	t.Cleanup(trapProxy.Close)
	away := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectHits.Add(1)
		http.Error(w, "redirect trap", http.StatusTeapot)
	}))
	t.Cleanup(away.Close)
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, away.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirecting.Close)

	t.Setenv("HTTP_PROXY", trapProxy.URL)
	t.Setenv("http_proxy", trapProxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	// 1. Local HTTP endpoint advertised as "localhost": bypasses proxy,
	// normalizes m.Endpoint to a literal loopback IP, and refuses redirects.
	httpSrv := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	httpLocalhost := strings.Replace(httpSrv.endpoint, "127.0.0.1", "localhost", 1)
	httpMeta := corewire.ACPMeta{Transport: "acphttp", Endpoint: httpLocalhost}
	tr, err := dialLocalACPEndpoint(t.Context(), &httpMeta, nil)
	if err != nil {
		t.Fatalf("dialLocalACPEndpoint(http localhost): %v", err)
	}
	_ = tr.Close()
	if !agentspec.LoopbackURL(httpMeta.Endpoint) {
		t.Fatalf("http localhost endpoint was not normalized to literal loopback IP: %q", httpMeta.Endpoint)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("local HTTP dial hit HTTP_PROXY %d times", proxyHits.Load())
	}

	// Local HTTP endpoint responding with 307 redirect must fail and never hit away.
	redirLocalhost := strings.Replace(redirecting.URL, "127.0.0.1", "localhost", 1)
	redirMeta := corewire.ACPMeta{Transport: "acphttp", Endpoint: redirLocalhost}
	rtr, err := dialLocalACPEndpoint(t.Context(), &redirMeta, nil)
	if err != nil {
		t.Fatalf("dialLocalACPEndpoint(redirecting http): %v", err)
	}
	defer rtr.Close()
	if err := rtr.WriteMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)); err == nil {
		t.Fatal("local HTTP transport followed 307 redirect")
	}
	if redirectHits.Load() != 0 {
		t.Fatalf("local HTTP transport hit redirect target %d times", redirectHits.Load())
	}

	// 2. Local WebSocket endpoint advertised as "localhost": bypasses proxy,
	// normalizes m.Endpoint to a literal loopback IP, and rejects 3xx upgrade.
	wsSrv := serveFakeACPEndpoint(t, agentspec.ACPTransportWS, "v2")
	wsLocalhost := strings.Replace(wsSrv.endpoint, "127.0.0.1", "localhost", 1)
	wsMeta := corewire.ACPMeta{Transport: "acpws", Endpoint: wsLocalhost}
	wstr, err := dialLocalACPEndpoint(t.Context(), &wsMeta, nil)
	if err != nil {
		t.Fatalf("dialLocalACPEndpoint(ws localhost): %v", err)
	}
	_ = wstr.Close()
	if !agentspec.LoopbackURL(wsMeta.Endpoint) {
		t.Fatalf("ws localhost endpoint was not normalized to literal loopback IP: %q", wsMeta.Endpoint)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("local WS dial hit HTTP_PROXY %d times", proxyHits.Load())
	}

	wsRedirLocalhost := "ws" + strings.TrimPrefix(redirLocalhost, "http")
	wsRedirMeta := corewire.ACPMeta{Transport: "acpws", Endpoint: wsRedirLocalhost}
	if _, err := dialLocalACPEndpoint(t.Context(), &wsRedirMeta, nil); err == nil {
		t.Fatal("local WS dial followed 307 upgrade redirect")
	}
	if redirectHits.Load() != 0 {
		t.Fatalf("local WS dial hit redirect target %d times", redirectHits.Load())
	}

	// 3. loopbackDialControl rejects non-loopback remote IPs before connect.
	for _, bad := range []string{"192.0.2.1:80", "10.0.0.1:8080", "0.0.0.0:80", "[2001:db8::1]:80", "not-an-addr"} {
		if err := loopbackDialControl("tcp", bad, nil); !errors.Is(err, errACPNonLoopback) {
			t.Errorf("loopbackDialControl(%q) = %v, want errACPNonLoopback", bad, err)
		}
	}
	for _, good := range []string{"127.0.0.1:8080", "127.8.9.10:443", "[::1]:8080", "[::ffff:127.0.0.1]:8080"} {
		if err := loopbackDialControl("tcp", good, nil); err != nil {
			t.Errorf("loopbackDialControl(%q) = %v, want nil", good, err)
		}
	}

	// 4. advertisedACPEndpoint accepts normalized literal loopback IP when
	// configured with localhost:0 (for reattach validation) and preserves
	// literal loopback IP when configured with 127.0.0.1:0.
	cfgLocalhost, _ := url.Parse("http://localhost:0/acp")
	if got := advertisedACPEndpoint("http://127.0.0.1:4321/acp", "acphttp", cfgLocalhost); got != "http://127.0.0.1:4321/acp" {
		t.Fatalf("advertisedACPEndpoint(127.0.0.1 vs localhost:0) = %q", got)
	}
	cfgIP, _ := url.Parse("http://127.0.0.1:0/acp")
	if got := advertisedACPEndpoint("http://localhost:4321/acp", "acphttp", cfgIP); got != "http://127.0.0.1:4321/acp" {
		t.Fatalf("advertisedACPEndpoint(localhost vs 127.0.0.1:0) = %q", got)
	}

	// 5. Relative unix / unix-http endpoints are rejected fail-closed by dialers too.
	for _, transport := range []string{"unix", "unix-http"} {
		for _, bad := range []string{"../acp.sock", "rel.sock", "unix://../acp.sock"} {
			if _, err := dialACPEndpoint(t.Context(), corewire.ACPMeta{Transport: transport, Endpoint: bad}); err == nil {
				t.Errorf("dialACPEndpoint(%s %q) = nil, want error", transport, bad)
			}
			m := corewire.ACPMeta{Transport: transport, Endpoint: bad}
			if _, err := dialLocalACPEndpoint(t.Context(), &m, nil); err == nil {
				t.Errorf("dialLocalACPEndpoint(%s %q) = nil, want error", transport, bad)
			}
		}
	}
}

// Refreshing an endpoint-only agent's models probes its endpoint, and the
// catalog is cached under a key of that endpoint: the same agent pointed at
// another endpoint is not served the first one's models. The catalog is the
// agent's base configuration's, which a profile is refused, undialed.
func TestEndpointACPAgentModelCatalog(t *testing.T) {
	first := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	second := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v1")
	agent := first.agent()
	agent.Profiles = []agentspec.Profile{{Name: "boxed", Sandbox: agentspec.SandboxWorkspace}}
	d, _ := newACPTestDaemon(t, map[string]agentspec.Agent{"remote": agent})
	ids := func(m *protocol.AgentModels) []string {
		var out []string
		for _, model := range m.GetModels() {
			out = append(out, model.GetId())
		}
		return out
	}
	models := func(refresh bool) []string {
		t.Helper()
		res, err := d.listAgentModels(t.Context(), &protocol.ListAgentModels{Agent: "remote", Refresh: refresh})
		if err != nil {
			t.Fatalf("list models (refresh=%v): %v", refresh, err)
		}
		return ids(res)
	}

	if _, err := d.listAgentModels(t.Context(), &protocol.ListAgentModels{Agent: "remote", Profile: "boxed", Refresh: true}); !errors.Is(err, errACPCatalogProfile) {
		t.Fatalf("models of a profile: %v, want errACPCatalogProfile", err)
	}
	if n := first.accepts.Load(); n != 0 {
		t.Fatalf("a profile's catalog dialed the endpoint %d times", n)
	}
	if got := models(true); !slices.Equal(got, []string{"model-alpha", "model-beta"}) {
		t.Fatalf("first endpoint's models = %v", got)
	}
	if got := models(false); !slices.Equal(got, []string{"model-alpha", "model-beta"}) {
		t.Fatalf("cached models = %v", got)
	}
	firstLaunch, err := agentspec.Resolve("remote", "", nil, nil, d.agents())
	if err != nil {
		t.Fatal(err)
	}
	firstKey := acpCatalogCacheKey(firstLaunch, d.isolateHome())
	if _, ok := acp.LoadCatalog(d.dir, "remote", firstKey, time.Hour); !ok {
		t.Fatal("the probe's catalog is not on disk under the endpoint's key")
	}
	raw, err := os.ReadFile(acp.CatalogPath(d.dir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), first.endpoint) {
		t.Fatal("the disk catalog spells out the endpoint")
	}

	repointAgent(d, "remote", second.agent())
	if got := models(false); len(got) != 0 {
		t.Fatalf("the second endpoint was served the first one's models: %v", got)
	}
	if got := models(true); !slices.Equal(got, []string{"v1-fast", "v1-deep"}) {
		t.Fatalf("second endpoint's models = %v", got)
	}
	if first.accepts.Load() == 0 || second.accepts.Load() == 0 {
		t.Fatalf("an endpoint was never probed: first=%d second=%d", first.accepts.Load(), second.accepts.Load())
	}
}

// repointAgent configures agent name of d as a, as an edit of its agents
// file would.
func repointAgent(d *Daemon, name string, a agentspec.Agent) {
	d.updateConfig(func(c *config.Config) { c.Agents[name] = a })
	d.agentFile.mu.Lock()
	d.agentFile.read = false
	d.agentFile.mu.Unlock()
}

// A stdio agent's catalog key is what it was before endpoints joined it, so
// catalogs already on disk stay valid.
func TestACPCatalogKeyOfAStdioAgentIsUnchanged(t *testing.T) {
	l := agentspec.Launch{Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersion2}}
	l.Command = []string{"/nonexistent/acp-agent", "--acp"}
	if got, want := acpCatalogCacheKey(l, false), "/nonexistent/acp-agent\x00--acp\x00ver=v2\x00auth=\x00iso=0\x00sb=\x00env="; got != want {
		t.Fatalf("stdio catalog key = %q, want %q", got, want)
	}
}

// mako can't confine an agent it doesn't start, so every way of starting an
// endpoint-only agent in a sandbox fails closed (#172), before the endpoint
// is dialed and before a home, a worktree or a session is made for it: the
// agent's own sandbox, or the one a sandboxed session passes on to what it
// spawns, opens, asks, or has a plugin ask in its folder. Such an agent is
// listed as neither spawnable nor askable, saying why.
func TestEndpointACPAgentRefusesSandbox(t *testing.T) {
	for _, transport := range []string{agentspec.ACPTransportHTTP, agentspec.ACPTransportUnix} {
		t.Run(transport, func(t *testing.T) {
			lead := serveFakeACPEndpoint(t, transport, "v2")
			e := serveFakeACPEndpoint(t, transport, "v2")
			boxed := e.agent()
			boxed.Sandbox = agentspec.SandboxWorkspace
			d, project := newEndpointTestDaemon(t, map[string]agentspec.Agent{"lead": lead.agent(), "remote": e.agent(), "boxed": boxed})

			if _, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "boxed", Project: project}); !errors.Is(err, agentspec.ErrSandboxEndpoint) {
				t.Errorf("open: %v, want ErrSandboxEndpoint", err)
			}
			if _, err := d.runAgentPrompt(t.Context(), &protocol.RunAgentPrompt{Agent: "boxed", Project: project, Prompt: "p"}); !errors.Is(err, agentspec.ErrSandboxEndpoint) {
				t.Errorf("one-shot: %v, want ErrSandboxEndpoint", err)
			}
			if _, err := d.listAgentModels(t.Context(), &protocol.ListAgentModels{Agent: "boxed", Refresh: true}); !errors.Is(err, agentspec.ErrSandboxEndpoint) {
				t.Errorf("catalog probe: %v, want ErrSandboxEndpoint", err)
			}
			for _, a := range d.availableAgents() {
				if a.Name == "boxed" && (a.Spawnable || a.Reason != agentspec.ErrSandboxEndpoint.Error()) {
					t.Errorf("list_agents offers boxed: %+v", a)
				}
			}
			if slices.ContainsFunc(d.spawnablePresets(), func(p spawnablePreset) bool { return p.Agent == "boxed" }) {
				t.Error("list_agent_profiles offers boxed")
			}
			if slices.ContainsFunc(d.agentInfo(), func(a *protocol.AgentInfo) bool { return a.GetName() == "boxed" && a.GetSpawnable() }) {
				t.Error("the node record marks boxed spawnable")
			}
			asks := pluginAsks{d}
			for _, c := range asks.Choices() {
				if c.Agent == "boxed" && (c.Askable || c.Reason != agentspec.ErrSandboxEndpoint.Error()) {
					t.Errorf("plugins may ask boxed: %+v", c)
				}
			}

			parent, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "lead", Project: project})
			if err != nil {
				t.Fatal(err)
			}
			peer := d.projectAgents.peer(parent.ID())
			if _, err := d.spawnProjectAgent(t.Context(), peer, spawnAgentArgs{Agent: "boxed", Prompt: "p"}); !errors.Is(err, agentspec.ErrSandboxEndpoint) {
				t.Errorf("spawn: %v, want ErrSandboxEndpoint", err)
			}

			sandboxSession(d, parent.ID())
			for _, args := range []spawnAgentArgs{{Agent: "remote", Prompt: "p"}, {Agent: "remote", Prompt: "p", Folder: project}} {
				if _, err := d.spawnProjectAgent(t.Context(), peer, args); !errors.Is(err, errSandboxEndpoint) {
					t.Errorf("spawn_agent(%+v) from a sandboxed session: %v, want errSandboxEndpoint", args, err)
				}
			}
			if _, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "remote", Project: project, ParentSessionId: parent.ID(), Prompt: "p"}); !errors.Is(err, errSandboxEndpoint) {
				t.Errorf("open under a sandboxed session: %v, want errSandboxEndpoint", err)
			}
			if _, err := d.runAgentPrompt(t.Context(), &protocol.RunAgentPrompt{Agent: "remote", Project: project, Prompt: "p", ParentSessionId: parent.ID()}); !errors.Is(err, errSandboxEndpoint) {
				t.Errorf("one-shot from a sandboxed session: %v, want errSandboxEndpoint", err)
			}
			if _, err := asks.Prepare("p", plugin.AgentQuestion{Agent: "remote", Root: project, MinSandbox: agentspec.SandboxWorkspace}); !errors.Is(err, errSandboxEndpoint) {
				t.Errorf("a plugin's ask in a sandboxed folder: %v, want errSandboxEndpoint", err)
			}
			if n := e.accepts.Load(); n != 0 {
				t.Fatalf("the endpoint was dialed %d times for sandboxed launches", n)
			}
			if got := len(d.listSessions()); got != 1 {
				t.Fatalf("refused launches left sessions: %d", got)
			}
			noHomesFor(t, "remote")
			noHomesFor(t, "boxed")

			// The connection itself refuses a sandbox it can't apply, rather
			// than dialing past it as it once did.
			launch, err := agentspec.Resolve("remote", "", nil, nil, d.agents())
			if err != nil {
				t.Fatal(err)
			}
			b := &acpBridge{d: d, agentName: "remote", launch: launch, box: &sandbox.Spec{}, stderr: newACPStderrTail(acpMaxStderrTailSize, nil)}
			if _, _, err := b.spawnAndInitialize(t.Context(), agentspec.ACPVersionAuto, false, false); !errors.Is(err, agentspec.ErrSandboxEndpoint) {
				t.Fatalf("spawnAndInitialize with a sandbox: %v, want ErrSandboxEndpoint", err)
			}
			if n := e.accepts.Load(); n != 0 {
				t.Fatalf("the endpoint was dialed %d times with a sandbox", n)
			}
		})
	}
}

// A sandboxed session reaches no other node: what it would have one start
// or ask there runs outside its sandbox, which no request carries.
func TestSandboxedSessionReachesNoOtherNode(t *testing.T) {
	lead := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	d, project := newEndpointTestDaemon(t, map[string]agentspec.Agent{"lead": lead.agent()})
	parent, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "lead", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	sandboxSession(d, parent.ID())
	h := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: parent.ID(), NodeId: "elsewhere"}, project, "", nil, "")
	if _, err := h.Ask(t.Context(), metaprompt.AskRequest{Agent: "lead", Prompt: "p"}); !errors.Is(err, errSandboxRemote) {
		t.Errorf("meta prompt ask on another node: %v, want errSandboxRemote", err)
	}
	if _, err := h.Spawn(t.Context(), metaprompt.SpawnRequest{Agent: "lead", Prompt: "p"}); !errors.Is(err, errSandboxRemote) {
		t.Errorf("meta prompt spawn on another node: %v, want errSandboxRemote", err)
	}
	if err := d.refuseRemoteFromSandbox(parent.ID()); !errors.Is(err, errSandboxRemote) {
		t.Errorf("a remote one-shot or meta prompt for a sandboxed session: %v, want errSandboxRemote", err)
	}
}

// Hardening #3 (§6.2): unknown non-empty session IDs fail closed everywhere
// (sandboxed, sandboxReach, refuseRemoteFromSandbox, catalogLimitFor,
// one-shot ParentSessionId, and startSessionAs parent).
func TestUnknownSessionIDFailsClosed(t *testing.T) {
	e := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	d, project := newEndpointTestDaemon(t, map[string]agentspec.Agent{"remote": e.agent()})
	known, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "remote", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	const unknown = "nonexistent-session-id"

	if !d.sandboxed(unknown) {
		t.Error("sandboxed(unknown) = false, want true (fail-closed)")
	}
	if d.sandboxed("") {
		t.Error("sandboxed(\"\") = true, want false")
	}
	if err := d.sandboxReach(unknown, known.ID(), false); !errors.Is(err, errSandboxReach) {
		t.Errorf("sandboxReach(unknown, known) = %v, want errSandboxReach", err)
	}
	if err := d.sandboxReach(unknown, known.ID(), true); !errors.Is(err, errSandboxReach) {
		t.Errorf("sandboxReach(unknown, known, msg) = %v, want errSandboxReach", err)
	}
	sandboxSession(d, known.ID())
	if err := d.sandboxReach(known.ID(), unknown, false); !errors.Is(err, errSandboxReach) {
		t.Errorf("sandboxReach(sandboxed, unknown) = %v, want errSandboxReach", err)
	}
	if err := d.refuseRemoteFromSandbox(unknown); !errors.Is(err, errSandboxRemote) {
		t.Errorf("refuseRemoteFromSandbox(unknown) = %v, want errSandboxRemote", err)
	}
	if !d.catalogLimitFor(unknown).cacheOnly {
		t.Error("catalogLimitFor(unknown).cacheOnly = false, want true")
	}
	dialed := e.accepts.Load()
	if _, err := d.runAgentPrompt(t.Context(), &protocol.RunAgentPrompt{
		Agent: "remote", Project: project, Prompt: "p", ParentSessionId: unknown,
	}); err == nil {
		t.Error("runAgentPrompt with unknown ParentSessionId succeeded, want fail-closed error")
	}
	if _, err := d.startSessionAs(t.Context(), newSessionID(), &protocol.OpenSession{
		Agent: "remote", Project: project,
	}, unknown); err == nil {
		t.Error("startSessionAs with unknown parent succeeded, want fail-closed error")
	}
	if n := e.accepts.Load() - dialed; n != 0 {
		t.Fatalf("unknown session refusals dialed endpoint %d times", n)
	}
}

// Hardening #4 (§6.2, #187 item 3): daemonMetaPromptHost snapshots the
// caller's sandbox floor at creation time and passes it directly into
// Spawn/Ask/Agents so replacing or closing the parent cannot drop the floor.
func TestMetaPromptHostSnapshotsSandboxFloor(t *testing.T) {
	lead := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	remote := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	d, project := newEndpointTestDaemon(t, map[string]agentspec.Agent{
		"lead":   lead.agent(),
		"remote": remote.agent(),
	})
	parent, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "lead", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	sandboxSession(d, parent.ID())

	// Snapshot floor while parent is sandboxed (bound to immutable ExecOrigin).
	h := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: parent.ID()}, project, "", nil, "")
	if h.sandboxFloor() != agentspec.SandboxWorkspace {
		t.Fatalf("sandboxFloor = %q, want %q", h.sandboxFloor(), agentspec.SandboxWorkspace)
	}
	hRemote := d.newMetaPromptHost(&protocol.RunMetaPrompt{SessionId: parent.ID(), NodeId: "elsewhere"}, project, "", nil, "")

	// Replace parent's saved record with an UNSANDBOXED entry (same ID).
	if run, ok := d.storeSessions().Run(parent.ID()); ok {
		rp := run.Persist()
		rp.Launch.Sandbox = ""
		d.storeSessions().ReattachRun(parent.ID(), rp, run.Session())
	}
	d.storeSessions().Update(func(records map[string]*sessionstore.Record) bool {
		rec := records[parent.ID()]
		if rec == nil {
			return false
		}
		cp := rec.Clone()
		cp.Def.Sandbox = ""
		records[parent.ID()] = cp
		return true
	})

	// Both Spawn and Ask MUST still honor the immutable ExecOrigin floor and
	// refuse the unconfinable endpoint-only agent with 0 dials!
	if _, err := h.Spawn(t.Context(), metaprompt.SpawnRequest{Agent: "remote", Prompt: "p"}); !errors.Is(err, errSandboxEndpoint) {
		t.Fatalf("Spawn after parent sandbox cleared = %v, want errSandboxEndpoint", err)
	}
	if _, err := h.Ask(t.Context(), metaprompt.AskRequest{Agent: "remote", Prompt: "p"}); !errors.Is(err, errSandboxEndpoint) {
		t.Fatalf("Ask after parent sandbox cleared = %v, want errSandboxEndpoint", err)
	}
	// Agents catalog refresh MUST stay cache-only and never probe remote endpoint!
	if _, err := h.Agents(t.Context(), "remote", true); err != nil {
		t.Fatalf("Agents: %v", err)
	}
	if n := remote.accepts.Load(); n != 0 {
		t.Fatalf("snapshotted meta host dialed remote endpoint %d times", n)
	}

	// Remote forwarding on a host bound to a sandboxed ExecOrigin MUST still be
	// refused even after the parent's saved entry is cleared.
	if _, err := hRemote.Spawn(t.Context(), metaprompt.SpawnRequest{Agent: "remote", Prompt: "p"}); !errors.Is(err, errSandboxRemote) {
		t.Fatalf("remote Spawn with snapshotted floor = %v, want errSandboxRemote", err)
	}
	if _, err := hRemote.Ask(t.Context(), metaprompt.AskRequest{Agent: "remote", Prompt: "p"}); !errors.Is(err, errSandboxRemote) {
		t.Fatalf("remote Ask with snapshotted floor = %v, want errSandboxRemote", err)
	}

	// Closing/removing parent completely: Spawn and Ask MUST still fail closed.
	if err := d.closeSession(parent.ID()); err != nil {
		t.Fatalf("closeSession(parent): %v", err)
	}
	if _, err := h.Spawn(t.Context(), metaprompt.SpawnRequest{Agent: "remote", Prompt: "p"}); err == nil {
		t.Fatal("Spawn after parent deleted succeeded, want error")
	}
	if _, err := h.Ask(t.Context(), metaprompt.AskRequest{Agent: "remote", Prompt: "p"}); err == nil {
		t.Fatal("Ask after parent deleted succeeded, want error")
	}
	if n := remote.accepts.Load(); n != 0 {
		t.Fatalf("closed-parent meta host dialed remote endpoint %d times", n)
	}
}

// A fork of a session in the sandbox runs in it too, which an endpoint-only
// agent can't: it is refused before the agent forks the conversation.
func TestForkOfASandboxedEndpointSessionIsRefusedFirst(t *testing.T) {
	e := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	d, project := newEndpointTestDaemon(t, map[string]agentspec.Agent{"remote": e.agent()})
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "remote", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	sandboxSession(d, s.ID()) // as one saved before such sandboxes were refused
	_, err = d.rewindSession(t.Context(), &protocol.RewindSession{SessionId: s.ID(), ForkTip: true, ExpectedConversationId: s.Info().GetConversationId()})
	if !errors.Is(err, errSandboxEndpoint) {
		t.Fatalf("fork: %v, want errSandboxEndpoint", err)
	}
	if n := e.forks.Load(); n != 0 {
		t.Fatalf("the agent was asked to fork %d times", n)
	}
	if got := len(d.listSessions()); got != 1 {
		t.Fatalf("the refused fork left sessions: %d", got)
	}
}

// Mako starts no process of an endpoint-only agent, so makes it no home,
// even one whose name has an isolated home otherwise.
func TestEndpointACPAgentGetsNoHome(t *testing.T) {
	e := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	d, project := newEndpointTestDaemon(t, map[string]agentspec.Agent{"claude": e.agent()})
	d.updateConfig(func(c *config.Config) { c.IsolateHome = true })
	d.agentFile.mu.Lock()
	d.agentFile.read = false
	d.agentFile.mu.Unlock()
	if !d.isolateHome() || !agentspec.SupportsHomeIsolation("claude") {
		t.Fatal("claude would get no isolated home anyway")
	}
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: project, Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	waitForChatReply(t, d, s.ID(), "hi")
	noHomesFor(t, "claude")
}

// A session of an endpoint-only agent saved running in a sandbox (as one
// could be before they were refused) is not reconnected when the daemon
// restarts: it is left as saved, undialed and with no home made for it, and
// opening it says why.
func TestRestoredEndpointSessionRefusesASandbox(t *testing.T) {
	e := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	d, project := newEndpointTestDaemon(t, map[string]agentspec.Agent{"remote": e.agent()})
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "remote", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	id := s.ID()
	d.detachAllACPBridges()
	d.sessions.detachAll()
	sandboxSession(d, id)
	if err := d.storeSessions().Flush(); err != nil {
		t.Fatal(err)
	}
	dialed := e.accepts.Load()

	next := restartACPTestDaemon(t, d)
	run, err := next.runDir()
	if err != nil {
		t.Fatal(err)
	}
	live, _, deferred, err := next.reattachCores(t.Context(), run)
	if err != nil || live[id] || !slices.ContainsFunc(deferred, func(m corewire.Metadata) bool { return m.SessionID == id }) {
		t.Fatalf("reattach: %v, live=%v, deferred=%v", err, live, deferred)
	}
	defer next.sessions.closeAll()
	if n := e.accepts.Load() - dialed; n != 0 {
		t.Fatalf("restoring the sandboxed session dialed its endpoint %d times", n)
	}
	noHomesFor(t, "remote")
	rec, ok := next.savedRecord(id)
	rp, hasRun := next.storeSessions().RunPersist(id)
	if !ok || !hasRun || rp.Phase != sessionstore.PhaseLive {
		t.Fatalf("the session was not kept as saved: rec=%+v run=%+v", rec, rp)
	}
	_, err = next.startSession(t.Context(), id, rec.Def.Request)
	if !errors.Is(err, errSandboxEndpoint) || !strings.Contains(err.Error(), "boot could not recover it") {
		t.Fatalf("open the unrecovered session: %v, want why it was not recovered", err)
	}
	if n := e.accepts.Load() - dialed; n != 0 {
		t.Fatalf("opening the sandboxed session dialed its endpoint %d times", n)
	}
}

// A session reconnects, after a restart, to the endpoint it was connected
// to, which the configuration may since have moved; the bridge speaks for
// that endpoint, whose catalog it records, not for the configured one.
func TestRestoredEndpointSessionKeepsItsEndpoint(t *testing.T) {
	first := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	moved := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	d, project := newEndpointTestDaemon(t, map[string]agentspec.Agent{"remote": first.agent()})
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "remote", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	id := s.ID()
	d.detachAllACPBridges()
	d.sessions.detachAll()

	next := restartACPTestDaemon(t, d)
	repointAgent(next, "remote", moved.agent())
	run, err := next.runDir()
	if err != nil {
		t.Fatal(err)
	}
	live, _, _, err := next.reattachCores(t.Context(), run)
	if err != nil || !live[id] {
		t.Fatalf("reattach: %v, live=%v", err, live)
	}
	restored := next.acpBridge(id)
	defer next.closeAllACPBridges()
	defer next.sessions.closeAll()
	if got := restored.launch.ACP.Endpoint; got != first.endpoint {
		t.Fatalf("the restored bridge speaks for %s, want the endpoint it reconnected to, %s", got, first.endpoint)
	}
	configured, err := agentspec.Resolve("remote", "", nil, nil, next.agents())
	if err != nil {
		t.Fatal(err)
	}
	if acpCatalogCacheKey(restored.launch, next.isolateHome()) == acpCatalogCacheKey(configured, next.isolateHome()) {
		t.Fatal("the restored session's catalog would pass for the moved endpoint's")
	}
	if n := moved.accepts.Load(); n != 0 {
		t.Fatalf("the moved endpoint was dialed %d times", n)
	}
}

// FuzzSandboxFloor verifies sandbox lattice monotonicity and fail-closed
// endpoint refusal across combinations of parent/floor/configured sandboxes.
func FuzzSandboxFloor(f *testing.F) {
	modes := []string{"", agentspec.SandboxWorkspaceSSH, agentspec.SandboxWorkspace}
	for a := range len(modes) {
		for b := range len(modes) {
			for c := range len(modes) {
				f.Add(uint8(a), uint8(b), uint8(c))
			}
		}
	}
	f.Fuzz(func(t *testing.T, a, b, c uint8) {
		m1 := modes[int(a)%len(modes)]
		m2 := modes[int(b)%len(modes)]
		own := modes[int(c)%len(modes)]

		floor := agentspec.InheritedSandbox(m1, m2)
		final := agentspec.InheritedSandbox(floor, own)

		// Monotonicity: final tier must be at least as strict (<=) as every input.
		if sandboxTier(final) > sandboxTier(m1) || sandboxTier(final) > sandboxTier(m2) || sandboxTier(final) > sandboxTier(own) {
			t.Fatalf("sandbox floor weakened: m1=%q m2=%q own=%q => final=%q", m1, m2, own, final)
		}
		// Endpoint-only ACP launch with any non-empty final sandbox must be refused.
		launch := agentspec.Launch{
			Protocol: agentspec.ProtocolACP,
			ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "http://127.0.0.1:9/acp"},
			Sandbox:  final,
		}
		err := checkConfinable("remote", launch)
		if final != "" && !errors.Is(err, errSandboxEndpoint) {
			t.Fatalf("checkConfinable(final=%q) = %v, want errSandboxEndpoint", final, err)
		}
		if final == "" && err != nil {
			t.Fatalf("checkConfinable(final=\"\") = %v, want nil", err)
		}
	})
}

package daemon

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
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
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Endpoint-only ACP agents (#170, #172): an agent configured with only
// acp.endpoint is one mako reaches rather than starts. These tests serve the
// fake ACP agents of acp_bridge_test.go in-process at such an endpoint.

// fakeACPEndpoint is a fake ACP agent served at an endpoint of its own.
type fakeACPEndpoint struct {
	transport, endpoint string
	hits                atomic.Int64 // HTTP requests, or Unix connections, it took
}

// agent is an endpoint-only agent of e.
func (e *fakeACPEndpoint) agent() agentspec.Agent {
	return agentspec.Agent{Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{Transport: e.transport, Endpoint: e.endpoint}}
}

// serveFakeACPEndpoint serves the fake ACP agent of version ("v1" or "v2")
// over transport ("http" or "unix") until the test ends. Call it before the
// daemon is made, so the daemon's sessions close before the server does.
func serveFakeACPEndpoint(t *testing.T, transport, version string) *fakeACPEndpoint {
	t.Helper()
	e := &fakeACPEndpoint{transport: transport}
	serve := func(ctx context.Context, tr acpgo.Transport) error { return serveACPTestPeer(ctx, tr, version) }
	switch transport {
	case agentspec.ACPTransportHTTP:
		srv := acphttp.NewServer(serve)
		h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			e.hits.Add(1)
			srv.ServeHTTP(w, r)
		}))
		t.Cleanup(func() {
			srv.Close()
			h.CloseClientConnections()
			h.Close()
		})
		e.endpoint = h.URL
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
				e.hits.Add(1)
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

// stdioACPParent is a stdio ACP agent to open the sessions that spawn.
var stdioACPParent = agentspec.Agent{
	Protocol: agentspec.ProtocolACP,
	Command:  []string{os.Args[0]},
	Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v2"},
	ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
}

// sandboxSession marks session id as one that runs in the sandbox, as a
// session started in it is, whether or not this platform has one.
func sandboxSession(d *Daemon, id string) {
	d.sessionMu.Lock()
	saved := d.saved[id]
	saved.Sandbox = agentspec.SandboxWorkspace
	d.saved[id] = saved
	d.sessionMu.Unlock()
}

// An endpoint-only agent is offered to spawn, as this node lists it and as
// other nodes see it, and spawn_agent starts it and hands it its task.
func TestEndpointACPAgentIsSpawnable(t *testing.T) {
	for _, transport := range []string{agentspec.ACPTransportHTTP, agentspec.ACPTransportUnix} {
		t.Run(transport, func(t *testing.T) {
			e := serveFakeACPEndpoint(t, transport, "v2")
			d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"mockv2": stdioACPParent, "remote": e.agent()})
			parent, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "mockv2", Project: project})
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

// An agent behind an endpoint on another machine can't see this machine's
// folders, so a spawn that picks a folder or makes a worktree is refused,
// before any worktree is made or the endpoint dialed.
func TestEndpointACPAgentOffThisMachineSpawnsOnlyInPlace(t *testing.T) {
	faraway := agentspec.Agent{Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{
		Transport: agentspec.ACPTransportHTTP, Endpoint: "http://192.0.2.1:9/acp", // TEST-NET-1: never dialed
	}}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"mockv2": stdioACPParent, "faraway": faraway})
	parent, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "mockv2", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	peer := d.projectAgents.peer(parent.ID())
	for _, args := range []spawnAgentArgs{
		{Agent: "faraway", Prompt: "p", Folder: project},
		{Agent: "faraway", Prompt: "p", Worktree: true},
		{Agent: "faraway", Prompt: "p", Branch: "feat/x"},
	} {
		if _, err := d.spawnProjectAgent(t.Context(), peer, args); !errors.Is(err, errSpawnFolderEndpoint) {
			t.Errorf("spawn_agent(%+v) = %v, want errSpawnFolderEndpoint", args, err)
		}
	}
	if len(d.listSessions()) != 1 {
		t.Fatalf("a refused spawn left sessions: %d", len(d.listSessions()))
	}
}

// mako.ask and the like run a one-shot prompt on an endpoint-only agent.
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

// Refreshing an endpoint-only agent's models probes its endpoint, and the
// catalog is cached under a key of that endpoint: the same agent pointed at
// another endpoint is not served the first one's models.
func TestEndpointACPAgentModelCatalog(t *testing.T) {
	first := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	second := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v1")
	d, _ := newACPTestDaemon(t, map[string]agentspec.Agent{"remote": first.agent()})
	ids := func(m *protocol.AgentModels) []string {
		var out []string
		for _, model := range m.GetModels() {
			out = append(out, model.GetId())
		}
		return out
	}
	models := func(refresh bool) []string {
		t.Helper()
		res, err := d.listAgentModelsLocal(t.Context(), "remote", refresh)
		if err != nil {
			t.Fatalf("list models (refresh=%v): %v", refresh, err)
		}
		return ids(res)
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

	d.updateConfig(func(c *config.Config) { c.Agents["remote"] = second.agent() })
	d.agentFile.mu.Lock()
	d.agentFile.read = false
	d.agentFile.mu.Unlock()
	if got := models(false); len(got) != 0 {
		t.Fatalf("the second endpoint was served the first one's models: %v", got)
	}
	if got := models(true); !slices.Equal(got, []string{"v1-fast", "v1-deep"}) {
		t.Fatalf("second endpoint's models = %v", got)
	}
	if first.hits.Load() == 0 || second.hits.Load() == 0 {
		t.Fatalf("an endpoint was never probed: first=%d second=%d", first.hits.Load(), second.hits.Load())
	}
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
// endpoint-only agent in a sandbox fails closed, before the endpoint is
// dialed (#172): the agent's own sandbox, or the one a sandboxed parent
// passes on to what it spawns or asks.
func TestEndpointACPAgentRefusesSandbox(t *testing.T) {
	e := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	boxed := e.agent()
	boxed.Sandbox = agentspec.SandboxWorkspace
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"mockv2": stdioACPParent, "remote": e.agent(), "boxed": boxed})

	if _, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "boxed", Project: project}); !errors.Is(err, agentspec.ErrSandboxEndpoint) {
		t.Errorf("open: %v, want ErrSandboxEndpoint", err)
	}
	if _, err := d.runAgentPrompt(t.Context(), &protocol.RunAgentPrompt{Agent: "boxed", Project: project, Prompt: "p"}); !errors.Is(err, agentspec.ErrSandboxEndpoint) {
		t.Errorf("one-shot: %v, want ErrSandboxEndpoint", err)
	}
	if _, err := d.listAgentModelsLocal(t.Context(), "boxed", true); !errors.Is(err, agentspec.ErrSandboxEndpoint) {
		t.Errorf("catalog probe: %v, want ErrSandboxEndpoint", err)
	}

	parent, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "mockv2", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	peer := d.projectAgents.peer(parent.ID())
	if _, err := d.spawnProjectAgent(t.Context(), peer, spawnAgentArgs{Agent: "boxed", Prompt: "p"}); !errors.Is(err, agentspec.ErrSandboxEndpoint) {
		t.Errorf("spawn: %v, want ErrSandboxEndpoint", err)
	}

	sandboxSession(d, parent.ID())
	if _, err := d.spawnProjectAgent(t.Context(), peer, spawnAgentArgs{Agent: "remote", Prompt: "p"}); !errors.Is(err, errSandboxEndpoint) {
		t.Errorf("spawn from a sandboxed session: %v, want errSandboxEndpoint", err)
	}
	if _, err := d.runAgentPrompt(t.Context(), &protocol.RunAgentPrompt{Agent: "remote", Project: project, Prompt: "p", ParentSessionId: parent.ID()}); !errors.Is(err, errSandboxEndpoint) {
		t.Errorf("one-shot from a sandboxed session: %v, want errSandboxEndpoint", err)
	}
	if n := e.hits.Load(); n != 0 {
		t.Fatalf("the endpoint was dialed %d times for sandboxed launches", n)
	}
	if got := len(d.listSessions()); got != 1 {
		t.Fatalf("refused launches left sessions: %d", got)
	}

	// The connection itself refuses a sandbox it can't apply, rather than
	// dialing past it as it once did.
	launch, err := agentspec.Resolve("remote", "", nil, nil, d.agents())
	if err != nil {
		t.Fatal(err)
	}
	b := &acpBridge{d: d, agentName: "remote", launch: launch, box: &sandbox.Spec{}, stderr: newACPStderrTail(acpMaxStderrTailSize, nil)}
	if _, _, err := b.spawnAndInitialize(t.Context(), agentspec.ACPVersionAuto, false, false); !errors.Is(err, agentspec.ErrSandboxEndpoint) {
		t.Fatalf("spawnAndInitialize with a sandbox: %v, want ErrSandboxEndpoint", err)
	}
	if n := e.hits.Load(); n != 0 {
		t.Fatalf("the endpoint was dialed %d times with a sandbox", n)
	}
}

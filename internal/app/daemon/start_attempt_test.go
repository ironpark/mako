//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/textgen"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
	"google.golang.org/protobuf/proto"
)

// A start of a session is one attempt (startAttempt): its launch is pinned,
// and checked, before anything is done for it, and the entry it saves is
// found again by the attempt, however the entry changes as it runs.

var testCore struct {
	once sync.Once
	path string
	err  error
}

// testCoreBinary is mako-core, built once for the tests that run it.
func testCoreBinary(t *testing.T) string {
	t.Helper()
	testCore.once.Do(func() {
		dir, err := os.MkdirTemp("", "mako-test-core-")
		if err != nil {
			testCore.err = err
			return
		}
		registerTestMainCleanup(func() { _ = os.RemoveAll(dir) })
		testCore.path = filepath.Join(dir, "mako-core")
		if out, err := exec.Command("go", "build", "-o", testCore.path, "github.com/ironpark/mako/cmd/mako-core").CombinedOutput(); err != nil {
			testCore.err = errors.New(string(out))
		}
	})
	if testCore.err != nil {
		t.Fatalf("build mako-core: %v", testCore.err)
	}
	return testCore.path
}

// unsupportedSandbox is a platform with no sandbox backend.
type unsupportedSandbox struct{ unconfinedSandbox }

func (unsupportedSandbox) Supported() error { return errors.New("no sandbox backend here") }

// gatedSandbox holds a start where it wraps its agent's command, until
// released.
type gatedSandbox struct {
	unconfinedSandbox
	reached, release chan struct{}
}

func (g gatedSandbox) Command(spec sandbox.Spec, argv []string) ([]string, error) {
	close(g.reached)
	<-g.release
	return g.unconfinedSandbox.Command(spec, argv)
}

// branchModel is a text model that names branches, counting the times it is
// asked; then, if set, it runs after.
func branchModel(t *testing.T, d *Daemon, then func()) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if then != nil {
			then()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"sample-branch"}}]}`))
	}))
	t.Cleanup(srv.Close)
	d.updateConfig(func(c *config.Config) {
		c.TextModel = config.TextModel{Provider: textgen.ProviderOpenAICompatible, BaseURL: srv.URL + "/v1", Model: "mini"}
	})
	return &calls
}

// A failed start puts back what was saved before it, though the entry it
// saved was renamed as its agent initialized: no running session is left
// in memory, nor a stopped one on disk.
func TestAFailedStartIsUndoneThoughRenamed(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	a := agentspec.Agent{Protocol: agentspec.ProtocolACP, Command: []string{os.Args[0]}, Env: map[string]string{"MAKO_TEST_ACP_SERVER": "v2"}, ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersion2}}
	d, dir := newACPTestDaemon(t, map[string]agentspec.Agent{"gated": a})
	ready := filepath.Join(dir, "ready")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	id := newSessionID()
	done := make(chan error, 1)
	go func() {
		_, err := d.startSession(ctx, id, &protocol.OpenSession{Agent: "gated", Project: dir, Env: map[string]string{"MAKO_TEST_ACP_INIT_READY": ready, "MAKO_TEST_ACP_INIT_RELEASE": filepath.Join(dir, "release")}})
		done <- err
	}()
	waitForWithin(t, 20*time.Second, "the agent to initialize", func() bool { _, err := os.Stat(ready); return err == nil })
	if _, err := d.renameSession(id, "renamed as it started"); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a cancelled start succeeded")
	}
	if e, ok := d.savedEntry(id); ok {
		t.Fatalf("the failed start is still saved: %q %s", e.Info.GetName(), e.Info.GetState())
	}
	if err := d.flushSessions(); err != nil {
		t.Fatal(err)
	}
	if e, ok := restartACPTestDaemon(t, d).savedEntry(id); ok {
		t.Fatalf("the failed start is saved on disk: %q %s", e.Info.GetName(), e.Info.GetState())
	}
}

// A resume whose agent declines the saved conversation, after the bridge
// fell back from ACP v2 to v1 (a second core run), leaves no intent behind:
// the next start is refused by the agent again, not by the last one's
// leftovers.
func TestAFailedResumeAfterAFallbackLeavesNoIntent(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	a := agentspec.Agent{Protocol: agentspec.ProtocolACP, Command: []string{os.Args[0]}, Env: map[string]string{"MAKO_TEST_ACP_SERVER": "v1", "MAKO_TEST_ACP_REJECT_RESUME": "1"}, ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersionAuto}}
	d, dir := newACPTestDaemon(t, map[string]agentspec.Agent{"omp": a})
	d.coreBinary = testCoreBinary(t)
	id := newSessionID()
	req := &protocol.OpenSession{Agent: "omp", Project: dir}
	d.sessionMu.Lock()
	d.saved[id] = savedSession{Info: &protocol.SessionInfo{Id: id, Agent: "omp", Project: dir, Headless: true, State: protocol.StateStopped}, Request: req, ACPSessionID: "saved"}
	d.sessionMu.Unlock()
	for range 2 {
		_, err := d.resumeSession(t.Context(), id)
		if err == nil || !strings.Contains(err.Error(), "rejected the saved ACP session") {
			t.Fatalf("resume: %v, want the agent's refusal", err)
		}
		if e, _ := d.savedEntry(id); e.Intent != "" || e.StartID != "" {
			t.Fatalf("the failed resume left intent %q (run %q, start %q)", e.Intent, e.RunID, e.StartID)
		}
	}
}

// A second start of a session waits for the first, which it neither takes
// the devices of nor mistakes for a stopped session; a name given as the
// first starts is the session's once it runs.
func TestAStartIsTheOneUnderWay(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d, dir := newACPTestDaemon(t, map[string]agentspec.Agent{"boxed": {Command: []string{"/bin/cat"}, Sandbox: agentspec.SandboxWorkspace}})
	withADB(t, d, true, "S1")
	gate := gatedSandbox{reached: make(chan struct{}), release: make(chan struct{})}
	d.confinement = gate
	id := newSessionID()
	done := make(chan error, 1)
	go func() {
		_, err := d.startSession(t.Context(), id, &protocol.OpenSession{Agent: "boxed", Project: dir, Devices: []string{"S1"}})
		done <- err
	}()
	select {
	case <-gate.reached:
	case err := <-done:
		t.Fatalf("start: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("the start did not reach its sandbox")
	}
	if l := d.listSessions(); len(l) != 1 || l[0].GetState() != protocol.StateStarting {
		t.Errorf("listed as it starts: %v, want one starting", l)
	}
	if _, err := d.renameSession(id, "named as it started"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	_, err := d.resumeSession(ctx, id)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a second start: %v, want it to wait for the first", err)
	}
	if n := len(d.leases.list()); n != 1 {
		t.Errorf("%d leases after the second start gave up, want the first's", n)
	}
	close(gate.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if e, _ := d.savedEntry(id); e.Info.GetName() != "named as it started" || e.Intent != "" {
		t.Errorf("started as %q (intent %q), want the name it was given", e.Info.GetName(), e.Intent)
	}
	if s, _ := d.sessions.get(id); s.Info().GetName() != "named as it started" {
		t.Errorf("the running session is named %q", s.Info().GetName())
	}
	if err := d.closeSession(id); err != nil {
		t.Fatal(err)
	}
}

// What a lent device sets, its agent's configured arguments expand to, as
// its environment has it.
func TestADeviceSetsWhatItsAgentsArgumentsSay(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	t.Setenv("ANDROID_SERIAL", "")
	a := agentspec.Agent{Command: []string{"/bin/sh", "-c", `printf '%s/%s' "$1" "$ANDROID_SERIAL" > result; exec cat`, "device"}, Args: []string{"$ANDROID_SERIAL"}}
	d, dir := newACPTestDaemon(t, map[string]agentspec.Agent{"dev": a})
	withADB(t, d, true, "S1")
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "dev", Project: dir, Devices: []string{"S1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer d.closeSession(s.ID())
	var got []byte
	waitFor(t, "the agent's output", func() bool { got, _ = os.ReadFile(filepath.Join(dir, "result")); return len(got) > 0 })
	if string(got) != "S1/S1" {
		t.Fatalf("argument/environment = %q, want S1/S1", got)
	}
}

// A branch is named for a session only once its launch is one this node
// can start: not for one in a sandbox this platform has no backend for, nor
// for one whose device can't be lent.
func TestABranchIsNamedOnlyForALaunchThatStarts(t *testing.T) {
	for name, open := range map[string]*protocol.OpenSession{
		"sandbox": {Agent: "boxed"},
		"device":  {Agent: "plain", Devices: []string{"missing"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("MAKO_HOME", t.TempDir())
			d, dir := newACPTestDaemon(t, map[string]agentspec.Agent{
				"boxed": {Protocol: agentspec.ProtocolACP, Command: []string{os.Args[0]}, Sandbox: agentspec.SandboxWorkspace},
				"plain": {Protocol: agentspec.ProtocolACP, Command: []string{os.Args[0]}},
			})
			d.confinement = unsupportedSandbox{}
			calls := branchModel(t, d, nil)
			open.Project, open.Prompt, open.Worktree = dir, "Fix device discovery", &protocol.Worktree{}
			if _, err := d.openSession(t.Context(), open); err == nil {
				t.Fatal("the launch started")
			}
			if n := calls.Load(); n != 0 {
				t.Fatalf("the model named %d branches for a launch refused", n)
			}
		})
	}
}

// A session starts with the launch its branch was named for, though its
// agent's configuration changes as the model names it.
func TestASessionStartsTheLaunchItsBranchWasNamedFor(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	stdio := agentspec.Agent{Protocol: agentspec.ProtocolACP, Command: []string{os.Args[0]}, Env: map[string]string{"MAKO_TEST_ACP_SERVER": "v2"}, ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersion2}}
	d, _ := newACPTestDaemon(t, map[string]agentspec.Agent{"moving": stdio})
	dir, _ := gitRepo(t)
	calls := branchModel(t, d, func() {
		repointAgent(d, "moving", agentspec.Agent{Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "http://127.0.0.1:1"}})
	})
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "moving", Project: dir, Prompt: "Fix device discovery", Worktree: &protocol.Worktree{}})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if calls.Load() == 0 {
		t.Fatal("the model named no branch")
	}
	if b := d.acpBridge(s.ID()); b == nil || len(b.launch.Command) == 0 {
		t.Fatal("the session does not run the launch it was opened with")
	}
}

// A plugin's ask is refused before its checkout for a sandbox this
// platform has no backend for.
func TestAPluginAskIsPreparedWithEveryRefusal(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d, dir := newACPTestDaemon(t, map[string]agentspec.Agent{"plain": {Protocol: agentspec.ProtocolACP, Command: []string{os.Args[0]}}})
	d.confinement = unsupportedSandbox{}
	_, err := pluginAsks{d}.Prepare("p", plugin.AgentQuestion{Agent: "plain", Root: dir, Prompt: "p", MinSandbox: agentspec.SandboxWorkspace})
	if err == nil || !strings.Contains(err.Error(), "no sandbox backend here") {
		t.Fatalf("prepare: %v, want the platform's refusal", err)
	}
}

// A fork whose session the platform can't start is refused before its
// agent forks the conversation.
func TestAForkIsRefusedBeforeItsAgentForks(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	a := agentspec.Agent{Protocol: agentspec.ProtocolACP, Command: []string{os.Args[0]}, Env: map[string]string{"MAKO_TEST_ACP_SERVER": "v2"}, ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersion2}, Sandbox: agentspec.SandboxWorkspace}
	d, dir := newACPTestDaemon(t, map[string]agentspec.Agent{"boxed": a})
	d.confinement = unconfinedSandbox{}
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "boxed", Project: dir, Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	waitForChatReply(t, d, s.ID(), "hi")
	logs := func() []string {
		m, _ := filepath.Glob(filepath.Join(d.dir, "*", "*.acp.jsonl"))
		n, _ := filepath.Glob(filepath.Join(d.dir, "*.acp.jsonl"))
		return append(m, n...)
	}
	before := logs()
	d.confinement = unsupportedSandbox{}
	_, err = d.rewindSession(t.Context(), &protocol.RewindSession{SessionId: s.ID(), ForkTip: true, ExpectedConversationId: s.Info().GetConversationId()})
	if err == nil || !strings.Contains(err.Error(), "no sandbox backend here") {
		t.Fatalf("fork: %v, want the platform's refusal", err)
	}
	if after := logs(); len(after) != len(before) {
		t.Fatalf("the refused fork copied the conversation: %v, then %v", before, after)
	}
}

// A saved session of an endpoint-only agent is not reconnected by a daemon
// without a core, which offers no such agent to spawn either: it is left as
// saved, undialed, and opening it says why.
func TestACorelessDaemonLeavesAnEndpointSession(t *testing.T) {
	e := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	d, project := newEndpointTestDaemon(t, map[string]agentspec.Agent{"remote": e.agent()})
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "remote", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	id := s.ID()
	d.detachAllACPBridges()
	d.sessions.detachAll()

	next := restartACPTestDaemon(t, d)
	next.coreBinary = ""
	defer next.closeAllACPBridges()
	defer next.sessions.closeAll()
	run, err := next.runDir()
	if err != nil {
		t.Fatal(err)
	}
	dialed := e.accepts.Load()
	live, _, _, err := next.reattachCores(t.Context(), run)
	if err != nil || live[id] {
		t.Fatalf("reattach: %v, live=%v", err, live)
	}
	entry, ok := next.savedEntry(id)
	if !ok {
		t.Fatal("the session is no longer saved")
	}
	if _, err := next.startSession(t.Context(), id, entry.Request); !errors.Is(err, errEndpointSessionCore) {
		t.Fatalf("open: %v, want errEndpointSessionCore", err)
	}
	if n := e.accepts.Load() - dialed; n != 0 {
		t.Fatalf("the endpoint was dialed %d times", n)
	}
	for _, a := range next.availableAgents() {
		if a.Name == "remote" && (a.Spawnable || a.Reason != errEndpointSessionCore.Error()) {
			t.Errorf("offered to spawn: %+v", a)
		}
	}
	for _, a := range next.Self().GetAgents() {
		if a.GetName() == "remote" && a.GetSpawnable() {
			t.Errorf("listed spawnable: %v", a)
		}
	}
}

// A session reconnected after a restart to its endpoint is so though its
// agent has since been configured to start over stdio, with no acp block.
func TestARestoredEndpointSessionOfAnAgentNowStarted(t *testing.T) {
	e := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	d, project := newEndpointTestDaemon(t, map[string]agentspec.Agent{"remote": e.agent()})
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "remote", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	id := s.ID()
	d.detachAllACPBridges()
	d.sessions.detachAll()

	next := restartACPTestDaemon(t, d)
	repointAgent(next, "remote", agentspec.Agent{Protocol: agentspec.ProtocolACP, Command: []string{os.Args[0]}})
	defer next.closeAllACPBridges()
	defer next.sessions.closeAll()
	run, err := next.runDir()
	if err != nil {
		t.Fatal(err)
	}
	live, _, _, err := next.reattachCores(t.Context(), run)
	if err != nil || !live[id] {
		t.Fatalf("reattach: %v, live=%v", err, live)
	}
	if got := next.acpBridge(id).launch.ACP.Endpoint; got != e.endpoint {
		t.Fatalf("reconnected to %q, want %q", got, e.endpoint)
	}
}

// A catalog is the one of the launch an agent's configuration resolves to
// now: not the endpoint's it was moved from, nor any when it resolves to
// none.
func TestTheCatalogOfAMovedAgentIsNotTheOldOnes(t *testing.T) {
	e := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	d, _ := newEndpointTestDaemon(t, map[string]agentspec.Agent{"remote": e.agent()})
	res, err := d.listAgentModels(t.Context(), &protocol.ListAgentModels{Agent: "remote", Refresh: true})
	if err != nil || len(res.GetModels()) == 0 {
		t.Fatalf("catalog: %v, %v", res, err)
	}
	for name, a := range map[string]agentspec.Agent{
		"moved":      {Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "http://127.0.0.1:1"}},
		"unresolved": {Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "http://127.0.0.1:1"}, Sandbox: agentspec.SandboxWorkspace},
	} {
		repointAgent(d, "remote", a)
		if res, _ := d.listAgentModels(t.Context(), &protocol.ListAgentModels{Agent: "remote", Refresh: false}); len(res.GetModels()) > 0 {
			t.Errorf("%s: the old endpoint's catalog: %v", name, res.GetModels())
		}
	}
}

// A sandboxed session's meta prompt gets the catalogs only as cached, of
// every kind of agent: asking one runs it (or dials it) outside the
// sandbox. Of a cold cache it gets none, and nothing runs, where a caller
// outside a sandbox has each agent asked.
func TestASandboxedMetaPromptRunsNoAgentForACatalog(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	bin, runs := t.TempDir(), t.TempDir()
	for _, name := range []string{"codex", "agy", "omp"} {
		script := "#!/bin/sh\ntouch '" + filepath.Join(runs, name) + "'\nexit 1\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ran := func(name string) bool { _, err := os.Stat(filepath.Join(runs, name)); return err == nil }
	e := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	home := map[string]string{"HOME": t.TempDir()} // a catalog cache no other test warmed
	d, _ := newEndpointTestDaemon(t, map[string]agentspec.Agent{
		"remote": e.agent(),
		"codex":  {Command: []string{filepath.Join(bin, "codex")}, Env: home},
		"agy":    {Command: []string{filepath.Join(bin, "agy")}, Env: home},
		"omp":    {Protocol: agentspec.ProtocolOMPRPC, Command: []string{filepath.Join(bin, "omp")}},
	})
	d.sessionMu.Lock()
	d.saved["boxparent"] = savedSession{Info: &protocol.SessionInfo{Id: "boxparent"}, Sandbox: agentspec.SandboxWorkspace}
	d.sessionMu.Unlock()
	kinds := map[string]func() bool{
		"remote": func() bool { return e.accepts.Load() > 0 },
		"codex":  func() bool { return ran("codex") },
		"agy":    func() bool { return ran("agy") },
		"omp":    func() bool { return ran("omp") },
	}
	boxed := &daemonMetaPromptHost{d: d, sessionID: "boxparent"}
	for name, asked := range kinds {
		for _, refresh := range []bool{false, true} {
			catalog, err := boxed.Agents(t.Context(), name, refresh)
			if err != nil {
				t.Fatal(err)
			}
			if len(catalog.Agents) != 1 {
				t.Fatalf("%s: listed %d agents, want it", name, len(catalog.Agents))
			}
			if asked() || len(catalog.Agents[0].Models) > 0 {
				t.Errorf("%s (refresh %v): for a sandboxed session, the agent was asked for its catalog: %v", name, refresh, catalog.Agents[0].Models)
			}
		}
	}
	free := &daemonMetaPromptHost{d: d}
	for name, asked := range kinds {
		if _, err := free.Agents(t.Context(), name, true); err != nil {
			t.Fatal(err)
		}
		if !asked() {
			t.Errorf("%s: an unsandboxed refresh did not ask the agent", name)
		}
	}
}

// A Codex session's catalog, its app-server not answering, falls back to
// Codex's cache: of a cold one, none, with no codex run outside the
// session's sandbox to ask.
func TestACodexSessionsCatalogFallsBackToTheCacheOnly(t *testing.T) {
	bin, ran := t.TempDir(), filepath.Join(t.TempDir(), "ran")
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\ntouch '"+ran+"'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	_, models, _, _ := fetchCodexModelCatalog(t.Context(), nil, map[string]string{"HOME": t.TempDir()})
	if _, err := os.Stat(ran); err == nil || len(models) > 0 {
		t.Fatalf("the fallback ran codex (models %v)", models)
	}
}

// An endpoint at a Unix socket follows no redirect, as a loopback one
// does not: one could take the connection to another agent.
func TestAUnixHTTPEndpointFollowsNoRedirect(t *testing.T) {
	dir, err := os.MkdirTemp("", "acps-") // short: socket paths are limited
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "a.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var elsewhere atomic.Int64
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			elsewhere.Add(1)
			http.Error(w, "not here", http.StatusTeapot)
			return
		}
		http.Redirect(w, r, "http://agents.example/elsewhere", http.StatusTemporaryRedirect)
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	agent := agentspec.Agent{Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{Transport: agentspec.ACPTransportUnixHTTP, Endpoint: sock}}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"local": agent})
	if _, err := d.runAgentPrompt(t.Context(), &protocol.RunAgentPrompt{Agent: "local", Project: project, Prompt: "p"}); err == nil {
		t.Fatal("a one-shot through a redirecting endpoint succeeded")
	}
	if n := elsewhere.Load(); n != 0 {
		t.Fatalf("the client followed the redirect %d times", n)
	}
}

// Starts, renames, closes and resumes of one session, interleaved however
// they run, leave it settled: no start's claim or intent left behind, and a
// running session saved as it runs.
func TestStartsRenamesClosesAndResumesSettle(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d, dir := newACPTestDaemon(t, map[string]agentspec.Agent{"cat": {Command: []string{"/bin/cat"}}})
	id := newSessionID()
	req := &protocol.OpenSession{Agent: "cat", Project: dir}
	ops := []func(context.Context){
		func(ctx context.Context) { _, _ = d.startSession(ctx, id, req) },
		func(context.Context) { _, _ = d.renameSession(id, "named") },
		func(context.Context) { _ = d.closeSession(id) },
		func(ctx context.Context) { _, _ = d.resumeSession(ctx, id) },
	}
	for round := range 10 {
		var wg sync.WaitGroup
		for i := range 8 {
			op := ops[(round*7+i*3)%len(ops)]
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(t.Context(), time.Duration(i)*20*time.Millisecond)
				defer cancel()
				op(ctx)
			})
		}
		wg.Wait()
		d.sessionMu.Lock()
		e, saved := d.saved[id]
		_, live := d.sessions.get(id)
		claimed := d.starting[id] != nil
		d.sessionMu.Unlock()
		if claimed || e.Intent != "" || e.StartID != "" {
			t.Fatalf("round %d left a start: claimed %v, intent %q, start %q", round, claimed, e.Intent, e.StartID)
		}
		if live && (!saved || e.Info.GetState() == protocol.StateStarting) {
			t.Fatalf("round %d: a running session saved %v as %v", round, saved, e.Info.GetState())
		}
	}
	_ = d.closeSession(id)
}

// blockedIn says whether a goroutine running caller is blocked in fn.
func blockedIn(caller, fn string) bool {
	buf := make([]byte, 1<<22)
	buf = buf[:runtime.Stack(buf, true)]
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, caller) && strings.Contains(g, fn) {
			return true
		}
	}
	return false
}

// gatedACP is an ACP agent whose initialize waits for a file to exist, in
// dir, after it says, with another, it has begun.
func gatedACP(dir string) (agentspec.Agent, map[string]string, string) {
	a := agentspec.Agent{Protocol: agentspec.ProtocolACP, Command: []string{os.Args[0]}, Env: map[string]string{"MAKO_TEST_ACP_SERVER": "v2"}, ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersion2}}
	ready := filepath.Join(dir, "ready")
	return a, map[string]string{"MAKO_TEST_ACP_INIT_READY": ready, "MAKO_TEST_ACP_INIT_RELEASE": filepath.Join(dir, "release")}, ready
}

// An ACP session is starting until its agent has initialized, registered
// as it is for its agent's calls: listed so, waited for by a resume or an
// attach, and, once its start is cancelled, gone, as never started.
func TestAnACPSessionStartsUntilItsAgentInitializes(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	dir := t.TempDir()
	a, env, ready := gatedACP(dir)
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"gated": a})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	id := newSessionID()
	done := make(chan error, 1)
	go func() {
		_, err := d.startSession(ctx, id, &protocol.OpenSession{Agent: "gated", Project: project, Env: env})
		done <- err
	}()
	waitForWithin(t, 20*time.Second, "the agent to initialize", func() bool { _, err := os.Stat(ready); return err == nil })
	if l := d.listSessions(); len(l) != 1 || l[0].GetState() != protocol.StateStarting {
		t.Errorf("listed as its agent initializes: %v, want one starting", l)
	}
	for name, op := range map[string]func(context.Context) (*session.Session, error){
		"resume": func(ctx context.Context) (*session.Session, error) { return d.resumeSession(ctx, id) },
		"attach": func(ctx context.Context) (*session.Session, error) { return d.attachSession(ctx, id) },
	} {
		ctx, stop := context.WithTimeout(t.Context(), 200*time.Millisecond)
		_, err := op(ctx)
		stop()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s as its agent initializes: %v, want it to wait for the start", name, err)
		}
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a cancelled start succeeded")
	}
	if _, ok := d.savedEntry(id); ok {
		t.Error("the cancelled start is saved")
	}
	if _, ok := d.sessions.get(id); ok {
		t.Error("the cancelled start is registered")
	}
}

// A failed resume undoes what it saved, but not the name the session was
// given as it started, in memory and on disk.
func TestAFailedResumeKeepsTheNameGivenAsItStarted(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	dir := t.TempDir()
	a, env, ready := gatedACP(dir)
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"gated": a})
	id := newSessionID()
	d.sessionMu.Lock()
	d.saved[id] = savedSession{Info: &protocol.SessionInfo{Id: id, Agent: "gated", Project: project, Name: "original", State: protocol.StateStopped}, Request: &protocol.OpenSession{Agent: "gated", Project: project, Env: env}}
	d.sessionMu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := d.resumeSession(ctx, id); done <- err }()
	waitForWithin(t, 20*time.Second, "the agent to initialize", func() bool { _, err := os.Stat(ready); return err == nil })
	if _, err := d.renameSession(id, "renamed as it resumed"); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a cancelled resume succeeded")
	}
	check := func(d *Daemon, where string) {
		e, ok := d.savedEntry(id)
		if !ok || e.Info.GetName() != "renamed as it resumed" || e.Info.GetState() != protocol.StateStopped || e.Intent != "" || e.StartID != "" {
			t.Fatalf("%s: %v %q %s (intent %q), want the stopped session as renamed", where, ok, e.Info.GetName(), e.Info.GetState(), e.Intent)
		}
	}
	check(d, "in memory")
	if err := d.flushSessions(); err != nil {
		t.Fatal(err)
	}
	check(restartACPTestDaemon(t, d), "on disk")
}

// A fork whose session fails to start is saved nowhere: not in memory, and
// not on disk for a restart to find.
func TestAForkThatFailsToStartIsNotSaved(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	a := agentspec.Agent{Protocol: agentspec.ProtocolACP, Command: []string{os.Args[0]}, Env: map[string]string{"MAKO_TEST_ACP_SERVER": "v2"}, ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersion2}}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"agent": a})
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "agent", Project: project, Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	waitForChatReply(t, d, s.ID(), "hi")
	a.Env = map[string]string{"MAKO_TEST_ACP_SERVER": "exit"} // the fork's agent exits as it starts
	repointAgent(d, "agent", a)
	if _, err := d.rewindSession(t.Context(), &protocol.RewindSession{SessionId: s.ID(), ForkTip: true, ExpectedConversationId: s.Info().GetConversationId()}); err == nil {
		t.Fatal("the fork started")
	}
	if n := len(d.listSessions()); n != 1 {
		t.Fatalf("%d sessions listed after the failed fork, want its source", n)
	}
	if err := d.flushSessions(); err != nil {
		t.Fatal(err)
	}
	next := restartACPTestDaemon(t, d)
	if n := len(next.saved); n != 1 {
		t.Fatalf("%d sessions saved on disk after the failed fork, want its source", n)
	}
}

// panickingSandbox panics where it is asked if it can run, or where it
// wraps an agent's command.
type panickingSandbox struct {
	unconfinedSandbox
	supported bool // panics in Command, not Supported
}

func (p panickingSandbox) Supported() error {
	if !p.supported {
		panic("injected: Supported")
	}
	return nil
}

func (panickingSandbox) Command(sandbox.Spec, []string) ([]string, error) {
	panic("injected: Command")
}

// A start left by a panic, before or after it saved what it starts, gives
// back its devices and its claim, and leaves nothing saved.
func TestAStartLeftByAPanicLeavesNothing(t *testing.T) {
	for name, box := range map[string]panickingSandbox{
		"begun":     {},
		"published": {supported: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("MAKO_HOME", t.TempDir())
			d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"boxed": {Command: []string{"/bin/cat"}, Sandbox: agentspec.SandboxWorkspace}})
			d.confinement = box
			withADB(t, d, true, "S1")
			id := newSessionID()
			t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(os.TempDir(), "mako-sandbox-"+id)) })
			func() {
				defer func() {
					if recover() == nil {
						t.Fatal("the start did not panic")
					}
				}()
				_, _ = d.startSession(t.Context(), id, &protocol.OpenSession{Agent: "boxed", Project: project, Devices: []string{"S1"}})
			}()
			d.sessionMu.Lock()
			claimed := d.starting[id] != nil
			e, saved := d.saved[id]
			d.sessionMu.Unlock()
			if n := len(d.leases.list()); n != 0 || claimed || saved {
				t.Fatalf("left %d leases, claimed %v, saved %v (intent %q)", n, claimed, saved, e.Intent)
			}
		})
	}
}

// A switch to an agent the daemon cannot start a session of (an endpoint's,
// without mako-core) is refused before the running session is stopped.
func TestARefusedSwitchLeavesTheSessionRunning(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"source":   {Protocol: agentspec.ProtocolACP, Command: []string{os.Args[0]}, Env: map[string]string{"MAKO_TEST_ACP_SERVER": "v2"}, ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersion2}},
		"endpoint": {Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "http://127.0.0.1:1"}},
	})
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "source", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: "endpoint"}); !errors.Is(err, errEndpointSessionCore) {
		t.Fatalf("switch: %v, want errEndpointSessionCore", err)
	}
	if live, ok := d.sessions.get(s.ID()); !ok || live != s || live.Info().GetState() != protocol.StateRunning {
		t.Fatal("the refused switch stopped the running session")
	}
	if e, _ := d.savedEntry(s.ID()); e.Info.GetAgent() != "source" || e.Intent != "" || e.StartID != "" {
		t.Fatalf("the refused switch left %q saved (intent %q)", e.Info.GetAgent(), e.Intent)
	}
}

// refusingSandbox refuses every launch in a sandbox, counting, as it
// refuses, the sessions saved.
type refusingSandbox struct {
	unconfinedSandbox
	d    *Daemon
	most *atomic.Int32
}

func (r refusingSandbox) Supported() error {
	r.d.sessionMu.Lock()
	n := int32(len(r.d.saved))
	r.d.sessionMu.Unlock()
	if n > r.most.Load() {
		r.most.Store(n)
	}
	return errors.New("no sandbox backend here")
}

// boxedBranchSource is a daemon running an agy session in the sandbox,
// and a branch of it from its first turn, whose draft is that turn's
// prompt.
func boxedBranchSource(t *testing.T) (*Daemon, *protocol.BranchSessionFromTurn) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	project := t.TempDir()
	d, _ := startTestDaemonForBranch(t, testSleepCommand())
	const convID = "44444444-5555-4666-8777-999999999999"
	logPath := filepath.Join(home, ".gemini", "antigravity-cli", "brain", convID, ".system_generated", "logs", "transcript_full.jsonl")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte(writeAgyTurnLine(1, "user", "boxed prompt", "")+writeAgyTurnLine(2, "assistant", "boxed reply", "")), 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := session.Start(session.Spec{ID: "src-boxed", NodeID: d.config().NodeID, Agent: "agy", Project: project, Command: testSleepCommand()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	src.SetConversation(convID, logPath)
	d.sessions.add(src)
	d.sessionMu.Lock()
	d.saved[src.ID()] = savedSession{Info: src.Info(), Request: &protocol.OpenSession{Agent: "agy", Project: project}, TranscriptPath: logPath, Sandbox: agentspec.SandboxWorkspace}
	d.sessionMu.Unlock()
	return d, &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: convID,
		SegmentUserTurn:        proto.Uint32(0),
		PromptSha256:           protocol.PromptSHA256("boxed prompt"),
	}
}

// A branch whose session would be refused is refused before anything is
// saved for it.
func TestABranchIsRefusedBeforeItIsSaved(t *testing.T) {
	d, branch := boxedBranchSource(t)
	d.sessionMu.Lock()
	before := int32(len(d.saved))
	d.sessionMu.Unlock()
	var most atomic.Int32
	d.confinement = refusingSandbox{d: d, most: &most}
	if _, err := d.branchSessionFromTurn(t.Context(), branch); err == nil || !strings.Contains(err.Error(), "no sandbox backend here") {
		t.Fatalf("branch: %v, want the platform's refusal", err)
	}
	if most.Load() != before {
		t.Fatalf("%d sessions saved as the branch was refused, want the %d before it", most.Load(), before)
	}
}

// A rewind of a session whose conversation keeps no turn, whose fresh
// start is then refused (its agent now configured for a sandbox this
// platform has not), is refused as such.
func TestARewindRefusedAfterItsForkKeptNoTurn(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	home := t.TempDir()
	t.Setenv("HOME", home)
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"claude": {Command: []string{"/bin/cat"}, Sandbox: agentspec.SandboxWorkspace}})
	d.confinement = unsupportedSandbox{}
	const conv = "55555555-6666-4777-8888-999999999999"
	path := filepath.Join(home, ".claude", "projects", "p", conv+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"type":"user","uuid":"u1","sessionId":"`+conv+`","message":{"role":"user","content":"hi"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.sessionMu.Lock()
	d.saved["src"] = savedSession{
		Info:    &protocol.SessionInfo{Id: "src", Agent: "claude", Project: project, ConversationId: conv, State: protocol.StateStopped},
		Request: &protocol.OpenSession{Agent: "claude", Project: project}, TranscriptPath: path,
	}
	d.sessionMu.Unlock()
	_, err := d.rewindSession(t.Context(), &protocol.RewindSession{SessionId: "src", MessageId: "u1"})
	if err == nil || !strings.Contains(err.Error(), "no sandbox backend here") {
		t.Fatalf("rewind: %v, want the platform's refusal", err)
	}
}

// A plugin's ask is refused as it is prepared, before its checkout, for a
// sandbox that could not run it: one whose home's path it cannot use.
func TestAPluginAskIsPreparedWithItsSandboxChecked(t *testing.T) {
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"boxed": {Protocol: agentspec.ProtocolACP, Command: []string{os.Args[0]}, Sandbox: agentspec.SandboxWorkspace}})
	d.confinement = unconfinedSandbox{}
	t.Setenv("MAKO_HOME", filepath.Join(t.TempDir(), `Sam's "Workspace"`))
	if _, err := (pluginAsks{d}).Prepare("p", plugin.AgentQuestion{Root: project, Agent: "boxed", Prompt: "hi"}); err == nil {
		t.Fatal("prepared an ask its sandbox could not run")
	}
}

// The account a session's usage is reported to is the one of the launch
// its start pinned, whatever its agent's configuration says since.
func TestAStartsAccountIsItsPinnedLaunchs(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"claude": {Command: []string{"/bin/cat"}}})
	a, _, err := d.beginStart(t.Context(), newSessionID(), &protocol.OpenSession{Agent: "claude", Project: project}, "", "", "", startFrom{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.abort()
	before, _ := d.sessionUsage("claude", a.launch.Env, a.launch.Sandbox)
	repointAgent(d, "claude", agentspec.Agent{Command: []string{"/bin/cat"}, Env: map[string]string{"CLAUDE_CONFIG_DIR": t.TempDir()}})
	if after, _ := d.sessionUsage("claude", a.launch.Env, a.launch.Sandbox); after != before {
		t.Fatalf("the pinned launch reports to %q, then, once reconfigured, to %q", before, after)
	}
}

// failingSandbox fails the command it wraps, once released.
type failingSandbox struct {
	unconfinedSandbox
	reached, release chan struct{}
}

func (f failingSandbox) Command(sandbox.Spec, []string) ([]string, error) {
	close(f.reached)
	<-f.release
	return nil, errors.New("the sandbox failed")
}

// An attach that waits for a session's start to finish finds it, or, if
// the start failed, no session: it never starts one of what the failed
// start saved as it ran.
func TestAnAttachAfterAFailedStartFindsNoSession(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"boxed": {Command: []string{"/bin/cat"}, Sandbox: agentspec.SandboxWorkspace}})
	gate := failingSandbox{reached: make(chan struct{}), release: make(chan struct{})}
	d.confinement = gate
	id := newSessionID()
	done := make(chan error, 1)
	go func() {
		_, err := d.startSession(t.Context(), id, &protocol.OpenSession{Agent: "boxed", Project: project})
		done <- err
	}()
	select {
	case <-gate.reached:
	case <-time.After(20 * time.Second):
		t.Fatal("the start did not reach its sandbox")
	}
	attached := make(chan error, 1)
	go func() { _, err := d.attachSession(t.Context(), id); attached <- err }()
	waitForWithin(t, 20*time.Second, "the attach to wait for the start", func() bool {
		return blockedIn("attachScopedSession", "lockAfterStart") || blockedIn("attachScopedSession", "claimStart")
	})
	d.confinement = unconfinedSandbox{} // what a fresh start would run in
	close(gate.release)
	if err := <-done; err == nil {
		t.Fatal("the start succeeded")
	}
	if err := <-attached; err == nil || !strings.Contains(err.Error(), "unknown session") {
		t.Fatalf("attach: %v, want the session unknown", err)
	}
	if _, ok := d.sessions.get(id); ok {
		t.Fatal("the attach started a session")
	}
}

// A sandboxed session's controls are offered the models of its agent's
// catalog only as cached, as it starts and as it is configured (a model
// not among them retried): asking the agent would run it outside the
// sandbox. An unsandboxed session's ask it.
func TestASandboxedSessionsControlsRunNoAgentForACatalog(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	bin, ran := t.TempDir(), filepath.Join(t.TempDir(), "ran")
	script := "#!/bin/sh\ntouch '" + ran + "'\nprintf 'gemini-4-neon-high\\tGemini 4 Neon (High)\\n'\n"
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"agy": {Command: []string{filepath.Join(bin, "agy")}, Env: map[string]string{"HOME": t.TempDir()}}})
	id := newSessionID()
	s, err := session.StartHeadless(session.Spec{ID: id, NodeID: "node", Project: project, Agent: "agy"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d.sessions.add(s)
	defer d.sessions.remove(id)
	save := func(box string) {
		d.sessionMu.Lock()
		d.saved[id] = savedSession{Info: s.Info(), Sandbox: box}
		d.sessionMu.Unlock()
	}
	save(agentspec.SandboxWorkspace)
	<-d.seedDynamicModels(s)
	_ = d.ensureDynamicModelsForConfigure(t.Context(), s, "unavailable")
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("a sandboxed session's controls ran its agent for a catalog")
	}
	save("")
	_ = d.ensureDynamicModelsForConfigure(t.Context(), s, "unavailable")
	if _, err := os.Stat(ran); err != nil {
		t.Fatal("an unsandboxed session's controls did not ask its agent")
	}
}

// renamingSandbox renames a session as its ACP start makes its sandbox,
// once the start has read the session, before it saves it, and refuses
// the agent's command.
type renamingSandbox struct {
	unconfinedSandbox
	rename func()
}

func (r renamingSandbox) Supported() error {
	buf := make([]byte, 1<<16)
	if strings.Contains(string(buf[:runtime.Stack(buf, false)]), "startACPSession") {
		r.rename()
	}
	return nil
}

func (renamingSandbox) Command(sandbox.Spec, []string) ([]string, error) {
	return nil, errors.New("the sandbox refused")
}

// A resume refused once saved keeps a name given the session before it
// was saved, after the resume read the session: what it undoes is only
// what it changed.
func TestARefusedResumeKeepsANameGivenBeforeItSaved(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"boxed": {Protocol: agentspec.ProtocolACP, Command: []string{os.Args[0]}, Sandbox: agentspec.SandboxWorkspace}})
	id := newSessionID()
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(os.TempDir(), "mako-sandbox-"+id)) })
	d.sessionMu.Lock()
	d.saved[id] = savedSession{Info: &protocol.SessionInfo{Id: id, Agent: "boxed", Project: project, Name: "original", State: protocol.StateStopped}, Request: &protocol.OpenSession{Agent: "boxed", Project: project}, Sandbox: agentspec.SandboxWorkspace}
	d.sessionMu.Unlock()
	renamed := 0
	d.confinement = renamingSandbox{rename: func() {
		renamed++
		if _, err := d.renameSession(id, "renamed"); err != nil {
			t.Error(err)
		}
	}}
	if _, err := d.resumeSession(t.Context(), id); err == nil || renamed != 1 {
		t.Fatalf("resume: %v, renamed %d times, want it refused once renamed", err, renamed)
	}
	if e, _ := d.savedEntry(id); e.Info.GetName() != "renamed" || e.Info.GetState() != protocol.StateStopped || e.Intent != "" || e.StartID != "" {
		t.Fatalf("saved %q %s (intent %q), want the stopped session as renamed", e.Info.GetName(), e.Info.GetState(), e.Intent)
	}
}

// A session stopped for a switch that failed is saved stopped, as by the
// user: a restart does not start it again.
func TestAFailedSwitchsSourceIsNotRestored(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	source := agentspec.Agent{Protocol: agentspec.ProtocolACP, Command: []string{os.Args[0]}, Env: map[string]string{"MAKO_TEST_ACP_SERVER": "v2"}, ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersion2}}
	failing := source
	failing.Env = map[string]string{"MAKO_TEST_ACP_SERVER": "exit"}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"source": source, "failing": failing})
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "source", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: "failing"}); err == nil {
		t.Fatal("the switch to an agent that exits succeeded")
	}
	if err := d.flushSessions(); err != nil {
		t.Fatal(err)
	}
	e, ok := restartACPTestDaemon(t, d).savedEntry(s.ID())
	if !ok || e.Info.GetAgent() != "source" || e.Info.GetState() != protocol.StateStopped || e.WasRunning {
		t.Fatalf("saved %v: %s %s, to restore %v; want the source stopped, not to restore", ok, e.Info.GetAgent(), e.Info.GetState(), e.WasRunning)
	}
}

// A switch of a session waits for its start under way, and is refused, as
// of no session, if that start fails.
func TestASwitchOfASessionWhoseStartFailsIsRefused(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	source, env, ready := gatedACP(t.TempDir())
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"source": source, "target": source})
	id := newSessionID()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, switched := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := d.startSession(ctx, id, &protocol.OpenSession{Agent: "source", Project: project, Env: env})
		started <- err
	}()
	waitForWithin(t, 20*time.Second, "the agent to initialize", func() bool { _, err := os.Stat(ready); return err == nil })
	go func() {
		_, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: id, Agent: "target"})
		switched <- err
	}()
	waitForWithin(t, 20*time.Second, "the switch to wait for the start", func() bool {
		return blockedIn("switchSessionAgent", "lockAfterStart") || blockedIn("switchSessionAgent", "claimStart")
	})
	cancel()
	if err := <-started; err == nil {
		t.Fatal("a cancelled start succeeded")
	}
	if err := <-switched; err == nil || !strings.Contains(err.Error(), "unknown session") {
		t.Fatalf("switch: %v, want the session unknown", err)
	}
	if _, ok := d.sessions.get(id); ok {
		t.Fatal("the switch started a session")
	}
}

// An ACP start left by a panic once its session is registered (as its
// agent's command is wrapped in its sandbox) leaves it registered nowhere,
// nor saved.
func TestAnACPStartLeftByAPanicLeavesNoSession(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"boxed": {Protocol: agentspec.ProtocolACP, Command: []string{os.Args[0]}, Sandbox: agentspec.SandboxWorkspace}})
	d.confinement = panickingSandbox{supported: true}
	id := newSessionID()
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(os.TempDir(), "mako-sandbox-"+id)) })
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the start did not panic")
			}
		}()
		_, _ = d.startSession(t.Context(), id, &protocol.OpenSession{Agent: "boxed", Project: project})
	}()
	if s, ok := d.sessions.get(id); ok {
		t.Fatalf("left registered, %s", s.Info().GetState())
	}
	if _, ok := d.savedEntry(id); ok {
		t.Fatal("left saved")
	}
}

// A branch left by a panic as its session starts leaves no draft of it.
func TestABranchLeftByAPanicLeavesNoDraft(t *testing.T) {
	d, branch := boxedBranchSource(t)
	d.confinement = panickingSandbox{supported: true}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the branch did not panic")
			}
		}()
		_, _ = d.branchSessionFromTurn(t.Context(), branch)
	}()
	d.hosts.mu.Lock()
	drafts := len(d.hosts.drafts)
	d.hosts.mu.Unlock()
	if drafts != 0 {
		t.Fatalf("left %d drafts", drafts)
	}
}

// reconfigure changes d's configuration, as followed from then on.
func reconfigure(d *Daemon, fn func(*config.Config)) {
	d.updateConfig(fn)
	d.agentFile.mu.Lock()
	d.agentFile.read = false
	d.agentFile.mu.Unlock()
}

// savedStopped saves a stopped session of agent name, of no sandbox
// unless named "boxed", as running before a restart if running.
func savedStopped(d *Daemon, project, name string, running bool) string {
	id := newSessionID()
	box := ""
	if name == "boxed" {
		box = agentspec.SandboxWorkspace
	}
	d.sessionMu.Lock()
	d.journalSessionLocked(id, savedSession{Info: &protocol.SessionInfo{Id: id, Project: project, Agent: name, Name: "before", State: protocol.StateStopped}, Request: &protocol.OpenSession{Agent: name, Project: project}, Sandbox: box, WasRunning: running})
	d.sessionMu.Unlock()
	return id
}

// wrapGate is a sandbox that runs pre as an ACP start makes its sandbox,
// before the start saves its session, and at as it wraps its agent's
// command, once the session is saved and registered, which it refuses.
type wrapGate struct {
	unconfinedSandbox
	pre, at func()
}

func (g wrapGate) Supported() error {
	buf := make([]byte, 1<<16)
	if g.pre != nil && strings.Contains(string(buf[:runtime.Stack(buf, false)]), "startACPSession") {
		g.pre()
	}
	return nil
}

func (g wrapGate) Command(sandbox.Spec, []string) ([]string, error) {
	if g.at != nil {
		g.at()
	}
	return nil, errors.New("the sandbox refused")
}

// The models a session's configure is offered are as far as the session
// it was asked of may go, decided of it: of a session gone (closed,
// another generation of it registered), whose sandbox is no longer known,
// they are only what is cached, the retry for a model not among them too.
func TestAConfigureOfASessionGoneRunsNoAgentForACatalog(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	bin, ran := t.TempDir(), filepath.Join(t.TempDir(), "ran")
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte("#!/bin/sh\ntouch '"+ran+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"agy": {Command: []string{filepath.Join(bin, "agy")}, Env: map[string]string{"HOME": t.TempDir()}}})
	s, err := session.StartHeadless(session.Spec{ID: newSessionID(), NodeID: "node", Project: project, Agent: "agy"})
	if err != nil {
		t.Fatal(err)
	}
	d.sessions.add(s)
	d.sessionMu.Lock()
	d.journalSessionLocked(s.ID(), savedSession{Info: s.Info(), Sandbox: agentspec.SandboxWorkspace})
	d.sessionMu.Unlock()
	if err := d.closeSession(s.ID()); err != nil {
		t.Fatal(err)
	}
	_ = d.ensureDynamicModelsForConfigure(t.Context(), s, "missing")
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("a closed sandboxed session's configure ran its agent for a catalog")
	}
}

// A refused resume keeps the name the user gave the session last, though
// renames, before and after the resume saved it, came back to the name it
// read.
func TestARefusedResumeKeepsTheLastNameThoughItCameBack(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	a, _, _ := gatedACP(t.TempDir())
	a.Sandbox = agentspec.SandboxWorkspace
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"boxed": a})
	id := savedStopped(d, project, "boxed", false)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(os.TempDir(), "mako-sandbox-"+id)) })
	rename := func(names ...string) func() {
		return func() {
			for _, name := range names {
				if _, err := d.renameSession(id, name); err != nil {
					t.Error(err)
				}
			}
		}
	}
	d.confinement = wrapGate{pre: rename("first rename"), at: rename("second rename", "before")}
	if _, err := d.resumeSession(t.Context(), id); err == nil {
		t.Fatal("the resume was not refused")
	}
	if err := d.flushSessions(); err != nil {
		t.Fatal(err)
	}
	if e, _ := restartACPTestDaemon(t, d).savedEntry(id); e.Info.GetName() != "before" {
		t.Fatalf("saved %q, want the last name given, %q", e.Info.GetName(), "before")
	}
}

// A refused resume, captured as running by a shutdown as it started,
// leaves a stopped session as stopped: not to restore.
func TestARefusedResumeCapturedByAShutdownIsNotRestored(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	a, _, _ := gatedACP(t.TempDir())
	a.Sandbox = agentspec.SandboxWorkspace
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"boxed": a})
	id := savedStopped(d, project, "boxed", false)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(os.TempDir(), "mako-sandbox-"+id)) })
	d.confinement = wrapGate{at: d.captureSessionsForShutdown}
	if _, err := d.resumeSession(t.Context(), id); err == nil {
		t.Fatal("the resume was not refused")
	}
	if err := d.flushSessions(); err != nil {
		t.Fatal(err)
	}
	if e, _ := restartACPTestDaemon(t, d).savedEntry(id); e.WasRunning {
		t.Fatalf("saved %s, to restore", e.Info.GetState())
	}
}

// A session stopped for a switch is never on disk stopped yet still to
// restore: a boot from any image of the switch does not start it again.
func TestNoImageOfASwitchsStopRestoresItsSource(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	a, _, _ := gatedACP(t.TempDir())
	failing := a
	failing.Command = []string{"/usr/bin/false"}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"source": a, "target": failing})
	d.coreBinary = testCoreBinary(t)
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "source", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	reconfigure(d, func(c *config.Config) {
		c.Restore = config.Restore{Enabled: true, Rules: []config.RestoreRule{{Program: os.Args[0]}}}
	})
	var mu sync.Mutex
	var restorable []string // the images of the source, stopped, to restore
	j := &d.sessionMu.journal
	j.writeMu.Lock()
	j.write = func(path string, data []byte) error {
		var f sessionFile
		if err := json.Unmarshal(data, &f); err != nil {
			return err
		}
		if e := f.Sessions[s.ID()]; e.Info.GetAgent() == "source" && e.Info.GetState() == protocol.StateStopped && e.WasRunning {
			mu.Lock()
			restorable = append(restorable, e.Intent)
			mu.Unlock()
		}
		return fsutil.Write(path, data)
	}
	j.writeMu.Unlock()
	if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: "target"}); err == nil {
		t.Fatal("the switch to an agent that fails succeeded")
	}
	if err := d.flushSessions(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(restorable) > 0 {
		t.Fatalf("wrote the source stopped, to restore, %d times (intents %q)", len(restorable), restorable)
	}
}

// switchGate runs gate once, as a switch asks its context whether it is a
// peer's: between its read of the session and its claim of it.
type switchGate struct {
	context.Context
	gate func()
	once sync.Once
}

func (c *switchGate) Value(k any) any {
	if _, ok := k.(fromPeerKey); ok {
		c.once.Do(c.gate)
	}
	return c.Context.Value(k)
}

// A switch of a session a restore started between the switch's read of it
// and its claim is refused, as of another generation, leaving the one
// started running.
func TestASwitchOfASessionRestoredAsItBeganIsRefused(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	a, _, _ := gatedACP(t.TempDir())
	target := a
	target.Command = []string{"/usr/bin/false"}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"source": a, "target": target})
	id := savedStopped(d, project, "source", true)
	reconfigure(d, func(c *config.Config) {
		c.Restore = config.Restore{Enabled: true, Rules: []config.RestoreRule{{Program: os.Args[0]}}}
	})
	var restored *session.Session
	ctx := &switchGate{Context: t.Context(), gate: func() {
		d.autoRestoreSessions(t.Context())
		restored, _ = d.sessions.get(id)
	}}
	_, err := d.switchSessionAgent(ctx, &protocol.SwitchSessionAgent{SessionId: id, Agent: "target"})
	if restored == nil {
		t.Fatal("the restore did not start the session")
	}
	defer func() { _ = restored.Close(); d.waitSessionCleanup(restored) }()
	if err == nil {
		t.Fatal("the switch succeeded")
	}
	if live, _ := d.sessions.get(id); live != restored || restored.Info().GetState() != protocol.StateRunning {
		t.Fatalf("the restored session is registered %v, %s", live == restored, restored.Info().GetState())
	}
	if e, _ := d.savedEntry(id); e.Info.GetAgent() != "source" || e.Info.GetState() != protocol.StateRunning {
		t.Fatalf("saved %s %s, want the restored session running", e.Info.GetAgent(), e.Info.GetState())
	}
}

// A branch left by a panic leaves no draft of it, though a front-end held
// its session's host as it started.
func TestABranchLeftByAPanicLeavesNoDraftThoughHosted(t *testing.T) {
	d, branch := boxedBranchSource(t)
	a, _, _ := gatedACP(t.TempDir())
	repointAgent(d, "hosted", a)
	branch.TargetAgent = "hosted"
	var id string
	d.confinement = wrapGate{at: func() {
		for _, s := range d.sessions.all() {
			if s.ID() != branch.GetSourceSessionId() {
				id = s.ID()
				_, let, err := d.host(t.Context(), s)
				if err != nil {
					t.Fatal(err)
				}
				defer let()
			}
		}
		panic("injected: wrap")
	}}
	func() {
		defer func() {
			if recover() != "injected: wrap" {
				t.Fatal("the branch did not panic as its agent's command was wrapped")
			}
		}()
		_, _ = d.branchSessionFromTurn(t.Context(), branch)
	}()
	if id == "" {
		t.Fatal("no branch was registered")
	}
	d.hosts.mu.Lock()
	draft := d.hosts.drafts[id].GetText()
	h := d.hosts.hosts[id]
	d.hosts.mu.Unlock()
	if h != nil {
		h.mu.Lock()
		if text := h.state.GetDraft().GetText(); text != "" {
			draft = text
		}
		h.mu.Unlock()
	}
	if draft != "" {
		t.Fatalf("left the draft %q", draft)
	}
}

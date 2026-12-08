//go:build unix

package daemon

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/textgen"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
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
	res, err := d.listAgentModelsLocal(t.Context(), "remote", true)
	if err != nil || len(res.GetModels()) == 0 {
		t.Fatalf("catalog: %v, %v", res, err)
	}
	for name, a := range map[string]agentspec.Agent{
		"moved":      {Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "http://127.0.0.1:1"}},
		"unresolved": {Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "http://127.0.0.1:1"}, Sandbox: agentspec.SandboxWorkspace},
	} {
		repointAgent(d, "remote", a)
		if res, _ := d.listAgentModelsLocal(t.Context(), "remote", false); len(res.GetModels()) > 0 {
			t.Errorf("%s: the old endpoint's catalog: %v", name, res.GetModels())
		}
	}
}

// A sandboxed session's meta prompt gets the catalogs as cached: a refresh
// would run agents outside its sandbox.
func TestASandboxedMetaPromptRefreshesNoCatalog(t *testing.T) {
	e := serveFakeACPEndpoint(t, agentspec.ACPTransportHTTP, "v2")
	d, _ := newEndpointTestDaemon(t, map[string]agentspec.Agent{"remote": e.agent()})
	d.sessionMu.Lock()
	d.saved["boxparent"] = savedSession{Info: &protocol.SessionInfo{Id: "boxparent"}, Sandbox: agentspec.SandboxWorkspace}
	d.sessionMu.Unlock()
	h := &daemonMetaPromptHost{d: d, sessionID: "boxparent"}
	if _, err := h.Agents(t.Context(), "remote", true); err != nil {
		t.Fatal(err)
	}
	if n := e.accepts.Load(); n != 0 {
		t.Fatalf("a refresh for a sandboxed session dialed the agent %d times", n)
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

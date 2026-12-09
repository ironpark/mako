package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// recordingConfinement is a deterministic test confinement that prefixes
// wrapped commands with a sentinel executable or fails Supported() on demand.
type recordingConfinement struct {
	supportErr error
	prefix     []string

	mu    sync.Mutex
	calls [][]string
	specs []sandbox.Spec
}

func (r *recordingConfinement) Supported() error { return r.supportErr }

func (r *recordingConfinement) Command(spec sandbox.Spec, argv []string) ([]string, error) {
	if r.supportErr != nil {
		return nil, r.supportErr
	}
	r.mu.Lock()
	r.calls = append(r.calls, slices.Clone(argv))
	r.specs = append(r.specs, spec)
	r.mu.Unlock()
	if len(r.prefix) > 0 {
		out := make([]string, 0, len(r.prefix)+len(argv))
		out = append(out, r.prefix...)
		out = append(out, argv...)
		return out, nil
	}
	return slices.Clone(argv), nil
}

func (r *recordingConfinement) recordedCalls() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]string, len(r.calls))
	for i, c := range r.calls {
		out[i] = slices.Clone(c)
	}
	return out
}

// TestCheckedLaunchGatesAndAux verifies Invariant I9: zero-value CheckedLaunch
// fails closed at every execution entry point, MutateLaunch cannot weaken
// Sandbox, and CheckedLaunch.Aux inherits the exact validated sandbox.Spec and
// env without re-reading daemon config.
func TestCheckedLaunchGatesAndAux(t *testing.T) {
	dir := t.TempDir()
	proj := t.TempDir()
	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = dir
	d.ctx = t.Context()

	var zero CheckedLaunch
	if zero.Valid() {
		t.Fatal("zero CheckedLaunch reported Valid() == true")
	}
	if _, err := zero.CommandArgv(); err == nil {
		t.Fatal("zero CheckedLaunch.CommandArgv() succeeded, want error")
	}
	if _, err := zero.WrapCommand([]string{"echo"}); err == nil {
		t.Fatal("zero CheckedLaunch.WrapCommand() succeeded, want error")
	}
	if _, err := zero.MaterializeHome(d); err == nil {
		t.Fatal("zero CheckedLaunch.MaterializeHome() succeeded, want error")
	}
	if _, _, err := zero.MaterializeSandbox(d, "s1"); err == nil {
		t.Fatal("zero CheckedLaunch.MaterializeSandbox() succeeded, want error")
	}
	if _, err := zero.RelocateDir(d, "s1", proj, nil); err == nil {
		t.Fatal("zero CheckedLaunch.RelocateDir() succeeded, want error")
	}
	if _, err := d.startACPBridge(t.Context(), nil, nil, "s1", zero, nil, "c1", filepath.Join(dir, "c1.acp.jsonl"), "", false); err == nil {
		t.Fatal("startACPBridge accepted zero CheckedLaunch")
	}
	if _, err := d.runACPOneShot(t.Context(), &protocol.RunAgentPrompt{Prompt: "hi"}, "text", zero, "os1"); err == nil {
		t.Fatal("runACPOneShot accepted zero CheckedLaunch")
	}
	if d.supportsCodexAppServer(t.Context(), zero, "codex") {
		t.Fatal("supportsCodexAppServer returned true for zero CheckedLaunch")
	}
	var cid, tp string
	if _, b, _ := d.prepareCodexAppServerWithCore(t.Context(), "s1", zero, nil, &cid, &tp, codexCoreOptions{}); b != nil {
		t.Fatal("prepareCodexAppServerWithCore returned non-nil bridge for zero CheckedLaunch")
	}
	if _, _, err := buildCodexServerCommand(zero, appserver.RemoteLaunchSplit{Program: "codex"}, "", nil, nil); err == nil {
		t.Fatal("buildCodexServerCommand accepted zero CheckedLaunch")
	}
	if _, _, err := d.ompTreeForkSidecar(t.Context(), zero, &sessionstore.Record{}, dir, "e1"); err == nil {
		t.Fatal("ompTreeForkSidecar accepted zero CheckedLaunch")
	}

	// Validated sandboxed CheckedLaunch: WrapCommand fails closed until sandbox is materialized.
	conf := &recordingConfinement{prefix: []string{"/usr/bin/fake-box", "--"}}
	d.confinement = conf
	cl, err := d.checkLaunchAndSandbox(t.Context(), agentspec.Launch{
		Command: []string{"codex", "--model", "gpt-6.2-sol"},
		Env:     map[string]string{"FOO": "bar"},
		Sandbox: agentspec.SandboxWorkspace,
	}, checkLaunchOpts{
		RunID:     "sess-aux",
		AgentName: "codex",
		Dir:       proj,
	})
	if err != nil {
		t.Fatalf("checkLaunchAndSandbox: %v", err)
	}
	if _, err := cl.CommandArgv(); err == nil {
		t.Fatal("sandboxed CheckedLaunch without materialized box must fail closed")
	}

	// MutateLaunch must NEVER be able to clear or weaken Sandbox.
	mutated := cl.MutateLaunch(func(l *agentspec.Launch) {
		l.Sandbox = ""
		l.SetEnv("EXTRA", "1")
	})
	if mutated.Sandbox() != agentspec.SandboxWorkspace {
		t.Fatalf("MutateLaunch weakened Sandbox to %q, want %q", mutated.Sandbox(), agentspec.SandboxWorkspace)
	}

	// Materialize home + sandbox and derive Aux; mutate daemon config afterward to
	// prove Aux does not re-read config.
	cl, err = cl.MaterializeHome(d)
	if err != nil {
		t.Fatalf("MaterializeHome: %v", err)
	}
	cl, removeTemp, err := cl.MaterializeSandbox(d, "sess-aux")
	if err != nil {
		t.Fatalf("MaterializeSandbox: %v", err)
	}
	defer removeTemp()

	// Mutate daemon config to unsandboxed after check; Aux must keep original spec.
	d.agentFile.mu.Lock()
	if d.agentFile.agents == nil {
		d.agentFile.agents = map[string]agentspec.Agent{}
	}
	d.agentFile.agents["codex"] = agentspec.Agent{Command: []string{"codex"}, Sandbox: ""}
	d.agentFile.mu.Unlock()

	aux := cl.Aux([]string{"codex", "app-server", "--help"})
	if !aux.Valid() || aux.Sandbox() != agentspec.SandboxWorkspace || aux.SandboxHome() != cl.SandboxHome() {
		t.Fatalf("Aux lost validated sandbox metadata: valid=%v sb=%q home=%q", aux.Valid(), aux.Sandbox(), aux.SandboxHome())
	}
	if aux.Env()["FOO"] != "bar" {
		t.Fatalf("Aux dropped launch env: %+v", aux.Env())
	}
	wrapped, err := aux.CommandArgv()
	if err != nil {
		t.Fatalf("aux.CommandArgv: %v", err)
	}
	want := []string{"/usr/bin/fake-box", "--", "codex", "app-server", "--help"}
	if !slices.Equal(wrapped, want) {
		t.Fatalf("aux.CommandArgv = %v, want %v", wrapped, want)
	}
}

// FuzzSandboxForLattice fuzzes sandboxFor across all SandboxOrigin terms,
// configured modes, and endpoint-only ACP rejection invariants (monotonicity +
// exact workspace-ssh truth table preservation).
func FuzzSandboxForLattice(f *testing.F) {
	f.Add(uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), false, false, false)
	f.Add(uint8(1), uint8(0), uint8(0), uint8(0), uint8(0), uint8(1), uint8(0), false, false, false)
	f.Add(uint8(1), uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), false, false, false)
	f.Add(uint8(2), uint8(1), uint8(1), uint8(1), uint8(1), uint8(1), uint8(1), false, true, false)
	f.Add(uint8(0), uint8(0), uint8(1), uint8(0), uint8(0), uint8(0), uint8(0), false, true, false)
	f.Add(uint8(0), uint8(0), uint8(1), uint8(0), uint8(0), uint8(2), uint8(0), true, false, false)
	f.Add(uint8(0), uint8(1), uint8(0), uint8(1), uint8(1), uint8(1), uint8(0), false, false, true)
	f.Add(uint8(3), uint8(0), uint8(0), uint8(0), uint8(3), uint8(0), uint8(0), false, false, false)
	// Additional R9 seeds: ended parent ExecRef preserving floor (#187-3), single-source floors
	// triggering zero-side-effect endpoint refusal.
	f.Add(uint8(2), uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), uint8(3), false, false, false)
	f.Add(uint8(1), uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), uint8(3), false, false, false)
	f.Add(uint8(0), uint8(0), uint8(0), uint8(2), uint8(0), uint8(0), uint8(1), false, false, false)
	f.Add(uint8(0), uint8(0), uint8(0), uint8(0), uint8(2), uint8(0), uint8(1), false, false, false)

	modes := []string{"", agentspec.SandboxWorkspaceSSH, agentspec.SandboxWorkspace, "unknown-mode"}
	pick := func(b uint8) string { return modes[int(b)%len(modes)] }
	strictness := func(m string) int {
		switch normalizeSandboxFloor(m) {
		case "":
			return 0
		case agentspec.SandboxWorkspaceSSH:
			return 1
		default:
			return 2
		}
	}

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.coreBinary = "/fake/mako-core"
	conf := &recordingConfinement{}
	d.confinement = conf

	f.Fuzz(func(t *testing.T, parentExecB, parentFloorB, priorB, folderB, pluginB, cfgB, endpointB uint8, priorPreserved, priorSwitch, noTools bool) {
		if priorPreserved && priorSwitch {
			priorSwitch = false
		}
		parentExecFloor := pick(parentExecB)
		parentFloor := pick(parentFloorB)
		prior := pick(priorB)
		folder := pick(folderB)
		pluginFloor := pick(pluginB)
		configured := pick(cfgB)

		// Build a real ExecRef when parentExecFloor != "" so SandboxOrigin.Parent is exercised.
		var parentRef sessionstore.ExecRef
		if parentExecFloor != "" {
			st := sessionstore.New("", nil)
			lease, err := st.AcquireLease(t.Context(), "p", sessionstore.LeaseStart)
			if err != nil {
				t.Fatal(err)
			}
			var run *sessionstore.Run
			if err := st.Commit(func(tx *sessionstore.Tx) error {
				var berr error
				run, berr = tx.BeginRun(lease, sessionstore.Definition{Sandbox: parentExecFloor}, sessionstore.Place{}, sessionstore.ExecState{})
				return berr
			}); err != nil {
				t.Fatal(err)
			}
			ex, err := st.BeginExec(run, sessionstore.ScopeLive, "", sessionstore.ExecOrigin{SandboxFloor: parentExecFloor})
			if err != nil {
				t.Fatal(err)
			}
			parentRef = ex.Ref()
			// Half the time, retire and delete the parent session (#187-3):
			// immutable ExecRef.Origin.SandboxFloor MUST still enforce the floor.
			if endpointB&2 != 0 {
				st.EndExec(ex, sessionstore.ErrExecEnded)
				_ = st.Commit(func(tx *sessionstore.Tx) error { return tx.DeleteSession(lease) })
			}
			lease.Release()
		}

		origin := SandboxOrigin{
			Parent:         parentRef,
			ParentFloor:    parentFloor,
			Prior:          prior,
			PriorPreserved: priorPreserved,
			PriorSwitch:    priorSwitch,
			FolderTaint:    folder,
			PluginFloor:    pluginFloor,
			NoTools:        noTools,
		}
		got := sandboxFor(origin, configured)
		gotRank := strictness(got)

		// Monotonicity: result must be at least as strict as every floor source.
		for name, term := range map[string]string{
			"parentExec":  parentExecFloor,
			"parentFloor": parentFloor,
			"prior":       prior,
			"folder":      folder,
			"plugin":      pluginFloor,
		} {
			if gotRank < strictness(term) {
				t.Fatalf("sandboxFor weakened %s=%q -> got=%q (origin=%+v cfg=%q)", name, term, got, origin, configured)
			}
		}
		if !priorPreserved && gotRank < strictness(configured) {
			t.Fatalf("sandboxFor weakened configured=%q -> got=%q (origin=%+v)", configured, got, origin)
		}
		if noTools && got == agentspec.SandboxWorkspaceSSH {
			t.Fatalf("sandboxFor with NoTools=true returned workspace-ssh")
		}
		// workspace-ssh truth table: whenever an external floor is non-empty and
		// base target is unsandboxed (""), workspace-ssh must NEVER be granted.
		anyExternalFloor := parentExecFloor != "" || parentFloor != "" || folder != "" || pluginFloor != ""
		baseUnconfined := (!priorPreserved && !priorSwitch && prior == "" && configured == "") || (priorPreserved && prior == "")
		if anyExternalFloor && baseUnconfined && got != agentspec.SandboxWorkspace {
			t.Fatalf("workspace-ssh truth table violated: external floor with unconfined base returned %q, want workspace", got)
		}

		// Endpoint-only ACP with non-empty sandboxFor MUST fail closed in checkLaunchAndSandbox
		// with ZERO confinement or filesystem side effects (I8, I9).
		if endpointB%2 == 1 && got != "" {
			beforeCalls := len(conf.recordedCalls())
			raw := agentspec.Launch{
				Protocol: agentspec.ProtocolACP,
				ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "http://127.0.0.1:9999/acp"},
				Sandbox:  configured,
			}
			_, err := d.checkLaunchAndSandbox(t.Context(), raw, checkLaunchOpts{
				AgentName: "remote-acp",
				Dir:       t.TempDir(),
				Origin:    origin,
			})
			if !errors.Is(err, errSandboxEndpoint) {
				t.Fatalf("endpoint-only ACP with final sandbox %q: err = %v, want errSandboxEndpoint", got, err)
			}
			if afterCalls := len(conf.recordedCalls()); afterCalls != beforeCalls {
				t.Fatalf("endpoint refusal triggered %d confinement side-effect calls, want 0", afterCalls-beforeCalls)
			}
		}
	})
}

// TestDeviceTempLeaseReleaseOnPreflightRefusalAndTransferOnCommit verifies that
// runStartAttempt borrows devices under temporary startHolder(id), releases
// ONLY startHolder on preflight refusal without disturbing existing sessions,
// and atomically transfers ownership to id on CommitRun.
func TestDeviceTempLeaseReleaseOnPreflightRefusalAndTransferOnCommit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	cfg := config.Default()
	cfg.NodeID = "node-dev-lease"
	cfg.P2P.Disabled = true
	cfg.Agents = map[string]agentspec.Agent{
		"remote-acp": {
			Protocol: agentspec.ProtocolACP,
			ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "http://127.0.0.1:9999/acp"},
			Sandbox:  agentspec.SandboxWorkspace,
		},
		"shell": {
			Command: testSleepCommand(),
		},
	}
	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = t.TempDir()
	d.ctx = ctx
	d.coreBinary = "/fake/mako-core"
	d.confinement = &recordingConfinement{}
	withADB(t, d, true, "DEV-REFUSE", "DEV-SHARED", "DEV-COMMIT")
	t.Cleanup(func() {
		d.sessions.closeAll()
		d.leases.mu.Lock()
		for _, l := range d.leases.by {
			l.cancel()
		}
		d.leases.mu.Unlock()
	})

	proj := t.TempDir()

	// 1. Preflight refusal (sandboxed endpoint-only ACP) MUST release startHolder
	// so zero device leases remain leaked.
	_, err := d.startSession(ctx, "sess-refused", &protocol.OpenSession{
		Agent:   "remote-acp",
		Project: proj,
		Devices: []string{"DEV-REFUSE"},
	})
	if err == nil {
		t.Fatal("expected sandboxed endpoint-only ACP start to be refused")
	}
	d.leases.mu.Lock()
	leakedCount := len(d.leases.by)
	d.leases.mu.Unlock()
	if leakedCount != 0 {
		t.Fatalf("leaked %d device lease(s) after preflight refusal", leakedCount)
	}

	// 2. If another session already holds DEV-SHARED, a refused start attempt
	// must release ONLY its own startHolder without disturbing the existing owner.
	if _, err := d.deviceEnv(ctx, "existing-owner", []string{"DEV-SHARED"}); err != nil {
		t.Fatalf("deviceEnv(existing-owner): %v", err)
	}
	if _, err := d.startSession(ctx, "sess-refused-2", &protocol.OpenSession{
		Agent:   "remote-acp",
		Project: proj,
		Devices: []string{"DEV-SHARED"},
	}); err == nil {
		t.Fatal("expected second refused start to fail")
	}
	d.leases.mu.Lock()
	var holders []string
	for _, l := range d.leases.by {
		if l.info.GetDevice().GetSerial() == "DEV-SHARED" {
			holders = slices.Clone(l.info.GetSessions())
		}
	}
	d.leases.mu.Unlock()
	if !slices.Equal(holders, []string{"existing-owner"}) {
		t.Fatalf("DEV-SHARED holders after refused start = %v, want [existing-owner]", holders)
	}

	// 3. Successful start transfers device lease from startHolder(id) to id.
	d.coreBinary = ""
	s, err := d.startSession(ctx, "sess-commit-dev", &protocol.OpenSession{
		Agent:   "shell",
		Project: proj,
		Devices: []string{"DEV-COMMIT"},
	})
	if err != nil {
		t.Fatalf("startSession(DEV-COMMIT): %v", err)
	}
	defer d.closeSession(s.ID())

	d.leases.mu.Lock()
	var commitHolders []string
	for _, l := range d.leases.by {
		if l.info.GetDevice().GetSerial() == "DEV-COMMIT" {
			commitHolders = slices.Clone(l.info.GetSessions())
		}
	}
	d.leases.mu.Unlock()
	if !slices.Equal(commitHolders, []string{"sess-commit-dev"}) {
		t.Fatalf("DEV-COMMIT holders after commit = %v, want [sess-commit-dev]", commitHolders)
	}
}

// TestDirectSSH184PreWorktreeRefusalMetaAndExecRef verifies #184-1 and the
// TestR9DirectSSHRun contract on sshDirectLauncher:
//   - Sandboxed parent, locally sandboxed agent, and secret refs are refused
//     BEFORE sshdirect.EnsureWorktree executes.
//   - Direct-SSH -> daemon fallback (errSSHDirectModeEnded) enforces local
//     sandbox floor before forwarding.
//   - Record.Meta (Name/AutoTitle/Title) and Checkpoint are preserved across
//     direct-SSH start, commit, and failed restart abort.
//   - Live direct-SSH sessions carry a ScopeLive ExecRef that is invalidated on exit.
func TestDirectSSH184PreWorktreeRefusalMetaAndExecRef(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh helper test")
	}
	wtMarker := filepath.Join(t.TempDir(), "worktree-invoked")
	installFakeSSH(t, fmt.Sprintf(`
if echo "$*" | grep -q "worktree"; then
  echo "$*" >> %q
fi
`, wtMarker))

	dir := t.TempDir()
	cfg := config.Default()
	cfg.NodeID = "local-ssh-184"
	cfg.Name = "laptop"
	cfg.P2P.Disabled = true
	cfg.SSHHosts = []config.SSHHost{
		{
			ID:   "gpu1",
			Name: "GPU Box",
			Host: "gpu.local",
			User: "dev",
			Mode: config.SSHModeDirect,
		},
	}
	cfg.Agents = map[string]agentspec.Agent{
		"boxed-agent": {
			Command: []string{"sh"},
			Sandbox: agentspec.SandboxWorkspace,
		},
		"secret-agent": {
			Command: []string{"sh"},
			Env:     map[string]string{"API_KEY": "keychain://my-key"},
		},
	}

	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = dir
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()
	<-d.Ready()

	cli, err := client.Dial(ctx, d.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	nodeID := "ssh:gpu1"
	waitFor(t, "SSH node link up", func() bool {
		nodes, err := cli.Nodes(ctx)
		if err != nil {
			return false
		}
		for _, n := range nodes {
			if n.GetId() == nodeID && n.GetLink() == protocol.LinkUp {
				return slices.Contains(n.GetFeatures(), sshremote.FeatureSSHDirect)
			}
		}
		return false
	})

	work := t.TempDir()

	// Seed a sandboxed parent session to test pre-worktree refusal.
	seedTestRecord(t, d, sessionstore.Record{
		ID:    "sandboxed-parent",
		Def:   sessionstore.Definition{Agent: "claude", Sandbox: agentspec.SandboxWorkspace},
		Place: sessionstore.Place{Project: work},
	})

	// 1. Sandboxed parent with new worktree request MUST fail BEFORE EnsureWorktree.
	if _, err := d.openDirectSSHSession(ctx, &protocol.OpenSession{
		NodeId:          nodeID,
		Agent:           "shell",
		Project:         work,
		ParentSessionId: "sandboxed-parent",
		Worktree:        &protocol.Worktree{Branch: "feat-should-not-run"},
	}); !errors.Is(err, errSandboxRemote) {
		t.Fatalf("openDirectSSHSession(sandboxed parent) = %v, want errSandboxRemote", err)
	}

	// 2. Locally sandboxed agent with new worktree request MUST fail BEFORE EnsureWorktree.
	if _, err := d.openDirectSSHSession(ctx, &protocol.OpenSession{
		NodeId:   nodeID,
		Agent:    "boxed-agent",
		Project:  work,
		Worktree: &protocol.Worktree{Branch: "feat-boxed"},
	}); err == nil || !strings.Contains(err.Error(), "workspace sandbox") {
		t.Fatalf("openDirectSSHSession(boxed-agent) = %v, want workspace sandbox refusal", err)
	}

	// 3. Secret ref agent with new worktree request MUST fail BEFORE EnsureWorktree.
	if _, err := d.openDirectSSHSession(ctx, &protocol.OpenSession{
		NodeId:   nodeID,
		Agent:    "secret-agent",
		Project:  work,
		Worktree: &protocol.Worktree{Branch: "feat-secret"},
	}); err == nil {
		t.Fatalf("openDirectSSHSession(secret-agent) = nil, want secret-ref refusal")
	}

	// Verify ssh worktree command was NEVER invoked for any refused launch.
	if raw, statErr := os.ReadFile(wtMarker); statErr == nil {
		t.Fatalf("ssh worktree ran despite pre-worktree refusal: %s", raw)
	}

	// 4. TestR9DirectSSHRun equivalent: open live direct SSH session, verify
	// ScopeLive ExecRef, preserve Name/Meta/Checkpoint across rename & failed
	// restart abort, and invalidate ExecRef on Kill.
	sess, err := cli.Open(ctx, &protocol.OpenSession{
		NodeId:  nodeID,
		Agent:   "shell",
		Project: work,
		Args:    []string{"-c", "sleep 30"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("Open direct SSH session: %v", err)
	}
	sid := sess.GetId()
	ref, err := d.storeSessions().LiveExecRef(sid)
	if err != nil {
		t.Fatalf("direct SSH session missing LiveExecRef: %v", err)
	}
	if err := ref.Check(sessionstore.ScopeLive); err != nil {
		t.Fatalf("direct SSH ExecRef not ScopeLive: %v", err)
	}

	renamed, err := cli.Rename(ctx, &protocol.RenameSession{
		NodeId:    nodeID,
		SessionId: sid,
		Name:      "remote-shell-meta",
	})
	if err != nil || renamed.GetName() != "remote-shell-meta" {
		t.Fatalf("Rename = (%+v, %v)", renamed, err)
	}
	d.storeSessions().SetCheckpoint(sid, sessionstore.TurnCheckpoint{
		Commit:   "deadbeef",
		Captured: true,
		Seq:      7,
	})

	// Stop the session cleanly (as Sleep/daemon-restart leaves it stopped in store),
	// then attempt a failing direct-SSH restart (boxed-agent) — aborted restart MUST
	// preserve Meta.Name and Checkpoint.
	if live, ok := d.sessions.get(sid); ok {
		_ = live.Close()
		d.waitSessionCleanup(live)
		d.sessions.remove(sid)
	}
	if _, err := d.startDirectSSHSession(ctx, sid, &protocol.OpenSession{
		NodeId:  nodeID,
		Agent:   "boxed-agent",
		Project: work,
	}, ""); err == nil {
		t.Fatal("expected boxed-agent direct SSH restart to fail")
	}
	rec := mustTestRecord(t, d, sid)
	if rec.Meta.Name != "remote-shell-meta" {
		t.Fatalf("Record.Meta.Name = %q after failed restart, want %q", rec.Meta.Name, "remote-shell-meta")
	}
	if rec.Checkpoint == nil || rec.Checkpoint.Commit != "deadbeef" {
		t.Fatalf("Record.Checkpoint lost after failed restart: %+v", rec.Checkpoint)
	}
	// After exit/close, old ExecRef must be rejected and no LiveExecRef exists.
	if err := ref.Check(sessionstore.ScopeLive); err == nil {
		t.Fatal("old direct SSH ExecRef remained valid after process exit")
	}
	if _, err := d.storeSessions().LiveExecRef(sid); err == nil {
		t.Fatal("stopped direct SSH session still yielded a LiveExecRef")
	}

	// Restarting the saved session cleanly must restore preserved Meta.Name!
	resumed, err := d.resumeSession(ctx, sid)
	if err != nil {
		t.Fatalf("resumeSession(direct SSH): %v", err)
	}
	if resumed.Info().GetName() != "remote-shell-meta" {
		t.Fatalf("resumed direct SSH session name = %q, want %q", resumed.Info().GetName(), "remote-shell-meta")
	}
	ref2, err := d.storeSessions().LiveExecRef(sid)
	if err != nil || ref2.Check(sessionstore.ScopeLive) != nil {
		t.Fatalf("resumed direct SSH missing fresh ScopeLive ExecRef: %v", err)
	}
	if err := cli.Kill(ctx, &protocol.CloseSession{NodeId: nodeID, SessionId: sid}); err != nil {
		t.Fatalf("Kill direct SSH session: %v", err)
	}
	if err := ref2.Check(sessionstore.ScopeLive); err == nil {
		t.Fatal("killed direct SSH ExecRef remained valid")
	}
}

// TestOMPTreeFork184PreSidecarRefusalAndSandboxConfinement verifies #184-2:
// target Lease + CheckedLaunch + homeGate are acquired BEFORE ompTreeForkSidecar
// runs, so a refused target launch/sandbox executes ZERO sidecar processes and
// leaks ZERO stage directories, while a sandboxed sidecar runs wrapped via
// CheckedLaunch.Aux.
func TestOMPTreeFork184PreSidecarRefusalAndSandboxConfinement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX script test")
	}
	dir := t.TempDir()
	project := t.TempDir()
	sidecarMarker := filepath.Join(dir, "sidecar-ran")
	ompBin := filepath.Join(dir, "omp")
	script := fmt.Sprintf(`#!/bin/sh
echo "sidecar invoked: $*" >> %q
exit 1
`, sidecarMarker)
	if err := os.WriteFile(ompBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	sessDir := filepath.Join(dir, "omp-sessions")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(sessDir, "2026-01-01_src-conv.jsonl")
	if err := os.WriteFile(srcFile, []byte(`{"type":"session","id":"src-conv","cwd":`+fmt.Sprintf("%q", project)+`}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	d := New(&config.Config{
		NodeID: "node-omp-184",
		Agents: map[string]agentspec.Agent{
			"omp": {
				Protocol: agentspec.ProtocolOMPRPC,
				Command:  []string{ompBin},
			},
		},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = dir
	d.ctx = t.Context()

	// Refuse sandbox at confinement.Supported() -> checkLaunchAndSandbox must fail
	// BEFORE ompRPCLauncher.prepare (and thus BEFORE ompTreeForkSidecar).
	d.confinement = &recordingConfinement{supportErr: errors.New("sandbox unsupported on test host")}

	sourceRec := &sessionstore.Record{
		ID: "omp-src-1",
		Def: sessionstore.Definition{
			Request:  &protocol.OpenSession{Agent: "omp", Project: project},
			Agent:    "omp",
			Protocol: agentspec.ProtocolOMPRPC,
			Headless: true,
			Sandbox:  agentspec.SandboxWorkspace,
		},
		Place: sessionstore.Place{Project: project},
		Conv: sessionstore.Conversation{
			ConversationID: "src-conv",
			TranscriptPath: srcFile,
		},
	}

	fi, err := os.Stat(srcFile)
	if err != nil {
		t.Fatal(err)
	}
	launcher := &ompRPCLauncher{
		fork: &ompTreeForkPlan{
			source:     sourceRec,
			entryID:    "msg-1",
			treeLeaf:   "msg-1",
			stamp:      fi,
			sourceFile: srcFile,
		},
	}
	_, err = d.runStartAttempt(t.Context(), startAttempt{
		id:       "omp-fork-refused",
		req:      &protocol.OpenSession{Agent: "omp", Project: project},
		origin:   SandboxOrigin{Prior: sourceRec.Def.Sandbox},
		launcher: launcher,
	})
	if err == nil || !strings.Contains(err.Error(), "sandbox unsupported") {
		t.Fatalf("runStartAttempt(refused OMP fork) = %v, want sandbox unsupported error", err)
	}
	if _, statErr := os.Stat(sidecarMarker); !os.IsNotExist(statErr) {
		t.Fatalf("OMP fork sidecar ran despite target sandbox refusal (marker err=%v)", statErr)
	}
	entries, _ := filepath.Glob(filepath.Join(sessDir, "mako-tree-*"))
	if len(entries) != 0 {
		t.Fatalf("leaked stage directories on pre-sidecar refusal: %v", entries)
	}

	// Now verify sandboxed ompTreeForkSidecar wraps argv through CheckedLaunch.Aux.
	recConf := &recordingConfinement{}
	d.confinement = recConf
	rawLaunch, err := recordResolveLaunch(sourceRec, sourceRec.Def.Request, nil, d.agents())
	if err != nil {
		t.Fatalf("recordResolveLaunch: %v", err)
	}
	cl, err := d.checkLaunchAndSandbox(t.Context(), rawLaunch, checkLaunchOpts{
		RunID:     "omp-fork-boxed",
		AgentName: "omp",
		Dir:       project,
		Origin:    SandboxOrigin{Prior: sourceRec.Def.Sandbox},
	})
	if err != nil {
		t.Fatalf("checkLaunchAndSandbox: %v", err)
	}
	cl, err = cl.MaterializeHome(d)
	if err != nil {
		t.Fatalf("MaterializeHome: %v", err)
	}
	stage := t.TempDir()
	_, _, _ = d.ompTreeForkSidecar(t.Context(), cl, sourceRec, stage, "msg-1")
	calls := recConf.recordedCalls()
	if len(calls) == 0 {
		t.Fatal("expected sandboxed ompTreeForkSidecar to wrap command via CheckedLaunch.Aux")
	}
	if !slices.Contains(calls[0], "--fork") || !slices.Contains(calls[0], srcFile) {
		t.Fatalf("wrapped sidecar argv = %v, want --fork %s", calls[0], srcFile)
	}
}

// TestSandboxedCodexProbe184Confinement verifies #184-3:
//   - Sandboxed Codex capability probes NEVER execute raw `codex` on the host;
//     every invocation goes through CheckedLaunch.Aux wrapped inside sandbox.Spec.
//   - A sandboxed CheckedLaunch with nil box fails closed with zero probe executions.
func TestSandboxedCodexProbe184Confinement(t *testing.T) {
	dir := t.TempDir()
	proj := t.TempDir()
	bin := filepath.Join(dir, "codex")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		invoked  []string
		rawCalls int
	)
	runner := agent.ProbeRunnerFunc(func(_ context.Context, program string, args []string, _ time.Duration, _ map[string]string) agent.ProbeOutput {
		mu.Lock()
		invoked = append(invoked, program+" "+strings.Join(args, " "))
		if program == bin {
			rawCalls++
		}
		mu.Unlock()
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "app-server") {
			return agent.ProbeOutput{Stdout: "Usage: codex app-server --listen <addr>"}
		}
		if strings.Contains(joined, "--help") {
			return agent.ProbeOutput{Stdout: "Usage: codex --remote <addr>"}
		}
		return agent.ProbeOutput{}
	})

	conf := &recordingConfinement{prefix: []string{"fake-sandbox-wrap", "--"}}
	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = dir
	d.ctx = t.Context()
	d.confinement = conf
	d.probes.SetRunner(runner)

	cl, err := d.checkLaunchAndSandbox(t.Context(), agentspec.Launch{
		Command: []string{bin},
		Sandbox: agentspec.SandboxWorkspace,
	}, checkLaunchOpts{
		RunID:     "codex-probe-1",
		AgentName: "codex",
		Dir:       proj,
	})
	if err != nil {
		t.Fatalf("checkLaunchAndSandbox: %v", err)
	}

	// Without materialized sandbox box, sandboxed probe must fail closed with 0 runs.
	if d.supportsCodexAppServer(t.Context(), cl, bin) {
		t.Fatal("sandboxed probe succeeded without materialized sandbox.Spec")
	}
	mu.Lock()
	if len(invoked) != 0 {
		t.Fatalf("sandboxed probe with nil box executed %d host calls: %v", len(invoked), invoked)
	}
	mu.Unlock()

	// Materialize sandbox and run probe: must execute strictly via fake-sandbox-wrap.
	cl, err = cl.MaterializeHome(d)
	if err != nil {
		t.Fatalf("MaterializeHome: %v", err)
	}
	cl, removeTemp, err := cl.MaterializeSandbox(d, "codex-probe-1")
	if err != nil {
		t.Fatalf("MaterializeSandbox: %v", err)
	}
	defer removeTemp()

	if !d.supportsCodexAppServer(t.Context(), cl, bin) {
		t.Fatal("sandboxed supportsCodexAppServer returned false, want true via wrapped probe")
	}

	mu.Lock()
	defer mu.Unlock()
	if rawCalls != 0 {
		t.Fatalf("sandboxed probe executed %d unconfined host calls; invoked=%v", rawCalls, invoked)
	}
	if len(invoked) < 2 {
		t.Fatalf("expected >= 2 sandbox-wrapped probe invocations, got %v", invoked)
	}
	for _, call := range invoked {
		if !strings.HasPrefix(call, "fake-sandbox-wrap -- "+bin+" ") {
			t.Fatalf("probe call not wrapped by CheckedLaunch.Aux confinement: %q", call)
		}
	}
}

// TestReattachedSandboxedCodexControls184 verifies #184-4:
//   - Runtime Codex control overrides (model/effort/mode/serviceTier) persist
//     in RunPersist.Exec.CodexOverrides.
//   - Reattaching a sandboxed Codex session with cfg.sandbox == nil derives
//     isSandboxed authoritatively from Record.Def.Sandbox / Run.Persist().Launch.Sandbox,
//     locks out readOnly/acceptEdits nested-sandbox modes, and restores persisted overrides.
func TestReattachedSandboxedCodexControls184(t *testing.T) {
	srv := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		okReply := func(res any) {
			reply(map[string]any{"id": id, "result": res})
		}
		switch method {
		case "initialize":
			okReply(map[string]any{"userAgent": "codex/0.160.0"})
		case "model/list":
			okReply(map[string]any{
				"data": []map[string]any{
					{
						"id":                     "gpt-6.2-sol",
						"displayName":            "GPT-6.2 Sol",
						"isDefault":              true,
						"defaultReasoningEffort": "medium",
						"supportedReasoningEfforts": []map[string]any{
							{"reasoningEffort": "medium"},
							{"reasoningEffort": "high"},
						},
					},
				},
			})
		case "config/read":
			okReply(map[string]any{"config": map[string]any{"model": "gpt-6.2-sol", "approval_policy": "on-request"}})
		case "account/rateLimits/read":
			okReply(map[string]any{})
		case "thread/loaded/list":
			okReply(map[string]any{"data": []string{"th-sb-1"}})
		case "thread/read":
			okReply(map[string]any{"thread": map[string]any{"id": "th-sb-1", "status": map[string]any{"type": "idle"}}})
		case "thread/resume":
			okReply(map[string]any{"thread": map[string]any{"id": "th-sb-1"}, "model": "gpt-6.2-sol"})
		case "thread/settings/update":
			okReply(map[string]any{})
		default:
			okReply(map[string]any{})
		}
	})

	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = t.TempDir()
	d.ctx = t.Context()

	sid := "codex-reattach-sb-184"
	proj := t.TempDir()
	rec, run := seedTestRecordWithRun(t, d, sessionstore.Record{
		ID: sid,
		Def: sessionstore.Definition{
			Agent:   "codex",
			Sandbox: agentspec.SandboxWorkspace,
			Request: &protocol.OpenSession{Agent: "codex", Project: proj},
		},
		Place: sessionstore.Place{Project: proj},
		Conv:  sessionstore.Conversation{ConversationID: "th-sb-1"},
	}, sessionstore.PhaseLive, sessionstore.ExecState{
		RunID:      "run-pty-1",
		CodexRunID: "run-codex-1",
	})

	s, err := session.StartHeadless(session.Spec{
		ID: sid, NodeID: d.config().NodeID, Agent: "codex", Project: proj,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// 1. Live sandboxed bridge sets runtime overrides -> must persist to Exec.CodexOverrides.
	c1, err := appserver.DialAppServerWS(t.Context(), srv.wsURL(), "")
	if err != nil {
		t.Fatalf("DialAppServerWS: %v", err)
	}
	b1 := newCodexBridge(t.Context(), sid, c1, nil, nil, nil)
	b1.d = d
	b1.run = run
	b1.sandboxed = true
	b1.tid = "th-sb-1"
	b1.modelCatalog = []agent.ModelInfo{{ID: "gpt-6.2-sol", Efforts: []string{"medium", "high"}}}
	defer b1.Close()

	if err := b1.configure(t.Context(), s, "plan", "gpt-6.2-sol", "high"); err != nil {
		t.Fatalf("configure(plan/gpt-6.2-sol/high): %v", err)
	}
	if err := b1.setFastMode(t.Context(), s, true); err != nil {
		t.Fatalf("setFastMode(true): %v", err)
	}
	// Nested sandbox modes must be rejected on sandboxed session.
	if err := b1.configure(t.Context(), s, "readOnly", "", ""); err == nil {
		t.Fatal("sandboxed Codex bridge unexpectedly allowed readOnly mode")
	}

	persistedRP, ok := d.storeSessions().RunPersist(sid)
	if !ok || len(persistedRP.Exec.CodexOverrides) == 0 {
		t.Fatalf("expected RunPersist.Exec.CodexOverrides to be persisted, got %+v", persistedRP.Exec)
	}

	// 2. Reattach into a fresh daemon/bridge with cfg.sandbox == nil (simulating crash reattach).
	s2, err := session.StartHeadless(session.Spec{
		ID: sid, NodeID: d.config().NodeID, Agent: "codex", Project: proj,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	cfg := &codexServerLaunchConfig{
		runDir:         t.TempDir(),
		sessionID:      sid,
		project:        proj,
		CodexRunID:     "run-codex-1",
		sandbox:        nil, // deliberately nil as in reattach.go!
		sandboxed:      rec.Def.Sandbox != "",
		savedOverrides: persistedRP.Exec.CodexOverrides,
		run:            run,
	}
	meta := corewire.Metadata{
		SessionID: sid,
		RunID:     "run-codex-1",
		Codex:     &corewire.CodexMeta{Transport: "ws", Addr: srv.wsURL()},
	}
	b2, err := d.reattachCodexBridge(t.Context(), s2, sessionstore.SynthesizeStoppedInfo(rec, d.config().NodeID), meta, (*core.Client)(nil), cfg)
	if err != nil {
		t.Fatalf("reattachCodexBridge: %v", err)
	}
	defer b2.Close()

	b2.mu.Lock()
	sbLocked := b2.isSandboxedLocked()
	modes, _, _, _, hasCtrls := b2.controlsSnapshotLocked()
	gotModel, gotEffort, gotMode, gotFast := b2.model, b2.effort, b2.permissionMode, b2.fastMode
	b2.mu.Unlock()

	if !sbLocked {
		t.Fatal("reattached sandboxed Codex bridge reported isSandboxedLocked() == false")
	}
	if !hasCtrls {
		t.Fatal("reattached Codex bridge missing controls snapshot")
	}
	wantModes := []string{"default", "plan", "bypassPermissions"}
	if !slices.Equal(modes, wantModes) {
		t.Fatalf("reattached sandboxed Codex modes = %v, want %v", modes, wantModes)
	}
	if gotModel != "gpt-6.2-sol" || gotEffort != "high" || gotMode != "plan" || !gotFast {
		t.Fatalf("restored overrides = (model=%q effort=%q mode=%q fast=%v), want (gpt-6.2-sol, high, plan, true)",
			gotModel, gotEffort, gotMode, gotFast)
	}
	if err := b2.configure(t.Context(), s2, "acceptEdits", "", ""); err == nil {
		t.Fatal("reattached sandboxed Codex bridge allowed acceptEdits mode")
	}
	if err := b2.configure(t.Context(), s2, "readOnly", "", ""); err == nil {
		t.Fatal("reattached sandboxed Codex bridge allowed readOnly mode")
	}

	// 3. Even if cfg.sandboxed were accidentally false and cfg.sandbox == nil,
	// authoritative Record.Def.Sandbox / Run.Persist().Launch.Sandbox keeps it locked!
	b3 := &codexBridge{d: d, run: run, sessionID: sid}
	b3.mu.Lock()
	authSB := b3.isSandboxedLocked()
	b3.mu.Unlock()
	if !authSB {
		t.Fatal("isSandboxedLocked() failed to derive authoritative sandbox state from Record/Run")
	}
}

// TestCodexRewindServerCommand184 verifies #184-5:
//   - buildCodexServerCommand preserves split.ServerArgs, profile -c flags,
//     isolated/sandbox CODEX_HOME, wraps through CheckedLaunch.Aux when confined,
//     and refuses ExternalRemote launches.
//   - Offline rewindCodexSession passes those exact flags and confinement wrapper
//     to the spawned `codex app-server --stdio` subprocess.
func TestCodexRewindServerCommand184(t *testing.T) {
	dir := t.TempDir()
	proj := t.TempDir()

	conf := &recordingConfinement{prefix: []string{"fake-sandbox-wrap", "--"}}
	d := New(config.Default(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = dir
	d.ctx = t.Context()
	d.confinement = conf

	// 1. Unit verification of buildCodexServerCommand: preserves ServerArgs,
	// strips nested Codex sandbox, applies sandbox wrapper + CODEX_HOME, refuses ExternalRemote.
	raw := agentspec.Launch{
		Command: []string{"codex", "-c", "custom_flag=1", "--enable", "beta_feat", "--strict-config", "--add-dir", proj},
		Env:     map[string]string{"CODEX_HOME": filepath.Join(dir, "isolated-codex")},
		Sandbox: agentspec.SandboxWorkspace,
	}
	cl, err := d.checkLaunchAndSandbox(t.Context(), raw, checkLaunchOpts{
		RunID:     "rewind-unit",
		AgentName: "codex",
		Dir:       proj,
		OneShot:   true,
	})
	if err != nil {
		t.Fatalf("checkLaunchAndSandbox: %v", err)
	}
	cl, removeTemp, err := cl.MaterializeSandbox(d, "rewind-unit")
	if err != nil {
		t.Fatalf("MaterializeSandbox: %v", err)
	}
	defer removeTemp()

	split := appserver.SplitRemoteLaunch(cl.Command())
	argv, env, err := buildCodexServerCommand(cl, split, "", nil, nil)
	if err != nil {
		t.Fatalf("buildCodexServerCommand: %v", err)
	}
	if len(argv) < 5 || argv[0] != "fake-sandbox-wrap" || argv[1] != "--" || argv[2] != "codex" || argv[3] != "app-server" || argv[4] != "--stdio" {
		t.Fatalf("unexpected wrapped rewind argv: %v", argv)
	}
	joined := strings.Join(argv, " ")
	for _, want := range []string{"-c custom_flag=1", "--enable beta_feat", "--strict-config", "sandbox_mode=\"danger-full-access\"", "writable_roots="} {
		if !strings.Contains(joined, want) {
			t.Fatalf("rewind argv missing %q: %v", want, argv)
		}
	}
	if env["CODEX_HOME"] != filepath.Join(dir, "isolated-codex") {
		t.Fatalf("rewind env lost CODEX_HOME: %+v", env)
	}

	// ExternalRemote MUST be refused by buildCodexServerCommand.
	extSplit := appserver.SplitRemoteLaunch([]string{"codex", "--remote", "ws://127.0.0.1:1234"})
	if _, _, err := buildCodexServerCommand(cl, extSplit, "", nil, nil); err == nil {
		t.Fatal("buildCodexServerCommand accepted ExternalRemote split")
	}

	// 2. End-to-end offline rewindCodexSession against a fake codex binary on Unix.
	if runtime.GOOS == "windows" {
		return
	}
	argsLog := filepath.Join(dir, "rewind-argv.log")
	envLog := filepath.Join(dir, "rewind-env.log")
	fakeCodex := filepath.Join(dir, "codex")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" > %q
echo "CODEX_HOME=${CODEX_HOME:-}" > %q
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      id=$(echo "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"userAgent":"codex/0.160.0"}}\n' "$id"
      ;;
    *'"method":"thread/read"'*)
      id=$(echo "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"thread":{"id":"th-orig","turns":[{"id":"t0"},{"id":"t1"}]}}}\n' "$id"
      ;;
    *'"method":"thread/fork"'*)
      id=$(echo "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"thread":{"id":"th-forked","path":"/tmp/th-forked.jsonl"}}}\n' "$id"
      ;;
  esac
done
`, argsLog, envLog)
	if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// Use passthrough recording confinement so the fake script actually executes while recording wrapped calls.
	passConf := &recordingConfinement{}
	d2 := New(&config.Config{
		NodeID: "node-rewind-184",
		Agents: map[string]agentspec.Agent{
			"codex": {
				Command: []string{fakeCodex},
				Profiles: []agentspec.Profile{
					{
						Name:    "prof-c",
						Args:    []string{"-c", "profile_key=from_profile", "--enable", "prof_feat"},
						Sandbox: agentspec.SandboxWorkspace,
					},
				},
			},
		},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d2.dir = dir
	d2.ctx = t.Context()
	d2.confinement = passConf

	saved := &sessionstore.Record{
		ID: "codex-offline-rewind",
		Def: sessionstore.Definition{
			Agent:   "codex",
			Profile: "prof-c",
			Sandbox: agentspec.SandboxWorkspace,
			Request: &protocol.OpenSession{Agent: "codex", Profile: "prof-c", Project: proj},
		},
		Place: sessionstore.Place{Project: proj},
		Conv:  sessionstore.Conversation{ConversationID: "th-orig"},
	}
	info := sessionstore.SynthesizeStoppedInfo(saved, d2.config().NodeID)
	forkedID, forkedPath, zeroTurns, err := d2.rewindCodexSession(t.Context(), saved.ID, info, saved.Def.Request, saved, 1, "th-orig")
	if err != nil {
		t.Fatalf("rewindCodexSession: %v", err)
	}
	if zeroTurns || forkedID != "th-forked" || forkedPath != "/tmp/th-forked.jsonl" {
		t.Fatalf("rewindCodexSession = (%q, %q, %v), want (th-forked, /tmp/th-forked.jsonl, false)", forkedID, forkedPath, zeroTurns)
	}

	gotArgsBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read rewind argv log: %v", err)
	}
	gotArgs := strings.TrimSpace(string(gotArgsBytes))
	for _, want := range []string{"app-server --stdio", "-c profile_key=from_profile", "--enable prof_feat", `sandbox_mode="danger-full-access"`} {
		if !strings.Contains(gotArgs, want) {
			t.Fatalf("offline rewind server argv = %q, missing %q", gotArgs, want)
		}
	}
	gotEnvBytes, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatalf("read rewind env log: %v", err)
	}
	if !strings.Contains(string(gotEnvBytes), "CODEX_HOME=") || strings.TrimSpace(string(gotEnvBytes)) == "CODEX_HOME=" {
		t.Fatalf("offline rewind server missing sandbox CODEX_HOME: %q", string(gotEnvBytes))
	}
	if len(passConf.recordedCalls()) == 0 {
		t.Fatal("offline sandboxed Codex rewind did not execute through confinement wrapper")
	}

	// ExternalRemote saved session MUST be refused.
	extSaved := saved.Clone()
	extSaved.Def.ExternalRemote = true
	if _, _, _, err := d2.rewindCodexSession(t.Context(), extSaved.ID, info, extSaved.Def.Request, extSaved, 1, "th-orig"); err == nil || !strings.Contains(err.Error(), "external --remote") {
		t.Fatalf("rewindCodexSession(ExternalRemote) = %v, want external --remote refusal", err)
	}
}

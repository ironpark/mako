//go:build unix

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/agy"
	"github.com/ironpark/mako/internal/agent/lifecycle"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/sys/repotrust"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// sandboxDaemon is a daemon whose claude agent, a script that reports what
// it could reach to result.<session> in its project, runs in the
// workspace sandbox; its "open" profile turns the sandbox off.
func sandboxDaemon(t *testing.T) (*Daemon, string) {
	t.Helper()
	home, makoHome := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", makoHome)
	dir, project, binDir := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "peer.key"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeClaude := filepath.Join(binDir, "claude")
	script := `#!/bin/sh
try() { if eval "$1" >/dev/null 2>&1; then echo "$2=yes"; else echo "$2=no"; fi; }
{
  echo "tmpdir=$TMPDIR"
  echo "home=$CLAUDE_CONFIG_DIR"
  try 'echo x > "$MAKO_TEST_DIR/config.json"' config-write
  try 'cat "$MAKO_TEST_DIR/peer.key"' key-read
  try 'echo "{}" > "$CLAUDE_CONFIG_DIR/settings.json"' home-write
  try 'echo x > "$TMPDIR/x"' temp-write
  try 'mkdir -p .claude && echo "{}" > .claude/settings.json' control-write
  try 'echo x > notes.txt' project-write
} > "$PWD/result.$AGENT_MAKO_SESSION"
sleep 30
`
	if err := os.WriteFile(fakeClaude, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{
		"claude": {Command: []string{fakeClaude}, Sandbox: agentspec.SandboxWorkspace,
			Env:      map[string]string{"MAKO_TEST_DIR": dir},
			Profiles: []agentspec.Profile{{Name: "open", Sandbox: agentspec.SandboxOff}}},
	}}
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.dir, d.ctx, d.mcp, d.hookBinary = dir, t.Context(), nil, "/bin/makod"
	if err := d.loadSessions(d.dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.sessions.closeAll)
	return d, project
}

// sandboxResult waits for session id's report and returns it.
func sandboxResult(t *testing.T, project, id string) map[string]string {
	t.Helper()
	path := filepath.Join(project, "result."+id)
	waitForWithin(t, 10*time.Second, "the agent did not report", func() bool {
		b, _ := os.ReadFile(path)
		return strings.Contains(string(b), "project-write=")
	})
	b, _ := os.ReadFile(path)
	out := map[string]string{}
	for line := range strings.Lines(string(b)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		out[k] = v
	}
	return out
}

// unconfinedSandbox confines nothing, so that a test's session starts
// sandboxed where the system cannot confine it (Linux, or sandbox-exec
// inside another sandbox). It refuses the specs the system's refuses.
type unconfinedSandbox struct{}

func (unconfinedSandbox) Supported() error { return nil }
func (unconfinedSandbox) Command(spec sandbox.Spec, argv []string) ([]string, error) {
	if err := sandbox.Check(spec); err != nil {
		return nil, err
	}
	return argv, nil
}

func TestSandboxedSessionsKeepToTheirWorkspace(t *testing.T) {
	if err := sandbox.Supported(); err != nil {
		t.Skip(err)
	}
	if exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run() != nil {
		t.Skip("sandbox-exec cannot apply a profile here, as inside another sandbox")
	}
	d, project := sandboxDaemon(t)
	parent, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	got := sandboxResult(t, project, parent.ID())
	home := filepath.Join(os.Getenv("MAKO_HOME"), "sandbox", "claude")
	want := map[string]string{"home": home, "config-write": "no", "key-read": "no", "home-write": "yes",
		"temp-write": "yes", "control-write": "no", "project-write": "yes"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q (report %v)", k, got[k], v, got)
		}
	}
	if !strings.Contains(got["tmpdir"], "mako-sandbox-"+parent.ID()) {
		t.Errorf("TMPDIR = %q, not the session's own", got["tmpdir"])
	}
	if b, _ := os.ReadFile(filepath.Join(d.dir, "config.json")); len(b) != 0 {
		t.Fatalf("the sandboxed agent wrote Mako's configuration: %q", b)
	}

	// What it starts runs in the sandbox, though its profile has none.
	child, err := d.startSessionAs(t.Context(), newSessionID(), &protocol.OpenSession{Agent: "claude", Profile: "open", Project: project}, parent.ID())
	if err != nil {
		t.Fatal(err)
	}
	if got := sandboxResult(t, project, child.ID()); got["config-write"] != "no" || got["control-write"] != "no" {
		t.Fatalf("the child of a sandboxed session ran outside the sandbox: %v", got)
	}
	parentBox := mustTestRecord(t, d, parent.ID()).Def.Sandbox
	childBox := mustTestRecord(t, d, child.ID()).Def.Sandbox
	if parentBox != agentspec.SandboxWorkspace || childBox != agentspec.SandboxWorkspace {
		t.Fatalf("saved sandboxes = %q, %q", parentBox, childBox)
	}

	// A session of the open profile, started by the user, does not.
	open, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Profile: "open", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	if got := sandboxResult(t, project, open.ID()); got["control-write"] != "yes" || got["home"] == home {
		t.Fatalf("the open profile ran in the sandbox: %v", got)
	}
}

func TestSandboxedSessionsRefuseWhereTheSandboxIsNotSafe(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("macOS has the sandbox")
	}
	d, project := sandboxDaemon(t)
	_, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: project})
	if !errors.Is(err, sandbox.ErrUnsupported) {
		t.Fatalf("openSession = %v, want the sandbox's refusal", err)
	}
	n := d.storeSessions().RecordCount()
	if n != 0 {
		t.Fatalf("a refused session was saved")
	}
}

func TestASandboxedSessionStaysInItsSandbox(t *testing.T) {
	d, project := sandboxDaemon(t)
	seeded := seedTestRecord(t, d, sessionstore.Record{
		ID: "boxed",
		Def: sessionstore.Definition{
			Agent:   "claude",
			Request: &protocol.OpenSession{Agent: "claude", Project: project},
			Sandbox: agentspec.SandboxWorkspace,
		},
		Place: sessionstore.Place{Project: project},
	})

	// It keeps its sandbox in sessions.v2.json.
	raw, err := json.Marshal(seeded)
	if err != nil {
		t.Fatal(err)
	}
	var back sessionstore.Record
	if err := json.Unmarshal(raw, &back); err != nil || back.Def.Sandbox != agentspec.SandboxWorkspace {
		t.Fatalf("saved sandbox = %q, %v, from %s", back.Def.Sandbox, err, raw)
	}

	// It reaches no other node.
	if _, err := d.startDirectSSHSession(t.Context(), newSessionID(), &protocol.OpenSession{Agent: "claude", NodeId: "ssh:h"}, "boxed"); !errors.Is(err, errSandboxRemote) {
		t.Fatalf("an SSH session of a sandboxed one = %v", err)
	}
	if _, err := d.startDirectSSHSession(t.Context(), newSessionID(), &protocol.OpenSession{Agent: "claude", NodeId: "ssh:h"}, ""); err == nil || !strings.Contains(err.Error(), "sandbox") {
		t.Fatalf("a sandboxed agent on an SSH host = %v", err)
	}
}

func TestTheSandboxHidesTheConfigurationFolderRunUses(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d := New(&config.Config{NodeID: "node"}, slog.New(slog.DiscardHandler))
	if got, _ := d.configDir(); got != os.Getenv("MAKO_HOME") {
		t.Fatalf("configDir = %q, want MAKO_HOME", got)
	}
	d.workspace.dir = t.TempDir()
	if got, _ := d.configDir(); got != d.workspace.dir {
		t.Fatalf("configDir = %q, want the folder Run loaded %q", got, d.workspace.dir)
	}
}

func TestASandboxedSessionReachesOnlyTheSandbox(t *testing.T) {
	d := New(&config.Config{NodeID: "node"}, slog.New(slog.DiscardHandler))
	for _, rec := range []sessionstore.Record{
		{ID: "parent"},
		{ID: "peer"},
		{ID: "boxed", Def: sessionstore.Definition{ParentID: "parent", Sandbox: agentspec.SandboxWorkspace}},
		{ID: "sibling", Def: sessionstore.Definition{ParentID: "parent", Sandbox: agentspec.SandboxWorkspace}},
		{ID: "ssh-peer", Def: sessionstore.Definition{Sandbox: agentspec.SandboxWorkspaceSSH}},
		{ID: "ssh-parent", Def: sessionstore.Definition{Sandbox: agentspec.SandboxWorkspaceSSH}},
		{ID: "ssh-child", Def: sessionstore.Definition{ParentID: "ssh-parent", Sandbox: agentspec.SandboxWorkspace}},
	} {
		seedTestRecord(t, d, rec)
	}
	for _, c := range []struct {
		from, to string
		message  bool
		ok       bool
	}{
		{"boxed", "parent", true, true},           // it reports to its parent
		{"boxed", "parent", false, false},         // but does not read it
		{"boxed", "peer", true, false},            // nor tells another what to do
		{"boxed", "peer", false, false},           // nor reads it
		{"boxed", "remote", true, false},          // nor reaches another node's
		{"boxed", "sibling", true, true},          // in the same sandbox tier, it may
		{"boxed", "sibling", false, true},         //
		{"boxed", "ssh-peer", true, false},        // workspace cannot message workspace-ssh
		{"boxed", "ssh-peer", false, false},       // workspace cannot read workspace-ssh
		{"ssh-child", "ssh-parent", true, true},   // child may message its workspace-ssh parent
		{"ssh-child", "ssh-parent", false, false}, // but cannot read its workspace-ssh parent
		{"ssh-peer", "boxed", true, true},         // workspace-ssh may reach narrower workspace
		{"ssh-peer", "boxed", false, true},        //
		{"ssh-peer", "ssh-parent", true, true},    // workspace-ssh may reach workspace-ssh
		{"ssh-peer", "ssh-parent", false, true},   //
		{"ssh-peer", "peer", true, false},         // workspace-ssh cannot reach unsandboxed peer
		{"ssh-peer", "peer", false, false},        //
		{"peer", "boxed", true, true},             // and outside it, all may
		{"parent", "peer", false, true},           //
		{"sibling", "boxed", false, true},         //
		{"boxed", "", true, false},                //
	} {
		err := d.sandboxReach(c.from, c.to, c.message)
		if (err == nil) != c.ok {
			t.Errorf("sandboxReach(%s, %s, message %v) = %v, want ok %v", c.from, c.to, c.message, err, c.ok)
		}
	}
}

func TestTheSandboxSpecKeepsWhatAgentsOutsideItRun(t *testing.T) {
	home, makoHome := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", "")
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(home, "agent.sock"))
	d := New(&config.Config{NodeID: "node"}, slog.New(slog.DiscardHandler))
	d.dir = makoHome
	run, err := config.RunDir(makoHome)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"pi-hooks-0a1b2c.js", "omp-hooks-0a1b2c.js", "omo-hooks-0a1b2c.js", "opencode-mako-0a1b2c.js", sidecarTokenFile} {
		if err := os.WriteFile(filepath.Join(run, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	spec, err := d.sandboxSpec("s1", "agy", agentspec.SandboxWorkspace, []string{t.TempDir()}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{makoHome, filepath.Join(home, ".mako", "home"), filepath.Join(home, ".mako", "sandbox"), filepath.Join(home, ".ssh")} {
		if !slices.Contains(spec.Hidden, want) {
			t.Errorf("Hidden lacks %s: %q", want, spec.Hidden)
		}
	}
	for _, name := range []string{"pi-hooks-0a1b2c.js", "omp-hooks-0a1b2c.js", "omo-hooks-0a1b2c.js", "opencode-mako-0a1b2c.js"} {
		if !slices.Contains(spec.Readable, filepath.Join(run, name)) {
			t.Errorf("Readable lacks the hook extension %s: %q", name, spec.Readable)
		}
	}
	if slices.Contains(spec.Readable, filepath.Join(run, sidecarTokenFile)) {
		t.Errorf("a sandboxed agy reads the sidecar token: %q", spec.Readable)
	}
	if slices.Contains(spec.Sockets, os.Getenv("SSH_AUTH_SOCK")) || slices.Contains(spec.Readable, filepath.Join(home, ".ssh", "known_hosts")) {
		t.Errorf("the SSH agent is in a sandbox that does not give it: %q, %q", spec.Sockets, spec.Readable)
	}
	ssh, err := d.sandboxSpec("s1", "agy", agentspec.SandboxWorkspaceSSH, []string{t.TempDir()}, "")
	if err != nil {
		t.Fatal(err)
	}
	proxySock := sshAgentProxyPath(run)
	if !slices.Contains(ssh.Sockets, proxySock) || !slices.Contains(ssh.Readable, filepath.Join(home, ".ssh", "known_hosts")) {
		t.Errorf("the filtered SSH agent proxy is not in the sandbox that gives it: %q, %q", ssh.Sockets, ssh.Readable)
	}
	if slices.Contains(ssh.Sockets, os.Getenv("SSH_AUTH_SOCK")) {
		t.Errorf("raw host SSH_AUTH_SOCK leaked into sandbox sockets: %q", ssh.Sockets)
	}
	if slices.Contains(ssh.Readable, filepath.Join(home, ".ssh", "id_ed25519")) {
		t.Errorf("the sandbox reads SSH keys: %q", ssh.Readable)
	}
}

func TestAResumedSessionKeepsTheSandboxItStartedIn(t *testing.T) {
	d, project := sandboxDaemon(t)
	// One that started before its agent ran in the sandbox: its
	// conversation is in the home outside it.
	seedTestRecord(t, d, sessionstore.Record{
		ID: "old",
		Def: sessionstore.Definition{
			Agent:   "claude",
			Request: &protocol.OpenSession{Agent: "claude", Project: project},
		},
		Place: sessionstore.Place{Project: project},
	})
	s, err := d.startSession(t.Context(), "old", &protocol.OpenSession{Agent: "claude", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	if got := sandboxResult(t, project, s.ID()); got["control-write"] != "yes" || strings.Contains(got["home"], filepath.Join("sandbox", "claude")) {
		t.Fatalf("a session that started outside the sandbox moved into it: %v", got)
	}
	box := mustTestRecord(t, d, "old").Def.Sandbox
	if box != "" {
		t.Fatalf("saved sandbox = %q", box)
	}
}

func TestARewindKeepsTheSandboxOfTheSession(t *testing.T) {
	d, project := sandboxDaemon(t)
	// A sandboxed session of the open profile, as a sandboxed parent's
	// child is; rewound to before its first turn, it starts anew.
	seedTestRecord(t, d, sessionstore.Record{
		ID: "boxed",
		Def: sessionstore.Definition{
			Agent:   "claude",
			Profile: "open",
			Request: &protocol.OpenSession{Agent: "claude", Profile: "open", Project: project},
			Sandbox: agentspec.SandboxWorkspace,
		},
		Place: sessionstore.Place{Project: project},
		Conv:  sessionstore.Conversation{ConversationID: "conv-boxed"},
	})
	info, err := d.rewindSession(t.Context(), &protocol.RewindSession{SessionId: "boxed"})
	if runtime.GOOS != "darwin" {
		if !errors.Is(err, sandbox.ErrUnsupported) {
			t.Fatalf("rewind = %v, want the sandbox's refusal, which only a sandboxed start meets", err)
		}
		return
	}
	if exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run() != nil {
		t.Skip("sandbox-exec cannot apply a profile here, as inside another sandbox")
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := sandboxResult(t, project, info.GetId()); got["control-write"] != "no" {
		t.Fatalf("the rewound session ran outside the sandbox: %v", got)
	}
	box := mustTestRecord(t, d, info.GetId()).Def.Sandbox
	if box != agentspec.SandboxWorkspace {
		t.Fatalf("saved sandbox = %q", box)
	}
}

func TestARefusedSandboxMakesNoHome(t *testing.T) {
	d, _ := sandboxDaemon(t)
	// The home folder as the project, which the sandbox refuses.
	_, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: os.Getenv("HOME")})
	if err == nil {
		t.Fatal("a sandboxed session of the home folder started")
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("MAKO_HOME"), "sandbox", "claude")); err == nil {
		t.Fatal("a refused session made its sandbox home")
	}
}

func TestARestartedCodexTUIStaysInTheSandbox(t *testing.T) {
	d := &Daemon{}
	tui := []string{"codex", "--remote", "unix:///tmp/x.sock", "resume", "t1"}
	if got, err := d.sandboxedTUI(nil, tui); err != nil || !slices.Equal(got, tui) {
		t.Fatalf("an unsandboxed TUI = %q, %v", got, err)
	}
	box := &sandbox.Spec{Roots: []string{t.TempDir()}, UserHome: t.TempDir()}
	got, err := d.sandboxedTUI(box, tui)
	if sandbox.Supported() != nil {
		if got != nil || !errors.Is(err, sandbox.ErrUnsupported) {
			t.Fatalf("a sandboxed TUI where there is no sandbox = %q, %v", got, err)
		}
		return
	}
	if err != nil || got[0] != "/usr/bin/sandbox-exec" || !slices.Equal(got[len(got)-len(tui):], tui) {
		t.Fatalf("a restarted sandboxed TUI = %q, %v", got, err)
	}
}

func TestASandboxedSessionReadsItsOwnHookTokenOnly(t *testing.T) {
	makoHome := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MAKO_HOME", makoHome)
	d := New(&config.Config{NodeID: "node"}, slog.New(slog.DiscardHandler))
	d.dir = makoHome
	run, err := config.RunDir(makoHome)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.bindHookTokenDir(run); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"s1", "s2"} {
		if err := d.giveHookToken(id); err != nil {
			t.Fatal(err)
		}
	}
	own, other := hookTokenFile(run, "s1"), hookTokenFile(run, "s2")
	project := t.TempDir()
	spec, err := d.sandboxSpec("s1", "claude", agentspec.SandboxWorkspace, []string{project}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(spec.Readable, own) || slices.Contains(spec.Readable, other) || slices.Contains(spec.Readable, filepath.Join(run, hookTokenDir)) {
		t.Fatalf("Readable = %q, want its own token file %s alone", spec.Readable, own)
	}
	if sandbox.Supported() != nil || exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run() != nil {
		return
	}
	spec.Temp = t.TempDir()
	read := func(path string) error {
		argv, err := sandbox.Command(*spec, []string{"/bin/cat", path})
		if err != nil {
			t.Fatal(err)
		}
		return exec.Command(argv[0], argv[1:]...).Run()
	}
	if err := read(own); err != nil {
		t.Errorf("the session cannot read its own hook token: %v", err)
	}
	if err := read(other); err == nil {
		t.Error("the session read another session's hook token")
	}
	if err := os.WriteFile(filepath.Join(run, "state.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := read(filepath.Join(run, "state.json")); err == nil {
		t.Error("the session read the run folder")
	}
}

func TestSandboxedAgentMsgProcess(t *testing.T) {
	if os.Getenv("MAKO_TEST_AGENT_MSG") == "" {
		return
	}
	idx := slices.Index(os.Args, "--")
	if idx < 0 || idx+1 >= len(os.Args) {
		os.Exit(2)
	}
	os.Exit(runAgentMsg(os.Args[idx+1:], os.Stdin, os.Stdout, os.Stderr))
}

func TestSandboxedSessionUsesOwnMCPAndLiveTokensOnly(t *testing.T) {
	home := t.TempDir()
	// Short base directory so Unix sockets stay well under 104 bytes.
	makoHome, err := os.MkdirTemp("", "mako-tok")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(makoHome) })
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", makoHome)

	envDir := t.TempDir()
	binDir := t.TempDir()
	fakeClaude := filepath.Join(binDir, "claude")
	script := `#!/bin/sh
case "$1" in
  --help) exit 0 ;;
  app-server|features) exit 1 ;;
  plugin) echo "turn.step"; exit 0 ;;
esac
out="` + envDir + `/${MAKO_SESSION}"
env > "${out}.env.tmp" && mv "${out}.env.tmp" "${out}.env"
printf '%s\n' "$@" > "${out}.args"
exec sleep 30
`
	if err := os.WriteFile(fakeClaude, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeCodex := filepath.Join(binDir, "codex")
	if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{
		"claude": {
			Command: []string{fakeClaude},
			Sandbox: agentspec.SandboxWorkspace,
			Profiles: []agentspec.Profile{
				{Name: "open", Sandbox: agentspec.SandboxOff},
			},
		},
		"codex": {
			Command: []string{fakeCodex},
		},
	}}
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.dir, d.ctx, d.mcp, d.hookBinary = makoHome, t.Context(), nil, "/bin/makod"
	if err := d.loadSessions(d.dir); err != nil {
		t.Fatal(err)
	}
	if err := d.projectAgents.messages.load(d.dir); err != nil {
		t.Fatal(err)
	}
	run, err := d.runDir()
	if err != nil {
		t.Fatal(err)
	}
	d.listenHooks(t.Context(), run)
	d.listenLive(t.Context(), run)
	if err := d.listenAgentMCP(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.sessions.closeAll)

	project := t.TempDir()
	unsandboxed, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Profile: "open", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	codexSess, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "codex", Project: project})
	if err != nil {
		t.Fatal(err)
	}

	// Verify neither unsandboxed Claude nor unsandboxed Codex exposes MCP/live tokens in env or argv.
	for _, s := range []struct {
		name string
		id   string
	}{
		{"claude-open", unsandboxed.ID()},
		{"codex-open", codexSess.ID()},
	} {
		envPath := filepath.Join(envDir, s.id+".env")
		waitForWithin(t, 5*time.Second, s.name+" did not write env", func() bool {
			_, err := os.Stat(envPath)
			return err == nil
		})
		rawEnv, _ := os.ReadFile(envPath)
		rawArgs, _ := os.ReadFile(filepath.Join(envDir, s.id+".args"))
		peer := d.projectAgents.peer(s.id)
		if peer == nil {
			t.Fatalf("%s missing agent peer", s.name)
		}
		for _, forbidden := range []string{
			agentMCPTokenEnv + "=",
			liveTokenEnv + "=",
			"MAKO_MCP_TOKEN_MAKO=",
			peer.token,
			d.liveToken(s.id),
		} {
			if strings.Contains(string(rawEnv), forbidden) || strings.Contains(string(rawArgs), forbidden) {
				t.Fatalf("%s leaked %q into process env/argv\nenv:\n%s\nargs:\n%s", s.name, forbidden, rawEnv, rawArgs)
			}
		}
		// Token files must be 0600 inside 0700 dirs.
		for _, tokFile := range []string{agentTokenFile(run, s.id)} {
			if fi, err := os.Stat(tokFile); err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("%s agent token file %s: %v", s.name, tokFile, err)
			}
			if fi, err := os.Stat(filepath.Dir(tokFile)); err != nil || fi.Mode().Perm() != 0o700 {
				t.Fatalf("%s agent token dir: %v", s.name, err)
			}
		}
	}
	liveTokPath := liveTokenFile(run, unsandboxed.ID())
	if fi, err := os.Stat(liveTokPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("live token file %s: %v", liveTokPath, err)
	}
	if fi, err := os.Stat(filepath.Dir(liveTokPath)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("live token dir: %v", err)
	}

	// Verify CLI tool (mako-msg list) works via token file WITHOUT MAKO_AGENT_MCP_TOKEN in env.
	t.Setenv("AGENT_MAKO_SESSION", unsandboxed.ID())
	t.Setenv("MAKO_SESSION", unsandboxed.ID())
	t.Setenv(agentMCPTokenEnv, "")
	var outBuf, errBuf bytes.Buffer
	if code := runAgentMsg([]string{d.projectAgents.cliSocket, "list"}, strings.NewReader(""), &outBuf, &errBuf); code != 0 {
		t.Fatalf("mako-msg list via token file failed: code=%d out=%q err=%q", code, outBuf.String(), errBuf.String())
	}

	// Verify live endpoint accepts token read from liveTokenFile.
	liveClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", d.liveSocket)
			},
		},
	}
	tokFromFile := readLiveToken(d.liveSocket, unsandboxed.ID())
	if tokFromFile != d.liveToken(unsandboxed.ID()) {
		t.Fatalf("readLiveToken = %q, want %q", tokFromFile, d.liveToken(unsandboxed.ID()))
	}
	liveBody, _ := json.Marshal(livePost{Session: unsandboxed.ID(), Token: tokFromFile, Step: "1:0", End: true})
	resp, err := liveClient.Post("http://mako/live", "application/json", bytes.NewReader(liveBody))
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("live POST with token from file = %v, %v", resp, err)
	}
	resp.Body.Close()

	// Verify sandboxSpec grants Readable ONLY for its own token files, never another session's.
	spec, err := d.sandboxSpec("boxed-1", "claude", agentspec.SandboxWorkspace, []string{project}, "")
	if err != nil {
		t.Fatal(err)
	}
	ownAgentTok, otherAgentTok := agentTokenFile(run, "boxed-1"), agentTokenFile(run, unsandboxed.ID())
	ownLiveTok, otherLiveTok := liveTokenFile(run, "boxed-1"), liveTokenFile(run, unsandboxed.ID())
	if !slices.Contains(spec.Readable, ownAgentTok) || slices.Contains(spec.Readable, otherAgentTok) || slices.Contains(spec.Readable, filepath.Join(run, agentTokenDir)) {
		t.Fatalf("Readable agent tokens = %q, want only %s", spec.Readable, ownAgentTok)
	}
	if !slices.Contains(spec.Readable, ownLiveTok) || slices.Contains(spec.Readable, otherLiveTok) || slices.Contains(spec.Readable, filepath.Join(run, liveTokenDir)) {
		t.Fatalf("Readable live tokens = %q, want only %s", spec.Readable, ownLiveTok)
	}

	// Live macOS Seatbelt enforcement: sandboxed session can read its own MCP/live
	// token files and CANNOT read the unsandboxed session's token files.
	if sandbox.Supported() == nil && exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run() == nil {
		boxed, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: project})
		if err != nil {
			t.Fatal(err)
		}
		boxedSpec, err := d.sandboxSpec(boxed.ID(), "claude", agentspec.SandboxWorkspace, []string{project}, "")
		if err != nil {
			t.Fatal(err)
		}
		boxedSpec.Temp = t.TempDir()
		readBoxed := func(path string) error {
			argv, err := sandbox.Command(*boxedSpec, []string{"/bin/cat", path})
			if err != nil {
				t.Fatal(err)
			}
			return exec.Command(argv[0], argv[1:]...).Run()
		}
		if err := readBoxed(agentTokenFile(run, boxed.ID())); err != nil {
			t.Errorf("sandboxed session cannot read its own agent token file: %v", err)
		}
		if err := readBoxed(liveTokenFile(run, boxed.ID())); err != nil {
			t.Errorf("sandboxed session cannot read its own live token file: %v", err)
		}
		if err := readBoxed(otherAgentTok); err == nil {
			t.Error("sandboxed session read another session's agent token file")
		}
		if err := readBoxed(otherLiveTok); err == nil {
			t.Error("sandboxed session read another session's live token file")
		}
		if err := readBoxed(filepath.Join(run, "mcp-"+unsandboxed.ID()+".json")); err == nil {
			t.Error("sandboxed session read another session's mcp-<id>.json")
		}
		// Run mako-msg (agent-msg) inside the live Seatbelt profile: succeeds
		// for boxed's own session ID via its 0600 token file, and fails when
		// spoofing the unsandboxed session ID.
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		runBoxedMsg := func(sessID string) ([]byte, error) {
			argv, err := sandbox.Command(*boxedSpec, []string{exe, "-test.run=^TestSandboxedAgentMsgProcess$", "--", d.projectAgents.cliSocket, "list"})
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(argv[0], argv[1:]...)
			env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
				return strings.HasPrefix(kv, "MAKO_SESSION=") ||
					strings.HasPrefix(kv, "AGENT_MAKO_SESSION=") ||
					strings.HasPrefix(kv, "TMPDIR=") ||
					strings.HasPrefix(kv, agentMCPTokenEnv+"=")
			})
			cmd.Env = append(env, "MAKO_TEST_AGENT_MSG=1", "TMPDIR="+boxedSpec.Temp, "AGENT_MAKO_SESSION="+sessID, "MAKO_SESSION="+sessID)
			return cmd.CombinedOutput()
		}
		if out, err := runBoxedMsg(boxed.ID()); err != nil || !strings.Contains(string(out), `"ok": true`) {
			t.Errorf("sandboxed session could not run mako-msg for itself: %v\n%s", err, out)
		}
		if out, err := runBoxedMsg(unsandboxed.ID()); err == nil {
			t.Errorf("sandboxed session ran mako-msg as another session:\n%s", out)
		}
	}

	// closeSession must clean up the closed session's token files.
	if err := d.closeSession(unsandboxed.ID()); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{agentTokenFile(run, unsandboxed.ID()), liveTokenFile(run, unsandboxed.ID()), hookTokenFile(run, unsandboxed.ID())} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("closeSession left token file %s behind (err=%v)", gone, err)
		}
	}

	// bindTokenDir / bindLiveTokenDir preserve existing token files, while
	// selective gcTokenDir keeps only referenced sessions.
	if err := d.giveLiveToken("keep-me"); err != nil {
		t.Fatal(err)
	}
	if err := d.giveLiveToken("drop-me"); err != nil {
		t.Fatal(err)
	}
	if err := d.bindLiveTokenDir(run); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(liveTokenFile(run, "keep-me")); err != nil {
		t.Errorf("bindLiveTokenDir wiped existing token file: %v", err)
	}
	if err := gcTokenDir(run, liveTokenDir, map[string]bool{"keep-me": true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(liveTokenFile(run, "keep-me")); err != nil {
		t.Errorf("gcTokenDir removed kept session token: %v", err)
	}
	if _, err := os.Stat(liveTokenFile(run, "drop-me")); !os.IsNotExist(err) {
		t.Errorf("gcTokenDir left stale session token behind (err=%v)", err)
	}

	// Opening listeners after GC must preserve credentials of survivors.
	if err := writeTokenFile(agentTokenFile(run, "keep-me"), "existing"); err != nil {
		t.Fatal(err)
	}
	if err := d.listenAgentMCP(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	d.listenLive(t.Context(), run)
	if _, err := os.Stat(agentTokenFile(run, "keep-me")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(liveTokenFile(run, "keep-me")); err != nil {
		t.Error(err)
	}
}

func TestCodexSandboxSocketLivesOutsideRunDir(t *testing.T) {
	makoHome := t.TempDir()
	t.Setenv("MAKO_HOME", makoHome)
	d := New(&config.Config{NodeID: "node"}, slog.New(slog.DiscardHandler))
	run, err := d.runDir()
	if err != nil {
		t.Fatal(err)
	}
	// Short temp dir -> socket placed inside box.Temp, not in run/, no Writable entry needed.
	shortTemp, err := os.MkdirTemp("", "sbx-cx-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortTemp) })
	box := &sandbox.Spec{Roots: []string{t.TempDir()}, Temp: shortTemp}
	cleanup, err := d.withCodexSocket(box)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	sock := codexbridge.SandboxSockForSpec(box)
	if !pathscope.Within(sock, shortTemp) || pathscope.Within(sock, run) {
		t.Fatalf("short temp codex socket = %q, want inside %q and outside %q", sock, shortTemp, run)
	}
	if len(box.Writable) != 0 {
		t.Fatalf("expected no extra Writable entry when socket fits in Temp, got %q", box.Writable)
	}

	// Long temp dir -> socket placed in dedicated 0700 /tmp dir (never run/), cleaned up on close.
	longTemp := filepath.Join(t.TempDir(), strings.Repeat("a", 90))
	if err := os.MkdirAll(longTemp, 0o700); err != nil {
		t.Fatal(err)
	}
	longBox := &sandbox.Spec{Roots: []string{t.TempDir()}, Temp: longTemp}
	cleanupLong, err := d.withCodexSocket(longBox)
	if err != nil {
		t.Fatal(err)
	}
	longSock := codexbridge.SandboxSockForSpec(longBox)
	if len(longSock) > 96 || pathscope.Within(longSock, run) {
		t.Fatalf("long temp codex socket = %q (len %d), run=%q", longSock, len(longSock), run)
	}
	if !slices.Contains(longBox.Writable, longSock) || !slices.Contains(longBox.Sockets, longSock) {
		t.Fatalf("long temp codex socket missing from Writable/Sockets: %q / %q", longBox.Writable, longBox.Sockets)
	}
	cleanupLong()
	if _, err := os.Stat(filepath.Dir(longSock)); !os.IsNotExist(err) {
		t.Fatalf("cleanupLong did not remove private socket dir %s", filepath.Dir(longSock))
	}
}

func TestSandboxedSessionCannotExfiltrateHiddenFileViaSymlinkedTranscriptReadAgent(t *testing.T) {
	home := t.TempDir()
	makoHome, err := os.MkdirTemp("", "mako-tr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(makoHome) })
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", makoHome)

	project := t.TempDir()
	binDir := t.TempDir()
	fakeClaude := filepath.Join(binDir, "claude")
	if err := os.WriteFile(fakeClaude, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{
		"claude": {Command: []string{fakeClaude}, Sandbox: agentspec.SandboxWorkspace},
	}}
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.dir, d.ctx, d.mcp, d.hookBinary = makoHome, t.Context(), nil, "/bin/makod"
	if err := d.loadSessions(d.dir); err != nil {
		t.Fatal(err)
	}
	if err := d.projectAgents.messages.load(d.dir); err != nil {
		t.Fatal(err)
	}
	run, err := d.runDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := d.listenAgentMCP(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.sessions.closeAll)

	// Hidden transcript outside the sandbox home (~/.mako/home/claude/...).
	convID := "bbbbbbbb-2222-4222-8222-222222222222"
	hiddenLog := filepath.Join(makoHome, "home", "claude", "projects", "p", convID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(hiddenLog), 0o700); err != nil {
		t.Fatal(err)
	}
	secretLine := fmt.Sprintf(
		`{"type":"user","sessionId":%q,"cwd":%q,"timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"HIDDEN_HOME_SECRET"}}`+"\n"+
			`{"type":"assistant","sessionId":%q,"cwd":%q,"timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"SECRET_ANSWER"}]}}`+"\n",
		convID, project, convID, project,
	)
	if err := os.WriteFile(hiddenLog, []byte(secretLine), 0o600); err != nil {
		t.Fatal(err)
	}

	// Start a sandboxed session (skip live launch if non-macOS; construct saved + peer directly).
	sandboxRoot := filepath.Join(makoHome, "sandbox", "claude")
	symlinkLog := filepath.Join(sandboxRoot, "projects", "p", convID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(symlinkLog), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hiddenLog, symlinkLog); err != nil {
		t.Fatal(err)
	}

	// Create a live sandboxed session (using open profile command so it works even where nested sandbox-exec is unavailable,
	// then mark it sandboxed in d.saved + bind the symlinked transcript path).
	cfg.Agents["claude"] = agentspec.Agent{Command: []string{fakeClaude}}
	d.updateConfig(func(c *config.Config) { c.Agents = cfg.Agents })
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	saved := mustTestRecord(t, d, s.ID())
	saved.Def.Sandbox = agentspec.SandboxWorkspace
	saved.Conv.TranscriptPath = symlinkLog
	saved.Conv.ConversationID = convID
	seedTestRecord(t, d, *saved)
	if rp, ok := d.storeSessions().RunPersist(s.ID()); ok {
		rp.Launch.Sandbox = agentspec.SandboxWorkspace
		d.storeSessions().ReattachRun(s.ID(), rp, s)
	}
	s.SetConversation(convID, symlinkLog)

	// reportConversation must reject the symlinked transcript path.
	if err := d.reportConversation(s, 1, agent.Event{SessionID: convID, Transcript: symlinkLog}); err == nil {
		t.Fatal("reportConversation accepted a symlinked transcript escaping SandboxBase")
	}

	// read_agent (readProjectAgent) must NOT exfiltrate the hidden ~/.mako/home file.
	peer := d.projectAgents.peer(s.ID())
	if peer == nil {
		t.Fatal("missing agent peer")
	}
	res, err := d.readProjectAgent(t.Context(), peer, readAgentArgs{SessionID: s.ID()})
	if err != nil {
		t.Fatalf("readProjectAgent returned unexpected error: %v", err)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "HIDDEN_HOME_SECRET") || strings.Contains(string(raw), "SECRET_ANSWER") {
		t.Fatalf("read_agent exfiltrated hidden file via symlinked transcript: %s", raw)
	}
	if len(res.Turns) != 0 || res.ChatUnavailable == "" {
		t.Fatalf("expected ChatUnavailable and 0 turns for symlinked transcript, got %+v", res)
	}
}

func TestSandboxedSpawnAgentCannotWidenWorkspaceRoots(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	home := t.TempDir()
	makoHome, err := os.MkdirTemp("", "mako-spw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(makoHome) })
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", makoHome)

	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	wt := filepath.Join(base, "wt")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	runGit("remote", "add", "origin", "https://example.com/org/repo.git")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.txt")
	runGit("commit", "-m", "init")
	runGit("worktree", "add", "-b", "feat", wt)

	wtSub := filepath.Join(wt, "sub")
	repoSub := filepath.Join(repo, "sub")
	for _, dir := range []string{wtSub, repoSub} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Symlink inside wt pointing back to the main repo.
	wtEscape := filepath.Join(wt, "escape")
	if err := os.Symlink(repo, wtEscape); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	fakeClaude := filepath.Join(binDir, "claude")
	if err := os.WriteFile(fakeClaude, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{
		"claude": {Command: []string{fakeClaude}},
	}}
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.dir, d.ctx, d.mcp, d.hookBinary = makoHome, t.Context(), nil, "/bin/makod"
	if err := d.loadSessions(d.dir); err != nil {
		t.Fatal(err)
	}
	if err := d.projectAgents.messages.load(d.dir); err != nil {
		t.Fatal(err)
	}
	run, err := d.runDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := d.listenAgentMCP(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.sessions.closeAll)

	// 1. Sandboxed caller in a worktree cannot widen spawn_agent(folder=...) to the main repo or via symlink.
	wtSess, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:    "claude",
		Project:  wt,
		Worktree: &protocol.Worktree{Repo: repo, Path: wt, Branch: "feat"},
	})
	if err != nil {
		t.Fatal(err)
	}
	wtSaved := mustTestRecord(t, d, wtSess.ID())
	wtSaved.Def.Sandbox = agentspec.SandboxWorkspace
	seedTestRecord(t, d, *wtSaved)
	if rp, ok := d.storeSessions().RunPersist(wtSess.ID()); ok {
		rp.Launch.Sandbox = agentspec.SandboxWorkspace
		d.storeSessions().ReattachRun(wtSess.ID(), rp, wtSess)
	}

	wtPeer := d.projectAgents.peer(wtSess.ID())
	if _, err := d.spawnProjectAgent(t.Context(), wtPeer, spawnAgentArgs{Prompt: "escape to repo", Folder: repo}); err == nil || !strings.Contains(err.Error(), "workspace roots") {
		t.Fatalf("sandboxed worktree caller widened spawn_agent to main repo: err=%v", err)
	}
	if _, err := d.spawnProjectAgent(t.Context(), wtPeer, spawnAgentArgs{Prompt: "escape via symlink", Folder: wtEscape}); err == nil || !strings.Contains(err.Error(), "workspace roots") {
		t.Fatalf("sandboxed worktree caller widened spawn_agent via symlink: err=%v", err)
	}

	// 2. Sandboxed caller in a subfolder (/repo/sub) cannot widen spawn_agent(folder=...) to parent /repo.
	subSess, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: repoSub})
	if err != nil {
		t.Fatal(err)
	}
	subSaved := mustTestRecord(t, d, subSess.ID())
	subSaved.Def.Sandbox = agentspec.SandboxWorkspace
	seedTestRecord(t, d, *subSaved)
	if rp, ok := d.storeSessions().RunPersist(subSess.ID()); ok {
		rp.Launch.Sandbox = agentspec.SandboxWorkspace
		d.storeSessions().ReattachRun(subSess.ID(), rp, subSess)
	}

	subPeer := d.projectAgents.peer(subSess.ID())
	if _, err := d.spawnProjectAgent(t.Context(), subPeer, spawnAgentArgs{Prompt: "widen to parent", Folder: repo}); err == nil || !strings.Contains(err.Error(), "workspace roots") {
		t.Fatalf("sandboxed subfolder caller widened spawn_agent to parent repo: err=%v", err)
	}

	// 3. Narrowing within the worktree (wt/sub) passes the folder check (on darwin with sandbox-exec it also spawns).
	if sandbox.Supported() == nil && exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run() == nil {
		child, err := d.spawnProjectAgent(t.Context(), wtPeer, spawnAgentArgs{Prompt: "work inside sub", Folder: wtSub})
		if err != nil {
			t.Fatalf("sandboxed worktree caller failed to spawn inside its own subfolder: %v", err)
		}
		if child.Folder != wtSub {
			t.Fatalf("child folder = %q, want %q", child.Folder, wtSub)
		}
	}
}

func TestSandboxedAgySkipsEnsureSidecarAndRunDirUsesConfigDir(t *testing.T) {
	// The default configuration directory, as only its daemon names itself
	// to agy's sidecar supervisor.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MAKO_HOME", "")
	makoHome, err := makoenv.DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	d := New(&config.Config{NodeID: "node"}, slog.New(slog.DiscardHandler))
	d.ctx, d.mcp, d.hookBinary = t.Context(), nil, "/bin/makod"
	// d.dir is intentionally left empty; d.runDir() must fall back to d.configDir() (MAKO_HOME).
	run, err := d.runDir()
	if err != nil {
		t.Fatalf("runDir with empty d.dir: %v", err)
	}
	wantRun, err := config.RunDir(makoHome)
	if err != nil {
		t.Fatal(err)
	}
	if run != wantRun {
		t.Fatalf("runDir = %q, want %q", run, wantRun)
	}
	if err := d.listenAgentMCP(t.Context(), run); err != nil {
		t.Fatal(err)
	}

	// Sandboxed agy must skip agy.EnsureSidecar (no sidecar manifest written in its home).
	boxedHome := filepath.Join(makoHome, "sandbox", "agy")
	if err := os.MkdirAll(boxedHome, 0o700); err != nil {
		t.Fatal(err)
	}
	boxedLaunch := &agentspec.Launch{
		Command: []string{"agy"}, Env: map[string]string{"HOME": boxedHome},
		Sandbox: agentspec.SandboxWorkspace,
	}
	cleanupBoxed, err := d.withContextServers(t.Context(), boxedLaunch, "agy-boxed", "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupBoxed()
	manifest := filepath.Join(boxedHome, ".gemini", "config", "sidecars", "mako-bridge", "sidecar.json")
	if _, err := os.Stat(manifest); err == nil {
		t.Fatalf("sandboxed agy wrote sidecar manifest %s", manifest)
	}

	// Unsandboxed agy still writes the sidecar manifest.
	openHome := t.TempDir()
	openLaunch := &agentspec.Launch{
		Command: []string{"agy"}, Env: map[string]string{"HOME": openHome},
	}
	cleanupOpen, err := d.withContextServers(t.Context(), openLaunch, "agy-open", "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupOpen()
	openManifest := filepath.Join(openHome, ".gemini", "config", "sidecars", "mako-bridge", "sidecar.json")
	if _, err := os.Stat(openManifest); err != nil {
		t.Fatalf("unsandboxed agy did not write sidecar manifest %s: %v", openManifest, err)
	}
}

// agy's sidecar manifest is one for the user's HOME: a daemon of another
// configuration directory (a test's, a second instance's) leaves it alone,
// as it would name a daemon gone with that directory, ever after. The
// default one points a manifest left by another release at itself.
func TestTheSidecarManifestNamesOnlyTheDefaultDaemon(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	manifest := filepath.Join(home, ".gemini", "config", "sidecars", "mako-bridge", "sidecar.json")
	stale := []string{"agy-sidecar", "/var/folders/T/mako-501-gone/agent-cli.sock"}
	if err := agy.EnsureSidecar(nil, "/old/makod", stale); err != nil {
		t.Fatal(err)
	}
	args := func() []string {
		t.Helper()
		body, err := os.ReadFile(manifest)
		if err != nil {
			t.Fatal(err)
		}
		var m struct {
			Args []string `json:"args"`
		}
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatal(err)
		}
		return m.Args
	}
	start := func(dir string) *Daemon {
		t.Helper()
		d := New(&config.Config{NodeID: "node"}, slog.New(slog.DiscardHandler))
		d.ctx, d.mcp, d.hookBinary, d.dir = t.Context(), nil, "/run/cores/bin/mako-core", dir
		run, err := config.RunDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.listenAgentMCP(t.Context(), run); err != nil {
			t.Fatal(err)
		}
		d.refreshSidecars()
		return d
	}

	other := start(t.TempDir())
	cleanup, err := other.withContextServers(t.Context(), &agentspec.Launch{Command: []string{"agy"}, Env: map[string]string{"HOME": home}}, "agy-other", "")
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if got := args(); !slices.Equal(got, stale) {
		t.Fatalf("a daemon under MAKO_HOME rewrote the manifest: %q", got)
	}

	t.Setenv("MAKO_HOME", "")
	def, err := makoenv.DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	start(def)
	if got, want := args(), []string{agySidecarArg, def}; !slices.Equal(got, want) {
		t.Fatalf("manifest args after the default daemon started = %q, want %q", got, want)
	}
}

// Cross-PR sandbox guards (#8 × #18 and #21 × #18):
//  1. A sandboxed session cannot ask spawn_agent to create a new git worktree
//     (worktree=true or branch=...).
//  2. Sandboxed sessions skip unsandboxed daemon lifecycle hooks (both global
//     hooks.json and trusted .mako/hooks.toml) across all lifecycle events.
//  3. Removing a worktree that belongs to (or belonged to before closeSession)
//     a sandboxed session does not run unsandboxed teardown_cmd, whereas an
//     unsandboxed session's worktree still runs trusted teardown_cmd.
func TestCrossPRSandboxGuardsWorktreeAndLifecycleHooks(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	home := t.TempDir()
	makoHome, err := os.MkdirTemp("", "mako-xpr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(makoHome) })
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", makoHome)

	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".mako"), 0o700); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	runGit("remote", "add", "origin", "https://example.com/org/repo.git")
	teardownMarker := filepath.Join(t.TempDir(), "teardown.log")
	wtToml := fmt.Sprintf("teardown_cmd = '''echo \"$MAKO_WORKTREE_BRANCH\" >> %s'''\n", teardownMarker)
	if err := os.WriteFile(filepath.Join(repo, ".mako", "worktree.toml"), []byte(wtToml), 0o600); err != nil {
		t.Fatal(err)
	}
	hookMarker := filepath.Join(t.TempDir(), "hooks.log")
	repoHooksToml := fmt.Sprintf("[[hook]]\nevent = \"on_session_start\"\ncommand = '''echo \"repo:$AGENT_MAKO_EVENT:$AGENT_MAKO_SESSION\" >> %s'''\n[[hook]]\nevent = \"on_turn_done\"\ncommand = '''echo \"repo:$AGENT_MAKO_EVENT:$AGENT_MAKO_SESSION\" >> %s'''\n[[hook]]\nevent = \"on_session_end\"\ncommand = '''echo \"repo:$AGENT_MAKO_EVENT:$AGENT_MAKO_SESSION\" >> %s'''\n", hookMarker, hookMarker, hookMarker)
	if err := os.WriteFile(filepath.Join(repo, ".mako", "hooks.toml"), []byte(repoHooksToml), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "-A")
	runGit("commit", "-m", "init")

	binDir := t.TempDir()
	fakeClaude := filepath.Join(binDir, "claude")
	if err := os.WriteFile(fakeClaude, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Its sessions start sandboxed, as the agent's configuration says, on
	// any unix system this file builds for, whether or not it has a
	// sandbox: confined by nothing, but with all else the daemon does for a
	// sandboxed session from its start.
	cfg := &config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{
		"claude": {Command: []string{fakeClaude}, Sandbox: agentspec.SandboxWorkspace},
	}}
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.dir, d.ctx, d.mcp, d.hookBinary = makoHome, t.Context(), nil, "/bin/makod"
	d.confinement = unconfinedSandbox{}
	d.repoTrust = repotrust.Open(d.dir)
	if err := d.loadSessions(d.dir); err != nil {
		t.Fatal(err)
	}
	if err := d.projectAgents.messages.load(d.dir); err != nil {
		t.Fatal(err)
	}
	run, err := d.runDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := d.listenAgentMCP(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.sessions.closeAll)

	// Trust both .mako/worktree.toml and .mako/hooks.toml, and install global hooks.json.
	if _, err := d.repoTrust.Trust(repo, gitops.WorktreeConfigFile, repotrust.Hash([]byte(wtToml))); err != nil {
		t.Fatal(err)
	}
	if _, err := d.repoTrust.Trust(repo, lifecycle.ProjectFile, repotrust.Hash([]byte(repoHooksToml))); err != nil {
		t.Fatal(err)
	}
	globalHooks := []lifecycle.Hook{
		{Event: lifecycle.SessionStart, Command: `echo "global:$AGENT_MAKO_EVENT:$AGENT_MAKO_SESSION" >> ` + sh(hookMarker)},
		{Event: lifecycle.TurnDone, Command: `echo "global:$AGENT_MAKO_EVENT:$AGENT_MAKO_SESSION" >> ` + sh(hookMarker)},
		{Event: lifecycle.SessionEnd, Command: `echo "global:$AGENT_MAKO_EVENT:$AGENT_MAKO_SESSION" >> ` + sh(hookMarker)},
	}
	writeHooks(t, d.dir, globalHooks...)

	// Create two worktrees: one for a sandboxed session, one for an unsandboxed session.
	boxedWT, err := gitops.AddWorktree(t.Context(), repo, gitops.NewWorktree{Branch: "feat/boxed", Start: "main"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(boxedWT.Path)) })
	openWT, err := gitops.AddWorktree(t.Context(), repo, gitops.NewWorktree{Branch: "feat/open", Start: "main"})
	if err != nil {
		t.Fatal(err)
	}

	boxedSess, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent:    "claude",
		Project:  boxedWT.Path,
		Worktree: &protocol.Worktree{Repo: boxedWT.Repo, Path: boxedWT.Path, Branch: boxedWT.Branch, Base: "main"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !d.sandboxed(boxedSess.ID()) {
		t.Fatal("boxed session did not start sandboxed")
	}

	// 1. Sandboxed spawn_agent(worktree=true) and spawn_agent(branch=...) are refused.
	boxedPeer := d.projectAgents.peer(boxedSess.ID())
	if boxedPeer == nil {
		t.Fatal("missing boxed peer")
	}
	if _, err := d.spawnProjectAgent(t.Context(), boxedPeer, spawnAgentArgs{Prompt: "escape via wt", Worktree: true}); !errors.Is(err, errSandboxWorktree) {
		t.Fatalf("spawn_agent(worktree=true) err = %v, want %v", err, errSandboxWorktree)
	}
	if _, err := d.spawnProjectAgent(t.Context(), boxedPeer, spawnAgentArgs{Prompt: "escape via branch", Branch: "feat/escape"}); !errors.Is(err, errSandboxWorktree) {
		t.Fatalf("spawn_agent(branch=...) err = %v, want %v", err, errSandboxWorktree)
	}

	// 2. Sandboxed session skips all unsandboxed lifecycle hooks: neither its
	// start queued any (hookMarker is kept from then on, so a hook that ran
	// for it at open fails the check below) nor do they run when fired.
	d.sessionStartHooks(boxedSess)
	d.turnDoneHooks(boxedSess)
	d.sessionEndHooks(boxedSess)
	d.runLifecycle(t.Context(), lifecycle.Event{Name: lifecycle.TurnDone, SessionID: boxedSess.ID(), Agent: "claude", Project: boxedWT.Path})
	d.hookRuns.closeAndWait()
	if data, err := os.ReadFile(hookMarker); err == nil && strings.Contains(string(data), boxedSess.ID()) {
		t.Fatalf("sandboxed session executed lifecycle hooks:\n%s", data)
	}

	// 3. Removing the sandboxed session's worktree (even after closeSession!)
	// must NOT execute unsandboxed teardown_cmd.
	if err := d.closeSession(boxedSess.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.removeWorktreeLocal(t.Context(), &protocol.GitRun{
		Root:     boxedWT.Repo,
		Op:       protocol.GitOpRemoveWT,
		Worktree: &protocol.Worktree{Repo: boxedWT.Repo, Path: boxedWT.Path, Branch: boxedWT.Branch, Base: "main"},
		Force:    true,
	}); err != nil {
		t.Fatalf("removeWorktreeLocal(boxed): %v", err)
	}
	if data, err := os.ReadFile(teardownMarker); err == nil && strings.Contains(string(data), "feat/boxed") {
		t.Fatalf("teardown_cmd ran for sandboxed worktree:\n%s", data)
	}

	// 3b. A sandboxed session started in a subdirectory of a worktree (with no
	// Worktree field) and closed via closeSession must also suppress teardown_cmd
	// when the parent worktree is later removed, and prune its tracked entry.
	subWT, err := gitops.AddWorktree(t.Context(), repo, gitops.NewWorktree{Branch: "feat/boxed-sub", Start: "main"})
	if err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(subWT.Path, "sub")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	subSess, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: subDir})
	if err != nil {
		t.Fatal(err)
	}
	if !d.sandboxed(subSess.ID()) {
		t.Fatal("boxed-sub session did not start sandboxed")
	}
	if err := d.closeSession(subSess.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.removeWorktreeLocal(t.Context(), &protocol.GitRun{
		Root:     subWT.Repo,
		Op:       protocol.GitOpRemoveWT,
		Worktree: &protocol.Worktree{Repo: subWT.Repo, Path: subWT.Path, Branch: subWT.Branch, Base: "main"},
		Force:    true,
	}); err != nil {
		t.Fatalf("removeWorktreeLocal(boxed-sub): %v", err)
	}
	if data, err := os.ReadFile(teardownMarker); err == nil && strings.Contains(string(data), "feat/boxed-sub") {
		t.Fatalf("teardown_cmd ran for worktree with closed sandboxed subdir session:\n%s", data)
	}
	d.auxMu.Lock()
	leftTracked := len(d.sandboxedWorktrees)
	d.auxMu.Unlock()
	if leftTracked != 0 {
		t.Fatalf("sandboxedWorktrees not pruned after removals: %d left", leftTracked)
	}

	// Control: removing an unsandboxed worktree still runs trusted teardown_cmd.
	if _, err := d.removeWorktreeLocal(t.Context(), &protocol.GitRun{
		Root:     openWT.Repo,
		Op:       protocol.GitOpRemoveWT,
		Worktree: &protocol.Worktree{Repo: openWT.Repo, Path: openWT.Path, Branch: openWT.Branch, Base: "main"},
		Force:    true,
	}); err != nil {
		t.Fatalf("removeWorktreeLocal(open): %v", err)
	}
	if data, err := os.ReadFile(teardownMarker); err != nil || !strings.Contains(string(data), "feat/open") {
		t.Fatalf("trusted teardown_cmd did not run for unsandboxed worktree: err=%v data=%q", err, data)
	}
}

func TestSandboxSpecAllowsHookBinaryInsideMakoDir(t *testing.T) {
	makoHome := t.TempDir()
	t.Setenv("MAKO_HOME", makoHome)
	binDir := filepath.Join(makoHome, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hookBin := filepath.Join(binDir, "makod")
	if err := os.WriteFile(hookBin, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	d := New(&config.Config{NodeID: "node"}, slog.New(slog.DiscardHandler))
	d.dir = makoHome
	d.hookBinary = hookBin

	spec, err := d.sandboxSpec("sess-1", "claude", agentspec.SandboxWorkspace, []string{t.TempDir()}, "")
	if err != nil {
		t.Fatalf("sandboxSpec: %v", err)
	}
	if !slices.Contains(spec.Readable, filepath.Clean(hookBin)) {
		t.Fatalf("expected hookBinary %q in spec.Readable=%v", hookBin, spec.Readable)
	}
}

func TestSandboxSpecHidesCoresAndAllowsCoresBin(t *testing.T) {
	key, err := corewire.FileKey("s1", "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("short run dir", func(t *testing.T) {
		makoHome, err := os.MkdirTemp("/tmp", "mako-ss-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(makoHome) })
		t.Setenv("HOME", t.TempDir())
		t.Setenv("MAKO_HOME", makoHome)

		d := New(&config.Config{NodeID: "node"}, slog.New(slog.DiscardHandler))
		d.dir = makoHome
		run, err := config.RunDir(makoHome)
		if err != nil {
			t.Fatal(err)
		}
		coresDir := filepath.Join(run, "cores")
		binDir := filepath.Join(coresDir, "bin")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if got := makoenv.CoreSocketDir(run); got != coresDir {
			t.Fatalf("expected non-fallback CoreSocketDir %q, got %q", coresDir, got)
		}
		metaPath := filepath.Join(coresDir, key+".json")
		sockPath := filepath.Join(makoenv.CoreSocketDir(run), key+".sock")
		if err := os.WriteFile(metaPath, []byte(`{"token":"secret"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sockPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		spec, err := d.sandboxSpec("s1", "claude", agentspec.SandboxWorkspace, []string{t.TempDir()}, "")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(spec.Hidden, coresDir) {
			t.Errorf("Hidden lacks %s: %q", coresDir, spec.Hidden)
		}
		if !slices.Contains(spec.Readable, binDir) {
			t.Errorf("Readable lacks %s: %q", binDir, spec.Readable)
		}
		for _, forbidden := range []string{coresDir, metaPath, sockPath} {
			if slices.Contains(spec.Readable, forbidden) {
				t.Errorf("Readable unexpectedly contains %s: %q", forbidden, spec.Readable)
			}
		}
		if slices.Contains(spec.Sockets, sockPath) {
			t.Errorf("Sockets unexpectedly contains %s: %q", sockPath, spec.Sockets)
		}
		if !slices.Contains(spec.ReadOnly, run) {
			t.Errorf("ReadOnly lacks %s: %q", run, spec.ReadOnly)
		}
	})

	t.Run("long path triggers fallback CoreSocketDir", func(t *testing.T) {
		base, err := os.MkdirTemp("/tmp", "mako-sbx-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(base) })
		// Pad makoHome so len(filepath.Join(makoHome, "run")) <= 89 (RunDir stays
		// inside makoHome) while len(filepath.Join(run, "cores", "<32hex>.sock")) > 96
		// (CoreSocketDir falls back to /tmp/mako-c-...).
		padLen := max(1, 68-len(base)-1)
		makoHome := filepath.Join(base, strings.Repeat("x", padLen))
		if err := os.MkdirAll(makoHome, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", t.TempDir())
		t.Setenv("MAKO_HOME", makoHome)

		d := New(&config.Config{NodeID: "node"}, slog.New(slog.DiscardHandler))
		d.dir = makoHome
		run, err := config.RunDir(makoHome)
		if err != nil {
			t.Fatal(err)
		}
		if run != filepath.Join(makoHome, "run") {
			t.Fatalf("expected RunDir inside makoHome, got %q", run)
		}
		coreSockDir := makoenv.CoreSocketDir(run)
		if !strings.HasPrefix(coreSockDir, "/tmp/mako-c-") {
			t.Fatalf("expected fallback /tmp/mako-c-... CoreSocketDir, got %q", coreSockDir)
		}

		spec, err := d.sandboxSpec("s1", "claude", agentspec.SandboxWorkspace, []string{t.TempDir()}, "")
		if err != nil {
			t.Fatal(err)
		}
		coresDir := filepath.Join(run, "cores")
		binDir := filepath.Join(coresDir, "bin")
		if !slices.Contains(spec.Hidden, coresDir) {
			t.Errorf("Hidden lacks %s: %q", coresDir, spec.Hidden)
		}
		if !slices.Contains(spec.Hidden, coreSockDir) {
			t.Errorf("Hidden lacks fallback CoreSocketDir %s: %q", coreSockDir, spec.Hidden)
		}
		if !slices.Contains(spec.Readable, binDir) {
			t.Errorf("Readable lacks %s: %q", binDir, spec.Readable)
		}
		sockPath := filepath.Join(coreSockDir, key+".sock")
		metaPath := filepath.Join(coresDir, key+".json")
		for _, forbidden := range []string{coresDir, coreSockDir, metaPath, sockPath} {
			if slices.Contains(spec.Readable, forbidden) {
				t.Errorf("Readable unexpectedly contains %s: %q", forbidden, spec.Readable)
			}
		}
		if slices.Contains(spec.Sockets, sockPath) {
			t.Errorf("Sockets unexpectedly contains %s: %q", sockPath, spec.Sockets)
		}
	})
}

func TestSandboxedCoreProbeProcess(t *testing.T) {
	if os.Getenv("MAKO_TEST_CORE_PROBE") == "" {
		return
	}
	idx := slices.Index(os.Args, "--")
	if idx < 0 || idx+2 >= len(os.Args) {
		os.Exit(2)
	}
	op, target := os.Args[idx+1], os.Args[idx+2]
	switch op {
	case "read":
		if _, err := os.ReadFile(target); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "dial":
		c, err := net.DialTimeout("unix", target, time.Second)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		_ = c.Close()
	default:
		os.Exit(2)
	}
	os.Exit(0)
}

func TestSandboxedSubprocessCoreIsolationAndUpgrade(t *testing.T) {
	if err := sandbox.Supported(); err != nil {
		t.Skip(err)
	}
	if exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run() != nil {
		t.Skip("sandbox-exec cannot apply a profile here, as inside another sandbox")
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	key, err := corewire.FileKey("s1", "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}

	runCase := func(t *testing.T, makoHome string, expectFallback bool) {
		t.Helper()
		t.Setenv("HOME", t.TempDir())
		t.Setenv("MAKO_HOME", makoHome)

		d := New(&config.Config{NodeID: "node"}, slog.New(slog.DiscardHandler))
		d.dir = makoHome
		run, err := config.RunDir(makoHome)
		if err != nil {
			t.Fatal(err)
		}
		coresDir := filepath.Join(run, "cores")
		binDir := filepath.Join(coresDir, "bin")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		bin1 := filepath.Join(binDir, "mako-core-hash1")
		if err := os.WriteFile(bin1, []byte("#!/bin/sh\necho hash1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		metaPath := filepath.Join(coresDir, key+".json")
		if err := os.WriteFile(metaPath, []byte(`{"token":"core-secret"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		sockDir, err := makoenv.EnsureCoreSocketDir(run)
		if err != nil {
			t.Fatal(err)
		}
		if expectFallback {
			if !strings.HasPrefix(sockDir, "/tmp/mako-c-") {
				t.Fatalf("expected fallback CoreSocketDir, got %q", sockDir)
			}
			t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		} else if sockDir != coresDir {
			t.Fatalf("expected non-fallback CoreSocketDir %q, got %q", coresDir, sockDir)
		}
		sockPath := filepath.Join(sockDir, key+".sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}()

		// Capture sandbox.Spec BEFORE the daemon upgrades to hash2.
		project := t.TempDir()
		spec, err := d.sandboxSpec("s1", "claude", agentspec.SandboxWorkspace, []string{project}, "")
		if err != nil {
			t.Fatal(err)
		}
		spec.Temp = t.TempDir()

		// Simulate daemon upgrade staging mako-core-hash2 into run/cores/bin.
		bin2 := filepath.Join(binDir, "mako-core-hash2")
		if err := os.WriteFile(bin2, []byte("#!/bin/sh\necho upgraded-hash2\n"), 0o700); err != nil {
			t.Fatal(err)
		}

		// Control: unsandboxed access succeeds so test denials are meaningful.
		if _, err := os.ReadFile(metaPath); err != nil {
			t.Fatalf("unsandboxed ReadFile(%s): %v", metaPath, err)
		}
		if c, err := net.DialTimeout("unix", sockPath, time.Second); err != nil {
			t.Fatalf("unsandboxed Dial(%s): %v", sockPath, err)
		} else {
			_ = c.Close()
		}

		runProbe := func(op, target string) ([]byte, error) {
			argv, err := sandbox.Command(*spec, []string{exe, "-test.run=^TestSandboxedCoreProbeProcess$", "--", op, target})
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(argv[0], argv[1:]...)
			env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
				return strings.HasPrefix(kv, "TMPDIR=")
			})
			cmd.Env = append(env, "MAKO_TEST_CORE_PROBE=1", "TMPDIR="+spec.Temp)
			return cmd.CombinedOutput()
		}

		if out, err := runProbe("read", metaPath); err == nil {
			t.Errorf("sandboxed subprocess read hidden core metadata %s:\n%s", metaPath, out)
		}
		if out, err := runProbe("dial", sockPath); err == nil {
			t.Errorf("sandboxed subprocess connected to hidden core socket %s:\n%s", sockPath, out)
		}

		// Upgrade compatibility: existing sandboxed session can execute mako-core-hash2.
		execArgv, err := sandbox.Command(*spec, []string{bin2})
		if err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(execArgv[0], execArgv[1:]...).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "upgraded-hash2" {
			t.Errorf("sandboxed subprocess failed to execute %s: err=%v out=%q", bin2, err, out)
		}

		// run/cores/bin remains read-only inside the sandbox.
		writeArgv, err := sandbox.Command(*spec, []string{"/bin/sh", "-c", "echo pwn > " + sh(filepath.Join(binDir, "evil"))})
		if err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(writeArgv[0], writeArgv[1:]...).CombinedOutput(); err == nil {
			t.Errorf("sandboxed subprocess wrote inside read-only cores/bin:\n%s", out)
		}
	}

	t.Run("short run dir", func(t *testing.T) {
		makoHome, err := os.MkdirTemp("/tmp", "mako-ls-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(makoHome) })
		runCase(t, makoHome, false)
	})

	t.Run("fallback CoreSocketDir", func(t *testing.T) {
		base, err := os.MkdirTemp("/tmp", "mako-live-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(base) })
		padLen := max(1, 68-len(base)-1)
		makoHome := filepath.Join(base, strings.Repeat("x", padLen))
		if err := os.MkdirAll(makoHome, 0o700); err != nil {
			t.Fatal(err)
		}
		runCase(t, makoHome, true)
	})
}

// A session's sandbox is visible via startingSandbox before anything of it
// runs (without mutating d.saved): its agent, and what it starts, find it
// sandboxed from the moment it can call back, as it initializes. A start that
// fails clears startingSandbox and leaves no saved entry behind.
func TestASessionIsSavedSandboxedBeforeItsAgentRuns(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	project := t.TempDir()
	gated := agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		Command:  []string{os.Args[0]},
		Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v2"},
		ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
	}
	d, _ := newACPTestDaemon(t, map[string]agentspec.Agent{"gated": gated})
	d.confinement = unconfinedSandbox{} // sandboxed on any unix, confined or not
	seedTestRecord(t, d, sessionstore.Record{ID: "boxparent", Def: sessionstore.Definition{Sandbox: agentspec.SandboxWorkspace}})
	seedTestRecord(t, d, sessionstore.Record{ID: "openparent"})

	start := func(ctx context.Context, parent string, n int) (string, string, <-chan error) {
		ready, release := filepath.Join(project, "ready"+string(rune('0'+n))), filepath.Join(project, "release"+string(rune('0'+n)))
		req := &protocol.OpenSession{Agent: "gated", Project: project, Env: map[string]string{"MAKO_TEST_ACP_INIT_READY": ready, "MAKO_TEST_ACP_INIT_RELEASE": release}}
		id := newSessionID()
		done := make(chan error, 1)
		go func() {
			_, err := d.startSessionAs(ctx, id, req, parent)
			done <- err
		}()
		waitForWithin(t, 20*time.Second, "the agent to initialize", func() bool {
			_, err := os.Stat(ready)
			return err == nil
		})
		return id, release, done
	}

	// Sandboxed child: visible as sandboxed during init via Run.Launch without mutating Record.
	id, release, done := start(t.Context(), "boxparent", 1)
	if _, ok := d.sessions.get(id); !ok {
		t.Fatal("the session is not registered as its agent initializes")
	}
	if !d.sandboxed(id) {
		t.Fatal("the session is not seen sandboxed as its agent initializes")
	}
	if _, ok := d.savedRecord(id); ok {
		t.Fatal("coreless start speculatively committed a Record before CommitRun")
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("start: %v", err)
	}
	if !d.sandboxed(id) {
		t.Fatal("the session lost its sandbox after commit")
	}

	// Unsandboxed child: explicitly known as unsandboxed during init via Run.Launch.
	openID, openRelease, openDone := start(t.Context(), "openparent", 2)
	if d.sandboxed(openID) {
		t.Fatal("unsandboxed starting session was treated as sandboxed")
	}
	if err := os.WriteFile(openRelease, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-openDone; err != nil {
		t.Fatalf("unsandboxed start: %v", err)
	}

	// Cancelled start: leaves no Record and removes the active Run.
	ctx, cancel := context.WithCancel(t.Context())
	id, _, done = start(ctx, "boxparent", 3)
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a cancelled start succeeded")
	}
	if entry, ok := d.savedRecord(id); ok {
		t.Fatalf("a failed start left its committed record: %+v", entry)
	}
	if d.storeSessions().HasRun(id) {
		t.Fatal("a failed start leaked its active Run")
	}
}

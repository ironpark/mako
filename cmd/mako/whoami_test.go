package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
)

func TestWhoamiOfflineWithoutAutostart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	cfgJSON := `{"node_id":"offline-node-123456","name":"offline-box","p2p":{"disabled":true},"discovery":{"mdns":false,"tailscale":false}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(t.TempDir(), "my-repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"AGENT_MAKO_SESSION": "sess-offline-1",
		"AGENT_MAKO_PROJECT": workDir,
		"AGENT_MAKO_MODE":    "main",
	}

	var out, errBuf bytes.Buffer
	opts := whoamiOptions{
		cwd:    workDir,
		getenv: func(k string) string { return env[k] },
	}
	if err := whoamiCmd(context.Background(), opts, []string{"--json"}, &out, &errBuf); err != nil {
		t.Fatalf("whoamiCmd --json: %v", err)
	}

	var rep whoamiReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal JSON: %v\n%s", err, out.String())
	}
	if rep.ConnectionMode != "disconnected" {
		t.Errorf("connection_mode = %q, want disconnected", rep.ConnectionMode)
	}
	if rep.Daemon.Connected {
		t.Error("daemon.connected = true, want false")
	}
	if rep.Daemon.Status != "stopped" {
		t.Errorf("daemon.status = %q, want stopped", rep.Daemon.Status)
	}
	if rep.Node == nil || rep.Node.ID != "offline-node-123456" || rep.Node.Name != "offline-box" {
		t.Fatalf("node = %+v, want offline-box (offline-node-123456)", rep.Node)
	}
	if rep.Node.TargetSource != "config" {
		t.Errorf("node.target_source = %q, want config", rep.Node.TargetSource)
	}
	if rep.Session == nil || rep.Session.ID != "sess-offline-1" || rep.Session.Live {
		t.Fatalf("session = %+v, want non-live sess-offline-1", rep.Session)
	}
	if rep.Project.Path != workDir || rep.Project.Source != "env" {
		t.Errorf("project = %+v, want path %q via env", rep.Project, workDir)
	}

	// Verify text output renders without errors and includes key fields.
	out.Reset()
	if err := whoamiCmd(context.Background(), opts, nil, &out, &errBuf); err != nil {
		t.Fatalf("whoamiCmd text: %v", err)
	}
	text := out.String()
	for _, want := range []string{"disconnected", "offline-box", "sess-offline-1", workDir} {
		if !strings.Contains(text, want) {
			t.Errorf("text output missing %q:\n%s", want, text)
		}
	}
}

func startWhoamiTestDaemon(t *testing.T, home, nodeID, nodeName string) (*daemon.Daemon, string) {
	t.Helper()
	t.Setenv("MAKO_HOME", home)
	cfgJSON := `{"node_id":"` + nodeID + `","name":"` + nodeName + `","p2p":{"disabled":true},"discovery":{"mdns":false,"tailscale":false}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := daemon.New(cfg, log)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()

	sock, err := config.SocketPath(home)
	if err != nil {
		cancel()
		t.Fatalf("SocketPath: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, err := client.Dial(ctx, sock)
		if err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})
	return d, sock
}

func TestWhoamiConnectedLocalSessionAndRegisteredProject(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	_, sock := startWhoamiTestDaemon(t, home, "local-node-abcdef01", "studio-mac")

	projectRoot := filepath.Join(t.TempDir(), "alpha")
	subDir := filepath.Join(projectRoot, "pkg", "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := client.Dial(ctx, sock)
	if err != nil {
		t.Fatalf("client.Dial: %v", err)
	}
	defer c.Close()

	// Register the project in the daemon workspace.
	ws, err := c.Workspace(ctx)
	if err != nil {
		t.Fatalf("Workspace: %v", err)
	}
	plan, err := workspace.PlanProjectAdd(ws.GetState(), workspace.ProjectAddOptions{
		NodeID:               "local-node-abcdef01",
		Path:                 projectRoot,
		CustomName:           "alpha-proj",
		Remote:               "github.com/example/alpha",
		Owner:                "example",
		AllowEmptyLegacyNode: true,
		CleanPath:            cleanLocalPath,
	})
	if err != nil {
		t.Fatalf("PlanProjectAdd: %v", err)
	}
	projID := plan.ProjectID
	if _, err := c.SetWorkspace(ctx, &protocol.Workspace{State: plan.Delta}); err != nil {
		t.Fatalf("SetWorkspace: %v", err)
	}

	// Open a real shell session so whoami enriches live session details.
	sessInfo, err := c.Open(ctx, &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: projectRoot,
		Name:    "debug-shell",
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("Open shell session: %v", err)
	}
	t.Cleanup(func() {
		killCtx, killCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer killCancel()
		_ = c.Kill(killCtx, &protocol.CloseSession{SessionId: sessInfo.GetId()})
	})

	env := map[string]string{
		"AGENT_MAKO_SESSION": sessInfo.GetId(),
	}
	var out, errBuf bytes.Buffer
	opts := whoamiOptions{
		cwd:    subDir,
		getenv: func(k string) string { return env[k] },
	}
	if err := whoamiCmd(ctx, opts, []string{"--json"}, &out, &errBuf); err != nil {
		t.Fatalf("whoamiCmd --json: %v", err)
	}

	var rep whoamiReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal JSON: %v\n%s", err, out.String())
	}
	if rep.ConnectionMode != "local-socket" {
		t.Errorf("connection_mode = %q, want local-socket", rep.ConnectionMode)
	}
	if !rep.Daemon.Connected || rep.Daemon.Mode != "local-socket" || rep.Daemon.Status != "running" {
		t.Errorf("daemon = %+v, want connected running local-socket", rep.Daemon)
	}
	if rep.Node == nil || rep.Node.ID != "local-node-abcdef01" || rep.Node.Name != "studio-mac" || rep.Node.Remote {
		t.Errorf("node = %+v, want local studio-mac", rep.Node)
	}
	if rep.Session == nil || !rep.Session.Live || rep.Session.ID != sessInfo.GetId() || rep.Session.Name != "debug-shell" {
		t.Errorf("session = %+v, want live debug-shell (%s)", rep.Session, sessInfo.GetId())
	}
	if !rep.Project.Registered || rep.Project.ID != projID || rep.Project.Name != "alpha-proj" {
		t.Errorf("project = %+v, want registered alpha-proj (%s)", rep.Project, projID)
	}
	if rep.Project.Source != "session" {
		t.Errorf("project.source = %q, want session", rep.Project.Source)
	}

	// Verify subdirectory matching when no session env is set.
	out.Reset()
	optsNoSess := whoamiOptions{
		cwd:    subDir,
		getenv: func(string) string { return "" },
	}
	if err := whoamiCmd(ctx, optsNoSess, []string{"--json"}, &out, &errBuf); err != nil {
		t.Fatalf("whoamiCmd cwd subdir: %v", err)
	}
	var subRep whoamiReport
	if err := json.Unmarshal(out.Bytes(), &subRep); err != nil {
		t.Fatalf("unmarshal subdir JSON: %v", err)
	}
	if !subRep.Project.Registered || subRep.Project.ID != projID || subRep.Project.Source != "cwd" {
		t.Errorf("subdir project = %+v, want registered via cwd", subRep.Project)
	}

	// Verify external-socket mode when -daemon points to a socket outside MAKO_HOME.
	otherHome := t.TempDir()
	t.Setenv("MAKO_HOME", otherHome)
	out.Reset()
	optsExt := whoamiOptions{
		daemonAddr: sock,
		cwd:        subDir,
		getenv:     func(string) string { return "" },
	}
	if err := whoamiCmd(ctx, optsExt, []string{"--json"}, &out, &errBuf); err != nil {
		t.Fatalf("whoamiCmd external socket: %v", err)
	}
	var extRep whoamiReport
	if err := json.Unmarshal(out.Bytes(), &extRep); err != nil {
		t.Fatalf("unmarshal external JSON: %v", err)
	}
	if extRep.ConnectionMode != "external-socket" || extRep.Daemon.Mode != "external-socket" {
		t.Errorf("external connection_mode=%q daemon.mode=%q, want external-socket", extRep.ConnectionMode, extRep.Daemon.Mode)
	}
}

func TestWhoamiRemoteTargetClassificationAndResolution(t *testing.T) {
	local := &protocol.Node{Id: "aaaa1111local", Name: "macbook", Source: "self"}
	sshDaemon := &protocol.Node{
		Id:       "ssh:gpu-box",
		Name:     "gpu-box",
		Source:   "ssh",
		Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDaemon},
	}
	sshDirect := &protocol.Node{
		Id:       "ssh:tiny-vps",
		Name:     "tiny-vps",
		Source:   "ssh",
		Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDirect},
	}
	meshPeer := &protocol.Node{
		Id:     "bbbb2222peer",
		Name:   "linux-dev",
		Source: "tailscale",
		Hops:   1,
	}
	meshRelay := &protocol.Node{
		Id:     "bbbb3333relay",
		Name:   "lab-server",
		Source: "mesh",
		Hops:   2,
		Via:    "bbbb2222peer",
	}
	nodes := []*protocol.Node{local, sshDaemon, sshDirect, meshPeer, meshRelay}

	cases := []struct {
		name     string
		ref      string
		defSock  bool
		wantID   string
		wantMode string
	}{
		{name: "local default", ref: "", defSock: true, wantID: local.Id, wantMode: "local-socket"},
		{name: "local external", ref: "", defSock: false, wantID: local.Id, wantMode: "external-socket"},
		{name: "ssh daemon by name", ref: "gpu-box", defSock: true, wantID: sshDaemon.Id, wantMode: "ssh-daemon"},
		{name: "ssh direct by id", ref: "ssh:tiny-vps", defSock: true, wantID: sshDirect.Id, wantMode: "ssh-direct"},
		{name: "mesh peer by prefix", ref: "bbbb2222", defSock: true, wantID: meshPeer.Id, wantMode: "mesh"},
		{name: "mesh relay by name", ref: "lab-server", defSock: true, wantID: meshRelay.Id, wantMode: "mesh-relay"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target, _, err := resolveWhoamiTargetNode(local, nodes, tc.ref, nil, func(string) string { return "" })
			if err != nil {
				t.Fatalf("resolveWhoamiTargetNode(%q): %v", tc.ref, err)
			}
			if target.GetId() != tc.wantID {
				t.Errorf("target ID = %q, want %q", target.GetId(), tc.wantID)
			}
			mode := classifyWhoamiConnectionMode(tc.defSock, local, target)
			if mode != tc.wantMode {
				t.Errorf("connection_mode = %q, want %q", mode, tc.wantMode)
			}
		})
	}

	if _, _, err := resolveWhoamiTargetNode(local, nodes, "bbbb", nil, func(string) string { return "" }); err == nil {
		t.Error("expected error for ambiguous node prefix")
	}
	if _, _, err := resolveWhoamiTargetNode(local, nodes, "nonexistent", nil, func(string) string { return "" }); err == nil {
		t.Error("expected error for unknown node")
	}
}

func TestWhoamiPrecedenceAndValidation(t *testing.T) {
	id, src := envSessionContext(func(k string) string {
		if k == "MAKO_SESSION" {
			return "from-mako"
		}
		if k == "AGENT_MAKO_SESSION" {
			return "from-agent"
		}
		return ""
	})
	if id != "from-agent" || src != "AGENT_MAKO_SESSION" {
		t.Errorf("envSessionContext = (%q, %q), want (from-agent, AGENT_MAKO_SESSION)", id, src)
	}

	var p whoamiProject
	p.CWD = "/tmp/cwd"
	resolveWhoamiProjectPath(&p, "/tmp/flag", &whoamiSession{Project: "/tmp/sess"}, func(string) string { return "/tmp/env" }, false)
	if p.Source != "flag" || !strings.HasSuffix(p.Path, "/tmp/flag") {
		t.Errorf("flag precedence failed: %+v", p)
	}

	var out, errBuf bytes.Buffer
	if err := whoamiCmd(context.Background(), whoamiOptions{}, []string{"--help"}, &out, &errBuf); err != nil {
		t.Fatalf("whoamiCmd --help: %v", err)
	}
	if !strings.Contains(out.String(), "mako whoami") {
		t.Errorf("unexpected help output: %q", out.String())
	}
	if err := whoamiCmd(context.Background(), whoamiOptions{}, []string{"extra"}, &out, &errBuf); err == nil {
		t.Fatal("expected error for unexpected positional argument")
	}
	if !pathWithinRoot("/srv/app/pkg", "/srv/app", true) {
		t.Error("expected remote subdir to match remote root")
	}
	if pathWithinRoot("/srv/app2", "/srv/app", true) {
		t.Error("expected sibling remote path not to match remote root")
	}
}

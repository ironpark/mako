package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/internal/wire/workspace"
)

func shortTempSock(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "mkw-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "d.sock")
}

type mockWhoamiDaemon struct {
	local       *protocol.Node
	nodes       []*protocol.Node
	nodesErr    string
	sessions    []*protocol.SessionInfo
	sessionsErr string
	workspace   *protocol.Workspace
	wsErr       string
	hangGreet   bool
	hangRPC     bool
}

func startMockWhoamiDaemon(t *testing.T, m mockWhoamiDaemon) string {
	t.Helper()
	sock := shortTempSock(t)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen %s: %v", sock, err)
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	var closeOnce sync.Once
	stop := func() {
		closeOnce.Do(func() {
			close(done)
			_ = ln.Close()
		})
	}
	t.Cleanup(func() {
		stop()
		wg.Wait()
	})

	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				if m.hangGreet {
					<-done
					return
				}
				s := transport.NewStream(c)
				if _, err := protocol.ReadFrame(s); err != nil {
					return
				}
				local := m.local
				if local == nil {
					local = &protocol.Node{Id: "local-mock-1", Name: "mock-local"}
				}
				if err := s.Send(protocol.TypeWelcome, "", &protocol.Welcome{Node: local}); err != nil {
					return
				}
				for {
					env, err := protocol.ReadFrame(s)
					if err != nil {
						return
					}
					if m.hangRPC {
						<-done
						return
					}
					switch env.Type() {
					case protocol.TypeListNodes:
						if m.nodesErr != "" {
							_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: m.nodesErr})
						} else {
							_ = s.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{Nodes: m.nodes})
						}
					case protocol.TypeListSess:
						if m.sessionsErr != "" {
							_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: m.sessionsErr})
						} else {
							_ = s.Send(protocol.TypeSessions, env.GetId(), &protocol.Sessions{Sessions: m.sessions})
						}
					case protocol.TypeGetWorkspace:
						if m.wsErr != "" {
							_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: m.wsErr})
						} else {
							ws := m.workspace
							if ws == nil {
								ws = &protocol.Workspace{}
							}
							_ = s.Send(protocol.TypeWorkspace, env.GetId(), ws)
						}
					default:
						_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected request " + string(env.Type())})
					}
				}
			}(conn)
		}
	})
	return sock
}

func TestWhoamiEmptyMakoHomeZeroWriteSideEffects(t *testing.T) {
	workDir := t.TempDir()

	for _, tc := range []struct {
		name      string
		setupHome func(t *testing.T) (home string, existsBefore bool)
	}{
		{
			name: "nonexistent MAKO_HOME",
			setupHome: func(t *testing.T) (string, bool) {
				base, err := os.MkdirTemp("/tmp", "mh-")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(base) })
				return filepath.Join(base, "absent"), false
			},
		},
		{
			name: "empty existing MAKO_HOME (short)",
			setupHome: func(t *testing.T) (string, bool) {
				dir, err := os.MkdirTemp("/tmp", "me-")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(dir) })
				return dir, true
			},
		},
		{
			name: "empty existing MAKO_HOME (long fallback)",
			setupHome: func(t *testing.T) (string, bool) {
				dir := filepath.Join(t.TempDir(), strings.Repeat("x", 50), strings.Repeat("y", 50))
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				return dir, true
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, existsBefore := tc.setupHome(t)
			t.Setenv("MAKO_HOME", home)
			runDir, err := makoenv.RunDirPath(home)
			if err != nil {
				t.Fatalf("RunDirPath: %v", err)
			}

			opts := whoamiOptions{
				cwd:    workDir,
				getenv: func(string) string { return "" },
			}

			// Text mode.
			var out, errBuf bytes.Buffer
			if err := whoamiCmd(context.Background(), opts, nil, &out, &errBuf); err != nil {
				t.Fatalf("whoamiCmd text: %v", err)
			}
			// JSON mode.
			out.Reset()
			errBuf.Reset()
			if err := whoamiCmd(context.Background(), opts, []string{"--json"}, &out, &errBuf); err != nil {
				t.Fatalf("whoamiCmd --json: %v", err)
			}
			var rep whoamiReport
			if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
				t.Fatalf("unmarshal JSON: %v\n%s", err, out.String())
			}
			if rep.Daemon.Connected {
				t.Error("expected daemon.connected=false")
			}
			if rep.Node != nil {
				t.Errorf("expected nil node when config.json is absent, got %+v", rep.Node)
			}
			if rep.Project.Registered != nil {
				t.Errorf("expected nil project.registered offline, got %v", *rep.Project.Registered)
			}

			// Assert zero filesystem side effects under MAKO_HOME and runDir.
			if !existsBefore {
				if _, err := os.Stat(home); !os.IsNotExist(err) {
					t.Fatalf("nonexistent MAKO_HOME %q was created (err=%v)", home, err)
				}
			} else {
				entries, err := os.ReadDir(home)
				if err != nil {
					t.Fatalf("ReadDir(%q): %v", home, err)
				}
				if len(entries) != 0 {
					var names []string
					for _, e := range entries {
						names = append(names, e.Name())
					}
					t.Fatalf("whoami created entries in empty MAKO_HOME: %v", names)
				}
			}
			if _, err := os.Stat(runDir); !os.IsNotExist(err) {
				t.Fatalf("whoami created run dir %q (err=%v)", runDir, err)
			}
		})
	}
}

func TestWhoamiOfflineWithoutAutostart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	cfgJSON := `{"node_id":"offline-node-123456","name":"offline-box","p2p":{"disabled":true},"discovery":{"mdns":false,"tailscale":false}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(t.TempDir(), "my-repo")
	sessDir := filepath.Join(t.TempDir(), "sess-repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"AGENT_MAKO_SESSION": "sess-offline-1",
		"AGENT_MAKO_NODE":    "remote-session-node",
		"AGENT_MAKO_PROJECT": sessDir,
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
	// Target node must come from local config, NEVER from AGENT_MAKO_NODE.
	if rep.Node == nil || !rep.Node.Resolved || rep.Node.ID != "offline-node-123456" || rep.Node.Name != "offline-box" {
		t.Fatalf("node = %+v, want resolved offline-box (offline-node-123456)", rep.Node)
	}
	if rep.Node.TargetSource != "config" {
		t.Errorf("node.target_source = %q, want config", rep.Node.TargetSource)
	}
	if rep.Node.Remote == nil || *rep.Node.Remote {
		t.Errorf("node.remote = %v, want false", rep.Node.Remote)
	}
	// Session context reports AGENT_MAKO_NODE and AGENT_MAKO_PROJECT, with live unknown (nil) offline.
	if rep.Session == nil || rep.Session.ID != "sess-offline-1" || rep.Session.Live != nil {
		t.Fatalf("session = %+v, want sess-offline-1 with Live=nil", rep.Session)
	}
	if rep.Session.NodeID != "remote-session-node" || rep.Session.Project != sessDir {
		t.Errorf("session context = %+v, want node_id=remote-session-node project=%q", rep.Session, sessDir)
	}
	// Target project comes from cwd (matching `mako run`), NOT AGENT_MAKO_PROJECT.
	if rep.Project.Path != workDir || rep.Project.Source != "cwd" {
		t.Errorf("project = %+v, want path %q via cwd", rep.Project, workDir)
	}
	if rep.Project.Registered != nil {
		t.Errorf("project.registered = %v, want nil offline", *rep.Project.Registered)
	}

	// Verify no lock file or run dir was created alongside config.json.
	if _, err := os.Stat(filepath.Join(home, "config.json.lock")); !os.IsNotExist(err) {
		t.Error("whoami created config.json.lock")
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

func TestWhoamiExternalDaemonOfflineDoesNotLeakLocalConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	cfgJSON := `{"node_id":"local-secret-id","name":"local-laptop"}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	extSock := filepath.Join(t.TempDir(), "external.sock")
	var out, errBuf bytes.Buffer
	opts := whoamiOptions{
		daemonAddr: extSock,
		cwd:        t.TempDir(),
		getenv:     func(string) string { return "" },
	}
	if err := whoamiCmd(context.Background(), opts, []string{"--json"}, &out, &errBuf); err != nil {
		t.Fatalf("whoamiCmd external offline: %v", err)
	}
	var rep whoamiReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if rep.Daemon.Status != "unreachable" {
		t.Errorf("daemon.status = %q, want unreachable", rep.Daemon.Status)
	}
	if rep.Node != nil {
		t.Errorf("external offline whoami leaked local config node: %+v", rep.Node)
	}

	// With explicit -node flag offline: report ref + resolved:false, NEVER populate node.id.
	out.Reset()
	opts.nodeRef = "gpu-box"
	if err := whoamiCmd(context.Background(), opts, []string{"--json"}, &out, &errBuf); err != nil {
		t.Fatalf("whoamiCmd external offline with -node: %v", err)
	}
	var flagRep whoamiReport
	if err := json.Unmarshal(out.Bytes(), &flagRep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if flagRep.Node == nil || flagRep.Node.Resolved || flagRep.Node.ID != "" || flagRep.Node.ShortID != "" || flagRep.Node.Ref != "gpu-box" || flagRep.Node.TargetSource != "flag" || flagRep.Node.Remote != nil {
		t.Fatalf("unresolved offline -node = %+v, want ref=gpu-box resolved=false id='' remote=nil target_source=flag", flagRep.Node)
	}
}

func TestWhoamiHangingDaemonPreHandshake(t *testing.T) {
	sock := startMockWhoamiDaemon(t, mockWhoamiDaemon{hangGreet: true})
	t.Setenv("MAKO_HOME", filepath.Join(t.TempDir(), "absent"))

	start := time.Now()
	rep, err := inspectWhoami(context.Background(), whoamiOptions{
		daemonAddr: sock,
		cwd:        t.TempDir(),
		getenv:     func(string) string { return "" },
		timeout:    250 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("inspectWhoami hanging pre-handshake: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("inspectWhoami hung for %v, expected prompt timeout", elapsed)
	}
	if rep.Daemon.Connected {
		t.Error("expected daemon.connected=false on hanging handshake")
	}
	if rep.Daemon.Error == "" {
		t.Error("expected non-empty daemon.error on timeout")
	}
}

func TestWhoamiHangingDaemonPostHandshake(t *testing.T) {
	sock := startMockWhoamiDaemon(t, mockWhoamiDaemon{
		local:   &protocol.Node{Id: "hang-node-1", Name: "hang-box", Version: "1.0.0"},
		hangRPC: true,
	})
	t.Setenv("MAKO_HOME", filepath.Join(t.TempDir(), "absent"))

	env := map[string]string{"AGENT_MAKO_SESSION": "sess-hang-1"}
	var out, errBuf bytes.Buffer
	opts := whoamiOptions{
		daemonAddr: sock,
		cwd:        t.TempDir(),
		getenv:     func(k string) string { return env[k] },
		timeout:    300 * time.Millisecond,
	}

	start := time.Now()
	if err := whoamiCmd(context.Background(), opts, []string{"--json"}, &out, &errBuf); err != nil {
		t.Fatalf("whoamiCmd hanging post-handshake: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("whoamiCmd hung for %v, expected unified end-to-end deadline", elapsed)
	}

	rawJSON := out.String()
	var rep whoamiReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, rawJSON)
	}
	if !rep.Daemon.Connected {
		t.Error("expected daemon.connected=true after handshake")
	}
	if len(rep.Warnings) == 0 {
		t.Errorf("expected RPC timeout warnings, got none")
	}
	if rep.Session == nil || rep.Session.Live != nil {
		t.Errorf("expected session.live=nil on RPC timeout, got %+v", rep.Session)
	}
	if rep.Project.Registered != nil {
		t.Errorf("expected project.registered=nil on RPC timeout, got %v", *rep.Project.Registered)
	}
	if strings.Contains(rawJSON, `"live":`) {
		t.Errorf("JSON fabricated live field on RPC failure:\n%s", rawJSON)
	}
	if strings.Contains(rawJSON, `"registered":`) {
		t.Errorf("JSON fabricated registered field on RPC failure:\n%s", rawJSON)
	}

	// Text mode should emit warnings to stderr.
	out.Reset()
	errBuf.Reset()
	if err := whoamiCmd(context.Background(), opts, nil, &out, &errBuf); err != nil {
		t.Fatalf("whoamiCmd text hanging post-handshake: %v", err)
	}
	if !strings.Contains(errBuf.String(), "warning:") {
		t.Errorf("expected warning on stderr in text mode, got %q", errBuf.String())
	}
}

func TestWhoamiRPCFailuresEmitWarningsAndOmitUnknownBooleans(t *testing.T) {
	sock := startMockWhoamiDaemon(t, mockWhoamiDaemon{
		local:       &protocol.Node{Id: "local-err-1", Name: "err-box"},
		nodesErr:    "nodes boom",
		sessionsErr: "sessions boom",
		wsErr:       "workspace boom",
	})
	t.Setenv("MAKO_HOME", filepath.Join(t.TempDir(), "absent"))

	env := map[string]string{"AGENT_MAKO_SESSION": "sess-1"}
	var out, errBuf bytes.Buffer
	opts := whoamiOptions{
		daemonAddr: sock,
		cwd:        t.TempDir(),
		getenv:     func(k string) string { return env[k] },
	}
	if err := whoamiCmd(context.Background(), opts, []string{"--json"}, &out, &errBuf); err != nil {
		t.Fatalf("whoamiCmd --json: %v", err)
	}
	rawJSON := out.String()
	var rep whoamiReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if rep.Session == nil || rep.Session.Live != nil {
		t.Fatalf("expected session.live=nil, got %+v", rep.Session)
	}
	if rep.Project.Registered != nil {
		t.Fatalf("expected project.registered=nil, got %v", *rep.Project.Registered)
	}
	if strings.Contains(rawJSON, `"live":`) || strings.Contains(rawJSON, `"registered":`) {
		t.Errorf("JSON must omit unknown booleans:\n%s", rawJSON)
	}
	joined := strings.Join(rep.Warnings, "\n")
	for _, want := range []string{"nodes boom", "sessions boom", "workspace boom"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings %q missing %q", joined, want)
		}
	}
}

func TestWhoamiSessionLiveStates(t *testing.T) {
	local := &protocol.Node{Id: "local-sess-1", Name: "local-box"}
	sock := startMockWhoamiDaemon(t, mockWhoamiDaemon{
		local: local,
		nodes: []*protocol.Node{local},
		sessions: []*protocol.SessionInfo{
			{Id: "s-starting", NodeId: local.Id, Agent: "claude", State: protocol.StateStarting},
			{Id: "s-running", NodeId: local.Id, Agent: "claude", State: protocol.StateRunning},
			{Id: "s-exited", NodeId: local.Id, Agent: "claude", State: protocol.StateExited},
			{Id: "s-stopped", NodeId: local.Id, Agent: "claude", State: protocol.StateStopped},
		},
	})
	t.Setenv("MAKO_HOME", filepath.Join(t.TempDir(), "absent"))

	cases := []struct {
		sessID   string
		wantLive bool
		wantSt   string
	}{
		{sessID: "s-starting", wantLive: true, wantSt: protocol.StateStarting},
		{sessID: "s-running", wantLive: true, wantSt: protocol.StateRunning},
		{sessID: "s-exited", wantLive: false, wantSt: protocol.StateExited},
		{sessID: "s-stopped", wantLive: false, wantSt: protocol.StateStopped},
		{sessID: "s-missing", wantLive: false, wantSt: ""},
	}
	for _, tc := range cases {
		t.Run(tc.sessID, func(t *testing.T) {
			rep, err := inspectWhoami(context.Background(), whoamiOptions{
				daemonAddr: sock,
				cwd:        t.TempDir(),
				getenv: func(k string) string {
					if k == "AGENT_MAKO_SESSION" {
						return tc.sessID
					}
					return ""
				},
			})
			if err != nil {
				t.Fatalf("inspectWhoami: %v", err)
			}
			if rep.Session == nil || rep.Session.Live == nil {
				t.Fatalf("session = %+v, want non-nil Live", rep.Session)
			}
			if *rep.Session.Live != tc.wantLive {
				t.Errorf("session(%s).live = %v, want %v (state=%q)", tc.sessID, *rep.Session.Live, tc.wantLive, rep.Session.State)
			}
			if rep.Session.State != tc.wantSt {
				t.Errorf("session(%s).state = %q, want %q", tc.sessID, rep.Session.State, tc.wantSt)
			}
		})
	}
}

func TestWhoamiTargetVsSessionSeparationAndUnresolvedFlag(t *testing.T) {
	local := &protocol.Node{Id: "aaaa1111local", Name: "macbook", Source: "self"}
	remote := &protocol.Node{
		Id:       "ssh:gpu-box",
		Name:     "gpu-box",
		Source:   "ssh",
		Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDaemon},
	}
	sock := startMockWhoamiDaemon(t, mockWhoamiDaemon{
		local: local,
		nodes: []*protocol.Node{local, remote},
		sessions: []*protocol.SessionInfo{
			{
				Id:      "sess-remote-1",
				NodeId:  remote.Id,
				Agent:   "claude",
				State:   protocol.StateRunning,
				Project: "/srv/live-session-proj",
			},
		},
	})
	t.Setenv("MAKO_HOME", filepath.Join(t.TempDir(), "absent"))
	localCWD := t.TempDir()

	env := map[string]string{
		"AGENT_MAKO_SESSION": "sess-remote-1",
		"AGENT_MAKO_NODE":    remote.Id,
		"AGENT_MAKO_PROJECT": "/srv/env-fallback-proj",
	}

	// Without -node or -project: target node is local, target project is cwd.
	rep, err := inspectWhoami(context.Background(), whoamiOptions{
		daemonAddr: sock,
		cwd:        localCWD,
		getenv:     func(k string) string { return env[k] },
	})
	if err != nil {
		t.Fatalf("inspectWhoami: %v", err)
	}
	if rep.Node == nil || !rep.Node.Resolved || rep.Node.ID != local.Id || rep.Node.TargetSource != "local" {
		t.Fatalf("node = %+v, want local target (not inferred from AGENT_MAKO_NODE)", rep.Node)
	}
	if rep.Session == nil || rep.Session.NodeID != remote.Id || rep.Session.Project != "/srv/live-session-proj" {
		t.Fatalf("session = %+v, want remote node_id and live session project", rep.Session)
	}
	if rep.Project.Path != localCWD || rep.Project.Source != "cwd" {
		t.Fatalf("project = %+v, want localCWD %q via cwd", rep.Project, localCWD)
	}

	// With unresolved -node flag online: ref + resolved:false, no fabricated ID, local_node present.
	unres, err := inspectWhoami(context.Background(), whoamiOptions{
		daemonAddr: sock,
		nodeRef:    "does-not-exist",
		cwd:        localCWD,
		getenv:     func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("inspectWhoami unresolved -node: %v", err)
	}
	if unres.Node == nil || unres.Node.Resolved || unres.Node.ID != "" || unres.Node.Ref != "does-not-exist" || unres.Node.Remote != nil {
		t.Fatalf("unresolved online node = %+v, want ref=does-not-exist resolved=false id='' remote=nil", unres.Node)
	}
	if unres.LocalNode == nil || unres.LocalNode.ID != local.Id {
		t.Fatalf("local_node = %+v, want %q", unres.LocalNode, local.Id)
	}
	if unres.ConnectionMode != "unresolved" {
		t.Errorf("connection_mode = %q, want unresolved", unres.ConnectionMode)
	}
	if unres.Project.Registered != nil {
		t.Errorf("project.registered = %v, want nil when target node is unresolved", *unres.Project.Registered)
	}
	if len(unres.Warnings) == 0 || !strings.Contains(unres.Warnings[0], "does-not-exist") {
		t.Errorf("warnings = %v, want unknown node warning", unres.Warnings)
	}
}

func TestWhoamiTextEscapesControlCharacters(t *testing.T) {
	t.Parallel()
	rep := whoamiReport{
		ConnectionMode: "mesh",
		Daemon: whoamiDaemon{
			Connected: true,
			Status:    "running",
			Mode:      "local-socket",
			Socket:    "/tmp/\x1b[31msock\nfake:\t1",
			Home:      "/tmp/home\r\x1b[2J",
			Error:     "err\nforged:\tline\x1b[0m",
		},
		Node: &whoamiNode{
			ID:       "node-\x1b[31m-1\nforged",
			Name:     "box\r\n\x1b[32m\u202eevil",
			Resolved: true,
			Platform: "linux/amd64",
			Remote:   new(true),
		},
		LocalNode: &whoamiNode{
			Ref:      "ref\x1b[33m\nline",
			Resolved: false,
		},
		Session: &whoamiSession{
			ID:      "sess\x1b[1m\n1",
			Live:    new(true),
			State:   protocol.StateRunning,
			Name:    "my\nsess\r\x1b[31m",
			Branch:  "feat/\x1b[34mbranch\tbad",
			NodeID:  "other\nnode",
			Project: "/srv/\x1b[31msess\nproj",
		},
		Project: whoamiProject{
			Path:       "/srv/\x1b[31mpath\nforged:\t2",
			Name:       "proj\x1b[35m\r\nfake:\t3\u202e",
			Source:     "flag",
			Registered: new(true),
		},
		Warnings: []string{"warn\x1b[31m\nforged:\t4\r"},
	}

	var out bytes.Buffer
	if err := renderWhoamiText(&out, rep); err != nil {
		t.Fatalf("renderWhoamiText: %v", err)
	}
	var errBuf bytes.Buffer
	for _, w := range rep.Warnings {
		_, _ = io.WriteString(&errBuf, "warning: "+protocol.PrintableLine(w)+"\n")
	}

	combined := out.String() + errBuf.String()
	for _, forbidden := range []string{"\x1b", "\r", "\u202e"} {
		if strings.Contains(combined, forbidden) {
			t.Errorf("text output contains raw control/spoofing char %q:\n%q", forbidden, combined)
		}
	}
	// Ensure no injected newline created a forged key row.
	for line := range strings.SplitSeq(strings.TrimSuffix(out.String(), "\n"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "fake:") || strings.HasPrefix(strings.TrimSpace(line), "forged:") {
			t.Errorf("newline injection forged output row: %q", line)
		}
	}
	// Verify escape sequences were rendered visibly.
	for _, escaped := range []string{`\x1b`, `\x0a`, `\x0d`, `\u202e`} {
		if !strings.Contains(combined, escaped) {
			t.Errorf("expected escaped token %s in output:\n%s", escaped, combined)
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
	if rep.Node == nil || !rep.Node.Resolved || rep.Node.ID != "local-node-abcdef01" || rep.Node.Name != "studio-mac" || rep.Node.Remote == nil || *rep.Node.Remote {
		t.Errorf("node = %+v, want resolved local studio-mac", rep.Node)
	}
	if rep.Session == nil || rep.Session.Live == nil || !*rep.Session.Live || rep.Session.ID != sessInfo.GetId() || rep.Session.Name != "debug-shell" {
		t.Errorf("session = %+v, want live debug-shell (%s)", rep.Session, sessInfo.GetId())
	}
	if rep.Session.Project != projectRoot {
		t.Errorf("session.project = %q, want %q", rep.Session.Project, projectRoot)
	}
	if rep.Project.Registered == nil || !*rep.Project.Registered || rep.Project.ID != projID || rep.Project.Name != "alpha-proj" {
		t.Errorf("project = %+v, want registered alpha-proj (%s)", rep.Project, projID)
	}
	if rep.Project.Source != "cwd" {
		t.Errorf("project.source = %q, want cwd", rep.Project.Source)
	}

	// Verify external-socket mode when -daemon points to a socket outside MAKO_HOME.
	otherHome := filepath.Join(t.TempDir(), "absent-other")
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
	if _, err := os.Stat(otherHome); !os.IsNotExist(err) {
		t.Errorf("external socket whoami created MAKO_HOME %q", otherHome)
	}
}

func TestWhoamiRemoteTargetClassificationAndResolution(t *testing.T) {
	t.Parallel()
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
			target, wn, warn, err := resolveWhoamiTargetNode(local, nodes, tc.ref, nil)
			if err != nil {
				t.Fatalf("resolveWhoamiTargetNode(%q): %v", tc.ref, err)
			}
			if warn != "" {
				t.Errorf("unexpected warning: %q", warn)
			}
			if !wn.Resolved || target.GetId() != tc.wantID {
				t.Errorf("target = (%q, resolved=%v), want (%q, true)", target.GetId(), wn.Resolved, tc.wantID)
			}
			mode := classifyWhoamiConnectionMode(tc.defSock, local, target)
			if mode != tc.wantMode {
				t.Errorf("connection_mode = %q, want %q", mode, tc.wantMode)
			}
		})
	}

	if _, _, _, err := resolveWhoamiTargetNode(local, nodes, "bbbb", nil); err == nil {
		t.Error("expected error for ambiguous node prefix")
	}

	target, wn, warn, err := resolveWhoamiTargetNode(local, nodes, "nonexistent", nil)
	if err != nil {
		t.Fatalf("unexpected error for unknown node: %v", err)
	}
	if target != nil || wn == nil || wn.Resolved || wn.ID != "" || wn.Ref != "nonexistent" {
		t.Fatalf("unknown node = (proto=%v, node=%+v), want unresolved ref=nonexistent", target, wn)
	}
	if !strings.Contains(warn, "nonexistent") {
		t.Errorf("warning = %q, want mention of nonexistent", warn)
	}
}

func TestRemoteWorkspaceLexicalMatching(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		candidate string
		root      string
		want      bool
	}{
		{name: "posix exact", candidate: "/srv/app", root: "/srv/app", want: true},
		{name: "posix subdir", candidate: "/srv/app/pkg/sub", root: "/srv/app", want: true},
		{name: "posix trailing slash", candidate: "/srv/app/pkg", root: "/srv/app/", want: true},
		{name: "posix sibling rejected", candidate: "/srv/app2", root: "/srv/app", want: false},
		{name: "posix dotdot escape rejected", candidate: "/srv/app/../app2", root: "/srv/app", want: false},
		{name: "posix root", candidate: "/srv/app", root: "/", want: true},
		{name: "windows exact", candidate: `C:\Work\App`, root: `C:\Work\App`, want: true},
		{name: "windows subdir", candidate: `C:\Work\App\pkg`, root: `C:\Work\App`, want: true},
		{name: "windows mixed separators and drive case", candidate: `c:/Work/App/pkg`, root: `C:\Work\App\`, want: true},
		{name: "windows sibling rejected", candidate: `C:\Work\App2`, root: `C:\Work\App`, want: false},
		{name: "windows different drive rejected", candidate: `D:\Work\App`, root: `C:\Work\App`, want: false},
		{name: "windows drive root", candidate: `C:\Work\App`, root: `C:\`, want: true},
		{name: "unc subdir", candidate: `\\files\code\repo\pkg`, root: `\\files\code\repo`, want: true},
		{name: "unc sibling rejected", candidate: `\\files\code\repo2`, root: `\\files\code\repo`, want: false},
		{name: "posix vs windows rejected", candidate: "/srv/app", root: `C:\srv\app`, want: false},
		{name: "relative vs absolute rejected", candidate: "srv/app", root: "/srv/app", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pathWithinRoot(tc.candidate, tc.root, true); got != tc.want {
				t.Errorf("pathWithinRoot(%q, %q, true) = %v, want %v", tc.candidate, tc.root, got, tc.want)
			}
		})
	}

	// Verify local symlinks never contaminate remote workspace matching.
	tmp := t.TempDir()
	realDir := filepath.Join(tmp, "real-repo")
	linkDir := filepath.Join(tmp, "link-repo")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	plan, err := workspace.PlanProjectAdd(nil, workspace.ProjectAddOptions{
		NodeID:    "remote-1",
		Path:      realDir,
		CleanPath: func(p string) string { return p },
	})
	if err != nil {
		t.Fatalf("PlanProjectAdd: %v", err)
	}
	remoteTarget := &whoamiNode{ID: "remote-1", Resolved: true, Remote: new(true)}
	proj := whoamiProject{Path: linkDir}
	matchWorkspaceProject(&proj, plan.Delta, remoteTarget, nil)
	if proj.Registered == nil || *proj.Registered {
		t.Errorf("remote matching followed local symlink %q -> %q: %+v", linkDir, realDir, proj)
	}

	// Verify Windows remote project fallback name uses remoteBase, not local filepath.Base.
	winPlan, err := workspace.PlanProjectAdd(nil, workspace.ProjectAddOptions{
		NodeID:    "win-remote",
		Path:      `C:\Work\WinRepo`,
		CleanPath: func(p string) string { return p },
	})
	if err != nil {
		t.Fatalf("PlanProjectAdd windows: %v", err)
	}
	winTarget := &whoamiNode{ID: "win-remote", Resolved: true, Remote: new(true)}
	winProj := whoamiProject{Path: `C:\Work\WinRepo\cmd`}
	matchWorkspaceProject(&winProj, winPlan.Delta, winTarget, nil)
	if winProj.Registered == nil || !*winProj.Registered || winProj.Name != "WinRepo" {
		t.Errorf("windows remote workspace match = %+v, want registered WinRepo", winProj)
	}
}

func TestResolveNodeRef(t *testing.T) {
	t.Parallel()
	nodes := []*protocol.Node{
		nil,
		{Id: "", Name: "empty-id"},
		{Id: "aaaa1111local", Name: "macbook"},
		{Id: "bbbb2222peer", Name: "linux-dev"},
		{Id: "bbbb3333peer", Name: "dup-name"},
		{Id: "cccc4444peer", Name: "dup-name"},
		{Id: "bbbb2222peer", Name: "linux-dev"}, // duplicate entry with same ID
		{Id: "ssh:gpu-box", Name: "gpu-box"},
	}

	cases := []struct {
		name      string
		localID   string
		nodes     []*protocol.Node
		ref       string
		wantID    string
		wantCount int
	}{
		{name: "empty ref", localID: "aaaa1111local", nodes: nodes, ref: "", wantID: "", wantCount: 0},
		{name: "local exact match even with empty nodes", localID: "aaaa1111local", nodes: nil, ref: "aaaa1111local", wantID: "aaaa1111local", wantCount: 1},
		{name: "exact id match", localID: "aaaa1111local", nodes: nodes, ref: "ssh:gpu-box", wantID: "ssh:gpu-box", wantCount: 1},
		{name: "unique name match deduplicates same id", localID: "aaaa1111local", nodes: nodes, ref: "linux-dev", wantID: "bbbb2222peer", wantCount: 1},
		{name: "ambiguous name", localID: "aaaa1111local", nodes: nodes, ref: "dup-name", wantID: "", wantCount: 2},
		{name: "unique id prefix", localID: "aaaa1111local", nodes: nodes, ref: "bbbb2222", wantID: "bbbb2222peer", wantCount: 1},
		{name: "ambiguous id prefix", localID: "aaaa1111local", nodes: nodes, ref: "bbbb", wantID: "", wantCount: 2},
		{name: "skips empty id node", localID: "aaaa1111local", nodes: nodes, ref: "empty-id", wantID: "", wantCount: 0},
		{name: "unknown ref", localID: "aaaa1111local", nodes: nodes, ref: "nope", wantID: "", wantCount: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotID, gotCount := resolveNodeRef(tc.localID, tc.nodes, tc.ref)
			if gotID != tc.wantID || gotCount != tc.wantCount {
				t.Errorf("resolveNodeRef(%q, %q) = (%q, %d), want (%q, %d)",
					tc.localID, tc.ref, gotID, gotCount, tc.wantID, tc.wantCount)
			}
		})
	}
}

func FuzzResolveNodeRef(f *testing.F) {
	f.Add("local-1", "local-1", "n1|box1\nn2|box2")
	f.Add("local-1", "box1", "n1|box1\nn2|box2")
	f.Add("local-1", "box", "n1|box\nn2|box")
	f.Add("local-1", "n", "n1|a\nn2|b")
	f.Add("local-1", "", "n1|a")
	f.Add("", "ssh:gpu", "ssh:gpu|gpu\n|ghost\nssh:gpu|gpu")
	f.Add("id\x00", "id\x1b", "id\x1b|name\n\nid\x1b2|name")

	f.Fuzz(func(t *testing.T, localID, ref, rawNodes string) {
		var nodes []*protocol.Node
		validIDs := make(map[string]bool)
		if localID != "" {
			validIDs[localID] = true
		}
		for line := range strings.SplitSeq(rawNodes, "\n") {
			id, name, _ := strings.Cut(line, "|")
			nodes = append(nodes, &protocol.Node{Id: id, Name: name})
			if id != "" {
				validIDs[id] = true
			}
		}

		gotID, gotCount := resolveNodeRef(localID, nodes, ref)

		if gotCount < 0 {
			t.Fatalf("negative match count %d", gotCount)
		}
		if ref == "" {
			if gotID != "" || gotCount != 0 {
				t.Fatalf("empty ref returned (%q, %d), want (\"\", 0)", gotID, gotCount)
			}
			return
		}
		if localID != "" && ref == localID {
			if gotID != localID || gotCount != 1 {
				t.Fatalf("exact localID ref returned (%q, %d), want (%q, 1)", gotID, gotCount, localID)
			}
		}
		if gotCount == 1 {
			if gotID == "" {
				t.Fatalf("matches==1 with empty id for ref=%q", ref)
			}
			if !validIDs[gotID] {
				t.Fatalf("returned id %q not present in localID or nodes", gotID)
			}
		} else if gotID != "" {
			t.Fatalf("matches==%d returned non-empty id %q", gotCount, gotID)
		}
	})
}

func TestWhoamiPrecedenceAndValidation(t *testing.T) {
	t.Parallel()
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

	gotPath, gotSrc, err := resolveProjectPath("/tmp/flag", "/tmp/cwd", false)
	if err != nil || gotSrc != "flag" || !strings.HasSuffix(gotPath, "/tmp/flag") {
		t.Errorf("resolveProjectPath flag = (%q, %q, %v)", gotPath, gotSrc, err)
	}
	gotPath, gotSrc, err = resolveProjectPath("", "/tmp/cwd", false)
	if err != nil || gotSrc != "cwd" || !strings.HasSuffix(gotPath, "/tmp/cwd") {
		t.Errorf("resolveProjectPath cwd = (%q, %q, %v)", gotPath, gotSrc, err)
	}
	gotPath, gotSrc, err = resolveProjectPath(`C:\Work\App\`, "/tmp/cwd", true)
	if err != nil || gotSrc != "flag" || gotPath != `C:\Work\App` {
		t.Errorf("resolveProjectPath remote windows = (%q, %q, %v)", gotPath, gotSrc, err)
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
}

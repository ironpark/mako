package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/diag"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/sys/crashdump"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestDoctorCLIOfflineTextJSONAndBundle(t *testing.T) {
	makoDir := t.TempDir()
	if runtime.GOOS != "windows" {
		if err := os.Chmod(makoDir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("MAKO_HOME", makoDir)
	t.Setenv("MAKO_KEYCHAIN", "file")

	cfgJSON := `{
  "node_id": "offline-cli-node-1",
  "name": "offline-mac",
  "p2p": {"disabled": true},
  "discovery": {"mdns": false, "tailscale": false},
  "agents": {
    "claude": {
      "command": ["claude"],
      "env": {"ANTHROPIC_API_KEY": "sk-ant-cliOfflineConfigSecret987654"}
    }
  },
  "ssh_hosts": [
    {"id": "h1", "name": "devbox", "host": "devbox.internal", "mode": "direct"}
  ]
}`
	if err := os.WriteFile(filepath.Join(makoDir, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	cg, err := crashdump.Install(crashdump.Options{
		MakoDir:                   makoDir,
		Component:                 "makod",
		Version:                   "0.23.0",
		PID:                       8888,
		DisableRuntimeCrashOutput: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = cg.RecordFatal(errors.New("previous daemon crash with ghp_fakeTestTokenValueForRedaction02"))
	_ = cg.Close()

	opts := doctorOptions{
		makoDir: makoDir,
		keychainProbe: func(context.Context) (string, bool, error) {
			return "file", true, nil
		},
		sshProber: func(_ context.Context, _ config.SSHHost) diag.SSHProbeOutcome {
			return diag.SSHProbeOutcome{
				Probe: sshremote.ProbeResult{OS: "linux", Arch: "arm64", Latency: 5 * time.Millisecond},
			}
		},
	}

	// 1. Human-readable output with --ssh
	var stdout, stderr bytes.Buffer
	if err := doctorCmd(context.Background(), opts, []string{"--ssh"}, &stdout, &stderr); err != nil {
		t.Fatalf("doctorCmd text: %v\nstderr=%s\nstdout=%s", err, stderr.String(), stdout.String())
	}
	text := stdout.String()
	for _, want := range []string{
		"Mako Doctor",
		"offline (makod stopped)",
		"Daemon & Lock",
		"Networking / IVNP",
		"Agents & Hooks",
		"Security & Sandbox",
		"Plugins & Meta Prompts",
		"SSH Hosts",
		"Crash Reports",
		"Recent Crashes (1)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("text output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "ghp_fakeTestTokenValueForRedaction02") {
		t.Fatalf("text output leaked GitHub PAT:\n%s", text)
	}

	// 2. --json --bundle --anonymize output
	bundleFile := filepath.Join(t.TempDir(), "support.zip")
	stdout.Reset()
	stderr.Reset()
	if err := doctorCmd(context.Background(), opts, []string{"--json", "--bundle", bundleFile, "--anonymize"}, &stdout, &stderr); err != nil {
		t.Fatalf("doctorCmd json+bundle: %v\nstderr=%s", err, stderr.String())
	}

	var parsed diag.DoctorReportJSON
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("stdout must be pure valid JSON: %v\n%s", err, stdout.String())
	}
	if parsed.DaemonOnline {
		t.Fatal("expected daemon_online=false in offline mode")
	}
	if strings.Contains(stdout.String(), "offline-cli-node-1") || strings.Contains(stdout.String(), "offline-mac") {
		t.Fatalf("--anonymize leaked node_id or name in JSON:\n%s", stdout.String())
	}

	rawZip, err := os.ReadFile(bundleFile)
	if err != nil {
		t.Fatalf("read bundle zip: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(rawZip), int64(len(rawZip)))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		for _, leak := range []string{
			"sk-ant-cliOfflineConfigSecret987654",
			"ghp_fakeTestTokenValueForRedaction02",
			"offline-cli-node-1",
			"offline-mac",
		} {
			if strings.Contains(string(b), leak) {
				t.Errorf("bundle %s leaked %q", f.Name, leak)
			}
		}
	}
}

func TestDoctorCLIOnlineAgainstRunningDaemon(t *testing.T) {
	makoDir := t.TempDir()
	if runtime.GOOS != "windows" {
		_ = os.Chmod(makoDir, 0o700)
	}
	t.Setenv("MAKO_HOME", makoDir)
	t.Setenv("MAKO_KEYCHAIN", "file")

	cfg := config.Default()
	cfg.NodeID = "online-cli-node"
	cfg.Name = "online-host"
	cfg.P2P.Disabled = true
	cfg.Discovery = config.Discovery{}

	d := daemon.New(cfg, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		_ = d.Run(ctx)
		close(done)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-d.Ready():
	case <-ctx.Done():
		t.Fatal("daemon failed to start")
	}

	bundlePath := filepath.Join(t.TempDir(), "online-diag.zip")
	var stdout, stderr bytes.Buffer
	err := doctorCmd(ctx, doctorOptions{
		daemonAddr: d.Socket(),
		makoDir:    makoDir,
	}, []string{"--json", "--bundle", bundlePath}, &stdout, &stderr)
	if err != nil {
		// Ignore exit code 1 if host happens to have no agent binaries or a check fails,
		// unless it's not an exitCodeError.
		if _, ok := errors.AsType[*exitCodeError](err); !ok {
			t.Fatalf("doctorCmd online: %v", err)
		}
	}

	var parsed diag.DoctorReportJSON
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal online doctor JSON: %v\n%s", err, stdout.String())
	}
	if !parsed.DaemonOnline {
		t.Fatalf("expected daemon_online=true when makod is running, got %+v", parsed)
	}
	if parsed.NodeID != "online-cli-node" {
		t.Fatalf("NodeID = %q, want online-cli-node", parsed.NodeID)
	}
	if info, err := os.Stat(bundlePath); err != nil || info.Size() == 0 {
		t.Fatalf("expected online bundle zip at %s: %v", bundlePath, err)
	}
}

func TestDoctorCLIExitCodeOnFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix 0700 mode check")
	}
	makoDir := t.TempDir()
	if err := os.Chmod(makoDir, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAKO_HOME", makoDir)
	t.Setenv("MAKO_KEYCHAIN", "file")

	var stdout, stderr bytes.Buffer
	err := doctorCmd(context.Background(), doctorOptions{makoDir: makoDir}, []string{"--json"}, &stdout, &stderr)
	exitErr, ok := errors.AsType[*exitCodeError](err)
	if !ok || exitErr.code != 1 {
		t.Fatalf("expected exitCodeError(1) on FAIL report, got %v", err)
	}
	var parsed diag.DoctorReportJSON
	if jerr := json.Unmarshal(stdout.Bytes(), &parsed); jerr != nil || parsed.OverallStatus != protocol.DoctorStatusFail {
		t.Fatalf("expected pure FAIL JSON on stdout, err=%v status=%q", jerr, parsed.OverallStatus)
	}
}

func TestDoctorCLICustomSocketAndLiveRPCErrorAndReadOnlyMakoDir(t *testing.T) {
	// 1. loadDoctorLocalConfig / doctorCmd must honor opts.makoDir (not $MAKO_HOME)
	// and never create config.json or lock files when missing.
	envHome := t.TempDir()
	targetHome := filepath.Join(t.TempDir(), "uninitialized-mako-home")
	t.Setenv("MAKO_HOME", envHome)
	t.Setenv("MAKO_KEYCHAIN", "file")
	if err := os.WriteFile(filepath.Join(envHome, "config.json"), []byte(`{"node_id":"wrong-env-home","name":"wrong-box"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	err := doctorCmd(context.Background(), doctorOptions{
		makoDir: targetHome,
		keychainProbe: func(context.Context) (string, bool, error) {
			return "file", true, nil
		},
	}, []string{"--json"}, &stdout, &stderr)
	if err != nil {
		if _, ok := errors.AsType[*exitCodeError](err); !ok {
			t.Fatalf("doctorCmd(uninitialized targetHome): %v", err)
		}
	}
	if strings.Contains(stdout.String(), "wrong-env-home") {
		t.Fatalf("doctorCmd read $MAKO_HOME instead of explicit makoDir:\n%s", stdout.String())
	}
	if _, statErr := os.Stat(targetHome); !os.IsNotExist(statErr) {
		t.Fatalf("doctorCmd created files/dirs on disk for read-only check: %v", statErr)
	}

	// 2. Pointing -daemon at a non-default socket that is unreachable MUST fail
	// rather than silently falling back to local $MAKO_HOME!
	stdout.Reset()
	stderr.Reset()
	customSock := filepath.Join(t.TempDir(), "custom-other.sock")
	if err := doctorCmd(context.Background(), doctorOptions{
		daemonAddr: customSock,
		makoDir:    envHome,
	}, []string{"--json"}, &stdout, &stderr); err == nil {
		t.Fatalf("expected error for unreachable custom -daemon socket %s, got nil", customSock)
	}

	// 3. A live daemon on the default socket returning a real RPC error (not
	// CodeUnsupported) MUST surface that error instead of swallowing it!
	sockDir := t.TempDir()
	if runtime.GOOS != "windows" {
		_ = os.Chmod(sockDir, 0o700)
	}
	t.Setenv("MAKO_HOME", sockDir)
	defSock, sErr := config.SocketPath(sockDir)
	if sErr != nil {
		t.Fatal(sErr)
	}
	ln, lErr := net.Listen("unix", defSock)
	if lErr != nil {
		t.Skipf("unix socket listen unavailable: %v", lErr)
	}
	defer ln.Close()

	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				// Greet normally, then answer RunDoctor with a real error (not CodeUnsupported).
				helloEnv, rerr := protocol.ReadFrame(c)
				if rerr != nil || helloEnv.Type() != protocol.TypeHello {
					return
				}
				welcomeEnv, _ := protocol.Encode(protocol.TypeWelcome, helloEnv.GetId(), &protocol.Welcome{
					Node: &protocol.Node{Id: "mock-live", Name: "mock", Revision: protocol.Revision},
				})
				_ = protocol.WriteFrame(c, welcomeEnv, false)

				reqEnv, rerr := protocol.ReadFrame(c)
				if rerr != nil {
					return
				}
				errEnv, _ := protocol.Encode(protocol.TypeError, reqEnv.GetId(), &protocol.Error{
					Message: "simulated internal diagnostics failure",
				})
				_ = protocol.WriteFrame(c, errEnv, false)
			}(conn)
		}
	}()

	stdout.Reset()
	stderr.Reset()
	rpcErr := doctorCmd(context.Background(), doctorOptions{
		makoDir: sockDir,
	}, []string{"--json"}, &stdout, &stderr)
	if rpcErr == nil || !strings.Contains(rpcErr.Error(), "simulated internal diagnostics failure") {
		t.Fatalf("expected real live RPC error to be surfaced, got: %v (stdout=%s)", rpcErr, stdout.String())
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/sys/terminfo"
)

func setupIsolatedTerminfoCLI(t *testing.T) (home, terminfoDir, sshConfig string) {
	t.Helper()
	base := t.TempDir()
	home = filepath.Join(base, "home")
	terminfoDir = filepath.Join(home, ".terminfo")
	makoHome := filepath.Join(base, "mako")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	if err := os.MkdirAll(makoHome, 0o700); err != nil {
		t.Fatalf("mkdir makoHome: %v", err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("TERMINFO", filepath.Join(base, "external-terminfo"))
	t.Setenv("MAKO_HOME", makoHome)
	t.Setenv("MAKO_NO_AUTOSTART", "1")
	return home, terminfoDir, filepath.Join(home, ".ssh", "config")
}

func TestTerminfoCLIHelpAndErrors(t *testing.T) {
	setupIsolatedTerminfoCLI(t)

	helpCases := [][]string{
		{"-h"},
		{"--help"},
		{"help"},
		{"setup", "--help"},
		{"status", "-h"},
		{"remove", "--help"},
		{"host", "help"},
		{"host", "install", "--help"},
		{"host", "list", "-h"},
		{"host", "remove", "--help"},
	}
	for _, args := range helpCases {
		var out, errBuf bytes.Buffer
		if err := terminfoCmd(context.Background(), args, &out, &errBuf); err != nil {
			t.Fatalf("terminfoCmd(%v) unexpected error: %v", args, err)
		}
		if !strings.Contains(out.String(), "mako terminfo setup") {
			t.Errorf("terminfoCmd(%v) help missing usage text: %q", args, out.String())
		}
	}

	errCases := [][]string{
		{"bogus"},
		{"status", "extra"},
		{"setup", "extra"},
		{"remove", "extra"},
		{"host", "bogus"},
		{"host", "list", "extra"},
		{"host", "install"},
		{"host", "install", "--port", "70000", "prod"},
		{"host", "remove"},
	}
	for _, args := range errCases {
		var out, errBuf bytes.Buffer
		if err := terminfoCmd(context.Background(), args, &out, &errBuf); err == nil {
			t.Errorf("terminfoCmd(%v) succeeded, expected error", args)
		}
	}
}

func TestTerminfoCLIEndToEndAndSSHDiscoverCompatibility(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake tic/ssh wrapper scripts run on Unix")
	}
	home, terminfoDir, sshConfig := setupIsolatedTerminfoCLI(t)

	binDir := t.TempDir()
	sshArgLog := filepath.Join(t.TempDir(), "ssh_args.log")
	remoteStdinLog := filepath.Join(t.TempDir(), "remote_stdin.terminfo")

	fakeTic := filepath.Join(binDir, "fake-tic")
	ticScript := "#!/bin/sh\n" +
		"set -eu\n" +
		"outdir=\"\"\n" +
		"while [ \"$#\" -gt 0 ]; do\n" +
		"  case \"$1\" in\n" +
		"    -o) outdir=\"$2\"; shift 2 ;;\n" +
		"    *) shift ;;\n" +
		"  esac\n" +
		"done\n" +
		"mkdir -p \"$outdir/x\"\n" +
		"cat > \"$outdir/x/xterm-ghostty\"\n"
	if err := os.WriteFile(fakeTic, []byte(ticScript), 0o755); err != nil {
		t.Fatalf("write fake-tic: %v", err)
	}

	fakeSSH := filepath.Join(binDir, "fake-ssh")
	sshScript := "#!/bin/sh\n" +
		"set -eu\n" +
		"printf '%s\\n' \"$*\" >> \"" + sshArgLog + "\"\n" +
		"cat > \"" + remoteStdinLog + "\"\n"
	if err := os.WriteFile(fakeSSH, []byte(sshScript), 0o755); err != nil {
		t.Fatalf("write fake-ssh: %v", err)
	}

	prevHook := terminfoToolsHook
	terminfoToolsHook = func() terminfo.ToolNames {
		return terminfo.ToolNames{
			Tic:     fakeTic,
			Infocmp: "mako-nonexistent-infocmp",
			SSH:     fakeSSH,
		}
	}
	t.Cleanup(func() { terminfoToolsHook = prevHook })

	// Seed an existing ~/.ssh/config with user Host entries to verify preservation
	// and compatibility with `mako ssh discover` (sshremote.DiscoverConfigHostsFrom).
	if err := os.MkdirAll(filepath.Dir(sshConfig), 0o700); err != nil {
		t.Fatalf("mkdir .ssh: %v", err)
	}
	originalSSHConfig := strings.Join([]string{
		"Host devbox",
		"    HostName 10.20.30.40",
		"    User developer",
		"    Port 2200",
		"",
		"Host gpu-node",
		"    HostName gpu.internal",
		"    User ubuntu",
		"",
	}, "\n")
	if err := os.WriteFile(sshConfig, []byte(originalSSHConfig), 0o600); err != nil {
		t.Fatalf("write sshConfig: %v", err)
	}

	runCLI := func(args ...string) string {
		t.Helper()
		var out, errBuf bytes.Buffer
		if err := terminfoCmd(context.Background(), args, &out, &errBuf); err != nil {
			t.Fatalf("terminfo %v failed: %v (stderr=%s)", args, err, errBuf.String())
		}
		return out.String()
	}

	// 1. Initial status JSON before setup.
	rawInitial := runCLI("--json")
	var stBefore terminfo.Status
	if err := json.Unmarshal([]byte(rawInitial), &stBefore); err != nil {
		t.Fatalf("unmarshal initial status: %v", err)
	}
	if stBefore.Local.Available || stBefore.Guard.Active || stBefore.Guard.State != "not_configured" {
		t.Fatalf("unexpected initial status: %+v", stBefore)
	}

	// 2. Dry-run setup writes nothing.
	dryOut := runCLI("setup", "--dry-run")
	if !strings.Contains(dryOut, "[dry-run]") {
		t.Errorf("expected [dry-run] output, got %q", dryOut)
	}
	if _, err := os.Stat(terminfoDir); !os.IsNotExist(err) {
		t.Fatalf("dry-run should not create terminfoDir: %v", err)
	}

	// 3. Real setup with JSON output.
	setupJSON := runCLI("setup", "--json")
	var setupRes terminfo.SetupResult
	if err := json.Unmarshal([]byte(setupJSON), &setupRes); err != nil {
		t.Fatalf("unmarshal setup result: %v", err)
	}
	if setupRes.Local.Action != "compiled" || setupRes.Guard.Action != "configured" {
		t.Fatalf("unexpected setup result: %+v", setupRes)
	}

	// 4. Verify `sshremote.DiscoverConfigHostsFrom` still discovers concrete Host entries!
	discovered := sshremote.DiscoverConfigHostsFrom(sshConfig)
	var aliases []string
	for _, h := range discovered {
		aliases = append(aliases, h.Alias)
	}
	if !slices.Equal(aliases, []string{"devbox", "gpu-node"}) {
		t.Fatalf("DiscoverConfigHostsFrom after terminfo setup = %v, want [devbox gpu-node]", aliases)
	}

	// 5. Install remote hosts with interleaved flags (--port, --identity).
	keyPath := filepath.Join(home, ".ssh", "id_ed25519")
	installOut := runCLI("host", "install", "ubuntu@gpu-node", "devbox", "--port", "2222", "--identity", keyPath)
	if !strings.Contains(installOut, "gpu-node") || !strings.Contains(installOut, "devbox") {
		t.Errorf("unexpected host install output: %q", installOut)
	}
	stdinBytes, err := os.ReadFile(remoteStdinLog)
	if err != nil {
		t.Fatalf("read remote stdin log: %v", err)
	}
	if string(stdinBytes) != terminfo.Source() {
		t.Fatal("piped remote stdin did not match canonical terminfo.Source()")
	}
	argLogBytes, err := os.ReadFile(sshArgLog)
	if err != nil {
		t.Fatalf("read ssh arg log: %v", err)
	}
	argLog := string(argLogBytes)
	for _, want := range []string{"-p 2222", "-i " + keyPath, "ubuntu@gpu-node", "devbox", "tic -x -"} {
		if !strings.Contains(argLog, want) {
			t.Errorf("ssh invocation log missing %q:\n%s", want, argLog)
		}
	}

	// 6. List hosts in text and JSON.
	listText := runCLI("host", "list")
	if strings.TrimSpace(listText) != "gpu-node\ndevbox" {
		t.Errorf("host list text = %q, want gpu-node\\ndevbox", listText)
	}
	listJSON := runCLI("host", "ls", "--json")
	var listRep terminfoHostListReport
	if err := json.Unmarshal([]byte(listJSON), &listRep); err != nil {
		t.Fatalf("unmarshal host list: %v", err)
	}
	if !listRep.GuardActive || !slices.Equal(listRep.Hosts, []string{"gpu-node", "devbox"}) {
		t.Errorf("unexpected host list JSON: %+v", listRep)
	}

	// 7. Status text output shows installed terminfo, active guard, and registered hosts.
	statusText := runCLI("status")
	for _, want := range []string{"xterm-ghostty (installed", "active (fallback xterm-256color)", "gpu-node, devbox"} {
		if !strings.Contains(statusText, want) {
			t.Errorf("status output missing %q:\n%s", want, statusText)
		}
	}

	// 8. Remove one host via `host rm`.
	rmHostJSON := runCLI("host", "rm", "ubuntu@gpu-node", "--json")
	var rmRep terminfoHostRemoveReport
	if err := json.Unmarshal([]byte(rmHostJSON), &rmRep); err != nil {
		t.Fatalf("unmarshal host remove: %v", err)
	}
	if !slices.Equal(rmRep.Removed, []string{"gpu-node"}) || !slices.Equal(rmRep.Remaining, []string{"devbox"}) {
		t.Errorf("unexpected host remove report: %+v", rmRep)
	}

	// 9. Remove guard completely and verify original ~/.ssh/config is intact byte-for-byte.
	rmGuardOut := runCLI("remove")
	if !strings.Contains(rmGuardOut, "Removed OpenSSH terminfo fallback guard") {
		t.Errorf("unexpected remove output: %q", rmGuardOut)
	}
	restoredCfg, err := os.ReadFile(sshConfig)
	if err != nil {
		t.Fatalf("read restored sshConfig: %v", err)
	}
	if string(restoredCfg) != originalSSHConfig {
		t.Errorf("sshConfig after remove:\ngot:\n%q\nwant:\n%q", string(restoredCfg), originalSSHConfig)
	}
}

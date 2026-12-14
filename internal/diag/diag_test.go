package diag_test

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/diag"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/sys/crashdump"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestOfflineDoctorAndBundleScrubsSecretsAndExcludesPluginStorage(t *testing.T) {
	makoDir := t.TempDir()
	if runtime.GOOS != "windows" {
		if err := os.Chmod(makoDir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("MAKO_HOME", makoDir)
	t.Setenv("MAKO_KEYCHAIN", "file")

	// Write config.json with sensitive env values and SSH hosts.
	cfgJSON := `{
  "node_id": "node-secret-id-987654",
  "name": "alices-studio-mac",
  "peers": ["192.168.1.50:4243"],
  "discovery": {"mdns": true, "tailscale": false, "tailnet_hosts": ["peer1.tail99.ts.net"]},
  "p2p": {"disabled": true},
  "agents": {
    "claude": {
      "command": ["claude"],
      "env": {
        "ANTHROPIC_API_KEY": "sk-ant-configInlineSecretKey987654321",
        "ARBITRARY_CUSTOM_VAR": "custom-env-value-must-not-leak"
      }
    }
  },
  "ssh_hosts": [
    {"id": "gpu1", "name": "gpu-box", "host": "gpu.internal.example", "mode": "daemon"}
  ]
}`
	if err := os.WriteFile(filepath.Join(makoDir, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Write provider-keys.json file-vault secret.
	vaultSecret := "vault-openrouter-secret-key-abcdef123456"
	if err := os.WriteFile(filepath.Join(makoDir, "provider-keys.json"), []byte(`{"key:openrouter":"`+vaultSecret+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Write makod.log & crash.log containing tokens, PEM private keys, and vault secret.
	logBody := strings.Join([]string{
		"time=2026-12-14T16:40:00Z level=INFO msg=\"provider call\" key=" + vaultSecret,
		"github_token=ghp_fakeTestTokenValueForRedaction01",
		"-----BEGIN OPENSSH PRIVATE KEY-----",
		"superSecretOpenSSHKeyPayloadDoNotLeakEver1234567890==",
		"-----END OPENSSH PRIVATE KEY-----",
	}, "\n")
	if err := os.WriteFile(filepath.Join(makoDir, "makod.log"), []byte(logBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(makoDir, "crash.log"), []byte("gui crash with sk-guiCrashLogSecret1234567890\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Plant a crash dump containing a secret.
	g, err := crashdump.Install(crashdump.Options{
		MakoDir:                   makoDir,
		Component:                 "makod",
		Version:                   "0.23.0",
		PID:                       7777,
		DisableRuntimeCrashOutput: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.RecordPanic(" crash with "+vaultSecret, []byte("goroutine 1:\nmain.main()\n")); err != nil {
		t.Fatal(err)
	}
	_ = g.Close()

	// Plant an installed plugin WITH a secret storage.sqlite / secrets.json that MUST NOT enter bundle!
	pluginDir := filepath.Join(makoDir, "plugins", "my-tracker")
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pluginTOML := `id = "my-tracker"
version = "1.2.3"
publisher = "acme"
api = 2
entry = "index.js"
permissions = ["network"]
`
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.toml"), []byte(pluginTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "index.js"), []byte("// plugin code with internalConstant999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "storage.db"), []byte("PLUGIN_SQLITE_SENSITIVE_ROW_DATA_DO_NOT_PACK"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "secrets.json"), []byte(`{"webhook":"PLUGIN_SECRET_WEBHOOK_DO_NOT_PACK"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	outZip := filepath.Join(t.TempDir(), "diag-bundle.zip")
	bundleRes, err := diag.BuildBundle(context.Background(), diag.Options{
		MakoDir:       makoDir,
		ClientVersion: "0.23.0",
		IncludeSSH:    true,
		Anonymize:     true,
		SSHProber: func(_ context.Context, h config.SSHHost) diag.SSHProbeOutcome {
			return diag.SSHProbeOutcome{
				Probe: sshremote.ProbeResult{
					OS:        "linux",
					Arch:      "amd64",
					MakodPath: "/usr/local/bin/makod",
					Latency:   12 * time.Millisecond,
				},
				RemoteVersion: "0.22.0", // intentional mismatch -> WARN
			}
		},
	})
	if err != nil {
		t.Fatalf("BuildBundle: %v", err)
	}

	savedPath, err := diag.WriteBundleFile(outZip, bundleRes.Archive)
	if err != nil {
		t.Fatalf("WriteBundleFile: %v", err)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(savedPath)
		if err != nil {
			t.Fatal(err)
		}
		if perm := st.Mode().Perm(); perm != 0o600 {
			t.Fatalf("bundle zip mode = %04o, want 0600", perm)
		}
	}

	zr, err := zip.NewReader(bytes.NewReader(bundleRes.Archive), int64(len(bundleRes.Archive)))
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}

	entries := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		entries[f.Name] = string(b)
	}

	for _, required := range []string{
		"doctor.json",
		"metadata.json",
		"config.json",
		"logs/makod.log",
		"logs/crash.log",
		"plugins.json",
		"topology.json",
	} {
		if _, ok := entries[required]; !ok {
			t.Errorf("bundle missing required entry %q (got keys: %v)", required, keysOf(entries))
		}
	}
	hasCrashFile := false
	for name := range entries {
		if strings.HasPrefix(name, "crashes/") && strings.HasSuffix(name, ".crash") {
			hasCrashFile = true
		}
		if strings.Contains(name, "storage.db") || strings.Contains(name, "secrets.json") {
			t.Errorf("forbidden plugin storage/secret file packed in bundle: %s", name)
		}
	}
	if !hasCrashFile {
		t.Errorf("expected redacted crash dump under crashes/* in bundle, got %v", keysOf(entries))
	}

	forbiddenStrings := []string{
		vaultSecret,
		"sk-ant-configInlineSecretKey987654321",
		"custom-env-value-must-not-leak",
		"ghp_fakeTestTokenValueForRedaction01",
		"superSecretOpenSSHKeyPayloadDoNotLeakEver",
		"sk-guiCrashLogSecret1234567890",
		"PLUGIN_SQLITE_SENSITIVE_ROW_DATA_DO_NOT_PACK",
		"PLUGIN_SECRET_WEBHOOK_DO_NOT_PACK",
		"internalConstant999",
		// Anonymized identifiers:
		"node-secret-id-987654",
		"alices-studio-mac",
		"gpu.internal.example",
		"peer1.tail99.ts.net",
		"192.168.1.50:4243",
	}
	for name, content := range entries {
		for _, leak := range forbiddenStrings {
			if strings.Contains(content, leak) {
				t.Errorf("bundle file %s leaked %q:\n%s", name, leak, content)
			}
		}
	}
}

func TestDoctorDetectsInsecureMakoHomeAndBrokenItems(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix 0700 mode check")
	}
	makoDir := t.TempDir()
	if err := os.Chmod(makoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Plant a broken plugin manifest.
	brokenDir := filepath.Join(makoDir, "plugins", "bad-plug")
	if err := os.MkdirAll(brokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenDir, "plugin.toml"), []byte("not = valid = toml"), 0o600); err != nil {
		t.Fatal(err)
	}

	rep, err := diag.Run(context.Background(), diag.Options{
		MakoDir: makoDir,
		KeychainProbe: func(context.Context) (string, bool, error) {
			return "macOS Keychain", false, nil
		},
	})
	if err != nil {
		t.Fatalf("diag.Run: %v", err)
	}
	if rep.GetOverallStatus() != protocol.DoctorStatusFail {
		t.Fatalf("OverallStatus = %q, want FAIL", rep.GetOverallStatus())
	}

	byID := map[string]*protocol.DoctorCheck{}
	for _, c := range rep.GetChecks() {
		byID[c.GetId()] = c
	}
	if chk := byID["security.mako_home_perms"]; chk == nil || chk.GetStatus() != protocol.DoctorStatusFail || !strings.Contains(chk.GetFix(), "chmod 700") {
		t.Fatalf("expected FAIL + chmod 700 fix on security.mako_home_perms, got %+v", chk)
	}
	if chk := byID["plugins.health"]; chk == nil || chk.GetStatus() != protocol.DoctorStatusFail {
		t.Fatalf("expected FAIL on plugins.health, got %+v", chk)
	}
}

func TestDoctorLiveDaemonVersionMismatchAndP2PFailure(t *testing.T) {
	makoDir := t.TempDir()
	if runtime.GOOS != "windows" {
		_ = os.Chmod(makoDir, 0o700)
	}
	cfg := config.Default()
	cfg.P2P.Disabled = false

	rep, err := diag.Run(context.Background(), diag.Options{
		MakoDir:        makoDir,
		Config:         cfg,
		ClientVersion:  "0.24.0",
		ClientRevision: uint32(protocol.Revision),
		Live: &diag.LiveDaemonSnapshot{
			PID:            1234,
			NodeID:         "n-live",
			NodeName:       "live-box",
			DaemonVersion:  "0.23.0",
			DaemonRevision: uint32(protocol.Revision),
			P2PError:       "address already in use :4243",
			SecretStore:    "macOS Keychain",
		},
	})
	if err != nil {
		t.Fatalf("diag.Run: %v", err)
	}
	if !rep.GetDaemonOnline() {
		t.Fatal("expected DaemonOnline = true")
	}
	byID := map[string]*protocol.DoctorCheck{}
	for _, c := range rep.GetChecks() {
		byID[c.GetId()] = c
	}
	if chk := byID["daemon.version"]; chk == nil || chk.GetStatus() != protocol.DoctorStatusWarn {
		t.Fatalf("expected WARN on daemon.version mismatch, got %+v", chk)
	}
	if chk := byID["network.ivnp"]; chk == nil || chk.GetStatus() != protocol.DoctorStatusFail || !strings.Contains(chk.GetSummary(), "address already in use") {
		t.Fatalf("expected FAIL on network.ivnp with p2p error, got %+v", chk)
	}
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, fmt.Sprintf("%s(%dB)", k, len(m[k])))
	}
	return out
}

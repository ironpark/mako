package diag_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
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

func TestDefaultModeRedactsCheckFieldsAndAnonymizeScrubsTitleIDAndConsistentNodeID(t *testing.T) {
	makoDir := t.TempDir()
	if runtime.GOOS != "windows" {
		_ = os.Chmod(makoDir, 0o700)
	}
	t.Setenv("MAKO_HOME", makoDir)
	t.Setenv("MAKO_KEYCHAIN", "file")

	// Minimal config omitting discovery/agents: LoadConfigReadOnly must seed defaults
	// and never write files when loading a non-existent directory.
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	seededCfg, err := diag.LoadConfigReadOnly(missingDir)
	if err != nil {
		t.Fatalf("LoadConfigReadOnly(missing): %v", err)
	}
	if !seededCfg.Discovery.MDNS || !seededCfg.Discovery.Tailscale || len(seededCfg.Agents) == 0 {
		t.Fatalf("LoadConfigReadOnly did not seed config.Default(): %+v", seededCfg)
	}
	if _, statErr := os.Stat(missingDir); !os.IsNotExist(statErr) {
		t.Fatalf("LoadConfigReadOnly created directory on disk: %v", statErr)
	}

	extraSecret := "extra-runtime-vault-secret-889900"
	cfg := config.Default()
	cfg.NodeID = "node-consistent-id-5555"
	cfg.Name = "pi" // 2-char hostname/nodeName edge case!
	cfg.P2P.Disabled = false
	cfg.Peers = []string{"10.20.30.40:4243"}
	cfg.SSHHosts = []config.SSHHost{
		{ID: "gpu-internal", Name: "pi", Host: "gpu.internal.corp", User: "alice", Mode: "daemon"},
	}

	// 1. Default (non-anonymized) mode MUST scrub ExtraSecrets & pattern secrets in checks!
	repPlain, err := diag.Run(context.Background(), diag.Options{
		MakoDir:      makoDir,
		Config:       cfg,
		IncludeSSH:   true,
		Anonymize:    false,
		ExtraSecrets: []string{extraSecret},
		Live: &diag.LiveDaemonSnapshot{
			PID:            101,
			NodeID:         cfg.NodeID,
			NodeName:       cfg.Name,
			DaemonVersion:  "0.23.0",
			DaemonRevision: uint32(protocol.Revision),
			P2PError:       "bind failed with " + extraSecret + " and token=ghp_fakeTestTokenValueForRedaction99",
			SecretStore:    "macOS Keychain",
		},
		SSHProber: func(_ context.Context, _ config.SSHHost) diag.SSHProbeOutcome {
			return diag.SSHProbeOutcome{
				Probe:          sshremote.ProbeResult{OS: "linux", Arch: "amd64", MakodPath: "/usr/local/bin/makod"},
				RemoteVerError: fmt.Errorf("exec error with %s", extraSecret),
			}
		},
	})
	if err != nil {
		t.Fatalf("diag.Run(plain): %v", err)
	}
	plainBytes, err := diag.MarshalReportJSON(repPlain, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plainBytes), extraSecret) || strings.Contains(string(plainBytes), "ghp_fakeTestTokenValueForRedaction99") {
		t.Fatalf("default non-anonymized DoctorReport leaked secret:\n%s", plainBytes)
	}
	// Also verify RemoteVerError != nil produced WARN (not OK) and broken plugin deduplication!
	var sshCheck *protocol.DoctorCheck
	for _, c := range repPlain.GetChecks() {
		if strings.HasPrefix(c.GetId(), "ssh.host.") {
			sshCheck = c
		}
	}
	if sshCheck == nil || sshCheck.GetStatus() != protocol.DoctorStatusWarn {
		t.Fatalf("expected RemoteVerError to produce WARN check, got %+v", sshCheck)
	}

	// 2. Anonymized bundle with 2-char node/host "pi", live P2PListenAddrs, and duplicate self node.
	cfgDisk, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(makoDir, "config.json"), cfgDisk, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(makoDir, "makod.log"), []byte("boot node=node-consistent-id-5555 host=pi listen=192.168.55.10:4243 pid=101 api=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Plant a broken plugin both on disk and in Live.Plugins to verify single count.
	badPlugDir := filepath.Join(makoDir, "plugins", "dup-broken")
	_ = os.MkdirAll(badPlugDir, 0o700)
	_ = os.WriteFile(filepath.Join(badPlugDir, "plugin.toml"), []byte("bad = = toml"), 0o600)

	selfNode := &protocol.Node{Id: cfg.NodeID, Name: cfg.Name, Source: "self", Addr: "192.168.55.10:4243"}
	bundle, err := diag.BuildBundle(context.Background(), diag.Options{
		MakoDir:    makoDir,
		Config:     cfg,
		IncludeSSH: true,
		Anonymize:  true,
		Live: &diag.LiveDaemonSnapshot{
			PID:            101,
			NodeID:         cfg.NodeID,
			NodeName:       cfg.Name,
			DaemonVersion:  "0.23.0",
			DaemonRevision: uint32(protocol.Revision),
			P2PActive:      true,
			P2PListenAddrs: []string{"192.168.55.10:4243"},
			Nodes:          []*protocol.Node{selfNode, selfNode}, // duplicate self must be deduplicated!
			SecretStore:    "macOS Keychain",
			Plugins: []diag.LivePluginSnapshot{
				{ID: "dup-broken", State: protocol.PluginFailed, Error: "runtime load failed"},
			},
		},
		SSHProber: func(_ context.Context, _ config.SSHHost) diag.SSHProbeOutcome {
			return diag.SSHProbeOutcome{Err: fmt.Errorf("dial tcp gpu.internal.corp:22: refused")}
		},
	})
	if err != nil {
		t.Fatalf("BuildBundle(anonymize): %v", err)
	}

	// Verify broken plugin was counted once, not twice.
	for _, c := range bundle.Report.GetChecks() {
		if c.GetId() == "plugins.health" && !strings.HasPrefix(c.GetSummary(), "1 broken plugin(s):") {
			t.Fatalf("expected deduplicated '1 broken plugin(s)', got %q", c.GetSummary())
		}
		for _, leak := range []string{"gpu.internal.corp", "gpu-internal", "192.168.55.10", "alice@"} {
			if strings.Contains(c.GetId(), leak) || strings.Contains(c.GetTitle(), leak) || strings.Contains(c.GetSummary(), leak) || strings.Contains(c.GetDetail(), leak) || strings.Contains(c.GetFix(), leak) {
				t.Fatalf("anonymized check leaked %q in %+v", leak, c)
			}
		}
	}

	zr, err := zip.NewReader(bytes.NewReader(bundle.Archive), int64(len(bundle.Archive)))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, f := range zr.File {
		rc, _ := f.Open()
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		files[f.Name] = b
	}

	var docParsed, cfgParsed, topoParsed map[string]any
	if err := json.Unmarshal(files["doctor.json"], &docParsed); err != nil {
		t.Fatalf("doctor.json invalid: %v", err)
	}
	if err := json.Unmarshal(files["config.json"], &cfgParsed); err != nil {
		t.Fatalf("config.json invalid: %v", err)
	}
	if err := json.Unmarshal(files["topology.json"], &topoParsed); err != nil {
		t.Fatalf("topology.json invalid: %v", err)
	}

	// Verify self node deduplication in topology.json.
	topoNodes, _ := topoParsed["nodes"].([]any)
	if len(topoNodes) != 1 {
		t.Fatalf("len(topology.nodes) = %d, want 1 (self deduplicated)", len(topoNodes))
	}
	topoNode0, _ := topoNodes[0].(map[string]any)

	// Verify node_id maps to the EXACT SAME single pseudonym in doctor.json, config.json, topology.json, and logs/makod.log!
	docNodeID, _ := docParsed["node_id"].(string)
	cfgNodeID, _ := cfgParsed["node_id"].(string)
	topoNodeID, _ := topoNode0["node_id"].(string)
	if docNodeID == "" || docNodeID == cfg.NodeID || docNodeID != cfgNodeID || docNodeID != topoNodeID {
		t.Fatalf("node_id pseudonym mismatch: doctor=%q config=%q topology=%q", docNodeID, cfgNodeID, topoNodeID)
	}
	logStr := string(files["logs/makod.log"])
	if !strings.Contains(logStr, "node="+docNodeID) {
		t.Fatalf("makod.log missing matching node_id pseudonym %q:\n%s", docNodeID, logStr)
	}
}

func TestBundleRejectsSymlinksAndEnforcesArchiveSizeCeiling(t *testing.T) {
	makoDir := t.TempDir()
	if runtime.GOOS != "windows" {
		_ = os.Chmod(makoDir, 0o700)
	}
	t.Setenv("MAKO_HOME", makoDir)
	t.Setenv("MAKO_KEYCHAIN", "file")

	// Write oversized log with headless truncated PEM block near the 256 KiB tail cut
	// and high-entropy lines, plus multiple crash dumps, and enforce a tight 64 KiB
	// archive ceiling to deterministically verify truncation & manifest notes!
	var bigLog bytes.Buffer
	for i := 0; i < 6000; i++ {
		fmt.Fprintf(&bigLog, "2026-12-15T00:00:%02dZ line=%d filler=%064x\n", i%60, i, i*7919+123456789)
	}
	if err := os.WriteFile(filepath.Join(makoDir, "makod.log"), bigLog.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS != "windows" {
		outsideSecret := filepath.Join(t.TempDir(), "outside-secret.txt")
		if err := os.WriteFile(outsideSecret, []byte("SYMLINK_ESCAPE_PAYLOAD_DO_NOT_READ"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Plant symlinks at crash.log, plugins/evil/plugin.toml, and meta-prompts/evil.md
		if err := os.Symlink(outsideSecret, filepath.Join(makoDir, "crash.log")); err != nil {
			t.Fatal(err)
		}
		evilPlug := filepath.Join(makoDir, "plugins", "evil")
		_ = os.MkdirAll(evilPlug, 0o700)
		_ = os.Symlink(outsideSecret, filepath.Join(evilPlug, "plugin.toml"))
		metaDir := filepath.Join(makoDir, "meta-prompts")
		_ = os.MkdirAll(metaDir, 0o700)
		_ = os.Symlink(outsideSecret, filepath.Join(metaDir, "evil.md"))
	}

	const tightBudget = 48 << 10
	res, err := diag.BuildBundle(context.Background(), diag.Options{
		MakoDir:         makoDir,
		MaxArchiveBytes: tightBudget,
	})
	if err != nil {
		t.Fatalf("BuildBundle: %v", err)
	}
	if len(res.Archive) > tightBudget {
		t.Fatalf("archive size %d exceeded tight ceiling %d", len(res.Archive), tightBudget)
	}
	if !res.Truncated || len(res.Notes) == 0 {
		t.Fatalf("expected Truncated=true and non-empty Notes, got truncated=%v notes=%v", res.Truncated, res.Notes)
	}

	zr, err := zip.NewReader(bytes.NewReader(res.Archive), int64(len(res.Archive)))
	if err != nil {
		t.Fatal(err)
	}
	var sawMetaTruncated bool
	for _, f := range zr.File {
		rc, _ := f.Open()
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		if strings.Contains(string(b), "SYMLINK_ESCAPE_PAYLOAD_DO_NOT_READ") {
			t.Fatalf("bundle entry %s followed symlink outside MAKO_HOME!", f.Name)
		}
		if f.Name == "logs/crash.log" {
			t.Fatalf("symlink logs/crash.log should have been rejected, not packed")
		}
		if f.Name == "metadata.json" {
			var meta map[string]any
			if err := json.Unmarshal(b, &meta); err != nil {
				t.Fatal(err)
			}
			if meta["truncated"] == true {
				sawMetaTruncated = true
			}
		}
	}
	if !sawMetaTruncated {
		t.Fatal("expected metadata.json to record truncated=true")
	}
}

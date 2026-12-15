package daemon

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/sys/crashdump"
	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/internal/sys/providervault"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestDaemonDoctorRPCAndRedactedBundleExport(t *testing.T) {
	makoDir := t.TempDir()
	if runtime.GOOS != "windows" {
		if err := os.Chmod(makoDir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("MAKO_HOME", makoDir)
	t.Setenv("MAKO_KEYCHAIN", "file")

	cfg := config.Default()
	cfg.NodeID = "daemon-doc-node-42"
	cfg.Name = "daemon-doc-host"
	cfg.P2P.Disabled = true
	cfg.Discovery = config.Discovery{}

	d := New(cfg, nil)
	d.dir = makoDir

	// Initialize fake keychain vault with a live provider secret and active session secret.
	fakeKC := &keychain.Fake{}
	d.initDecisionStore(makoDir, fakeKC, "")
	liveVaultKey := "live-openai-vault-secret-key-99887766"
	if err := d.providerVault().Set(providervault.ProviderOpenAI, liveVaultKey); err != nil {
		t.Fatal(err)
	}
	liveSessionSecret := "live-session-out-of-band-secret-55443322"
	d.secrets.put("sess-1", nil, []byte(liveSessionSecret), "DEPLOY_SECRET", 5*time.Minute, false)

	// Plant a log file and crash dump containing those live secrets.
	logContent := fmt.Sprintf("vault=%s session_secret=%s\n", liveVaultKey, liveSessionSecret)
	if err := os.WriteFile(filepath.Join(makoDir, "makod.log"), []byte(logContent), 0o600); err != nil {
		t.Fatal(err)
	}
	cg, err := crashdump.Install(crashdump.Options{
		MakoDir:                   makoDir,
		Component:                 "makod",
		Version:                   "0.23.0",
		PID:                       31337,
		DisableRuntimeCrashOutput: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cg.RecordPanic("crash holding "+liveVaultKey, []byte("stack with "+liveSessionSecret)); err != nil {
		t.Fatal(err)
	}
	_ = cg.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan struct{})
	var runErr error
	go func() {
		runErr = d.Run(ctx)
		close(done)
	}()
	defer func() { cancel(); <-done }()

	select {
	case <-d.Ready():
	case <-done:
		t.Fatalf("daemon startup failed: %v", runErr)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	cli, err := client.Dial(ctx, d.Socket())
	if err != nil {
		t.Fatalf("client.Dial: %v", err)
	}
	defer cli.Close()

	rep, err := cli.RunDoctor(ctx, &protocol.RunDoctor{
		ClientVersion:  config.Version,
		ClientRevision: uint32(protocol.Revision),
	})
	if err != nil {
		t.Fatalf("RunDoctor: %v", err)
	}
	if !rep.GetDaemonOnline() {
		t.Fatal("expected DaemonOnline = true")
	}
	if rep.GetNodeId() != cfg.NodeID {
		t.Fatalf("NodeId = %q, want %q", rep.GetNodeId(), cfg.NodeID)
	}
	if len(rep.GetCrashes()) != 1 {
		t.Fatalf("len(Crashes) = %d, want 1", len(rep.GetCrashes()))
	}
	if strings.Contains(rep.GetCrashes()[0].GetSummary(), liveVaultKey) || strings.Contains(rep.GetCrashes()[0].GetPreview(), liveSessionSecret) {
		t.Fatalf("DoctorReport crash summary leaked live secret: %+v", rep.GetCrashes()[0])
	}

	// Test default-directory bundle export (as used by GUI 1-click export).
	resDisk, err := cli.ExportDiagnosticBundle(ctx, &protocol.ExportDiagnosticBundle{
		Anonymize: true,
	})
	if err != nil {
		t.Fatalf("ExportDiagnosticBundle(disk): %v", err)
	}
	if resDisk.GetPath() == "" || resDisk.GetSizeBytes() <= 0 {
		t.Fatalf("expected saved path and non-zero size, got %+v", resDisk)
	}
	diskZip, err := os.ReadFile(resDisk.GetPath())
	if err != nil {
		t.Fatalf("read exported bundle %s: %v", resDisk.GetPath(), err)
	}

	// Test return_bytes bundle export (as used by `mako doctor --bundle`).
	resBytes, err := cli.ExportDiagnosticBundle(ctx, &protocol.ExportDiagnosticBundle{
		Anonymize:   true,
		ReturnBytes: true,
	})
	if err != nil {
		t.Fatalf("ExportDiagnosticBundle(bytes): %v", err)
	}
	if len(resBytes.GetArchive()) == 0 {
		t.Fatal("expected non-empty archive bytes")
	}

	for label, rawZip := range map[string][]byte{"disk": diskZip, "bytes": resBytes.GetArchive()} {
		zr, err := zip.NewReader(bytes.NewReader(rawZip), int64(len(rawZip)))
		if err != nil {
			t.Fatalf("%s: zip.NewReader: %v", label, err)
		}
		for _, f := range zr.File {
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				t.Fatal(err)
			}
			s := string(body)
			for _, secret := range []string{liveVaultKey, liveSessionSecret, cfg.NodeID, cfg.Name} {
				if strings.Contains(s, secret) {
					t.Errorf("%s bundle entry %s leaked %q:\n%s", label, f.Name, secret, s)
				}
			}
			if f.Name == "topology.json" {
				var topo struct {
					Nodes []struct {
						Source string `json:"source"`
					} `json:"nodes"`
				}
				if err := json.Unmarshal(body, &topo); err != nil {
					t.Fatalf("%s: parse topology.json: %v", label, err)
				}
				selfCount := 0
				for _, n := range topo.Nodes {
					if n.Source == "self" {
						selfCount++
					}
				}
				if selfCount != 1 {
					t.Errorf("%s: topology.json self node count = %d, want 1", label, selfCount)
				}
			}
		}
	}

	// Verify RunDoctor with Anonymize: true anonymizes NodeId, NodeName, and MakoHome on the daemon.
	anonRep, err := cli.RunDoctor(ctx, &protocol.RunDoctor{
		ClientVersion:  config.Version,
		ClientRevision: uint32(protocol.Revision),
		Anonymize:      true,
	})
	if err != nil {
		t.Fatalf("RunDoctor(anonymize): %v", err)
	}
	if anonRep.GetNodeId() == cfg.NodeID || anonRep.GetNodeName() == cfg.Name {
		t.Fatalf("RunDoctor(anonymize) leaked raw NodeId=%q or NodeName=%q", anonRep.GetNodeId(), anonRep.GetNodeName())
	}

	// Simulate a cold OS keychain (keys indexed on disk, empty in-memory cache):
	// RunDoctor and ExportDiagnosticBundle MUST make zero OS keychain calls!
	coldKC := &keychain.Fake{Fail: errors.New("cold keychain popup triggered")}
	d.initDecisionStore(makoDir, coldKC, "")
	coldKC.Calls = 0
	if _, err := cli.RunDoctor(ctx, &protocol.RunDoctor{}); err != nil {
		t.Fatalf("RunDoctor with cold keychain: %v", err)
	}
	if _, err := cli.ExportDiagnosticBundle(ctx, &protocol.ExportDiagnosticBundle{ReturnBytes: true}); err != nil {
		t.Fatalf("ExportDiagnosticBundle with cold keychain: %v", err)
	}
	if coldKC.Calls != 0 {
		t.Fatalf("doctor RPCs made %d cold OS keychain calls, want 0", coldKC.Calls)
	}

	// Verify peer and external AHP callers are rejected.
	for _, tc := range []struct {
		name     string
		fromPeer bool
		extCtx   context.Context
	}{
		{name: "peer", fromPeer: true, extCtx: ctx},
		{name: "ahp_external", fromPeer: false, extCtx: withExternalFrontEnd(ctx, true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envDoc, err := protocol.Encode(protocol.TypeRunDoctor, "1", &protocol.RunDoctor{})
			if err != nil {
				t.Fatal(err)
			}
			if err := d.handleRunDoctor(tc.extCtx, nil, envDoc, tc.fromPeer); err == nil {
				t.Fatal("expected handleRunDoctor to reject non-local caller")
			}
			envBun, err := protocol.Encode(protocol.TypeExportDiagnosticBundle, "2", &protocol.ExportDiagnosticBundle{})
			if err != nil {
				t.Fatal(err)
			}
			if err := d.handleExportDiagnosticBundle(tc.extCtx, nil, envBun, tc.fromPeer); err == nil {
				t.Fatal("expected handleExportDiagnosticBundle to reject non-local caller")
			}
		})
	}
}

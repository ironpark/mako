package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	acpinstall "github.com/ironpark/mako/internal/agent/acp/acpinstall"
	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func startMockACPDaemon(t *testing.T, onList func(*protocol.ListExternalACPSessions) *protocol.ExternalACPSessions, onImport func(*protocol.ImportExternalACPSession) *protocol.ImportedExternalACPSession) string {
	return startMockACPDaemonWithRevision(t, protocol.RevisionACPSessionDiscovery, onList, onImport)
}

func startMockACPDaemonWithRevision(t *testing.T, rev int64, onList func(*protocol.ListExternalACPSessions) *protocol.ExternalACPSessions, onImport func(*protocol.ImportExternalACPSession) *protocol.ImportedExternalACPSession) string {
	t.Helper()
	sock := shortTempSock(t)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen %s: %v", sock, err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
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
				s := transport.NewStream(c)
				if _, err := protocol.ReadFrame(s); err != nil {
					return
				}
				_ = s.Send(protocol.TypeWelcome, "", &protocol.Welcome{
					Node: &protocol.Node{Id: "local-acp-node", Name: "acp-node", Revision: rev},
				})
				for {
					env, err := protocol.ReadFrame(s)
					if err != nil {
						return
					}
					switch env.Type() {
					case protocol.TypeListExternalACPSessions:
						req, err := protocol.Body[*protocol.ListExternalACPSessions](env)
						if err != nil {
							_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: err.Error()})
							continue
						}
						_ = s.Send(protocol.TypeExternalACPSessions, env.GetId(), onList(req))
					case protocol.TypeImportExternalACPSession:
						req, err := protocol.Body[*protocol.ImportExternalACPSession](env)
						if err != nil {
							_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: err.Error()})
							continue
						}
						_ = s.Send(protocol.TypeImportedExternalACPSession, env.GetId(), onImport(req))
					default:
						_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected " + string(env.Type())})
					}
				}
			}(conn)
		}
	})
	return sock
}

func TestACPPresetsInstallSessionsAndImportCLI(t *testing.T) {
	makoHome := t.TempDir()
	t.Setenv("MAKO_HOME", makoHome)

	// 1. mako acp presets --json lists all built-in presets, unconfigured initially.
	var out bytes.Buffer
	if err := acpCmd(t.Context(), "", false, "", "", []string{"presets", "--json"}, &out, &out); err != nil {
		t.Fatalf("acp presets --json: %v", err)
	}
	var presets []acpPresetStatusJSON
	if err := json.Unmarshal(out.Bytes(), &presets); err != nil {
		t.Fatalf("unmarshal presets: %v", err)
	}
	if len(presets) < 5 || presets[0].ID != "copilot" || presets[0].Configured {
		t.Fatalf("unexpected presets list: %+v", presets)
	}

	// 2. mako acp presets --add copilot writes config.json and rejects duplicates without --force.
	out.Reset()
	if err := acpCmd(t.Context(), "", false, "", "", []string{"presets", "--add", "copilot"}, &out, &out); err != nil {
		t.Fatalf("acp presets --add copilot: %v", err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if ag, ok := cfg.Agents["copilot"]; !ok || !ag.IsACP() || !slices.Equal(ag.Command, []string{"copilot", "--acp"}) {
		t.Fatalf("configured copilot agent = (%+v, %v)", ag, ok)
	}
	if err := acpCmd(t.Context(), "", false, "", "", []string{"presets", "--add", "copilot"}, &out, &out); err == nil {
		t.Fatal("duplicate acp presets --add without --force should fail")
	}

	// 3. mako acp install verifies SHA-256, rejects mismatch without leaving files, and --configure updates config.json.
	payload := []byte("#!/bin/sh\necho goose-acp\n")
	sum := sha256.Sum256(payload)
	validSHA := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	binDir := filepath.Join(makoHome, "bin")
	out.Reset()
	err = acpCmd(t.Context(), "", false, "", "", []string{
		"install", "goose-acp",
		"--url", srv.URL + "/goose",
		"--sha256", strings.Repeat("0", 64),
		"--dir", binDir,
	}, &out, &out)
	if !errors.Is(err, acpinstall.ErrChecksumMismatch) {
		t.Fatalf("acp install mismatch err = %v, want ErrChecksumMismatch", err)
	}
	if entries, rerr := os.ReadDir(binDir); rerr != nil || len(entries) != 0 {
		t.Fatalf("expected empty %s after checksum mismatch, got err=%v entries=%v", binDir, rerr, entries)
	}

	out.Reset()
	if err := acpCmd(t.Context(), "", false, "", "", []string{
		"install", "goose-acp",
		"--url", srv.URL + "/goose",
		"--sha256", validSHA,
		"--dir", binDir,
		"--configure",
		"--json",
	}, &out, &out); err != nil {
		t.Fatalf("acp install valid: %v", err)
	}
	cfg, err = config.Load()
	if err != nil {
		t.Fatal(err)
	}
	gooseCfg, ok := cfg.Agents["goose-acp"]
	if !ok || !gooseCfg.IsACP() || len(gooseCfg.Command) != 2 || gooseCfg.Command[1] != "acp" {
		t.Fatalf("configured goose-acp after install = (%+v, %v)", gooseCfg, ok)
	}
	if _, err := os.Stat(gooseCfg.Command[0]); err != nil {
		t.Fatalf("installed goose binary missing at %s: %v", gooseCfg.Command[0], err)
	}

	// 4. mako acp sessions & mako acp import communicate with daemon RPCs cleanly
	// (including agent:profile and --profile propagation).
	projDir := t.TempDir()
	var lastListProfile, lastImportProfile string
	sock := startMockACPDaemon(t,
		func(req *protocol.ListExternalACPSessions) *protocol.ExternalACPSessions {
			lastListProfile = req.GetProfile()
			return &protocol.ExternalACPSessions{
				Agent:           req.GetAgent(),
				Profile:         req.GetProfile(),
				ProtocolVersion: "v1",
				Sessions: []*protocol.ExternalACPSession{
					{
						AcpSessionId:    "ext-sess-77",
						Cwd:             projDir,
						Title:           "External Copilot Turn",
						AlreadyImported: false,
					},
				},
			}
		},
		func(req *protocol.ImportExternalACPSession) *protocol.ImportedExternalACPSession {
			lastImportProfile = req.GetProfile()
			return &protocol.ImportedExternalACPSession{
				Session: &protocol.SessionInfo{
					Id:        "mako-imp-77",
					NodeId:    "local-acp-node",
					Agent:     req.GetAgent(),
					Profile:   req.GetProfile(),
					Project:   projDir,
					AutoTitle: "External Copilot Turn",
					State:     protocol.StateStopped,
				},
				AlreadyExisted: false,
			}
		},
	)

	out.Reset()
	if err := acpCmd(t.Context(), sock, false, "", "", []string{"sessions", "copilot"}, &out, &out); err != nil {
		t.Fatalf("acp sessions: %v", err)
	}
	if lastListProfile != "" || !strings.Contains(out.String(), "ext-sess-77") || !strings.Contains(out.String(), "External Copilot Turn") {
		t.Fatalf("acp sessions table output = %q (profile=%q)", out.String(), lastListProfile)
	}

	out.Reset()
	if err := acpCmd(t.Context(), sock, false, "", "", []string{"sessions", "copilot:work", "--json"}, &out, &out); err != nil {
		t.Fatalf("acp sessions copilot:work --json: %v", err)
	}
	if lastListProfile != "work" || !strings.Contains(out.String(), `"profile": "work"`) {
		t.Fatalf("acp sessions copilot:work output = %q (lastListProfile=%q)", out.String(), lastListProfile)
	}

	out.Reset()
	if err := acpCmd(t.Context(), sock, false, "", "", []string{"sessions", "copilot", "--profile", "staging", "--json"}, &out, &out); err != nil {
		t.Fatalf("acp sessions --profile staging: %v", err)
	}
	if lastListProfile != "staging" || !strings.Contains(out.String(), `"profile": "staging"`) {
		t.Fatalf("acp sessions --profile staging output = %q (lastListProfile=%q)", out.String(), lastListProfile)
	}

	if err := acpCmd(t.Context(), sock, false, "", "", []string{"sessions", "copilot:work", "--profile", "other"}, &out, &out); err == nil {
		t.Fatal("expected error on conflicting agent:profile and --profile")
	}

	out.Reset()
	if err := acpCmd(t.Context(), sock, false, "", "", []string{"import", "copilot:work", "ext-sess-77", "--add-dir", projDir, "--json"}, &out, &out); err != nil {
		t.Fatalf("acp import copilot:work --json: %v", err)
	}
	if lastImportProfile != "work" || !strings.Contains(out.String(), `"session_id": "mako-imp-77"`) || !strings.Contains(out.String(), `"profile": "work"`) {
		t.Fatalf("acp import --json output = %q (lastImportProfile=%q)", out.String(), lastImportProfile)
	}
}

func TestACPInstallDefaultBinDiscoveryForceGuardAndRevisionGate(t *testing.T) {
	makoHome := t.TempDir()
	t.Setenv("MAKO_HOME", makoHome)
	// Isolate PATH so default bin discovery is tested without system PATH entries.
	t.Setenv("PATH", t.TempDir())

	rawBin := []byte("#!/bin/sh\necho custom-acp-bin\n")
	rawSum := sha256.Sum256(rawBin)
	rawSHA := hex.EncodeToString(rawSum[:])

	exeName := acpinstall.ExecutableNameForOS("claude-code-acp", runtime.GOOS)
	var tarBuf bytes.Buffer
	gz := gzip.NewWriter(&tarBuf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "bin/" + exeName, Mode: 0o755, Size: int64(len(rawBin))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(rawBin); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	tarBytes := tarBuf.Bytes()
	tarSum := sha256.Sum256(tarBytes)
	tarSHA := hex.EncodeToString(tarSum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/claude-code-acp.tar.gz":
			_, _ = w.Write(tarBytes)
		default:
			_, _ = w.Write(rawBin)
		}
	}))
	defer srv.Close()

	// 1. Install preset into default <MAKO_HOME>/bin WITHOUT --configure or --dir:
	// preset.Installed() and `mako acp presets --json` must immediately report installed=true,
	// and archive vs binary SHA-256/bytes must be distinct and unambiguous.
	var out bytes.Buffer
	if err := acpCmd(t.Context(), "", false, "", "", []string{
		"install", "claude-acp",
		"--url", srv.URL + "/claude-code-acp.tar.gz",
		"--sha256", tarSHA,
		"--json",
	}, &out, &out); err != nil {
		t.Fatalf("acp install default dir: %v", err)
	}
	var instRes map[string]any
	if err := json.Unmarshal(out.Bytes(), &instRes); err != nil {
		t.Fatalf("unmarshal install json: %v", err)
	}
	if instRes["archive_sha256"] != tarSHA || instRes["binary_sha256"] != rawSHA {
		t.Fatalf("archive/binary sha256 mismatch: %+v", instRes)
	}
	if int64(instRes["binary_bytes"].(float64)) != int64(len(rawBin)) || int64(instRes["archive_bytes"].(float64)) != int64(len(tarBytes)) {
		t.Fatalf("archive/binary bytes mismatch: %+v", instRes)
	}
	preset, ok := agentspec.LookupACPPreset("claude-acp")
	if !ok || !preset.Installed() {
		t.Fatalf("preset claude-acp should be installed in default mako bin dir without --configure")
	}

	// 2. --configure refuses to clobber built-in agents ("claude") or existing
	// configured agents (preserving Env/Profiles) unless --force is passed.
	out.Reset()
	if err := acpCmd(t.Context(), "", false, "", "", []string{
		"install", "claude",
		"--url", srv.URL + "/claude",
		"--sha256", rawSHA,
		"--configure",
	}, &out, &out); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("expected built-in agent overwrite refusal without --force, got %v", err)
	}

	if _, err := config.Edit(config.EditOptions{}, func(doc *config.Document) (config.MergeReport, error) {
		doc.Config.Agents = map[string]agentspec.Agent{
			"goose-acp": {
				Command:  []string{"goose", "acp"},
				Env:      map[string]string{"KEEP_ME": "secret"},
				Profiles: []agentspec.Profile{{Name: "fast", Model: "gpt-5"}},
				Protocol: agentspec.ProtocolACP,
			},
		}
		doc.MarkAgent("goose-acp")
		return config.MergeReport{}, nil
	}); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	if err := acpCmd(t.Context(), "", false, "", "", []string{
		"install", "goose-acp",
		"--url", srv.URL + "/goose",
		"--sha256", rawSHA,
		"--configure",
	}, &out, &out); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("expected existing agent overwrite refusal without --force, got %v", err)
	}
	cfgAfterRefusal, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfgAfterRefusal.Agents["goose-acp"].Env["KEEP_ME"] != "secret" || len(cfgAfterRefusal.Agents["goose-acp"].Profiles) != 1 {
		t.Fatalf("existing goose-acp config was clobbered without --force: %+v", cfgAfterRefusal.Agents["goose-acp"])
	}

	// Passing --force explicitly allows replacing the configured agent entry.
	out.Reset()
	if err := acpCmd(t.Context(), "", false, "", "", []string{
		"install", "goose-acp",
		"--url", srv.URL + "/goose",
		"--sha256", rawSHA,
		"--configure",
		"--force",
	}, &out, &out); err != nil {
		t.Fatalf("acp install --configure --force: %v", err)
	}

	// 3. Dynamic completion items for `acp install <TAB>` and `acp presets --add <TAB>`
	// match agentspec.ACPPresets().
	gotInstall := itemValues(complete([]string{"acp", "install"}, ""))
	gotAdd := itemValues(complete([]string{"acp", "presets", "--add"}, ""))
	for _, p := range agentspec.ACPPresets() {
		if !slices.Contains(gotInstall, p.ID) {
			t.Fatalf("acp install completion %v missing preset %q", gotInstall, p.ID)
		}
		if !slices.Contains(gotAdd, p.ID) {
			t.Fatalf("acp presets --add completion %v missing preset %q", gotAdd, p.ID)
		}
	}

	// 4. Outdated daemon (< RevisionACPSessionDiscovery) is rejected by CLI revision gate
	// before sending ListExternalACPSessions or ImportExternalACPSession.
	rpcCalled := false
	oldSock := startMockACPDaemonWithRevision(t, protocol.RevisionACPSessionDiscovery-1,
		func(*protocol.ListExternalACPSessions) *protocol.ExternalACPSessions {
			rpcCalled = true
			return &protocol.ExternalACPSessions{}
		},
		func(*protocol.ImportExternalACPSession) *protocol.ImportedExternalACPSession {
			rpcCalled = true
			return &protocol.ImportedExternalACPSession{}
		},
	)
	for _, subArgs := range [][]string{
		{"sessions", "copilot"},
		{"import", "copilot", "ext-1"},
	} {
		out.Reset()
		err := acpCmd(t.Context(), oldSock, false, "", "", subArgs, &out, &out)
		if err == nil || !strings.Contains(err.Error(), "protocol revision") {
			t.Fatalf("expected revision gate error for %v, got %v", subArgs, err)
		}
	}
	if rpcCalled {
		t.Fatal("RPC sent to outdated daemon despite revision gate")
	}
}

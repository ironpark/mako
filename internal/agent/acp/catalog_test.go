package acp

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec/spec"
)

func TestCatalogCacheRoundTripAndInvalidation(t *testing.T) {
	dir := t.TempDir()
	want := []agent.ModelInfo{
		{ID: "model-alpha", Name: "Model Alpha", Efforts: []string{"low", "high"}},
		{ID: "model-beta", Name: "Model Beta", Efforts: []string{"low", "high"}},
	}

	if err := SaveCatalog(dir, "copilot", "key-v1", want); err != nil {
		t.Fatalf("SaveCatalog: %v", err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(CatalogPath(dir))
		if err != nil {
			t.Fatalf("stat catalog: %v", err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("catalog mode = %o, want 0600", fi.Mode().Perm())
		}
	}

	got, ok := LoadCatalog(dir, "copilot", "key-v1", time.Hour)
	if !ok || len(got) != 2 || got[0].ID != "model-alpha" || got[0].Name != "Model Alpha" || len(got[0].Efforts) != 2 {
		t.Fatalf("LoadCatalog = (%+v, %v), want %+v", got, ok, want)
	}

	// Mismatched key invalidates cache automatically.
	if _, ok := LoadCatalog(dir, "copilot", "key-v2", time.Hour); ok {
		t.Fatal("expected cache miss on mismatched key")
	}

	// Empty expectedKey fails closed (never acts as a wildcard).
	if gotAny, ok := LoadCatalog(dir, "copilot", "", time.Hour); ok || len(gotAny) != 0 {
		t.Fatalf("LoadCatalog(empty key) = (%+v, %v), want (nil, false)", gotAny, ok)
	}

	// SaveCatalog fails closed on empty dir, agent name, or key.
	if err := SaveCatalog(dir, "copilot", "", want); err == nil {
		t.Fatal("SaveCatalog(empty key) = nil, want error")
	}
	if err := SaveCatalog("", "copilot", "key-v1", want); err == nil {
		t.Fatal("SaveCatalog(empty dir) = nil, want error")
	}
	if err := SaveCatalog(dir, "", "key-v1", want); err == nil {
		t.Fatal("SaveCatalog(empty agent) = nil, want error")
	}

	// Mutating returned slice must not affect subsequent reads.
	got[0].Efforts[0] = "tampered"
	again, ok := LoadCatalog(dir, "copilot", "key-v1", time.Hour)
	if !ok || again[0].Efforts[0] != "low" {
		t.Fatalf("mutated slice leaked: %+v", again)
	}

	// Corrupt cache file fails closed and recovers on next SaveCatalog.
	if err := os.WriteFile(filepath.Join(dir, CatalogFile), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := LoadCatalog(dir, "copilot", "key-v1", time.Hour); ok {
		t.Fatal("expected cache miss on corrupt JSON")
	}
	if err := SaveCatalog(dir, "copilot", "key-v2", want[:1]); err != nil {
		t.Fatalf("SaveCatalog after corruption: %v", err)
	}
	recovered, ok := LoadCatalog(dir, "copilot", "key-v2", time.Hour)
	if !ok || len(recovered) != 1 || recovered[0].ID != "model-alpha" {
		t.Fatalf("recovered = (%+v, %v), want 1 model", recovered, ok)
	}

	// Empty verified probe results are cached distinctly so agents without
	// model configOptions do not re-probe on every lookup.
	if err := SaveCatalog(dir, "no-models-acp", "key-empty", nil); err != nil {
		t.Fatalf("SaveCatalog(empty): %v", err)
	}
	emptyGot, emptyOK := LoadCatalogWithEmptyTTL(dir, "no-models-acp", "key-empty", time.Hour, time.Minute)
	if !emptyOK || len(emptyGot) != 0 {
		t.Fatalf("LoadCatalog(empty) = (%+v, %v), want (nil, true)", emptyGot, emptyOK)
	}
}

func TestCatalogCacheKeyNormalizationAndIsolation(t *testing.T) {
	// Stdio backward-compatible key format (no \x00transport= suffix).
	stdioKey := CatalogCacheKey(CatalogKeyInput{
		Command: []string{"/nonexistent/acp-agent", "--acp"},
		ACP:     &spec.ACPSettings{Version: "2", Transport: "stdio"},
	})
	wantStdio := "/nonexistent/acp-agent\x00--acp\x00ver=v2\x00auth=\x00iso=0\x00sb=\x00env="
	if stdioKey != wantStdio {
		t.Fatalf("stdio key = %q, want %q", stdioKey, wantStdio)
	}
	if strings.Contains(stdioKey, "\x00transport=") {
		t.Fatalf("stdio key unexpectedly contains transport suffix: %q", stdioKey)
	}

	// Version/transport/endpoint normalization equivalence.
	k1 := CatalogCacheKey(CatalogKeyInput{
		ACP: &spec.ACPSettings{
			Version:    " 1 ",
			Transport:  "websocket",
			Endpoint:   " ws://user:secretpass@127.0.0.1:8080/acp?token=tok123 ",
			AuthMethod: " bearer ",
		},
		Env: map[string]string{
			"OPENAI_BASE_URL": "https://secret.example.com/v1",
			"AGENT_MAKO_ID":   "session-a",
		},
	})
	k2 := CatalogCacheKey(CatalogKeyInput{
		ACP: &spec.ACPSettings{
			Version:    spec.ACPVersion1,
			Transport:  spec.ACPTransportWS,
			Endpoint:   "ws://user:secretpass@127.0.0.1:8080/acp?token=tok123",
			AuthMethod: "bearer",
		},
		Env: map[string]string{
			"OPENAI_BASE_URL": "https://secret.example.com/v1",
			"AGENT_MAKO_ID":   "session-b", // session-scoped env ignored
		},
	})
	if k1 != k2 {
		t.Fatalf("normalized equivalent inputs produced different keys:\n1=%q\n2=%q", k1, k2)
	}
	for _, secret := range []string{"secretpass", "tok123", "https://secret.example.com/v1"} {
		if strings.Contains(k1, secret) {
			t.Fatalf("catalog key leaked %q: %q", secret, k1)
		}
	}

	// Each identity dimension changes the key.
	base := CatalogKeyInput{
		ACP: &spec.ACPSettings{
			Version:    spec.ACPVersion2,
			Transport:  spec.ACPTransportHTTP,
			Endpoint:   "http://127.0.0.1:8080/acp",
			AuthMethod: "oauth",
		},
		Sandbox:     spec.SandboxWorkspace,
		Env:         map[string]string{"API_BASE": "https://a.example"},
		IsolateHome: false,
	}
	baseKey := CatalogCacheKey(base)
	for name, mod := range map[string]CatalogKeyInput{
		"endpoint":    {ACP: &spec.ACPSettings{Version: spec.ACPVersion2, Transport: spec.ACPTransportHTTP, Endpoint: "http://127.0.0.1:9090/acp", AuthMethod: "oauth"}, Sandbox: base.Sandbox, Env: base.Env},
		"transport":   {ACP: &spec.ACPSettings{Version: spec.ACPVersion2, Transport: spec.ACPTransportWS, Endpoint: base.ACP.Endpoint, AuthMethod: "oauth"}, Sandbox: base.Sandbox, Env: base.Env},
		"version":     {ACP: &spec.ACPSettings{Version: spec.ACPVersion1, Transport: spec.ACPTransportHTTP, Endpoint: base.ACP.Endpoint, AuthMethod: "oauth"}, Sandbox: base.Sandbox, Env: base.Env},
		"auth":        {ACP: &spec.ACPSettings{Version: spec.ACPVersion2, Transport: spec.ACPTransportHTTP, Endpoint: base.ACP.Endpoint, AuthMethod: "bearer"}, Sandbox: base.Sandbox, Env: base.Env},
		"sandbox":     {ACP: base.ACP, Sandbox: spec.SandboxWorkspaceSSH, Env: base.Env},
		"env":         {ACP: base.ACP, Sandbox: base.Sandbox, Env: map[string]string{"API_BASE": "https://b.example"}},
		"isolateHome": {ACP: base.ACP, Sandbox: base.Sandbox, Env: base.Env, IsolateHome: true},
	} {
		if got := CatalogCacheKey(mod); got == baseKey {
			t.Errorf("changing %s did not change CatalogCacheKey: %q", name, got)
		}
	}
}

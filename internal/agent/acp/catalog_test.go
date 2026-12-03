package acp

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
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

	// Empty expectedKey accepts any fresh entry (used by unlinked GUI fallback).
	if gotAny, ok := LoadCatalog(dir, "copilot", "", time.Hour); !ok || len(gotAny) != 2 {
		t.Fatalf("LoadCatalog(empty key) = (%+v, %v), want 2 models", gotAny, ok)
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

//go:build unix

package agy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

// A cache-only catalog runs no agy: of a cold cache it lists nothing, and
// of a warm one what agy last listed.
func TestACacheOnlyCatalogRunsNoAgy(t *testing.T) {
	bin := t.TempDir()
	runs := filepath.Join(t.TempDir(), "runs")
	script := "#!/bin/sh\necho run >> '" + runs + "'\nprintf 'gemini-4-neon-high\\tGemini 4 Neon (High)\\n'\n"
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(bin, "agy")
	ran := func() int {
		b, _ := os.ReadFile(runs)
		return strings.Count(string(b), "run")
	}
	a := New()
	env := map[string]string{"HOME": t.TempDir()}

	got, err := a.Catalog(t.Context(), agent.CatalogRequest{Program: program, Env: env, Mode: agent.CatalogCacheOnly})
	if err != nil || len(got) != 0 || ran() != 0 {
		t.Fatalf("cache-only, cold: %v, %v; agy ran %d times", got, err, ran())
	}
	// A request that names no mode is cache-only.
	if got, err = a.Catalog(t.Context(), agent.CatalogRequest{Program: program, Env: env}); err != nil || len(got) != 0 || ran() != 0 {
		t.Fatalf("zero request, cold: %v, %v; agy ran %d times", got, err, ran())
	}
	if got, err = a.Catalog(t.Context(), agent.CatalogRequest{Program: program, Env: env, Mode: agent.CatalogCached}); err != nil || len(got) != 1 || ran() != 1 {
		t.Fatalf("cached, cold: %v, %v; agy ran %d times", got, err, ran())
	}
	if got, err = a.Catalog(t.Context(), agent.CatalogRequest{Program: program, Env: env, Mode: agent.CatalogCacheOnly}); err != nil || len(got) != 1 || ran() != 1 {
		t.Fatalf("cache-only, warm: %v, %v; agy ran %d times", got, err, ran())
	}
}

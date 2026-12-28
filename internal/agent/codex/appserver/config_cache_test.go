package appserver

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestReadConfigModelEffortCacheAndInvalidation(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{"CODEX_HOME": dir}
	cfgPath := filepath.Join(dir, "config.toml")

	// Missing file returns empty without parsing.
	before := sharedCodexTOMLCache.parses.Load()
	if m, e := ReadConfigModelEffort([]string{"codex"}, env); m != "" || e != "" {
		t.Fatalf("missing config.toml = (%q, %q), want empty", m, e)
	}
	if got := sharedCodexTOMLCache.parses.Load() - before; got != 0 {
		t.Fatalf("missing config.toml caused %d parses, want 0", got)
	}

	// First read parses once; repeated calls hit cache with zero additional parses.
	v1 := "model = \"gpt-5.4\"\nmodel_reasoning_effort = \"high\"\n"
	if err := os.WriteFile(cfgPath, []byte(v1), 0o600); err != nil {
		t.Fatal(err)
	}
	before = sharedCodexTOMLCache.parses.Load()
	for range 20 {
		m, e := ReadConfigModelEffort([]string{"codex"}, env)
		if m != "gpt-5.4" || e != "high" {
			t.Fatalf("ReadConfigModelEffort(v1) = (%q, %q), want (gpt-5.4, high)", m, e)
		}
	}
	if got := sharedCodexTOMLCache.parses.Load() - before; got != 1 {
		t.Fatalf("parses across 20 unchanged calls = %d, want 1", got)
	}

	// Shared cache also serves ReadHomeConfigAuth without re-parsing.
	if mp, cs, ok := ReadHomeConfigAuth(env); !ok || mp != "" || cs != "" {
		t.Fatalf("ReadHomeConfigAuth(v1) = (%q, %q, %v), want empty/true", mp, cs, ok)
	}
	if got := sharedCodexTOMLCache.parses.Load() - before; got != 1 {
		t.Fatalf("ReadHomeConfigAuth re-parsed cached config.toml: parses=%d", got)
	}

	// In-place edit with bumped mtime invalidates immediately.
	fi1, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	v2 := "model = \"gpt-6.0\"\nmodel_reasoning_effort = \"xhigh\"\n"
	if err := os.WriteFile(cfgPath, []byte(v2), 0o600); err != nil {
		t.Fatal(err)
	}
	later := fi1.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(cfgPath, later, later); err != nil {
		t.Fatal(err)
	}
	if m, e := ReadConfigModelEffort([]string{"codex"}, env); m != "gpt-6.0" || e != "xhigh" {
		t.Fatalf("ReadConfigModelEffort(v2) = (%q, %q), want (gpt-6.0, xhigh)", m, e)
	}
	if got := sharedCodexTOMLCache.parses.Load() - before; got != 2 {
		t.Fatalf("parses after edit = %d, want 2", got)
	}

	// Atomic rename with identical size AND identical mtime invalidates via os.SameFile.
	fi2, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	v3 := "model = \"gpt-6.1\"\nmodel_reasoning_effort = \"xhigh\"\n"
	if len(v3) != len(v2) {
		t.Fatalf("test setup: len(v3)=%d != len(v2)=%d", len(v3), len(v2))
	}
	tmpPath := filepath.Join(dir, ".config.toml.tmp")
	if err := os.WriteFile(tmpPath, []byte(v3), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmpPath, fi2.ModTime(), fi2.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpPath, cfgPath); err != nil {
		t.Fatal(err)
	}
	if m, e := ReadConfigModelEffort([]string{"codex"}, env); m != "gpt-6.1" || e != "xhigh" {
		t.Fatalf("ReadConfigModelEffort(atomic rename same mtime/size) = (%q, %q), want (gpt-6.1, xhigh)", m, e)
	}
	if got := sharedCodexTOMLCache.parses.Load() - before; got != 3 {
		t.Fatalf("parses after atomic rename = %d, want 3", got)
	}

	// Unparseable TOML is cached so repeated calls do not re-parse broken files,
	// and fixing the file immediately recovers.
	if err := os.WriteFile(cfgPath, []byte("model = [broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	later = later.Add(2 * time.Second)
	if err := os.Chtimes(cfgPath, later, later); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if m, e := ReadConfigModelEffort([]string{"codex"}, env); m != "" || e != "" {
			t.Fatalf("broken TOML returned (%q, %q), want empty", m, e)
		}
		if _, _, ok := ReadHomeConfigAuth(env); ok {
			t.Fatal("broken TOML ReadHomeConfigAuth = ok, want false")
		}
	}
	if got := sharedCodexTOMLCache.parses.Load() - before; got != 4 {
		t.Fatalf("parses across 10 calls on broken TOML = %d, want 4", got)
	}

	// Delete file -> immediately returns empty; recreate with same mtime/size as v3 -> re-parses.
	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}
	if m, e := ReadConfigModelEffort([]string{"codex"}, env); m != "" || e != "" {
		t.Fatalf("deleted config.toml = (%q, %q), want empty", m, e)
	}
	if err := os.WriteFile(cfgPath, []byte(v3), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(cfgPath, fi2.ModTime(), fi2.ModTime()); err != nil {
		t.Fatal(err)
	}
	if m, e := ReadConfigModelEffort([]string{"codex"}, env); m != "gpt-6.1" || e != "xhigh" {
		t.Fatalf("recreated config.toml = (%q, %q), want (gpt-6.1, xhigh)", m, e)
	}
	if got := sharedCodexTOMLCache.parses.Load() - before; got != 5 {
		t.Fatalf("parses after delete+recreate = %d, want 5", got)
	}

	// Profile config file (<profile>.config.toml) is also cached and invalidated on edit.
	profPath := filepath.Join(dir, "fast.config.toml")
	if err := os.WriteFile(profPath, []byte("model = \"gpt-mini\"\nmodel_reasoning_effort = \"low\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	beforeProf := sharedCodexTOMLCache.parses.Load()
	for range 10 {
		m, e := ReadConfigModelEffort([]string{"codex", "-p", "fast"}, env)
		if m != "gpt-mini" || e != "low" {
			t.Fatalf("ReadConfigModelEffort(-p fast) = (%q, %q), want (gpt-mini, low)", m, e)
		}
	}
	if got := sharedCodexTOMLCache.parses.Load() - beforeProf; got != 1 {
		t.Fatalf("profile parses across 10 unchanged calls = %d, want 1", got)
	}
	if err := os.WriteFile(profPath, []byte("model = \"gpt-nano\"\nmodel_reasoning_effort = \"minimal\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	later = later.Add(2 * time.Second)
	if err := os.Chtimes(profPath, later, later); err != nil {
		t.Fatal(err)
	}
	if m, e := ReadConfigModelEffort([]string{"codex", "-p", "fast"}, env); m != "gpt-nano" || e != "minimal" {
		t.Fatalf("ReadConfigModelEffort(-p fast updated) = (%q, %q), want (gpt-nano, minimal)", m, e)
	}
}

func TestReadConfigModelEffortSymlinkRetargetInvalidatesCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on windows")
	}
	dir := t.TempDir()
	env := map[string]string{"CODEX_HOME": dir}
	targetA := filepath.Join(dir, "a.toml")
	targetB := filepath.Join(dir, "b.toml")
	bodyA := "model = \"gpt-a\"\nmodel_reasoning_effort = \"low\"\n"
	bodyB := "model = \"gpt-b\"\nmodel_reasoning_effort = \"low\"\n"
	ts := time.Now().Truncate(time.Second)
	for _, tc := range []struct {
		path, body string
	}{{targetA, bodyA}, {targetB, bodyB}} {
		if err := os.WriteFile(tc.path, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(tc.path, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	linkPath := filepath.Join(dir, "config.toml")
	if err := os.Symlink(targetA, linkPath); err != nil {
		t.Fatal(err)
	}
	if m, e := ReadConfigModelEffort([]string{"codex"}, env); m != "gpt-a" || e != "low" {
		t.Fatalf("symlink -> A: (%q, %q), want (gpt-a, low)", m, e)
	}
	if err := os.Remove(linkPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetB, linkPath); err != nil {
		t.Fatal(err)
	}
	if m, e := ReadConfigModelEffort([]string{"codex"}, env); m != "gpt-b" || e != "low" {
		t.Fatalf("symlink -> B (identical size/mtime): (%q, %q), want (gpt-b, low)", m, e)
	}
}

func TestReadConfigModelEffortConcurrentReadsAndEdits(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{"CODEX_HOME": dir}
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("model = \"gpt-0\"\nmodel_reasoning_effort = \"medium\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 1; i <= 40; i++ {
			tmp := filepath.Join(dir, fmt.Sprintf(".tmp-%d", i))
			body := fmt.Sprintf("model = \"gpt-%d\"\nmodel_reasoning_effort = \"high\"\n", i)
			if err := os.WriteFile(tmp, []byte(body), 0o600); err == nil {
				_ = os.Rename(tmp, cfgPath)
			}
		}
	})
	for range 4 {
		wg.Go(func() {
			for range 100 {
				m, e := ReadConfigModelEffort([]string{"codex"}, env)
				if m == "" || e == "" {
					t.Errorf("unexpected empty result during atomic renames: (%q, %q)", m, e)
					return
				}
				_, _, _ = ReadHomeConfigAuth(env)
			}
		})
	}
	wg.Wait()
}

func BenchmarkReadConfigModelEffort(b *testing.B) {
	dir := b.TempDir()
	env := map[string]string{"CODEX_HOME": dir}
	body := `
model = "gpt-5.4"
model_reasoning_effort = "high"

[mcp_servers.alpha]
command = "node"
args = ["server.js", "--port", "8080"]

[profiles.fast]
model = "gpt-5.4-mini"
model_reasoning_effort = "low"
`
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
		b.Fatal(err)
	}
	// Warm the cache.
	if m, e := ReadConfigModelEffort([]string{"codex"}, env); m != "gpt-5.4" || e != "high" {
		b.Fatalf("warmup = (%q, %q)", m, e)
	}
	b.ReportAllocs()
	for b.Loop() {
		m, e := ReadConfigModelEffort([]string{"codex"}, env)
		if m != "gpt-5.4" || e != "high" {
			b.Fatalf("got (%q, %q)", m, e)
		}
	}
}

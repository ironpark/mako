package resolver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	wasmtime "github.com/ironpark/wasmtime-pure-go"

	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/dev/zed"
	"github.com/ironpark/mako/internal/dev/zedhost"
)

func TestMain(m *testing.M) {
	if zedhost.MaybeRunWorker() {
		return
	}
	os.Exit(m.Run())
}

func TestResolveConfigured(t *testing.T) {
	off := false
	r := &Resolver{Extensions: t.TempDir(), Work: t.TempDir()}
	got := r.Resolve(t.Context(), map[string]mcp.Server{
		"b":   {Command: &mcp.Command{Path: "/bin/b", Args: []string{"x"}}},
		"a":   {Command: &mcp.Command{Path: "/bin/a"}},
		"off": {Enabled: &off, Command: &mcp.Command{Path: "/bin/off"}},
		"ext": {}, // no extension has it
	})
	if len(got) != 2 || got[0].ID != "a" || got[1].ID != "b" || got[1].Args[0] != "x" {
		t.Fatalf("Resolve = %+v", got)
	}
}

func TestSettingsFor(t *testing.T) {
	s, _ := settingsFor("context_servers", mcp.Server{Settings: json.RawMessage(`{"k":1}`)})
	if s != `{"settings":{"k":1}}` {
		t.Errorf("settings %s", s)
	}
	if s, _ := settingsFor("context_servers", mcp.Server{}); s != `{"settings":null}` {
		t.Errorf("settings %s", s)
	}
	if s, _ := settingsFor("lsp", mcp.Server{}); s != "" {
		t.Errorf("lsp settings %q", s)
	}
}

// TestResolveExtensions resolves the servers of the extensions under
// $MAKO_ZED_EXTENSIONS, twice, the second from the cache.
func TestResolveExtensions(t *testing.T) {
	dir := os.Getenv("MAKO_ZED_EXTENSIONS")
	if dir == "" {
		t.Skip("MAKO_ZED_EXTENSIONS names no directory of extensions")
	}
	r := &Resolver{Extensions: dir, Work: t.TempDir()}
	servers := map[string]mcp.Server{
		"mcp-server-brave-search": {Settings: json.RawMessage(`{"brave_api_key":"k"}`)},
		"postgres-context-server": {Settings: json.RawMessage(`{"database_url":"postgres://x"}`)},
	}
	first := r.Resolve(t.Context(), servers)
	if len(first) == 0 {
		t.Fatal("nothing resolved")
	}
	for _, l := range first {
		t.Logf("%s: %s %q %v", l.ID, l.Command, l.Args, l.Env)
	}
	second := r.Resolve(t.Context(), servers)
	if len(second) != len(first) {
		t.Fatalf("second Resolve gave %d, first %d", len(second), len(first))
	}
}

func writeFakeExtension(t *testing.T, extsDir, extID, serverID string) {
	t.Helper()
	dir := filepath.Join(extsDir, extID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "id = \"" + extID + "\"\nname = \"" + extID + "\"\nversion = \"1.0.0\"\n\n[context_servers." + serverID + "]\n"
	if err := os.WriteFile(filepath.Join(dir, "extension.toml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestResolveWaitsForContext(t *testing.T) {
	extsDir := t.TempDir()
	writeFakeExtension(t, extsDir, "ext-a", "srv-a")
	r := &Resolver{Extensions: extsDir, Work: t.TempDir()}

	// Hold extension "ext-a"'s turn lock to simulate an in-flight resolution.
	turnA := r.serverTurn("ext-a")
	turnA <- struct{}{}
	defer func() { <-turnA }()

	// Static server "b" resolves immediately without blocking on "srv-a" when not requested.
	ctxStatic, cancelStatic := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancelStatic()
	gotStatic := r.ResolveOnly(ctxStatic, map[string]mcp.Server{"b": {Command: &mcp.Command{Path: "/bin/b"}}}, []string{"b"})
	if len(gotStatic) != 1 || gotStatic[0].ID != "b" {
		t.Fatalf("static ResolveOnly while srv-a busy = %+v", gotStatic)
	}

	// Uncached "srv-a" waits on its turn and gives up when ctx expires.
	ctxA, cancelA := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancelA()
	got := r.Resolve(ctxA, map[string]mcp.Server{
		"srv-a": {},
		"b":     {Command: &mcp.Command{Path: "/bin/b"}},
	})
	if len(got) != 1 || got[0].ID != "b" {
		t.Fatalf("Resolve with busy srv-a = %+v, want only b", got)
	}
}

func TestResolveDeterministicCanceledCtx(t *testing.T) {
	extsDir := t.TempDir()
	writeFakeExtension(t, extsDir, "ext-a", "srv-a")
	writeFakeExtension(t, extsDir, "ext-b", "srv-b")
	workDir := t.TempDir()
	r := &Resolver{Extensions: extsDir, Work: workDir}

	// Pre-populate cache for srv-b only (relative command passes runnable()).
	exts, err := r.findExts()
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.cache = map[string]cached{
		"srv-b": {
			key:    cacheKey(mcp.Server{}, exts["srv-b"]),
			launch: Launch{ID: "srv-b", Command: "cached-b", Args: []string{"--ok"}, Env: map[string]string{"K": "V"}},
			at:     time.Now(),
		},
	}
	r.mu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	for i := range 50 {
		got := r.Resolve(ctx, map[string]mcp.Server{"srv-a": {}, "srv-b": {}})
		if len(got) != 1 || got[0].ID != "srv-b" || got[0].Command != "cached-b" {
			t.Fatalf("iter %d: got %+v, want only cached srv-b", i, got)
		}
	}
	// Ensure uncached ext-a was never attempted against WorkDir.
	if entries, err := os.ReadDir(workDir); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected workDir activity on canceled ctx: %v, %v", entries, err)
	}
}

func (r *Resolver) findExts() (map[string]zed.Extension, error) {
	extA, err := Find(r.Extensions, "srv-a")
	if err != nil {
		return nil, err
	}
	extB, err := Find(r.Extensions, "srv-b")
	if err != nil {
		return nil, err
	}
	return map[string]zed.Extension{"srv-a": extA, "srv-b": extB}, nil
}

func TestResolveClonesArgsAndEnv(t *testing.T) {
	extsDir := t.TempDir()
	writeFakeExtension(t, extsDir, "ext-c", "srv-c")
	r := &Resolver{Extensions: extsDir, Work: t.TempDir()}

	origArgs := []string{"--flag", "v1"}
	origEnv := map[string]string{"TOKEN": "orig"}
	servers := map[string]mcp.Server{
		"static": {Command: &mcp.Command{Path: "/bin/static", Args: origArgs, Env: origEnv}},
	}
	got := r.Resolve(t.Context(), servers)
	if len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
	got[0].Args[0] = "mutated"
	got[0].Env["TOKEN"] = "hacked"
	if !slices.Equal(origArgs, []string{"--flag", "v1"}) || origEnv["TOKEN"] != "orig" {
		t.Fatalf("caller Command mutated: args=%v env=%v", origArgs, origEnv)
	}

	// Verify cached extension entries are also cloned on every Resolve.
	extC, err := Find(extsDir, "srv-c")
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.cache = map[string]cached{
		"srv-c": {
			key:    cacheKey(mcp.Server{}, extC),
			launch: Launch{ID: "srv-c", Command: "cached-c", Args: []string{"--port", "1"}, Env: map[string]string{"A": "1"}},
			at:     time.Now(),
		},
	}
	r.mu.Unlock()

	got1 := r.Resolve(t.Context(), map[string]mcp.Server{"srv-c": {}})
	if len(got1) != 1 {
		t.Fatalf("got1 %+v", got1)
	}
	got1[0].Args[1] = "999"
	got1[0].Env["A"] = "2"

	got2 := r.Resolve(t.Context(), map[string]mcp.Server{"srv-c": {}})
	if len(got2) != 1 || !slices.Equal(got2[0].Args, []string{"--port", "1"}) || got2[0].Env["A"] != "1" {
		t.Fatalf("cache entry mutated across Resolve calls: %+v", got2)
	}
}

func TestResolvePerServerConcurrency(t *testing.T) {
	extsDir := t.TempDir()
	writeFakeExtension(t, extsDir, "ext-a", "srv-a")
	writeFakeExtension(t, extsDir, "ext-b", "srv-b")
	r := &Resolver{Extensions: extsDir, Work: t.TempDir()}

	exts, err := r.findExts()
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.cache = map[string]cached{
		"srv-b": {
			key:    cacheKey(mcp.Server{}, exts["srv-b"]),
			launch: Launch{ID: "srv-b", Command: "cached-b", Args: []string{"1"}, Env: map[string]string{"K": "V"}},
			at:     time.Now(),
		},
	}
	r.mu.Unlock()

	// Hold ext-a's turn while running concurrent ResolveOnly calls for srv-b and static servers.
	turnA := r.serverTurn("ext-a")
	turnA <- struct{}{}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			got := r.ResolveOnly(t.Context(), map[string]mcp.Server{
				"srv-b":  {},
				"static": {Command: &mcp.Command{Path: "/bin/s", Args: []string{"x"}, Env: map[string]string{"E": "1"}}},
			}, []string{"srv-b", "static"})
			if len(got) != 2 {
				t.Errorf("concurrent ResolveOnly = %+v", got)
				return
			}
			got[0].Args[0] = "mut"
			got[0].Env["K"] = "mut"
			got[1].Args[0] = "mut"
			got[1].Env["E"] = "mut"
		})
	}
	wg.Wait()
	<-turnA
}

func TestResolveOnly(t *testing.T) {
	off := false
	r := &Resolver{Extensions: t.TempDir(), Work: t.TempDir()}
	servers := map[string]mcp.Server{
		"a":   {Command: &mcp.Command{Path: "/bin/a"}},
		"b":   {Command: &mcp.Command{Path: "/bin/b"}},
		"off": {Enabled: &off, Command: &mcp.Command{Path: "/bin/off"}},
	}
	got := r.ResolveOnly(t.Context(), servers, []string{"b", "off"})
	if len(got) != 2 || got[0].ID != "b" || got[1].ID != "off" {
		t.Fatalf("ResolveOnly = %+v", got)
	}
	if got := r.ResolveOnly(t.Context(), servers, []string{}); len(got) != 0 {
		t.Fatalf("ResolveOnly(none) = %+v", got)
	}
}

func TestResolveSkipsSecretReferencesInSettings(t *testing.T) {
	var logged bytes.Buffer
	r := &Resolver{Extensions: t.TempDir(), Work: t.TempDir(), Log: slog.New(slog.NewTextHandler(&logged, nil))}
	got := r.Resolve(t.Context(), map[string]mcp.Server{
		"settings": {Settings: json.RawMessage(`{"token":"op://Private/GitHub/token"}`), Command: &mcp.Command{Path: "/bin/s"}},
		"keychain": {Settings: json.RawMessage(`{"nested":{"k":"keychain://svc/acct"}}`)},
		"env":      {Command: &mcp.Command{Path: "/bin/e", Env: map[string]string{"TOKEN": "op://Private/GitHub/token"}}},
	})
	if len(got) != 1 || got[0].ID != "env" || got[0].Env["TOKEN"] != "op://Private/GitHub/token" {
		t.Fatalf("Resolve = %+v", got)
	}
	if !strings.Contains(logged.String(), "use command.env for external secret references") {
		t.Fatalf("no guidance logged: %s", logged.String())
	}
}

func TestAllowExtensionExecGatesHostPolicy(t *testing.T) {
	r := &Resolver{Extensions: t.TempDir(), Work: t.TempDir()}
	ext := zed.Extension{
		Manifest: zed.Manifest{
			ID:             "ext",
			Version:        "1.0.0",
			ContextServers: map[string]struct{}{"srv": {}},
		},
	}

	// Default mcp.Server leaves AllowExtensionExec false -> AllowExec false, AllowInstall true.
	defaultSrv := mcp.Server{Settings: json.RawMessage(`{"k":"v"}`)}
	if defaultSrv.AllowExtensionExec {
		t.Fatal("default mcp.Server.AllowExtensionExec must be false")
	}
	servers := map[string]mcp.Server{
		"srv":       defaultSrv,
		"other-ext": {Settings: json.RawMessage(`{"secret":"must-not-leak"}`)},
	}
	reqDefault := r.isolatedRequestFor("srv", servers, ext)
	if reqDefault.AllowExec {
		t.Fatal("default resolver request must set AllowExec=false")
	}
	if !reqDefault.AllowInstall {
		t.Fatal("resolver request must set AllowInstall=true for safe --ignore-scripts installs")
	}
	if reqDefault.Settings["srv"] != `{"settings":{"k":"v"}}` {
		t.Fatalf("resolver request missing own server settings: %+v", reqDefault.Settings)
	}
	if _, leaked := reqDefault.Settings["other-ext"]; leaked {
		t.Fatalf("resolver request leaked settings of unrelated server: %+v", reqDefault.Settings)
	}
	if reqDefault.DefaultContextServerSettings != `{"settings":null}` {
		t.Fatalf("DefaultContextServerSettings = %q, want {\"settings\":null}", reqDefault.DefaultContextServerSettings)
	}

	// Explicit opt-in enables AllowExec.
	execSrv := mcp.Server{AllowExtensionExec: true}
	reqExec := r.isolatedRequestFor("srv", map[string]mcp.Server{"srv": execSrv}, ext)
	if !reqExec.AllowExec {
		t.Fatal("opt-in AllowExtensionExec must set AllowExec=true")
	}
	if !reqExec.AllowInstall {
		t.Fatal("opt-in resolver request must still set AllowInstall=true")
	}

	// Configuration preview request must leave BOTH AllowExec and AllowInstall false.
	reqCfg := configurationRequest(ext, r.Work, "srv")
	if reqCfg.AllowExec || reqCfg.AllowInstall {
		t.Fatalf("Configuration request must keep AllowExec=false and AllowInstall=false, got AllowExec=%v AllowInstall=%v", reqCfg.AllowExec, reqCfg.AllowInstall)
	}

	// Toggling AllowExtensionExec invalidates cached launches.
	if cacheKey(defaultSrv, ext) == cacheKey(execSrv, ext) {
		t.Fatal("cacheKey must distinguish AllowExtensionExec=false vs true")
	}
}

func TestSharedExtensionServersSerializeOnExtensionTurn(t *testing.T) {
	extsDir := t.TempDir()
	dir := filepath.Join(extsDir, "shared-ext")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "id = \"shared-ext\"\nname = \"shared-ext\"\nversion = \"1.0.0\"\n\n[context_servers.srv-1]\n[context_servers.srv-2]\n"
	if err := os.WriteFile(filepath.Join(dir, "extension.toml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &Resolver{Extensions: extsDir, Work: t.TempDir()}

	// Holding the shared extension's turn blocks BOTH srv-1 and srv-2 so they
	// never race on the extension's shared work directory.
	turn := r.serverTurn("shared-ext")
	turn <- struct{}{}
	defer func() { <-turn }()

	for _, id := range []string{"srv-1", "srv-2"} {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		got := r.ResolveOnly(ctx, map[string]mcp.Server{id: {}}, []string{id})
		cancel()
		if len(got) != 0 {
			t.Fatalf("ResolveOnly(%s) proceeded while shared-ext turn held: %+v", id, got)
		}
	}
}

func TestResolveIsolatedWorkerEndToEndAndPreemption(t *testing.T) {
	if err := wasmtime.LoadError(); err != nil {
		t.Fatalf("wasmtime unavailable: %v", err)
	}

	extsDir := t.TempDir()
	installWatExt := func(t *testing.T, extID, serverID, wat string) {
		t.Helper()
		wasmBin, err := wasmtime.Wat2Wasm(wat)
		if err != nil {
			t.Fatalf("Wat2Wasm(%s): %v", extID, err)
		}
		dir := filepath.Join(extsDir, extID)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		manifest := "id = \"" + extID + "\"\nname = \"" + extID + "\"\nversion = \"1.0.0\"\n\n[lib]\nkind = \"Rust\"\nversion = \"0.7.0\"\n\n[context_servers." + serverID + "]\n"
		if err := os.WriteFile(filepath.Join(dir, "extension.toml"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "extension.wasm"), wasmBin, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	installWatExt(t, "good-ext", "good-srv", `
(component
  (import "project" (type $project (sub resource)))
  (type $command-def (record
    (field "command" string)
    (field "args" (list string))
    (field "env" (list (tuple string string)))
  ))
  (export $command "command" (type $command-def))
  (core func $c-drop-project (canon resource.drop $project))
  (core module $m
    (import "host" "drop-project" (func $drop-project (param i32)))
    (memory (export "memory") 1)
    (data (i32.const 64) "mock-srv-bin")
    (data (i32.const 128) "\00\00\00\00\40\00\00\00\0c\00\00\00\00\00\00\00\00\00\00\00\00\00\00\00\00\00\00\00")
    (func (export "cabi_realloc") (param i32 i32 i32 i32) (result i32) (i32.const 256))
    (func (export "init-extension"))
    (func (export "context-server-command") (param i32 i32) (param $proj i32) (result i32)
      (call $drop-project (local.get $proj))
      (i32.const 128))
  )
  (core instance $ci-host (export "drop-project" (func $c-drop-project)))
  (core instance $i (instantiate $m (with "host" (instance $ci-host))))
  (func (export "init-extension") (canon lift (core func $i "init-extension")))
  (func (export "context-server-command")
    (param "context-server-id" string)
    (param "project" (borrow $project))
    (result (result $command (error string)))
    (canon lift (core func $i "context-server-command")
      (memory (core memory $i "memory"))
      (realloc (core func $i "cabi_realloc"))))
)`)

	installWatExt(t, "hang-ext", "hang-srv", `
(component
  (import "wasi:io/poll@0.2.0" (instance $poll
    (export "pollable" (type $pollable (sub resource)))
    (export "[method]pollable.block" (func (param "self" (borrow $pollable))))
  ))
  (alias export $poll "pollable" (type $pollable-t))
  (import "wasi:clocks/monotonic-clock@0.2.0" (instance $clock
    (export "pollable" (type $clock-pollable (eq $pollable-t)))
    (export "subscribe-duration" (func (param "when" u64) (result (own $clock-pollable))))
  ))
  (alias export $clock "subscribe-duration" (func $sub))
  (alias export $poll "[method]pollable.block" (func $block))
  (core func $c-sub (canon lower (func $sub)))
  (core func $c-block (canon lower (func $block)))
  (core module $m
    (import "clock" "subscribe-duration" (func $sub (param i64) (result i32)))
    (import "poll" "block" (func $block (param i32)))
    (func (export "init-extension")
      (call $block (call $sub (i64.const 10000000000))))
  )
  (core instance $ci-clock (export "subscribe-duration" (func $c-sub)))
  (core instance $ci-poll (export "block" (func $c-block)))
  (core instance $i (instantiate $m
    (with "clock" (instance $ci-clock))
    (with "poll" (instance $ci-poll))
  ))
  (func (export "init-extension") (canon lift (core func $i "init-extension")))
)`)

	r := &Resolver{Extensions: extsDir, Work: t.TempDir()}

	// 1. Healthy extension resolves via isolated worker subprocess.
	got := r.ResolveOnly(t.Context(), map[string]mcp.Server{"good-srv": {}}, []string{"good-srv"})
	if len(got) != 1 || got[0].ID != "good-srv" || got[0].Command != "mock-srv-bin" {
		t.Fatalf("ResolveOnly(good-srv) = %+v", got)
	}

	// 2. Configuration preview runs via isolated worker subprocess.
	extGood, err := Find(extsDir, "good-srv")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Configuration(t.Context(), extGood, r.Work, "good-srv")
	if err != nil || cfg != nil {
		t.Fatalf("Configuration(good-srv) = %+v, %v; want nil, nil", cfg, err)
	}

	// 3. Rogue extension blocking in WASI pollable.block is preempted promptly on ctx timeout.
	ctxHang, cancelHang := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancelHang()
	start := time.Now()
	gotHang := r.ResolveOnly(ctxHang, map[string]mcp.Server{"hang-srv": {}}, []string{"hang-srv"})
	elapsed := time.Since(start)
	if len(gotHang) != 0 {
		t.Fatalf("ResolveOnly(hang-srv) unexpectedly succeeded: %+v", gotHang)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("ResolveOnly(hang-srv) took too long to preempt: %v", elapsed)
	}
}

func TestConfigurationSerializesWithResolveOnExtensionTurn(t *testing.T) {
	extsDir := t.TempDir()
	writeFakeExtension(t, extsDir, "ext-a", "srv-a")
	writeFakeExtension(t, extsDir, "ext-b", "srv-b")
	workDir := t.TempDir()
	r := &Resolver{Extensions: extsDir, Work: workDir}

	extA, err := Find(extsDir, "srv-a")
	if err != nil {
		t.Fatal(err)
	}
	extB, err := Find(extsDir, "srv-b")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Holding Resolver's per-(work, ext-a) turn blocks Configuration on the same (work, ext-a)
	// until ctx expires, while a different extension or different work dir does not block.
	turnA := r.serverTurn("ext-a")
	turnA <- struct{}{}

	ctxTimeout, cancelTimeout := context.WithTimeout(t.Context(), 30*time.Millisecond)
	_, cfgErr := Configuration(ctxTimeout, extA, workDir, "srv-a")
	cancelTimeout()
	if !errors.Is(cfgErr, context.DeadlineExceeded) {
		<-turnA
		t.Fatalf("Configuration while turnA held = %v, want context.DeadlineExceeded", cfgErr)
	}

	// Different extension on the same workDir is NOT blocked by ext-a's turn
	// (it proceeds to fail because fake extension has no wasm file, not DeadlineExceeded).
	_, errOtherExt := Configuration(t.Context(), extB, workDir, "srv-b")
	if errors.Is(errOtherExt, context.DeadlineExceeded) || errors.Is(errOtherExt, context.Canceled) {
		<-turnA
		t.Fatalf("Configuration(ext-b) unexpectedly blocked on ext-a's turn: %v", errOtherExt)
	}

	// Same extension on a DIFFERENT workDir is NOT blocked by workDir's turn.
	_, errOtherWork := Configuration(t.Context(), extA, t.TempDir(), "srv-a")
	if errors.Is(errOtherWork, context.DeadlineExceeded) || errors.Is(errOtherWork, context.Canceled) {
		<-turnA
		t.Fatalf("Configuration(other workDir) unexpectedly blocked on workDir's turn: %v", errOtherWork)
	}

	// 2. Concurrent Configuration waiting on turnA acquires it as soon as Resolve releases it.
	done := make(chan error, 1)
	go func() {
		_, err := Configuration(t.Context(), extA, workDir, "srv-a")
		done <- err
	}()
	select {
	case err := <-done:
		<-turnA
		t.Fatalf("Configuration returned before turnA was released: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	<-turnA
	select {
	case err := <-done:
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			t.Fatalf("Configuration after release returned ctx error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Configuration did not proceed after turnA was released")
	}

	// 3. Already-canceled context returns context.Canceled deterministically without touching workDir.
	canceledCtx, cancelNow := context.WithCancel(t.Context())
	cancelNow()
	for range 20 {
		if _, err := Configuration(canceledCtx, extA, workDir, "srv-a"); !errors.Is(err, context.Canceled) {
			t.Fatalf("Configuration(canceledCtx) = %v, want context.Canceled", err)
		}
	}
}

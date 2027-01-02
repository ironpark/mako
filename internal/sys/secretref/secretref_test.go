package secretref

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/sys/keychain"
)

func TestIsRefMatchesWholeValuesOnly(t *testing.T) {
	t.Parallel()
	for v, want := range map[string]bool{
		"op://vault/item/field":       true,
		"keychain://svc/acct":         true,
		" op://vault/item/field":      false,
		"x op://vault/item/field":     false,
		"Bearer keychain://svc/acct":  false,
		"https://example.com/op://x":  false,
		"":                            false,
		"$TOKEN":                      false,
		"OP://vault/item/field":       false,
		"keychain:/svc/acct":          false,
		"op:/vault/item/field":        false,
		"op://vault/item/section/fld": true,
	} {
		if got := IsRef(v); got != want {
			t.Errorf("IsRef(%q) = %v, want %v", v, got, want)
		}
	}
	if !ContainsRef(`{"token":"op://v/i/f"}`) || ContainsRef(`{"token":"plain"}`) {
		t.Fatal("ContainsRef")
	}
	if !ContainsRefJSON([]byte(`{"token":"op:\/\/v\/i\/f"}`)) || !ContainsRefJSON([]byte(`{"token":"op:\u002f\u002fv/i/f"}`)) || ContainsRefJSON([]byte(`{"token":"plain"}`)) {
		t.Fatal("ContainsRefJSON")
	}
	for _, svc := range []string{"agy", "antigravity", "mako auth", "mako-token", "mako:internal"} {
		if !Reserved(svc) {
			t.Errorf("Reserved(%q) = false, want true", svc)
		}
	}
	refs := Refs(map[string]string{"A": "op://v/i/f", "B": "plain", "C": "keychain://s/a"})
	if len(refs) != 2 || refs["A"] == "" || refs["C"] == "" {
		t.Fatalf("Refs = %v", refs)
	}
}

func TestParse(t *testing.T) {
	t.Parallel()
	good := []string{
		"op://vault/item/field",
		"op://vault/item/section/field",
		"op://vault/item/field?attribute=otp",
	}
	for _, raw := range good {
		if _, err := Parse(raw); err != nil {
			t.Errorf("Parse(%q): %v", raw, err)
		}
	}
	bad := []string{
		"op://vault/item",
		"op://vault//field",
		"op:///item/field",
		"op://vault/item/field\n--account=evil",
		"op://vault/-item/field",
		"op://vault/item/--help",
		"op://a/b/c/d/e",
		"op://vault/item/fi\x00eld",
		"keychain://svc",
		"keychain://svc/",
		"keychain:///acct",
		"keychain://svc/ac\nct",
		"keychain://svc/ac%0Act",
		"keychain://%zz/acct",
		"keychain://%20/acct",
		"plain",
	}
	for _, raw := range bad {
		if _, err := Parse(raw); err == nil {
			t.Errorf("Parse(%q) accepted", raw)
		}
	}
	ref, err := Parse("keychain://my%20service/user%2Fname/rest")
	if err != nil {
		t.Fatal(err)
	}
	if !ref.Keychain || ref.Service != "my service" || ref.Account != "user/name/rest" {
		t.Fatalf("parsed %+v", ref)
	}
}

func TestParseRefusesReservedServices(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"keychain://mako%20plugin%20okf%20(abcd)/secret:tok",
		"keychain://mako%20providers%20(1234)/openai",
		"keychain://MAKO%20Providers/openai",
		"keychain://mako.keychain.probe/probe",
		"keychain://Claude%20Code-credentials/user",
		"keychain://Claude Code/user",
		"keychain://Codex%20Auth/user",
	} {
		if _, err := Parse(raw); !errors.Is(err, ErrReserved) {
			t.Errorf("Parse(%q) = %v, want ErrReserved", raw, err)
		}
	}
	if _, err := Parse("keychain://makoish/user"); err != nil {
		t.Fatalf("an unreserved service was refused: %v", err)
	}
}

func TestErrorsNeverHoldTheReferencedItem(t *testing.T) {
	t.Parallel()
	_, err := Parse("op://vault/topsecret-item")
	if err == nil || strings.Contains(err.Error(), "topsecret-item") {
		t.Fatalf("error names the item: %v", err)
	}
}

func TestResolveKeychain(t *testing.T) {
	t.Parallel()
	kc := &keychain.Fake{}
	if err := kc.Set("svc", "acct", "pa$$word $HOME"); err != nil {
		t.Fatal(err)
	}
	r := &Resolver{Keychain: func() (keychain.Keychain, error) { return kc, nil }}
	got, err := r.Resolve(t.Context(), "keychain://svc/acct")
	if err != nil || got != "pa$$word $HOME" {
		t.Fatalf("Resolve = %q, %v", got, err)
	}
	if _, err := r.Resolve(t.Context(), "keychain://svc/missing"); !errors.Is(err, keychain.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	env, err := r.ResolveEnv(t.Context(), map[string]string{"TOKEN": "keychain://svc/acct", "PLAIN": "$HOME"})
	if err != nil {
		t.Fatal(err)
	}
	if env["TOKEN"] != "pa$$word $HOME" || env["PLAIN"] != "$HOME" {
		t.Fatalf("env %v", env)
	}
	_, err = r.ResolveEnv(t.Context(), map[string]string{"GONE": "keychain://svc/missing"})
	if err == nil || !strings.HasPrefix(err.Error(), "GONE: ") {
		t.Fatalf("error %v does not name the variable", err)
	}
}

func TestResolveKeychainNeverFallsBackToAFile(t *testing.T) {
	t.Setenv(keychain.EnvVar, "file")
	r := &Resolver{} // keychain.System, which a headless node lacks
	if _, err := r.Resolve(t.Context(), "keychain://svc/acct"); err == nil {
		t.Fatal("read a keychain reference without a keychain")
	}
	headless := &Resolver{Keychain: func() (keychain.Keychain, error) { return nil, errors.New("no secret service") }}
	if _, err := headless.Resolve(t.Context(), "keychain://svc/acct"); err == nil || !strings.Contains(err.Error(), "no keychain") {
		t.Fatalf("headless: %v", err)
	}
}

func TestResolveCachesBriefly(t *testing.T) {
	t.Parallel()
	kc := &keychain.Fake{}
	_ = kc.Set("svc", "acct", "v1")
	now := time.Unix(1000, 0)
	r := &Resolver{
		Keychain: func() (keychain.Keychain, error) { return kc, nil },
		Now:      func() time.Time { return now },
	}
	for range 3 {
		if v, err := r.Resolve(t.Context(), "keychain://svc/acct"); err != nil || v != "v1" {
			t.Fatal(v, err)
		}
	}
	if kc.Calls != 2 { // the Set, then one Get
		t.Fatalf("keychain read %d times", kc.Calls-1)
	}
	_ = kc.Set("svc", "acct", "v2")
	now = now.Add(cacheFor + time.Second)
	if v, _ := r.Resolve(t.Context(), "keychain://svc/acct"); v != "v2" {
		t.Fatalf("stale secret %q kept past %v", v, cacheFor)
	}
	r.Forget()
	if len(r.cache) != 0 {
		t.Fatal("Forget kept secrets")
	}
}

var fakeOpScript string

func TestMain(m *testing.M) {
	var dir string
	if runtime.GOOS != "windows" {
		var err error
		dir, err = os.MkdirTemp("", "secretref-fakeop-*")
		if err != nil {
			fmt.Fprintf(os.Stderr, "secretref TestMain: %v\n", err)
			os.Exit(1)
		}
		fakeOpScript = filepath.Join(dir, "op.sh")
		const script = "#!/bin/sh\n" +
			"dir=$(dirname \"$0\")\n" +
			"printf '%s|' \"$@\" >> \"$dir/calls\"\n" +
			"echo >> \"$dir/calls\"\n" +
			"if read -r line; then echo 'stdin was open' >&2; exit 3; fi\n" +
			"if [ -f \"$dir/delay\" ]; then sleep \"$(cat \"$dir/delay\")\"; fi\n" +
			"if [ -f \"$dir/fail\" ]; then echo '[ERROR] item not found' >&2; exit 1; fi\n" +
			"cat \"$dir/secret\"\n"
		if err := os.WriteFile(fakeOpScript, []byte(script), 0o700); err != nil {
			_ = os.RemoveAll(dir)
			fmt.Fprintf(os.Stderr, "secretref TestMain: %v\n", err)
			os.Exit(1)
		}
	}
	code := m.Run()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
	os.Exit(code)
}

// fakeOp creates a per-test op symlink pointing at the immutable script written
// in TestMain (avoiding Linux ETXTBSY races between parallel os.WriteFile and
// fork/exec), with its arguments logged to log and behavior configured via
// non-executable files in the same temp directory.
func fakeOp(t *testing.T, secret string, fail bool, delay time.Duration) (program, log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake op is a shell script")
	}
	dir := t.TempDir()
	log = filepath.Join(dir, "calls")
	if err := os.WriteFile(filepath.Join(dir, "secret"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	if delay > 0 {
		if err := os.WriteFile(filepath.Join(dir, "delay"), fmt.Appendf(nil, "%.3f", delay.Seconds()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if fail {
		if err := os.WriteFile(filepath.Join(dir, "fail"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	program = filepath.Join(dir, "op")
	if err := os.Symlink(fakeOpScript, program); err != nil {
		t.Fatal(err)
	}
	return program, log
}

func calls(t *testing.T, log string) []string {
	t.Helper()
	body, err := os.ReadFile(log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(body))
}

func TestResolveOp(t *testing.T) {
	t.Parallel()
	program, log := fakeOp(t, "s3cr$et $PATH", false, 0)
	r := &Resolver{Op: program}
	got, err := r.Resolve(t.Context(), "op://Private/GitHub/token")
	if err != nil {
		t.Fatal(err)
	}
	if got != "s3cr$et $PATH" {
		t.Fatalf("Resolve = %q", got)
	}
	c := calls(t, log)
	if len(c) != 1 || c[0] != "read|--no-newline|--|op://Private/GitHub/token|" {
		t.Fatalf("op ran as %v", c)
	}
}

func TestResolveOpFailureKeepsNoValue(t *testing.T) {
	t.Parallel()
	program, _ := fakeOp(t, "unused", true, 0)
	r := &Resolver{Op: program}
	_, err := r.Resolve(t.Context(), "op://Private/GitHub/token")
	if err == nil || !strings.Contains(err.Error(), "item not found") {
		t.Fatalf("error %v", err)
	}
	if strings.Contains(err.Error(), "GitHub") {
		t.Fatalf("error names the item: %v", err)
	}
	if len(r.cache) != 0 {
		t.Fatal("a failure was cached")
	}
}

func TestResolveOpSingleFlight(t *testing.T) {
	t.Parallel()
	program, log := fakeOp(t, "shared", false, 300*time.Millisecond)
	r := &Resolver{Op: program}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			v, err := r.Resolve(t.Context(), "op://v/i/f")
			if err == nil && v != "shared" {
				err = errors.New("wrong value " + v)
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if c := calls(t, log); len(c) != 1 {
		t.Fatalf("op ran %d times for one reference", len(c))
	}
}

func TestResolveWaiterGivesUpAlone(t *testing.T) {
	t.Parallel()
	program, _ := fakeOp(t, "late", false, 300*time.Millisecond)
	r := &Resolver{Op: program}
	first := make(chan error, 1)
	go func() { _, err := r.Resolve(context.Background(), "op://v/i/f"); first <- err }()
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := r.Resolve(ctx, "op://v/i/f"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiter: %v", err)
	}
	if err := <-first; err != nil {
		t.Fatalf("the read was cancelled with its waiter: %v", err)
	}
}

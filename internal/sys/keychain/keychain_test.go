package keychain

import (
	"context"
	"errors"
	"strings"
	"testing"

	oskeychain "github.com/ironpark/keychain"
)

// A test binary never reaches the user's keychain, whatever the system
// has: code under test is handed a Fake.
func TestSystemIsNoneInATest(t *testing.T) {
	kc, err := System()
	if kc != nil || !errors.Is(err, oskeychain.ErrUnavailable) {
		t.Fatalf("System() = %v, %v in a test, want (nil, ErrUnavailable)", kc, err)
	}
}

func TestSystemRespectsEnvFileOverride(t *testing.T) {
	t.Setenv(EnvVar, "file")
	kc, err := System()
	if kc != nil || err == nil || !strings.Contains(err.Error(), EnvVar+"=file") {
		t.Fatalf("System() with %s=file = (%v, %v)", EnvVar, kc, err)
	}
}

func TestWrapDelegatesToOSKeychainStore(t *testing.T) {
	if Wrap(nil) != nil {
		t.Fatal("Wrap(nil) != nil")
	}
	mem := oskeychain.NewMemory()
	mem.SetLabel("wrapped-memory")
	kc := Wrap(mem)
	if kc.Name() != "wrapped-memory" {
		t.Fatalf("Name() = %q", kc.Name())
	}
	if _, err := kc.Get("svc", "acct"); !errors.Is(err, ErrNotFound) || !errors.Is(err, oskeychain.ErrNotFound) {
		t.Fatalf("empty Get = %v, want ErrNotFound", err)
	}
	if err := kc.Set("svc", "acct", "val"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if v, err := kc.Get("svc", "acct"); err != nil || v != "val" {
		t.Fatalf("Get = (%q, %v)", v, err)
	}
	// Context-aware lookup via optional GetContext interface.
	type contextGetter interface {
		GetContext(context.Context, string, string) (string, error)
	}
	cg, ok := kc.(contextGetter)
	if !ok {
		t.Fatal("wrapped store does not implement GetContext")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cg.GetContext(canceled, "svc", "acct"); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetContext(canceled) = %v, want context.Canceled", err)
	}
	if err := kc.Delete("svc", "acct"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := kc.Delete("svc", "acct"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second Delete = %v, want ErrNotFound", err)
	}
}

func TestFake(t *testing.T) {
	var f Fake
	if _, err := f.Get("s", "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty Get: %v", err)
	}
	if err := f.Set("s", "a", "v"); err != nil {
		t.Fatal(err)
	}
	if v, err := f.Get("s", "a"); err != nil || v != "v" {
		t.Fatalf("Get = %q, %v", v, err)
	}
	if _, err := f.Get("s", "b"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account: %v", err)
	}
	if err := f.Delete("s", "a"); err != nil {
		t.Fatal(err)
	}
	if err := f.Delete("s", "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second Delete: %v", err)
	}
	f.Fail = errors.New("locked")
	if err := f.Set("s", "a", "v"); err == nil {
		t.Fatal("a failing keychain took a write")
	}
}

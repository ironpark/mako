// Package keychain adapts github.com/ironpark/keychain for mako, adding
// mako's MAKO_KEYCHAIN=file override and the test Fake used across mako's
// daemon, plugin, provider vault, and CLI tests.
//
// All platform implementations (macOS Keychain via purego, Linux/BSD
// Secret Service via pure-Go D-Bus, and Windows Credential Manager via
// advapi32.dll) live in github.com/ironpark/keychain without cgo.
package keychain

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

	oskeychain "github.com/ironpark/keychain"
)

// Keychain is a store of secrets keyed by (service, account).
type Keychain interface {
	// Name is the store as the user knows it: "macOS Keychain", ...
	Name() string
	// Get reads the secret of service and account; ErrNotFound if none.
	Get(service, account string) (string, error)
	// Set writes it, replacing what was there.
	Set(service, account, value string) error
	// Delete removes it; ErrNotFound if there was none.
	Delete(service, account string) error
}

var (
	// ErrNotFound is a secret the store does not hold.
	ErrNotFound = oskeychain.ErrNotFound
	// ErrTimeout is a store that did not answer in time: it may be
	// waiting for the user to unlock it or to allow mako in.
	ErrTimeout = oskeychain.ErrTimeout
)

// EnvVar, set to "file", has a node keep its secrets in a file of its own
// even when the system has a keychain: for a headless node, or a harness
// that must not touch the user's keychain.
const EnvVar = "MAKO_KEYCHAIN"

// System opens the system's store of secrets, or returns nil and why there
// is none. Under `go test`, github.com/ironpark/keychain.System refuses to
// touch the user's keychain and returns ErrUnavailable.
func System() (Keychain, error) {
	return SystemContext(context.Background())
}

// SystemContext opens the system's store of secrets with ctx, honoring
// MAKO_KEYCHAIN=file.
func SystemContext(ctx context.Context) (Keychain, error) {
	if strings.EqualFold(os.Getenv(EnvVar), "file") {
		return nil, fmt.Errorf("%s=file", EnvVar)
	}
	store, err := oskeychain.System(ctx)
	if err != nil {
		return nil, err
	}
	return Wrap(store), nil
}

// Wrap adapts a github.com/ironpark/keychain.Store to mako's Keychain
// interface. It returns nil if store is nil.
func Wrap(store oskeychain.Store) Keychain {
	if store == nil {
		return nil
	}
	return storeAdapter{store: store}
}

type storeAdapter struct {
	store oskeychain.Store
}

func (a storeAdapter) Name() string { return a.store.Name() }

func (a storeAdapter) Get(service, account string) (string, error) {
	return a.store.Get(context.Background(), service, account)
}

func (a storeAdapter) GetContext(ctx context.Context, service, account string) (string, error) {
	return a.store.Get(ctx, service, account)
}

// GetContext reads the secret of service and account from kc, with ctx
// when kc reads with one.
func GetContext(ctx context.Context, kc Keychain, service, account string) (string, error) {
	if cg, ok := kc.(interface {
		GetContext(context.Context, string, string) (string, error)
	}); ok {
		return cg.GetContext(ctx, service, account)
	}
	return kc.Get(service, account)
}

func (a storeAdapter) Set(service, account, value string) error {
	return a.store.Set(context.Background(), service, account, value)
}

func (a storeAdapter) Delete(service, account string) error {
	return a.store.Delete(context.Background(), service, account)
}

// Fake is a store in memory, for tests. Its zero value is empty and
// ready.
type Fake struct {
	mu   sync.Mutex
	data map[[2]string]string
	// Fail, when set, is returned by every call: a keychain gone wrong.
	Fail error
	// Calls counts the calls made of it.
	Calls int
}

func (f *Fake) Name() string { return "test keychain" }

func (f *Fake) Get(service, account string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls++
	if f.Fail != nil {
		return "", f.Fail
	}
	v, ok := f.data[[2]string{service, account}]
	if !ok {
		return "", ErrNotFound
	}
	return v, nil
}

func (f *Fake) Set(service, account, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls++
	if f.Fail != nil {
		return f.Fail
	}
	if f.data == nil {
		f.data = map[[2]string]string{}
	}
	f.data[[2]string{service, account}] = value
	return nil
}

func (f *Fake) Delete(service, account string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls++
	if f.Fail != nil {
		return f.Fail
	}
	k := [2]string{service, account}
	if _, ok := f.data[k]; !ok {
		return ErrNotFound
	}
	delete(f.data, k)
	return nil
}

// Entries are the service and account of every secret held, sorted.
func (f *Fake) Entries() [][2]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][2]string, 0, len(f.data))
	for k := range f.data {
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b [2]string) int { return strings.Compare(a[0]+"\x00"+a[1], b[0]+"\x00"+b[1]) })
	return out
}

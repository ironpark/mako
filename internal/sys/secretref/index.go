package secretref

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/ironpark/mako/pkg/fsutil"
)

// IndexFile is the file, in the configuration directory, listing the
// keychain entries `mako secrets set` wrote: their service and account,
// never a secret. The keychains cannot all list their entries, and it
// keeps `mako secrets list` to mako's own.
const IndexFile = "secrets-index.json"

// Entry is a keychain entry by its service and account.
type Entry struct {
	Service string `json:"service"`
	Account string `json:"account"`
}

// Ref is the keychain reference that reads the entry.
func (e Entry) Ref() string {
	return KeychainScheme + escapeSegment(e.Service) + "/" + escapeSegment(e.Account)
}

// escapeSegment escapes what would end a reference's segment, or not read
// back as itself.
func escapeSegment(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if c == '/' || c == '%' || c == '?' || c == '#' || c <= ' ' || c >= 0x7f {
			fmt.Fprintf(&b, "%%%02X", c)
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// Index is the list of the entries mako secrets wrote.
type Index struct {
	path string
	mu   sync.Mutex
}

var (
	indexMu   sync.Mutex
	indexOpen = map[string]*Index{}
)

// OpenIndex is the index of the configuration directory dir: the same
// instance for every call with the directory.
func OpenIndex(dir string) *Index {
	path := filepath.Join(dir, IndexFile)
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	indexMu.Lock()
	defer indexMu.Unlock()
	x, ok := indexOpen[path]
	if !ok {
		x = &Index{path: path}
		indexOpen[path] = x
	}
	return x
}

func (x *Index) lock() (func(), error) {
	x.mu.Lock()
	if err := os.MkdirAll(filepath.Dir(x.path), 0o700); err != nil {
		x.mu.Unlock()
		return nil, err
	}
	f, err := os.OpenFile(x.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		x.mu.Unlock()
		return nil, err
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		x.mu.Unlock()
		return nil, fmt.Errorf("%s: lock: %w", x.path, err)
	}
	return func() {
		unlockFile(f)
		_ = f.Close()
		x.mu.Unlock()
	}, nil
}

// List is the entries, sorted.
func (x *Index) List() ([]Entry, error) {
	unlock, err := x.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return x.load()
}

func (x *Index) load() ([]Entry, error) {
	body, err := os.ReadFile(x.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		Entries []Entry `json:"entries"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", x.path, err)
	}
	return doc.Entries, nil
}

func (x *Index) save(entries []Entry) error {
	slices.SortFunc(entries, func(a, b Entry) int {
		return strings.Compare(a.Service+"\x00"+a.Account, b.Service+"\x00"+b.Account)
	})
	body, err := json.MarshalIndent(struct {
		Entries []Entry `json:"entries"`
	}{entries}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(x.path), 0o700); err != nil {
		return err
	}
	if err := fsutil.Write(x.path, append(body, '\n')); err != nil {
		return err
	}
	return os.Chmod(x.path, 0o600)
}

// Add lists e.
func (x *Index) Add(e Entry) error {
	unlock, err := x.lock()
	if err != nil {
		return err
	}
	defer unlock()
	entries, err := x.load()
	if err != nil {
		return err
	}
	if slices.Contains(entries, e) {
		return nil
	}
	return x.save(append(entries, e))
}

// Remove takes e off the list.
func (x *Index) Remove(e Entry) error {
	unlock, err := x.lock()
	if err != nil {
		return err
	}
	defer unlock()
	entries, err := x.load()
	if err != nil {
		return err
	}
	if !slices.Contains(entries, e) {
		return nil
	}
	return x.save(slices.DeleteFunc(entries, func(o Entry) bool { return o == e }))
}

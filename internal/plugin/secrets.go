package plugin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/pkg/fsutil"
)

// A plugin's secrets are its secret settings, which the user sets, and
// what it keeps itself through the secrets group of the Host API. They
// are the plugin's alone, on this node alone: kept in the system's
// keychain, a service of each plugin's; never synced, never written to
// the log, never sent to a front-end, which is told only whether a
// secret setting is set; and removed with the plugin.
//
// A node whose system has no keychain keeps them in secrets.json in the
// plugin's data folder, readable by the user alone (0600), and says so in
// Settings ▸ Add-ons and `mako plugins`. Secrets kept so before, or a
// secret setting kept in settings.json by an older mako, move into the
// keychain once there is one.
//
// What the keychain holds of a plugin is listed, names alone, in its
// secrets-index.json: the keychains have no listing mako may trust to
// be its own, and a plugin removed has each of its secrets removed by
// name.
//
// What cannot be read is never taken for nothing kept: a vault whose files
// do not read answers with the error, and writes nothing over them.

const (
	// maxSecret bounds a secret's value: what every system's store takes
	// (Windows' Credential Manager holds 2560 bytes).
	maxSecret = 2048
	// maxSecrets bounds the secrets a plugin keeps through the Host API.
	maxSecrets = 32
	// secretsPerMinute bounds the plugin's calls of the secrets group,
	// each of which may reach the system's keychain.
	secretsPerMinute = 60
)

// secretName is a name a plugin gives a secret of its own.
var secretName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// The kinds of secret, the prefix of each one's name in the vault.
const (
	vaultSetting = "setting:"
	vaultSecret  = "secret:"
)

// vault keeps one plugin's secrets.
type vault struct {
	kc      keychain.Keychain // nil: the file
	service string            // the plugin's in the keychain
	index   string            // secrets-index.json
	file    string            // secrets.json

	// op is held by one use of the keychain at a time, and by each change
	// of what the vault holds. The keychain may wait for the user, who may
	// take their time: nothing that only asks what is kept waits for op,
	// and mu, taken after it, is never held for the keychain.
	op sync.Mutex

	mu     sync.Mutex
	loaded bool
	names  map[string]bool   // what the keychain holds, as the index says
	values map[string]string // of those, the ones read so far
	inFile map[string]string // the file's: all of them without a keychain, else those still to move into it
}

// keychainService is the service a plugin's secrets are kept under in
// the system's keychain: the plugin's ID and the node's, of its data
// folder, so that two nodes of one user on one machine keep theirs apart.
func keychainService(dataDir, id string) string {
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		abs = dataDir
	}
	sum := sha256.Sum256([]byte(abs))
	return "mako plugin " + id + " (" + hex.EncodeToString(sum[:4]) + ")"
}

func newVault(m *Manager, id string) *vault {
	data := filepath.Join(m.cfg.DataDir, id)
	return &vault{
		kc: m.cfg.Keychain, service: keychainService(m.cfg.DataDir, id),
		index: filepath.Join(data, "secrets-index.json"), file: filepath.Join(data, "secrets.json"),
	}
}

// reset forgets what was read, for a vault whose files were removed.
func (v *vault) reset() {
	v.op.Lock()
	defer v.op.Unlock()
	v.mu.Lock()
	defer v.mu.Unlock()
	v.loaded, v.names, v.values, v.inFile = false, nil, nil, nil
}

// readStored decodes the JSON file at path into what into points to, and
// leaves it as it is without one. A file that is there but not read, or
// not understood, is an error: to take it for an empty one would have the
// next save write over what it holds.
func readStored(path string, into any) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil {
		err = json.Unmarshal(b, into)
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	return nil
}

// locked runs fn under mu on what the vault holds, once that is read.
func (v *vault) locked(fn func() error) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.loadLocked(); err != nil {
		return err
	}
	return fn()
}

// loadLocked reads the file, and with a keychain the index, once both can
// be read.
func (v *vault) loadLocked() error {
	if v.loaded {
		return nil
	}
	inFile := map[string]string{}
	if err := readStored(v.file, &inFile); err != nil {
		return err
	}
	names, err := v.readIndex()
	if err != nil {
		return err
	}
	if inFile == nil { // "null"
		inFile = map[string]string{}
	}
	v.names, v.values, v.inFile = names, map[string]string{}, inFile
	v.loaded = true
	return nil
}

// readIndex reads which secrets the keychain holds, none without one.
func (v *vault) readIndex() (map[string]bool, error) {
	names := map[string]bool{}
	if v.kc == nil {
		return names, nil
	}
	var list []string
	if err := readStored(v.index, &list); err != nil {
		return nil, err
	}
	for _, n := range list {
		names[n] = true
	}
	return names, nil
}

// saveIndexLocked writes the index, and takes names for it once written.
func (v *vault) saveIndexLocked(names map[string]bool) error {
	b, err := json.Marshal(slices.Sorted(maps.Keys(names)))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(v.index), 0o700); err != nil {
		return err
	}
	if err := fsutil.Write(v.index, b); err != nil {
		return err
	}
	v.names = names
	return nil
}

// saveFileLocked writes the file's secrets, or removes it with none, and
// takes values for them once written.
func (v *vault) saveFileLocked(values map[string]string) error {
	if len(values) == 0 {
		if err := os.Remove(v.file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		v.inFile = values
		return nil
	}
	b, err := json.Marshal(values)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(v.file), 0o700); err != nil {
		return err
	}
	if err := fsutil.Write(v.file, b); err != nil { // 0600
		return err
	}
	v.inFile = values
	return nil
}

// dropFromFileLocked takes name out of the file, if it is there.
func (v *vault) dropFromFileLocked(name string) error {
	if _, ok := v.inFile[name]; !ok {
		return nil
	}
	left := maps.Clone(v.inFile)
	delete(left, name)
	return v.saveFileLocked(left)
}

// migrate moves into the keychain, if there is one, what the file holds
// from before. A secret that does not move stays in the file, and is read
// from there.
func (v *vault) migrate() error {
	v.op.Lock()
	defer v.op.Unlock()
	var left map[string]string
	if err := v.locked(func() error { left = v.inFile; return nil }); err != nil || v.kc == nil {
		return err
	}
	var first error
	for _, name := range slices.Sorted(maps.Keys(left)) {
		if err := v.write(name, left[name]); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// has says the vault holds name, without reading its value.
func (v *vault) has(name string) (held bool, err error) {
	err = v.locked(func() error { held = v.hasLocked(name); return nil })
	return held, err
}

func (v *vault) hasLocked(name string) bool {
	_, ok := v.inFile[name]
	return ok || v.names[name]
}

// get reads name's value.
func (v *vault) get(name string) (string, bool, error) {
	if val, held, known, err := v.peek(name); known || err != nil {
		return val, held, err
	}
	v.op.Lock()
	defer v.op.Unlock()
	// It may have been read, written or removed while this waited.
	if val, held, known, err := v.peek(name); known || err != nil {
		return val, held, err
	}
	val, err := v.kc.Get(v.service, name)
	if errors.Is(err, keychain.ErrNotFound) {
		// Removed from the keychain by hand: the index follows.
		return "", false, v.locked(func() error { return v.unindexLocked(name) })
	}
	if err != nil {
		return "", false, err
	}
	return val, true, v.locked(func() error { v.values[name] = val; return nil })
}

// peek is get without the keychain, which alone knows the value when it is
// not known.
func (v *vault) peek(name string) (val string, held, known bool, err error) {
	err = v.locked(func() error {
		if val, held = v.inFile[name]; !held {
			val, held = v.values[name]
		}
		known = held || !v.names[name]
		return nil
	})
	return val, held, known, err
}

func (v *vault) unindexLocked(name string) error {
	names := maps.Clone(v.names)
	delete(names, name)
	delete(v.values, name)
	return v.saveIndexLocked(names)
}

// set writes name's value.
func (v *vault) set(name, value string) error {
	v.op.Lock()
	defer v.op.Unlock()
	return v.write(name, value)
}

// write is set, for one who holds op.
func (v *vault) write(name, value string) error {
	if v.kc == nil {
		return v.locked(func() error {
			next := maps.Clone(v.inFile)
			next[name] = value
			return v.saveFileLocked(next)
		})
	}
	// The index names it first, so that a secret the keychain holds is
	// never one a removal would not know of.
	var had bool
	if err := v.locked(func() error {
		delete(v.values, name)
		if had = v.names[name]; had {
			return nil
		}
		names := maps.Clone(v.names)
		names[name] = true
		return v.saveIndexLocked(names)
	}); err != nil {
		return err
	}
	if err := v.kc.Set(v.service, name, value); err != nil {
		if !had {
			_ = v.locked(func() error { return v.unindexLocked(name) })
		}
		return err
	}
	return v.locked(func() error {
		v.values[name] = value
		// The file's, from before, would be read in its place.
		return v.dropFromFileLocked(name)
	})
}

// del removes name, reporting whether there was one.
func (v *vault) del(name string) (bool, error) {
	v.op.Lock()
	defer v.op.Unlock()
	var held, indexed bool
	if err := v.locked(func() error { held, indexed = v.hasLocked(name), v.names[name]; return nil }); err != nil || !held {
		return false, err
	}
	if indexed {
		if err := v.kc.Delete(v.service, name); err != nil && !errors.Is(err, keychain.ErrNotFound) {
			return false, err
		}
	}
	if err := v.locked(func() error {
		if indexed {
			if err := v.unindexLocked(name); err != nil {
				return err
			}
		}
		return v.dropFromFileLocked(name)
	}); err != nil {
		return false, err
	}
	return true, nil
}

// put is set, but for "", which is del.
func (v *vault) put(name, value string) error {
	if value == "" {
		_, err := v.del(name)
		return err
	}
	return v.set(name, value)
}

// list is the names of a kind, without its prefix, sorted.
func (v *vault) list(prefix string) (out []string, err error) {
	err = v.locked(func() error {
		add := func(n string) {
			if rest, ok := strings.CutPrefix(n, prefix); ok {
				out = append(out, rest)
			}
		}
		for n := range v.names {
			add(n)
		}
		for n := range v.inFile {
			if !v.names[n] {
				add(n)
			}
		}
		return nil
	})
	slices.Sort(out)
	return out, err
}

// purge removes every secret of the plugin's from the keychain, as the
// plugin is removed; its files go with its data folder. It returns the
// first error, having tried every secret the index names; without the
// index it cannot tell which they are, and says so.
func (v *vault) purge() error {
	v.op.Lock()
	defer v.op.Unlock()
	names, err := v.readIndex()
	if err != nil {
		return err
	}
	var first error
	for n := range names {
		if err := v.kc.Delete(v.service, n); err != nil && !errors.Is(err, keychain.ErrNotFound) && first == nil {
			first = err
		}
	}
	return first
}

// checkSecret checks a secret's value: UTF-8 of at most maxSecret bytes.
func checkSecret(what, value string) error {
	if len(value) > maxSecret || !utf8.ValidString(value) {
		return fmt.Errorf("%s is text of at most %d bytes", what, maxSecret)
	}
	return nil
}

// SecretStore says where the node keeps plugins' secrets: the system's
// keychain by name, or "file", with why there is no keychain.
func (m *Manager) SecretStore() (store, note string) {
	if m.cfg.Keychain != nil {
		return m.cfg.Keychain.Name(), ""
	}
	return "file", m.cfg.KeychainNote
}

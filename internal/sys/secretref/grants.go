package secretref

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/ironpark/mako/pkg/fsutil"
)

// GrantsFile is the file, in the configuration directory, of what each
// consumer of references was last allowed to run as. It is the node's
// own: no sync carries it.
const GrantsFile = "secret-grants.json"

// Consumer is what a set of references is handed to: the program and its
// flags that get them, the execution/security policy fields that alter how
// it runs, and the references by variable.
type Consumer struct {
	Command []string
	Args    []string
	Refs    map[string]string
	Policy  []string
	// LegacyDigests holds equivalent digests computed under older policy
	// encodings so an existing peer-synced hold recorded before an upgrade
	// stays held instead of being mistaken for a local edit and auto-granted.
	// LegacyDigests does not affect Digest() and never auto-grants a consumer.
	LegacyDigests []string
}

// Digest is sha256 over the consumer's command, flags, references and
// policy fields, each length-prefixed so no two consumers share one.
func (c Consumer) Digest() string {
	h := sha256.New()
	writeList := func(h hash.Hash, list []string) {
		_ = binary.Write(h, binary.BigEndian, uint32(len(list)))
		for _, s := range list {
			_ = binary.Write(h, binary.BigEndian, uint32(len(s)))
			h.Write([]byte(s))
		}
	}
	writeList(h, c.Command)
	writeList(h, c.Args)
	var refs []string
	for _, k := range slices.Sorted(maps.Keys(c.Refs)) {
		refs = append(refs, k, c.Refs[k])
	}
	writeList(h, refs)
	if len(c.Policy) > 0 {
		writeList(h, c.Policy)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SameExec reports whether a and b hand the same secret references to the same
// command and flags, independent of auxiliary policy fields.
func (c Consumer) SameExec(other Consumer) bool {
	return slices.Equal(c.Command, other.Command) &&
		slices.Equal(c.Args, other.Args) &&
		maps.Equal(c.Refs, other.Refs)
}

// ErrNotGranted is a consumer a peer's sync changed since the user last
// had it as it is: its references are not read until the user does again.
// Saving the configuration as it is does not grant it: only an edit of
// the command, or approving it, does.
var ErrNotGranted = errors.New("a synced peer changed its command since this node's user last saved it; approve it on this node, in the desktop app's Settings › Agents or with `mako secrets approve`, or edit the command in the configuration, to let it read its secret references")

// ErrChanged is an approval of a consumer that no longer waits as the
// user was shown it: a sync changed it again meanwhile, or it was
// approved or edited otherwise. It is to be shown again first.
var ErrChanged = errors.New("it changed since it was shown; review it again")

// Grants binds each consumer of references, by a key of the caller's, to
// the digest it had when this node's user last saved it, so that a peer
// whose sync rewrites the command a local reference is handed to cannot
// have the node read the secret for a program of the peer's choosing.
//
// A consumer is granted as it is when it reads as the user left it: at
// its first check, or once changed by anything but a peer's sync. A
// change a sync made is recorded by MarkSynced; a consumer whose digest
// is the one a sync left is refused until the user approves it, or edits
// it into another.
//
// Every Grants of one file is the same, and each change it makes holds
// the file's lock (GrantsFile+".lock") from the read to the write, so
// that no change another goroutine, or the GUI's or CLI's process, makes
// meanwhile is lost: a sync's mark lost so would have the next check
// grant the peer's command.
type Grants struct {
	path string
	mu   sync.Mutex
}

type grantsDoc struct {
	// Granted are the digests the user allowed, by key.
	Granted map[string]string `json:"granted,omitempty"`
	// Synced are the latest digests a peer's sync left, by key.
	Synced map[string]string `json:"synced,omitempty"`
	// SyncedPast records every unapproved digest a peer's sync has left for
	// key since its last user approval, so a second peer sync cannot cause a
	// stale local config snapshot to auto-approve an earlier synced digest.
	SyncedPast map[string][]string `json:"synced_past,omitempty"`
}

var (
	grantsMu   sync.Mutex
	grantsOpen = map[string]*Grants{}
)

// OpenGrants is the grants of the configuration directory dir: the same
// for every call with the directory.
func OpenGrants(dir string) *Grants {
	path := filepath.Join(dir, GrantsFile)
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	grantsMu.Lock()
	defer grantsMu.Unlock()
	g, ok := grantsOpen[path]
	if !ok {
		g = &Grants{path: path}
		grantsOpen[path] = g
	}
	return g
}

// lock holds the grants against every other change, in this process and
// in others, until the returned func is called.
func (g *Grants) lock() (func(), error) {
	g.mu.Lock()
	if err := os.MkdirAll(filepath.Dir(g.path), 0o700); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	f, err := os.OpenFile(g.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		g.mu.Unlock()
		return nil, err
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		g.mu.Unlock()
		return nil, fmt.Errorf("%s: lock: %w", g.path, err)
	}
	return func() {
		unlockFile(f)
		_ = f.Close()
		g.mu.Unlock()
	}, nil
}

// Path is the grants' file.
func (g *Grants) Path() string { return g.path }

func (g *Grants) load() (grantsDoc, error) {
	var doc grantsDoc
	body, err := os.ReadFile(g.path)
	if errors.Is(err, os.ErrNotExist) {
		return doc, nil
	}
	if err != nil {
		return doc, err
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return grantsDoc{}, fmt.Errorf("%s: %w", g.path, err)
	}
	return doc, nil
}

func (g *Grants) save(doc grantsDoc) error {
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(g.path), 0o700); err != nil {
		return err
	}
	// fsutil.Write's temporary file, renamed in place, is the user's alone.
	if err := fsutil.Write(g.path, append(body, '\n')); err != nil {
		return err
	}
	return os.Chmod(g.path, 0o600)
}

func (doc grantsDoc) isSyncedDigest(key, digest string) bool {
	if doc.Synced[key] == digest {
		return true
	}
	return slices.Contains(doc.SyncedPast[key], digest)
}

func (doc grantsDoc) isSyncedConsumer(key string, c Consumer) bool {
	if doc.isSyncedDigest(key, c.Digest()) {
		return true
	}
	for _, ld := range c.LegacyDigests {
		if ld != "" && doc.isSyncedDigest(key, ld) {
			return true
		}
	}
	return false
}

// Check reports whether consumer key may have its references read as c
// is now, granting it when it reads as the user left it.
func (g *Grants) Check(key string, c Consumer) error {
	unlock, err := g.lock()
	if err != nil {
		return err
	}
	defer unlock()
	doc, err := g.load()
	if err != nil {
		return err
	}
	d := c.Digest()
	if doc.Granted[key] == d {
		return nil
	}
	if doc.isSyncedConsumer(key, c) {
		return fmt.Errorf("%s: %w", key, ErrNotGranted)
	}
	return g.grantLocked(doc, key, d)
}

// Approve grants consumer key as c is now, whatever changed it.
func (g *Grants) Approve(key string, c Consumer) error {
	unlock, err := g.lock()
	if err != nil {
		return err
	}
	defer unlock()
	doc, err := g.load()
	if err != nil {
		return err
	}
	if doc.Granted[key] == c.Digest() && doc.Synced[key] == "" && len(doc.SyncedPast[key]) == 0 {
		return nil
	}
	return g.grantLocked(doc, key, c.Digest())
}

// IsHeld reports whether consumer key is currently held back as c by a peer's
// sync without user approval.
func (g *Grants) IsHeld(key string, c Consumer) (bool, error) {
	unlock, err := g.lock()
	if err != nil {
		return false, err
	}
	defer unlock()
	doc, err := g.load()
	if err != nil {
		return false, err
	}
	if doc.Granted[key] == c.Digest() {
		return false, nil
	}
	return doc.isSyncedConsumer(key, c), nil
}

// ApproveLocalEdit grants consumer key as c when the user saves a local
// edit, refusing to auto-approve any digest previously marked synced by a
// peer (such as an older synced digest carried in a stale in-memory config
// snapshot).
func (g *Grants) ApproveLocalEdit(key string, c Consumer) error {
	unlock, err := g.lock()
	if err != nil {
		return err
	}
	defer unlock()
	doc, err := g.load()
	if err != nil {
		return err
	}
	d := c.Digest()
	if doc.Granted[key] == d && doc.Synced[key] == "" && len(doc.SyncedPast[key]) == 0 {
		return nil
	}
	if doc.isSyncedConsumer(key, c) {
		return nil
	}
	return g.grantLocked(doc, key, d)
}

func (g *Grants) grantLocked(doc grantsDoc, key, digest string) error {
	if doc.Granted == nil {
		doc.Granted = map[string]string{}
	}
	doc.Granted[key] = digest
	delete(doc.Synced, key)
	delete(doc.SyncedPast, key)
	return g.save(doc)
}

// MarkSynced records that a peer's sync left consumer key as c, which is
// then refused until approved. One that reads as granted already stays
// granted.
func (g *Grants) MarkSynced(key string, c Consumer) error {
	unlock, err := g.lock()
	if err != nil {
		return err
	}
	defer unlock()
	doc, err := g.load()
	if err != nil {
		return err
	}
	d := c.Digest()
	if doc.Granted[key] == d {
		if doc.Synced[key] == "" {
			return nil
		}
		delete(doc.Synced, key)
		return g.save(doc)
	}
	changed := false
	if doc.Synced[key] != d {
		if doc.Synced == nil {
			doc.Synced = map[string]string{}
		}
		doc.Synced[key] = d
		changed = true
	}
	if !slices.Contains(doc.SyncedPast[key], d) {
		if doc.SyncedPast == nil {
			doc.SyncedPast = map[string][]string{}
		}
		doc.SyncedPast[key] = append(doc.SyncedPast[key], d)
		changed = true
	}
	if !changed {
		return nil
	}
	return g.save(doc)
}

// Held are the keys, of consumers, of those Check refuses as they are
// now: each one a peer's sync left as it is and the user has not
// approved, sorted. A key a sync marked whose consumer reads otherwise
// since is not held, nor one consumers do not have.
func (g *Grants) Held(consumers map[string]Consumer) ([]string, error) {
	unlock, err := g.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	doc, err := g.load()
	if err != nil {
		return nil, err
	}
	keys := map[string]struct{}{}
	for k := range doc.Synced {
		keys[k] = struct{}{}
	}
	for k := range doc.SyncedPast {
		keys[k] = struct{}{}
	}
	var out []string
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		c, ok := consumers[key]
		if !ok {
			continue
		}
		if d := c.Digest(); doc.isSyncedConsumer(key, c) && doc.Granted[key] != d {
			out = append(out, key)
		}
	}
	return out, nil
}

// ApproveHeld grants consumer key as c, the user's answer to being shown
// c as Held. It is refused with ErrChanged unless c is still what the
// sync left: approving what the user read must not let through another
// command a sync left while they read it. One granted as c already, and
// held no longer, is no error.
func (g *Grants) ApproveHeld(key string, c Consumer) error {
	unlock, err := g.lock()
	if err != nil {
		return err
	}
	defer unlock()
	doc, err := g.load()
	if err != nil {
		return err
	}
	d := c.Digest()
	switch {
	case doc.Synced[key] == d || (doc.Synced[key] != "" && slices.Contains(c.LegacyDigests, doc.Synced[key])):
		return g.grantLocked(doc, key, d)
	case doc.Synced[key] == "" && doc.Granted[key] == d:
		return nil
	}
	return fmt.Errorf("%s: %w", key, ErrChanged)
}

// Pending are the keys a sync changed and the user has not approved,
// sorted.
func (g *Grants) Pending() ([]string, error) {
	unlock, err := g.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	doc, err := g.load()
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(doc.Synced)), nil
}

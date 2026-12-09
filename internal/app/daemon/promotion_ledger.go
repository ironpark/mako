package daemon

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/ironpark/mako/pkg/fsutil"
)

// PromoPhase is the durable lifecycle state of a promotion attempt in
// promotions.json.
type PromoPhase string

const (
	PromoIntended PromoPhase = "intended"
	PromoMade     PromoPhase = "made"
	PromoMoved    PromoPhase = "moved"
	PromoOrphaned PromoPhase = "orphaned"
)

const promotionLedgerVersion = 1

// PromotionEntry records a single worktree promotion (or orphaned fresh
// worktree) keyed by a 128-bit random Token ("prm_<hex>") in promotions.json.
type PromotionEntry struct {
	Token          string            `json:"token"`
	SessionID      string            `json:"session_id"`
	Repo           string            `json:"repo"`
	SourceProject  string            `json:"source_project"`
	WorktreePath   string            `json:"worktree_path"`
	DestProject    string            `json:"dest_project"`
	Branch         string            `json:"branch"`
	BaseOID        string            `json:"base_oid"`
	SnapshotPrefix string            `json:"snapshot_prefix"`
	BootstrapFiles map[string]string `json:"bootstrap_files,omitempty"`
	Phase          PromoPhase        `json:"phase"`
	OrphanReason   string            `json:"orphan_reason,omitempty"`
	MainCleaned    bool              `json:"main_cleaned,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

func (e PromotionEntry) clone() PromotionEntry {
	if e.BootstrapFiles != nil {
		e.BootstrapFiles = maps.Clone(e.BootstrapFiles)
	}
	return e
}

type promotionLedgerFile struct {
	Version int                       `json:"version"`
	NodeID  string                    `json:"node_id"`
	Entries map[string]PromotionEntry `json:"entries"`
}

// PromotionLedger is a token-keyed, synchronous copy-on-write (COW) durable
// ledger persisted at <makoDir>/promotions.json (Invariants I4 & I6).
//
// Every mutation computes a deep COW copy, writes and fsyncs to a temp file,
// and atomically renames over promotions.json BEFORE swapping the in-memory
// map. Readers acquire only mu.RLock and never block on disk I/O; disk write
// failures leave in-memory state 100% untouched (eliminating C1 phantom
// markers).
type PromotionLedger struct {
	commitMu sync.Mutex
	mu       sync.RWMutex
	path     string
	nodeID   string
	entries  map[string]PromotionEntry

	// write replaces path atomically; fsutil.Write when nil (test hook).
	write func(path string, data []byte) error
}

func newPromotionLedger() *PromotionLedger {
	return &PromotionLedger{
		entries: map[string]PromotionEntry{},
	}
}

func (l *PromotionLedger) writeFile(path string, data []byte) error {
	if l.write != nil {
		return l.write(path, data)
	}
	return fsutil.Write(path, data)
}

// Load reads promotions.json from path for nodeID. A missing file initializes
// an empty ledger; corrupt JSON or a mismatched node_id fails closed.
func (l *PromotionLedger) Load(path, nodeID string) error {
	l.commitMu.Lock()
	defer l.commitMu.Unlock()

	loaded := map[string]PromotionEntry{}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read promotion ledger: %w", err)
	}
	if err == nil && len(data) > 0 {
		var f promotionLedgerFile
		if err := json.Unmarshal(data, &f); err != nil {
			return fmt.Errorf("parse promotion ledger: %w", err)
		}
		if f.Version > promotionLedgerVersion {
			return fmt.Errorf("unsupported promotion ledger version %d", f.Version)
		}
		if f.NodeID != "" && nodeID != "" && f.NodeID != nodeID {
			return fmt.Errorf("promotion ledger belongs to node %q, not %q", f.NodeID, nodeID)
		}
		for tok, entry := range f.Entries {
			if entry.Token == "" {
				entry.Token = tok
			}
			loaded[entry.Token] = entry.clone()
		}
	}

	l.mu.Lock()
	l.path = path
	l.nodeID = nodeID
	l.entries = loaded
	l.mu.Unlock()
	return nil
}

// Commit applies fn to a deep COW clone of all ledger entries, durably writes
// and fsyncs promotions.json, and swaps the in-memory map ONLY after disk
// persistence succeeds.
func (l *PromotionLedger) Commit(fn func(entries map[string]PromotionEntry) error) error {
	l.commitMu.Lock()
	defer l.commitMu.Unlock()

	l.mu.RLock()
	path := l.path
	nodeID := l.nodeID
	next := make(map[string]PromotionEntry, len(l.entries))
	for k, v := range l.entries {
		next[k] = v.clone()
	}
	l.mu.RUnlock()

	if err := fn(next); err != nil {
		return err
	}

	if path != "" {
		data, err := json.MarshalIndent(promotionLedgerFile{
			Version: promotionLedgerVersion,
			NodeID:  nodeID,
			Entries: next,
		}, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal promotion ledger: %w", err)
		}
		if err := l.writeFile(path, data); err != nil {
			return fmt.Errorf("write promotion ledger: %w", err)
		}
	}

	l.mu.Lock()
	l.entries = next
	l.mu.Unlock()
	return nil
}

// Put inserts or replaces entry keyed by entry.Token durably via COW Commit.
func (l *PromotionLedger) Put(entry PromotionEntry) error {
	if entry.Token == "" {
		return errors.New("promotion ledger: missing token")
	}
	now := time.Now().UTC()
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = now
	}
	entry.UpdatedAt = now
	return l.Commit(func(entries map[string]PromotionEntry) error {
		entries[entry.Token] = entry.clone()
		return nil
	})
}

// Update mutates an existing entry keyed by token durably via COW Commit.
func (l *PromotionLedger) Update(token string, fn func(*PromotionEntry) error) error {
	if token == "" {
		return errors.New("promotion ledger: missing token")
	}
	return l.Commit(func(entries map[string]PromotionEntry) error {
		entry, ok := entries[token]
		if !ok {
			return fmt.Errorf("promotion token %q not found", token)
		}
		if err := fn(&entry); err != nil {
			return err
		}
		entry.Token = token
		entry.UpdatedAt = time.Now().UTC()
		entries[token] = entry.clone()
		return nil
	})
}

// Delete removes token from the ledger durably via COW Commit.
func (l *PromotionLedger) Delete(token string) error {
	if token == "" {
		return nil
	}
	return l.Commit(func(entries map[string]PromotionEntry) error {
		if _, ok := entries[token]; !ok {
			return nil
		}
		delete(entries, token)
		return nil
	})
}

// Get returns a deep copy of the entry for token.
func (l *PromotionLedger) Get(token string) (PromotionEntry, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	entry, ok := l.entries[token]
	if !ok {
		return PromotionEntry{}, false
	}
	return entry.clone(), true
}

// List returns deep copies of all ledger entries ordered by CreatedAt then Token.
func (l *PromotionLedger) List() []PromotionEntry {
	l.mu.RLock()
	out := make([]PromotionEntry, 0, len(l.entries))
	for _, e := range l.entries {
		out = append(out, e.clone())
	}
	l.mu.RUnlock()
	slices.SortFunc(out, func(a, b PromotionEntry) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.Token, b.Token)
	})
	return out
}

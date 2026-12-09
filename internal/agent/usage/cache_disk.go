package usage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

const (
	diskCacheVersion   = 1
	defaultMaxStaleAge = 24 * time.Hour
	maxDiskCacheBytes  = 2 << 20 // 2 MiB guard against corrupt/oversized files
)

type diskCacheFile struct {
	Version            int                       `json:"version"`
	Entries            map[string]diskCacheEntry `json:"entries,omitempty"`
	ClaudeLimitedUntil map[string]int64          `json:"claude_limited_until,omitempty"`
}

type diskCacheEntry struct {
	AccountKeyHash    string          `json:"account_key_hash,omitempty"`
	ProviderAccountID string          `json:"provider_account_id,omitempty"`
	Usage             json.RawMessage `json:"usage,omitempty"`
	ExpiresAt         int64           `json:"expires_at,omitempty"`
	LastGood          json.RawMessage `json:"last_good,omitempty"`
	LastGoodAt        int64           `json:"last_good_at,omitempty"`
	APIFetchedAt      int64           `json:"api_fetched_at,omitempty"`
}

var (
	diskProtoMarshal   = protojson.MarshalOptions{UseProtoNames: true}
	diskProtoUnmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}
)

func (c *Collector) maxStaleAge() time.Duration {
	if c.MaxStaleAge > 0 {
		return c.MaxStaleAge
	}
	return defaultMaxStaleAge
}

// ensureLoadedLocked lazily loads persisted cache state from c.CachePath once.
// Corrupt or unreadable files are ignored so collection always degrades safely.
// Caller must hold c.mu.
func (c *Collector) ensureLoadedLocked() {
	if c.diskLoaded {
		return
	}
	c.diskLoaded = true
	if c.CachePath == "" {
		return
	}
	info, err := os.Stat(c.CachePath)
	if err != nil || info.IsDir() || info.Size() > maxDiskCacheBytes {
		return
	}
	raw, err := os.ReadFile(c.CachePath)
	if err != nil {
		return
	}
	var disk diskCacheFile
	if err := json.Unmarshal(raw, &disk); err != nil || disk.Version != diskCacheVersion {
		return
	}

	now := c.now()
	maxStale := c.maxStaleAge()

	if len(disk.Entries) > 0 {
		if c.cache == nil {
			c.cache = make(map[string]cacheEntry, len(disk.Entries))
		}
		for keyHash, de := range disk.Entries {
			if keyHash == "" {
				continue
			}
			var entry cacheEntry
			entry.accountKeyHash = de.AccountKeyHash
			entry.providerAccountID = de.ProviderAccountID
			if de.ExpiresAt > 0 {
				entry.expiresAt = time.Unix(de.ExpiresAt, 0)
			}
			if de.LastGoodAt > 0 {
				entry.lastGoodAt = time.Unix(de.LastGoodAt, 0)
			}
			if de.APIFetchedAt > 0 {
				entry.apiFetchedAt = time.Unix(de.APIFetchedAt, 0)
			}
			if len(de.Usage) > 0 {
				u := &protocol.AgentAccountUsage{}
				if diskProtoUnmarshal.Unmarshal(de.Usage, u) == nil && u.GetAgent() != "" {
					entry.usage = u
				}
			}
			if len(de.LastGood) > 0 {
				lg := &protocol.AgentAccountUsage{}
				if diskProtoUnmarshal.Unmarshal(de.LastGood, lg) == nil && lg.GetStatus() == "available" && lg.GetAgent() != "" {
					if entry.lastGoodAt.IsZero() && lg.GetFetchedAt() > 0 {
						entry.lastGoodAt = time.Unix(lg.GetFetchedAt(), 0)
					}
					if entry.lastGoodAt.IsZero() || now.Sub(entry.lastGoodAt) <= maxStale {
						entry.lastGood = lg
					}
				}
			}
			// Drop entries that have neither a fresh usage snapshot nor a usable lastGood.
			freshUsage := entry.usage != nil && now.Before(entry.expiresAt)
			if !freshUsage && entry.lastGood == nil {
				continue
			}
			if !freshUsage {
				entry.usage = nil
				entry.expiresAt = time.Time{}
			}
			c.cache[keyHash] = entry
		}
	}

	if len(disk.ClaudeLimitedUntil) > 0 {
		if c.claudeLimitedUntil == nil {
			c.claudeLimitedUntil = make(map[string]time.Time, len(disk.ClaudeLimitedUntil))
		}
		for tokHash, untilUnix := range disk.ClaudeLimitedUntil {
			if tokHash == "" || untilUnix <= 0 {
				continue
			}
			until := time.Unix(untilUnix, 0)
			if now.Before(until) {
				c.claudeLimitedUntil[tokHash] = until
			}
		}
	}
}

// snapshotDiskLocked builds the serialized JSON payload for c.CachePath.
// Caller must hold c.mu.
func (c *Collector) snapshotDiskLocked(now time.Time) ([]byte, bool) {
	if c.CachePath == "" {
		return nil, false
	}
	maxStale := c.maxStaleAge()
	out := diskCacheFile{
		Version: diskCacheVersion,
	}

	for keyHash, e := range c.cache {
		var de diskCacheEntry
		de.AccountKeyHash = e.accountKeyHash
		de.ProviderAccountID = e.providerAccountID
		if e.usage != nil && now.Before(e.expiresAt) {
			if b, err := diskProtoMarshal.Marshal(e.usage); err == nil {
				de.Usage = b
				de.ExpiresAt = e.expiresAt.Unix()
			}
		}
		if e.lastGood != nil && (e.lastGoodAt.IsZero() || now.Sub(e.lastGoodAt) <= maxStale) {
			if b, err := diskProtoMarshal.Marshal(e.lastGood); err == nil {
				de.LastGood = b
				if !e.lastGoodAt.IsZero() {
					de.LastGoodAt = e.lastGoodAt.Unix()
				} else if e.lastGood.GetFetchedAt() > 0 {
					de.LastGoodAt = e.lastGood.GetFetchedAt()
				}
				if !e.apiFetchedAt.IsZero() {
					de.APIFetchedAt = e.apiFetchedAt.Unix()
				}
			}
		}
		if len(de.Usage) == 0 && len(de.LastGood) == 0 {
			continue
		}
		if out.Entries == nil {
			out.Entries = make(map[string]diskCacheEntry)
		}
		out.Entries[keyHash] = de
	}

	for tokHash, until := range c.claudeLimitedUntil {
		if now.Before(until) {
			if out.ClaudeLimitedUntil == nil {
				out.ClaudeLimitedUntil = make(map[string]int64)
			}
			out.ClaudeLimitedUntil[tokHash] = until.Unix()
		}
	}

	raw, err := json.Marshal(out)
	if err != nil {
		return nil, false
	}
	c.lastDiskSave = now
	return raw, true
}

// writeDisk writes serialized cache bytes atomically with mode 0600.
// Must be called WITHOUT holding c.mu.
func (c *Collector) writeDisk(raw []byte) {
	if c.CachePath == "" || len(raw) == 0 {
		return
	}
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(c.CachePath), 0o700); err != nil {
		return
	}
	_ = fsutil.WriteMode(c.CachePath, raw, 0o600)
}

package usage

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/ironpark/mako/pkg/fsutil"
)

const (
	hmacKeyBytes           = 32
	codexAccessTokenDomain = "codex-access-token\x00"
	defaultHMACKeyFilename = "usage-hmac.key"
)

var (
	ephemeralKeyOnce sync.Once
	ephemeralKey     []byte
)

func processEphemeralHMACKey() []byte {
	ephemeralKeyOnce.Do(func() {
		k := make([]byte, hmacKeyBytes)
		if _, err := rand.Read(k); err != nil {
			panic("usage: crypto/rand failed: " + err.Error())
		}
		ephemeralKey = k
	})
	return ephemeralKey
}

// getHMACKey returns the Collector's 32-byte HMAC key, loading or creating a
// persisted 0600 key at HMACKeyPath (or `<dir(CachePath)>/usage-hmac.key`) when
// disk storage is configured, or generating a per-Collector ephemeral 32-byte
// key for in-memory Collectors.
func (c *Collector) getHMACKey() []byte {
	c.hmacMu.Lock()
	defer c.hmacMu.Unlock()
	if len(c.hmacKey) == hmacKeyBytes {
		return c.hmacKey
	}

	keyPath := c.HMACKeyPath
	if keyPath == "" && c.CachePath != "" {
		keyPath = filepath.Join(filepath.Dir(c.CachePath), defaultHMACKeyFilename)
	}
	if keyPath != "" {
		if raw, err := os.ReadFile(keyPath); err == nil && len(raw) == hmacKeyBytes {
			c.hmacKey = raw
			return c.hmacKey
		}
	}

	key := make([]byte, hmacKeyBytes)
	if _, err := rand.Read(key); err != nil {
		panic("usage: crypto/rand failed: " + err.Error())
	}

	if keyPath != "" {
		if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err == nil {
			// Create exclusively first so concurrent daemons never clobber an
			// already-persisted valid key.
			f, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err == nil {
				_, werr := f.Write(key)
				if werr == nil {
					werr = f.Sync()
				}
				cerr := f.Close()
				if werr == nil && cerr == nil {
					_ = os.Chmod(keyPath, 0o600)
				} else {
					_ = os.Remove(keyPath)
					_ = fsutil.WriteMode(keyPath, key, 0o600)
				}
			} else if errors.Is(err, os.ErrExist) {
				if raw, rerr := os.ReadFile(keyPath); rerr == nil && len(raw) == hmacKeyBytes {
					key = raw
				} else {
					// Corrupt or truncated key file: replace atomically with mode 0600.
					_ = fsutil.WriteMode(keyPath, key, 0o600)
				}
			}
		}
	}

	c.hmacKey = key
	return c.hmacKey
}

// codexAccessTokenHMAC returns HMAC-SHA256(key, "codex-access-token\x00"+token)
// as lowercase hex so CODEX_ACCESS_TOKEN values are isolated without ever
// persisting raw tokens or unsalted SHA-256 digests.
func codexAccessTokenHMAC(key []byte, token string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(codexAccessTokenDomain))
	mac.Write([]byte(token))
	return hex.EncodeToString(mac.Sum(nil))
}

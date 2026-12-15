package acp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/pkg/fsutil"
)

// CatalogFile is the filename of the daemon-maintained ACP model catalog cache
// under Mako's configuration directory.
const CatalogFile = "acp-catalog.json"

const (
	// CatalogCacheTTL is the TTL for non-empty cached ACP model catalogs shared
	// by the daemon and the desktop GUI.
	CatalogCacheTTL = 24 * time.Hour
	// CatalogEmptyCacheTTL is the shorter TTL for verified empty ACP catalogs.
	CatalogEmptyCacheTTL = 1 * time.Hour
)

// CatalogKeyInput carries the resolved launch attributes that determine an ACP
// agent's model catalog identity. Shared by the daemon and the desktop GUI.
type CatalogKeyInput struct {
	Command     []string
	ACP         *spec.ACPSettings
	Sandbox     string
	Env         map[string]string
	IsolateHome bool
}

// BinaryCacheKey computes a stable cache key for command based on the resolved
// executable path, its modification time, and command arguments so shared
// wrapper binaries (npx, node, uvx, python3) do not collide.
func BinaryCacheKey(command []string) string {
	if len(command) == 0 || command[0] == "" {
		return ""
	}
	resolved, err := exec.LookPath(command[0])
	if err != nil {
		return ""
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(resolved)
	b.WriteByte(0)
	b.WriteString(fi.ModTime().UTC().Format(time.RFC3339Nano))
	for _, arg := range command[1:] {
		b.WriteByte(0)
		b.WriteString(arg)
	}
	return b.String()
}

// CatalogCacheKey computes the canonical ACP model catalog cache key for in.
// Stdio agents omit the transport/endpoint suffix so existing disk caches stay
// valid; non-stdio agents append their normalized transport and a truncated
// SHA-256 hash of their trimmed endpoint so credentials never reach disk.
func CatalogCacheKey(in CatalogKeyInput) string {
	binKey := BinaryCacheKey(in.Command)
	if binKey == "" {
		binKey = strings.Join(in.Command, "\x00")
	}
	ver := spec.ACPVersionAuto
	auth := ""
	if in.ACP != nil {
		if v, err := in.ACP.EffectiveVersion(); err == nil {
			ver = v
		} else if raw := strings.TrimSpace(in.ACP.Version); raw != "" {
			ver = raw
		}
		auth = strings.TrimSpace(in.ACP.AuthMethod)
	}
	iso := "0"
	if in.IsolateHome {
		iso = "1"
	}
	envHash := hashCatalogConfigEnv(in.Env)
	key := binKey + "\x00ver=" + ver + "\x00auth=" + auth + "\x00iso=" + iso + "\x00sb=" + in.Sandbox + "\x00env=" + envHash
	if t, err := in.ACP.EffectiveTransport(); err == nil && t != spec.ACPTransportStdio {
		var ep string
		if in.ACP != nil {
			ep = strings.TrimSpace(in.ACP.Endpoint)
		}
		key += "\x00transport=" + t + "\x00endpoint=" + hashCatalogEndpoint(ep)
	}
	return key
}

// hashCatalogEndpoint hashes an ACP endpoint for a catalog key, so credentials
// or tokens in its URL never reach the disk cache file.
func hashCatalogEndpoint(endpoint string) string {
	sum := sha256.Sum256([]byte(endpoint))
	return hex.EncodeToString(sum[:8])
}

// hashCatalogConfigEnv hashes sorted non-session-scoped environment variables
// so provider/base-URL/API-endpoint env changes invalidate cached model
// catalogs without leaking env values into the disk cache file.
func hashCatalogConfigEnv(env map[string]string) string {
	if len(env) == 0 {
		return ""
	}
	h := sha256.New()
	wrote := false
	for _, k := range slices.Sorted(maps.Keys(env)) {
		if agent.IsSessionScopedEnv(k) || strings.HasPrefix(k, "AGENT_MAKO_") || k == "SSH_AUTH_SOCK" {
			continue
		}
		wrote = true
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{'='})
		_, _ = h.Write([]byte(env[k]))
		_, _ = h.Write([]byte{0})
	}
	if !wrote {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// CachedCatalog holds the discovered models for a single configured ACP agent.
// An entry with Empty == true (and len(Models) == 0) records a verified probe
// that advertised no model configOptions, avoiding repeated probes.
type CachedCatalog struct {
	Key       string            `json:"key,omitempty"`
	UpdatedAt time.Time         `json:"updated_at"`
	Models    []agent.ModelInfo `json:"models,omitempty"`
	Empty     bool              `json:"empty,omitempty"`
}

type catalogFileDoc struct {
	Version int                      `json:"version"`
	Agents  map[string]CachedCatalog `json:"agents"`
}

const catalogFileVersion = 1

var catalogFileMu sync.Mutex

// CatalogPath returns the path to Mako's ACP model catalog cache file under makoDir.
func CatalogPath(makoDir string) string {
	if makoDir == "" {
		return ""
	}
	return filepath.Join(makoDir, CatalogFile)
}

// LoadCatalog reads the cached model list for agentName from makoDir.
// expectedKey must be non-empty and match the stored entry key (fail-closed)
// so binary, command, endpoint, or env changes trigger fresh discovery.
// maxAge applies to non-empty entries; maxEmptyAge applies to cached empty results
// (defaulting to maxAge when <= 0).
func LoadCatalog(makoDir, agentName, expectedKey string, maxAge time.Duration) ([]agent.ModelInfo, bool) {
	return LoadCatalogWithEmptyTTL(makoDir, agentName, expectedKey, maxAge, maxAge)
}

// LoadCatalogWithEmptyTTL behaves like LoadCatalog with a distinct TTL for
// cached empty catalogs. Fails closed when makoDir, agentName, or expectedKey
// is empty.
func LoadCatalogWithEmptyTTL(makoDir, agentName, expectedKey string, maxAge, maxEmptyAge time.Duration) ([]agent.ModelInfo, bool) {
	if makoDir == "" || agentName == "" || expectedKey == "" {
		return nil, false
	}
	catalogFileMu.Lock()
	defer catalogFileMu.Unlock()

	doc := readCatalogDocLocked(CatalogPath(makoDir))
	entry, ok := doc.Agents[agentName]
	if !ok || (len(entry.Models) == 0 && !entry.Empty) {
		return nil, false
	}
	if entry.Key != expectedKey {
		return nil, false
	}
	ttl := maxAge
	if len(entry.Models) == 0 && entry.Empty && maxEmptyAge > 0 {
		ttl = maxEmptyAge
	}
	if ttl > 0 && (entry.UpdatedAt.IsZero() || time.Since(entry.UpdatedAt) > ttl) {
		return nil, false
	}
	return cloneModelInfos(entry.Models), true
}

// SaveCatalog persists models (including an empty verified result) for
// agentName under makoDir atomically (0600). Fails closed when makoDir,
// agentName, or key is empty.
func SaveCatalog(makoDir, agentName, key string, models []agent.ModelInfo) error {
	if makoDir == "" {
		return errors.New("acp: catalog directory is empty")
	}
	if agentName == "" {
		return errors.New("acp: catalog agent name is empty")
	}
	if key == "" {
		return errors.New("acp: catalog cache key is empty")
	}
	path := CatalogPath(makoDir)
	catalogFileMu.Lock()
	defer catalogFileMu.Unlock()

	doc := readCatalogDocLocked(path)
	if doc.Agents == nil {
		doc.Agents = map[string]CachedCatalog{}
	}
	doc.Version = catalogFileVersion
	doc.Agents[agentName] = CachedCatalog{
		Key:       key,
		UpdatedAt: time.Now().UTC(),
		Models:    cloneModelInfos(models),
		Empty:     len(models) == 0,
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return fsutil.Write(path, append(raw, '\n'))
}

func readCatalogDocLocked(path string) catalogFileDoc {
	var doc catalogFileDoc
	raw, err := os.ReadFile(path)
	if err != nil {
		return doc
	}
	if json.Unmarshal(raw, &doc) != nil || doc.Version != catalogFileVersion {
		return catalogFileDoc{}
	}
	return doc
}

func cloneModelInfos(in []agent.ModelInfo) []agent.ModelInfo {
	if len(in) == 0 {
		return nil
	}
	out := make([]agent.ModelInfo, len(in))
	for i, m := range in {
		out[i] = agent.ModelInfo{
			ID:       m.ID,
			Name:     m.Name,
			Efforts:  slices.Clone(m.Efforts),
			Overflow: m.Overflow,
		}
	}
	return out
}

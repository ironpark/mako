package acp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/pkg/fsutil"
)

// CatalogFile is the filename of the daemon-maintained ACP model catalog cache
// under Mako's configuration directory.
const CatalogFile = "acp-catalog.json"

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
// When expectedKey is non-empty, entries with a mismatched key are ignored so
// binary, command, or env changes trigger fresh discovery.
// maxAge applies to non-empty entries; maxEmptyAge applies to cached empty results
// (defaulting to maxAge when <= 0).
func LoadCatalog(makoDir, agentName, expectedKey string, maxAge time.Duration) ([]agent.ModelInfo, bool) {
	return LoadCatalogWithEmptyTTL(makoDir, agentName, expectedKey, maxAge, maxAge)
}

// LoadCatalogWithEmptyTTL behaves like LoadCatalog with a distinct TTL for
// cached empty catalogs.
func LoadCatalogWithEmptyTTL(makoDir, agentName, expectedKey string, maxAge, maxEmptyAge time.Duration) ([]agent.ModelInfo, bool) {
	if makoDir == "" || agentName == "" {
		return nil, false
	}
	catalogFileMu.Lock()
	defer catalogFileMu.Unlock()

	doc := readCatalogDocLocked(CatalogPath(makoDir))
	entry, ok := doc.Agents[agentName]
	if !ok || (len(entry.Models) == 0 && !entry.Empty) {
		return nil, false
	}
	if expectedKey != "" && entry.Key != expectedKey {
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
// agentName under makoDir atomically (0600).
func SaveCatalog(makoDir, agentName, key string, models []agent.ModelInfo) error {
	if makoDir == "" || agentName == "" {
		return nil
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

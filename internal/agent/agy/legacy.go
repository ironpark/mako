package agy

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/ironpark/mako/internal/sys/homefs"
)

// Earlier releases installed a sidecar in agy's home to push messages
// through, by this ID and name. The agy CLI starts no sidecars, and other
// Antigravity programs only ever started it for nothing.
const (
	legacySidecarID   = "mako-bridge"
	legacySidecarName = "Mako Agent Bridge"
	legacySidecarArg  = "agy-sidecar"
)

// CleanLegacy removes that sidecar and the entry that enabled it from home.
// One the user made or changed into something else of the same ID stays, as
// does any file that does not read as what agy keeps there.
func (*Agent) CleanLegacy(home string) error {
	dir := filepath.Join(home, ".gemini", "config")
	folder := filepath.Join(dir, "sidecars", legacySidecarID)
	manifest := filepath.Join(folder, "sidecar.json")
	body, err := homefs.ReadFile(manifest)
	installed := err == nil
	switch {
	case errors.Is(err, os.ErrNotExist):
		// Its folder may be the user's, with no manifest yet.
		if _, err := homefs.Lstat(folder); err == nil {
			return nil
		}
	case err != nil:
		return err
	case !isLegacySidecar(body):
		return nil
	}
	// The entry goes first: were the manifest gone with it left, nothing
	// would say any more whose it was, though its ID still does.
	if err := disableLegacySidecar(filepath.Join(dir, "config.json")); err != nil {
		return err
	}
	if !installed {
		return nil
	}
	if err := homefs.Remove(manifest); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// It stays with what else the user put in it.
	_ = homefs.Remove(folder)
	return nil
}

// trimBOM is b without the byte-order mark agy reads its files with too.
func trimBOM(b []byte) []byte { return bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")) }

func isLegacySidecar(manifest []byte) bool {
	var m struct {
		Name string   `json:"display_name"`
		Args []string `json:"args"`
	}
	return json.Unmarshal(trimBOM(manifest), &m) == nil &&
		m.Name == legacySidecarName && slices.Contains(m.Args, legacySidecarArg)
}

// disableLegacySidecar takes the sidecar's entry out of the config.json at
// path, every other value kept as it is written.
func disableLegacySidecar(path string) error {
	body, err := homefs.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var doc, sidecars map[string]json.RawMessage
	if json.Unmarshal(trimBOM(body), &doc) != nil || json.Unmarshal(doc["sidecars"], &sidecars) != nil {
		return nil
	}
	if _, ok := sidecars[legacySidecarID]; !ok {
		return nil
	}
	delete(sidecars, legacySidecarID)
	if len(sidecars) == 0 {
		delete(doc, "sidecars")
	} else if doc["sidecars"], err = json.Marshal(sidecars); err != nil {
		return err
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return err
	}
	return homefs.Write(path, out.Bytes())
}

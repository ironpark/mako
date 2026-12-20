// Package browserext discovers installed WebExtensions (MV2/MV3) from external
// desktop browsers (Chrome, Zen, Firefox, Brave, Arc, Edge, Chromium, Vivaldi),
// parses their manifest.json with _locales message substitution, and safely
// installs unpacked folders or .zip/.xpi/.crx archives for Mako's WebView.
package browserext

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// ManifestInfo holds the normalized metadata parsed from a WebExtension's manifest.json.
type ManifestInfo struct {
	Name            string
	Version         string
	Description     string
	ManifestVersion int
	Permissions     []string
	HasPopup        bool
	HasOptions      bool
	IconRelPath     string
}

type rawManifest struct {
	Name            string          `json:"name"`
	ShortName       string          `json:"short_name"`
	Version         string          `json:"version"`
	Description     string          `json:"description"`
	ManifestVersion int             `json:"manifest_version"`
	DefaultLocale   string          `json:"default_locale"`
	Permissions     []any           `json:"permissions"`
	HostPermissions []string        `json:"host_permissions"`
	OptionsPage     string          `json:"options_page"`
	OptionsUI       *rawOptionsUI   `json:"options_ui"`
	Action          *rawAction      `json:"action"`
	BrowserAction   *rawAction      `json:"browser_action"`
	PageAction      *rawAction      `json:"page_action"`
	Icons           json.RawMessage `json:"icons"`
}

type rawOptionsUI struct {
	Page string `json:"page"`
}

type rawAction struct {
	DefaultPopup string          `json:"default_popup"`
	DefaultTitle string          `json:"default_title"`
	DefaultIcon  json.RawMessage `json:"default_icon"`
}

var msgPlaceholderRE = regexp.MustCompile(`__MSG_([A-Za-z0-9_@]+)__`)

// InspectPath parses manifest.json from an unpacked extension directory or a
// .zip / .xpi / .crx archive.
func InspectPath(srcPath string) (ManifestInfo, error) {
	st, err := os.Stat(srcPath)
	if err != nil {
		return ManifestInfo{}, err
	}
	if st.IsDir() {
		return inspectDir(srcPath)
	}
	return inspectArchive(srcPath)
}

func inspectDir(dir string) (ManifestInfo, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return ManifestInfo{}, fmt.Errorf("manifest.json not found in %s: %w", dir, err)
	}
	readFile := func(rel string) ([]byte, error) {
		return os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	}
	return parseManifestBytes(raw, readFile)
}

func inspectArchive(archivePath string) (ManifestInfo, error) {
	zr, cleanup, err := openExtensionZip(archivePath)
	if err != nil {
		return ManifestInfo{}, err
	}
	defer cleanup()

	prefix, manifestFile := findManifestInZip(zr)
	if manifestFile == nil {
		return ManifestInfo{}, errors.New("manifest.json not found in extension archive")
	}
	raw, err := readZipFileLimited(manifestFile, 4<<20)
	if err != nil {
		return ManifestInfo{}, err
	}
	files := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		name := strings.TrimPrefix(filepath.ToSlash(f.Name), "./")
		if prefix != "" {
			if !strings.HasPrefix(name, prefix) {
				continue
			}
			name = strings.TrimPrefix(name, prefix)
		}
		files[name] = f
	}
	readFile := func(rel string) ([]byte, error) {
		f, ok := files[strings.TrimPrefix(rel, "/")]
		if !ok {
			return nil, os.ErrNotExist
		}
		return readZipFileLimited(f, 4<<20)
	}
	return parseManifestBytes(raw, readFile)
}

func parseManifestBytes(raw []byte, readFile func(rel string) ([]byte, error)) (ManifestInfo, error) {
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	var m rawManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return ManifestInfo{}, fmt.Errorf("invalid manifest.json: %w", err)
	}
	if m.ManifestVersion != 2 && m.ManifestVersion != 3 {
		return ManifestInfo{}, fmt.Errorf("unsupported manifest_version %d (expected 2 or 3)", m.ManifestVersion)
	}

	msgs := loadLocaleMessages(m.DefaultLocale, readFile)
	resolve := func(s string) string {
		s = strings.TrimSpace(s)
		if s == "" || len(msgs) == 0 || !strings.Contains(s, "__MSG_") {
			return s
		}
		return strings.TrimSpace(msgPlaceholderRE.ReplaceAllStringFunc(s, func(tok string) string {
			sub := msgPlaceholderRE.FindStringSubmatch(tok)
			if len(sub) == 2 {
				if v, ok := msgs[strings.ToLower(sub[1])]; ok && v != "" {
					return v
				}
			}
			return tok
		}))
	}

	name := resolve(m.Name)
	if name == "" {
		name = resolve(m.ShortName)
	}
	if name == "" {
		return ManifestInfo{}, errors.New("manifest.json is missing a name")
	}

	seenPerm := map[string]bool{}
	var perms []string
	addPerm := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seenPerm[p] {
			return
		}
		seenPerm[p] = true
		perms = append(perms, p)
	}
	for _, entry := range m.Permissions {
		if s, ok := entry.(string); ok {
			addPerm(s)
		}
	}
	for _, hp := range m.HostPermissions {
		addPerm(hp)
	}
	slices.Sort(perms)

	hasPopup := (m.Action != nil && strings.TrimSpace(m.Action.DefaultPopup) != "") ||
		(m.BrowserAction != nil && strings.TrimSpace(m.BrowserAction.DefaultPopup) != "") ||
		(m.PageAction != nil && strings.TrimSpace(m.PageAction.DefaultPopup) != "")
	hasOptions := strings.TrimSpace(m.OptionsPage) != "" || (m.OptionsUI != nil && strings.TrimSpace(m.OptionsUI.Page) != "")

	iconPath := pickIconRelPath(m.Icons)
	if iconPath == "" && m.Action != nil {
		iconPath = pickIconRelPath(m.Action.DefaultIcon)
	}
	if iconPath == "" && m.BrowserAction != nil {
		iconPath = pickIconRelPath(m.BrowserAction.DefaultIcon)
	}

	return ManifestInfo{
		Name:            name,
		Version:         strings.TrimSpace(m.Version),
		Description:     resolve(m.Description),
		ManifestVersion: m.ManifestVersion,
		Permissions:     perms,
		HasPopup:        hasPopup,
		HasOptions:      hasOptions,
		IconRelPath:     iconPath,
	}, nil
}

func loadLocaleMessages(defaultLocale string, readFile func(rel string) ([]byte, error)) map[string]string {
	if readFile == nil {
		return nil
	}
	candidates := make([]string, 0, 4)
	if loc := strings.TrimSpace(defaultLocale); loc != "" {
		candidates = append(candidates, loc, strings.ReplaceAll(loc, "-", "_"))
	}
	candidates = append(candidates, "en", "en_US")

	for _, loc := range candidates {
		data, err := readFile("_locales/" + loc + "/messages.json")
		if err != nil {
			continue
		}
		data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
		var raw map[string]struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &raw) != nil {
			continue
		}
		out := make(map[string]string, len(raw))
		for k, v := range raw {
			out[strings.ToLower(k)] = v.Message
		}
		return out
	}
	return nil
}

func pickIconRelPath(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var single string
	if json.Unmarshal(trimmed, &single) == nil && single != "" {
		return single
	}
	var bySize map[string]string
	if json.Unmarshal(trimmed, &bySize) != nil || len(bySize) == 0 {
		return ""
	}
	bestSize := -1
	bestPath := ""
	for k, p := range bySize {
		if strings.TrimSpace(p) == "" {
			continue
		}
		sz, _ := strconv.Atoi(strings.TrimSpace(k))
		if bestPath == "" || (sz >= 32 && (bestSize < 32 || sz < bestSize)) || (bestSize < 32 && sz > bestSize) {
			bestSize = sz
			bestPath = p
		}
	}
	return bestPath
}

// openExtensionZip opens a .zip, .xpi, or Chrome .crx file by locating the
// ZIP local-file-header signature ("PK\x03\x04"), cleanly skipping CRX2/CRX3
// binary preambles when present.
func openExtensionZip(archivePath string) (*zip.Reader, func(), error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	size := st.Size()
	if size < 4 {
		_ = f.Close()
		return nil, nil, errors.New("extension archive is empty")
	}

	// Scan the first 64 KiB for PK\x03\x04 (handles .zip, .xpi, .crx v2/v3).
	probeLen := min(size, int64(64<<10))
	buf := make([]byte, probeLen)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		_ = f.Close()
		return nil, nil, err
	}
	offset := bytes.Index(buf[:n], []byte{'P', 'K', 0x03, 0x04})
	if offset < 0 {
		_ = f.Close()
		return nil, nil, errors.New("file is not a valid ZIP, XPI, or CRX extension archive")
	}

	sr := io.NewSectionReader(f, int64(offset), size-int64(offset))
	zr, err := zip.NewReader(sr, size-int64(offset))
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("could not read extension archive: %w", err)
	}
	return zr, func() { _ = f.Close() }, nil
}

// findManifestInZip finds manifest.json at the archive root or inside a single
// top-level wrapper folder.
func findManifestInZip(zr *zip.Reader) (prefix string, manifest *zip.File) {
	for _, f := range zr.File {
		clean := strings.TrimPrefix(filepath.ToSlash(f.Name), "./")
		if clean == "manifest.json" {
			return "", f
		}
	}
	var candidatePrefix string
	var candidateFile *zip.File
	for _, f := range zr.File {
		clean := strings.TrimPrefix(filepath.ToSlash(f.Name), "./")
		parts := strings.Split(clean, "/")
		if len(parts) == 2 && parts[1] == "manifest.json" && parts[0] != "" && parts[0] != "__MACOSX" {
			if candidateFile != nil {
				return "", nil // ambiguous multiple top-level manifests
			}
			candidatePrefix = parts[0] + "/"
			candidateFile = f
		}
	}
	return candidatePrefix, candidateFile
}

func readZipFileLimited(f *zip.File, maxBytes int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d byte limit", f.Name, maxBytes)
	}
	return data, nil
}

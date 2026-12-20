package browserext

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/mako/internal/sys/browserprofile"
)

// DiscoveredExtension describes an extension installed in an external desktop
// browser profile (Chrome, Zen, Firefox, Brave, Arc, Edge, Chromium, Vivaldi).
type DiscoveredExtension struct {
	Browser     browserprofile.BrowserKind
	BrowserName string
	ProfileID   string
	ProfileName string
	SourceID    string
	Path        string // unpacked version dir (Chromium) or .xpi/dir (Gecko)
	Manifest    ManifestInfo
}

// Discover scans all installed desktop browser profiles on the local machine
// and returns every valid WebExtension found.
func Discover() []DiscoveredExtension {
	return DiscoverInProfiles(browserprofile.Discover())
}

// DiscoverInProfiles scans the provided browser profiles for installed extensions.
func DiscoverInProfiles(profiles []browserprofile.Profile) []DiscoveredExtension {
	var out []DiscoveredExtension
	seen := map[string]bool{}
	for _, prof := range profiles {
		spec, ok := browserprofile.LookupBrowser(prof.Browser)
		if !ok {
			continue
		}
		var found []DiscoveredExtension
		switch spec.Engine {
		case browserprofile.EngineChromium:
			found = discoverChromiumExtensions(spec, prof)
		case browserprofile.EngineGecko:
			found = discoverGeckoExtensions(spec, prof)
		}
		for _, ext := range found {
			key := string(ext.Browser) + "\x00" + ext.ProfileID + "\x00" + ext.SourceID
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, ext)
		}
	}
	slices.SortFunc(out, func(a, b DiscoveredExtension) int {
		if c := strings.Compare(strings.ToLower(a.Manifest.Name), strings.ToLower(b.Manifest.Name)); c != 0 {
			return c
		}
		if c := strings.Compare(string(a.Browser), string(b.Browser)); c != 0 {
			return c
		}
		return strings.Compare(a.SourceID, b.SourceID)
	})
	return out
}

func discoverChromiumExtensions(spec browserprofile.BrowserSpec, prof browserprofile.Profile) []DiscoveredExtension {
	extRoot := filepath.Join(prof.Dir, "Extensions")
	entries, err := os.ReadDir(extRoot)
	if err != nil {
		return nil
	}
	var out []DiscoveredExtension
	for _, ent := range entries {
		if !ent.IsDir() || ent.Name() == "Temp" {
			continue
		}
		extID := ent.Name()
		verDir := latestChromiumVersionDir(filepath.Join(extRoot, extID))
		if verDir == "" {
			continue
		}
		manifest, err := InspectPath(verDir)
		if err != nil {
			continue
		}
		out = append(out, DiscoveredExtension{
			Browser:     prof.Browser,
			BrowserName: spec.Name,
			ProfileID:   prof.ID,
			ProfileName: prof.Name,
			SourceID:    extID,
			Path:        verDir,
			Manifest:    manifest,
		})
	}
	return out
}

func latestChromiumVersionDir(extDir string) string {
	entries, err := os.ReadDir(extDir)
	if err != nil {
		return ""
	}
	var versions []string
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		candidate := filepath.Join(extDir, ent.Name())
		if _, err := os.Stat(filepath.Join(candidate, "manifest.json")); err == nil {
			versions = append(versions, ent.Name())
		}
	}
	if len(versions) == 0 {
		return ""
	}
	slices.SortFunc(versions, compareDottedVersion)
	return filepath.Join(extDir, versions[len(versions)-1])
}

func compareDottedVersion(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	n := max(len(pa), len(pb))
	for i := range n {
		var sa, sb string
		if i < len(pa) {
			sa = pa[i]
		}
		if i < len(pb) {
			sb = pb[i]
		}
		na, errA := strconv.Atoi(strings.SplitN(sa, "_", 2)[0])
		nb, errB := strconv.Atoi(strings.SplitN(sb, "_", 2)[0])
		if errA == nil && errB == nil {
			if na < nb {
				return -1
			}
			if na > nb {
				return 1
			}
			continue
		}
		if c := strings.Compare(sa, sb); c != 0 {
			return c
		}
	}
	return 0
}

func discoverGeckoExtensions(spec browserprofile.BrowserSpec, prof browserprofile.Profile) []DiscoveredExtension {
	extRoot := filepath.Join(prof.Dir, "extensions")
	entries, err := os.ReadDir(extRoot)
	if err != nil {
		return nil
	}
	var out []DiscoveredExtension
	for _, ent := range entries {
		name := ent.Name()
		fullPath := filepath.Join(extRoot, name)
		isXPI := !ent.IsDir() && strings.HasSuffix(strings.ToLower(name), ".xpi")
		if !ent.IsDir() && !isXPI {
			continue
		}
		manifest, err := InspectPath(fullPath)
		if err != nil {
			continue
		}
		sourceID := strings.TrimSuffix(name, ".xpi")
		out = append(out, DiscoveredExtension{
			Browser:     prof.Browser,
			BrowserName: spec.Name,
			ProfileID:   prof.ID,
			ProfileName: prof.Name,
			SourceID:    sourceID,
			Path:        fullPath,
			Manifest:    manifest,
		})
	}
	return out
}

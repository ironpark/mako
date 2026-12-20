package browserprofile

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

type envPaths struct {
	goos         string
	home         string
	xdgConfig    string
	appData      string
	localAppData string
}

func currentEnvPaths() envPaths {
	home, _ := os.UserHomeDir()
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg == "" && home != "" {
		xdg = filepath.Join(home, ".config")
	}
	return envPaths{
		goos:         runtime.GOOS,
		home:         home,
		xdgConfig:    xdg,
		appData:      os.Getenv("APPDATA"),
		localAppData: os.Getenv("LOCALAPPDATA"),
	}
}

// browserRootDirs returns candidate root directories for kind on env's OS.
func browserRootDirs(kind BrowserKind, env envPaths) []string {
	switch env.goos {
	case "darwin":
		if env.home == "" {
			return nil
		}
		appSup := filepath.Join(env.home, "Library", "Application Support")
		switch kind {
		case BrowserZen:
			return []string{filepath.Join(appSup, "zen"), filepath.Join(appSup, "Zen")}
		case BrowserFirefox:
			return []string{filepath.Join(appSup, "Firefox")}
		case BrowserChrome:
			return []string{filepath.Join(appSup, "Google", "Chrome")}
		case BrowserChromeCanary:
			return []string{filepath.Join(appSup, "Google", "Chrome Canary")}
		case BrowserBrave:
			return []string{filepath.Join(appSup, "BraveSoftware", "Brave-Browser")}
		case BrowserArc:
			return []string{filepath.Join(appSup, "Arc", "User Data")}
		case BrowserEdge:
			return []string{filepath.Join(appSup, "Microsoft Edge")}
		case BrowserChromium:
			return []string{filepath.Join(appSup, "Chromium")}
		case BrowserVivaldi:
			return []string{filepath.Join(appSup, "Vivaldi")}
		}
	case "linux":
		switch kind {
		case BrowserZen:
			var dirs []string
			if env.home != "" {
				dirs = append(dirs, filepath.Join(env.home, ".zen"))
			}
			if env.xdgConfig != "" {
				dirs = append(dirs, filepath.Join(env.xdgConfig, "zen"))
			}
			return dirs
		case BrowserFirefox:
			if env.home != "" {
				return []string{filepath.Join(env.home, ".mozilla", "firefox")}
			}
		case BrowserChrome:
			if env.xdgConfig != "" {
				return []string{filepath.Join(env.xdgConfig, "google-chrome")}
			}
		case BrowserChromeCanary:
			if env.xdgConfig != "" {
				return []string{filepath.Join(env.xdgConfig, "google-chrome-unstable")}
			}
		case BrowserBrave:
			if env.xdgConfig != "" {
				return []string{filepath.Join(env.xdgConfig, "BraveSoftware", "Brave-Browser")}
			}
		case BrowserEdge:
			if env.xdgConfig != "" {
				return []string{filepath.Join(env.xdgConfig, "microsoft-edge")}
			}
		case BrowserChromium:
			if env.xdgConfig != "" {
				return []string{filepath.Join(env.xdgConfig, "chromium")}
			}
		case BrowserVivaldi:
			if env.xdgConfig != "" {
				return []string{filepath.Join(env.xdgConfig, "vivaldi")}
			}
		}
	case "windows":
		switch kind {
		case BrowserZen:
			if env.appData != "" {
				return []string{filepath.Join(env.appData, "zen")}
			}
		case BrowserFirefox:
			if env.appData != "" {
				return []string{filepath.Join(env.appData, "Mozilla", "Firefox")}
			}
		case BrowserChrome:
			if env.localAppData != "" {
				return []string{filepath.Join(env.localAppData, "Google", "Chrome", "User Data")}
			}
		case BrowserChromeCanary:
			if env.localAppData != "" {
				return []string{filepath.Join(env.localAppData, "Google", "Chrome SxS", "User Data")}
			}
		case BrowserBrave:
			if env.localAppData != "" {
				return []string{filepath.Join(env.localAppData, "BraveSoftware", "Brave-Browser", "User Data")}
			}
		case BrowserEdge:
			if env.localAppData != "" {
				return []string{filepath.Join(env.localAppData, "Microsoft", "Edge", "User Data")}
			}
		case BrowserChromium:
			if env.localAppData != "" {
				return []string{filepath.Join(env.localAppData, "Chromium", "User Data")}
			}
		case BrowserVivaldi:
			if env.localAppData != "" {
				return []string{filepath.Join(env.localAppData, "Vivaldi", "User Data")}
			}
		}
	}
	return nil
}

// Discover scans all supported browsers on the local machine and returns every
// discovered profile with an existing profile directory.
func Discover() []Profile {
	return discoverWithEnv(currentEnvPaths())
}

// DiscoverBrowser returns all discovered profiles for a single browser.
func DiscoverBrowser(kind BrowserKind) []Profile {
	return discoverBrowserWithEnv(kind, currentEnvPaths())
}

// FindProfile resolves a (browser, profileID) pair from installed profiles.
// When profileID is empty, it picks the browser's default profile (or the first
// discovered profile if none is explicitly marked default).
func FindProfile(kind BrowserKind, profileID string) (Profile, error) {
	profiles := DiscoverBrowser(kind)
	if len(profiles) == 0 {
		return Profile{}, fmt.Errorf("%w: no profiles found for %s", ErrProfileNotFound, kind)
	}
	if profileID == "" {
		for _, p := range profiles {
			if p.Default {
				return p, nil
			}
		}
		return profiles[0], nil
	}
	for _, p := range profiles {
		if p.ID == profileID || p.Name == profileID {
			return p, nil
		}
	}
	return Profile{}, fmt.Errorf("%w: %s/%s", ErrProfileNotFound, kind, profileID)
}

func discoverWithEnv(env envPaths) []Profile {
	var all []Profile
	for _, spec := range supportedBrowsers {
		all = append(all, discoverBrowserWithEnv(spec.Kind, env)...)
	}
	return all
}

func discoverBrowserWithEnv(kind BrowserKind, env envPaths) []Profile {
	spec, ok := LookupBrowser(kind)
	if !ok {
		return nil
	}
	for _, root := range browserRootDirs(kind, env) {
		st, err := os.Stat(root)
		if err != nil || !st.IsDir() {
			continue
		}
		var found []Profile
		switch spec.Engine {
		case EngineGecko:
			found = discoverGeckoProfiles(kind, root)
		case EngineChromium:
			found = discoverChromiumProfiles(kind, root)
		}
		if len(found) > 0 {
			return found
		}
	}
	return nil
}

// discoverGeckoProfiles parses profiles.ini under a Gecko browser root
// (Zen, Firefox) and falls back to scanning Profiles/* when absent.
func discoverGeckoProfiles(kind BrowserKind, root string) []Profile {
	iniPath := filepath.Join(root, "profiles.ini")
	f, err := os.Open(iniPath)
	if err != nil {
		return scanGeckoProfileDirs(kind, root)
	}
	defer f.Close()

	type rawEntry struct {
		name       string
		path       string
		isRelative bool
		isDefault  bool
	}
	var (
		section        string
		current        *rawEntry
		entries        []rawEntry
		installDefault string
	)
	flush := func() {
		if current != nil && current.path != "" {
			entries = append(entries, *current)
		}
		current = nil
	}

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			flush()
			section = strings.TrimSpace(line[1 : len(line)-1])
			if strings.HasPrefix(section, "Profile") {
				current = &rawEntry{isRelative: true}
			}
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)

		if strings.HasPrefix(section, "Install") && key == "Default" && val != "" && installDefault == "" {
			installDefault = filepath.ToSlash(val)
			continue
		}
		if current == nil {
			continue
		}
		switch key {
		case "Name":
			current.name = val
		case "Path":
			current.path = val
		case "IsRelative":
			current.isRelative = val != "0"
		case "Default":
			current.isDefault = val == "1"
		}
	}
	flush()

	seen := map[string]bool{}
	profiles := make([]Profile, 0, len(entries))
	for _, e := range entries {
		dir := e.path
		if e.isRelative {
			dir = filepath.Join(root, filepath.FromSlash(e.path))
		}
		st, err := os.Stat(dir)
		if err != nil || !st.IsDir() {
			continue
		}
		if seen[dir] {
			continue
		}
		seen[dir] = true

		id := filepath.ToSlash(e.path)
		name := e.name
		if name == "" {
			name = filepath.Base(dir)
		}
		isDef := e.isDefault || (installDefault != "" && id == installDefault)
		profiles = append(profiles, Profile{
			Browser: kind,
			ID:      id,
			Name:    name,
			Dir:     dir,
			Default: isDef,
		})
	}
	if len(profiles) == 0 {
		return scanGeckoProfileDirs(kind, root)
	}
	sortProfiles(profiles)
	return profiles
}

func scanGeckoProfileDirs(kind BrowserKind, root string) []Profile {
	candidates := []string{root, filepath.Join(root, "Profiles")}
	var profiles []Profile
	seen := map[string]bool{}
	for _, parent := range candidates {
		ents, err := os.ReadDir(parent)
		if err != nil {
			continue
		}
		for _, ent := range ents {
			if !ent.IsDir() {
				continue
			}
			dir := filepath.Join(parent, ent.Name())
			if seen[dir] {
				continue
			}
			if _, err := os.Stat(filepath.Join(dir, "cookies.sqlite")); err != nil {
				continue
			}
			seen[dir] = true
			rel, err := filepath.Rel(root, dir)
			if err != nil {
				rel = ent.Name()
			}
			profiles = append(profiles, Profile{
				Browser: kind,
				ID:      filepath.ToSlash(rel),
				Name:    ent.Name(),
				Dir:     dir,
				Default: strings.Contains(strings.ToLower(ent.Name()), "default"),
			})
		}
	}
	sortProfiles(profiles)
	return profiles
}

// discoverChromiumProfiles parses Local State under a Chromium User Data root
// and falls back to scanning Default / Profile * directories.
func discoverChromiumProfiles(kind BrowserKind, root string) []Profile {
	type localState struct {
		Profile struct {
			LastUsed  string `json:"last_used"`
			InfoCache map[string]struct {
				Name     string `json:"name"`
				UserName string `json:"user_name"`
			} `json:"info_cache"`
		} `json:"profile"`
	}

	var ls localState
	if body, err := os.ReadFile(filepath.Join(root, "Local State")); err == nil {
		_ = json.Unmarshal(body, &ls)
	}

	seen := map[string]bool{}
	var profiles []Profile
	addDir := func(dirName, displayName string, isDef bool) {
		if dirName == "" || seen[dirName] {
			return
		}
		dir := filepath.Join(root, dirName)
		if chromiumCookieDBPath(dir) == "" {
			return
		}
		seen[dirName] = true
		if displayName == "" {
			displayName = dirName
		}
		profiles = append(profiles, Profile{
			Browser: kind,
			ID:      dirName,
			Name:    displayName,
			Dir:     dir,
			Default: isDef,
		})
	}

	if len(ls.Profile.InfoCache) > 0 {
		for dirName, info := range ls.Profile.InfoCache {
			label := strings.TrimSpace(info.Name)
			if label == "" {
				label = dirName
			}
			if email := strings.TrimSpace(info.UserName); email != "" && !strings.Contains(label, email) {
				label = label + " (" + email + ")"
			}
			isDef := dirName == ls.Profile.LastUsed || (ls.Profile.LastUsed == "" && dirName == "Default")
			addDir(dirName, label, isDef)
		}
	}

	// Fallback scan for any Default / Profile * directories missed by Local State.
	if ents, err := os.ReadDir(root); err == nil {
		for _, ent := range ents {
			if !ent.IsDir() {
				continue
			}
			name := ent.Name()
			if name == "Default" || strings.HasPrefix(name, "Profile ") {
				addDir(name, name, name == "Default" && ls.Profile.LastUsed == "")
			}
		}
	}

	sortProfiles(profiles)
	return profiles
}

func chromiumCookieDBPath(profileDir string) string {
	for _, rel := range []string{
		filepath.Join("Network", "Cookies"),
		"Cookies",
	} {
		p := filepath.Join(profileDir, rel)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

func sortProfiles(profiles []Profile) {
	slices.SortFunc(profiles, func(a, b Profile) int {
		if a.Default != b.Default {
			if a.Default {
				return -1
			}
			return 1
		}
		if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
}

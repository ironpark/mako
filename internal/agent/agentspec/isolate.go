package agentspec

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/skills"
	"github.com/ironpark/mako/internal/sys/homefs"
)

// IsolatedHomeBase returns the base directory for isolated agent homes:
// $MAKO_HOME/home when MAKO_HOME is set, otherwise ~/.mako/home.
func IsolatedHomeBase() (string, error) {
	if custom := os.Getenv("MAKO_HOME"); custom != "" {
		return filepath.Join(custom, "home"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".mako", "home"), nil
}

// IsolatedHomeDir returns the isolated home root for agent name under IsolatedHomeBase.
func IsolatedHomeDir(name string) (string, error) {
	base, err := IsolatedHomeBase()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, name), nil
}

// isolatedHomeSpec returns the root environment variable for agent name and
// whether name supports home isolation. For agy, rootEnv is "HOME".
func isolatedHomeSpec(name string) (rootEnv string, ok bool) {
	entry, found := registry.Lookup(name)
	if !found {
		return "", false
	}
	logs, found := entry.Driver.(agent.Logs)
	if !found {
		return "", false
	}
	if root := logs.Place().RootEnv; root != "" {
		return root, true
	}
	if name == "agy" && runtime.GOOS != "windows" {
		return "HOME", true
	}
	return "", false
}

// SupportsHomeIsolation reports whether agent name can have its settings and
// conversation data isolated into Mako's own home directory.
func SupportsHomeIsolation(name string) bool {
	_, ok := isolatedHomeSpec(name)
	return ok
}

// IsolatableAgents returns every built-in agent that supports home isolation,
// in sorted order.
func IsolatableAgents() []string {
	var out []string
	for _, name := range Names(nil) {
		if SupportsHomeIsolation(name) {
			out = append(out, name)
		}
	}
	return out
}

// AgentDataDir returns the agent's data directory when isolate is false (host
// default) or true (Mako isolated home).
func AgentDataDir(name string, isolate bool) (string, error) {
	entry, ok := registry.Lookup(name)
	if !ok {
		return "", fmt.Errorf("agent %q has no data directory", name)
	}
	logs, ok := entry.Driver.(agent.Logs)
	if !ok {
		return "", fmt.Errorf("agent %q has no data directory", name)
	}
	place := logs.Place()
	if !isolate {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, place.HomeDir), nil
	}
	if !SupportsHomeIsolation(name) {
		return "", fmt.Errorf("agent %q does not support home isolation", name)
	}
	iso, err := IsolatedHomeDir(name)
	if err != nil {
		return "", err
	}
	if name == "agy" {
		return filepath.Join(iso, place.HomeDir), nil
	}
	return iso, nil
}

// agyIsolatedHomeAllowlist is the explicit minimal set of non-secret user
// dotfiles symlinked from real HOME into an isolated/sandboxed agy HOME.
// Credential, agent, and config directories (.ssh, .aws, .gnupg, .kube,
// .claude, .codex, .config, .netrc, .npmrc, etc.) are never linked.
var agyIsolatedHomeAllowlist = []string{
	".gitconfig",
	".gitignore_global",
	".gitignore",
	".editorconfig",
}

// EnsureAgyIsolatedHome initializes isolatedDir as an isolated HOME for agy:
// creating .gemini/antigravity-cli and .gemini/config as independent directories
// while symlinking only the minimal non-secret allowlist (agyIsolatedHomeAllowlist)
// from real HOME, and removing any dangling or non-allowlisted legacy symlinks
// pointing into real HOME.
func EnsureAgyIsolatedHome(isolatedDir string) error {
	// A sandbox home is the agent's to write: what is made in it is made
	// through homefs, which follows no link of the agent's out of it.
	for _, sub := range []string{
		isolatedDir,
		filepath.Join(isolatedDir, ".gemini", "antigravity-cli"),
		filepath.Join(isolatedDir, ".gemini", "config"),
	} {
		if err := homefs.MkdirAll(sub, 0o700); err != nil {
			return err
		}
	}
	realHome, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	realHome = filepath.Clean(realHome)
	cleanIso := filepath.Clean(isolatedDir)
	if cleanIso == realHome || sameFile(cleanIso, realHome) {
		return nil
	}

	// Purge any top-level symlink in isolatedDir whose name is not in the
	// minimal allowlist (regardless of target path, including aliased volumes,
	// relative paths, or external targets). For allowlisted entries, verify
	// that the resolved symlink target still matches the resolved realHome
	// regular file; otherwise remove it so it is cleanly recreated below.
	if existing, err := homefs.ReadDir(isolatedDir); err == nil {
		for _, entry := range existing {
			if entry.Type()&os.ModeSymlink == 0 {
				continue
			}
			name := entry.Name()
			linkPath := filepath.Join(isolatedDir, name)
			if !slices.Contains(agyIsolatedHomeAllowlist, name) {
				_ = homefs.Remove(linkPath)
				continue
			}
			wantSrc := filepath.Join(realHome, name)
			wantInfo, wantErr := os.Stat(wantSrc)
			if wantErr != nil || !wantInfo.Mode().IsRegular() {
				_ = homefs.Remove(linkPath)
				continue
			}
			target, rerr := homefs.Readlink(linkPath)
			if rerr != nil {
				_ = homefs.Remove(linkPath)
				continue
			}
			if filepath.IsAbs(target) && filepath.Clean(target) == filepath.Clean(wantSrc) {
				continue
			}
			cleanTarget := target
			if !filepath.IsAbs(cleanTarget) {
				cleanTarget = filepath.Join(isolatedDir, cleanTarget)
			}
			gotInfo, gotErr := os.Stat(cleanTarget)
			if gotErr != nil || !os.SameFile(gotInfo, wantInfo) {
				_ = homefs.Remove(linkPath)
			}
		}
	}

	for _, name := range agyIsolatedHomeAllowlist {
		src := filepath.Join(realHome, name)
		if filepath.Clean(src) == cleanIso {
			continue
		}
		info, err := os.Stat(src)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		dst := filepath.Join(isolatedDir, name)
		if _, err := homefs.Lstat(dst); err == nil {
			continue
		}
		if err := homefs.Symlink(src, dst); err != nil && !os.IsExist(err) {
			return err
		}
	}
	_ = skills.EnsureAgentSkills("agy", map[string]string{"HOME": isolatedDir})
	return nil
}

// linkUserKeychains points isolatedDir's Library/Keychains at realHome's.
// macOS finds a user's keychains under HOME, so agy run in an isolated HOME
// finds none: its sign-in token store fails and macOS asks the user, again
// and again, to create a keychain to store "antigravity" in. The isolated
// home is the same user's, unsandboxed, so the link opens nothing that
// process could not already reach; keychain items keep their own access
// control. A sandbox home is never linked: what may leave a sandbox is the
// sandbox profile's to say.
//
// It is best effort and reports nothing: a home it cannot link launches
// as it did before, with whatever keychain setup it already has. Whatever
// already reaches the user's keychains is kept, as is a home that is the
// user's own; any other link is replaced, and an empty directory (one macOS
// made when the lookup failed) gives way; a directory holding anything is
// left alone. Launches that race here settle on the same link.
func linkUserKeychains(isolatedDir, realHome string) {
	realHome, err := filepath.Abs(realHome)
	if err != nil {
		return
	}
	isolatedDir, err = filepath.Abs(isolatedDir)
	if err != nil || sameFile(isolatedDir, realHome) {
		return
	}
	src := filepath.Join(realHome, "Library", "Keychains")
	if info, err := os.Stat(src); err != nil || !info.IsDir() {
		return
	}
	dst := filepath.Join(isolatedDir, "Library", "Keychains")
	// Whatever already reaches the user's keychains, by any name or link
	// (a case-insensitive alias, a Library shared through a link), stays.
	if sameFile(dst, src) {
		return
	}
	if info, err := homefs.Lstat(dst); err == nil {
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			if target, err := homefs.Readlink(dst); err == nil && filepath.Clean(target) == src {
				return
			}
		case info.IsDir():
			if entries, err := homefs.ReadDir(dst); err != nil || len(entries) > 0 {
				return
			}
		default:
			return
		}
		// Another launch may have removed it first; one that filled the
		// directory meanwhile keeps it, as the link then cannot be made.
		if err := homefs.Remove(dst); err != nil && !os.IsNotExist(err) {
			return
		}
	}
	if homefs.MkdirAll(filepath.Dir(dst), 0o700) != nil {
		return
	}
	_ = homefs.Symlink(src, dst)
}

// sameFile reports whether a and b are one file or directory, following
// links: the file system's identity, not the spelling, decides, so a
// case-insensitive alias or a link anywhere along either path counts.
func sameFile(a, b string) bool {
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}

// The variables an isolated agy launch carries the user's HOME, ZDOTDIR
// and BASH_ENV in, for the startup files agyCommandEnv writes to put back.
const (
	userHomeVar    = "MAKO_USER_HOME"
	userZdotdirVar = "MAKO_USER_ZDOTDIR"
	userBashEnvVar = "MAKO_USER_BASH_ENV"
)

const agyZshenv = `# Written by mako, which puts it back when it differs; do not edit.
# agy runs in its isolated home; the commands it runs get the user's.
if [[ -n ${MAKO_USER_HOME-} ]]; then
  export HOME="$MAKO_USER_HOME"
  if [[ -n ${MAKO_USER_ZDOTDIR-} ]]; then export ZDOTDIR="$MAKO_USER_ZDOTDIR"; else unset ZDOTDIR; fi
  if [[ -n ${MAKO_USER_BASH_ENV-} ]]; then export BASH_ENV="$MAKO_USER_BASH_ENV"; else unset BASH_ENV; fi
  unset MAKO_USER_HOME MAKO_USER_ZDOTDIR MAKO_USER_BASH_ENV
  if [[ -r ${ZDOTDIR:-$HOME}/.zshenv ]]; then source "${ZDOTDIR:-$HOME}/.zshenv"; fi
fi
`

const agyBashenv = `# Written by mako, which puts it back when it differs; do not edit.
# agy runs in its isolated home; the commands it runs get the user's.
if [ -n "${MAKO_USER_HOME-}" ]; then
  export HOME="$MAKO_USER_HOME"
  if [ -n "${MAKO_USER_ZDOTDIR-}" ]; then export ZDOTDIR="$MAKO_USER_ZDOTDIR"; else unset ZDOTDIR; fi
  if [ -n "${MAKO_USER_BASH_ENV-}" ]; then export BASH_ENV="$MAKO_USER_BASH_ENV"; else unset BASH_ENV; fi
  unset MAKO_USER_HOME MAKO_USER_ZDOTDIR MAKO_USER_BASH_ENV
  if [ -n "${BASH_ENV-}" ] && [ -r "$BASH_ENV" ]; then . "$BASH_ENV"; fi
fi
`

// agyCommandEnv writes the shell startup files that give the commands an
// isolated agy runs the user's home, and returns the environment that makes
// agy's shells read them. agy has no variable that moves its data, so it
// runs with HOME set to its isolated home, and every command it runs would
// inherit that HOME: Go, npm, gh, ssh and the rest would keep their caches
// and sign-ins there instead of in the user's home. agy runs a command as
// `zsh -c` (it ignores SHELL), and zsh reads $ZDOTDIR/.zshenv before
// anything else, as bash -c reads $BASH_ENV. The files put back the user's
// HOME, ZDOTDIR and BASH_ENV, then read the user's own file. agy itself
// keeps its home. Only commands run through one of these shells get the
// user's home; what agy starts without a shell, such as an MCP server,
// still sees agy's.
//
// The files live beside the isolated homes, not in agy's, so nothing agy
// writes in its own home runs as one, and a sandboxed session, from which
// the isolated homes are hidden, can neither change them nor read them. A
// sandboxed agy is not given them: its commands keep its sandbox home.
func ensureAgyShellFiles(base string) (dir, bashenv string, err error) {
	dir = filepath.Join(base, ".agy-shell")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", fmt.Errorf("agy shell startup files: %w", err)
	}
	bashenv = filepath.Join(dir, "bashenv")
	if err := writeFileIfChanged(filepath.Join(dir, ".zshenv"), agyZshenv); err != nil {
		return "", "", fmt.Errorf("agy shell startup files: %w", err)
	}
	if err := writeFileIfChanged(bashenv, agyBashenv); err != nil {
		return "", "", fmt.Errorf("agy shell startup files: %w", err)
	}
	return dir, bashenv, nil
}

func buildAgyIsolatedEnv(iso, realHome, shellDir, bashenv string, existing map[string]string) map[string]string {
	env := make(map[string]string, 6)
	env["HOME"] = iso
	env[userHomeVar] = realHome
	env["ZDOTDIR"] = shellDir
	env["BASH_ENV"] = bashenv
	// The launch's own value, or else the one agy inherits, is the user's.
	if v, ok := existing["ZDOTDIR"]; ok {
		if v != "" {
			env[userZdotdirVar] = v
		}
	} else if v := os.Getenv("ZDOTDIR"); v != "" {
		env[userZdotdirVar] = v
	}
	if v, ok := existing["BASH_ENV"]; ok {
		if v != "" {
			env[userBashEnvVar] = v
		}
	} else if v := os.Getenv("BASH_ENV"); v != "" {
		env[userBashEnvVar] = v
	}
	return env
}

// writeFileIfChanged replaces path with content unless it already holds it,
// through a rename, so a shell reading it meanwhile sees one or the other.
func writeFileIfChanged(path, content string) error {
	if got, err := os.ReadFile(path); err == nil && string(got) == content {
		return nil
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

type pathStatSnap struct {
	path   string
	exists bool
	isDir  bool
	isReg  bool
	mode   fs.FileMode
	size   int64
	mod    time.Time
	fi     fs.FileInfo
	lstat  bool // use os.Lstat instead of os.Stat
	chkMod bool // compare ModTime/Size (for regular files and watched dirs)
}

func capturePathSnap(path string, lstat, chkMod bool) pathStatSnap {
	var fi fs.FileInfo
	var err error
	if lstat {
		fi, err = os.Lstat(path)
	} else {
		fi, err = os.Stat(path)
	}
	if err != nil {
		return pathStatSnap{path: path, lstat: lstat, chkMod: chkMod}
	}
	return pathStatSnap{
		path:   path,
		exists: true,
		isDir:  fi.IsDir(),
		isReg:  fi.Mode().IsRegular(),
		mode:   fi.Mode(),
		size:   fi.Size(),
		mod:    fi.ModTime(),
		fi:     fi,
		lstat:  lstat,
		chkMod: chkMod,
	}
}

func (s pathStatSnap) unchanged() bool {
	var fi fs.FileInfo
	var err error
	if s.lstat {
		fi, err = os.Lstat(s.path)
	} else {
		fi, err = os.Stat(s.path)
	}
	if err != nil {
		return !s.exists
	}
	if !s.exists || fi.IsDir() != s.isDir || fi.Mode().IsRegular() != s.isReg || !os.SameFile(s.fi, fi) {
		return false
	}
	if s.lstat && fi.Mode() != s.mode {
		return false
	}
	if s.chkMod && (!fi.ModTime().Equal(s.mod) || fi.Size() != s.size) {
		return false
	}
	return true
}

func snapsUnchanged(snaps []pathStatSnap) bool {
	for i := range snaps {
		if !snaps[i].unchanged() {
			return false
		}
	}
	return true
}

type isoHomeCacheKey struct {
	name     string
	iso      string
	realHome string
	extra    string
}

type isoHomeCacheEntry struct {
	snaps    []pathStatSnap
	shellDir string
	bashenv  string
	savedAt  time.Time
}

const maxIsoHomeCacheEntries = 64

type isoHomeCache struct {
	mu      sync.RWMutex
	entries map[isoHomeCacheKey]isoHomeCacheEntry
	ensures atomic.Int64 // number of full filesystem ensures (for tests)
}

var sharedIsoHomeCache isoHomeCache

func (c *isoHomeCache) lookup(key isoHomeCacheKey) (isoHomeCacheEntry, bool) {
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		return isoHomeCacheEntry{}, false
	}
	if !snapsUnchanged(entry.snaps) {
		return isoHomeCacheEntry{}, false
	}
	return entry, true
}

func (c *isoHomeCache) store(key isoHomeCacheKey, entry isoHomeCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[isoHomeCacheKey]isoHomeCacheEntry, 8)
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= maxIsoHomeCacheEntries {
		var oldestKey isoHomeCacheKey
		var oldestAt time.Time
		first := true
		for k, v := range c.entries {
			if first || v.savedAt.Before(oldestAt) {
				oldestKey, oldestAt, first = k, v.savedAt, false
			}
		}
		if !first {
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = entry
}

func captureAgyIsoSnaps(iso, realHome, shellDir, bashenv string) []pathStatSnap {
	n := 6 + len(agyIsolatedHomeAllowlist)*2
	if runtime.GOOS == "darwin" {
		n += 3
	}
	snaps := make([]pathStatSnap, 0, n)
	// iso dir ModTime catches top-level symlinks added/removed/replaced.
	snaps = append(snaps,
		capturePathSnap(iso, false, true),
		capturePathSnap(filepath.Join(iso, ".gemini", "antigravity-cli"), false, false),
		capturePathSnap(filepath.Join(iso, ".gemini", "config"), false, false),
		capturePathSnap(filepath.Join(iso, ".gemini", "config", "skills"), false, false),
		capturePathSnap(filepath.Join(shellDir, ".zshenv"), false, true),
		capturePathSnap(bashenv, false, true),
	)
	for _, dot := range agyIsolatedHomeAllowlist {
		snaps = append(snaps,
			capturePathSnap(filepath.Join(realHome, dot), false, false),
			capturePathSnap(filepath.Join(iso, dot), true, true),
		)
	}
	if runtime.GOOS == "darwin" {
		snaps = append(snaps,
			capturePathSnap(filepath.Join(realHome, "Library", "Keychains"), false, false),
			capturePathSnap(filepath.Join(iso, "Library"), true, true),
			capturePathSnap(filepath.Join(iso, "Library", "Keychains"), true, true),
		)
	}
	return snaps
}

func captureAgentIsoSnaps(name, iso string, env map[string]string) []pathStatSnap {
	skillDirs := skills.AgentSkillsDirs(name, env)
	snaps := make([]pathStatSnap, 0, 1+len(skillDirs))
	snaps = append(snaps, capturePathSnap(iso, false, false))
	for _, dir := range skillDirs {
		if dir != "" {
			snaps = append(snaps, capturePathSnap(dir, false, false))
		}
	}
	return snaps
}

// IsolatedHomeEnvPeek returns the environment variable overrides that
// IsolatedHomeEnv would set for agent name without creating directories or
// touching disk. It returns nil when isolation does not apply or the key is
// already set in existing.
func IsolatedHomeEnvPeek(name string, existing map[string]string) map[string]string {
	key, ok := isolatedHomeSpec(name)
	if !ok || key == "" || existing[key] != "" {
		return nil
	}
	base, err := IsolatedHomeBase()
	if err != nil {
		return nil
	}
	return map[string]string{key: filepath.Join(base, name)}
}

// IsolatedHomeEnv returns the environment variable overrides needed to isolate
// agent name's home directory, unless the relevant variable is already set in
// existing. It also ensures the target directory structure exists.
func IsolatedHomeEnv(name string, existing map[string]string) (map[string]string, error) {
	key, ok := isolatedHomeSpec(name)
	if !ok || key == "" || existing[key] != "" {
		return nil, nil
	}
	base, err := IsolatedHomeBase()
	if err != nil {
		return nil, err
	}
	iso := filepath.Join(base, name)
	if name == "agy" {
		realHome, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		cleanIso := filepath.Clean(iso)
		cleanRealHome := filepath.Clean(realHome)
		cacheKey := isoHomeCacheKey{name: "agy", iso: cleanIso, realHome: cleanRealHome, extra: filepath.Clean(base)}
		if entry, hit := sharedIsoHomeCache.lookup(cacheKey); hit {
			return buildAgyIsolatedEnv(iso, realHome, entry.shellDir, entry.bashenv, existing), nil
		}
		sharedIsoHomeCache.ensures.Add(1)
		if err := EnsureAgyIsolatedHome(iso); err != nil {
			return nil, err
		}
		if runtime.GOOS == "darwin" {
			linkUserKeychains(iso, realHome)
		}
		shellDir, bashenv, err := ensureAgyShellFiles(base)
		if err != nil {
			return nil, err
		}
		if cleanIso != cleanRealHome && !sameFile(cleanIso, cleanRealHome) {
			sharedIsoHomeCache.store(cacheKey, isoHomeCacheEntry{
				snaps:    captureAgyIsoSnaps(cleanIso, cleanRealHome, shellDir, bashenv),
				shellDir: shellDir,
				bashenv:  bashenv,
				savedAt:  time.Now(),
			})
		}
		return buildAgyIsolatedEnv(iso, realHome, shellDir, bashenv, existing), nil
	}

	var extra string
	if name == "opencode" {
		// opencode's RootEnv is XDG_DATA_HOME, while its skills live under
		// XDG_CONFIG_HOME / HOME.
		extra = os.Getenv("XDG_CONFIG_HOME") + "\x00" + os.Getenv("HOME")
	}
	cacheKey := isoHomeCacheKey{name: name, iso: filepath.Clean(iso), extra: extra}
	if _, hit := sharedIsoHomeCache.lookup(cacheKey); hit {
		return map[string]string{key: iso}, nil
	}
	sharedIsoHomeCache.ensures.Add(1)
	if err := os.MkdirAll(iso, 0o700); err != nil {
		return nil, err
	}
	env := map[string]string{key: iso}
	_ = skills.EnsureAgentSkills(name, env)
	sharedIsoHomeCache.store(cacheKey, isoHomeCacheEntry{
		snaps:   captureAgentIsoSnaps(name, filepath.Clean(iso), env),
		savedAt: time.Now(),
	})
	return env, nil
}

// ApplyIsolatedHome injects the isolated home environment variable into l for
// agent name, unless already overridden in l.Env.
func ApplyIsolatedHome(name string, l *Launch) error {
	isoEnv, err := IsolatedHomeEnv(name, l.Env)
	if err != nil {
		return fmt.Errorf("agent %q isolated home: %w", name, err)
	}
	if len(isoEnv) == 0 {
		return nil
	}
	if l.Env == nil {
		l.Env = isoEnv
		return nil
	}
	maps.Copy(l.Env, isoEnv)
	return nil
}

// IsolatedHomeEnvForAgent returns the environment overrides agent name is
// launched with, without a profile: its configured env, expanded as a launch
// expands it, and its isolated home when global isolate is enabled (without
// clobbering explicit overrides in a.Env).
func IsolatedHomeEnvForAgent(name string, isolate bool, agents map[string]Agent) map[string]string {
	a, ok := Lookup(name, agents)
	var out map[string]string
	if ok && len(a.Env) > 0 {
		out = expandEnv(a.Env)
	}
	if !isolate {
		return out
	}
	iso, err := IsolatedHomeEnv(name, out)
	if err != nil || len(iso) == 0 {
		return out
	}
	if out == nil {
		return iso
	}
	maps.Copy(out, iso)
	return out
}

// CatalogRequestForAgent is the model catalog query for agent name as
// configured: its own program, not whichever one of that name PATH finds,
// and the home env IsolatedHomeEnvForAgent gives it.
func CatalogRequestForAgent(name string, isolate bool, agents map[string]Agent, mode agent.CatalogMode) agent.CatalogRequest {
	req := agent.CatalogRequest{Env: IsolatedHomeEnvForAgent(name, isolate, agents), Mode: mode}
	if a, ok := Lookup(name, agents); ok && len(a.Command) > 0 {
		req.Program = a.Command[0]
	}
	return req
}

// SandboxHomeBase returns the base directory of the agent homes sandboxed
// sessions use: $MAKO_HOME/sandbox when MAKO_HOME is set, otherwise
// ~/.mako/sandbox.
func SandboxHomeBase() (string, error) {
	return homefs.SandboxBase()
}

// SandboxHomeEnv is the environment that points agent name's settings and
// conversation data at its sandbox home, under SandboxHomeBase, and that
// home; nil and "" for an agent whose home Mako cannot move. It makes
// nothing: a reader of a sandboxed session's conversation uses it as it is.
func SandboxHomeEnv(name string) (map[string]string, string, error) {
	if !SupportsHomeIsolation(name) {
		return nil, "", nil
	}
	base, err := SandboxHomeBase()
	if err != nil {
		return nil, "", err
	}
	dir := filepath.Join(base, name)
	if name == "agy" {
		return map[string]string{"HOME": dir}, dir, nil
	}
	entry, _ := registry.Lookup(name)
	env := map[string]string{entry.Driver.(agent.Logs).Place().RootEnv: dir}
	if name == "opencode" {
		// OpenCode keeps its settings, and what it remembers between
		// sessions, in the XDG folders of its configuration and state as
		// well as of its data, which outside the sandbox are not
		// writable and are those of the sessions outside it.
		env["XDG_CONFIG_HOME"] = filepath.Join(dir, ".config")
		env["XDG_STATE_HOME"] = filepath.Join(dir, ".local", "state")
	}
	return env, dir, nil
}

// ACPSandboxHomeEnv returns isolated XDG environment variables and the sandbox
// home directory under SandboxHomeBase for a custom ACP agent named name.
// It makes nothing; ApplyACPSandboxHome creates the directories.
func ACPSandboxHomeEnv(name string) (map[string]string, string, error) {
	if !ValidName(name) || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return nil, "", fmt.Errorf("invalid agent name %q", name)
	}
	base, err := SandboxHomeBase()
	if err != nil {
		return nil, "", err
	}
	dir := filepath.Join(base, "acp-"+name)
	env := map[string]string{
		"XDG_CONFIG_HOME": filepath.Join(dir, ".config"),
		"XDG_DATA_HOME":   filepath.Join(dir, ".local", "share"),
		"XDG_STATE_HOME":  filepath.Join(dir, ".local", "state"),
		"XDG_CACHE_HOME":  filepath.Join(dir, ".cache"),
	}
	return env, dir, nil
}

// ApplyACPSandboxHome creates and applies the sandbox XDG home for a custom
// ACP agent launch, returning the sandbox home directory.
func ApplyACPSandboxHome(name string, l *Launch) (string, error) {
	env, dir, err := ACPSandboxHomeEnv(name)
	if err != nil || dir == "" {
		return "", err
	}
	for _, sub := range []string{dir, env["XDG_CONFIG_HOME"], env["XDG_DATA_HOME"], env["XDG_STATE_HOME"], env["XDG_CACHE_HOME"]} {
		if err := homefs.MkdirAll(sub, 0o700); err != nil {
			return "", fmt.Errorf("agent %q sandbox home: %w", name, err)
		}
	}
	if l.Env == nil {
		l.Env = map[string]string{}
	}
	maps.Copy(l.Env, env)
	return dir, nil
}

// ApplySandboxHome points agent name's settings and conversation data at
// its sandbox home (SandboxHomeEnv), in place of the user's or the
// isolated one, makes it, and returns it; "" for an agent whose home Mako
// cannot move. Only sandboxed sessions use it, so the settings, hooks and
// MCP servers an agent writes there never run outside the sandbox. It
// takes the place of a home the profile's environment names, as that one
// may be what unsandboxed sessions use.
func ApplySandboxHome(name string, l *Launch) (string, error) {
	env, dir, err := SandboxHomeEnv(name)
	if err != nil || dir == "" {
		return "", err
	}
	if l.Env == nil {
		l.Env = map[string]string{}
	}
	if name == "agy" {
		if err := EnsureAgyIsolatedHome(dir); err != nil {
			return "", fmt.Errorf("agent %q sandbox home: %w", name, err)
		}
	} else if err := homefs.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("agent %q sandbox home: %w", name, err)
	}
	maps.Copy(l.Env, env)
	if name != "agy" {
		_ = skills.EnsureAgentSkills(name, l.Env)
	}
	return dir, nil
}

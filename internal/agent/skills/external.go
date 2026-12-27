package skills

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/pkg/fsutil"
)

const (
	// ManagedManifestFile records SHA-256 digests of Mako-installed skill and
	// hook files inside <skillsRoot>/mako/.mako-managed.json so status, setup,
	// daemon sync, and remove distinguish clean installs, Mako upgrades, and
	// user modifications.
	ManagedManifestFile = ".mako-managed.json"

	// ExternalHookMarkerComment tags standalone external plugin/extension files
	// written by `mako skill setup`.
	ExternalHookMarkerComment = "// mako-managed-external-hook"

	managedManifestVersion = 1
	externalOptOutFileName = "external-skills-optout.json"
)

// InstallStatus describes the state of Mako's external skill & hook integration
// for an agent.
type InstallStatus string

const (
	StatusInstalled InstallStatus = "installed"
	StatusOutdated  InstallStatus = "outdated"
	StatusModified  InstallStatus = "modified"
	StatusMissing   InstallStatus = "missing"
)

// ExternalAgents lists the external agent CLIs managed by `mako skill` in
// deterministic display order.
var ExternalAgents = []string{"claude", "codex", "opencode", "pi"}

var (
	claudeExternalHookEvents = []string{"SessionStart", "UserPromptSubmit", "Stop", "StopFailure", "SessionEnd"}
	codexExternalHookEvents  = []string{"SessionStart", "UserPromptSubmit", "Stop", "SessionEnd"}
)

func externalHookEventsForAgent(agentName string) []string {
	switch agentName {
	case "codex":
		return codexExternalHookEvents
	default:
		return claudeExternalHookEvents
	}
}

func codexExternalHookTimeout(event string) int {
	if event == "SessionEnd" {
		return 3
	}
	return 10
}

// ManagedManifest is persisted at <skillsRoot>/mako/.mako-managed.json.
type ManagedManifest struct {
	Version     int               `json:"version"`
	MakoVersion string            `json:"mako_version,omitempty"`
	Agent       string            `json:"agent,omitempty"`
	HookCommand string            `json:"hook_command,omitempty"`
	Files       map[string]string `json:"files"`
	HookFiles   map[string]string `json:"hook_files,omitempty"`
}

// ExternalOptions configures SetupExternal, StatusExternal, and RemoveExternal.
type ExternalOptions struct {
	Agents     []string
	All        bool
	Force      bool
	Env        map[string]string
	HookBinary string
	HooksSock  string
	FindBinary func(program string, dirs ...string) (string, error)
}

// AgentIntegrationStatus reports the detection and installation state of one
// external agent's Mako skill tree and startup/lifecycle hooks.
type AgentIntegrationStatus struct {
	Agent       string        `json:"agent"`
	DisplayName string        `json:"display_name"`
	Detected    bool          `json:"detected"`
	BinaryPath  string        `json:"binary_path,omitempty"`
	ConfigDir   string        `json:"config_dir"`
	SkillDir    string        `json:"skill_dir"`
	HookPath    string        `json:"hook_path"`
	SkillStatus InstallStatus `json:"skill_status"`
	HookStatus  InstallStatus `json:"hook_status"`
	Status      InstallStatus `json:"status"`
	Action      string        `json:"action,omitempty"`
	Details     []string      `json:"details,omitempty"`
}

// ExternalAgentDisplayName returns the human-readable product name for agentName.
func ExternalAgentDisplayName(agentName string) string {
	switch agentName {
	case "claude":
		return "Claude Code"
	case "codex":
		return "Codex"
	case "opencode":
		return "OpenCode"
	case "pi":
		return "Pi"
	default:
		return agentName
	}
}

// NormalizeExternalAgents validates and deduplicates agent filter tokens
// (accepting comma-separated values and "claude-code" as an alias for "claude").
// An empty filter returns ExternalAgents.
func NormalizeExternalAgents(filter []string) ([]string, error) {
	if len(filter) == 0 {
		return slices.Clone(ExternalAgents), nil
	}
	seen := make(map[string]bool, len(ExternalAgents))
	var out []string
	for _, raw := range filter {
		for part := range strings.SplitSeq(raw, ",") {
			name := strings.ToLower(strings.TrimSpace(part))
			if name == "" {
				continue
			}
			if name == "claude-code" {
				name = "claude"
			}
			if !slices.Contains(ExternalAgents, name) {
				return nil, fmt.Errorf("unknown agent %q (supported: %s)", part, strings.Join(ExternalAgents, ", "))
			}
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	if len(out) == 0 {
		return slices.Clone(ExternalAgents), nil
	}
	return out, nil
}

func resolveMakoHomeDir(env map[string]string) (string, error) {
	if custom := strings.TrimSpace(lookupChildEnv(env, makoenv.EnvHome)); custom != "" {
		if !filepath.IsAbs(custom) {
			if abs, err := filepath.Abs(custom); err == nil {
				custom = abs
			}
		}
		return filepath.Clean(custom), nil
	}
	return makoenv.Dir()
}

func makoHomeFromOverridesDir(overridesDir string) string {
	if strings.TrimSpace(overridesDir) != "" {
		clean := overridesDir
		if !filepath.IsAbs(clean) {
			if abs, err := filepath.Abs(clean); err == nil {
				clean = abs
			}
		}
		return filepath.Dir(filepath.Clean(clean))
	}
	dir, _ := makoenv.Dir()
	return dir
}

type externalOptOutState struct {
	RemovedRoots []string `json:"removed_roots,omitempty"`
}

func skillRootIdentityForms(skillsRoot string) []string {
	if strings.TrimSpace(skillsRoot) == "" {
		return nil
	}
	p := skillsRoot
	if !filepath.IsAbs(p) {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
	}
	p = filepath.Clean(p)
	out := []string{p}
	if real := resolveExistingPrefix(p); real != "" && real != p {
		out = append(out, real)
	}
	return out
}

func resolveExistingPrefix(p string) string {
	rest := ""
	for cur := filepath.Clean(p); ; {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			if rest == "" {
				return filepath.Clean(real)
			}
			return filepath.Join(real, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(p)
		}
		if rest == "" {
			rest = filepath.Base(cur)
		} else {
			rest = filepath.Join(filepath.Base(cur), rest)
		}
		cur = parent
	}
}

func isSkillRootOptedOut(makoHomeDir, skillsRoot string) bool {
	if makoHomeDir == "" || skillsRoot == "" {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(makoHomeDir, externalOptOutFileName))
	if err != nil {
		return false
	}
	var st externalOptOutState
	if json.Unmarshal(raw, &st) != nil || len(st.RemovedRoots) == 0 {
		return false
	}
	forms := skillRootIdentityForms(skillsRoot)
	for _, recorded := range st.RemovedRoots {
		for _, recForm := range skillRootIdentityForms(recorded) {
			if slices.Contains(forms, recForm) {
				return true
			}
		}
	}
	return false
}

func setSkillRootOptOut(makoHomeDir, skillsRoot string, optedOut bool) error {
	if makoHomeDir == "" || skillsRoot == "" {
		return nil
	}
	optPath := filepath.Join(makoHomeDir, externalOptOutFileName)
	var st externalOptOutState
	if raw, err := os.ReadFile(optPath); err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	forms := skillRootIdentityForms(skillsRoot)
	var kept []string
	for _, existing := range st.RemovedRoots {
		match := false
		for _, recForm := range skillRootIdentityForms(existing) {
			if slices.Contains(forms, recForm) {
				match = true
				break
			}
		}
		if !match {
			kept = append(kept, filepath.Clean(existing))
		}
	}
	if optedOut && len(forms) > 0 {
		kept = append(kept, forms[0])
	}
	slices.Sort(kept)
	kept = slices.Compact(kept)
	if len(kept) == 0 {
		if err := os.Remove(optPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(makoHomeDir, 0o700); err != nil {
		return err
	}
	body, err := json.MarshalIndent(externalOptOutState{RemovedRoots: kept}, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.Write(optPath, append(body, '\n'))
}

func externalAgentConfigDir(agentName string, env map[string]string) (string, error) {
	get := func(k string) string { return lookupChildEnv(env, k) }
	home := get("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	switch agentName {
	case "claude":
		if dir := strings.TrimSpace(get("CLAUDE_CONFIG_DIR")); dir != "" {
			return filepath.Clean(dir), nil
		}
		if home == "" {
			return "", fmt.Errorf("cannot resolve home directory for claude")
		}
		return filepath.Join(home, ".claude"), nil
	case "codex":
		if dir := strings.TrimSpace(get("CODEX_HOME")); dir != "" {
			return filepath.Clean(dir), nil
		}
		if home == "" {
			return "", fmt.Errorf("cannot resolve home directory for codex")
		}
		return filepath.Join(home, ".codex"), nil
	case "opencode":
		if dir := strings.TrimSpace(get("XDG_CONFIG_HOME")); dir != "" {
			return filepath.Join(filepath.Clean(dir), "opencode"), nil
		}
		if home == "" {
			return "", fmt.Errorf("cannot resolve home directory for opencode")
		}
		return filepath.Join(home, ".config", "opencode"), nil
	case "pi":
		if dir := strings.TrimSpace(get("PI_CODING_AGENT_DIR")); dir != "" {
			return filepath.Clean(dir), nil
		}
		if home == "" {
			return "", fmt.Errorf("cannot resolve home directory for pi")
		}
		return filepath.Join(home, ".pi", "agent"), nil
	default:
		return "", fmt.Errorf("unsupported external agent %q", agentName)
	}
}

func externalAgentHookPath(agentName, configDir string) (absPath, relPath string) {
	switch agentName {
	case "claude":
		return filepath.Join(configDir, "settings.json"), "settings.json"
	case "codex":
		return filepath.Join(configDir, "hooks.json"), "hooks.json"
	case "opencode":
		rel := "plugins/mako-external.js"
		return filepath.Join(configDir, filepath.FromSlash(rel)), rel
	case "pi":
		rel := "extensions/mako-external.ts"
		return filepath.Join(configDir, filepath.FromSlash(rel)), rel
	default:
		return "", ""
	}
}

func detectExternalAgent(agentName, configDir string, findBin func(string, ...string) (string, error)) (bool, string) {
	if findBin == nil {
		findBin = safeexec.FindBinary
	}
	var extraDirs []string
	switch agentName {
	case "claude":
		extraDirs = []string{filepath.Join(".claude", "local")}
	case "codex":
		extraDirs = []string{filepath.Join(".codex", "packages", "standalone", "current", "bin")}
	}
	binPath, err := findBin(agentName, extraDirs...)
	if err != nil {
		binPath = ""
	}
	fi, statErr := homefs.Stat(configDir)
	hasDir := statErr == nil && fi.IsDir()
	return binPath != "" || hasDir, binPath
}

func resolveExternalHookEndpoints(opts ExternalOptions, stageStable bool) (hookBin, hooksSock string, err error) {
	findBin := opts.FindBinary
	if findBin == nil {
		findBin = safeexec.FindBinary
	}
	makoHome, herr := resolveMakoHomeDir(opts.Env)
	if herr != nil && strings.TrimSpace(opts.HooksSock) == "" {
		return "", "", herr
	}
	var runDir string
	if makoHome != "" {
		runDir, herr = makoenv.RunDirPath(makoHome)
		if herr != nil && strings.TrimSpace(opts.HooksSock) == "" {
			return "", "", herr
		}
	}

	hooksSock = strings.TrimSpace(opts.HooksSock)
	if hooksSock == "" {
		hooksSock = filepath.Join(runDir, "hooks.sock")
	} else if !filepath.IsAbs(hooksSock) {
		if abs, aerr := filepath.Abs(hooksSock); aerr == nil {
			hooksSock = abs
		}
	}

	hookBin = strings.TrimSpace(opts.HookBinary)
	if hookBin != "" {
		if strings.ContainsAny(hookBin, `/\`) && !filepath.IsAbs(hookBin) {
			if abs, aerr := filepath.Abs(hookBin); aerr == nil {
				hookBin = abs
			}
		}
		return hookBin, hooksSock, nil
	}

	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}

	// Prefer the build-independent <runDir>/cores/bin/mako-core symlink kept up
	// to date by makod (core.LinkStable) so external hook configs survive Nix,
	// Homebrew Cellar, and app-bundle upgrades without pointing into transient
	// versioned directories returned by os.Executable().
	if runDir != "" {
		stableLink := filepath.Join(runDir, "cores", "bin", core.StableName())
		if stageStable {
			if src := locateCoreSourceBinary(opts.Env, findBin, ext); src != "" {
				if staged, _, serr := core.PrepareBinaryFrom(runDir, src); serr == nil {
					if linked, lerr := core.LinkStable(staged); lerr == nil {
						return linked, hooksSock, nil
					}
					return staged, hooksSock, nil
				}
			}
		}
		if fi, serr := os.Stat(stableLink); serr == nil && !fi.IsDir() {
			return stableLink, hooksSock, nil
		}
	}

	if envBin := strings.TrimSpace(lookupChildEnv(opts.Env, "MAKO_CORE_BIN")); envBin != "" {
		if !filepath.IsAbs(envBin) {
			if abs, aerr := filepath.Abs(envBin); aerr == nil {
				envBin = abs
			}
		}
		if fi, serr := os.Stat(envBin); serr == nil && !fi.IsDir() {
			return envBin, hooksSock, nil
		}
	}

	// Prefer stable PATH entries (e.g. ~/.nix-profile/bin/mako-core or
	// /opt/homebrew/bin/mako-core) before falling back to os.Executable().
	for _, candidate := range []string{"mako-core", "makod"} {
		if p, ferr := findBin(candidate); ferr == nil && p != "" {
			return p, hooksSock, nil
		}
	}
	if exe, eerr := os.Executable(); eerr == nil && exe != "" {
		exeDir := filepath.Dir(exe)
		for _, candidate := range []string{"mako-core" + ext, "makod" + ext} {
			p := filepath.Join(exeDir, candidate)
			if fi, serr := os.Stat(p); serr == nil && !fi.IsDir() {
				return p, hooksSock, nil
			}
		}
	}
	return "mako-core" + ext, hooksSock, nil
}

func locateCoreSourceBinary(env map[string]string, findBin func(string, ...string) (string, error), ext string) string {
	if envBin := strings.TrimSpace(lookupChildEnv(env, "MAKO_CORE_BIN")); envBin != "" {
		if !filepath.IsAbs(envBin) {
			if abs, err := filepath.Abs(envBin); err == nil {
				envBin = abs
			}
		}
		if fi, err := os.Stat(envBin); err == nil && !fi.IsDir() {
			return envBin
		}
	}
	if p, err := findBin("mako-core"); err == nil && p != "" {
		if fi, serr := os.Stat(p); serr == nil && !fi.IsDir() {
			return p
		}
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		p := filepath.Join(filepath.Dir(exe), "mako-core"+ext)
		if fi, serr := os.Stat(p); serr == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

func externalBaseHookCommand(hookBin, hooksSock, agentName string) string {
	return spec.CommandLine([]string{hookBin, "hook", hooksSock, "--agent", agentName, "--external"})
}

func externalEventHookCommand(hookBin, hooksSock, agentName, event string) string {
	rawCmd := spec.CommandLine([]string{hookBin, "hook", hooksSock, event, "--agent", agentName, "--external"})
	if runtime.GOOS == "windows" {
		return rawCmd
	}
	quotedBin := spec.CommandLine([]string{hookBin})
	if filepath.IsAbs(hookBin) {
		return fmt.Sprintf("[ -z \"${MAKO_SESSION:-}${AGENT_MAKO_SESSION:-}\" ] || [ ! -x %s ] || %s", quotedBin, rawCmd)
	}
	return fmt.Sprintf("[ -z \"${MAKO_SESSION:-}${AGENT_MAKO_SESSION:-}\" ] || ! command -v %s >/dev/null 2>&1 || %s", quotedBin, rawCmd)
}

func isMakoExternalHookCommand(cmd, agentName string) bool {
	return strings.Contains(cmd, " hook ") &&
		strings.Contains(cmd, "--agent "+agentName) &&
		strings.Contains(cmd, "--external")
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func effectiveMakoSkillFiles(env map[string]string) (map[string][]byte, error) {
	overridesDir := ""
	if makoHome, err := resolveMakoHomeDir(env); err == nil && makoHome != "" {
		overridesDir = filepath.Join(makoHome, "skills")
	} else {
		overridesDir, _ = OverridesDir()
	}
	var makoSkill *Skill
	for _, sk := range EffectiveFrom(overridesDir) {
		if sk.Name == "mako" {
			cp := sk
			makoSkill = &cp
			break
		}
	}
	if makoSkill == nil {
		return nil, fmt.Errorf("built-in skill %q not found", "mako")
	}
	out := make(map[string][]byte, len(makoSkill.Files))
	for _, f := range makoSkill.Files {
		out[f.Path] = ensureManagedContent(f.Content)
	}
	return out, nil
}

// validateManifestRelPath enforces strict relative path safety for keys inside
// ManagedManifest.Files, rejecting path traversal (".."), absolute paths,
// backslashes, empty/"." paths, drive letters, and ManagedManifestFile itself.
func validateManifestRelPath(rel string) error {
	if rel == "" || rel == "." {
		return fmt.Errorf("empty or current-dir manifest path %q", rel)
	}
	if strings.ContainsAny(rel, "\\:\x00") {
		return fmt.Errorf("disallowed character in manifest path %q", rel)
	}
	if rel != path.Clean(rel) {
		return fmt.Errorf("unclean manifest path %q", rel)
	}
	if rel == ManagedManifestFile || path.Base(rel) == ManagedManifestFile {
		return fmt.Errorf("reserved manifest filename %q", rel)
	}
	if !fs.ValidPath(rel) || !filepath.IsLocal(rel) || !filepath.IsLocal(filepath.FromSlash(rel)) {
		return fmt.Errorf("non-local manifest path %q", rel)
	}
	return nil
}

func validateManifestHookPath(rel string) error {
	if rel == "" || rel == "." {
		return fmt.Errorf("empty or current-dir hook path %q", rel)
	}
	if strings.ContainsAny(rel, "\\:\x00") {
		return fmt.Errorf("disallowed character in hook path %q", rel)
	}
	if rel != path.Clean(rel) {
		return fmt.Errorf("unclean hook path %q", rel)
	}
	if !fs.ValidPath(rel) || !filepath.IsLocal(rel) || !filepath.IsLocal(filepath.FromSlash(rel)) {
		return fmt.Errorf("non-local hook path %q", rel)
	}
	return nil
}

func openSkillDirRoot(skillDir string, create bool) (*os.Root, error) {
	if skillDir == "" {
		return nil, errors.New("empty skill directory")
	}
	if err := homefs.CheckConfined(skillDir); err != nil {
		return nil, err
	}
	fi, err := homefs.Lstat(skillDir)
	if os.IsNotExist(err) {
		if !create {
			return nil, os.ErrNotExist
		}
		if err := homefs.MkdirAll(skillDir, 0o755); err != nil {
			return nil, err
		}
		fi, err = homefs.Lstat(skillDir)
	}
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s is a symbolic link", skillDir)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", skillDir)
	}
	return os.OpenRoot(skillDir)
}

func readRootSkillFile(root *os.Root, relSlash string) ([]byte, error) {
	if err := validateManifestRelPath(relSlash); err != nil {
		return nil, err
	}
	relNative := filepath.FromSlash(relSlash)
	fi, err := root.Lstat(relNative)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("skill file %s is a symbolic link", relSlash)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("skill file %s is not a regular file", relSlash)
	}
	return root.ReadFile(relNative)
}

func writeRootFile(root *os.Root, relSlash string, data []byte, perm fs.FileMode) error {
	if relSlash != ManagedManifestFile {
		if err := validateManifestRelPath(relSlash); err != nil {
			return err
		}
	}
	relNative := filepath.FromSlash(relSlash)
	dir, name := filepath.Split(relNative)
	if dir != "" {
		cleanDir := filepath.Clean(dir)
		if err := root.MkdirAll(cleanDir, 0o755); err != nil {
			return err
		}
	}
	var tmp string
	var f *os.File
	var err error
	for range 100 {
		var b [6]byte
		_, _ = rand.Read(b[:])
		tmp = filepath.Join(dir, "."+name+"-"+hex.EncodeToString(b[:]))
		f, err = root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if !errors.Is(err, fs.ErrExist) {
			break
		}
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmp) }()
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if perm != 0o600 {
		_ = f.Chmod(perm)
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return root.Rename(tmp, relNative)
}

func removeRootSkillFile(root *os.Root, relSlash string) error {
	if err := validateManifestRelPath(relSlash); err != nil {
		return err
	}
	relNative := filepath.FromSlash(relSlash)
	if err := root.Remove(relNative); err != nil {
		return err
	}
	pruneEmptyRootDirs(root, path.Dir(relSlash))
	return nil
}

func pruneEmptyRootDirs(root *os.Root, relSlashDir string) {
	for cur := path.Clean(relSlashDir); cur != "." && cur != "/" && cur != ""; cur = path.Dir(cur) {
		relNative := filepath.FromSlash(cur)
		fi, err := root.Lstat(relNative)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			break
		}
		if err := root.Remove(relNative); err != nil {
			break
		}
	}
}

// removeEmptyDirIfReal removes dir only when dir is an existing, empty, real
// directory (never a symbolic link), so GNU Stow / Chezmoi / Nix Home Manager
// symlinks for skills/, plugins/, or extensions/ are never unlinked.
func removeEmptyDirIfReal(dir string) {
	if dir == "" {
		return
	}
	fi, err := homefs.Lstat(dir)
	if err != nil {
		return
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return
	}
	_ = homefs.Remove(dir)
}

func readManagedManifest(skillDir string) (*ManagedManifest, error) {
	root, err := openSkillDirRoot(skillDir, false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer root.Close()
	return readManagedManifestRoot(root)
}

func readManagedManifestRoot(root *os.Root) (*ManagedManifest, error) {
	fi, err := root.Lstat(ManagedManifestFile)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", ManagedManifestFile)
	}
	body, err := root.ReadFile(ManagedManifestFile)
	if err != nil {
		return nil, err
	}
	var m ManagedManifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	// Setup and remove delete the files the manifest names, under the skill's
	// directory: a name that leads out of it is not one Mako wrote.
	for rel := range m.Files {
		if err := validateManifestRelPath(rel); err != nil {
			return nil, fmt.Errorf("invalid files entry in %s: %w", ManagedManifestFile, err)
		}
	}
	for rel := range m.HookFiles {
		if err := validateManifestHookPath(rel); err != nil {
			return nil, fmt.Errorf("invalid hook_files entry in %s: %w", ManagedManifestFile, err)
		}
	}
	return &m, nil
}

func writeManagedManifestRoot(root *os.Root, m ManagedManifest) (bool, error) {
	for rel := range m.Files {
		if err := validateManifestRelPath(rel); err != nil {
			return false, err
		}
	}
	for rel := range m.HookFiles {
		if err := validateManifestHookPath(rel); err != nil {
			return false, err
		}
	}
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return false, err
	}
	payload := append(body, '\n')
	if existing, rerr := root.ReadFile(ManagedManifestFile); rerr == nil && bytes.Equal(existing, payload) {
		return false, nil
	}
	if err := writeRootFile(root, ManagedManifestFile, payload, 0o644); err != nil {
		return false, err
	}
	return true, nil
}

// syncManagedSkillDir synchronizes desiredFiles into skillDir using os.OpenRoot
// confinement and .mako-managed.json hash tracking (preserving any HookCommand
// and HookFiles recorded by SetupExternal as well as locally modified or
// unmanaged user skill files).
func syncManagedSkillDir(skillDir string, desiredFiles map[string][]byte) error {
	prevManifest, manifestErr := readManagedManifest(skillDir)
	if manifestErr != nil {
		return fmt.Errorf("invalid %s in %s: %w", ManagedManifestFile, skillDir, manifestErr)
	}
	root, err := openSkillDirRoot(skillDir, true)
	if err != nil {
		return err
	}
	defer root.Close()

	if prevManifest == nil {
		for _, rel := range slices.Sorted(maps.Keys(desiredFiles)) {
			desired := desiredFiles[rel]
			existing, rerr := readRootSkillFile(root, rel)
			if rerr == nil {
				if bytes.Equal(existing, desired) {
					continue
				}
				if !bytes.Contains(existing, []byte(ManagedMarker)) {
					continue
				}
			} else if !errors.Is(rerr, fs.ErrNotExist) {
				return fmt.Errorf("read %s: %w", filepath.Join(skillDir, filepath.FromSlash(rel)), rerr)
			}
			if err := writeRootFile(root, rel, desired, 0o644); err != nil {
				return fmt.Errorf("write %s: %w", filepath.Join(skillDir, filepath.FromSlash(rel)), err)
			}
		}
		return nil
	}

	newManifest := ManagedManifest{
		Version:     managedManifestVersion,
		MakoVersion: config.Version,
		Agent:       prevManifest.Agent,
		HookCommand: prevManifest.HookCommand,
		Files:       maps.Clone(prevManifest.Files),
	}
	if newManifest.Files == nil {
		newManifest.Files = make(map[string]string, len(desiredFiles))
	}
	if len(prevManifest.HookFiles) > 0 {
		newManifest.HookFiles = maps.Clone(prevManifest.HookFiles)
	}

	for _, rel := range slices.Sorted(maps.Keys(desiredFiles)) {
		desired := desiredFiles[rel]
		wantHash := sha256Hex(desired)
		existing, rerr := readRootSkillFile(root, rel)
		if rerr == nil {
			gotHash := sha256Hex(existing)
			if gotHash == wantHash {
				newManifest.Files[rel] = wantHash
				continue
			}
			if mHash, ok := prevManifest.Files[rel]; ok {
				if gotHash != mHash {
					// Locally modified since install: preserve user edits and baseline hash.
					continue
				}
			} else if !bytes.Contains(existing, []byte(ManagedMarker)) {
				continue
			}
		} else if !errors.Is(rerr, fs.ErrNotExist) {
			return fmt.Errorf("read %s: %w", filepath.Join(skillDir, filepath.FromSlash(rel)), rerr)
		}
		if err := writeRootFile(root, rel, desired, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", filepath.Join(skillDir, filepath.FromSlash(rel)), err)
		}
		newManifest.Files[rel] = wantHash
	}

	for _, rel := range slices.Sorted(maps.Keys(prevManifest.Files)) {
		if _, stillDesired := desiredFiles[rel]; stillDesired {
			continue
		}
		data, rerr := readRootSkillFile(root, rel)
		if errors.Is(rerr, fs.ErrNotExist) {
			delete(newManifest.Files, rel)
			continue
		}
		if rerr == nil && sha256Hex(data) == prevManifest.Files[rel] {
			if removeRootSkillFile(root, rel) == nil {
				delete(newManifest.Files, rel)
			}
		}
	}

	if _, err := writeManagedManifestRoot(root, newManifest); err != nil {
		return err
	}
	return nil
}

func openCodeExternalPluginSource(hookCmd string) []byte {
	hookJSON, _ := json.Marshal(hookCmd)
	src := fmt.Sprintf(`%s
// Mako external lifecycle plugin for OpenCode. No-ops outside Mako sessions.
import { spawn } from "node:child_process";

const hook = %s;
const followed = new Set(["session.created", "message.updated", "message.part.updated", "session.status"]);

let hookSequence = 0n;

function runHook(input) {
	if (!process.env.MAKO_SESSION && !process.env.AGENT_MAKO_SESSION) return;
	try {
		const now = BigInt(Date.now()) * 1000000n;
		hookSequence = now > hookSequence ? now : hookSequence + 1n;
		const child = spawn(hook, { shell: true, stdio: ["pipe", "ignore", "ignore"], windowsHide: true });
		child.on("error", () => {});
		if (child.stdin) {
			child.stdin.on("error", () => {});
			child.stdin.end(JSON.stringify({ ...input, mako_hook_seq: hookSequence.toString() }));
		}
		child.unref();
	} catch {}
}

export const MakoExternalPlugin = async () => {
	const children = new Set();
	const started = new Set();
	const statuses = new Map();
	const roles = new Map();
	const latestPrompt = new Map();
	const top = (id) => id && !children.has(id);

	function ensureStarted(id) {
		if (!started.has(id)) {
			started.add(id);
			runHook({ hook_event_name: "SessionStart", session_id: id });
		}
	}

	return {
		event: async ({ event }) => {
			const props = (event && event.properties) || {};
			const id = props.sessionID;
			if ((event.type === "session.created" || event.type === "session.updated") && props.info && props.info.parentID) {
				children.add(id);
			}
			if (!top(id) || !followed.has(event.type)) return;
			ensureStarted(id);
			switch (event.type) {
				case "message.updated":
					if (props.info && props.info.id) {
						roles.set(props.info.id, props.info.role);
					}
					break;
				case "message.part.updated": {
					const p = props.part;
					if (p && p.type === "text" && !p.synthetic && !p.ignored && p.text && roles.get(p.messageID) === "user") {
						latestPrompt.set(id, p.text);
					}
					break;
				}
				case "session.status": {
					const type = props.status && props.status.type;
					if (type === statuses.get(id)) break;
					statuses.set(id, type);
					if (type === "busy") {
						const prompt = latestPrompt.get(id) || "";
						runHook({ hook_event_name: "UserPromptSubmit", session_id: id, ...(prompt ? { prompt } : {}) });
					} else if (type === "idle") {
						runHook({ hook_event_name: "Stop", session_id: id });
					}
					break;
				}
			}
		},
		"tool.execute.after": async (input) => {
			if (input && top(input.sessionID)) {
				ensureStarted(input.sessionID);
				runHook({ hook_event_name: "PostToolUse", session_id: input.sessionID, tool_name: input.tool || "" });
			}
		},
	};
};
`, ExternalHookMarkerComment, hookJSON)
	return []byte(src)
}

func piExternalExtensionSource(hookCmd string) []byte {
	hookJSON, _ := json.Marshal(hookCmd)
	src := fmt.Sprintf(`%s
// Mako external lifecycle extension for Pi. No-ops outside Mako sessions.
import { spawn } from "node:child_process";

const hook = %s;
const events: Array<[string, string]> = [
	["session_start", "SessionStart"],
	["agent_start", "UserPromptSubmit"],
	["tool_execution_end", "PostToolUse"],
	["session_before_compact", "PreCompact"],
	["session_shutdown", "SessionEnd"],
	["agent_settled", "Stop"],
];

let hookSequence = 0n;

function runHook(input: Record<string, unknown>) {
	if (!process.env.MAKO_SESSION && !process.env.AGENT_MAKO_SESSION) return;
	try {
		const now = BigInt(Date.now()) * 1000000n;
		hookSequence = now > hookSequence ? now : hookSequence + 1n;
		const child = spawn(hook, { shell: true, stdio: ["pipe", "ignore", "ignore"], windowsHide: true });
		child.on("error", () => {});
		if (child.stdin) {
			child.stdin.on("error", () => {});
			child.stdin.end(JSON.stringify({ ...input, mako_hook_seq: hookSequence.toString() }));
		}
		child.unref();
	} catch {}
}

export default function (pi: any) {
	for (const [event, name] of events) {
		pi.on(event, (e: any, ctx: any) => {
			const sessions = ctx && ctx.sessionManager;
			const prompt = name === "UserPromptSubmit" && e && typeof e.prompt === "string" ? e.prompt : "";
			runHook({
				hook_event_name: name,
				session_id: (sessions && sessions.getSessionId && sessions.getSessionId()) || "",
				transcript_path: (sessions && sessions.getSessionFile && sessions.getSessionFile()) || "",
				...(e && e.toolName ? { tool_name: e.toolName } : {}),
				...(prompt ? { prompt } : {}),
			});
		});
	}
}
`, ExternalHookMarkerComment, hookJSON)
	return []byte(src)
}

func combineInstallStatus(skillStatus, hookStatus InstallStatus) InstallStatus {
	if skillStatus == StatusModified || hookStatus == StatusModified {
		return StatusModified
	}
	if skillStatus == StatusInstalled && hookStatus == StatusInstalled {
		return StatusInstalled
	}
	if skillStatus == StatusMissing && hookStatus == StatusMissing {
		return StatusMissing
	}
	return StatusOutdated
}

func inspectSkillDirStatus(skillDir string, desiredFiles map[string][]byte, manifest *ManagedManifest, manifestErr error) (InstallStatus, []string) {
	if manifestErr != nil {
		return StatusModified, []string{fmt.Sprintf("invalid %s: %v", ManagedManifestFile, manifestErr)}
	}
	root, err := openSkillDirRoot(skillDir, false)
	if errors.Is(err, fs.ErrNotExist) {
		return StatusMissing, nil
	}
	if err != nil {
		return StatusModified, []string{err.Error()}
	}
	defer root.Close()

	desiredHashes := make(map[string]string, len(desiredFiles))
	for rel, content := range desiredFiles {
		desiredHashes[rel] = sha256Hex(content)
	}

	if manifest == nil {
		foundAny := false
		outdated := false
		var details []string
		var modified []string
		for _, rel := range slices.Sorted(maps.Keys(desiredFiles)) {
			data, rerr := readRootSkillFile(root, rel)
			if errors.Is(rerr, fs.ErrNotExist) {
				outdated = true
				details = append(details, fmt.Sprintf("missing skill file mako/%s", rel))
				continue
			}
			foundAny = true
			if rerr != nil {
				modified = append(modified, rerr.Error())
				continue
			}
			if sha256Hex(data) != desiredHashes[rel] {
				if !bytes.Contains(data, []byte(ManagedMarker)) {
					modified = append(modified, fmt.Sprintf("mako/%s modified without managed marker", rel))
				} else {
					outdated = true
					details = append(details, fmt.Sprintf("skill file mako/%s is outdated", rel))
				}
			}
		}
		if len(modified) > 0 {
			return StatusModified, modified
		}
		if !foundAny {
			return StatusMissing, nil
		}
		if outdated {
			return StatusOutdated, details
		}
		return StatusInstalled, nil
	}

	var details []string
	var modified []string
	outdated := false
	foundAnyOnDisk := false
	for _, rel := range slices.Sorted(maps.Keys(desiredHashes)) {
		wantHash := desiredHashes[rel]
		data, rerr := readRootSkillFile(root, rel)
		if errors.Is(rerr, fs.ErrNotExist) {
			outdated = true
			details = append(details, fmt.Sprintf("missing skill file mako/%s", rel))
			continue
		}
		foundAnyOnDisk = true
		if rerr != nil {
			modified = append(modified, rerr.Error())
			continue
		}
		gotHash := sha256Hex(data)
		manifestHash, inManifest := manifest.Files[rel]
		if inManifest {
			if gotHash != manifestHash && gotHash != wantHash {
				modified = append(modified, fmt.Sprintf("skill file mako/%s was modified locally", rel))
			} else if gotHash != wantHash {
				outdated = true
				details = append(details, fmt.Sprintf("skill file mako/%s is outdated", rel))
			}
		} else if gotHash != wantHash {
			if !bytes.Contains(data, []byte(ManagedMarker)) {
				modified = append(modified, fmt.Sprintf("skill file mako/%s exists without managed marker", rel))
			} else {
				outdated = true
				details = append(details, fmt.Sprintf("skill file mako/%s is outdated", rel))
			}
		}
	}
	for _, rel := range slices.Sorted(maps.Keys(manifest.Files)) {
		if _, ok := desiredHashes[rel]; ok {
			continue
		}
		data, rerr := readRootSkillFile(root, rel)
		if errors.Is(rerr, fs.ErrNotExist) {
			continue
		}
		foundAnyOnDisk = true
		if rerr != nil || sha256Hex(data) != manifest.Files[rel] {
			modified = append(modified, fmt.Sprintf("retired skill file mako/%s was modified locally", rel))
			continue
		}
		outdated = true
		details = append(details, fmt.Sprintf("retired skill file mako/%s needs cleanup", rel))
	}
	if len(modified) > 0 {
		return StatusModified, modified
	}
	// If .mako-managed.json exists solely to retain preserved HookFiles after
	// `mako skill remove` removed all skill files, SkillStatus is missing.
	if len(manifest.Files) == 0 && !foundAnyOnDisk {
		return StatusMissing, nil
	}
	if outdated {
		return StatusOutdated, details
	}
	return StatusInstalled, nil
}

func parseJSONObjectFile(path string) (map[string]json.RawMessage, bool, error) {
	body, err := homefs.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")))
	if len(trimmed) == 0 {
		return map[string]json.RawMessage{}, true, nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &doc); err != nil || doc == nil {
		if err == nil {
			err = fmt.Errorf("expected JSON object")
		}
		return nil, true, err
	}
	return doc, true, nil
}

func isJSONArrayRaw(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '['
}

func isJSONNullOrEmpty(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func inspectJSONHooksStatus(path, agentName, hookBin, hooksSock string) (InstallStatus, []string) {
	doc, exists, err := parseJSONObjectFile(path)
	if !exists {
		return StatusMissing, nil
	}
	if err != nil {
		return StatusModified, []string{fmt.Sprintf("malformed JSON in %s: %v", filepath.Base(path), err)}
	}
	rawHooks, hasHooks := doc["hooks"]
	if !hasHooks || isJSONNullOrEmpty(rawHooks) {
		return StatusMissing, nil
	}
	var hooksMap map[string]json.RawMessage
	if err := json.Unmarshal(rawHooks, &hooksMap); err != nil || hooksMap == nil {
		return StatusModified, []string{fmt.Sprintf("malformed hooks table in %s", filepath.Base(path))}
	}

	targetEvents := externalHookEventsForAgent(agentName)
	sawAnyMako := false
	allExact := true
	var details []string
	for _, ev := range targetEvents {
		wantCmd := externalEventHookCommand(hookBin, hooksSock, agentName, ev)
		wantTimeout := 0
		if agentName == "codex" {
			wantTimeout = codexExternalHookTimeout(ev)
		}
		rawList, ok := hooksMap[ev]
		if !ok || isJSONNullOrEmpty(rawList) {
			allExact = false
			continue
		}
		var groups []map[string]json.RawMessage
		if err := json.Unmarshal(rawList, &groups); err != nil {
			return StatusModified, []string{fmt.Sprintf("malformed hooks.%s in %s", ev, filepath.Base(path))}
		}
		evExact := 0
		evOtherMako := 0
		for _, g := range groups {
			rawHandlers, ok := g["hooks"]
			if !ok {
				continue
			}
			var handlers []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			}
			if json.Unmarshal(rawHandlers, &handlers) != nil {
				continue
			}
			for _, h := range handlers {
				if !isMakoExternalHookCommand(h.Command, agentName) {
					continue
				}
				sawAnyMako = true
				timeoutMatch := agentName != "codex" || h.Timeout == wantTimeout
				if h.Command == wantCmd && timeoutMatch {
					evExact++
				} else {
					evOtherMako++
				}
			}
		}
		if evExact != 1 || evOtherMako > 0 {
			allExact = false
			details = append(details, fmt.Sprintf("hooks.%s needs update", ev))
		}
	}
	// Also check non-target event arrays in case an older version registered one,
	// while ignoring non-array metadata keys (such as hooks.state).
	for ev, rawList := range hooksMap {
		if slices.Contains(targetEvents, ev) || !isJSONArrayRaw(rawList) {
			continue
		}
		var groups []map[string]json.RawMessage
		if json.Unmarshal(rawList, &groups) != nil {
			continue
		}
		for _, g := range groups {
			var handlers []struct {
				Command string `json:"command"`
			}
			if json.Unmarshal(g["hooks"], &handlers) != nil {
				continue
			}
			for _, h := range handlers {
				if isMakoExternalHookCommand(h.Command, agentName) {
					sawAnyMako = true
					allExact = false
					details = append(details, fmt.Sprintf("legacy hooks.%s entry needs cleanup", ev))
				}
			}
		}
	}

	if !sawAnyMako {
		return StatusMissing, nil
	}
	if allExact {
		return StatusInstalled, nil
	}
	return StatusOutdated, details
}

func upsertJSONHooksFile(path, agentName, hookBin, hooksSock string, withCodexTimeout bool) (bool, error) {
	doc, exists, err := parseJSONObjectFile(path)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	if !exists || doc == nil {
		doc = map[string]json.RawMessage{}
	}

	hooksMap := map[string]json.RawMessage{}
	if rawHooks, ok := doc["hooks"]; ok && !isJSONNullOrEmpty(rawHooks) {
		if err := json.Unmarshal(rawHooks, &hooksMap); err != nil || hooksMap == nil {
			return false, fmt.Errorf("parse hooks object in %s: invalid JSON object", path)
		}
	}

	targetEvents := externalHookEventsForAgent(agentName)

	// Strip any prior Mako external hook handlers across event arrays while
	// keeping non-array keys (e.g. hooks.state), untouched empty hook arrays,
	// and every user matcher and handler verbatim.
	for ev, rawList := range maps.Clone(hooksMap) {
		isTarget := slices.Contains(targetEvents, ev)
		if !isJSONArrayRaw(rawList) {
			if isTarget && !isJSONNullOrEmpty(rawList) {
				return false, fmt.Errorf("parse hooks.%s in %s: expected JSON array", ev, path)
			}
			continue
		}
		cleaned, stripped, err := stripMakoFromEventGroupsTracked(rawList, agentName)
		if err != nil {
			return false, fmt.Errorf("parse hooks.%s in %s: %w", ev, path, err)
		}
		if !stripped {
			continue
		}
		if len(cleaned) == 0 {
			delete(hooksMap, ev)
		} else {
			b, err := marshalNoEscape(cleaned)
			if err != nil {
				return false, err
			}
			hooksMap[ev] = b
		}
	}

	type hookHandler struct {
		Type    string `json:"type"`
		Command string `json:"command"`
		Timeout int    `json:"timeout,omitempty"`
	}
	type hookGroup struct {
		Hooks []hookHandler `json:"hooks"`
	}

	for _, ev := range targetEvents {
		var groups []json.RawMessage
		if existing, ok := hooksMap[ev]; ok && !isJSONNullOrEmpty(existing) {
			if err := json.Unmarshal(existing, &groups); err != nil {
				return false, fmt.Errorf("parse hooks.%s in %s: %w", ev, path, err)
			}
		}
		h := hookHandler{
			Type:    "command",
			Command: externalEventHookCommand(hookBin, hooksSock, agentName, ev),
		}
		if withCodexTimeout {
			h.Timeout = codexExternalHookTimeout(ev)
		}
		addedRaw, err := marshalNoEscape(hookGroup{Hooks: []hookHandler{h}})
		if err != nil {
			return false, err
		}
		groups = append(groups, addedRaw)
		listRaw, err := marshalNoEscape(groups)
		if err != nil {
			return false, err
		}
		hooksMap[ev] = listRaw
	}

	hooksRaw, err := marshalNoEscape(hooksMap)
	if err != nil {
		return false, err
	}
	doc["hooks"] = hooksRaw
	return writeFormattedJSONObject(path, doc)
}

func removeJSONHooksFromFile(path, agentName string, deleteIfEmpty bool) (bool, error) {
	doc, exists, err := parseJSONObjectFile(path)
	if !exists {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	rawHooks, ok := doc["hooks"]
	if !ok || isJSONNullOrEmpty(rawHooks) {
		return false, nil
	}
	var hooksMap map[string]json.RawMessage
	if err := json.Unmarshal(rawHooks, &hooksMap); err != nil || hooksMap == nil {
		return false, fmt.Errorf("parse hooks object in %s: invalid JSON object", path)
	}

	changed := false
	for ev, rawList := range maps.Clone(hooksMap) {
		if !isJSONArrayRaw(rawList) {
			continue
		}
		cleaned, stripped, err := stripMakoFromEventGroupsTracked(rawList, agentName)
		if err != nil {
			return false, fmt.Errorf("parse hooks.%s in %s: %w", ev, path, err)
		}
		if !stripped {
			continue
		}
		changed = true
		if len(cleaned) == 0 {
			delete(hooksMap, ev)
		} else {
			b, err := marshalNoEscape(cleaned)
			if err != nil {
				return false, err
			}
			hooksMap[ev] = b
		}
	}
	if !changed {
		return false, nil
	}
	if len(hooksMap) == 0 {
		delete(doc, "hooks")
	} else {
		hooksRaw, err := marshalNoEscape(hooksMap)
		if err != nil {
			return false, err
		}
		doc["hooks"] = hooksRaw
	}
	if len(doc) == 0 && deleteIfEmpty {
		if fi, lerr := homefs.Lstat(path); lerr == nil && fi.Mode()&os.ModeSymlink == 0 {
			if err := homefs.Remove(path); err != nil && !os.IsNotExist(err) {
				return false, err
			}
			return true, nil
		}
	}
	if _, err := writeFormattedJSONObject(path, doc); err != nil {
		return false, err
	}
	return true, nil
}

func stripMakoFromEventGroupsTracked(rawList json.RawMessage, agentName string) ([]json.RawMessage, bool, error) {
	var groups []json.RawMessage
	if err := json.Unmarshal(rawList, &groups); err != nil {
		return nil, false, err
	}
	var kept []json.RawMessage
	stripped := false
	for _, rawGroup := range groups {
		var groupMap map[string]json.RawMessage
		if err := json.Unmarshal(rawGroup, &groupMap); err != nil || groupMap == nil {
			kept = append(kept, rawGroup)
			continue
		}
		rawHandlers, hasHooks := groupMap["hooks"]
		if !hasHooks {
			kept = append(kept, rawGroup)
			continue
		}
		var handlers []json.RawMessage
		if err := json.Unmarshal(rawHandlers, &handlers); err != nil {
			kept = append(kept, rawGroup)
			continue
		}
		var keptHandlers []json.RawMessage
		groupChanged := false
		for _, rawHandler := range handlers {
			var h struct {
				Command string `json:"command"`
			}
			if json.Unmarshal(rawHandler, &h) == nil && isMakoExternalHookCommand(h.Command, agentName) {
				groupChanged = true
				stripped = true
				continue
			}
			keptHandlers = append(keptHandlers, rawHandler)
		}
		if !groupChanged {
			kept = append(kept, rawGroup)
			continue
		}
		if len(keptHandlers) == 0 {
			continue
		}
		newHandlersRaw, err := marshalNoEscape(keptHandlers)
		if err != nil {
			return nil, false, err
		}
		groupMap["hooks"] = newHandlersRaw
		newGroupRaw, err := marshalNoEscape(groupMap)
		if err != nil {
			return nil, false, err
		}
		kept = append(kept, newGroupRaw)
	}
	return kept, stripped, nil
}

func marshalNoEscape(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return json.RawMessage(bytes.TrimSpace(buf.Bytes())), nil
}

func writeFormattedJSONObject(path string, doc map[string]json.RawMessage) (bool, error) {
	raw, err := marshalNoEscape(doc)
	if err != nil {
		return false, err
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, raw, "", "  "); err != nil {
		return false, err
	}
	indented.WriteByte('\n')
	payload := indented.Bytes()
	if existing, rerr := homefs.ReadFile(path); rerr == nil && bytes.Equal(existing, payload) {
		return false, nil
	}
	if err := homefs.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	if err := homefs.Write(path, payload); err != nil {
		return false, err
	}
	return true, nil
}

func codexEventKey(name string) string {
	var b strings.Builder
	for i, r := range name {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('_')
			}
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

// CodexExternalHookTrustedHash returns Codex's sha256:... trust digest for an
// external hook handler (matching internal/agent/codex.hookHash).
func CodexExternalHookTrustedHash(eventName, command string, timeout int) string {
	identity := map[string]any{
		"event_name": codexEventKey(eventName),
		"hooks": []map[string]any{{
			"type": "command", "command": command, "timeout": timeout, "async": false,
		}},
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(identity); err != nil {
		panic(err)
	}
	sum := sha256.Sum256(bytes.TrimRight(buf.Bytes(), "\n"))
	return "sha256:" + hex.EncodeToString(sum[:])
}

type codexExternalConfigTOML struct {
	Features codexHookFeatures `toml:"features"`
	Hooks    struct {
		State map[string]struct {
			TrustedHash string `toml:"trusted_hash"`
		} `toml:"state"`
	} `toml:"hooks"`
}

// codexHookFeatures is Codex's switch for its hooks, by its name and by the
// one it had before, which Codex still reads.
type codexHookFeatures struct {
	Hooks      *bool `toml:"hooks"`
	CodexHooks *bool `toml:"codex_hooks"`
}

// enabled says Codex runs hooks: they are on unless turned off, and hooks
// holds over codex_hooks, as Codex reads them.
func (f codexHookFeatures) enabled() bool {
	if on := cmp.Or(f.Hooks, f.CodexHooks); on != nil {
		return *on
	}
	return true
}

func inspectCodexHookEnablement(configDir, hookBin, hooksSock string) (InstallStatus, []string) {
	tomlPath := filepath.Join(configDir, "config.toml")
	body, err := homefs.ReadFile(tomlPath)
	if err != nil && !os.IsNotExist(err) {
		return StatusModified, []string{fmt.Sprintf("read config.toml: %v", err)}
	}
	var parsed codexExternalConfigTOML
	if err == nil {
		content := strings.TrimSpace(string(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))))
		if content != "" {
			if _, derr := toml.Decode(content, &parsed); derr != nil {
				return StatusModified, []string{fmt.Sprintf("malformed TOML in config.toml: %v", derr)}
			}
		}
	}

	var details []string
	if !parsed.Features.enabled() {
		details = append(details, "codex hooks feature is turned off in config.toml (set [features] hooks = true)")
	}
	trusted := make(map[string]bool, len(parsed.Hooks.State))
	for _, entry := range parsed.Hooks.State {
		if h := strings.TrimSpace(entry.TrustedHash); h != "" {
			trusted[h] = true
		}
	}
	allTrusted := true
	for _, ev := range externalHookEventsForAgent("codex") {
		wantCmd := externalEventHookCommand(hookBin, hooksSock, "codex", ev)
		wantHash := CodexExternalHookTrustedHash(ev, wantCmd, codexExternalHookTimeout(ev))
		if !trusted[wantHash] {
			allTrusted = false
			break
		}
	}
	if !allTrusted {
		details = append(details, "codex hooks in hooks.json are not trusted in config.toml (approve via /hooks in Codex)")
	}
	if len(details) > 0 {
		return StatusOutdated, details
	}
	return StatusInstalled, nil
}

func inspectHookFileStatus(hookPath, relHookPath string, desired []byte, manifest *ManagedManifest) (InstallStatus, []string) {
	data, err := homefs.ReadFile(hookPath)
	if os.IsNotExist(err) {
		return StatusMissing, nil
	}
	if err != nil {
		return StatusModified, []string{err.Error()}
	}
	diskHash := sha256Hex(data)
	wantHash := sha256Hex(desired)
	if diskHash == wantHash {
		if manifest == nil {
			return StatusOutdated, []string{fmt.Sprintf("missing %s manifest", ManagedManifestFile)}
		}
		if _, tracked := manifest.HookFiles[relHookPath]; !tracked {
			return StatusOutdated, []string{fmt.Sprintf("%s is not recorded in %s", relHookPath, ManagedManifestFile)}
		}
		return StatusInstalled, nil
	}
	if manifest != nil {
		if mHash, ok := manifest.HookFiles[relHookPath]; ok {
			if diskHash == mHash {
				return StatusOutdated, []string{fmt.Sprintf("%s is outdated", relHookPath)}
			}
			return StatusModified, []string{fmt.Sprintf("%s was modified locally", relHookPath)}
		}
	}
	if bytes.Contains(data, []byte(ExternalHookMarkerComment)) {
		return StatusOutdated, []string{fmt.Sprintf("%s is outdated", relHookPath)}
	}
	return StatusModified, []string{fmt.Sprintf("%s exists without Mako managed header", relHookPath)}
}

func inspectOneExternalAgent(agentName string, opts ExternalOptions, desiredFiles map[string][]byte, hookBin, hooksSock string) (AgentIntegrationStatus, *ManagedManifest, error, error) {
	configDir, err := externalAgentConfigDir(agentName, opts.Env)
	if err != nil {
		return AgentIntegrationStatus{}, nil, nil, err
	}
	detected, binPath := detectExternalAgent(agentName, configDir, opts.FindBinary)
	skillDir := filepath.Join(configDir, "skills", "mako")
	hookPath, relHookPath := externalAgentHookPath(agentName, configDir)

	manifest, manifestErr := readManagedManifest(skillDir)
	skillStatus, skillDetails := inspectSkillDirStatus(skillDir, desiredFiles, manifest, manifestErr)

	var hookStatus InstallStatus
	var hookDetails []string
	baseHookCmd := externalBaseHookCommand(hookBin, hooksSock, agentName)
	switch agentName {
	case "claude":
		hookStatus, hookDetails = inspectJSONHooksStatus(hookPath, agentName, hookBin, hooksSock)
	case "codex":
		hookStatus, hookDetails = inspectJSONHooksStatus(hookPath, agentName, hookBin, hooksSock)
		if hookStatus == StatusInstalled {
			hookStatus, hookDetails = inspectCodexHookEnablement(configDir, hookBin, hooksSock)
		}
	case "opencode":
		hookStatus, hookDetails = inspectHookFileStatus(hookPath, relHookPath, openCodeExternalPluginSource(baseHookCmd), manifest)
	case "pi":
		hookStatus, hookDetails = inspectHookFileStatus(hookPath, relHookPath, piExternalExtensionSource(baseHookCmd), manifest)
	}

	details := append(slices.Clone(skillDetails), hookDetails...)
	if manifest == nil && hookStatus == StatusInstalled {
		hookStatus = StatusOutdated
		details = append(details, fmt.Sprintf("missing %s manifest", ManagedManifestFile))
	}
	if manifest != nil && skillStatus == StatusInstalled && hookStatus == StatusInstalled && manifest.HookCommand != baseHookCmd {
		hookStatus = StatusOutdated
		details = append(details, "manifest hook command is outdated")
	}
	if skillStatus == StatusInstalled && hookStatus == StatusMissing {
		details = append(details, "external hooks are not installed (run 'mako skill setup')")
	}

	st := AgentIntegrationStatus{
		Agent:       agentName,
		DisplayName: ExternalAgentDisplayName(agentName),
		Detected:    detected,
		BinaryPath:  binPath,
		ConfigDir:   configDir,
		SkillDir:    skillDir,
		HookPath:    hookPath,
		SkillStatus: skillStatus,
		HookStatus:  hookStatus,
		Status:      combineInstallStatus(skillStatus, hookStatus),
		Details:     details,
	}
	return st, manifest, manifestErr, nil
}

// StatusExternal inspects the installation status of Mako's skill tree and
// external startup hooks across all selected agents (or all ExternalAgents when
// opts.Agents is empty) without modifying any files on disk.
func StatusExternal(opts ExternalOptions) ([]AgentIntegrationStatus, error) {
	agents, err := NormalizeExternalAgents(opts.Agents)
	if err != nil {
		return nil, err
	}
	desiredFiles, err := effectiveMakoSkillFiles(opts.Env)
	if err != nil {
		return nil, err
	}
	hookBin, hooksSock, err := resolveExternalHookEndpoints(opts, false)
	if err != nil {
		return nil, err
	}
	out := make([]AgentIntegrationStatus, 0, len(agents))
	for _, agentName := range agents {
		st, _, _, err := inspectOneExternalAgent(agentName, opts, desiredFiles, hookBin, hooksSock)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

// SetupExternal installs or updates Mako's built-in skill tree and external
// startup/lifecycle hooks for all detected agents (or all selected agents when
// opts.All or explicit opts.Agents are specified), preserving user settings and
// locally modified files unless opts.Force is true.
func SetupExternal(opts ExternalOptions) ([]AgentIntegrationStatus, error) {
	agents, err := NormalizeExternalAgents(opts.Agents)
	if err != nil {
		return nil, err
	}
	explicitAgents := len(opts.Agents) > 0
	desiredFiles, err := effectiveMakoSkillFiles(opts.Env)
	if err != nil {
		return nil, err
	}
	hookBin, hooksSock, err := resolveExternalHookEndpoints(opts, true)
	if err != nil {
		return nil, err
	}
	makoHomeDir, _ := resolveMakoHomeDir(opts.Env)

	out := make([]AgentIntegrationStatus, 0, len(agents))
	for _, agentName := range agents {
		before, prevManifest, manifestErr, err := inspectOneExternalAgent(agentName, opts, desiredFiles, hookBin, hooksSock)
		if err != nil {
			return nil, err
		}
		if !before.Detected && !opts.All && !explicitAgents {
			before.Action = "skipped"
			out = append(out, before)
			continue
		}
		if manifestErr != nil {
			return nil, fmt.Errorf("invalid %s in %s: %w", ManagedManifestFile, before.SkillDir, manifestErr)
		}
		skillsRoot := filepath.Dir(before.SkillDir)
		_ = setSkillRootOptOut(makoHomeDir, skillsRoot, false)

		if before.Status == StatusInstalled && !opts.Force {
			before.Action = "unchanged"
			out = append(out, before)
			continue
		}

		diskChanged := false
		baseHookCmd := externalBaseHookCommand(hookBin, hooksSock, agentName)
		newManifest := ManagedManifest{
			Version:     managedManifestVersion,
			MakoVersion: config.Version,
			Agent:       agentName,
			HookCommand: baseHookCmd,
			Files:       make(map[string]string, len(desiredFiles)),
		}
		if prevManifest != nil {
			maps.Copy(newManifest.Files, prevManifest.Files)
			if len(prevManifest.HookFiles) > 0 {
				newManifest.HookFiles = maps.Clone(prevManifest.HookFiles)
			}
		}

		// 1. Sync skill files inside os.OpenRoot(before.SkillDir), respecting locally
		// modified and unmanaged user files unless Force is set.
		root, err := openSkillDirRoot(before.SkillDir, true)
		if err != nil {
			return nil, err
		}
		syncErr := func() error {
			defer root.Close()

			for _, rel := range slices.Sorted(maps.Keys(desiredFiles)) {
				desired := desiredFiles[rel]
				wantHash := sha256Hex(desired)
				existing, rerr := readRootSkillFile(root, rel)
				if rerr == nil {
					gotHash := sha256Hex(existing)
					if gotHash == wantHash {
						newManifest.Files[rel] = wantHash
						continue
					}
					if !opts.Force {
						if prevManifest != nil {
							if mHash, ok := prevManifest.Files[rel]; ok {
								if gotHash != mHash {
									// User modified this file since setup: keep user file and old manifest hash.
									continue
								}
							} else if !bytes.Contains(existing, []byte(ManagedMarker)) {
								// Unmanaged user file that was never installed by Mako: keep untouched.
								continue
							}
						} else if !bytes.Contains(existing, []byte(ManagedMarker)) {
							continue
						}
					}
				} else if !errors.Is(rerr, fs.ErrNotExist) {
					if !opts.Force {
						return fmt.Errorf("read %s: %w", filepath.Join(before.SkillDir, filepath.FromSlash(rel)), rerr)
					}
				}
				if err := writeRootFile(root, rel, desired, 0o644); err != nil {
					return fmt.Errorf("write %s: %w", filepath.Join(before.SkillDir, filepath.FromSlash(rel)), err)
				}
				diskChanged = true
				newManifest.Files[rel] = wantHash
			}

			// Clean up retired skill files tracked by previous manifest if unmodified.
			if prevManifest != nil {
				for _, rel := range slices.Sorted(maps.Keys(prevManifest.Files)) {
					if _, stillDesired := desiredFiles[rel]; stillDesired {
						continue
					}
					data, rerr := readRootSkillFile(root, rel)
					if errors.Is(rerr, fs.ErrNotExist) {
						delete(newManifest.Files, rel)
						continue
					}
					if (rerr == nil && sha256Hex(data) == prevManifest.Files[rel]) || opts.Force {
						if removeRootSkillFile(root, rel) == nil {
							diskChanged = true
							delete(newManifest.Files, rel)
						}
					}
				}
			}

			// Prune legacy managed skills (mako-plugin, mako-template) beside mako/.
			for _, legacy := range LegacyBuiltinNames {
				legacyFile := filepath.Join(skillsRoot, legacy, "SKILL.md")
				if existing, rerr := homefs.ReadFile(legacyFile); rerr == nil && bytes.Contains(existing, []byte(ManagedMarker)) {
					if homefs.Remove(legacyFile) == nil {
						diskChanged = true
						removeEmptyDirIfReal(filepath.Dir(legacyFile))
					}
				}
			}

			// 2. Install/update external hooks.
			hookPath, relHookPath := externalAgentHookPath(agentName, before.ConfigDir)
			switch agentName {
			case "claude":
				changed, herr := upsertJSONHooksFile(hookPath, "claude", hookBin, hooksSock, false)
				if herr != nil {
					return herr
				}
				if changed {
					diskChanged = true
				}
			case "codex":
				changed, herr := upsertJSONHooksFile(hookPath, "codex", hookBin, hooksSock, true)
				if herr != nil {
					return herr
				}
				if changed {
					diskChanged = true
				}
			case "opencode", "pi":
				var desiredHook []byte
				if agentName == "opencode" {
					desiredHook = openCodeExternalPluginSource(baseHookCmd)
				} else {
					desiredHook = piExternalExtensionSource(baseHookCmd)
				}
				wantHookHash := sha256Hex(desiredHook)
				writeHook := true
				if existing, rerr := homefs.ReadFile(hookPath); rerr == nil {
					gotHash := sha256Hex(existing)
					if gotHash == wantHookHash {
						writeHook = false
						if newManifest.HookFiles == nil {
							newManifest.HookFiles = map[string]string{}
						}
						newManifest.HookFiles[relHookPath] = wantHookHash
					} else if !opts.Force {
						managedUnmodified := false
						if prevManifest != nil {
							if mHash, ok := prevManifest.HookFiles[relHookPath]; ok {
								managedUnmodified = gotHash == mHash
							} else if len(prevManifest.HookFiles) == 0 && prevManifest.HookCommand == "" && bytes.Contains(existing, []byte(ExternalHookMarkerComment)) {
								managedUnmodified = true
							}
						} else if bytes.Contains(existing, []byte(ExternalHookMarkerComment)) {
							managedUnmodified = true
						}
						if !managedUnmodified {
							writeHook = false
						}
					}
				} else if !os.IsNotExist(rerr) {
					return fmt.Errorf("read %s: %w", hookPath, rerr)
				}
				if writeHook {
					if err := homefs.MkdirAll(filepath.Dir(hookPath), 0o755); err != nil {
						return fmt.Errorf("mkdir %s: %w", filepath.Dir(hookPath), err)
					}
					if err := homefs.Write(hookPath, desiredHook); err != nil {
						return fmt.Errorf("write %s: %w", hookPath, err)
					}
					diskChanged = true
					if newManifest.HookFiles == nil {
						newManifest.HookFiles = map[string]string{}
					}
					newManifest.HookFiles[relHookPath] = wantHookHash
				}
			}

			manifestChanged, merr := writeManagedManifestRoot(root, newManifest)
			if merr != nil {
				return fmt.Errorf("write manifest for %s: %w", agentName, merr)
			}
			if manifestChanged {
				diskChanged = true
			}
			return nil
		}()
		if syncErr != nil {
			return nil, syncErr
		}

		after, _, _, err := inspectOneExternalAgent(agentName, opts, desiredFiles, hookBin, hooksSock)
		if err != nil {
			return nil, err
		}
		switch {
		case before.Status == StatusMissing:
			after.Action = "installed"
		case !diskChanged && !opts.Force:
			after.Action = "unchanged"
		default:
			after.Action = "updated"
		}
		out = append(out, after)
	}
	return out, nil
}

// RemoveExternal deletes Mako-managed external skill files, manifest markers,
// and startup hook entries for the selected agents while leaving all user
// files, custom hooks, symlinked directories, and locally modified files intact
// (unless opts.Force is true for modified skill/plugin files).
func RemoveExternal(opts ExternalOptions) ([]AgentIntegrationStatus, error) {
	agents, err := NormalizeExternalAgents(opts.Agents)
	if err != nil {
		return nil, err
	}
	desiredFiles, err := effectiveMakoSkillFiles(opts.Env)
	if err != nil {
		return nil, err
	}
	hookBin, hooksSock, err := resolveExternalHookEndpoints(opts, false)
	if err != nil {
		return nil, err
	}
	makoHomeDir, _ := resolveMakoHomeDir(opts.Env)

	out := make([]AgentIntegrationStatus, 0, len(agents))
	for _, agentName := range agents {
		before, manifest, manifestErr, err := inspectOneExternalAgent(agentName, opts, desiredFiles, hookBin, hooksSock)
		if err != nil {
			return nil, err
		}
		if manifestErr != nil {
			return nil, fmt.Errorf("invalid %s in %s: %w", ManagedManifestFile, before.SkillDir, manifestErr)
		}
		skillsRoot := filepath.Dir(before.SkillDir)
		if before.Status == StatusMissing {
			_ = setSkillRootOptOut(makoHomeDir, skillsRoot, true)
			before.Action = "unchanged"
			out = append(out, before)
			continue
		}

		changed := false
		preservedFiles := map[string]string{}
		preservedHookFiles := map[string]string{}

		// 1. Remove Mako-managed skill files inside os.OpenRoot(before.SkillDir).
		candidates := make(map[string]string, len(desiredFiles))
		for rel := range desiredFiles {
			candidates[rel] = ""
		}
		if manifest != nil {
			for rel, h := range manifest.Files {
				candidates[rel] = h
			}
		}

		root, rootErr := openSkillDirRoot(before.SkillDir, false)
		if rootErr != nil && !errors.Is(rootErr, fs.ErrNotExist) {
			return nil, rootErr
		}
		if root != nil {
			for _, rel := range slices.Sorted(maps.Keys(candidates)) {
				manifestHash := candidates[rel]
				if opts.Force {
					if fi, lerr := root.Lstat(filepath.FromSlash(rel)); lerr == nil {
						if fi.IsDir() {
							root.Close()
							return nil, fmt.Errorf("remove %s: path is a directory", filepath.Join(before.SkillDir, filepath.FromSlash(rel)))
						}
						if err := removeRootSkillFile(root, rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
							root.Close()
							return nil, fmt.Errorf("remove %s: %w", filepath.Join(before.SkillDir, filepath.FromSlash(rel)), err)
						}
						changed = true
					} else if !errors.Is(lerr, fs.ErrNotExist) {
						root.Close()
						return nil, fmt.Errorf("stat %s: %w", filepath.Join(before.SkillDir, filepath.FromSlash(rel)), lerr)
					}
					continue
				}

				data, rerr := readRootSkillFile(root, rel)
				if errors.Is(rerr, fs.ErrNotExist) {
					continue
				}
				if rerr != nil {
					root.Close()
					return nil, fmt.Errorf("read %s: %w", filepath.Join(before.SkillDir, filepath.FromSlash(rel)), rerr)
				}
				canDelete := false
				if manifest != nil && manifestHash != "" {
					canDelete = sha256Hex(data) == manifestHash
				} else if manifest == nil {
					canDelete = bytes.Contains(data, []byte(ManagedMarker))
				}
				if !canDelete {
					if manifest != nil && manifestHash != "" {
						preservedFiles[rel] = manifestHash
					}
					continue
				}
				if err := removeRootSkillFile(root, rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
					root.Close()
					return nil, fmt.Errorf("remove %s: %w", filepath.Join(before.SkillDir, filepath.FromSlash(rel)), err)
				}
				changed = true
			}
		}

		// 2. Remove Mako-managed hooks.
		hookPath, relHookPath := externalAgentHookPath(agentName, before.ConfigDir)
		switch agentName {
		case "claude":
			removed, rerr := removeJSONHooksFromFile(hookPath, "claude", false)
			if rerr != nil {
				if root != nil {
					root.Close()
				}
				return nil, rerr
			}
			if removed {
				changed = true
			}
		case "codex":
			removed, rerr := removeJSONHooksFromFile(hookPath, "codex", true)
			if rerr != nil {
				if root != nil {
					root.Close()
				}
				return nil, rerr
			}
			if removed {
				changed = true
			}
		case "opencode", "pi":
			if data, rerr := homefs.ReadFile(hookPath); rerr == nil {
				canDelete := opts.Force
				if !canDelete {
					if manifest != nil {
						if mHash, ok := manifest.HookFiles[relHookPath]; ok && sha256Hex(data) == mHash {
							canDelete = true
						}
					} else if bytes.Contains(data, []byte(ExternalHookMarkerComment)) {
						canDelete = true
					}
				}
				if canDelete {
					if err := homefs.Remove(hookPath); err != nil && !os.IsNotExist(err) {
						if root != nil {
							root.Close()
						}
						return nil, fmt.Errorf("remove %s: %w", hookPath, err)
					}
					changed = true
					removeEmptyDirIfReal(filepath.Dir(hookPath))
				} else if manifest != nil {
					if mHash, ok := manifest.HookFiles[relHookPath]; ok && mHash != "" {
						preservedHookFiles[relHookPath] = mHash
					}
				}
			} else if !os.IsNotExist(rerr) {
				if root != nil {
					root.Close()
				}
				return nil, fmt.Errorf("read %s: %w", hookPath, rerr)
			}
		}

		// 3. Retain .mako-managed.json ONLY for locally modified managed files that
		// were preserved (so subsequent setup/remove still detects that they differ
		// from their installed baseline hash); delete it completely otherwise.
		if len(preservedFiles) > 0 || len(preservedHookFiles) > 0 {
			if root == nil {
				var oerr error
				root, oerr = openSkillDirRoot(before.SkillDir, true)
				if oerr != nil {
					return nil, oerr
				}
			}
			retained := ManagedManifest{
				Version:     managedManifestVersion,
				MakoVersion: config.Version,
				Agent:       agentName,
				Files:       preservedFiles,
			}
			if len(preservedHookFiles) > 0 {
				retained.HookFiles = preservedHookFiles
			}
			manifestChanged, merr := writeManagedManifestRoot(root, retained)
			root.Close()
			if merr != nil {
				return nil, fmt.Errorf("write retained manifest for %s: %w", agentName, merr)
			}
			if manifestChanged && manifest != nil && (len(manifest.Files) != len(preservedFiles) || len(manifest.HookFiles) != len(preservedHookFiles) || manifest.HookCommand != "") {
				changed = true
			}
		} else {
			if root != nil {
				if err := root.Remove(ManagedManifestFile); err == nil {
					changed = true
				} else if !errors.Is(err, fs.ErrNotExist) {
					root.Close()
					return nil, fmt.Errorf("remove %s: %w", filepath.Join(before.SkillDir, ManagedManifestFile), err)
				}
				root.Close()
			}
			removeEmptyDirIfReal(before.SkillDir)
			removeEmptyDirIfReal(skillsRoot)
		}

		_ = setSkillRootOptOut(makoHomeDir, skillsRoot, true)

		after, _, _, err := inspectOneExternalAgent(agentName, opts, desiredFiles, hookBin, hooksSock)
		if err != nil {
			return nil, err
		}
		if changed {
			after.Action = "removed"
		} else {
			after.Action = "unchanged"
		}
		out = append(out, after)
	}
	return out, nil
}

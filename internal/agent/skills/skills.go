// Package skills embeds Mako's unified built-in skill (mako, structured across
// multiple topic folders) and registers it into each supported agent's skills
// directory so agents discover it natively via slash commands and progressive
// skill loading without overwriting user-customized copies.
//
// Users can also customize SKILL.md or any reference file inside Mako (stored
// under <configDir>/skills/<name>/<relPath>). Effective() resolves overrides on
// top of the embedded defaults, and SyncToDir distributes the full folder tree
// to every agent skills directory managed by Mako.
package skills

import (
	"bytes"
	"embed"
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
	"sync"

	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/pkg/fsutil"
)

// ManagedMarker tags skill files written by Mako so Mako can refresh them on
// upgrade or after a user edits a built-in skill in Mako, while leaving any
// manually placed skill file (without the marker) untouched.
const ManagedMarker = "<!-- mako-managed-skill -->"

// SupportedAgents lists the agent drivers whose skill directories Mako syncs.
var SupportedAgents = []string{"agy", "claude", "codex", "pi", "omp", "omo", "opencode"}

// LegacyBuiltinNames are former built-in skill folders superseded by the
// unified "mako" skill. Managed copies (tagged with ManagedMarker) are pruned
// automatically during SyncFromOverridesDir while user-authored copies without
// the marker are preserved untouched.
var LegacyBuiltinNames = []string{"mako-plugin", "mako-template"}

//go:embed builtin
var builtinFS embed.FS

var managedMarkerBytes = []byte(ManagedMarker)

type builtinFile struct {
	file           SkillFile
	managedContent []byte // ensureManagedContent(file.Content), precomputed once
}

type builtinEntry struct {
	skill  Skill
	files  []builtinFile        // SKILL.md first, then sorted by Path
	byPath map[string]SkillFile // normalized relPath -> SkillFile
}

type builtinCatalog struct {
	entries []builtinEntry          // sorted by skill Name
	names   []string                // sorted skill names
	byName  map[string]builtinEntry // skill Name -> builtinEntry
}

var (
	builtinOnce  sync.Once
	builtinCache builtinCatalog
)

func loadBuiltinCatalog() *builtinCatalog {
	builtinOnce.Do(func() {
		builtinCache = buildBuiltinCatalog(builtinFS)
	})
	return &builtinCache
}

func (c *builtinCatalog) hasFile(name, relPath string) bool {
	entry, ok := c.byName[name]
	if !ok {
		return false
	}
	_, ok = entry.byPath[normalizeRelPath(relPath)]
	return ok
}

func cloneSkillFile(f SkillFile) SkillFile {
	f.Content = bytes.Clone(f.Content)
	return f
}

func cloneSkill(s Skill) Skill {
	s.Content = bytes.Clone(s.Content)
	if len(s.Files) > 0 {
		files := make([]SkillFile, len(s.Files))
		for i, f := range s.Files {
			files[i] = cloneSkillFile(f)
		}
		s.Files = files
	}
	return s
}

// SkillFile describes a single file inside a built-in skill's folder tree.
type SkillFile struct {
	Path       string // slash-separated path relative to skill root, e.g. "SKILL.md", "cli/projects-and-agents.md"
	Content    []byte
	Customized bool
}

// Skill describes one built-in skill (and all files in its folder tree).
type Skill struct {
	Name        string
	Description string
	Content     []byte      // SKILL.md content
	Files       []SkillFile // SKILL.md first, followed by subfiles sorted by Path
	Customized  bool        // true if SKILL.md or any subfile is customized
}

// File returns the SkillFile at slash-separated relPath, if present.
func (s Skill) File(relPath string) (SkillFile, bool) {
	relPath = normalizeRelPath(relPath)
	for _, f := range s.Files {
		if f.Path == relPath {
			return f, true
		}
	}
	return SkillFile{}, false
}

// Frontmatter extracts the YAML frontmatter name and description fields from a
// SKILL.md document, supporting both single-line values and folded/literal
// multiline YAML block scalars (>, >-, |, |-).
func Frontmatter(content []byte) (name, description string) {
	text := strings.ReplaceAll(string(content), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return "", ""
	}
	rest := text[4:]
	before, _, ok := strings.Cut(rest, "\n---")
	if !ok {
		return "", ""
	}
	lines := strings.Split(before, "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if v == ">" || v == ">-" || v == "|" || v == "|-" {
			var parts []string
			for i+1 < len(lines) {
				next := lines[i+1]
				if len(next) == 0 || (next[0] != ' ' && next[0] != '\t') {
					break
				}
				i++
				parts = append(parts, strings.TrimSpace(next))
			}
			v = strings.Join(parts, " ")
		} else {
			v = strings.Trim(v, `"'`)
		}
		switch k {
		case "name":
			name = v
		case "description":
			description = v
		}
	}
	return name, description
}

func normalizeRelPath(relPath string) string {
	clean := path.Clean(strings.ReplaceAll(strings.TrimSpace(relPath), `\`, "/"))
	if clean == "." || clean == "" {
		return "SKILL.md"
	}
	return strings.TrimPrefix(clean, "./")
}

func buildBuiltinCatalog(fsys fs.FS) builtinCatalog {
	entries, err := fs.ReadDir(fsys, "builtin")
	if err != nil {
		return builtinCatalog{}
	}
	var list []Skill
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		root := path.Join("builtin", e.Name())
		var files []SkillFile
		var rootContent []byte
		_ = fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			rel := strings.TrimPrefix(p, root+"/")
			if rel == "" || strings.HasPrefix(path.Base(rel), ".") {
				return nil
			}
			data, readErr := fs.ReadFile(fsys, p)
			if readErr != nil {
				return nil
			}
			if rel == "SKILL.md" {
				rootContent = data
			}
			files = append(files, SkillFile{Path: rel, Content: data})
			return nil
		})
		if len(rootContent) == 0 {
			continue
		}
		slices.SortFunc(files, func(a, b SkillFile) int {
			if a.Path == "SKILL.md" && b.Path != "SKILL.md" {
				return -1
			}
			if b.Path == "SKILL.md" && a.Path != "SKILL.md" {
				return 1
			}
			return strings.Compare(a.Path, b.Path)
		})
		_, desc := Frontmatter(rootContent)
		list = append(list, Skill{
			Name:        e.Name(),
			Description: desc,
			Content:     rootContent,
			Files:       files,
		})
	}
	slices.SortFunc(list, func(a, b Skill) int { return strings.Compare(a.Name, b.Name) })
	if len(list) == 0 {
		return builtinCatalog{}
	}
	names := make([]string, len(list))
	catalogEntries := make([]builtinEntry, len(list))
	byName := make(map[string]builtinEntry, len(list))
	for i, sk := range list {
		names[i] = sk.Name
		bfiles := make([]builtinFile, len(sk.Files))
		byPath := make(map[string]SkillFile, len(sk.Files))
		for j, f := range sk.Files {
			bfiles[j] = builtinFile{
				file:           f,
				managedContent: ensureManagedContent(f.Content),
			}
			byPath[normalizeRelPath(f.Path)] = f
		}
		entry := builtinEntry{
			skill:  sk,
			files:  bfiles,
			byPath: byPath,
		}
		catalogEntries[i] = entry
		byName[sk.Name] = entry
	}
	return builtinCatalog{
		entries: catalogEntries,
		names:   names,
		byName:  byName,
	}
}

// Builtin returns every built-in skill embedded in Mako, sorted by name.
// Returned slices and file contents are defensive copies of the cached
// embedded definitions and may be mutated safely by callers.
func Builtin() []Skill {
	cat := loadBuiltinCatalog()
	if len(cat.entries) == 0 {
		return nil
	}
	out := make([]Skill, len(cat.entries))
	for i, entry := range cat.entries {
		out[i] = cloneSkill(entry.skill)
	}
	return out
}

// BuiltinByName returns the embedded built-in skill with the given name.
func BuiltinByName(name string) (Skill, bool) {
	entry, ok := loadBuiltinCatalog().byName[name]
	if !ok {
		return Skill{}, false
	}
	return cloneSkill(entry.skill), true
}

// BuiltinFile returns the embedded file at relPath within built-in skill name.
func BuiltinFile(name, relPath string) (SkillFile, bool) {
	entry, ok := loadBuiltinCatalog().byName[name]
	if !ok {
		return SkillFile{}, false
	}
	f, ok := entry.byPath[normalizeRelPath(relPath)]
	if !ok {
		return SkillFile{}, false
	}
	return cloneSkillFile(f), true
}

// Names returns the sorted names of all built-in skills.
func Names() []string {
	cat := loadBuiltinCatalog()
	out := make([]string, len(cat.names))
	copy(out, cat.names)
	return out
}

// OverridesDir returns Mako's skill override directory (<configDir>/skills),
// honoring MAKO_HOME to match internal/config.SkillsDir without an import cycle.
func OverridesDir() (string, error) {
	if custom := strings.TrimSpace(os.Getenv("MAKO_HOME")); custom != "" {
		if !filepath.IsAbs(custom) {
			if abs, err := filepath.Abs(custom); err == nil {
				custom = abs
			}
		}
		return filepath.Join(filepath.Clean(custom), "skills"), nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "mako", "skills"), nil
}

// OverridePath returns the on-disk override path (<configDir>/skills/<name>/SKILL.md)
// for a built-in skill.
func OverridePath(name string) (string, error) {
	return OverrideFilePath(name, "SKILL.md")
}

// OverrideFilePath returns the on-disk override path (<configDir>/skills/<name>/<relPath>)
// for a file belonging to a built-in skill.
func OverrideFilePath(name, relPath string) (string, error) {
	relPath = normalizeRelPath(relPath)
	if !loadBuiltinCatalog().hasFile(name, relPath) {
		return "", fmt.Errorf("unknown built-in skill file %q/%q", name, relPath)
	}
	dir, err := OverridesDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name, filepath.FromSlash(relPath)), nil
}

// Effective returns every built-in skill with any user overrides from
// <configDir>/skills/<name>/... applied on top.
func Effective() []Skill {
	dir, _ := OverridesDir()
	return EffectiveFrom(dir)
}

// EffectiveFrom returns every built-in skill with overrides read from
// <overridesDir>/<name>/... applied on top.
func EffectiveFrom(overridesDir string) []Skill {
	cat := loadBuiltinCatalog()
	if len(cat.entries) == 0 {
		return nil
	}
	out := make([]Skill, len(cat.entries))
	for i, entry := range cat.entries {
		out[i] = effectiveSkillFrom(entry.skill, overridesDir)
	}
	return out
}

func effectiveSkillFrom(base Skill, overridesDir string) Skill {
	if overridesDir == "" {
		return cloneSkill(base)
	}
	out := Skill{
		Name:        base.Name,
		Description: base.Description,
		Files:       make([]SkillFile, len(base.Files)),
	}
	rootOverridden := false
	for i, f := range base.Files {
		p := filepath.Join(overridesDir, base.Name, filepath.FromSlash(f.Path))
		if data, err := os.ReadFile(p); err == nil {
			f.Content = data
			f.Customized = true
			out.Customized = true
			if f.Path == "SKILL.md" {
				out.Content = bytes.Clone(data)
				rootOverridden = true
				if _, desc := Frontmatter(data); desc != "" {
					out.Description = desc
				}
			}
			out.Files[i] = f
			continue
		}
		f.Content = bytes.Clone(f.Content)
		out.Files[i] = f
	}
	if !rootOverridden {
		out.Content = bytes.Clone(base.Content)
	}
	return out
}

// effectiveDesiredFiles returns the desired managed file payloads for entry
// with any overrides from overridesDir applied. Unmodified built-in files
// borrow their cached read-only byte slices, so callers must not mutate them.
func effectiveDesiredFiles(entry builtinEntry, overridesDir string) map[string][]byte {
	desired := make(map[string][]byte, len(entry.files))
	for _, bf := range entry.files {
		if overridesDir != "" {
			p := filepath.Join(overridesDir, entry.skill.Name, filepath.FromSlash(bf.file.Path))
			if data, err := os.ReadFile(p); err == nil {
				desired[bf.file.Path] = ensureManagedContent(data)
				continue
			}
		}
		desired[bf.file.Path] = bf.managedContent
	}
	return desired
}

// EffectiveByName returns the effective (possibly customized) skill for name.
func EffectiveByName(name string) (Skill, bool) {
	entry, ok := loadBuiltinCatalog().byName[name]
	if !ok {
		return Skill{}, false
	}
	dir, _ := OverridesDir()
	return effectiveSkillFrom(entry.skill, dir), true
}

// SaveOverride writes a customized version of a built-in skill's SKILL.md to
// <configDir>/skills/<name>/SKILL.md.
func SaveOverride(name string, content []byte) error {
	return SaveOverrideFile(name, "SKILL.md", content)
}

// SaveOverrideFile writes a customized version of a file inside a built-in skill
// to <configDir>/skills/<name>/<relPath>.
func SaveOverrideFile(name, relPath string, content []byte) error {
	if len(bytes.TrimSpace(content)) == 0 {
		return errors.New("skill content cannot be empty")
	}
	dst, err := OverrideFilePath(name, relPath)
	if err != nil {
		return err
	}
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	if err := fsutil.Write(dst, content); err != nil {
		return fmt.Errorf("write %s: %w", dst, err)
	}
	return nil
}

// ResetOverride removes all user overrides for a built-in skill, restoring the
// embedded defaults across every file in the skill.
func ResetOverride(name string) error {
	entry, ok := loadBuiltinCatalog().byName[name]
	if !ok {
		return fmt.Errorf("unknown built-in skill %q", name)
	}
	for _, bf := range entry.files {
		if err := ResetOverrideFile(name, bf.file.Path); err != nil {
			return err
		}
	}
	return nil
}

// ResetOverrideFile removes the user override for a single file inside a
// built-in skill, cleaning up any now-empty parent directories up to the skill root.
func ResetOverrideFile(name, relPath string) error {
	dst, err := OverrideFilePath(name, relPath)
	if err != nil {
		return err
	}
	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", dst, err)
	}
	overridesDir, err := OverridesDir()
	if err == nil {
		pruneEmptyDirsUpTo(filepath.Dir(dst), overridesDir)
	}
	return nil
}

func pruneEmptyDirsUpTo(dir, stop string) {
	stop = filepath.Clean(stop)
	for cur := filepath.Clean(dir); cur != stop && strings.HasPrefix(cur, stop+string(filepath.Separator)); cur = filepath.Dir(cur) {
		if err := os.Remove(cur); err != nil {
			break
		}
	}
}

// ensureManagedContent guarantees ManagedMarker is present when syncing into
// agent skill directories so subsequent edits or resets in Mako continue to
// propagate cleanly while still respecting manually authored files without the marker.
func ensureManagedContent(content []byte) []byte {
	if bytes.Contains(content, managedMarkerBytes) {
		return content
	}
	out := make([]byte, 0, len(content)+len(ManagedMarker)+2)
	out = append(out, content...)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, ManagedMarker...)
	out = append(out, '\n')
	return out
}

func lookupChildEnv(overrides map[string]string, key string) string {
	if runtime.GOOS == "windows" {
		want := strings.ToUpper(key)
		for _, k := range slices.Sorted(maps.Keys(overrides)) {
			if strings.ToUpper(k) == want {
				return overrides[k]
			}
		}
	} else if v, ok := overrides[key]; ok {
		return v
	}
	return os.Getenv(key)
}

// AgentSkillsDirs returns the skill discovery directories for agentName given
// its launch/runtime environment overrides env, read as the agent gets them:
// an explicitly empty selector is empty, not the daemon's own. Returns nil for
// agents without a known file-based skills directory.
func AgentSkillsDirs(agentName string, env map[string]string) []string {
	get := func(key string) string { return lookupChildEnv(env, key) }
	home := get("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	switch agentName {
	case "agy":
		if home == "" {
			return nil
		}
		return []string{filepath.Join(home, ".gemini", "config", "skills")}
	case "claude":
		if dir := get("CLAUDE_CONFIG_DIR"); dir != "" {
			return []string{filepath.Join(dir, "skills")}
		}
		if home == "" {
			return nil
		}
		return []string{filepath.Join(home, ".claude", "skills")}
	case "codex":
		if dir := get("CODEX_HOME"); dir != "" {
			return []string{filepath.Join(dir, "skills")}
		}
		if home == "" {
			return nil
		}
		return []string{filepath.Join(home, ".codex", "skills")}
	case "pi":
		if dir := get("PI_CODING_AGENT_DIR"); dir != "" {
			return []string{filepath.Join(dir, "skills")}
		}
		if home == "" {
			return nil
		}
		return []string{filepath.Join(home, ".pi", "agent", "skills")}
	case "omp":
		if dir := get("PI_CODING_AGENT_DIR"); dir != "" {
			return []string{filepath.Join(dir, "skills")}
		}
		if home == "" {
			return nil
		}
		return []string{filepath.Join(home, ".omp", "agent", "skills")}
	case "omo":
		if dir := get("OMO_CODING_AGENT_DIR"); dir != "" {
			return []string{filepath.Join(dir, "skills")}
		}
		if home == "" {
			return nil
		}
		return []string{filepath.Join(home, ".omo", "agent", "skills")}
	case "opencode":
		if dir := get("XDG_CONFIG_HOME"); dir != "" {
			return []string{filepath.Join(dir, "opencode", "skills")}
		}
		if home == "" {
			return nil
		}
		return []string{filepath.Join(home, ".config", "opencode", "skills")}
	default:
		return nil
	}
}

// EnsureAgentSkills installs or updates Mako's built-in skills in the skill
// directory of agentName (resolved from env). Safe to call repeatedly.
func EnsureAgentSkills(agentName string, env map[string]string) error {
	var firstErr error
	for _, dir := range AgentSkillsDirs(agentName, env) {
		if err := SyncToDir(dir); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// SyncToDir installs or updates every effective built-in skill under skillsRoot
// (<skillsRoot>/<name>/...). Existing files without ManagedMarker are preserved
// untouched so manually placed user overrides are never clobbered.
func SyncToDir(skillsRoot string) error {
	dir, _ := OverridesDir()
	return SyncFromOverridesDir(dir, skillsRoot)
}

// SyncFromOverridesDir is SyncToDir reading overrides from overridesDir.
// It uses the same os.Root confinement, .mako-managed.json hash tracking, and
// `mako skill remove` opt-out registry as SetupExternal/StatusExternal/RemoveExternal
// so background daemon syncs neither clobber locally modified/removed skills
// nor leave untracked files that `mako skill status` would flag as missing a manifest.
func SyncFromOverridesDir(overridesDir, skillsRoot string) error {
	if skillsRoot == "" {
		return nil
	}
	if isSkillRootOptedOut(makoHomeFromOverridesDir(overridesDir), skillsRoot) {
		return nil
	}
	cat := loadBuiltinCatalog()
	for _, entry := range cat.entries {
		skillDir := filepath.Join(skillsRoot, entry.skill.Name)
		desired := effectiveDesiredFiles(entry, overridesDir)
		if err := syncManagedSkillDir(skillDir, desired); err != nil {
			return err
		}
	}
	// Remove superseded managed legacy skill files (e.g. mako-plugin, mako-template)
	// while leaving user-authored copies without ManagedMarker and symlinked dirs untouched.
	for _, legacy := range LegacyBuiltinNames {
		if _, active := cat.byName[legacy]; active {
			continue
		}
		legacyFile := filepath.Join(skillsRoot, legacy, "SKILL.md")
		existing, err := homefs.ReadFile(legacyFile)
		if err != nil || !bytes.Contains(existing, managedMarkerBytes) {
			continue
		}
		if homefs.Remove(legacyFile) == nil {
			removeEmptyDirIfReal(filepath.Dir(legacyFile))
		}
	}
	return nil
}

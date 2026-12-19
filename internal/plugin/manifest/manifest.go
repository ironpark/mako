// Package manifest defines a Mako plugin's plugin.toml schema, strict
// parsing and validation rules, naming and semver helpers, permission checks,
// and public-address filtering. It has no dependency on the plugin runtime
// (Wasm, QuickJS, SQLite, or Git).
package manifest

import (
	"bytes"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/plugin/hostapi"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/uiblock"
)

// APIVersion is the Host API version this build carries out; a manifest's
// api must be it.
const APIVersion = 2

type LegacyAPIError struct{ Got, Want int }

func (e *LegacyAPIError) Error() string {
	return fmt.Sprintf("legacy plugin API %d: this host requires api = %d", e.Got, e.Want)
}

type EventDecl struct {
	ID       string      `toml:"id"`
	Topics   []string    `toml:"topics"`
	Filter   EventFilter `toml:"filter"`
	Wake     bool        `toml:"wake"`
	Optional bool        `toml:"optional"`
}

type EventFilter struct {
	Scopes    []string `toml:"scopes"`
	Nodes     []string `toml:"nodes"`
	Projects  []string `toml:"projects"`
	Sessions  []string `toml:"sessions"`
	PathGlobs []string `toml:"path_globs"`
}

// ExpandTopics resolves exact names and namespace wildcards against the SDK.
func ExpandTopics(pattern string) []string {
	var matches []string
	for topic := range hostapi.Topics {
		if pattern == topic || strings.HasSuffix(pattern, ".*") && strings.HasPrefix(topic, strings.TrimSuffix(pattern, "*")) {
			matches = append(matches, topic)
		}
	}
	slices.Sort(matches)
	return matches
}

// ManifestName is a plugin folder's manifest.
const ManifestName = "plugin.toml"

// MaxManifest bounds a manifest's size, read before it is parsed.
const MaxManifest = 64 << 10

// MaxTitle bounds a manifest or UI tab title in runes.
const MaxTitle = 80

// Manifest is a plugin's plugin.toml, checked.
type Manifest struct {
	ID          string
	Version     string
	Publisher   string
	API         int
	Entry       string   // the entry module, relative to the folder
	Permissions []string // as written, each checked
	Events      []EventDecl
	Blocks      []BlockDecl
	Commands    []CommandDecl
	Tools       []ToolDecl
	Settings    []SettingDecl // in the file's order
}

// ToolDecl is an MCP tool a manifest contributes to running agents.
type ToolDecl struct {
	ID          string
	Description string
	Scope       string
	Params      []ToolParamDecl
}

// ToolParamDecl is one parameter of a contributed MCP tool.
type ToolParamDecl struct {
	Name        string
	Type        string // "string", "number", "boolean"
	Description string
	Required    bool
}

// Block chrome hints declared on [[contributes.block]].
const (
	BlockChromeAuto    = "auto"
	BlockChromeToolbar = "toolbar"
)

var blockChromes = []string{BlockChromeAuto, BlockChromeToolbar}

// BlockDecl is a block a manifest contributes.
type BlockDecl struct {
	ID     string
	Title  string
	Icon   string
	Slots  []string
	Scope  string
	Chrome string
	Hidden bool
	// Aside is the ID of the block shown beside this one while it is open
	// as a sidebar view, in place of what the window's right panel holds.
	Aside string
}

// CommandDecl is a command a manifest contributes. A hidden one, of a
// bundled plugin, is run by the window alone, never listed in its palette.
type CommandDecl struct {
	ID     string
	Title  string
	Hidden bool
}

// SettingDecl is a setting a manifest declares. Default is a string, a
// bool or a float64, as Type takes; nil for none.
type SettingDecl struct {
	Key         string
	Type        string
	Label       string
	Description string
	Options     []string
	Default     any
	Scope       string
}

// The types of setting.
const (
	SettingString  = "string"
	SettingSecret  = "secret"
	SettingBoolean = "boolean"
	SettingNumber  = "number"
	SettingSelect  = "select"
)

var settingTypes = []string{SettingString, SettingSecret, SettingBoolean, SettingNumber, SettingSelect}

// slots are where a manifest may suggest a block goes.
var slots = []string{"left", "right", "top", "bottom", "sidebar", "tab"}

// allowedScopes are the manifest-level scope declarations.
var allowedScopes = []string{
	protocol.ScopeGlobal,
	protocol.ScopeSpace,
	protocol.ScopeProject,
	protocol.ScopeSession,
	protocol.ScopeFolder,
}

// The bounds of what a manifest declares.
const (
	maxPermissions = 16
	maxEvents      = 32
	maxBlocks      = 16
	maxCommands    = 32
	maxTools       = 16
	maxToolParams  = 16
	maxSettings    = 32
	maxOptions     = 32
	maxDescription = 300
)

var (
	// pluginID is a plugin's ID, and a publisher's: lowercase words of
	// letters and digits joined by hyphens, which are its folder's name
	// and part of its blocks' names.
	pluginID = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`)
	// partID is a block's or command's ID within its plugin.
	partID     = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?$`)
	toolID     = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	settingKey = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	semver     = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})(-[0-9A-Za-z.-]{1,32})?$`)
	entryPath  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*(/[A-Za-z0-9_][A-Za-z0-9._-]*)*\.(js|ts|wasm)$`)
	iconNameRe = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
)

var toolParamTypes = []string{"string", "number", "boolean"}

type rawManifest struct {
	ID          string   `toml:"id"`
	Version     string   `toml:"version"`
	Publisher   string   `toml:"publisher"`
	API         int      `toml:"api"`
	Entry       string   `toml:"entry"`
	Permissions []string `toml:"permissions"`
	Contributes struct {
		Events []EventDecl `toml:"events"`
		Block  []struct {
			ID     string   `toml:"id"`
			Title  string   `toml:"title"`
			Icon   string   `toml:"icon"`
			Slots  []string `toml:"slots"`
			Scope  string   `toml:"scope"`
			Chrome string   `toml:"chrome"`
			Hidden bool     `toml:"hidden"`
			Aside  string   `toml:"aside"`
		} `toml:"block"`
		Command []struct {
			ID     string `toml:"id"`
			Title  string `toml:"title"`
			Hidden bool   `toml:"hidden"`
		} `toml:"command"`
		Tool []struct {
			ID          string `toml:"id"`
			Description string `toml:"description"`
			Scope       string `toml:"scope"`
			Params      map[string]struct {
				Type        string `toml:"type"`
				Description string `toml:"description"`
				Required    bool   `toml:"required"`
			} `toml:"params"`
		} `toml:"tool"`
		Settings map[string]struct {
			Type        string   `toml:"type"`
			Label       string   `toml:"label"`
			Description string   `toml:"description"`
			Options     []string `toml:"options"`
			Default     any      `toml:"default"`
			Scope       string   `toml:"scope"`
		} `toml:"settings"`
	} `toml:"contributes"`
}

// ParseManifest reads and checks a manifest strictly: a key it does not
// know, a value of the wrong type, or anything out of its grammar or
// bounds is refused, saying what.
func ParseManifest(data []byte) (*Manifest, error) {
	return parseManifest(data, false)
}

// ParseBundled reads and checks a bundled plugin's manifest strictly, allowing
// bundled-only attributes such as the "mako" publisher, "mako-*" IDs, and
// hidden blocks/commands.
func ParseBundled(data []byte) (*Manifest, error) {
	return parseManifest(data, true)
}

func parseManifest(data []byte, bundled bool) (*Manifest, error) {
	if len(data) > MaxManifest {
		return nil, fmt.Errorf("%s is over %d KiB", ManifestName, MaxManifest>>10)
	}
	var header struct {
		API int `toml:"api"`
	}
	if _, err := toml.Decode(string(data), &header); err == nil && header.API == 1 {
		return nil, &LegacyAPIError{Got: 1, Want: APIVersion}
	}
	var raw rawManifest
	md, err := toml.NewDecoder(bytes.NewReader(data)).Decode(&raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ManifestName, err)
	}
	if extra := md.Undecoded(); len(extra) > 0 {
		keys := make([]string, len(extra))
		for i, k := range extra {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("%s: unknown keys %s", ManifestName, strings.Join(keys, ", "))
	}
	m := &Manifest{ID: raw.ID, Version: raw.Version, Publisher: raw.Publisher, API: raw.API, Entry: raw.Entry}
	switch {
	case !pluginID.MatchString(m.ID):
		return nil, fmt.Errorf("id %q is not lowercase letters, digits and hyphens", m.ID)
	case strings.HasPrefix(m.ID, "mako") && (!bundled || !strings.HasPrefix(m.ID, "mako-")):
		return nil, fmt.Errorf("id %q: IDs starting with mako are mako's own", m.ID)
	case !semver.MatchString(m.Version):
		return nil, fmt.Errorf("version %q is not major.minor.patch", m.Version)
	case !pluginID.MatchString(m.Publisher):
		return nil, fmt.Errorf("publisher %q is not lowercase letters, digits and hyphens", m.Publisher)
	case !bundled && m.Publisher == "mako":
		return nil, fmt.Errorf("publisher %q is mako's own", m.Publisher)
	case m.API != APIVersion:
		return nil, fmt.Errorf("api %d is not supported: this mako carries out api %d", m.API, APIVersion)
	}
	if err := checkEntry(m.Entry); err != nil {
		return nil, err
	}
	if m.Permissions, err = checkPermissions(raw.Permissions); err != nil {
		return nil, err
	}
	if len(raw.Contributes.Events) > maxEvents {
		return nil, fmt.Errorf("more than %d event subscriptions", maxEvents)
	}
	ids := map[string]bool{}
	for _, decl := range raw.Contributes.Events {
		if !partID.MatchString(decl.ID) || ids[decl.ID] {
			return nil, fmt.Errorf("invalid or duplicate event subscription id %q", decl.ID)
		}
		ids[decl.ID] = true
		if len(decl.Topics) == 0 {
			return nil, fmt.Errorf("event subscription %q requires topics", decl.ID)
		}
		for _, pattern := range decl.Topics {
			names := ExpandTopics(pattern)
			if len(names) == 0 {
				return nil, fmt.Errorf("unknown event topic %q", pattern)
			}
			for _, name := range names {
				meta := hostapi.Topics[name]
				if meta.Permission != "none" && !slices.Contains(m.Permissions, meta.Permission) {
					return nil, fmt.Errorf("event %s requires permission %s", name, meta.Permission)
				}
				if decl.Wake && !meta.WakeAllowed {
					return nil, fmt.Errorf("event %s cannot wake a plugin", name)
				}
			}
		}
		for _, glob := range decl.Filter.PathGlobs {
			if _, err := path.Match(glob, ""); err != nil {
				return nil, fmt.Errorf("invalid event path glob %q: %w", glob, err)
			}
		}
		m.Events = append(m.Events, decl)
	}
	if len(raw.Contributes.Block) > maxBlocks {
		return nil, fmt.Errorf("more than %d blocks", maxBlocks)
	}
	for _, b := range raw.Contributes.Block {
		if !partID.MatchString(b.ID) {
			return nil, fmt.Errorf("block id %q is not lowercase letters, digits and hyphens", b.ID)
		}
		if slices.ContainsFunc(m.Blocks, func(o BlockDecl) bool { return o.ID == b.ID }) {
			return nil, fmt.Errorf("block %q twice", b.ID)
		}
		if err := CheckText("block "+b.ID+" title", b.Title, MaxTitle, true); err != nil {
			return nil, err
		}
		if b.Icon != "" && !ValidIconName(b.Icon) {
			return nil, fmt.Errorf("block %s: icon %q is not an icon's name", b.ID, b.Icon)
		}
		for i, s := range b.Slots {
			if !slices.Contains(slots, s) || slices.Index(b.Slots, s) != i {
				return nil, fmt.Errorf("block %s: slot %q is not one of %s, once", b.ID, s, strings.Join(slots, ", "))
			}
		}
		scope, err := NormalizeScope(b.Scope)
		if err != nil {
			return nil, fmt.Errorf("block %s: %w", b.ID, err)
		}
		chrome := b.Chrome
		if chrome == "" {
			chrome = BlockChromeAuto
		}
		if !slices.Contains(blockChromes, chrome) {
			return nil, fmt.Errorf("block %s: chrome %q is not one of %s", b.ID, chrome, strings.Join(blockChromes, ", "))
		}
		if b.Hidden && !bundled {
			return nil, fmt.Errorf("block %s: hidden is only for bundled plugins", b.ID)
		}
		if b.Aside != "" && !slices.Contains(b.Slots, "sidebar") {
			return nil, fmt.Errorf("block %s: aside is for a block of the sidebar slot", b.ID)
		}
		m.Blocks = append(m.Blocks, BlockDecl{ID: b.ID, Title: b.Title, Icon: b.Icon, Slots: b.Slots, Scope: scope, Chrome: chrome, Hidden: b.Hidden, Aside: b.Aside})
	}
	// An aside is a block of the plugin's own, declared before or after the
	// one it stands beside, that the right of the window is a place for.
	for _, b := range m.Blocks {
		if b.Aside == "" {
			continue
		}
		i := slices.IndexFunc(m.Blocks, func(o BlockDecl) bool { return o.ID == b.Aside })
		switch {
		case i < 0 || b.Aside == b.ID:
			return nil, fmt.Errorf("block %s: aside %q is not another block of the plugin", b.ID, b.Aside)
		case !slices.Contains(m.Blocks[i].Slots, "right"):
			return nil, fmt.Errorf("block %s: aside %s does not declare the right slot", b.ID, b.Aside)
		case m.Blocks[i].Scope != b.Scope:
			return nil, fmt.Errorf("block %s: aside %s has another scope", b.ID, b.Aside)
		}
	}
	if len(raw.Contributes.Command) > maxCommands {
		return nil, fmt.Errorf("more than %d commands", maxCommands)
	}
	for _, c := range raw.Contributes.Command {
		if !partID.MatchString(c.ID) {
			return nil, fmt.Errorf("command id %q is not lowercase letters, digits and hyphens", c.ID)
		}
		if slices.ContainsFunc(m.Commands, func(o CommandDecl) bool { return o.ID == c.ID }) {
			return nil, fmt.Errorf("command %q twice", c.ID)
		}
		if err := CheckText("command "+c.ID+" title", c.Title, MaxTitle, true); err != nil {
			return nil, err
		}
		if c.Hidden && !bundled {
			return nil, fmt.Errorf("command %s: hidden is only for bundled plugins", c.ID)
		}
		m.Commands = append(m.Commands, CommandDecl{ID: c.ID, Title: c.Title, Hidden: c.Hidden})
	}
	if len(raw.Contributes.Tool) > maxTools {
		return nil, fmt.Errorf("more than %d tools", maxTools)
	}
	for _, tl := range raw.Contributes.Tool {
		if !toolID.MatchString(tl.ID) {
			return nil, fmt.Errorf("tool id %q is not lowercase letters, digits and underscores", tl.ID)
		}
		if slices.ContainsFunc(m.Tools, func(o ToolDecl) bool { return o.ID == tl.ID }) {
			return nil, fmt.Errorf("tool %q twice", tl.ID)
		}
		if err := CheckText("tool "+tl.ID+" description", tl.Description, maxDescription, true); err != nil {
			return nil, err
		}
		scope, err := NormalizeScope(tl.Scope)
		if err != nil {
			return nil, fmt.Errorf("tool %s: %w", tl.ID, err)
		}
		if scope == protocol.ScopeFolder {
			return nil, fmt.Errorf("tool %s: scope %q is not supported for tools", tl.ID, scope)
		}
		if len(tl.Params) > maxToolParams {
			return nil, fmt.Errorf("tool %s: more than %d params", tl.ID, maxToolParams)
		}
		decl := ToolDecl{ID: tl.ID, Description: tl.Description, Scope: scope}
		paramNames := make([]string, 0, len(tl.Params))
		for k := range tl.Params {
			paramNames = append(paramNames, k)
		}
		slices.Sort(paramNames)
		for _, k := range paramNames {
			rp := tl.Params[k]
			if !settingKey.MatchString(k) {
				return nil, fmt.Errorf("tool %s param %q: names are lowercase letters, digits and underscores", tl.ID, k)
			}
			typ := rp.Type
			if typ == "" {
				typ = "string"
			}
			if !slices.Contains(toolParamTypes, typ) {
				return nil, fmt.Errorf("tool %s param %s: type %q is not string, number or boolean", tl.ID, k, typ)
			}
			if err := CheckText("tool "+tl.ID+" param "+k+" description", rp.Description, maxDescription, false); err != nil {
				return nil, err
			}
			decl.Params = append(decl.Params, ToolParamDecl{Name: k, Type: typ, Description: rp.Description, Required: rp.Required})
		}
		m.Tools = append(m.Tools, decl)
	}
	if len(raw.Contributes.Settings) > maxSettings {
		return nil, fmt.Errorf("more than %d settings", maxSettings)
	}
	// The settings are listed in the file's order, which the decoded map
	// does not keep.
	for _, k := range md.Keys() {
		if len(k) != 3 || k[0] != "contributes" || k[1] != "settings" {
			continue
		}
		r := raw.Contributes.Settings[k[2]]
		scope, err := NormalizeScope(r.Scope)
		if err != nil {
			return nil, fmt.Errorf("setting %s: %w", k[2], err)
		}
		s := SettingDecl{Key: k[2], Type: r.Type, Label: r.Label, Description: r.Description, Options: r.Options, Default: r.Default, Scope: scope}
		if err := checkSetting(&s); err != nil {
			return nil, err
		}
		m.Settings = append(m.Settings, s)
	}
	return m, nil
}

// NormalizeScope checks a manifest's declared scope, normalizing "" to "global".
func NormalizeScope(raw string) (string, error) {
	if raw == "" {
		return protocol.ScopeGlobal, nil
	}
	if !slices.Contains(allowedScopes, raw) {
		return "", fmt.Errorf("scope %q is not one of %s", raw, strings.Join(allowedScopes, ", "))
	}
	return raw, nil
}

// ValidIDFormat says s matches a plugin ID's syntax (including bundled "mako-*" IDs).
func ValidIDFormat(s string) bool { return pluginID.MatchString(s) }

// ValidPartID says s matches a block or command ID's syntax within a plugin.
func ValidPartID(s string) bool { return partID.MatchString(s) }

// ValidEntryPath says s matches the syntax of a plugin module or entry path.
func ValidEntryPath(s string) bool { return entryPath.MatchString(s) }

// ValidIconName says s is a valid icon name.
func ValidIconName(s string) bool { return len(s) <= 48 && iconNameRe.MatchString(s) }

// checkEntry refuses an entry that is not a plain relative path to a .js, .ts,
// or .wasm file below the folder: no "..", no absolute path, no backslashes,
// and no .d.ts declaration files.
func checkEntry(e string) error {
	if len(e) > 128 || !entryPath.MatchString(e) || strings.HasSuffix(e, ".d.ts") || path.Clean(e) != e || strings.Contains(e, "..") {
		return fmt.Errorf("entry %q is not a relative path to a .js, .ts, or .wasm file in the plugin's folder", e)
	}
	return nil
}

func checkSetting(s *SettingDecl) error {
	if !settingKey.MatchString(s.Key) {
		return fmt.Errorf("setting %q: keys are lowercase letters, digits and underscores", s.Key)
	}
	if !slices.Contains(settingTypes, s.Type) {
		return fmt.Errorf("setting %s: type %q is not one of %s", s.Key, s.Type, strings.Join(settingTypes, ", "))
	}
	if s.Label == "" {
		s.Label = s.Key
	}
	if err := CheckText("setting "+s.Key+" label", s.Label, MaxTitle, true); err != nil {
		return err
	}
	if err := CheckText("setting "+s.Key+" description", s.Description, maxDescription, false); err != nil {
		return err
	}
	if (s.Type == SettingSelect) != (len(s.Options) > 0) {
		return fmt.Errorf("setting %s: options are for a select, which has them", s.Key)
	}
	if len(s.Options) > maxOptions {
		return fmt.Errorf("setting %s: more than %d options", s.Key, maxOptions)
	}
	for i, o := range s.Options {
		if err := CheckText("setting "+s.Key+" option", o, MaxTitle, true); err != nil {
			return err
		}
		if slices.Index(s.Options, o) != i {
			return fmt.Errorf("setting %s: option %q twice", s.Key, o)
		}
	}
	if s.Default == nil {
		return nil
	}
	ok := false
	switch v := s.Default.(type) {
	case string:
		ok = s.Type == SettingString || s.Type == SettingSelect && slices.Contains(s.Options, v)
		ok = ok && len(v) <= maxDescription
	case bool:
		ok = s.Type == SettingBoolean
	case int64:
		s.Default, ok = float64(v), s.Type == SettingNumber
	case float64:
		ok = s.Type == SettingNumber
	}
	if !ok {
		return fmt.Errorf("setting %s: default %v is not a %s's value", s.Key, s.Default, s.Type)
	}
	return nil
}

// CheckText refuses text over max runes, empty when required, or holding
// control characters or the marks that reorder text, which could make a
// title read as something else.
func CheckText(what, s string, max int, required bool) error {
	if required && strings.TrimSpace(s) == "" {
		return fmt.Errorf("%s is empty", what)
	}
	if len([]rune(s)) > max {
		return fmt.Errorf("%s is over %d characters", what, max)
	}
	if strings.ContainsFunc(s, uiblock.Spoofing) {
		return fmt.Errorf("%s holds control or reordering characters", what)
	}
	return nil
}

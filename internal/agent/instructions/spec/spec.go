// Package spec provides pure-Go types, constants, filename validation, embedded
// built-ins, frontmatter formatting, static parsing, and static template
// validation for agent system/developer instructions (~/.mako/instructions/*.md).
//
// This package intentionally has zero QuickJS (qngg) or WebAssembly
// dependencies so lightweight clients and GUI packages can inspect, validate,
// and format instruction files without pulling in a JS runtime. Full QuickJS
// syntax validation and dynamic template evaluation live in the parent package
// internal/agent/instructions.
package spec

import (
	"bytes"
	"cmp"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	mpspec "github.com/ironpark/mako/internal/agent/metaprompt/spec"
)

const (
	// MaxFileBytes is the maximum allowed raw size of a single instruction file (32 KiB).
	MaxFileBytes = 32 << 10

	// MaxComposedBytes is the maximum total byte size of composed instructions (64 KiB).
	MaxComposedBytes = 64 << 10

	// MaxUseDepth bounds nested {@use} partial expansions.
	MaxUseDepth = 8

	// MaxUseCalls bounds total {@use} expansions within a single top-level file
	// render to guard against exponential expansion graphs.
	MaxUseCalls = 64

	// DefaultEvalTimeout is the maximum CPU/wall time for evaluating a single
	// non-plain instruction template in QuickJS.
	DefaultEvalTimeout = 100 * time.Millisecond

	// DefaultEvalMemory is the QuickJS heap cap (8 MiB) for pure template evaluation.
	DefaultEvalMemory = 8 << 20

	// DefaultEvalStack is the QuickJS stack cap (512 KiB) for pure template evaluation.
	DefaultEvalStack = 512 << 10

	// TokenWarningThreshold is the advisory context size threshold surfaced in UI previews.
	TokenWarningThreshold = 2000

	// BuiltinChatTex is the filename of the built-in Chat TeX math instruction (#340).
	BuiltinChatTex = "chat-tex.md"
)

// ErrComposedSizeLimit is reported in ComposeResult.Errors when composed output
// reaches MaxComposedBytes and is truncated.
var ErrComposedSizeLimit = errors.New("composed instructions exceeded 64 KiB limit and were truncated")

// ContextVarNames lists every read-only context variable exposed to instruction
// templates, in display order.
var ContextVarNames = []string{
	"agent",
	"profile",
	"target",
	"mode",
	"project",
	"project_path",
	"space",
	"node",
	"os",
	"arch",
	"date",
	"mcp_enabled",
	"mcp_mode",
	"delivery",
}

// IsContextVar reports whether name is one of the read-only template context variables.
func IsContextVar(name string) bool {
	return slices.Contains(ContextVarNames, name)
}

// Context provides the read-only session variables available when rendering
// instruction templates.
type Context struct {
	Agent       string // e.g. "claude", "codex", "agy", "pi"
	Profile     string // profile name, or "" for default agent
	Target      string // "agent" or "agent:profile" (auto-derived if empty)
	Mode        string // "main" or "subagent"
	Project     string // project/folder display name
	ProjectPath string // working directory absolute path
	Space       string // current Mako Space name, or ""
	Node        string // node display name
	OS          string // runtime OS ("darwin", "linux", "windows")
	Arch        string // CPU architecture ("arm64", "amd64")
	Date        string // session start date ("YYYY-MM-DD")
	MCPEnabled  bool   // whether Mako tools (MCP) are enabled
	MCPMode     string // "tools", "hybrid", "code", or ""
	Delivery    string // "system", "hook", or "mcp"
}

func (c Context) resolvedTarget() string {
	if c.Target != "" {
		return c.Target
	}
	if c.Agent == "" {
		return ""
	}
	if c.Profile != "" {
		return c.Agent + ":" + c.Profile
	}
	return c.Agent
}

// ToJSMap returns the read-only template context variables as a JS-ready map.
func (c Context) ToJSMap() map[string]any {
	return map[string]any{
		"agent":        c.Agent,
		"profile":      c.Profile,
		"target":       c.resolvedTarget(),
		"mode":         c.Mode,
		"project":      c.Project,
		"project_path": c.ProjectPath,
		"space":        c.Space,
		"node":         c.Node,
		"os":           c.OS,
		"arch":         c.Arch,
		"date":         c.Date,
		"mcp_enabled":  c.MCPEnabled,
		"mcp_mode":     c.MCPMode,
		"delivery":     c.Delivery,
	}
}

// StringVar returns the string representation of a named context variable.
func (c Context) StringVar(name string) string {
	switch name {
	case "agent":
		return c.Agent
	case "profile":
		return c.Profile
	case "target":
		return c.resolvedTarget()
	case "mode":
		return c.Mode
	case "project":
		return c.Project
	case "project_path":
		return c.ProjectPath
	case "space":
		return c.Space
	case "node":
		return c.Node
	case "os":
		return c.OS
	case "arch":
		return c.Arch
	case "date":
		return c.Date
	case "mcp_enabled":
		if c.MCPEnabled {
			return "true"
		}
		return "false"
	case "mcp_mode":
		return c.MCPMode
	case "delivery":
		return c.Delivery
	default:
		return ""
	}
}

// Instruction represents a parsed built-in or user instruction file.
type Instruction struct {
	Filename   string `yaml:"-"` // base filename, e.g. "chat-tex.md" or "_common.md"
	Path       string `yaml:"-"` // on-disk file path; "" for un-overridden built-in
	Builtin    bool   `yaml:"-"` // true when Filename corresponds to an embedded built-in
	Overridden bool   `yaml:"-"` // true when Builtin && overridden by a user file
	Partial    bool   `yaml:"-"` // true when Filename starts with "_" ({@use}-only)
	Raw        []byte `yaml:"-"` // original file bytes

	Name          string   `yaml:"name,omitempty"`
	Description   string   `yaml:"description,omitempty"`
	Enabled       bool     `yaml:"enabled"`
	Order         int      `yaml:"order,omitempty"`
	Agents        []string `yaml:"agents,omitempty,flow"`
	ExcludeAgents []string `yaml:"exclude_agents,omitempty,flow"`

	Body string `yaml:"-"`

	nodes    []*mpspec.Node
	compiled *CompiledProgram
}

// Nodes returns the parsed body AST nodes cached during ParseStatic, or nil if
// inst was constructed directly without ParseStatic.
func (inst *Instruction) Nodes() []*mpspec.Node {
	if inst == nil {
		return nil
	}
	return inst.nodes
}

// Compiled returns the compiled JS program cached during ParseStatic, or nil if
// inst was constructed directly without ParseStatic.
func (inst *Instruction) Compiled() *CompiledProgram {
	if inst == nil {
		return nil
	}
	return inst.compiled
}

// Clone returns a shallow copy of inst with cloned slices so callers can safely
// inspect or modify metadata without mutating cached built-ins.
func (inst *Instruction) Clone() *Instruction {
	if inst == nil {
		return nil
	}
	cp := *inst
	cp.Raw = slices.Clone(inst.Raw)
	cp.Agents = slices.Clone(inst.Agents)
	cp.ExcludeAgents = slices.Clone(inst.ExcludeAgents)
	return &cp
}

// DisplayName returns inst.Name if set, otherwise the filename stem.
func (inst *Instruction) DisplayName() string {
	if inst == nil {
		return ""
	}
	if s := strings.TrimSpace(inst.Name); s != "" {
		return s
	}
	return Stem(inst.Filename)
}

// IsPlain reports whether inst can be rendered in pure Go without QuickJS
// (text, {#raw}, and simple {{context_var}} placeholders, optionally with
// plain {@use} includes).
func (inst *Instruction) IsPlain() bool {
	if inst == nil {
		return true
	}
	if inst.nodes != nil {
		return IsPlainNodes(inst.nodes)
	}
	nodes, err := mpspec.ParseBodyWith(inst.Body, ValidName)
	return err == nil && IsPlainNodes(nodes)
}

// Matches reports whether inst applies to the given agent and profile.
// Empty Agents matches every agent; ExcludeAgents always overrides inclusion.
func (inst *Instruction) Matches(agentName, profile string) bool {
	if inst == nil {
		return false
	}
	for _, target := range inst.ExcludeAgents {
		if matchTarget(target, agentName, profile) {
			return false
		}
	}
	if len(inst.Agents) == 0 {
		return true
	}
	for _, target := range inst.Agents {
		if matchTarget(target, agentName, profile) {
			return true
		}
	}
	return false
}

func matchTarget(target, agentName, profile string) bool {
	tAgent, tProfile := agentspec.SplitTarget(target)
	return tAgent == agentName && (tProfile == "" || tProfile == profile)
}

// Broken describes an instruction file that failed to read, parse, or validate.
type Broken struct {
	Filename string
	Path     string
	Err      error
}

// FileError associates a render or composition error with an instruction file.
type FileError struct {
	Filename string
	Err      error
}

// Section describes one rendered instruction included in ComposeResult.
type Section struct {
	Filename        string
	Name            string
	Builtin         bool
	Overridden      bool
	Order           int
	Text            string
	Bytes           int
	EstimatedTokens int
	Truncated       bool
}

// ComposeResult is the output of Compose / ComposeWithContext.
type ComposeResult struct {
	Text            string
	Sections        []Section
	Errors          []FileError
	EstimatedTokens int
	Bytes           int
	Truncated       bool
}

// ValidName reports whether stem is a valid instruction name (without ".md"):
// lowercase ASCII letter/digit (optionally prefixed with "_" for {@use}-only
// partials), followed by lowercase ASCII letters, digits, '.', '_', or '-',
// with total length 1..64 (2..64 when prefixed with "_").
func ValidName(stem string) bool {
	if len(stem) == 0 || len(stem) > 64 {
		return false
	}
	start := 0
	if stem[0] == '_' {
		if len(stem) < 2 {
			return false
		}
		start = 1
	}
	c0 := stem[start]
	if !((c0 >= 'a' && c0 <= 'z') || (c0 >= '0' && c0 <= '9')) {
		return false
	}
	for i := start + 1; i < len(stem); i++ {
		c := stem[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// ValidFilename reports whether name is a safe base Markdown instruction
// filename matching ValidName(stem) + ".md" with no path separators.
func ValidFilename(name string) bool {
	if !strings.HasSuffix(name, ".md") || strings.ContainsAny(name, `/\`) {
		return false
	}
	if filepath.Base(name) != name {
		return false
	}
	return ValidName(strings.TrimSuffix(name, ".md"))
}

// IsPartialName reports whether stem is a valid {@use}-only partial name
// (starting with "_").
func IsPartialName(stem string) bool {
	return ValidName(stem) && strings.HasPrefix(stem, "_")
}

// IsPartialFilename reports whether name is a valid {@use}-only partial
// filename (starting with "_").
func IsPartialFilename(name string) bool {
	return ValidFilename(name) && strings.HasPrefix(name, "_")
}

// Stem returns filename without its trailing ".md" suffix.
func Stem(filename string) string {
	return strings.TrimSuffix(filename, ".md")
}

// Filename returns name with a ".md" suffix if not already present.
func Filename(name string) string {
	if strings.HasSuffix(name, ".md") {
		return name
	}
	return name + ".md"
}

// Format serializes inst back into YAML frontmatter + Markdown body so Parse
// reads it back losslessly.
func Format(inst *Instruction) []byte {
	type frontMatter struct {
		Name          string   `yaml:"name,omitempty"`
		Description   string   `yaml:"description,omitempty"`
		Enabled       bool     `yaml:"enabled"`
		Order         int      `yaml:"order,omitempty"`
		Agents        []string `yaml:"agents,omitempty,flow"`
		ExcludeAgents []string `yaml:"exclude_agents,omitempty,flow"`
	}
	fm := frontMatter{
		Name:          inst.Name,
		Description:   inst.Description,
		Enabled:       inst.Enabled,
		Order:         inst.Order,
		Agents:        slices.Clone(inst.Agents),
		ExcludeAgents: slices.Clone(inst.ExcludeAgents),
	}
	var buf bytes.Buffer
	buf.WriteString("---\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	_ = enc.Encode(&fm)
	_ = enc.Close()
	buf.WriteString("---\n")
	body := strings.ReplaceAll(inst.Body, "\r\n", "\n")
	if body != "" {
		buf.WriteString(strings.TrimRight(body, "\n"))
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

// WithDraft returns a new slice with draft replacing any existing instruction
// sharing draft.Filename (or appended if new), preserving built-in override
// metadata for previewing unsaved edits.
func WithDraft(files []*Instruction, draft *Instruction) []*Instruction {
	out := make([]*Instruction, 0, len(files)+1)
	if draft == nil {
		for _, f := range files {
			if f != nil {
				out = append(out, f)
			}
		}
		return out
	}
	d := draft.Clone()
	if IsBuiltin(d.Filename) {
		d.Builtin = true
		d.Overridden = true
	}
	replaced := false
	for _, f := range files {
		if f == nil {
			continue
		}
		if f.Filename == d.Filename {
			out = append(out, d)
			replaced = true
			continue
		}
		out = append(out, f)
	}
	if !replaced {
		out = append(out, d)
	}
	return out
}

// EstimateTokens estimates token count for text using a fast, deterministic
// heuristic (~4 ASCII bytes per token, ~1 token per non-ASCII rune so
// Korean/CJK text is not underestimated).
func EstimateTokens(s string) int {
	if s == "" {
		return 0
	}
	asciiBytes := 0
	nonASCII := 0
	for _, r := range s {
		if r < utf8.RuneSelf {
			asciiBytes++
		} else {
			nonASCII++
		}
	}
	return (asciiBytes+3)/4 + nonASCII
}

// SortInstructions sorts list in deterministic (Order, Filename) order.
func SortInstructions(list []*Instruction) {
	slices.SortFunc(list, func(a, b *Instruction) int {
		if c := cmp.Compare(a.Order, b.Order); c != 0 {
			return c
		}
		return cmp.Compare(a.Filename, b.Filename)
	})
}

// Package instructions parses, validates, loads, renders, and composes agent
// system/developer instructions from embedded built-ins and user Markdown
// templates (~/.mako/instructions/*.md).
//
// Templates reuse the Meta Prompts v2 Svelte-style syntax ({{expr}}, {#if},
// {#match}, {#each}, {@const}, {#snippet}/{@render}, {#raw}, {@use}) in a
// strictly pure, side-effect-free mode with no host I/O APIs.
//
// Pure-Go types, constants, embedded built-ins, formatting, and static
// validation live in subpackage spec (zero QuickJS dependency).
package instructions

import (
	"sync"

	instspec "github.com/ironpark/mako/internal/agent/instructions/spec"
)

const (
	// MaxFileBytes is the maximum allowed raw size of a single instruction file (32 KiB).
	MaxFileBytes = instspec.MaxFileBytes

	// MaxComposedBytes is the maximum total byte size of composed instructions (64 KiB).
	MaxComposedBytes = instspec.MaxComposedBytes

	// MaxUseDepth bounds nested {@use} partial expansions.
	MaxUseDepth = instspec.MaxUseDepth

	// MaxUseCalls bounds total {@use} expansions within a single top-level file
	// render to guard against exponential expansion graphs.
	MaxUseCalls = instspec.MaxUseCalls

	// DefaultEvalTimeout is the maximum CPU/wall time for evaluating a single
	// non-plain instruction template in QuickJS.
	DefaultEvalTimeout = instspec.DefaultEvalTimeout

	// DefaultEvalMemory is the QuickJS heap cap (8 MiB) for pure template evaluation.
	DefaultEvalMemory = instspec.DefaultEvalMemory

	// DefaultEvalStack is the QuickJS stack cap (512 KiB) for pure template evaluation.
	DefaultEvalStack = instspec.DefaultEvalStack

	// TokenWarningThreshold is the advisory context size threshold surfaced in UI previews.
	TokenWarningThreshold = instspec.TokenWarningThreshold

	// BuiltinChatTex is the filename of the built-in Chat TeX math instruction (#340).
	BuiltinChatTex = instspec.BuiltinChatTex
)

// ErrComposedSizeLimit is reported in ComposeResult.Errors when composed output
// reaches MaxComposedBytes and is truncated.
var ErrComposedSizeLimit = instspec.ErrComposedSizeLimit

// ContextVarNames lists every read-only context variable exposed to instruction
// templates, in display order.
var ContextVarNames = instspec.ContextVarNames

// Context provides the read-only session variables available when rendering
// instruction templates.
type Context = instspec.Context

// Instruction represents a parsed built-in or user instruction file.
type Instruction = instspec.Instruction

// Broken describes an instruction file that failed to read, parse, or validate.
type Broken = instspec.Broken

// FileError associates a render or composition error with an instruction file.
type FileError = instspec.FileError

// Section describes one rendered instruction included in ComposeResult.
type Section = instspec.Section

// ComposeResult is the output of Compose / ComposeWithContext.
type ComposeResult = instspec.ComposeResult

func IsContextVar(name string) bool      { return instspec.IsContextVar(name) }
func ValidName(stem string) bool         { return instspec.ValidName(stem) }
func ValidFilename(name string) bool     { return instspec.ValidFilename(name) }
func IsPartialName(stem string) bool     { return instspec.IsPartialName(stem) }
func IsPartialFilename(name string) bool { return instspec.IsPartialFilename(name) }
func Stem(filename string) string        { return instspec.Stem(filename) }
func Filename(name string) string        { return instspec.Filename(name) }
func Format(inst *Instruction) []byte    { return instspec.Format(inst) }
func WithDraft(files []*Instruction, draft *Instruction) []*Instruction {
	return instspec.WithDraft(files, draft)
}
func EstimateTokens(s string) int          { return instspec.EstimateTokens(s) }
func IsBuiltin(filename string) bool       { return instspec.IsBuiltin(filename) }
func BuiltinFilenames() []string           { return instspec.BuiltinFilenames() }
func BuiltinSource(filename string) []byte { return instspec.BuiltinSource(filename) }
func Builtins() []*Instruction             { return instspec.Builtins() }
func Builtin(filename string) *Instruction { return instspec.Builtin(filename) }
func FormatSwitch(enabled bool) []byte     { return instspec.FormatSwitch(enabled) }
func ParseStatic(filename string, content []byte) (*Instruction, error) {
	return instspec.ParseStatic(filename, content)
}
func LoadDirStatic(dir string) ([]*Instruction, []Broken) { return instspec.LoadDirStatic(dir) }
func LoadAllStatic(dir string) ([]*Instruction, []Broken) { return instspec.LoadAllStatic(dir) }

var (
	cacheDirMu sync.RWMutex
	jsCacheDir string
)

// SetCacheDir configures the shared on-disk cache directory for the compiled
// QuickJS WebAssembly module used when evaluating non-plain instruction templates.
func SetCacheDir(dir string) {
	cacheDirMu.Lock()
	jsCacheDir = dir
	cacheDirMu.Unlock()
}

func getCacheDir() string {
	cacheDirMu.RLock()
	dir := jsCacheDir
	cacheDirMu.RUnlock()
	return dir
}

package shaderfx

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/ironpark/ggfx"
)

// CustomPrefix prefixes custom WGSL shader IDs loaded from ~/.mako/shaders/.
const CustomPrefix = "file:"

// Entry summarizes an available shader (built-in preset or user WGSL file) for the UI.
type Entry struct {
	ID          string
	Name        string
	Description string
	Category    string
	Path        string // non-empty for custom files
	Custom      bool
	DefaultAnim bool
	Meta        Metadata
	CompileErr  string
}

type uniformMask uint32

const (
	// Mako prelude uniforms
	uRect uniformMask = 1 << iota
	uParams
	uFlags
	uCursor
	uPrevCursor
	uCursorColor
	uPrevCursorColor
	uAccentColor
	// Tron compatibility prelude uniforms
	uTronMakoRect
	uTronMakoCtrl
	uTronResolution
	uTronTime
	uTronFrame
	uTronCursor
	uTronCellSize
	uTronFocused
	uTronBackground
	uTronPrevCursor
	uTronCursorChangeTime
)

type compiledShader struct {
	shader *ggfx.Shader
	meta   Metadata
	mask   uniformMask
	err    string
}

// Catalog manages built-in and custom user WGSL shaders, compiling them lazily
// and disposing replaced GPU shaders on reload.
type Catalog struct {
	mu       sync.RWMutex
	dirFn    func() (string, error)
	builtins map[string]*compiledShader
	custom   map[string]Entry
	compiled map[string]*compiledShader
	version  int
}

// NewCatalog creates a Catalog that loads custom *.wgsl files from dirFn().
func NewCatalog(dirFn func() (string, error)) *Catalog {
	return &Catalog{
		dirFn:    dirFn,
		builtins: map[string]*compiledShader{},
		custom:   map[string]Entry{},
		compiled: map[string]*compiledShader{},
	}
}

// Reload scans the custom shaders directory, compiles every *.wgsl file so
// syntax/validation errors surface immediately in Settings, and disposes stale
// GPU shader programs.
func (c *Catalog) Reload() []Entry {
	var dir string
	if c.dirFn != nil {
		dir, _ = c.dirFn()
	}
	nextEntries := map[string]Entry{}
	nextCompiled := map[string]*compiledShader{}
	if dir != "" {
		paths, _ := filepath.Glob(filepath.Join(dir, "*.wgsl"))
		slices.Sort(paths)
		for _, path := range paths {
			base := filepath.Base(path)
			id := CustomPrefix + base
			raw, err := os.ReadFile(path)
			if err != nil {
				nextEntries[id] = Entry{
					ID:         id,
					Name:       strings.TrimSuffix(base, ".wgsl"),
					Path:       path,
					Custom:     true,
					CompileErr: err.Error(),
				}
				continue
			}
			src := string(raw)
			meta := ParseMetadata(src)
			name := meta.Name
			if name == "" {
				name = strings.TrimSuffix(base, ".wgsl")
			}
			cs := compileWGSL(src, meta)
			nextCompiled[id] = cs
			nextEntries[id] = Entry{
				ID:          id,
				Name:        name,
				Description: meta.Description,
				Path:        path,
				Custom:      true,
				DefaultAnim: meta.Animated || meta.UsesCursor,
				Meta:        meta,
				CompileErr:  cs.err,
			}
		}
	}

	c.mu.Lock()
	old := c.compiled
	c.custom = nextEntries
	c.compiled = nextCompiled
	c.version++
	c.mu.Unlock()

	for _, cs := range old {
		if cs != nil && cs.shader != nil {
			cs.shader.Dispose()
		}
	}
	return c.Entries()
}

// Version increments on every Reload.
func (c *Catalog) Version() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.version
}

// Entries returns all built-in presets followed by sorted custom user shaders.
func (c *Catalog) Entries() []Entry {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]Entry, 0, len(builtinPresets)+len(c.custom))
	for _, p := range builtinPresets {
		meta := ParseMetadata(p.Source)
		out = append(out, Entry{
			ID:          p.ID,
			Name:        p.Name,
			Description: p.Description,
			Category:    p.Category,
			DefaultAnim: p.DefaultAnim,
			Meta:        meta,
		})
	}
	customKeys := make([]string, 0, len(c.custom))
	for k := range c.custom {
		customKeys = append(customKeys, k)
	}
	slices.Sort(customKeys)
	for _, k := range customKeys {
		out = append(out, c.custom[k])
	}
	return out
}

// EntryByID looks up metadata for a built-in or custom shader ID.
func (c *Catalog) EntryByID(id string) (Entry, bool) {
	if p, ok := PresetByID(id); ok {
		return Entry{
			ID:          p.ID,
			Name:        p.Name,
			Description: p.Description,
			Category:    p.Category,
			DefaultAnim: p.DefaultAnim,
			Meta:        ParseMetadata(p.Source),
		}, true
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.custom[id]
	return e, ok
}

// resolve returns the compiled shader for id (compiling built-ins on first use).
func (c *Catalog) resolve(id string) *compiledShader {
	if id == "" {
		return nil
	}
	c.mu.RLock()
	if strings.HasPrefix(id, CustomPrefix) {
		cs := c.compiled[id]
		c.mu.RUnlock()
		return cs
	}
	if cs, ok := c.builtins[id]; ok {
		c.mu.RUnlock()
		return cs
	}
	c.mu.RUnlock()

	p, ok := PresetByID(id)
	if !ok {
		return nil
	}
	cs := compileWGSL(p.Source, ParseMetadata(p.Source))
	c.mu.Lock()
	if existing, ok := c.builtins[id]; ok {
		c.mu.Unlock()
		if cs.shader != nil {
			cs.shader.Dispose()
		}
		return existing
	}
	c.builtins[id] = cs
	c.mu.Unlock()
	return cs
}

// SaveCustom writes source to <shadersDir>/<filename> (ensuring .wgsl suffix)
// and reloads the catalog, returning the new shader ID.
func (c *Catalog) SaveCustom(filename, source string) (string, string, error) {
	if c.dirFn == nil {
		return "", "", fmt.Errorf("shader directory unavailable")
	}
	dir, err := c.dirFn()
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	base := sanitizeShaderFilename(filename)
	path := filepath.Join(dir, base)
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		return "", "", err
	}
	c.Reload()
	return CustomPrefix + base, path, nil
}

// NextAvailableFilename returns a non-colliding .wgsl filename in shadersDir
// derived from stem (for example "custom.wgsl", "custom-2.wgsl").
func (c *Catalog) NextAvailableFilename(stem string) string {
	stem = strings.TrimSuffix(sanitizeShaderFilename(stem), ".wgsl")
	var dir string
	if c.dirFn != nil {
		dir, _ = c.dirFn()
	}
	if dir == "" {
		return stem + ".wgsl"
	}
	candidate := stem + ".wgsl"
	if _, err := os.Stat(filepath.Join(dir, candidate)); os.IsNotExist(err) {
		return candidate
	}
	for i := 2; i < 1000; i++ {
		candidate = fmt.Sprintf("%s-%d.wgsl", stem, i)
		if _, err := os.Stat(filepath.Join(dir, candidate)); os.IsNotExist(err) {
			return candidate
		}
	}
	return stem + ".wgsl"
}

func sanitizeShaderFilename(name string) string {
	name = strings.TrimSpace(filepath.Base(name))
	name = strings.TrimPrefix(name, CustomPrefix)
	name = strings.TrimSuffix(name, ".wgsl")
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune('-')
		}
	}
	if b.Len() == 0 {
		b.WriteString("custom")
	}
	return b.String() + ".wgsl"
}

// CompileWGSL validates and compiles a WGSL shader source (prepending the Mako
// or tron-terminal compatibility prelude unless the source declares its own
// @group(1) uniform block).
func CompileWGSL(src string) (*ggfx.Shader, Metadata, error) {
	meta := ParseMetadata(src)
	cs := compileWGSL(src, meta)
	if cs.err != "" {
		return nil, meta, fmt.Errorf("%s", cs.err)
	}
	return cs.shader, meta, nil
}

func compileWGSL(src string, meta Metadata) *compiledShader {
	wrapped := WrapSource(src)
	s, err := ggfx.NewShader([]byte(wrapped))
	if err != nil {
		return &compiledShader{meta: meta, err: err.Error()}
	}
	mask := uniformMask(0)
	if !meta.RawUniforms {
		if meta.TronCompat {
			mask = probeTronUniformMask(s)
		} else {
			mask = probeMakoUniformMask(s)
		}
	}
	return &compiledShader{shader: s, meta: meta, mask: mask}
}

func probeMakoUniformMask(s *ggfx.Shader) uniformMask {
	u := s.NewUniforms()
	var mask uniformMask
	probeVec4 := func(name string, bit uniformMask) {
		defer func() { _ = recover() }()
		u.SetSlice(name, []float32{0, 0, 0, 0})
		mask |= bit
	}
	probeVec4("rect", uRect)
	probeVec4("params", uParams)
	probeVec4("flags", uFlags)
	probeVec4("cursor", uCursor)
	probeVec4("prev_cursor", uPrevCursor)
	probeVec4("cursor_color", uCursorColor)
	probeVec4("prev_cursor_color", uPrevCursorColor)
	probeVec4("accent_color", uAccentColor)
	return mask
}

func probeTronUniformMask(s *ggfx.Shader) uniformMask {
	u := s.NewUniforms()
	var mask uniformMask
	probeVec4 := func(name string, bit uniformMask) {
		defer func() { _ = recover() }()
		u.SetSlice(name, []float32{0, 0, 0, 0})
		mask |= bit
	}
	probeVec2 := func(name string, bit uniformMask) {
		defer func() { _ = recover() }()
		u.SetSlice(name, []float32{0, 0})
		mask |= bit
	}
	probeFloat := func(name string, bit uniformMask) {
		defer func() { _ = recover() }()
		u.Set(name, float32(0))
		mask |= bit
	}
	probeUint := func(name string, bit uniformMask) {
		defer func() { _ = recover() }()
		u.Set(name, uint32(0))
		mask |= bit
	}
	probeVec4("mako_rect", uTronMakoRect)
	probeVec4("mako_ctrl", uTronMakoCtrl)
	probeVec2("resolution", uTronResolution)
	probeFloat("time", uTronTime)
	probeUint("frame", uTronFrame)
	probeVec4("cursor", uTronCursor)
	probeVec2("cell_size", uTronCellSize)
	probeFloat("focused", uTronFocused)
	probeVec4("background", uTronBackground)
	probeVec4("previous_cursor", uTronPrevCursor)
	probeFloat("cursor_change_time", uTronCursorChangeTime)
	return mask
}

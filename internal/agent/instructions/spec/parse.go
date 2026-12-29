package spec

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	mpspec "github.com/ironpark/mako/internal/agent/metaprompt/spec"
)

type rawFrontMatter struct {
	Name          string   `yaml:"name"`
	Description   string   `yaml:"description"`
	Enabled       *bool    `yaml:"enabled"`
	Order         int      `yaml:"order"`
	Agents        []string `yaml:"agents"`
	ExcludeAgents []string `yaml:"exclude_agents"`
}

// ParseStatic parses and statically validates an instruction file in pure Go
// without instantiating a QuickJS runtime. It checks filename rules, MaxFileBytes,
// YAML frontmatter, template tag structure, pure/side-effect-free constraints,
// lexical scopes, and match exhaustiveness.
//
// A file for a built-in that says nothing but whether it is enabled is that
// built-in switched on or off, with the text this version of Mako ships.
func ParseStatic(filename string, content []byte) (*Instruction, error) {
	inst, onlySwitch, err := parseFile(filename, content)
	if err != nil || !onlySwitch {
		return inst, err
	}
	b := Builtin(filename)
	if b == nil {
		return inst, nil
	}
	b.Enabled, b.Raw = inst.Enabled, inst.Raw
	return b, nil
}

// parseFile is ParseStatic for the file alone. onlySwitch reports whether the
// file sets enabled and nothing else.
func parseFile(filename string, content []byte) (_ *Instruction, onlySwitch bool, _ error) {
	if !ValidFilename(filename) {
		return nil, false, fmt.Errorf("invalid instruction filename %q", filename)
	}
	if len(content) > MaxFileBytes {
		return nil, false, fmt.Errorf("instruction %q exceeds maximum size (%d > %d bytes)", filename, len(content), MaxFileBytes)
	}
	if !utf8.Valid(content) {
		return nil, false, fmt.Errorf("instruction %q is not valid UTF-8", filename)
	}
	front, body, err := splitFrontMatter(content)
	if err != nil {
		return nil, false, err
	}
	var raw rawFrontMatter
	if len(front) > 0 {
		dec := yaml.NewDecoder(bytes.NewReader(front))
		dec.KnownFields(true)
		if err := dec.Decode(&raw); err != nil && !errors.Is(err, io.EOF) {
			return nil, false, fmt.Errorf("front matter: %w", err)
		}
	}

	agents, err := normalizeTargets("agents", raw.Agents)
	if err != nil {
		return nil, false, err
	}
	excludeAgents, err := normalizeTargets("exclude_agents", raw.ExcludeAgents)
	if err != nil {
		return nil, false, err
	}

	enabled := true
	if raw.Enabled != nil {
		enabled = *raw.Enabled
	}

	nodes, err := mpspec.ParseBodyWith(body, ValidName)
	if err != nil {
		return nil, false, err
	}
	if nodes == nil {
		nodes = []*mpspec.Node{}
	}

	inst := &Instruction{
		Filename:      filename,
		Builtin:       IsBuiltin(filename),
		Partial:       IsPartialFilename(filename),
		Raw:           slices.Clone(content),
		Name:          strings.TrimSpace(raw.Name),
		Description:   strings.TrimSpace(raw.Description),
		Enabled:       enabled,
		Order:         raw.Order,
		Agents:        agents,
		ExcludeAgents: excludeAgents,
		Body:          body,
		nodes:         nodes,
	}

	comp, err := CompilePure(nodes, inst.Partial, nil)
	if err != nil {
		return nil, false, err
	}
	inst.compiled = comp
	onlySwitch = raw.Enabled != nil && strings.TrimSpace(body) == "" &&
		inst.Name == "" && inst.Description == "" && inst.Order == 0 &&
		len(agents) == 0 && len(excludeAgents) == 0
	return inst, onlySwitch, nil
}

// LoadDirWith reads and validates every *.md file directly inside dir using
// parseFn. Missing directories return (nil, nil). Broken files are reported
// cleanly in broken without aborting the load of remaining files.
func LoadDirWith(dir string, parseFn func(filename string, content []byte) (*Instruction, error)) ([]*Instruction, []Broken) {
	if dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, []Broken{{Path: dir, Err: err}}
	}
	var out []*Instruction
	var broken []Broken
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".md") {
			continue
		}
		path := filepath.Join(dir, name)
		if entry.IsDir() {
			continue
		}
		if !ValidFilename(name) {
			broken = append(broken, Broken{
				Filename: name,
				Path:     path,
				Err:      fmt.Errorf("invalid instruction filename %q", name),
			})
			continue
		}
		data, err := ReadBoundedFile(path, MaxFileBytes)
		if err != nil {
			broken = append(broken, Broken{Filename: name, Path: path, Err: err})
			continue
		}
		inst, err := parseFn(name, data)
		if err != nil {
			broken = append(broken, Broken{Filename: name, Path: path, Err: err})
			continue
		}
		inst.Path = path
		if IsBuiltin(name) {
			inst.Builtin = true
			inst.Overridden = true
		}
		out = append(out, inst)
	}
	SortInstructions(out)
	return out, broken
}

// LoadAllWith merges embedded built-in instructions with user files from dir
// parsed via parseFn. A user file sharing a built-in's filename overrides the
// built-in. Broken files are reported without failing the load.
func LoadAllWith(dir string, parseFn func(filename string, content []byte) (*Instruction, error)) ([]*Instruction, []Broken) {
	out, broken := LoadDirWith(dir, parseFn)
	for _, b := range Builtins() {
		taken := slices.ContainsFunc(out, func(inst *Instruction) bool {
			return inst.Filename == b.Filename
		}) || slices.ContainsFunc(broken, func(br Broken) bool {
			return br.Filename == b.Filename
		})
		if !taken {
			out = append(out, b)
		}
	}
	SortInstructions(out)
	return out, broken
}

// LoadDirStatic reads and statically validates every *.md file directly inside
// dir in pure Go without instantiating QuickJS.
func LoadDirStatic(dir string) ([]*Instruction, []Broken) {
	return LoadDirWith(dir, ParseStatic)
}

// LoadAllStatic merges embedded built-in instructions with user files from dir
// using pure-Go static validation (no QuickJS).
func LoadAllStatic(dir string) ([]*Instruction, []Broken) {
	return LoadAllWith(dir, ParseStatic)
}

// ReadBoundedFile reads a regular file (following symlinks to regular files)
// up to maxBytes, rejecting directories, FIFOs, devices, and oversized files.
func ReadBoundedFile(path string, maxBytes int) ([]byte, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	preInfo := linfo
	if linfo.Mode()&os.ModeSymlink != 0 {
		preInfo, err = os.Stat(path)
		if err != nil {
			return nil, err
		}
	}
	if !preInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", path)
	}
	if preInfo.Size() > int64(maxBytes) {
		return nil, fmt.Errorf("file exceeds maximum size (%d > %d bytes)", preInfo.Size(), maxBytes)
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", path)
	}
	if info.Size() > int64(maxBytes) {
		return nil, fmt.Errorf("file exceeds maximum size (%d > %d bytes)", info.Size(), maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("file exceeds maximum size (> %d bytes)", maxBytes)
	}
	return data, nil
}

func splitFrontMatter(content []byte) (front []byte, body string, err error) {
	content = bytes.TrimPrefix(content, []byte("\xef\xbb\xbf"))
	s := strings.ReplaceAll(string(content), "\r\n", "\n")
	if !strings.HasPrefix(s, "---\n") {
		return nil, s, nil
	}
	rest := s[len("---\n"):]
	end := -1
	if strings.HasPrefix(rest, "---\n") || rest == "---" {
		end = 0
	} else if i := strings.Index(rest, "\n---\n"); i >= 0 {
		end = i + 1
	} else if strings.HasSuffix(rest, "\n---") {
		end = len(rest) - len("---")
	}
	if end < 0 {
		return nil, "", errors.New("front matter has no closing ---")
	}
	front = []byte(rest[:end])
	body = strings.TrimPrefix(rest[end:], "---")
	return front, strings.TrimPrefix(body, "\n"), nil
}

func normalizeTargets(field string, raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		t := strings.TrimSpace(entry)
		if t == "" {
			return nil, fmt.Errorf("%s: empty target entry", field)
		}
		agentPart, profilePart, hasColon := strings.Cut(t, ":")
		if !agentspec.ValidName(agentPart) {
			return nil, fmt.Errorf("%s: invalid target %q", field, entry)
		}
		if hasColon && !agentspec.ValidName(profilePart) {
			return nil, fmt.Errorf("%s: invalid profile in target %q", field, entry)
		}
		if seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out, nil
}

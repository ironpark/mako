package instructions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ironpark/qngg"

	instspec "github.com/ironpark/mako/internal/agent/instructions/spec"
	mpspec "github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/sys/jsrt"
)

func newPureRuntime(noAOT bool) (*qngg.Runtime, error) {
	return jsrt.New(jsrt.Config{
		Memory:   DefaultEvalMemory,
		Stack:    DefaultEvalStack,
		CacheDir: getCacheDir(),
		NoAOT:    noAOT,
	})
}

func checkPureJS(filename string, comp *instspec.CompiledProgram) error {
	if comp == nil || (len(comp.Checks) == 0 && comp.Program == "") {
		return nil
	}
	rt, err := newPureRuntime(true)
	if err != nil {
		return fmt.Errorf("JavaScript: %w", err)
	}
	defer closeQuietly(rt)
	for _, ch := range comp.Checks {
		if _, err := rt.Compile(ch.Code, qngg.WithFilename(ch.What)); err != nil {
			return fmt.Errorf("%s: %w", ch.What, formatJSError(err))
		}
	}
	if comp.Program != "" {
		if _, err := rt.Compile(comp.Program, qngg.WithFilename(filename)); err != nil {
			return fmt.Errorf("%s: %w", filename, formatJSError(err))
		}
	}
	return nil
}

type renderState struct {
	goCtx    context.Context
	ctx      Context
	library  map[string]*Instruction // keyed by Filename (e.g. "_common.md")
	stack    []string                // active filenames for cycle & depth detection
	useCalls int
}

// Render renders a single instruction file with ctx and an optional map of
// available files (keyed by filename or stem) for {@use} partial resolution.
func Render(goCtx context.Context, inst *Instruction, ctx Context, library map[string]*Instruction) (string, error) {
	if inst == nil {
		return "", errors.New("nil instruction")
	}
	if goCtx == nil {
		goCtx = context.Background()
	}
	evalCtx, cancel := context.WithTimeout(goCtx, DefaultEvalTimeout)
	defer cancel()
	lib := make(map[string]*Instruction, len(library)+1)
	for k, v := range library {
		if v == nil {
			continue
		}
		if v.Filename != "" {
			lib[v.Filename] = v
		}
		if k != "" {
			lib[Filename(k)] = v
		}
	}
	if inst.Filename != "" {
		lib[inst.Filename] = inst
	}
	st := &renderState{
		goCtx:   evalCtx,
		ctx:     ctx,
		library: lib,
		stack:   []string{inst.Filename},
	}
	return st.renderOne(inst, nil)
}

func (s *renderState) renderOne(inst *Instruction, extraArgs map[string]any) (string, error) {
	nodes := inst.Nodes()
	comp := inst.Compiled()
	if nodes == nil {
		var err error
		nodes, err = mpspec.ParseBodyWith(inst.Body, ValidName)
		if err != nil {
			return "", err
		}
		if nodes == nil {
			nodes = []*mpspec.Node{}
		}
	}

	// Fast pure-Go path: plain text, {#raw}, {{context_var}}, and arg-free {@use}.
	if len(extraArgs) == 0 && instspec.IsPlainNodes(nodes) {
		return s.renderPlain(nodes)
	}

	if len(extraArgs) > 0 {
		keys := make([]string, 0, len(extraArgs))
		for k := range extraArgs {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		var err error
		comp, err = instspec.CompilePure(nodes, inst.Partial, keys)
		if err != nil {
			return "", err
		}
	} else if comp == nil {
		var err error
		comp, err = instspec.CompilePure(nodes, inst.Partial, nil)
		if err != nil {
			return "", err
		}
	}

	return s.evalJS(inst.Filename, comp.Program, extraArgs)
}

func (s *renderState) renderPlain(nodes []*mpspec.Node) (string, error) {
	if err := s.goCtx.Err(); err != nil {
		return "", err
	}
	var b strings.Builder
	for _, n := range nodes {
		switch n.Kind {
		case "text":
			b.WriteString(n.Text)
		case "hole":
			b.WriteString(s.ctx.StringVar(n.Text))
		case mpspec.TagUse:
			sub, err := s.resolveUse(n.Expr, nil)
			if err != nil {
				return "", err
			}
			b.WriteString(sub)
			if sub != "" && n.NL {
				b.WriteByte('\n')
			}
		default:
			return "", fmt.Errorf("unexpected node %q in plain renderer", n.Kind)
		}
		if b.Len() > MaxComposedBytes {
			return "", fmt.Errorf("expanded instruction exceeds maximum size (%d bytes)", MaxComposedBytes)
		}
	}
	return b.String(), nil
}

func (s *renderState) resolveUse(target string, extraArgs map[string]any) (string, error) {
	if err := s.goCtx.Err(); err != nil {
		return "", err
	}
	if !ValidName(target) {
		return "", fmt.Errorf("{@use %s}: invalid instruction name", target)
	}
	fname := Filename(target)
	if slices.Contains(s.stack, fname) {
		chain := append(slices.Clone(s.stack), fname)
		return "", fmt.Errorf("{@use %s}: cycle detected (%s)", target, strings.Join(chain, " -> "))
	}
	// len(s.stack) is 1 for the root file; nesting depth = len(s.stack).
	// Allow up to MaxUseDepth (8) nested {@use} hops (root -> p1 -> ... -> p8).
	if len(s.stack) > MaxUseDepth {
		return "", fmt.Errorf("{@use %s}: maximum include depth (%d) exceeded", target, MaxUseDepth)
	}
	s.useCalls++
	if s.useCalls > MaxUseCalls {
		return "", fmt.Errorf("{@use %s}: maximum include count (%d) exceeded", target, MaxUseCalls)
	}
	ref, ok := s.library[fname]
	if !ok || ref == nil {
		return "", fmt.Errorf("{@use %s}: file %q not found", target, fname)
	}
	if !ref.Enabled || !ref.Matches(s.ctx.Agent, s.ctx.Profile) {
		return "", nil
	}
	s.stack = append(s.stack, fname)
	defer func() { s.stack = s.stack[:len(s.stack)-1] }()
	out, err := s.renderOne(ref, extraArgs)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(out, "\n"), nil
}

func (s *renderState) evalJS(filename, program string, extraArgs map[string]any) (_ string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("JavaScript runtime trapped: %v", r)
		}
	}()

	if err := s.goCtx.Err(); err != nil {
		return "", formatJSError(err)
	}

	rt, err := newPureRuntime(true)
	if err != nil {
		return "", fmt.Errorf("JavaScript: %w", err)
	}
	defer closeQuietly(rt)

	ctxVars := s.ctx.ToJSMap()
	for k, v := range extraArgs {
		if !IsContextVar(k) {
			ctxVars[k] = v
		}
	}
	if err := rt.Set("__makoInstCtx", ctxVars); err != nil {
		return "", err
	}
	if err := rt.Set("__makoInstUse", func(name, argsJSON string) (string, error) {
		var args map[string]any
		if argsJSON != "" && argsJSON != "{}" {
			if uerr := json.Unmarshal([]byte(argsJSON), &args); uerr != nil {
				return "", fmt.Errorf("{@use %s}: invalid arguments: %w", name, uerr)
			}
		}
		return s.resolveUse(name, args)
	}); err != nil {
		return "", err
	}

	v, err := rt.Eval(s.goCtx, program, qngg.WithFilename(filename))
	if err != nil {
		if errors.Is(s.goCtx.Err(), context.DeadlineExceeded) {
			return "", formatJSError(context.DeadlineExceeded)
		}
		if errors.Is(s.goCtx.Err(), context.Canceled) {
			return "", context.Canceled
		}
		return "", formatJSError(err)
	}
	defer v.Free()
	out := v.String()
	if len(out) > MaxComposedBytes {
		return "", fmt.Errorf("expanded instruction exceeds maximum size (%d bytes)", MaxComposedBytes)
	}
	return out, nil
}

// Compose renders and assembles all enabled, non-partial instruction files
// matching ctx in deterministic (Order, Filename) order.
//
// Compose is strictly fail-open: files that fail to render are skipped and
// recorded in ComposeResult.Errors rather than aborting composition.
func Compose(files []*Instruction, ctx Context) ComposeResult {
	return ComposeWithContext(context.Background(), files, ctx)
}

// ComposeWithContext is like Compose but honors cancellation from goCtx.
func ComposeWithContext(goCtx context.Context, files []*Instruction, ctx Context) ComposeResult {
	if goCtx == nil {
		goCtx = context.Background()
	}

	// Build deduplicated file map (user/overridden entries win over plain built-ins).
	byFile := make(map[string]*Instruction, len(files))
	for _, f := range files {
		if f == nil || f.Filename == "" {
			continue
		}
		if prev, exists := byFile[f.Filename]; exists {
			if prev.Builtin && !prev.Overridden && (!f.Builtin || f.Overridden) {
				byFile[f.Filename] = f
			} else if !f.Builtin || f.Overridden {
				byFile[f.Filename] = f
			}
			continue
		}
		byFile[f.Filename] = f
	}

	candidates := make([]*Instruction, 0, len(byFile))
	for _, f := range byFile {
		candidates = append(candidates, f)
	}
	instspec.SortInstructions(candidates)

	var (
		res     ComposeResult
		builder strings.Builder
	)

	for _, inst := range candidates {
		if inst.Partial || !inst.Enabled {
			continue
		}
		if !inst.Matches(ctx.Agent, ctx.Profile) {
			continue
		}
		evalCtx, cancel := context.WithTimeout(goCtx, DefaultEvalTimeout)
		st := &renderState{
			goCtx:   evalCtx,
			ctx:     ctx,
			library: byFile,
			stack:   []string{inst.Filename},
		}
		rendered, err := st.renderOne(inst, nil)
		cancel()
		if err != nil {
			res.Errors = append(res.Errors, FileError{
				Filename: inst.Filename,
				Err:      err,
			})
			continue
		}
		text := strings.TrimSpace(rendered)
		if text == "" {
			continue
		}

		sepLen := 0
		if builder.Len() > 0 {
			sepLen = 2 // "\n\n"
		}
		if builder.Len()+sepLen+len(text) > MaxComposedBytes {
			rem := MaxComposedBytes - builder.Len() - sepLen
			res.Truncated = true
			res.Errors = append(res.Errors, FileError{
				Filename: inst.Filename,
				Err:      ErrComposedSizeLimit,
			})
			if rem > 0 {
				clipped := truncateUTF8(text, rem)
				if clipped != "" {
					if sepLen > 0 {
						builder.WriteString("\n\n")
					}
					builder.WriteString(clipped)
					res.Sections = append(res.Sections, Section{
						Filename:        inst.Filename,
						Name:            inst.DisplayName(),
						Builtin:         inst.Builtin,
						Overridden:      inst.Overridden,
						Order:           inst.Order,
						Text:            clipped,
						Bytes:           len(clipped),
						EstimatedTokens: EstimateTokens(clipped),
						Truncated:       true,
					})
				}
			}
			break
		}

		if sepLen > 0 {
			builder.WriteString("\n\n")
		}
		builder.WriteString(text)
		res.Sections = append(res.Sections, Section{
			Filename:        inst.Filename,
			Name:            inst.DisplayName(),
			Builtin:         inst.Builtin,
			Overridden:      inst.Overridden,
			Order:           inst.Order,
			Text:            text,
			Bytes:           len(text),
			EstimatedTokens: EstimateTokens(text),
		})
	}

	res.Text = builder.String()
	res.Bytes = len(res.Text)
	res.EstimatedTokens = EstimateTokens(res.Text)
	return res
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

func formatJSError(err error) error {
	var jsErr *qngg.Error
	switch {
	case errors.Is(err, qngg.ErrInterrupted), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("instruction template evaluation timed out: %w", context.DeadlineExceeded)
	case errors.Is(err, qngg.ErrWasmTrap):
		return errors.New("instruction template exceeded runtime resource limit")
	case errors.As(err, &jsErr):
		return fmt.Errorf("%s: %s", jsErr.Name, jsErr.Message)
	}
	return err
}

func closeQuietly(rt *qngg.Runtime) {
	defer func() { _ = recover() }()
	_ = rt.Close()
}

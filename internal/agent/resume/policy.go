package resume

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/pkg/fsutil"
)

// Decision is the result of evaluating a resume hint against declarative
// restore trust rules.
type Decision struct {
	Allowed      bool
	Argv         []string
	CWD          string
	DroppedFlags []string
	MatchedRule  string
	Reason       string
}

// Evaluate checks hint against cfg.Rules using fail-closed semantics.
// Nothing untrusted is allowed: cfg.Enabled must be true, at least one rule
// must match the hint's source, program, and effective directory, and all
// command-line flags must pass the matched rule's flag policy.
func Evaluate(cfg config.Restore, hint *Hint, fallbackCWD string) Decision {
	if !cfg.Enabled {
		return Decision{Reason: "auto-restore is disabled"}
	}
	if hint == nil || len(hint.Argv) == 0 {
		return Decision{Reason: "no resume hint"}
	}
	if !validateArgv(hint.Argv) {
		return Decision{Reason: "invalid resume argv"}
	}
	if len(cfg.Rules) == 0 {
		return Decision{Reason: "no restore trust rules configured"}
	}

	cwd := strings.TrimSpace(hint.CWD)
	if cwd == "" {
		cwd = strings.TrimSpace(fallbackCWD)
	}
	if cwd != "" {
		if hasControlChars(cwd) {
			return Decision{Reason: "invalid resume working directory"}
		}
		cwd = filepath.Clean(fsutil.ExpandHome(cwd))
	}

	source := hint.Source
	if source == "" {
		source = SourceOSC7577
	}

	var matchedProgram bool
	var lastRefusal string
	for _, rule := range cfg.Rules {
		if strings.TrimSpace(rule.Program) == "" {
			continue
		}
		if source == SourceForeground && !rule.DetectForeground {
			continue
		}
		if !matchProgram(rule.Program, hint.Argv[0]) {
			continue
		}
		matchedProgram = true
		if !matchDirectories(rule.Directories, cwd) {
			continue
		}
		filtered, dropped, err := evaluateFlags(rule, hint.Argv[1:])
		if err != nil {
			lastRefusal = err.Error()
			// Stop on the first matching rule that explicitly refuses a flag
			// so a later broader rule cannot bypass an earlier restriction.
			return Decision{
				MatchedRule: rule.Program,
				Reason:      lastRefusal,
			}
		}
		argv := make([]string, 0, 1+len(filtered))
		argv = append(argv, hint.Argv[0])
		argv = append(argv, filtered...)
		return Decision{
			Allowed:      true,
			Argv:         argv,
			CWD:          cwd,
			DroppedFlags: dropped,
			MatchedRule:  rule.Program,
		}
	}

	if matchedProgram {
		return Decision{Reason: fmt.Sprintf("program %q is not trusted in directory %q", hint.Argv[0], cwd)}
	}
	return Decision{Reason: fmt.Sprintf("no trust rule matched program %q (source=%s)", hint.Argv[0], source)}
}

// matchProgram matches rulePattern against an executable name or path.
// Patterns containing a path separator match the full cleaned path; bare names
// match the executable basename. Glob metacharacters (*, ?, []) are supported.
func matchProgram(rulePattern, exe string) bool {
	pat := strings.TrimSpace(rulePattern)
	if pat == "" || exe == "" {
		return false
	}
	if strings.ContainsAny(pat, `/\`) {
		pat = filepath.ToSlash(filepath.Clean(fsutil.ExpandHome(pat)))
		target := filepath.ToSlash(filepath.Clean(fsutil.ExpandHome(exe)))
		if hasGlobMeta(pat) {
			ok, err := path.Match(pat, target)
			return err == nil && ok
		}
		return pat == target
	}
	base := filepath.Base(exe)
	if hasGlobMeta(pat) {
		ok, err := path.Match(pat, base)
		return err == nil && ok
	}
	return pat == base
}

func matchDirectories(patterns []string, cwd string) bool {
	if len(patterns) == 0 {
		return true
	}
	if cwd == "" {
		return false
	}
	cleanCWD := canonicalDir(cwd)
	for _, raw := range patterns {
		pat := strings.TrimSpace(raw)
		if pat == "" {
			continue
		}
		if matchDirectoryPattern(pat, cleanCWD) {
			return true
		}
	}
	return false
}

func matchDirectoryPattern(pattern, cleanCWD string) bool {
	if pattern == "*" || pattern == "**" {
		return true
	}
	expanded := filepath.Clean(fsutil.ExpandHome(pattern))
	if hasGlobMeta(expanded) {
		patSlash := canonicalGlobPrefix(expanded)
		return matchGlobPath(patSlash, cleanCWD)
	}
	patClean := canonicalDir(expanded)
	if cleanCWD == patClean {
		return true
	}
	if patClean == "/" {
		return strings.HasPrefix(cleanCWD, "/")
	}
	return strings.HasPrefix(cleanCWD, patClean+"/")
}

func canonicalDir(p string) string {
	clean := filepath.Clean(fsutil.ExpandHome(p))
	if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" {
		clean = resolved
	}
	return filepath.ToSlash(clean)
}

// canonicalGlobPrefix resolves symlinks on the static prefix before the first
// glob metacharacter so patterns like /var/folders/.../** match resolved
// /private/var/folders/... paths on macOS.
func canonicalGlobPrefix(pattern string) string {
	slash := filepath.ToSlash(pattern)
	segs := strings.Split(slash, "/")
	firstGlob := len(segs)
	for i, seg := range segs {
		if hasGlobMeta(seg) {
			firstGlob = i
			break
		}
	}
	if firstGlob == 0 {
		return slash
	}
	prefix := strings.Join(segs[:firstGlob], "/")
	if prefix == "" && strings.HasPrefix(slash, "/") {
		prefix = "/"
	}
	if prefix != "" {
		if resolved, err := filepath.EvalSymlinks(filepath.FromSlash(prefix)); err == nil && resolved != "" {
			prefix = filepath.ToSlash(resolved)
		}
	}
	rest := strings.Join(segs[firstGlob:], "/")
	if rest == "" {
		return prefix
	}
	if prefix == "/" {
		return "/" + rest
	}
	return prefix + "/" + rest
}

func hasGlobMeta(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

// matchGlobPath matches slash-separated path against pattern, supporting "**"
// across zero or more directory segments as well as "*", "?", and "[...]".
func matchGlobPath(pattern, target string) bool {
	patSegs := strings.Split(strings.TrimPrefix(pattern, "/"), "/")
	tgtSegs := strings.Split(strings.TrimPrefix(target, "/"), "/")
	if strings.HasPrefix(pattern, "/") != strings.HasPrefix(target, "/") {
		return false
	}
	return matchSegments(patSegs, tgtSegs)
}

func matchSegments(pat, tgt []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// Collapse consecutive ** segments.
			for len(pat) > 1 && pat[1] == "**" {
				pat = pat[1:]
			}
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(tgt); i++ {
				if matchSegments(pat[1:], tgt[i:]) {
					return true
				}
			}
			return false
		}
		if len(tgt) == 0 {
			return false
		}
		ok, err := path.Match(pat[0], tgt[0])
		if err != nil || !ok {
			return false
		}
		pat = pat[1:]
		tgt = tgt[1:]
	}
	return len(tgt) == 0
}

func evaluateFlags(rule config.RestoreRule, args []string) (filtered []string, dropped []string, err error) {
	defaultAction, ok := config.NormalizeFlagAction(rule.DefaultFlagPolicy)
	if !ok {
		return nil, nil, fmt.Errorf("invalid default_flag_policy %q on rule %q", rule.DefaultFlagPolicy, rule.Program)
	}

	// Validate all configured flag actions up front (fail-closed on typos).
	normalizedFlags := make(map[string]config.RestoreFlagAction, len(rule.Flags))
	for k, v := range rule.Flags {
		act, valid := config.NormalizeFlagAction(v)
		if !valid {
			return nil, nil, fmt.Errorf("invalid flag policy %q for %q on rule %q", v, k, rule.Program)
		}
		normalizedFlags[k] = act
	}

	filtered = make([]string, 0, len(args))
	endOfFlags := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if endOfFlags {
			filtered = append(filtered, arg)
			continue
		}
		if arg == "--" {
			endOfFlags = true
			filtered = append(filtered, arg)
			continue
		}
		if !isFlagToken(arg) {
			filtered = append(filtered, arg)
			continue
		}

		action, matchedKey, attachedVal := lookupFlagAction(arg, normalizedFlags, rule.FlagValues, defaultAction)
		takesValue := !attachedVal && rule.FlagValues[matchedKey]

		switch action {
		case config.RestoreFlagKeep:
			filtered = append(filtered, arg)
			if takesValue && i+1 < len(args) {
				i++
				filtered = append(filtered, args[i])
			}
		case config.RestoreFlagDrop:
			dropped = append(dropped, arg)
			if takesValue && i+1 < len(args) && args[i+1] != "--" {
				i++
				dropped = append(dropped, args[i])
			}
		case config.RestoreFlagRefuse:
			return nil, nil, fmt.Errorf("flag %q refused by rule %q", arg, rule.Program)
		default:
			return nil, nil, fmt.Errorf("flag %q refused by unknown policy %q", arg, action)
		}
	}
	return filtered, dropped, nil
}

func isFlagToken(arg string) bool {
	return len(arg) > 1 && arg[0] == '-'
}

func lookupFlagAction(arg string, flags map[string]config.RestoreFlagAction, flagValues map[string]bool, def config.RestoreFlagAction) (action config.RestoreFlagAction, key string, attachedVal bool) {
	// 1. Exact match (covers standalone flags and exact --flag=value rules).
	if act, ok := flags[arg]; ok {
		return act, arg, strings.Contains(arg, "=")
	}
	// 2. --flag=value or -f=value -> match flag name before '='.
	if name, _, hasEq := strings.Cut(arg, "="); hasEq && name != "" {
		if act, ok := flags[name]; ok {
			return act, name, true
		}
	}
	// 3. Short flag with attached value (e.g. -oForwardAgent=yes when -o is in FlagValues).
	if len(arg) > 2 && arg[0] == '-' && arg[1] != '-' {
		short := arg[:2]
		if flagValues[short] {
			if act, ok := flags[short]; ok {
				return act, short, true
			}
			return def, short, true
		}
	}
	if name, _, hasEq := strings.Cut(arg, "="); hasEq && name != "" {
		return def, name, true
	}
	return def, arg, false
}

package resume

import (
	"fmt"
	"os"
	"os/exec"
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

	hintCWD := strings.TrimSpace(hint.CWD)
	fbCWD := strings.TrimSpace(fallbackCWD)
	var (
		cwd        string
		fbResolved string
		fbOK       bool
	)
	if fbCWD != "" {
		fbResolved, fbOK = resolveExistingDir(fbCWD)
	}
	if hintCWD != "" {
		resolved, ok := resolveExistingDir(hintCWD)
		if !ok {
			return Decision{Reason: "invalid or non-existent resume working directory"}
		}
		cwd = resolved
	} else if fbCWD != "" {
		if !fbOK {
			return Decision{Reason: "invalid or non-existent fallback working directory"}
		}
		cwd = fbResolved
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
		resolvedExe, ok := matchProgram(rule.Program, hint.Argv[0])
		if !ok {
			continue
		}
		matchedProgram = true
		if len(rule.Directories) > 0 {
			if source == SourceForeground && hintCWD == "" {
				continue
			}
			if !matchDirectories(rule.Directories, cwd) {
				continue
			}
			if source == SourceOSC7577 && fbCWD != "" && (!fbOK || !matchDirectories(rule.Directories, fbResolved)) {
				continue
			}
		} else if source == SourceOSC7577 && hintCWD != "" && fbOK {
			// Without explicit directory rules, keep OSC 7577 cwd inside the
			// session's project/worktree so untrusted terminal output cannot
			// redirect a restored program into an attacker-controlled folder.
			if !matchDirectories([]string{fbResolved}, cwd) {
				continue
			}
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
		argv = append(argv, resolvedExe)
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

// matchProgram matches rulePattern against an executable name or path and
// returns the trusted resolved executable path on match.
//
// For bare program rules (no path separator), relative paths are rejected
// unconditionally; bare names must resolve via exec.LookPath, and absolute
// paths must resolve via EvalSymlinks to the exact same target as LookPath.
// For path-based rules, ExpandHome is never called on untrusted exe, exe must
// be absolute, and symlinks are resolved fail-closed on both sides.
func matchProgram(rulePattern, exe string) (string, bool) {
	pat := strings.TrimSpace(rulePattern)
	if pat == "" || exe == "" {
		return "", false
	}
	if strings.ContainsAny(pat, `/\`) {
		if !filepath.IsAbs(exe) {
			return "", false
		}
		resolvedExe, err := filepath.EvalSymlinks(exe)
		if err != nil || resolvedExe == "" {
			return "", false
		}
		expandedPat := filepath.Clean(fsutil.ExpandHome(pat))
		if !filepath.IsAbs(expandedPat) {
			return "", false
		}
		if hasGlobMeta(expandedPat) {
			patSlash, ok := canonicalGlobPrefix(expandedPat)
			if !ok {
				return "", false
			}
			ok, err := path.Match(patSlash, filepath.ToSlash(resolvedExe))
			if err != nil || !ok {
				return "", false
			}
			if preserved, ok := canonicalPathPreservingBase(exe); ok {
				return preserved, true
			}
			return resolvedExe, true
		}
		resolvedPat, err := filepath.EvalSymlinks(expandedPat)
		if err != nil || resolvedPat == "" {
			return "", false
		}
		if filepath.ToSlash(resolvedPat) != filepath.ToSlash(resolvedExe) {
			return "", false
		}
		if preserved, ok := canonicalPathPreservingBase(expandedPat); ok {
			return preserved, true
		}
		return resolvedExe, true
	}

	if strings.ContainsAny(exe, `/\`) {
		if !filepath.IsAbs(exe) {
			return "", false
		}
		base := filepath.Base(exe)
		if !matchBareName(pat, base) {
			return "", false
		}
		resolvedExe, err := filepath.EvalSymlinks(exe)
		if err != nil || resolvedExe == "" {
			return "", false
		}
		trustedPath, err := exec.LookPath(base)
		if err != nil || trustedPath == "" {
			return "", false
		}
		resolvedTrusted, err := filepath.EvalSymlinks(trustedPath)
		if err != nil || resolvedTrusted == "" {
			return "", false
		}
		if filepath.ToSlash(resolvedExe) != filepath.ToSlash(resolvedTrusted) {
			return "", false
		}
		if preserved, ok := canonicalPathPreservingBase(trustedPath); ok {
			return preserved, true
		}
		return resolvedTrusted, true
	}

	if !matchBareName(pat, exe) {
		return "", false
	}
	trustedPath, err := exec.LookPath(exe)
	if err != nil || trustedPath == "" {
		return "", false
	}
	resolvedTrusted, err := filepath.EvalSymlinks(trustedPath)
	if err != nil || resolvedTrusted == "" {
		return "", false
	}
	if preserved, ok := canonicalPathPreservingBase(trustedPath); ok {
		return preserved, true
	}
	return resolvedTrusted, true
}

// canonicalPathPreservingBase canonicalizes symlinks on the parent directory
// (e.g. /var -> /private/var on macOS) while preserving the final executable
// basename so symlinked native agents (claude -> versions/2.x) and multi-call
// shims (vim/vi, volta, mise) keep their expected argv[0] identity.
func canonicalPathPreservingBase(p string) (string, bool) {
	dir, err := filepath.EvalSymlinks(filepath.Dir(p))
	if err != nil || dir == "" {
		return "", false
	}
	base := filepath.Base(p)
	if base == "" || base == "." || base == string(filepath.Separator) {
		return "", false
	}
	return filepath.Join(dir, base), true
}

func matchBareName(pat, name string) bool {
	if hasGlobMeta(pat) {
		ok, err := path.Match(pat, name)
		return err == nil && ok
	}
	return pat == name
}

func matchDirectories(patterns []string, resolvedCWD string) bool {
	if len(patterns) == 0 {
		return true
	}
	if resolvedCWD == "" {
		return false
	}
	cleanCWD := filepath.ToSlash(resolvedCWD)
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
	if !filepath.IsAbs(expanded) {
		return false
	}
	if hasGlobMeta(expanded) {
		patSlash, ok := canonicalGlobPrefix(expanded)
		if !ok {
			return false
		}
		return matchGlobPath(patSlash, cleanCWD)
	}
	patDir, ok := resolveExistingDir(expanded)
	if !ok {
		return false
	}
	patClean := filepath.ToSlash(patDir)
	if cleanCWD == patClean {
		return true
	}
	if patClean == "/" {
		return strings.HasPrefix(cleanCWD, "/")
	}
	return strings.HasPrefix(cleanCWD, patClean+"/")
}

func resolveExistingDir(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" || hasControlChars(p) || !filepath.IsAbs(p) {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil || resolved == "" {
		return "", false
	}
	fi, err := os.Stat(resolved)
	if err != nil || !fi.IsDir() {
		return "", false
	}
	return filepath.Clean(resolved), true
}

// canonicalGlobPrefix resolves symlinks on the static prefix before the first
// glob metacharacter so patterns like /var/folders/.../** match resolved
// /private/var/folders/... paths on macOS. Fails closed if the static prefix
// cannot be resolved.
func canonicalGlobPrefix(pattern string) (string, bool) {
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
		return slash, true
	}
	prefix := strings.Join(segs[:firstGlob], "/")
	if prefix == "" && strings.HasPrefix(slash, "/") {
		prefix = "/"
	}
	if prefix != "" {
		resolved, err := filepath.EvalSymlinks(filepath.FromSlash(prefix))
		if err != nil || resolved == "" {
			return "", false
		}
		prefix = filepath.ToSlash(resolved)
	}
	rest := strings.Join(segs[firstGlob:], "/")
	if rest == "" {
		return prefix, true
	}
	if prefix == "/" {
		return "/" + rest, true
	}
	return prefix + "/" + rest, true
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
	posCount := 0
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if endOfFlags {
			posCount++
			if rule.MaxPositionals != nil && posCount > *rule.MaxPositionals {
				return nil, nil, fmt.Errorf("positional argument %q exceeds max_positionals (%d) for rule %q", arg, *rule.MaxPositionals, rule.Program)
			}
			filtered = append(filtered, arg)
			continue
		}
		if arg == "--" {
			endOfFlags = true
			filtered = append(filtered, arg)
			continue
		}
		if !isFlagToken(arg) {
			posCount++
			if rule.MaxPositionals != nil && posCount > *rule.MaxPositionals {
				return nil, nil, fmt.Errorf("positional argument %q exceeds max_positionals (%d) for rule %q", arg, *rule.MaxPositionals, rule.Program)
			}
			filtered = append(filtered, arg)
			continue
		}

		// Combined POSIX short flags (e.g. -tA, -toForwardAgent=yes) without an
		// exact rule match: evaluate each flag character left-to-right so no
		// dropped or refused short flag can hide inside a cluster. Single-dash
		// multi-char flags with '=' (e.g. -mode=dangerous) skip cluster splitting
		// and are evaluated directly by lookupFlagAction.
		if len(arg) > 2 && arg[0] == '-' && arg[1] != '-' && arg[2] != '=' {
			nameBeforeEq, _, hasEq := strings.Cut(arg, "=")
			_, exact := normalizedFlags[arg]
			_, eqRule := normalizedFlags[nameBeforeEq]
			if !exact && !(hasEq && (eqRule || rule.FlagValues[nameBeforeEq])) {
				rebuilt, tokenDropped, nextMode, err := evaluateShortCluster(rule, arg, args, i, normalizedFlags, defaultAction)
				if err != nil {
					return nil, nil, err
				}
				dropped = append(dropped, tokenDropped...)
				if rebuilt != "" {
					filtered = append(filtered, rebuilt)
				}
				switch nextMode {
				case shortNextKeep:
					if i+1 < len(args) {
						i++
						filtered = append(filtered, args[i])
					}
				case shortNextDrop:
					if i+1 < len(args) && args[i+1] != "--" {
						i++
					}
				}
				continue
			}
		}

		action, matchedKey, attachedVal := lookupFlagAction(arg, normalizedFlags, rule.FlagValues, defaultAction)
		takesValue := !attachedVal && rule.FlagValues[matchedKey]
		// Check exact "flag=value" rule when value is passed as a separate next token.
		if takesValue && i+1 < len(args) && args[i+1] != "--" {
			if act, exact := normalizedFlags[arg+"="+args[i+1]]; exact {
				action = act
			}
		}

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

type shortNextMode uint8

const (
	shortNextNone shortNextMode = iota
	shortNextKeep
	shortNextDrop
)

func evaluateShortCluster(
	rule config.RestoreRule,
	arg string,
	args []string,
	idx int,
	flags map[string]config.RestoreFlagAction,
	def config.RestoreFlagAction,
) (rebuilt string, dropped []string, nextMode shortNextMode, err error) {
	var kept strings.Builder
	for j := 1; j < len(arg); j++ {
		short := "-" + arg[j:j+1]
		if rule.FlagValues[short] {
			val := arg[j+1:]
			if val != "" {
				action := lookupShortWithValue(short, val, flags, def)
				switch action {
				case config.RestoreFlagKeep:
					kept.WriteString(arg[j:])
				case config.RestoreFlagDrop:
					dropped = append(dropped, short+val)
				case config.RestoreFlagRefuse:
					return "", nil, shortNextNone, fmt.Errorf("flag %q refused by rule %q", short+val, rule.Program)
				default:
					return "", nil, shortNextNone, fmt.Errorf("flag %q refused by unknown policy %q", short+val, action)
				}
				break
			}
			// Value-taking flag is the last character in the cluster; its value is args[idx+1].
			var nextVal string
			hasNext := idx+1 < len(args) && args[idx+1] != "--"
			if hasNext {
				nextVal = args[idx+1]
			}
			action := def
			if hasNext {
				if act, ok := flags[short+"="+nextVal]; ok {
					action = act
				} else if act, ok := flags[short]; ok {
					action = act
				}
			} else if act, ok := flags[short]; ok {
				action = act
			}
			switch action {
			case config.RestoreFlagKeep:
				kept.WriteByte(arg[j])
				if hasNext {
					nextMode = shortNextKeep
				}
			case config.RestoreFlagDrop:
				dropped = append(dropped, short)
				if hasNext {
					dropped = append(dropped, nextVal)
					nextMode = shortNextDrop
				}
			case config.RestoreFlagRefuse:
				return "", nil, shortNextNone, fmt.Errorf("flag %q refused by rule %q", short, rule.Program)
			default:
				return "", nil, shortNextNone, fmt.Errorf("flag %q refused by unknown policy %q", short, action)
			}
			break
		}

		action, ok := flags[short]
		if !ok {
			action = def
		}
		switch action {
		case config.RestoreFlagKeep:
			kept.WriteByte(arg[j])
		case config.RestoreFlagDrop:
			dropped = append(dropped, short)
		case config.RestoreFlagRefuse:
			return "", nil, shortNextNone, fmt.Errorf("flag %q refused by rule %q", short, rule.Program)
		default:
			return "", nil, shortNextNone, fmt.Errorf("flag %q refused by unknown policy %q", short, action)
		}
	}
	if kept.Len() > 0 {
		rebuilt = "-" + kept.String()
	}
	return rebuilt, dropped, nextMode, nil
}

func lookupShortWithValue(short, val string, flags map[string]config.RestoreFlagAction, def config.RestoreFlagAction) config.RestoreFlagAction {
	if act, ok := flags[short+"="+val]; ok {
		return act
	}
	if act, ok := flags[short]; ok {
		return act
	}
	return def
}

func isFlagToken(arg string) bool {
	return len(arg) > 1 && (arg[0] == '-' || arg[0] == '+')
}

func lookupFlagAction(arg string, flags map[string]config.RestoreFlagAction, flagValues map[string]bool, def config.RestoreFlagAction) (action config.RestoreFlagAction, key string, attachedVal bool) {
	// 1. Exact match (covers standalone flags and exact --flag=value rules).
	if act, ok := flags[arg]; ok {
		return act, arg, strings.Contains(arg, "=")
	}
	// 2. --flag=value or -f=value -> match flag name before '='.
	name, _, hasEq := strings.Cut(arg, "=")
	if hasEq && name != "" {
		if act, ok := flags[name]; ok {
			return act, name, true
		}
	}
	// 3. Long option prefix/abbreviation match (getopt_long / argparse accept
	// unambiguous prefixes like --yes-al for --yes-always). Match restrictive
	// rules (refuse > drop) fail-closed against abbreviated long flags.
	longName := arg
	if hasEq {
		longName = name
	}
	if len(longName) > 2 && strings.HasPrefix(longName, "--") {
		var matchedAct config.RestoreFlagAction
		var matchedKey string
		for k, act := range flags {
			if act != config.RestoreFlagRefuse && act != config.RestoreFlagDrop {
				continue
			}
			flagBase, _, _ := strings.Cut(k, "=")
			if !strings.HasPrefix(flagBase, "--") || len(flagBase) <= len(longName) {
				continue
			}
			if strings.HasPrefix(flagBase, longName) {
				if matchedAct == "" || act == config.RestoreFlagRefuse {
					matchedAct = act
					matchedKey = flagBase
				}
			}
		}
		if matchedAct != "" {
			return matchedAct, matchedKey, hasEq
		}
	}
	// 4. Short flag with attached value (e.g. -oForwardAgent=yes when -o is in FlagValues).
	if len(arg) > 2 && arg[0] == '-' && arg[1] != '-' {
		short := arg[:2]
		if flagValues[short] {
			return lookupShortWithValue(short, arg[2:], flags, def), short, true
		}
	}
	if hasEq && name != "" {
		return def, name, true
	}
	return def, arg, false
}

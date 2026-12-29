package appserver

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// MergeDeveloperInstructions combines existing user developer_instructions with
// additional Mako instructions, preserving existing instructions first.
func MergeDeveloperInstructions(existing, extra string) string {
	if strings.TrimSpace(extra) == "" {
		return existing
	}
	if strings.TrimSpace(existing) == "" {
		return extra
	}
	return strings.TrimRight(existing, "\r\n") + "\n\n" + extra
}

// ResolveDeveloperInstructions resolves Codex's effective user
// developer_instructions in Codex's precedence order:
//  1. Last explicit `-c` / `--config` `developer_instructions=...` on command
//     (before `--`).
//  2. Active `-p` / `--profile` layered `<CODEX_HOME>/<profile>.config.toml`
//     (or legacy `[profiles.<name>]` table in `config.toml`).
//  3. Top-level `developer_instructions` in `<CODEX_HOME>/config.toml`.
//
// ok is false when a project config between dir's project root and dir sets
// developer_instructions and no CLI override outranks it. Whether Codex applies
// that file depends on its project trust, so the text is not guessed at here.
func ResolveDeveloperInstructions(command []string, env map[string]string, dir string) (text string, ok bool) {
	_, codexArgs := SplitCommandPrefix(command)

	var (
		hasCLI         bool
		cliVal         string
		cliProfile     string
		profileInvalid bool
		cliDir         string
	)

	for i := 0; i < len(codexArgs); i++ {
		arg := codexArgs[i]
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		name, val, hasEq := strings.Cut(arg, "=")
		nextVal := func() (string, bool) {
			if hasEq {
				return val, true
			}
			if i+1 < len(codexArgs) && codexArgs[i+1] != "--" {
				i++
				return codexArgs[i], true
			}
			return "", false
		}

		switch name {
		case "-c", "--config":
			if kv, ok := nextVal(); ok {
				if parsed, matched := parseDeveloperInstructionsOverride(kv); matched {
					cliVal = parsed
					hasCLI = true
				}
			}
		case "-p", "--profile":
			if v, ok := nextVal(); ok {
				cliProfile = strings.TrimSpace(v)
				profileInvalid = cliProfile == ""
			} else {
				profileInvalid = true
			}
		case "-C", "--cd":
			if v, ok := nextVal(); ok {
				cliDir = v
			}
		default:
			if !strings.HasPrefix(arg, "--") && len(arg) > 2 {
				switch arg[:2] {
				case "-C":
					cliDir = arg[2:]
					continue
				case "-c":
					if parsed, matched := parseDeveloperInstructionsOverride(arg[2:]); matched {
						cliVal = parsed
						hasCLI = true
					}
					continue
				case "-p":
					cliProfile = strings.TrimSpace(arg[2:])
					profileInvalid = cliProfile == ""
					continue
				}
			}
			if !hasEq && codexFlagTakesValue(name) && i+1 < len(codexArgs) && codexArgs[i+1] != "--" {
				i++
			}
		}
	}

	if hasCLI {
		return cliVal, true
	}

	homeDir := codexHomeFromEnv(env)
	if filepath.IsAbs(cliDir) {
		dir = cliDir
	} else if cliDir != "" {
		if dir != "" {
			dir = filepath.Join(dir, cliDir)
		} else {
			dir = cliDir
		}
	}
	if projectSetsDeveloperInstructions(dir, homeDir) {
		return "", false
	}
	if homeDir == "" {
		return "", true
	}
	cfgDoc, cfgStatus := sharedCodexTOMLCache.load(filepath.Join(homeDir, "config.toml"))
	hasCfg := cfgStatus == codexTOMLOK

	profName := ""
	if !profileInvalid {
		profName = cliProfile
	}
	if profName == "" && !profileInvalid && hasCfg {
		profName = cfgDoc.profile
	}
	if validCodexProfileName(profName) {
		if pdoc, pstatus := sharedCodexTOMLCache.load(filepath.Join(homeDir, profName+".config.toml")); pstatus == codexTOMLOK && pdoc.hasDeveloperInstructions {
			return pdoc.developerInstructions, true
		}
		if hasCfg {
			if s, ok := cfgDoc.profileDevInstructions[profName]; ok {
				return s, true
			}
		}
	}
	if hasCfg && cfgDoc.hasDeveloperInstructions {
		return cfgDoc.developerInstructions, true
	}
	return "", true
}

// projectSetsDeveloperInstructions reports whether a .codex/config.toml that
// Codex layers for a session in dir sets developer_instructions: those from the
// project root, which holds .git, down to dir, or dir's alone outside one.
func projectSetsDeveloperInstructions(dir, codexHome string) bool {
	if dir == "" {
		return false
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	} else {
		dir = filepath.Clean(dir)
	}
	var homeClean string
	var homeInfo os.FileInfo
	if codexHome != "" {
		if abs, err := filepath.Abs(codexHome); err == nil {
			homeClean = abs
		} else {
			homeClean = filepath.Clean(codexHome)
		}
		if fi, err := os.Stat(homeClean); err == nil {
			homeInfo = fi
		}
	}
	dirs := []string{dir}
	for d := dirs[0]; ; {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(d)
		if parent == d {
			dirs = dirs[:1]
			break
		}
		d = parent
		dirs = append(dirs, d)
	}
	return slices.ContainsFunc(dirs, func(d string) bool {
		conf := filepath.Join(d, ".codex")
		if homeClean != "" {
			if conf == homeClean {
				return false // the user's own config, not a project's
			}
			if homeInfo != nil {
				if fi, err := os.Stat(conf); err == nil && os.SameFile(homeInfo, fi) {
					return false
				}
			}
		}
		doc, status := sharedCodexTOMLCache.load(filepath.Join(conf, "config.toml"))
		return status == codexTOMLOK && doc.hasDeveloperInstructions
	})
}

// StripDeveloperInstructionsArgs removes every `-c` / `--config` override for
// `developer_instructions` from args before `--`, leaving all other flags,
// their values, and everything at/after `--` intact.
func StripDeveloperInstructionsArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return append(out, args[i:]...)
		}
		name, value, hasEq := strings.Cut(arg, "=")
		short := !strings.HasPrefix(arg, "--") && len(arg) > 2
		hasNextVal := !hasEq && i+1 < len(args) && args[i+1] != "--"
		switch {
		case (name == "-c" || name == "--config") && hasEq:
			if isDeveloperInstructionsOverride(value) {
				continue
			}
			out = append(out, arg)
		case (name == "-c" || name == "--config") && hasNextVal:
			if isDeveloperInstructionsOverride(args[i+1]) {
				i++
				continue
			}
			out = append(out, arg, args[i+1])
			i++
		case short && strings.HasPrefix(arg, "-c"):
			if isDeveloperInstructionsOverride(arg[2:]) {
				continue
			}
			out = append(out, arg)
		case !hasEq && codexFlagTakesValue(name) && hasNextVal:
			out = append(out, arg, args[i+1])
			i++
		default:
			out = append(out, arg)
		}
	}
	return out
}

func isDeveloperInstructionsOverride(kv string) bool {
	key, _, ok := strings.Cut(kv, "=")
	return ok && strings.TrimSpace(key) == "developer_instructions"
}

func parseDeveloperInstructionsOverride(kv string) (string, bool) {
	key, raw, ok := strings.Cut(kv, "=")
	if !ok || strings.TrimSpace(key) != "developer_instructions" {
		return "", false
	}
	return parseTOMLOrRawString(raw), true
}

// parseTOMLOrRawString decodes a Codex `-c key=value` string operand using
// TOML string syntax first and falling back to the raw value (matching Codex
// CLI's config override parser).
func parseTOMLOrRawString(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var doc struct {
		V any `toml:"v"`
	}
	if _, err := toml.Decode("v = "+trimmed, &doc); err == nil {
		if s, ok := doc.V.(string); ok {
			return s
		}
	}
	return raw
}

package appserver

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

// Independent token-level specification of Codex CLI flags for fuzz oracle
// verification (intentionally separate from production helpers so bugs in
// HasExternalRemoteFlag / codexFlagTakesValue / SplitRemoteLaunch /
// WithoutOwnSandbox cannot mask themselves).
var oracleValueFlags = map[string]bool{
	"-c": true, "--config": true,
	"--enable": true, "--disable": true,
	"--add-dir": true,
	"-m":        true, "--model": true,
	"-a": true, "--ask-for-approval": true,
	"-s": true, "--sandbox": true,
	"-C": true, "--cd": true,
	"-p": true, "--profile": true,
	"--local-provider": true,
	"-i":               true, "--image": true,
	"--remote": true, "--remote-auth-token-env": true,
}

var oracleNonRemoteSubcommands = map[string]bool{
	"agents": true, "exec": true, "e": true, "review": true, "login": true, "logout": true,
	"mcp": true, "plugin": true, "app-server": true, "remote-control": true, "app": true,
	"completion": true, "update": true, "doctor": true, "sandbox": true, "debug": true,
	"apply": true, "a": true, "queue": true, "archive": true, "delete": true,
	"migrate-rollouts": true, "migrate-nfs-db": true, "unarchive": true, "fork": true,
	"cloud": true, "exec-server": true, "features": true, "help": true,
}

func oracleIsSandboxModeKV(kv string) bool {
	k, _, _ := strings.Cut(kv, "=")
	return strings.TrimSpace(k) == "sandbox_mode"
}

func oracleHasExternalRemote(args []string) bool {
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			return false
		}
		flag, _, hasEq := strings.Cut(tok, "=")
		if flag == "--remote" || flag == "--remote-auth-token-env" {
			return true
		}
		if !hasEq && oracleValueFlags[flag] && i+1 < len(args) && args[i+1] != "--" {
			i++
		}
	}
	return false
}

func oracleHasSandboxFlag(args []string) bool {
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			return false
		}
		flag, _, hasEq := strings.Cut(tok, "=")
		if flag == "-s" || flag == "--sandbox" || (!strings.HasPrefix(tok, "--") && strings.HasPrefix(tok, "-s")) {
			return true
		}
		if !hasEq && oracleValueFlags[flag] && i+1 < len(args) && args[i+1] != "--" {
			i++
		}
	}
	return false
}

func oracleDoubleDashTail(args []string) ([]string, bool) {
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			return args[i:], true
		}
		flag, _, hasEq := strings.Cut(tok, "=")
		if !hasEq && oracleValueFlags[flag] && i+1 < len(args) && args[i+1] != "--" {
			i++
		}
	}
	return nil, false
}

func oracleHasStandaloneNoDaemon(args []string) bool {
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			return false
		}
		if tok == "--no-daemon" {
			return true
		}
		flag, _, hasEq := strings.Cut(tok, "=")
		if !hasEq && oracleValueFlags[flag] && i+1 < len(args) && args[i+1] != "--" {
			i++
		}
	}
	return false
}

type oracleSplitExpectation struct {
	externalRemote bool
	skipRemote     bool
	serverPrefix   []string // preserved -c / --enable / --disable / --strict-config tokens in order
	addDirs        []string // preserved non-empty --add-dir values in order
	tuiArgs        []string // preserved TUI flags & values in order
	model          string
	cwd            string
	resumeID       string
	prompt         string
	hasPrompt      bool
}

func oracleAnalyzeSplit(cmd []string) oracleSplitExpectation {
	var exp oracleSplitExpectation
	if len(cmd) == 0 {
		exp.skipRemote = true
		return exp
	}
	args := cmd[1:]
	exp.externalRemote = oracleHasExternalRemote(args)

	var positional []string
	var sawResume bool
	var afterDoubleDash bool

	for i := 0; i < len(args); i++ {
		tok := args[i]
		if afterDoubleDash {
			positional = append(positional, tok)
			continue
		}
		if tok == "--" {
			afterDoubleDash = true
			continue
		}
		if !strings.HasPrefix(tok, "-") {
			if !sawResume && len(positional) == 0 {
				if tok == "resume" {
					sawResume = true
					continue
				}
				if oracleNonRemoteSubcommands[tok] {
					exp.skipRemote = true
					return exp
				}
			}
			positional = append(positional, tok)
			continue
		}

		flag, eqVal, hasEq := strings.Cut(tok, "=")
		takeVal := func() (string, bool) {
			if hasEq {
				return eqVal, true
			}
			if i+1 < len(args) && args[i+1] != "--" {
				i++
				return args[i], true
			}
			return "", false
		}

		switch flag {
		case "--remote", "--remote-auth-token-env", "--fork", "--last", "--all", "--worktree", "-h", "--help", "-V", "--version":
			exp.skipRemote = true
			return exp
		case "--no-daemon":
			continue
		case "-c", "--config":
			if v, ok := takeVal(); ok {
				exp.serverPrefix = append(exp.serverPrefix, "-c", v)
			}
		case "--enable", "--disable":
			if v, ok := takeVal(); ok {
				exp.serverPrefix = append(exp.serverPrefix, flag, v)
			}
		case "--strict-config":
			exp.serverPrefix = append(exp.serverPrefix, flag)
		case "--add-dir":
			if v, ok := takeVal(); ok && v != "" {
				exp.addDirs = append(exp.addDirs, v)
			}
		case "-m", "--model":
			if v, ok := takeVal(); ok {
				exp.model = v
				exp.tuiArgs = append(exp.tuiArgs, "--model", v)
			}
		case "-a", "--ask-for-approval", "-s", "--sandbox":
			_, _ = takeVal()
		case "-C", "--cd":
			if v, ok := takeVal(); ok {
				exp.cwd = v
				exp.tuiArgs = append(exp.tuiArgs, "-C", v)
			}
		case "--approve-for-me", "--full-auto", "--dangerously-bypass-approvals-and-sandbox", "--yolo":
			// Translated into server/new-TUI permission overrides.
		case "-p", "--profile", "--local-provider", "-i", "--image":
			if v, ok := takeVal(); ok {
				exp.tuiArgs = append(exp.tuiArgs, flag, v)
			}
		default:
			if !strings.HasPrefix(tok, "--") && len(tok) > 2 {
				switch tok[:2] {
				case "-s":
					continue
				case "-c":
					exp.serverPrefix = append(exp.serverPrefix, "-c", tok[2:])
					continue
				}
			}
			exp.tuiArgs = append(exp.tuiArgs, tok)
		}
	}

	if sawResume {
		if len(positional) == 0 || !agent.ValidID.MatchString(positional[0]) {
			exp.skipRemote = true
			return exp
		}
		exp.resumeID = positional[0]
		if len(positional) > 1 {
			exp.prompt = positional[1]
			exp.hasPrompt = true
		}
	} else if len(positional) > 0 {
		exp.prompt = positional[0]
		exp.hasPrompt = true
	}
	return exp
}

func oracleWithoutOwnSandbox(cmd []string) []string {
	if len(cmd) == 0 {
		return nil
	}
	fullKV := `sandbox_mode="danger-full-access"`
	out := []string{cmd[0], "-c", fullKV}
	for i := 1; i < len(cmd); i++ {
		tok := cmd[i]
		if tok == "--" {
			return append(out, cmd[i:]...)
		}
		flag, eqVal, hasEq := strings.Cut(tok, "=")
		shortAttached := !strings.HasPrefix(tok, "--") && len(tok) > 2
		hasNext := !hasEq && i+1 < len(cmd) && cmd[i+1] != "--"

		switch {
		case (flag == "-s" || flag == "--sandbox") && hasEq:
			out = append(out, flag+"="+FullAccess)
		case (flag == "-s" || flag == "--sandbox") && hasNext:
			out = append(out, flag, FullAccess)
			i++
		case shortAttached && strings.HasPrefix(tok, "-s"):
			out = append(out, "-s"+FullAccess)
		case (flag == "-c" || flag == "--config") && hasEq:
			if oracleIsSandboxModeKV(eqVal) {
				out = append(out, flag+"="+fullKV)
			} else {
				out = append(out, tok)
			}
		case (flag == "-c" || flag == "--config") && hasNext:
			val := cmd[i+1]
			if oracleIsSandboxModeKV(val) {
				val = fullKV
			}
			out = append(out, tok, val)
			i++
		case shortAttached && strings.HasPrefix(tok, "-c"):
			if oracleIsSandboxModeKV(tok[2:]) {
				out = append(out, "-c"+fullKV)
			} else {
				out = append(out, tok)
			}
		case oracleValueFlags[flag] && hasNext:
			out = append(out, tok, cmd[i+1])
			i++
		default:
			out = append(out, tok)
		}
	}
	return out
}

func extractWritableRoots(t testing.TB, serverArgs []string) ([]string, bool) {
	t.Helper()
	const prefix = "sandbox_workspace_write.writable_roots="
	for i := 0; i+1 < len(serverArgs); i++ {
		if serverArgs[i] == "-c" && strings.HasPrefix(serverArgs[i+1], prefix) {
			raw := strings.TrimPrefix(serverArgs[i+1], prefix)
			var dirs []string
			if err := json.Unmarshal([]byte(raw), &dirs); err != nil {
				t.Fatalf("invalid writable_roots JSON %q in ServerArgs %q: %v", raw, serverArgs, err)
			}
			return dirs, true
		}
	}
	return nil, false
}

// FuzzSplitRemoteLaunch verifies structural invariants and an independent
// token-level oracle for SplitRemoteLaunch, HasExternalRemoteFlag,
// WithoutOwnSandbox, and WithoutOwnSandboxTopLevel across arbitrary CLI
// argument sequences.
func FuzzSplitRemoteLaunch(f *testing.F) {
	f.Add("codex\x00--model\x00o3\x00--add-dir\x00/tmp/a\x00hello")
	f.Add("codex\x00--remote\x00ws://10.0.0.1:8765\x00hello")
	f.Add("codex\x00--remote=ws://10.0.0.1:8765")
	f.Add("codex\x00--remote-auth-token-env\x00MY_TOKEN")
	f.Add("codex\x00--\x00--remote\x00ws://not-a-flag")
	f.Add("codex\x00-c\x00service_tier=\"fast\"\x00--no-daemon\x00-sdanger-full-access\x00resume\x00th-123\x00fix it")
	f.Add("codex\x00--yolo\x00-a\x00on-request\x00-s\x00workspace-write\x00--strict-config\x00--enable\x00foo\x00--disable=bar")
	f.Add("codex\x00exec\x00--remote\x00ws://127.0.0.1:9999")
	f.Add("codex\x00-cservice_tier='priority'\x00--approve-for-me\x00--full-auto\x00-C\x00/repo")
	f.Add("codex\x00-s\x00--remote")
	f.Add("codex\x00-s\x00--\x00--remote")
	f.Add("codex\x00--sandbox\x00--\x00--remote")
	f.Add("codex\x00-c\x00--\x00--remote")
	f.Add("codex\x00-m\x00-s\x00--remote")
	f.Add("codex\x00-c--no-daemon")
	f.Add("codex\x00--add-dir\x00/dir/one\x00--add-dir=/dir/two\x00--enable\x00featA\x00-c\x00foo=bar\x00-c\x00sandbox_mode=read-only\x00--unknown\x00fix bug")
	f.Add("")

	f.Fuzz(func(t *testing.T, raw string) {
		var cmd []string
		if raw != "" {
			cmd = strings.Split(raw, "\x00")
		}
		orig := slices.Clone(cmd)
		split := SplitRemoteLaunch(cmd)

		// Invariant 1: SplitRemoteLaunch must never mutate caller's slice.
		if !slices.Equal(cmd, orig) {
			t.Fatalf("SplitRemoteLaunch mutated input slice: got %q, want %q", cmd, orig)
		}

		// Invariant 2: Empty command always sets SkipRemote and leaves ExternalRemote false.
		if len(cmd) == 0 {
			if !split.SkipRemote || split.ExternalRemote {
				t.Fatalf("empty command: SkipRemote=%v ExternalRemote=%v", split.SkipRemote, split.ExternalRemote)
			}
			return
		}

		exp := oracleAnalyzeSplit(cmd)

		// Invariant 3: Independent token-level oracle for HasExternalRemoteFlag
		// (never using HasExternalRemoteFlag to test itself).
		gotHasExt := HasExternalRemoteFlag(cmd[1:])
		if gotHasExt != exp.externalRemote {
			t.Fatalf("HasExternalRemoteFlag(%q) = %v, oracle wants %v", cmd[1:], gotHasExt, exp.externalRemote)
		}
		if split.ExternalRemote != exp.externalRemote {
			t.Fatalf("SplitRemoteLaunch.ExternalRemote = %v, oracle wants %v (cmd=%q)", split.ExternalRemote, exp.externalRemote, cmd)
		}
		if split.SkipRemote != exp.skipRemote {
			t.Fatalf("SplitRemoteLaunch.SkipRemote = %v, oracle wants %v (cmd=%q)", split.SkipRemote, exp.skipRemote, cmd)
		}

		// Invariant 4: External --remote before `--` must always skip managed remote launch.
		if split.ExternalRemote && !split.SkipRemote {
			t.Fatalf("ExternalRemote=true but SkipRemote=false for %q", cmd)
		}

		// Invariant 5: When not skipped, standalone `--no-daemon` must never leak
		// and all non-sandbox flags, values (--add-dir, --enable, --disable,
		// --strict-config, -c, -m, -C, -p, -i, unknown flags) and positional
		// prompts / resume IDs must be faithfully preserved in ServerArgs / TUIArgs.
		if !split.SkipRemote {
			if oracleHasStandaloneNoDaemon(split.TUIArgs) {
				t.Fatalf("--no-daemon leaked into TUIArgs for %q -> %q", cmd, split.TUIArgs)
			}
			if oracleHasStandaloneNoDaemon(split.ServerArgs) {
				t.Fatalf("--no-daemon leaked into ServerArgs for %q -> %q", cmd, split.ServerArgs)
			}
			if len(split.ServerArgs) < len(exp.serverPrefix) || !slices.Equal(split.ServerArgs[:len(exp.serverPrefix)], exp.serverPrefix) {
				t.Fatalf("ServerArgs lost or altered non-sandbox flags for %q:\n  got:  %q\n  want prefix: %q",
					cmd, split.ServerArgs, exp.serverPrefix)
			}
			gotAddDirs, hasAddDirs := extractWritableRoots(t, split.ServerArgs[len(exp.serverPrefix):])
			if len(exp.addDirs) > 0 {
				wantAddDirs := make([]string, len(exp.addDirs))
				for i, d := range exp.addDirs {
					var b strings.Builder
					for _, r := range d {
						b.WriteRune(r)
					}
					wantAddDirs[i] = b.String()
				}
				if !hasAddDirs || !slices.Equal(gotAddDirs, wantAddDirs) {
					t.Fatalf("ServerArgs writable_roots = (%v, %q), want (true, %q) for %q",
						hasAddDirs, gotAddDirs, wantAddDirs, cmd)
				}
			} else if hasAddDirs {
				t.Fatalf("ServerArgs unexpectedly synthesized writable_roots %q for %q", gotAddDirs, cmd)
			}
			if !slices.Equal(split.TUIArgs, exp.tuiArgs) {
				t.Fatalf("TUIArgs mismatch for %q:\n  got:  %q\n  want: %q", cmd, split.TUIArgs, exp.tuiArgs)
			}
			if split.Model != exp.model || split.Cwd != exp.cwd ||
				split.ResumeID != exp.resumeID || split.HasPrompt != exp.hasPrompt || split.Prompt != exp.prompt {
				t.Fatalf("SplitRemoteLaunch metadata mismatch for %q:\n  got:  model=%q cwd=%q resume=%q hasPrompt=%v prompt=%q\n  want: model=%q cwd=%q resume=%q hasPrompt=%v prompt=%q",
					cmd,
					split.Model, split.Cwd, split.ResumeID, split.HasPrompt, split.Prompt,
					exp.model, exp.cwd, exp.resumeID, exp.hasPrompt, exp.prompt)
			}
		}

		// Invariant 6: WithoutOwnSandbox and WithoutOwnSandboxTopLevel must never
		// mutate input, must preserve EVERY non-sandbox flag/value/prompt/`--` tail
		// verbatim per the independent oracle, must not leak non-FullAccess sandbox
		// flags, and must not change ExternalRemote classification.
		stripped := WithoutOwnSandbox(cmd)
		if !slices.Equal(cmd, orig) {
			t.Fatalf("WithoutOwnSandbox mutated input slice: got %q, want %q", cmd, orig)
		}
		wantStripped := oracleWithoutOwnSandbox(cmd)
		if !slices.Equal(stripped, wantStripped) {
			t.Fatalf("WithoutOwnSandbox(%q) mismatch:\n  got:  %q\n  want: %q", cmd, stripped, wantStripped)
		}
		if HasExternalRemoteFlag(stripped[1:]) != exp.externalRemote || oracleHasExternalRemote(stripped[1:]) != exp.externalRemote {
			t.Fatalf("WithoutOwnSandbox changed ExternalRemote from %v for %q -> %q", exp.externalRemote, cmd, stripped)
		}

		top := WithoutOwnSandboxTopLevel(cmd)
		if !slices.Equal(cmd, orig) {
			t.Fatalf("WithoutOwnSandboxTopLevel mutated input slice: got %q, want %q", cmd, orig)
		}
		wantTop := wantStripped
		if !oracleHasSandboxFlag(cmd[1:]) {
			wantTop = slices.Insert(slices.Clone(wantStripped), 1, "-s", FullAccess)
		}
		if !slices.Equal(top, wantTop) {
			t.Fatalf("WithoutOwnSandboxTopLevel(%q) mismatch:\n  got:  %q\n  want: %q", cmd, top, wantTop)
		}
		if !oracleHasSandboxFlag(top[1:]) {
			t.Fatalf("WithoutOwnSandboxTopLevel(%q) lacks top-level -s/--sandbox flag: %q", cmd, top)
		}
		if HasExternalRemoteFlag(top[1:]) != exp.externalRemote || oracleHasExternalRemote(top[1:]) != exp.externalRemote {
			t.Fatalf("WithoutOwnSandboxTopLevel changed ExternalRemote from %v for %q -> %q", exp.externalRemote, cmd, top)
		}

		// No non-FullAccess sandbox flag or sandbox_mode config override may leak before `--`.
		assertNoOwnSandboxLeak := func(label string, args []string) {
			t.Helper()
			fullKV := "sandbox_mode=" + tomlString(FullAccess)
			for i := 1; i < len(args); i++ {
				arg := args[i]
				if arg == "--" {
					return
				}
				name, val, hasEq := strings.Cut(arg, "=")
				short := !strings.HasPrefix(arg, "--") && len(arg) > 2
				hasNext := !hasEq && i+1 < len(args) && args[i+1] != "--"
				switch {
				case (name == "-s" || name == "--sandbox") && hasEq:
					if val != FullAccess {
						t.Fatalf("%s leaked sandbox %q in %q (from %q)", label, arg, args, cmd)
					}
				case (name == "-s" || name == "--sandbox") && hasNext:
					if args[i+1] != FullAccess {
						t.Fatalf("%s leaked sandbox %q %q in %q (from %q)", label, arg, args[i+1], args, cmd)
					}
					i++
				case short && strings.HasPrefix(arg, "-s"):
					if arg[2:] != FullAccess {
						t.Fatalf("%s leaked attached sandbox %q in %q (from %q)", label, arg, args, cmd)
					}
				case (name == "-c" || name == "--config") && hasEq:
					if oracleIsSandboxModeKV(val) && val != fullKV {
						t.Fatalf("%s leaked config sandbox_mode %q in %q (from %q)", label, arg, args, cmd)
					}
				case (name == "-c" || name == "--config") && hasNext:
					if oracleIsSandboxModeKV(args[i+1]) && args[i+1] != fullKV {
						t.Fatalf("%s leaked config sandbox_mode %q %q in %q (from %q)", label, arg, args[i+1], args, cmd)
					}
					i++
				case short && strings.HasPrefix(arg, "-c"):
					if oracleIsSandboxModeKV(arg[2:]) && arg[2:] != fullKV {
						t.Fatalf("%s leaked attached config sandbox_mode %q in %q (from %q)", label, arg, args, cmd)
					}
				case oracleValueFlags[name] && hasNext:
					i++
				}
			}
		}
		assertNoOwnSandboxLeak("WithoutOwnSandbox", stripped)
		assertNoOwnSandboxLeak("WithoutOwnSandboxTopLevel", top)

		// Positional `--` tail must be preserved verbatim by WithoutOwnSandbox and WithoutOwnSandboxTopLevel.
		if wantTail, hasTail := oracleDoubleDashTail(cmd[1:]); hasTail {
			if gotTail, ok := oracleDoubleDashTail(stripped[1:]); !ok || !slices.Equal(gotTail, wantTail) {
				t.Fatalf("WithoutOwnSandbox lost `--` tail: got %q, want %q (cmd=%q)", gotTail, wantTail, cmd)
			}
			if gotTail, ok := oracleDoubleDashTail(top[1:]); !ok || !slices.Equal(gotTail, wantTail) {
				t.Fatalf("WithoutOwnSandboxTopLevel lost `--` tail: got %q, want %q (cmd=%q)", gotTail, wantTail, cmd)
			}
		}

		// Re-splitting WithoutOwnSandbox / WithoutOwnSandboxTopLevel must keep SkipRemote and launch metadata intact.
		splitStripped := SplitRemoteLaunch(stripped)
		splitTop := SplitRemoteLaunch(top)
		if splitStripped.SkipRemote != split.SkipRemote {
			t.Fatalf("WithoutOwnSandbox changed SkipRemote %v -> %v for %q", split.SkipRemote, splitStripped.SkipRemote, cmd)
		}
		if splitTop.SkipRemote != split.SkipRemote {
			t.Fatalf("WithoutOwnSandboxTopLevel changed SkipRemote %v -> %v for %q", split.SkipRemote, splitTop.SkipRemote, cmd)
		}
		if !split.SkipRemote {
			for _, check := range []struct {
				label string
				got   RemoteLaunchSplit
			}{
				{"WithoutOwnSandbox", splitStripped},
				{"WithoutOwnSandboxTopLevel", splitTop},
			} {
				if check.got.Model != split.Model ||
					check.got.Cwd != split.Cwd ||
					check.got.ServiceTier != split.ServiceTier ||
					check.got.ApprovalPolicy != split.ApprovalPolicy ||
					check.got.ResumeID != split.ResumeID ||
					check.got.HasPrompt != split.HasPrompt ||
					check.got.Prompt != split.Prompt {
					t.Fatalf("%s altered launch metadata for %q:\n  got:  %+v\n  want: %+v",
						check.label, cmd, check.got, split)
				}
				if !slices.Equal(check.got.TUIArgs, split.TUIArgs) {
					t.Fatalf("%s altered TUIArgs for %q: got %q, want %q", check.label, cmd, check.got.TUIArgs, split.TUIArgs)
				}
			}
		}
	})
}

func TestSplitRemoteLaunchFlagValueAndDoubleDashRegressions(t *testing.T) {
	cases := []struct {
		name           string
		cmd            []string
		wantExternal   bool
		wantSkip       bool
		wantDoubleDash bool
	}{
		{
			name:         "sandbox value is --remote",
			cmd:          []string{"codex", "-s", "--remote"},
			wantExternal: false,
			wantSkip:     false,
		},
		{
			name:           "dangling -s before -- preserves end-of-options separator",
			cmd:            []string{"codex", "-s", "--", "--remote"},
			wantExternal:   false,
			wantSkip:       false,
			wantDoubleDash: true,
		},
		{
			name:           "dangling --sandbox before -- preserves end-of-options separator",
			cmd:            []string{"codex", "--sandbox", "--", "--remote"},
			wantExternal:   false,
			wantSkip:       false,
			wantDoubleDash: true,
		},
		{
			name:           "dangling -c before -- preserves end-of-options separator",
			cmd:            []string{"codex", "-c", "--", "--remote"},
			wantExternal:   false,
			wantSkip:       false,
			wantDoubleDash: true,
		},
		{
			name:         "model value is -s followed by real --remote",
			cmd:          []string{"codex", "-m", "-s", "--remote"},
			wantExternal: true,
			wantSkip:     true,
		},
		{
			name:         "approval value is --remote",
			cmd:          []string{"codex", "-a", "--remote"},
			wantExternal: false,
			wantSkip:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := oracleHasExternalRemote(tc.cmd[1:]); got != tc.wantExternal {
				t.Fatalf("oracleHasExternalRemote(%q) = %v, want %v", tc.cmd[1:], got, tc.wantExternal)
			}
			if got := HasExternalRemoteFlag(tc.cmd[1:]); got != tc.wantExternal {
				t.Fatalf("HasExternalRemoteFlag(%q) = %v, want %v", tc.cmd[1:], got, tc.wantExternal)
			}
			split := SplitRemoteLaunch(tc.cmd)
			if split.ExternalRemote != tc.wantExternal || split.SkipRemote != tc.wantSkip {
				t.Fatalf("SplitRemoteLaunch(%q) = (ExternalRemote=%v, SkipRemote=%v), want (%v, %v)",
					tc.cmd, split.ExternalRemote, split.SkipRemote, tc.wantExternal, tc.wantSkip)
			}
			stripped := WithoutOwnSandbox(tc.cmd)
			if got := HasExternalRemoteFlag(stripped[1:]); got != tc.wantExternal {
				t.Fatalf("WithoutOwnSandbox(%q) -> %q changed HasExternalRemoteFlag to %v, want %v",
					tc.cmd, stripped, got, tc.wantExternal)
			}
			top := WithoutOwnSandboxTopLevel(tc.cmd)
			if got := HasExternalRemoteFlag(top[1:]); got != tc.wantExternal {
				t.Fatalf("WithoutOwnSandboxTopLevel(%q) -> %q changed HasExternalRemoteFlag to %v, want %v",
					tc.cmd, top, got, tc.wantExternal)
			}
			if tc.wantDoubleDash {
				idx := slices.Index(stripped, "--")
				if idx < 0 || idx+1 >= len(stripped) || stripped[idx+1] != "--remote" {
					t.Fatalf("WithoutOwnSandbox(%q) -> %q did not preserve '-- --remote'", tc.cmd, stripped)
				}
			}
		})
	}
}

func TestSplitRemoteLaunchAndWithoutOwnSandboxPreserveNonSandboxFlags(t *testing.T) {
	cmd := []string{
		"codex",
		"--model", "o3",
		"--add-dir", "/extra/one",
		"--add-dir=/extra/two",
		"--enable", "feat_alpha",
		"--disable=feat_beta",
		"--strict-config",
		"-c", `service_tier="fast"`,
		"-c", "sandbox_mode=read-only",
		"-cfoo=bar",
		"-s", "workspace-write",
		"-C", "/work/repo",
		"--profile", "dev",
		"--custom-flag",
		"ship the fix",
	}

	split := SplitRemoteLaunch(cmd)
	if split.SkipRemote || split.ExternalRemote {
		t.Fatalf("unexpected skip/external: %+v", split)
	}
	wantServerPrefix := []string{
		"--enable", "feat_alpha",
		"--disable", "feat_beta",
		"--strict-config",
		"-c", `service_tier="fast"`,
		"-c", "sandbox_mode=read-only",
		"-c", "foo=bar",
	}
	if len(split.ServerArgs) < len(wantServerPrefix) || !slices.Equal(split.ServerArgs[:len(wantServerPrefix)], wantServerPrefix) {
		t.Fatalf("ServerArgs prefix mismatch:\n  got:  %q\n  want: %q", split.ServerArgs, wantServerPrefix)
	}
	gotDirs, ok := extractWritableRoots(t, split.ServerArgs)
	if !ok || !slices.Equal(gotDirs, []string{"/extra/one", "/extra/two"}) {
		t.Fatalf("writable_roots = (%v, %q), want (true, [/extra/one /extra/two])", ok, gotDirs)
	}
	wantTUI := []string{"--model", "o3", "-C", "/work/repo", "--profile", "dev", "--custom-flag"}
	if !slices.Equal(split.TUIArgs, wantTUI) {
		t.Fatalf("TUIArgs = %q, want %q", split.TUIArgs, wantTUI)
	}
	if !split.HasPrompt || split.Prompt != "ship the fix" {
		t.Fatalf("Prompt = (%v, %q), want (true, %q)", split.HasPrompt, split.Prompt, "ship the fix")
	}

	stripped := WithoutOwnSandbox(cmd)
	wantStripped := []string{
		"codex",
		"-c", `sandbox_mode="danger-full-access"`,
		"--model", "o3",
		"--add-dir", "/extra/one",
		"--add-dir=/extra/two",
		"--enable", "feat_alpha",
		"--disable=feat_beta",
		"--strict-config",
		"-c", `service_tier="fast"`,
		"-c", `sandbox_mode="danger-full-access"`,
		"-cfoo=bar",
		"-s", FullAccess,
		"-C", "/work/repo",
		"--profile", "dev",
		"--custom-flag",
		"ship the fix",
	}
	if !slices.Equal(stripped, wantStripped) {
		t.Fatalf("WithoutOwnSandbox mismatch:\n  got:  %q\n  want: %q", stripped, wantStripped)
	}
}

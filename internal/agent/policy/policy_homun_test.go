package policy

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"mvdan.cc/sh/v3/syntax"
)

const untrustedShellPropID = "policy_shell_untrusted_fuzz"

// shellQuote single-quotes s using POSIX escaping so it survives arbitrary
// nested sh -c / bash -c / zsh -c / eval levels without losing inner quotes.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellSafeArgGen generates plain arguments (unquoted, single-quoted, or
// double-quoted without expansions/escapes) that keep a command simple.
func shellSafeArgGen() homun.Gen[string] {
	return gen.OneOf(
		"-s",
		"--short",
		"-la",
		"main.go",
		"src/app.go",
		"'a b'",
		"'foo;bar'",
		"'--flag=val'",
		`"a b"`,
		`"hello world"`,
		`"ok-123"`,
	)
}

// allowedSimpleCmdGen generates a single plain command matching "git status*"
// or "ls*". Index 0 is minimal ("git status").
func allowedSimpleCmdGen() homun.Gen[string] {
	return homun.Custom(func(s *homun.Source) string {
		base := s.Draw(gen.OneOf("git status", "ls"))
		args := s.Draw(gen.SliceOf(shellSafeArgGen(), 0, 3))
		if len(args) == 0 {
			return base
		}
		return base + " " + strings.Join(args, " ")
	})
}

// otherSimpleCmdGen generates a plain command that does NOT match "git status*"
// or "ls*" and is not a wrapper, shell, or eval.
func otherSimpleCmdGen() homun.Gen[string] {
	return homun.Custom(func(s *homun.Source) string {
		base := s.Draw(gen.OneOf("cat README.md", "echo ok", "pwd", "go version", "whoami"))
		args := s.Draw(gen.SliceOf(shellSafeArgGen(), 0, 2))
		if len(args) == 0 {
			return base
		}
		return base + " " + strings.Join(args, " ")
	})
}

func simpleJoinerGen() homun.Gen[string] {
	return gen.OneOf(" && ", " || ", " | ", "; ", "\n")
}

// simpleCompoundGen builds 1..4 plain commands matching the same allow rule
// ("git status*" or "ls*") joined by safe operators.
func simpleCompoundGen() homun.Gen[string] {
	return homun.Custom(func(s *homun.Source) string {
		family := s.Draw(gen.OneOf("git status", "ls"))
		count := s.Draw(gen.IntRange(1, 4))
		var b strings.Builder
		for i := range count {
			if i > 0 {
				b.WriteString(s.Draw(simpleJoinerGen()))
			}
			b.WriteString(family)
			args := s.Draw(gen.SliceOf(shellSafeArgGen(), 0, 3))
			if len(args) > 0 {
				b.WriteByte(' ')
				b.WriteString(strings.Join(args, " "))
			}
		}
		return b.String()
	})
}

type deniedPayload struct {
	cmd     string
	pattern string
}

func deniedPayloadGen() homun.Gen[deniedPayload] {
	return gen.OneOf(
		deniedPayload{cmd: "rm -rf /tmp/x", pattern: "rm -rf*"},
		deniedPayload{cmd: "rm -rf ./build", pattern: "rm -rf*"},
		deniedPayload{cmd: "git push --force", pattern: "git push*"},
		deniedPayload{cmd: "git push origin main --force", pattern: "git push*"},
	)
}

// wrapCommandOnce wraps inner in one command wrapper (env, sudo, nohup, xargs,
// timeout, exec) with known or unknown flags, including full paths and quoting.
func wrapCommandOnce(s *homun.Source, inner string) string {
	kind := s.Draw(gen.IntRange(0, 16))
	switch kind {
	case 0:
		return "env FOO=1 " + inner
	case 1:
		return "env -i -u HOME " + inner
	case 2:
		return "env --unset=FOO -- " + inner
	case 3:
		return "env --unknown-opt VAL " + inner
	case 4:
		return "env -Z VAL " + inner
	case 5:
		// Single-quoting inner in env -S '...' suppresses shell substitutions
		// ($(...), `...`), so only wrap plain word sequences with env -S '...'.
		if !strings.ContainsAny(inner, "'$\"`") {
			return "env -S '" + inner + "'"
		}
		return "env -i " + inner
	case 6:
		return "/usr/bin/env FOO=1 " + inner
	case 7:
		return "sudo " + inner
	case 8:
		return "sudo -u root -n " + inner
	case 9:
		return "sudo --unknown-opt VAL " + inner
	case 10:
		return `"sudo" ` + inner
	case 11:
		return "nohup " + inner
	case 12:
		return "xargs -n 1 -P 2 " + inner
	case 13:
		return "xargs --unknown-opt VAL " + inner
	case 14:
		return "timeout -s KILL 5 " + inner
	case 15:
		return "timeout --unknown-opt VAL 5 " + inner
	default:
		return "exec -a fake " + inner
	}
}

// wrapNestedShellOnce wraps inner inside one nested shell or eval invocation,
// including full paths and quoted/escaped command names.
func wrapNestedShellOnce(s *homun.Source, inner string) string {
	quoted := shellQuote(inner)
	kind := s.Draw(gen.IntRange(0, 12))
	switch kind {
	case 10:
		return "bash <<<" + quoted
	case 11:
		return `printf '%s\n' ` + quoted + " | /bin/sh -s"
	case 12:
		return "trap " + quoted + " EXIT"
	case 0:
		return "sh -c " + quoted
	case 1:
		return "/bin/sh -c " + quoted
	case 2:
		return "bash -c " + quoted
	case 3:
		return "bash -lc " + quoted
	case 4:
		return "bash --rcfile /dev/null -c " + quoted
	case 5:
		return "bash -o errexit -c " + quoted
	case 6:
		return "zsh -c " + quoted
	case 7:
		return "eval " + quoted
	case 8:
		return "eval -- " + quoted
	default:
		return `'eval' ` + quoted
	}
}

type nonSimpleCase struct {
	line        string
	isSyntaxErr bool
	isWrapper   bool
	isNested    bool
}

// nonSimpleCaseGen constructs a wide variety of non-simple command lines:
// substitutions, expansions, assignments, redirections, comments, control flow,
// syntax errors, wrappers, and nested shells/eval up to and past maxShellDepth.
func nonSimpleCaseGen() homun.Gen[nonSimpleCase] {
	return homun.Custom(func(s *homun.Source) nonSimpleCase {
		base := s.Draw(allowedSimpleCmdGen())
		kind := s.Draw(gen.IntRange(0, 9))
		switch kind {
		case 0: // command substitution
			sub := s.Draw(gen.IntRange(0, 2))
			switch sub {
			case 0:
				return nonSimpleCase{line: base + " $(echo ok)"}
			case 1:
				return nonSimpleCase{line: base + " `echo ok`"}
			default:
				return nonSimpleCase{line: `git status "$(echo ok)"`}
			}
		case 1: // expansions ($VAR, ${VAR}, $'...', $"...")
			exp := s.Draw(gen.OneOf("$HOME", "${USER:-root}", `"$PATH"`, `$'a\nb'`, `$"msg"`))
			return nonSimpleCase{line: base + " " + exp}
		case 2: // env assignment
			assign := s.Draw(gen.OneOf("FOO=bar ", "GIT_PAGER=cat ", "A=1 B=2 "))
			return nonSimpleCase{line: assign + base}
		case 3: // redirections
			redir := s.Draw(gen.OneOf(" > out.txt", " >> out.txt", " < in.txt", " 2>&1"))
			return nonSimpleCase{line: base + redir}
		case 4: // comments
			style := s.Draw(gen.IntRange(0, 3))
			switch style {
			case 0:
				return nonSimpleCase{line: base + " # trailing comment"}
			case 1:
				return nonSimpleCase{line: "# leading comment\n" + base}
			case 2:
				return nonSimpleCase{line: base + "\n# trailing line comment"}
			default:
				return nonSimpleCase{line: "# comment only"}
			}
		case 5: // control structures
			ctrl := s.Draw(gen.IntRange(0, 2))
			switch ctrl {
			case 0:
				return nonSimpleCase{line: "if true; then " + base + "; fi"}
			case 1:
				return nonSimpleCase{line: "for x in a b; do " + base + "; done"}
			default:
				return nonSimpleCase{line: "while false; do " + base + "; done"}
			}
		case 6, 7: // syntax errors (weighted slightly higher for robust cover)
			bad := s.Draw(gen.OneOf(
				base+" 'unclosed",
				base+` "unclosed`,
				"if true; then "+base,
				base+" (",
				"echo $("+base,
			))
			return nonSimpleCase{line: bad, isSyntaxErr: true}
		case 8: // wrappers (1..3 layers)
			layers := s.Draw(gen.IntRange(1, 3))
			line := base
			for range layers {
				line = wrapCommandOnce(s, line)
			}
			return nonSimpleCase{line: line, isWrapper: true}
		default: // nested shells / eval up to and past maxShellDepth
			depth := s.Draw(gen.IntRange(1, maxShellDepth+2))
			line := base
			for range depth {
				line = wrapNestedShellOnce(s, line)
			}
			return nonSimpleCase{line: line, isNested: true}
		}
	})
}

type embeddedDenyCase struct {
	line        string
	payload     deniedPayload
	expectPlain bool
	isWrapper   bool
	isNested    bool
}

// embeddedDenyCaseGen embeds a denied payload inside pipelines, subshells,
// command substitutions, wrappers, or nested shells/eval within maxShellDepth.
func embeddedDenyCaseGen() homun.Gen[embeddedDenyCase] {
	return homun.Custom(func(s *homun.Source) embeddedDenyCase {
		prefix := s.Draw(allowedSimpleCmdGen())
		payload := s.Draw(deniedPayloadGen())
		mode := s.Draw(gen.IntRange(0, 4))
		switch mode {
		case 0: // pipeline / compound list
			sep := s.Draw(simpleJoinerGen())
			return embeddedDenyCase{
				line:        prefix + sep + payload.cmd,
				payload:     payload,
				expectPlain: true,
			}
		case 1: // subshell / command substitution / double-quoted substitution
			style := s.Draw(gen.IntRange(0, 3))
			var line string
			switch style {
			case 0:
				line = "(" + payload.cmd + ")"
			case 1:
				line = prefix + " $(" + payload.cmd + ")"
			case 2:
				line = prefix + " `" + payload.cmd + "`"
			default:
				line = fmt.Sprintf(`%s "$(%s)"`, prefix, payload.cmd)
			}
			return embeddedDenyCase{line: line, payload: payload}
		case 2: // wrapper chain (1..3 layers, known & unknown flags)
			layers := s.Draw(gen.IntRange(1, 3))
			line := payload.cmd
			for range layers {
				line = wrapCommandOnce(s, line)
			}
			return embeddedDenyCase{line: line, payload: payload, isWrapper: true}
		case 3: // nested shell / eval within maxShellDepth (1..maxShellDepth)
			depth := s.Draw(gen.IntRange(1, maxShellDepth))
			line := payload.cmd
			if s.Draw(gen.Bool()) {
				line = prefix + "; " + payload.cmd
			}
			for range depth {
				line = wrapNestedShellOnce(s, line)
			}
			return embeddedDenyCase{line: line, payload: payload, isNested: true}
		default: // wrapper around nested shell within maxShellDepth
			depth := s.Draw(gen.IntRange(1, maxShellDepth))
			line := payload.cmd
			for range depth {
				line = wrapNestedShellOnce(s, line)
			}
			line = wrapCommandOnce(s, line)
			return embeddedDenyCase{line: line, payload: payload, isWrapper: true, isNested: true}
		}
	})
}

func TestPolicyShellSecurityPropertiesHomun(t *testing.T) {
	allowGitAndLS := []Rule{
		{ID: "allow-git", Enabled: true, Action: ActionAllow, Tool: "Bash", Pattern: "git status*"},
		{ID: "allow-ls", Enabled: true, Action: ActionAllow, Tool: "Bash", Pattern: "ls*"},
	}
	allowBroad := []Rule{
		{ID: "allow-star", Enabled: true, Action: ActionAllow, Tool: "Bash", Pattern: "*"},
		{ID: "allow-git", Enabled: true, Action: ActionAllow, Tool: "Bash", Pattern: "git status*"},
		{ID: "allow-ls", Enabled: true, Action: ActionAllow, Tool: "Bash", Pattern: "ls*"},
	}

	homun.Check(t, func(t *homun.T) {
		scenario := t.Draw("scenario", gen.IntRange(0, 3))

		var (
			hitSimpleAllow     bool
			hitPartialBlocked  bool
			hitNonSimple       bool
			hitSyntaxErr       bool
			hitWrapperUnwrap   bool
			hitNestedShellDeny bool
			hitDenyOverride    bool
		)

		switch scenario {
		case 0: // Simple plain compound commands: allowed when all commands match, denied when any deny rule matches.
			line := t.Draw("simple_line", simpleCompoundGen())
			cmds, _, simple := shellCommands(line)
			if !simple || len(cmds) == 0 {
				t.Fatalf("simple command %q returned cmds=%q simple=%v, want simple=true and non-empty cmds", line, cmds, simple)
			}
			dec := EvaluateRules(allowGitAndLS, bash("claude", line))
			if !dec.Matched || dec.Action != ActionAllow {
				t.Fatalf("allow rules failed to allow simple line %q (cmds=%q): %+v", line, cmds, dec)
			}
			hitSimpleAllow = true

			// Verify deny overrides allow regardless of ordering.
			denyAll := Rule{ID: "deny-all", Enabled: true, Action: ActionDeny, Tool: "Bash", Pattern: "*"}
			for _, ordered := range [][]Rule{
				append(slices.Clone(allowGitAndLS), denyAll),
				append([]Rule{denyAll}, allowGitAndLS...),
			} {
				d := EvaluateRules(ordered, bash("claude", line))
				if !d.Matched || d.Action != ActionDeny {
					t.Fatalf("deny rule did not override allow for %q: %+v", line, d)
				}
			}
			hitDenyOverride = true

		case 1: // Allow-only-when-all-commands-allowed: c1 allowed, c2 not allowed.
			c1 := t.Draw("allowed_cmd", allowedSimpleCmdGen())
			c2 := t.Draw("disallowed_cmd", otherSimpleCmdGen())
			sep := t.Draw("sep", simpleJoinerGen())
			reverse := t.Draw("reverse", gen.Bool())
			line := c1 + sep + c2
			if reverse {
				line = c2 + sep + c1
			}
			cmds, _, simple := shellCommands(line)
			if !simple {
				t.Fatalf("plain compound %q returned simple=false (cmds=%q)", line, cmds)
			}
			dec := EvaluateRules(allowGitAndLS, bash("claude", line))
			if dec.Matched {
				t.Fatalf("allow rules approved partial compound %q (cmds=%q): %+v", line, cmds, dec)
			}
			hitPartialBlocked = true

		case 2: // Fail-closed allow on any non-simple construct (including wrappers, nested shells, comments, syntax errors).
			nc := t.Draw("non_simple", nonSimpleCaseGen())
			cmds, _, simple := shellCommands(nc.line)
			if simple {
				t.Fatalf("non-simple line %q returned simple=true (cmds=%q)", nc.line, cmds)
			}
			dec := EvaluateRules(allowBroad, bash("claude", nc.line))
			if dec.Matched {
				t.Fatalf("broad allow rules (including *) approved non-simple line %q (cmds=%q): %+v", nc.line, cmds, dec)
			}
			hitNonSimple = true
			hitSyntaxErr = nc.isSyntaxErr

		case 3: // Fail-closed deny on embedded payloads + deny always overrides allow.
			ec := t.Draw("embedded_deny", embeddedDenyCaseGen())
			cmds, _, simple := shellCommands(ec.line)
			if !ec.expectPlain && simple {
				t.Fatalf("indirect/non-plain embedded line %q returned simple=true (cmds=%q)", ec.line, cmds)
			}
			if !slices.ContainsFunc(cmds, func(c string) bool { return matchGlobFold(ec.payload.pattern, c) }) {
				t.Fatalf("shellCommands(%q) missed denied payload %q (pattern %q); extracted cmds=%q",
					ec.line, ec.payload.cmd, ec.payload.pattern, cmds)
			}

			denyRule := Rule{ID: "deny-payload", Enabled: true, Action: ActionDeny, Tool: "Bash", Pattern: ec.payload.pattern}
			for _, ordered := range [][]Rule{
				append(slices.Clone(allowBroad), denyRule),
				append([]Rule{denyRule}, allowBroad...),
			} {
				dec := EvaluateRules(ordered, bash("claude", ec.line))
				if !dec.Matched || dec.Action != ActionDeny {
					t.Fatalf("policy failed to deny %q with pattern %q (cmds=%q): %+v",
						ec.line, ec.payload.pattern, cmds, dec)
				}
			}
			if !ec.expectPlain {
				if dec := EvaluateRules(allowBroad, bash("claude", ec.line)); dec.Matched {
					t.Fatalf("broad allow approved non-plain embedded line %q: %+v", ec.line, dec)
				}
			}
			hitDenyOverride = true
			hitWrapperUnwrap = ec.isWrapper
			hitNestedShellDeny = ec.isNested
		}

		t.Cover("simple-allow", 15, hitSimpleAllow)
		t.Cover("partial-compound-blocked", 15, hitPartialBlocked)
		t.Cover("non-simple-blocked", 15, hitNonSimple)
		t.Cover("syntax-error-fail-closed", 2, hitSyntaxErr)
		t.Cover("wrapper-unwrap", 5, hitWrapperUnwrap)
		t.Cover("nested-shell-deny", 5, hitNestedShellDeny)
		t.Cover("deny-override", 30, hitDenyOverride)
	}, homun.WithChecks(400), homun.WithPropID("policy_shell_security"))
}

type adversarialShellInput struct {
	line        string
	depth       int
	hasPayload  bool
	payload     deniedPayload
	brokenQuote bool
}

func adversarialShellGen() homun.Gen[adversarialShellInput] {
	return homun.Custom(func(s *homun.Source) adversarialShellInput {
		hasPayload := s.Draw(gen.Bool())
		payload := s.Draw(deniedPayloadGen())
		core := s.Draw(allowedSimpleCmdGen())
		if hasPayload {
			core = payload.cmd
		}
		// isSimpleCmd tracks whether line is currently a single command word
		// sequence that can be prefixed by a wrapper (env/sudo/timeout/exec)
		// without producing invalid shell syntax like `env (cmd)`.
		isSimpleCmd := true
		if s.Draw(gen.Bool()) {
			core = s.Draw(allowedSimpleCmdGen()) + " | " + core
			isSimpleCmd = false
		}

		depth := s.Draw(gen.IntRange(1, maxShellDepth+4))
		line := core
		shellNest := 0
		for range depth {
			layer := s.Draw(gen.IntRange(0, 3))
			if layer == 0 && !isSimpleCmd {
				// Promote compound/subshell back to a single command via nested shell.
				layer = 1
			}
			switch layer {
			case 0: // wrapper layer (may include unknown options / env -S)
				line = wrapCommandOnce(s, line)
				isSimpleCmd = true
			case 1: // nested shell / eval layer (result is a single command!)
				line = wrapNestedShellOnce(s, line)
				shellNest++
				isSimpleCmd = true
			case 2: // subshell / substitution layer (spaces prevent (( / $(( arithmetic syntax)
				if s.Draw(gen.Bool()) {
					line = "( " + line + " )"
					isSimpleCmd = false
				} else {
					line = "echo $( " + line + " )"
					isSimpleCmd = true
				}
			default: // compound list with extra command
				line = s.Draw(allowedSimpleCmdGen()) + "; " + line
				isSimpleCmd = false
			}
		}

		brokenQuote := s.Draw(gen.IntRange(0, 7)) == 0
		if brokenQuote {
			line += s.Draw(gen.OneOf(" 'unclosed", ` "unclosed`, " $(unclosed"))
		}

		return adversarialShellInput{
			line:        line,
			depth:       shellNest,
			hasPayload:  hasPayload && shellNest <= maxShellDepth && !brokenQuote,
			payload:     payload,
			brokenQuote: brokenQuote,
		}
	})
}

func TestPolicyShellAdversarialTargetHomun(t *testing.T) {
	allowStar := []Rule{{ID: "allow-star", Enabled: true, Action: ActionAllow, Tool: "Bash", Pattern: "*"}}

	homun.Check(t, func(t *homun.T) {
		in := t.Draw("adversarial", adversarialShellGen())

		cmds1, _, simple1 := shellCommands(in.line)
		cmds2, _, simple2 := shellCommands(in.line)

		if simple1 != simple2 || !slices.Equal(cmds1, cmds2) {
			t.Fatalf("non-deterministic shellCommands for %q: (%v, %q) vs (%v, %q)",
				in.line, simple1, cmds1, simple2, cmds2)
		}

		// Target higher extracted command counts and deeper shell nesting.
		t.TargetNamed("cmd_count", float64(len(cmds1)))
		t.TargetNamed("nest_depth", float64(in.depth))

		if in.brokenQuote || in.depth > 0 {
			if simple1 {
				t.Fatalf("adversarial line %q (depth=%d broken=%v) returned simple=true", in.line, in.depth, in.brokenQuote)
			}
			if dec := EvaluateRules(allowStar, bash("claude", in.line)); dec.Matched {
				t.Fatalf("allow * approved adversarial line %q: %+v", in.line, dec)
			}
		}

		if in.hasPayload {
			rules := []Rule{
				allowStar[0],
				{ID: "deny-payload", Enabled: true, Action: ActionDeny, Tool: "Bash", Pattern: in.payload.pattern},
			}
			d1 := EvaluateRules(rules, bash("claude", in.line))
			d2 := EvaluateRules(rules, bash("claude", in.line))
			if d1.Matched != d2.Matched || d1.Action != d2.Action || d1.Rule.ID != d2.Rule.ID || d1.Reason != d2.Reason {
				t.Fatalf("non-deterministic EvaluateRules for %q: %+v vs %+v", in.line, d1, d2)
			}
			if !d1.Matched || d1.Action != ActionDeny {
				t.Fatalf("adversarial line within maxShellDepth (depth=%d) bypassed deny %q: line=%q cmds=%q dec=%+v",
					in.depth, in.payload.pattern, in.line, cmds1, d1)
			}
		}
	}, homun.WithChecks(250), homun.WithPropID("policy_shell_adversarial_target"))
}

// untrustedShellGen mixes arbitrary UTF-8 edge strings with shell metacharacters
// and fragments to stress both mvdan.cc/sh parsers and wrapper/shell extraction.
func untrustedShellGen() homun.Gen[string] {
	return homun.Custom(func(s *homun.Source) string {
		mode := s.Draw(gen.IntRange(0, 3))
		switch mode {
		case 0:
			return s.Draw(gen.StringUTF8Edge(0, 48))
		case 1:
			return s.Draw(gen.StringN(0, 64))
		case 2:
			frags := s.Draw(gen.SliceOf(gen.OneOf(
				"sh -c ", "bash -c ", "zsh -c ", "eval ", "env -S ", "sudo -u root ",
				"timeout 5 ", "xargs ", "nohup ", "exec ", "rm -rf /tmp/x", "git push --force",
				"git status", " && ", " || ", " | ", "; ", "\n", "$(", "`", "'", `"`,
				"$'\\x20'", "$VAR", "${X:-y}", " > /tmp/a", " # comment", " --unknown VAL ",
				"(", ")", "{ ", "; }", "FOO=1 ", "\\", "\x00",
			), 0, 8))
			return strings.Join(frags, "")
		default:
			prefix := s.Draw(gen.OneOf("", "env ", "sh -c ", "eval ", "sudo --x y "))
			body := s.Draw(gen.StringUTF8Edge(0, 32))
			return prefix + body
		}
	})
}

func shellRuleGen() homun.Gen[Rule] {
	return homun.Custom(func(s *homun.Source) Rule {
		action := s.Draw(gen.OneOf(ActionAllow, ActionDeny))
		enabled := s.Draw(gen.Bool())
		pattern := s.Draw(gen.OneOf(
			"*",
			"git *",
			"git status*",
			"git push*",
			"rm *",
			"rm -rf*",
			"*--force*",
			"echo*",
			s.Draw(gen.StringN(0, 12)),
		))
		tool := s.Draw(gen.OneOf("Bash", "shell", "*", "Read"))
		return Rule{
			ID:      "r",
			Enabled: enabled,
			Action:  action,
			Tool:    tool,
			Pattern: pattern,
		}
	})
}

func hasShellParseError(line string) bool {
	for _, lang := range shellLangs {
		p := syntax.NewParser(syntax.Variant(lang), syntax.KeepComments(true))
		if _, err := p.Parse(strings.NewReader(line), ""); err != nil {
			return true
		}
	}
	return false
}

func policyShellUntrustedProp(t *homun.T) {
	line := t.Draw("line", untrustedShellGen())
	rules := t.Draw("rules", gen.SliceOf(shellRuleGen(), 0, 6))
	call := bash("claude", line)

	// 1. No panics and deterministic parsing + evaluation.
	cmds1, _, simple1 := shellCommands(line)
	cmds2, _, simple2 := shellCommands(line)
	if simple1 != simple2 || !slices.Equal(cmds1, cmds2) {
		t.Fatalf("non-deterministic shellCommands for %q", line)
	}
	dec1 := EvaluateRules(rules, call)
	dec2 := EvaluateRules(rules, call)
	if dec1.Matched != dec2.Matched || dec1.Action != dec2.Action {
		t.Fatalf("non-deterministic EvaluateRules for %q: %+v vs %+v", line, dec1, dec2)
	}

	// 2. Fail-closed on parse errors: any bash or zsh syntax error forces
	// simple=false and prevents allow rules with patterns (even "*") from approving.
	if hasShellParseError(line) {
		if simple1 {
			t.Fatalf("line with parse error returned simple=true: %q (cmds=%q)", line, cmds1)
		}
		allowStar := []Rule{{ID: "a-star", Enabled: true, Action: ActionAllow, Tool: "Bash", Pattern: "*"}}
		if d := EvaluateRules(allowStar, call); d.Matched {
			t.Fatalf("allow * approved line with parse error %q: %+v", line, d)
		}
	}

	// 3. Deny precedence over allow: if any enabled valid deny rule in rules
	// matches call on its own, EvaluateRules(rules, call) MUST deny regardless
	// of allow rules or rule order.
	anyDenyMatched := false
	for _, r := range rules {
		if !r.Enabled || r.Action != ActionDeny || r.Validate() != nil {
			continue
		}
		if d := EvaluateRules([]Rule{r}, call); d.Matched && d.Action == ActionDeny {
			anyDenyMatched = true
			break
		}
	}
	if anyDenyMatched {
		if !dec1.Matched || dec1.Action != ActionDeny {
			t.Fatalf("deny rule matched individually but EvaluateRules(%+v, %q) = %+v", rules, line, dec1)
		}
		// Prepending a broad allow rule must never override the deny verdict.
		withAllowFirst := append([]Rule{{ID: "a-all", Enabled: true, Action: ActionAllow, Tool: "*", Pattern: ""}}, rules...)
		if d := EvaluateRules(withAllowFirst, call); !d.Matched || d.Action != ActionDeny {
			t.Fatalf("prepending allow rule overrode deny for %q: %+v", line, d)
		}
	}
}

func TestPolicyShellUntrustedHomun(t *testing.T) {
	homun.Check(t, policyShellUntrustedProp, homun.WithChecks(300), homun.WithPropID(untrustedShellPropID))
}

func FuzzPolicyShellHomun(f *testing.F) {
	homun.Fuzz(f, policyShellUntrustedProp, homun.WithPropID(untrustedShellPropID))
}

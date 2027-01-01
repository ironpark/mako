package policy

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggrep/regexp"
)

// The lines the review found past the rules: a $'...' that hides a second
// command from a reader that takes it for '...', and commands in a
// substitution in double quotes. bash runs both commands of each.
func TestShellRulesReadAsBashDoes(t *testing.T) {
	ansi := `git status $'\'' ; rm -rf ~ # '`
	allow := []Rule{{ID: "a", Enabled: true, Action: ActionAllow, Tool: "Bash", Pattern: "git status*"}}
	if d := EvaluateRules(allow, bash("claude", ansi)); d.Matched {
		t.Errorf("allow git status* allowed %q: %+v", ansi, d)
	}
	rm := []Rule{{ID: "rm", Enabled: true, Action: ActionDeny, Tool: "Bash", Pattern: "rm -rf*"}}
	if d := EvaluateRules(rm, bash("claude", ansi)); !d.Matched || d.Action != ActionDeny {
		t.Errorf("deny rm -rf* missed %q: %+v", ansi, d)
	}
	push := []Rule{{ID: "p", Enabled: true, Action: ActionDeny, Tool: "Bash", Pattern: "git push*"}}
	exact := []Rule{{ID: "x", Enabled: true, Action: ActionDeny, Tool: "Bash", Pattern: "git push"}}
	for _, c := range []struct {
		rules []Rule
		line  string
	}{
		{push, `echo "$(echo ok; git push)"`},
		{exact, `echo "$(git push)"`},
		{exact, "echo \"`git push`\""},
		{push, `echo "${x:-$(git push)}"`},
		{push, `x=$(git push) true`},
		{push, "cat <<EOF\n$(git push)\nEOF"},
		{exact, `$'git\x20push'`},
		{exact, `"git" push`},
		{exact, `g\it push`},
		{push, `eval "git push origin"`},
		{push, `bash -lc 'echo ok; git push'`},
		{push, `env GIT_TRACE=1 git push`},
		{push, `sudo -u me git push`},
		{push, `f() { git push; }; f`},
		{push, "if true; then git push; fi"},
		{push, "git push\necho \"unclosed"},
	} {
		if d := EvaluateRules(c.rules, bash("claude", c.line)); !d.Matched || d.Action != ActionDeny {
			t.Errorf("deny %s missed %q: %+v", c.rules[0].Pattern, c.line, d)
		}
		if d := EvaluateRules(allow, bash("claude", c.line)); d.Matched {
			t.Errorf("allow git status* allowed %q: %+v", c.line, d)
		}
	}
	for _, line := range []string{
		"git status # ; rm -rf ~",
		"git status\n# trailing line comment",
		"# comment only",
		"GIT_PAGER='sh -c id' git status",
		"git status $HOME",
		"git status ${x}",
		"git status \"$x\"",
		"git status $\"x\"",
		"git status |& cat",
		"! git status",
		"ls *(e:'rm -rf ~':)",
		"cat =(rm -rf ~)",
		"bash -c 'git status $(rm -rf ~)'",
	} {
		if d := EvaluateRules(allow, bash("claude", line)); d.Matched {
			t.Errorf("allow git status* allowed %q: %+v", line, d)
		}
	}
	for _, line := range []string{"git status", "git status -s && git status --short", "git status 'a b' \"c d\"", "git status | git status -s"} {
		if d := EvaluateRules(allow, bash("claude", line)); !d.Matched {
			t.Errorf("allow git status* did not allow %q: %+v", line, d)
		}
	}
}

// What a shell runs of a line is among the commands shellCommands finds in
// it, and a line that runs more than its plain commands is not simple. Each
// line echoes markers; each marker a shell prints must come from a command
// found.
func TestShellCommandsFindWhatTheShellRuns(t *testing.T) {
	cases := []struct {
		line   string
		simple bool
	}{
		{`echo M1 $'\'' ; echo M2 # '`, false},
		{`echo "$(echo M1; echo M2)"`, false},
		{`echo "$(echo M1)"`, false},
		{"echo \"`echo M1`\"", false},
		{`echo M1 "${x:-$(echo M2)}"`, false},
		{`x=$(echo M1) echo M2`, false},
		{`eval "echo M1; echo M2"`, false},
		{`eval -- "echo M1; echo M2"`, false},
		{`bash -c 'echo M1; echo M2'`, false},
		{`bash --rcfile /dev/null -c 'echo M1; echo M2'`, false},
		{`bash --init-file /dev/null -c 'echo M1; echo M2'`, false},
		{`bash -c -- '-; echo M1'`, false},
		{`bash -co errexit 'echo M1'`, false},
		{`env FOO=1 echo M1`, false},
		{`env -u HOME echo M1`, false},
		{`cat <(echo M1)`, false},
		{`f() { echo M1; }; f`, false},
		{`if true; then echo M1; fi`, false},
		{"echo M1\necho M2", true},
		{`echo M1 && echo M2 || echo M3`, true},
		{`echo M1 | cat`, true},
		{`$'\x65cho' M1`, false},
		{`"echo" M1`, true},
		{`e\cho M1`, true},
		{`command echo M1`, false},
		{`echo M1 # ; echo M2`, false},
		{"cat <<EOF\n$(echo M1)\nEOF", false},
		{`(echo M1)`, false},
		{`{ echo M1; }`, false},
		{"echo M1\necho \"unclosed", false},
		{"sh <<'E'\necho M1\nE", false},
		{"bash -s x <<E\necho M1\nE", false},
		{`bash <<<'echo M1; echo M2'`, false},
		{"cat <<'E' | sh\necho M1\nE", false},
		{`echo 'echo M1' | sh`, false},
		{`echo "echo M1; echo M2" | cat | /bin/sh -`, false},
		{`{ echo 'echo M1'; echo 'echo M2'; } | { sh; }`, false},
		{`printf 'echo %s\n' M1 M2 | sh`, false},
		{`printf '%s\n' 'echo M1' | env X=1 bash -s`, false},
		{`printf 'echo\x20M1' | sh`, false},
		{`trap 'echo M1' EXIT`, false},
		{`find . -maxdepth 0 -exec echo M1 {} \; -exec echo M2 {} +`, false},
		{`/bin/echo M1`, true},
		{`env /bin/echo M1`, false},
	}
	marker := regexp.MustCompile(`M[0-9]+`)
	ran := 0
	for _, sh := range []string{"/bin/bash", "/bin/zsh"} {
		if _, err := os.Stat(sh); err != nil {
			continue
		}
		ran++
		for _, c := range cases {
			cmd := exec.Command(sh, "-c", c.line)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"HOME=" + cmd.Dir, "PATH=/usr/bin:/bin"}
			out, _ := cmd.Output()
			cmds, bare, simple := shellCommands(c.line)
			cmds = append(cmds, bare...)
			if simple != c.simple {
				t.Errorf("%q: simple = %v, want %v", c.line, simple, c.simple)
			}
			for _, m := range marker.FindAllString(string(out), -1) {
				if !slices.ContainsFunc(cmds, func(c string) bool { return c == "echo "+m || strings.HasPrefix(c, "echo "+m+" ") }) {
					t.Errorf("%s ran echo %s of %q, not among %q", sh, m, c.line, cmds)
				}
			}
			if !strings.Contains(c.line, "unclosed") && len(marker.FindAllString(string(out), -1)) == 0 {
				t.Errorf("%s ran nothing of %q: %q", sh, c.line, out)
			}
		}
	}
	if ran == 0 {
		t.Skip("no bash or zsh here")
	}
}

// Wrappers, shells, and eval are never simple (never auto-allowed), and their
// options, option terminators, and nested scripts cannot hide denied commands.
func TestShellWrapperAndNestedBypasses(t *testing.T) {
	allowStatus := []Rule{{ID: "a", Enabled: true, Action: ActionAllow, Tool: "Bash", Pattern: "git status*"}}
	denyPush := []Rule{{ID: "p", Enabled: true, Action: ActionDeny, Tool: "Bash", Pattern: "git push*"}}
	denyRM := []Rule{{ID: "rm", Enabled: true, Action: ActionDeny, Tool: "Bash", Pattern: "rm -rf*"}}
	denyStatus := []Rule{{ID: "s", Enabled: true, Action: ActionDeny, Tool: "Bash", Pattern: "git status*"}}

	// Every bypass must be denied by git push*, never simple, and never allowed.
	for _, line := range []string{
		`bash --rcfile /dev/null -c "git push"`,
		`bash --init-file /dev/null -c "git push"`,
		`bash --rcfile=/dev/null -c "git push"`,
		`bash -o errexit -c "git push"`,
		`bash +o errexit -c "git push"`,
		`bash -co errexit "git push"`,
		`bash -lo errexit -c "git push"`,
		`bash -c -- "-; git push"`,
		`bash -c - "-; git push"`,
		`zsh -oerrexit -c "git push"`,
		`fish -c "git push"`,
		`fish --command="git push"`,
		`fish --command "git push"`,
		`eval -- "git push"`,
		`eval - "git push"`,
		`env -u FOO git push`,
		`env --unset FOO git push`,
		`env --unset=FOO git push`,
		`env -C /tmp git push`,
		`env --chdir /tmp git push`,
		`env -S "git push"`,
		`env -S 'git\_push'`,
		`env -S "FOO=1 git push"`,
		`env -S "sh -c 'git push'"`,
		`env --split-string="git push"`,
		`env --split-string "sh -c 'git push'"`,
		`exec -a foo git push`,
		`timeout -s KILL 5 git push`,
		`timeout -k 10 -s KILL 5 git push`,
		`timeout --signal KILL 5 git push`,
		`timeout --signal=KILL 5 git push`,
		`timeout --kill-after 10 5 git push`,
		`stdbuf -o 0 git push`,
		`stdbuf -o0 git push`,
		`stdbuf -i 0 -e L --output 0 git push`,
		`xargs -I {} git push`,
		`xargs -n 1 -P 4 -d '\n' git push`,
		`xargs --replace {} git push`,
		`xargs --max-args 1 --max-procs 2 --delimiter '\n' git push`,
		`sudo --user root git push`,
		`sudo -g wheel -D /tmp -p "pw:" -T 10 git push`,
		`doas -u root git push`,
		`nice -n 10 git push`,
		`nice --adjustment 10 git push`,
		`command -p git push`,
		`nohup git push`,
		`builtin eval -- "git push"`,
		// Unrecognized options must still surface wrapped commands / nested scripts.
		`env --unknown-opt VAL git push`,
		`env --unknown-opt VAL sh -c "git push"`,
		`env -Z VAL bash --rcfile /dev/null -c "git push"`,
		`sudo --unknown-opt VAL sh -c "git push"`,
		`timeout --unknown-opt VAL 5 git push`,
		`bash --unknown-opt /dev/null -c "git push"`,
	} {
		cmds, _, simple := shellCommands(line)
		if simple {
			t.Errorf("%q: simple = true, want false (cmds=%q)", line, cmds)
		}
		if d := EvaluateRules(denyPush, bash("claude", line)); !d.Matched || d.Action != ActionDeny {
			t.Errorf("deny git push* missed %q (cmds=%q): %+v", line, cmds, d)
		}
		if d := EvaluateRules(allowStatus, bash("claude", line)); d.Matched {
			t.Errorf("allow git status* allowed %q: %+v", line, d)
		}
	}

	// Compound nested scripts with a benign first command must never be simple
	// and must still expose the dangerous command.
	for _, line := range []string{
		`bash --rcfile /dev/null -c "git status; rm -rf ~"`,
		`bash --init-file /dev/null -c "git status; rm -rf ~"`,
		`env -u FOO sh -c "git status; rm -rf ~"`,
		`env -S "sh -c 'git status; rm -rf ~'"`,
		`env --unknown-opt VAL sh -c "git status; rm -rf ~"`,
	} {
		cmds, _, simple := shellCommands(line)
		if simple {
			t.Errorf("%q: simple = true, want false (cmds=%q)", line, cmds)
		}
		if d := EvaluateRules(denyRM, bash("claude", line)); !d.Matched || d.Action != ActionDeny {
			t.Errorf("deny rm -rf* missed %q (cmds=%q): %+v", line, cmds, d)
		}
		if d := EvaluateRules(allowStatus, bash("claude", line)); d.Matched {
			t.Errorf("allow git status* allowed %q: %+v", line, d)
		}
	}

	// Wrapped / subshell / eval invocations of an allowed command must never
	// be simple (so allow rules never approve them), yet deny rules still see
	// the inner command.
	for _, line := range []string{
		`env GIT_PAGER='sh -c id' git status`,
		`env FOO=1 git status`,
		`eval "git status"`,
		`eval -- "git status"`,
		`bash -c "git status"`,
		`sh -c "git status"`,
		`zsh -c "git status"`,
		`fish -c "git status"`,
		`sudo git status`,
		`doas git status`,
		`exec git status`,
		`timeout 5 git status`,
		`stdbuf -o 0 git status`,
		`xargs git status`,
		`nohup git status`,
		`nice -n 5 git status`,
		`command git status`,
		`builtin eval "git status"`,
	} {
		cmds, _, simple := shellCommands(line)
		if simple {
			t.Errorf("%q: simple = true, want false (cmds=%q)", line, cmds)
		}
		if d := EvaluateRules(allowStatus, bash("claude", line)); d.Matched {
			t.Errorf("allow git status* allowed %q: %+v", line, d)
		}
		if d := EvaluateRules(denyStatus, bash("claude", line)); !d.Matched || d.Action != ActionDeny {
			t.Errorf("deny git status* missed %q (cmds=%q): %+v", line, cmds, d)
		}
	}

	// Plain commands with quoted shell-like arguments are not false-positived.
	if d := EvaluateRules(denyPush, bash("claude", `echo 'sh -c "git push"'`)); d.Matched {
		t.Errorf("deny git push* falsely matched quoted echo argument: %+v", d)
	}
}

// A deny pattern reads a command by its name, whatever path, runner or
// shell's input the line gives it by.
func TestDenyReadsACommandByItsName(t *testing.T) {
	deny := []Rule{rule("rm", ActionDeny, "Bash", "rm -rf*")}
	allow := []Rule{rule("all", ActionAllow, "Bash", "*")}
	for _, line := range []string{
		`/bin/rm -rf x`,
		`../../bin/rm -rf x`,
		`"/bin/rm" -rf "x"`,
		`cd /tmp && /bin/rm   -rf x`,
	} {
		expect(t, deny, bash("claude", line), ActionDeny)
	}
	for _, line := range []string{
		`sudo /bin/rm -rf x`,
		`/usr/bin/sudo -n /bin/rm -rf x`,
		`command /bin/rm -rf x`,
		`env A=1 /bin/rm -rf x`,
		`bash -c '/bin/rm -rf x'`,
		"bash <<'E'\nrm -rf x\nE",
		"bash <<-E\n\tcd y\n\t/bin/rm -rf x\n\tE",
		"sudo sh -s -- a <<E\nrm -rf x\nE",
		`zsh <<<"rm -rf x"`,
		`echo 'rm -rf x' | sh`,
		`echo -n rm -rf x | sudo bash`,
		`echo 'rm -rf x' | bash /dev/stdin`,
		`echo 'cd y\nrm -rf x' | zsh`,
		`echo 'rm -rf x' | tee log | sh > out 2>&1`,
		`echo 'rm -rf x' |& (cd y; sh)`,
		`printf 'rm %s\n' '-rf x' | sh`,
		`echo "echo 'rm -rf x' | sh" | bash`,
		"cat <<E | bash\nrm -rf x\nE",
		`setsid rm -rf x`,
		`setsid --wait rm -rf x`,
		`caffeinate rm -rf x`,
		`caffeinate -i -t 60 rm -rf x`,
		`noglob rm -rf x`,
		`find . -name y -exec rm -rf {} +`,
		`find . -type d -execdir /bin/rm -rf {} \;`,
		`sudo find . -ok sh -c 'rm -rf "$1"' _ {} ';'`,
		`find . -exec true \; -exec rm -rf {} \;`,
		`trap 'rm -rf x' EXIT`,
		`trap -- 'cd y; rm -rf x' INT TERM`,
	} {
		expect(t, deny, bash("claude", line), ActionDeny)
		expect(t, allow, bash("claude", line), "") // no pattern vouches for what it runs
	}
	// What is only text, or read by no shell, runs nothing.
	for _, line := range []string{
		`echo 'rm -rf x'`,
		`echo 'rm -rf x' | cat`,
		`echo 'rm -rf x' | sh script.sh`,
		`echo 'rm -rf x' | bash -c 'cat > notes'`,
		`echo 'rm -rf x' > notes; sh build.sh`,
		`sh | echo 'rm -rf x'`,
		"git commit -F - <<E\nrm -rf x\nE",
		"sh build.sh <<E\nrm -rf x\nE",
		`grep -r 'rm -rf x' /bin/rm`,
		`find . -name 'rm -rf x'`,
		`trap - EXIT`,
		`/bin/rmdir -rf x`,
	} {
		expect(t, deny, bash("claude", line), "")
	}
}

// An allow pattern reads a command as the line names it: one of the same
// name elsewhere is not the one it vouches for.
func TestAllowDoesNotReadACommandByItsBareName(t *testing.T) {
	ls := []Rule{rule("ls", ActionAllow, "Bash", "ls*"), rule("rm", ActionDeny, "Bash", "rm -rf*")}
	expect(t, ls, bash("claude", "ls -l"), ActionAllow)
	for _, line := range []string{"./ls", "/tmp/ls -l", "ls && ./ls", "command ls", "echo ls | sh", "sh <<<ls", "find . -exec ls {} +", "setsid ls", "trap ls EXIT"} {
		expect(t, ls, bash("claude", line), "")
	}
	// One allowed by its path stays so.
	expect(t, []Rule{rule("bin", ActionAllow, "Bash", "/bin/ls*")}, bash("claude", "/bin/ls -l"), ActionAllow)
	expect(t, []Rule{rule("find", ActionAllow, "Bash", "find *")}, bash("claude", "find . -name x"), ActionAllow)
}

// A long line is read in time that grows with it, not with its square.
func TestLongPipelinesAreReadOnce(t *testing.T) {
	line := strings.Repeat("echo 'echo a | sh' | sh | ", 4000) + "sh"
	done := make(chan []string, 1)
	go func() {
		cmds, _, _ := shellCommands(line)
		done <- cmds
	}()
	select {
	case cmds := <-done:
		if !slices.Contains(cmds, "a") {
			t.Fatalf("the script in the script was not read: %q", cmds)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the line took over 30s to read")
	}
}

// Trailing whitespace can change shell syntax (e.g. a backslash-newline line
// continuation leaves an incomplete pipeline that fails to parse). Allow rules
// must evaluate the untrimmed command line so parse errors still fail closed.
func TestAllowDoesNotApproveTrailingLineContinuationParseError(t *testing.T) {
	allow := []Rule{rule("all", ActionAllow, "Bash", "*")}
	for _, line := range []string{
		"a|\\\n",
		"a && \\\n",
		"a || \\\n",
		"a | \\\n\t",
	} {
		expect(t, allow, bash("claude", line), "")
	}
	// Normal commands with harmless surrounding whitespace still match allow.
	expect(t, allow, bash("claude", "  git status\n"), ActionAllow)
}

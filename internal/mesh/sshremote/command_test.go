//go:build !windows

package sshremote

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
)

// useLoginShell has the test's ssh do as sshd does with a command: give it
// to the account's login shell, here shell, after -c.
func useLoginShell(t *testing.T, shell string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fake-ssh")
	script := "#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift; done\nshift 2\nexec " + shell + " -c \"$*\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := SSHBinary
	SSHBinary = bin
	t.Cleanup(func() { SSHBinary = old })
}

// loginShells are those of the shells an account may have that this machine
// has.
func loginShells() []string {
	var out []string
	for _, name := range []string{"sh", "dash", "bash", "zsh", "ksh", "csh", "tcsh", "fish"} {
		if p, err := exec.LookPath(name); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// TestScriptThroughLoginShell runs one script through each login shell: it
// is sh's to read, whatever the shell sshd hands it to makes of quotes,
// line ends and history.
func TestScriptThroughLoginShell(t *testing.T) {
	arg := "it's a \"$HOME\" of `ticks`,\nlines\\n, \\' \\\\, 100% !! !x ~ * 한글\t#"
	script := `set -e
# a comment, isn't it
_a=` + ShellQuote(arg) + `
case "$_a" in '~\'*) exit 9 ;; esac
if [ ! -e "$_a" ]; then
  printf '%s|' "$_a"
fi
cat
cat <<'END'
here "it" is\n
END
`
	want := arg + "|" + "stdin's\n" + "here \"it\" is\\n\n"
	h := config.SSHHost{ID: "h", Host: "fake.local"}
	for _, shell := range loginShells() {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir()) // none of the user's startup files
			useLoginShell(t, shell)
			out, err := RunSSHStdin(t.Context(), h, "", script, strings.NewReader("stdin's\n"))
			if err != nil || string(out) != want {
				t.Errorf("RunSSHStdin = %q, %v; want %q", out, err, want)
			}
			if _, err := Probe(t.Context(), h, ""); err != nil {
				t.Errorf("Probe: %v", err)
			}
			if _, err := RunSSH(t.Context(), h, "", "echo 'no\nluck' >&2\nexit 3"); err == nil || err.Error() != "luck" {
				t.Errorf("a failing script: %v", err)
			}
			if _, err := RunSSH(t.Context(), h, "", "cd /\nno-such-tool 'a\nb'"); err == nil || len(err.Error()) > 80 {
				t.Errorf("a missing tool: %v", err)
			}
			// Linux takes at most 128 KiB as one argument, and escaped this is 104 KB.
			big := bytes.Repeat([]byte("x'\n"), 4_000)
			if out, err := RunSSH(context.Background(), h, "", "printf %s "+ShellQuote(string(big))); err != nil || !bytes.Equal(out, big) {
				t.Errorf("a long script printed %d bytes, %v; want %d", len(out), err, len(big))
			}
		})
	}
}

// FuzzRemoteCommand passes text through a script and the login shells that
// read it least alike.
func FuzzRemoteCommand(f *testing.F) {
	f.Add("it's\n!! \\n \\'")
	f.Add("\\0134 %s $0 $(id)\r\n")
	f.Add("\xff한글\x01")
	var shells []string
	for _, name := range []string{"sh", "dash", "tcsh", "fish"} {
		if p, err := exec.LookPath(name); err == nil {
			shells = append(shells, p)
		}
	}
	f.Fuzz(func(t *testing.T, text string) {
		if strings.Contains(text, "\x00") {
			t.Skip("no argument holds a NUL")
		}
		for _, shell := range shells {
			cmd := exec.Command(shell, "-c", RemoteCommand("printf %s "+ShellQuote(text)))
			cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
			if out, err := cmd.CombinedOutput(); err != nil || string(out) != text {
				t.Errorf("%s: %q came out as %q, %v", shell, text, out, err)
			}
		}
	})
}

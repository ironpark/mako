package agentspec

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestIsolatedAgyCommandsGetTheUsersHome runs the shells agy runs its
// commands in with the environment of an isolated agy launch: agy keeps
// its isolated home, and the command gets the user's HOME, ZDOTDIR and
// BASH_ENV back, with the user's own startup file read.
func TestIsolatedAgyCommandsGetTheUsersHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("agy home isolation is not used on windows")
	}
	const probe = `printf '%s|' "$HOME" "${ZDOTDIR-}" "${BASH_ENV-}" "${MAKO_USER_HOME-}${MAKO_USER_ZDOTDIR-}${MAKO_USER_BASH_ENV-}" "${MARK-}"`
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, shell := range []string{"zsh", "bash"} {
		t.Run(shell, func(t *testing.T) {
			bin, err := exec.LookPath(shell)
			if err != nil {
				t.Skipf("no %s: %v", shell, err)
			}
			for _, c := range []struct {
				name string
				// own sets the user's ZDOTDIR and BASH_ENV in the launch's
				// env instead of the environment agy inherits.
				own, custom bool
			}{
				{name: "defaults"},
				{name: "inherited ZDOTDIR and BASH_ENV", custom: true},
				{name: "the launch's ZDOTDIR and BASH_ENV", custom: true, own: true},
			} {
				t.Run(c.name, func(t *testing.T) {
					realHome, makoHome := t.TempDir(), t.TempDir()
					t.Setenv("HOME", realHome)
					t.Setenv("MAKO_HOME", makoHome)
					t.Setenv("ZDOTDIR", "")
					t.Setenv("BASH_ENV", "")
					write(t, filepath.Join(realHome, ".zshenv"), "export MARK=home\n")

					var zdotdir, bashEnv string
					var existing map[string]string
					if c.custom {
						zdotdir, bashEnv = filepath.Join(t.TempDir(), "zsh"), filepath.Join(t.TempDir(), "bashenv")
						write(t, filepath.Join(zdotdir, ".zshenv"), "export MARK=zdotdir\n")
						write(t, bashEnv, "export MARK=bashenv\n")
						if c.own {
							existing = map[string]string{"ZDOTDIR": zdotdir, "BASH_ENV": bashEnv}
						} else {
							t.Setenv("ZDOTDIR", zdotdir)
							t.Setenv("BASH_ENV", bashEnv)
						}
					}

					env, err := IsolatedHomeEnv("agy", existing)
					if err != nil {
						t.Fatal(err)
					}
					iso, _ := IsolatedHomeDir("agy")
					if env["HOME"] != iso {
						t.Fatalf("agy HOME = %q, want its isolated home %q", env["HOME"], iso)
					}
					for _, key := range []string{"ZDOTDIR", "BASH_ENV"} {
						if strings.HasPrefix(env[key], iso+string(filepath.Separator)) {
							t.Fatalf("%s = %q is in agy's own home, which agy writes", key, env[key])
						}
					}

					cmd := exec.Command(bin, "-c", probe)
					cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
					for k, v := range existing {
						cmd.Env = append(cmd.Env, k+"="+v)
					}
					if !c.own {
						cmd.Env = append(cmd.Env, "ZDOTDIR="+os.Getenv("ZDOTDIR"), "BASH_ENV="+os.Getenv("BASH_ENV"))
					}
					for k, v := range env {
						cmd.Env = append(cmd.Env, k+"="+v)
					}
					out, err := cmd.CombinedOutput()
					if err != nil {
						t.Fatalf("%s -c: %v\n%s", shell, err, out)
					}

					mark := map[string]string{"zsh": "home", "bash": ""}[shell]
					if c.custom {
						mark = map[string]string{"zsh": "zdotdir", "bash": "bashenv"}[shell]
					}
					want := strings.Join([]string{realHome, zdotdir, bashEnv, "", mark}, "|") + "|"
					if string(out) != want {
						t.Fatalf("command saw HOME|ZDOTDIR|BASH_ENV|MAKO_USER_*|MARK\n got %q\nwant %q", out, want)
					}
				})
			}
		})
	}
}

// TestSandboxedAgyCommandsKeepTheSandboxHome: a sandboxed agy's commands
// keep its sandbox home, so nothing hands them the user's.
func TestSandboxedAgyCommandsKeepTheSandboxHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("agy home isolation is not used on windows")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MAKO_HOME", t.TempDir())
	var l Launch
	if _, err := ApplySandboxHome("agy", &l); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"ZDOTDIR", "BASH_ENV", userHomeVar} {
		if v, ok := l.Env[key]; ok {
			t.Fatalf("sandboxed agy launch sets %s=%q", key, v)
		}
	}
}

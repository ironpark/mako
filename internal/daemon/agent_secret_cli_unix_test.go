//go:build !windows

package daemon

import (
	"bytes"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestSecretExecFileGoneOnHangUp: a hang-up, which a session's end sends,
// goes to the command, and mako-secret exec removes its --file secret
// before it ends, as it does a quit's.
func TestSecretExecFileGoneOnHangUp(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			tmp := t.TempDir()
			ready := filepath.Join(tmp, "ready")
			cmd := exec.Command(os.Args[0], "--file", "F=id", "--", "sh", "-c", `echo "$F" > "$READY.tmp" && mv "$READY.tmp" "$READY"; exec sleep 30`)
			cmd.Env = append(os.Environ(), "MAKO_TEST_SECRET_EXEC=hunter2-secret", "TMPDIR="+tmp, "READY="+ready, "AGENT_MAKO_SESSION=0123abcd")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			var path string
			for deadline := time.Now().Add(10 * time.Second); ; {
				if b, err := os.ReadFile(ready); err == nil {
					path = strings.TrimSpace(string(b))
					break
				}
				if time.Now().After(deadline) {
					_ = cmd.Process.Kill()
					t.Fatal("the command did not start")
				}
				time.Sleep(20 * time.Millisecond)
			}
			if b, err := os.ReadFile(path); err != nil || string(b) != "hunter2-secret" {
				t.Fatalf("the file: %q %v", b, err)
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			err := cmd.Wait()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || !exit.Exited() {
				t.Fatalf("mako-secret exec ended by the signal, not by itself: %v", err)
			}
			if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the secret's folder outlived the %s: %v", sig, err)
			}
		})
	}
}

// TestRemoveSessionSecretFiles: what a killed run left goes with its
// session; another session's stays.
func TestRemoveSessionSecretFiles(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("AGENT_MAKO_SESSION", "0123abcd")
	mine, err := makeSecretFileDir()
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(mine); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the folder: %v %v", fi, err)
	}
	if _, err := writeSecretFile(mine, []byte("x")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_MAKO_SESSION", "ffff0000")
	theirs, err := makeSecretFileDir()
	if err != nil {
		t.Fatal(err)
	}
	removeSessionSecretFiles("0123abcd")
	removeSessionSecretFiles("../")
	if _, err := os.Stat(mine); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the session's leftover: %v", err)
	}
	if _, err := os.Stat(theirs); err != nil {
		t.Fatalf("another session's: %v", err)
	}
}

// testSecretExecValue is the secret every mako-secret exec of
// secretExecTest reads.
const testSecretExecValue = "hunter2-secret"

// secretExecTest runs the test binary as mako-secret exec, with env
// added to the test's, and returns what it printed and its exit status.
func secretExecTest(t *testing.T, env []string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(append(os.Environ(), "MAKO_TEST_SECRET_EXEC="+testSecretExecValue), env...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		code = exit.ExitCode()
	case err != nil:
		t.Fatal(err)
	}
	return out.String(), errOut.String(), code
}

// The askpass of mako-secret exec --askpass answers a prompt for a user
// name with --askpass-user, never the secret: with none, it fails, saying
// why. A password's prompt is answered with the secret.
func TestSecretExecAskpassUser(t *testing.T) {
	got := filepath.Join(t.TempDir(), "got")
	ask := func(prompt string) string {
		return `"$GIT_ASKPASS" '` + prompt + `' > "$GOT"`
	}
	for name, c := range map[string]struct {
		args   []string
		script string
		code   int
		want   string
		stderr string
	}{
		"username refused": {[]string{"--askpass", "id"}, ask("Username for 'https://example.com': "), 1, "", "--askpass-user"},
		"username given":   {[]string{"--askpass", "id", "--askpass-user", "alice"}, ask("Username for 'https://example.com': "), 0, "alice\n", ""},
		"password":         {[]string{"--askpass", "id", "--askpass-user", "alice"}, ask("Password for 'https://alice@example.com': "), 0, testSecretExecValue + "\n", ""},
		"sudo":             {[]string{"--askpass", "id"}, `"$SUDO_ASKPASS" '[sudo] password for alice: ' > "$GOT"`, 0, testSecretExecValue + "\n", ""},
		"host key refused": {[]string{"--askpass", "id"}, ask("Are you sure you want to continue connecting (yes/no/[fingerprint])? "), 1, "", "yes/no"},
	} {
		t.Run(name, func(t *testing.T) {
			_ = os.Remove(got)
			stdout, stderr, code := secretExecTest(t, []string{"GOT=" + got}, append(c.args, "--", "sh", "-c", c.script)...)
			if code != c.code {
				t.Fatalf("exit %d, want %d: %q %q", code, c.code, stdout, stderr)
			}
			if b, _ := os.ReadFile(got); string(b) != c.want {
				t.Fatalf("the askpass answered %q, want %q", b, c.want)
			}
			if !strings.Contains(stderr, c.stderr) || strings.Contains(stdout+stderr, testSecretExecValue) {
				t.Fatalf("stderr %q", stderr)
			}
		})
	}

	// --askpass-user is a user name, with --askpass.
	if _, stderr, code := secretExecTest(t, nil, "--stdin", "id", "--askpass-user", "alice", "--", "true"); code != 2 || !strings.Contains(stderr, "goes with --askpass") {
		t.Fatalf("--askpass-user alone: %d %q", code, stderr)
	}
	if _, stderr, code := secretExecTest(t, nil, "--askpass", "id", "--askpass-user", "alice\nx", "--", "true"); code != 2 || !strings.Contains(stderr, "control character") {
		t.Fatalf("--askpass-user of two lines: %d %q", code, stderr)
	}
}

// git, given mako-secret exec's askpass, sends the server the user name
// and the secret as its password; with no user name, it sends the server
// nothing and fails. When the server lets it in, no credential helper of
// git's, though configured, keeps the secret.
func TestSecretExecAskpassGit(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:"+testSecretExecValue))
	var mu sync.Mutex
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		auths = append(auths, auth)
		mu.Unlock()
		if auth != want {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// An empty repository, served the dumb way.
		w.Header().Set("Content-Type", "text/plain")
	}))
	defer srv.Close()
	home := t.TempDir()
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[credential]\n\thelper = store\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"HOME=" + home, "XDG_CONFIG_HOME=" + home, "GIT_CONFIG_GLOBAL=" + global, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never",
		"http_proxy=", "https_proxy=", "HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY=", "all_proxy=", "NO_PROXY=*", "no_proxy=*",
	}
	run := func(t *testing.T, extraEnv []string, args ...string) (string, int) {
		t.Helper()
		mu.Lock()
		auths = nil
		mu.Unlock()
		argv := append(args, "--", git, "ls-remote", srv.URL+"/repo.git")
		stdout, stderr, code := secretExecTest(t, append(slices.Clone(env), extraEnv...), argv...)
		if strings.Contains(stdout+stderr, testSecretExecValue) {
			t.Fatalf("the output tells the secret: %q %q", stdout, stderr)
		}
		return stderr, code
	}
	// kept fails if a file under HOME holds the secret, as store's
	// ~/.git-credentials would.
	kept := func(t *testing.T) {
		t.Helper()
		_ = filepath.WalkDir(home, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			if b, _ := os.ReadFile(path); bytes.Contains(b, []byte(testSecretExecValue)) {
				t.Fatalf("a credential helper kept the secret in %s", path)
			}
			return nil
		})
	}

	stderr, code := run(t, nil, "--askpass", "id")
	if code == 0 || !strings.Contains(stderr, "--askpass-user") {
		t.Fatalf("git with no user name: %d %q", code, stderr)
	}
	mu.Lock()
	for _, a := range auths {
		if a != "" {
			t.Fatalf("git sent %q with no user name", a)
		}
	}
	mu.Unlock()

	for name, extra := range map[string][]string{
		"global helper": nil,
		// The command's own GIT_CONFIG_COUNT entries are kept, and the
		// helper list emptied after them.
		"env helper": {"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=store",
			"GIT_CONFIG_KEY_1=credential.useHttpPath", "GIT_CONFIG_VALUE_1=true"},
	} {
		t.Run(name, func(t *testing.T) {
			if stderr, code := run(t, extra, "--askpass", "id", "--askpass-user", "alice"); code != 0 {
				t.Fatalf("the server lets alice in: %d %q", code, stderr)
			}
			mu.Lock()
			got := slices.Clone(auths)
			mu.Unlock()
			if len(got) < 2 || got[0] != "" || got[1] != want {
				t.Fatalf("git sent %q, want %q after none", got, want)
			}
			kept(t)
		})
	}
}

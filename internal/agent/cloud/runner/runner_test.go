//go:build unix

package runner

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestCreatedID(t *testing.T) {
	for out, want := range map[string]string{
		"Created cloud session: Fix it\r\nView: https://claude.ai/code/session_01Ab?from=cli&m=0\r\nResume with: claude --teleport session_01Ab": "session_01Ab",
		"Created\x1b[1Ccloud\x1b[1Csession: x\r\n\x1b[2mResume with: claude --teleport cse_9z\x1b[0m":                                            "cse_9z",
		"Error: see https://claude.ai/code/session_old":                                                                                          "",
		"": "",
	} {
		if got := createdID([]byte(out)); got != want {
			t.Errorf("%q: %q, want %q", out, got, want)
		}
	}
}

func TestAsks(t *testing.T) {
	if !asks([]byte("\x1b[2mEnter\x1b[1Cto\x1b[1Cconfirm\x1b[0m")) || asks([]byte("Created cloud session: x")) {
		t.Error("claude's question not told from its answer")
	}
}

func TestSent(t *testing.T) {
	if err := sent([]byte(`{"ok":true,"session_id":"s"}`), nil, nil); err != nil {
		t.Error(err)
	}
	if err := sent([]byte(`{"ok":false,"error":"Session not found"}`), []byte("noise"), errors.New("exit 1")); err == nil || err.Error() != "Session not found" {
		t.Error(err)
	}
	if err := sent(nil, []byte("Error: not signed in\n"), errors.New("exit 1")); err == nil || err.Error() != "not signed in" {
		t.Error(err)
	}
	if err := sent(nil, nil, nil); err == nil {
		t.Error("no answer taken for sent")
	}
}

func TestStateThatCannotBeReadIsNoFreshStart(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "s1.json"), "{")
	if _, err := loadState(dir, "s1"); err == nil {
		t.Error("a broken state read as none")
	}
	if s, err := loadState(dir, "../s1"); err != nil || s.path != "" {
		t.Errorf("kept at %q, %v", s.path, err)
	}
}

// fakeClaude asks to upload the repository, as claude may, and records what
// it was given.
const fakeClaude = `#!/bin/sh
case "$1" in
--cloud=*)
  printf 'start\n' >> "$FAKE_LOG"
  printf '%s' "${1#--cloud=}" > "$FAKE_LOG.first"
  printf 'Upload? enter to confirm\r\n'
  read -r answer
  [ "$answer" = yes ] || exit 0
  printf 'Created cloud session: T\r\nView: https://claude.ai/code/session_1?m=0\r\n'
  ;;
-p)
  printf 'send %s %s\n' "$2" "$(cat)" >> "$FAKE_LOG"
  printf '{"ok":true}'
  ;;
esac
`

type screen struct {
	t    *testing.T
	tty  *os.File
	read chan string
	all  string
	code chan int
}

func open(t *testing.T, state string, args ...string) *screen {
	t.Helper()
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skip(err)
	}
	s := &screen{t: t, tty: ptmx, read: make(chan string, 64), code: make(chan int, 1)}
	go func() {
		for {
			b := make([]byte, 4096)
			n, err := ptmx.Read(b)
			if n > 0 {
				s.read <- string(b[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	go func() { s.code <- Run(append([]string{state}, args...), tty, tty) }()
	t.Cleanup(func() { tty.Close(); ptmx.Close() })
	return s
}

// until waits for want, in what is printed after what it last found.
func (s *screen) until(want string) {
	s.t.Helper()
	timeout := time.After(20 * time.Second)
	for {
		if _, after, ok := strings.Cut(s.all, want); ok {
			s.all = after
			return
		}
		select {
		case b := <-s.read:
			s.all += b
		case <-timeout:
			s.t.Fatalf("no %q in %q", want, s.all)
		}
	}
}

func (s *screen) typed(text string) { _, _ = s.tty.WriteString(text) }

func (s *screen) close() {
	s.t.Helper()
	s.typed("\x04")
	select {
	case code := <-s.code:
		if code != 0 {
			s.t.Fatalf("exit code %d", code)
		}
	case <-time.After(20 * time.Second):
		s.t.Fatal("did not close")
	}
}

func TestOneMakoSessionIsOneCloudSession(t *testing.T) {
	home, bin, state := t.TempDir(), t.TempDir(), t.TempDir()
	log := filepath.Join(t.TempDir(), "log")
	write(t, filepath.Join(bin, "claude"), fakeClaude)
	if err := os.Chmod(filepath.Join(bin, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(home, ".claude", "CLAUDE.md"), "Be brief.")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("FAKE_LOG", log)
	t.Setenv("AGENT_MAKO_SESSION", "mako1")
	const idle = "\x1b]7501;state=idle\x1b\\"

	// Turned down, nothing was started, and it can be asked again.
	s := open(t, state, "--prompt=Fix it")
	s.until("state=blocked:kind=permission")
	s.typed("no\r")
	s.until("Not started")
	s.until(idle)
	s.typed("Fix it now\r")
	s.until("state=blocked:kind=permission")
	s.typed("yes\r")
	s.until("https://claude.ai/code/session_1")
	s.until(idle)
	s.typed(pasteStart + "And\rthis" + pasteEnd + "\r")
	s.until("Sent.")
	s.until(idle)
	s.close()

	first, _ := os.ReadFile(log + ".first")
	if !strings.Contains(string(first), "Be brief.") || !strings.HasSuffix(string(first), "\n\nFix it now") {
		t.Errorf("first message %q", first)
	}

	// Run again with the same arguments, as mako restores a session, it is
	// back at the one it has.
	s = open(t, state, "--prompt=Fix it")
	s.until("https://claude.ai/code/session_1")
	s.until(idle)
	s.close()
	got, _ := os.ReadFile(log)
	if want := "start\nstart\nsend --cloud=session_1 And\nthis\n"; string(got) != want {
		t.Errorf("claude ran for %q, want %q", got, want)
	}
}

func TestStartCutShortIsNotRepeated(t *testing.T) {
	bin, state := t.TempDir(), t.TempDir()
	write(t, filepath.Join(bin, "claude"), "#!/bin/sh\nexit 9\n")
	if err := os.Chmod(filepath.Join(bin, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AGENT_MAKO_SESSION", "mako1")
	write(t, filepath.Join(state, "mako1.json"), `{"starting":true}`)
	s := open(t, state, "--prompt=Fix it")
	s.until("cut short")
	s.until("state=idle")
	s.close()
}

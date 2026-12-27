//go:build unix

package runner

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/ironpark/mako/internal/wire/agentcli"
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

// fakeClaude asks to upload the repository, as claude may, records what it
// was given, and copies the cloud session $FAKE_LOG.cloud holds.
const fakeClaude = `#!/bin/sh
case "$1 $2" in
--cloud=*)
  printf 'start\n' >> "$FAKE_LOG"
  printf '%s' "${1#--cloud=}" > "$FAKE_LOG.first"
  printf 'Upload? enter to confirm\r\n'
  read -r answer
  [ "$answer" = yes ] || exit 0
  printf 'Created cloud session: T\r\nView: https://claude.ai/code/session_1?m=0\r\n'
  ;;
"-p --cloud="*)
  printf 'send %s %s\n' "$2" "$(cat)" >> "$FAKE_LOG"
  printf '{"ok":true}'
  ;;
"-p --teleport="*)
  if [ -e "$FAKE_LOG.broken" ]; then
    printf 'Error: No answer.\n' >&2
    exit 1
  fi
  if [ -n "$FAKE_REPO" ] && [ "$(git config remote.origin.url)" != "https://github.com/$FAKE_REPO.git" ]; then
    printf 'Run claude %s from a checkout of %s.\n' "$2" "$FAKE_REPO" >&2
    exit 1
  fi
  printf '%s %s\n' "$PWD" "$GIT_ALLOW_PROTOCOL" > "$FAKE_LOG.copied"
  mkdir -p "$HOME/.claude/projects/copies"
  cp "$FAKE_LOG.cloud" "$HOME/.claude/projects/copies/copy1.jsonl" || exit 1
  printf '{"session_id":"copy1","total_cost_usd":%s}' "${FAKE_COST:-0}"
  ;;
esac
`

type screen struct {
	t    *testing.T
	tty  *os.File
	read chan string
	all  string // not looked through yet
	seen string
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
			s.seen += b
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

// fake installs fakeClaude and returns the home folder and its log.
func fake(t *testing.T) (home, log string) {
	t.Helper()
	home, bin := t.TempDir(), t.TempDir()
	log = filepath.Join(t.TempDir(), "log")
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
	return home, log
}

const idle, done = "\x1b]7501;state=idle\x1b\\", "\x1b]7501;state=done\x1b\\"

func TestOneMakoSessionIsOneCloudSession(t *testing.T) {
	_, log := fake(t)
	state := t.TempDir()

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

// The chat has what was sent, once, and the replies, and mako is told when
// the turn ends.
func TestRepliesReachTheChat(t *testing.T) {
	home, log := fake(t)
	write(t, log+".cloud", userLine("u1", contextStart+"\nBe brief.\n"+contextEnd+"\n\nFix it")+replyLine("a1", "end_turn", "Fixed."))
	s := open(t, t.TempDir(), "--session-id=conv1", "--prompt=Fix it")
	s.until("state=blocked:kind=permission")
	s.typed("yes\r")
	s.until("https://claude.ai/code/session_1")
	s.until("state=working")
	s.until(done)
	s.close()
	if got, want := said(t, home, "conv1"), []string{"user: Fix it", "assistant: Fixed."}; !slices.Equal(got, want) {
		t.Errorf("the chat has %q, want %q", got, want)
	}
	if left, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", "*.jsonl")); len(left) > 0 {
		t.Errorf("left copies behind: %q", left)
	}
}

// A copy that costs is the last one made.
func TestCopiesThatCostStop(t *testing.T) {
	home, log := fake(t)
	t.Setenv("FAKE_COST", "0.2")
	write(t, log+".cloud", replyLine("a1", "end_turn", "Fixed."))
	state := t.TempDir()
	write(t, filepath.Join(state, "mako1.json"), `{"id":"session_1"}`)
	s := open(t, state, "--session-id=conv1")
	s.until(idle)
	s.until("state=error") // on giving up
	s.close()
	if got := said(t, home, "conv1"); len(got) != 1 || !strings.Contains(got[0], "without using the model") {
		t.Errorf("the chat has %q", got)
	}
}

// A session claude copies only in a checkout of its repository is copied in
// a stand-in for one, which git downloads nothing to.
func TestCopiesInAStandInForTheRepository(t *testing.T) {
	home, log := fake(t)
	t.Setenv("FAKE_REPO", "acme/some.app")
	write(t, log+".cloud", userLine("u1", "Fix it")+replyLine("a1", "end_turn", "Fixed."))
	state := t.TempDir()
	write(t, filepath.Join(state, "mako1.json"), `{"id":"session_1"}`)
	s := open(t, state, "--session-id=conv1")
	untilSaid(t, home, "conv1", "Fixed.")
	s.close()
	if got, want := said(t, home, "conv1"), []string{"user: Fix it", "assistant: Fixed."}; !slices.Equal(got, want) {
		t.Errorf("the chat has %q, want %q", got, want)
	}
	where, _ := os.ReadFile(log + ".copied")
	if got := string(where); !strings.HasSuffix(got, filepath.Join("repositories", "acme", "some.app")+" none\n") {
		t.Errorf("copied in %q", got)
	}
	if left, _ := filepath.Glob(filepath.Join(state, "repositories", "new-*")); len(left) > 0 {
		t.Errorf("left behind: %q", left)
	}
}

func TestStandInStaysInItsFolder(t *testing.T) {
	for _, repo := range []string{"../x", "a/../../x"} {
		if path, err := standIn(t.TempDir(), repo); err == nil {
			t.Errorf("%s made %s", repo, path)
		}
	}
}

// Replies that can't be read end no turn, and are all there once they can.
func TestFailedCopiesEndNoTurn(t *testing.T) {
	home, log := fake(t)
	write(t, log+".broken", "")
	write(t, log+".cloud", userLine("u1", "Fix it")+replyLine("a1", "end_turn", "Fixed."))
	s := open(t, t.TempDir(), "--session-id=conv1", "--prompt=Fix it")
	s.until("state=blocked:kind=permission")
	s.typed("yes\r")
	s.until("https://claude.ai/code/session_1")
	untilSaid(t, home, "conv1", "may still be working")
	if err := os.Remove(log + ".broken"); err != nil {
		t.Fatal(err)
	}
	s.until(done)
	s.close()
	got := said(t, home, "conv1")
	if len(got) != 3 || got[0] != "user: Fix it" || got[2] != "assistant: Fixed." ||
		!strings.Contains(got[1], "No answer. Follow it") {
		t.Errorf("the chat has %q", got)
	}
	if before, _, _ := strings.Cut(s.seen, done); strings.Contains(before[strings.Index(before, "session_1"):], "state=idle") {
		t.Error("said to be idle while its replies could not be read")
	}
}

// untilSaid waits for text in the log of conversation id.
func untilSaid(t *testing.T, home, id, text string) {
	t.Helper()
	path := filepath.Join(home, filepath.FromSlash(agentcli.CloudLogs), id+".jsonl")
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if b, _ := os.ReadFile(path); strings.Contains(string(b), text) {
			return
		}
	}
	t.Fatalf("the chat never said %q", text)
}

// said is what the log of conversation id says, as the chat would show it.
func said(t *testing.T, home, id string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(home, filepath.FromSlash(agentcli.CloudLogs), id+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return spoken(records(b))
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

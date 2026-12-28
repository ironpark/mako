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
	t.Parallel()
	for out, want := range map[string]string{
		"Created cloud session: Fix it\r\nView: https://claude.ai/code/session_01Ab?from=cli&m=0\r\nResume with: claude --teleport session_01Ab":                  "session_01Ab",
		"Created\x1b[1Ccloud\x1b[1Csession: x\r\n\x1b[2mResume with: claude --teleport cse_9z-a_1\x1b[0m":                                                         "cse_9z-a_1",
		"Created cloud session: See https://claude.ai/code/session_OLD\r\nView: https://claude.ai/code/session_NEW\r\nResume with: claude --teleport session_NEW": "session_NEW",
		"Created cloud session: See https://claude.ai/code/session_OLD\r\n":                                                                                       "",
		"Error: see https://claude.ai/code/session_old":                                                                                                           "",
		"": "",
	} {
		if got := createdID([]byte(out)); got != want {
			t.Errorf("%q: %q, want %q", out, got, want)
		}
	}
}

func TestAsks(t *testing.T) {
	t.Parallel()
	if !asks([]byte("\x1b[2mEnter\x1b[1Cto\x1b[1Cconfirm\x1b[0m")) || asks([]byte("Created cloud session: x")) {
		t.Error("claude's question not told from its answer")
	}
}

func TestSent(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "s1.json"), "{")
	if _, err := loadState(dir, "s1"); err == nil {
		t.Error("a broken state read as none")
	}
	write(t, filepath.Join(dir, "badid.json"), `{"id":"../evil"}`)
	if _, err := loadState(dir, "badid"); err == nil {
		t.Error("an invalid cloud session id was accepted from state")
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
  shift
  printf '%s\n' "$*" >> "$FAKE_LOG.options"
  if [ -n "$FAKE_REFUSES" ]; then
    printf '%s\r\n' "$FAKE_REFUSES" >&2
    exit 1
  fi
  printf 'Created cloud session: T\r\nView: https://claude.ai/code/session_1?m=0\r\n%s\r\n' "$FAKE_NOTE"
  exit "${FAKE_EXIT:-0}"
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

// The permission mode is for creating the session: not for the messages
// after, nor when mako restores the session with the same arguments.
func TestPermissionModeIsGivenOnce(t *testing.T) {
	for _, c := range []struct{ arg, want string }{
		{"", "\n"},
		{"--permission-mode=auto", "--permission-mode auto\n"},
		{"--permission-mode=plan", "--permission-mode plan\n"},
	} {
		t.Run(c.arg, func(t *testing.T) {
			_, log := fake(t)
			state, args := t.TempDir(), []string{"--prompt=Fix it"}
			if c.arg != "" {
				args = append(args, c.arg)
			}
			s := open(t, state, args...)
			s.until("state=blocked:kind=permission")
			s.typed("yes\r")
			s.until("https://claude.ai/code/session_1")
			s.until(idle)
			s.close()
			s = open(t, state, args...)
			s.until(idle)
			s.typed("And this\r")
			s.until("Sent.")
			s.close()
			if got, _ := os.ReadFile(log + ".options"); string(got) != c.want {
				t.Errorf("created with %q, want %q", got, c.want)
			}
			if got, want := mustRead(t, log), "start\nsend --cloud=session_1 And this\n"; got != want {
				t.Errorf("claude ran for %q, want %q", got, want)
			}
		})
	}
}

func TestNoModeThatBypassesPermissions(t *testing.T) {
	_, log := fake(t)
	s := open(t, t.TempDir(), "--permission-mode=bypassPermissions", "--prompt=Fix it")
	if code := <-s.code; code != 2 {
		t.Errorf("exit code %d", code)
	}
	if _, err := os.Stat(log); err == nil {
		t.Error("claude ran")
	}
}

// A mode claude refuses is told of in the chat, and nothing is tried by itself.
func TestRefusedModeIsTold(t *testing.T) {
	const otherMode = `did not start this cloud session in the permission mode "auto"`
	for name, c := range map[string]struct {
		refuses, note, exit string
		want                string
		created             bool
	}{
		"by the options": {refuses: "error: option '--permission-mode <mode>' argument 'auto' is invalid.",
			want: `Not started: Claude Code did not accept the permission mode "auto"`},
		"by the account":        {refuses: "Error:\x1b[1Cauto\x1b[1Cmode\x1b[1Cis unavailable for your plan", want: `did not accept the permission mode "auto"`},
		"for something else":    {refuses: "Error: Unable to create cloud session", want: `Not started in the permission mode "auto": exit status 1`},
		"once created":          {note: "auto mode could not be requested from this machine", want: otherMode, created: true},
		"once created, failing": {note: "The cloud session did not apply the auto permission mode", exit: "1", want: otherMode, created: true},
	} {
		t.Run(name, func(t *testing.T) {
			home, log := fake(t)
			t.Setenv("FAKE_REFUSES", c.refuses)
			t.Setenv("FAKE_NOTE", c.note)
			t.Setenv("FAKE_EXIT", c.exit)
			write(t, log+".cloud", line(map[string]any{"type": "user", "uuid": "u1", "permissionMode": "default", "message": map[string]any{"content": "Fix it"}})+replyLine("a1", "end_turn", "Fixed."))
			state := t.TempDir()
			s := open(t, state, "--session-id=conv1", "--prompt=Fix it", "--permission-mode=auto")
			s.until("state=blocked:kind=permission")
			s.typed("yes\r")
			untilSaid(t, home, "conv1", strings.ReplaceAll(c.want, `"`, `\"`))
			if c.created {
				untilSaid(t, home, "conv1", "Fixed.")
			} else {
				s.until(idle)
			}
			s.close()
			if n := strings.Count(strings.Join(said(t, home, "conv1"), "\n"), "permission mode"); n != 1 {
				t.Errorf("told %d times: %q", n, said(t, home, "conv1"))
			}
			if got := mustRead(t, log); got != "start\n" {
				t.Errorf("claude ran for %q", got)
			}
			if st, err := loadState(state, "conv1"); err != nil || (st.ID != "") != c.created || st.Starting {
				t.Errorf("remembered %+v, %v", st, err)
			}
		})
	}
}

// The server may put the session in another mode without claude saying so,
// which its first message shows, also when mako was restarted in between.
func TestModeTheServerChangedIsTold(t *testing.T) {
	for mode, told := range map[string]int{"auto": 0, "default": 1} {
		t.Run(mode, func(t *testing.T) {
			home, log := fake(t)
			prompt := line(map[string]any{"type": "user", "uuid": "u1", "permissionMode": mode, "message": map[string]any{"content": "Fix it"}})
			later := line(map[string]any{"type": "user", "uuid": "u2", "permissionMode": "plan", "message": map[string]any{"content": "Plan it"}})
			write(t, log+".cloud", prompt+replyLine("a1", "end_turn", "Fixed.")+later+replyLine("a2", "end_turn", "Planned."))
			state := t.TempDir()
			write(t, filepath.Join(state, "conv1.json"), `{"id":"session_1","permission_mode":"auto"}`)
			for range 2 {
				s := open(t, state, "--session-id=conv1", "--permission-mode=auto")
				s.until(idle)
				untilSaid(t, home, "conv1", "Planned.")
				s.close()
			}
			if got := said(t, home, "conv1"); strings.Count(strings.Join(got, "\n"), "permission mode") != told {
				t.Errorf("the chat has %q", got)
			}
		})
	}
}

func TestTitleIsNoRefusal(t *testing.T) {
	t.Parallel()
	const view = "\r\nView: https://claude.ai/code/session_1?m=0\r\n"
	for _, out := range []string{
		"Fix: the mode wasn't applied" + view,
		"Fix: the mode wasn't applied\r\nResume with: claude --teleport cse_9",
		"See https://claude.ai/code/session_0, the patch did not apply" + view,
	} {
		if startedInOtherMode([]byte("Created cloud session: " + out)) {
			t.Errorf("the session's title taken for a refusal in %q", out)
		}
	}
	if !startedInOtherMode([]byte("Created cloud session: T" + view + "The auto permission mode wasn’t applied.")) {
		t.Error("a refusal missed")
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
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

// A copy that costs is the last one made, and that stop survives restarts.
func TestCopiesThatCostStop(t *testing.T) {
	home, log := fake(t)
	t.Setenv("FAKE_COST", "0.2")
	write(t, log+".cloud", replyLine("a1", "end_turn", "Fixed."))
	state := t.TempDir()
	write(t, filepath.Join(state, "conv1.json"), `{"id":"session_1"}`)
	s := open(t, state, "--session-id=conv1")
	s.until(idle)
	untilSaid(t, home, "conv1", "without using the model")
	s.close()
	if got := said(t, home, "conv1"); len(got) != 1 || !strings.Contains(got[0], "without using the model") {
		t.Errorf("the chat has %q", got)
	}
	// Restarting with the persisted FollowOff must not trigger another paid copy.
	_ = os.Remove(log + ".copied")
	s = open(t, state, "--session-id=conv1")
	s.until(idle)
	s.close()
	if _, err := os.Stat(log + ".copied"); err == nil {
		t.Error("restarting triggered another paid copy despite persisted FollowOff")
	}
}

// A session claude copies only in a checkout of its repository is copied in
// a stand-in for one, which git downloads nothing to.
func TestCopiesInAStandInForTheRepository(t *testing.T) {
	home, log := fake(t)
	t.Setenv("FAKE_REPO", "acme/some.app")
	write(t, log+".cloud", userLine("u1", "Fix it")+replyLine("a1", "end_turn", "Fixed."))
	state := t.TempDir()
	write(t, filepath.Join(state, "conv1.json"), `{"id":"session_1"}`)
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
	t.Parallel()
	for _, repo := range []string{"../x", "a/../../x"} {
		if path, err := standIn(t.Context(), t.TempDir(), repo); err == nil {
			t.Errorf("%s made %s", repo, path)
		}
	}
}

func TestStandInIgnoresInheritedGitDir(t *testing.T) {
	other := t.TempDir()
	t.Setenv("GIT_DIR", other)
	path, err := standIn(t.Context(), t.TempDir(), "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
		t.Fatalf("standIn did not create its own .git: %v", err)
	}
	if entries, _ := os.ReadDir(other); len(entries) != 0 {
		t.Fatalf("standIn polluted inherited GIT_DIR: %v", entries)
	}
}

func TestPaidCopyWithoutSessionIDTripsCostGuardOnce(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	countFile := filepath.Join(t.TempDir(), "count")
	script := "#!/bin/sh\nprintf 'x\\n' >> '" + countFile + "'\nprintf 'Run claude --teleport=session_1 from a checkout of acme/app.\\n' >&2\nprintf '{\"total_cost_usd\":0.5}'\nexit 1\n"
	write(t, filepath.Join(bin, "claude"), script)
	if err := os.Chmod(filepath.Join(bin, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &runner{
		claude:    filepath.Join(bin, "claude"),
		configDir: t.TempDir(),
		dir:       filepath.Join(t.TempDir(), "copies"),
	}
	res := r.copySession(t.Context(), "session_1", "")
	if !errors.Is(res.err, errCopyCosts) {
		t.Fatalf("got err %v, want errCopyCosts", res.err)
	}
	b, _ := os.ReadFile(countFile)
	if n := strings.Count(string(b), "\n"); n != 1 {
		t.Fatalf("paid copy invoked %d times in one poll, want 1", n)
	}
}

func TestNewConversationIDDoesNotReuseOldCloudSession(t *testing.T) {
	_, log := fake(t)
	state := t.TempDir()
	write(t, filepath.Join(state, "conv1.json"), `{"id":"session_old"}`)
	s := open(t, state, "--session-id=conv2", "--prompt=NEW TASK")
	s.until("state=blocked:kind=permission")
	s.typed("yes\r")
	s.until("https://claude.ai/code/session_1")
	s.until("state=working")
	s.close()
	first, _ := os.ReadFile(log + ".first")
	if !strings.HasSuffix(string(first), "NEW TASK") {
		t.Fatalf("new conversation did not start with NEW TASK: %q", first)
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
	s.until("state=blocked:kind=question")
	// /open while Starting is true must keep blocked, not drop to idle.
	s.typed("/open\r")
	s.until("No cloud session yet.")
	s.until("state=blocked:kind=question")
	s.close()
}

func TestPaidNonStringSessionIDAndUnrelatedCopyPreserved(t *testing.T) {
	t.Parallel()
	cfg := t.TempDir()
	unrelated := filepath.Join(cfg, "projects", "elsewhere", "copy1.jsonl")
	write(t, unrelated, "keep-me")
	bin := t.TempDir()
	countFile := filepath.Join(t.TempDir(), "count")
	script := "#!/bin/sh\nprintf 'x\\n' >> '" + countFile + "'\nprintf 'Run claude --teleport=session_1 from a checkout of acme/app.\\n' >&2\nprintf '{\"total_cost_usd\":0.1,\"session_id\":42}'\nexit 1\n"
	write(t, filepath.Join(bin, "claude"), script)
	if err := os.Chmod(filepath.Join(bin, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &runner{
		claude:    filepath.Join(bin, "claude"),
		configDir: cfg,
		dir:       filepath.Join(t.TempDir(), "copies"),
	}
	res := r.copySession(t.Context(), "session_1", "")
	if !errors.Is(res.err, errCopyCosts) {
		t.Fatalf("got err %v, want errCopyCosts", res.err)
	}
	if b, _ := os.ReadFile(countFile); strings.Count(string(b), "\n") != 1 {
		t.Fatalf("paid copy invoked %d times, want 1", strings.Count(string(b), "\n"))
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated projects/elsewhere/copy1.jsonl was deleted: %v", err)
	}
}

func TestStaleCopyDuringAsyncSendDoesNotExpireNewEcho(t *testing.T) {
	t.Parallel()
	logDir := t.TempDir()
	log, err := openChatLog(logDir, "conv1", "/w/app")
	if err != nil {
		t.Fatal(err)
	}
	uuid, err := log.sent("Second")
	if err != nil {
		t.Fatal(err)
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	r := &runner{
		ctx:         t.Context(),
		out:         devNull,
		st:          &state{ID: "session_1"},
		sending:     true,
		sendingUUID: uuid,
		f: follower{
			log:    log,
			copies: make(chan copied, 1),
			timer:  time.NewTimer(time.Hour),
			sentAt: time.Now().Add(-10 * time.Minute),
			newsAt: time.Now().Add(-10 * time.Minute),
			at:     turnDone,
		},
	}
	r.f.timer.Stop()
	oldCopy := records([]byte(userLine("u1", "First") + replyLine("a1", "end_turn", "Done.")))
	r.take(copied{records: oldCopy})
	if len(log.waiting) != 1 || r.f.at != turnWorking {
		t.Fatalf("in-flight echo expired during async send: waiting=%d at=%v", len(log.waiting), r.f.at)
	}
}

func init() { workGap, workGapMax = 100*time.Millisecond, 500*time.Millisecond }

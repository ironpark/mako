package session

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestToldModeStandsOverTheLog(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning, spec: Spec{ID: "told", Agent: "claude"}}
	mode := func() string { return s.Reported().GetPermissionMode() }
	s.SyncTranscriptUsage(&protocol.Usage{PermissionMode: "default"})
	s.ReportMode("plan", 10)
	s.SyncTranscriptUsage(&protocol.Usage{PermissionMode: "acceptEdits"})
	s.Report(&protocol.Usage{PermissionMode: "default", Model: "opus"}) // as the screen is read
	if got := mode(); got != "plan" || s.Reported().GetModel() != "opus" {
		t.Fatalf("mode = %q, want the one told", got)
	}
	s.ReportMode("auto", 9)
	if got := mode(); got != "plan" {
		t.Fatalf("a late word of an older mode took: %q", got)
	}
	s.ForgetMode()
	if got := mode(); got != "plan" {
		t.Fatalf("the mode was lost with what told of it: %q", got)
	}
	s.SyncTranscriptUsage(&protocol.Usage{PermissionMode: "default"})
	if got := mode(); got != "default" {
		t.Fatalf("mode = %q, want the log's again", got)
	}
	// The same word again, as with the poll of a mod that is back.
	s.ReportMode("plan", 10)
	if got := mode(); got != "plan" {
		t.Fatalf("mode = %q, want the one told again", got)
	}
}

// claudePrompt starts a session showing Claude Code's prompt, which writes
// what it is sent to the file it returns.
func claudePrompt(t *testing.T) (*Session, func() string) {
	t.Helper()
	home, out := t.TempDir(), filepath.Join(t.TempDir(), "in")
	s, err := Start(Spec{
		ID: "claude-prompt", Agent: "claude", Project: t.TempDir(),
		Env: map[string]string{"HOME": home, "CLAUDE_CONFIG_DIR": filepath.Join(home, ".claude")},
		Command: []string{"sh", "-c", `stty raw -echo
printf '\033[?2004h\033[2J\033[H⏺ Ready.\r\n────────────────────\r\n❯ \r\n────────────────────\r\n  ? for shortcuts\r\n'
exec cat > ` + out},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(15 * time.Millisecond) {
		if scr, _, ok := s.ScreenState(); ok && strings.Contains(scr, "? for shortcuts") {
			break
		}
	}
	return s, func() string { b, _ := os.ReadFile(out); return string(b) }
}

// The screen names the first mode throughout, as one that has not been drawn
// again: the mode told is what the key is pressed by.
func TestSetModeFollowsTheModeTold(t *testing.T) {
	t.Parallel()
	s, sent := claudePrompt(t)
	modes := []string{"default", "acceptEdits", "plan", "auto"}
	presses := func() int { return strings.Count(sent(), "\x1b[Z") }
	s.ReportMode(modes[0], 1)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for told := 0; ; time.Sleep(5 * time.Millisecond) {
			select {
			case <-stop:
				return
			default:
			}
			if n := presses(); n > told {
				told = n
				s.ReportMode(modes[n%len(modes)], int64(n)+1)
			}
		}
	}()
	if err := s.Configure(nil, "plan", "", ""); err != nil {
		t.Fatal(err)
	}
	if n, got := presses(), s.Reported().GetPermissionMode(); n != 2 || got != "plan" {
		t.Fatalf("%d presses to mode %q, want 2 to plan", n, got)
	}
	if err := s.Configure(nil, "plan", "", ""); err != nil || presses() != 2 {
		t.Fatalf("setting the mode it is in: %v, %d presses in all", err, presses())
	}
}

func TestConfigureThroughASetter(t *testing.T) {
	t.Parallel()
	s, sent := claudePrompt(t)
	refused := errors.New("not in your plan")
	via := func(setting Setting, value string) (string, error) {
		switch value {
		case "opus":
			return "claude-opus-5-6", nil
		case "high":
			return "", ErrTypeSetting
		}
		return "", refused
	}
	// The model is set off the terminal, and is what the agent says it is; the
	// effort, left to it, is typed.
	if err := s.Configure(via, "", "opus", "high"); err != nil {
		t.Fatal(err)
	}
	if u := s.Reported(); u.GetModel() != "claude-opus-5-6" || u.GetEffort() != "high" {
		t.Fatalf("reported %q, %q", u.GetModel(), u.GetEffort())
	}
	if in := sent(); strings.Contains(in, "/model") || !strings.Contains(in, "/effort high") {
		t.Fatalf("typed %q", in)
	}
	// What the agent refuses is an error, typed nowhere, and changes nothing.
	if err := s.Configure(via, "", "sonnet", "low"); !errors.Is(err, refused) {
		t.Fatalf("Configure = %v, want the refusal", err)
	}
	if u := s.Reported(); u.GetModel() != "claude-opus-5-6" || u.GetEffort() != "high" || strings.Contains(sent(), "sonnet") {
		t.Fatalf("a refused setting left %q, %q, typed %q", u.GetModel(), u.GetEffort(), sent())
	}
}

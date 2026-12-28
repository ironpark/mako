//go:build unix

package daemon

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
)

// An agent slow to start is typed its first prompt once it takes input, which
// it says by asking for bracketed paste, though it is quiet before, or its
// hooks say it is at its prompt already. One that never asks is typed it too.
func TestInitialPromptWaitsForASlowAgent(t *testing.T) {
	const ask = `sleep 2.5; printf '\033[?2004h'; `
	for name, tt := range map[string]struct {
		start  string
		hooked bool
		want   string
	}{
		"quiet":                {ask, false, "\x1b[200~carry on\x1b[201~\r"},
		"said to be at prompt": {ask, true, "\x1b[200~carry on\x1b[201~\r"},
		"never asks":           {"", false, "carry on\r"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			typed := filepath.Join(t.TempDir(), "typed")
			s, err := session.Start(session.Spec{
				ID: "slow", NodeID: "node", Agent: "claude", Project: t.TempDir(), Cols: 80, Rows: 24,
				Command: []string{"sh", "-c", "stty raw -echo; printf starting; " + tt.start + `exec cat >"$0"`, typed},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			if tt.hooked {
				s.ReportConversationStart(time.Now().UnixNano())
			}
			d := New(&config.Config{NodeID: "node"}, slog.New(slog.DiscardHandler))
			d.ctx = t.Context()
			d.deliverInitialPrompt(s, "carry on")
			var got []byte
			for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
				if got, _ = os.ReadFile(typed); strings.HasSuffix(string(got), "\r") {
					break
				}
			}
			if string(got) != tt.want {
				t.Errorf("typed %q, want %q", got, tt.want)
			}
		})
	}
}

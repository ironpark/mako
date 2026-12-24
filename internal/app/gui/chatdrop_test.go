package gui

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A screenshot dropped anywhere on a chat goes with its message: over the
// conversation as over the message box, and over a subagent's, which gives
// way to the session's so the file is seen. None reaches the window, which
// would show it in the details panel instead.
func TestAFileDroppedOnAChatIsAttached(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	shot := filepath.Join(t.TempDir(), "Screenshot 2026-12-23 at 8.58.56 PM.png")
	if err := os.WriteFile(shot, []byte("\x89PNG\r\n\x1a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, compact := range []bool{false, true} {
		for _, over := range []string{"conversation", "message box", "subagent"} {
			t.Run(pick(compact, "compact ", "")+over, func(t *testing.T) {
				m := newModel(config.Default(), "")
				signal.Update(m.Prefs, func(p prefs) prefs { p.CompactChat = compact; return p })
				signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n", Source: "self"}})
				signal.Set(m.sessions.Attached, []string{"s"})
				signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "n", Agent: "claude", Project: "/tmp"}})
				signal.Set(m.layout.Selected, "s")
				state := m.chatState("s")
				state.loading = true
				signal.Set(state.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Conversation: "c",
					Messages: []*protocol.ChatMessage{{Role: "assistant", Text: "Send me a screenshot."}}}})
				p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(m, "s", 1) }, ggui.Sz(900, 700))
				defer p.Close()
				m.post = p.Post
				fell := false
				p.OnDrop(func(ggui.DropEvent) { fell = true })
				p.Frame()

				at := ggui.Pt(450, 250)
				switch over {
				case "message box":
					field, ok := p.Semantics().Find(ggui.RoleTextField, T("Message"))
					if !ok {
						t.Fatalf("no message box:\n%s", p.Semantics().String())
					}
					at = field.Rect.Center()
				case "subagent":
					signal.Set(state.agent, "a")
					p.Frame()
				}
				p.DropPaths(at, shot)
				if got := signal.Peek(state.attached); fell || !slices.Equal(got, []string{shot}) {
					t.Fatalf("attached %q, fell through to the window: %v", got, fell)
				}
				if got := signal.Peek(state.agent); got != "" {
					t.Fatalf("still showing subagent %q, over the attached file", got)
				}
			})
		}
	}
}

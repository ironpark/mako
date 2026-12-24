package gui

import (
	"bytes"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"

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
				field, typing := p.Semantics().Find(ggui.RoleTextField, T("Message"))
				if typing {
					p.Click(field.Rect.Center())
					p.Text("look")
				}
				for _, held := range []bool{true, false} {
					if p.DragEnd(); held {
						p.DragOver(at)
					}
					p.Frame()
					if signal.Peek(state.dropOver) != held {
						t.Fatalf("framed %v with files held over it %v", !held, held)
					}
				}
				if typing {
					p.Text(" here")
					if got := m.composerDraft("s"); got != "look here" {
						t.Fatalf("draft %q after files were held over the chat", got)
					}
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

// Files dropped anywhere on a new session's tab, and an image pasted in its
// box, show there and go with the first prompt, by the paths the session's
// node has them at.
func TestANewSessionStartsWithTheFilesDropped(t *testing.T) {
	for _, node := range []string{"local", "studio"} {
		t.Run(node, func(t *testing.T) {
			m, opened := launchTestModel(t)
			t.Setenv("TMPDIR", t.TempDir()) // after the daemon's socket, whose path must be short
			signal.Update(m.sessions.Nodes, func(ns []*protocol.Node) []*protocol.Node {
				return append(slices.Clone(ns), &protocol.Node{Id: "studio", Name: "studio", Revision: protocol.Revision, Agents: ns[0].GetAgents()})
			})
			dir := t.TempDir()
			shot, extra := filepath.Join(dir, "shot one.png"), filepath.Join(dir, "extra.txt")
			for _, p := range []string{shot, extra} {
				if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			l := m.openNew(node, dir)
			id := m.layout.peekActiveTab()
			p := ggui.ProbeBuilder(func() ggui.Widget { return launchView(m, id) }, ggui.Sz(900, 700))
			defer p.Close()
			m.post = p.Post
			fell := false
			p.OnDrop(func(ggui.DropEvent) { fell = true })
			var clip *platform.MemoryClipboard
			p.OnFrame(func() { clip, _ = ggui.CurrentClipboard().(*platform.MemoryClipboard) })
			p.Frame()

			field, ok := p.Semantics().Find(ggui.RoleTextField, T("First prompt"))
			if !ok || clip == nil {
				t.Fatalf("no prompt or clipboard:\n%s", p.Semantics().String())
			}
			p.DropPaths(ggui.Pt(450, 200), shot) // over the greeting
			p.DropPaths(field.Rect.Center(), extra)
			p.Frame()
			if got := signal.Peek(l.Form).Attached; fell || !slices.Equal(got, []string{shot, extra}) {
				t.Fatalf("attached %q, fell through to the window: %v", got, fell)
			}
			p.Tap(Tf("Remove %s", "extra.txt"))
			p.Frame()

			field, _ = p.Semantics().Find(ggui.RoleTextField, T("First prompt"))
			p.Click(field.Rect.Center())
			clip.WriteImage([]byte("\x89PNG\r\n\x1a\nimage"))
			p.Type(ggui.Mods{Meta: runtime.GOOS == "darwin", Ctrl: runtime.GOOS != "darwin"}, ggui.KeyV)
			probeUntil(t, p, "the pasted image attached", func() bool { return len(signal.Peek(l.Form).Attached) == 2 })
			files := signal.Peek(l.Form).Attached
			if files[0] != shot || filepath.Dir(files[1]) != clipboardDir() {
				t.Fatalf("attached %q, want the screenshot and the pasted image", files)
			}

			p.Text("look")
			p.Type(ggui.Mods{}, ggui.KeyEnter)
			var req *protocol.OpenSession
			probeUntil(t, p, "the session opened", func() bool {
				select {
				case req = <-opened:
				default:
				}
				return req != nil
			})
			if node != "local" {
				for i, f := range files {
					files[i] = "/staged/" + node + "/" + filepath.Base(f)
				}
			}
			if want := "look " + shellQuote(files[0]) + " " + shellQuote(files[1]); req.GetPrompt() != want {
				t.Fatalf("prompt %q, want %q", req.GetPrompt(), want)
			}
		})
	}
}

// A full-screen screenshot of a 4K display is larger than makod sends: one
// on this machine still shows as its picture, not as a file name.
func TestALargeImageDroppedShowsItsPicture(t *testing.T) {
	m, _ := launchTestModel(t)
	dir := t.TempDir()
	shot := filepath.Join(dir, "shot.png")
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 384, 216))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shot, data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	m.openNew("local", dir)
	id := m.layout.peekActiveTab()
	p := ggui.ProbeBuilder(func() ggui.Widget { return launchView(m, id) }, ggui.Sz(900, 700))
	defer p.Close()
	m.post = p.Post
	p.Frame()
	p.DropPaths(ggui.Pt(450, 200), shot)
	for _, node := range []string{"local", "studio"} {
		var got *decodedImage
		fetchImage(m, node, shot, ggui.Sz(2*thumbW, 2*thumbH), func(d decodedImage, err error) {
			if err != nil {
				t.Error(err)
			}
			got = &d
		})
		probeUntil(t, p, "the image read", func() bool { return got != nil })
		if shown := got.Img != nil; shown != (node == "local") || got.File.GetTruncated() == shown {
			t.Fatalf("on %s: picture %v, truncated %v", node, shown, got.File.GetTruncated())
		}
	}
	probeUntil(t, p, "the thumbnail", func() bool {
		_, ok := p.Semantics().Find(ggui.RoleImage, "shot.png")
		return ok
	})
}

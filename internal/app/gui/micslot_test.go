package gui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The place told for Dictation's microphone is just left of the box's
// buttons, follows the right panel, and is there only while a box shows.
func TestMicSlotIsToldWhereverABoxShows(t *testing.T) {
	for _, compact := range []bool{false, true} {
		m := newShortcutsTestModel(t)
		t.Cleanup(m.mic.writer.wait)
		signal.Update(m.Prefs, func(p prefs) prefs { p.CompactChat = compact; return p })
		signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n1", Source: "self"}})
		signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "n1", Source: "self", Revision: protocol.RevisionSideQuestion}})
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "ant000000", NodeId: "n1", Agent: "claude", Caps: protocol.CapChat | protocol.CapHooks | protocol.CapSideQuestion}})
		p := ggui.ProbeBuilder(func() ggui.Widget { return window(m) }, ggui.Sz(1700, 900))
		p.Setup(func() { setup(m) })
		p.Frame()
		t.Cleanup(p.Close)

		path := filepath.Join(os.Getenv("MAKO_HOME"), "run", micSlotFile)
		m.mic.writer.wait()
		if _, err := os.Stat(path); err == nil {
			t.Fatalf("compact %v: a window without the plugin wrote %s", compact, path)
		}
		signal.Set(m.plugins.List, []*protocol.PluginInfo{{Id: dictationPlugin, State: protocol.PluginRunning}})
		told := func() *micPlace {
			t.Helper()
			// Until the panels are done sliding.
			for last, since := m.mic.told, time.Now(); time.Since(since) < 200*time.Millisecond; p.Frame() {
				if m.mic.told != last {
					last, since = m.mic.told, time.Now()
				}
			}
			m.mic.writer.wait()
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var got micReport
			if err := json.Unmarshal(body, &got); err != nil || got.Pid != os.Getpid() {
				t.Fatalf("%s: %v", body, err)
			}
			return got.Slot
		}
		beside := func(name string) *micPlace {
			t.Helper()
			at := told()
			if at == nil {
				t.Fatalf("compact %v: no place beside %q:\n%s", compact, name, p.Semantics().String())
			}
			var button ggui.Rect
			if found, ok := p.FindRole(ggui.RoleButton, name); ok {
				button = found.Rect
			} else if text, ok := p.FindText(name); ok {
				button = text.Rect
			} else {
				t.Fatalf("compact %v: no %q:\n%s", compact, name, p.Semantics().String())
			}
			if gap := button.Origin.X - (1700 - at.Right); gap < 0 || gap > 32 {
				t.Errorf("compact %v: the place ends %v before %q", compact, gap, name)
			}
			if off := (900 - at.Bottom - roundButtonSize/2) - (button.Origin.Y + button.Size.H/2); off < -2 || off > 2 {
				t.Errorf("compact %v: the place is %v lower than %q", compact, off, name)
			}
			return at
		}

		signal.Set(m.chrome.DetailsOpen, false)
		m.showTab("ant000000")
		signal.Set(m.sessions.Attached, []string{"ant000000"})
		m.setChatMode("ant000000", true)
		closed := *beside("/side")
		signal.Set(m.chrome.DetailsOpen, true)
		if open := *beside("/side"); open.Right <= closed.Right {
			t.Errorf("compact %v: opening the right panel left it at %v", compact, open.Right)
		}
		// A session without a terminal to draw is only asked about.
		m.setChatMode("ant000000", false)
		if id := signal.Untrack(m.micSlotShown); id != "" {
			t.Errorf("compact %v: the terminal of %q has a place", compact, id)
		}
		m.setChatMode("ant000000", true)
		m.openNew("n1", "/work")
		beside(T("Start session"))
		signal.Set(m.settings.Page, "settings")
		if at := told(); at != nil {
			t.Errorf("compact %v: Settings has a place, %+v", compact, *at)
		}
		signal.Set(m.settings.Page, "workspace")
		beside(T("Start session"))
		for _, state := range []string{protocol.PluginDisabled, protocol.PluginWaiting, protocol.PluginDenied, protocol.PluginFailed, protocol.PluginBlocked} {
			signal.Set(m.plugins.List, []*protocol.PluginInfo{{Id: dictationPlugin, State: state}})
			if at := told(); at != nil {
				t.Errorf("compact %v: the plugin is %s and has a place, %+v", compact, state, *at)
			}
			signal.Set(m.plugins.List, []*protocol.PluginInfo{{Id: dictationPlugin, State: protocol.PluginReady}})
			beside(T("Start session"))
		}
	}
}

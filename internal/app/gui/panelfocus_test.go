package gui

import (
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

// The shortcut that opens the right panel puts the keyboard in its text box,
// and closing it gives the keyboard back to the pane.
func TestPanelOpenedByKeyTakesTheKeys(t *testing.T) {
	m, p, s1, _ := panelBoxProbe(t)
	m.setShortcut("toggle_details", "cmd+d")
	signal.Set(m.chrome.DetailsOpen, false)
	probeFrames(p, 30)
	m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
	probeFrames(p, 3)

	p.Key("cmd+d")
	probeFrames(p, 30)
	typeInBox(t, p, "jazz", "jazz")
	if got := s1.typed(); got != "" {
		t.Fatalf("the terminal was sent %q", got)
	}

	p.Key("cmd+d")
	probeFrames(p, 30)
	p.Text("ls")
	probeFrames(p, 3)
	if got := s1.typed(); got != "ls" {
		t.Fatalf("the terminal was sent %q after the panel closed, want what was typed", got)
	}
}

// Opened any other way, or with nothing to type in, the panel leaves the
// keyboard where it was.
func TestPanelLeavesTheKeysOtherwise(t *testing.T) {
	for name, open := range map[string]func(*model, *ggui.Probe){
		"not by key": func(m *model, _ *ggui.Probe) { m.chrome.toggleDetails() },
		"no text box": func(m *model, p *ggui.Probe) {
			signal.Set(m.chrome.DetailTab, agentsTab)
			p.Key("cmd+d")
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, p, s1, _ := panelBoxProbe(t)
			m.setShortcut("toggle_details", "cmd+d")
			if name == "no text box" {
				src := `{"version":1,"root":{"id":"window","row":[
					{"id":"workspace","column":[{"panes":"main","grow":1}],"grow":1},
					{"id":"details","stack":["mako.files","mako.agents"],"size":320,"collapsible":true}]}}`
				m.showWindowLayout(winSource{body: src})
			}
			signal.Set(m.chrome.DetailsOpen, false)
			probeFrames(p, 30)
			m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
			probeFrames(p, 3)
			open(m, p)
			probeFrames(p, 30)
			if !signal.Peek(m.chrome.DetailsOpen) {
				t.Fatal("the panel did not open")
			}
			p.Text("ls")
			probeFrames(p, 3)
			if got := s1.typed(); got != "ls" {
				t.Fatalf("the terminal was sent %q, want what was typed", got)
			}
		})
	}
}

// A panel still waiting for something to type in lets the keyboard be as soon
// as the user goes on typing where it is, moves it to another pane or closes
// the panel: a page that shows its box later must not take it then.
func TestPanelWaitsForTheKeysOnlyWhileTheUserDoes(t *testing.T) {
	for name, tc := range map[string]struct {
		goOn  func(*model, *ggui.Probe)
		waits bool
	}{
		"nothing":  {func(*model, *ggui.Probe) {}, true},
		"types on": {func(_ *model, p *ggui.Probe) { p.Key("a") }, false},
		"closes":   {func(m *model, _ *ggui.Probe) { m.chrome.toggleDetails() }, false},
		"another pane has the keys": {func(m *model, _ *ggui.Probe) {
			m.layout.panesWithKeys = map[paneRef]bool{{Key: "space:other", GroupID: 1}: true}
			shortcutStateFor(m, "").focusedHandler = nil
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			m, p, _, _ := panelBoxProbe(t)
			m.setShortcut("toggle_details", "cmd+d")
			src := `{"version":1,"root":{"id":"window","row":[
				{"id":"workspace","column":[{"panes":"main","grow":1}],"grow":1},
				{"id":"details","stack":["mako.files","mako.agents"],"size":320,"collapsible":true}]}}`
			m.showWindowLayout(winSource{body: src})
			signal.Set(m.chrome.DetailsOpen, false)
			probeFrames(p, 30)
			m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
			probeFrames(p, 3)
			p.Key("cmd+d")
			probeFrames(p, 3)
			f := m.layout.panelFocus
			if f == nil {
				t.Fatal("the panel does not wait for a box")
			}
			tc.goOn(m, p)
			if got := m.panelFocusWaits(f); got != tc.waits {
				t.Fatalf("waits %v, want %v", got, tc.waits)
			}
		})
	}
}

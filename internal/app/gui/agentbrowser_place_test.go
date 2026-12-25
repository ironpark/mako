package gui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/blockview"
	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/uiblock"
)

// An agent's browser tab is one native view. Opened, it shows beside the
// session; shown by show_ui in a block too, it moves there, and comes back
// once the block is out of sight.
func TestAgentBrowserTabShowsInOnePlace(t *testing.T) {
	i18n.Set("en")
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }
	const sess, block = "sessonce", "agent:sessonce/preview"
	nav, err := callAgentBrowserJSON(t, m, protocol.BrowserActionRequest{Op: "navigate", SessionID: sess, URL: "https://example.com"})
	if err != nil {
		t.Fatal(err)
	}
	m.setAgentBlocks([]*protocol.AgentBlock{{Name: block, SessionId: sess, Title: "Preview", Index: -1}})

	id, _ := json.Marshal(nav.TabID)
	tree, err := uiblock.Read([]byte(`{"kind": "column", "children": [
		{"kind": "browser", "key": "view", "tabId": ` + string(id) + `, "height": 380}]}`))
	if err != nil {
		t.Fatal(err)
	}
	inBlock := ggui.State(false)
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, widget.Row(
			widget.Expanded(sessionBrowserPanel(m, sess, m.chatState(sess))),
			widget.Expanded(ggui.View(inBlock, func(in bool) ggui.Widget {
				if !in {
					return widget.EmptyBox()
				}
				v := blockview.NewTreeView(guiBlockHost{m: m, panel: true}, block, "", blockview.NewForm(), tree.Root)
				return v.Node(tree.Root, false)
			})),
		).Stretch())
	}, ggui.Sz(1600, 560))
	t.Cleanup(func() { p.Close(); m.shutdown() })

	// Only the drawer beside the session has a button to hide it.
	check := func(when string, drawer, note bool) {
		t.Helper()
		p.Frame()
		p.Frame()
		s := p.Semantics().String()
		if n := strings.Count(s, `textfield "Address"`); !note && n != 1 {
			t.Fatalf("%s: the tab's one web view is drawn in %d places:\n%s", when, n, s)
		}
		if got := strings.Contains(s, "Hide browser"); got != drawer {
			t.Fatalf("%s: drawn beside the session = %v, want %v:\n%s", when, got, drawer, s)
		}
		if got := strings.Contains(s, "Show here"); got != note {
			t.Fatalf("%s: the block says it is elsewhere = %v, want %v:\n%s", when, got, note, s)
		}
	}
	check("opened", true, false)
	signal.Set(inBlock, true)
	check("shown in a block", false, false)

	m.revealBlock(layoutdoc.BlockFiles)
	check("another tab of the panel chosen", true, false)
	m.revealBlock(block)
	check("the block's tab chosen again", false, false)

	m.showTab(nav.TabID)
	check("in a tab of its own", false, true)
	b, _ := p.Find("Show here")
	p.Click(b.Center())
	check("taken from the tab", false, false)
	if m.layout.webTab(nav.TabID).Ctrl.Closed() {
		t.Fatal("moving the tab closed its page")
	}

	signal.Set(inBlock, false)
	check("the block gone", true, false)
}

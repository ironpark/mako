package gui

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// What is highlighted in a chat is told once the button is let go, and only
// to a Definition plugin that is on.
func TestAHighlightInAChatIsTold(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("the ship and the sea ", 60))
	w := newLookUpWindow(t, func(w *lookUpWindow) ggui.Widget {
		signal.Set(w.m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude"}})
		var msgs []*protocol.ChatMessage
		for i, text := range []string{"What is it?", "An ephemeral lighthouse.", "And then?", long} {
			msgs = append(msgs, &protocol.ChatMessage{Role: pick(i%2 == 0, "user", "assistant"), Text: text, Id: strconv.Itoa(i)})
		}
		find := &chatFinder{marks: map[string]rowMark{}}
		_, feed := chatFeed(w.m, "s", w.m.chatState("s"), ggui.State(chatTurns(msgs, nil)), widget.EmptyBox(), nil, find)
		w.area = find.area
		return feed
	})
	told := func() string {
		t.Helper()
		w.frames(3)
		w.m.highlight.wait()
		path := filepath.Join(os.Getenv("MAKO_HOME"), "run", chatSelectionFile)
		body, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return ""
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		var got chatSelection
		if err := json.Unmarshal(body, &got); err != nil || got.Session != "s" {
			t.Fatalf("%s: %v", body, err)
		}
		return got.Text
	}
	word := w.at(t, "ephemeral", 0)
	end := w.at(t, "lighthouse", 0)
	from, to := ggui.Pt(word.Origin.X+1, word.Center().Y), ggui.Pt(end.Origin.X+end.Size.W-1, end.Center().Y)
	drag := func(from, to ggui.Point) {
		w.Press(to) // or a second drag from the same place would be a double click
		w.Release(to)
		w.frames(2)
		w.Press(from)
		w.frames(2)
		w.Move(to)
	}

	drag(from, to)
	w.Release(to)
	if got := told(); got != "" {
		t.Fatalf("told %q without the plugin", got)
	}

	plugin := &protocol.PluginInfo{Id: definitionPlugin, State: protocol.PluginRunning}
	signal.Set(w.m.plugins.List, []*protocol.PluginInfo{plugin})
	drag(from, to)
	if got := told(); got != "" {
		t.Fatalf("told %q before the button was let go", got)
	}
	w.Release(to)
	if got := told(); got != "ephemeral lighthouse" {
		t.Fatalf("told %q", got)
	}
	if got := told(); got != "" {
		t.Fatalf("told %q again", got)
	}

	middle := end.Center()
	w.Press(middle)
	w.Release(middle)
	if got := told(); got != "" {
		t.Fatalf("a click told %q", got)
	}

	// What the page's find selects is not a highlight.
	w.area.Find("ephemeral", 0, 0)
	if got := told(); got != "" {
		t.Fatalf("a find told %q", got)
	}

	w.m.tellChatSelection("s", long)
	if got := told(); got != "" {
		t.Fatalf("told a selection of %d bytes", len(got))
	}
}

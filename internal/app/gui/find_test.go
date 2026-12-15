package gui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestChatMatchesAreTheWordsOfItsTurns(t *testing.T) {
	turns := chatTurns([]*protocol.ChatMessage{
		{Role: "user", Text: "Fix the Path"},
		{Role: "tool", Id: "t1", Tool: "Bash", Text: `{"command":"cat path"}`},
		{Role: "assistant", Text: "The path was wrong; the PATH is set now."},
	}, nil)
	got := chatMatches(turns, "path")
	if len(got) != 3 || got[0].n != 0 || got[1].n != 0 || got[2].n != 1 || got[1].key != got[2].key || got[0].key == got[1].key {
		t.Fatalf("matches %+v, want the user's one and the agent's two, the tool's none", got)
	}
	if chatMatches(turns, "") != nil {
		t.Fatal("no words found something")
	}
}

func TestFindInAChatSelectsTheMatchInItsTurn(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp"}})
	signal.Set(m.layout.Selected, "s")
	state := m.chatState("s")
	state.loading = true
	var messages []*protocol.ChatMessage
	for i := range 300 {
		text := fmt.Sprintf("turn %d", i)
		if i == 10 || i == 250 {
			text = fmt.Sprintf("turn %d mentions the Haystack here", i)
		}
		messages = append(messages, &protocol.ChatMessage{Role: "user", Text: text})
	}
	signal.Set(state.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Conversation: "c", Messages: messages}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return chatView(m, "s", 1) }, ggui.Sz(900, 700))
	defer p.Close()
	p.Frame()
	selected := func() string {
		for _, n := range p.Semantics().All() {
			if n.Role == ggui.RoleText && n.SelEnd > n.SelStart {
				return n.Name
			}
		}
		return ""
	}
	signal.Set(m.overlays.FindText, "haystack")
	m.openFind()
	for range 8 {
		p.Frame()
	}
	if got := selected(); got != "turn 250 mentions the Haystack here" {
		t.Fatalf("find selected in %q, want the latest match, in turn 250", got)
	}
	if bar := p.Semantics().String(); !strings.Contains(bar, "1/2") {
		t.Fatalf("the bar does not say 1/2:\n%s", bar)
	}
	// Enter goes to the match before, far up the conversation.
	p.Key("enter")
	for range 8 {
		p.Frame()
	}
	if got := selected(); got != "turn 10 mentions the Haystack here" {
		t.Fatalf("Enter selected in %q, want turn 10", got)
	}
	p.Key("escape")
	p.Frame()
	if signal.Peek(m.overlays.FindOpen) {
		t.Fatal("Escape left the find bar open")
	}
}

func TestFindFieldDeletesALineWithCmd(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp"}})
	signal.Set(m.layout.Selected, "s")
	var found []string
	f := finder{run: func(needle string, _ bool) findPlace {
		found = append(found, needle)
		return findPlace{}
	}, end: func() {}}
	p := ggui.ProbeBuilder(func() ggui.Widget { return findBar(m, "s", f) }, ggui.Sz(600, 120))
	defer p.Close()
	m.openFind()
	p.Frame()

	// Cmd+Backspace deletes back to the start, as on macOS, and finds again.
	p.Text("alpha beta")
	for range len("beta") {
		p.Type(ggui.Mods{}, ggui.KeyArrowLeft)
	}
	p.Type(ggui.Mods{Meta: true}, ggui.KeyBackspace)
	if got := signal.Peek(m.overlays.FindText); got != "beta" {
		t.Fatalf("after Cmd+Backspace: got %q, want %q", got, "beta")
	}
	if len(found) == 0 || found[len(found)-1] != "beta" {
		t.Fatalf("the find last ran for %v, want last %q", found, "beta")
	}

	// Cmd+Fn+Backspace deletes forward to the end.
	p.Type(ggui.Mods{Meta: true}, ggui.KeyDelete)
	if got := signal.Peek(m.overlays.FindText); got != "" {
		t.Fatalf("after Cmd+Fn+Backspace: got %q, want empty", got)
	}

	// Option+Backspace still deletes one word.
	p.Text("alpha beta")
	p.Type(ggui.Mods{Alt: true}, ggui.KeyBackspace)
	if got := signal.Peek(m.overlays.FindText); got != "alpha " {
		t.Fatalf("after Option+Backspace: got %q, want %q", got, "alpha ")
	}
}

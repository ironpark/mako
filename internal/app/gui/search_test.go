package gui

import (
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
)

func TestProjectSearchFieldDeletesALineWithCmd(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.overlays.searchFocus.Focus()
	p := ggui.ProbeBuilder(func() ggui.Widget { return searchPanel(m) }, ggui.Sz(760, 400))
	defer p.Close()
	p.Frame()

	p.Text("alpha beta")
	for range len("beta") {
		p.Type(ggui.Mods{}, ggui.KeyArrowLeft)
	}
	p.Type(ggui.Mods{Meta: true}, ggui.KeyBackspace)
	if got := signal.Peek(m.overlays.SearchQuery); got != "beta" {
		t.Fatalf("after Cmd+Backspace: got %q, want %q", got, "beta")
	}
	p.Type(ggui.Mods{Meta: true}, ggui.KeyDelete)
	if got := signal.Peek(m.overlays.SearchQuery); got != "" {
		t.Fatalf("after Cmd+Fn+Backspace: got %q, want empty", got)
	}
	p.Text("alpha beta")
	p.Type(ggui.Mods{Alt: true}, ggui.KeyBackspace)
	if got := signal.Peek(m.overlays.SearchQuery); got != "alpha " {
		t.Fatalf("after Option+Backspace: got %q, want %q", got, "alpha ")
	}
}

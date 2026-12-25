package gui

import (
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/wire/config"
)

func TestAdaptiveTitlesSwitchSaves(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return sessionTitlesSection(m) }, ggui.Sz(1000, 3000))
	defer p.Close()
	p.Frame()
	for _, want := range []bool{true, false} {
		sw, ok := p.Find(T("Auto-refresh session titles"))
		if !ok {
			t.Fatalf("no switch among the session titles:\n%s", p.Semantics().String())
		}
		p.Click(sw.Center())
		p.Frame()
		m.persist.sync()
		loaded, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		if loaded.AdaptiveTitles != want || m.cfg.AdaptiveTitles != want {
			t.Fatalf("saved %v, held %v, want %v", loaded.AdaptiveTitles, m.cfg.AdaptiveTitles, want)
		}
	}
}

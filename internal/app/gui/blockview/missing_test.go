package blockview

import (
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

func TestMissingPluginCardRendersOffersAndInvokesInstall(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	busy := ggui.State(false)
	installed := false
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return MissingPluginCard("plugin:ci-status/ci", []MissingOffer{{
			PluginID:    "ci-status",
			Version:     "1.0.0",
			Registry:    "official",
			Fingerprint: "abcdef01",
			Busy:        func() bool { return signal.Get(busy) },
			Install:     func() { installed = true },
		}})
	}, ggui.Sz(480, 260))
	defer p.Close()
	p.Frame()

	sem := p.Semantics().String()
	if !strings.Contains(sem, T("Not installed on this node")) || !strings.Contains(sem, Tf("Install %s on this node", "ci-status")) {
		t.Fatalf("unexpected semantics:\n%s", sem)
	}
	p.Tap(Tf("Install %s on this node", "ci-status"))
	p.Frame()
	if !installed {
		t.Fatal("expected Install callback to fire")
	}
}

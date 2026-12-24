package gui

import (
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestFollowUpBehaviorSaves(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return generalSettings(m) }, ggui.Sz(1000, 4000))
	defer p.Close()
	p.Frame()
	for _, c := range []struct{ label, want string }{{"Queue", config.FollowUpQueue}, {"Steer", config.FollowUpSteer}} {
		at, ok := p.Find(T(c.label))
		if !ok {
			t.Fatalf("no %s on the General page:\n%s", c.label, p.Semantics().String())
		}
		p.Click(at.Center())
		p.Frame()
		m.persist.sync()
		loaded, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		if followUpOf(loaded) != c.want || followUpOf(m.cfg) != c.want {
			t.Fatalf("saved %q, held %q, want %q", loaded.FollowUp, m.cfg.FollowUp, c.want)
		}
	}
}

func TestFollowUpMode(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	for _, c := range []struct {
		setting string
		other   bool
		want    protocol.SubmitMode
	}{
		{config.FollowUpSteer, false, protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED},
		{config.FollowUpSteer, true, protocol.SubmitMode_SUBMIT_MODE_QUEUE},
		{config.FollowUpQueue, false, protocol.SubmitMode_SUBMIT_MODE_QUEUE},
		{config.FollowUpQueue, true, protocol.SubmitMode_SUBMIT_MODE_STEER},
	} {
		signal.Set(m.settings.FollowUp, c.setting)
		if got := m.followUpMode(c.other); got != c.want {
			t.Errorf("%s, other %v: %v, want %v", c.setting, c.other, got, c.want)
		}
	}
}

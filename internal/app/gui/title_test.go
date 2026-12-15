package gui

import (
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestTitlesUpdateWithoutPollingOrPainting(t *testing.T) {
	link := newFakeLink()
	changed := make(chan struct{}, 16)
	conn, err := newTermConn("s", link, 80, 24, func() {}, func() { changed <- struct{}{} })
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	defer close(link.in)
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "shell", Title: "stale"}, {Id: "unattached", Title: "daemon title"}})
	m.sessions.conns["s"] = conn
	update := func(want string) {
		t.Helper()
		select {
		case <-changed:
		case <-time.After(time.Second):
			t.Fatal("title notification missing")
		}
		m.syncTitles()
		if got := signal.Peek(m.sessions.Titles)["s"]; got != want {
			t.Fatalf("title=%q, want %q", got, want)
		}
		if got := signal.Peek(m.sessions.Titles)["unattached"]; got != "daemon title" {
			t.Fatalf("unattached title=%q", got)
		}
	}
	// Snapshot metadata restores a title without needing a new OSC from the agent.
	link.in <- &protocol.StreamEvent{
		Kind:     protocol.EventSnapshot,
		Snapshot: &protocol.Snapshot{SessionId: "s", Cols: 80, Rows: 24, Title: "before attach"},
	}
	link.output(t, "body")
	update("before attach")
	// No terminal paints between these updates: hidden tab labels still change.
	link.output(t, "\x1b]2;live title\x07")
	update("live title")
	link.output(t, "\x1b]2;next title\x1b\\")
	update("next title")
	// An explicit clear must not resurrect an older title from session polling.
	link.output(t, "\x1b]2;\x07")
	update("")
}

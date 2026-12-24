package gui

import (
	"errors"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// rowRig lists sessions a, b and c, last heard from in that order, and
// returns how far c's row is below a's: two rows apart, or one once b is out.
func rowRig(t *testing.T) (m *model, p *ggui.Probe, apart func() float64) {
	t.Helper()
	m = newShortcutsTestModel(t)
	p = newShortcutsProbe(t, m)
	m.post = p.Post
	now := time.Now().Truncate(time.Minute)
	var sessions []*protocol.SessionInfo
	printed := map[string]time.Time{}
	for i, id := range []string{"a", "b", "c"} {
		sessions = append(sessions, &protocol.SessionInfo{Id: id, NodeId: "n1", Name: "row " + id, Agent: "claude", State: protocol.StateRunning})
		printed[id] = now.Add(-time.Duration(i) * time.Minute)
	}
	signal.Set(m.sessions.Sessions, sessions)
	signal.Set(m.sessions.Printed, printed)
	p.Advance(time.Second)
	return m, p, func() float64 {
		t.Helper()
		a, okA := p.Find("row a")
		c, okC := p.Find("row c")
		if !okA || !okC {
			t.Fatal("a row that stays is gone")
		}
		return c.Rect.Origin.Y - a.Rect.Origin.Y
	}
}

func TestAKilledSessionsRowFoldsOutAndBackInItsPlace(t *testing.T) {
	m, p, apart := rowRig(t)
	full := apart()
	b, _ := m.session("b")

	m.foldRow(b, false)
	p.Frame()
	m.sessions.removeSession("b") // the daemon is done before the fold is
	p.Advance(motionDuration / 3)
	if got := apart(); got >= full || got <= full/2 {
		t.Fatalf("part way out the rows are %v apart, of %v", got, full)
	}
	p.Advance(motionDuration)
	out := apart()
	if out > full/2+2 {
		t.Fatalf("folded out, the rows are %v apart, of %v", out, full)
	}

	m.foldRow(b, true) // back before it is listed
	p.Frame()
	p.Advance(motionDuration / 3)
	if got := apart(); got <= out || got >= full {
		t.Fatalf("part way in the rows are %v apart, of %v", got, full)
	}
	p.Advance(motionDuration)
	if got := apart(); got != full {
		t.Fatalf("folded in, the rows are %v apart, want %v", got, full)
	}
}

// A row coming back after its fold was forgotten opens too, from nothing.
func TestARestoredSessionsRowOpensFromNothing(t *testing.T) {
	m, p, apart := rowRig(t)
	full := apart()
	b, _ := m.session("b")
	m.sessions.removeSession("b")
	p.Frame()
	out := apart()
	m.foldRow(b, true)
	p.Frame()
	if got := apart(); got > out+2 {
		t.Fatalf("the row starts at %v, of %v to %v", got, out, full)
	}
	p.Advance(motionDuration / 3)
	if got := apart(); got <= out || got >= full {
		t.Fatalf("part way in the rows are %v apart, of %v", got, full)
	}
}

func TestRowFoldsAreForgottenOnceSettled(t *testing.T) {
	m, p, _ := undoCloseRig(t, "s1")
	m.kill("s1")
	forgotten := func() bool { return len(signal.Peek(m.sessions.Folds)) == 0 }
	probeUntil(t, p, "the fold out", func() bool { return len(m.sessions.peekList()) == 0 && forgotten() })
	pressUndoClose(p)
	if f, ok := foldOf(signal.Peek(m.sessions.Folds), "s1"); !ok || !f.open {
		t.Fatal("the row does not open with the key")
	}
	probeUntil(t, p, "the fold in", func() bool { return m.layout.peekActiveTab() == "s1" && forgotten() })
}

func TestARowFoldsBackInWhenItsKillFails(t *testing.T) {
	m, p, fd := undoCloseRig(t, "s1")
	fd.mu.Lock()
	fd.killErr = errors.New("no")
	fd.mu.Unlock()
	m.kill("s1")
	if f, ok := foldOf(signal.Peek(m.sessions.Folds), "s1"); !ok || f.open {
		t.Fatalf("fold = %+v, %v", f, ok)
	}
	probeUntil(t, p, "the row back", func() bool {
		f, ok := foldOf(signal.Peek(m.sessions.Folds), "s1")
		return ok && f.open || !ok && !m.takesUndoClose()
	})
	if _, listed := m.session("s1"); !listed || m.takesUndoClose() {
		t.Fatal("a session whose kill failed is gone, or offered to bring back")
	}
}

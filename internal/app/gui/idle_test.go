package gui

import (
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/inspect"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/botavatar"
	"github.com/ironpark/mako/internal/app/gui/codeedit"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func idleTestBaseTime() time.Time {
	base := time.Now()
	if prev := inspect.ReadIdleReport().LastSubmit; prev.After(base) {
		base = prev
	}
	return base.Add(time.Second)
}

func newIdleTestModel(t *testing.T, sessions []*protocol.SessionInfo, unread map[string]bool) *model {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.BotAvatar.Enabled = true
		p.CursorBlink = true
		return p
	})
	signal.Set(m.sessions.Sessions, sessions)
	if len(unread) > 0 {
		signal.Set(m.sessions.Unread, unread)
	}
	return m
}

func newIdleTestWidgets(t *testing.T, m *model) (*terminalView, *fakeLink, *codeedit.Editor, *ggui.StateValue[string], func()) {
	t.Helper()
	link := newFakeLink()
	conn, err := newTermConn("idle-term", link, 80, 24, func() {})
	if err != nil {
		t.Fatalf("newTermConn: %v", err)
	}
	term := newTerminalView(conn, m.termStyle, false)

	docText := ggui.State("func main() {\n\tprintln(\"idle\")\n}\n")
	editor := codeedit.New(docText, func() codeedit.Style {
		p := signal.Peek(m.Prefs)
		return codeedit.Style{
			FontSize:    p.FontSize,
			LineHeight:  p.LineHeight,
			CursorBlink: p.CursorBlink,
		}
	})

	cleanup := func() {
		term.Release()
		close(link.in)
		conn.Close()
	}
	return term, link, editor, docText, cleanup
}

func idleSessionRow(m *model, sessions []*protocol.SessionInfo) ggui.Widget {
	cells := make([]ggui.Widget, 0, len(sessions))
	for _, s := range sessions {
		id := s.GetId()
		cells = append(cells, widget.Row(
			sessionProfileAvatar(m, s, false),
			widget.Box(widget.Center(surface.Widget(&activityDot{state: m.dotFor(id)}))).Size(19, 19),
			widget.Box(widget.Center(surface.Widget(&busyGlyph{
				icon: agentGlyph(s.GetAgent(), skin.Muted).Size(17),
				busy: func() bool { return m.busy(id) },
			}))).Size(24, 24),
		).Gap(6).Align(widget.AlignCenter))
	}
	return widget.Box(widget.Row(cells...).Gap(12).Align(widget.AlignCenter)).Height(60)
}

func assertSixtySecondSilence(t *testing.T, p *ggui.WindowProbe, sampler *inspect.IdleSampler, settledAt time.Time) time.Time {
	t.Helper()

	// Anchor a fresh interval right after the window settled.
	sampler.SampleAt(settledAt)

	// With no input, the window must schedule zero frames over 60 seconds.
	if frames := p.Idle(16*time.Millisecond, 60*time.Second); len(frames) != 0 {
		t.Fatalf("window ran %d unexpected frames during 60 s idle window; first=%+v", len(frames), frames[0])
	}

	// Even if a frame check arrives 60 s later, it must skip painting and submit nothing.
	fr := p.Step(60 * time.Second)
	if fr.Painted != ggui.FrameSkipped {
		t.Fatalf("frame after 60 s silence painted %v, want %v", fr.Painted, ggui.FrameSkipped)
	}
	if fr.Next || !fr.Wake.IsZero() {
		t.Fatalf("frame after 60 s silence asked Next=%v Wake=%v, want idle", fr.Next, fr.Wake)
	}

	endAt := settledAt.Add(60 * time.Second)
	rep := sampler.SampleAt(endAt)
	if rep.Submitted != 0 {
		t.Fatalf("submitted %d GPU frames during 60 s silence, want 0", rep.Submitted)
	}
	if rep.LongestGap < 60*time.Second {
		t.Fatalf("process LongestGap = %v, want >= 60s (report=%+v)", rep.LongestGap, rep)
	}
	if rep.Idle < 60*time.Second {
		t.Fatalf("process Idle = %v, want >= 60s (report=%+v)", rep.Idle, rep)
	}
	if len(rep.Windows) == 0 {
		t.Fatalf("expected tracked window entry in idle report: %+v", rep)
	}
	for _, w := range rep.Windows {
		if w.Submitted != 0 || w.LongestGap < 60*time.Second {
			t.Fatalf("window %d did not reach 60 s GPU silence: %+v", w.WindowID, w)
		}
	}
	return endAt
}

func TestIdleWindowReachesZeroFPSAndReclaimableGPUGap(t *testing.T) {
	base := idleTestBaseTime()
	defer ggui.SetClock(func() time.Time { return base })()

	sessions := []*protocol.SessionInfo{
		{Id: "s-idle", Agent: "claude", State: protocol.StateRunning, Status: protocol.AgentIdle},
		{Id: "s-waiting", Agent: "codex", State: protocol.StateRunning, Status: protocol.AgentWaiting},
		{Id: "s-done", Agent: "gemini", State: protocol.StateRunning, Status: protocol.AgentDone},
		{Id: "s-error", Agent: "claude", State: protocol.StateRunning, Status: protocol.AgentError},
	}
	m := newIdleTestModel(t, sessions, map[string]bool{"s-done": true})
	wantAvatar := map[string]botavatar.State{
		"s-idle":    botavatar.StateIdle,
		"s-waiting": botavatar.StateWaiting,
		"s-done":    botavatar.StateDone,
		"s-error":   botavatar.StateBlocked,
	}
	wantDot := map[string]dotState{
		"s-idle":    dotRest,
		"s-waiting": dotWaiting,
		"s-done":    dotDone,
		"s-error":   dotError,
	}
	for _, s := range sessions {
		if got := m.sessionAvatarState(s); got != wantAvatar[s.GetId()] {
			t.Fatalf("session %s avatar state = %v, want %v", s.GetId(), got, wantAvatar[s.GetId()])
		}
		if got := m.dotOf(s); got != wantDot[s.GetId()] {
			t.Fatalf("session %s dot state = %v, want %v", s.GetId(), got, wantDot[s.GetId()])
		}
		if m.busy(s.GetId()) {
			t.Fatalf("session %s unexpectedly busy", s.GetId())
		}
	}
	term, link, editor, docText, cleanupWidgets := newIdleTestWidgets(t, m)

	sampler := inspect.NewIdleSampler()
	t.Cleanup(sampler.Close)

	p := ggui.NewWindowProbe(func() ggui.Widget {
		return widget.Column(
			idleSessionRow(m, sessions),
			widget.Row(
				widget.Box(surface.Widget(term)).Size(400, 400),
				widget.Box(editor.Widget()).Size(400, 400),
			),
		).Stretch()
	}, ggui.Sz(800, 460))
	t.Cleanup(func() {
		cleanupWidgets()
		p.Close()
	})
	p.Window().SetIdleMotion(ggui.IdleMotion{Unfocused: true, After: 10 * time.Second})

	// Initial frame starts finite intro animations on the 4 non-working avatars.
	fr := p.Step(0)
	if fr.Wake.IsZero() && !fr.Next {
		t.Fatal("expected initial finite avatar animations to schedule wakes")
	}

	// Focus the terminal (left pane) and verify cursor blinking schedules wakes.
	p.Click(ggui.Pt(150, 200))
	fr = p.Step(16 * time.Millisecond)
	if fr.Next || fr.Wake.IsZero() {
		t.Fatalf("focused terminal frame Next=%v Wake=%v, want scheduled wake", fr.Next, fr.Wake)
	}

	// Step past StateBlocked (10.4 s) + cursorBlinkTimeout (10 s) + IdleMotion.After (10 s).
	frames := p.Idle(16*time.Millisecond, 15*time.Second)
	if len(frames) == 0 {
		t.Fatal("expected finite avatar and cursor blink frames before settling")
	}
	last := frames[len(frames)-1]
	if last.Next || !last.Wake.IsZero() {
		t.Fatalf("idle window with focused terminal did not settle after 15 s: last=%+v", last)
	}

	// Verify 60 full seconds of GPU silence and IdleSampler.LongestGap >= 60 s.
	now := assertSixtySecondSilence(t, p, sampler, last.At)

	// Typing a key in termview after settling resumes cursor blinking immediately
	// and settles again 10 s later.
	p.Text("a")
	fr = p.Step(16 * time.Millisecond)
	now = now.Add(16 * time.Millisecond)
	if fr.Next || fr.Wake.IsZero() {
		t.Fatalf("key input in settled terminal did not resume cursor blink: Next=%v Wake=%v", fr.Next, fr.Wake)
	}
	if got := link.typed(); got != "a" {
		t.Fatalf("terminal input = %q, want %q (confirming terminal held focus)", got, "a")
	}
	frames = p.Idle(16*time.Millisecond, 12*time.Second)
	if len(frames) == 0 {
		t.Fatal("expected terminal cursor blink frames after key press resume")
	}
	last = frames[len(frames)-1]
	if last.Next || !last.Wake.IsZero() {
		t.Fatalf("terminal cursor did not stop blinking 10 s after key press: last=%+v", last)
	}
	now = now.Add(last.At.Sub(fr.At))

	// Focus the code editor (right pane): caret blinking wakes immediately,
	// settles after 10 s, and achieves another 60 s submission-free GPU gap.
	p.Click(ggui.Pt(600, 200))
	fr = p.Step(16 * time.Millisecond)
	now = now.Add(16 * time.Millisecond)
	if fr.Next || fr.Wake.IsZero() {
		t.Fatalf("focused code editor frame Next=%v Wake=%v, want scheduled caret blink wake", fr.Next, fr.Wake)
	}
	frames = p.Idle(16*time.Millisecond, 12*time.Second)
	if len(frames) == 0 {
		t.Fatal("expected code editor caret blink frames before settling")
	}
	last = frames[len(frames)-1]
	if last.Next || !last.Wake.IsZero() {
		t.Fatalf("idle window with focused code editor did not settle after 12 s: last=%+v", last)
	}
	now = now.Add(last.At.Sub(fr.At))
	now = assertSixtySecondSilence(t, p, sampler, now)

	// Typing a key in codeedit after settling resumes caret blinking immediately
	// and settles again 10 s later.
	p.Text("!")
	fr = p.Step(16 * time.Millisecond)
	if fr.Next || fr.Wake.IsZero() {
		t.Fatalf("key input in settled code editor did not resume caret blink: Next=%v Wake=%v", fr.Next, fr.Wake)
	}
	if !strings.Contains(signal.Peek(docText), "!") {
		t.Fatalf("code editor text = %q, want inserted '!' (confirming editor held focus)", signal.Peek(docText))
	}
	frames = p.Idle(16*time.Millisecond, 12*time.Second)
	if len(frames) == 0 {
		t.Fatal("expected code editor caret blink frames after key press resume")
	}
	last = frames[len(frames)-1]
	if last.Next || !last.Wake.IsZero() {
		t.Fatalf("code editor caret did not stop blinking 10 s after key press: last=%+v", last)
	}
	_ = now
}

func TestIdleUnfocusedWindowStopsWorkingAnimationAndResumesOnFocus(t *testing.T) {
	base := idleTestBaseTime()
	defer ggui.SetClock(func() time.Time { return base })()

	sessions := []*protocol.SessionInfo{
		{Id: "s-working", Agent: "claude", State: protocol.StateRunning, Status: protocol.AgentWorking, Busy: true},
	}
	m := newIdleTestModel(t, sessions, nil)
	if got := m.sessionAvatarState(sessions[0]); got != botavatar.StateWorking {
		t.Fatalf("working session avatar state = %v, want %v", got, botavatar.StateWorking)
	}
	if got := m.dotOf(sessions[0]); got != dotWorking {
		t.Fatalf("working session dot state = %v, want %v", got, dotWorking)
	}
	if !m.busy("s-working") {
		t.Fatal("working session expected busy() == true")
	}
	term, _, editor, _, cleanupWidgets := newIdleTestWidgets(t, m)

	sampler := inspect.NewIdleSampler()
	t.Cleanup(sampler.Close)

	p := ggui.NewWindowProbe(func() ggui.Widget {
		return widget.Column(
			idleSessionRow(m, sessions),
			thinkingRow("Thinking…"),
			widget.Row(
				widget.Box(surface.Widget(term)).Size(400, 400),
				widget.Box(editor.Widget()).Size(400, 400),
			),
		).Stretch()
	}, ggui.Sz(800, 460))
	t.Cleanup(func() {
		cleanupWidgets()
		p.Close()
	})
	p.Window().SetIdleMotion(ggui.IdleMotion{Unfocused: true, After: 10 * time.Second})

	p.Step(0)

	// Focus terminal while an agent is actively working.
	p.Click(ggui.Pt(150, 200))
	fr := p.Step(16 * time.Millisecond)
	if !fr.Next && fr.Wake.IsZero() {
		t.Fatalf("working session with focused terminal did not schedule animation: %+v", fr)
	}

	// Even past IdleMotion.After (10 s), active work animation stays alive while focused.
	frames := p.Idle(16*time.Millisecond, 12*time.Second)
	if len(frames) == 0 {
		t.Fatal("expected active working frames while window is focused")
	}
	last := frames[len(frames)-1]
	if !last.Next && last.Wake.IsZero() {
		t.Fatalf("active AgentWorking animation froze while window remained focused: last=%+v", last)
	}

	// Unfocusing the OS window immediately stops ALL wake scheduling (StateWorking
	// avatar + dotWorking + busyGlyph + blinking terminal cursor).
	p.SetFocused(false)
	fr = p.Step(16 * time.Millisecond)
	if fr.Next || !fr.Wake.IsZero() {
		t.Fatalf("unfocused window with AgentWorking + terminal still asked Next=%v Wake=%v, want idle", fr.Next, fr.Wake)
	}
	now := assertSixtySecondSilence(t, p, sampler, last.At.Add(16*time.Millisecond))

	// Refocusing the OS window immediately resumes active work animation.
	p.SetFocused(true)
	fr = p.Step(16 * time.Millisecond)
	now = now.Add(16 * time.Millisecond)
	if !fr.Next && fr.Wake.IsZero() {
		t.Fatalf("refocusing window did not resume AgentWorking animation: %+v", fr)
	}

	// Switch focus to codeedit.Editor, verify active animation while focused,
	// immediate silence on unfocus, and immediate resume on refocus.
	p.Click(ggui.Pt(600, 200))
	fr = p.Step(16 * time.Millisecond)
	now = now.Add(16 * time.Millisecond)
	if !fr.Next && fr.Wake.IsZero() {
		t.Fatalf("working session with focused code editor did not schedule animation: %+v", fr)
	}
	p.SetFocused(false)
	fr = p.Step(16 * time.Millisecond)
	now = now.Add(16 * time.Millisecond)
	if fr.Next || !fr.Wake.IsZero() {
		t.Fatalf("unfocused window with AgentWorking + code editor still asked Next=%v Wake=%v, want idle", fr.Next, fr.Wake)
	}
	_ = assertSixtySecondSilence(t, p, sampler, now)

	p.SetFocused(true)
	fr = p.Step(16 * time.Millisecond)
	if !fr.Next && fr.Wake.IsZero() {
		t.Fatalf("refocusing window with code editor did not resume AgentWorking animation: %+v", fr)
	}
}

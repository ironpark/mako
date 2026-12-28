package gui

import (
	"cmp"
	"image/color"
	"math"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// An agent's row fills with green, from its left edge, as the agent tells
// how much of its job is done (the MCP tool report_progress), unless the user
// turned that off, or in the colour they picked, in Settings ▸ Appearance.
// Once the job is finished the fill is a little stronger, and stronger again
// once its work is merged and the session can go, each in a colour of its own
// if the user picked one.

const (
	// fullRowFor is how long the row of a finished job stays full when its
	// agent's status tells nothing of whether the user has looked at it, and
	// staleRowAfter how long a job not finished is believed without a word.
	fullRowFor    = 30 * time.Minute
	staleRowAfter = 12 * time.Hour

	// The motion is a short glide to each new share an agent tells.
	rowFillDuration = 250 * time.Millisecond
	rowFillRadius   = 8
	// The fill is a quiet tint under the row's text, and ends in a soft edge.
	rowFillOpacity = 0.16
	// A finished job's row stands out a little more than one under way.
	rowDoneOpacity = 0.26
	// One that can be deleted stands out the most, and is still a tint.
	rowMergedOpacity = 0.36
	rowFillEdge      = 36

	// rowCreep is how much of the rest the fill may cover before the agent
	// tells of more, and rowCreepEvery how often it steps further.
	rowCreep      = 0.9
	rowCreepEvery = 2 * time.Second
)

var (
	rowFillSlot    = ggui.NewSlot[*ggui.Motion]("agent row progress")
	rowStageSlot   = ggui.NewSlot[*ggui.Motion]("agent row stage")
	rowCreepSlot   = ggui.NewSlot[*time.Time]("agent row creep")
	rowFillPainted func(id string, share float64) // test hook, nil in production
)

// rowFillID is what the fill's motion is kept under as rows are rebuilt.
// scope distinguishes simultaneous placements of the same session's row in
// one window (e.g. sidebar with keepDone=false vs. team dock with keepDone=true)
// so their retained motions never retarget each other.
type rowFillID struct {
	scope   string
	session string
}

// jobClock is how long an agent has been at work since it last told of its
// job, counted by the window's own clock from what the daemon last said, as
// the clock of another machine may be off.
type jobClock struct {
	at      time.Time     // the report it counts from, by the agent's machine
	worked  time.Duration // since then, up to seen
	seen    time.Time
	running bool // the agent is at work, so it goes on from seen
}

func (c jobClock) read(now time.Time) time.Duration {
	if !c.running {
		return c.worked
	}
	return c.worked + max(now.Sub(c.seen), 0)
}

// noteJobs sets the clocks of the jobs of next, the sessions of a poll. A
// daemon tells the work in whole minutes, so a clock already past it stays.
// seen is aligned to rowCreepEvery so multiple timed rows share one wake phase.
func (s *sessionViewState) noteJobs(next []*protocol.SessionInfo, now time.Time) {
	aligned := now.Truncate(rowCreepEvery)
	clocks := map[string]jobClock{}
	for _, info := range next {
		p := info.GetJobProgress()
		if p.GetLeftMs() <= 0 {
			continue
		}
		c := jobClock{at: protocol.TimeOf(p.GetAt()), worked: time.Duration(p.GetWorkedMs()) * time.Millisecond, seen: aligned,
			running: info.GetState() == protocol.StateRunning && protocol.AtWork(info.GetStatus())}
		if old, ok := s.jobClocks[info.GetId()]; ok && old.at.Equal(c.at) {
			c.worked = max(c.worked, old.read(aligned))
		}
		clocks[info.GetId()] = c
	}
	s.jobClocks = clocks
}

// jobWorked is how long session id's agent has been at work since it last
// told of its job.
func (s *sessionViewState) jobWorked(id string) time.Duration {
	return s.jobClocks[id].read(ggui.ClockTime())
}

// jobShare is how much of its job s's agent has done as of now, 0 to 1, and
// 0 when it told of none or that was too long ago. A finished job fills the
// row until the user has looked at the agent, which unread says they have
// not. One told of only in part shows while the agent is on its turn, waiting
// on the user included: many end a turn without telling of the last step, and
// their row would look at work for hours. worked is how long the agent has
// been at work since it told.
func jobShare(s *protocol.SessionInfo, unread bool, worked time.Duration, now time.Time) float64 {
	p := s.GetJobProgress()
	if p.GetTotal() == 0 || s.GetState() != protocol.StateRunning {
		return 0
	}
	share := min(float64(p.GetDone())/float64(p.GetTotal()), 1)
	switch {
	case share == 1 && s.GetStatus() != "":
		return pick(unread || protocol.AtWork(s.GetStatus()), 1.0, 0.0)
	case s.GetStatus() != "" && s.GetStatus() != protocol.AgentWaiting && !protocol.AtWork(s.GetStatus()):
		return 0
	case now.Sub(protocol.TimeOf(p.GetAt())) > pick(share == 1, fullRowFor, staleRowAfter):
		return 0
	}
	// Between reports it goes on toward the end the agent expects, ever
	// slower, so that it neither stands still nor says done before the agent.
	// It moves in steps, so that a frame painted between two moves nothing.
	if left := p.GetLeftMs(); left > 0 {
		share += (1 - share) * rowCreep * (1 - math.Exp(-float64(worked.Truncate(rowCreepEvery).Milliseconds())/float64(left)))
	}
	return share
}

// jobTimed reports whether s's agent is at a job whose end is expected, and
// told of it not too long ago.
func jobTimed(s *protocol.SessionInfo, now time.Time) bool {
	p := s.GetJobProgress()
	return p.GetLeftMs() > 0 && s.GetState() == protocol.StateRunning && protocol.AtWork(s.GetStatus()) && now.Sub(protocol.TimeOf(p.GetAt())) <= staleRowAfter
}

// jobLeft says how long the rest of s's job is expected to take, its agent
// at work for worked since it told of it, "" when nothing tells.
func jobLeft(s *protocol.SessionInfo, worked time.Duration, now time.Time) string {
	if !jobTimed(s, now) {
		return ""
	}
	left := time.Duration(s.GetJobProgress().GetLeftMs())*time.Millisecond - worked
	switch minutes := int(math.Ceil(left.Minutes())); {
	case left <= 0:
		return T("overdue")
	case left < time.Minute:
		return T("<1m left")
	case minutes < 60:
		return Tf("~%dm left", minutes)
	case minutes < 24*60 && minutes%60 == 0:
		return Tf("~%dh left", minutes/60)
	case minutes < 24*60:
		return Tf("~%dh %dm left", minutes/60, minutes%60)
	default:
		return Tf("~%dd left", int(math.Round(left.Hours()/24)))
	}
}

// jobLeftText is jobLeft of session id as its row shows it now, nil when
// there is nothing to show or the user turned the progress of rows off.
func jobLeftText(m *model, id string) ggui.Widget {
	if !signal.Get(ggui.Map(m.Prefs, func(p prefs) bool { return p.AgentProgress })) {
		return nil
	}
	m.sessions.minute()
	s := signal.Get(m.sessions.follow(id)) // a report moves the end at once
	left := jobLeft(s, m.sessions.jobWorked(id), ggui.ClockTime())
	if left == "" {
		return nil
	}
	return widget.Text(left).Size(11).Color(skin.Muted).NoWrap()
}

// rowProgress fills what is behind child, session id's row. scope names the
// surface placement (e.g. "sidebar", "space", "team:<parent>") so two views
// of the same session in one window keep independent fill motions. With
// keepDone the row of an agent that finished its turn is full, looked at or
// not, and whether or not it told of its last step.
func rowProgress(m *model, id, scope string, keepDone bool, child ggui.Widget) ggui.Widget {
	p := signal.Get(ggui.Map(m.Prefs, func(p prefs) rowFillPrefs {
		return rowFillPrefs{p.AgentProgress, p.AgentProgressColor, p.AgentDoneColor, p.AgentMergedColor}
	}))
	if !p.On {
		return child
	}
	// Subscribe to minute ticks so finished and stale fills expire in Space
	// windows too, where rows do not read the minute clock for age labels.
	m.sessions.minute()
	// And to the user looking at the agent, which clears a full one.
	signal.Get(ggui.Map(m.sessions.Unread, func(unread map[string]bool) bool { return unread[id] }))
	// And to the agents it started, which it waits for until it can go.
	signal.Get(ggui.Derived(func(read ggui.Read) bool {
		return m.canGo(read.Get(m.sessions.byID)[id], read.Get(m.sessions.byParent))
	}))
	return surface.Widget(&rowFill{
		child:    child,
		m:        m,
		id:       id,
		scope:    scope,
		keepDone: keepDone,
		anchor:   ggui.Anchor{ID: rowFillID{scope: scope, session: id}},
		fill:     rowFillColor(p.Color),
		done:     rowDoneColor(p.Color, p.Done),
		merged:   rowMergedColor(p.Color, p.Done, p.Merged),
	})
}

// rowShareOf is how far the row of session id is filled now.
func rowShareOf(m *model, id string, keepDone bool) rowShare {
	s, _ := m.session(id)
	resting := !busy(s) && !waitsOnUser(s) && !failed(s)
	if resting && m.canGo(s, signal.Peek(m.sessions.byParent)) {
		return rowShare{Of: 1, Stage: rowMerged} // until it is deleted or at work again
	}
	if keepDone && s.GetState() == protocol.StateRunning && s.GetStatus() == protocol.AgentDone && !waitsOnUser(s) {
		return rowShare{Of: 1, Stage: pick(resting, rowDone, rowAtWork)}
	}
	now, worked := m.sessions.peekMinute(), m.sessions.jobWorked(id)
	share := rowShare{Of: jobShare(s, m.sessions.peekUnread()[id], worked, now)}
	if resting && share.Of == 1 {
		share.Stage = rowDone
	}
	if jobTimed(s, now) {
		share.Creeps = protocol.TimeOf(s.GetJobProgress().GetAt())
		share.Next = rowCreepEvery - worked%rowCreepEvery
	}
	return share
}

// rowStage is how settled an agent's work is.
type rowStage int

const (
	rowAtWork rowStage = iota // also one wrapping up, or waiting on the user
	rowDone                   // through with the job
	rowMerged                 // and the session can be deleted
)

// rowShare is how far a row is filled.
type rowShare struct {
	Of float64
	// Stage is what the fill tells besides.
	Stage rowStage
	// Creeps is the report the fill creeps on from, zero when it stands, and
	// Next how long until its next step.
	Creeps time.Time
	Next   time.Duration
}

// rowFillPrefs is what the user set of the fill.
type rowFillPrefs struct {
	On     bool
	Color  string
	Done   string // "" for Color
	Merged string // "" for Done
}

// rowFillColor is the colour of hex, or the theme's green for none.
func rowFillColor(hex string) color.Color {
	if c, ok := skin.ParseHex(hex); ok {
		return c
	}
	return skin.DiffAdded
}

// rowDoneColor is the colour of a finished row: done, or fill's for none.
func rowDoneColor(fill, done string) color.Color {
	return rowFillColor(cmp.Or(done, fill))
}

// rowMergedColor is the colour of a row that can be deleted: merged, or a
// finished one's for none.
func rowMergedColor(fill, done, merged string) color.Color {
	return rowDoneColor(fill, cmp.Or(merged, done))
}

// progressColorPicker picks the fill's colour: the theme's green, one of
// the looks' colours, or any as a hex.
func progressColorPicker(m *model) ggui.Widget {
	return fillColorPicker(m, T("Fill colour"), T("Theme's green"),
		func(prefs) color.Color { return skin.DiffAdded },
		func(p *prefs) *string { return &p.AgentProgressColor })
}

// doneColorPicker picks the colour of a finished job's row: that of the
// fill, unless another is chosen.
func doneColorPicker(m *model) ggui.Widget {
	return fillColorPicker(m, T("Colour when done"), T("Same as the fill"),
		func(p prefs) color.Color { return rowFillColor(p.AgentProgressColor) },
		func(p *prefs) *string { return &p.AgentDoneColor })
}

// mergedColorPicker picks the colour of a row whose agent's work is merged:
// that of a finished one, unless another is chosen.
func mergedColorPicker(m *model) ggui.Widget {
	return fillColorPicker(m, T("Colour when merged"), T("Same as when done"),
		func(p prefs) color.Color { return rowDoneColor(p.AgentProgressColor, p.AgentDoneColor) },
		func(p *prefs) *string { return &p.AgentMergedColor })
}

// fillColorPicker picks the colour at field, saved as soon as it is whole.
// The first swatch, called unset, clears it, and shows what fallback gives.
func fillColorPicker(m *model, name, unset string, fallback func(prefs) color.Color, field func(*prefs) *string) ggui.Widget {
	value := ggui.State(*field(new(signal.Peek(m.Prefs))))
	signal.Watch(value, func(s string) {
		if c, ok := skin.ParseHex(s); ok {
			s = skin.HexString(c)
		} else if s != "" {
			return
		}
		signal.Update(m.Prefs, func(p prefs) prefs { *field(&p) = s; return p })
	})
	type choice struct {
		now   string
		unset color.Color
	}
	now := ggui.Map(m.Prefs, func(p prefs) choice { return choice{*field(&p), fallback(p)} })
	swatches := ggui.View(now, func(now choice) ggui.Widget {
		swatch := func(c color.Color, hex, label string) ggui.Widget {
			face := widget.Box(widget.Center(widget.EmptyBox().Size(14, 14).Radius(7).Fill(c))).Size(24, 24).Radius(12)
			if hex == now.now {
				face = face.Border(1.5, skin.Fg)
			}
			return ui.ButtonWith(face, func(turn ggui.UI) { turn.Set(value, hex) }).Ghost().Pad(0).Radius(12).Name(label)
		}
		w := []ggui.Widget{swatch(now.unset, "", unset)}
		for _, c := range lookColors {
			if c.Name != "green" {
				w = append(w, swatch(c.Color, skin.HexString(color.RGBAModel.Convert(c.Color).(color.RGBA)), T(c.Label)))
			}
		}
		return widget.Row(w...).Gap(4)
	})
	return widget.Row(swatches,
		widget.Box(ui.TextField(value).Placeholder("#6cc08a").Name(name)).Width(96),
	).Gap(10).Align(widget.AlignCenter)
}

type rowFill struct {
	child    ggui.Widget
	m        *model
	id       string
	scope    string
	keepDone bool
	anchor   ggui.Anchor
	fill     color.Color
	done     color.Color // what fill turns to once the job is finished
	merged   color.Color // and once the session can be deleted
	share    func() rowShare
	tints    [3]color.Color // fill, done and merged in the theme of the window, let through, by rowStage
	motion   time.Duration

	// Cached partial-fill gradient so steady-state frames avoid cloning stops.
	gradTint  color.Color
	gradSolid float64
	gradEnd   float64
	grad      ggui.Gradient

	painted func(share float64) // for tests, nil otherwise
}

func (f *rowFill) currentShare() rowShare {
	if f.share != nil {
		return f.share()
	}
	return rowShareOf(f.m, f.id, f.keepDone)
}

func (f *rowFill) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	if f.anchor.ID == nil {
		f.anchor = ggui.Anchor{ID: rowFillID{scope: f.scope, session: f.id}}
	}
	f.tints = [3]color.Color{
		rowAtWork: dotColor(ggui.ResolveColor(f.fill, env), rowFillOpacity),
		rowDone:   dotColor(ggui.ResolveColor(f.done, env), rowDoneOpacity),
		rowMerged: dotColor(ggui.ResolveColor(f.merged, env), rowMergedOpacity),
	}
	f.motion = env.Motion(rowFillDuration)
	return ggui.MeasureWidget(f.child, c, env)
}

func (f *rowFill) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if f.anchor.ID == nil {
		f.anchor = ggui.Anchor{ID: rowFillID{scope: f.scope, session: f.id}}
	}
	to, at, glide := f.currentShare(), f.anchor, f.motion
	if !to.Creeps.IsZero() {
		ggui.WakeAt(ggui.FrameTime().Add(to.Next))
		// A step of the creep is too small to need a glide, and one each
		// time would paint a dozen frames for it. Reuse the retained *time.Time
		// pointer when unchanged so dst.Retain never boxes time.Time per paint.
		if prev, ok := dst.Retained(at, rowCreepSlot); ok && prev != nil && prev.Equal(to.Creeps) {
			if !f.gliding(dst, at) {
				glide = 0
			}
			dst.Retain(at, rowCreepSlot, prev)
		} else {
			t := to.Creeps
			dst.Retain(at, rowCreepSlot, &t)
		}
	} else if prev, ok := dst.Retained(at, rowCreepSlot); ok && prev != nil {
		dst.Retain(at, rowCreepSlot, nil)
	}
	share := dst.Ease(at, rowFillSlot, to.Of, glide)
	stage := dst.Ease(at, rowStageSlot, float64(to.Stage), f.motion)
	from := min(int(stage), len(f.tints)-2)
	tint := ggui.LerpColor(f.tints[from], f.tints[from+1], stage-float64(from))
	if f.painted != nil {
		f.painted(share)
	}
	if rowFillPainted != nil {
		rowFillPainted(f.id, share)
	}
	switch w := r.Size.W * share; {
	case w >= r.Size.W:
		dst.FillRoundRect(r, rowFillRadius, tint)
	case w > 0 && r.Size.W > 0:
		edge := min(rowFillEdge, w/2)
		solidEnd := (w - edge) / r.Size.W
		fadeEnd := w / r.Size.W
		if f.grad.IsZero() || f.gradTint != tint || f.gradSolid != solidEnd || f.gradEnd != fadeEnd {
			f.gradTint, f.gradSolid, f.gradEnd = tint, solidEnd, fadeEnd
			f.grad = ggui.LinearGradient(0,
				ggui.GradientStop{Offset: 0, Color: tint},
				ggui.GradientStop{Offset: solidEnd, Color: tint},
				ggui.GradientStop{Offset: fadeEnd, Color: dotColor(tint, 0)})
		}
		// Scissor-clip to the fill width around a direct SDF rounded gradient
		// fill instead of opening a ClipRoundRect offscreen layer every frame.
		dst.Clip(ggui.Rct(r.Origin, ggui.Sz(w, r.Size.H))).FillGradientRoundRect(r, rowFillRadius, f.grad)
	}
	dst.Paint(f.child, r)
}

// gliding reports whether the fill is on its way to a share told.
func (f *rowFill) gliding(dst *ggui.Canvas, at ggui.Anchor) bool {
	m, ok := dst.Retained(at, rowFillSlot)
	if !ok {
		return false
	}
	_, moving := m.At(ggui.FrameTime())
	return moving
}

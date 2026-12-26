package gui

import (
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

const (
	// fullRowFor is how long the row of a finished job stays full when its
	// agent's status tells nothing of whether the user has looked at it, and
	// staleRowAfter how long a job not finished is believed without a word.
	fullRowFor    = 30 * time.Minute
	staleRowAfter = 12 * time.Hour

	// The motion is a short glide to each new share: as a step is told of,
	// and every rowCreepEvery while a job is expected to end at a known time.
	rowFillDuration = 250 * time.Millisecond
	rowFillRadius   = 8
	// The fill is a quiet tint under the row's text, and ends in a soft edge.
	rowFillOpacity = 0.16
	rowFillEdge    = 36

	// rowCreep is how much of the rest the fill may cover before the agent
	// tells of more, and rowCreepEvery how often it is drawn further.
	rowCreep      = 0.9
	rowCreepEvery = 2 * time.Second
)

var (
	rowFillSlot    = ggui.NewSlot[*ggui.Motion]("agent row progress")
	rowFillPainted func(id string, share float64) // test hook, nil in production
)

// rowFillID is what the fill's motion is kept under as rows are rebuilt.
type rowFillID struct{ session string }

// jobShare is how much of its job s's agent has done as of now, 0 to 1, and
// 0 when it told of none or that was too long ago. A finished job fills the
// row until the user has looked at the agent, which unread says they have not.
func jobShare(s *protocol.SessionInfo, unread bool, now time.Time) float64 {
	p := s.GetJobProgress()
	if p.GetTotal() == 0 || s.GetState() != protocol.StateRunning {
		return 0
	}
	share := min(float64(p.GetDone())/float64(p.GetTotal()), 1)
	at := protocol.TimeOf(p.GetAt())
	switch {
	case share == 1 && s.GetStatus() != "":
		return pick(unread || protocol.AtWork(s.GetStatus()), 1.0, 0.0)
	case now.Sub(at) > pick(share == 1, fullRowFor, staleRowAfter):
		return 0
	}
	// Between reports it goes on toward the end the agent expects, ever
	// slower, so that it neither stands still nor says done before the agent.
	if left := protocol.TimeOf(p.GetDue()).Sub(at); jobTimed(s) && left > 0 && now.After(at) {
		share += (1 - share) * rowCreep * (1 - math.Exp(-float64(now.Sub(at))/float64(left)))
	}
	return share
}

// jobTimed reports whether s's agent is at a job that is expected to end at
// a known time.
func jobTimed(s *protocol.SessionInfo) bool {
	p := s.GetJobProgress()
	return p.GetDue() != nil && p.GetDone() < p.GetTotal() && s.GetState() == protocol.StateRunning && protocol.AtWork(s.GetStatus())
}

// jobLeft says how long the rest of s's job is expected to take as of now,
// "" when nothing tells.
func jobLeft(s *protocol.SessionInfo, now time.Time) string {
	if !jobTimed(s) || now.Sub(protocol.TimeOf(s.GetJobProgress().GetAt())) > staleRowAfter {
		return ""
	}
	left := protocol.TimeOf(s.GetJobProgress().GetDue()).Sub(now)
	switch minutes := int(math.Ceil(left.Minutes())); {
	case left <= 0:
		return T("overdue")
	case left < time.Minute:
		return T("<1m left")
	case minutes < 60:
		return Tf("~%dm left", minutes)
	case minutes < 24*60:
		return Tf("~%dh %dm left", minutes/60, minutes%60)
	default:
		return Tf("~%dd left", int(math.Ceil(left.Hours()/24)))
	}
}

// rowProgress fills what is behind child, session id's row.
func rowProgress(m *model, id string, child ggui.Widget) ggui.Widget {
	p := signal.Get(ggui.Map(m.Prefs, func(p prefs) rowFillPrefs { return rowFillPrefs{p.AgentProgress, p.AgentProgressColor} }))
	if !p.On {
		return child
	}
	// Subscribe to minute ticks so finished and stale fills expire in Space
	// windows too, where rows do not read the minute clock for age labels.
	m.sessions.minute()
	m.sessions.isUnread(id) // and to the user looking at the agent, which clears a full one
	return surface.Widget(&rowFill{child: child, id: id, fill: rowFillColor(p.Color), share: func() float64 {
		s, _ := m.session(id)
		unread := m.sessions.peekUnread()[id]
		if jobTimed(s) {
			return jobShare(s, unread, time.Now())
		}
		return jobShare(s, unread, m.sessions.peekMinute())
	}, timed: func() bool {
		s, _ := m.session(id)
		return jobTimed(s)
	}})
}

// rowFillPrefs is what the user set of the fill.
type rowFillPrefs struct {
	On    bool
	Color string
}

// rowFillColor is the colour of hex, or the theme's green for none.
func rowFillColor(hex string) color.Color {
	if c, ok := skin.ParseHex(hex); ok {
		return c
	}
	return skin.DiffAdded
}

// progressColorPicker picks the fill's colour: the theme's green, one of
// the looks' colours, or any as a hex, saved as soon as it is whole.
func progressColorPicker(m *model) ggui.Widget {
	value := ggui.State(signal.Peek(m.Prefs).AgentProgressColor)
	signal.Watch(value, func(s string) {
		if c, ok := skin.ParseHex(s); ok {
			s = skin.HexString(c)
		} else if s != "" {
			return
		}
		signal.Update(m.Prefs, func(p prefs) prefs { p.AgentProgressColor = s; return p })
	})
	now := ggui.Map(m.Prefs, func(p prefs) string { return p.AgentProgressColor })
	swatches := ggui.View(now, func(now string) ggui.Widget {
		swatch := func(c color.Color, hex, label string) ggui.Widget {
			face := widget.Box(widget.Center(widget.EmptyBox().Size(14, 14).Radius(7).Fill(c))).Size(24, 24).Radius(12)
			if hex == now {
				face = face.Border(1.5, skin.Fg)
			}
			return ui.ButtonWith(face, func(turn ggui.UI) { turn.Set(value, hex) }).Ghost().Pad(0).Radius(12).Name(label)
		}
		w := []ggui.Widget{swatch(skin.DiffAdded, "", T("Theme's green"))}
		for _, c := range lookColors {
			if c.Name != "green" {
				w = append(w, swatch(c.Color, skin.HexString(color.RGBAModel.Convert(c.Color).(color.RGBA)), T(c.Label)))
			}
		}
		return widget.Row(w...).Gap(4)
	})
	return widget.Row(swatches,
		widget.Box(ui.TextField(value).Placeholder("#6cc08a").Name(T("Fill colour"))).Width(96),
	).Gap(10).Align(widget.AlignCenter)
}

type rowFill struct {
	child  ggui.Widget
	id     string
	fill   color.Color
	share  func() float64
	timed  func() bool // the share grows with time; nil for never
	tint   color.Color // fill in the theme of the window, let through
	clear  color.Color // the same, let through whole, for the edge to end in
	motion time.Duration

	painted func(share float64) // for tests, nil otherwise
}

func (f *rowFill) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	f.tint = dotColor(ggui.ResolveColor(f.fill, env), rowFillOpacity)
	f.clear = dotColor(ggui.ResolveColor(f.fill, env), 0)
	f.motion = env.Motion(rowFillDuration)
	return ggui.MeasureWidget(f.child, c, env)
}

func (f *rowFill) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if f.timed != nil && f.timed() {
		ggui.WakeAt(ggui.FrameTime().Add(rowCreepEvery))
	}
	share := dst.Ease(ggui.Anchor{ID: rowFillID{f.id}}, rowFillSlot, f.share(), f.motion)
	if f.painted != nil {
		f.painted(share)
	}
	if rowFillPainted != nil {
		rowFillPainted(f.id, share)
	}
	switch w := r.Size.W * share; {
	case w >= r.Size.W:
		dst.FillRoundRect(r, rowFillRadius, f.tint)
	case w > 0:
		edge := min(rowFillEdge, w/2)
		g := ggui.LinearGradient(0,
			ggui.GradientStop{Offset: 0, Color: f.tint},
			ggui.GradientStop{Offset: 1 - edge/w, Color: f.tint},
			ggui.GradientStop{Offset: 1, Color: f.clear})
		dst.ClipRoundRect(r, rowFillRadius, func(dst *ggui.Canvas) {
			dst.FillGradientRect(ggui.Rct(r.Origin, ggui.Sz(w, r.Size.H)), g)
		})
	}
	dst.Paint(f.child, r)
}

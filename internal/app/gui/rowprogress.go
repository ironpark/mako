package gui

import (
	"image/color"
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
	// fullRowFor is how long the row of a finished job stays full, and
	// staleRowAfter how long one that is not is believed without a word.
	fullRowFor    = 30 * time.Minute
	staleRowAfter = 12 * time.Hour

	// The one motion is a short glide as a step is told of: nothing moves,
	// and no frame is drawn, between steps.
	rowFillDuration = 250 * time.Millisecond
	rowFillRadius   = 8
	// The fill is a quiet tint under the row's text, and ends in a soft edge.
	rowFillOpacity = 0.16
	rowFillEdge    = 36
)

var (
	rowFillSlot    = ggui.NewSlot[*ggui.Motion]("agent row progress")
	rowFillPainted func(id string, share float64) // test hook, nil in production
)

// rowFillID is what the fill's motion is kept under as rows are rebuilt.
type rowFillID struct{ session string }

// jobShare is how much of its job s's agent has done as of now, 0 to 1, and
// 0 when it told of none or that was too long ago.
func jobShare(s *protocol.SessionInfo, now time.Time) float64 {
	p := s.GetJobProgress()
	if p.GetTotal() == 0 || s.GetState() != protocol.StateRunning {
		return 0
	}
	share := min(float64(p.GetDone())/float64(p.GetTotal()), 1)
	if now.Sub(protocol.TimeOf(p.GetAt())) > pick(share == 1, fullRowFor, staleRowAfter) {
		return 0
	}
	return share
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
	return surface.Widget(&rowFill{child: child, id: id, fill: rowFillColor(p.Color), share: func() float64 {
		s, _ := m.session(id)
		return jobShare(s, m.sessions.peekMinute())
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

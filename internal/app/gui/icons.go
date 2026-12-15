package gui

import (
	"image/color"
	"math"
	"sync"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/icons"
	uitheme "github.com/ironpark/ggui/ui/theme"

	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/app/gui/iconset"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// icon is the bundled icon called name at 16px in the muted text colour;
// see package iconset.
func icon(name string) *icons.Widget { return iconset.Icon(name) }

func iconColored(name string, c color.Color) *icons.Widget { return icon(name).Color(c) }

// nodeAgents is what the nodes' drivers say of the agents they launch, by
// name, so an agent this build has no driver for shows as its node says.
var nodeAgents sync.Map // name → *protocol.AgentInfo

// noteAgents takes what the nodes say of their agents.
func noteAgents(nodes []*protocol.Node) {
	for _, n := range nodes {
		for _, a := range n.GetAgents() {
			if a.GetIcon() != "" || a.GetColor() != 0 || a.GetCaps() != 0 {
				nodeAgents.Store(a.GetName(), a)
			}
		}
	}
}

// agentLook is what is known of the agent called name: its glyph, its
// colour (nil for none) and protocol's Cap bits, as a node's driver says
// or else as this build's does.
func agentLook(name string) (glyph string, c color.Color, caps uint32) {
	if v, ok := nodeAgents.Load(name); ok {
		a := v.(*protocol.AgentInfo)
		if a.GetColor() != 0 {
			r, g, b, alpha := a.Channels()
			c = color.NRGBA{r, g, b, alpha}
		}
		return a.GetIcon(), c, a.GetCaps()
	}
	if e, ok := registry.Lookup(name); ok {
		if e.Info.Color.A != 0 {
			c = e.Info.Color
		}
		return e.Info.Icon, c, e.Caps
	}
	return "", nil, 0
}

// agentIcon is the glyph a session row and tab show for an agent: its
// own, if this build has it.
func agentIcon(name string) string {
	glyph, _, _ := agentLook(name)
	return iconOf(name, glyph)
}

// iconOf is the icon bundled for the agent called name whose glyph is
// glyph: the shell's, the agent's own, or a generic one.
func iconOf(name, glyph string) string {
	switch {
	case name == "shell" || name == "":
		return "square-terminal"
	case glyph != "" && hasIcon(glyph):
		return glyph
	}
	return "bot"
}

// hasIcon reports whether the icon called name is bundled.
func hasIcon(name string) bool { return iconset.Has(name) }

// agentGlyph is an agent's icon in its own colour, or in c for an agent
// without one.
func agentGlyph(name string, c color.Color) *icons.Widget {
	glyph, own, _ := agentLook(name)
	if own != nil {
		c = own
	}
	return iconColored(iconOf(name, glyph), c)
}

// busyGlyph hops an agent's icon while busy reports its program at work, as
// an agent thinking or a build printing; at rest, or with motion reduced, it
// stands still. busy is asked on every paint, so the hop starts with the
// output that wakes the window and stops on the frame after it ends.
type busyGlyph struct {
	icon    *icons.Widget
	busy    func() bool
	reduced bool
}

// idleRate is how often the sidebar's slow motions, a hop and a breath,
// are drawn: 15 times a second (a harmonic divisor of the 30 fps avatar grid).
const idleRate = time.Second / 15

// idleTick returns the frame's time and paces the next frame on ggui's shared
// pacing grid while the window holds OS focus. When unfocused it reports false
// without scheduling a wake so background windows reach 0 FPS.
func idleTick() (time.Time, bool) {
	if !ggui.WindowFocused() {
		return time.Time{}, false
	}
	return ggui.Paced(idleRate), true
}

// hopPeriod is one hop up and back; hopHeight how far it lifts.
const (
	hopPeriod = 700 * time.Millisecond
	hopHeight = 2.5
)

func (g *busyGlyph) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	g.reduced = env.ReducedMotion()
	return g.icon.Layout(c, env)
}

func (g *busyGlyph) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if !g.reduced && g.busy() {
		if now, ok := idleTick(); ok {
			phase := float64(now.UnixNano()%int64(hopPeriod)) / float64(hopPeriod)
			r.Origin.Y -= math.Abs(math.Sin(phase*math.Pi)) * hopHeight
		}
	}
	dst.Paint(g.icon, r)
}

// dotState is what a session's dot says of it.
type dotState int

const (
	dotRest    dotState = iota // nothing to say
	dotWorking                 // its program at work
	dotWaiting                 // its agent asks the user something
	dotDone                    // its agent finished a turn the user has not seen
	dotError                   // its agent hit a provider auth error
)

// activityDot is a session's status in the sidebar: grey at rest; a soft
// green that breathes, its halo swelling and fading, while its program is
// at work (and the window is focused); a static amber halo while its agent
// waits on the user; a static red halo on error; and blue once it finished a
// turn not yet looked at. With motion reduced it does not breathe.
type activityDot struct {
	state   func() dotState
	reduced bool
	quiet   bool   // draws nothing at rest, as a tab's does
	halo    uint64 // the compositor's loop for the breathing halo, once asked
}

// dotHaloSlot keeps a dot's halo loop across rebuilds, so the compositor
// moves the one it has rather than making another.
var dotHaloSlot = ggui.NewSlot[uint64]("activity dot halo")

// glowPeriod is one breath of the dot; dotSize its diameter.
const (
	glowPeriod = 1600 * time.Millisecond
	dotSize    = 7
)

func (d *activityDot) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	d.reduced = env.ReducedMotion()
	return c.Constrain(ggui.Sz(dotSize, dotSize))
}

// roundDot is a dot d across in fill: a circle, whatever the window rounds
// its boxes' corners on.
type roundDot struct {
	d        float64
	fill     color.Color
	resolved color.Color
}

// sizedDot is a roundDot d across.
func sizedDot(d float64, fill color.Color) ggui.Widget {
	return surface.Widget(&roundDot{d: d, fill: fill})
}

func (r *roundDot) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	r.resolved = ggui.ResolveColor(r.fill, env)
	return c.Constrain(ggui.Sz(r.d, r.d))
}

func (r *roundDot) Paint(dst *ggui.Canvas, rect ggui.Rect) {
	dst.FillCircle(ggui.Pt(rect.Origin.X+rect.Size.W/2, rect.Origin.Y+rect.Size.H/2), r.d/2, r.resolved)
}

func (d *activityDot) Paint(dst *ggui.Canvas, r ggui.Rect) {
	center := ggui.Pt(r.Origin.X+r.Size.W/2, r.Origin.Y+r.Size.H/2)
	st := d.state()
	var c uitheme.Color
	switch st {
	case dotError:
		c = skin.DotDown
	case dotWorking:
		c = skin.DotRunning
	case dotWaiting:
		c = skin.DotWaiting
	case dotDone:
		dst.FillCircle(center, dotSize/2+1, dotColor(skin.DotDone, 1))
		return
	default:
		if !d.quiet {
			dst.FillCircle(center, dotSize/2, dotColor(skin.DotExited, 1))
		}
		return
	}
	if st == dotWorking && !d.reduced && d.breatheInCompositor(dst, r, center, c) {
		return
	}
	glow := 0.5
	if st == dotWorking {
		glow = 1.0
		if !d.reduced {
			if now, ok := idleTick(); ok {
				phase := float64(now.UnixNano()%int64(glowPeriod)) / float64(glowPeriod)
				glow = (1 - math.Cos(phase*2*math.Pi)) / 2
			}
		}
	}
	dst.FillCircle(center, dotSize/2+1.5+2*glow, dotColor(c, 0.12+0.18*glow))
	dst.FillCircle(center, dotSize/2, dotColor(c, 0.7+0.3*glow))
}

// haloReach is how far past the dot its halo reaches at the height of a
// breath.
const haloReach = 3.5

// breatheInCompositor hands the dot's breath to the OS compositor, where the
// window can: the halo, at its widest, fades in and out there while the
// window draws nothing, and the dot under it stands still. A window that
// draws keeps the GPU's memory for two seconds after, so a dot breathing
// by frames keeps it for as long as an agent works. It reports false where
// the compositor cannot take it, and the dot breathes by frames.
func (d *activityDot) breatheInCompositor(dst *ggui.Canvas, r ggui.Rect, center ggui.Point, c uitheme.Color) bool {
	if !dst.SupportsNativeLoop() {
		return false
	}
	anchor := ggui.Anchor{Rect: r}
	if d.halo == 0 {
		if prev, ok := dst.Retained(anchor, dotHaloSlot); ok && prev != 0 {
			d.halo = prev
		} else {
			d.halo = ggui.NextNativeLoopID()
		}
	}
	dst.Retain(anchor, dotHaloSlot, d.halo)
	// The dot goes first: what is painted after a loop over it is taken
	// as covering it.
	dst.FillCircle(center, dotSize/2, dotColor(c, 0.85))
	radius := dotSize/2 + haloReach
	// A pulse is brightest as it starts; a breath, half way through.
	phase := time.Duration((ggui.FrameTime().UnixNano() + int64(glowPeriod/2)) % int64(glowPeriod))
	if !dst.NativeLoop(ggui.Rct(ggui.Pt(center.X-radius, center.Y-radius), ggui.Sz(2*radius, 2*radius)), ggui.NativeLoopSpec{
		ID:           d.halo,
		Color:        dotColor(c, 0.30),
		CornerRadius: radius,
		Kind:         ggui.NativeLoopPulse,
		Period:       glowPeriod,
		Phase:        phase,
		MinOpacity:   0.4, // 0.12 of the colour, as a breath's start
	}) {
		return false
	}
	return true
}

// dotColors are the dots' colors boxed as color.Color, by token and alpha:
// a dot glows every frame, and a token passed as a color.Color is boxed
// each time. The alpha is kept to 1/255, all a pixel shows. Dots paint on
// the UI goroutine.
var dotColors = map[uitheme.Color]color.Color{}

// dotColor returns c at alpha, boxed once.
func dotColor(c uitheme.Color, alpha float64) color.Color {
	if alpha < 1 {
		c = c.Alpha(math.Round(alpha*255) / 255)
	}
	boxed, ok := dotColors[c]
	if !ok {
		if len(dotColors) >= 4096 {
			clear(dotColors)
		}
		boxed = c
		dotColors[c] = boxed
	}
	return boxed
}

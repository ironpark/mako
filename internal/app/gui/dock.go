package gui

import (
	"cmp"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The dock is what stands under a session's conversation, as one surface:
// the agent at work, with what it says it is doing, how long it has been
// at it, how far its plan is and the subagents it has running; then the
// composer to tell it more. Under the dock, a line of where the session
// runs and what it has spent.

// dockRadius rounds the dock, and dockInner what it holds: squircle radii,
// longer than a circle's would be for the same look.
const (
	dockRadius = 40
	dockInner  = 30
)

// sessionDock is session id's dock and the line under it.
func sessionDock(m *model, id string, state *chatState) ggui.Widget {
	working := ggui.Derived(func(read ggui.Read) bool { return dockWorking(m, id) })
	body := widget.Column(
		dockLive(m, id, state, working),
		dockTeam(m, id, state),
		chatInput(m, id, state, true),
	).Gap(6).Stretch()
	dock := ggui.View(ggui.Map(m.Prefs, func(p prefs) bool { return p.CompactChat }), func(compact bool) ggui.Widget {
		if compact {
			return ggui.Provide(ggui.CornerShapeKey, ggui.CornerRound, widget.Box(body).Pad(0, 0, 6, 0))
		}
		frame := &dockFrame{child: widget.Box(body).Fill(skin.Surface1).Border(1, skin.Border).Radius(dockRadius).Pad(7, 11, 11, 11), working: working, radius: dockRadius}
		// The dock, and what it holds, round their corners on the squircle,
		// as the design draws it; the rest of the window keeps its own.
		return widget.Column(ggui.Provide(ggui.CornerShapeKey, ggui.CornerSquircle, surface.Widget(frame)), dockFooter(m, id, state)).Stretch()
	})
	return surface.Widget(&lane{child: widget.Box(widget.Column(dock, sonarDialog(m, id, state)).Stretch()).Pad(10, 0, 0, 0)})
}

// dockWorking reports whether session id's agent is at a turn.
func dockWorking(m *model, id string) bool {
	s, ok := sessionIn(m.sessions.list(), id)
	if !ok || s.GetState() != protocol.StateRunning {
		return false
	}
	switch s.GetStatus() {
	case protocol.AgentWorking, protocol.AgentCompacting:
		return true
	}
	return m.busy(id)
}

// dockChip is a subagent or background job the dock shows at work.
type dockChip struct {
	Agent        *protocol.SubAgent // a subagent, which opens its conversation
	Name, Detail string
}

func (a dockChip) equal(b dockChip) bool {
	return a.Name == b.Name && a.Detail == b.Detail && protocol.Same(a.Agent, b.Agent)
}

// dockChips are what session id's agent has running besides itself: its
// subagents, then the swarms and jobs its status line names.
func dockChips(m *model, id string, state *chatState) []dockChip {
	if s, ok := sessionIn(m.sessions.list(), id); !ok || s.GetState() != protocol.StateRunning {
		return nil
	}
	agents := signal.Get(state.result).Chat.GetAgents()
	var out []dockChip
	for _, a := range agents {
		if a.GetRunning() {
			c := dockChip{Agent: a, Name: cmp.Or(a.GetDescription(), a.GetKind(), T("Subagent"))}
			if n := a.GetToolCalls(); n > 0 {
				c.Detail = fmt.Sprint(n)
			}
			out = append(out, c)
		}
	}
	for _, item := range liveActivityItems(signal.Get(state.live), agents) {
		out = append(out, dockChip{Name: item.Title, Detail: item.Duration})
	}
	return out
}

// dockStatus is what session id's agent says it is doing, as its status
// line or its log's live reply says.
func dockStatus(m *model, id string, state *chatState) string {
	if s, _ := sessionIn(m.sessions.list(), id); s.GetStatus() == protocol.AgentCompacting {
		return T("Compacting conversation…")
	}
	blocks := signal.Get(state.live)
	if n := len(blocks); n > 0 && blocks[n-1].GetKind() == "thinking" {
		fg, _ := splitLiveStatus(blocks[n-1].GetText())
		return liveStatusLabel(fg)
	}
	return T("Working…")
}

// dockLive is the dock's row of the agent at work: what it is doing and
// since when, its plan, and what it has running. Nothing while
// it is at none of it.
func dockLive(m *model, id string, state *chatState, working ggui.Readable[bool]) ggui.Widget {
	steps := ggui.Derived(func(read ggui.Read) []any {
		if s, ok := sessionIn(m.sessions.list(), id); !ok || s.GetState() != protocol.StateRunning {
			return nil
		}
		steps := planSteps(read.Get(state.result).Chat.GetMessages())
		if done, _ := planStanding(steps); done == len(steps) {
			return nil
		}
		return steps
	}).WithEqual(func(a, b []any) bool {
		x, _ := json.Marshal(a)
		y, _ := json.Marshal(b)
		return string(x) == string(y)
	})
	chips := ggui.Derived(func(read ggui.Read) []dockChip { return dockChips(m, id, state) }).
		WithEqual(func(a, b []dockChip) bool { return slices.EqualFunc(a, b, dockChip.equal) })
	shown := ggui.Derived(func(read ggui.Read) bool {
		return read.Get(working) || len(read.Get(steps)) > 0 || len(read.Get(chips)) > 0
	})
	planOpen := ggui.State(false)
	return ggui.If(shown, func() ggui.Widget {
		status := ggui.Derived(func(read ggui.Read) string { return dockStatus(m, id, state) })
		head := ggui.Reactive(func() ggui.Widget {
			var parts []ggui.Widget
			if signal.Get(working) {
				parts = append(parts,
					widget.Shrinkable(ggui.View(status, func(s string) ggui.Widget {
						return widget.Text(s).Size(13).Weight(ggui.WeightMedium).Color(skin.AccentBright).NoWrap().Ellipsis()
					})),
					dockElapsed(m, id))
			}
			parts = append(parts, widget.Spacer())
			if p := planPill(steps, planOpen); p != nil {
				parts = append(parts, p)
			}
			return widget.Row(parts...).Gap(10).Align(widget.AlignCenter)
		})
		chipRow := ggui.View(chips, func(list []dockChip) ggui.Widget {
			if len(list) == 0 {
				return widget.EmptyBox()
			}
			views := make([]ggui.Widget, len(list))
			for i, c := range list {
				views[i] = dockChipView(m, id, c)
			}
			return widget.Wrap(views...).Gap(4).RunGap(4)
		})
		// No avatar: the chat is the session's own, and the header names it.
		row := widget.Box(widget.Column(head, chipRow).Gap(6).Stretch()).Pad(0, 4)
		plan := reveal(ggui.Derived(func(read ggui.Read) bool { return read.Get(planOpen) && len(read.Get(steps)) > 0 }), func() ggui.Widget {
			return ggui.View(steps, func(steps []any) ggui.Widget {
				return widget.Column(hline(), widget.Box(widget.Box(checklist(steps)).MaxHeight(240)).Pad(4, 14, 4, 14)).Gap(6).Stretch()
			})
		})
		return widget.Box(widget.Column(row, plan).Gap(4).Stretch()).Pad(2, 0, 2, 0)
	})
}

// dockElapsed is how long session id's agent has been at its turn, to the
// minute: a clock that ticks each second would draw the window as often.
func dockElapsed(m *model, id string) ggui.Widget {
	return ggui.View(m.sessions.Minute, func(now time.Time) ggui.Widget {
		s, _ := sessionIn(signal.Untrack(m.sessions.list), id)
		at := s.GetStatusAt()
		if at == nil || s.GetStatus() != protocol.AgentWorking {
			return widget.EmptyBox()
		}
		return muted(widget.Text(untilText(now.Sub(at.AsTime()))).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap())
	})
}

// planPill is the agent's plan, folded to a bar of its steps, how many are
// done and the step in hand, which opens to the whole list; nil for no
// plan.
func planPill(steps ggui.Readable[[]any], open *ggui.StateValue[bool]) ggui.Widget {
	list := signal.Get(steps)
	if len(list) == 0 {
		return nil
	}
	done, current := planStanding(list)
	var bar ggui.Widget
	if len(list) <= planSegments {
		segs := make([]ggui.Widget, len(list))
		for i := range list {
			switch {
			case i < done:
				segs[i] = widget.EmptyBox().Size(14, 5).Radius(2.5).Fill(skin.AccentBright)
			case i == done:
				segs[i] = pulse(widget.EmptyBox().Size(14, 5).Radius(2.5).Fill(skin.HueBlue), 14, 5)
			default:
				segs[i] = widget.EmptyBox().Size(14, 5).Radius(2.5).Fill(skin.Surface3)
			}
		}
		bar = widget.Row(segs...).Gap(3)
	} else {
		bar = widget.Box(ui.Progress(ggui.Const(float64(done) / float64(len(list))))).Width(64)
	}
	face := widget.Row(
		bar,
		muted(widget.Text(Tf("%d of %d", done, len(list))).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap()),
		widget.Shrinkable(widget.Text(current).Size(12.5).NoWrap().Ellipsis()),
		chevron(open, 12, skin.Muted),
	).Gap(9).Align(widget.AlignCenter)
	return widget.Shrinkable(widget.Box(ui.ButtonWith(face, func(turn ggui.UI) { turn.Set(open, !turn.Peek(open)) }).
		Ghost().Pad(6, 10).Radius(10).Name(T("Plan"))).MaxWidth(360))
}

// planSegments is the most steps the plan's bar draws one by one.
const planSegments = 10

// dockChipView is a subagent or job at work, as a chip: a dot that
// pulses, its name, and how many calls it has made or how long it has
// run. A subagent's opens its conversation.
func dockChipView(m *model, id string, c dockChip) ggui.Widget {
	parts := []ggui.Widget{
		pulseDot(6, skin.AccentBright),
		widget.Shrinkable(widget.Text(c.Name).Size(11).NoWrap().Ellipsis()),
	}
	if c.Detail != "" {
		parts = append(parts, muted(widget.Text(c.Detail).Size(10.5).Font(ggui.DefaultMonoFont()).NoWrap()))
	}
	face := widget.Row(parts...).Gap(5).Align(widget.AlignCenter)
	chip := widget.Box(face).Pad(4, 7).Radius(12).Border(1, skin.BorderAccent).MaxWidth(240)
	if c.Agent == nil || !m.nodeHas(id, protocol.RevisionAgentChat) {
		return chip
	}
	agent := c.Agent.GetId()
	return ui.Tooltip(ui.ButtonWith(chip, func(ggui.UI) { m.openAgent(id, agent) }).Ghost().Pad(0).Radius(12).Name(c.Name), T("Open its conversation"))
}

// dockFooter is the line under the dock: where session id runs, the tokens
// it has spent, and how much of each of the account's limits is.
func dockFooter(m *model, id string, state *chatState) ggui.Widget {
	usage := ggui.Distinct(ggui.Map(state.result, func(v chatResult) *protocol.Usage { return v.Chat.GetUsage() }), protocol.Same)
	mono := func(s string) *widget.TextWidget {
		return muted(widget.Text(s).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap())
	}
	return ggui.View(usage, func(u *protocol.Usage) ggui.Widget {
		s, _ := m.session(id)
		parts := []ggui.Widget{
			widget.Shrinkable(widget.Row(icon("folder").Size(13).Color(skin.Muted), widget.Shrinkable(mono(prettyPath(s.GetProject())).Ellipsis())).Gap(6).Align(widget.AlignCenter)),
		}
		if in, out := u.GetInput()+u.GetCachedInput(), u.GetOutput(); in+out > 0 {
			arrow := func(glyph, n string) ggui.Widget {
				return widget.Row(icon(glyph).Size(11).Color(skin.Muted), mono(n)).Gap(3).Align(widget.AlignCenter)
			}
			parts = append(parts, arrow("arrow-up", tokens(in)), arrow("arrow-down", tokens(out)))
		}
		parts = append(parts, widget.Spacer())
		// With no team, whose row has it, Sonar stands here.
		if len(teamOf(m.sessions.list(), id)) == 0 {
			parts = append(parts, sonarButton(m, id, state))
		}
		if len(u.GetLimits()) > 0 {
			parts = append(parts, usageTip(m, u, ggui.View(m.sessions.Minute, func(now time.Time) ggui.Widget {
				var limits []ggui.Widget
				for _, l := range u.GetLimits() {
					used, resets := limitNow(l, now)
					share := min(max(used/100, 0), 1)
					item := []ggui.Widget{
						mono(Tf("%s %d%%", limitName(l.GetMinutes()), int(used+0.5))),
						widget.Box(widget.Align(widget.EmptyBox().Size(44*share, 5).Radius(2.5).Fill(shareColor(share, skin.AccentBright))).At(0, 0.5)).Size(44, 5).Radius(2.5).Fill(skin.Surface3),
					}
					if resets > 0 {
						item = append(item, mono(Tf("resets in %s", untilText(resets))))
					}
					limits = append(limits, widget.Row(item...).Gap(8).Align(widget.AlignCenter))
				}
				return widget.Row(limits...).Gap(16).Align(widget.AlignCenter)
			})))
		}
		return widget.Box(widget.Row(parts...).Gap(16).Align(widget.AlignCenter)).Pad(10, 14, 14, 14)
	})
}

// contextChip is how full session id's context is, on a ring, with its
// tokens of the window on hover; nothing for an agent that does not say.
func contextChip(usage ggui.Readable[*protocol.Usage]) ggui.Widget {
	return ggui.View(usage, func(u *protocol.Usage) ggui.Widget {
		if u.GetContext() <= 0 || u.GetWindow() <= 0 {
			return widget.EmptyBox()
		}
		share := float64(u.GetContext()) / float64(u.GetWindow())
		ring := contextRing(share, 16, skin.AccentBright)
		// The ring alone says how full the context is; its numbers wait
		// under the pointer.
		text := Tf("%d%% · %s / %s", u.GetContext()*100/u.GetWindow(), tokens(u.GetContext()), tokens(u.GetWindow()))
		return ui.Tooltip(widget.Box(ring).Pad(4, 6), text)
	})
}

// dockFrame is a box rounded by radius, the dock or a capsule in it, whose
// edge breathes in the accent while its agent is at a turn: in the
// compositor, via direct MotionSprite corner layers over the box's own edge,
// so wide Retina docks offload at any width without svgMaxSide fallback or
// per-frame CPU SVG rasterization.
type dockFrame struct {
	child   ggui.Widget
	working ggui.Readable[bool]
	radius  float64
	size    ggui.Size

	accentA color.NRGBA
	accentB color.NRGBA
	shape   ggui.CornerShape
	reduced bool

	offloadID uint64
	begin     time.Time
	edgeKey   dockEdgeKey
	pieces    []dockEdgePiece
}

type dockEdgeKey struct {
	wPx, hPx int
	rPx      int
	scale100 int
	exp100   int
	a, b     color.NRGBA
}

type dockEdgePiece struct {
	layerID       uint64
	spriteID      uint64
	spriteVersion uint64
	frame         image.Rectangle
	sprite        *image.RGBA
}

const (
	dockBreathPeriod    = 2600 * time.Millisecond
	dockEdgeCacheCap    = 16
	dockEdgeCPUBytesCap = 4 << 20
)

type dockEdgeCachedPiece struct {
	spriteID      uint64
	spriteVersion uint64
	frame         image.Rectangle
	sprite        *image.RGBA
	bytes         int
}

type dockEdgeCacheEntry struct {
	key    dockEdgeKey
	pieces []dockEdgeCachedPiece
	used   uint64
}

// dockEdgeSpriteCache shares rasterized corner sprites (and their GPU
// SpriteIDs) across dockFrames of matching geometry and accent colors so
// tab switches, team rows, and working/idle toggles do not repeatedly
// rasterize identical Retina RGBA buffers.
type dockEdgeSpriteCache struct {
	mu       sync.Mutex
	entries  map[dockEdgeKey]*dockEdgeCacheEntry
	clock    uint64
	cpuBytes int
	rasters  uint64
}

var dockEdgeSprites dockEdgeSpriteCache

func dockEdgeRects(key dockEdgeKey, scale float64) []image.Rectangle {
	wF, hF := float64(key.wPx), float64(key.hPx)
	// Along linearGradient(0,0 -> 1,1) with stops at 0.3 and 0.7, pixels are
	// non-zero only near the top-left (t < 0.3) and bottom-right (t > 0.7).
	// Splitting wide boxes into two corner pieces skips the empty middle and
	// keeps each sprite compact even on 5K displays.
	pad := int(math.Ceil(scale)) + 2
	tlW := min(key.wPx, int(math.Ceil(0.3*(wF+hF*hF/wF)))+pad)
	tlH := min(key.hPx, int(math.Ceil(0.3*(hF+wF*wF/hF)))+pad)
	if tlW*2 < key.wPx {
		return []image.Rectangle{
			image.Rect(0, 0, tlW, tlH),
			image.Rect(key.wPx-tlW, key.hPx-tlH, key.wPx, key.hPx),
		}
	}
	return []image.Rectangle{image.Rect(0, 0, key.wPx, key.hPx)}
}

func (c *dockEdgeSpriteCache) getOrCreate(key dockEdgeKey, scale float64) *dockEdgeCacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clock++
	if e := c.entries[key]; e != nil {
		e.used = c.clock
		return e
	}
	if c.entries == nil {
		c.entries = map[dockEdgeKey]*dockEdgeCacheEntry{}
	}
	rects := dockEdgeRects(key, scale)
	pieces := make([]dockEdgeCachedPiece, len(rects))
	for i, rect := range rects {
		pieces[i] = dockEdgeCachedPiece{
			spriteID:      ggui.NextNativeLoopID(),
			spriteVersion: 1,
			frame:         rect,
		}
	}
	e := &dockEdgeCacheEntry{key: key, pieces: pieces, used: c.clock}
	c.entries[key] = e
	for len(c.entries) > dockEdgeCacheCap {
		var victimKey dockEdgeKey
		var victim *dockEdgeCacheEntry
		for k, cand := range c.entries {
			if k == key {
				continue
			}
			if victim == nil || cand.used < victim.used {
				victimKey, victim = k, cand
			}
		}
		if victim == nil {
			break
		}
		for i := range victim.pieces {
			c.cpuBytes -= victim.pieces[i].bytes
			victim.pieces[i].sprite = nil
			victim.pieces[i].bytes = 0
		}
		delete(c.entries, victimKey)
	}
	return e
}

func (c *dockEdgeSpriteCache) ensureSprite(e *dockEdgeCacheEntry, idx int, scale, exp float64) *image.RGBA {
	c.mu.Lock()
	if sp := e.pieces[idx].sprite; sp != nil {
		c.clock++
		e.used = c.clock
		c.mu.Unlock()
		return sp
	}
	frame := e.pieces[idx].frame
	key := e.key
	c.mu.Unlock()

	img := rasterizeDockEdgePiece(key.wPx, key.hPx, float64(key.rPx), scale, exp, key.a, key.b, frame)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.rasters++
	if sp := e.pieces[idx].sprite; sp != nil {
		return sp
	}
	n := len(img.Pix)
	e.pieces[idx].sprite = img
	e.pieces[idx].bytes = n
	c.cpuBytes += n
	c.clock++
	e.used = c.clock
	c.trimCPULocked(e)
	return img
}

func (c *dockEdgeSpriteCache) releaseCPU(e *dockEdgeCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range e.pieces {
		if e.pieces[i].sprite != nil {
			c.cpuBytes -= e.pieces[i].bytes
			e.pieces[i].sprite = nil
			e.pieces[i].bytes = 0
		}
	}
}

func (c *dockEdgeSpriteCache) trimCPULocked(keep *dockEdgeCacheEntry) {
	for c.cpuBytes > dockEdgeCPUBytesCap {
		var victim *dockEdgeCacheEntry
		for _, cand := range c.entries {
			if cand == keep {
				continue
			}
			hasCPU := false
			for i := range cand.pieces {
				if cand.pieces[i].sprite != nil {
					hasCPU = true
					break
				}
			}
			if !hasCPU {
				continue
			}
			if victim == nil || cand.used < victim.used {
				victim = cand
			}
		}
		if victim == nil {
			return
		}
		for i := range victim.pieces {
			c.cpuBytes -= victim.pieces[i].bytes
			victim.pieces[i].sprite = nil
			victim.pieces[i].bytes = 0
		}
	}
}

func (f *dockFrame) releaseEdge() {
	f.edgeKey = dockEdgeKey{}
	f.pieces = nil
	f.begin = time.Time{}
}

func (f *dockFrame) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	f.size = ggui.MeasureWidget(f.child, c, env)
	f.reduced = env.ReducedMotion()
	f.accentA = color.NRGBAModel.Convert(ggui.ResolveColor(skin.AccentBright, env)).(color.NRGBA)
	f.accentB = color.NRGBAModel.Convert(ggui.ResolveColor(skin.HueBlue, env)).(color.NRGBA)
	f.shape, _ = env.Get(ggui.CornerShapeKey)
	if !signal.Peek(f.working) {
		f.releaseEdge()
	}
	return f.size
}

func (f *dockFrame) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(f.child, r)
	if !signal.Get(f.working) || r.Size.W <= 0 || r.Size.H <= 0 {
		return
	}
	focused := ggui.WindowFocused()
	if !f.reduced && focused && dst.SupportsOffload() && f.paintOffloaded(dst, r) {
		return
	}
	alpha := 0.675
	if !f.reduced && focused {
		phase := float64(ggui.FrameTime().UnixNano()%int64(dockBreathPeriod)) / float64(dockBreathPeriod)
		alpha = 0.675 - 0.325*math.Cos(2*math.Pi*phase)
		ggui.Paced(time.Second / 15)
	}
	inner := ggui.Rct(r.Origin.Add(ggui.Pt(0.5, 0.5)), ggui.Sz(max(r.Size.W-1, 0), max(r.Size.H-1, 0)))
	dst.StrokeRounded(inner, ggui.AllCorners(max(f.radius-0.5, 0)), 1, uitheme.Fade(f.accentA, alpha))
}

func (f *dockFrame) paintOffloaded(dst *ggui.Canvas, r ggui.Rect) bool {
	scale := dst.Scale()
	if scale <= 0 {
		scale = 1
	}
	wPx := max(int(math.Round(r.Size.W*scale)), 1)
	hPx := max(int(math.Round(r.Size.H*scale)), 1)
	rPx := max(min(int(math.Round(f.radius*scale)), min(wPx, hPx)/2), 0)
	exp := f.shape.Exponent()
	if exp <= 0 {
		exp = 2
	}
	key := dockEdgeKey{
		wPx:      wPx,
		hPx:      hPx,
		rPx:      rPx,
		scale100: int(math.Round(scale * 100)),
		exp100:   int(math.Round(exp * 100)),
		a:        f.accentA,
		b:        f.accentB,
	}
	resident := dst.SupportsResidentOffloadSprites()
	entry := dockEdgeSprites.getOrCreate(key, scale)
	if key != f.edgeKey || len(f.pieces) != len(entry.pieces) {
		f.bindEdge(key, entry)
	}
	if len(f.pieces) == 0 {
		return false
	}
	if f.offloadID == 0 {
		f.offloadID = ggui.NextNativeLoopID()
	}
	if f.begin.IsZero() {
		f.begin = ggui.FrameTime()
	}
	layers := make([]ggui.MotionLayer, len(f.pieces))
	hasCPU := false
	for i := range f.pieces {
		p := &f.pieces[i]
		var sp *image.RGBA
		if !resident || !dst.HasOffloadSprite(p.spriteID, p.spriteVersion) {
			sp = dockEdgeSprites.ensureSprite(entry, i, scale, exp)
			hasCPU = sp != nil || hasCPU
		}
		p.sprite = sp
		layers[i] = ggui.MotionLayer{
			ID:    p.layerID,
			Frame: p.frame,
			Content: ggui.MotionContent{
				Kind:          ggui.MotionSprite,
				SpriteID:      p.spriteID,
				SpriteVersion: p.spriteVersion,
				Sprite:        sp,
			},
			Tracks: []ggui.MotionTrack{{
				Property: ggui.MotionOpacity,
				Values:   []float32{0.35, 1, 0.35},
				Times:    []float32{0, 0.5, 1},
				Duration: dockBreathPeriod,
				Repeat:   math.Inf(1),
				Begin:    f.begin,
				Hold:     true,
			}},
		}
	}
	spec := ggui.OffloadSpec{
		ID:     f.offloadID,
		Layers: layers,
	}
	if resident && hasCPU {
		pieces := f.pieces
		spec.OnUploaded = func() {
			dockEdgeSprites.releaseCPU(entry)
			for i := range pieces {
				pieces[i].sprite = nil
			}
		}
	}
	return dst.Offload(r, spec)
}

func (f *dockFrame) bindEdge(key dockEdgeKey, entry *dockEdgeCacheEntry) {
	old := f.pieces
	pieces := make([]dockEdgePiece, len(entry.pieces))
	for i, ref := range entry.pieces {
		var layerID uint64
		if i < len(old) {
			layerID = old[i].layerID
		}
		if layerID == 0 {
			layerID = ggui.NextNativeLoopID()
		}
		pieces[i] = dockEdgePiece{
			layerID:       layerID,
			spriteID:      ref.spriteID,
			spriteVersion: ref.spriteVersion,
			frame:         ref.frame,
		}
	}
	f.edgeKey = key
	f.pieces = pieces
}

// rasterizeDockEdgePiece draws the antialiased 1dp squircle/rounded border with
// the diagonal corner gradient into a sprite covering sub-rectangle sub of a
// wPx×hPx dock.
func rasterizeDockEdgePiece(wPx, hPx int, rPx, strokeW, exp float64, a, b color.NRGBA, sub image.Rectangle) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, sub.Dx(), sub.Dy()))
	wF, hF := float64(wPx), float64(hPx)
	denom := wF*wF + hF*hF
	if denom <= 0 || strokeW <= 0 {
		return img
	}
	halfW, halfH := wF*0.5, hF*0.5
	innerW, innerH := max(halfW-rPx, 0), max(halfH-rPx, 0)
	band := int(math.Ceil(strokeW)) + 2
	cornerR := int(math.Ceil(rPx)) + band

	for py := sub.Min.Y; py < sub.Max.Y; py++ {
		nearY := py < cornerR || py >= hPx-cornerR
		y := float64(py) + 0.5
		qy := math.Abs(y-halfH) - innerH
		rowOff := (py - sub.Min.Y) * img.Stride
		for px := sub.Min.X; px < sub.Max.X; px++ {
			if !nearY && px >= band && px < wPx-band {
				continue
			}
			x := float64(px) + 0.5
			t := (x*wF + y*hF) / denom
			var col color.NRGBA
			var gradA float64
			if t < 0.3 {
				col, gradA = a, 1-t/0.3
			} else if t > 0.7 {
				col, gradA = b, (t-0.7)/0.3
			} else {
				continue
			}
			qx := math.Abs(x-halfW) - innerW
			var sd float64
			if qx > 0 && qy > 0 && rPx > 0 {
				nx, ny := qx/rPx, qy/rPx
				if exp == 2 {
					sd = math.Hypot(qx, qy) - rPx
				} else {
					fVal := math.Pow(nx, exp) + math.Pow(ny, exp) - 1
					gx := math.Pow(nx, exp-1)
					gy := math.Pow(ny, exp-1)
					grad := (exp / rPx) * math.Hypot(gx, gy)
					if grad > 1e-6 {
						sd = fVal / grad
					} else {
						sd = max(qx, qy) - rPx
					}
				}
			} else {
				sd = max(qx, qy) - rPx
			}
			// 1dp stroke centered 0.5*strokeW inward from the outer edge.
			sdStroke := math.Abs(sd+0.5*strokeW) - 0.5*strokeW
			cov := min(max(0.5-sdStroke, 0), 1)
			if cov <= 0 {
				continue
			}
			alpha := cov * gradA * (float64(col.A) / 255.0)
			if alpha <= 0 {
				continue
			}
			o := rowOff + (px-sub.Min.X)*4
			img.Pix[o] = uint8(math.Round(float64(col.R) * alpha))
			img.Pix[o+1] = uint8(math.Round(float64(col.G) * alpha))
			img.Pix[o+2] = uint8(math.Round(float64(col.B) * alpha))
			img.Pix[o+3] = uint8(math.Round(255.0 * alpha))
		}
	}
	return img
}

// pulse lays w, of w by h, under a copy of itself that fades in and out in
// the compositor: a dot or a step at work.
func pulse(w ggui.Widget, width, height float64) ggui.Widget {
	return widget.Stack(w, surface.Widget(&svgSized{build: func(sw, sh float64, env ggui.Env) string {
		return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %[1]g %[2]g" width="%[1]g" height="%[2]g">`+
			`<path d="%[3]s" fill="%[4]s" opacity="0">`+
			`<animate attributeName="opacity" values="0;.65;0" dur="1.6s" repeatCount="indefinite"/></path></svg>`,
			sw, sh, dockOutline(env, 0, 0, sw, sh, min(sw, sh)/2), hexOf(ggui.ResolveColor(skin.Surface1, env)))
	}, size: ggui.Sz(width, height)}))
}

// pulseDot is a dot d across in fill under a copy of itself that fades in
// and out in the compositor.
func pulseDot(d float64, fill color.Color) ggui.Widget {
	return widget.Stack(sizedDot(d, fill), surface.Widget(&svgSized{build: func(sw, sh float64, env ggui.Env) string {
		return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %[1]g %[1]g" width="%[1]g" height="%[1]g">`+
			`<circle cx="%[2]g" cy="%[2]g" r="%[2]g" fill="%[3]s" opacity="0">`+
			`<animate attributeName="opacity" values="0;.65;0" dur="1.6s" repeatCount="indefinite"/></circle></svg>`,
			sw, sw/2, hexOf(ggui.ResolveColor(skin.Surface1, env)))
	}, size: ggui.Sz(d, d)}))
}

// svgSized is an SVG built for the size it is laid out at, and the theme:
// what build writes, parsed again only when either changes. It moves in
// the compositor, and rests while the window is not focused.
type svgSized struct {
	build func(w, h float64, env ggui.Env) string
	size  ggui.Size // fixed, or zero to fill what it is given

	src string
	svg *widget.SVGWidget
}

func (s *svgSized) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	size := s.size
	if size.W == 0 {
		size = ggui.Sz(c.MaxW, c.MaxH)
	}
	if size.W <= 0 || size.H <= 0 {
		return c.Constrain(ggui.Sz(0, 0))
	}
	if src := s.build(size.W, size.H, env); src != s.src || s.svg == nil {
		s.src, s.svg = src, nil
		if doc, err := widget.ParseSVG([]byte(src)); err == nil {
			// Use s as a stable slot key so resizing overwrites the previous
			// offload buffer instead of stranding an entry per SVG XML string.
			s.svg = widget.SVG(doc).Size(size.W, size.H).Key(s)
		}
	}
	if s.svg == nil {
		return c.Constrain(size)
	}
	s.svg.Decorative(!ggui.WindowFocused())
	return s.svg.Layout(ggui.Tight(size), env)
}

func (s *svgSized) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if s.svg != nil {
		dst.Paint(s.svg, r)
	}
}

// dockOutline follows the same corner shape as the surface underneath
// the animated border or progress highlight.
func dockOutline(env ggui.Env, x, y, w, h, r float64) string {
	shape, _ := env.Get(ggui.CornerShapeKey)
	r = max(min(r, w/2, h/2), 0)
	const steps = 12
	corners := [4][2]float64{{x + w - r, y + r}, {x + w - r, y + h - r}, {x + r, y + h - r}, {x + r, y + r}}
	exp := 2 / shape.Exponent()
	var b strings.Builder
	for c, at := range corners {
		for i := range steps + 1 {
			t := (float64(c)-1)*math.Pi/2 + float64(i)*math.Pi/2/steps
			cos, sin := math.Cos(t), math.Sin(t)
			px := at[0] + r*math.Copysign(math.Pow(math.Abs(cos), exp), cos)
			py := at[1] + r*math.Copysign(math.Pow(math.Abs(sin), exp), sin)
			b.WriteString(pick(b.Len() == 0, "M", "L"))
			b.WriteString(strconv.FormatFloat(px, 'f', 2, 64) + " " + strconv.FormatFloat(py, 'f', 2, 64))
		}
	}
	b.WriteString("Z")
	return b.String()
}

// hexOf writes c as #rrggbb, for an SVG.
func hexOf(c color.Color) string {
	r, g, b, _ := c.RGBA()
	return fmt.Sprintf("#%02x%02x%02x", r>>8, g>>8, b>>8)
}

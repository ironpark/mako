package gui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// tokens writes a token count as the chat footer does: 950, 12.3k, 1.2M.
func tokens(n int64) string {
	switch {
	case n < 1000:
		return fmt.Sprint(n)
	case n < 1_000_000:
		return trimZero(fmt.Sprintf("%.1f", float64(n)/1e3)) + "k"
	}
	return trimZero(fmt.Sprintf("%.1f", float64(n)/1e6)) + "M"
}

func trimZero(s string) string {
	if len(s) > 2 && s[len(s)-2:] == ".0" {
		return s[:len(s)-2]
	}
	return s
}

// usageDetail is a conversation's tokens in full, and the account's limits
// as they stand at now, with when each starts over.
func usageDetail(u *protocol.Usage, now time.Time) string {
	var s strings.Builder
	s.WriteString(Tf("Input %s (cached %s) · output %s", tokens(u.GetInput()+u.GetCachedInput()), tokens(u.GetCachedInput()), tokens(u.GetOutput())))
	if u.GetContext() > 0 {
		s.WriteString("\n" + Tf("Latest prompt %s tokens", tokens(u.GetContext())))
		if u.GetWindow() > 0 {
			s.WriteString(Tf(" of %s", tokens(u.GetWindow())))
		}
	}
	for _, l := range u.GetLimits() {
		used, resets := limitNow(l, now)
		usedPct := min(max(int(used+0.5), 0), 100)
		leftPct := 100 - usedPct
		s.WriteString("\n" + Tf("%s limit %d%% used", limitName(l.GetMinutes()), usedPct) + Tf(" (%d%% left)", leftPct))
		if resets > 0 {
			s.WriteString(Tf(", resets in %s (%s)", untilText(resets), time.Unix(l.GetResets(), 0).Format("01-02 15:04")))
		}
	}
	if u.GetCostUsd() > 0 {
		s.WriteString("\n" + Tf("Estimated cost $%.2f", u.GetCostUsd()))
	}
	return s.String()
}

// usageTip shows the usage's detail under the pointer over w, written as
// it opens, so its waits are never stale.
func usageTip(m *model, u *protocol.Usage, w ggui.Widget) ggui.Widget {
	return ui.TooltipText(w, func() string { return usageDetail(u, m.sessions.peekMinute()) })
}

// usageCornerLabels are the corners the usage overlay can sit in, by value,
// in English for T.
var usageCornerLabels = map[string]string{
	"top-left":     "Top left",
	"top-right":    "Top right",
	"bottom-left":  "Bottom left",
	"bottom-right": "Bottom right",
}

var usageCorners = []string{"top-left", "top-right", "bottom-left", "bottom-right"}

var usageDisplayLabels = map[string]string{
	"used":      "Used %",
	"remaining": "Remaining %",
}

var usageDisplays = []string{"used", "remaining"}

type usageState struct {
	usage   *ggui.StateValue[*protocol.Usage]
	loading bool
}

func (m *model) usageState(id string) *usageState { return m.sessions.ensureUsage(id) }

// loadUsage asks for a session's usage alone, without its messages.
func (m *model) loadUsage(id string, state *usageState) { m.loadUsageThen(id, state, nil) }

// loadUsageThen is loadUsage, calling done, if not nil, once the answer
// is in, or at once when there is nothing to ask: a request already under
// way, which sets the usage itself, a session no longer listed, or no
// window to answer in.
func (m *model) loadUsageThen(id string, state *usageState, done func()) {
	finish := func() {
		if done != nil {
			done()
		}
	}
	if state.loading || !m.sessions.isCurrentUsage(id, state) || m.post == nil {
		finish()
		return
	}
	info, ok := m.session(id)
	if !ok {
		finish()
		return
	}
	state.loading = true
	req := &protocol.ReadChat{NodeId: m.remoteID(info.GetNodeId()), SessionId: id, UsageOnly: true}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Chat, error) {
		return readChat(ctx, c, req)
	}, func(chat *protocol.Chat, err error) {
		defer finish()
		if !m.sessions.isCurrentUsage(id, state) {
			return
		}
		state.loading = false
		if err == nil && chat.GetUsage() != nil {
			signal.Set(state.usage, chat.GetUsage())
		}
	})
}

// usageOverlay floats a session's tokens over its view, in the corner the
// settings choose: how full its context is and how much of the account's
// limits is spent. src is the usage the view already reads, such as Chat's;
// nil has the overlay ask for it alone. A plain shell has no conversation,
// so it has none. topRight, if not nil, holds the top-right corner, and the
// usage sits to its left when it is put there too.
func usageOverlay(m *model, id string, src ggui.Readable[*protocol.Usage], topRight ggui.Widget) ggui.Widget {
	// The session may not be listed yet when its view is built.
	shown := ggui.Derived(func(read ggui.Read) bool {
		if !read.Get(m.Prefs).UsageOverlay {
			return false
		}
		s, ok := sessionIn(m.sessions.list(), id)
		return ok && sessionChatCapable(m.sessions.nodes(), s)
	})
	chip := func() ggui.Widget {
		return ggui.If(shown, func() ggui.Widget {
			usage := src
			if usage == nil {
				state := m.usageState(id)
				signal.Effect(func(read ggui.Read) ggui.Cleanup {
					m.loadUsage(id, state)
					return m.every(3*time.Second, func() { m.loadUsage(id, state) })
				})
				usage = state.usage
			}
			return ggui.View(usage, func(u *protocol.Usage) ggui.Widget { return usageCard(m, u) })
		})
	}
	corner := ggui.Map(m.Prefs, func(p prefs) string { return p.UsageCorner })
	return ggui.View(corner, func(c string) ggui.Widget {
		at := func(w ggui.Widget, x, y float64) ggui.Widget {
			return widget.Padding(widget.Align(w).At(x, y), sessionOverlayInsetY, 18)
		}
		if topRight == nil {
			return at(chip(), pick(strings.HasSuffix(c, "left"), 0.0, 1.0), pick(strings.HasPrefix(c, "top"), 0.0, 1.0))
		}
		if c == "top-right" {
			return at(widget.Row(chip(), topRight).Gap(8).Align(widget.AlignCenter), 1, 0)
		}
		return widget.Stack(
			at(chip(), pick(strings.HasSuffix(c, "left"), 0.0, 1.0), pick(strings.HasPrefix(c, "top"), 0.0, 1.0)),
			at(topRight, 1, 0),
		).Expand()
	})
}

// limitName names a limit by its window: 5h, Week, 30d.
func limitName(minutes int64) string {
	switch {
	case minutes == protocol.Week:
		return T("Week")
	case minutes%(24*60) == 0:
		return Tf("%dd", minutes/(24*60))
	case minutes%60 == 0:
		return Tf("%dh", minutes/60)
	}
	return Tf("%dm", minutes)
}

// usageCard is the overlay itself, one short line: how full the context
// is, on a ring when the agent names the window, then each of the
// account's limits, such as Claude's five hours and week, as spent so far.
// An account the agent reports no limits for, such as one on an API key,
// shows the tokens spent instead. When the limits start over, and the
// rest, open under the pointer.
func usageCard(m *model, u *protocol.Usage) ggui.Widget {
	if u.IsZero() {
		return widget.EmptyBox()
	}
	label := func(s string) ggui.Widget { return widget.Text(s).Size(11).Color(skin.ExtraMuted).NoWrap() }
	pair := func(lead ggui.Widget, v string, share float64) ggui.Widget {
		return widget.Row(lead, widget.Text(v).Size(11.5).Color(shareColor(share, skin.Fg)).NoWrap()).Gap(4).Align(widget.AlignCenter)
	}
	var head []ggui.Widget
	switch {
	case u.GetContext() > 0 && u.GetWindow() > 0:
		share := float64(u.GetContext()) / float64(u.GetWindow())
		ring := contextRing(share, 12, skin.Fg)
		head = append(head, pair(ring, Tf("%d%%", u.GetContext()*100/u.GetWindow()), share))
	case u.GetContext() > 0:
		head = append(head, pair(label(T("Context")), tokens(u.GetContext()), 0))
	}
	if len(head) > 0 {
		head = append(head, widget.Box(vline()).Height(10))
	}
	card := func(items []ggui.Widget) ggui.Widget {
		return usageTip(m, u, ggui.Reactive(func() ggui.Widget {
			return overlayChip(items...)
		}))
	}
	if len(u.GetLimits()) == 0 {
		return card(append(head, label(Tf("%s in · %s out", tokens(u.GetInput()+u.GetCachedInput()), tokens(u.GetOutput())))))
	}
	// Only the limits age, as their resets come nearer.
	display := ggui.Map(m.Prefs, func(p prefs) string { return p.UsageDisplay })
	return ggui.View(m.sessions.Minute, func(now time.Time) ggui.Widget {
		return ggui.View(display, func(mode string) ggui.Widget {
			items := slices.Clone(head)
			for _, l := range u.GetLimits() {
				used, _ := limitNow(l, now)
				usedPct := min(max(int(used+0.5), 0), 100)
				val := Tf("%d%%", usedPct)
				if mode == "remaining" {
					val = Tf("%d%% left", 100-usedPct)
				}
				items = append(items, pair(label(limitName(l.GetMinutes())), val, used/100))
			}
			return card(items)
		})
	})
}

// ProgressRing draws both strokes directly, so resolve their colors in
// the current window's theme each time the ring is laid out.
func contextRing(share, size float64, base uitheme.Color) ggui.Widget {
	ring := ui.ProgressRing(ggui.Const(share)).Size(size)
	fill := shareColor(share, base)
	return ggui.FromFuncs(func(c ggui.Constraints, env ggui.Env) ggui.Size {
		ring.Color(fill.Resolve(env)).Track(skin.Surface3.Resolve(env))
		return ring.Layout(c, env)
	}, ring.Paint)
}

// shareColor is the colour for a share spent: c, then amber from 80% on
// and red from 95%.
func shareColor(share float64, c uitheme.Color) uitheme.Color {
	switch {
	case share >= .95:
		return skin.DiffRemoved
	case share >= .8:
		return skin.DotWaiting
	}
	return c
}

// limitNow is a limit as it stands at now: what is spent, and how long
// until its window starts over. A window past its reset has started over,
// though the agent has not said so yet.
func limitNow(l *protocol.RateLimit, now time.Time) (used float64, resets time.Duration) {
	if l.GetResets() == 0 {
		return l.GetUsed(), 0
	}
	resets = time.Unix(l.GetResets(), 0).Sub(now)
	if resets <= 0 {
		return 0, 0
	}
	return l.GetUsed(), resets
}

// untilText writes a wait in its two largest units: 3d 4h, 2h 10m, 7m.
func untilText(d time.Duration) string {
	d = d.Round(time.Minute)
	days, hours, minutes := int(d/(24*time.Hour)), int(d%(24*time.Hour)/time.Hour), int(d%time.Hour/time.Minute)
	switch {
	case days > 0:
		return Tf("%dd %dh", days, hours)
	case hours > 0:
		return Tf("%dh %dm", hours, minutes)
	}
	return Tf("%dm", max(minutes, 1))
}

// sessionOverlayInsetY is how far what floats over a session stands from
// its top, or from its foot in a bottom corner.
const sessionOverlayInsetY = 10

// overlayChip is a small label floating over a session: its usage, the
// host it runs on. It is a pill as tall as the view switch beside it, on
// the switch's track, solid enough that what scrolls under it does not
// read through its words.
func overlayChip(items ...ggui.Widget) ggui.Widget {
	row := widget.Row(items...).Gap(8).Align(widget.AlignCenter)
	return widget.Box(widget.Column(row).Justify(widget.JustifyCenter)).
		Height(viewTrackHeight).Radius(viewTrackHeight/2).Pad(0, 10).Fill(uitheme.Muted.Alpha(float64(0xE0) / 255))
}

// raisedChip is the box the window's floating chips share: their content
// alone, with no surface, line or shadow of its own over what is under
// them; each sets its own radius and padding.
func raisedChip(w ggui.Widget) *widget.BoxWidget {
	return widget.Box(w)
}

package gui

import (
	"cmp"
	"image/color"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

const (
	minBrowserPanelWidth     = 280.0
	defaultBrowserPanelWidth = 520.0
	maxBrowserPanelWidth     = 1400.0
	minChatBesideBrowser     = 260.0
	maxBrowserPanelShare     = 0.78
	browserEdgeWidth         = 8.0
)

// clampBrowserPanelWidth clamps the desired inline browser width against the
// available parent chat-pane width while allowing generous expansion (up to
// 78% of the pane while keeping at least minChatBesideBrowser px for chat).
func clampBrowserPanelWidth(desired, parentMaxW float64) float64 {
	w := desired
	if w < minBrowserPanelWidth {
		w = defaultBrowserPanelWidth
	}
	w = min(w, maxBrowserPanelWidth)
	if math.IsInf(parentMaxW, 1) {
		return w
	}
	if parentMaxW <= 0 {
		return 0
	}
	capW := min(parentMaxW*maxBrowserPanelShare, max(minBrowserPanelWidth, parentMaxW-minChatBesideBrowser))
	capW = min(capW, parentMaxW)
	return min(w, capW)
}

// browserPanelFrame reads width and animated open progress reactively during
// Layout so dragging the resize handle or sliding open/closed never rebuilds
// the browser widget tree, drops pointer capture, or reflows the WebView.
type browserPanelFrame struct {
	sb    *sessionBrowserState
	open  ggui.Readable[bool]
	shown *ggui.TweenValue[float64]
	child ggui.Widget
}

func (f *browserPanelFrame) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	share := signal.Get(f.shown)
	if env.ReducedMotion() {
		share = 0
		if signal.Get(f.open) {
			share = 1
		}
	}
	full := clampBrowserPanelWidth(signal.Get(f.sb.panelWidth), c.MaxW)
	shownW := full * share
	f.sb.lastWidth = full
	f.sb.lastShownW = shownW
	if !math.IsInf(c.MaxW, 1) && c.MaxW > 0 {
		f.sb.lastParentW = c.MaxW
	}
	if shownW < 0.5 {
		return c.Constrain(ggui.Sz(0, c.MaxH))
	}
	ggui.MeasureWidget(f.child, ggui.Constraints{
		MinW: full,
		MaxW: full,
		MinH: c.MinH,
		MaxH: c.MaxH,
	}, env)
	return c.Constrain(ggui.Sz(shownW, c.MaxH))
}

func (f *browserPanelFrame) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if f.sb.lastShownW < 0.5 {
		return
	}
	// Right-edge drawer: keep child at full width and clip its visible leading
	// slice so both chrome and WKWebView slide smoothly without reflowing.
	dst.Clip(ggui.Rect{Origin: r.Origin, Size: ggui.Sz(f.sb.lastShownW, r.Size.H)}).
		Paint(f.child, ggui.Rect{Origin: r.Origin, Size: ggui.Sz(f.sb.lastWidth, r.Size.H)})
}

// sessionBrowserState holds the inline browser drawer state for a single
// session (shared across both Terminal and Chat views in sessionView).
// UI goroutine only.
type sessionBrowserState struct {
	open        *ggui.StateValue[bool]
	activeTab   *ggui.StateValue[string]
	panelWidth  *ggui.StateValue[float64]
	lastWidth   float64
	lastShownW  float64
	lastParentW float64
	dragFromX   float64
	dragStartW  float64
	dragLimitW  float64
}

func newSessionBrowserState() *sessionBrowserState {
	return &sessionBrowserState{
		open:       ggui.State(false),
		activeTab:  ggui.State(""),
		panelWidth: ggui.State(defaultBrowserPanelWidth),
	}
}

// sessionInlineWebTabs returns the live agent-owned browser tabs for sessionID
// that are NOT currently mounted as top-level workspace tabs, nor shown in one
// of its blocks (so a single WebViewController is never painted in two slots
// at once).
func (m *model) sessionInlineWebTabs(sessionID string, wtabs map[string]webTabInfo, workspaceTabs []string) []webTabInfo {
	if sessionID == "" || len(wtabs) == 0 {
		return nil
	}
	var out []webTabInfo
	for id, info := range wtabs {
		if info.Kind != webTabAgentVerify || info.OwnerSession != sessionID {
			continue
		}
		if slices.Contains(workspaceTabs, id) || m.blockShowingWebTab(id) != "" {
			continue
		}
		if wt := m.layout.webTab(id); wt == nil || wt.Ctrl == nil || wt.Ctrl.Closed() {
			continue
		}
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b webTabInfo) int {
		wa, wb := m.layout.webTab(a.ID), m.layout.webTab(b.ID)
		if wa != nil && wb != nil {
			if wa.LastActive.After(wb.LastActive) {
				return -1
			}
			if wa.LastActive.Before(wb.LastActive) {
				return 1
			}
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// showSessionBrowser reveals tabID inside sessionID's inline Chat browser panel.
// UI goroutine only.
func (m *model) showSessionBrowser(sessionID, tabID string) {
	if m == nil || sessionID == "" || tabID == "" {
		return
	}
	cs := m.chatState(sessionID)
	if cs == nil || cs.browser == nil {
		return
	}
	signal.Set(cs.browser.activeTab, tabID)
	signal.Set(cs.browser.open, true)
}

// syncSessionBrowserAfterClose updates sessionID's inline browser panel after
// closedTabID is closed or popped out into a workspace tab.
func (m *model) syncSessionBrowserAfterClose(sessionID, closedTabID string) {
	if m == nil || sessionID == "" {
		return
	}
	cs := m.sessions.chats[sessionID]
	if cs == nil || cs.browser == nil {
		return
	}
	remaining := m.sessionInlineWebTabs(sessionID, signal.Peek(m.layout.WebTabs), m.allTabs())
	if len(remaining) == 0 {
		signal.Set(cs.browser.activeTab, "")
		signal.Set(cs.browser.open, false)
		return
	}
	if signal.Peek(cs.browser.activeTab) == closedTabID || signal.Peek(cs.browser.activeTab) == "" {
		signal.Set(cs.browser.activeTab, remaining[0].ID)
	}
}

// popoutSessionBrowserTab moves an inline session browser tab into a full
// top-level workspace tab without closing its WebViewController.
func (m *model) popoutSessionBrowserTab(sessionID, tabID string) {
	if m == nil || tabID == "" {
		return
	}
	if m.layout.webTab(tabID) == nil {
		return
	}
	m.showTab(tabID)
	m.syncSessionBrowserAfterClose(sessionID, tabID)
}

// dockWebTabToSession returns a popped-out agent browser tab from the workspace
// tab bar back into its owning session's inline browser panel (preserving
// whether the session is in Terminal or Chat mode) without closing its
// WebViewController.
func (m *model) dockWebTabToSession(tabID string) {
	if m == nil || tabID == "" {
		return
	}
	wt := m.layout.webTab(tabID)
	if wt == nil || wt.Info.OwnerSession == "" || (wt.Ctrl != nil && wt.Ctrl.Closed()) {
		return
	}
	ownerSess := wt.Info.OwnerSession

	// Remove from every workspace layout tab bar WITHOUT calling closeWebTab / Ctrl.Close().
	if m.layout.hasTab(tabID) {
		m.closeTab(tabID)
	}
	for key := range m.ws.layouts {
		if root := m.ws.layouts[key]; root != nil && root.groupOf(tabID) != nil {
			m.closeTabInKey(key, tabID)
		}
	}

	// Reveal the owning session in its current view mode (Terminal or Chat) and
	// dock the browser inside it.
	if _, ok := m.session(ownerSess); ok || m.layout.hasTab(ownerSess) {
		m.showTab(ownerSess)
	}
	m.showSessionBrowser(ownerSess, tabID)
}

// browserChip floats a compact toggle button in the top-right corner of the
// agent's Chat view whenever that session owns one or more inline browser tabs.
func browserChip(m *model, id string, state *chatState) ggui.Widget {
	if state == nil || state.browser == nil {
		return widget.EmptyBox()
	}
	return ggui.Reactive(func() ggui.Widget {
		tabs := m.sessionInlineWebTabs(id, signal.Get(m.layout.WebTabs), signal.Get(m.layout.Tabs))
		if len(tabs) == 0 {
			return widget.EmptyBox()
		}
		open := signal.Get(state.browser.open)
		tint := pick[color.Color](open, skin.AccentBright, skin.Muted)
		parts := []ggui.Widget{icon("globe").Size(14).Color(tint)}
		if len(tabs) > 1 {
			parts = append(parts, widget.Text(strconv.Itoa(len(tabs))).Size(11).Weight(ggui.WeightMedium).Color(tint).NoWrap())
		}
		tip := pick(open, T("Hide browser"), T("Show browser"))
		btn := ui.ButtonWith(widget.Row(parts...).Gap(4).Align(widget.AlignCenter), func(turn ggui.UI) {
			next := !turn.Peek(state.browser.open)
			if next && turn.Peek(state.browser.activeTab) == "" && len(tabs) > 0 {
				turn.Set(state.browser.activeTab, tabs[0].ID)
			}
			turn.Set(state.browser.open, next)
		}).Ghost().Pad(4, pick(len(tabs) > 1, 7.0, 4.0)).Radius(viewChipHeight / 2).Name(tip)
		return raisedChip(ui.Tooltip(btn, tip)).Radius(viewChipHeight / 2).Pad(viewChipPad)
	})
}

// sessionBrowserPanel renders the live, resizable in-chat browser panel docked
// directly inside an agent session's Chat UI (side-by-side with the conversation).
func sessionBrowserPanel(m *model, id string, state *chatState) ggui.Widget {
	if state == nil || state.browser == nil {
		return widget.EmptyBox()
	}
	sb := state.browser
	// Build the resize handle once outside Reactive so pointer drag capture
	// and anchor coordinates persist smoothly across layout updates.
	edge := widget.Pointer(
		widget.Box(widget.Row(widget.Spacer(), vline(), widget.Spacer()).Stretch()).Width(browserEdgeWidth).Fill(skin.Surface0),
	).
		Cursor(ggui.CursorShapeEWResize).
		OnDown(func(ev ggui.PointerEvent) {
			sb.dragFromX = ev.Pos.X
			start := sb.lastWidth
			if start < minBrowserPanelWidth {
				start = signal.Peek(sb.panelWidth)
			}
			sb.dragStartW = start
			limit := maxBrowserPanelWidth
			if sb.lastParentW > 0 {
				limit = clampBrowserPanelWidth(maxBrowserPanelWidth, sb.lastParentW)
			}
			sb.dragLimitW = max(limit, minBrowserPanelWidth)
		}).
		OnDrag(func(ev ggui.PointerEvent) {
			limit := sb.dragLimitW
			if limit < minBrowserPanelWidth {
				limit = maxBrowserPanelWidth
			}
			next := min(max(sb.dragStartW-(ev.Pos.X-sb.dragFromX), minBrowserPanelWidth), limit)
			signal.Set(sb.panelWidth, next)
		})

	return ggui.Component(func(ggui.Build) ggui.Widget {
		// Keep open/close tween in the component's reactive owner so Show/Hide
		// browser smoothly slides the right-edge drawer over drawerDuration
		// (220ms EaseOut) without rebuilding or reflowing the WebView.
		openShare := ggui.Map(sb.open, func(o bool) float64 {
			if o {
				return 1
			}
			return 0
		})
		shown := ggui.TweenOf(openShare, drawerDuration).Easing(ggui.EaseOut)

		return ggui.Reactive(func() ggui.Widget {
			tabs := m.sessionInlineWebTabs(id, signal.Get(m.layout.WebTabs), signal.Get(m.layout.Tabs))
			if len(tabs) == 0 {
				sb.lastShownW = 0
				return widget.EmptyBox()
			}
			activeID := signal.Get(sb.activeTab)
			var activeInfo webTabInfo
			found := false
			for _, t := range tabs {
				if t.ID == activeID {
					activeInfo = t
					found = true
					break
				}
			}
			if !found {
				activeInfo = tabs[0]
				activeID = activeInfo.ID
			}
			wt := m.layout.webTab(activeID)
			if wt == nil || wt.Ctrl == nil || wt.Ctrl.Closed() {
				sb.lastShownW = 0
				return widget.EmptyBox()
			}

			var headerRow []ggui.Widget
			headerRow = append(headerRow,
				icon("globe").Size(14).Color(skin.AccentBright),
				widget.Shrinkable(ui.OverflowTooltip(widget.Text(cmp.Or(activeInfo.Name(), T("Browser"))).Size(13).Weight(ggui.WeightSemibold).Color(skin.Fg).NoWrap().Ellipsis())),
				webOriginPill(T("Agent verify"), skin.HueYellow),
				widget.Spacer(),
				ui.Tooltip(
					ui.ButtonWith(icon("external-link").Size(13).Color(skin.Muted), func(ggui.UI) {
						m.popoutSessionBrowserTab(id, activeID)
					}).Ghost().Pad(4).Radius(6).Name(T("Open in tab")),
					T("Open in tab"),
				),
				ui.Tooltip(
					ui.ButtonWith(icon("trash-2").Size(13).Color(skin.Muted), func(ggui.UI) {
						m.closeWebTab(activeID)
					}).Ghost().Pad(4).Radius(6).Name(T("Close browser tab")),
					T("Close browser tab"),
				),
				ui.Tooltip(
					ui.ButtonWith(icon("x").Size(13).Color(skin.Muted), func(turn ggui.UI) {
						turn.Set(sb.open, false)
					}).Ghost().Pad(4).Radius(6).Name(T("Hide browser")),
					T("Hide browser"),
				),
			)
			header := widget.Box(widget.Row(headerRow...).Gap(6).Align(widget.AlignCenter)).Pad(8, 10).Fill(skin.Surface1)

			var rows []ggui.Widget
			rows = append(rows, header, hline())

			// Compact tab switcher strip when the agent has multiple tabs open.
			if len(tabs) > 1 {
				var strip []ggui.Widget
				for _, t := range tabs {
					tid := t.ID
					sel := tid == activeID
					lbl := cmp.Or(t.Name(), T("Browser"))
					pill := ui.ButtonWith(
						widget.Row(
							widget.Text(lbl).Size(11.5).Color(pick[color.Color](sel, skin.Fg, skin.Muted)).NoWrap(),
						).Align(widget.AlignCenter),
						func(turn ggui.UI) {
							m.touchWebTab(tid)
							turn.Set(sb.activeTab, tid)
						},
					).Pad(3, 8).Radius(6).Name(lbl)
					if sel {
						pill = pill.Outline()
					} else {
						pill = pill.Ghost()
					}
					strip = append(strip, pill)
				}
				rows = append(rows,
					widget.Box(widget.Scroll(widget.Row(strip...).Gap(4).Align(widget.AlignCenter)).Horizontal().Bar(color.Transparent)).
						Pad(4, 8).Fill(skin.Surface0),
					hline(),
				)
			}

			rows = append(rows, widget.Expanded(browserSurfaceView(m, wt, true)))
			panelBody := widget.Box(widget.Column(rows...).Stretch()).Fill(skin.Surface0)

			return surface.Widget(&browserPanelFrame{
				sb:    sb,
				open:  sb.open,
				shown: shown,
				child: widget.Row(edge, widget.Expanded(panelBody)).Stretch(),
			})
		})
	})
}

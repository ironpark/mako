package gui

import (
	"cmp"
	"image/color"
	"net/url"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/openforward"
	"github.com/ironpark/mako/internal/mesh/webproxy"
)

// webTabFace draws a browser tab in a pane's tab bar.
func webTabFace(m *model, id string, wt webTabInfo, selected, focused bool) ggui.Widget {
	label := wt.Name()
	fg := pick[color.Color](selected, skin.Fg, skin.Muted)
	iconName := "globe"
	if wt.Kind != webTabNormal {
		iconName = "shield"
	}
	glyph := icon(iconName).Size(14).Color(fg)
	return ui.EditorTab(label, func() {
		m.touchWebTab(id)
		m.showTab(id)
	}).Icon(glyph).MaxLabelWidth(190).
		Status(nil).Selected(selected).Current(focused).
		OnClose(func() { m.closeWebTab(id) }).CloseName(Tf("Close %s", label))
}

// webTabHeaderBar draws the workspace header summary for an active browser tab.
func webTabHeaderBar(m *model, id string, info webTabInfo) ggui.Widget {
	wt := m.layout.webTab(id)
	return ggui.Reactive(func() ggui.Widget {
		title := info.Name()
		if wt != nil && wt.Ctrl != nil {
			if t := strings.TrimSpace(signal.Get(wt.Ctrl.Title())); t != "" {
				title = t
			} else if u := strings.TrimSpace(signal.Get(wt.Ctrl.URL())); u != "" {
				if parsed, err := url.Parse(u); err == nil && parsed.Host != "" {
					title = parsed.Host
				}
			}
		}
		row := []ggui.Widget{
			icon(pick(info.Kind == webTabNormal, "globe", "shield")).Size(14).Color(skin.Muted),
			widget.Shrinkable(ui.OverflowTooltip(widget.Text(title).Size(13.5).Weight(ggui.WeightSemibold).NoWrap().Ellipsis())),
		}
		if info.OriginNode != "" && !m.onThisMachine(info.OriginNode) {
			name := cmp.Or(nodeName(m.sessions.nodes(), info.OriginNode), info.OriginNode)
			row = append(row, webOriginPill(name, skin.AccentBright))
		}
		if info.Kind == webTabAgentVerify {
			row = append(row, webOriginPill(T("Agent verify"), skin.HueYellow))
		} else if info.Kind == webTabArtifact {
			row = append(row, webOriginPill(T("Isolated"), skin.Muted))
		}
		return widget.Row(row...).Gap(8).Align(widget.AlignCenter)
	})
}

func webOriginPill(label string, accent color.Color) ggui.Widget {
	return widget.Box(
		widget.Text(label).Size(11).Weight(ggui.WeightMedium).Color(accent).NoWrap(),
	).Pad(2, 7).Radius(5).Fill(skin.Surface2).Border(1, skin.Border)
}

// webTabView renders a logical browser tab (toolbar, progress, cert warning,
// and WebView canvas with unavailable/error fallback).
func webTabView(m *model, id string) ggui.Widget {
	wt := m.layout.webTab(id)
	if wt == nil {
		return widget.Center(muted(widget.Text(T("Browser tab closed")).Size(13)))
	}
	return browserSurfaceView(m, wt, false)
}

// browserSurfaceView renders the shared browser chrome + WebView surface used
// by both web\x00 workspace tabs and the mako.browser layout block.
func browserSurfaceView(m *model, wt *webTab, compact bool) ggui.Widget {
	return browserSurfaceViewWithMode(m, wt, compact, false)
}

func browserSurfaceViewWithMode(m *model, wt *webTab, compact, minimal bool) ggui.Widget {
	return ggui.Component(func(_ ggui.Build) ggui.Widget {
		if wt == nil || wt.Ctrl == nil {
			return widget.Center(muted(widget.Text(T("Browser unavailable")).Size(13)))
		}
		ctrl := wt.Ctrl

		// Keep address bar & tab metadata synchronized with navigation events.
		signal.Effect(func(read ggui.Read) ggui.Cleanup {
			curURL := read.Get(ctrl.URL())
			curTitle := read.Get(ctrl.Title())
			signal.UntrackDo(func() {
				changed := false
				if curURL != "" && curURL != wt.Info.RawURL {
					wt.Info.RawURL = curURL
					changed = true
					if !signal.Peek(wt.Editing) {
						signal.Set(wt.AddrText, curURL)
					}
				}
				if curTitle != wt.Info.Title {
					wt.Info.Title = curTitle
					changed = true
				}
				if changed {
					m.syncWebTabMetadata(wt)
					if wt.Info.Kind == webTabNormal && wt.ID != "" && m.layout.webTab(wt.ID) == wt {
						m.saveBrowserTabs()
					}
				}
			})
			return nil
		})

		var toolbar ggui.Widget
		if !minimal {
			toolbar = webToolbar(m, wt, compact)
		} else {
			toolbar = widget.EmptyBox().Height(0)
		}
		smoothProgress := ggui.TweenOf(ctrl.Progress(), 140*time.Millisecond).Easing(ggui.EaseOut)
		loadingVis := ggui.TweenOf(ggui.Map(ctrl.Loading(), func(l bool) float64 {
			if l {
				return 1
			}
			return 0
		}), 180*time.Millisecond).Easing(ggui.EaseOut)
		progressBar := surface.Widget(&webProgressBar{
			loading:  ctrl.Loading(),
			vis:      loadingVis,
			progress: smoothProgress,
		})

		certBanner := ggui.View(wt.CertPrompt, func(ch *certChallenge) ggui.Widget {
			if ch == nil {
				return widget.EmptyBox().Height(0)
			}
			return widget.Column(
				widget.Box(widget.Row(
					icon("shield-alert").Size(16).Color(skin.HueYellow),
					widget.Expanded(widget.Column(
						widget.Text(Tf("Untrusted HTTPS certificate for %s", ch.Host)).Size(12.5).Weight(ggui.WeightSemibold),
						muted(widget.Text(cmp.Or(ch.Err, T("Self-signed or unrecognized TLS certificate."))).Size(11.5)),
					).Gap(2)),
					ui.Button(T("Cancel"), func(ggui.UI) { ch.respond(false) }).Ghost().Pad(4, 10),
					ui.Button(T("Continue once"), func(ggui.UI) { ch.respond(true) }).Outline().Pad(4, 10),
				).Gap(10).Align(widget.AlignCenter)).Pad(8, 12).Fill(skin.Surface2),
				widget.Box(widget.EmptyBox()).Height(1).Fill(skin.Border),
			).Stretch()
		})

		viewport := widget.Stack(
			// Always mount the WebView widget as the base layer so ggui's
			// lazy attach/reconcile initializes the native view or reports
			// unavailability via LastError.
			watchPageKeys(wt, ggui.WebView(ctrl)),
			browserOverlayState(m, wt),
		).Expand()

		return widget.Column(
			toolbar,
			progressBar,
			certBanner,
			widget.Expanded(viewport),
		).Stretch()
	})
}

func webToolbar(m *model, wt *webTab, compact bool) ggui.Widget {
	ctrl := wt.Ctrl
	navButtons := ggui.Reactive(func() ggui.Widget {
		canBack := signal.Get(ctrl.CanGoBack())
		canFwd := signal.Get(ctrl.CanGoFwd())
		loading := signal.Get(ctrl.Loading())

		backBtn := ui.Tooltip(
			ui.ButtonWith(icon("arrow-left").Size(14), func(ggui.UI) { ctrl.Back() }).
				Ghost().Pad(4, 6).Radius(6).Disabled(!canBack).Name(T("Back")),
			T("Back"),
		)
		fwdBtn := ui.Tooltip(
			ui.ButtonWith(icon("arrow-right").Size(14), func(ggui.UI) { ctrl.Forward() }).
				Ghost().Pad(4, 6).Radius(6).Disabled(!canFwd).Name(T("Forward")),
			T("Forward"),
		)
		reloadIcon := pick(loading, "x", "refresh-cw")
		reloadLabel := pick(loading, T("Stop"), T("Reload"))
		reloadBtn := ui.Tooltip(
			ui.ButtonWith(icon(reloadIcon).Size(14), func(ggui.UI) {
				if loading {
					ctrl.Stop()
				} else {
					ctrl.Reload()
				}
			}).Ghost().Pad(4, 6).Radius(6).Name(reloadLabel),
			reloadLabel,
		)
		return widget.Row(backBtn, fwdBtn, reloadBtn).Gap(2).Align(widget.AlignCenter)
	})

	addr := ui.TextField(wt.AddrText).
		Placeholder(T("Enter URL or localhost:port…")).
		Name(T("Address")).
		OnSubmit(func(val string) {
			m.navigateWebTab(wt, val)
		})

	row := []ggui.Widget{navButtons}
	if wt.Info.OriginNode != "" && !m.onThisMachine(wt.Info.OriginNode) {
		nodeBadge := ggui.Reactive(func() ggui.Widget {
			name := cmp.Or(nodeName(m.sessions.nodes(), wt.Info.OriginNode), wt.Info.OriginNode)
			return webOriginPill(name, skin.AccentBright)
		})
		row = append(row, nodeBadge)
	}
	if wt.Info.Kind == webTabAgentVerify {
		row = append(row, webOriginPill(T("Verify"), skin.HueYellow))
	} else if wt.Info.Kind == webTabArtifact {
		row = append(row, webOriginPill(T("Isolated"), skin.Muted))
	}
	row = append(row, widget.Expanded(addr))

	if wt.Info.OwnerSession != "" && !compact {
		dockBtn := ui.Tooltip(
			ui.ButtonWith(
				widget.Row(
					icon("panel-right").Size(14),
					widget.Text(T("Dock to session")).Size(12).NoWrap(),
				).Gap(5).Align(widget.AlignCenter),
				func(ggui.UI) { m.dockWebTabToSession(wt.ID) },
			).Ghost().Pad(4, 8).Radius(6).Name(T("Dock to session")),
			T("Dock to session"),
		)
		row = append(row, dockBtn)
	}

	row = append(row, webExtensionToolbarButtons(m, wt))

	devToolsBtn := ui.Tooltip(
		ui.ButtonWith(icon("code-xml").Size(14), func(ggui.UI) { ctrl.OpenDevTools() }).
			Ghost().Pad(4, 6).Radius(6).Name(T("Developer Tools")),
		T("Developer Tools"),
	)
	row = append(row, devToolsBtn)

	if wt.Info.Kind == webTabNormal {
		extBtn := ui.Tooltip(
			ui.ButtonWith(icon("external-link").Size(14), func(ggui.UI) { m.openWebTabExternally(wt) }).
				Ghost().Pad(4, 6).Radius(6).Name(T("Open in external browser")),
			T("Open in external browser"),
		)
		row = append(row, extBtn)
	}

	padV := pick(compact, 4.0, 6.0)
	return widget.Column(
		widget.Box(widget.Row(row...).Gap(6).Align(widget.AlignCenter)).
			Pad(padV, 10).Fill(skin.Surface1),
		widget.Box(widget.EmptyBox()).Height(1).Fill(skin.Border),
	).Stretch()
}

// webExtensionToolbarButtons renders clickable action icons for every loaded
// WebExtension active on wt, anchoring native extension popups to each button's
// painted window rectangle.
func webExtensionToolbarButtons(m *model, wt *webTab) ggui.Widget {
	if m == nil || m.settings == nil || wt == nil || wt.Info.Kind == webTabArtifact {
		return widget.EmptyBox().Width(0)
	}
	return ggui.Reactive(func() ggui.Widget {
		if wt.Info.Kind == webTabAgentVerify && !signal.Get(m.Prefs).BrowserExtensions.ShareWithAgent {
			return widget.EmptyBox().Width(0)
		}
		exts := signal.Get(m.settings.BrowserLoadedExts)
		if len(exts) == 0 {
			return widget.EmptyBox().Width(0)
		}
		btns := make([]ggui.Widget, 0, len(exts))
		for _, ext := range exts {
			e := ext
			var anchor ggui.Rect
			label := cmp.Or(e.Info.ActionLabel, e.Info.Name, e.Info.ID)
			var glyph ggui.Widget = icon("package").Size(14)
			if e.Img != nil {
				glyph = widget.Box(widget.Image(e.Img).Alt(label)).Width(15).Height(15)
			}
			var content ggui.Widget = glyph
			if badge := strings.TrimSpace(e.Info.BadgeText); badge != "" {
				content = widget.Row(
					glyph,
					widget.Box(widget.Text(badge).Size(9.5).Weight(ggui.WeightSemibold).Color(skin.AccentBright).NoWrap()).
						Pad(0, 3).Radius(4).Fill(skin.Surface2),
				).Gap(3).Align(widget.AlignCenter)
			}
			btn := ui.Tooltip(
				ui.ButtonWith(content, func(ggui.UI) {
					m.triggerBrowserExtensionAction(wt, e.Info.ID, anchor)
				}).Ghost().Pad(4, 6).Radius(6).Name(label),
				label,
			)
			btns = append(btns, ggui.FromFuncs(
				func(c ggui.Constraints, env ggui.Env) ggui.Size { return btn.Layout(c, env) },
				func(c *ggui.Canvas, r ggui.Rect) {
					anchor = r
					c.Paint(btn, r)
				},
			))
		}
		return widget.Row(btns...).Gap(2).Align(widget.AlignCenter)
	})
}

func browserOverlayState(m *model, wt *webTab) ggui.Widget {
	ctrl := wt.Ctrl
	return ggui.Reactive(func() ggui.Widget {
		curURL := strings.TrimSpace(signal.Get(ctrl.URL()))
		lastErr := strings.TrimSpace(signal.Get(ctrl.LastError()))
		avail := signal.Get(ctrl.Available())

		if curURL == "" && lastErr == "" {
			return widget.Box(widget.Center(widget.Column(
				icon("globe").Size(32).Color(skin.ExtraMuted),
				widget.Text(T("In-app browser")).Size(15).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Enter a URL or local dev server address above to begin.")).Size(12.5)),
			).Gap(8).Align(widget.AlignCenter))).Fill(skin.SolidBg)
		}

		if lastErr == "" {
			return widget.EmptyBox()
		}

		title := T("Page could not be loaded")
		if !avail {
			title = T("Browser view unavailable")
		}
		actions := []ggui.Widget{
			ui.Button(T("Retry"), func(ggui.UI) { ctrl.Reload() }).Outline(),
		}
		// Only offer external browser fallback for normal local/non-restricted
		// URLs; NEVER offer external fallback for restricted tabs or unreachable
		// remote node loopback addresses.
		if canFallbackExternally(m, wt, curURL) {
			actions = append(actions, ui.Button(T("Open in external browser"), func(ggui.UI) {
				m.openWebTabExternally(wt)
			}).Ghost())
		}
		return widget.Box(widget.Center(widget.Column(
			icon("globe").Size(28).Color(skin.ExtraMuted),
			widget.Text(title).Size(14).Weight(ggui.WeightMedium),
			muted(widget.Text(lastErr).Size(12.5)),
			widget.Row(actions...).Gap(8).Align(widget.AlignCenter),
		).Gap(10).Align(widget.AlignCenter))).Fill(skin.SolidBg)
	})
}

func canFallbackExternally(m *model, wt *webTab, rawURL string) bool {
	if wt == nil || wt.Info.Kind != webTabNormal || rawURL == "" {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if !m.onThisMachine(wt.Info.OriginNode) && (webproxy.MatchesSyntheticHost(host, wt.Info.OriginNode) || openforward.IsLoopbackHost(host)) {
		return false
	}
	return openforward.IsSafeRemoteURL(rawURL)
}

// browserPanelView renders the mako.browser NoProps() layout block, bound to a
// local project-scoped browser controller kept completely outside WindowLayouts CRDT.
func browserPanelView(m *model, at blockPlace) blockView {
	sw := at.SpaceWindow
	body := ggui.Reactive(func() ggui.Widget {
		root := m.filesRootIn(sw)
		var section string
		if sw != nil && sw.scope != nil {
			section = signal.Get(sw.scope).Section
		} else {
			section = signal.Get(m.chrome.Scope).Section
		}
		scopeKey := cmp.Or(section, dirKey(root.Node, root.Path), "default")
		if sw != nil {
			scopeKey = "space:" + sw.spaceID + ":" + scopeKey
		}
		wt := m.ensurePanelBrowserTab(scopeKey, root)
		if wt == nil {
			return widget.Center(muted(widget.Text(T("Browser unavailable")).Size(13)))
		}
		return browserSurfaceView(m, wt, true)
	})
	return blockView{Body: body}
}

func (m *model) ensurePanelBrowserTab(scopeKey string, root fileRoot) *webTab {
	if m == nil || m.web == nil {
		return nil
	}
	if wt, ok := m.web.panelTabs[scopeKey]; ok && wt != nil && wt.Ctrl != nil && !wt.Ctrl.Closed() {
		return wt
	}
	nodeID := m.sessions.remoteID(root.Node)
	srv, ownedProxy, err := m.ensureWebProxy(nodeID, webTabNormal, nil, false)
	if err != nil {
		return nil
	}
	wt := &webTab{
		ID: "panel:" + scopeKey,
		Info: webTabInfo{
			ID:         "panel:" + scopeKey,
			Kind:       webTabNormal,
			OriginNode: nodeID,
			ProjectKey: scopeKey,
			Root:       root,
		},
		Proxy:      srv,
		OwnedProxy: ownedProxy,
		AddrText:   ggui.State(""),
		Editing:    ggui.State(false),
		CertPrompt: ggui.State((*certChallenge)(nil)),
		LastActive: m.web.clock(),
		closedCh:   make(chan struct{}),
	}
	wt.Ctrl = ggui.NewWebViewController(m.makeWebViewConfig(wt, webTabNormal, nodeID, srv))
	m.web.panelTabs[scopeKey] = wt
	m.watchPageFocus(wt)
	return wt
}

// webProgressBar draws a 2px loading bar beneath the browser toolbar whose
// progress glides smoothly and collapses/fades out cleanly once loading ends.
type webProgressBar struct {
	loading  ggui.Readable[bool]
	vis      *ggui.TweenValue[float64]
	progress *ggui.TweenValue[float64]
	alpha    float64
	frac     float64
	track    color.Color
	fill     color.Color
}

func (b *webProgressBar) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	b.track, b.fill = skin.Surface2.Resolve(env), skin.AccentBright.Resolve(env)
	v := signal.Get(b.vis)
	p := signal.Get(b.progress)
	if env.ReducedMotion() {
		v = 0
		if signal.Get(b.loading) {
			v = 1
		}
	}
	b.alpha = min(max(v, 0), 1)
	b.frac = min(max(p, 0.05), 1)
	h := 2.0 * b.alpha
	if h < 0.25 {
		h = 0
	}
	return c.Constrain(ggui.Sz(c.MaxW, h))
}

func (b *webProgressBar) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if b.alpha < 0.05 || r.Size.H < 0.25 || r.Size.W <= 0 {
		return
	}
	dst.FillRect(r, ggui.LerpColor(color.Transparent, b.track, b.alpha))
	bar := ggui.Rect{Origin: r.Origin, Size: ggui.Sz(r.Size.W*b.frac, r.Size.H)}
	dst.FillRect(bar, ggui.LerpColor(color.Transparent, b.fill, b.alpha))
}

package gui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/sys/portal"
)

type portalState struct {
	open                               *ggui.StateValue[bool]
	reviewer, lifetime, problem, label *ggui.StateValue[string]
	target                             tunnelInfo
	stopForward                        bool
	active                             *ggui.StateValue[*portalPreview]
}

type portalPreview struct {
	target         tunnelInfo
	reviewer, link string
	cancel         context.CancelFunc
	done           chan struct{}
}

func newPortalState() portalState {
	return portalState{open: ggui.State(false), reviewer: ggui.State(""), lifetime: ggui.State("1h"), problem: ggui.State(""), label: ggui.State(""), active: ggui.State[*portalPreview](nil)}
}

func portalItems(m *model, t tunnelInfo, p *portalPreview) []ui.MenuEntry {
	s := &m.Tunnels.portal
	if p == nil || p.target != t {
		return []ui.MenuEntry{ui.MenuItem(T("Share via Portal…"), func(ggui.UI) {
			s.target = t
			signal.Set(s.label, fmt.Sprintf("%s:%d → localhost:%d", nodeName(m.sessions.peekNodes(), t.Node), t.Port, t.Local))
			signal.Set(s.reviewer, "")
			signal.Set(s.problem, "")
			signal.Set(s.lifetime, "1h")
			signal.Set(s.open, true)
		}).Disabled(p != nil)}
	}
	status := T("Connecting…")
	if p.link != "" {
		status = Tf("Portal active for %s", p.reviewer)
	}
	return []ui.MenuEntry{
		ui.MenuLabel(status),
		ui.MenuItem(T("Copy Portal invite"), func(ggui.UI) {
			if signal.Peek(s.active) == p && p.link != "" {
				ggui.CurrentClipboard().Write(p.link)
			}
		}).Disabled(p.link == ""),
		ui.MenuItem(T("Stop sharing"), func(ggui.UI) { p.cancel() }),
	}
}

func portalDialog(m *model) ggui.Widget {
	s := &m.Tunnels.portal
	body := widget.Column(
		widget.TextOf(s.label),
		muted(widget.Text(T("Share only an HTTP app. Anyone with the invite can use it until expiry or until you stop sharing.")).Size(12)),
		ui.Field(T("Reviewer"), ui.TextField(s.reviewer).Name(T("Reviewer")).Placeholder("alice")),
		ui.Field(T("Expires after"), ui.Select(s.lifetime).Options([]string{"15m", "1h", "4h", "24h"}).Name(T("Expires after"))),
		widget.TextOf(s.problem).Size(12).Color(skin.DotDown),
		widget.Row(ui.Button(T("Cancel"), func(turn ggui.UI) { turn.Set(s.open, false) }).Outline(), ui.Button(T("Share via Portal"), signal.Action(m.startPortal))).Gap(8).Justify(widget.JustifyEnd),
	).Gap(12).Stretch()
	return surface.Present(s.open, ui.Dialog(T("Share via Portal"), skin.ScrollControls(body)).Width(440))
}

func (m *model) startPortal() {
	s := &m.Tunnels.portal
	reviewer := strings.TrimSpace(signal.Peek(s.reviewer))
	if !portal.ValidReviewer(reviewer) {
		signal.Set(s.problem, T("Enter one reviewer name without spaces or commas."))
		return
	}
	if signal.Peek(s.active) != nil || !slices.Contains(m.tunnelList(), s.target) {
		signal.Set(s.problem, T("This forward is no longer available."))
		return
	}
	lifetime, err := time.ParseDuration(signal.Peek(s.lifetime))
	if err != nil || lifetime <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), lifetime)
	p := portalPreview{target: s.target, reviewer: reviewer, cancel: cancel, done: make(chan struct{})}
	signal.Set(s.open, false)
	signal.Set(s.active, &p)
	go func() {
		defer cancel()
		invite := portal.Invite{Lifetime: lifetime, Link: func(link string) {
			m.post(func() {
				if ctx.Err() != nil {
					return
				}
				next := p
				next.link = link
				signal.Set(s.active, &next)
				if link != "" {
					m.toaster.Push(ui.Toast(T("Portal is ready"), T("Copy the invite from the forwarded ports menu.")))
				}
			})
		}}
		err := portal.Run(ctx, fmt.Sprintf("127.0.0.1:%d", p.target.Local), reviewer, nil, nil, &invite)
		failed := ctx.Err() == nil
		close(p.done)
		m.post(func() {
			signal.Set(s.active, (*portalPreview)(nil))
			if s.stopForward {
				s.stopForward = false
				m.stopTunnel(p.target)
			}
			if failed {
				detail := T("Check that the Portal CLI is installed and available on PATH.")
				if err != nil {
					detail = err.Error()
				}
				m.toaster.Push(ui.Toast(T("Portal preview stopped"), detail).Destructive())
			}
		})
	}()
}

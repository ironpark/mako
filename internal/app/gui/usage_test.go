package gui

import (
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The overlay shows the context filled and the tokens spent, in the corner
// the settings choose, and goes when they turn it off.
func TestUsageOverlayFollowsItsSetting(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp"}})
	state := m.usageState("s")
	state.loading = true
	signal.Set(state.usage, &protocol.Usage{Input: 1000, CachedInput: 2000, Output: 500, Context: 50000, Window: 200000})
	p := ggui.ProbeBuilder(func() ggui.Widget { return usageOverlay(m, "s", nil, nil) }, ggui.Sz(800, 600))
	defer p.Close()
	p.Frame()
	find := func() (ggui.Rect, bool) {
		n, ok := p.Semantics().Find(ggui.RoleText, Tf("%d%%", 25))
		return n.Rect, ok
	}
	r, ok := find()
	if !ok {
		t.Fatalf("no context shown:\n%s", p.Semantics().String())
	}
	if r.Origin.X < 400 || r.Origin.Y > 100 {
		t.Fatalf("overlay at %v, want the top right", r)
	}
	if _, ok := p.Semantics().Find(ggui.RoleText, Tf("%s in · %s out", "3k", "500")); !ok {
		t.Fatalf("no total shown:\n%s", p.Semantics().String())
	}
	signal.Update(m.Prefs, func(v prefs) prefs { v.UsageCorner = "bottom-left"; return v })
	p.Frame()
	if r, _ = find(); r.Origin.X > 100 || r.Origin.Y < 400 {
		t.Fatalf("overlay at %v, want the bottom left", r)
	}
	signal.Update(m.Prefs, func(v prefs) prefs { v.UsageOverlay = false; return v })
	p.Frame()
	if _, ok := find(); ok {
		t.Fatal("overlay still shown when turned off")
	}
}

// The view switch holds the top-right corner, with the usage to its left
// while the settings put the usage there, and alone once they move it.
func TestViewSwitchFloatsTopRightBesideTheUsage(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp"}})
	state := m.usageState("s")
	state.loading = true
	signal.Set(state.usage, &protocol.Usage{Context: 50000, Window: 200000})
	p := ggui.ProbeBuilder(func() ggui.Widget { return usageOverlay(m, "s", nil, viewChip(m, "s", 0)) }, ggui.Sz(800, 600))
	defer p.Close()
	p.Frame()
	find := func(role ggui.Role, name string) ggui.Rect {
		t.Helper()
		n, ok := p.Semantics().Find(role, name)
		if !ok {
			t.Fatalf("no %q:\n%s", name, p.Semantics().String())
		}
		return n.Rect
	}
	sw, usage := find(ggui.RoleButton, T("Chat")), find(ggui.RoleText, Tf("%d%%", 25))
	if sw.Origin.X < 700 || sw.Origin.Y > 60 || usage.Origin.X+usage.Size.W > sw.Origin.X || usage.Origin.Y > 60 {
		t.Fatalf("switch at %v, usage at %v: want the switch top right, the usage left of it", sw, usage)
	}
	signal.Update(m.Prefs, func(v prefs) prefs { v.UsageCorner = "bottom-left"; return v })
	p.Frame()
	if sw, usage = find(ggui.RoleButton, T("Chat")), find(ggui.RoleText, Tf("%d%%", 25)); sw.Origin.X < 700 || usage.Origin.Y < 400 {
		t.Fatalf("switch at %v, usage at %v: want the switch top right, the usage bottom left", sw, usage)
	}
}

// A shell has no conversation, so no overlay.
func TestShellHasNoUsageOverlay(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "shell", Project: "/tmp"}})
	usageOverlay(m, "s", nil, nil)
	if m.sessions.usages["s"] != nil {
		t.Fatal("a shell polls for usage")
	}
}

// With the account's limits known, the overlay shows them, each with when
// it starts over, in place of the tokens spent.
func TestUsageOverlayShowsTheAccountsLimits(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp"}})
	now := time.Unix(1_800_000_000, 0)
	signal.Set(m.sessions.Minute, now)
	state := m.usageState("s")
	state.loading = true
	signal.Set(state.usage, &protocol.Usage{Input: 1000, Output: 500, Context: 50000, Window: 1000000,
		Limits: []*protocol.RateLimit{
			{Minutes: protocol.FiveHours, Used: 23.5, Resets: now.Add(2*time.Hour + 10*time.Minute).Unix()},
			{Minutes: protocol.Week, Used: 41.2, Resets: now.Add(3*24*time.Hour + 4*time.Hour).Unix()},
		}})
	p := ggui.ProbeBuilder(func() ggui.Widget { return usageOverlay(m, "s", nil, nil) }, ggui.Sz(800, 600))
	defer p.Close()
	p.Frame()
	for _, want := range []string{Tf("%d%%", 5), Tf("%dh", 5), Tf("%d%%", 24), T("Week"), Tf("%d%%", 41)} {
		if _, ok := p.Semantics().Find(ggui.RoleText, want); !ok {
			t.Errorf("no %q:\n%s", want, p.Semantics().String())
		}
	}
	if _, ok := p.Semantics().Find(ggui.RoleText, Tf("%s in · %s out", "1k", "500")); ok {
		t.Error("tokens shown beside the limits")
	}
	// When they start over is told under the pointer.
	detail := usageDetail(signal.Peek(state.usage), now)
	for _, want := range []string{Tf("%dh %dm", 2, 10), Tf("%dd %dh", 3, 4)} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail %q has no %q", detail, want)
		}
	}
	// Past its reset, a window has started over.
	signal.Set(m.sessions.Minute, now.Add(3*time.Hour))
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleText, Tf("%d%%", 0)); !ok {
		t.Errorf("five hours past their reset:\n%s", p.Semantics().String())
	}
}

// The detail opens over the card while the pointer rests on it, and not
// for the terminal under it holding the keyboard.
func TestUsageDetailOpensOnHoverAlone(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", Project: "/tmp"}})
	state := m.usageState("s")
	state.loading = true
	u := &protocol.Usage{Input: 1000, Output: 500, Context: 50000, Window: 200000}
	signal.Set(state.usage, u)
	terminal := widget.Focus(widget.EmptyBox().Size(800, 600))
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Stack(terminal, usageOverlay(m, "s", nil, nil)).Expand() }, ggui.Sz(800, 600))
	defer p.Close()
	p.Advance(0)
	p.Type(ggui.Mods{}, ggui.KeyTab) // the terminal takes the keyboard
	p.Frame()
	p.Advance(time.Second)
	detail := func() bool {
		_, ok := p.Semantics().Find(ggui.RoleText, usageDetail(u, signal.Peek(m.sessions.Minute)))
		return ok
	}
	if detail() {
		t.Fatal("the terminal's focus opened the detail")
	}
	ctx, ok := p.Semantics().Find(ggui.RoleText, Tf("%d%%", 25))
	if !ok {
		t.Fatal("no card")
	}
	p.Move(ctx.Rect.Origin.Add(ggui.Pt(ctx.Rect.Size.W/2, ctx.Rect.Size.H/2)))
	p.Frame()
	p.Advance(time.Second)
	if !detail() {
		t.Fatalf("detail not open under the pointer:\n%s", p.Semantics().String())
	}
}

func TestUsageOverlayAgyRemainingQuota(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "a", Agent: "agy", Project: "/tmp"}})
	now := time.Unix(1_800_000_000, 0)
	signal.Set(m.sessions.Minute, now)
	state := m.usageState("a")
	state.loading = true
	signal.Set(state.usage, &protocol.Usage{
		Input: 4000, Output: 1200, Context: 150000, Window: 1000000, CostUsd: 0.42,
		Limits: []*protocol.RateLimit{
			{Minutes: protocol.FiveHours, Used: 28, Resets: now.Add(time.Hour).Unix()},
			{Minutes: protocol.Week, Used: 6, Resets: now.Add(48 * time.Hour).Unix()},
		},
	})
	p := ggui.ProbeBuilder(func() ggui.Widget { return usageOverlay(m, "a", nil, nil) }, ggui.Sz(800, 600))
	defer p.Close()
	p.Frame()
	for _, want := range []string{Tf("%d%%", 15), Tf("%dh", 5), Tf("%d%%", 28), T("Week"), Tf("%d%%", 6)} {
		if _, ok := p.Semantics().Find(ggui.RoleText, want); !ok {
			t.Errorf("agy usage overlay missing %q:\n%s", want, p.Semantics().String())
		}
	}
	// Switching UsageDisplay to "remaining" renders "%d%% left" directly in the overlay card.
	signal.Update(m.Prefs, func(v prefs) prefs { v.UsageDisplay = "remaining"; return v })
	p.Frame()
	for _, want := range []string{Tf("%d%% left", 72), Tf("%d%% left", 94)} {
		if _, ok := p.Semantics().Find(ggui.RoleText, want); !ok {
			t.Errorf("agy remaining usage overlay missing %q:\n%s", want, p.Semantics().String())
		}
	}
	detail := usageDetail(signal.Peek(state.usage), now)
	for _, want := range []string{Tf(" (%d%% left)", 72), Tf(" (%d%% left)", 94), Tf("Estimated cost $%.2f", 0.42)} {
		if !strings.Contains(detail, want) {
			t.Errorf("agy usage detail %q missing %q", detail, want)
		}
	}
}

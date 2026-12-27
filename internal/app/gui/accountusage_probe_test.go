package gui

import (
	"fmt"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// semNode is the node p shows named name, if any.
func semNode(p *ggui.Probe, name string) (ggui.SemNode, bool) {
	for _, n := range p.Semantics().All() {
		if n.Name == name {
			return n, true
		}
	}
	return ggui.SemNode{}, false
}

// TestAccountAnalyticsFollowsChatsRefreshAndScrolls fills the Analytics
// tab with ten projects in a short window: the dialog scrolls to the last,
// a chat's read shows in it at once, and Refresh updates a session whose
// chat is open as well as the others.
func TestAccountAnalyticsFollowsChatsRefreshAndScrolls(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	fd := startFakeRaceDaemon(t)
	m := newModel(&config.Config{NodeID: "local"}, "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local"}})
	m.link.setDaemon(fd.sock)
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })
	var sessions []*protocol.SessionInfo
	for i := range 10 {
		id := fmt.Sprintf("s%d", i)
		sessions = append(sessions, &protocol.SessionInfo{Id: id, NodeId: "local", Agent: "claude", Project: fmt.Sprintf("/work/proj-%d", i), State: protocol.StateRunning, Caps: protocol.CapChat})
		fd.usage[id] = &protocol.Usage{Input: int64(10-i) * 1000, CostUsd: float64(10 - i)}
	}
	signal.Set(m.sessions.Sessions, sessions)
	signal.Set(m.AccountUsage.Data, &protocol.AccountUsage{})

	p := ggui.ProbeBuilder(func() ggui.Widget { return accountUsageDialog(m) }, ggui.Sz(640, 480))
	defer p.Close()
	m.post = p.Post
	p.Frame()
	signal.Set(m.AccountUsage.Open, true)
	p.Frame()
	p.Tap("Project & session usage")
	waitTotal := func(what, want string) {
		t.Helper()
		if !p.WaitFor(func() bool { _, ok := semNode(p, want); return ok }, 5*time.Second) {
			t.Fatalf("timed out waiting for %s (%q)", what, want)
		}
	}
	refresh := func() {
		var btn ggui.Found
		if !p.WaitFor(func() bool {
			var ok bool
			btn, ok = p.FindRole(ggui.RoleButton, "Refresh")
			return ok
		}, 5*time.Second) {
			t.Fatalf("no Refresh button:\n%s", p.Semantics().String())
		}
		p.Click(btn.Rect.Center())
	}
	refresh()
	waitTotal("the refreshed totals", "Loaded sessions by project: 55k in · 0 out · $55.00")

	// The cheapest project is last, below the window, until scrolled to.
	last, ok := semNode(p, "proj-9")
	if !ok || !last.Rect.Empty() {
		t.Fatalf("proj-9 = %+v %v, want it laid out below the window", last.Rect, ok)
	}
	for range 10 {
		p.Scroll(ggui.Pt(320, 300), ggui.Pt(0, -120))
	}
	if last, _ = semNode(p, "proj-9"); last.Rect.Empty() {
		t.Fatalf("scrolling did not bring proj-9 into view:\n%s", p.Semantics().String())
	}

	// A chat's read shows at once.
	fd.mu.Lock()
	fd.usage["s9"] = &protocol.Usage{Input: 50000, CostUsd: 20}
	fd.mu.Unlock()
	m.loadChat("s9", m.chatState("s9"))
	waitTotal("the chat's usage", "Loaded sessions by project: 104k in · 0 out · $74.00")

	// Refresh reads the session with an open chat too.
	fd.mu.Lock()
	fd.usage["s9"] = &protocol.Usage{Input: 60000, CostUsd: 30}
	fd.mu.Unlock()
	for range 10 {
		p.Scroll(ggui.Pt(320, 300), ggui.Pt(0, 120))
	}
	refresh()
	waitTotal("the refresh of an open chat", "Loaded sessions by project: 114k in · 0 out · $84.00")
}

func TestUsageRefreshEndsWithoutAWindow(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s1", Agent: "claude", Caps: protocol.CapChat}, {Id: "s2", Agent: "codex", Caps: protocol.CapChat}})
	m.refreshSessionUsages()
	if r := signal.Peek(m.AccountUsage.Sessions); r.running() || r.Total != 2 {
		t.Fatalf("refresh = %+v, want two sessions and done", r)
	}
	if m.sessions.usages["s1"].loading {
		t.Fatal("a usage read left loading with nothing asked")
	}
}

func TestSetDefaultAgentGoesAheadOfTheLastOne(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.sessions.lastAgent = "codex"
	if got := m.defaultSessionAgent(""); got != "codex" {
		t.Fatalf("before: %q", got)
	}
	m.setDefaultAgent("agy")
	if got := m.defaultSessionAgent(""); got != "agy" {
		t.Fatalf("a new session starts with %q, want the new default agy", got)
	}
}

func TestAccountUsageAutoRefreshToggle(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	fd := startFakeRaceDaemon(t)
	fd.accountUsage = &protocol.AccountUsage{
		Accounts: []*protocol.AgentAccountUsage{
			{
				Agent:     "claude",
				Status:    "available",
				Plan:      "Max",
				FetchedAt: time.Now().Unix(),
				Limits:    []*protocol.AccountLimit{{Id: "five_hour", Label: "5h", Used: 42}},
			},
		},
	}

	m := newModel(&config.Config{NodeID: "local"}, "")
	if signal.Peek(m.Prefs).AccountUsageAutoRefresh {
		t.Fatal("default AccountUsageAutoRefresh should be false")
	}
	m.AccountUsage.refreshInterval = 35 * time.Millisecond
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local"}})
	m.link.setDaemon(fd.sock)
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })

	p := ggui.ProbeBuilder(func() ggui.Widget { return accountUsageDialog(m) }, ggui.Sz(640, 480))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	readCount := func() int {
		fd.mu.Lock()
		defer fd.mu.Unlock()
		return len(fd.accountReads)
	}

	// Opening the dialog while auto-refresh is off only reads locally cached
	// / active-session quotas (CachedOnly=true, Refresh=false) and waking from
	// sleep must not trigger upstream fetches.
	m.openAccountUsage()
	if !p.WaitFor(func() bool {
		_, ok := semNode(p, "42%")
		return ok && readCount() >= 1
	}, 3*time.Second) {
		t.Fatalf("cached ReadAccountUsage did not populate quota (reads=%d):\n%s", readCount(), p.Semantics().String())
	}
	fd.mu.Lock()
	for i, req := range fd.accountReads {
		if !req.GetCachedOnly() || req.GetRefresh() {
			t.Fatalf("initial read[%d] = (refresh=%v, cachedOnly=%v), want (false, true)", i, req.GetRefresh(), req.GetCachedOnly())
		}
	}
	cachedReads := len(fd.accountReads)
	fd.mu.Unlock()
	m.handlePowerEvent(ggui.PowerEvent{Kind: ggui.PowerResume})
	time.Sleep(100 * time.Millisecond)
	p.Frame()
	if got := readCount(); got != cachedReads {
		t.Fatalf("ReadAccountUsage calls after PowerResume with auto-refresh disabled = %d, want %d", got, cachedReads)
	}

	// Manual Refresh still fetches upstream even when auto-refresh is disabled.
	btn, ok := p.FindRole(ggui.RoleButton, "Refresh")
	if !ok {
		t.Fatalf("no Refresh button:\n%s", p.Semantics().String())
	}
	p.Click(btn.Rect.Center())
	if !p.WaitFor(func() bool {
		return readCount() == cachedReads+1
	}, 3*time.Second) {
		t.Fatalf("manual Refresh did not send ReadAccountUsage (reads=%d):\n%s", readCount(), p.Semantics().String())
	}
	fd.mu.Lock()
	last := fd.accountReads[len(fd.accountReads)-1]
	if !last.GetRefresh() || last.GetCachedOnly() {
		t.Fatalf("manual Refresh sent (refresh=%v, cachedOnly=%v), want (true, false)", last.GetRefresh(), last.GetCachedOnly())
	}
	fd.mu.Unlock()

	// Still no periodic polling while auto-refresh remains off.
	time.Sleep(100 * time.Millisecond)
	p.Frame()
	if got := readCount(); got != cachedReads+1 {
		t.Fatalf("unexpected background ReadAccountUsage while disabled: got %d, want %d", got, cachedReads+1)
	}

	// Enabling Auto-refresh in the dialog starts periodic Refresh=true polling.
	sw, ok := p.FindRole(ggui.RoleSwitch, "Auto-refresh")
	if !ok {
		t.Fatalf("no Auto-refresh switch:\n%s", p.Semantics().String())
	}
	p.Click(sw.Rect.Center())
	if !signal.Peek(m.Prefs).AccountUsageAutoRefresh {
		t.Fatal("clicking Auto-refresh switch did not enable AccountUsageAutoRefresh")
	}
	if !p.WaitFor(func() bool { return readCount() >= cachedReads+3 }, 3*time.Second) {
		t.Fatalf("enabling Auto-refresh did not resume periodic polling (reads=%d)", readCount())
	}

	// Disabling Auto-refresh again stops periodic polling immediately.
	sw, ok = p.FindRole(ggui.RoleSwitch, "Auto-refresh")
	if !ok {
		t.Fatal("Auto-refresh switch missing before disabling")
	}
	p.Click(sw.Rect.Center())
	if signal.Peek(m.Prefs).AccountUsageAutoRefresh {
		t.Fatal("clicking Auto-refresh switch did not disable AccountUsageAutoRefresh")
	}
	p.Frame()
	stoppedAt := readCount()
	time.Sleep(120 * time.Millisecond)
	p.Frame()
	if got := readCount(); got > stoppedAt+1 {
		t.Fatalf("periodic polling continued after disabling Auto-refresh: stoppedAt=%d, now=%d", stoppedAt, got)
	}
}

func TestUsageAnalyticsTabRendersChartsAndBreakdown(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	fd := startFakeRaceDaemon(t)
	fd.usageAnalytics = &protocol.UsageAnalytics{
		Period:           "daily",
		TotalInput:       1_200_000,
		TotalCachedInput: 800_000,
		TotalOutput:      250_000,
		TotalApiCostUsd:  7.59,
		SessionsScanned:  4,
		Buckets: []*protocol.UsageTimeBucket{
			{
				Key:   "2026-12-10",
				Label: "12/10",
				Providers: []*protocol.UsageProviderTokens{
					{Provider: "claude", Input: 500_000, CachedInput: 300_000, Output: 100_000, ApiCostUsd: 3.09},
				},
			},
			{
				Key:   "2026-12-11",
				Label: "12/11",
				Providers: []*protocol.UsageProviderTokens{
					{Provider: "claude", Input: 400_000, CachedInput: 300_000, Output: 100_000, ApiCostUsd: 2.79},
					{Provider: "codex", Input: 300_000, CachedInput: 200_000, Output: 50_000, ApiCostUsd: 1.71},
				},
			},
		},
		Models: []*protocol.UsageModelShare{
			{Provider: "claude", Model: "claude-sonnet-4-6", Input: 900_000, CachedInput: 600_000, Output: 200_000, ApiCostUsd: 5.88, SharePct: 75.6},
			{Provider: "codex", Model: "gpt-5.3-codex", Input: 300_000, CachedInput: 200_000, Output: 50_000, ApiCostUsd: 1.71, SharePct: 24.4},
			{Provider: "claude", Model: "claude-unpriced", Input: 10},
		},
	}

	m := newModel(&config.Config{NodeID: "local"}, "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Name: "local"}})
	m.link.setDaemon(fd.sock)
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })

	p := ggui.ProbeBuilder(func() ggui.Widget { return accountUsageDialog(m) }, ggui.Sz(720, 640))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	m.openAccountUsage()
	p.Frame()

	tabBtn, ok := p.FindRole(ggui.RoleButton, "Project & session usage")
	if !ok {
		t.Fatalf("no analytics tab button:\n%s", p.Semantics().String())
	}
	p.Click(tabBtn.Rect.Center())

	if !p.WaitFor(func() bool {
		_, hasModel := semNode(p, "claude-sonnet-4-6")
		_, hasCost := semNode(p, "$7.59")
		return hasModel && hasCost
	}, 3*time.Second) {
		t.Fatalf("analytics tab did not render model & cost:\n%s", p.Semantics().String())
	}
	// A model no price is known for shows none, not that it was free.
	if _, ok := semNode(p, "-"); !ok {
		t.Fatalf("no mark for a model without a price:\n%s", p.Semantics().String())
	}
	if _, ok := semNode(p, "$0.00"); ok {
		t.Fatal("a model without a price shown as free")
	}

	// Switch period to Weekly and verify ReadUsageAnalytics is requested with period="weekly".
	weeklyBtn, ok := p.FindRole(ggui.RoleButton, "Weekly")
	if !ok {
		t.Fatalf("no Weekly button:\n%s", p.Semantics().String())
	}
	p.Click(weeklyBtn.Rect.Center())
	if !p.WaitFor(func() bool {
		fd.mu.Lock()
		defer fd.mu.Unlock()
		for _, r := range fd.analyticsReads {
			if r.GetPeriod() == "weekly" {
				return true
			}
		}
		return false
	}, 3*time.Second) {
		t.Fatalf("clicking Weekly did not request period=weekly")
	}
}

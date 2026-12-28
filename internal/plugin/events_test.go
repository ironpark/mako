package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// fakeLogs is a session's log as the daemon reads it for a page: windows
// by the offset read up to.
type fakeLogs struct {
	mu      sync.Mutex
	windows map[int64]*protocol.Chat // by end
	latest  int64
	reads   int
}

func (f *fakeLogs) read(_ context.Context, id string, before int64) (*protocol.Chat, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if id != "s1" {
		return nil, 0, fmt.Errorf("no session %s", id)
	}
	if before == 0 {
		before = f.latest
	}
	c, ok := f.windows[before]
	if !ok {
		return nil, 0, fmt.Errorf("no window ending at %d", before)
	}
	return c, before, nil
}

func messages(from, n int, text func(i int) string) []*protocol.ChatMessage {
	out := make([]*protocol.ChatMessage, n)
	for i := range n {
		out[i] = &protocol.ChatMessage{Role: "assistant", Text: text(from + i)}
	}
	return out
}

var oneSession = []*protocol.SessionInfo{{Id: "s1", Name: "one", Agent: "claude", State: protocol.StateRunning, Status: "idle", NodeId: "n"}}

// pager reads every page of s1's transcript, and shows what it read.
const pager = `
	let before = "", all = [], cursors = [], trunc = false;
	for (let i = 0; i < 10; i++) {
		const page = await mako.sessions.readTranscript({ sessionId: "s1", before, limit: LIMIT });
		all = page.messages.map((m) => m.text.length > 20 ? "long" + m.text.length : m.text).concat(all);
		trunc = trunc || page.truncated;
		cursors.push(page.before);
		before = page.before;
		if (!before) break;
	}
	s.msg = "read " + all.join(",") + " cursors " + cursors.join("|") + " truncated " + trunc;`

func TestPluginReadsATranscriptPageByPage(t *testing.T) {
	t.Parallel()
	logs := &fakeLogs{latest: 1000, windows: map[int64]*protocol.Chat{
		1000: {Supported: true, Start: 500, Messages: messages(10, 45, func(i int) string { return fmt.Sprint(i) })},
		500:  {Supported: true, Start: 0, Messages: messages(0, 10, func(i int) string { return fmt.Sprint(i) })},
	}}
	r := startRig(t, Config{Limits: testLimits, Sessions: func() []*protocol.SessionInfo { return oneSession }, Transcript: logs.read})
	r.write("pager", map[string]string{ManifestName: manifest("pager", []string{"sessions:read"}, ""),
		"main.js": block(strings.Replace(pager, "LIMIT", "20", 1), `ui.text(s.msg)`)})
	r.state("pager", protocol.PluginWaiting)
	r.grant("pager")
	want := make([]string, 55)
	for i := range want {
		want[i] = fmt.Sprint(i)
	}
	tree := r.watch("plugin:pager/ui").until("every page", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(n, "read ") || hasText(n, "error")
	})
	got := texts(tree)[0]
	if wantText := "read " + strings.Join(want, ",") + " cursors 1000.20|1000.40|500.0| truncated false"; got != wantText {
		t.Fatalf("got  %s\nwant %s", got, wantText)
	}
}

func TestATranscriptPageIsBounded(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("é", 6000) // 12 000 bytes, cut at 8 KiB on a rune
	logs := &fakeLogs{latest: 9, windows: map[int64]*protocol.Chat{
		9: {Supported: true, Messages: messages(0, 60, func(int) string { return big })},
	}}
	r := startRig(t, Config{Limits: testLimits, Sessions: func() []*protocol.SessionInfo { return oneSession }, Transcript: logs.read})
	r.write("pager", map[string]string{ManifestName: manifest("pager", []string{"sessions:read"}, ""),
		"main.js": block(`const page = await mako.sessions.readTranscript({ sessionId: "s1", limit: 500 });
			s.msg = "n " + page.messages.length + " len " + page.messages[0].text.length + " before " + page.before + " truncated " + page.truncated;`, `ui.text(s.msg)`)})
	r.state("pager", protocol.PluginWaiting)
	r.grant("pager")
	// 50 asked at most; 8 KiB of é is 4 096 of them; 256 KiB holds 31.
	r.watch("plugin:pager/ui").until("a bounded page", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(n, "n 31 len 4096 before 9.31 truncated true")
	})
}

func TestTranscriptReadsOutOfBoundsAreRefused(t *testing.T) {
	t.Parallel()
	logs := &fakeLogs{latest: 9, windows: map[int64]*protocol.Chat{9: {Supported: true, Messages: messages(0, 3, func(i int) string { return fmt.Sprint(i) })}}}
	r := startRig(t, Config{Limits: testLimits, Sessions: func() []*protocol.SessionInfo { return oneSession }, Transcript: logs.read})
	cases := map[string]struct{ load, want string }{
		"elsewhere": {`await mako.sessions.readTranscript({ sessionId: "remote" })`, "no session"},
		"cursor":    {`await mako.sessions.readTranscript({ sessionId: "s1", before: "../../etc" })`, "before is a cursor"},
		"negative":  {`await mako.sessions.readTranscript({ sessionId: "s1", before: "-5.0" })`, "before is a cursor"},
		"skip":      {`await mako.sessions.readTranscript({ sessionId: "s1", before: "9.99999" })`, "before is a cursor"},
		"flood":     {`for (let i = 0; i < 40; i++) await mako.sessions.readTranscript({ sessionId: "s1" })`, "times a minute"},
		"event":     {`await mako.events.enable("everything")`, "unknown event subscription"},
	}
	for id, c := range cases {
		r.write(id, map[string]string{ManifestName: manifest(id, []string{"sessions:read"}, ""), "main.js": block(c.load+`; s.msg = "got through"`, `ui.text(s.msg)`)})
		r.state(id, protocol.PluginWaiting)
		r.grant(id)
		tree := r.watch("plugin:"+id+"/ui").until(c.want, func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, "error:") })
		if !hasText(tree, c.want) {
			t.Errorf("%s: %v", id, texts(tree))
		}
	}
	healthy(t, r)
}

// listener is a plugin whose command subscribes to kinds, and whose
// handlers keep what they were told in its store, under "seen".
func listener(id string, kinds string) map[string]string {
	return map[string]string{
		ManifestName: manifest(id, []string{"sessions:read", "storage"}, "\n[[contributes.events]]\nid=\"feed\"\noptional=true\nwake=true\ntopics="+kinds+"\n"),
		"main.js": `let mako;
async function note(line) {
  const kept = await mako.storage.getItem({ key: "seen" });
  await mako.storage.setItem({ key: "seen", value: (kept.found ? kept.value + ";" : "") + line });
}
export default {
  activate(m) {
    mako = m;
    m.blocks.register("ui", { state: {}, render: (s, ui) => ui.text("x") });
    m.commands.register("go", () => mako.events.enable("feed"));
    m.events.on("session.*", e => {
      switch (e.topic) {
        case "session.started": return note("started " + e.session);
        case "session.ended": return note("ended " + e.session);
        case "session.slept": return note("slept " + e.session);
        case "session.status": return note("status " + e.session + " " + e.payload.previousStatus + ">" + e.payload.status);
        case "session.message": return note("message " + e.payload.fromSessionId + ">" + e.payload.toSessionId + " " + e.payload.text);
      }
    });
  },
};`,
	}
}

// seen is what the plugin's handlers kept, read from its store's file.
func (r *rig) seen(id string) string {
	b, err := os.ReadFile(filepath.Join(r.data, id, "storage.json"))
	if err != nil {
		return ""
	}
	var kv map[string]string
	_ = json.Unmarshal(b, &kv)
	return kv["seen"]
}

func (r *rig) waitSeen(id, want string) {
	r.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if r.seen(id) == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.t.Fatalf("%s saw %q, want %q", id, r.seen(id), want)
}

// waitSeenEnd waits for what the plugin kept to end with want.
func (r *rig) waitSeenEnd(id, want string) {
	r.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if strings.HasSuffix(r.seen(id), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.t.Fatalf("%s saw %q, want it to end with %q", id, r.seen(id), want)
}

type sessionList struct {
	mu   sync.Mutex
	list []*protocol.SessionInfo
}

func (l *sessionList) get() []*protocol.SessionInfo {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.list
}

func sess(id, state, status string) *protocol.SessionInfo {
	return &protocol.SessionInfo{Id: id, State: state, Status: status, NodeId: "n"}
}

func TestEventsReachThePluginsSubscribed(t *testing.T) {
	t.Parallel()
	lim := testLimits
	lim.Idle = 100 * time.Millisecond
	sessions := &sessionList{}
	r := startRig(t, Config{Limits: lim, Sessions: sessions.get})
	r.write("all", listener("all", `["session.started", "session.ended", "session.slept", "session.status", "session.message"]`))
	r.write("some", listener("some", `["session.status"]`))
	r.write("never", listener("never", `["session.status"]`)) // never subscribes: its command is not run
	for _, id := range []string{"all", "some", "never"} {
		r.state(id, protocol.PluginWaiting)
		r.grant(id)
	}
	if r.m.TopicWanted(TopicSessionStatus) {
		t.Fatal("events are wanted before any plugin subscribed")
	}
	for _, id := range []string{"all", "some"} {
		if _, err := r.act(&protocol.PluginAction{PluginId: id, Op: protocol.PluginRun, Command: "go"}); err != nil {
			t.Fatal(err)
		}
	}
	if !r.m.TopicWanted(TopicSessionStatus) {
		t.Fatal("events are not wanted once plugins subscribed")
	}
	// The plugins go to sleep; an event starts them again.
	r.state("all", protocol.PluginReady)
	r.state("some", protocol.PluginReady)
	emit := func(topic, id, status, prev string) {
		r.m.OnSessionLifecycle(SessionLifecycleEvent{Topic: topic, Session: sess(id, protocol.StateRunning, status), PreviousStatus: prev})
	}
	emit(TopicSessionStatus, "a", "working", "idle")
	emit(TopicSessionStarted, "b", "idle", "")
	r.waitSeen("all", "status a idle>working;started b")
	r.waitSeen("some", "status a idle>working")
	emit(TopicSessionSlept, "a", "idle", "")
	emit(TopicSessionStatus, "a", "idle", "working")
	emit(TopicSessionEnded, "b", "idle", "")
	r.waitSeen("all", "status a idle>working;started b;slept a;status a working>idle;ended b")
	r.m.AgentMessage(7, "a", "c", "hello", false)
	r.waitSeen("all", "status a idle>working;started b;slept a;status a working>idle;ended b;message a>c hello")
	r.waitSeen("some", "status a idle>working;status a working>idle")
	if r.seen("never") != "" {
		t.Fatalf("a plugin not subscribed was told %q", r.seen("never"))
	}
	// What a plugin subscribed to outlives its runtime, as it slept above,
	// and the daemon: it is kept in its data folder.
	if !strings.Contains(readFile(t, filepath.Join(r.data, "some", "event-subscriptions.json")), "feed") {
		t.Fatal("the subscription was not kept")
	}
}

func TestEventsAreBoundedAndGated(t *testing.T) {
	t.Parallel()
	sessions := &sessionList{}
	r := startRig(t, Config{Limits: testLimits, Sessions: sessions.get})
	r.write("flood", listener("flood", `["session.status"]`))
	r.write("off", listener("off", `["session.status"]`))
	for _, id := range []string{"flood", "off"} {
		r.state(id, protocol.PluginWaiting)
		r.grant(id)
		if _, err := r.act(&protocol.PluginAction{PluginId: id, Op: protocol.PluginRun, Command: "go"}); err != nil {
			t.Fatal(err)
		}
	}
	// A disabled plugin is told nothing, and not started for it; nor is
	// one whose permissions were revoked.
	if _, err := r.act(&protocol.PluginAction{PluginId: "off", Op: protocol.PluginDisable}); err != nil {
		t.Fatal(err)
	}
	r.state("off", protocol.PluginDisabled)
	for range 100 {
		r.m.OnSessionLifecycle(SessionLifecycleEvent{Topic: TopicSessionStatus, Session: sess("a", protocol.StateRunning, "idle"), PreviousStatus: "working"})
	}
	r.waitSeenEnd("flood", "working>idle")
	if r.seen("off") != "" || r.runtimeUp("off") {
		t.Fatalf("a disabled plugin was told %q", r.seen("off"))
	}
	if _, err := r.act(&protocol.PluginAction{PluginId: "flood", Op: protocol.PluginDeny}); err != nil {
		t.Fatal(err)
	}
	r.state("flood", protocol.PluginDenied)
	before := r.seen("flood")
	r.m.OnSessionLifecycle(SessionLifecycleEvent{Topic: TopicSessionStatus, Session: sess("a", protocol.StateRunning, "idle")})
	r.m.AgentMessage(1, "x", "a", "hi", false)
	healthy(t, r)
	if r.seen("flood") != before || r.runtimeUp("flood") {
		t.Fatal("a refused plugin was told an event")
	}
}

func TestHasGrantZeroAllocAndEquivalence(t *testing.T) {
	r := newRig(t, testLimits, nil)
	r.write("permchk", map[string]string{
		ManifestName: manifest("permchk", []string{"storage", "net:api.example.com"}, ""),
		"main.js":    block(``, `ui.text("ok")`),
	})
	r.state("permchk", protocol.PluginWaiting)
	r.grant("permchk")

	p, ok := r.m.plugin("permchk")
	if !ok {
		t.Fatal("plugin permchk missing")
	}
	v := p.current()
	g := grantsOf(v.man, p.m.grant.get(p.id).Granted)

	permsToCheck := []string{
		hostapi.PermNone,
		hostapi.PermStorage,
		hostapi.PermNet,
		hostapi.PermNet + ":api.example.com",
		hostapi.PermNet + ":evil.example.com",
		hostapi.PermSessionsRead,
		hostapi.PermDbSync,
	}
	for _, perm := range permsToCheck {
		if got, want := p.hasGrant(perm), g.Has(perm); got != want {
			t.Fatalf("hasGrant(%q) = %v, grantsOf.Has = %v", perm, got, want)
		}
	}

	allocs := testing.AllocsPerRun(100, func() {
		if !p.hasGrant(hostapi.PermSessionsRead) {
			_ = p.hasGrant(hostapi.PermNet)
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs for hasGrant, got %v", allocs)
	}
}

func TestSubscriptionChoiceSurvivesRestartAndPrunes(t *testing.T) {
	t.Parallel()
	r := newRig(t, testLimits, nil)
	raw := manifest("choice", []string{"sessions:read"}, `
[[contributes.events]]
id="status"
topics=["session.status"]
optional=true
filter.sessions=["one","two"]
`)
	m, err := ParseManifest([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	p := newPlugin(r.m, "choice")
	if err := p.configureSubscriptions(m); err != nil {
		t.Fatal(err)
	}
	if p.busWanted("session.status") {
		t.Fatal("optional route active before enabling")
	}
	if _, err := p.setSubscription("status", true, &hostapi.EventFilter{Sessions: []string{"other"}}); err == nil {
		t.Fatal("broadened subscription")
	}
	if _, err := p.setSubscription("status", true, &hostapi.EventFilter{Sessions: []string{"two"}}); err != nil {
		t.Fatal(err)
	}
	restarted := newPlugin(r.m, "choice")
	if err := restarted.configureSubscriptions(m); err != nil {
		t.Fatal(err)
	}
	list, err := (&host{restarted}).EventsListSubscriptions(t.Context(), &hostapi.ListSubscriptionsRequest{})
	if err != nil || len(list.Subscriptions) != 1 || !list.Subscriptions[0].Enabled || strings.Join(list.Subscriptions[0].Filter.Sessions, ",") != "two" {
		t.Fatalf("restored choices: %v, %v", list, err)
	}
	if err := restarted.configureSubscriptions(&Manifest{}); err != nil {
		t.Fatal(err)
	}
	if restarted.busWanted("session.status") {
		t.Fatal("removed route still active")
	}
	if err := p.configureSubscriptions(m); err != nil {
		t.Fatal(err)
	}
	if p.busWanted("session.status") {
		t.Fatal("removed optional declaration retained its saved choice")
	}
}

func TestGestureContextCannotBorrowNextInvocation(t *testing.T) {
	t.Parallel()
	r := startRig(t, Config{Limits: testLimits,
		Projects: func() []ProjectRoots { return []ProjectRoots{{ID: "p", Roots: []string{"/repo"}}} },
		Asks:     &fakeAsks{choices: []AgentChoice{{Agent: "a", Askable: true}}},
	})
	r.write("tokens", map[string]string{ManifestName: manifest("tokens", []string{"agents:ask"}, ""), "main.js": `export default {
	  activate(m) {
	    let saved;
	    m.commands.register("go", async ctx => {
	      if (saved) {
	        for (const call of [
	          () => saved.window.openUrl({url:"https://stale.example"}),
	          () => saved.window.toast({message:"stale toast"}),
	          () => saved.agents.ask({agent:"a",project:"p",prompt:"stale job"}),
	        ]) {
	          try { await call(); throw new Error("stale call admitted"); }
	          catch(e) { if (!(e instanceof m.Error) || e.code !== "canceled") throw e; }
	        }
	        console.warn("expired invocation");
	      }
	      saved=ctx;
	      await ctx.window.openUrl({url:"https://current.example"});
	    });
	  }
	}`})
	r.state("tokens", protocol.PluginWaiting)
	r.grant("tokens")
	for range 2 {
		done, err := r.act(&protocol.PluginAction{PluginId: "tokens", Op: protocol.PluginRun, Command: "go"})
		if err != nil || done.GetOpenUrl() != "https://current.example" || done.GetToast() != "" {
			t.Fatalf("gesture response: %v, %v", done, err)
		}
	}
	p, _ := r.m.plugin("tokens")
	if p.asks.get() != nil {
		t.Fatal("stale context admitted an ask under the second invocation")
	}
	info := r.state("tokens", protocol.PluginRunning)
	if len(info.Logs) != 1 || info.Logs[0].Message != "expired invocation" {
		t.Fatalf("expected the buffered diagnostic: %v", info.Logs)
	}
}

func TestBlockEventsReconcileAfterEveryRender(t *testing.T) {
	t.Parallel()
	r := newRig(t, testLimits, nil)
	r.write("routes", map[string]string{ManifestName: manifest("routes", nil, ""), "main.js": `export default {
	 activate(m) {
	   m.blocks.register("ui",{
	     state:{loads:0,events:0,enabled:true},
	     subscribes(s){return s.enabled ? [{topic:"settings.changed"}] : [];},
	     load(s){s.loads++;},
	     render(s,ui){return ui.text(s.loads+"/"+s.events);},
	     onEvent(s,ctx) {if (++s.events===2){s.enabled=false;ctx.reload();}}
	   });
	 }
	}`})
	w := r.watch("plugin:routes/ui")
	until := func(want string) {
		w.until(want, func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, want) })
	}
	until("1/0")
	p, _ := r.m.plugin("routes")
	p.settingChanged("", "first")
	until("1/1")
	p.settingChanged("", "second")
	until("2/2")
	if p.busWanted("settings.changed") {
		t.Fatal("render retained a removed subscription")
	}
}

func TestLegacyManifestDiagnosticPrecedesGuestLoading(t *testing.T) {
	t.Parallel()
	r := newRig(t, testLimits, nil)
	r.write("legacy", map[string]string{ManifestName: "api = 1\nobsolete_setting = true", "main.js": "throw new Error('evaluated guest')"})
	info := r.info("legacy", func(p *protocol.PluginInfo) bool { return strings.Contains(p.Error, "legacy plugin API") })
	var legacy *LegacyAPIError
	if info.State != protocol.PluginFailed || !errors.As(r.m.LoadErr("legacy"), &legacy) || legacy.Got != 1 || legacy.Want != 2 {
		t.Fatalf("unexpected status: %v, %v", info, r.m.LoadErr("legacy"))
	}
}

func TestProjectBlockReceivesSessionEvents(t *testing.T) {
	t.Parallel()
	r := startRig(t, Config{
		Limits: testLimits,
		Sessions: func() []*protocol.SessionInfo {
			return []*protocol.SessionInfo{{Id: "one", Project: "/worktrees/feature"}}
		},
		ResolveScope: func(key string) ScopeContext {
			switch key {
			case "session:one", protocol.FolderScope("", "/worktrees/removed"):
				return ScopeContext{ProjectID: "alpha"}
			default:
				return ScopeContext{}
			}
		},
	})
	man := strings.Replace(manifest("board", []string{"sessions:read"}, ""), `title = "Test"`, "title = \"Board\"\nscope = \"project\"", 1)
	r.write("board", map[string]string{ManifestName: man, "main.js": `export default {
	  activate(m) {
	    m.blocks.register("ui", {state:{seen:[]}, subscribes:[{topic:"session.*"}],
	      onEvent(s,ctx,e){s.seen.push(e.session + "/" + e.topic);},
	      render(s,ui){return ui.text("seen " + s.seen.join(","));}
	    });
	  }
	}`})
	r.state("board", protocol.PluginWaiting)
	r.grant("board")
	w := r.watchScoped("plugin:board/ui", "project:alpha")
	w.until("board mounted", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, "seen ") })
	for _, s := range []*protocol.SessionInfo{{Id: "other", Project: "/other"}, {Id: "one", Project: "/worktrees/feature"}, {Id: "removed", Project: "/worktrees/removed"}} {
		r.m.OnSessionLifecycle(SessionLifecycleEvent{Topic: TopicSessionStarted, Session: s})
	}
	r.m.AgentMessage(1, "sender", "one", "message", false)
	w.until("only this project's sessions", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(n, "seen one/session.started,removed/session.started,one/session.message")
	})
}

func TestGuestEffectsLimits(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	key, _, _ := p.subscribe("panel", "", "", View{})
	for _, tc := range []struct {
		name, item string
		limit      int
	}{
		{"logs", `{"level":"info","message":"log"}`, 64},
		{"subscribes", `{"topic":"settings.changed"}`, 32},
		{"reloads", `{"blockId":"panel"}`, 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envelope := func(n int) string {
				return fmt.Sprintf("{%q:[%s]}", tc.name, strings.TrimSuffix(strings.Repeat(tc.item+",", n), ","))
			}
			_, err := p.applyEffects(t.Context(), key, envelope(tc.limit+1))
			requireHostCode(t, err, ErrQuotaExceeded)
			if (tc.name == "logs" && len(p.logs) > 0) || (tc.name == "subscribes" && p.busWanted("settings.changed")) || len(p.pendingReloads) > 0 {
				t.Fatal("over-limit envelope applied partial effects")
			}
			if _, err := p.applyEffects(t.Context(), key, envelope(tc.limit)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSubscriptionLimitsAndGlobs(t *testing.T) {
	t.Parallel()
	var events strings.Builder
	for i := range 33 {
		fmt.Fprintf(&events, "\n[[contributes.events]]\nid=\"e%d\"\ntopics=[\"settings.changed\"]\n", i)
		_, err := ParseManifest([]byte(manifest("limit", nil, events.String())))
		if (err != nil) != (i == 32) {
			t.Fatalf("%d declarations: %v", i+1, err)
		}
	}
	p := mailboxPlugin(t)
	key, _, _ := p.subscribe("panel", "", "", View{})
	err := p.reconcileBlockSubscriptions(t.Context(), p.inst[key], []*hostapi.BlockSubscription{{Topic: "settings.changed", Filter: &hostapi.EventFilter{PathGlobs: []string{"["}}}})
	requireHostCode(t, err, ErrInvalidArgument)
	if p.busWanted("settings.changed") {
		t.Fatal("installed a route with a malformed glob")
	}
}

func TestSessionBlockScopeMatching(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	p.m.cfg.NodeID = "here"
	p.m.cfg.Projects = func() []ProjectRoots { return []ProjectRoots{{ID: "project-id", Roots: []string{"/checkout"}}} }
	ev := p.m.lifecycleBusEvent(SessionLifecycleEvent{Topic: TopicSessionStatus, Session: &protocol.SessionInfo{Id: "s", Project: "/checkout", NodeId: "here"}})
	if ev.Project != "/checkout" {
		t.Fatalf("public project filter changed to %q", ev.Project)
	}
	for _, tc := range []struct {
		scope  string
		filter []string
		want   bool
	}{
		{"session:s", nil, true}, {"session:other", nil, false},
		{"project:project-id", nil, true}, {"project:other", nil, false},
		{protocol.FolderScope("", "/checkout"), nil, true}, {protocol.FolderScope("here", "/checkout"), nil, true},
		{protocol.FolderScope("peer", "/checkout"), nil, false},
		{"project:project-id", []string{"session:other"}, false},
		{"project:other", []string{"session:s"}, true},
	} {
		sub := busSubscription{Topics: []string{TopicSessionStatus}, Filter: BusFilter{Scopes: tc.filter}, block: &blockRoute{instance: &instance{scopeKey: tc.scope}}}
		if got := sub.matches(ev); got != tc.want {
			t.Errorf("scope %q, filter %v: got %v", tc.scope, tc.filter, got)
		}
	}
}

func TestMetaPromptEventsEndToEnd(t *testing.T) {
	t.Parallel()
	r := startRig(t, Config{
		Limits: testLimits,
		NodeID: "local-node",
		Projects: func() []ProjectRoots {
			return []ProjectRoots{{ID: "p1", Name: "Alpha", Roots: []string{"/alpha"}}}
		},
	})
	r.write("meta-watcher", map[string]string{
		ManifestName: manifest("meta-watcher", []string{"storage"}, `
[[contributes.events]]
id = "meta"
wake = true
topics = ["meta.*"]
`),
		"main.js": `let mako;
async function note(line) {
  const kept = await mako.storage.getItem({ key: "seen" });
  await mako.storage.setItem({ key: "seen", value: (kept.found ? kept.value + ";" : "") + line });
}
export default {
  activate(m) {
    mako = m;
    m.blocks.register("ui", { state: {}, render: (s, ui) => ui.text("ok") });
    m.events.on("meta.completed", e => note("ok:" + e.payload.name + ":" + e.payload.scope + ":" + e.payload.mode + ":" + e.payload.durationMs + ":" + e.payload.spawnedCount + ":" + e.scope));
    m.events.on("meta.failed", e => note("err:" + e.payload.name + ":" + e.payload.scope + ":" + e.payload.error + ":" + e.scope));
  },
};`,
	})
	r.state("meta-watcher", protocol.PluginWaiting)
	r.grant("meta-watcher")

	r.m.PublishMetaPromptCompleted("local-node", "s1", "/alpha", "review", "project", "workflow", 42, 3)
	r.m.PublishMetaPromptFailed("local-node", "", "/alpha", "bad", "user", "syntax boom")

	want := "ok:review:project:workflow:42:3:session:s1;err:bad:user:syntax boom:project:p1"
	p, _ := r.m.plugin("meta-watcher")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		v, _, _ := p.stores.kv.getScoped("", "seen")
		if v == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	v, _, _ := p.stores.kv.getScoped("", "seen")
	t.Fatalf("seen = %q, want %q", v, want)
}

package plugin

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
)

// Use a real manager and grants, leaving scheduling under the test's control.
func mailboxPlugin(t *testing.T) *plugin {
	t.Helper()
	m := New(Config{DataDir: t.TempDir()})
	t.Cleanup(m.stop)
	p := newPlugin(m, "listener")
	m.plugins[p.id] = p
	perms := []string{hostapi.PermSessionsRead, hostapi.PermDbSync, hostapi.PermGitRead}
	p.v = &version{man: &Manifest{Permissions: perms}}
	if err := m.grant.update(p.id, func(g *grantEntry) { g.Granted = perms }); err != nil {
		t.Fatal(err)
	}
	p.rt = mailboxRuntime{}
	p.running = true
	return p
}

type mailboxRuntime struct{ call func(string) error }

func (r mailboxRuntime) invoke(_ context.Context, method string, _ ...any) (string, error) {
	if r.call != nil {
		return "", r.call(method)
	}
	return "", nil
}
func (mailboxRuntime) close() {}

func recordBus(out *[]BusEvent) func(BusEvent) error {
	return func(ev BusEvent) error { *out = append(*out, ev); return nil }
}

func sessionUpdate(topic, session string, payload proto.Message) BusEvent {
	return BusEvent{Topic: topic, Node: "local", Session: session, SubscriptionID: "events", Payload: payload}
}

func statusChange(id string, previous, status hostapi.SessionStatus) BusEvent {
	change := &hostapi.SessionStatusChange{PreviousStatus: previous.Enum()}
	setSessionEnum(change, "status", status)
	return sessionUpdate(TopicSessionStatus, id, change)
}

func TestMailboxSealsEntityAtIngress(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	var got []BusEvent
	handle := recordBus(&got)
	idle, working, waiting := sessionStatusV2("idle"), sessionStatusV2("working"), sessionStatusV2("waiting")
	for _, ev := range []BusEvent{
		statusChange("s", idle, working), statusChange("s", working, waiting),
		sessionUpdate(TopicSessionSlept, "s", &hostapi.Session{}),
		statusChange("s", waiting, working), sessionUpdate(TopicSessionEnded, "s", &hostapi.Session{}),
	} {
		if !p.enqueueMailboxEvent(ev, true, handle) {
			t.Fatal("refused", ev.Topic)
		}
	}
	if p.enqueueMailboxEvent(statusChange("s", working, idle), true, handle) {
		t.Fatal("accepted post-terminal update")
	}
	other := statusChange("s", idle, working)
	other.Node = "peer"
	if !p.enqueueMailboxEvent(other, true, handle) {
		t.Fatal("end on local node affected peer")
	}
	for range 5 {
		p.drainMailbox()
	}
	want := []string{TopicSessionStatus, TopicSessionSlept, TopicSessionStatus, TopicSessionEnded, TopicSessionStatus}
	if len(got) != len(want) {
		t.Fatalf("received %d events, want %d", len(got), len(want))
	}
	for i, e := range got {
		if e.Topic != want[i] || (i > 0 && got[i-1].Seq >= e.Seq) {
			t.Fatalf("event %d = %s seq %d", i, e.Topic, e.Seq)
		}
	}
	first, last := got[0].Payload.(*hostapi.SessionStatusChange), got[2].Payload.(*hostapi.SessionStatusChange)
	if first.GetPreviousStatus() != idle || first.GetStatus() != waiting || last.GetPreviousStatus() != waiting || last.GetStatus() != working {
		t.Fatalf("unexpected sealed transitions %v then %v", first, last)
	}
}

func TestMailboxOrderedFamilyOverflowAndSleep(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	var got []BusEvent
	handle := recordBus(&got)
	msg := sessionUpdate(TopicSessionMessage, "s", &hostapi.AgentMessage{})
	for i := range orderedFamilyLimit + 20 {
		if p.enqueueMailboxEvent(msg, true, handle) != (i < orderedFamilyLimit) {
			t.Fatalf("message %d admission", i)
		}
	}
	end := sessionUpdate(TopicSessionEnded, "s", &hostapi.Session{})
	end.SubscriptionID = "ends"
	if !p.enqueueMailboxEvent(end, true, handle) {
		t.Fatal("message flood consumed lifecycle capacity")
	}
	for range orderedFamilyLimit + 1 {
		p.drainMailbox()
	}
	if len(got) != orderedFamilyLimit+1 || !got[0].Resync || got[len(got)-1].Topic != TopicSessionEnded || got[len(got)-1].Resync {
		t.Fatalf("wrong family isolation or resync: %v", got)
	}
	p.running, p.rt = false, nil
	asleep := sessionUpdate(TopicSessionSlept, "b", &hostapi.Session{})
	if p.enqueueMailboxEvent(asleep, false, handle) || p.mailbox.resync[asleep.SubscriptionID] == nil || p.mailbox.stats.QueuedCount != 0 {
		t.Fatal("sleeping non-waking subscription retained an ordered payload or lost resync")
	}
	p.running, p.rt = true, mailboxRuntime{}
	if !p.enqueueMailboxEvent(asleep, false, handle) {
		t.Fatal("refused after wake")
	}
	p.drainMailbox()
	if !got[len(got)-1].Resync || p.mailbox.stats.ResyncCount != 2 || p.mailbox.stats.DroppedCount != 21 {
		t.Fatalf("resync after natural wake: %+v", p.mailbox.stats)
	}
}

func TestMailboxMergedCapsAndDBSummary(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	var got []BusEvent
	handle := recordBus(&got)
	ev := BusEvent{Topic: "db.synced", SubscriptionID: "db", Payload: &hostapi.DbSynced{Tables: []string{"a", "b"}, Rows: 2}}
	if !p.enqueueMailboxEvent(ev, true, handle) {
		t.Fatal("initial DB event refused")
	}
	ev.Payload = &hostapi.DbSynced{Tables: []string{"c", "a"}, Rows: 3}
	p.enqueueMailboxEvent(ev, true, handle)
	ev.Payload = &hostapi.DbSynced{Tables: []string{strings.Repeat("x", mergedByteLimit)}, Rows: 5}
	if p.enqueueMailboxEvent(ev, true, handle) {
		t.Fatal("oversize merge accepted")
	}
	ev.Payload = &hostapi.DbSynced{Tables: []string{"x"}, Rows: 1}
	for i := 1; i <= mergedKeyLimit; i++ {
		ev.Scope = fmt.Sprintf("project:%d", i)
		if p.enqueueMailboxEvent(ev, true, handle) != (i < mergedKeyLimit) {
			t.Fatalf("scope %s capacity", ev.Scope)
		}
	}
	p.drainMailbox()
	summary := got[0].Payload.(*hostapi.DbSynced)
	if !got[0].Resync || summary.Rows != 5 || !slices.Equal(summary.Tables, []string{"a", "b", "c"}) {
		t.Fatalf("summary %v, resync %v", summary, got[0].Resync)
	}
	for range mergedKeyLimit - 1 {
		p.drainMailbox()
	}
	b := p.mailbox
	if b.stats != (mailboxStats{MergedCount: 1, DroppedCount: 2, ResyncCount: 1}) || b.mergedBytes != 0 || b.mergedKeys != 0 {
		t.Fatalf("after drain %+v", b.stats)
	}
}

func TestMailboxGrowingBucketRespectsSharedByteBudget(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	var got []BusEvent
	handle := recordBus(&got)
	chunk := mergedByteLimit / 3
	ev := BusEvent{Topic: "git.changed", SubscriptionID: "git", Path: "repo-a", Payload: &hostapi.GitChanged{Paths: []string{strings.Repeat("a", chunk)}}}
	if !p.enqueueMailboxEvent(ev, true, handle) {
		t.Fatal("first bucket refused")
	}
	ev.Path = "repo-b"
	if !p.enqueueMailboxEvent(ev, true, handle) {
		t.Fatal("second bucket refused")
	}
	ev.Payload = &hostapi.GitChanged{Paths: []string{strings.Repeat("b", chunk)}}
	if p.enqueueMailboxEvent(ev, true, handle) {
		t.Fatal("growing second bucket exceeded owner byte cap")
	}
	p.drainMailbox()
	p.drainMailbox()
	if !got[0].Resync || len(got[1].Payload.(*hostapi.GitChanged).Paths) != 1 || p.mailbox.mergedBytes != 0 {
		t.Fatal("overflow corrupted a retained bucket or lost resync")
	}
}

func TestMailboxTargetAndSettingKeyIsolation(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	var got []BusEvent
	handle := recordBus(&got)
	ev := BusEvent{Topic: "settings.changed", Scope: "project:a", SubscriptionID: "ui", Payload: &hostapi.SettingsChanged{Key: "theme"}}
	for _, sc := range []string{"project:a", "project:b", "project:a"} {
		ev.Scope = sc
		p.enqueueMailboxEvent(ev, true, handle)
	}
	ev.Payload = &hostapi.SettingsChanged{Key: "size"}
	p.enqueueMailboxEvent(ev, true, handle)
	ev = BusEvent{Topic: "git.changed", Path: "repo", Payload: &hostapi.GitChanged{Paths: []string{"a"}}}
	p.enqueueMailboxEvent(ev, true, handle)
	ev.Path = "other"
	p.enqueueMailboxEvent(ev, true, handle)
	ev.Path, ev.Payload = "repo", &hostapi.GitChanged{Paths: []string{"b"}}
	p.enqueueMailboxEvent(ev, true, handle)
	if p.mailbox.stats.QueuedCount != 5 {
		t.Fatalf("targets or settings crossed: %+v", p.mailbox.stats)
	}
	for range 5 {
		p.drainMailbox()
	}
	if !slices.Equal(got[3].Payload.(*hostapi.GitChanged).Paths, []string{"a", "b"}) || !slices.Equal(got[4].Payload.(*hostapi.GitChanged).Paths, []string{"a"}) {
		t.Fatal("git paths crossed targets")
	}
}

func TestMailboxDenyRegrantPurgesPending(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	var got []BusEvent
	handle := recordBus(&got)
	ev := sessionUpdate(TopicSessionStarted, "old", &hostapi.Session{})
	ev.InstallID, ev.AuthEpoch = p.currentInstallID(), p.currentAuthEpoch()
	p.enqueueMailboxEvent(ev, true, handle)
	if _, err := p.m.Act(t.Context(), &protocol.PluginAction{PluginId: p.id, Op: protocol.PluginDeny}); err != nil {
		t.Fatal(err)
	}
	if p.mailbox.stats.QueuedCount != 0 {
		t.Fatal("revocation left pending data while actor stalled")
	}
	if _, err := p.m.Act(t.Context(), &protocol.PluginAction{PluginId: p.id, Op: protocol.PluginGrant}); err != nil {
		t.Fatal(err)
	}
	if p.enqueueMailboxEvent(ev, true, handle) {
		t.Fatal("regrant accepted stale producer")
	}
	if !p.closeDenied() { // the actor's part
		t.Fatal("the refused runtime was left up")
	}
	p.rt, p.running = mailboxRuntime{}, true
	ev = sessionUpdate(TopicSessionStarted, "new", &hostapi.Session{})
	if !p.enqueueMailboxEvent(ev, true, handle) {
		t.Fatal("fresh event refused")
	}
	p.drainMailbox()
	if len(got) != 1 || got[0].Session != "new" || got[0].AuthEpoch != p.currentAuthEpoch() {
		t.Fatalf("unexpected deliveries %v", got)
	}
}

func TestMailboxDisownFencesLateCompletions(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	ev := BusEvent{Topic: "job.completed", Payload: &hostapi.Job{JobId: "old"}, InstallID: p.currentInstallID(), AuthEpoch: p.currentAuthEpoch()}
	var got []BusEvent
	if !p.enqueueMailboxEvent(ev, true, recordBus(&got)) {
		t.Fatal("initial completion refused")
	}
	p.subscribeBus(busSubscription{ID: "old", Topics: []string{TopicSessionEnded}, Handle: recordBus(&got)})
	if err := p.disown(); err != nil {
		t.Fatal(err)
	}
	if p.mailbox.snapshotStats().QueuedCount != 0 || p.busWanted(TopicSessionEnded) {
		t.Fatal("retained disowned events or routes")
	}
	if _, err := p.m.Act(t.Context(), &protocol.PluginAction{PluginId: p.id, Op: protocol.PluginGrant}); err != nil {
		t.Fatal(err)
	}
	if p.enqueueMailboxEvent(ev, true, recordBus(&got)) {
		t.Fatal("late completion reached replacement installation")
	}
}

func TestMailboxDormantMergePrecedesWakingBoundary(t *testing.T) {
	t.Parallel()
	r := newRig(t, testLimits, nil)
	r.write("wake", listener("wake", `["session.ended"]`))
	r.state("wake", protocol.PluginWaiting)
	r.grant("wake")
	p, _ := r.m.plugin("wake")
	got := make(chan BusEvent, 2)
	handle := func(ev BusEvent) error { got <- ev; return nil }
	if !p.enqueueMailboxEvent(statusChange("s", sessionStatusV2("idle"), sessionStatusV2("working")), false, handle) {
		t.Fatal("dormant merge refused")
	}
	// An actor barrier gives the non-waking bucket a turn before the end.
	if err := p.do(t.Context(), func() error {
		p.drainMailbox()
		if p.rt != nil {
			return errors.New("status woke the plugin")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !p.enqueueMailboxEvent(sessionUpdate(TopicSessionEnded, "s", &hostapi.Session{}), true, handle) {
		t.Fatal("end refused")
	}
	for _, want := range []string{TopicSessionStatus, TopicSessionEnded} {
		select {
		case e := <-got:
			if e.Topic != want {
				t.Fatalf("received %s, want %s", e.Topic, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing", want)
		}
	}
}

func TestMailboxGuaranteedRetryAndBreaker(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	var tries []string
	broken := true
	handle := func(ev BusEvent) error {
		tries = append(tries, ev.ID)
		if broken {
			return errors.New("broken handler")
		}
		return nil
	}
	for i := range orderedFamilyLimit + 1 {
		id := fmt.Sprint(i)
		ev := BusEvent{ID: id, Topic: "job.completed", SubscriptionID: "jobs", Payload: &hostapi.Job{JobId: id}}
		if !p.enqueueMailboxEvent(ev, true, handle) {
			t.Fatal("guaranteed FIFO dropped", id)
		}
	}
	for range p.m.lim.Failures + 2 {
		p.drainMailbox()
	}
	if len(tries) != p.m.lim.Failures || p.rt == nil || p.mailbox.stats.QueuedCount != orderedFamilyLimit+1 {
		t.Fatalf("tries=%v stats=%+v", tries, p.mailbox.stats)
	}
	for _, id := range tries {
		if id != "0" {
			t.Fatal("unacknowledged head overtaken")
		}
	}
	var got []BusEvent
	ev := BusEvent{Topic: "job.completed", SubscriptionID: "healthy", Payload: &hostapi.Job{JobId: "healthy"}}
	p.enqueueMailboxEvent(ev, true, recordBus(&got))
	p.drainMailbox()
	if len(got) != 1 || p.rt == nil {
		t.Fatal("one breaker stopped another handler")
	}
	broken = false
	// A corrected version resumes the retained guaranteed FIFO.
	p.status(func() { p.v = &version{man: p.v.man} })
	for range orderedFamilyLimit + 1 {
		p.drainMailbox()
	}
	for i, id := range tries[p.m.lim.Failures:] {
		if fmt.Sprint(i) != id {
			t.Fatalf("retry order %v", tries)
		}
	}
	if p.mailbox.stats.QueuedCount != 0 {
		t.Fatal("acknowledged events retained")
	}
}

func TestMailboxHandlerFailureIsolationAndLimit(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	mockErr := error(errors.New("bad script"))
	calls := 0
	p.rt = mailboxRuntime{call: func(method string) error {
		if method == "pluginEvents" {
			calls++
			return mockErr
		}
		return nil
	}}
	p.subscribeBus(busSubscription{ID: "test", Topics: []string{TopicSessionMessage, TopicSessionStarted}, Handle: func(ev BusEvent) error { return p.deliverEvent(nil, ev, false) }})
	for range p.m.lim.Failures + 1 {
		p.m.AgentMessage(1, "a", "b", "text", false)
		p.drainMailbox()
	}
	if calls != p.m.lim.Failures || p.rt == nil || p.failErr != "" {
		t.Fatal("session handler escaped its breaker", calls, p.failErr)
	}
	mockErr = &limitError{msg: "CPU budget exceeded"}
	p.m.OnSessionLifecycle(SessionLifecycleEvent{Topic: TopicSessionStarted, Session: &protocol.SessionInfo{Id: "fresh"}})
	p.drainMailbox()
	if calls != p.m.lim.Failures+1 || p.rt != nil || !strings.Contains(p.failErr, "CPU budget exceeded") {
		t.Fatalf("limit error did not stop runtime: calls=%d failure=%q", calls, p.failErr)
	}
}

func TestMailboxLifecycleFanoutAndEnvelopeFilters(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	var got []BusEvent
	for _, id := range []string{"a", "b", "unmatched"} {
		sub := busSubscription{ID: id, Topics: []string{TopicSessionEnded}, Filter: BusFilter{Nodes: []string{"n"}, Sessions: []string{"x", "s"}}, Wake: true, Handle: recordBus(&got)}
		if id == "unmatched" {
			sub.Filter.Projects = []string{"unrelated"}
		}
		p.subscribeBus(sub)
	}
	if !p.m.TopicWanted(TopicSessionEnded) || p.m.TopicWanted(TopicSessionStarted) {
		t.Fatal("incorrect bus topic interest")
	}
	p.m.OnSessionLifecycle(SessionLifecycleEvent{Topic: TopicSessionEnded, Session: sess("s", protocol.StateExited, "done")})
	p.drainMailbox()
	p.drainMailbox()
	if len(got) != 2 || got[0].ID != got[1].ID || got[0].SubscriptionID == got[1].SubscriptionID || got[0].SubscriptionID == "unmatched" || got[1].SubscriptionID == "unmatched" {
		t.Fatalf("fanout %v", got)
	}
	e := got[0]
	if e.Scope != "session:s" || e.Session != "s" || e.Node != "n" || e.Payload.(*hostapi.Session).GetStatus() != sessionStatusV2("done") {
		t.Fatalf("bad envelope %v", e)
	}
}

func TestMailboxControlSurvivesFullActorQueueAndPurge(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); p.run(ctx) }()
	defer func() { cancel(); <-done }()
	started, release := make(chan struct{}), make(chan struct{})
	p.post(func() { close(started); <-release })
	<-started
	for p.post(func() {}) {
	}
	control := make(chan int, 3)
	for i := range 3 {
		p.enqueueControl(func() { control <- i })
	}
	p.purgeMailbox()
	close(release)
	for i := range 3 {
		select {
		case n := <-control:
			if n != i {
				t.Fatalf("control %d arrived at %d", n, i)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("lost control with full job queue")
		}
	}
}

func FuzzEventFilterMatch(f *testing.F) {
	f.Add("work/*.go", "work/go.go", "local", uint8(0))
	f.Add("work", "work/sub/a", "peer", uint8(15))
	f.Add("[", "file", "", uint8(7))
	f.Add("work/**", "work/nested/file", "node", uint8(16))
	f.Fuzz(func(t *testing.T, pattern, file, node string, mask uint8) {
		e := BusEvent{Scope: "global", Node: node, Project: "p", Session: "s", Path: file}
		filter := BusFilter{Scopes: []string{"unused", "global"}, Nodes: []string{node}, Projects: []string{"p"}, Sessions: []string{"unused", "s"}, PathGlobs: []string{pattern}}
		if mask&1 != 0 {
			filter.Scopes = []string{"other"}
		}
		if mask&2 != 0 {
			filter.Nodes = []string{node + "!"}
		}
		if mask&4 != 0 {
			filter.Projects = []string{"q"}
		}
		if mask&8 != 0 {
			filter.Sessions = []string{"wrong"}
		}
		matched, _ := path.Match(pattern, file)
		dir := strings.TrimSuffix(pattern, "/**")
		prefix := dir != "" && !strings.ContainsAny(dir, `*?[\`) && strings.HasPrefix(file, strings.TrimSuffix(dir, "/")+"/")
		pathMatch := file != "" && (matched || prefix)
		if mask&16 != 0 {
			filter.PathGlobs = nil
			pathMatch = true
		}
		want := mask&15 == 0 && pathMatch
		if filter.Match(e) != want {
			t.Fatalf("Match(%+v,%+v) != %t", filter, e, want)
		}
		e.Payload = &hostapi.AgentMessage{Text: pattern, ToSessionId: "wrong"}
		if filter.Match(e) != want {
			t.Fatal("payload changed envelope match")
		}
		if !(BusFilter{}).Match(e) {
			t.Fatal("empty filter rejected an event")
		}
	})
}

func TestMailboxReopensWithoutStartedSubscription(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	var got []BusEvent
	p.subscribeBus(busSubscription{ID: "listener", Topics: []string{TopicSessionEnded, TopicSessionStatus}, Handle: recordBus(&got)})
	session := &protocol.SessionInfo{Id: "s", NodeId: "local", Status: "working"}
	for _, topic := range []string{TopicSessionEnded, TopicSessionStarted, TopicSessionStatus} {
		if !p.m.TopicWanted(topic) {
			t.Fatalf("producer skipped %s", topic)
		}
		p.m.OnSessionLifecycle(SessionLifecycleEvent{Topic: topic, Session: session, PreviousStatus: "unknown"})
		p.drainMailbox()
	}
	if len(got) != 2 || got[1].Topic != TopicSessionStatus || got[1].Payload.(*hostapi.SessionStatusChange).PreviousStatus != nil {
		t.Fatalf("reopened events %+v", got)
	}
	if p.m.TopicWanted(TopicSessionStarted) {
		t.Fatal("reopened session still requests starts")
	}
}

func TestMailboxTerminalBound(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	handle := func(BusEvent) error { return nil }
	for i := range terminalLimit + 1 {
		id := fmt.Sprint(i)
		if !p.enqueueMailboxEvent(BusEvent{Topic: "job.completed", Payload: &hostapi.Job{JobId: id}}, true, handle) {
			t.Fatal("refused job", id)
		}
		p.drainMailbox()
	}
	if len(p.mailbox.terminal) != terminalLimit || p.mailbox.terminalOrder.Len() != terminalLimit {
		t.Fatalf("retained %d terminals", len(p.mailbox.terminal))
	}
	for _, tc := range []struct {
		id      string
		allowed bool
	}{{"0", true}, {"1", false}, {fmt.Sprint(terminalLimit), false}} {
		if got := p.enqueueMailboxEvent(BusEvent{Topic: "job.started", Payload: &hostapi.Job{JobId: tc.id}}, true, handle); got != tc.allowed {
			t.Fatalf("job %s admission %v", tc.id, got)
		}
	}
}

func TestStandaloneResyncOnNaturalWake(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	p.rt = nil
	p.running = false
	var got []BusEvent
	ev := sessionUpdate(TopicSessionSlept, "s", &hostapi.Session{})
	if p.enqueueMailboxEvent(ev, false, recordBus(&got)) {
		t.Fatal("sleeping subscriber accepted an ordered event")
	}
	p.drainMailbox()
	if p.rt != nil || len(got) != 0 {
		t.Fatal("loss woke the plugin")
	}
	p.rt = mailboxRuntime{}
	p.status(func() { p.running = true })
	p.drainMailbox()
	p.drainMailbox()
	if len(got) != 1 || !got[0].Resync || got[0].Payload == nil || got[0].SubscriptionID != ev.SubscriptionID {
		t.Fatalf("standalone delivery %+v", got)
	}
}

func TestDBSyncEnvelopeClampsRowsAndDropsEmptyNames(t *testing.T) {
	t.Parallel()
	if strconv.IntSize < 64 {
		t.Skip("int cannot exceed uint32")
	}
	p := mailboxPlugin(t)
	var got []BusEvent
	p.subscribeBus(busSubscription{ID: "db", Topics: []string{"db.synced"}, Handle: recordBus(&got)})
	rows := int64(math.MaxUint32) + 1
	p.deliverDBSync("project:one", []string{"b", "", "b", "a"}, int(rows))
	p.drainMailbox()
	if len(got) != 1 {
		t.Fatalf("received %d events", len(got))
	}
	db := got[0].Payload.(*hostapi.DbSynced)
	if !slices.Equal(db.Tables, []string{"a", "b"}) || db.Rows != math.MaxUint32 || !got[0].Resync {
		t.Fatalf("summary %v resync %v", db, got[0].Resync)
	}
}

func TestMetaPromptBusPublishAndScopeMatching(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	p.m.cfg.NodeID = "here"
	p.m.cfg.Projects = func() []ProjectRoots {
		return []ProjectRoots{{ID: "proj-1", Roots: []string{"/repo"}}}
	}

	var got []BusEvent
	p.subscribeBus(busSubscription{
		ID:     "meta-all",
		Topics: []string{TopicMetaCompleted, TopicMetaFailed},
		Wake:   true,
		Handle: recordBus(&got),
	})

	p.m.PublishMetaPromptCompleted("here", "sess-1", "/repo", "review", "project", "workflow", 1234, 2)
	p.m.PublishMetaPromptFailed("", "", "/repo", "broken", "user", "parse error")
	p.m.PublishMetaPromptCompleted("", "", "", "global-mp", "builtin", "prompt", -5, 0)
	p.drainMailbox()
	p.drainMailbox()
	p.drainMailbox()

	if len(got) != 3 {
		t.Fatalf("received %d events, want 3: %+v", len(got), got)
	}
	if got[0].Topic != TopicMetaCompleted || got[0].Scope != "session:sess-1" || got[0].Session != "sess-1" || got[0].Project != "/repo" {
		t.Fatalf("event 0 envelope = %+v", got[0])
	}
	c0 := got[0].Payload.(*hostapi.MetaPromptCompleted)
	if c0.GetName() != "review" || c0.GetScope() != "project" || c0.GetMode() != "workflow" || c0.GetDurationMs() != 1234 || c0.GetSpawnedCount() != 2 {
		t.Fatalf("event 0 payload = %+v", c0)
	}

	if got[1].Topic != TopicMetaFailed || got[1].Scope != "project:proj-1" || got[1].Session != "" || got[1].Project != "/repo" {
		t.Fatalf("event 1 envelope = %+v", got[1])
	}
	f1 := got[1].Payload.(*hostapi.MetaPromptFailed)
	if f1.GetName() != "broken" || f1.GetScope() != "user" || f1.GetError() != "parse error" {
		t.Fatalf("event 1 payload = %+v", f1)
	}

	if got[2].Topic != TopicMetaCompleted || got[2].Scope != protocol.ScopeGlobal {
		t.Fatalf("event 2 envelope = %+v", got[2])
	}
	if c2 := got[2].Payload.(*hostapi.MetaPromptCompleted); c2.GetDurationMs() != 0 {
		t.Fatalf("negative duration not clamped to 0: %+v", c2)
	}

	// Block scope matching for meta.* events mirrors session.* project/folder matching.
	for _, tc := range []struct {
		scope string
		ev    BusEvent
		want  bool
	}{
		{"session:sess-1", got[0], true},
		{"session:other", got[0], false},
		{"project:proj-1", got[0], true},
		{"project:other", got[0], false},
		{protocol.FolderScope("", "/repo"), got[0], true},
		{protocol.FolderScope("here", "/repo"), got[0], true},
		{protocol.FolderScope("peer", "/repo"), got[0], false},
		{"project:proj-1", got[1], true},
		{protocol.FolderScope("", "/repo"), got[1], true},
		{protocol.ScopeGlobal, got[2], true},
		{"project:proj-1", got[2], false},
	} {
		sub := busSubscription{
			Topics: []string{TopicMetaCompleted, TopicMetaFailed},
			block:  &blockRoute{instance: &instance{scopeKey: tc.scope}},
		}
		if matched := sub.matches(tc.ev); matched != tc.want {
			t.Errorf("scope %q against topic=%s scope=%s: got %v, want %v", tc.scope, tc.ev.Topic, tc.ev.Scope, matched, tc.want)
		}
	}
}

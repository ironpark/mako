package daemon

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestPluginLifecycleRapidStartExit(t *testing.T) {
	d := New(&config.Config{NodeID: "node", Agents: map[string]agentspec.Agent{"brief": {Command: []string{"/bin/sh"}}}}, nil)
	d.dir, d.ctx, d.mcp = t.TempDir(), t.Context(), nil
	if err := d.loadSessions(d.dir); err != nil {
		t.Fatal(err)
	}
	d.plugins = plugin.New(plugin.Config{})
	events := make(chan plugin.SessionLifecycleEvent, 4)
	t.Cleanup(d.plugins.RegisterSessionLifecycleSink([]string{plugin.TopicSessionStarted, plugin.TopicSessionEnded}, func(ev plugin.SessionLifecycleEvent) {
		events <- ev
	}))
	// No feedPluginEvents, watcher or baseline snapshot exists.
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "brief", Project: t.TempDir(), Args: []string{"-c", "exit 7"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.sessions.closeAll)
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("session never exited")
	}
	d.waitSessionCleanup(s)
	for _, want := range []struct{ topic, state string }{{plugin.TopicSessionStarted, protocol.StateRunning}, {plugin.TopicSessionEnded, protocol.StateExited}} {
		select {
		case ev := <-events:
			if ev.Topic != want.topic || ev.Session.GetId() != s.ID() || ev.Session.GetState() != want.state {
				t.Fatalf("got %+v, want %s for %s", ev, want.topic, s.ID())
			}
		default:
			t.Fatal("missing", want.topic)
		}
	}
	if len(events) != 0 {
		t.Fatal("duplicate lifecycle event")
	}
}

func TestPluginTopicWantedGatesSnapshots(t *testing.T) {
	d := &Daemon{plugins: plugin.New(plugin.Config{})}
	built := 0
	build := func() *protocol.SessionInfo { built++; return &protocol.SessionInfo{} }
	d.publishPluginSession(plugin.TopicSessionStarted, build)
	if built != 0 || d.pluginLifecycleWanted(session.LifecycleTurnCompleted) {
		t.Fatal("unsubscribed topic requested a payload")
	}
	var received int
	unregister := d.plugins.RegisterSessionLifecycleSink([]string{plugin.TopicSessionStarted}, func(plugin.SessionLifecycleEvent) { received++ })
	defer unregister()
	d.publishPluginSession(plugin.TopicSessionStarted, build)
	d.publishPluginSession(plugin.TopicSessionEnded, build)
	unregister()
	d.publishPluginSession(plugin.TopicSessionStarted, build)
	if built != 1 || received != 1 {
		t.Fatalf("built %d snapshots, delivered %d", built, received)
	}
}

func TestPluginChildOwnershipSurvivesReloadAndEndsOnDisown(t *testing.T) {
	dir, data := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "ci"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ci", "plugin.toml"), []byte(`id = "ci"
version = "1.0.0"
publisher = "tests"
api = 2
entry = "main.js"
permissions = ["sessions:read", "sessions:write"]

[[contributes.events]]
id = "sessions"
topics = ["session.started", "session.message"]
optional = true
wake = true
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ci", "main.js"), []byte("export default { activate() {} }"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(data, "ci"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "ci", "event-subscriptions.json"), []byte(`{"sessions":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	newManager := func() (*plugin.Manager, func()) {
		m := plugin.New(plugin.Config{Dir: dir, DataDir: data})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); m.Run(ctx) }()
		waitFor(t, "ci plugin", func() bool {
			info := findPlugin(m.List(), "ci")
			return info != nil && info.GetState() == protocol.PluginWaiting
		})
		return m, func() { cancel(); <-done }
	}
	m, stop := newManager()
	id := m.CurrentInstallID("ci")
	if !m.TopicWanted(plugin.TopicSessionStarted) || !m.TopicWanted(plugin.TopicSessionMessage) ||
		m.TopicWanted(plugin.TopicSessionEnded) || m.TopicWanted(plugin.TopicSessionTurnCompleted) {
		stop()
		t.Fatal("topic interest does not match the saved subscription")
	}
	stop()
	m, stop = newManager()
	defer stop()
	if m.CurrentInstallID("ci") != id {
		t.Fatal("daemon restart changed installation identity")
	}

	d := pluginChildDaemon(t, m)
	a := pluginAgents{d}
	start := func(parent string) string {
		t.Helper()
		sid, err := a.Start(t.Context(), "ci", plugin.AgentStart{Agent: "claude", Root: t.TempDir(), ParentSessionID: parent, Prompt: "check"})
		if err != nil {
			t.Fatal(err)
		}
		entry, ok := d.savedRecord(sid)
		b, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		var saved sessionstore.Record
		if err := json.Unmarshal(b, &saved); err != nil {
			t.Fatal(err)
		}
		if parent == "" {
			parent = plugin.ParentOf("ci")
		}
		if !ok || saved.Def.PluginID != "ci" || saved.Def.PluginInstallID != id || saved.Def.ParentID != parent {
			t.Fatalf("saved owner (%q, %d), parent %q", saved.Def.PluginID, saved.Def.PluginInstallID, saved.Def.ParentID)
		}
		return sid
	}
	if err := a.Stop("ci", start("")); err != nil {
		t.Fatal(err)
	}
	seedTestRecord(t, d, sessionstore.Record{ID: "parent-session"})
	child := start("parent-session")
	if err := m.Disown("ci"); err != nil {
		t.Fatal(err)
	}
	if cur := m.CurrentInstallID("ci"); cur == 0 || cur == id {
		t.Fatalf("installation after disown %d, previous %d", cur, id)
	}
	if err := a.Stop("ci", child); err == nil || a.Running("ci") != 0 {
		t.Fatal("replacement installation controls old child")
	}
	if _, ok := d.sessions.get(child); !ok {
		t.Fatal("old child was removed")
	}
	if err := a.RollbackStart(child); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.savedRecord(child); ok {
		t.Fatal("unclaimed child survived rollback")
	}
}

func pluginChildDaemon(t *testing.T, m *plugin.Manager) *Daemon {
	t.Helper()
	command, root := fakeAgent(t, "claude")
	d := New(&config.Config{Agents: map[string]agentspec.Agent{"claude": {Command: []string{command}, Env: map[string]string{"MAKO_FAKE_AGENT": "claude", "MAKO_FAKE_ROOT": root, "CLAUDE_CONFIG_DIR": root}}}}, nil)
	d.plugins, d.dir, d.ctx, d.mcp = m, t.TempDir(), t.Context(), nil
	if err := d.loadSessions(d.dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.sessions.closeAll)
	return d
}

func TestPluginLifecycleSleepAndResume(t *testing.T) {
	m := plugin.New(plugin.Config{})
	d := pluginChildDaemon(t, m)
	var events []plugin.SessionLifecycleEvent
	var mu sync.Mutex
	t.Cleanup(m.RegisterSessionLifecycleSink([]string{
		plugin.TopicSessionStarted, plugin.TopicSessionSlept, plugin.TopicSessionEnded,
		plugin.TopicSessionTurnCompleted, plugin.TopicSessionApprovalRequested,
	}, func(ev plugin.SessionLifecycleEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}))
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	seq := s.StatusWatermark() + 1
	s.ReportStatus(protocol.AgentWorking, seq)
	if _, ok := s.BeginApproval(seq, &protocol.Approval{Id: "request", Tool: "Read"}); !ok {
		t.Fatal("approval not accepted")
	}
	if !s.ReportTurnEnd(seq + 1) {
		t.Fatal("turn end not accepted")
	}
	if _, err := d.sleepSession(s.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.resumeSession(t.Context(), s.ID()); err != nil {
		t.Fatal(err)
	}
	if err := d.closeSession(s.ID()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	var topics []string
	for _, ev := range events {
		topics = append(topics, ev.Topic)
		switch ev.Topic {
		case plugin.TopicSessionApprovalRequested:
			if ev.ApprovalID != "request" || ev.ApprovalTool != "Read" {
				t.Errorf("approval %+v", ev)
			}
		case plugin.TopicSessionTurnCompleted:
			if ev.TurnID == "" {
				t.Error("empty turn ID")
			}
		case plugin.TopicSessionSlept:
			if ev.Session.GetState() != protocol.StateStopped {
				t.Errorf("sleep state %q", ev.Session.GetState())
			}
		}
	}
	want := []string{plugin.TopicSessionStarted, plugin.TopicSessionApprovalRequested, plugin.TopicSessionTurnCompleted,
		plugin.TopicSessionSlept, plugin.TopicSessionStarted, plugin.TopicSessionEnded}
	if !slices.Equal(topics, want) {
		t.Fatalf("topics %v, want %v", topics, want)
	}
}

func TestPluginParentInstallParsing(t *testing.T) {
	for _, id := range []string{"ci", "mako-git"} {
		for _, n := range []uint64{0, 1, ^uint64(0)} {
			parent := plugin.ParentOfInstall(id, n)
			got, generation, qualified := plugin.ParseParentInstall(parent)
			if got != id || generation != n || qualified != (n != 0) {
				t.Errorf("parsed %q as (%q, %d, %v)", parent, got, generation, qualified)
			}
		}
	}
	for _, saved := range []*sessionstore.Record{
		{Def: sessionstore.Definition{ParentID: plugin.ParentOf("ci"), PluginInstallID: 7}},
		{Def: sessionstore.Definition{ParentID: plugin.ParentOfInstall("ci", 7), PluginID: "ci"}},
	} {
		if !isPluginOwned(saved, "ci", 7) || isPluginOwned(saved, "ci", 8) {
			t.Fatalf("lost recorded generation for parent %q", saved.Def.ParentID)
		}
	}
	for _, parent := range []string{"session", "ci@5", "plugin:", "plugin:ci@", "plugin:ci@0", "plugin:ci@-1", "plugin:ci@1@2", "plugin:ci@18446744073709551616"} {
		if isPluginOwned(&sessionstore.Record{Def: sessionstore.Definition{ParentID: parent}}, "ci", 1) {
			t.Errorf("malformed parent %q conferred ownership", parent)
		}
	}
}

func TestPluginLifecycleCloseSleepingSession(t *testing.T) {
	m := plugin.New(plugin.Config{})
	d := pluginChildDaemon(t, m)
	ends := make(chan *protocol.SessionInfo, 2)
	t.Cleanup(m.RegisterSessionLifecycleSink([]string{plugin.TopicSessionEnded}, func(ev plugin.SessionLifecycleEvent) {
		if _, saved := d.savedRecord(ev.Session.GetId()); saved {
			t.Error("close reported before saved record removal")
		}
		ends <- ev.Session
	}))
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "claude", Project: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s.SetStatus(protocol.AgentDone)
	if _, err := d.sleepSession(s.ID()); err != nil {
		t.Fatal(err)
	}
	if err := d.closeSession(s.ID()); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-ends:
		if e.GetId() != s.ID() || e.GetState() != protocol.StateExited {
			t.Fatalf("unexpected end %v", e)
		}
	default:
		t.Fatal("closing slept session did not publish an end")
	}
	if len(ends) != 0 {
		t.Fatal("duplicate end")
	}
}

func TestPluginACPStartSeesCommittedSession(t *testing.T) {
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"mockv2": {Protocol: agentspec.ProtocolACP, Command: []string{os.Args[0]}, Env: map[string]string{"MAKO_TEST_ACP_SERVER": "v2"}}})
	d.plugins = plugin.New(plugin.Config{})
	var starts []string
	t.Cleanup(d.plugins.RegisterSessionLifecycleSink([]string{plugin.TopicSessionStarted}, func(ev plugin.SessionLifecycleEvent) {
		id := ev.Session.GetId()
		entry, saved := d.savedRecord(id)
		if _, live := d.sessions.get(id); !live || !saved || entry.Conv.ACPSessionID == "" || !entry.Restore.WasRunning {
			t.Error("ACP start observed before live and saved registration")
		}
		starts = append(starts, id)
	}))
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "mockv2", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.closeSession(s.ID()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(starts, []string{s.ID()}) {
		t.Fatalf("ACP starts %v", starts)
	}
}

func TestPluginLifecycleTransportLost(t *testing.T) {
	const id, runID = "transport", "0011223344556677"
	run := t.TempDir()
	if _, err := makoenv.EnsureCoreSocketDir(run); err != nil {
		t.Fatal(err)
	}
	addr, err := corewire.SocketAddr(run, id, runID)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := corewire.Listen(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	drop := make(chan struct{})
	disconnect := sync.OnceFunc(func() { close(drop) })
	defer disconnect()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		if _, err := corewire.ReadFrame(c); err != nil {
			return
		}
		if err := corewire.WriteJSONFrame(c, corewire.FrameHello, corewire.HelloPayload{ProtoVersion: corewire.ProtoVersion, Mode: corewire.ModePTY}); err != nil {
			return
		}
		if _, err := corewire.ReadFrame(c); err != nil {
			return
		}
		if err := corewire.WriteJSONFrame(c, corewire.FrameReplayDone, corewire.ReplayDonePayload{}); err != nil {
			return
		}
		<-drop
		c.Close()
		// A reachable core that drops the reconnect handshake leaves the child
		// state unknown. A missing endpoint instead confirms it has gone away.
		if retry, err := ln.Accept(); err == nil {
			defer retry.Close()
			_, _ = corewire.ReadFrame(retry)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := core.DialAddr(ctx, addr, "token", id, runID)
	if err != nil {
		t.Fatal(err)
	}
	s, err := session.AttachCoreClientWithSpec(session.AttachSpec{Spec: session.Spec{ID: id, RunID: runID}, CoreAddr: addr, CoreToken: "token"}, client)
	if err != nil {
		t.Fatal(err)
	}
	m := plugin.New(plugin.Config{})
	d := pluginChildDaemon(t, m)
	logs := &lockedBuffer{}
	d.log = slog.New(slog.NewTextHandler(logs, nil))
	rec, activeRun := seedTestRecordWithRun(t, d, sessionstore.Record{
		ID:  id,
		Def: sessionstore.Definition{Request: &protocol.OpenSession{}},
	}, sessionstore.PhaseLive, sessionstore.ExecState{})
	d.storeSessions().RunAttachSession(activeRun, s)
	done := d.wireLiveSession(s, rec)
	ends := make(chan plugin.SessionLifecycleEvent, 2)
	t.Cleanup(m.RegisterSessionLifecycleSink([]string{plugin.TopicSessionEnded}, func(ev plugin.SessionLifecycleEvent) { ends <- ev }))
	d.postWireLiveSession(s, rec, activeRun, func() {}, done)
	disconnect()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("session never observed transport loss")
	}
	if !s.TransportLost() {
		t.Fatal("expected transport loss without an exit frame")
	}
	if got := logs.String(); !strings.Contains(got, `msg="session transport lost" id=`+id) {
		t.Errorf("the loss is not logged: %s", got)
	}
	if rp, ok := d.storeSessions().RunPersist(id); !ok || rp.Phase != sessionstore.PhaseLive {
		t.Fatal("transport loss removed the live journal phase")
	}
	if err := d.closeSession(id); err != nil {
		t.Fatal(err)
	}
	if len(ends) != 1 {
		t.Fatalf("received %d ends", len(ends))
	}
	if end := <-ends; end.Session.GetId() != id || end.Session.GetState() != protocol.StateExited {
		t.Fatalf("unexpected end %+v", end)
	}
}

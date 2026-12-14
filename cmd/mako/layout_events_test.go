package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
)

func TestLayoutCommandsEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}
	c, _ := startTerminalTestDaemon(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	workDir := t.TempDir()
	openShell := func(label string) string {
		t.Helper()
		info, err := c.Open(ctx, &protocol.OpenSession{
			Agent:   agentspec.ShellName,
			Name:    label,
			Project: workDir,
			Args:    []string{"-c", "sleep 30"},
			Cols:    80,
			Rows:    24,
		})
		if err != nil {
			t.Fatalf("Open(%s): %v", label, err)
		}
		sid := info.GetId()
		t.Cleanup(func() {
			kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer kcancel()
			_ = c.Kill(kctx, &protocol.CloseSession{SessionId: sid})
		})
		return sid
	}

	s1 := openShell("alpha")
	s2 := openShell("beta")

	// 1. Initial `layout show --json` seeds running sessions into pane 1.
	var out bytes.Buffer
	if err := layoutCmd(ctx, c, "", workDir, []string{"show", "--json"}, &out); err != nil {
		t.Fatalf("layout show --json: %v", err)
	}
	var view layoutViewJSON
	if err := json.Unmarshal(out.Bytes(), &view); err != nil {
		t.Fatalf("unmarshal layout show: %v\n%s", err, out.String())
	}
	if view.SpaceID != workspace.AllSpaceID || len(view.Panes) != 1 {
		t.Fatalf("unexpected initial layout view: %+v", view)
	}
	if !slices.Contains(view.Panes[0].Tabs, s1) || !slices.Contains(view.Panes[0].Tabs, s2) {
		t.Fatalf("expected seeded pane tabs to include %s and %s, got %v", s1, s2, view.Panes[0].Tabs)
	}

	// `layout show --window default --json` returns the builtin window layout;
	// unknown window layout returns exit code 3 (not_found).
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"show", "--window", "default", "--json"}, &out); err != nil {
		t.Fatalf("layout show --window default: %v", err)
	}
	var winView windowLayoutViewJSON
	if err := json.Unmarshal(out.Bytes(), &winView); err != nil {
		t.Fatalf("unmarshal window layout: %v", err)
	}
	if winView.Document != "default" || !winView.Builtin || len(winView.Doc) == 0 {
		t.Fatalf("unexpected builtin window layout: %+v", winView)
	}
	err := layoutCmd(ctx, c, "", workDir, []string{"show", "--window", "no-such-doc"}, &out)
	if code, errCode, _, _ := classifyCLIError(err); code != exitNotFound || errCode != errCodeNotFound {
		t.Fatalf("missing window doc: got (%d, %q, %v), want (%d, %q)", code, errCode, err, exitNotFound, errCodeNotFound)
	}

	// 2. Horizontal split moving s2 into a second pane with ratio 0.4.
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"split", "-h", "--ratio", "0.4", "--target", s1, "--session", s2, "--json"}, &out); err != nil {
		t.Fatalf("layout split -h: %v", err)
	}
	if err := json.Unmarshal(out.Bytes(), &view); err != nil {
		t.Fatalf("unmarshal split -h: %v", err)
	}
	if view.Action != "split" || !view.Persisted || len(view.Panes) != 2 {
		t.Fatalf("unexpected split view: %+v", view)
	}
	if view.Tree == nil || view.Tree.Kind != "split" || view.Tree.Direction != "horizontal" || view.Tree.Ratio != 0.4 {
		t.Fatalf("unexpected split tree: %+v", view.Tree)
	}
	pane1ID := view.Panes[0].ID
	pane2ID := view.Panes[1].ID
	if view.FocusedPane != pane2ID {
		t.Fatalf("expected new pane %d to be focused, got %d", pane2ID, view.FocusedPane)
	}

	// Verify the daemon's Workspace CRDT holds a valid GUI-compatible pane tree.
	ws, err := c.Workspace(ctx)
	if err != nil {
		t.Fatalf("c.Workspace: %v", err)
	}
	rawEntry := workspace.Layout(ws.GetState(), "all|")
	if rawEntry == nil {
		t.Fatalf("expected persisted layout entry under all|")
	}
	if parsed, err := workspace.ParsePaneTree(rawEntry.GetDoc()); err != nil || len(parsed.Groups()) != 2 {
		t.Fatalf("persisted pane tree invalid: groups=%d err=%v", len(parsed.Groups()), err)
	}

	// 3. Vertical split WITHOUT --session spawns a new shell session automatically.
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"split", "-v", "--target", "pane:" + strconv.Itoa(pane2ID), "--json"}, &out); err != nil {
		t.Fatalf("layout split -v auto-open: %v", err)
	}
	if err := json.Unmarshal(out.Bytes(), &view); err != nil {
		t.Fatalf("unmarshal split -v: %v", err)
	}
	if view.OpenedSession == "" || len(view.Panes) != 3 {
		t.Fatalf("expected auto-opened session and 3 panes, got opened=%q panes=%d", view.OpenedSession, len(view.Panes))
	}
	s3 := view.OpenedSession
	t.Cleanup(func() {
		kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer kcancel()
		_ = c.Kill(kctx, &protocol.CloseSession{SessionId: s3})
	})

	// 4. Focus navigation: by session name ("alpha"), directional ("right", "down", "up", "left"), and unknown target -> exit 3.
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"focus", "alpha", "--json"}, &out); err != nil {
		t.Fatalf("layout focus alpha: %v", err)
	}
	_ = json.Unmarshal(out.Bytes(), &view)
	if view.FocusedPane != pane1ID || view.ActiveSession != s1 {
		t.Fatalf("focus alpha: focused=%d active=%q, want pane %d / %s", view.FocusedPane, view.ActiveSession, pane1ID, s1)
	}

	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"focus", "right", "--json"}, &out); err != nil {
		t.Fatalf("layout focus right: %v", err)
	}
	_ = json.Unmarshal(out.Bytes(), &view)
	if view.FocusedPane == pane1ID {
		t.Fatalf("focus right should have left pane %d, stayed on %d", pane1ID, view.FocusedPane)
	}

	err = layoutCmd(ctx, c, "", workDir, []string{"focus", "does-not-exist"}, &out)
	if code, _, _, _ := classifyCLIError(err); code != exitNotFound {
		t.Fatalf("focus unknown: exit=%d err=%v, want %d", code, err, exitNotFound)
	}

	// 5. Zoom toggle / on / off.
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"zoom", "--on", strconv.Itoa(pane1ID), "--json"}, &out); err != nil {
		t.Fatalf("layout zoom --on: %v", err)
	}
	_ = json.Unmarshal(out.Bytes(), &view)
	if !view.Zoomed || view.ZoomedPane != pane1ID {
		t.Fatalf("expected zoomed pane %d, got zoomed=%v pane=%d", pane1ID, view.Zoomed, view.ZoomedPane)
	}
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"zoom", "--toggle", "--json"}, &out); err != nil {
		t.Fatalf("layout zoom --toggle: %v", err)
	}
	_ = json.Unmarshal(out.Bytes(), &view)
	if view.Zoomed || view.ZoomedPane != 0 {
		t.Fatalf("expected unzoomed after toggle, got zoomed=%v pane=%d", view.Zoomed, view.ZoomedPane)
	}

	// 6. Swap two sessions across panes.
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"swap", s1, s2, "--json"}, &out); err != nil {
		t.Fatalf("layout swap: %v", err)
	}
	_ = json.Unmarshal(out.Bytes(), &view)
	if view.Panes[0].Active != s2 {
		t.Fatalf("expected pane 1 active session to become %s after swap, got %s", s2, view.Panes[0].Active)
	}

	// 7. Resize by ratio, relative delta, and invalid ratio -> exit 2.
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"resize", "pane:" + strconv.Itoa(pane1ID), "--ratio", "0.6", "--json"}, &out); err != nil {
		t.Fatalf("layout resize --ratio: %v", err)
	}
	_ = json.Unmarshal(out.Bytes(), &view)
	if view.Tree.Ratio != 0.6 {
		t.Fatalf("expected root ratio 0.6, got %v", view.Tree.Ratio)
	}
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"resize", "pane:" + strconv.Itoa(pane1ID), "--delta", "-0.1", "--json"}, &out); err != nil {
		t.Fatalf("layout resize --delta: %v", err)
	}
	_ = json.Unmarshal(out.Bytes(), &view)
	if view.Tree.Ratio != 0.5 {
		t.Fatalf("expected root ratio 0.5 after -0.1 delta, got %v", view.Tree.Ratio)
	}
	err = layoutCmd(ctx, c, "", workDir, []string{"resize", "--ratio", "0.99"}, &out)
	if code, _, _, _ := classifyCLIError(err); code != exitUsage {
		t.Fatalf("resize invalid ratio: exit=%d err=%v, want %d", code, err, exitUsage)
	}

	// 8. Move session as tab collapses its source pane (3 panes -> 2 panes), and move --position bottom splits back to 3.
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"move", s3, s2, "--position", "tab", "--json"}, &out); err != nil {
		t.Fatalf("layout move --position tab: %v", err)
	}
	_ = json.Unmarshal(out.Bytes(), &view)
	if len(view.Panes) != 2 {
		t.Fatalf("expected 2 panes after merging s3 into s2's pane, got %d", len(view.Panes))
	}
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"move", s3, s2, "--position", "bottom", "--json"}, &out); err != nil {
		t.Fatalf("layout move --position bottom: %v", err)
	}
	_ = json.Unmarshal(out.Bytes(), &view)
	if len(view.Panes) != 3 {
		t.Fatalf("expected 3 panes after splitting s3 to bottom, got %d", len(view.Panes))
	}

	// 9. Human-readable `layout show` and `layout show --all --json`.
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, nil, &out); err != nil {
		t.Fatalf("layout (human): %v", err)
	}
	if !strings.Contains(out.String(), "PANE") || !strings.Contains(out.String(), "BOUNDS") {
		t.Fatalf("expected tabular human output, got:\n%s", out.String())
	}
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"show", "--all", "--json"}, &out); err != nil {
		t.Fatalf("layout show --all --json: %v", err)
	}
	var allViews []layoutViewJSON
	if err := json.Unmarshal(out.Bytes(), &allViews); err != nil || len(allViews) == 0 {
		t.Fatalf("expected non-empty layout list, len=%d err=%v", len(allViews), err)
	}
}

type syncEventLineBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	lines   []string
	flushes int
}

func (b *syncEventLineBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	for {
		raw := b.buf.Bytes()
		nl := bytes.IndexByte(raw, '\n')
		if nl < 0 {
			break
		}
		line := string(raw[:nl])
		b.buf.Next(nl + 1)
		if strings.TrimSpace(line) != "" {
			b.lines = append(b.lines, line)
		}
	}
	return n, err
}

func (b *syncEventLineBuffer) Flush() error {
	b.mu.Lock()
	b.flushes++
	b.mu.Unlock()
	return nil
}

func (b *syncEventLineBuffer) snapshot() ([]cliLifecycleEvent, []string, int) {
	b.mu.Lock()
	rawLines := slices.Clone(b.lines)
	flushes := b.flushes
	b.mu.Unlock()

	events := make([]cliLifecycleEvent, 0, len(rawLines))
	for _, l := range rawLines {
		var ev cliLifecycleEvent
		if err := json.Unmarshal([]byte(l), &ev); err == nil {
			events = append(events, ev)
		}
	}
	return events, rawLines, flushes
}

func TestEventsStreamEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}
	c, _ := startTerminalTestDaemon(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	sink := &syncEventLineBuffer{}
	errCh := make(chan error, 1)
	go func() {
		errCh <- eventsCmd(streamCtx, c, "", []string{"--json"}, sink)
	}()

	waitForEvent := func(desc string, match func(ev cliLifecycleEvent, raw string) bool) (cliLifecycleEvent, string) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			evs, raws, _ := sink.snapshot()
			for i, ev := range evs {
				if match(ev, raws[i]) {
					return ev, raws[i]
				}
			}
			time.Sleep(30 * time.Millisecond)
		}
		evs, raws, _ := sink.snapshot()
		t.Fatalf("timed out waiting for event %s; saw %d events:\n%s", desc, len(evs), strings.Join(raws, "\n"))
		return cliLifecycleEvent{}, ""
	}

	// 1. Initial handshake emits daemon.connected as seq=1.
	connEv, _ := waitForEvent("daemon.connected", func(ev cliLifecycleEvent, _ string) bool {
		return ev.Type == "daemon.connected"
	})
	if connEv.Seq != 1 || connEv.NodeID != "term-test-node" || connEv.Daemon == nil || connEv.Daemon.Nodes < 1 {
		t.Fatalf("unexpected daemon.connected event: %+v", connEv)
	}

	workDir := t.TempDir()

	// 2. Session lifecycle: created -> renamed -> exited (exit_code=0) -> removed.
	sZero, err := c.Open(ctx, &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: workDir,
		Args:    []string{"-c", "sleep 0.15; exit 0"},
		Cols:    80,
		Rows:    12,
	})
	if err != nil {
		t.Fatalf("Open sZero: %v", err)
	}
	zeroID := sZero.GetId()
	waitForEvent("session.created (sZero)", func(ev cliLifecycleEvent, _ string) bool {
		return ev.Type == "session.created" && ev.SessionID == zeroID
	})
	zeroExitEv, zeroExitRaw := waitForEvent("session.exited (sZero)", func(ev cliLifecycleEvent, _ string) bool {
		return ev.Type == "session.exited" && ev.SessionID == zeroID
	})
	if zeroExitEv.ExitCode == nil || *zeroExitEv.ExitCode != 0 || !strings.Contains(zeroExitRaw, `"exit_code":0`) {
		t.Fatalf("expected explicit exit_code:0 in NDJSON line, got: %s", zeroExitRaw)
	}

	// 3. Non-zero exit code (7).
	sSeven, err := c.Open(ctx, &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: workDir,
		Args:    []string{"-c", "sleep 0.1; exit 7"},
		Cols:    80,
		Rows:    12,
	})
	if err != nil {
		t.Fatalf("Open sSeven: %v", err)
	}
	sevenID := sSeven.GetId()
	sevenExitEv, _ := waitForEvent("session.exited (exit 7)", func(ev cliLifecycleEvent, _ string) bool {
		return ev.Type == "session.exited" && ev.SessionID == sevenID
	})
	if sevenExitEv.ExitCode == nil || *sevenExitEv.ExitCode != 7 {
		t.Fatalf("expected exit_code=7, got %+v", sevenExitEv.ExitCode)
	}

	// 4. Rename, layout update, and session removal.
	sLive1, err := c.Open(ctx, &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: workDir,
		Args:    []string{"-c", "sleep 30"},
		Cols:    80,
		Rows:    12,
	})
	if err != nil {
		t.Fatalf("Open sLive1: %v", err)
	}
	live1ID := sLive1.GetId()
	sLive2, err := c.Open(ctx, &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: workDir,
		Args:    []string{"-c", "sleep 30"},
		Cols:    80,
		Rows:    12,
	})
	if err != nil {
		t.Fatalf("Open sLive2: %v", err)
	}
	live2ID := sLive2.GetId()
	t.Cleanup(func() {
		kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer kcancel()
		_ = c.Kill(kctx, &protocol.CloseSession{SessionId: zeroID})
		_ = c.Kill(kctx, &protocol.CloseSession{SessionId: sevenID})
		_ = c.Kill(kctx, &protocol.CloseSession{SessionId: live1ID})
		_ = c.Kill(kctx, &protocol.CloseSession{SessionId: live2ID})
	})

	waitForEvent("session.created (sLive1)", func(ev cliLifecycleEvent, _ string) bool {
		return ev.Type == "session.created" && ev.SessionID == live1ID
	})
	if _, err := c.Rename(ctx, &protocol.RenameSession{SessionId: live1ID, Name: "renamed-worker"}); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	renEv, _ := waitForEvent("session.renamed", func(ev cliLifecycleEvent, _ string) bool {
		return ev.Type == "session.renamed" && ev.SessionID == live1ID
	})
	if renEv.Name != "renamed-worker" {
		t.Fatalf("expected name=renamed-worker, got %q", renEv.Name)
	}

	var layoutOut bytes.Buffer
	if err := layoutCmd(ctx, c, "", workDir, []string{"split", "-h", "--target", live1ID, "--session", live2ID, "--json"}, &layoutOut); err != nil {
		t.Fatalf("layout split for event check: %v", err)
	}
	layEv, _ := waitForEvent("layout.updated", func(ev cliLifecycleEvent, _ string) bool {
		return ev.Type == "layout.updated" && ev.Layout != nil && ev.Layout.Kind == "panes"
	})
	if layEv.Layout.Panes != 2 {
		t.Fatalf("expected layout.updated panes=2, got %+v", layEv.Layout)
	}

	if err := c.Kill(ctx, &protocol.CloseSession{SessionId: live2ID}); err != nil {
		t.Fatalf("Kill live2: %v", err)
	}
	waitForEvent("session.removed", func(ev cliLifecycleEvent, _ string) bool {
		return ev.Type == "session.removed" && ev.SessionID == live2ID
	})

	_, rawLines, flushes := sink.snapshot()
	if flushes < len(rawLines) {
		t.Fatalf("expected immediate line flushing on every event: flushes=%d lines=%d", flushes, len(rawLines))
	}

	cancelStream()
	if err := <-errCh; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("eventsCmd stream returned unexpected error: %v", err)
	}

	// 5. Verify --limit / --count and --type / --node filtering plus human output mode.
	var limBuf bytes.Buffer
	if err := eventsCmd(ctx, c, "", []string{"--json", "--type", "daemon.*", "--node", "term-box", "--limit", "1"}, &limBuf); err != nil {
		t.Fatalf("eventsCmd --limit 1: %v", err)
	}
	var singleEv cliLifecycleEvent
	if err := json.Unmarshal(bytes.TrimSpace(limBuf.Bytes()), &singleEv); err != nil || singleEv.Type != "daemon.connected" {
		t.Fatalf("unexpected --limit 1 output: %s (err=%v)", limBuf.String(), err)
	}

	var humanBuf bytes.Buffer
	if err := eventsCmd(ctx, c, "", []string{"--count", "1"}, &humanBuf); err != nil {
		t.Fatalf("eventsCmd human --count 1: %v", err)
	}
	if !strings.Contains(humanBuf.String(), "daemon.connected") {
		t.Fatalf("expected human daemon.connected line, got %q", humanBuf.String())
	}
}

type fakeEventSnapshotSource struct {
	nodes    []*protocol.Node
	sessions []*protocol.SessionInfo
	ws       *protocol.WorkspaceState
}

func (f *fakeEventSnapshotSource) Nodes(context.Context) ([]*protocol.Node, error) {
	return f.nodes, nil
}

func (f *fakeEventSnapshotSource) Sessions(context.Context) ([]*protocol.SessionInfo, error) {
	return f.sessions, nil
}

func (f *fakeEventSnapshotSource) Workspace(context.Context) (*protocol.Workspace, error) {
	return &protocol.Workspace{State: f.ws}, nil
}

func TestEventStateTrackerNodeStatusApprovalTransitions(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	ctx := context.Background()

	local := &protocol.Node{Id: "node-local-1111", Name: "alpha", Version: "0.9.0", Revision: 62}
	src := &fakeEventSnapshotSource{
		nodes: []*protocol.Node{local},
		sessions: []*protocol.SessionInfo{
			{Id: "sess-1", NodeId: local.Id, Agent: "claude", State: protocol.StateRunning, Status: "idle"},
		},
		ws: &protocol.WorkspaceState{},
	}
	tracker := newEventStateTracker(local)
	filter := &eventFilter{}

	evs, err := tracker.step(ctx, src, &protocol.Changed{Nodes: true, Sessions: true, Workspace: true}, true, filter)
	if err != nil || len(evs) != 1 || evs[0].Type != "daemon.connected" {
		t.Fatalf("initial step: got %+v, err=%v", evs, err)
	}

	// Peer node added, then updated, then removed.
	peer := &protocol.Node{Id: "node-peer-2222", Name: "beta", Os: "linux", Arch: "amd64", Link: "direct"}
	src.nodes = []*protocol.Node{local, peer}
	evs, err = tracker.step(ctx, src, &protocol.Changed{Nodes: true}, false, filter)
	if err != nil || len(evs) != 1 || evs[0].Type != "node.added" || evs[0].NodeID != peer.Id {
		t.Fatalf("node.added step: got %+v, err=%v", evs, err)
	}

	peerUpdated := &protocol.Node{Id: "node-peer-2222", Name: "beta-renamed", Os: "linux", Arch: "amd64", Link: "relay"}
	src.nodes = []*protocol.Node{local, peerUpdated}
	evs, err = tracker.step(ctx, src, &protocol.Changed{Nodes: true}, false, filter)
	if err != nil || len(evs) != 1 || evs[0].Type != "node.updated" || evs[0].NodeName != "beta-renamed" {
		t.Fatalf("node.updated step: got %+v, err=%v", evs, err)
	}

	src.nodes = []*protocol.Node{local}
	evs, err = tracker.step(ctx, src, &protocol.Changed{Nodes: true}, false, filter)
	if err != nil || len(evs) != 1 || evs[0].Type != "node.removed" || evs[0].NodeID != peer.Id {
		t.Fatalf("node.removed step: got %+v, err=%v", evs, err)
	}

	// Session status transitions (idle -> working -> waiting with approval requested -> working with approval cleared -> done).
	src.sessions = []*protocol.SessionInfo{
		{Id: "sess-1", NodeId: local.Id, Agent: "claude", State: protocol.StateRunning, Status: "working"},
	}
	evs, err = tracker.step(ctx, src, &protocol.Changed{Sessions: true}, false, filter)
	if err != nil || len(evs) != 1 || evs[0].Type != "session.status" || evs[0].Status != "working" || evs[0].PreviousStatus != "idle" {
		t.Fatalf("idle->working step: got %+v, err=%v", evs, err)
	}

	src.sessions = []*protocol.SessionInfo{
		{
			Id:     "sess-1",
			NodeId: local.Id,
			Agent:  "claude",
			State:  protocol.StateRunning,
			Status: "waiting",
			Approval: &protocol.Approval{
				Id:     "app-1",
				Kind:   "command",
				Tool:   "Bash",
				Detail: "rm -rf build/",
			},
		},
	}
	evs, err = tracker.step(ctx, src, &protocol.Changed{Sessions: true}, false, filter)
	if err != nil || len(evs) != 2 {
		t.Fatalf("working->waiting+approval step: got %+v, err=%v", evs, err)
	}
	if evs[0].Type != "session.status" || evs[0].Status != "waiting" {
		t.Fatalf("expected session.status=waiting first, got %+v", evs[0])
	}
	if evs[1].Type != "session.approval" || evs[1].Approval == nil || evs[1].Approval.Action != "requested" || evs[1].Approval.Tool != "Bash" || evs[1].Approval.Detail != "rm -rf build/" {
		t.Fatalf("expected session.approval requested, got %+v", evs[1])
	}

	// Approval cleared and session transitions to done.
	src.sessions = []*protocol.SessionInfo{
		{Id: "sess-1", NodeId: local.Id, Agent: "claude", State: protocol.StateRunning, Status: "done"},
	}
	evs, err = tracker.step(ctx, src, &protocol.Changed{Sessions: true}, false, filter)
	if err != nil || len(evs) != 2 {
		t.Fatalf("approval cleared + done step: got %+v, err=%v", evs, err)
	}
	if evs[0].Type != "session.approval" || evs[0].Approval == nil || evs[0].Approval.Action != "cleared" {
		t.Fatalf("expected session.approval cleared, got %+v", evs[0])
	}
	if evs[1].Type != "session.status" || evs[1].Status != "done" || evs[1].PreviousStatus != "waiting" {
		t.Fatalf("expected session.status=done, got %+v", evs[1])
	}
}

func TestStandardizedJSONListsAndExitCodes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}
	c, sock := startTerminalTestDaemon(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	// 1. `mako ls --json` returns `[]` when empty and structured entries when populated.
	var out, errBuf bytes.Buffer
	if err := listSessionsCmd(ctx, c, []string{"--json"}, &out); err != nil {
		t.Fatalf("ls --json (empty): %v", err)
	}
	var sessions []cliSessionJSON
	if err := json.Unmarshal(out.Bytes(), &sessions); err != nil || len(sessions) != 0 {
		t.Fatalf("expected empty JSON array [], got %s (err=%v)", out.String(), err)
	}

	workDir := t.TempDir()
	info, err := c.Open(ctx, &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Name:    "json-check",
		Project: workDir,
		Args:    []string{"-c", "sleep 30"},
		Cols:    80,
		Rows:    12,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer kcancel()
		_ = c.Kill(kctx, &protocol.CloseSession{SessionId: info.GetId()})
	})

	out.Reset()
	if err := listSessionsCmd(ctx, c, []string{"--json"}, &out); err != nil {
		t.Fatalf("ls --json (populated): %v", err)
	}
	if err := json.Unmarshal(out.Bytes(), &sessions); err != nil || len(sessions) != 1 || sessions[0].ID != info.GetId() || sessions[0].Name != "json-check" {
		t.Fatalf("unexpected ls --json payload: %s (err=%v)", out.String(), err)
	}

	// 2. `mako nodes --json`
	out.Reset()
	if err := listNodesCmd(ctx, c, []string{"--json"}, &out, &errBuf); err != nil {
		t.Fatalf("nodes --json: %v", err)
	}
	var nodes []cliNodeJSON
	if err := json.Unmarshal(out.Bytes(), &nodes); err != nil || len(nodes) != 1 || nodes[0].ID != "term-test-node" {
		t.Fatalf("unexpected nodes --json payload: %s (err=%v)", out.String(), err)
	}

	// 3. `mako agents --json` (deterministic even on clean CI hosts with no agent CLIs on PATH)
	enabledTrue := true
	cfgWithAgents := &config.Config{
		Agents: map[string]agentspec.Agent{
			"custom": {
				Command: []string{"sh"},
				Enabled: &enabledTrue,
				Profiles: []agentspec.Profile{
					{Name: "fast"},
				},
			},
		},
	}
	out.Reset()
	if err := listAgentsCmd(cfgWithAgents, []string{"--json"}, &out); err != nil {
		t.Fatalf("agents --json: %v", err)
	}
	var agents []cliAgentTargetJSON
	if err := json.Unmarshal(out.Bytes(), &agents); err != nil {
		t.Fatalf("unmarshal agents --json payload %s: %v", out.String(), err)
	}
	var gotTargets []string
	for _, a := range agents {
		gotTargets = append(gotTargets, a.Target)
	}
	if !slices.Contains(gotTargets, "custom") || !slices.Contains(gotTargets, "custom:fast") {
		t.Fatalf("expected custom and custom:fast in agents --json, got %v", gotTargets)
	}

	// 4. `mako daemon status --json` and `mako daemon --json`
	out.Reset()
	if err := daemonCmd([]string{"status", "--json"}, sock, &out, &errBuf); err != nil {
		t.Fatalf("daemon status --json: %v", err)
	}
	var dStatus map[string]any
	if err := json.Unmarshal(out.Bytes(), &dStatus); err != nil || dStatus["status"] != "running" || dStatus["reachable"] != true || dStatus["node_id"] != "term-test-node" {
		t.Fatalf("unexpected daemon status --json: %s (err=%v)", out.String(), err)
	}
	out.Reset()
	if err := daemonCmd([]string{"--json"}, sock, &out, &errBuf); err != nil {
		t.Fatalf("daemon --json: %v", err)
	}

	// 4b. `mako projects --json` and `mako projects list --json`
	captureStdout := func(fn func() error) (string, error) {
		orig := os.Stdout
		r, w, perr := os.Pipe()
		if perr != nil {
			t.Fatalf("os.Pipe: %v", perr)
		}
		os.Stdout = w
		ferr := fn()
		_ = w.Close()
		os.Stdout = orig
		raw, _ := io.ReadAll(r)
		_ = r.Close()
		return string(raw), ferr
	}
	projRaw, err := captureStdout(func() error {
		return projectsCmd(ctx, c, cfg, "", []string{"list", "--json"})
	})
	if err != nil {
		t.Fatalf("projects list --json: %v", err)
	}
	var projItems []map[string]any
	if err := json.Unmarshal([]byte(projRaw), &projItems); err != nil {
		t.Fatalf("unexpected projects list --json output %q: %v", projRaw, err)
	}
	if _, err := captureStdout(func() error {
		return projectsCmd(ctx, c, cfg, "", []string{"--json"})
	}); err != nil {
		t.Fatalf("projects --json: %v", err)
	}

	// 5. Standardized exit codes & JSON error rendering on stderr.
	checkRenderedError := func(name string, inErr error, wantExit int, wantCode string) {
		t.Helper()
		var stderr bytes.Buffer
		gotExit := renderCLIError(&stderr, inErr, true)
		if gotExit != wantExit {
			t.Fatalf("%s: exit=%d, want %d (err=%v)", name, gotExit, wantExit, inErr)
		}
		if wantExit == exitOK || wantCode == "" {
			if stderr.Len() != 0 {
				t.Fatalf("%s: expected quiet stderr, got %s", name, stderr.String())
			}
			return
		}
		var payload cliJSONError
		if uerr := json.Unmarshal(bytes.TrimSpace(stderr.Bytes()), &payload); uerr != nil {
			t.Fatalf("%s: invalid JSON error %q: %v", name, stderr.String(), uerr)
		}
		if payload.Code != wantCode || payload.ExitCode != wantExit || payload.Error == "" {
			t.Fatalf("%s: unexpected JSON error payload %+v (want code=%q exit=%d)", name, payload, wantCode, wantExit)
		}
	}

	checkRenderedError("nil", nil, exitOK, "")
	checkRenderedError("flag.ErrHelp", flag.ErrHelp, exitOK, "")
	checkRenderedError("operational", errors.New("boom"), exitOperational, errCodeOperational)
	checkRenderedError("bad flag", listSessionsCmd(ctx, c, []string{"--bogus"}, &out), exitUsage, errCodeUsage)
	checkRenderedError("unknown layout sub", layoutCmd(ctx, c, "", workDir, []string{"frobnicate"}, &out), exitUsage, errCodeUsage)
	checkRenderedError("unknown node", func() error { _, e := findNode(ctx, c, "missing-node"); return e }(), exitNotFound, errCodeNotFound)
	checkRenderedError("unknown session", sendCmd(ctx, c, "", []string{"missing-session", "hi"}, strings.NewReader(""), &errBuf), exitNotFound, errCodeNotFound)
	checkRenderedError("unknown space", layoutCmd(ctx, c, "", workDir, []string{"show", "--space", "missing-space"}, &out), exitNotFound, errCodeNotFound)
	checkRenderedError("wait timeout", &exitCodeError{code: exitWaitTimeout, msg: "wait timed out"}, exitWaitTimeout, errCodeTimeout)
	checkRenderedError("child exit code 7 (quiet)", &exitCodeError{code: 7}, 7, "")

	// Unreachable daemon returns exit code 4 (daemon_unreachable).
	missingSock := filepath.Join(t.TempDir(), "missing.sock")
	unreachErr := run([]string{"ls", "--json"}, missingSock, false, "", "", false, "", false, false, nil)
	checkRenderedError("daemon unreachable", unreachErr, exitUnreachable, errCodeUnreachable)
}

func TestCompletionLayoutAndEvents(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	// `mako layout <TAB>` lists all 7 layout subcommands.
	subs := itemValues(complete([]string{"layout"}, ""))
	for _, want := range []string{"show", "split", "focus", "zoom", "move", "swap", "resize"} {
		if !slices.Contains(subs, want) {
			t.Fatalf("layout subcommands %v missing %q", subs, want)
		}
	}

	// `mako layout focus <TAB>` suggests directional targets.
	dirs := itemValues(complete([]string{"layout", "focus"}, ""))
	for _, want := range []string{"left", "right", "up", "down", "next", "prev"} {
		if !slices.Contains(dirs, want) {
			t.Fatalf("layout focus targets %v missing %q", dirs, want)
		}
	}

	// `mako layout move a b --position <TAB>` suggests move positions.
	positions := itemValues(complete([]string{"layout", "move", "a", "b", "--position"}, ""))
	for _, want := range []string{"left", "right", "top", "bottom", "tab"} {
		if !slices.Contains(positions, want) {
			t.Fatalf("layout move --position %v missing %q", positions, want)
		}
	}

	// `mako events -<TAB>` suggests all event flags.
	evFlags := itemValues(complete([]string{"events"}, "-"))
	for _, want := range []string{"--json", "--type", "--session", "--node", "--limit", "--count"} {
		if !slices.Contains(evFlags, want) {
			t.Fatalf("events flags %v missing %q", evFlags, want)
		}
	}
}

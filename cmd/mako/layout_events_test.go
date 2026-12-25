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
	"github.com/ironpark/mako/internal/wire/transport"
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
	nodes         []*protocol.Node
	sessions      []*protocol.SessionInfo
	ws            *protocol.WorkspaceState
	remoteWS      map[string]*protocol.WorkspaceState
	remoteWSErr   map[string]error
	remoteWSCalls map[string]int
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

func (f *fakeEventSnapshotSource) WorkspaceOf(_ context.Context, node string) (*protocol.Workspace, error) {
	if f.remoteWSCalls != nil {
		f.remoteWSCalls[node]++
	}
	if f.remoteWSErr != nil {
		if err, ok := f.remoteWSErr[node]; ok && err != nil {
			return nil, err
		}
	}
	if f.remoteWS != nil {
		if st, ok := f.remoteWS[node]; ok {
			return &protocol.Workspace{State: st}, nil
		}
	}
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

func TestLayoutZoomClearsOnFocusMoveAndInSessionDefaultFocus(t *testing.T) {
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

	s1 := openShell("one")
	s2 := openShell("two")
	s3 := openShell("three")

	var out bytes.Buffer
	if err := layoutCmd(ctx, c, "", workDir, []string{"split", "-h", "--target", s1, "--session", s2, "--json"}, &out); err != nil {
		t.Fatalf("split s1/s2: %v", err)
	}
	var view layoutViewJSON
	if err := json.Unmarshal(out.Bytes(), &view); err != nil {
		t.Fatalf("unmarshal split: %v", err)
	}
	pane1 := view.Panes[0].ID
	pane2 := view.Panes[1].ID

	// Finding 1: Zooming pane 1 then focusing pane 2 clears Zoomed so pane 2 is not hidden.
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"zoom", "--on", strconv.Itoa(pane1), "--json"}, &out); err != nil {
		t.Fatalf("zoom --on pane1: %v", err)
	}
	_ = json.Unmarshal(out.Bytes(), &view)
	if !view.Zoomed || view.ZoomedPane != pane1 {
		t.Fatalf("expected pane %d zoomed, got zoomed=%v pane=%d", pane1, view.Zoomed, view.ZoomedPane)
	}

	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"focus", strconv.Itoa(pane2), "--json"}, &out); err != nil {
		t.Fatalf("focus pane2: %v", err)
	}
	_ = json.Unmarshal(out.Bytes(), &view)
	if view.Zoomed || view.ZoomedPane != 0 || view.FocusedPane != pane2 {
		t.Fatalf("focusing pane %d should clear zoom: got zoomed=%v zoomed_pane=%d focused=%d", pane2, view.Zoomed, view.ZoomedPane, view.FocusedPane)
	}

	// Zoom pane 1 again, then `layout move` s3 into pane 2 -> clears Zoomed.
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"zoom", "--on", strconv.Itoa(pane1), "--json"}, &out); err != nil {
		t.Fatalf("re-zoom pane1: %v", err)
	}
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"move", s3, strconv.Itoa(pane2), "--position", "bottom", "--json"}, &out); err != nil {
		t.Fatalf("move s3 to pane2 bottom: %v", err)
	}
	_ = json.Unmarshal(out.Bytes(), &view)
	if view.Zoomed || view.ZoomedPane != 0 {
		t.Fatalf("layout move should clear zoom: got zoomed=%v zoomed_pane=%d", view.Zoomed, view.ZoomedPane)
	}

	// Finding 7: When MAKO_SESSION_ID is set to s1 (in pane 1), while persisted root.Focused is pane 2,
	// in-session default pane selection targets pane 1, whereas explicit `layout focus <pane2>` still reports focused_pane == pane2.
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"focus", strconv.Itoa(pane2), "--json"}, &out); err != nil {
		t.Fatalf("focus pane2 before env check: %v", err)
	}

	t.Setenv("AGENT_MAKO_SESSION", "")
	t.Setenv("MAKO_SESSION", "")
	t.Setenv("MAKO_SESSION_ID", s1)
	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"zoom", "--on", "--json"}, &out); err != nil {
		t.Fatalf("in-session zoom --on: %v", err)
	}
	_ = json.Unmarshal(out.Bytes(), &view)
	if !view.Zoomed || view.ZoomedPane != pane1 {
		t.Fatalf("expected MAKO_SESSION_ID=%s (pane %d) to win default target over persisted focus (pane %d), got zoomed_pane=%d", s1, pane1, pane2, view.ZoomedPane)
	}

	out.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"focus", strconv.Itoa(pane2), "--json"}, &out); err != nil {
		t.Fatalf("explicit focus pane2 with MAKO_SESSION_ID set: %v", err)
	}
	_ = json.Unmarshal(out.Bytes(), &view)
	if view.FocusedPane != pane2 || view.Zoomed {
		t.Fatalf("expected explicit focus to report focused_pane=%d and unzoomed, got focused=%d zoomed=%v", pane2, view.FocusedPane, view.Zoomed)
	}
}

func TestLayoutConcurrentMutationsPreserveUpdatesViaCAS(t *testing.T) {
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

	s1 := openShell("cas-1")
	s2 := openShell("cas-2")
	extra := []string{
		openShell("cas-3"),
		openShell("cas-4"),
		openShell("cas-5"),
		openShell("cas-6"),
	}

	var initOut bytes.Buffer
	if err := layoutCmd(ctx, c, "", workDir, []string{"split", "-h", "--ratio", "0.5", "--target", s1, "--session", s2, "--json"}, &initOut); err != nil {
		t.Fatalf("initial split: %v", err)
	}
	var view layoutViewJSON
	if err := json.Unmarshal(initOut.Bytes(), &view); err != nil {
		t.Fatalf("unmarshal initial split: %v", err)
	}
	pane1 := view.Panes[0].ID
	pane2 := view.Panes[1].ID

	// Verify daemon rejects a stale CAS clock with protocol.CodeChanged.
	staleErr := savePaneLayout(ctx, c, "", "all|", workspace.NewPaneTree(), nil, &protocol.HLC{})
	var coded *protocol.CodedError
	if !errors.As(staleErr, &coded) || coded.Code != protocol.CodeChanged {
		t.Fatalf("expected stale layout CAS write to fail with code %q, got %v", protocol.CodeChanged, staleErr)
	}

	// 1. Concurrent resize (0.7) + focus (pane1) must preserve BOTH ratio=0.7 and focused_pane=pane1.
	start := make(chan struct{})
	errCh := make(chan error, 2)
	go func() {
		<-start
		var b bytes.Buffer
		errCh <- layoutCmd(ctx, c, "", workDir, []string{"resize", "pane:" + strconv.Itoa(pane1), "--ratio", "0.7", "--json"}, &b)
	}()
	go func() {
		<-start
		var b bytes.Buffer
		errCh <- layoutCmd(ctx, c, "", workDir, []string{"focus", strconv.Itoa(pane1), "--json"}, &b)
	}()
	close(start)
	for range 2 {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent resize/focus error: %v", err)
		}
	}

	var checkBuf bytes.Buffer
	if err := layoutCmd(ctx, c, "", workDir, []string{"show", "--json"}, &checkBuf); err != nil {
		t.Fatalf("show after concurrent resize+focus: %v", err)
	}
	if err := json.Unmarshal(checkBuf.Bytes(), &view); err != nil {
		t.Fatalf("unmarshal show: %v", err)
	}
	if view.Tree == nil || view.Tree.Ratio != 0.7 || view.FocusedPane != pane1 {
		t.Fatalf("lost concurrent update: ratio=%v (want 0.7), focused=%d (want %d; pane2=%d)", view.Tree.Ratio, view.FocusedPane, pane1, pane2)
	}

	// 2. Four concurrent `layout split --session` mutations must all land without losing any pane.
	splitStart := make(chan struct{})
	splitErrs := make(chan error, len(extra))
	for _, sid := range extra {
		go func(sessionID string) {
			<-splitStart
			var b bytes.Buffer
			splitErrs <- layoutCmd(ctx, c, "", workDir, []string{"split", "-v", "--target", s1, "--session", sessionID, "--json"}, &b)
		}(sid)
	}
	close(splitStart)
	for range extra {
		if err := <-splitErrs; err != nil {
			t.Fatalf("concurrent split error: %v", err)
		}
	}

	checkBuf.Reset()
	if err := layoutCmd(ctx, c, "", workDir, []string{"show", "--json"}, &checkBuf); err != nil {
		t.Fatalf("show after concurrent splits: %v", err)
	}
	if err := json.Unmarshal(checkBuf.Bytes(), &view); err != nil {
		t.Fatalf("unmarshal show after splits: %v", err)
	}
	if len(view.Panes) != 2+len(extra) {
		t.Fatalf("expected %d panes after concurrent splits, got %d", 2+len(extra), len(view.Panes))
	}
	var allTabs []string
	for _, p := range view.Panes {
		allTabs = append(allTabs, p.Tabs...)
	}
	for _, want := range append([]string{s1, s2}, extra...) {
		if !slices.Contains(allTabs, want) {
			t.Fatalf("missing session %s after concurrent splits; tabs=%v", want, allTabs)
		}
	}
}

func TestLayoutSeedingFiltersByProjectAndSpaceAndSplitRollsBackOnSaveFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}
	c, _ := startTerminalTestDaemon(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	alphaDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks alphaDir: %v", err)
	}
	betaDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks betaDir: %v", err)
	}

	// Register custom spaces space-a and space-b, then projects alpha (in SpaceA) and beta (in SpaceB).
	spacesDelta := &protocol.WorkspaceState{
		DefaultSpace: &protocol.StringReg{Value: "space-a"},
		Spaces: map[string]*protocol.SpaceEntry{
			"space-a": {
				Id:        "space-a",
				CreatedAt: &protocol.HLC{WallTime: 1},
				Name:      &protocol.StringReg{Value: "SpaceA"},
				Rank:      &protocol.StringReg{Value: "a"},
			},
			"space-b": {
				Id:        "space-b",
				CreatedAt: &protocol.HLC{WallTime: 1},
				Name:      &protocol.StringReg{Value: "SpaceB"},
				Rank:      &protocol.StringReg{Value: "b"},
			},
		},
	}
	if _, err := c.SetWorkspace(ctx, &protocol.Workspace{State: spacesDelta}); err != nil {
		t.Fatalf("SetWorkspace spaces: %v", err)
	}

	ws, err := c.Workspace(ctx)
	if err != nil {
		t.Fatalf("Workspace: %v", err)
	}
	planAlpha, err := workspace.PlanProjectAdd(ws.GetState(), workspace.ProjectAddOptions{
		NodeID:     c.Node().GetId(),
		Path:       alphaDir,
		CustomName: "alpha",
		SpaceRef:   "SpaceA",
	})
	if err != nil {
		t.Fatalf("PlanProjectAdd alpha: %v", err)
	}
	if _, err := c.SetWorkspace(ctx, &protocol.Workspace{State: planAlpha.Delta}); err != nil {
		t.Fatalf("SetWorkspace alpha: %v", err)
	}
	ws, err = c.Workspace(ctx)
	if err != nil {
		t.Fatalf("Workspace after alpha: %v", err)
	}
	planBeta, err := workspace.PlanProjectAdd(ws.GetState(), workspace.ProjectAddOptions{
		NodeID:     c.Node().GetId(),
		Path:       betaDir,
		CustomName: "beta",
		SpaceRef:   "SpaceB",
	})
	if err != nil {
		t.Fatalf("PlanProjectAdd beta: %v", err)
	}
	if _, err := c.SetWorkspace(ctx, &protocol.Workspace{State: planBeta.Delta}); err != nil {
		t.Fatalf("SetWorkspace beta: %v", err)
	}

	openIn := func(dir, name string) string {
		t.Helper()
		info, err := c.Open(ctx, &protocol.OpenSession{
			Agent:   agentspec.ShellName,
			Name:    name,
			Project: dir,
			Args:    []string{"-c", "sleep 30"},
			Cols:    80,
			Rows:    24,
		})
		if err != nil {
			t.Fatalf("Open(%s): %v", name, err)
		}
		sid := info.GetId()
		t.Cleanup(func() {
			kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer kcancel()
			_ = c.Kill(kctx, &protocol.CloseSession{SessionId: sid})
		})
		return sid
	}
	sAlpha := openIn(alphaDir, "alpha-sess")
	sBeta := openIn(betaDir, "beta-sess")

	// Finding 6: Unpersisted project:alpha layout seeds ONLY sAlpha (never sBeta).
	var out bytes.Buffer
	if err := layoutCmd(ctx, c, "", alphaDir, []string{"show", "--context", "project:alpha", "--json"}, &out); err != nil {
		t.Fatalf("show project:alpha: %v", err)
	}
	var view layoutViewJSON
	if err := json.Unmarshal(out.Bytes(), &view); err != nil {
		t.Fatalf("unmarshal project:alpha: %v", err)
	}
	if len(view.Panes) != 1 || !slices.Equal(view.Panes[0].Tabs, []string{sAlpha}) {
		t.Fatalf("expected project:alpha to seed only [%s], got %v (sBeta=%s)", sAlpha, view.Panes[0].Tabs, sBeta)
	}

	// Unpersisted SpaceB layout seeds ONLY sBeta (never sAlpha).
	out.Reset()
	if err := layoutCmd(ctx, c, "", betaDir, []string{"show", "--space", "SpaceB", "--json"}, &out); err != nil {
		t.Fatalf("show SpaceB: %v", err)
	}
	if err := json.Unmarshal(out.Bytes(), &view); err != nil {
		t.Fatalf("unmarshal SpaceB: %v", err)
	}
	if len(view.Panes) != 1 || !slices.Equal(view.Panes[0].Tabs, []string{sBeta}) {
		t.Fatalf("expected SpaceB to seed only [%s], got %v", sBeta, view.Panes[0].Tabs)
	}

	// Kept in SpaceB, sAlpha is seeded there, not with its project in SpaceA.
	keep := func(e *protocol.ElementMeta) {
		t.Helper()
		if _, err := c.SetWorkspace(ctx, &protocol.Workspace{State: &protocol.WorkspaceState{Spaces: map[string]*protocol.SpaceEntry{
			"space-b": {Sessions: map[string]*protocol.ElementMeta{workspace.SessionKey(c.Node().GetId(), sAlpha): e}},
		}}}); err != nil {
			t.Fatalf("SetWorkspace kept: %v", err)
		}
	}
	keep(&protocol.ElementMeta{AddedAt: &protocol.HLC{Logical: 1}})
	for space, want := range map[string][]string{"SpaceA": nil, "SpaceB": {sAlpha, sBeta}} {
		out.Reset()
		view = layoutViewJSON{}
		if err := layoutCmd(ctx, c, "", betaDir, []string{"show", "--space", space, "--json"}, &out); err != nil {
			t.Fatalf("show %s: %v", space, err)
		}
		if err := json.Unmarshal(out.Bytes(), &view); err != nil {
			t.Fatalf("unmarshal %s: %v", space, err)
		}
		if got := slices.Sorted(slices.Values(view.Panes[0].Tabs)); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
			t.Fatalf("%s seeds %v, want %v", space, got, want)
		}
	}
	keep(&protocol.ElementMeta{RemovedAt: &protocol.HLC{Logical: 1}})

	// Finding 11 (P2.2): If saving the layout fails during `layout split` auto-spawn,
	// the newly spawned shell session is closed/rolled back rather than leaked.
	testSavePaneLayoutHook = func(string) error {
		return errors.New("injected layout save failure")
	}
	t.Cleanup(func() {
		testSavePaneLayoutHook = nil
	})

	out.Reset()
	err = layoutCmd(ctx, c, "", alphaDir, []string{"split", "-h", "--space", "SpaceA", "--target", sAlpha, "--json"}, &out)
	if err == nil || !strings.Contains(err.Error(), "injected layout save failure") {
		t.Fatalf("expected injected layout save failure, got %v", err)
	}
	testSavePaneLayoutHook = nil

	deadline := time.Now().Add(5 * time.Second)
	for {
		sessions, sErr := c.Sessions(ctx)
		if sErr != nil {
			t.Fatalf("Sessions: %v", sErr)
		}
		var running []string
		for _, s := range sessions {
			if s.GetState() == protocol.StateRunning || s.GetState() == protocol.StateStarting {
				running = append(running, s.GetId())
			}
		}
		slices.Sort(running)
		want := []string{sAlpha, sBeta}
		slices.Sort(want)
		if slices.Equal(running, want) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("auto-spawned session was leaked after failed layout split: running=%v, want=%v", running, want)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Finding 8: resolveSplitSpawnLocation preserves unexpanded `~/repo` on SSH nodes.
	sshSessions := []*protocol.SessionInfo{
		{Id: "ssh-1", NodeId: "ssh:deadbeef1234", Project: "/remote/work"},
	}
	gotNode, gotProj, err := resolveSplitSpawnLocation(c, "", "~/remote-repo", &workspace.PaneGroup{Active: "ssh-1"}, sshSessions)
	if err != nil {
		t.Fatalf("resolveSplitSpawnLocation ssh active tab: %v", err)
	}
	if gotNode != "ssh:deadbeef1234" || gotProj != "~/remote-repo" {
		t.Fatalf("expected SSH project ~/remote-repo unexpanded, got node=%q proj=%q", gotNode, gotProj)
	}
	gotNode, gotProj, err = resolveSplitSpawnLocation(c, "ssh:deadbeef1234", "~/remote-repo", nil, nil)
	if err != nil || gotNode != "ssh:deadbeef1234" || gotProj != "~/remote-repo" {
		t.Fatalf("expected explicit SSH node project ~/remote-repo unexpanded, got node=%q proj=%q err=%v", gotNode, gotProj, err)
	}
}

func TestEventsAmbiguousPrefixExactResolutionAndRemoteNodeWorkspace(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	ctx := context.Background()

	local := &protocol.Node{Id: "node-local-1111", Name: "alpha"}
	remote1 := &protocol.Node{Id: "node-peer-2222", Name: "prod-east"}
	remote2 := &protocol.Node{Id: "node-peer-2299", Name: "prod-west"}

	// Finding 3a: Ambiguous --node ID prefix (or duplicate node name) fails upfront with exit code 2 (usage_error).
	ambigNodeSrc := &fakeEventSnapshotSource{
		nodes: []*protocol.Node{local, remote1, remote2},
		ws:    &protocol.WorkspaceState{},
	}
	tracker := newEventStateTracker(local)
	_, err := tracker.step(ctx, ambigNodeSrc, &protocol.Changed{Nodes: true}, true, &eventFilter{nodeRef: "node-peer-22"})
	if code, errCode, _, _ := classifyCLIError(err); code != exitUsage || errCode != errCodeUsage {
		t.Fatalf("ambiguous --node prefix: got (%d, %q, %v), want (%d, %q)", code, errCode, err, exitUsage, errCodeUsage)
	}

	// Finding 3b: Ambiguous --session prefix fails upfront with exit code 2 (usage_error).
	ambigSessSrc := &fakeEventSnapshotSource{
		nodes: []*protocol.Node{local},
		sessions: []*protocol.SessionInfo{
			{Id: "abc-1111", NodeId: local.Id, State: protocol.StateRunning},
			{Id: "abc-2222", NodeId: local.Id, State: protocol.StateRunning},
		},
		ws: &protocol.WorkspaceState{},
	}
	tracker = newEventStateTracker(local)
	_, err = tracker.step(ctx, ambigSessSrc, &protocol.Changed{Nodes: true, Sessions: true}, true, &eventFilter{sessionRef: "abc"})
	if code, errCode, _, _ := classifyCLIError(err); code != exitUsage || errCode != errCodeUsage {
		t.Fatalf("ambiguous --session prefix: got (%d, %q, %v), want (%d, %q)", code, errCode, err, exitUsage, errCodeUsage)
	}

	// Finding 3c: Once --session "abc" uniquely resolves to "abc-1111", a later session "abc-2222"
	// must NOT leak through raw prefix fallback.
	uniqueSrc := &fakeEventSnapshotSource{
		nodes: []*protocol.Node{local},
		sessions: []*protocol.SessionInfo{
			{Id: "abc-1111", NodeId: local.Id, Agent: "claude", State: protocol.StateRunning, Status: "idle"},
		},
		ws: &protocol.WorkspaceState{},
	}
	tracker = newEventStateTracker(local)
	sessFilter := &eventFilter{sessionRef: "abc"}
	if _, err := tracker.step(ctx, uniqueSrc, &protocol.Changed{Nodes: true, Sessions: true, Workspace: true}, true, sessFilter); err != nil {
		t.Fatalf("initial unique session step: %v", err)
	}
	if sessFilter.sessionID != "abc-1111" {
		t.Fatalf("expected sessionID resolved to abc-1111, got %q", sessFilter.sessionID)
	}

	uniqueSrc.sessions = []*protocol.SessionInfo{
		{Id: "abc-1111", NodeId: local.Id, Agent: "claude", State: protocol.StateRunning, Status: "working"},
		{Id: "abc-2222", NodeId: local.Id, Agent: "claude", State: protocol.StateRunning, Status: "working"},
	}
	evs, err := tracker.step(ctx, uniqueSrc, &protocol.Changed{Sessions: true}, false, sessFilter)
	if err != nil {
		t.Fatalf("second step with sibling prefix session: %v", err)
	}
	var matched []cliLifecycleEvent
	for _, ev := range evs {
		if sessFilter.matches(ev) {
			matched = append(matched, ev)
		}
	}
	if len(matched) != 1 || matched[0].SessionID != "abc-1111" || matched[0].Type != "session.status" {
		t.Fatalf("expected only event for abc-1111 (no prefix leak from abc-2222), got %+v", matched)
	}

	// Finding 11 (P2.3): `--node <remote>` watches/fetches the target remote node's workspace
	// and stamps `layout.updated` with the remote node's ID and name.
	remoteSrc := &fakeEventSnapshotSource{
		nodes: []*protocol.Node{local, remote1},
		ws:    &protocol.WorkspaceState{},
		remoteWS: map[string]*protocol.WorkspaceState{
			remote1.Id: {},
		},
	}
	remoteTracker := newEventStateTracker(local)
	remoteFilter := &eventFilter{nodeRef: "prod-east"}
	if _, err := remoteTracker.step(ctx, remoteSrc, &protocol.Changed{Nodes: true, Sessions: true, Workspace: true}, true, remoteFilter); err != nil {
		t.Fatalf("initial remote step: %v", err)
	}
	baseTree := workspace.NewPaneTree()
	baseTree.Groups()[0].Tabs = []string{"r-sess-1"}
	baseTree.Groups()[0].Active = "r-sess-1"
	splitTree, _, err := workspace.SplitPane(baseTree, 1, []string{"r-sess-2"}, "r-sess-2", workspace.PaneEdgeRight, 0.5)
	if err != nil {
		t.Fatalf("SplitPane: %v", err)
	}
	docBytes, err := workspace.MarshalPaneTree(splitTree)
	if err != nil {
		t.Fatalf("MarshalPaneTree: %v", err)
	}
	remoteSrc.remoteWS[remote1.Id] = &protocol.WorkspaceState{
		Layouts: map[string]*protocol.LayoutEntry{
			"all|": {Doc: docBytes},
		},
	}
	evs, err = remoteTracker.step(ctx, remoteSrc, &protocol.Changed{Workspace: true}, false, remoteFilter)
	if err != nil {
		t.Fatalf("remote layout update step: %v", err)
	}
	if len(evs) != 1 || !remoteFilter.matches(evs[0]) || evs[0].Type != "layout.updated" || evs[0].NodeID != remote1.Id || evs[0].NodeName != remote1.Name || evs[0].Layout == nil || evs[0].Layout.Panes != 2 {
		t.Fatalf("expected layout.updated stamped with remote node %s (%s) and matching remoteFilter, got %+v", remote1.Id, remote1.Name, evs)
	}
}

func TestHelpOutputOfflineHelpExitCodeClassificationAndCleanJSONErrors(t *testing.T) {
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

	captureStdout := func(fn func() error) (string, error) {
		t.Helper()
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

	// Finding 4a: Every silent-flagset subcommand prints non-empty Usage text on --help and returns nil.
	helpCases := []struct {
		name string
		run  func(out *bytes.Buffer) error
	}{
		{
			name: "ls --help",
			run:  func(out *bytes.Buffer) error { return listSessionsCmd(ctx, c, []string{"--help"}, out) },
		},
		{
			name: "nodes --help",
			run: func(out *bytes.Buffer) error {
				var e bytes.Buffer
				return listNodesCmd(ctx, c, []string{"--help"}, out, &e)
			},
		},
		{
			name: "agents --help",
			run:  func(out *bytes.Buffer) error { return listAgentsCmd(cfg, []string{"--help"}, out) },
		},
		{
			name: "daemon status --help",
			run: func(out *bytes.Buffer) error {
				var e bytes.Buffer
				return daemonCmd([]string{"status", "--help"}, sock, out, &e)
			},
		},
		{
			name: "whoami --help",
			run: func(out *bytes.Buffer) error {
				var e bytes.Buffer
				return whoamiCmd(ctx, whoamiOptions{daemonAddr: sock}, []string{"--help"}, out, &e)
			},
		},
		{
			name: "routines --help",
			run:  func(out *bytes.Buffer) error { return routinesCmd(ctx, c, "", []string{"--help"}, out) },
		},
		{
			name: "routines add --help",
			run:  func(out *bytes.Buffer) error { return routinesCmd(ctx, c, "", []string{"add", "--help"}, out) },
		},
		{
			name: "routines history --help",
			run:  func(out *bytes.Buffer) error { return routinesCmd(ctx, c, "", []string{"history", "--help"}, out) },
		},
	}
	for _, tc := range helpCases {
		var out bytes.Buffer
		if err := tc.run(&out); err != nil {
			t.Fatalf("%s returned error: %v", tc.name, err)
		}
		if !strings.Contains(out.String(), "Usage:") {
			t.Fatalf("%s printed empty/non-usage output: %q", tc.name, out.String())
		}
	}

	projHelpOut, err := captureStdout(func() error {
		return projectsCmd(ctx, c, cfg, "", []string{"list", "--help"})
	})
	if err != nil || !strings.Contains(projHelpOut, "Usage:") {
		t.Fatalf("projects list --help: out=%q err=%v", projHelpOut, err)
	}

	// Finding 4b: Bare "help" as a positional target or flag value is NOT hijacked as --help.
	var discard bytes.Buffer
	err = layoutCmd(ctx, c, "", t.TempDir(), []string{"focus", "help"}, &discard)
	if code, _, _, _ := classifyCLIError(err); code != exitNotFound {
		t.Fatalf("`layout focus help` should look up target \"help\" and return not_found (3), got code=%d err=%v", code, err)
	}
	err = layoutCmd(ctx, c, "", t.TempDir(), []string{"show", "--space", "help"}, &discard)
	if code, _, _, _ := classifyCLIError(err); code != exitNotFound {
		t.Fatalf("`layout show --space help` should look up space \"help\" and return not_found (3), got code=%d err=%v", code, err)
	}
	if handled, herr := eventsHelpIfRequested([]string{"--session", "help"}, &discard); handled || herr != nil {
		t.Fatalf("`events --session help` must not trigger help: handled=%v err=%v", handled, herr)
	}

	// Finding 4c: Offline `--help` succeeds before dialing a missing daemon,
	// whereas `layout split -h` still treats `-h` as horizontal split and fails with exitUnreachable (4).
	missingSock := filepath.Join(t.TempDir(), "offline.sock")
	for _, args := range [][]string{
		{"layout", "--help"},
		{"layout", "split", "--help"},
		{"layout", "focus", "-h"},
		{"events", "--help"},
		{"ls", "--help"},
		{"nodes", "--help"},
		{"projects", "list", "--help"},
		{"routines", "add", "--help"},
	} {
		outStr, rerr := captureStdout(func() error {
			return run(args, missingSock, false, "", "", false, "", false, false, nil)
		})
		if rerr != nil {
			t.Fatalf("offline %v failed: %v", args, rerr)
		}
		if !strings.Contains(outStr, "Usage:") {
			t.Fatalf("offline %v missing Usage output: %q", args, outStr)
		}
	}
	splitShortHErr := run([]string{"layout", "split", "-h"}, missingSock, false, "", "", false, "", false, false, nil)
	if code, _, _, _ := classifyCLIError(splitShortHErr); code != exitUnreachable {
		t.Fatalf("offline `layout split -h` must treat -h as horizontal split (unreachable=4), got code=%d err=%v", code, splitShortHErr)
	}

	// Finding 5: CodedError("not_found") -> exit 3, while ambiguity ("no single node") and
	// shell/exec "command not found" / "executable file not found" -> exit 1 (operational_error).
	for _, tc := range []struct {
		name     string
		err      error
		wantExit int
		wantCode string
	}{
		{
			name:     "CodedError not_found",
			err:      &protocol.CodedError{Code: "not_found", Message: "session missing"},
			wantExit: exitNotFound,
			wantCode: errCodeNotFound,
		},
		{
			name:     "CodedError not_installed",
			err:      &protocol.CodedError{Code: protocol.CodeNotInstalled, Message: "plugin foo is not installed"},
			wantExit: exitNotFound,
			wantCode: errCodeNotFound,
		},
		{
			name:     "CodedError no_plugin",
			err:      &protocol.CodedError{Code: protocol.CodeNoPlugin, Message: "no such plugin"},
			wantExit: exitNotFound,
			wantCode: errCodeNotFound,
		},
		{
			name:     "ambiguous node error",
			err:      errors.New(`no single node "prod" (2 match)`),
			wantExit: exitOperational,
			wantCode: errCodeOperational,
		},
		{
			name:     "shell command not found",
			err:      errors.New("git: command not found"),
			wantExit: exitOperational,
			wantCode: errCodeOperational,
		},
		{
			name:     "exec file not found",
			err:      errors.New(`exec: "claude": executable file not found in $PATH`),
			wantExit: exitOperational,
			wantCode: errCodeOperational,
		},
	} {
		var stderr bytes.Buffer
		gotExit := renderCLIError(&stderr, tc.err, true)
		if gotExit != tc.wantExit {
			t.Fatalf("%s: got exit %d, want %d (stderr=%s)", tc.name, gotExit, tc.wantExit, stderr.String())
		}
		var payload cliJSONError
		if uerr := json.Unmarshal(bytes.TrimSpace(stderr.Bytes()), &payload); uerr != nil {
			t.Fatalf("%s: invalid JSON stderr %q: %v", tc.name, stderr.String(), uerr)
		}
		if payload.Code != tc.wantCode || payload.ExitCode != tc.wantExit {
			t.Fatalf("%s: got payload %+v, want code=%q exit=%d", tc.name, payload, tc.wantCode, tc.wantExit)
		}
	}

	// Finding 9: `whoami --json --bad` (and other subcommands with --json + invalid flag)
	// never leak plain FlagSet diagnostic/usage text to stderr before renderCLIError's JSON object.
	jsonBadFlagCases := []struct {
		name string
		call func(stdout, stderr *bytes.Buffer) error
	}{
		{
			name: "whoami --json --bad",
			call: func(stdout, stderr *bytes.Buffer) error {
				return whoamiCmd(ctx, whoamiOptions{daemonAddr: sock}, []string{"--json", "--bad"}, stdout, stderr)
			},
		},
		{
			name: "daemon stop --json --bad",
			call: func(stdout, stderr *bytes.Buffer) error {
				return daemonCmd([]string{"stop", "--json", "--bad"}, sock, stdout, stderr)
			},
		},
		{
			name: "terminfo status --json --bad",
			call: func(stdout, stderr *bytes.Buffer) error {
				return terminfoCmd(ctx, []string{"status", "--json", "--bad"}, stdout, stderr)
			},
		},
		{
			name: "capture --json --bad",
			call: func(stdout, stderr *bytes.Buffer) error {
				return captureCmd(ctx, c, "", []string{"--json", "--bad"}, stdout, stderr)
			},
		},
		{
			name: "wait --json --bad",
			call: func(_, stderr *bytes.Buffer) error {
				return waitCmd(ctx, c, "", []string{"--json", "--bad"}, stderr)
			},
		},
	}
	for _, tc := range jsonBadFlagCases {
		var outBuf, errBuf bytes.Buffer
		cmdErr := tc.call(&outBuf, &errBuf)
		if cmdErr == nil {
			t.Fatalf("%s unexpectedly succeeded", tc.name)
		}
		if errBuf.Len() != 0 {
			t.Fatalf("%s wrote plain text to stderr before JSON renderer: %q", tc.name, errBuf.String())
		}
		exitCode := renderCLIError(&errBuf, cmdErr, true)
		if exitCode != exitUsage {
			t.Fatalf("%s: got exit %d, want %d (err=%v)", tc.name, exitCode, exitUsage, cmdErr)
		}
		var payload cliJSONError
		if uerr := json.Unmarshal(bytes.TrimSpace(errBuf.Bytes()), &payload); uerr != nil {
			t.Fatalf("%s: stderr is not a single valid JSON object %q: %v", tc.name, errBuf.String(), uerr)
		}
		if payload.Code != errCodeUsage || payload.ExitCode != exitUsage {
			t.Fatalf("%s: unexpected JSON error payload %+v", tc.name, payload)
		}
	}

	// Inline #6: Daemon/remote operational errors containing " needs a " or " takes a "
	// must NOT be misclassified as exit code 2 (usage_error).
	for _, opMsg := range []string{
		"plugin foo needs a restart",
		"remote service takes a lock",
		"git: repository needs an initial commit",
	} {
		if code, errCode, _, _ := classifyCLIError(errors.New(opMsg)); code != exitOperational || errCode != errCodeOperational {
			t.Fatalf("operational message %q misclassified as (%d, %q), want (%d, %q)", opMsg, code, errCode, exitOperational, errCodeOperational)
		}
	}

	// Inline #10: Stored malformed document `{"First":{},"Second":{}}` must not panic
	// when `mako layout focus <session>` focuses a running session.
	focusDir := t.TempDir()
	focusSess, err := c.Open(ctx, &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Name:    "malformed-doc-sess",
		Project: focusDir,
		Args:    []string{"-c", "sleep 30"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("Open focusSess: %v", err)
	}
	t.Cleanup(func() {
		kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer kcancel()
		_ = c.Kill(kctx, &protocol.CloseSession{SessionId: focusSess.GetId()})
	})
	if _, err := c.SetWorkspace(ctx, &protocol.Workspace{
		State: &protocol.WorkspaceState{
			Layouts: map[string]*protocol.LayoutEntry{
				"all|": {Doc: []byte(`{"First":{},"Second":{}}`)},
			},
		},
	}); err != nil {
		t.Fatalf("SetWorkspace malformed doc: %v", err)
	}
	var focusBuf bytes.Buffer
	if err := layoutCmd(ctx, c, "", focusDir, []string{"focus", focusSess.GetId(), "--json"}, &focusBuf); err != nil {
		t.Fatalf("layout focus on malformed stored doc failed: %v", err)
	}
	var focusView layoutViewJSON
	if err := json.Unmarshal(focusBuf.Bytes(), &focusView); err != nil || focusView.ActiveSession != focusSess.GetId() {
		t.Fatalf("unexpected focus view after malformed doc recovery: %s (err=%v)", focusBuf.String(), err)
	}
}

func TestEventsOmitUnknownExitCodeAndNoNodePrefixFallback(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	ctx := context.Background()

	local := &protocol.Node{Id: "node-local-1111", Name: "alpha"}
	peer1 := &protocol.Node{Id: "node-peer-2222", Name: "beta"}
	peer2 := &protocol.Node{Id: "node-peer-2299", Name: "gamma"}

	// Inline #5 (node side): Once --node "node-peer-22" resolves to "node-peer-2222",
	// a later node "node-peer-2299" must not leak through prefix fallback.
	src := &fakeEventSnapshotSource{
		nodes: []*protocol.Node{local, peer1},
		sessions: []*protocol.SessionInfo{
			{Id: "s-unknown-exit", NodeId: peer1.Id, Agent: "claude", State: protocol.StateRunning},
			{Id: "s-zero-exit", NodeId: peer1.Id, Agent: "claude", State: protocol.StateRunning},
		},
		ws: &protocol.WorkspaceState{},
		remoteWS: map[string]*protocol.WorkspaceState{
			peer1.Id: {},
		},
	}
	tracker := newEventStateTracker(local)
	nodeFilter := &eventFilter{nodeRef: "node-peer-22"}
	if _, err := tracker.step(ctx, src, &protocol.Changed{Nodes: true, Sessions: true, Workspace: true}, true, nodeFilter); err != nil {
		t.Fatalf("initial step: %v", err)
	}
	if nodeFilter.nodeID != peer1.Id {
		t.Fatalf("expected nodeID resolved to %s, got %s", peer1.Id, nodeFilter.nodeID)
	}

	// Add peer2 (same prefix "node-peer-22") and transition both peer1 sessions to exited:
	// - s-unknown-exit has ExitCode == nil (daemon gave none -> must omit exit_code, matching ls --json)
	// - s-zero-exit has ExitCode == &0 (explicit 0 -> must emit exit_code: 0)
	zero := int64(0)
	src.nodes = []*protocol.Node{local, peer1, peer2}
	src.sessions = []*protocol.SessionInfo{
		{Id: "s-unknown-exit", NodeId: peer1.Id, Agent: "claude", State: protocol.StateExited, ExitCode: nil},
		{Id: "s-zero-exit", NodeId: peer1.Id, Agent: "claude", State: protocol.StateExited, ExitCode: &zero},
		{Id: "s-peer2", NodeId: peer2.Id, Agent: "claude", State: protocol.StateRunning},
	}
	evs, err := tracker.step(ctx, src, &protocol.Changed{Nodes: true, Sessions: true}, false, nodeFilter)
	if err != nil {
		t.Fatalf("second step: %v", err)
	}
	var matched []cliLifecycleEvent
	for _, ev := range evs {
		if nodeFilter.matches(ev) {
			matched = append(matched, ev)
		}
	}
	if len(matched) != 2 {
		t.Fatalf("expected exactly 2 events for %s (no leak from %s), got %+v", peer1.Id, peer2.Id, matched)
	}
	for _, ev := range matched {
		if ev.NodeID != peer1.Id {
			t.Fatalf("leaked event from wrong node: %+v", ev)
		}
		switch ev.SessionID {
		case "s-unknown-exit":
			if ev.ExitCode != nil {
				t.Fatalf("expected nil ExitCode when daemon gave none, got %d", *ev.ExitCode)
			}
		case "s-zero-exit":
			if ev.ExitCode == nil || *ev.ExitCode != 0 {
				t.Fatalf("expected explicit ExitCode=0, got %v", ev.ExitCode)
			}
		default:
			t.Fatalf("unexpected session event: %+v", ev)
		}
	}
}

func FuzzEventFilterMatchesType(f *testing.F) {
	for _, seed := range []struct{ raw, eventType string }{
		{"", "session.created"},
		{"*", "session.created"},
		{"session.*", "session.exited"},
		{"session,layout.updated", "layout.updated"},
		{"node.,daemon.*", "node.added"},
		{"session.approval", "session.status"},
	} {
		f.Add(seed.raw, seed.eventType)
	}
	f.Fuzz(func(t *testing.T, raw, eventType string) {
		patterns, err := parseEventTypePatterns(raw)
		if err != nil {
			if code, _, _, _ := classifyCLIError(err); code != exitUsage {
				t.Fatalf("parseEventTypePatterns(%q) error classified as %d, want %d: %v", raw, code, exitUsage, err)
			}
			return
		}
		filter := &eventFilter{typePatterns: patterns}
		got := filter.matchesType(eventType)
		if len(filter.typePatterns) == 0 && !got {
			t.Fatalf("empty type filter rejected %q", eventType)
		}
	})
}

func FuzzClassifyCLIError(f *testing.F) {
	for _, seed := range []string{
		"",
		"boom",
		"flag provided but not defined: -bad",
		"unknown session \"abc\"",
		"plugin foo needs a restart",
		"git: command not found",
		"send needs a session ID",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, msg string) {
		code, errCode, _, quiet := classifyCLIError(errors.New(msg))
		if quiet || code == exitOK || errCode == "" {
			t.Fatalf("non-nil error %q classified as exit=%d code=%q quiet=%v", msg, code, errCode, quiet)
		}
		var buf bytes.Buffer
		rendered := renderCLIError(&buf, errors.New(msg), true)
		if rendered != code {
			t.Fatalf("renderCLIError=%d != classifyCLIError=%d", rendered, code)
		}
		var payload cliJSONError
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &payload); err != nil {
			t.Fatalf("renderCLIError invalid JSON for %q: %v (%s)", msg, err, buf.String())
		}
	})
}

func TestEventsRemoteNodeDisconnectAndInitialOfflineDoNotAbort(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	ctx := context.Background()

	local := &protocol.Node{Id: "node-local-1111", Name: "alpha"}
	peer := &protocol.Node{Id: "node-peer-2222", Name: "beta"}

	// 1. Remote peer listed in Nodes at startup but offline/untrusted (WorkspaceOf errors):
	// initial step must not fail.
	offlineSrc := &fakeEventSnapshotSource{
		nodes: []*protocol.Node{local, peer},
		ws:    &protocol.WorkspaceState{},
		remoteWSErr: map[string]error{
			peer.Id: errors.New("remote: beta has not let this node in; ask it to"),
		},
		remoteWSCalls: map[string]int{},
	}
	offlineTracker := newEventStateTracker(local)
	offlineFilter := &eventFilter{nodeRef: "beta"}
	initEvs, err := offlineTracker.step(ctx, offlineSrc, &protocol.Changed{Nodes: true, Sessions: true, Workspace: true}, true, offlineFilter)
	if err != nil {
		t.Fatalf("initial step with untrusted/offline remote WorkspaceOf failed: %v", err)
	}
	if len(initEvs) != 1 || initEvs[0].Type != "daemon.connected" {
		t.Fatalf("expected daemon.connected on initial step, got %+v", initEvs)
	}

	// 2. Remote peer absent at startup, then connects on ch.Nodes:
	// WorkspaceOf is called once (not twice in the same step), then when peer disconnects
	// and WorkspaceOf would fail, WorkspaceOf is not called and node.removed + session.removed are emitted cleanly.
	src := &fakeEventSnapshotSource{
		nodes:         []*protocol.Node{local},
		ws:            &protocol.WorkspaceState{},
		remoteWS:      map[string]*protocol.WorkspaceState{peer.Id: {}},
		remoteWSErr:   map[string]error{},
		remoteWSCalls: map[string]int{},
	}
	tracker := newEventStateTracker(local)
	filter := &eventFilter{nodeRef: "beta"}
	if _, err := tracker.step(ctx, src, &protocol.Changed{Nodes: true, Sessions: true, Workspace: true}, true, filter); err != nil {
		t.Fatalf("initial step before peer joins: %v", err)
	}
	if calls := src.remoteWSCalls[peer.Id]; calls != 0 {
		t.Fatalf("expected 0 WorkspaceOf calls while peer absent, got %d", calls)
	}

	// Peer joins with a session.
	src.nodes = []*protocol.Node{local, peer}
	src.sessions = []*protocol.SessionInfo{
		{Id: "peer-sess-1", NodeId: peer.Id, Agent: "claude", State: protocol.StateRunning, Status: "working"},
	}
	evs, err := tracker.step(ctx, src, &protocol.Changed{Nodes: true, Sessions: true}, false, filter)
	if err != nil {
		t.Fatalf("peer join step: %v", err)
	}
	if calls := src.remoteWSCalls[peer.Id]; calls != 1 {
		t.Fatalf("expected exactly 1 WorkspaceOf call when peer first appears, got %d", calls)
	}
	var gotTypes []string
	for _, ev := range evs {
		if filter.matches(ev) {
			gotTypes = append(gotTypes, ev.Type)
		}
	}
	if !slices.Equal(gotTypes, []string{"node.added", "session.created"}) {
		t.Fatalf("unexpected join events: %v (full=%+v)", gotTypes, evs)
	}

	// Transient WorkspaceOf error while peer is still in Nodes must not drop session events.
	src.remoteWSErr[peer.Id] = errors.New("remote: peer link reset")
	src.sessions = []*protocol.SessionInfo{
		{Id: "peer-sess-1", NodeId: peer.Id, Agent: "claude", State: protocol.StateRunning, Status: "idle"},
	}
	evs, err = tracker.step(ctx, src, &protocol.Changed{Sessions: true, Workspace: true}, false, filter)
	if err != nil {
		t.Fatalf("transient WorkspaceOf error during session update should be non-fatal: %v", err)
	}
	if len(evs) != 1 || evs[0].Type != "session.status" || evs[0].Status != "idle" {
		t.Fatalf("expected session.status preserved despite WorkspaceOf error, got %+v", evs)
	}

	// Peer disconnects completely: removed from Nodes and Sessions while WorkspaceOf errors.
	callsBeforeDisconnect := src.remoteWSCalls[peer.Id]
	src.nodes = []*protocol.Node{local}
	src.sessions = nil
	evs, err = tracker.step(ctx, src, &protocol.Changed{Nodes: true, Sessions: true}, false, filter)
	if err != nil {
		t.Fatalf("peer disconnect step failed instead of emitting node.removed: %v", err)
	}
	if after := src.remoteWSCalls[peer.Id]; after != callsBeforeDisconnect {
		t.Fatalf("expected 0 WorkspaceOf calls after peer left Nodes, got %d -> %d", callsBeforeDisconnect, after)
	}
	gotTypes = nil
	for _, ev := range evs {
		if filter.matches(ev) {
			gotTypes = append(gotTypes, ev.Type)
		}
	}
	if !slices.Equal(gotTypes, []string{"node.removed", "session.removed"}) {
		t.Fatalf("expected [node.removed session.removed] on peer disconnect, got %v (full=%+v)", gotTypes, evs)
	}
}

func TestTypedNotFoundVsOperationalErrorClassification(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	// 1. Operational, remote, agent, plugin, and exec errors mentioning "no agent ",
	// "no node ", "no session ", "no plugin ", etc. mid-sentence must exit 1 (operational_error).
	for _, msg := range []string{
		"the plugin clock asks to start no agent now",
		"remote: the plugin clock asks to start no agent now",
		"remote: cluster check failed because no node responded within 5s",
		"remote: git hook skipped: no session worktree at target folder",
		"remote: sandbox restricted: session has no plugin tools enabled",
		"remote: workspace has no project roots configured",
		"remote: scheduler idle: no routine runnable now",
		"remote: config reload: no ssh host enabled",
		"exec: wrapper failed when no agent binary was found on remote host",
	} {
		for _, err := range []error{
			errors.New(msg),
			&protocol.CodedError{Message: msg},
		} {
			code, errCode, _, _ := classifyCLIError(err)
			if code != exitOperational || errCode != errCodeOperational {
				t.Fatalf("operational error %q (%T) misclassified as (%d, %q), want (%d, %q)",
					msg, err, code, errCode, exitOperational, errCodeOperational)
			}
		}
	}

	// 2. Typed notFoundError from local CLI target lookups exits 3 (not_found).
	nfErr := notFoundErrorf("no SSH host matching %q", "prod")
	if _, ok := errors.AsType[*notFoundError](nfErr); !ok {
		t.Fatalf("expected *notFoundError from notFoundErrorf, got %T", nfErr)
	}
	if _, err := matchSSHHost(nil, "missing-host"); err == nil {
		t.Fatal("expected matchSSHHost miss to fail")
	} else if _, ok := errors.AsType[*notFoundError](err); !ok {
		t.Fatalf("expected matchSSHHost miss to return *notFoundError, got %T (%v)", err, err)
	} else if code, errCode, _, _ := classifyCLIError(err); code != exitNotFound || errCode != errCodeNotFound {
		t.Fatalf("matchSSHHost miss classified as (%d, %q), want (3, not_found)", code, errCode)
	}

	// 3. Anchored daemon resource-lookup RPC errors still exit 3 (not_found).
	for _, rpcMsg := range []string{
		`remote: unknown session "s-missing"`,
		`remote: remote: unknown node "n-missing"`,
		`remote: unknown SSH host "ssh:box"`,
		`remote: unknown agent "nonexistent"`,
		`remote: agent "claude" has no profile "missing"`,
		`remote: no session "s-missing" runs on this node`,
		`remote: no agent "nonexistent" on this node`,
		`remote: no routine has the ID or the name "nightly", or more than one has that name`,
		`remote: meta prompt "review" not found`,
		`remote: promotion token "tok-1" not found`,
		`remote: resolve worktree leftover: unknown token "tok-1"`,
	} {
		code, errCode, _, _ := classifyCLIError(&protocol.CodedError{Message: rpcMsg})
		if code != exitNotFound || errCode != errCodeNotFound {
			t.Fatalf("anchored daemon lookup error %q classified as (%d, %q), want (3, not_found)", rpcMsg, code, errCode)
		}
	}
}

func TestLayoutRejectsDirectSSHNodesAndSessionsUpfront(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	localNode := &protocol.Node{
		Id:       "local-node-1",
		Name:     "local-box",
		Revision: protocol.Revision,
	}
	initialTree := &workspace.PaneNode{
		ID:      1,
		Ratio:   0.5,
		Focused: 1,
		Zoomed:  1,
		First:   &workspace.PaneNode{ID: 2, Group: &workspace.PaneGroup{ID: 1, Tabs: []string{"s-local-1"}, Active: "s-local-1"}},
		Second:  &workspace.PaneNode{ID: 3, Group: &workspace.PaneGroup{ID: 2, Tabs: []string{"s-local-2"}, Active: "s-local-2"}},
	}
	docBytes, err := workspace.MarshalPaneTree(initialTree)
	if err != nil {
		t.Fatalf("MarshalPaneTree: %v", err)
	}

	var (
		mu                sync.Mutex
		openSessionCalls  int
		setWorkspaceCalls int
	)
	c := dialFakeDaemon(t, localNode, func(s *transport.Stream, env *protocol.Envelope) {
		switch env.Type() {
		case protocol.TypeGetWorkspace:
			_ = s.Send(protocol.TypeWorkspace, env.GetId(), &protocol.Workspace{
				State: &protocol.WorkspaceState{
					Layouts: map[string]*protocol.LayoutEntry{
						"all|": {
							Doc: docBytes,
							TabNodes: map[string]string{
								"s-local-1": localNode.Id,
								"s-local-2": localNode.Id,
							},
						},
					},
				},
			})
		case protocol.TypeListSess:
			_ = s.Send(protocol.TypeSessions, env.GetId(), &protocol.Sessions{
				Sessions: []*protocol.SessionInfo{
					{Id: "s-local-1", NodeId: localNode.Id, Agent: "shell", State: protocol.StateRunning},
					{Id: "s-local-2", NodeId: localNode.Id, Agent: "shell", State: protocol.StateRunning},
					{Id: "s-ssh-node", NodeId: "ssh:box", Agent: "shell", State: protocol.StateRunning},
					{Id: "s-ssh-cap", NodeId: localNode.Id, Agent: "shell", State: protocol.StateRunning, Caps: protocol.CapDirectSSH},
				},
			})
		case protocol.TypeOpenSession:
			mu.Lock()
			openSessionCalls++
			mu.Unlock()
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected OpenSession"})
		case protocol.TypeWorkspace:
			mu.Lock()
			setWorkspaceCalls++
			mu.Unlock()
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected SetWorkspace"})
		default:
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected " + string(env.Type())})
		}
	})

	ctx := t.Context()
	workDir := t.TempDir()

	// 1. `--node ssh:box` is rejected upfront across all layout subcommands without spawning shells or writing workspace.
	for _, args := range [][]string{
		{"show", "--json"},
		{"split", "-h", "--json"},
		{"focus", "1", "--json"},
		{"zoom", "--toggle", "--json"},
		{"move", "1", "2", "--json"},
		{"swap", "1", "2", "--json"},
		{"resize", "1", "--ratio", "0.6", "--json"},
	} {
		var out bytes.Buffer
		err := layoutCmd(ctx, c, "ssh:box", workDir, args, &out)
		if err == nil {
			t.Fatalf("expected layout %v with node ssh:box to fail, got output %s", args, out.String())
		}
		if code, errCode, _, _ := classifyCLIError(err); code != exitUsage || errCode != errCodeUsage {
			t.Fatalf("layout %v with node ssh:box classified as (%d, %q), want (2, usage_error): %v", args, code, errCode, err)
		}
	}

	// 2. Direct-SSH session targets (both `ssh:` NodeId and CapDirectSSH) are rejected before OpenSession or SetWorkspace.
	for _, sshSess := range []string{"s-ssh-node", "s-ssh-cap"} {
		for _, args := range [][]string{
			{"split", "-h", "--session", sshSess, "--json"},
			{"split", "-h", "--target", sshSess, "--json"},
			{"focus", sshSess, "--json"},
			{"move", sshSess, "1", "--json"},
			{"move", "1", sshSess, "--json"},
			{"zoom", sshSess, "--json"},
			{"swap", sshSess, "1", "--json"},
			{"resize", sshSess, "--ratio", "0.6", "--json"},
		} {
			var out bytes.Buffer
			err := layoutCmd(ctx, c, "", workDir, args, &out)
			if err == nil {
				t.Fatalf("expected layout %v for direct-SSH session %q to fail, got %s", args, sshSess, out.String())
			}
			if code, errCode, _, _ := classifyCLIError(err); code != exitUsage || errCode != errCodeUsage {
				t.Fatalf("layout %v for %q classified as (%d, %q), want (2, usage_error): %v", args, sshSess, code, errCode, err)
			}
		}
	}

	mu.Lock()
	gotOpen, gotSet := openSessionCalls, setWorkspaceCalls
	mu.Unlock()
	if gotOpen != 0 || gotSet != 0 {
		t.Fatalf("expected 0 OpenSession and 0 SetWorkspace calls on rejected direct-SSH layout mutations, got open=%d set=%d", gotOpen, gotSet)
	}
}

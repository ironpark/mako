package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
)

const eventsCmdUsage = `Usage:
  mako events [--json] [--type <types>] [--session <id>] [--node <node>] [--limit <n>]

Stream live daemon, node, session, and layout lifecycle events. With --json,
events are emitted as newline-delimited JSON (NDJSON), one object per line,
flushed immediately for shell pipelines.

Note: mako events diffs live daemon snapshots triggered by coalesced Watch
notifications. Causal ordering within a snapshot is preserved, while sub-poll
transient states that occur and revert between two snapshots (for example an
approval requested and cleared before a snapshot is read) may be coalesced.

Event types:
  daemon.connected
  node.added, node.updated, node.removed
  session.created, session.status, session.renamed, session.approval,
  session.exited, session.removed
  layout.updated
`

type cliDaemonEventInfo struct {
	Version  string `json:"version,omitempty"`
	Revision int64  `json:"revision,omitempty"`
	Nodes    int    `json:"nodes"`
	Sessions int    `json:"sessions"`
}

type cliNodeEventInfo struct {
	Platform string `json:"platform,omitempty"`
	Version  string `json:"version,omitempty"`
	Source   string `json:"source,omitempty"`
	Standing string `json:"standing,omitempty"`
	Link     string `json:"link,omitempty"`
}

type cliApprovalEventInfo struct {
	Action string `json:"action"` // "requested" or "cleared"
	ID     string `json:"id,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Tool   string `json:"tool,omitempty"`
	Detail string `json:"detail,omitempty"`
}

type cliLayoutEventInfo struct {
	Kind          string `json:"kind"`   // "panes" or "window"
	Action        string `json:"action"` // "updated" or "deleted"
	Key           string `json:"key,omitempty"`
	SpaceID       string `json:"space_id,omitempty"`
	Context       string `json:"context,omitempty"`
	Document      string `json:"document,omitempty"`
	Panes         int    `json:"panes,omitempty"`
	FocusedPane   int    `json:"focused_pane,omitempty"`
	ZoomedPane    int    `json:"zoomed_pane,omitempty"`
	ActiveSession string `json:"active_session,omitempty"`
}

type cliLifecycleEvent struct {
	Seq            uint64                `json:"seq"`
	Timestamp      string                `json:"ts"`
	Type           string                `json:"type"`
	NodeID         string                `json:"node_id,omitempty"`
	NodeName       string                `json:"node_name,omitempty"`
	SessionID      string                `json:"session_id,omitempty"`
	Agent          string                `json:"agent,omitempty"`
	Profile        string                `json:"profile,omitempty"`
	Name           string                `json:"name,omitempty"`
	PreviousName   string                `json:"previous_name,omitempty"`
	Project        string                `json:"project,omitempty"`
	State          string                `json:"state,omitempty"`
	PreviousState  string                `json:"previous_state,omitempty"`
	Status         string                `json:"status,omitempty"`
	PreviousStatus string                `json:"previous_status,omitempty"`
	ExitCode       *int64                `json:"exit_code,omitempty"`
	Daemon         *cliDaemonEventInfo   `json:"daemon,omitempty"`
	Node           *cliNodeEventInfo     `json:"node,omitempty"`
	Approval       *cliApprovalEventInfo `json:"approval,omitempty"`
	Layout         *cliLayoutEventInfo   `json:"layout,omitempty"`
}

type eventFilter struct {
	typePatterns []string
	sessionRef   string
	sessionID    string
	nodeRef      string
	nodeID       string
}

func parseEventTypePatterns(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "" {
			continue
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, usageErrorf("events --type requires at least one event pattern")
	}
	return out, nil
}

func (f *eventFilter) matchesType(evType string) bool {
	if len(f.typePatterns) == 0 {
		return true
	}
	t := strings.ToLower(evType)
	for _, p := range f.typePatterns {
		switch {
		case p == "*" || p == t:
			return true
		case strings.HasSuffix(p, ".*"):
			prefix := strings.TrimSuffix(p, "*")
			if strings.HasPrefix(t, prefix) {
				return true
			}
		case strings.HasSuffix(p, "*"):
			prefix := strings.TrimSuffix(p, "*")
			if strings.HasPrefix(t, prefix) {
				return true
			}
		case strings.HasSuffix(p, "."):
			if strings.HasPrefix(t, p) {
				return true
			}
		case !strings.Contains(p, "."):
			if strings.HasPrefix(t, p+".") {
				return true
			}
		}
	}
	return false
}

func matchSessionWithCount(sessions []*protocol.SessionInfo, ref string) (*protocol.SessionInfo, int) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, 0
	}
	for _, s := range sessions {
		if id := s.GetId(); id != "" && id == ref {
			return s, 1
		}
	}
	var byName []*protocol.SessionInfo
	seenName := map[string]bool{}
	for _, s := range sessions {
		if id := s.GetId(); id != "" && s.GetName() != "" && s.GetName() == ref && !seenName[id] {
			seenName[id] = true
			byName = append(byName, s)
		}
	}
	if len(byName) == 1 {
		return byName[0], 1
	}
	if len(byName) > 1 {
		return nil, len(byName)
	}
	var byPrefix []*protocol.SessionInfo
	seenPrefix := map[string]bool{}
	for _, s := range sessions {
		if id := s.GetId(); id != "" && strings.HasPrefix(id, ref) && !seenPrefix[id] {
			seenPrefix[id] = true
			byPrefix = append(byPrefix, s)
		}
	}
	if len(byPrefix) == 1 {
		return byPrefix[0], 1
	}
	return nil, len(byPrefix)
}

func (f *eventFilter) refreshResolutions(nodes []*protocol.Node, sessions []*protocol.SessionInfo) error {
	if f == nil {
		return nil
	}
	if f.nodeRef != "" && f.nodeID == "" && len(nodes) > 0 {
		id, count := matchNode(nodes, f.nodeRef)
		if count > 1 {
			return usageErrorf("--node %q matches %d nodes; give more of its ID", f.nodeRef, count)
		}
		if count == 1 {
			f.nodeID = id
		}
	}
	if f.sessionRef != "" && f.sessionID == "" && len(sessions) > 0 {
		s, count := matchSessionWithCount(sessions, f.sessionRef)
		if count > 1 {
			return usageErrorf("--session %q matches %d sessions; give more of its ID", f.sessionRef, count)
		}
		if count == 1 {
			f.sessionID = s.GetId()
		}
	}
	return nil
}

func (f *eventFilter) matches(ev cliLifecycleEvent) bool {
	if !f.matchesType(ev.Type) {
		return false
	}
	if f.nodeID != "" {
		if ev.NodeID != f.nodeID {
			return false
		}
	} else if f.nodeRef != "" {
		if ev.NodeID != f.nodeRef && !strings.EqualFold(ev.NodeName, f.nodeRef) && (ev.NodeID == "" || !strings.HasPrefix(ev.NodeID, f.nodeRef)) {
			return false
		}
	}
	if f.sessionID != "" || f.sessionRef != "" {
		sid := ev.SessionID
		if sid == "" && ev.Layout != nil {
			sid = ev.Layout.ActiveSession
		}
		if sid == "" {
			return false
		}
		if f.sessionID != "" {
			if sid != f.sessionID {
				return false
			}
		} else if sid != f.sessionRef && !strings.HasPrefix(sid, f.sessionRef) {
			return false
		}
	}
	return true
}

func eventsHelpIfRequested(args []string, stdout io.Writer) (bool, error) {
	fs := newCatalogSilentFlagSet("events", "events")
	_, err := parseCLIFlags(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, werr := io.WriteString(stdout, eventsCmdUsage)
		return true, werr
	}
	return false, nil
}

func eventsCmd(ctx context.Context, c *client.Client, globalNodeID string, args []string, stdout io.Writer) error {
	fs := newSilentFlagSet("events")
	asJSON := fs.Bool("json", false, "emit newline-delimited JSON events")
	typeFlag := fs.String("type", "", "comma-separated event type or prefix filter (e.g. session.*)")
	sessionFlag := fs.String("session", "", "filter events by session ID")
	nodeFlag := fs.String("node", "", "filter events by node ID or name")
	limitFlag := fs.Int("limit", 0, "stop after emitting N matching events")
	countFlag := fs.Int("count", 0, "alias for --limit")

	pos, err := parseCLIFlags(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, eventsCmdUsage)
			return werr
		}
		return err
	}
	if len(pos) > 0 {
		return usageErrorf("events takes no positional arguments (got %q)", pos[0])
	}

	var hasType, hasLimit, hasCount bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "type":
			hasType = true
		case "limit":
			hasLimit = true
		case "count":
			hasCount = true
		}
	})
	if *limitFlag < 0 || *countFlag < 0 {
		return usageErrorf("events --limit must be non-negative")
	}
	if hasLimit && hasCount && *limitFlag != *countFlag {
		return usageErrorf("cannot specify different values for --limit (%d) and --count (%d)", *limitFlag, *countFlag)
	}
	limit := *limitFlag
	if hasCount && !hasLimit {
		limit = *countFlag
	}

	var patterns []string
	if hasType {
		patterns, err = parseEventTypePatterns(*typeFlag)
		if err != nil {
			return err
		}
	}

	nodeRef := strings.TrimSpace(*nodeFlag)
	if nodeRef == "" {
		nodeRef = strings.TrimSpace(globalNodeID)
	}

	filter := &eventFilter{
		typePatterns: patterns,
		sessionRef:   strings.TrimSpace(*sessionFlag),
		nodeRef:      nodeRef,
	}

	sigCtx, stopSignals := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	watchCtx, cancelWatch := context.WithCancel(sigCtx)
	defer cancelWatch()

	// Coalesce incoming Changed notifications without ever blocking c.Watch's stream reader.
	var pendingMu sync.Mutex
	var pending *protocol.Changed
	wake := make(chan struct{}, 1)
	watchDone := make(chan error, 1)

	pushChanged := func(ch *protocol.Changed) {
		if ch == nil {
			return
		}
		pendingMu.Lock()
		if pending == nil {
			pending = proto.CloneOf(ch)
		} else {
			pending.Nodes = pending.Nodes || ch.GetNodes()
			pending.Sessions = pending.Sessions || ch.GetSessions()
			pending.Access = pending.Access || ch.GetAccess()
			pending.Workspace = pending.Workspace || ch.GetWorkspace()
			pending.Devices = pending.Devices || ch.GetDevices()
			pending.Plugins = pending.Plugins || ch.GetPlugins()
			pending.AgentBlocks = pending.AgentBlocks || ch.GetAgentBlocks()
			pending.Config = pending.Config || ch.GetConfig()
		}
		pendingMu.Unlock()
		select {
		case wake <- struct{}{}:
		default:
		}
	}

	takeChanged := func() *protocol.Changed {
		pendingMu.Lock()
		defer pendingMu.Unlock()
		ch := pending
		pending = nil
		return ch
	}

	go func() {
		watchDone <- c.Watch(watchCtx, pushChanged)
	}()

	tracker := newEventStateTracker(c.Node())
	var seq uint64
	emitted := 0
	initialized := false

	emit := func(ev cliLifecycleEvent) (done bool, err error) {
		if !filter.matches(ev) {
			return false, nil
		}
		seq++
		ev.Seq = seq
		if ev.Timestamp == "" {
			ev.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
		}
		if err := writeEventLine(stdout, ev, *asJSON); err != nil {
			return false, err
		}
		emitted++
		if limit > 0 && emitted >= limit {
			return true, nil
		}
		return false, nil
	}

	waitWatchExit := func() {
		cancelWatch()
		<-watchDone
	}

	for {
		select {
		case <-wake:
			for {
				ch := takeChanged()
				if ch == nil {
					break
				}
				events, err := tracker.step(watchCtx, c, ch, !initialized, filter)
				if err != nil {
					if sigCtx.Err() != nil && ctx.Err() == nil {
						waitWatchExit()
						return nil
					}
					if ctx.Err() != nil {
						waitWatchExit()
						return ctx.Err()
					}
					waitWatchExit()
					return err
				}
				initialized = true
				for _, ev := range events {
					done, werr := emit(ev)
					if werr != nil {
						waitWatchExit()
						return werr
					}
					if done {
						waitWatchExit()
						return nil
					}
				}
			}

		case werr := <-watchDone:
			// Drain any final coalesced change before returning.
			if ch := takeChanged(); ch != nil && sigCtx.Err() == nil && ctx.Err() == nil {
				if events, serr := tracker.step(ctx, c, ch, !initialized, filter); serr == nil {
					initialized = true
					for _, ev := range events {
						done, eerr := emit(ev)
						if eerr != nil {
							return eerr
						}
						if done {
							return nil
						}
					}
				}
			}
			if sigCtx.Err() != nil && ctx.Err() == nil {
				return nil
			}
			if werr == nil || errors.Is(werr, context.Canceled) {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return nil
			}
			return werr

		case <-sigCtx.Done():
			waitWatchExit()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return nil
		}
	}
}

type eventSnapshotSource interface {
	Nodes(ctx context.Context) ([]*protocol.Node, error)
	Sessions(ctx context.Context) ([]*protocol.SessionInfo, error)
	Workspace(ctx context.Context) (*protocol.Workspace, error)
	WorkspaceOf(ctx context.Context, node string) (*protocol.Workspace, error)
}

type eventStateTracker struct {
	localNode     *protocol.Node
	wsNodeID      string
	nodes         map[string]*protocol.Node
	nodeNames     map[string]string
	sessions      map[string]*protocol.SessionInfo
	paneLayouts   map[string][]byte
	windowLayouts map[string][]byte
}

func newEventStateTracker(local *protocol.Node) *eventStateTracker {
	t := &eventStateTracker{
		localNode:     proto.CloneOf(local),
		wsNodeID:      local.GetId(),
		nodes:         map[string]*protocol.Node{},
		nodeNames:     map[string]string{},
		sessions:      map[string]*protocol.SessionInfo{},
		paneLayouts:   map[string][]byte{},
		windowLayouts: map[string][]byte{},
	}
	if local != nil && local.GetId() != "" {
		t.nodeNames[local.GetId()] = local.GetName()
	}
	return t
}

func (t *eventStateTracker) targetWorkspaceNodeID(filter *eventFilter) string {
	localID := t.localNode.GetId()
	if filter != nil && filter.nodeID != "" && !config.IsSSHNodeID(filter.nodeID) {
		return filter.nodeID
	}
	return localID
}

func (t *eventStateTracker) fetchWorkspace(ctx context.Context, c eventSnapshotSource, wsNodeID string) (*protocol.Workspace, error) {
	localID := t.localNode.GetId()
	if wsNodeID != "" && wsNodeID != localID && !config.IsSSHNodeID(wsNodeID) {
		return c.WorkspaceOf(ctx, wsNodeID)
	}
	return c.Workspace(ctx)
}

func (t *eventStateTracker) isRemoteWorkspaceNode(wsNodeID string) bool {
	localID := t.localNode.GetId()
	return wsNodeID != "" && wsNodeID != localID && !config.IsSSHNodeID(wsNodeID)
}

func (t *eventStateTracker) step(ctx context.Context, c eventSnapshotSource, ch *protocol.Changed, initial bool, filter *eventFilter) ([]cliLifecycleEvent, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if initial {
		nodes, err := c.Nodes(qctx)
		if err != nil {
			return nil, err
		}
		sessions, err := c.Sessions(qctx)
		if err != nil {
			return nil, err
		}
		if err := filter.refreshResolutions(nodes, sessions); err != nil {
			return nil, err
		}
		for _, n := range nodes {
			if n.GetId() != "" {
				t.nodes[n.GetId()] = proto.CloneOf(n)
				t.nodeNames[n.GetId()] = n.GetName()
			}
		}
		for _, s := range sessions {
			if s.GetId() != "" {
				t.sessions[s.GetId()] = proto.CloneOf(s)
			}
		}
		t.wsNodeID = t.targetWorkspaceNodeID(filter)
		if t.isRemoteWorkspaceNode(t.wsNodeID) {
			if t.nodes[t.wsNodeID] != nil {
				if ws, werr := t.fetchWorkspace(qctx, c, t.wsNodeID); werr == nil {
					t.paneLayouts, t.windowLayouts = snapshotWorkspaceLayouts(ws.GetState())
				} else if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			}
		} else {
			ws, err := t.fetchWorkspace(qctx, c, t.wsNodeID)
			if err != nil {
				return nil, err
			}
			t.paneLayouts, t.windowLayouts = snapshotWorkspaceLayouts(ws.GetState())
		}

		localID := t.localNode.GetId()
		localName := t.localNode.GetName()
		localVersion := t.localNode.GetVersion()
		localRev := t.localNode.GetRevision()
		if n := t.nodes[localID]; n != nil {
			localName = cmp.Or(n.GetName(), localName)
			localVersion = cmp.Or(n.GetVersion(), localVersion)
			if n.GetRevision() != 0 {
				localRev = n.GetRevision()
			}
		}
		ev := cliLifecycleEvent{
			Timestamp: now,
			Type:      "daemon.connected",
			NodeID:    localID,
			NodeName:  localName,
			Daemon: &cliDaemonEventInfo{
				Version:  localVersion,
				Revision: localRev,
				Nodes:    len(t.nodes),
				Sessions: len(t.sessions),
			},
		}
		return []cliLifecycleEvent{ev}, nil
	}

	var out []cliLifecycleEvent
	wsFetchedInNodes := false

	if ch.GetNodes() {
		nodes, err := c.Nodes(qctx)
		if err != nil {
			return nil, err
		}
		var nodeSlice []*protocol.Node
		curNodes := make(map[string]*protocol.Node, len(nodes))
		for _, n := range nodes {
			if n.GetId() == "" {
				continue
			}
			curNodes[n.GetId()] = proto.CloneOf(n)
			t.nodeNames[n.GetId()] = n.GetName()
			nodeSlice = append(nodeSlice, n)
		}
		if err := filter.refreshResolutions(nodeSlice, nil); err != nil {
			return nil, err
		}

		for _, n := range nodes {
			id := n.GetId()
			if id == "" {
				continue
			}
			prev, existed := t.nodes[id]
			if !existed {
				out = append(out, buildNodeEvent(now, "node.added", n))
			} else if nodeMateriallyChanged(prev, n) {
				out = append(out, buildNodeEvent(now, "node.updated", n))
			}
		}
		for _, id := range slices.Sorted(maps.Keys(t.nodes)) {
			if _, stillPresent := curNodes[id]; !stillPresent {
				out = append(out, buildNodeEvent(now, "node.removed", t.nodes[id]))
			}
		}
		t.nodes = curNodes

		if nextWSNode := t.targetWorkspaceNodeID(filter); nextWSNode != t.wsNodeID {
			t.wsNodeID = nextWSNode
			t.paneLayouts = map[string][]byte{}
			t.windowLayouts = map[string][]byte{}
			wsFetchedInNodes = true
			if t.isRemoteWorkspaceNode(t.wsNodeID) {
				if t.nodes[t.wsNodeID] != nil {
					if ws, werr := t.fetchWorkspace(qctx, c, t.wsNodeID); werr == nil {
						t.paneLayouts, t.windowLayouts = snapshotWorkspaceLayouts(ws.GetState())
					} else if ctx.Err() != nil {
						return nil, ctx.Err()
					}
				}
			} else {
				ws, werr := t.fetchWorkspace(qctx, c, t.wsNodeID)
				if werr != nil {
					return nil, werr
				}
				t.paneLayouts, t.windowLayouts = snapshotWorkspaceLayouts(ws.GetState())
			}
		}
	}

	if ch.GetSessions() {
		sessions, err := c.Sessions(qctx)
		if err != nil {
			return nil, err
		}
		if err := filter.refreshResolutions(nil, sessions); err != nil {
			return nil, err
		}
		curSessions := make(map[string]*protocol.SessionInfo, len(sessions))
		for _, s := range sessions {
			if s.GetId() != "" {
				curSessions[s.GetId()] = proto.CloneOf(s)
			}
		}

		for _, cur := range sessions {
			id := cur.GetId()
			if id == "" {
				continue
			}
			nodeName := t.nodeNames[cur.GetNodeId()]
			prev, existed := t.sessions[id]
			if !existed {
				createdEv := buildSessionBaseEvent(now, "session.created", cur, nodeName)
				createdEv.Status = effectiveSessionEventStatus(cur)
				out = append(out, createdEv)

				if app := cur.GetApproval(); app != nil {
					appEv := buildSessionBaseEvent(now, "session.approval", cur, nodeName)
					appEv.Status = effectiveSessionEventStatus(cur)
					appEv.Approval = &cliApprovalEventInfo{
						Action: "requested",
						ID:     app.GetId(),
						Kind:   app.GetKind(),
						Tool:   app.GetTool(),
						Detail: app.GetDetail(),
					}
					out = append(out, appEv)
				}
				if cur.GetState() == protocol.StateExited {
					exitEv := buildSessionBaseEvent(now, "session.exited", cur, nodeName)
					exitEv.ExitCode = sessionExitCodePtr(cur)
					out = append(out, exitEv)
				}
				continue
			}

			// 1. Renamed
			if prev.GetName() != cur.GetName() {
				renEv := buildSessionBaseEvent(now, "session.renamed", cur, nodeName)
				renEv.PreviousName = prev.GetName()
				out = append(out, renEv)
			}

			// 2. Approval cleared (before status/new approval/exit)
			prevApp, curApp := prev.GetApproval(), cur.GetApproval()
			if prevApp != nil && (curApp == nil || prevApp.GetId() != curApp.GetId()) {
				clrEv := buildSessionBaseEvent(now, "session.approval", cur, nodeName)
				clrEv.Status = effectiveSessionEventStatus(cur)
				clrEv.Approval = &cliApprovalEventInfo{
					Action: "cleared",
					ID:     prevApp.GetId(),
					Kind:   prevApp.GetKind(),
					Tool:   prevApp.GetTool(),
					Detail: prevApp.GetDetail(),
				}
				out = append(out, clrEv)
			}

			// 3. Status or non-exit state transition
			prevStatus := effectiveSessionEventStatus(prev)
			curStatus := effectiveSessionEventStatus(cur)
			if cur.GetState() != protocol.StateExited {
				if (curStatus != "" && curStatus != prevStatus) || (prev.GetState() != cur.GetState() && cur.GetState() != "") {
					stEv := buildSessionBaseEvent(now, "session.status", cur, nodeName)
					stEv.Status = curStatus
					stEv.PreviousStatus = prevStatus
					stEv.PreviousState = prev.GetState()
					out = append(out, stEv)
				}
			}

			// 4. Approval requested
			if curApp != nil && (prevApp == nil || prevApp.GetId() != curApp.GetId()) {
				reqEv := buildSessionBaseEvent(now, "session.approval", cur, nodeName)
				reqEv.Status = curStatus
				reqEv.Approval = &cliApprovalEventInfo{
					Action: "requested",
					ID:     curApp.GetId(),
					Kind:   curApp.GetKind(),
					Tool:   curApp.GetTool(),
					Detail: curApp.GetDetail(),
				}
				out = append(out, reqEv)
			}

			// 5. Exited
			if cur.GetState() == protocol.StateExited && (prev.GetState() != protocol.StateExited || sessionExitCodeChanged(prev, cur)) {
				exitEv := buildSessionBaseEvent(now, "session.exited", cur, nodeName)
				exitEv.PreviousState = prev.GetState()
				exitEv.ExitCode = sessionExitCodePtr(cur)
				out = append(out, exitEv)
			}
		}

		for _, id := range slices.Sorted(maps.Keys(t.sessions)) {
			if _, stillPresent := curSessions[id]; !stillPresent {
				prev := t.sessions[id]
				nodeName := t.nodeNames[prev.GetNodeId()]
				if prevApp := prev.GetApproval(); prevApp != nil {
					clrEv := buildSessionBaseEvent(now, "session.approval", prev, nodeName)
					clrEv.Approval = &cliApprovalEventInfo{
						Action: "cleared",
						ID:     prevApp.GetId(),
						Kind:   prevApp.GetKind(),
						Tool:   prevApp.GetTool(),
						Detail: prevApp.GetDetail(),
					}
					out = append(out, clrEv)
				}
				remEv := buildSessionBaseEvent(now, "session.removed", prev, nodeName)
				remEv.PreviousState = prev.GetState()
				remEv.State = ""
				out = append(out, remEv)
			}
		}
		t.sessions = curSessions
	}

	remoteWS := t.isRemoteWorkspaceNode(t.wsNodeID)
	shouldFetchWS := !wsFetchedInNodes && (ch.GetWorkspace() || (ch.GetNodes() && remoteWS)) && (!remoteWS || t.nodes[t.wsNodeID] != nil)
	if shouldFetchWS {
		ws, err := t.fetchWorkspace(qctx, c, t.wsNodeID)
		if err != nil {
			if !remoteWS {
				return nil, err
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		} else {
			curPanes, curWindows := snapshotWorkspaceLayouts(ws.GetState())
			localID := t.localNode.GetId()
			stampID := cmp.Or(t.wsNodeID, localID)
			stampName := t.nodeNames[stampID]
			if stampName == "" && stampID == localID {
				stampName = t.localNode.GetName()
			}

			for _, key := range slices.Sorted(maps.Keys(curPanes)) {
				doc := curPanes[key]
				if bytes.Equal(t.paneLayouts[key], doc) {
					continue
				}
				normKey := normalizeStoredLayoutKey(key)
				sp, ctxStr := workspace.SplitLayoutKey(normKey)
				info := &cliLayoutEventInfo{
					Kind:    "panes",
					Action:  "updated",
					Key:     normKey,
					SpaceID: sp,
					Context: ctxStr,
				}
				if tree, err := workspace.ParsePaneTree(doc); err == nil {
					groups := tree.Groups()
					info.Panes = len(groups)
					info.FocusedPane = tree.EffectiveFocus("")
					if tree.Zoomed != 0 && tree.FindGroup(tree.Zoomed) != nil {
						info.ZoomedPane = tree.Zoomed
					}
					if fg := tree.FindGroup(info.FocusedPane); fg != nil {
						info.ActiveSession = fg.Active
					}
				}
				out = append(out, cliLifecycleEvent{
					Timestamp: now,
					Type:      "layout.updated",
					NodeID:    stampID,
					NodeName:  stampName,
					SessionID: info.ActiveSession,
					Layout:    info,
				})
			}
			for _, key := range slices.Sorted(maps.Keys(t.paneLayouts)) {
				if _, ok := curPanes[key]; ok {
					continue
				}
				normKey := normalizeStoredLayoutKey(key)
				sp, ctxStr := workspace.SplitLayoutKey(normKey)
				out = append(out, cliLifecycleEvent{
					Timestamp: now,
					Type:      "layout.updated",
					NodeID:    stampID,
					NodeName:  stampName,
					Layout: &cliLayoutEventInfo{
						Kind:    "panes",
						Action:  "deleted",
						Key:     normKey,
						SpaceID: sp,
						Context: ctxStr,
					},
				})
			}

			for _, name := range slices.Sorted(maps.Keys(curWindows)) {
				if bytes.Equal(t.windowLayouts[name], curWindows[name]) {
					continue
				}
				out = append(out, cliLifecycleEvent{
					Timestamp: now,
					Type:      "layout.updated",
					NodeID:    stampID,
					NodeName:  stampName,
					Layout: &cliLayoutEventInfo{
						Kind:     "window",
						Action:   "updated",
						Document: name,
					},
				})
			}
			for _, name := range slices.Sorted(maps.Keys(t.windowLayouts)) {
				if _, ok := curWindows[name]; ok {
					continue
				}
				out = append(out, cliLifecycleEvent{
					Timestamp: now,
					Type:      "layout.updated",
					NodeID:    stampID,
					NodeName:  stampName,
					Layout: &cliLayoutEventInfo{
						Kind:     "window",
						Action:   "deleted",
						Document: name,
					},
				})
			}

			t.paneLayouts = curPanes
			t.windowLayouts = curWindows
		}
	}

	return out, nil
}

func snapshotWorkspaceLayouts(st *protocol.WorkspaceState) (panes, windows map[string][]byte) {
	panes = map[string][]byte{}
	windows = map[string][]byte{}
	if st == nil {
		return panes, windows
	}
	for k := range st.GetLayouts() {
		if l := workspace.Layout(st, k); l != nil {
			panes[k] = slices.Clone(l.GetDoc())
		}
	}
	for name := range st.GetWindowLayouts() {
		if l := workspace.WindowLayout(st, name); l != nil {
			windows[name] = slices.Clone(l.GetDoc())
		}
	}
	return panes, windows
}

func nodeMateriallyChanged(a, b *protocol.Node) bool {
	if a == nil || b == nil {
		return a != b
	}
	return a.GetName() != b.GetName() ||
		a.GetAddr() != b.GetAddr() ||
		a.GetOs() != b.GetOs() ||
		a.GetArch() != b.GetArch() ||
		a.GetVersion() != b.GetVersion() ||
		a.GetRevision() != b.GetRevision() ||
		a.GetSource() != b.GetSource() ||
		a.GetTrusted() != b.GetTrusted() ||
		a.GetTrustsUs() != b.GetTrustsUs() ||
		a.GetHops() != b.GetHops() ||
		a.GetVia() != b.GetVia() ||
		a.GetLink() != b.GetLink() ||
		a.GetLinkError() != b.GetLinkError() ||
		!slices.Equal(a.GetFeatures(), b.GetFeatures())
}

func buildNodeEvent(ts, typ string, n *protocol.Node) cliLifecycleEvent {
	return cliLifecycleEvent{
		Timestamp: ts,
		Type:      typ,
		NodeID:    n.GetId(),
		NodeName:  n.GetName(),
		Node: &cliNodeEventInfo{
			Platform: n.Platform(),
			Version:  n.GetVersion(),
			Source:   n.GetSource(),
			Standing: n.Standing(),
			Link:     n.GetLink(),
		},
	}
}

func buildSessionBaseEvent(ts, typ string, s *protocol.SessionInfo, nodeName string) cliLifecycleEvent {
	return cliLifecycleEvent{
		Timestamp: ts,
		Type:      typ,
		NodeID:    s.GetNodeId(),
		NodeName:  nodeName,
		SessionID: s.GetId(),
		Agent:     s.GetAgent(),
		Profile:   s.GetProfile(),
		Name:      s.GetName(),
		Project:   s.GetProject(),
		State:     s.GetState(),
	}
}

func effectiveSessionEventStatus(s *protocol.SessionInfo) string {
	if s == nil {
		return ""
	}
	if st := s.GetStatus(); st != "" {
		return st
	}
	if ps := s.GetProgramStatus(); ps != nil && ps.GetState() != "" {
		if ps.GetState() == "blocked" {
			return "waiting"
		}
		return ps.GetState()
	}
	if s.GetApproval() != nil {
		return "waiting"
	}
	if s.GetState() == protocol.StateRunning {
		if s.GetBusy() {
			return "working"
		}
		if s.GetIdle() {
			return "idle"
		}
	}
	return ""
}

func sessionExitCodePtr(s *protocol.SessionInfo) *int64 {
	if s == nil || s.ExitCode == nil {
		return nil
	}
	code := s.GetExitCode()
	return &code
}

func sessionExitCodeChanged(a, b *protocol.SessionInfo) bool {
	pa, pb := sessionExitCodePtr(a), sessionExitCodePtr(b)
	if (pa == nil) != (pb == nil) {
		return true
	}
	return pa != nil && *pa != *pb
}

type lineFlusher interface {
	Flush() error
}

func writeEventLine(w io.Writer, ev cliLifecycleEvent, asJSON bool) error {
	if asJSON {
		raw, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		raw = append(raw, '\n')
		if _, err := w.Write(raw); err != nil {
			return err
		}
	} else {
		line := formatHumanEventLine(ev) + "\n"
		if _, err := io.WriteString(w, line); err != nil {
			return err
		}
	}
	if f, ok := w.(lineFlusher); ok {
		return f.Flush()
	}
	return nil
}

func formatHumanEventLine(ev cliLifecycleEvent) string {
	var parts []string
	parts = append(parts, ev.Timestamp, ev.Type)
	if ev.SessionID != "" {
		parts = append(parts, "session="+protocol.PrintableLine(ev.SessionID))
	}
	if ev.NodeID != "" {
		parts = append(parts, "node="+protocol.PrintableLine(short(ev.NodeID)))
	}
	if ev.Agent != "" {
		target := ev.Agent
		if ev.Profile != "" {
			target += ":" + ev.Profile
		}
		parts = append(parts, "agent="+protocol.PrintableLine(target))
	}
	if ev.Name != "" || ev.Type == "session.renamed" {
		parts = append(parts, fmt.Sprintf("name=%q", protocol.PrintableLine(ev.Name)))
	}
	if ev.Status != "" {
		parts = append(parts, "status="+protocol.PrintableLine(ev.Status))
	} else if ev.State != "" {
		parts = append(parts, "state="+protocol.PrintableLine(ev.State))
	}
	if ev.ExitCode != nil {
		parts = append(parts, fmt.Sprintf("exit_code=%d", *ev.ExitCode))
	}
	if ev.Approval != nil {
		parts = append(parts, "approval="+protocol.PrintableLine(ev.Approval.Action))
		if ev.Approval.Tool != "" {
			parts = append(parts, "tool="+protocol.PrintableLine(ev.Approval.Tool))
		}
	}
	if ev.Layout != nil {
		parts = append(parts, "kind="+ev.Layout.Kind, "action="+ev.Layout.Action)
		if ev.Layout.Key != "" {
			parts = append(parts, "key="+protocol.PrintableLine(ev.Layout.Key))
		}
		if ev.Layout.Document != "" {
			parts = append(parts, "document="+protocol.PrintableLine(ev.Layout.Document))
		}
	}
	return strings.Join(parts, "  ")
}

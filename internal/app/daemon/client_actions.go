package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

const (
	toolListClients         = "list_clients"
	toolTriggerClientAction = "trigger_client_action"

	defaultClientActionTimeout = 10 * time.Second
)

var (
	errClientActionsDirectSSH = errors.New("direct SSH hosts do not run a Mako daemon for connected UI clients")
	errSandboxClientActions   = errors.New("a sandboxed session cannot inspect or control desktop UI clients")
)

type queuedClientAction struct {
	ctx      context.Context
	deadline time.Time
	req      *protocol.ClientActionRequest
}

type connectedClient struct {
	id           string
	info         *protocol.ConnectedClientInfo
	connectedSeq uint64
	focusedSeq   uint64
	reqCh        chan queuedClientAction
	done         chan struct{}
	closeOnce    sync.Once

	pendingMu sync.Mutex
	pending   map[string]chan *protocol.ClientActionReply
}

func (c *connectedClient) close() {
	c.closeOnce.Do(func() {
		close(c.done)
	})
}

type clientRegistry struct {
	mu      sync.Mutex
	nextSeq uint64
	clients map[string]*connectedClient
}

func (r *clientRegistry) register(nodeID string, raw *protocol.ConnectedClientInfo) (*connectedClient, *protocol.ConnectedClientInfo, *connectedClient) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.clients == nil {
		r.clients = make(map[string]*connectedClient)
	}
	r.nextSeq++
	seq := r.nextSeq

	info := sanitizeClientInfo(nodeID, raw, nil, seq)
	id := info.GetClientId()

	var replaced *connectedClient
	if prev, ok := r.clients[id]; ok {
		replaced = prev
	}

	var focusedSeq uint64
	if info.GetFocused() {
		focusedSeq = seq
		if info.GetFocusedAt() == nil {
			info.FocusedAt = timestamppb.Now()
		}
	}

	entry := &connectedClient{
		id:           id,
		info:         info,
		connectedSeq: seq,
		focusedSeq:   focusedSeq,
		reqCh:        make(chan queuedClientAction, 16),
		done:         make(chan struct{}),
		pending:      make(map[string]chan *protocol.ClientActionReply),
	}
	r.clients[id] = entry
	return entry, proto.CloneOf(info), replaced
}

func (r *clientRegistry) update(nodeID string, entry *connectedClient, raw *protocol.ConnectedClientInfo) *protocol.ConnectedClientInfo {
	if entry == nil || raw == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.clients[entry.id] != entry {
		return proto.CloneOf(entry.info)
	}
	r.nextSeq++
	seq := r.nextSeq

	wasFocused := entry.info.GetFocused()
	next := sanitizeClientInfo(nodeID, raw, entry.info, entry.connectedSeq)
	next.ClientId = entry.id
	if next.GetFocused() {
		if !wasFocused || next.GetFocusedAt() == nil {
			next.FocusedAt = timestamppb.Now()
		}
		entry.focusedSeq = seq
	} else if entry.info.GetFocusedAt() != nil && next.GetFocusedAt() == nil {
		next.FocusedAt = entry.info.GetFocusedAt()
	}
	entry.info = next
	return proto.CloneOf(next)
}

func (r *clientRegistry) snapshotOf(entry *connectedClient) *protocol.ConnectedClientInfo {
	if entry == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return proto.CloneOf(entry.info)
}

func (r *clientRegistry) unregister(entry *connectedClient) {
	if entry == nil {
		return
	}
	entry.close()
	r.mu.Lock()
	if r.clients[entry.id] == entry {
		delete(r.clients, entry.id)
	}
	r.mu.Unlock()
}

func (r *clientRegistry) list() []*protocol.ConnectedClientInfo {
	r.mu.Lock()
	entries := make([]*connectedClient, 0, len(r.clients))
	for _, c := range r.clients {
		entries = append(entries, c)
	}
	slices.SortFunc(entries, func(a, b *connectedClient) int {
		return cmp.Compare(a.connectedSeq, b.connectedSeq)
	})
	out := make([]*protocol.ConnectedClientInfo, len(entries))
	for i, c := range entries {
		out[i] = proto.CloneOf(c.info)
	}
	r.mu.Unlock()
	return out
}

func (r *clientRegistry) nextRequestID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextSeq++
	return fmt.Sprintf("act-%d", r.nextSeq)
}

func (r *clientRegistry) match(selector string) (*connectedClient, *protocol.ConnectedClientInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.clients) == 0 {
		return nil, nil, &protocol.CodedError{
			Code:    protocol.CodeNoConnectedClient,
			Message: "no UI client is currently connected to this daemon",
		}
	}

	sel := strings.TrimSpace(selector)
	if sel == "" {
		// Default to the sole or most-recently-focused desktop client.
		var candidates []*connectedClient
		for _, c := range r.clients {
			k := strings.ToLower(strings.TrimSpace(c.info.GetKind()))
			if k == "" || k == protocol.ClientKindDesktop {
				candidates = append(candidates, c)
			}
		}
		if len(candidates) == 0 {
			for _, c := range r.clients {
				candidates = append(candidates, c)
			}
		}
		best := candidates[0]
		for _, c := range candidates[1:] {
			if clientMoreRecentlyFocused(c, best) {
				best = c
			}
		}
		return best, proto.CloneOf(best.info), nil
	}

	// 1. Exact client_id match.
	if c, ok := r.clients[sel]; ok {
		return c, proto.CloneOf(c.info), nil
	}

	// 2. Exact/case-insensitive client_name match or unique client_id prefix (>= 4 chars).
	var matches []*connectedClient
	for _, c := range r.clients {
		switch {
		case strings.EqualFold(c.info.GetClientId(), sel):
			return c, proto.CloneOf(c.info), nil
		case strings.EqualFold(c.info.GetClientName(), sel):
			matches = append(matches, c)
		case len(sel) >= 4 && strings.HasPrefix(strings.ToLower(c.info.GetClientId()), strings.ToLower(sel)):
			matches = append(matches, c)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], proto.CloneOf(matches[0].info), nil
	case 0:
		return nil, nil, &protocol.CodedError{
			Code:    protocol.CodeNoConnectedClient,
			Message: fmt.Sprintf("no connected client matching %q", sel),
		}
	default:
		slices.SortFunc(matches, func(a, b *connectedClient) int {
			return cmp.Compare(a.connectedSeq, b.connectedSeq)
		})
		ids := make([]string, len(matches))
		for i, c := range matches {
			ids[i] = c.id
		}
		return nil, nil, &protocol.CodedError{
			Code:    protocol.CodeAmbiguousClient,
			Message: fmt.Sprintf("client %q matches multiple connected clients (%s); specify client_id", sel, strings.Join(ids, ", ")),
		}
	}
}

func clientMoreRecentlyFocused(a, b *connectedClient) bool {
	if a.info.GetFocused() != b.info.GetFocused() {
		return a.info.GetFocused()
	}
	at := protocol.TimeOf(a.info.GetFocusedAt())
	bt := protocol.TimeOf(b.info.GetFocusedAt())
	if !at.Equal(bt) {
		return at.After(bt)
	}
	if a.focusedSeq != b.focusedSeq {
		return a.focusedSeq > b.focusedSeq
	}
	return a.connectedSeq > b.connectedSeq
}

func sanitizeClientInfo(nodeID string, raw, prev *protocol.ConnectedClientInfo, seq uint64) *protocol.ConnectedClientInfo {
	var out *protocol.ConnectedClientInfo
	if raw != nil {
		out = proto.CloneOf(raw)
	} else {
		out = &protocol.ConnectedClientInfo{}
	}
	out.ClientId = strings.TrimSpace(out.GetClientId())
	if out.ClientId == "" {
		if prev != nil && prev.GetClientId() != "" {
			out.ClientId = prev.GetClientId()
		} else {
			out.ClientId = fmt.Sprintf("client-%d", seq)
		}
	}
	out.ClientName = strings.TrimSpace(out.GetClientName())
	if out.ClientName == "" {
		out.ClientName = "mako-gui"
	}
	out.Kind = strings.TrimSpace(out.GetKind())
	if out.Kind == "" {
		out.Kind = protocol.ClientKindDesktop
	}
	out.NodeId = nodeID
	if prev != nil && prev.GetConnectedAt() != nil {
		out.ConnectedAt = prev.GetConnectedAt()
	} else if out.GetConnectedAt() == nil {
		out.ConnectedAt = timestamppb.Now()
	}
	if len(out.GetSupportedActions()) == 0 {
		out.SupportedActions = protocol.SupportedClientActions()
	}
	return out
}

func (d *Daemon) handleWatchClientActions(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) (err error) {
	if fromPeer || isExternalFrontEnd(ctx) {
		return errors.New("watch_client_actions is only allowed on the local daemon socket")
	}
	req, err := protocol.Body[*protocol.WatchClientActions](env)
	if err != nil {
		return err
	}
	nodeID := d.config().NodeID
	entry, snap, replaced := d.clientActions.register(nodeID, req.GetClient())
	if replaced != nil {
		replaced.close()
	}
	defer d.clientActions.unregister(entry)

	if err := stream.Send(protocol.TypeClientActionRegistered, env.GetId(), &protocol.ClientActionRegistered{Client: snap}); err != nil {
		return err
	}

	h := watchStreamFrames(stream, func(frame *protocol.Envelope) bool {
		switch frame.Type() {
		case protocol.TypeWatchClientActions:
			upd, uerr := protocol.Body[*protocol.WatchClientActions](frame)
			if uerr != nil {
				return true
			}
			updated := d.clientActions.update(nodeID, entry, upd.GetClient())
			if frame.GetId() != "" {
				_ = stream.Send(protocol.TypeClientActionRegistered, frame.GetId(), &protocol.ClientActionRegistered{Client: updated})
			}
		case protocol.TypeClientActionReply:
			rep, rerr := protocol.Body[*protocol.ClientActionReply](frame)
			if rerr != nil {
				return true
			}
			if rep.GetClient() != nil {
				d.clientActions.update(nodeID, entry, rep.GetClient())
			}
			entry.pendingMu.Lock()
			ch, ok := entry.pending[rep.GetRequestId()]
			if ok {
				delete(entry.pending, rep.GetRequestId())
			}
			entry.pendingMu.Unlock()
			if ok {
				select {
				case ch <- rep:
				default:
				}
			}
		}
		return true
	})
	defer func() {
		err = h.finish(ctx, env.GetId(), err)
	}()

	for {
		select {
		case act := <-entry.reqCh:
			if (act.ctx != nil && act.ctx.Err() != nil) || (!act.deadline.IsZero() && !time.Now().Before(act.deadline)) {
				continue
			}
			var within time.Duration
			if !act.deadline.IsZero() {
				within = time.Until(act.deadline)
				if within <= 0 {
					continue
				}
			}
			if err := stream.SendWithin(protocol.TypeClientActionRequest, env.GetId(), within, act.req); err != nil {
				return err
			}
		case <-entry.done:
			return nil
		case err := <-h.gone:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func serveClientActionRPC[Req routed, Reply proto.Message](
	d *Daemon,
	ctx context.Context,
	stream *transport.Stream,
	env *protocol.Envelope,
	replyType protocol.Type,
	work func(context.Context, Req) (Reply, error),
) error {
	req, err := protocol.Body[Req](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerRequest(ctx, req); err != nil {
		return err
	}
	if d.isDirectSSH(req.GetNodeId()) {
		return errClientActionsDirectSSH
	}
	reqCtx, stop := requestContext(ctx, stream, env)
	defer stop()

	var reply Reply
	if d.local(req.GetNodeId()) {
		reply, err = work(reqCtx, req)
	} else {
		reply, err = forward[Reply](reqCtx, d, env.Type(), req)
	}
	stop()
	if err != nil {
		return err
	}
	return stream.Send(replyType, env.GetId(), reply)
}

func (d *Daemon) handleListConnectedClients(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveClientActionRPC(d, ctx, stream, env, protocol.TypeConnectedClients, func(reqCtx context.Context, _ *protocol.ListConnectedClients) (*protocol.ConnectedClients, error) {
		list := d.clientActions.list()
		if isFromPeer(reqCtx) {
			for i, c := range list {
				list[i] = d.sanitizeClientInfoForCaller(reqCtx, c)
			}
		}
		return &protocol.ConnectedClients{Clients: list}, nil
	})
}

func (d *Daemon) handleTriggerClientAction(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveClientActionRPC(d, ctx, stream, env, protocol.TypeTriggerClientActionResult, func(reqCtx context.Context, req *protocol.TriggerClientAction) (*protocol.TriggerClientActionResult, error) {
		var (
			res *protocol.TriggerClientActionResult
			err error
		)
		if req.GetAction() == protocol.ClientActionBrowser && isFromPeer(reqCtx) && len(req.GetArgs()) == 1 {
			res, err = d.sendBrowserActionLocal(reqCtx, req.GetClient(), req.GetArgs()[0])
		} else {
			res, err = d.triggerClientActionLocal(reqCtx, req)
		}
		if err != nil {
			return nil, err
		}
		if isFromPeer(reqCtx) && res.GetClient() != nil {
			res.Client = d.sanitizeClientInfoForCaller(reqCtx, res.GetClient())
		}
		return res, nil
	})
}

func (d *Daemon) triggerClientActionLocal(ctx context.Context, req *protocol.TriggerClientAction) (*protocol.TriggerClientActionResult, error) {
	canonAction, err := protocol.ValidateClientAction(req.GetAction(), req.GetArgs())
	if err != nil {
		return nil, err
	}

	target, snap, err := d.clientActions.match(req.GetClient())
	if err != nil {
		return nil, err
	}

	// Enforce strict opt-in security BEFORE resolving session queries or
	// forwarding anything to the client so unopted-in windows cannot be used
	// as a session table oracle.
	if !snap.GetRemoteControlEnabled() {
		label := snap.GetClientName()
		if snap.GetClientId() != "" {
			label = fmt.Sprintf("%s (%s)", cmp.Or(snap.GetClientName(), "client"), snap.GetClientId())
		}
		return nil, &protocol.CodedError{
			Code:    protocol.CodeRemoteControlDisabled,
			Message: fmt.Sprintf("remote control is disabled on client %s (enable Allow remote control in Settings ▸ General)", label),
			Args:    []string{snap.GetClientId()},
		}
	}

	forwardArgs := slices.Clone(req.GetArgs())
	if isFromPeer(ctx) && canonAction == protocol.ClientActionFocusSession {
		resolvedID, err := d.resolvePeerFocusSession(forwardArgs[0])
		if err != nil {
			return nil, err
		}
		forwardArgs = []string{resolvedID}
	}

	reqID := d.clientActions.nextRequestID()
	replyCh := make(chan *protocol.ClientActionReply, 1)

	target.pendingMu.Lock()
	select {
	case <-target.done:
		target.pendingMu.Unlock()
		return nil, &protocol.CodedError{
			Code:    protocol.CodeNoConnectedClient,
			Message: fmt.Sprintf("client %q disconnected", snap.GetClientId()),
		}
	default:
		target.pending[reqID] = replyCh
	}
	target.pendingMu.Unlock()

	defer func() {
		target.pendingMu.Lock()
		delete(target.pending, reqID)
		target.pendingMu.Unlock()
	}()

	waitCtx, cancel := context.WithTimeout(ctx, defaultClientActionTimeout)
	defer cancel()
	deadline, _ := waitCtx.Deadline()

	wireReq := &protocol.ClientActionRequest{
		RequestId: reqID,
		ClientId:  snap.GetClientId(),
		Action:    canonAction,
		Args:      forwardArgs,
		ExpiresAt: timestamppb.New(deadline),
	}

	select {
	case target.reqCh <- queuedClientAction{ctx: waitCtx, deadline: deadline, req: wireReq}:
	case <-target.done:
		return nil, &protocol.CodedError{
			Code:    protocol.CodeNoConnectedClient,
			Message: fmt.Sprintf("client %q disconnected before action could be delivered", snap.GetClientId()),
		}
	case <-waitCtx.Done():
		return nil, fmt.Errorf("timed out queueing action %s for client %q: %w", canonAction, snap.GetClientId(), waitCtx.Err())
	}

	select {
	case rep := <-replyCh:
		// handleWatchClientActions already applied rep.GetClient() once via
		// d.clientActions.update before signalling replyCh.
		updated := d.clientActions.snapshotOf(target)
		if !rep.GetOk() {
			code := strings.TrimSpace(rep.GetErrorCode())
			msg := cmp.Or(strings.TrimSpace(rep.GetMessage()), fmt.Sprintf("client refused action %s", canonAction))
			if isFromPeer(ctx) && canonAction == protocol.ClientActionFocusSession && code == "" {
				msg = fmt.Sprintf("session %q is not available on client", forwardArgs[0])
			}
			if code != "" {
				return nil, &protocol.CodedError{Code: code, Message: msg}
			}
			return nil, errors.New(msg)
		}
		msg := rep.GetMessage()
		if isFromPeer(ctx) && canonAction == protocol.ClientActionFocusSession {
			msg = fmt.Sprintf("focused session %s", forwardArgs[0])
		}
		return &protocol.TriggerClientActionResult{
			Ok:      true,
			Action:  canonAction,
			Message: msg,
			Client:  updated,
		}, nil
	case <-target.done:
		return nil, &protocol.CodedError{
			Code:    protocol.CodeNoConnectedClient,
			Message: fmt.Sprintf("client %q disconnected while executing %s", snap.GetClientId(), canonAction),
		}
	case <-waitCtx.Done():
		return nil, fmt.Errorf("timed out waiting for client %q to acknowledge %s: %w", snap.GetClientId(), canonAction, waitCtx.Err())
	}
}

// Built-in Mako Agent MCP Tools ----------------------------------------------

type listClientsArgs struct {
	Node string `json:"node,omitempty" jsonschema:"Optional target node ID or name. Omit to list UI clients connected to this node's daemon."`
}

type connectedClientSummary struct {
	ClientID             string   `json:"client_id"`
	ClientName           string   `json:"client_name"`
	Kind                 string   `json:"kind"`
	Hostname             string   `json:"hostname,omitempty"`
	PID                  int64    `json:"pid,omitempty"`
	NodeID               string   `json:"node_id,omitempty"`
	Version              string   `json:"version,omitempty"`
	RemoteControlEnabled bool     `json:"remote_control_enabled"`
	Focused              bool     `json:"focused,omitempty"`
	ActiveSpace          string   `json:"active_space,omitempty"`
	ActiveSessionID      string   `json:"active_session_id,omitempty"`
	Zoomed               bool     `json:"zoomed,omitempty"`
	ConnectedAt          string   `json:"connected_at,omitempty"`
	SupportedActions     []string `json:"supported_actions,omitempty"`
}

type listClientsResult struct {
	Clients []connectedClientSummary `json:"clients"`
}

type triggerClientActionArgs struct {
	Client string   `json:"client,omitempty" jsonschema:"Optional target client_id or client_name from list_clients. Omit to target the sole or most-recently-focused desktop client."`
	Action string   `json:"action" jsonschema:"UI action to run on an opt-in desktop client: focus_session, zoom_pane, unzoom_pane, toggle_zoom, switch_space, open_settings, open_palette, or focus_window."`
	Args   []string `json:"args,omitempty" jsonschema:"Action arguments (e.g. [session_id] for focus_session, [space] for switch_space, optional [section] for open_settings, optional [query] for open_palette)."`
	Node   string   `json:"node,omitempty" jsonschema:"Optional node ID or name when targeting a client connected to another node."`
}

type triggerClientActionMCPResult struct {
	OK      bool                    `json:"ok"`
	Action  string                  `json:"action"`
	Message string                  `json:"message,omitempty"`
	Client  *connectedClientSummary `json:"client,omitempty"`
}

func summarizeConnectedClient(c *protocol.ConnectedClientInfo) connectedClientSummary {
	if c == nil {
		return connectedClientSummary{}
	}
	var connectedAt string
	if t := protocol.TimeOf(c.GetConnectedAt()); !t.IsZero() {
		connectedAt = t.UTC().Format(time.RFC3339)
	}
	return connectedClientSummary{
		ClientID:             c.GetClientId(),
		ClientName:           c.GetClientName(),
		Kind:                 c.GetKind(),
		Hostname:             c.GetHostname(),
		PID:                  c.GetPid(),
		NodeID:               c.GetNodeId(),
		Version:              c.GetVersion(),
		RemoteControlEnabled: c.GetRemoteControlEnabled(),
		Focused:              c.GetFocused(),
		ActiveSpace:          c.GetActiveSpace(),
		ActiveSessionID:      c.GetActiveSessionId(),
		Zoomed:               c.GetZoomed(),
		ConnectedAt:          connectedAt,
		SupportedActions:     slices.Clone(c.GetSupportedActions()),
	}
}

func (d *Daemon) resolveMCPTargetNode(sessionID, nodeRef string) (string, error) {
	if d.sandboxed(sessionID) {
		return "", errSandboxClientActions
	}
	ref := strings.TrimSpace(nodeRef)
	if ref == "" || d.local(ref) || strings.EqualFold(ref, d.config().Name) {
		return "", nil
	}
	for _, n := range d.nodes() {
		if n.GetId() == ref || strings.EqualFold(n.GetName(), ref) {
			if d.local(n.GetId()) {
				return "", nil
			}
			return n.GetId(), nil
		}
	}
	return "", fmt.Errorf("unknown node %q", ref)
}

func (d *Daemon) addClientActionTools(server *sdk.Server, peer *agentPeer) {
	sdk.AddTool(server, &sdk.Tool{
		Name:        toolListClients,
		Description: "List connected Mako UI clients (such as mako-gui desktop windows) registered with this node's daemon (or another node via node), including each client's client_id, client_name, active_space, active_session_id, zoomed state, and whether opt-in remote control (remote_control_enabled) is turned on.",
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in listClientsArgs) (*sdk.CallToolResult, listClientsResult, error) {
		s, err := d.projectCaller(peer)
		if err != nil {
			return nil, listClientsResult{}, err
		}
		targetNode, err := d.resolveMCPTargetNode(s.ID(), in.Node)
		if err != nil {
			return nil, listClientsResult{}, err
		}
		var list []*protocol.ConnectedClientInfo
		if targetNode == "" {
			list = d.clientActions.list()
		} else {
			res, ferr := forward[*protocol.ConnectedClients](ctx, d, protocol.TypeListConnectedClients, &protocol.ListConnectedClients{NodeId: targetNode})
			if ferr != nil {
				return nil, listClientsResult{}, ferr
			}
			list = res.GetClients()
		}
		out := make([]connectedClientSummary, len(list))
		for i, c := range list {
			out[i] = summarizeConnectedClient(c)
		}
		return nil, listClientsResult{Clients: out}, nil
	})

	sdk.AddTool(server, &sdk.Tool{
		Name:        toolTriggerClientAction,
		Description: "Trigger an app-level UI action (focus_session, zoom_pane, unzoom_pane, toggle_zoom, switch_space, open_settings, open_palette, or focus_window) on a connected Mako desktop client. Requires the user to have enabled 'Allow remote control' in Settings ▸ General on that client (remote_control_enabled=true in list_clients); otherwise refused with remote_control_disabled.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in triggerClientActionArgs) (*sdk.CallToolResult, triggerClientActionMCPResult, error) {
		s, err := d.projectCaller(peer)
		if err != nil {
			return nil, triggerClientActionMCPResult{}, err
		}
		targetNode, err := d.resolveMCPTargetNode(s.ID(), in.Node)
		if err != nil {
			return nil, triggerClientActionMCPResult{}, err
		}
		req := &protocol.TriggerClientAction{
			NodeId: targetNode,
			Client: in.Client,
			Action: in.Action,
			Args:   slices.Clone(in.Args),
		}
		var res *protocol.TriggerClientActionResult
		if targetNode == "" {
			res, err = d.triggerClientActionLocal(ctx, req)
		} else {
			res, err = forward[*protocol.TriggerClientActionResult](ctx, d, protocol.TypeTriggerClientAction, req)
		}
		if err != nil {
			return nil, triggerClientActionMCPResult{}, err
		}
		var summary *connectedClientSummary
		if res.GetClient() != nil {
			cs := summarizeConnectedClient(res.GetClient())
			summary = &cs
		}
		return nil, triggerClientActionMCPResult{
			OK:      res.GetOk(),
			Action:  res.GetAction(),
			Message: res.GetMessage(),
			Client:  summary,
		}, nil
	})
}

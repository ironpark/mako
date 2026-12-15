package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// errPeerSSHHostDenied is returned when a mesh peer targets a node-local SSH
// host ("ssh:<id>"), a locally-owned direct-SSH session, or a non-peer-visible
// local parent session or agent block.
var errPeerSSHHostDenied = errors.New("SSH host targets are local-only")

type parentSessionTargeted interface {
	GetParentSessionId() string
}

type parentNodeTargeted interface {
	GetParentNodeId() string
}

type toSessionTargeted interface {
	GetToSessionId() string
}

type fromSessionTargeted interface {
	GetFromSessionId() string
}

func isSSHNodeID(nodeID string) bool {
	return config.IsSSHNodeID(strings.TrimSpace(nodeID))
}

// peerVisibleNode reports whether mesh peers (and peer-safe domains such as
// plugins) may learn of nodeID. Node-local SSH hosts ("ssh:<id>") are never
// peer-visible.
func (d *Daemon) peerVisibleNode(nodeID string) bool {
	return !isSSHNodeID(nodeID)
}

// isLocalSSHSession reports whether session id (live, saved, or in-flight
// starting) belongs to a node-local SSH host ("ssh:<id>") or carries
// CapDirectSSH.
func (d *Daemon) isLocalSSHSession(id string) bool {
	id = strings.TrimSpace(id)
	if d == nil || id == "" {
		return false
	}
	if d.sessions != nil {
		if s, ok := d.sessions.get(id); ok {
			info := s.Info()
			if isSSHNodeID(info.GetNodeId()) || info.GetCaps()&protocol.CapDirectSSH != 0 {
				return true
			}
		}
	}
	if nodeID, reqNodeID, kept := d.storeSessions().NodeIDs(id); kept {
		if isSSHNodeID(nodeID) || isSSHNodeID(reqNodeID) {
			return true
		}
	}
	if nodeID, reqNodeID, ok := d.storeSessions().RunNodeIDs(id); ok {
		if isSSHNodeID(nodeID) || isSSHNodeID(reqNodeID) {
			return true
		}
	}
	return false
}

// peerVisibleSessionInfo reports whether info describes a session that mesh
// peers and plugins may observe.
func (d *Daemon) peerVisibleSessionInfo(info *protocol.SessionInfo) bool {
	if info == nil {
		return false
	}
	if !d.peerVisibleNode(info.GetNodeId()) {
		return false
	}
	if info.GetCaps()&protocol.CapDirectSSH != 0 {
		return false
	}
	if id := strings.TrimSpace(info.GetId()); id != "" && d.isLocalSSHSession(id) {
		return false
	}
	return true
}

// peerVisibleLocalSession reports whether id names a session that currently
// exists on this daemon (live, saved, or starting) and is visible to mesh
// peers. Unknown, closed, and direct-SSH sessions all fail closed (false).
func (d *Daemon) peerVisibleLocalSession(id string) bool {
	id = strings.TrimSpace(id)
	if d == nil || id == "" {
		return false
	}
	if d.isLocalSSHSession(id) {
		return false
	}
	if d.sessions != nil {
		if _, ok := d.sessions.get(id); ok {
			return true
		}
	}
	if rec, kept := d.storeSessions().Get(id); kept && rec != nil {
		return true
	}
	if _, ok := d.storeSessions().RunPersist(id); ok {
		return true
	}
	return false
}

// peerVisibleAgentBlock reports whether the caller of ctx may list, watch, or
// interact with agent UI blocks belonging to sessionID. Local callers see all
// blocks; mesh peers fail closed unless sessionID is a currently existing,
// peer-visible local session.
func (d *Daemon) peerVisibleAgentBlock(ctx context.Context, sessionID string) bool {
	if !isFromPeer(ctx) {
		return true
	}
	return d.peerVisibleLocalSession(sessionID)
}

// hidesAgentBlock reports whether the caller of ctx is kept from the agent UI
// blocks of sessionID.
func (d *Daemon) hidesAgentBlock(ctx context.Context, sessionID string) bool {
	return !d.peerVisibleAgentBlock(ctx, sessionID)
}

// maskPeerParent masks a session's parent reference for mesh peers whenever
// the parent is an SSH node or a non-peer-visible local session (including a
// live, starting, or closed direct-SSH parent). Remote non-SSH mesh parents
// are preserved.
func (d *Daemon) maskPeerParent(parentID, parentNodeID string) (string, string) {
	parentID = strings.TrimSpace(parentID)
	parentNodeID = strings.TrimSpace(parentNodeID)
	if !d.peerVisibleNode(parentNodeID) {
		return "", ""
	}
	if parentID == "" {
		return "", parentNodeID
	}
	if parentNodeID == "" || d.local(parentNodeID) {
		if !d.peerVisibleLocalSession(parentID) {
			return "", ""
		}
		return parentID, parentNodeID
	}
	if d.isLocalSSHSession(parentID) {
		return "", parentNodeID
	}
	return parentID, parentNodeID
}

// denyPeerSSHTarget rejects requests from mesh peers targeting any SSH host
// ("ssh:<id>") or any locally-held direct-SSH session.
func (d *Daemon) denyPeerSSHTarget(ctx context.Context, nodeID, sessionID string) error {
	if !isFromPeer(ctx) {
		return nil
	}
	nodeID = strings.TrimSpace(nodeID)
	sessionID = strings.TrimSpace(sessionID)
	if !d.peerVisibleNode(nodeID) || (sessionID != "" && d.isLocalSSHSession(sessionID)) {
		return errPeerSSHHostDenied
	}
	return nil
}

// denyPeerSession enforces local-only SSH isolation at the session lookup
// layer after resolving a session's info, failing closed for mesh peers before
// touching any bridge, PTY, transcript, or worktree.
func (d *Daemon) denyPeerSession(ctx context.Context, targetNodeID, sessionID string, info *protocol.SessionInfo) error {
	if !isFromPeer(ctx) {
		return nil
	}
	if err := d.denyPeerSSHTarget(ctx, targetNodeID, sessionID); err != nil {
		return err
	}
	if info != nil && !d.peerVisibleSessionInfo(info) {
		return errPeerSSHHostDenied
	}
	return nil
}

// denyPeerRequest enforces the daemon's peer-visibility rule across all
// session/node target fields carried by a peer-originated RPC request,
// including NodeId, SessionId/SourceSessionId, From/ToSessionId, and
// ParentSessionId/ParentNodeId.
func (d *Daemon) denyPeerRequest(ctx context.Context, req any) error {
	if !isFromPeer(ctx) || req == nil {
		return nil
	}
	var nodeID string
	if r, ok := req.(routed); ok {
		nodeID = strings.TrimSpace(r.GetNodeId())
	}
	if err := d.denyPeerSSHTarget(ctx, nodeID, localSessionID(req)); err != nil {
		return err
	}
	if ts, ok := req.(toSessionTargeted); ok {
		if toID := strings.TrimSpace(ts.GetToSessionId()); toID != "" && d.isLocalSSHSession(toID) {
			return errPeerSSHHostDenied
		}
	}
	if fs, ok := req.(fromSessionTargeted); ok {
		if fromID := strings.TrimSpace(fs.GetFromSessionId()); fromID != "" && d.isLocalSSHSession(fromID) {
			return errPeerSSHHostDenied
		}
	}
	if ps, ok := req.(parentSessionTargeted); ok {
		parentID := strings.TrimSpace(ps.GetParentSessionId())
		var parentNodeID string
		if pn, ok := req.(parentNodeTargeted); ok {
			parentNodeID = strings.TrimSpace(pn.GetParentNodeId())
			if !d.peerVisibleNode(parentNodeID) {
				return errPeerSSHHostDenied
			}
		}
		if parentID != "" {
			if d.isLocalSSHSession(parentID) {
				return errPeerSSHHostDenied
			}
			if (nodeID == "" || d.local(nodeID)) && (parentNodeID == "" || d.local(parentNodeID)) {
				if !d.peerVisibleLocalSession(parentID) {
					return errPeerSSHHostDenied
				}
			}
		}
	}
	if tca, ok := req.(*protocol.TriggerClientAction); ok {
		if protocol.NormalizeClientAction(tca.GetAction()) == protocol.ClientActionFocusSession && len(tca.GetArgs()) > 0 {
			targetSess := strings.TrimSpace(tca.GetArgs()[0])
			if err := d.denyPeerSSHTarget(ctx, nodeID, targetSess); err != nil {
				return err
			}
			if (nodeID == "" || d.local(nodeID)) && targetSess != "" && d.peerMatchesLocalSSHSession(targetSess) {
				return errPeerSSHHostDenied
			}
		}
	}
	return nil
}

func sessionMatchesActionQuery(id, name, q string) bool {
	return strings.EqualFold(id, q) ||
		(name != "" && strings.EqualFold(name, q)) ||
		(len(q) >= 4 && strings.HasPrefix(strings.ToLower(id), strings.ToLower(q)))
}

// peerMatchesLocalSSHSession reports whether query (exact ID, case-insensitive
// session name, or >=4-char ID prefix as matched by focus_session) could target
// a local direct-SSH or tunneled SSH-daemon session.
func (d *Daemon) peerMatchesLocalSSHSession(query string) bool {
	q := strings.TrimSpace(query)
	if d == nil || q == "" {
		return false
	}
	if d.isLocalSSHSession(q) {
		return true
	}
	if d.sessions != nil {
		for _, info := range d.sessions.list() {
			if !d.isLocalSSHSession(info.GetId()) && !isSSHNodeID(info.GetNodeId()) && info.GetCaps()&protocol.CapDirectSSH == 0 {
				continue
			}
			if sessionMatchesActionQuery(info.GetId(), info.GetName(), q) {
				return true
			}
		}
	}
	for _, rec := range d.storeSessions().AllRecords() {
		if !isSSHNodeID(rec.Def.NodeID) && !isSSHNodeID(rec.Def.Request.GetNodeId()) {
			continue
		}
		if sessionMatchesActionQuery(rec.ID, rec.Meta.Name, q) {
			return true
		}
	}
	if d.ssh != nil {
		for _, info := range d.ssh.daemonSessions() {
			if d.peerVisibleClientActiveSession(info.GetId()) {
				continue
			}
			if sessionMatchesActionQuery(info.GetId(), info.GetName(), q) {
				return true
			}
		}
	}
	return false
}

// resolvePeerFocusSession resolves a peer caller's focus_session query strictly
// against the daemon's peer-visible session set, returning the exact canonical
// session ID or an error without ever matching or leaking direct-SSH or
// tunneled-SSH sessions.
func (d *Daemon) resolvePeerFocusSession(query string) (string, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return "", &protocol.CodedError{
			Code:    protocol.CodeInvalidClientAction,
			Message: "focus_session requires a <session-id> argument",
		}
	}
	visible := appendUnlisted(d.listSessionsForCaller(true), d.meshSessions(d.routing()))
	peerSet := make([]*protocol.SessionInfo, 0, len(visible))
	for _, info := range visible {
		if d.peerVisibleSessionInfo(info) {
			peerSet = append(peerSet, info)
		}
	}
	for _, info := range peerSet {
		if info.GetId() == q {
			return info.GetId(), nil
		}
	}
	if d.peerMatchesLocalSSHSession(q) {
		return "", errPeerSSHHostDenied
	}
	var matches []*protocol.SessionInfo
	for _, info := range peerSet {
		if strings.EqualFold(info.GetName(), q) && info.GetName() != "" {
			matches = append(matches, info)
			continue
		}
		if len(q) >= 4 && strings.HasPrefix(strings.ToLower(info.GetId()), strings.ToLower(q)) {
			matches = append(matches, info)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0].GetId(), nil
	case 0:
		return "", fmt.Errorf("unknown session %q", q)
	default:
		ids := make([]string, len(matches))
		for i, s := range matches {
			ids[i] = s.GetId()
		}
		slices.Sort(ids)
		return "", fmt.Errorf("session %q is ambiguous (%s)", q, strings.Join(ids, ", "))
	}
}

// sanitizeClientInfoForCaller strips non-peer-visible ActiveSessionId (such as
// direct-SSH, tunneled-SSH, or unknown/dangling session IDs) when answering a
// mesh peer, leaving local front-end responses untouched.
func (d *Daemon) sanitizeClientInfoForCaller(ctx context.Context, info *protocol.ConnectedClientInfo) *protocol.ConnectedClientInfo {
	if info == nil || !isFromPeer(ctx) {
		return info
	}
	sid := strings.TrimSpace(info.GetActiveSessionId())
	if sid == "" || d.peerVisibleClientActiveSession(sid) {
		return info
	}
	cp := proto.CloneOf(info)
	cp.ActiveSessionId = ""
	return cp
}

func (d *Daemon) peerVisibleClientActiveSession(sessionID string) bool {
	if d.peerVisibleLocalSession(sessionID) {
		return true
	}
	if d.isLocalSSHSession(sessionID) {
		return false
	}
	for _, info := range d.meshSessions(d.routing()) {
		if info.GetId() == sessionID && d.peerVisibleSessionInfo(info) {
			return true
		}
	}
	return false
}

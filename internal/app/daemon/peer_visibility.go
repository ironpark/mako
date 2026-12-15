package daemon

import (
	"context"
	"errors"
	"strings"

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

type originNodeTargeted interface {
	GetOriginNodeId() string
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
	if on, ok := req.(originNodeTargeted); ok {
		if !d.peerVisibleNode(on.GetOriginNodeId()) {
			return errPeerSSHHostDenied
		}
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
	return nil
}

package mobiled

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/internal/wire/workspace"
	"github.com/ironpark/mako/pkg/crdt"
	"github.com/ironpark/mako/pkg/fsutil"
)

type workspaces struct {
	mu      sync.Mutex
	dir     string
	path    string
	state   *protocol.WorkspaceState
	digest  []byte
	clock   *crdt.Clock
	writeMu sync.Mutex
}

func physNow() int64 { return time.Now().UnixMilli() }

func (w *workspaces) load(dir, node string) {
	w.mu.Lock()
	w.dir, w.path = dir, filepath.Join(dir, "workspace.pb")
	kept := &protocol.Workspace{}
	if data, err := os.ReadFile(w.path); err == nil && proto.Unmarshal(data, kept) != nil {
		kept = &protocol.Workspace{}
	}
	st, now := kept.GetState(), physNow()
	changed := false
	if workspace.Empty(st) && len(kept.GetDoc()) > 0 {
		if took, err := workspace.FromLegacy(kept.GetDoc(), now); err == nil {
			st, changed = took, true
		}
	}
	if st == nil {
		st = &protocol.WorkspaceState{}
	}
	w.clock = crdt.NewClock(node, workspace.Anchored(st, node))
	workspace.Observe(st, w.clock, now)
	changed = workspace.Heal(st, w.clock, now) || changed
	w.setLocked(st)
	w.mu.Unlock()
	if changed {
		w.save()
	}
}

func (w *workspaces) setLocked(st *protocol.WorkspaceState) {
	w.state, w.digest = st, workspace.Digest(st)
}

func (w *workspaces) get(withDigest bool) *protocol.Workspace {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := &protocol.Workspace{State: w.state}
	if withDigest {
		out.Digest = w.digest
	}
	return out
}

func (w *workspaces) shared() *protocol.Workspace { return w.get(true) }

func (w *workspaces) currentDigest() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.digest
}

func (w *workspaces) editChecked(delta *protocol.WorkspaceState, check func(*protocol.WorkspaceState) error) (bool, error) {
	var err error
	changed := w.change(func(next *protocol.WorkspaceState, now int64) bool {
		if check != nil {
			if err = check(next); err != nil {
				return false
			}
		}
		healed := workspace.Heal(next, w.clock, now)
		workspace.Stamp(delta, w.clock, now)
		return workspace.Merge(next, delta, w.clock, now) || healed
	})
	return changed, err
}

func (w *workspaces) takeLegacy(doc []byte) bool {
	return w.change(func(next *protocol.WorkspaceState, now int64) bool {
		took, err := workspace.FromLegacy(doc, now)
		if err != nil {
			return false
		}
		merged := workspace.Merge(next, took, w.clock, now)
		if workspace.Anchored(next, w.clock.NodeID()) {
			w.clock.Anchor()
		}
		return merged
	})
}

func (w *workspaces) merge(ws *protocol.Workspace) bool {
	if st := ws.GetState(); st != nil {
		if len(ws.GetDigest()) > 0 && bytes.Equal(ws.GetDigest(), w.currentDigest()) {
			return false
		}
		return w.change(func(next *protocol.WorkspaceState, now int64) bool {
			changed := workspace.Merge(next, st, w.clock, now)
			w.clock.Anchor()
			return changed
		})
	}
	if len(ws.GetDoc()) == 0 {
		return false
	}
	return w.change(func(next *protocol.WorkspaceState, now int64) bool {
		if !workspace.Empty(next) {
			return false
		}
		took, err := workspace.FromLegacy(ws.GetDoc(), now)
		if err != nil {
			return false
		}
		changed := workspace.Merge(next, took, w.clock, now)
		w.clock.Anchor()
		return changed
	})
}

func (w *workspaces) change(fn func(next *protocol.WorkspaceState, now int64) bool) bool {
	w.mu.Lock()
	next := proto.CloneOf(w.state)
	if !fn(next, physNow()) {
		w.mu.Unlock()
		return false
	}
	w.setLocked(next)
	w.mu.Unlock()
	w.save()
	return true
}

func (w *workspaces) save() {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	w.mu.Lock()
	kept := &protocol.Workspace{State: w.state}
	path := w.path
	w.mu.Unlock()
	data, err := proto.Marshal(kept)
	if path != "" && err == nil {
		_ = fsutil.Write(path, data)
	}
}

func (d *Daemon) syncsWorkspace() bool {
	return d.config().Workspace.Syncs(d.workspace.dir)
}

func (d *Daemon) takeWorkspace(from string, ws *protocol.Workspace) {
	switch {
	case ws == nil:
	case ws.GetState() == nil && len(ws.GetDigest()) > 0:
		if !bytes.Equal(ws.GetDigest(), d.workspace.currentDigest()) {
			d.fetchWorkspace(from)
		}
	case d.workspace.merge(ws):
		d.changes.fireWorkspace()
	}
}

func (d *Daemon) fetchWorkspace(nodeID string) {
	d.mu.Lock()
	if d.fetching == nil {
		d.fetching = map[string]bool{}
	}
	if d.fetching[nodeID] {
		d.mu.Unlock()
		return
	}
	d.fetching[nodeID] = true
	d.mu.Unlock()
	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.fetching, nodeID)
			d.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(d.ctx, forwardWithin)
		defer cancel()
		node, err := d.node(nodeID)
		if err != nil {
			return
		}
		peer, err := d.peerStream(ctx, node)
		if err != nil {
			return
		}
		defer peer.Close()
		ws, err := transport.Ask[*protocol.Workspace](ctx, peer, protocol.TypeGetWorkspace, &protocol.GetWorkspace{NodeId: nodeID})
		if err != nil || ws.GetState() == nil || len(ws.GetDigest()) == 0 {
			return
		}
		if d.workspace.merge(&protocol.Workspace{State: ws.GetState(), Digest: ws.GetDigest()}) {
			d.changes.fireWorkspace()
		}
	}()
}

func (d *Daemon) handleWorkspace(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if env.Type() == protocol.TypeGetWorkspace {
		req, err := protocol.Body[*protocol.GetWorkspace](env)
		if err != nil {
			return err
		}
		if !d.local(req.GetNodeId()) {
			return d.forwardUnary(ctx, stream, env, req)
		}
		return stream.Send(protocol.TypeWorkspace, env.GetId(), d.workspace.get(d.syncsWorkspace()))
	}
	ws, err := protocol.Body[*protocol.Workspace](env)
	if err != nil {
		return err
	}
	if !d.local(ws.GetToNode()) {
		return d.forwardUnary(ctx, stream, env, givenTo{ws})
	}
	if fromPeer && (ws.GetState() == nil || len(ws.GetDoc()) > 0) {
		return errors.New("a peer gives the workspace a delta only")
	}
	changed := false
	switch {
	case ws.GetState() != nil:
		var editErr error
		changed, editErr = d.workspace.editChecked(ws.GetState(), workspace.CheckLayoutCAS(ws.GetState()))
		if editErr != nil {
			return editErr
		}
	case len(ws.GetDoc()) > 0:
		changed = d.workspace.takeLegacy(ws.GetDoc())
	}
	if changed {
		d.changes.fireWorkspace()
	}
	return stream.Send(protocol.TypeWorkspace, env.GetId(), d.workspace.get(d.syncsWorkspace()))
}

type givenTo struct{ *protocol.Workspace }

func (w givenTo) GetNodeId() string { return w.GetToNode() }

package daemon

import (
	"context"
	"errors"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// Peer-to-peer plugin SQLite CRDT sync (revision 43).
//
// Each node advertises a 32-byte plugin_sync_digest inside its shared
// NodeState to mutually trusted peers while workspace sharing is enabled.
// When a peer's digest differs from ours, we open a TypeSyncPluginDB exchange
// on one stream: we send our summary (buckets without rows), the peer replies
// with its own, and we push, page by page, every bucket the peer differs on.
// The peer, having seen our summary, pushes its differing buckets back on a
// stream of its own. plugin.Manager holds the protocol; this is transport.

const (
	pluginSyncSessionTimeout = 5 * time.Minute  // one whole exchange, however many pages
	pluginSyncRoundTimeout   = 15 * time.Second // one message and its reply
)

var errPluginSyncPeer = errors.New("plugin DB sync is only accepted from a mutually trusted peer")

func (d *Daemon) pluginSyncDigest() []byte {
	if d.plugins == nil || !d.syncsWorkspace() {
		return nil
	}
	return d.plugins.SyncDigest()
}

func (d *Daemon) takePluginSyncDigest(fromNodeID string, remoteDigest []byte) {
	if d.plugins == nil || !d.syncsWorkspace() {
		return
	}
	if d.plugins.SyncWanted(fromNodeID, remoteDigest) {
		d.syncPluginDBWithPeer(fromNodeID, nil)
	}
}

// syncPluginDBWithPeer opens an exchange with nodeID, or, given the summary
// nodeID opened one with, pushes back the buckets that summary differs on.
// At most one runs per peer; a request meanwhile is dropped, and the digests
// the peer keeps advertising bring it back if still needed.
func (d *Daemon) syncPluginDBWithPeer(nodeID string, remoteSummary *protocol.PluginSyncBundle) {
	d.mu.Lock()
	if d.syncingPluginDB == nil {
		d.syncingPluginDB = map[string]bool{}
	}
	if d.syncingPluginDB[nodeID] {
		d.mu.Unlock()
		return
	}
	d.syncingPluginDB[nodeID] = true
	d.mu.Unlock()

	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.syncingPluginDB, nodeID)
			d.mu.Unlock()
		}()
		node, err := d.node(nodeID)
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(d.ctx, pluginSyncSessionTimeout)
		defer cancel()
		var stream *transport.Stream
		defer func() {
			if stream != nil {
				stream.Close()
			}
		}()
		// The stream opens on the first message, so a push-back with
		// nothing to push costs no stream.
		ask := func(b *protocol.PluginSyncBundle) (*protocol.PluginSyncBundle, error) {
			if stream == nil {
				s, err := d.peerStream(ctx, node)
				if err != nil {
					return nil, err
				}
				stream = s
			}
			rctx, rcancel := context.WithTimeout(ctx, pluginSyncRoundTimeout)
			defer rcancel()
			return transport.Ask[*protocol.PluginSyncBundle](rctx, stream, protocol.TypeSyncPluginDB, &protocol.SyncPluginDB{Bundle: b})
		}
		var changed bool
		if remoteSummary == nil {
			changed, err = d.plugins.SyncWithPeer(nodeID, ask)
		} else {
			changed, _, err = d.plugins.PushSync(remoteSummary, ask)
		}
		if err != nil {
			d.log.Debug("plugin db sync failed", "node", nodeID, "err", err)
		}
		if changed {
			d.changes.firePlugins()
		}
	}()
}

func (d *Daemon) isMutuallyTrustedPeer(ctx context.Context) bool {
	if d.p2p == nil {
		return false
	}
	p, ok := d.p2p.Peer(peerOf(ctx))
	return ok && p.Trusts && p.TrustedBy
}

// nodeOfPeer returns the ID of the node whose IVNP peer ID is peerID.
func (d *Daemon) nodeOfPeer(peerID string) string {
	if peerID == "" || d.peers == nil {
		return ""
	}
	for _, n := range d.peers.list() {
		if n.GetPeerId() == peerID {
			return n.GetId()
		}
	}
	return ""
}

func (d *Daemon) handleSyncPluginDB(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if !fromPeer || d.plugins == nil || !d.syncsWorkspace() || !d.isMutuallyTrustedPeer(ctx) {
		return errPluginSyncPeer
	}
	req, err := protocol.Body[*protocol.SyncPluginDB](env)
	if err != nil {
		return err
	}
	reply, changed, pushBack := d.plugins.HandleSyncRequest(req.GetBundle())
	if changed {
		d.changes.firePlugins()
	}
	if err := stream.Send(protocol.TypePluginSyncBundle, env.GetId(), reply); err != nil {
		return err
	}
	if pushBack {
		if nodeID := d.nodeOfPeer(peerOf(ctx)); nodeID != "" {
			d.syncPluginDBWithPeer(nodeID, req.GetBundle())
		}
	}
	return nil
}

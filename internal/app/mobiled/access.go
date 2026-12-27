package mobiled

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/sys/textutil"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

const (
	maxRequests = 32
	maxNote     = 500
	pairTTL     = 10 * time.Minute
)

type accessRequests struct {
	mu      sync.Mutex
	waiting map[string]accessRequest
}

type accessRequest struct {
	req  *protocol.AccessRequest
	peer p2p.Peer
}

func (a *accessRequests) put(r accessRequest) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.waiting == nil {
		a.waiting = map[string]accessRequest{}
	}
	id := r.req.GetNode().GetId()
	if _, ok := a.waiting[id]; !ok && len(a.waiting) >= maxRequests {
		oldest := ""
		for k, w := range a.waiting {
			if oldest == "" || w.req.GetAt().AsTime().Before(a.waiting[oldest].req.GetAt().AsTime()) {
				oldest = k
			}
		}
		delete(a.waiting, oldest)
	}
	a.waiting[id] = r
}

func (a *accessRequests) get(node string) (accessRequest, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.waiting[node]
	return r, ok
}

func (a *accessRequests) drop(node string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.waiting[node]
	delete(a.waiting, node)
	return ok
}

// dropPeer forgets the peer's request, whatever node it was made as.
func (a *accessRequests) dropPeer(id p2p.PeerID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	maps.DeleteFunc(a.waiting, func(_ string, r accessRequest) bool { return r.peer.ID == id })
}

// refile keeps the peer's request by the ID and name it goes by now.
func (a *accessRequests) refile(p p2p.Peer) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, r := range a.waiting {
		if r.peer.ID != p.ID || id == p.Record() && r.peer.Name == p.Name {
			continue
		}
		r.peer, r.req = p, proto.CloneOf(r.req)
		r.req.Node.Id, r.req.Node.Name = p.Record(), p.Name
		delete(a.waiting, id)
		a.waiting[p.Record()] = r
		return
	}
}

func (a *accessRequests) list() []*protocol.AccessRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]*protocol.AccessRequest, 0, len(a.waiting))
	for _, r := range a.waiting {
		out = append(out, r.req)
	}
	slices.SortFunc(out, func(x, y *protocol.AccessRequest) int { return x.GetAt().AsTime().Compare(y.GetAt().AsTime()) })
	return out
}

type pairing struct {
	mu      sync.Mutex
	token   string
	expires time.Time
}

func (p *pairing) renew() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.token, p.expires = p2p.NewPairToken(), time.Now().Add(pairTTL)
}

func (p *pairing) drop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.token = ""
}

func (p *pairing) current() (string, time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.token != "" && time.Now().After(p.expires) {
		p.token = ""
	}
	return p.token, p.expires
}

func (p *pairing) use(token string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p2p.SameToken(token, p.token) || time.Now().After(p.expires) {
		return false
	}
	p.token = ""
	return true
}

func (d *Daemon) takeAccessRequest(from p2p.Peer, note, token string) {
	if from.Trusts || from.Record() == "" {
		return
	}
	if token != "" && d.pairing.use(token) {
		if err := d.p2p.Keys().Add(from.Key, nodeComment(from.Name)); err != nil {
			d.log.Warn("could not let in a node that read the pairing code", "node", from.Name, "err", err)
			return
		}
		d.log.Info("a node that read the pairing code is let in", "node", from.Name, "key", fingerprint(from.Key))
		d.access.dropPeer(from.ID)
		d.p2p.Reconsider()
		d.changes.fireAccess()
		return
	}
	note = textutil.OneLine(note, maxNote)
	node, ok := d.peers.get(from.Record())
	if !ok || node.GetPeerId() != from.ID.String() {
		node = &protocol.Node{Id: from.Record(), Name: from.Name, PeerId: from.ID.String()}
	}
	d.access.put(accessRequest{peer: from, req: &protocol.AccessRequest{
		Node:  node,
		Key:   accessKey(from.Key, nodeComment(from.Name)),
		Owner: accessKey(from.Owner, ""),
		Note:  note,
		At:    timestamppb.Now(),
	}})
	d.log.Info("a node asks to be let in", "node", from.Name, "key", fingerprint(from.Key), "owner", fingerprint(from.Owner))
	d.changes.fireAccess()
}

func nodeComment(name string) string { return "mako node " + name }

func accessKey(key ssh.PublicKey, comment string) *protocol.AccessKey {
	if key == nil {
		return nil
	}
	return &protocol.AccessKey{
		Fingerprint: ssh.FingerprintSHA256(key),
		Type:        key.Type(),
		Comment:     comment,
		Line:        p2p.KeyLine(key, comment),
	}
}

func (d *Daemon) accessInfo() *protocol.AccessInfo {
	cfg := d.config()
	info := &protocol.AccessInfo{
		Key:      accessKey(d.p2p.Key(), nodeComment(cfg.Name)),
		Owner:    accessKey(d.p2p.Owner(), ""),
		Requests: d.access.list(),
	}
	if token, expires := d.pairing.current(); token != "" {
		code := p2p.Pairing{ID: d.peerID(), Name: cfg.Name, Token: token, Addrs: d.multiaddrs()}
		info.Pairing = &protocol.Pairing{Link: code.Link(), Expires: timestamppb.New(expires)}
	}
	for _, keys := range []*p2p.Keys{d.p2p.Keys(), d.p2p.SSHKeys()} {
		for _, k := range keys.List() {
			key := accessKey(k.Key, k.Comment)
			if keys.ReadOnly() {
				key.Source = keys.Path()
			}
			info.Keys = append(info.Keys, key)
		}
	}
	return info
}

func (d *Daemon) handleAccess(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer {
		return errors.New("access is for this node's own front-ends")
	}
	r, err := protocol.Body[*protocol.Access](env)
	if err != nil {
		return err
	}
	if d.p2p == nil {
		return errors.New("the mesh is off on this node")
	}
	joined, err := d.changeAccess(ctx, r)
	if err != nil {
		return err
	}
	info := d.accessInfo()
	info.Joined = joined
	return stream.Send(protocol.TypeAccessInfo, env.GetId(), info)
}

func (d *Daemon) changeAccess(ctx context.Context, r *protocol.Access) (string, error) {
	if r.GetOp() == "join" {
		return d.join(ctx, r.GetKey(), r.GetNote())
	}
	return "", d.changeKeys(ctx, r)
}

func (d *Daemon) changeKeys(ctx context.Context, r *protocol.Access) error {
	keys := d.p2p.Keys()
	switch r.GetOp() {
	case "":
		return nil
	case "pair":
		d.pairing.renew()
		d.changes.fireAccess()
		return nil
	case "unpair":
		d.pairing.drop()
		d.changes.fireAccess()
		return nil
	case "relink":
		node, err := d.node(r.GetNodeId())
		if err != nil {
			return err
		}
		if node.GetPeerId() == "" {
			return fmt.Errorf("%s is not on IVNP", node.GetName())
		}
		d.relink(node.GetPeerId())
		return nil
	case "request":
		node, err := d.node(r.GetNodeId())
		if err != nil {
			return err
		}
		if node.GetPeerId() == "" {
			return fmt.Errorf("%s is not on IVNP", node.GetName())
		}
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		_, err = d.p2p.RequestAccess(ctx, node.GetPeerId(), node.GetMultiaddrs(), r.GetNote(), "")
		return err
	case "allow":
		w, ok := d.access.get(r.GetNodeId())
		if !ok {
			return fmt.Errorf("no request from node %q", r.GetNodeId())
		}
		key, comment := w.peer.Key, nodeComment(w.peer.Name)
		if r.GetOwner() {
			if w.peer.Owner == nil {
				return fmt.Errorf("no SSH key vouches for %s", w.peer.Name)
			}
			key, comment = w.peer.Owner, "the SSH key of mako node "+w.peer.Name
		}
		if err := keys.Add(key, comment); err != nil {
			return err
		}
		d.access.drop(r.GetNodeId())
	case "deny":
		if !d.access.drop(r.GetNodeId()) {
			return fmt.Errorf("no request from node %q", r.GetNodeId())
		}
	case "add":
		key, comment, err := p2p.ParseKey(r.GetKey())
		if err != nil {
			return err
		}
		if err := keys.Add(key, comment); err != nil {
			return err
		}
	case "revoke":
		ok, err := keys.Remove(r.GetKey())
		if err != nil {
			return err
		}
		if !ok {
			if ok, _ = d.p2p.SSHKeys().Remove(r.GetKey()); ok {
				return fmt.Errorf("%s is let in by %s, which mako does not edit; take it out there", r.GetKey(), d.p2p.SSHKeys().Path())
			}
			return fmt.Errorf("no key %s is let in", r.GetKey())
		}
	default:
		return fmt.Errorf("no access op %q", r.GetOp())
	}
	d.p2p.Reconsider()
	d.changes.fireAccess()
	return nil
}

func (d *Daemon) join(ctx context.Context, link, note string) (string, error) {
	code, err := p2p.ParsePairing(link)
	if err != nil {
		return "", err
	}
	if code.ID == d.peerID() {
		return "", errors.New("this is this node's own pairing code")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	peer, err := d.p2p.RequestAccess(ctx, code.ID, code.Addrs, note, code.Token)
	if err != nil {
		return "", fmt.Errorf("could not join %s: %w", code.Name, err)
	}
	if code.ID != "" {
		keep := code.ID
		if hint := verifiedPairHint(peer.Addr, code.Addrs); hint != "" {
			keep = code.ID + "@" + hint
		}
		d.keepAddr(keep)
	}
	if peer.Name != "" {
		return peer.Name, nil
	}
	return code.Name, nil
}

func verifiedPairHint(peerAddr string, codeAddrs []string) string {
	if hint, ok := normalizePairHint(peerAddr, true); ok {
		return hint
	}
	for _, raw := range codeAddrs {
		if hint, ok := normalizePairHint(raw, false); ok {
			return hint
		}
	}
	return ""
}

func normalizePairHint(raw string, allowLoopback bool) (string, bool) {
	raw = strings.TrimSpace(raw)
	host, portStr, err := net.SplitHostPort(raw)
	if err != nil {
		return "", false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", false
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.Zone() != "" {
		return "", false
	}
	ip = ip.Unmap()
	if ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return "", false
	}
	if ip.IsLoopback() {
		if !allowLoopback {
			return "", false
		}
		return net.JoinHostPort(ip.String(), strconv.Itoa(port)), true
	}
	if !p2p.IsPermittedLocalIP(ip.AsSlice()) {
		return "", false
	}
	return net.JoinHostPort(ip.String(), strconv.Itoa(port)), true
}

func upsertPeerSpec(peers []string, addr string) (out []string, changed bool, existed bool) {
	newID, newHint, hasID := p2p.ParsePeerSpec(addr)
	out = make([]string, 0, len(peers)+1)
	keptTarget := false
	for _, raw := range peers {
		existing := strings.TrimSpace(raw)
		if strings.EqualFold(existing, addr) {
			existed = true
			if !keptTarget {
				out = append(out, existing)
				keptTarget = true
			} else {
				changed = true
			}
			continue
		}
		if hasID {
			if exID, exHint, ok := p2p.ParsePeerSpec(existing); ok {
				if exID == newID {
					existed = true
					if keptTarget {
						changed = true
						continue
					}
					if newHint != "" && newHint != exHint {
						out = append(out, addr)
						changed = true
					} else {
						out = append(out, existing)
					}
					keptTarget = true
					continue
				}
			} else if newHint != "" && !p2p.IsLegacyMultiaddr(existing) && strings.EqualFold(config.WithP2PPort(existing), newHint) {
				existed = true
				changed = true
				if !keptTarget {
					out = append(out, addr)
					keptTarget = true
				}
				continue
			}
		}
		out = append(out, raw)
	}
	if !keptTarget {
		out = append(out, addr)
		changed = true
	}
	return out, changed, existed
}

func (d *Daemon) keepAddr(addr string) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return
	}
	changedOnDisk := false
	if _, err := config.Edit(config.EditOptions{Fallback: d.config()}, func(doc *config.Document) (config.MergeReport, error) {
		nextPeers, changed, _ := upsertPeerSpec(doc.Config.Peers, addr)
		if !changed {
			return config.MergeReport{}, nil
		}
		changedOnDisk = true
		doc.Config.Peers = nextPeers
		doc.MarkSection("peers")
		return config.MergeReport{}, nil
	}); err != nil {
		d.log.Warn("could not keep a joined node's address", "addr", addr, "err", err)
		return
	}
	if !changedOnDisk {
		return
	}
	d.updateConfig(func(c *config.Config) {
		updated, _, _ := upsertPeerSpec(c.Peers, addr)
		c.Peers = updated
	})
	d.syncStaticPeers()
}

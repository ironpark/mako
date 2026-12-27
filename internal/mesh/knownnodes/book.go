// Package knownnodes says which peer is which node.
//
// A node goes by an ID it made up, which it tells everyone it meets and
// announces on its network: anyone may claim it. Only a peer ID is proven,
// by the key it is made of. So a daemon keeps, as SSH keeps known_hosts, the
// peer that each node ID stands for, and takes the ID from no other. A peer
// that claims an ID another holds goes by none: it is asked nothing, nothing
// it says is taken, and it is shown apart, by its peer ID, for the user to
// decide on.
//
// An ID is held from the first time a peer claims it. It passes to another
// peer only on better grounds than it is held on, which are, best first:
//
//   - the user lets the peer in, by its key or by the SSH key vouching for it;
//   - the user chose the peer: joined it by its pairing code, asked it to let
//     this node in, or named it by its peer ID in the configuration;
//   - a peer the user let in or chose answers for it;
//   - it was the first to claim the ID.
//
// Of two let in, as a node is and was before it was made anew, the one that
// is linked has it. Letting this node in is no ground at all, as any host can
// say it does.
//
// The first two are the user's word, and a peer that has it is approved. An
// approved peer may answer for other nodes and carry requests to them. One
// that is not carries them only to nodes known by its word alone.
package knownnodes

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/mesh/meshroute"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

// File holds the nodes known, in the daemon's configuration directory.
const File = "known_nodes.json"

// Hosts nobody approved can make up as many nodes as they like: maxNodes
// bounds those kept in memory, maxKept those of them written down, and
// maxTold those one such peer may name.
const (
	maxNodes = 512
	maxKept  = 128
	maxTold  = 64
)

// grounds are what a node ID is held on, the better the higher.
type grounds int

const (
	first grounds = iota
	answeredFor
	chosen
	letIn
)

// Peer is what a peer that introduced itself claims to be.
type Peer struct {
	ID         string // its peer ID, which is proven
	Node, Name string // which are its word
	Key, Owner ssh.PublicKey
	LetsUsIn   bool
}

// entry is one node ID and the peer that holds it.
type entry struct {
	Node   string `json:"node"`
	Peer   string `json:"peer"`
	Name   string `json:"name,omitempty"`
	Key    string `json:"key,omitempty"`   // its key and the one vouching for it, as authorized_keys has them
	Owner  string `json:"owner,omitempty"` //
	Met    bool   `json:"met,omitempty"`   // it claimed the ID itself
	Chosen bool   `json:"chosen,omitempty"`
	By     string `json:"by,omitempty"`      // the peer that first told of it
	Vouch  bool   `json:"vouched,omitempty"` // By answers for it

	key, owner ssh.PublicKey
	like       string // its name, folded
	kept       bool   // written down though nobody approved it
	used       uint64 // when it was last claimed or told of
}

// Book is the nodes a daemon knows.
type Book struct {
	log *slog.Logger

	mu         sync.Mutex
	path       string // "" keeps them in memory alone
	self       Peer
	letsIn     func(key, owner ssh.PublicKey) bool
	nodes      map[string]*entry // by node ID
	peers      map[string]*entry // those that claimed their ID, by peer ID
	configured map[string]bool   // the peer IDs in the configuration
	uses       uint64
	full       bool          // said that no more are kept
	written    []byte        // what File holds, or will once writing ends
	writing    chan struct{} // closed when what is being written is; nil for nothing
}

// New is a book of no nodes, kept in memory until it is opened.
func New(log *slog.Logger) *Book {
	return &Book{
		log:        log,
		letsIn:     func(_, _ ssh.PublicKey) bool { return false },
		nodes:      map[string]*entry{},
		peers:      map[string]*entry{},
		configured: map[string]bool{},
	}
}

// Open reads the nodes known in dir, and keeps them there from now on. A
// file that cannot be read is put aside, not written over.
func (b *Book) Open(dir string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.path = filepath.Join(dir, File)
	data, err := os.ReadFile(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var entries []*entry
	if err == nil {
		err = json.Unmarshal(data, &entries)
	}
	if err != nil {
		aside := b.path + ".damaged"
		b.log.Error("the known nodes cannot be read; each is known again as it links", "file", b.path, "kept", aside, "err", errors.Join(err, os.Rename(b.path, aside)))
		return
	}
	b.written = data
	for _, e := range entries {
		if e == nil || e.Peer == "" || b.reserved(e.Node) || b.nodes[e.Node] != nil {
			continue
		}
		e.key, e.owner, e.kept = parseKey(e.Key), parseKey(e.Owner), true
		b.keep(e)
	}
}

// Close ends the writing down of the nodes known: their file is the next
// daemon's now.
func (b *Book) Close() {
	b.mu.Lock()
	b.path = ""
	writing := b.writing
	b.mu.Unlock()
	if writing != nil {
		<-writing
	}
}

// SetSelf says who this daemon is: no other may claim to be it.
func (b *Book) SetSelf(id, node, name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.self = Peer{ID: id, Node: node, Name: name}
}

// SetLetsIn says how the daemon decides whether it lets in a peer of key,
// vouched for by owner.
func (b *Book) SetLetsIn(lets func(key, owner ssh.PublicKey) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.letsIn = lets
}

// SetConfigured says which peers the configuration names, by peer ID. One
// taken out of it is no longer the user's choice.
func (b *Book) SetConfigured(ids []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := make(map[string]bool, len(ids))
	for _, id := range ids {
		now[id] = true
	}
	for id := range b.configured {
		if e := b.peers[id]; e != nil && !now[id] {
			e.Chosen = false
		}
	}
	b.configured = now
	b.save()
}

// Introduce takes in what p claims to be, and returns the peer it takes its
// node ID from, "" for none. linked says which peers are linked.
func (b *Book) Introduce(p Peer, linked func(id string) bool) (from string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	from, _ = b.claim(p, b.standing(p), false, linked)
	return from
}

// Choose notes that the user chose p: byCode, by its pairing code, which
// names the very peer, or else as the node it is shown as. It returns the
// peer p takes its node ID from, and fails if p may not have it.
func (b *Book) Choose(p Peer, byCode bool, linked func(id string) bool) (from string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	from, ok := b.claim(p, max(b.standing(p), chosen), byCode, linked)
	if p.Node == "" {
		return "", nil // it says nothing of which node it is
	}
	if !ok {
		if b.reserved(p.Node) {
			return "", fmt.Errorf("%s says it is a node it cannot be", p.Name)
		}
		return "", fmt.Errorf("%s says it is a node known by another key: if it was set up anew, let its new key in, or revoke the old one and join it by its pairing code", p.Name)
	}
	if e := b.nodes[p.Node]; e != nil {
		e.Chosen = true
		b.save()
	}
	return from, nil
}

// standing is the grounds p itself has to be a node.
func (b *Book) standing(p Peer) grounds {
	e := b.peers[p.ID]
	switch {
	case b.letsIn(p.Key, p.Owner):
		return letIn
	case b.configured[p.ID] || e != nil && e.Chosen:
		return chosen
	}
	return first
}

// grounds are what e is held on, as things stand now.
func (b *Book) grounds(e *entry) grounds {
	switch {
	case b.letsIn(e.key, e.owner):
		return letIn
	case e.Chosen || b.configured[e.Peer]:
		return chosen
	case e.Vouch && b.approved(e.By):
		return answeredFor
	}
	return first
}

// approved reports whether the user let the peer id in or chose it.
func (b *Book) approved(id string) bool {
	if e := b.peers[id]; e != nil {
		return b.letsIn(e.key, e.owner) || e.Chosen || b.configured[id]
	}
	return b.configured[id]
}

// claim gives p the node ID it claims, if its grounds g are good enough.
func (b *Book) claim(p Peer, g grounds, byCode bool, linked func(string) bool) (from string, ok bool) {
	if b.reserved(p.Node) {
		return "", false
	}
	e := b.nodes[p.Node]
	if e != nil && e.Peer != p.ID {
		held := b.grounds(e)
		// The peer that has it may be gone for good, made anew as p.
		anew := g == held && (g == letIn || g == chosen && byCode) && !linked(e.Peer)
		if g <= held && !anew {
			return "", false
		}
		from = e.Peer
		b.log.Warn("a node ID passes to another peer", "node", p.Node, "name", p.Name, "from", from, "to", p.ID)
		b.forget(e)
		e = nil
	}
	next := entry{Node: p.Node, Peer: p.ID, Name: p.Name, Key: keyLine(p.Key), Owner: keyLine(p.Owner), Met: true, key: p.Key, owner: p.Owner}
	if e != nil {
		next.Chosen, next.By, next.Vouch, next.kept = e.Chosen, e.By, e.Vouch, e.kept
		if g == first {
			// The key that vouched for it holds it its ID though this node
			// has lost its own for now, or the certificate ran out.
			next.Owner, next.owner = e.Owner, e.owner
		}
	}
	// A peer is one node: it leaves the ID it had, and those others gave it.
	for _, old := range slices.Collect(maps.Values(b.nodes)) {
		if old.Peer == p.ID && old != e {
			next.Chosen = next.Chosen || old.Chosen
			b.forget(old)
		}
	}
	b.keep(&next)
	// One that lets this node in is asked things though nobody approved it,
	// as every such node was before there was a book: it is written down.
	if p.LetsUsIn && !next.kept {
		next.kept = b.room()
	}
	b.bound(linked)
	b.save()
	return from, true
}

// Hear takes in the nodes the peer teller, of a build of revision, told of,
// and returns those it is believed on. A node it told is Trusted if it answers
// for it; an older build may have that from any peer of its own.
func (b *Book) Hear(teller string, revision int64, told []*protocol.Node) []*protocol.Node {
	b.mu.Lock()
	defer b.mu.Unlock()
	approved := b.approved(teller)
	answers := approved && revision >= protocol.RevisionAnswersForNodes
	count := 0
	for _, e := range b.nodes {
		if e.By == teller {
			count++
		}
	}
	var believed []*protocol.Node
	for _, n := range told {
		id, peer := n.GetId(), n.GetPeerId()
		if b.reserved(id) || peer == "" || peer == b.self.ID {
			continue
		}
		if p := b.peers[peer]; p != nil && p.Node != id {
			continue // it says itself which node it is
		}
		vouched := answers && n.GetTrusted()
		e := b.nodes[id]
		if e != nil && e.Peer != peer {
			// Only one that answered for the node says it is another now.
			rekeyed := e.By == teller && !e.Met && b.grounds(e) <= answeredFor
			if !rekeyed && (!vouched || b.grounds(e) >= answeredFor) {
				continue
			}
			b.forget(e)
			e = nil
		}
		if e == nil {
			if !approved {
				if count >= maxTold {
					continue
				}
				count++
			}
			e = &entry{Node: id, Peer: peer, Name: n.GetName()}
			b.keep(e)
		}
		// One that let this node in itself is not reached another way on
		// the word of a peer nobody approved.
		if e.By == "" && !e.kept || vouched && !(e.Vouch && b.approved(e.By)) {
			e.By, e.Vouch = teller, vouched
		}
		b.uses++
		e.used = b.uses
		believed = append(believed, n)
	}
	b.bound(func(id string) bool { return b.peers[id] != nil })
	b.save()
	return believed
}

// Carried is reports, by the node ID of the peer that made each, without the
// nodes it may not carry requests to; what it says of them is not taken.
func (b *Book) Carried(reports map[string]meshroute.PeerReport) map[string]meshroute.PeerReport {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]meshroute.PeerReport, len(reports))
	for node, r := range reports {
		hops := make(map[string]uint32, len(r.Hops))
		if by := b.nodes[node]; by != nil {
			approved := b.approved(by.Peer)
			for id, h := range r.Hops {
				if e := b.nodes[id]; approved || e != nil && e.By == by.Peer && b.grounds(e) == first {
					hops[id] = h
				}
			}
		}
		r.Hops = hops
		out[node] = r
	}
	return out
}

// Tell is nodes as this daemon tells its peers of them: without those that
// go by no node ID, and with those it answers for Trusted.
func (b *Book) Tell(nodes []*protocol.Node) []*protocol.Node {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []*protocol.Node
	for _, n := range nodes {
		if n.GetPeerId() == "" || n.GetPeerId() == n.GetId() {
			continue
		}
		n = proto.CloneOf(n)
		e := b.nodes[n.GetId()]
		n.Trusted = e != nil && e.Peer == n.GetPeerId() && b.grounds(e) > first
		out = append(out, n)
	}
	return out
}

// Identify is what the peer id, which claims node and name, goes by: node is
// "" if another peer holds it, and name is marked if an approved node's.
func (b *Book) Identify(id, node, name string) (string, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if node == "" {
		return "", b.nameOf(id, name)
	}
	if e := b.nodes[node]; e == nil || e.Peer != id {
		return "", marked(name)
	}
	return node, b.nameOf(id, name)
}

// Holds reports whether the peer id has the node ID, or no other does.
func (b *Book) Holds(id, node string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.nodes[node]
	return e == nil || e.Peer == id
}

// Admit reports whether n, a record of a node seen or told of, may stand for
// the node it names, and gives it the name the node goes by.
func (b *Book) Admit(n *protocol.Node) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n.GetId() != "" && n.GetId() == n.GetPeerId() {
		n.Name = marked(n.GetName()) // a peer that goes by no node ID
		return n.GetSource() == "mesh"
	}
	if b.reserved(n.GetId()) {
		return false
	}
	peer := n.GetPeerId()
	if e := b.peers[peer]; e != nil && e.Node != n.GetId() {
		return false // it says itself which node it is
	}
	if e := b.nodes[n.GetId()]; e != nil {
		if peer != "" && peer != e.Peer {
			return false
		}
		peer = e.Peer
		if e.Met && e.Name != "" {
			n.Name = e.Name // as it said itself
		}
	}
	n.Name = b.nameOf(peer, n.GetName())
	return true
}

// reserved reports whether no peer may go by the node ID: it is this
// daemon's own or an SSH host's, or reads as a peer ID, which a peer that
// has no node ID is shown by.
func (b *Book) reserved(node string) bool {
	return node == "" || node == b.self.Node || config.IsSSHNodeID(node) || strings.HasSuffix(strings.ToLower(node), ".b32.i2p")
}

// nameOf is name as the peer id is shown by: marked, if the peer is not
// approved and the name is that of a node that is, or this one's.
func (b *Book) nameOf(id, name string) string {
	if name == "" || b.approved(id) {
		return name
	}
	like := folded(name)
	if like == folded(b.self.Name) {
		return marked(name)
	}
	for _, e := range b.nodes {
		if e.Peer != id && e.like == like && b.grounds(e) >= chosen {
			return marked(name)
		}
	}
	return name
}

// mark follows the name of a peer that is not the node known by that name.
const mark = " (different key)"

func marked(name string) string {
	if strings.HasSuffix(name, mark) {
		return name
	}
	return name + mark
}

// folded is name as the eye takes it in: without case, what does not show,
// and more than one space.
func folded(name string) string {
	name = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case !unicode.IsGraphic(r):
			return -1
		}
		return unicode.ToLower(r)
	}, name)
	return strings.Join(strings.Fields(name), " ")
}

func (b *Book) keep(e *entry) {
	b.uses++
	e.used, e.like = b.uses, folded(e.Name)
	b.nodes[e.Node] = e
	if e.Met {
		b.peers[e.Peer] = e
	}
}

func (b *Book) forget(e *entry) {
	delete(b.nodes, e.Node)
	if b.peers[e.Peer] == e {
		delete(b.peers, e.Peer)
	}
}

// bound forgets the nodes unheard of the longest, past maxNodes, but for
// those linked or written down.
func (b *Book) bound(linked func(string) bool) {
	for len(b.nodes) > maxNodes {
		var oldest *entry
		for _, e := range b.nodes {
			if (oldest == nil || e.used < oldest.used) && !b.lasting(e) && !linked(e.Peer) {
				oldest = e
			}
		}
		if oldest == nil {
			return
		}
		b.forget(oldest)
	}
}

// room reports whether one more node nobody approved may be written down.
func (b *Book) room() bool {
	n := 0
	for _, e := range b.nodes {
		if e.kept && b.grounds(e) == first {
			n++
		}
	}
	if n < maxKept {
		return true
	}
	if !b.full {
		b.full = true
		b.log.Warn("too many nodes that nobody approved are known; no more are kept", "file", b.path, "most", maxKept)
	}
	return false
}

// lasting reports whether e is written down.
func (b *Book) lasting(e *entry) bool { return e.kept || b.grounds(e) > first }

// save has the nodes known written down, if that changes what is. b.mu is
// held.
func (b *Book) save() {
	if b.path == "" {
		return
	}
	entries := []*entry{}
	for _, e := range b.nodes {
		if !b.lasting(e) {
			continue
		}
		if b.grounds(e) == first {
			// The name it says serves nothing here, and changing it would
			// have the file written again and again.
			nameless := *e
			nameless.Name = ""
			e = &nameless
		}
		entries = append(entries, e)
	}
	slices.SortFunc(entries, func(x, y *entry) int { return cmp.Compare(x.Node, y.Node) })
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		b.log.Error("the known nodes cannot be encoded", "err", err)
		return
	}
	if data = append(data, '\n'); bytes.Equal(data, b.written) {
		return
	}
	b.written = data
	if b.writing == nil {
		b.writing = make(chan struct{})
		go b.write(b.path)
	}
}

// write writes b.written to path until that is the latest. Requests wait on
// b.mu, which is not held while the disk is.
func (b *Book) write(path string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for data := []byte(nil); !bytes.Equal(data, b.written); {
		data = b.written
		b.mu.Unlock()
		err := fsutil.WriteMode(path, data, 0o600)
		b.mu.Lock()
		if err != nil {
			b.log.Error("the known nodes cannot be kept; a restart forgets the last of them", "file", path, "err", err)
			b.written = nil // tried again with the next change
			break
		}
	}
	close(b.writing)
	b.writing = nil
}

func keyLine(key ssh.PublicKey) string {
	if key == nil {
		return ""
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

func parseKey(line string) ssh.PublicKey {
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return nil
	}
	return key
}

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
	"github.com/ironpark/mako/pkg/crdt"
)

// mark asks for a creation or an add in a front-end's delta.
func mark() *protocol.HLC { return &protocol.HLC{Logical: 1} }

// newSpace is a delta creating a space.
func newSpace(id, name string) *protocol.WorkspaceState {
	return &protocol.WorkspaceState{Spaces: map[string]*protocol.SpaceEntry{
		id: {CreatedAt: mark(), Name: &protocol.StringReg{Value: name}},
	}}
}

// newProject is a delta creating a project of one root, at the folders
// given by their location keys.
func newProject(id string, locations ...string) *protocol.WorkspaceState {
	root := &protocol.ProjectRootEntry{CreatedAt: mark(), Locations: map[string]*protocol.ElementMeta{}}
	for _, l := range locations {
		root.Locations[l] = &protocol.ElementMeta{AddedAt: mark()}
	}
	return &protocol.WorkspaceState{Projects: map[string]*protocol.ProjectEntry{
		id: {CreatedAt: mark(), Name: &protocol.StringReg{Value: id}, Roots: map[string]*protocol.ProjectRootEntry{"r": root}},
	}}
}

// spaceNames are the names of the spaces a state shows, in order.
func spaceNames(st *protocol.WorkspaceState) []string {
	var out []string
	for _, sp := range workspace.Spaces(st) {
		out = append(out, sp.GetName().GetValue())
	}
	return out
}

// legacyDoc is a workspace as a window from before the CRDT writes one.
func legacyDoc(version int64, node string, spaces ...string) []byte {
	type space struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	var list []space
	for _, s := range spaces {
		list = append(list, space{s, s})
	}
	body, _ := json.Marshal(map[string]any{"version": version, "node_id": node, "doc": map[string]any{"spaces": list}})
	return body
}

// A front-end's delta is stamped by the daemon's clock, whatever the
// front-end put in, merged, and read back by the next daemon to run in
// the folder.
func TestADeltaIsStampedAndKept(t *testing.T) {
	dir := t.TempDir()
	var w workspaces
	w.load(dir, "me")
	delta := newSpace("s", "Work")
	delta.Spaces["s"].Name.Clock = &protocol.HLC{WallTime: 1 << 60, NodeId: "window"}
	if changed, err := w.edit(delta); err != nil || !changed {
		t.Fatal("no change")
	}
	got := w.get(true)
	clock := got.GetState().GetSpaces()["s"].GetName().GetClock()
	if clock.GetNodeId() != "me" || clock.GetWallTime() != 0 || clock.GetLogical() == 0 {
		t.Errorf("stamped %v: not the unanchored daemon's", clock)
	}
	if changed, err := w.edit(&protocol.WorkspaceState{}); err != nil || changed {
		t.Error("an empty delta changed the state")
	}
	var again workspaces
	again.load(dir, "me")
	if !proto.Equal(again.get(true), got) {
		t.Fatalf("read back %v\nwant %v", again.get(true), got)
	}
	// It counts on from where it was.
	again.edit(newSpace("t", "Home"))
	if c := again.get(true).GetState().GetSpaces()["t"].GetName().GetClock(); c.GetLogical() <= clock.GetLogical() {
		t.Errorf("after a restart: %v, before %v", c, clock)
	}
}

// A workspace that is there but cannot be read is no empty one: loading it
// fails, and the file is left as it is.
func TestAWorkspaceThatCannotBeReadIsNotTakenForEmpty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workspace.pb")
	if err := os.Mkdir(path, 0o700); err != nil { // reading it fails, whoever runs the test
		t.Fatal(err)
	}
	var w workspaces
	if aside, err := w.load(dir, "me"); err == nil || aside != "" {
		t.Fatalf("load = %q, %v; want an error", aside, err)
	}
	if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
		t.Fatalf("the file was not left as it was: %v %v", fi, err)
	}
}

// A damaged workspace, or one from before the CRDT whose document is no
// workspace, is moved aside whole, and an empty one takes its place.
func TestADamagedWorkspaceIsMovedAside(t *testing.T) {
	badDoc, err := proto.Marshal(&protocol.Workspace{Doc: []byte("not a workspace")})
	if err != nil {
		t.Fatal(err)
	}
	for name, damaged := range map[string][]byte{"damaged": {0xff, 0xff, 0xff}, "bad document": badDoc} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "workspace.pb"), damaged, 0o600); err != nil {
				t.Fatal(err)
			}
			var w workspaces
			aside, err := w.load(dir, "me")
			if err != nil {
				t.Fatal(err)
			}
			if changed, err := w.edit(newSpace("s", "Work")); err != nil || !changed {
				t.Fatalf("edit = %v, %v", changed, err)
			}
			if got, err := os.ReadFile(aside); err != nil || !bytes.Equal(got, damaged) {
				t.Fatalf("kept aside at %q: %x, %v; want %x", aside, got, err, damaged)
			}
			var again workspaces
			if aside, err := again.load(dir, "me"); err != nil || aside != "" {
				t.Fatalf("the next load = %q, %v", aside, err)
			}
			if got := spaceNames(again.get(true).GetState()); !slices.Equal(got, []string{"Work"}) {
				t.Fatalf("spaces %v", got)
			}
		})
	}
}

// An edit, and a peer's workspace, that cannot be written down fail and
// change nothing, rather than hold until the next start; given again once
// writing works, they are kept.
func TestAWorkspaceChangeNotWrittenFails(t *testing.T) {
	dir := t.TempDir()
	var w, peer workspaces
	if _, err := w.load(dir, "me"); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.load(t.TempDir(), "peer"); err != nil {
		t.Fatal(err)
	}
	peer.edit(newSpace("p", "Peer's"))
	path := filepath.Join(dir, "workspace.pb")
	if err := os.Mkdir(path, 0o700); err != nil { // nothing can be written in its place
		t.Fatal(err)
	}
	before := w.get(true)
	if changed, err := w.edit(newSpace("s", "Work")); err == nil || changed {
		t.Errorf("edit = %v, %v; want an error", changed, err)
	}
	if changed, err := w.merge(peer.get(true)); err == nil || changed {
		t.Errorf("merge = %v, %v; want an error", changed, err)
	}
	if !proto.Equal(w.get(true), before) {
		t.Error("a change not written is held")
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if changed, err := w.edit(newSpace("s", "Work")); err != nil || !changed {
		t.Errorf("edit again = %v, %v", changed, err)
	}
	if changed, err := w.merge(peer.get(true)); err != nil || !changed {
		t.Errorf("merge again = %v, %v", changed, err)
	}
	var again workspaces
	if _, err := again.load(dir, "me"); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(slices.Values(spaceNames(again.get(true).GetState()))); !slices.Equal(got, []string{"Peer's", "Work"}) {
		t.Fatalf("spaces kept %v", got)
	}
}

// The workspace a window kept before it was a CRDT, which it gives the
// daemon once, is taken in whole: what only it had joins what the state
// had, and nothing of either is lost.
func TestAWindowsOldWorkspaceIsTakenIn(t *testing.T) {
	dir := t.TempDir()
	var w workspaces
	w.load(dir, "me")
	if changed, err := w.edit(newSpace("mine", "Mine")); err != nil || !changed {
		t.Fatal("no change")
	}
	if changed, err := w.takeLegacy(legacyDoc(time.Now().UnixNano(), "me", "a", "b")); err != nil || !changed {
		t.Fatal("the window's workspace was not taken in")
	}
	if got := slices.Sorted(slices.Values(spaceNames(w.get(true).GetState()))); !slices.Equal(got, []string{"Mine", "a", "b"}) {
		t.Fatalf("spaces %v", got)
	}
	if !w.clock.Anchored() {
		t.Error("a timed workspace left the clock counting")
	}
	if changed, err := w.takeLegacy([]byte("not a workspace")); err != nil || changed {
		t.Error("what is no workspace changed the state")
	}
	var again workspaces
	again.load(dir, "me")
	if !proto.Equal(again.get(true), w.get(true)) {
		t.Fatal("not read back as it was")
	}
	data, _ := os.ReadFile(filepath.Join(dir, "workspace.pb"))
	var kept protocol.Workspace
	if proto.Unmarshal(data, &kept) != nil || len(kept.GetDoc()) > 0 {
		t.Fatal("a document is kept beside the state")
	}
}

// A workspace.pb kept before the CRDT is taken in from its document, as
// any node with the same document takes it in.
func TestAnOldWorkspaceFileIsTakenIn(t *testing.T) {
	dir := t.TempDir()
	doc := legacyDoc(time.Now().UnixNano(), "laptop", "a", "b")
	data, _ := proto.Marshal(&protocol.Workspace{Doc: doc, Version: 5, NodeId: "laptop"})
	if err := os.WriteFile(filepath.Join(dir, "workspace.pb"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	var w workspaces
	w.load(dir, "desk")
	want, _ := workspace.FromLegacy(doc, physNow())
	got := w.get(true)
	if !proto.Equal(got.GetState(), want) || string(got.GetDigest()) != string(workspace.Digest(want)) {
		t.Fatalf("taken in as %v", got.GetState())
	}
	if !w.clock.Anchored() {
		t.Error("a timed workspace left the clock counting")
	}
}

// A peer's entries stamped too far ahead are left out, and do not drag
// this node's clock along; a peer from before the CRDT, sending a
// document, is taken in only into a state that holds nothing.
func TestAPeersWorkspaceIsMergedWithCare(t *testing.T) {
	var w workspaces
	w.load(t.TempDir(), "me")
	now := physNow()
	far := &protocol.HLC{WallTime: now + time.Hour.Milliseconds(), NodeId: "fast"}
	near := &protocol.HLC{WallTime: now, NodeId: "fast"}
	peer := &protocol.WorkspaceState{Spaces: map[string]*protocol.SpaceEntry{
		"near": {Id: "near", CreatedAt: near, Name: &protocol.StringReg{Value: "Near", Clock: near}},
		"far":  {Id: "far", CreatedAt: far},
	}}
	if changed, err := w.merge(&protocol.Workspace{State: peer}); err != nil || !changed {
		t.Fatal("nothing merged")
	}
	if got := spaceNames(w.get(true).GetState()); !slices.Equal(got, []string{"Near"}) {
		t.Errorf("spaces %v", got)
	}
	if next := w.clock.Now(physNow()); next.WallTime > physNow()+1000 {
		t.Errorf("the clock was dragged ahead: %v", next)
	}
	if !w.clock.Anchored() {
		t.Error("not anchored after a peer's state")
	}
	if changed, err := w.merge(&protocol.Workspace{Doc: legacyDoc(time.Now().UnixNano(), "old", "x"), Version: 1}); err != nil || changed {
		t.Error("an old peer's document was merged into a state")
	}

	var empty workspaces
	empty.load(t.TempDir(), "me")
	if changed, err := empty.merge(&protocol.Workspace{Doc: legacyDoc(time.Now().UnixNano(), "old", "x"), Version: 1}); err != nil || !changed {
		t.Fatal("an old peer's document was not taken into an empty state")
	}
	if got := spaceNames(empty.get(true).GetState()); !slices.Equal(got, []string{"x"}) {
		t.Errorf("spaces %v", got)
	}
}

// A node new to the mesh counts its edits until it joins, so the mesh's
// layout, under the same key, stays; what only it had is kept, and once
// joined, its edits are timed, and kept so after a restart.
func TestANewNodeGivesWay(t *testing.T) {
	dir := t.TempDir()
	var fresh workspaces
	fresh.load(dir, "fresh")
	fresh.edit(&protocol.WorkspaceState{Layouts: map[string]*protocol.LayoutEntry{
		"all|":   {Doc: []byte("one tab")},
		"fresh|": {Doc: []byte("mine")},
	}})
	mesh := &protocol.WorkspaceState{}
	old := crdt.NewClock("old", true)
	d := &protocol.WorkspaceState{Layouts: map[string]*protocol.LayoutEntry{"all|": {Doc: []byte("months of tabs")}}}
	workspace.Stamp(d, old, physNow()-time.Hour.Milliseconds())
	workspace.Merge(mesh, d, nil, physNow())
	fresh.merge(&protocol.Workspace{State: mesh})
	st := fresh.get(true).GetState()
	if got := string(workspace.Layout(st, "all|").GetDoc()); got != "months of tabs" {
		t.Errorf("all| is %q", got)
	}
	if got := string(workspace.Layout(st, "fresh|").GetDoc()); got != "mine" {
		t.Errorf("fresh| is %q", got)
	}
	var again workspaces
	again.load(dir, "fresh")
	if !again.clock.Anchored() {
		t.Fatal("not anchored after a restart")
	}
	again.edit(&protocol.WorkspaceState{Layouts: map[string]*protocol.LayoutEntry{"all|": {Doc: []byte("joined")}}})
	if got := string(workspace.Layout(again.get(true).GetState(), "all|").GetDoc()); got != "joined" {
		t.Errorf("all| after joining is %q", got)
	}
}

// A node that joined another while both only counted their stamps times
// its own from then on, after a restart too, though its state holds no
// timed stamp yet: an edit it makes later than another node's, of the
// same name, wins.
func TestAJoinedNodeStaysAnchoredWithOnlyCountedStamps(t *testing.T) {
	dir := t.TempDir()
	var a, b workspaces
	a.load(t.TempDir(), "a")
	b.load(dir, "b")
	a.edit(newSpace("s", "a's"))
	b.edit(newSpace("t", "b's"))
	a.merge(b.get(true))
	b.merge(a.get(true))
	if !a.clock.Anchored() || !b.clock.Anchored() {
		t.Fatal("not anchored once joined")
	}
	if workspace.Anchored(b.get(true).GetState(), "b") != true {
		t.Fatal("the joined state does not say it is anchored")
	}

	// a renames s; b, restarted, renames it after.
	a.edit(&protocol.WorkspaceState{Spaces: map[string]*protocol.SpaceEntry{"s": {Name: &protocol.StringReg{Value: "a's rename"}}}})
	var again workspaces
	again.load(dir, "b")
	if !again.clock.Anchored() {
		t.Fatal("not anchored after a restart")
	}
	time.Sleep(2 * time.Millisecond)
	again.edit(&protocol.WorkspaceState{Spaces: map[string]*protocol.SpaceEntry{"s": {Name: &protocol.StringReg{Value: "b's later rename"}}}})
	again.merge(a.get(true))
	if got := again.get(true).GetState().GetSpaces()["s"].GetName().GetValue(); got != "b's later rename" {
		t.Errorf("s is %q", got)
	}
}

// Two nodes that trust each other both ways edit apart, and each ends with
// both's spaces and projects, its own projects following; a node that
// lets one of them in, but is not let in, takes nothing.
func TestWorkspacesMergeAcrossNodesThatTrustEachOther(t *testing.T) {
	a := meshDaemon(t, "a")
	b := meshDaemon(t, "b", p2pAddr(a))
	server := meshDaemon(t, "server", p2pAddr(a))
	letIn(t, a, b)
	letIn(t, b, a)
	letIn(t, server, a)
	ca, cb := dialDaemon(t, a), dialDaemon(t, b)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	changes := make(chan *protocol.Changed, 16)
	go func() { _ = cb.Watch(ctx, func(ch *protocol.Changed) { changes <- ch }) }()
	<-changes

	aKey, bKey := workspace.LocationKey(a.config().NodeID, "/src/pa"), workspace.LocationKey(b.config().NodeID, "/src/pa-b")
	for _, d := range []*protocol.WorkspaceState{newSpace("sa", "A's"), newProject("pa", aKey, bKey)} {
		if got, err := ca.SetWorkspace(ctx, &protocol.Workspace{State: d}); err != nil || got.GetState() == nil {
			t.Fatalf("a's edit: %v %v", got, err)
		}
	}
	for _, d := range []*protocol.WorkspaceState{newSpace("sb", "B's"), newProject("pb", workspace.LocationKey(b.config().NodeID, "/src/pb"))} {
		if _, err := cb.SetWorkspace(ctx, &protocol.Workspace{State: d}); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []*Daemon{a, b} {
		waitForWithin(t, 15*time.Second, d.config().Name+" holds both's spaces and projects", func() bool {
			st := d.workspace.get(true).GetState()
			return len(workspace.Spaces(st)) == 2 && len(st.GetProjects()) == 2
		})
	}
	waitForWithin(t, 15*time.Second, "a and b converge to same workspace digest", func() bool {
		return bytes.Equal(a.workspace.get(true).GetDigest(), b.workspace.get(true).GetDigest())
	})
	for heard := false; !heard; {
		select {
		case ch := <-changes:
			heard = ch.GetWorkspace()
		case <-ctx.Done():
			t.Fatal("b's window did not hear of the workspace")
		}
	}
	got, err := cb.Workspace(ctx)
	if err != nil || !proto.Equal(got.GetState(), a.workspace.get(true).GetState()) {
		t.Fatalf("b's workspace %v %v", got, err)
	}
	paths := func(d *Daemon) map[string][]string {
		out := map[string][]string{}
		for _, s := range d.projects.get() {
			out[s.GetId()] = s.GetPaths()
		}
		return out
	}
	waitFor(t, "a's projects", func() bool {
		p := paths(a)
		return len(p) == 1 && slices.Equal(p["pa"], []string{"/src/pa"})
	})
	waitFor(t, "b's projects", func() bool {
		p := paths(b)
		return len(p) == 2 && slices.Equal(p["pa"], []string{"/src/pa-b"}) && slices.Equal(p["pb"], []string{"/src/pb"})
	})

	waitFor(t, "a's state on the server", func() bool {
		_, ok := server.peers.get(a.config().NodeID)
		p, pok := server.p2p.Peer(a.peerID())
		return ok && pok && p.Trusts
	})
	time.Sleep(2 * time.Second)
	if !workspace.Empty(server.workspace.get(true).GetState()) {
		t.Fatal("the server took up a's workspace")
	}
}

// A node that does not share its workspace sends none, and takes none of
// its peers'; its front-ends still edit it.
func TestAWorkspaceNotSharedStaysHome(t *testing.T) {
	a := meshDaemon(t, "a")
	off := false
	b := meshDaemonWith(t, "b", func(cfg *config.Config) { cfg.Workspace.Sync = &off }, p2pAddr(a))
	letIn(t, a, b)
	letIn(t, b, a)
	ca, cb := dialDaemon(t, a), dialDaemon(t, b)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := ca.SetWorkspace(ctx, &protocol.Workspace{State: newSpace("sa", "A's")}); err != nil {
		t.Fatal(err)
	}
	got, err := cb.SetWorkspace(ctx, &protocol.Workspace{State: newSpace("sb", "B's")})
	if err != nil || !slices.Equal(spaceNames(got.GetState()), []string{"B's"}) {
		t.Fatalf("b's own edit: %v %v", got, err)
	}
	if b.state().GetWorkspace() != nil {
		t.Fatal("b's state carries its workspace")
	}
	waitFor(t, "b's state on a", func() bool { return trustedBy(a, b) })
	waitFor(t, "a's state on b", func() bool { return trustedBy(b, a) })
	time.Sleep(2 * time.Second)
	if got := spaceNames(a.workspace.get(true).GetState()); !slices.Equal(got, []string{"A's"}) {
		t.Errorf("a holds %v", got)
	}
	if got := spaceNames(b.workspace.get(true).GetState()); !slices.Equal(got, []string{"B's"}) {
		t.Errorf("b holds %v", got)
	}
}

// Once the workspace holds projects, they are the node's: a front-end
// giving its own is answered with them.
func TestTheWorkspacesProjectsOutrankSetProjects(t *testing.T) {
	d := meshDaemon(t, "a")
	c := dialDaemon(t, d)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	given := []*protocol.ProjectScope{{Id: "given", Paths: []string{"/src/given"}}}
	got, err := c.SetProjects(ctx, &protocol.SetProjects{Projects: given})
	if err != nil || len(got.GetProjects()) != 1 || got.GetProjects()[0].GetId() != "given" {
		t.Fatalf("before the workspace held projects: %v %v", got, err)
	}
	if _, err := c.SetWorkspace(ctx, &protocol.Workspace{State: newProject("p", workspace.LocationKey(d.config().NodeID, "/src/p"))}); err != nil {
		t.Fatal(err)
	}
	if list := d.projects.get(); len(list) != 1 || list[0].GetId() != "p" {
		t.Fatalf("projects after the workspace's %v", list)
	}
	got, err = c.SetProjects(ctx, &protocol.SetProjects{Projects: given})
	if err != nil || len(got.GetProjects()) != 1 || got.GetProjects()[0].GetId() != "p" {
		t.Fatalf("SetProjects after: %v %v", got, err)
	}
}

// A window reads the workspace of a node that lets its own in, to copy
// its spaces; one that does not let it in shows it none.
func TestAWorkspaceIsReadFromANodeThatLetsThisOneIn(t *testing.T) {
	a := meshDaemon(t, "a")
	server := meshDaemon(t, "server", p2pAddr(a))
	other := meshDaemon(t, "other", p2pAddr(a))
	letIn(t, server, a)
	letIn(t, a, other)
	server.workspace.edit(newSpace("s", "Server's"))
	other.workspace.edit(newSpace("x", "Secret"))
	ca := dialDaemon(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	waitFor(t, "the server to let a in", func() bool { return trustedBy(a, server) })
	waitFor(t, "other among a's peers", func() bool { _, ok := a.peers.get(other.config().NodeID); return ok })
	got, err := ca.WorkspaceOf(ctx, server.config().NodeID)
	if err != nil || !slices.Equal(spaceNames(got.GetState()), []string{"Server's"}) {
		t.Fatalf("the server's workspace: %v %v", got, err)
	}
	if got, err := ca.WorkspaceOf(ctx, other.config().NodeID); err == nil && !workspace.Empty(got.GetState()) {
		t.Fatalf("read the workspace of a node that does not let a in: %v", got.GetState())
	}
}

// A peer that sent only its workspace's digest, one that differs, is
// asked for its workspace, which is merged in.
func TestAWorkspaceThatDiffersIsAskedFor(t *testing.T) {
	b := meshDaemon(t, "b")
	server := meshDaemon(t, "server", p2pAddr(b))
	// The server lets b in, so it answers b, but b does not let it in, so
	// it never sends b its workspace of its own accord.
	letIn(t, server, b)
	server.workspace.edit(newSpace("s", "Server's"))
	waitFor(t, "the server to let b in", func() bool { return trustedBy(b, server) })
	time.Sleep(time.Second)
	if !workspace.Empty(b.workspace.get(true).GetState()) {
		t.Fatal("b took the server's workspace unasked")
	}
	b.takeWorkspace(server.config().NodeID, &protocol.Workspace{Digest: server.workspace.currentDigest()})
	waitFor(t, "the server's workspace on b", func() bool {
		return slices.Equal(spaceNames(b.workspace.get(true).GetState()), []string{"Server's"})
	})
}

// A node that does not share its workspace still shows it to a node it
// lets in that asks, to copy from, but without the digest a peer merging
// asks for: the asker copies, and merges nothing.
func TestAWorkspaceNotSharedIsStillShown(t *testing.T) {
	a := meshDaemon(t, "a")
	off := false
	b := meshDaemonWith(t, "b", func(cfg *config.Config) { cfg.Workspace.Sync = &off }, p2pAddr(a))
	letIn(t, b, a)
	b.workspace.edit(newSpace("s", "B's"))
	ca := dialDaemon(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	waitFor(t, "b to let a in", func() bool { return trustedBy(a, b) })
	got, err := ca.WorkspaceOf(ctx, b.config().NodeID)
	if err != nil || !slices.Equal(spaceNames(got.GetState()), []string{"B's"}) || len(got.GetDigest()) > 0 {
		t.Fatalf("b's workspace %v %v", got, err)
	}
	a.takeWorkspace(b.config().NodeID, &protocol.Workspace{Digest: []byte("another")})
	time.Sleep(time.Second)
	if !workspace.Empty(a.workspace.get(true).GetState()) {
		t.Fatal("a merged the workspace of a node not sharing it")
	}
}

// A node that lets a phone in takes the phone's edits of its workspace,
// given through the phone's daemon by to_node, as its own front-ends':
// stamped by its own clock, merged and kept. The phone, which lets no one
// in, keeps none of it itself.
func TestANodeLetInEditsTheWorkspace(t *testing.T) {
	phone := meshDaemon(t, "phone")
	server := meshDaemon(t, "server", p2pAddr(phone))
	letIn(t, server, phone)
	server.workspace.edit(newSpace("s", "Server's"))
	c := dialDaemon(t, phone)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	waitFor(t, "the server to let the phone in", func() bool { return trustedBy(phone, server) })
	delta := newSpace("p", "Phone's")
	delta.Spaces["p"].Name.Clock = &protocol.HLC{WallTime: 1 << 60, NodeId: "phone's window"}
	got, err := c.SetWorkspace(ctx, &protocol.Workspace{State: delta, ToNode: server.config().NodeID})
	if err != nil || !slices.Equal(spaceNames(got.GetState()), []string{"Phone's", "Server's"}) {
		t.Fatalf("the answer: %v %v", got.GetState(), err)
	}
	if !proto.Equal(got.GetState(), server.workspace.get(false).GetState()) {
		t.Fatal("the answer is not the state the server holds")
	}
	if clock := got.GetState().GetSpaces()["p"].GetName().GetClock(); clock.GetNodeId() != server.config().NodeID || clock.GetWallTime() == 1<<60 {
		t.Errorf("stamped %v: not by the server's clock", clock)
	}
	var kept workspaces
	kept.load(server.workspace.dir, server.config().NodeID)
	if !slices.Equal(spaceNames(kept.get(false).GetState()), []string{"Phone's", "Server's"}) {
		t.Errorf("kept on disk: %v", spaceNames(kept.get(false).GetState()))
	}
	if !workspace.Empty(phone.workspace.get(false).GetState()) {
		t.Errorf("the phone kept %v", phone.workspace.get(false).GetState())
	}
	// The phone learns of the server's changes from its record.
	waitFor(t, "the server's digest in the phone's record of it", func() bool {
		n, _ := phone.peers.get(server.config().NodeID)
		return len(n.GetWorkspaceDigest()) > 0 && bytes.Equal(n.GetWorkspaceDigest(), server.workspace.currentDigest())
	})
}

// A node takes no edit from a node it does not let in, and from a peer it
// lets in a delta only: the document of a window from before the CRDT is
// its own front-ends' to give.
func TestOnlyANodeLetInGivesADelta(t *testing.T) {
	phone := meshDaemon(t, "phone")
	server := meshDaemon(t, "server", p2pAddr(phone))
	stranger := meshDaemon(t, "stranger", p2pAddr(phone))
	letIn(t, server, phone)
	c := dialDaemon(t, phone)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	waitFor(t, "both among the phone's peers", func() bool {
		_, b := phone.peers.get(stranger.config().NodeID)
		return trustedBy(phone, server) && b
	})
	if _, err := c.SetWorkspace(ctx, &protocol.Workspace{State: newSpace("p", "Phone's"), ToNode: stranger.config().NodeID}); err == nil {
		t.Error("a node that does not let the phone in took its edit")
	}
	if !workspace.Empty(stranger.workspace.get(false).GetState()) {
		t.Errorf("the stranger holds %v", stranger.workspace.get(false).GetState())
	}
	if _, err := c.SetWorkspace(ctx, &protocol.Workspace{Doc: legacyDoc(5, "phone", "Old"), ToNode: server.config().NodeID}); err == nil {
		t.Error("the server took a peer's old document")
	}
	if _, err := c.SetWorkspace(ctx, &protocol.Workspace{State: newSpace("p", "Phone's"), Doc: legacyDoc(5, "phone", "Old"), ToNode: server.config().NodeID}); err == nil {
		t.Error("the server took a peer's old document with a delta")
	}
	if !workspace.Empty(server.workspace.get(false).GetState()) {
		t.Errorf("the server holds %v", server.workspace.get(false).GetState())
	}
}

// An edit goes down a chain of nodes each letting in the one before, as
// any request does.
func TestAnEditIsRoutedAlongAChain(t *testing.T) {
	phone := meshDaemon(t, "phone")
	server := meshDaemon(t, "server", p2pAddr(phone))
	box := meshDaemon(t, "box", p2pAddr(server))
	letIn(t, server, phone)
	letIn(t, box, server)
	c := dialDaemon(t, phone)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	waitFor(t, "a route to the box", func() bool {
		n, ok := phone.peers.get(box.config().NodeID)
		return ok && phone.routing()[n.GetId()].Via == server.config().NodeID
	})
	got, err := c.SetWorkspace(ctx, &protocol.Workspace{State: newSpace("p", "Phone's"), ToNode: box.config().NodeID})
	if err != nil || !slices.Equal(spaceNames(box.workspace.get(false).GetState()), []string{"Phone's"}) || !proto.Equal(got.GetState(), box.workspace.get(false).GetState()) {
		t.Fatalf("the box after: %v, answered %v %v", box.workspace.get(false).GetState(), got.GetState(), err)
	}
	if !workspace.Empty(server.workspace.get(false).GetState()) {
		t.Errorf("the server on the way kept %v", server.workspace.get(false).GetState())
	}
}

func TestStripSSHTabsFromPaneEntryClearsZoomOnCollapse(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	// 1. 2-pane split with pane 1 zoomed and pane 2 holding a direct-SSH tab:
	// stripping pane 2 collapses the layout to 1 pane and must clear Zoomed = 0.
	twoPaneDoc := []byte(`{"ID":1,"Ratio":0.5,"Focused":1,"Zoomed":1,"First":{"ID":2,"Group":{"ID":1,"Tabs":["local-s1"],"Active":"local-s1"}},"Second":{"ID":3,"Group":{"ID":2,"Tabs":["ssh-s2"],"Active":"ssh-s2"}}}`)
	tabNodes := map[string]string{
		"local-s1": "node-local",
		"ssh-s2":   "ssh:prod",
	}
	cleaned, cleanedNodes, stripped, del := stripSSHTabsFromPaneEntry(twoPaneDoc, tabNodes, nil)
	if !stripped || del {
		t.Fatalf("expected stripped=true del=false, got stripped=%v del=%v", stripped, del)
	}
	if _, hasSSH := cleanedNodes["ssh-s2"]; hasSSH || cleanedNodes["local-s1"] != "node-local" {
		t.Fatalf("unexpected cleanedNodes: %+v", cleanedNodes)
	}
	parsed, err := workspace.ParsePaneTree(cleaned)
	if err != nil {
		t.Fatalf("ParsePaneTree(cleaned): %v", err)
	}
	if len(parsed.Groups()) != 1 || parsed.Focused != 1 || parsed.Zoomed != 0 {
		t.Fatalf("expected 1 pane with Focused=1 Zoomed=0 after SSH collapse, got groups=%d Focused=%d Zoomed=%d (%s)",
			len(parsed.Groups()), parsed.Focused, parsed.Zoomed, string(cleaned))
	}

	// 2. 3-pane split where the zoomed pane itself is an SSH-only pane:
	// stripping it leaves 2 local panes and clears Zoomed = 0.
	threePaneDoc := []byte(`{"ID":1,"Ratio":0.5,"Focused":3,"Zoomed":3,"First":{"ID":2,"Group":{"ID":1,"Tabs":["local-s1"],"Active":"local-s1"}},"Second":{"ID":4,"Ratio":0.5,"First":{"ID":5,"Group":{"ID":2,"Tabs":["local-s2"],"Active":"local-s2"}},"Second":{"ID":6,"Group":{"ID":3,"Tabs":["ssh-s3"],"Active":"ssh-s3"}}}}`)
	cleaned3, _, stripped3, del3 := stripSSHTabsFromPaneEntry(threePaneDoc, map[string]string{
		"local-s1": "node-local",
		"local-s2": "node-local",
		"ssh-s3":   "ssh:prod",
	}, nil)
	if !stripped3 || del3 {
		t.Fatalf("expected stripped3=true del3=false, got stripped=%v del=%v", stripped3, del3)
	}
	parsed3, err := workspace.ParsePaneTree(cleaned3)
	if err != nil {
		t.Fatalf("ParsePaneTree(cleaned3): %v", err)
	}
	if len(parsed3.Groups()) != 2 || parsed3.Focused != 0 || parsed3.Zoomed != 0 {
		t.Fatalf("expected 2 panes with Focused=0 Zoomed=0 after zoomed SSH pane removed, got groups=%d Focused=%d Zoomed=%d",
			len(parsed3.Groups()), parsed3.Focused, parsed3.Zoomed)
	}
}

// The sessions a space keeps are shared with the mesh, but for those over
// direct SSH: by their node, or known by their ID alone. Taking one out of a
// space still goes through.
func TestSpacesKeepNoDirectSSHSessions(t *testing.T) {
	plain, byNode, byID := workspace.SessionKey("n", "s"), workspace.SessionKey("ssh:box", "a"), workspace.SessionKey("n", "hidden")
	state := func(meta func() *protocol.ElementMeta) *protocol.WorkspaceState {
		st := newSpace("sp", "Space")
		st.Spaces["sp"].Sessions = map[string]*protocol.ElementMeta{plain: meta(), byNode: meta(), byID: meta()}
		return st
	}
	hidden := func(id string) bool { return id == "hidden" }
	added := func() *protocol.ElementMeta { return &protocol.ElementMeta{AddedAt: mark()} }

	delta := state(added)
	sanitizeWorkspaceDelta(delta, nil, hidden)
	if got := workspace.Members(delta.Spaces["sp"].Sessions); !slices.Equal(got, []string{plain}) {
		t.Errorf("a delta adds %q, want %q alone", got, plain)
	}
	delta = state(func() *protocol.ElementMeta { return &protocol.ElementMeta{RemovedAt: mark()} })
	sanitizeWorkspaceDelta(delta, nil, hidden)
	if got := len(delta.Spaces["sp"].Sessions); got != 3 {
		t.Errorf("a delta removes %d, want 3", got)
	}
	st := state(added)
	if !normalizeWorkspaceState(st, nil, 0, hidden) {
		t.Error("the state is not said to have changed")
	}
	if got := workspace.Members(st.Spaces["sp"].Sessions); !slices.Equal(got, []string{plain}) {
		t.Errorf("the state keeps %q, want %q alone", got, plain)
	}
	if normalizeWorkspaceState(st, nil, 0, hidden) {
		t.Error("changed again")
	}
}

// A key names a direct SSH host wherever in it the host is.
func TestIsSSHWorkspaceKey(t *testing.T) {
	for key, want := range map[string]bool{
		"ssh:bastion":                                   true,
		"ssh:bastion\x00/srv":                           true,
		"free:ssh:bastion\x00/srv\x00":                  true,
		"p\x00ssh:bastion\x00/srv":                      true,
		"mac\x00/w/c\x00ssh:bastion\x00/srv":            true,
		"s|project:mac\x00/w/c\x1fssh:bastion\x00/srv":  true,
		"s|project:free:ssh:bastion\x00/srv":            true,
		"":                                              false,
		"mac\x00/w/c":                                   false,
		"mac\x00/w/ssh:bastion\x00repo:github.com/me/a": false,
		"s|project:p\x1fmac\x00/w/c":                    false,
	} {
		if got := isSSHWorkspaceKey(key); got != want {
			t.Errorf("%q: %v", key, got)
		}
	}
	key := "mac\x00/w/c\x00ssh:bastion\x00/srv"
	in := map[string]*protocol.ElementMeta{key: {AddedAt: &protocol.HLC{Logical: 1}}}
	delta := &protocol.WorkspaceState{ArchivedProjects: maps.Clone(in), PinnedProjects: maps.Clone(in)}
	sanitizeWorkspaceDelta(delta, nil, nil)
	if len(delta.ArchivedProjects)+len(delta.PinnedProjects) != 0 {
		t.Errorf("shared: %v", delta)
	}
}

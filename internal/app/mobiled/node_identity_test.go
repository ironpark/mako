package mobiled_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/meshstate"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The phone keeps to the desktop it joined too: a host nobody let in that
// claims the desktop's node ID is recorded, and asks to be let in, as itself.
func TestAStrangerDoesNotTakeTheDesktopsPlace(t *testing.T) {
	desk, deskCfg, _ := startFullDaemon(t, "desktop")
	mob, _, _ := startMobileDaemon(t, "phone")
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	dial := func(socket string) *client.Client {
		c, err := client.Dial(ctx, socket)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	fromDesk, fromPhone := dial(desk.Socket()), dial(mob.Socket())
	access := func(c *client.Client, a *protocol.Access) *protocol.AccessInfo {
		t.Helper()
		info, err := c.Access(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	record := func(id string) *protocol.Node {
		nodes, err := fromPhone.Nodes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range nodes {
			if n.GetId() == id {
				return n
			}
		}
		return nil
	}
	until := func(what string, cond func() bool) {
		t.Helper()
		for !cond() {
			select {
			case <-ctx.Done():
				t.Fatal(what)
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	access(fromPhone, &protocol.Access{Op: "join", Key: access(fromDesk, &protocol.Access{Op: "pair"}).GetPairing().GetLink()})
	until("the desktop on the phone", func() bool { return record(deskCfg.NodeID).GetHops() == 1 })
	deskPeer := record(deskCfg.NodeID).GetPeerId()

	stranger, err := p2p.New(ctx, p2p.Config{Dir: t.TempDir(), Host: "127.0.0.1", NoNAT: true, LANOnly: true,
		Node: deskCfg.NodeID, Name: "desktop", Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stranger.Close() })
	link := access(fromPhone, &protocol.Access{Op: "pair"}).GetPairing().GetLink()
	code, err := p2p.ParsePairing(link)
	if err != nil {
		t.Fatal(err)
	}
	phoneKey, _, err := p2p.ParseKey(access(fromPhone, &protocol.Access{}).GetKey().GetLine())
	if err != nil {
		t.Fatal(err)
	}
	if err := stranger.Keys().Add(phoneKey, "phone"); err != nil {
		t.Fatal(err)
	}
	asked := make(chan struct{}, 64)
	stranger.HandleStreams(func(s *p2p.Stream) {
		asked <- struct{}{}
		_ = s.Close()
	})
	if _, err := stranger.RequestAccess(ctx, code.ID, code.Addrs, "it is me, desktop", ""); err != nil {
		t.Fatal(err)
	}
	id := stranger.ID().String()
	until("the stranger on the phone", func() bool { return record(id) != nil })
	if record(id).GetTrustsUs() {
		t.Fatal("the phone shows the stranger as one to ask things")
	}
	state, err := proto.Marshal(&protocol.NodeState{
		Node:     &protocol.Node{Id: deskCfg.NodeID, Name: "desktop", PeerId: id, Revision: protocol.Revision},
		Sessions: []*protocol.SessionInfo{{Id: "fake", NodeId: deskCfg.NodeID, State: protocol.StateRunning, StartedAt: timestamppb.Now()}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := stranger.SendState(ctx, p2p.PeerID(code.ID), meshstate.New(state)); err != nil {
		t.Fatal(err)
	}

	for range 5 {
		if _, err := fromPhone.ListDir(ctx, &protocol.ListDir{NodeId: deskCfg.NodeID, Path: t.TempDir()}); err != nil {
			t.Fatalf("a request for the desktop: %v", err)
		}
	}
	if n := record(deskCfg.NodeID); n.GetPeerId() != deskPeer || n.GetName() != "desktop" {
		t.Fatalf("the phone's record of the desktop: %v", n)
	}
	if n := record(id); n.GetName() == "desktop" {
		t.Fatalf("the phone's record of the stranger: %v", n)
	}
	requests := access(fromPhone, &protocol.Access{}).GetRequests()
	if len(requests) != 1 || requests[0].GetNode().GetId() != id || requests[0].GetNode().GetName() == "desktop" {
		t.Fatalf("the stranger asks as %v", requests)
	}
	sessions, err := fromPhone.Sessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sessions {
		if s.GetId() == "fake" {
			t.Fatal("a session the stranger made up is listed")
		}
	}
	select {
	case <-asked:
		t.Fatal("the stranger was asked something")
	default:
	}
}

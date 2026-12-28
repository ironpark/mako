package p2p

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"
)

// However often a host's keys change while it introduces itself, it starts
// one introduction at a time, and one more follows with what it says now: a
// peer hangs up on a host that starts more than it finishes.
func TestReconsiderIntroducesOneAtATime(t *testing.T) {
	t.Parallel()
	remoteID, remoteKey := PeerID("remote.b32.i2p"), testSSHKey(t)
	fh := newFakeTrustHost(t, "local.b32.i2p")
	tr := newTrust(NewKeys(t.TempDir()), NewSSHKeys(""), intro{Node: "local", Name: "0"}, nil, slog.New(slog.DiscardHandler))
	tr.host = fh
	sess, remote := newPipeCtrlSession(t, remoteID, remoteKey)
	fh.setControl(remoteID, sess)
	st := tr.bindSession(remoteID, sess)
	tr.applyExchange(remoteID, sess, st, 0, 0, 0, Peer{ID: remoteID, Node: "remote", Key: remoteKey})
	tr.settle(remoteID, sess, st, 0, nil)

	next := func(want byte, v any) {
		t.Helper()
		_ = remote.SetReadDeadline(time.Now().Add(10 * time.Second))
		kind, data, err := readFrame(remote)
		if err != nil || kind != want {
			t.Fatalf("frame %d, %v; want kind %d", kind, err, want)
		}
		if err := json.Unmarshal(data, v); err != nil {
			t.Fatal(err)
		}
	}
	reply := func(seq uint64) {
		sess.deliverTrustReply(seq, trustWaitResult{reply: trustReplyMsg{Seq: seq, Intro: intro{Node: "remote"}}})
	}

	tr.reconsider()
	var first trustIntroMsg
	next(frameTrustIntro, &first)
	for i := range 10 {
		tr.mu.Lock()
		tr.self.Name = fmt.Sprint(i + 1)
		tr.mu.Unlock()
		tr.reconsider()
	}
	reply(first.Seq)
	var final trustFinalMsg
	next(frameTrustFinal, &final) // and no second introduction before it
	if final.Seq != first.Seq {
		t.Fatalf("finished introduction %d, want %d", final.Seq, first.Seq)
	}
	var second trustIntroMsg
	next(frameTrustIntro, &second)
	if second.Intro.Name != "10" {
		t.Fatalf("the one that follows says %q, want the latest", second.Intro.Name)
	}
	reply(second.Seq)
	next(frameTrustFinal, &final)
	_ = remote.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if kind, _, err := readFrame(remote); err == nil {
		t.Fatalf("a frame of kind %d after the last introduction", kind)
	}
}

// Keys changing in a burst leave a peer's link and its streams be.
func TestABurstOfReconsiderKeepsTheLink(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	server, laptop := newHost(t), newHost(t)
	echo(server)
	letIn(t, server, laptop)
	if err := roundTrip(ctx, laptop, server, server.Addrs()); err != nil {
		t.Fatal(err)
	}
	s, err := laptop.Open(ctx, server.ID().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	link := server.getControl(laptop.ID())
	for i := range 20 {
		server.SetName(fmt.Sprint("name ", i))
	}
	waitFor(t, "the laptop to hear the last name", func() bool {
		p, ok := laptop.Peer(server.ID().String())
		return ok && p.Name == "name 19"
	})
	if link.isClosed() || server.getControl(laptop.ID()) != link {
		t.Fatal("the burst ended the link")
	}
	_ = s.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := s.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(s, make([]byte, 4)); err != nil {
		t.Fatalf("the stream open through the burst: %v", err)
	}
}

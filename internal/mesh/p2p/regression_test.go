package p2p

import (
	"bytes"
	"io"
	"log/slog"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestParseAuthorizedKeysSkipsMalformedAndRestrictedLines(t *testing.T) {
	t.Parallel()
	k1 := testSSHKey(t)
	k2 := testSSHKey(t)
	k3 := testSSHKey(t)

	var buf bytes.Buffer
	buf.WriteString("# comment line\n")
	buf.Write(ssh.MarshalAuthorizedKey(k1))
	buf.WriteString("not-a-valid-ssh-key-line\n")
	buf.WriteString("command=\"/bin/false\" ")
	buf.Write(ssh.MarshalAuthorizedKey(k2))
	buf.WriteString("restrict ")
	buf.Write(ssh.MarshalAuthorizedKey(k2))
	buf.Write(ssh.MarshalAuthorizedKey(k3))

	got := parseAuthorizedKeys(buf.Bytes(), false)
	if len(got) != 2 {
		t.Fatalf("got %d keys, want 2", len(got))
	}
	if !bytes.Equal(got[0].Key.Marshal(), k1.Marshal()) {
		t.Fatalf("first key mismatch")
	}
	if !bytes.Equal(got[1].Key.Marshal(), k3.Marshal()) {
		t.Fatalf("second key mismatch (malformed line stopped parsing)")
	}
}

func TestTrustOnDropOnlyFiresAfterSettledOKAndRespectsForgetQuiet(t *testing.T) {
	t.Parallel()
	localID := PeerID("local.b32.i2p")
	remoteID := PeerID("remote.b32.i2p")
	remoteKey := testSSHKey(t)

	dropCh := make(chan string, 4)
	fh := newFakeTrustHost(t, localID)
	tr := newTrust(NewKeys(t.TempDir()), NewSSHKeys(""), intro{Node: "local", Name: "Local"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	tr.host = fh
	tr.dropped = func(id string) { dropCh <- id }

	// Case 1: peer disconnects before settledOK -> OnDrop must NOT fire.
	sess1, _ := newPipeCtrlSession(t, remoteID, remoteKey)
	fh.setControl(remoteID, sess1)
	tr.bindSession(remoteID, sess1)
	tr.forget(remoteID, sess1)

	// Case 2: peer settledOK and then dropped via forgetQuiet (eviction) -> OnDrop must NOT fire.
	sess2, _ := newPipeCtrlSession(t, remoteID, remoteKey)
	fh.setControl(remoteID, sess2)
	tr.bindSession(remoteID, sess2)
	tr.mu.Lock()
	tr.peers[remoteID].settledOK = true
	close(tr.peers[remoteID].done)
	tr.mu.Unlock()
	tr.forgetQuiet(remoteID, sess2)

	// Case 3: peer settledOK and then dropped normally -> OnDrop MUST fire once.
	sess3, _ := newPipeCtrlSession(t, remoteID, remoteKey)
	fh.setControl(remoteID, sess3)
	tr.bindSession(remoteID, sess3)
	tr.mu.Lock()
	tr.peers[remoteID].settledOK = true
	close(tr.peers[remoteID].done)
	tr.mu.Unlock()
	tr.forget(remoteID, sess3)

	select {
	case got := <-dropCh:
		if got != remoteID.String() {
			t.Fatalf("dropped peer = %q, want %q", got, remoteID.String())
		}
	case <-time.After(time.Second):
		t.Fatal("expected OnDrop callback after settledOK forget")
	}

	select {
	case extra := <-dropCh:
		t.Fatalf("unexpected extra OnDrop callback for %q", extra)
	case <-time.After(50 * time.Millisecond):
	}
}

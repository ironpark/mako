package corewire

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFileKeyAndPaths(t *testing.T) {
	t.Parallel()

	k1, err := FileKey("sess_1-ABC", "0123456789abcdef")
	if err != nil {
		t.Fatalf("FileKey valid: %v", err)
	}
	if len(k1) != 32 {
		t.Fatalf("FileKey length = %d, want 32", len(k1))
	}
	k2, err := FileKey("sess_1-ABC", "0123456789abcdef")
	if err != nil || k1 != k2 {
		t.Fatalf("FileKey not deterministic: %q vs %q (err=%v)", k1, k2, err)
	}

	for _, bad := range []struct {
		sess string
		run  string
	}{
		{"", "0123456789abcdef"},
		{"../evil", "0123456789abcdef"},
		{"sess/slash", "0123456789abcdef"},
		{strings.Repeat("a", 65), "0123456789abcdef"},
		{"ok", "short"},
		{"ok", "0123456789abcdeZ"},
	} {
		if _, err := FileKey(bad.sess, bad.run); err == nil {
			t.Errorf("FileKey(%q, %q) unexpectedly succeeded", bad.sess, bad.run)
		}
	}

	runDir := filepath.Join(t.TempDir(), "run")
	mp, err := MetadataPath(runDir, "s1", "0123456789abcdef")
	if err != nil {
		t.Fatalf("MetadataPath: %v", err)
	}
	if !strings.HasSuffix(mp, ".json") {
		t.Fatalf("MetadataPath %q missing .json", mp)
	}
	sa, err := SocketAddr(runDir, "s1", "0123456789abcdef")
	if err != nil {
		t.Fatalf("SocketAddr: %v", err)
	}
	if runtime.GOOS == "windows" {
		if !strings.HasPrefix(sa, `\\.\pipe\mako-core-`) {
			t.Fatalf("SocketAddr windows = %q", sa)
		}
	} else if !strings.HasSuffix(sa, ".sock") {
		t.Fatalf("SocketAddr unix = %q", sa)
	}
}

func TestFrameAndPayloadRoundtrip(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	if err := WriteJSONFrame(&buf, FrameHello, HelloPayload{
		ProtoVersion: ProtoVersion,
		ControlGen:   7,
		Mode:         ModePTY,
		AgentPID:     1234,
		Cols:         120,
		Rows:         40,
		TrackedModes: TrackedModes{AltScreen: true, BracketedPaste: true, KittyKbdDepth: 2},
	}); err != nil {
		t.Fatalf("WriteJSONFrame: %v", err)
	}
	cpBytes, err := EncodeCheckpointPayload(CheckpointHeader{
		Seq:   42,
		Cols:  120,
		Rows:  40,
		Title: "vim",
	}, []byte("\x1b[2Jhi"))
	if err != nil {
		t.Fatalf("EncodeCheckpointPayload: %v", err)
	}
	if err := WriteFrame(&buf, FrameCheckpoint, 0, cpBytes); err != nil {
		t.Fatalf("WriteFrame checkpoint: %v", err)
	}
	if err := WriteFrame(&buf, FrameOutput, 0, EncodeSeqDataPayload(99, []byte("hello"))); err != nil {
		t.Fatalf("WriteFrame output: %v", err)
	}

	f1, err := ReadFrame(&buf)
	if err != nil {
		t.Fatalf("ReadFrame 1: %v", err)
	}
	if f1.Type != FrameHello {
		t.Fatalf("frame 1 type = 0x%02x", f1.Type)
	}
	var hello HelloPayload
	if err := json.Unmarshal(f1.Payload, &hello); err != nil {
		t.Fatal(err)
	}
	if hello.ControlGen != 7 || !hello.TrackedModes.AltScreen || hello.TrackedModes.KittyKbdDepth != 2 {
		t.Fatalf("unexpected hello: %+v", hello)
	}

	f2, err := ReadFrame(&buf)
	if err != nil {
		t.Fatalf("ReadFrame 2: %v", err)
	}
	hdr, vt, err := DecodeCheckpointPayload(f2.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if hdr.Seq != 42 || hdr.Title != "vim" || string(vt) != "\x1b[2Jhi" {
		t.Fatalf("unexpected checkpoint: %+v %q", hdr, vt)
	}

	f3, err := ReadFrame(&buf)
	if err != nil {
		t.Fatalf("ReadFrame 3: %v", err)
	}
	seq, data, err := DecodeSeqDataPayload(f3.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if seq != 99 || string(data) != "hello" {
		t.Fatalf("unexpected seq data: %d %q", seq, data)
	}
}

func TestTransportVerifyPeerUIDAndCloseAllInDir(t *testing.T) {
	runDir := t.TempDir()
	var tokBytes [32]byte
	if _, err := rand.Read(tokBytes[:]); err != nil {
		t.Fatal(err)
	}
	token := hex.EncodeToString(tokBytes[:])

	sess1, run1 := "sess-live", "0000000000000001"
	sess2, run2 := "sess-exited", "0000000000000002"

	addr1, err := SocketAddr(runDir, sess1, run1)
	if err != nil {
		t.Fatal(err)
	}
	addr2, err := SocketAddr(runDir, sess2, run2)
	if err != nil {
		t.Fatal(err)
	}

	ln1, err := Listen(addr1)
	if err != nil {
		t.Fatalf("Listen 1: %v", err)
	}
	defer ln1.Close()

	ln2, err := Listen(addr2)
	if err != nil {
		t.Fatalf("Listen 2: %v", err)
	}
	defer ln2.Close()

	if runtime.GOOS != "windows" {
		fi, err := os.Stat(addr1)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("socket perm = %o, want 0600", fi.Mode().Perm())
		}
	}

	mp1, _ := MetadataPath(runDir, sess1, run1)
	if err := WriteMetadataAtomic(mp1, Metadata{
		ProtoVersion: ProtoVersion,
		SessionID:    sess1,
		RunID:        run1,
		Mode:         ModePTY,
		Token:        token,
	}); err != nil {
		t.Fatal(err)
	}
	mp2, _ := MetadataPath(runDir, sess2, run2)
	if err := WriteMetadataAtomic(mp2, Metadata{
		ProtoVersion: ProtoVersion,
		SessionID:    sess2,
		RunID:        run2,
		Mode:         ModePTY,
		Token:        token,
		Exited:       true,
		ExitCode:     7,
	}); err != nil {
		t.Fatal(err)
	}
	// Corrupt and mismatched metadata files should be ignored cleanly.
	_ = os.WriteFile(filepath.Join(runDir, "cores", "corrupt.json"), []byte("{not-json"), 0o600)
	_ = WriteMetadataAtomic(filepath.Join(runDir, "cores", "wrongname.json"), Metadata{
		ProtoVersion: ProtoVersion,
		SessionID:    "wrong",
		RunID:        "0000000000000003",
		Token:        token,
	})

	var (
		wg          sync.WaitGroup
		gotClose    bool
		gotReap     bool
		mu          sync.Mutex
		peerErrList []error
	)

	serveMock := func(ln net.Listener, exited bool, mark func()) {
		defer wg.Done()
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if err := VerifyPeerUID(conn); err != nil {
			mu.Lock()
			peerErrList = append(peerErrList, err)
			mu.Unlock()
			return
		}
		f, err := ReadFrame(conn)
		if err != nil || f.Type != FrameAuth {
			return
		}
		if err := WriteJSONFrame(conn, FrameHello, HelloPayload{
			ProtoVersion: ProtoVersion,
			ControlGen:   1,
			Exited:       exited,
		}); err != nil {
			return
		}
		cmd, err := ReadFrame(conn)
		if err != nil && !errors.Is(err, io.EOF) {
			return
		}
		if (!exited && cmd.Type == FrameClose) || (exited && cmd.Type == FrameReap) {
			mu.Lock()
			mark()
			mu.Unlock()
		}
	}

	wg.Add(2)
	go serveMock(ln1, false, func() { gotClose = true })
	go serveMock(ln2, true, func() { gotReap = true })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	n, err := CloseAllInDir(ctx, runDir, 250*time.Millisecond)
	if err != nil {
		t.Fatalf("CloseAllInDir: %v", err)
	}
	wg.Wait()

	if len(peerErrList) > 0 {
		t.Fatalf("VerifyPeerUID errors: %v", peerErrList)
	}
	if n != 2 || !gotClose || !gotReap {
		t.Fatalf("CloseAllInDir closed=%d gotClose=%v gotReap=%v", n, gotClose, gotReap)
	}
}

//go:build unix

package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/corewire"
)

func stdioOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Run the host in the race-instrumented test process, with real kernel pipes,
// a subprocess group, and an authenticated Unix control socket.
func stdioFixture(t *testing.T, script string) *stdioHost {
	t.Helper()
	return stdioFixtureOn(t, script, func(ln net.Listener) net.Listener { return ln })
}

// stdioFixtureOn is stdioFixture with its control socket wrapped by wrap.
func stdioFixtureOn(t *testing.T, script string, wrap func(net.Listener) net.Listener) *stdioHost {
	t.Helper()
	dir := t.TempDir()
	cfg := corewire.BootConfig{Mode: corewire.ModeStdio, Dir: dir, Argv: []string{"/bin/sh", "-c", script}, Token: "test-token", SessionID: "stdio", RunID: "000000000000002a"}
	// Unix socket paths on Darwin are limited to 104 bytes.
	sockDir, err := os.MkdirTemp("/tmp", "acp-sock-")
	stdioOK(t, err)
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "control")
	ln, err := corewire.Listen(sock)
	stdioOK(t, err)
	child, err := startStdioChild(cfg)
	if err != nil {
		ln.Close()
		t.Fatal(err)
	}
	base := &coreHost{child: child, cfg: cfg, ln: wrap(ln), metaPath: filepath.Join(dir, "meta.json"), sockAddr: sock, ring: NewRing(ExecRingSize), pumpDone: make(chan struct{}), shutdownCh: make(chan shutdownReq, 1)}
	h := newStdioHost(base)
	done := make(chan error, 1)
	go func() { done <- h.serve() }()
	t.Cleanup(func() {
		h.triggerShutdown(shutdownClose, 200*time.Millisecond)
		select {
		case err := <-done:
			stdioOK(t, err)
		case <-time.After(6 * time.Second):
			t.Error("stdio host failed to close")
		}
	})
	return h
}

func stdioDial(t *testing.T, h *stdioHost) *StdioClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := DialAddr(ctx, h.sockAddr, h.cfg.Token, h.cfg.SessionID, h.cfg.RunID)
	stdioOK(t, err)
	s, err := NewStdioClient(c)
	stdioOK(t, err)
	t.Cleanup(func() { s.Detach() })
	return s
}

func stdioNext(t *testing.T, c *StdioClient, typ corewire.FrameType) StdioEvent {
	t.Helper()
	select {
	case e, ok := <-c.Events():
		if !ok || e.Err != nil || e.Type != typ {
			t.Fatalf("want %x, got %x (open=%v, err=%v, line=%.256s)", typ, e.Type, ok, e.Err, e.Line)
		}
		return e
	case <-time.After(time.Minute): // 32 MiB take a slow machine long under the race detector
		t.Fatalf("timeout waiting for %x", typ)
	}
	return StdioEvent{}
}

func stdioWait(t *testing.T, h *stdioHost, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		h.mu.Lock()
		ok := condition()
		h.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for stdio host state")
		}
		time.Sleep(time.Millisecond * 5)
	}
}

func stdioAttach(t *testing.T, h *stdioHost) *StdioClient {
	t.Helper()
	c := stdioDial(t, h)
	stdioOK(t, c.Attach(0, true))
	stdioNext(t, c, corewire.FrameReplayDone)
	return c
}

const deltaFormat = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","messageId":"message-1","content":{"type":"text","text":"%s"}}}}`

// outOfFiles is a listener whose first accepts fail for want of a file
// descriptor.
type outOfFiles struct {
	net.Listener
	left atomic.Int32
}

func (l *outOfFiles) Accept() (net.Conn, error) {
	if l.left.Add(-1) >= 0 {
		return nil, &net.OpError{Op: "accept", Net: "unix", Err: syscall.EMFILE}
	}
	return l.Listener.Accept()
}

// The core is all that holds its session: a daemon must reach it once the
// machine has file descriptors again.
func TestStdioIsReachedAfterFailedAccepts(t *testing.T) {
	h := stdioFixtureOn(t, "cat", func(ln net.Listener) net.Listener {
		l := &outOfFiles{Listener: ln}
		l.left.Store(3)
		return l
	})
	stdioAttach(t, h)
}

func TestStdio10kDeltas(t *testing.T) {
	const n = 10037
	h := stdioFixture(t, "read -r start; cat deltas")
	var b bytes.Buffer
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, deltaFormat+"\n", strconv.Itoa(i))
	}
	stdioOK(t, os.WriteFile(filepath.Join(h.cfg.Dir, "deltas"), b.Bytes(), 0600))
	c := stdioAttach(t, h)
	stdioOK(t, c.SendRPC([]byte(`{"jsonrpc":"2.0","method":"go"}`)))
	for i := 1; i <= n; i++ {
		e := stdioNext(t, c, corewire.FrameRPCRecv)
		if e.Seq != uint64(i) || string(e.Line) != fmt.Sprintf(deltaFormat, strconv.Itoa(i)) {
			t.Fatalf("delta %d: seq %d, line %s", i, e.Seq, e.Line)
		}
		stdioOK(t, c.SendAck(e.Seq))
	}
	if e := stdioNext(t, c, corewire.FrameExited); e.Exited.ExitCode != 0 {
		t.Fatal(e.Exited)
	}
	stdioOK(t, c.Reap())
}

func TestStdioOfflineCoalesce(t *testing.T) {
	const waitForFile = "while [ ! -f go ]; do sleep 0.02; done; "
	t.Run("replay", func(t *testing.T) {
		h := stdioFixture(t, waitForFile+"cat deltas")
		c := stdioAttach(t, h)
		stdioOK(t, c.Detach())
		const n = 5500
		var stream, expected strings.Builder
		for i := range n {
			delta := strconv.Itoa(i) + strings.Repeat("q", 768)
			fmt.Fprintf(&stream, deltaFormat+"\n", delta)
			expected.WriteString(delta)
		}
		stdioOK(t, os.WriteFile(filepath.Join(h.cfg.Dir, "deltas"), []byte(stream.String()), 0600))
		stdioOK(t, os.WriteFile(filepath.Join(h.cfg.Dir, "go"), nil, 0600))
		stdioWait(t, h, func() bool { return h.exited })
		h.mu.Lock()
		size, count := h.recv.bytes, len(h.recv.records)
		h.mu.Unlock()
		if size >= stream.Len()-256<<10 || count >= n/2 {
			t.Fatalf("coalescing retained %d bytes / %d records (input %d bytes / %d records)", size, count, stream.Len(), n)
		}
		c = stdioDial(t, h)
		stdioOK(t, c.Attach(0, true))
		var got strings.Builder
		var seq uint64
		for seq < n {
			e := stdioNext(t, c, corewire.FrameRPCRecv)
			var msg struct {
				Params struct {
					Update struct{ Content struct{ Text string } }
				}
			}
			stdioOK(t, json.Unmarshal(e.Line, &msg))
			got.WriteString(msg.Params.Update.Content.Text)
			if e.Seq <= seq || e.Seq > n {
				t.Fatalf("sequence %d after %d", e.Seq, seq)
			}
			seq = e.Seq
		}
		if got.String() != expected.String() {
			t.Fatal("replay changed delta text")
		}
		if e := stdioNext(t, c, corewire.FrameReplayDone); e.Seq != n {
			t.Fatal(e)
		}
		stdioNext(t, c, corewire.FrameExited)
	})
	t.Run("byte cap and resume", func(t *testing.T) {
		h := stdioFixture(t, waitForFile+"cat big; touch finished")
		const prefix = `{"jsonrpc":"2.0","method":"state","data":"`
		const suffix = `"}`
		line := prefix + strings.Repeat("x", acpMergeLimit-len(prefix)-len(suffix)) + suffix
		stdioOK(t, os.WriteFile(filepath.Join(h.cfg.Dir, "big"), []byte(strings.Repeat(line+"\n", 3)), 0600))
		stdioOK(t, os.WriteFile(filepath.Join(h.cfg.Dir, "go"), nil, 0600))
		stdioWait(t, h, func() bool { return h.used() == acpQueueLimit && h.head == 2 })
		c := stdioDial(t, h)
		stdioOK(t, c.Attach(0, true))
		for i := uint64(1); i <= 2; i++ {
			e := stdioNext(t, c, corewire.FrameRPCRecv)
			if e.Seq != i || string(e.Line) != line {
				t.Fatal("incorrect full-size frame")
			}
		}
		stdioNext(t, c, corewire.FrameReplayDone)
		if _, err := os.Stat(filepath.Join(h.cfg.Dir, "finished")); !os.IsNotExist(err) {
			t.Fatal("child wrote through full offline queue")
		}
		stdioOK(t, c.SendAck(1))
		e := stdioNext(t, c, corewire.FrameRPCRecv)
		if e.Seq != 3 || string(e.Line) != line {
			t.Fatal("missing next frame after ACK")
		}
		stdioOK(t, c.SendAck(3))
		stdioNext(t, c, corewire.FrameExited)
	})
}

func TestStdioWireIDRemapAndOrphan(t *testing.T) {
	// Echo the actual ID observed on stdin in the result. Hold the final two
	// replies across different stages of controller replacement.
	h := stdioFixture(t, `
i=0
while IFS= read -r req; do
  id=$(printf '%s\n' "$req" | sed -E 's/.*"id":([0-9]+).*/\1/')
  i=$((i+1))
  if [ "$i" -ge 4 ]; then
    touch "received$i"
    while [ ! -f "release$i" ]; do sleep 0.02; done
  fi
  printf '{"jsonrpc":"2.0","id":%s,"result":{"wire":%s}}\n' "$id" "$id"
done`)
	c := stdioAttach(t, h)
	for i, id := range []string{`"1"`, "1", "0"} {
		stdioOK(t, c.SendRPC([]byte(`{"jsonrpc":"2.0","id":`+id+`,"method":"echo"}`)))
		e := stdioNext(t, c, corewire.FrameRPCRecv)
		var msg rpcEnvelope
		stdioOK(t, json.Unmarshal(e.Line, &msg))
		if string(msg.ID) != id || string(msg.Result) != fmt.Sprintf(`{"wire":%d}`, i+1) {
			t.Fatalf("remapped response %s", e.Line)
		}
		stdioOK(t, c.SendAck(e.Seq))
	}
	for i := 4; i <= 5; i++ {
		stdioOK(t, c.SendRPC([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/prompt"}`)))
		stdioWait(t, h, func() bool {
			_, err := os.Stat(filepath.Join(h.cfg.Dir, fmt.Sprintf("received%d", i)))
			return err == nil
		})
		stdioOK(t, c.Detach())
		stdioWait(t, h, func() bool { return h.offline() })
		if i == 5 {
			c = stdioAttach(t, h)
		}
		stdioOK(t, os.WriteFile(filepath.Join(h.cfg.Dir, fmt.Sprintf("release%d", i)), nil, 0600))
		if i == 4 {
			stdioWait(t, h, func() bool { return len(h.orphans) == 1 })
			c = stdioAttach(t, h)
		}
		e := stdioNext(t, c, corewire.FrameOrphanRPCResult)
		if e.Orphan.Method != "session/prompt" || string(e.Orphan.Result) != fmt.Sprintf(`{"wire":%d}`, i) {
			t.Fatal(e.Orphan)
		}
	}
}

func TestStdioReverseReqReconnect(t *testing.T) {
	h := stdioFixture(t, "read -r go; cat requests; cat > responses")
	methods := []string{"session/request_permission", "fs/read_text_file", "fs/write_text_file", "terminal/create", "terminal/kill", "terminal/release"}
	ids := []string{`"a-b"`, "0", `"0"`, "1", `"1"`, "2"}
	var b strings.Builder
	for i, method := range methods {
		fmt.Fprintf(&b, `{"jsonrpc":"2.0","id":%s,"method":%q}`+"\n", ids[i], method)
	}
	stdioOK(t, os.WriteFile(filepath.Join(h.cfg.Dir, "requests"), []byte(b.String()), 0600))
	c := stdioAttach(t, h)
	stdioOK(t, c.SendRPC([]byte(`{"method":"go"}`)))
	for range methods {
		e := stdioNext(t, c, corewire.FrameRPCRecv)
		stdioOK(t, c.SendAck(e.Seq))
	}
	stdioWait(t, h, func() bool { return len(h.recv.records) == 0 })
	c = stdioDial(t, h) // live takeover, including acknowledged requests
	stdioOK(t, c.Attach(0, true))
	for i := range 2 {
		e := stdioNext(t, c, corewire.FrameRPCRecv)
		var msg rpcEnvelope
		stdioOK(t, json.Unmarshal(e.Line, &msg))
		if rpcID(msg.ID) != ids[i] || msg.Method != methods[i] {
			t.Fatal(string(e.Line))
		}
		stdioOK(t, c.SendRPC([]byte(`{"jsonrpc":"2.0","id":`+ids[i]+`,"result":"ok"}`)))
	}
	stdioNext(t, c, corewire.FrameReplayDone)
	stdioWait(t, h, func() bool {
		data, _ := os.ReadFile(filepath.Join(h.cfg.Dir, "responses"))
		return bytes.Count(data, []byte{'\n'}) == len(methods)
	})
	data, err := os.ReadFile(filepath.Join(h.cfg.Dir, "responses"))
	stdioOK(t, err)
	got := map[string]string{}
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte{'\n'}) {
		var msg rpcEnvelope
		stdioOK(t, json.Unmarshal(line, &msg))
		got[rpcID(msg.ID)] = string(msg.Result) + string(msg.Error)
	}
	for i, id := range ids {
		want := `{"code":-32000,"message":"daemon restarted during host tool execution"}`
		if i < 2 {
			want = `"ok"`
		}
		if got[id] != want {
			t.Fatalf("reverse %s: %q, want %q", id, got[id], want)
		}
	}
}

func TestStdioCheckpointReplay(t *testing.T) {
	dir := t.TempDir()
	c, meta, err := SpawnStdio(t.Context(), testCoreBin, dir, corewire.BootConfig{SessionID: "stdio-cp", RunID: "000000000000002b", Role: "acp", Dir: dir, Argv: []string{"/bin/sh", "-c", "dd if=/dev/zero bs=65536 count=8 >&2 2>/dev/null; cat"}})
	stdioOK(t, err)
	t.Cleanup(func() { corewire.CloseAllInDir(context.Background(), dir, time.Second) })
	if c.Hello().Mode != corewire.ModeStdio || c.Hello().AgentPID != meta.AgentPID {
		t.Fatal(c.Hello())
	}
	stdioOK(t, c.Attach(0, true))
	stdioNext(t, c, corewire.FrameReplayDone)
	for i := 1; i <= 3; i++ {
		stdioOK(t, c.SendRPC([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","method":"n%d"}`, i))))
		e := stdioNext(t, c, corewire.FrameRPCRecv)
		if e.Seq != uint64(i) {
			t.Fatal(e)
		}
	}
	cp := corewire.ACPCheckpointPayload{Seq: 2, ProtocolVer: "v2", AgentSessID: "child", InitRaw: json.RawMessage(`{"v":2}`), ControlState: json.RawMessage(`{"mode":"test"}`), OpenTurnState: json.RawMessage(`{"text":"ab"}`)}
	stdioOK(t, c.SendACPCheckpoint(cp))
	stdioOK(t, c.UpdateMeta(corewire.UpdateMetaPayload{ACP: &corewire.ACPMeta{Transport: "stdio", AgentSessionID: "child"}}))
	// Next echoed message fences the preceding control writes.
	stdioOK(t, c.SendRPC([]byte(`{"method":"n4"}`)))
	stdioNext(t, c, corewire.FrameRPCRecv)
	stdioOK(t, c.Detach())
	path, err := corewire.MetadataPath(dir, meta.SessionID, meta.RunID)
	stdioOK(t, err)
	c, meta, err = DialStdio(t.Context(), path)
	stdioOK(t, err)
	if meta.ACP == nil || meta.ACP.AgentSessionID != "child" || c.Hello().CheckpointSeq != 2 {
		t.Fatal(meta.ACP, c.Hello())
	}
	stdioOK(t, c.Attach(0, true))
	if e := stdioNext(t, c, corewire.FrameACPCheckpointData); !reflect.DeepEqual(*e.Checkpoint, cp) {
		t.Fatal(e.Checkpoint)
	}
	for i := uint64(3); i <= 4; i++ {
		if e := stdioNext(t, c, corewire.FrameRPCRecv); e.Seq != i {
			t.Fatal(e)
		}
	}
	if e := stdioNext(t, c, corewire.FrameReplayDone); e.Seq != 4 {
		t.Fatal(e)
	}
	stdioOK(t, c.Close(time.Second))
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("metadata still exists after CLOSE")
	}
}

func TestStdioCoalesceBoundaries(t *testing.T) {
	// Include both versions, message and thought chunks, and strings needing
	// JSON escaping. Use a real threshold-sized non-delta record as ballast.
	text := `x\"\\\n\u0026`
	v2 := fmt.Sprintf(deltaFormat, text)
	v1 := strings.Replace(v2, `"messageId":"message-1",`, "", 1)
	v2thought := strings.Replace(v2, "agent_message_chunk", "agent_thought_chunk", 1)
	otherMessage := strings.Replace(v2, "message-1", "message-2", 1)
	otherSession := strings.Replace(v2, `"sessionId":"s"`, `"sessionId":"t"`, 1)
	annotation := strings.Replace(v2, `"type":"text"`, `"annotations":{"priority":0.3},"type":"text"`, 1)
	tool := `{"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call"}}}`
	reply := `{"jsonrpc":"2.0","id":"one","result":true}`
	reverse := strings.Replace(v2, `"method":`, `"id":0,"method":`, 1)
	input := []string{v1, v1, v2, v2, otherMessage, otherSession, v2thought, v2thought, tool, v2, reply, v2, reverse, v2, annotation, annotation}
	q := recvQueue{}
	for i, line := range input {
		seq := uint64(i + 1)
		q.append(recvRecord{first: seq, seq: seq, line: []byte(line)})
	}
	large := []byte(`{"data":"` + strings.Repeat("a", acpMergeLimit-11) + `"}`)
	q.append(recvRecord{first: 17, seq: 17, line: large})
	q.compact()
	var seqs []uint64
	size := 0
	for _, r := range q.records {
		seqs = append(seqs, r.seq)
		size += r.size()
		if r.first == r.seq {
			continue
		}
		var msg struct {
			Params struct {
				Update struct{ Content struct{ Text string } }
			}
		}
		stdioOK(t, json.Unmarshal(r.line, &msg))
		if msg.Params.Update.Content.Text != strings.Repeat("x\"\\\n&", 2) {
			t.Fatalf("merged escaped text %q", msg.Params.Update.Content.Text)
		}
	}
	if !reflect.DeepEqual(seqs, []uint64{2, 4, 5, 6, 8, 9, 10, 11, 12, 13, 14, 16, 17}) || q.bytes != size {
		t.Fatalf("sequences %v, bytes %d (want %d)", seqs, q.bytes, size)
	}
}

func TestStdioUndeliveredReverseAndLinger(t *testing.T) {
	h := stdioFixture(t, `printf '{"jsonrpc":"2.0","id":0,"method":"fs/write_text_file"}\n'
IFS= read -r reply
printf '%s\n' "$reply" > reply
exit 42`)
	stdioWait(t, h, func() bool { return h.head == 1 })
	c := stdioDial(t, h)
	stdioOK(t, c.Attach(0, true))
	e := stdioNext(t, c, corewire.FrameRPCRecv)
	if !bytes.Contains(e.Line, []byte("fs/write_text_file")) {
		t.Fatal(string(e.Line))
	}
	stdioNext(t, c, corewire.FrameReplayDone)
	stdioOK(t, c.SendAck(e.Seq))
	const response = `{"jsonrpc":"2.0","id":0,"result":{}}`
	stdioOK(t, c.SendRPC([]byte(response)))
	stdioOK(t, c.Detach())
	stdioWait(t, h, func() bool { return h.exited })
	raw, err := os.ReadFile(filepath.Join(h.cfg.Dir, "reply"))
	stdioOK(t, err)
	if string(raw) != response+"\n" {
		t.Fatal(string(raw))
	}
	c = stdioDial(t, h)
	if !c.Hello().Exited || c.Hello().ExitCode != 42 {
		t.Fatal(c.Hello())
	}
	stdioOK(t, c.Attach(0, true))
	stdioNext(t, c, corewire.FrameReplayDone)
	if e := stdioNext(t, c, corewire.FrameExited); e.Exited.ExitCode != 42 {
		t.Fatal(e)
	}
	stdioOK(t, c.Reap())
}

func TestStdioUnackedResponseBecomesOrphan(t *testing.T) {
	h := stdioFixture(t, `IFS= read -r req
printf '{"jsonrpc":"2.0","id":1,"error":{"code":-42,"message":"stopped"}}\n'
cat >/dev/null`)
	c := stdioAttach(t, h)
	stdioOK(t, c.SendRPC([]byte(`{"jsonrpc":"2.0","id":"1","method":"session/prompt"}`)))
	e := stdioNext(t, c, corewire.FrameRPCRecv)
	var response rpcEnvelope
	stdioOK(t, json.Unmarshal(e.Line, &response))
	if string(response.ID) != `"1"` {
		t.Fatal(string(e.Line))
	}
	stdioOK(t, c.Detach())
	c = stdioDial(t, h)
	stdioOK(t, c.Attach(0, true))
	e = stdioNext(t, c, corewire.FrameOrphanRPCResult)
	if e.Orphan.Method != "session/prompt" || e.Orphan.Result != nil || !bytes.Equal(e.Orphan.Error, response.Error) {
		t.Fatal(e.Orphan)
	}
	stdioNext(t, c, corewire.FrameReplayDone)
	stdioWait(t, h, func() bool { return h.used() == 0 })
}

// Drain a queued live turn one frame at a time to model a slow controller.
// The orphan completes the turn after its final delta, before later updates.
func TestStdioOrphanLiveOrder(t *testing.T) {
	h := stdioFixture(t, "cat >/dev/null")
	peer, server := net.Pipe()
	defer peer.Close()
	defer server.Close()
	c := &stdioController{gen: 2, attached: true, conn: server}
	h.mu.Lock()
	h.controlGen = c.gen
	h.controller = c
	h.daemonReq[1] = &daemonRequest{gen: 1, localID: json.RawMessage("0"), method: "session/prompt"}
	h.mu.Unlock()
	for _, line := range []string{`{"method":"final-delta"}`, `{"id":1,"result":{}}`, `{"method":"next-turn"}`} {
		stdioOK(t, h.receive([]byte(line)))
	}
	go h.writeController(c)
	stdioOK(t, peer.SetReadDeadline(time.Now().Add(3*time.Second)))
	for _, typ := range []corewire.FrameType{corewire.FrameRPCRecv, corewire.FrameOrphanRPCResult, corewire.FrameRPCRecv} {
		f, err := corewire.ReadFrame(peer)
		stdioOK(t, err)
		if f.Type != typ {
			t.Fatalf("got %x, want %x", f.Type, typ)
		}
	}
}

func TestStdioAckRetainsUncheckpointed(t *testing.T) {
	h := stdioFixture(t, `while IFS= read -r line; do
		case "$line" in
			*emit1*) printf '{"jsonrpc":"2.0","method":"n1"}\n{"jsonrpc":"2.0","method":"n2"}\n' ;;
			*emit2*) printf '{"jsonrpc":"2.0","method":"n3"}\n{"jsonrpc":"2.0","method":"n4"}\n' ;;
			*) printf '%s\n' "$line" ;;
		esac
	done`)
	c := stdioAttach(t, h)
	stdioOK(t, c.SendRPC([]byte(`{"method":"emit1"}`)))
	for i := uint64(1); i <= 2; i++ {
		e := stdioNext(t, c, corewire.FrameRPCRecv)
		if e.Seq != i {
			t.Fatalf("got seq %d, want %d", e.Seq, i)
		}
		stdioOK(t, c.SendAck(e.Seq))
	}
	cp := corewire.ACPCheckpointPayload{Seq: 2, ProtocolVer: "v2", AgentSessID: "s1"}
	stdioOK(t, c.SendACPCheckpoint(cp))

	// Emit seq 3..4, ACK them immediately without sending a new checkpoint,
	// then abruptly drop the controller connection.
	stdioOK(t, c.SendRPC([]byte(`{"method":"emit2"}`)))
	for i := uint64(3); i <= 4; i++ {
		e := stdioNext(t, c, corewire.FrameRPCRecv)
		if e.Seq != i {
			t.Fatalf("got seq %d, want %d", e.Seq, i)
		}
		stdioOK(t, c.SendAck(e.Seq))
	}
	// Barrier ensures ACK(4) was processed by the core before Detach.
	stdioOK(t, c.UpdateMeta(corewire.UpdateMetaPayload{ACP: &corewire.ACPMeta{Transport: "stdio", AgentSessionID: "s1"}}))
	stdioOK(t, c.Detach())

	c = stdioDial(t, h)
	stdioOK(t, c.Attach(2, true))
	if e := stdioNext(t, c, corewire.FrameACPCheckpointData); e.Checkpoint.Seq != 2 {
		t.Fatalf("checkpoint seq = %d, want 2", e.Checkpoint.Seq)
	}
	for i := uint64(3); i <= 4; i++ {
		if e := stdioNext(t, c, corewire.FrameRPCRecv); e.Seq != i {
			t.Fatalf("replayed seq = %d, want %d", e.Seq, i)
		}
	}
	stdioNext(t, c, corewire.FrameReplayDone)

	// Once the new controller advances checkpoint to 4, those records prune.
	cp.Seq = 4
	stdioOK(t, c.SendACPCheckpoint(cp))
	stdioWait(t, h, func() bool { return len(h.recv.records) == 0 })
	stdioOK(t, c.Detach())

	c = stdioDial(t, h)
	stdioOK(t, c.Attach(4, true))
	if e := stdioNext(t, c, corewire.FrameACPCheckpointData); e.Checkpoint.Seq != 4 {
		t.Fatalf("checkpoint seq = %d, want 4", e.Checkpoint.Seq)
	}
	stdioNext(t, c, corewire.FrameReplayDone)
	stdioOK(t, c.Close(time.Second))
}

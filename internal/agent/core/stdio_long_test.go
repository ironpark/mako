//go:build unix

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/corewire"
)

// A message longer than a frame crosses both ways, and the longest there is.
func TestStdioLongMessages(t *testing.T) {
	h := stdioFixture(t, "cat")
	c := stdioAttach(t, h)
	for _, n := range []int{corewire.MaxFramePayload, 20 << 20, corewire.MaxRPCLine} {
		const head, tail = `{"jsonrpc":"2.0","method":"echo","params":"`, `"}`
		line := head + strings.Repeat("a", n-len(head)-len(tail)) + tail
		stdioOK(t, c.SendRPC([]byte(line)))
		e := stdioNext(t, c, corewire.FrameRPCRecv)
		if string(e.Line) != line {
			t.Fatalf("%d bytes came back as %d", n, len(e.Line))
		}
		stdioOK(t, c.SendAck(e.Seq))
	}
}

// A line over the limit is not passed on, and the one that waits for it is
// told: the daemon for a reply, the agent for a request of its own.
func TestStdioOverlongLineIsAnswered(t *testing.T) {
	h := stdioFixture(t, fmt.Sprintf(`big() { head -c %d /dev/zero | tr '\0' a; }
IFS= read -r req
printf '{"jsonrpc":"2.0","result":{"id":7,"text":"'; big; printf '"},"id":1}\n'
printf '{"jsonrpc":"2.0","method":"fs/write_text_file","params":["'; big; printf '"],"id":"w-1"}\n'
IFS= read -r reply
printf '%%s\n' "$reply" | sed 's/^{/{"method":"got",/'
cat >/dev/null`, acpLineLimit))
	c := stdioAttach(t, h)
	stdioOK(t, c.SendRPC([]byte(`{"jsonrpc":"2.0","id":"p","method":"session/load"}`)))
	for _, want := range []struct{ id, method string }{{`"p"`, ""}, {`"w-1"`, "got"}} {
		e := stdioNext(t, c, corewire.FrameRPCRecv)
		var msg struct {
			ID     json.RawMessage
			Method string
			Error  rpcError
		}
		stdioOK(t, json.Unmarshal(e.Line, &msg))
		if string(msg.ID) != want.id || msg.Method != want.method || msg.Error.Code != -32603 || !strings.Contains(msg.Error.Message, "exceeds") {
			t.Fatalf("answer %s", e.Line)
		}
	}
}

// A core outlives the daemon that started it, so its controller may be older,
// or newer, than it.
func TestStdioLongMessageToAnOlderPeer(t *testing.T) {
	big := strings.Repeat("a", 5<<20)
	t.Run("core", func(t *testing.T) {
		h := stdioFixture(t, "cat")
		c := stdioAttach(t, h)
		c.hello.LongMessages = false
		if err := c.SendRPC([]byte(`{"id":1,"method":"session/prompt","params":"` + big + `"}`)); !errors.Is(err, corewire.ErrRPCTooLong) {
			t.Fatalf("SendRPC = %v, want ErrRPCTooLong", err)
		}
		stdioOK(t, c.SendRPC([]byte(`{"method":"after"}`)))
		if e := stdioNext(t, c, corewire.FrameRPCRecv); string(e.Line) != `{"method":"after"}` {
			t.Fatalf("after it: %.100s", e.Line)
		}
	})
	t.Run("daemon", func(t *testing.T) {
		h := stdioFixture(t, "cat")
		c := stdioDial(t, h)
		h.mu.Lock()
		h.controller.longMessages = false
		h.daemonReq[1] = &daemonRequest{gen: h.controlGen, localID: json.RawMessage(`"p"`), method: "session/load"}
		h.daemonReq[2] = &daemonRequest{gen: h.controlGen - 1, localID: json.RawMessage("2"), method: "session/prompt"}
		h.mu.Unlock()
		stdioOK(t, c.Attach(0, false))
		stdioNext(t, c, corewire.FrameReplayDone)
		stdioOK(t, h.receive([]byte(`{"method":"session/update","params":"`+big+`"}`)))
		stdioOK(t, h.receive([]byte(`{"id":1,"result":"`+big+`"}`)))
		e := stdioNext(t, c, corewire.FrameRPCRecv)
		if !strings.HasPrefix(string(e.Line), `{"jsonrpc":"2.0","id":"p","error":{"code":-32603`) {
			t.Fatalf("reply %.200s", e.Line)
		}
		stdioOK(t, c.SendAck(e.Seq))
		stdioOK(t, h.receive([]byte(`{"id":2,"result":"`+big+`"}`)))
		if e = stdioNext(t, c, corewire.FrameOrphanRPCResult); e.Orphan.Method != "session/prompt" || !strings.Contains(string(e.Orphan.Error), "-32603") {
			t.Fatalf("orphan %+v", e.Orphan)
		}
		stdioOK(t, h.receive([]byte(`{"id":9,"method":"fs/write_text_file","params":"`+big+`"}`)))
		// The agent, cat, sends back the answer it is given to its own request,
		// which nobody asked for, so only the next line comes through.
		stdioWait(t, h, func() bool { return len(h.agentReq) == 0 })
		stdioOK(t, c.SendRPC([]byte(`{"method":"after"}`)))
		if e = stdioNext(t, c, corewire.FrameRPCRecv); string(e.Line) != `{"method":"after"}` {
			t.Fatalf("after it: %.100s", e.Line)
		}
	})
}

// An idle agent brings no checkpoint, so what the last one does not cover
// stays queued. A long message must not wait for it to go.
func TestStdioLongMessageDoesNotWaitForACheckpoint(t *testing.T) {
	h := stdioFixture(t, "cat")
	c := stdioAttach(t, h)
	stdioOK(t, c.SendRPC([]byte(`{"method":"one"}`)))
	stdioOK(t, c.SendAck(stdioNext(t, c, corewire.FrameRPCRecv).Seq))
	stdioOK(t, c.SendACPCheckpoint(corewire.ACPCheckpointPayload{Seq: 0}))
	stdioOK(t, c.SendRPC([]byte(`{"method":"two"}`)))
	stdioOK(t, c.SendAck(stdioNext(t, c, corewire.FrameRPCRecv).Seq))
	stdioOK(t, c.SendRPC([]byte(`{"method":"three","params":"`+strings.Repeat("a", acpQueueLimit)+`"}`)))
	select {
	case e := <-c.Events():
		if e.Err != nil || len(e.Line) < acpQueueLimit {
			t.Fatalf("got %d bytes, %v", len(e.Line), e.Err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the long message waits for a checkpoint")
	}
}

func FuzzLongLineFindsTheEnvelope(f *testing.F) {
	for _, s := range []string{
		`{"jsonrpc":"2.0","id":1,"result":{"id":2,"method":"no"}}`,
		` { "method" : "a\"b\\" , "params":["id",{"id":3}], "id" : "x,}:" } `,
		`{"id":null,"error":[[],{}],"\u0069d":4}`,
		`{"id":-1.5e3}`, `[{"id":1}]`, `{"a":"\\","id":7}`, `{}`, `{"id":"`,
	} {
		f.Add([]byte(s), 3)
	}
	f.Fuzz(func(t *testing.T, line []byte, at int) {
		var long longLineError
		cut := min(max(at, 0), len(line))
		long.write(line[:cut])
		long.write(line[cut:])
		if long.size != len(line) {
			t.Fatalf("size %d, want %d", long.size, len(line))
		}
		var want map[string]json.RawMessage
		if json.Unmarshal(line, &want) != nil || len(line) > longLineKeep {
			return
		}
		id := string(want["id"])
		if id != "" && (id[0] == '{' || id[0] == '[') {
			return // no id at all
		}
		var method string
		_ = json.Unmarshal(want["method"], &method)
		if string(long.env.ID) != id || long.env.Method != method {
			t.Fatalf("%s: id %q method %q, want %q %q", line, long.env.ID, long.env.Method, id, method)
		}
	})
}

package appserver

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"testing"
	"time"
)

// oracleNDJSONLines splits stream the way codex app-server's stdio framing
// is meant to be read: one frame per "\n"-terminated line, an unterminated
// tail is a last frame, and one trailing "\r" belongs to the line ending.
func oracleNDJSONLines(stream []byte) [][]byte {
	lines := bytes.Split(stream, []byte("\n"))
	if len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	for i, l := range lines {
		lines[i] = bytes.TrimSuffix(l, []byte("\r"))
	}
	return lines
}

func readAllFrames(t *testing.T, tr transport) [][]byte {
	t.Helper()
	var frames [][]byte
	for {
		frame, err := tr.readFrame()
		if errors.Is(err, io.EOF) {
			return frames
		}
		if err != nil {
			t.Fatalf("readFrame: %v", err)
		}
		frames = append(frames, slices.Clone(frame))
	}
}

func FuzzNDJSONFraming(f *testing.F) {
	for _, seed := range []string{
		"",
		"\n",
		`{"id":1,"result":{}}` + "\n",
		`{"method":"a"}` + "\r\n" + `{"method":"b"}`,
		"\n\n\r\n",
		"no newline at all",
		"a\r\r\nb\r",
		`{"id":1,"result":"x\ny"}` + "\n",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, stream []byte) {
		nop := func() error { return nil }

		// Reading splits exactly like the oracle.
		got := readAllFrames(t, newNDJSONTransport(bytes.NewReader(stream), io.Discard, nop))
		want := oracleNDJSONLines(stream)
		if !slices.EqualFunc(got, want, bytes.Equal) {
			t.Fatalf("frames = %q, want %q", got, want)
		}

		// Any frame without a line ending inside survives a write and read back
		// intact, and each write is one whole line.
		var frames [][]byte
		for _, l := range want {
			frames = append(frames, bytes.TrimRight(l, "\r"))
		}
		var wire countingWriter
		w := newNDJSONTransport(nil, &wire, nop)
		for _, fr := range frames {
			if err := w.writeFrame(fr); err != nil {
				t.Fatal(err)
			}
		}
		if wire.writes != len(frames) {
			t.Fatalf("%d frames took %d writes", len(frames), wire.writes)
		}
		back := readAllFrames(t, newNDJSONTransport(&wire.buf, io.Discard, nop))
		if !slices.EqualFunc(back, frames, bytes.Equal) {
			t.Fatalf("round trip = %q, want %q", back, frames)
		}
	})
}

type countingWriter struct {
	buf    bytes.Buffer
	writes int
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.writes++
	return w.buf.Write(p)
}

// FuzzClientInboundFrames feeds arbitrary server output to a stdio client
// while a call is pending, followed by the call's real response. Whatever the
// noise holds, the client must not panic or wedge: the call settles with a
// server answer (never as uncertain, since an answer always arrives), the
// connection then ends cleanly, and only well-formed notifications surface.
func FuzzClientInboundFrames(f *testing.F) {
	for _, seed := range []string{
		"",
		"garbage",
		`{"method":"item/agentMessage/delta","params":{"delta":"hi"}}`,
		`{"id":1,"error":{"code":-32600,"message":"nope"}}`,
		`{"id":1,"result":{"echo":7}}`,
		`{"id":1,"result":{"echo":"early"}}`,
		`{"id":"1","result":{}}`,
		`{"id":1.5,"result":{}}`,
		`{"id":null,"method":"n"}`,
		`{"id":9,"method":"item/tool/call","params":{}}`,
		`{"ID":1,"Result":{"echo":"case"}}`,
		`[{"id":1,"result":{}}]`,
		`{"id":1,"result":` + "\n" + `{"method":""}`,
		"\r\n\r\n",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, noise []byte) {
		if len(noise) > stdioMaxFrameBytes {
			t.Skip()
		}
		clientR, serverW := io.Pipe()
		serverR, clientW := io.Pipe()
		c := newPipeClient(clientR, clientW)
		defer c.Close()

		go func() {
			defer serverW.Close()
			sc := bufio.NewScanner(serverR)
			if !sc.Scan() {
				return
			}
			var req struct {
				ID json.RawMessage `json:"id"`
			}
			_ = json.Unmarshal(sc.Bytes(), &req)
			_, _ = serverW.Write(append(slices.Clone(noise), '\n'))
			resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{"echo": "real"}})
			_, _ = serverW.Write(append(resp, '\n'))
			go func() { _, _ = io.Copy(io.Discard, serverR) }() // swallow replies to server requests
		}()

		done := make(chan error, 1)
		go func() {
			var out struct {
				Echo any `json:"echo"`
			}
			done <- c.Call(t.Context(), "m", nil, &out)
		}()
		var err error
		select {
		case err = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("call wedged")
		}
		var rpcErr *RPCError
		if err != nil && !errors.As(err, &rpcErr) && !errors.Is(err, ErrResponseDecode) {
			t.Fatalf("call err = %v, want a server answer", err)
		}

		select {
		case <-c.Done():
		case <-time.After(10 * time.Second):
			t.Fatal("read loop did not end with the stream")
		}
		for n := range c.Notifications() {
			if n.Method == "" {
				t.Fatalf("notification without method: %+v", n)
			}
		}
		if err := c.Call(t.Context(), "after", nil, nil); err == nil || errors.Is(err, ErrResponseUncertain) {
			t.Fatalf("call after EOF err = %v", err)
		}
	})
}

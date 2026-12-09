package appserver

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// fuzzMaxFrame is the line limit the fuzz targets run with, small enough
// that the fuzzer reaches it; the logic is the same at stdioMaxFrameBytes.
const fuzzMaxFrame = 128

// oracleNDJSONLines splits stream the way codex app-server's stdio framing
// is meant to be read: one frame per "\n"-terminated line, an unterminated
// tail is a last frame, and one trailing "\r" belongs to the line ending.
// A raw line (without "\n", with any "\r") of maxFrame bytes or more ends
// the stream with bufio.ErrTooLong after the frames before it.
func oracleNDJSONLines(stream []byte, maxFrame int) ([][]byte, error) {
	lines := bytes.Split(stream, []byte("\n"))
	if len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	var frames [][]byte
	for _, l := range lines {
		if len(l) >= maxFrame {
			return frames, bufio.ErrTooLong
		}
		frames = append(frames, bytes.TrimSuffix(l, []byte("\r")))
	}
	return frames, nil
}

func readAllFrames(tr transport) ([][]byte, error) {
	var frames [][]byte
	for {
		frame, err := tr.readFrame()
		if errors.Is(err, io.EOF) {
			return frames, nil
		}
		if err != nil {
			return frames, err
		}
		frames = append(frames, slices.Clone(frame))
	}
}

func checkNDJSONFraming(t *testing.T, stream []byte, maxFrame int) {
	nop := func() error { return nil }

	// Reading splits exactly like the oracle, limit included.
	got, err := readAllFrames(newNDJSONTransport(bytes.NewReader(stream), io.Discard, maxFrame, nop))
	want, wantErr := oracleNDJSONLines(stream, maxFrame)
	if !slices.EqualFunc(got, want, bytes.Equal) || !errors.Is(err, wantErr) || (err == nil) != (wantErr == nil) {
		t.Fatalf("frames = %q, %v; want %q, %v", got, err, want, wantErr)
	}

	// Any frame within the limit and without a line ending inside survives a
	// write and read back intact, and each write is one whole line.
	var frames [][]byte
	for _, l := range want {
		frames = append(frames, bytes.TrimRight(l, "\r"))
	}
	var wire countingWriter
	w := newNDJSONTransport(nil, &wire, maxFrame, nop)
	for _, fr := range frames {
		if err := w.writeFrame(fr); err != nil {
			t.Fatal(err)
		}
	}
	if wire.writes != len(frames) {
		t.Fatalf("%d frames took %d writes", len(frames), wire.writes)
	}
	back, err := readAllFrames(newNDJSONTransport(&wire.buf, io.Discard, maxFrame, nop))
	if err != nil || !slices.EqualFunc(back, frames, bytes.Equal) {
		t.Fatalf("round trip = %q, %v; want %q", back, err, frames)
	}
}

func TestNDJSONFramingAtTheLimit(t *testing.T) {
	for _, maxFrame := range []int{fuzzMaxFrame, stdioMaxFrameBytes} {
		for _, n := range []int{maxFrame - 1, maxFrame, maxFrame + 1} {
			line := strings.Repeat("x", n)
			for _, stream := range []string{
				line + "\n",
				line,
				"ok\n" + line + "\n",
				line[:max(n-1, 0)] + "\r\n",
			} {
				checkNDJSONFraming(t, []byte(stream), maxFrame)
			}
		}
		// The real limit as the client sees it: one byte short works.
		frames, err := readAllFrames(newNDJSONTransport(strings.NewReader(strings.Repeat("x", maxFrame-1)+"\n"), io.Discard, maxFrame, nil))
		if err != nil || len(frames) != 1 {
			t.Fatalf("max-1 line: %d frames, %v", len(frames), err)
		}
		if _, err := readAllFrames(newNDJSONTransport(strings.NewReader(strings.Repeat("x", maxFrame)+"\n"), io.Discard, maxFrame, nil)); !errors.Is(err, bufio.ErrTooLong) {
			t.Fatalf("max line: %v, want ErrTooLong", err)
		}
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
		strings.Repeat("x", fuzzMaxFrame-1) + "\n",
		strings.Repeat("x", fuzzMaxFrame) + "\n",
		"a\n" + strings.Repeat("x", fuzzMaxFrame+1),
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, stream []byte) {
		checkNDJSONFraming(t, stream, fuzzMaxFrame)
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

// fuzzOutcome is how a call for id 1 should settle.
type fuzzOutcome struct {
	tooLong bool            // the stream broke first: uncertain
	rpcErr  *RPCError       // a server error answer
	result  json.RawMessage // a server result answer
}

// oracleOutcome finds the first line in stream that answers id 1: it decodes
// as a JSON-RPC response (non-null integer id 1, no method) carrying a result
// or an error member. A line too long for the transport ends the stream.
func oracleOutcome(stream []byte, maxFrame int) fuzzOutcome {
	frames, err := oracleNDJSONLines(stream, maxFrame)
	for _, fr := range frames {
		var m wireMessage // the wire schema is shared; the routing rule is not
		if json.Unmarshal(fr, &m) != nil || m.Method != "" || string(m.ID) == "null" {
			continue
		}
		var id int64
		if json.Unmarshal(m.ID, &id) != nil || id != 1 {
			continue
		}
		switch {
		case m.Error != nil:
			return fuzzOutcome{rpcErr: m.Error}
		case m.Result != nil:
			return fuzzOutcome{result: m.Result}
		}
	}
	if err != nil {
		return fuzzOutcome{tooLong: true}
	}
	panic("stream holds no answer") // the harness always appends one
}

// FuzzClientInboundFrames feeds arbitrary server output to a stdio client
// while a call is pending, followed by the call's real response. The call
// must settle exactly as the oracle says: on the first real answer for its
// id, never on an id-only or otherwise malformed frame, or as uncertain if a
// too-long line breaks the stream first. Afterwards the connection ends
// cleanly and only well-formed notifications have surfaced.
func FuzzClientInboundFrames(f *testing.F) {
	for _, seed := range []string{
		"",
		"garbage",
		`{"method":"item/agentMessage/delta","params":{"delta":"hi"}}`,
		`{"id":1,"error":{"code":-32600,"message":"nope"}}`,
		`{"id":1,"result":{"echo":7}}`,
		`{"id":1,"result":{"echo":"early"}}`,
		`{"id":1,"result":null}`,
		`{"id":1}`,
		`{"id":1,"error":null}`,
		`{"id":1,"result":"not an object"}`,
		`{"id":"1","result":{}}`,
		`{"id":1.5,"result":{}}`,
		`{"id":null,"method":"n"}`,
		`{"id":9,"method":"item/tool/call","params":{}}`,
		`{"ID":1,"Result":{"echo":"case"}}`,
		`[{"id":1,"result":{}}]`,
		`{"id":1,"result":` + "\n" + `{"method":""}`,
		"\r\n\r\n",
		strings.Repeat("x", fuzzMaxFrame),
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, noise []byte) {
		clientR, serverW := io.Pipe()
		serverR, clientW := io.Pipe()
		c := newPipeClient(clientR, clientW, fuzzMaxFrame, liveNotifications)
		defer c.Close()
		c.SetServerRequestHandler(func(json.RawMessage, string, json.RawMessage) (bool, any, *RPCError) {
			return true, map[string]any{}, nil // replies go back over the pipe
		})

		resp, _ := json.Marshal(map[string]any{"id": 1, "result": map[string]any{"echo": "real"}})
		stream := append(append(slices.Clone(noise), '\n'), append(resp, '\n')...)
		want := oracleOutcome(stream, fuzzMaxFrame)

		go func() {
			defer serverW.Close()
			sc := bufio.NewScanner(serverR)
			if !sc.Scan() {
				return
			}
			// Keep draining replies to server requests so they never block.
			go func() {
				for sc.Scan() {
				}
			}()
			_, _ = serverW.Write(stream)
		}()

		done := make(chan error, 1)
		var out struct {
			Echo any `json:"echo"`
		}
		go func() { done <- c.Call(t.Context(), "m", nil, &out) }()
		var err error
		select {
		case err = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("call wedged")
		}

		switch {
		case want.tooLong:
			if !errors.Is(err, ErrResponseUncertain) || !errors.Is(err, bufio.ErrTooLong) {
				t.Fatalf("err = %v, want uncertain ErrTooLong", err)
			}
		case want.rpcErr != nil:
			var rpcErr *RPCError
			if !errors.As(err, &rpcErr) || rpcErr.Code != want.rpcErr.Code || rpcErr.Message != want.rpcErr.Message {
				t.Fatalf("err = %v, want %v", err, want.rpcErr)
			}
		default:
			var wantOut struct {
				Echo any `json:"echo"`
			}
			if json.Unmarshal(want.result, &wantOut) != nil {
				if !errors.Is(err, ErrResponseDecode) {
					t.Fatalf("err = %v, want ErrResponseDecode for %s", err, want.result)
				}
			} else if err != nil || !reflect.DeepEqual(out.Echo, wantOut.Echo) {
				t.Fatalf("got %v, %v; want %v from %s", out.Echo, err, wantOut.Echo, want.result)
			}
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

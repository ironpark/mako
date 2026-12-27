package corewire

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"reflect"
	"testing"
)

func TestRPCLineRoundTrip(t *testing.T) {
	// Preserve whitespace, escaped line breaks, and numeric IDs byte for byte.
	const record = " \t" + `{"text":"a\nb\r雪","id":18446744073709551615}` + " "
	const seq = 0x0102030405060708
	prefix := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	for _, tc := range []struct{ name, ending string }{
		{"bare", ""}, {"lf", "\n"}, {"crlf", "\r\n"}, {"cr", "\r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := []byte(record + tc.ending)
			send, err := EncodeRPCSend(input)
			if err != nil || string(send) != record {
				t.Fatalf("EncodeRPCSend = %q, %v", send, err)
			}
			recv, err := EncodeRPCRecv(seq, input)
			if err != nil || !bytes.Equal(recv, append(bytes.Clone(prefix), record...)) {
				t.Fatalf("EncodeRPCRecv = %q, %v", recv, err)
			}

			for _, payload := range [][]byte{send, input} {
				got, err := DecodeRPCSend(payload)
				if err != nil || string(got) != record {
					t.Fatalf("DecodeRPCSend = %q, %v", got, err)
				}
			}
			for _, payload := range [][]byte{recv, append(bytes.Clone(prefix), input...)} {
				gotSeq, got, err := DecodeRPCRecv(payload)
				if err != nil || gotSeq != seq || string(got) != record {
					t.Fatalf("DecodeRPCRecv = %x, %q, %v", gotSeq, got, err)
				}
			}
		})
	}
}

func TestRPCLineMalformed(t *testing.T) {
	for name, line := range map[string]string{
		"empty": "", "blank": " \t\r\n", "array": "[]", "null": "null", "number": "1",
		"truncated": "{", "two objects": "{} {}", "two records": "{}\n{}",
		"leading newline": "\n{}", "embedded lf": "{\n}", "embedded cr": "{\r}",
		"invalid utf8": "{\"value\":\"\xff\"}",
	} {
		t.Run(name, func(t *testing.T) {
			b := []byte(line)
			if _, err := EncodeRPCSend(b); err == nil {
				t.Error("EncodeRPCSend accepted malformed line")
			}
			if _, err := DecodeRPCSend(b); err == nil {
				t.Error("DecodeRPCSend accepted malformed line")
			}
			if _, err := EncodeRPCRecv(1, b); err == nil {
				t.Error("EncodeRPCRecv accepted malformed line")
			}
			if _, _, err := DecodeRPCRecv(EncodeSeqDataPayload(1, b)); err == nil {
				t.Error("DecodeRPCRecv accepted malformed line")
			}
		})
	}
	for n := range 8 {
		if _, _, err := DecodeRPCRecv(make([]byte, n)); err == nil {
			t.Errorf("DecodeRPCRecv accepted %d-byte prefix", n)
		}
	}
}

func TestRPCFrameSizeLimits(t *testing.T) {
	// Spaces after the object are valid JSON and count toward the wire size.
	line := append([]byte("{}"), bytes.Repeat([]byte(" "), MaxRPCLine-1)...)
	send, err := EncodeRPCSend(line[:MaxRPCLine])
	if err != nil || len(send) != MaxRPCLine {
		t.Fatalf("EncodeRPCSend at limit: len=%d err=%v", len(send), err)
	}
	if _, err := DecodeRPCSend(send); err != nil {
		t.Fatal(err)
	}
	if _, err := EncodeRPCSend(line); !errors.Is(err, ErrRPCTooLong) {
		t.Errorf("EncodeRPCSend of an oversized line: %v", err)
	}
	// A delimiter can be dropped before encoding, but counts in an incoming frame.
	line[MaxRPCLine] = '\n'
	if _, err := EncodeRPCSend(line); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeRPCSend(line); err == nil {
		t.Error("DecodeRPCSend accepted oversized payload")
	}

	line[MaxRPCLine] = ' '
	const maxRecvLine = MaxRPCLine
	recv, err := EncodeRPCRecv(math.MaxUint64, line[:maxRecvLine])
	if err != nil || len(recv) != MaxRPCLine+8 {
		t.Fatalf("EncodeRPCRecv at limit: len=%d err=%v", len(recv), err)
	}
	if seq, got, err := DecodeRPCRecv(recv); err != nil || seq != math.MaxUint64 || len(got) != maxRecvLine {
		t.Fatalf("DecodeRPCRecv at limit: seq=%d len=%d err=%v", seq, len(got), err)
	}
	if _, err := EncodeRPCRecv(0, line[:maxRecvLine+1]); err == nil {
		t.Error("EncodeRPCRecv accepted oversized line")
	}
	if _, _, err := DecodeRPCRecv(append(recv, '\n')); err == nil {
		t.Error("DecodeRPCRecv accepted oversized payload")
	}
}

func TestACPJSONFrames(t *testing.T) {
	checkACPJSONFrame(t, FrameAckRecv, AckRecvPayload{Seq: math.MaxUint64}, `{"seq":18446744073709551615}`)
	checkACPJSONFrame(t, FrameAckRecv, AckRecvPayload{}, `{"seq":0}`)

	for _, typ := range []FrameType{FrameACPCheckpoint, FrameACPCheckpointData} {
		checkACPJSONFrame(t, typ, ACPCheckpointPayload{
			Seq: 42, ProtocolVer: "v2", AgentSessID: "s2",
			InitRaw: json.RawMessage(`{"capabilities":{}}`), ControlState: json.RawMessage(`["mode"]`),
			OpenTurnState: json.RawMessage(`null`),
		}, `{"seq":42,"protocol_version":"v2","agent_session_id":"s2","init_raw":{"capabilities":{}},"control_state":["mode"],"open_turn_state":null}`)
		got := checkACPJSONFrame(t, typ, ACPCheckpointPayload{
			ProtocolVer: "v1", AgentSessID: "s1", ControlState: json.RawMessage{},
		}, `{"seq":0,"protocol_version":"v1","agent_session_id":"s1"}`)
		if got.InitRaw != nil || got.ControlState != nil || got.OpenTurnState != nil {
			t.Errorf("frame %x decoded absent snapshot fields as non-nil", typ)
		}
	}
	checkACPJSONFrame(t, FrameOrphanRPCResult, OrphanRPCResultPayload{
		Method: "session/prompt", Result: json.RawMessage(`null`),
	}, `{"method":"session/prompt","result":null}`)
	checkACPJSONFrame(t, FrameOrphanRPCResult, OrphanRPCResultPayload{
		Method: "session/prompt", Error: json.RawMessage(`{"code":-32000}`),
	}, `{"method":"session/prompt","error":{"code":-32000}}`)
	got := checkACPJSONFrame(t, FrameOrphanRPCResult, OrphanRPCResultPayload{
		Method: "session/prompt", Result: json.RawMessage{},
	}, `{"method":"session/prompt"}`)
	if got.Result != nil || got.Error != nil {
		t.Error("decoded absent orphan result fields as non-nil")
	}
}

// Check the JSON keys and raw values on the wire, then decode through the typed schema.
func checkACPJSONFrame[T any](t *testing.T, typ FrameType, value T, wire string) T {
	t.Helper()
	var b bytes.Buffer
	if err := WriteJSONFrame(&b, typ, value); err != nil {
		t.Fatal(err)
	}
	f, err := ReadFrame(&b)
	if err != nil || f.Type != typ {
		t.Fatalf("ReadFrame: type=%x err=%v", f.Type, err)
	}
	var gotFields, wantFields map[string]json.RawMessage
	if err := json.Unmarshal(f.Payload, &gotFields); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(wire), &wantFields); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotFields, wantFields) {
		t.Errorf("frame %x contains %s, want %s", typ, f.Payload, wire)
	}
	var got T
	if err := json.Unmarshal(f.Payload, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestACPJSONFramesMalformed(t *testing.T) {
	for _, tc := range []struct {
		wire string
		dst  any
	}{
		{`{"seq":-1}`, &AckRecvPayload{}},
		{`{"seq":18446744073709551616}`, &AckRecvPayload{}},
		{`{"protocol_version":2}`, &ACPCheckpointPayload{}},
		{`{"method":{}}`, &OrphanRPCResultPayload{}},
	} {
		if err := json.Unmarshal([]byte(tc.wire), tc.dst); err == nil {
			t.Errorf("accepted %s into %T", tc.wire, tc.dst)
		}
	}
	var b bytes.Buffer
	if err := WriteJSONFrame(&b, FrameACPCheckpoint, ACPCheckpointPayload{InitRaw: json.RawMessage("{")}); err == nil {
		t.Error("wrote malformed checkpoint JSON")
	}
	if err := WriteJSONFrame(&b, FrameOrphanRPCResult, OrphanRPCResultPayload{Result: json.RawMessage("[")}); err == nil {
		t.Error("wrote malformed orphan result JSON")
	}
}

func TestMessageInSeveralFrames(t *testing.T) {
	for _, n := range []int{0, 1, MaxFramePayload, MaxFramePayload + 1, 2 * MaxFramePayload, MaxMessage} {
		payload := bytes.Repeat([]byte("0123456789"), n/10+1)[:n]
		var wire bytes.Buffer
		if err := WriteMessage(&wire, FrameRPCSend, payload); err != nil {
			t.Fatal(err)
		}
		if err := WriteFrame(&wire, FrameSignal, 0, []byte("next")); err != nil {
			t.Fatal(err)
		}
		f, err := ReadFrame(&wire)
		if err != nil || f.Type != FrameRPCSend || f.Flags != 0 || !bytes.Equal(f.Payload, payload) {
			t.Fatalf("%d bytes: type %x flags %x len %d, %v", n, f.Type, f.Flags, len(f.Payload), err)
		}
		if f, err = ReadFrame(&wire); err != nil || string(f.Payload) != "next" {
			t.Fatalf("%d bytes: frame after it: %q, %v", n, f.Payload, err)
		}
	}
	if err := WriteMessage(io.Discard, FrameRPCSend, make([]byte, MaxMessage+1)); err == nil {
		t.Error("wrote a message over the limit")
	}
}

func FuzzReadFrame(f *testing.F) {
	frame := func(typ FrameType, flags uint8, payload string) string {
		var b bytes.Buffer
		_ = WriteFrame(&b, typ, flags, []byte(payload))
		return b.String()
	}
	f.Add([]byte(frame(FrameRPCSend, FlagMore, "a") + frame(FrameRPCSend, FlagMore, "") + frame(FrameRPCSend, 0, "b")))
	f.Add([]byte(frame(FrameRPCSend, FlagMore, "a") + frame(FrameSignal, 0, "b")))
	f.Add([]byte(frame(FrameWrite, FlagWriteAck, "12345678") + frame(FrameRPCRecv, FlagMore, "a")))
	f.Fuzz(func(t *testing.T, wire []byte) {
		r := bytes.NewReader(wire)
		for {
			at := len(wire) - r.Len()
			got, err := ReadFrame(r)
			if err != nil {
				if errors.Is(err, io.EOF) && at != len(wire) {
					t.Fatalf("a message cut short at %d of %d reads as a clean end", at, len(wire))
				}
				return
			}
			// What was read is the payloads of the frames it took, in order.
			var want []byte
			for more := true; more; {
				n := int(binary.BigEndian.Uint32(wire[at:]))
				if FrameType(wire[at+4]) != got.Type {
					t.Fatalf("frame %x inside message %x", wire[at+4], got.Type)
				}
				more = wire[at+5]&FlagMore != 0
				want = append(want, wire[at+FrameHeaderSize:at+FrameHeaderSize+n]...)
				at += FrameHeaderSize + n
			}
			if !bytes.Equal(got.Payload, want) || at != len(wire)-r.Len() || got.Flags&FlagMore != 0 {
				t.Fatalf("payload %q flags %x, want %q", got.Payload, got.Flags, want)
			}
		}
	})
}

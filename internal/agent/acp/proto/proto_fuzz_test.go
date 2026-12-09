package proto

import (
	"testing"
)

func FuzzExtractSelectItems(f *testing.F) {
	f.Add([]byte(`[{"value":"a","name":"A"},{"value":"","name":"Empty"}]`))
	f.Add([]byte(`[{"group":"g","name":"G","options":[{"value":"b","name":"B"}]}]`))
	f.Add([]byte(`[]`))
	f.Add([]byte(`null`))
	f.Add([]byte(`{"not":"an array"}`))

	f.Fuzz(func(t *testing.T, raw []byte) {
		items, vals := ExtractSelectItems(raw)
		if len(items) != len(vals) {
			t.Fatalf("len(items)=%d != len(vals)=%d", len(items), len(vals))
		}
		for i := range items {
			if items[i].Value == "" || items[i].Value != vals[i] {
				t.Fatalf("mismatch at %d: item=%#v val=%q", i, items[i], vals[i])
			}
		}
	})
}

func FuzzDecodeUpdateJSON(f *testing.F) {
	f.Add(Version1, []byte(`{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}}`))
	f.Add(Version2, []byte(`{"sessionId":"s2","update":{"sessionUpdate":"agent_message_chunk","messageId":"m1","content":{"type":"text","text":"hi"}}}`))
	f.Add(Version2, []byte(`{"sessionId":"s2","update":{"sessionUpdate":"terminal_output_chunk","terminalId":"t1","data":"YWJj"}}`))
	f.Add(Version1, []byte(`{}`))
	f.Add(Version2, []byte(`[]`))

	f.Fuzz(func(t *testing.T, ver string, raw []byte) {
		if ver != Version1 && ver != Version2 {
			ver = Version2
		}
		upd, ok, err := DecodeUpdateJSON(ver, raw)
		if err != nil {
			if ok {
				t.Fatalf("err=%v but ok=true", err)
			}
			return
		}
		if ok && upd.Body == nil {
			t.Fatal("ok=true with nil Body")
		}
		if ok && upd.Version != ver {
			t.Fatalf("upd.Version=%q, want %q", upd.Version, ver)
		}
	})
}

package transcript

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// numbered is what Claude's Read gives back of a file of n lines, each
// numbered, which the chat shows without the numbers.
func numbered(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%6d→%s\n", i+1, strings.Repeat("x", 27))
	}
	return b.String()
}

// textSize is the text messages hold, which a window bounds.
func textSize(messages []*protocol.ChatMessage) int {
	n := 0
	for _, m := range messages {
		n += len(m.GetText()) + len(m.GetResult())
	}
	return n
}

// checkWindow drives a read through the records ops says, a byte each, and
// checks after every one that the window holds what fits and no less: what
// it dropped had to go.
func checkWindow(t *testing.T, ops []byte) {
	t.Helper()
	tools := claudeLogs(t).(agent.Tools)
	r := logRead{tools: tools}
	var calls []string
	for at, op := range ops {
		var record []*protocol.ChatMessage
		n := int(op >> 3) // of what the record holds, how much
		switch op & 7 {
		case 0:
			record = append(record, &protocol.ChatMessage{Role: "user", Text: strings.Repeat("p", n*1500)})
		case 1, 2: // calls, one or many at once
			for range 1 + n%4 {
				id := fmt.Sprintf("t%d", len(calls))
				calls = append(calls, id)
				record = append(record, &protocol.ChatMessage{Role: "tool", Id: id, Tool: "Read", Kind: protocol.ToolRead, Text: `{"file_path":"a"}`})
			}
		case 3: // an answer to no call read
			record = append(record, &protocol.ChatMessage{Role: "tool", Id: "gone", Output: true, Text: numbered(n * 20)})
		default: // an answer to a recent call, which may have one or be dropped
			if len(calls) == 0 {
				continue
			}
			id := calls[max(len(calls)-1-n%8, 0)]
			record = append(record, &protocol.ChatMessage{Role: "tool", Id: id, Output: true, Text: numbered(n * 30)})
		}
		was, wasAt, wasDropped := r.messages, r.offsets, r.dropped
		r.add(int64(at), record)

		if len(r.messages) != len(r.offsets) {
			t.Fatalf("record %d: %d messages, %d offsets", at, len(r.messages), len(r.offsets))
		}
		size, alone := textSize(r.messages), r.offsets[0] == r.offsets[len(r.offsets)-1]
		if !alone && (size > 512<<10 || len(r.messages) > 200) {
			t.Fatalf("record %d: a window of %d messages, %d bytes", at, len(r.messages), size)
		}
		if gone := r.dropped - wasDropped; gone > 0 && gone <= len(was) {
			// The last record dropped goes back in only past the bounds.
			first := gone - 1
			for first > 0 && wasAt[first-1] == wasAt[gone-1] {
				first--
			}
			back := was[first:gone]
			if size+textSize(back) <= 512<<10 && len(r.messages)+len(back) <= 200 {
				t.Fatalf("record %d: dropped %d messages, though %d bytes and %d messages fit", at, gone, size+textSize(back), len(r.messages)+len(back))
			}
		}
		if at%5 == 0 {
			r.window() // given out, what changes after is a copy
		}
	}
}

func TestWindowHoldsWhatFits(t *testing.T) {
	t.Parallel()
	for seed := range uint64(20) {
		rnd := rand.New(rand.NewPCG(seed, 0))
		ops := make([]byte, 1500)
		for i := range ops {
			ops[i] = byte(rnd.Uint32())
		}
		checkWindow(t, ops)
	}
}

func FuzzWindowHoldsWhatFits(f *testing.F) {
	f.Add([]byte{0, 1, 0xfc, 1, 0xfc, 0xfc, 0xf8, 0xf8})
	f.Add([]byte(strings.Repeat("\x01\xfc", 100)))
	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) <= 4000 {
			checkWindow(t, ops)
		}
	})
}

// A session that reads many files keeps its window however long it is
// followed: what Read's results lose of their line numbers is not counted.
func TestCacheKeepsItsWindowAsResultsPileUp(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "c.jsonl")
	info := &protocol.SessionInfo{Agent: "claude", ConversationId: "c", Project: "/p"}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	_, _ = f.WriteString(userRecord(0, 200))
	var cache Cache
	for i := 1; i <= 400; i++ {
		_, _ = fmt.Fprintf(f, "%s{\"type\":\"user\",\"sessionId\":\"c\",\"cwd\":\"/p\",\"message\":{\"role\":\"user\",\"content\":[{\"type\":\"tool_result\",\"tool_use_id\":\"t%d-0\",\"content\":%q}]}}\n",
			callsRecord(i, 1), i, numbered(400))
		if i%20 != 0 {
			continue
		}
		chat, err := cache.ReadBound(info, path, Span{})
		if err != nil {
			t.Fatal(err)
		}
		msgs := chat.GetMessages()
		one := textSize(msgs[len(msgs)-1:])
		if fit := min(i, (512<<10)/one); len(msgs) < fit {
			t.Fatalf("after %d calls: %d messages of %d bytes, want %d", i, len(msgs), one, fit)
		}
	}
}

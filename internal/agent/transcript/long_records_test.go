package transcript

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// promptAt is when prompt i was written.
func promptAt(i int) time.Time { return time.Date(2026, 12, 7, 0, 0, i, 0, time.UTC) }

// userRecord is Claude's record of user prompt i, about size bytes long
// with its newline, the prompt saying "m<i>:" first.
func userRecord(i, size int) string {
	head := fmt.Sprintf(`{"type":"user","sessionId":"c","cwd":"/p","uuid":"u%d","timestamp":%q,"message":{"role":"user","content":"m%d:`,
		i, promptAt(i).Format(time.RFC3339), i)
	const tail = "\"}}\n"
	return head + strings.Repeat("x", max(size-len(head)-len(tail), 0)) + tail
}

// callsRecord is Claude's record of an assistant's n tool calls at once,
// each reading the file "m<i>:<k>", so that each is a message of its own.
func callsRecord(i, n int) string {
	calls := make([]string, n)
	for k := range calls {
		calls[k] = fmt.Sprintf(`{"type":"tool_use","id":"t%d-%d","name":"Read","input":{"file_path":"m%d:%d"}}`, i, k, i, k)
	}
	return fmt.Sprintf(`{"type":"assistant","uuid":"a%d","timestamp":%q,"message":{"role":"assistant","content":[%s]}}`,
		i, promptAt(i).Format(time.RFC3339), strings.Join(calls, ",")) + "\n"
}

// prompts is which prompts or calls' records messages are, in order, -1
// for any other.
func prompts(messages []*protocol.ChatMessage) []int {
	var out []int
	for _, m := range messages {
		i := -1
		if _, err := fmt.Sscanf(m.GetText(), "m%d:", &i); err != nil {
			_, _ = fmt.Sscanf(m.GetDetail(), "m%d:", &i)
		}
		out = append(out, i)
	}
	return out
}

func repeat(i, n int) []int {
	out := make([]int, n)
	for k := range out {
		out[k] = i
	}
	return out
}

// pageBack reads a log's latest window and then, a window at a time, the
// rest back to its start, failing unless each read goes further back. It
// is the prompts read, in the log's order.
func pageBack(t *testing.T, path string, records int) []int {
	t.Helper()
	a := claudeLogs(t)
	w, err := readWindow(path, a, Span{})
	if err != nil {
		t.Fatal(err)
	}
	pages := [][]int{prompts(w.messages)}
	for before := w.start; before > 0; before = w.start {
		if len(pages) > records+1 {
			t.Fatalf("%d pages of %d records: paging back does not end", len(pages), records)
		}
		if w, err = readWindow(path, a, Span{Before: before}); err != nil {
			t.Fatal(err)
		}
		if w.start >= before {
			t.Fatalf("a page before %d starts at %d: paging back is stuck", before, w.start)
		}
		pages = append(pages, prompts(w.messages))
	}
	var all []int
	for _, page := range slices.Backward(pages) {
		all = append(all, page...)
	}
	return all
}

func seq(from, to int, skip ...int) []int {
	var out []int
	for i := from; i < to; i++ {
		if !containsInt(skip, i) {
			out = append(out, i)
		}
	}
	return out
}

func containsInt(s []int, v int) bool {
	return slices.Contains(s, v)
}

func equalInts(a, b []int) bool {
	return fmt.Sprint(a) == fmt.Sprint(b)
}

// A record longer than a window, at the log's start, in its middle or at
// its end, is shown, cut short, with what came before it: the latest
// window is never blank, and paging back from it reaches the start, each
// page going further back, every prompt read once.
func TestTranscriptRecordsLongerThanAWindow(t *testing.T) {
	t.Parallel()
	sizes := []int{3 << 20, 200, 300, maxRead, 200, maxRead + 1, 100, 2*maxRead + 7, 100, 100, 5 << 20}
	var body strings.Builder
	for i, size := range sizes {
		body.WriteString(userRecord(i, size))
	}
	path := filepath.Join(t.TempDir(), "log.jsonl")
	writeLog(t, path, body.String())

	latest, err := readWindow(path, claudeLogs(t), Span{})
	if err != nil {
		t.Fatal(err)
	}
	got := prompts(latest.messages)
	if len(got) < 2 || got[len(got)-1] != len(sizes)-1 || got[len(got)-2] != len(sizes)-2 || !latest.truncated {
		t.Fatalf("latest window: prompts %v, truncated %v", got, latest.truncated)
	}
	if got := pageBack(t, path, len(sizes)); !equalInts(got, seq(0, len(sizes))) {
		t.Fatalf("paged back: %v", got)
	}

	// The same from a cache, which reads on as the log grows.
	info := &protocol.SessionInfo{Agent: "claude", ConversationId: "c"}
	var cache Cache
	chat, err := cache.ReadBound(info, path, Span{})
	if err != nil || len(chat.GetMessages()) == 0 {
		t.Fatalf("cached read: %d messages, %v", len(chat.GetMessages()), err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(userRecord(len(sizes), 3<<20))
	f.Close()
	if chat, err = cache.ReadBound(info, path, Span{}); err != nil {
		t.Fatal(err)
	}
	if got := prompts(chat.GetMessages()); got[len(got)-1] != len(sizes) || got[len(got)-2] != len(sizes)-1 {
		t.Fatalf("after a long record was added: %v", got)
	}
}

// A long record still being written leaves the window to the records
// before it, rather than blank, and shows once it is.
func TestTranscriptLongRecordBeingWritten(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "log.jsonl")
	long := userRecord(3, 3<<20)
	writeLog(t, path, userRecord(0, 100)+userRecord(1, 100)+userRecord(2, 100)+long[:len(long)/2])
	info := &protocol.SessionInfo{Agent: "claude", ConversationId: "c"}
	var cache Cache
	chat, err := cache.ReadBound(info, path, Span{})
	if got := prompts(chat.GetMessages()); err != nil || !equalInts(got, []int{0, 1, 2}) {
		t.Fatalf("while written: %v, %v", got, err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(long[len(long)/2:])
	f.Close()
	chat, err = cache.ReadBound(info, path, Span{})
	if got := prompts(chat.GetMessages()); err != nil || !equalInts(got, []int{0, 1, 2, 3}) {
		t.Fatalf("once written: %v, %v", got, err)
	}
}

// A record longer than any read keeps is passed over: at the log's end
// the latest window is what came before it, in its middle the pages go
// past it, and either way the read takes no more than agent.MaxRecord.
func TestTranscriptRecordsTooLongToKeep(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("writes a log of over a hundred megabytes")
	}
	huge := agent.MaxRecord + 1
	sizes := []int{100, 200, huge, 300, 100, maxRead + 1, 100, huge}
	var body strings.Builder
	for i, size := range sizes {
		body.WriteString(userRecord(i, size))
	}
	path := filepath.Join(t.TempDir(), "log.jsonl")
	writeLog(t, path, body.String())

	latest, err := readWindow(path, claudeLogs(t), Span{})
	if err != nil {
		t.Fatal(err)
	}
	if got := prompts(latest.messages); len(got) == 0 || got[len(got)-1] != 6 || !latest.truncated {
		t.Fatalf("latest window: prompts %v, truncated %v", got, latest.truncated)
	}
	if got := pageBack(t, path, len(sizes)); !equalInts(got, seq(0, len(sizes), 2, 7)) {
		t.Fatalf("paged back: %v", got)
	}
	info := &protocol.SessionInfo{Agent: "claude", ConversationId: "c"}
	var cache Cache
	if chat, err := cache.ReadBound(info, path, Span{}); err != nil || len(chat.GetMessages()) == 0 {
		t.Fatalf("cached read: %d messages, %v", len(chat.GetMessages()), err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(userRecord(len(sizes), 100))
	f.Close()
	chat, err := cache.ReadBound(info, path, Span{})
	if got := prompts(chat.GetMessages()); err != nil || got[len(got)-1] != len(sizes) || got[len(got)-2] != 6 {
		t.Fatalf("after the long record: %v, %v", got, err)
	}
	// The activity reads past it too.
	var act Activity
	if state, err := act.Read(info, path); err != nil || !state.Said.Equal(promptAt(len(sizes))) {
		t.Fatalf("activity: latest prompt at %v, %v", state.Said, err)
	}
}

// A log whose first record, the one saying whose conversation it is, is
// longer than a window is still found and verified as that conversation's.
func TestTranscriptIdentityInALongFirstRecord(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	root := filepath.Join(home, "claude")
	env := map[string]string{"HOME": home, "CLAUDE_CONFIG_DIR": root}
	path := filepath.Join(root, "projects", "-p", "c.jsonl")
	writeLog(t, path, userRecord(0, 3<<20)+userRecord(1, 100))
	info := &protocol.SessionInfo{Agent: "claude", Project: "/p", ConversationId: "c"}
	found, err := Locate(t.Context(), info, env)
	if err != nil || found != path {
		t.Fatalf("located %q, %v", found, err)
	}
	if err := Verify(info, path); err != nil {
		t.Fatal(err)
	}
	chat, err := ReadBound(info, path, Span{})
	if got := prompts(chat.GetMessages()); err != nil || !equalInts(got, []int{1}) || chat.GetStart() <= 0 {
		t.Fatalf("latest: %v from %d, %v", got, chat.GetStart(), err)
	}
	chat, err = ReadBound(info, path, Span{Before: chat.GetStart()})
	if got := prompts(chat.GetMessages()); err != nil || !equalInts(got, []int{0}) || chat.GetStart() != 0 {
		t.Fatalf("before: %v from %d, %v", got, chat.GetStart(), err)
	}
}

// A record of more messages than a window keeps is kept whole rather than
// left out, so the window is not blank and a read before it goes back.
func TestTranscriptRecordOfMoreMessagesThanAWindow(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "log.jsonl")
	writeLog(t, path, userRecord(0, 100)+callsRecord(1, 230)+userRecord(2, 100)+callsRecord(3, 201))
	latest, err := readWindow(path, claudeLogs(t), Span{})
	if got := prompts(latest.messages); err != nil || !equalInts(got, repeat(3, 201)) || !latest.truncated {
		t.Fatalf("latest: %v, truncated %v, %v", got, latest.truncated, err)
	}
	want := append(append(append([]int{0}, repeat(1, 230)...), 2), repeat(3, 201)...)
	if got := pageBack(t, path, 4); !equalInts(got, want) {
		t.Fatalf("paged back: %v", got)
	}
}

// FuzzTranscriptReadBound reads logs of records short and long, around
// and past a window's length, of more messages than a window keeps, with
// lines that are no records and a last record still being written: the latest window is blank only when the
// log holds no prompt, and paging back from it ends at the log's start,
// each page further back, every prompt read once and in order.
func FuzzTranscriptReadBound(f *testing.F) {
	f.Add([]byte{0, 0, 0})
	f.Add([]byte{4, 0, 3})
	f.Add([]byte{3, 0x13, 1, 4, 0xff})
	f.Add([]byte{2, 2, 5, 4, 0x80})
	f.Add([]byte{4, 4, 4, 4})
	f.Add([]byte{6, 0xfe, 0, 0x7e})
	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 6 {
			ops = ops[:6]
		}
		var body strings.Builder
		var want []int
		for i, op := range ops {
			n := int(op >> 3)
			switch op % 7 {
			case 0:
				body.WriteString(userRecord(i, 80+n))
			case 1:
				body.WriteString("not a record\n")
				continue
			case 2:
				body.WriteString(userRecord(i, 1<<20+n))
			case 3:
				body.WriteString(userRecord(i, maxRead-16+n))
			case 4:
				body.WriteString(userRecord(i, 2*maxRead+n*4099))
			case 5:
				body.WriteString("\n")
				continue
			case 6:
				body.WriteString(callsRecord(i, 150+n*4))
				want = append(want, repeat(i, 150+n*4)...)
				continue
			}
			want = append(want, i)
		}
		if len(ops) > 0 && ops[len(ops)-1]&0x80 != 0 {
			// A last record still being written, which counts for none.
			long := userRecord(len(ops), maxRead+int(ops[0]))
			body.WriteString(long[:len(long)-int(ops[len(ops)-1]&0x7f)-1])
		}
		path := filepath.Join(t.TempDir(), "log.jsonl")
		writeLog(t, path, body.String())
		latest, err := readWindow(path, claudeLogs(t), Span{})
		if err != nil {
			t.Fatal(err)
		}
		if len(want) > 0 && len(latest.messages) == 0 {
			t.Fatalf("latest window blank, with prompts %v in the log", want)
		}
		if got := pageBack(t, path, len(ops)+1); !equalInts(got, want) {
			t.Fatalf("paged back %v, want %v", got, want)
		}
	})
}

// The screenshot a call gave back shows on the call's own row.
func TestResultImagesJoinTheirCall(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "log.jsonl")
	log := `{"type":"assistant","uuid":"a1","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"mcp__mako__browser_screenshot","input":{}}]}}
{"type":"user","uuid":"u1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}}
`
	if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := readWindow(path, claudeLogs(t), Span{})
	if err != nil {
		t.Fatal(err)
	}
	if len(w.messages) != 1 || w.messages[0].GetPending() || len(w.messages[0].GetImages()) != 1 {
		t.Fatalf("read %v", w.messages)
	}
}

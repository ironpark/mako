package transcript

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestOMPRPCTreeChatAcrossNavigationAndAppend(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	const header = "{\"type\":\"session\",\"id\":\"tree\"}\n"
	const root = "{\"type\":\"message\",\"id\":\"a\",\"parentId\":null,\"message\":{\"role\":\"user\",\"content\":\"question\"}}\n"
	const past = "{\"type\":\"message\",\"id\":\"b\",\"parentId\":\"a\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"old answer\"}]}}\n"
	const active = "{\"type\":\"message\",\"id\":\"c\",\"parentId\":\"a\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"new answer\"}]}}\n"
	const offBranch = "{\"type\":\"message\",\"id\":\"d\",\"parentId\":\"b\",\"activeLeafId\":\"c\",\"message\":{\"role\":\"user\",\"content\":\"off branch\"}}\n"
	if err := os.WriteFile(path, []byte(header+root+past+active+offBranch), 0o600); err != nil {
		t.Fatal(err)
	}
	info := &protocol.SessionInfo{Agent: "omp", ConversationId: "tree"}
	var cache Cache
	read := func(span Span, want ...string) {
		t.Helper()
		chat, err := cache.ReadOMPTree(info, path, span)
		if err != nil {
			t.Fatal(err)
		}
		var texts []string
		for _, m := range chat.GetMessages() {
			texts = append(texts, m.GetText())
		}
		if !slices.Equal(texts, want) {
			t.Fatalf("messages: got %q, want %q", texts, want)
		}
	}
	read(Span{}, "question", "new answer")
	stamp, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	cache.SetOMPTreeLeaf("b", stamp)
	read(Span{}, "question", "old answer")
	read(Span{Before: int64(len(header + root))}, "question")
	cache.SetOMPTreeLeaf("", stamp)
	read(Span{})

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := f.WriteString("{\"type\":\"message\",\"id\":\"e\",\"parentId\":\"b\",\"message\":{\"role\":\"user\",\"content\":\"follow-up\"}}\n")
	if closeErr := f.Close(); writeErr != nil || closeErr != nil {
		t.Fatalf("append to journal: write=%v close=%v", writeErr, closeErr)
	}
	read(Span{}, "question", "old answer", "follow-up")
}

func TestReadAllOMPBranchActiveOnlyAndErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "branch.jsonl")
	lines := strings.Join([]string{
		`{"type":"session","id":"tree"}`,
		`{"type":"message","id":"a","parentId":null,"message":{"role":"user","content":"root prompt"}}`,
		`{"type":"message","id":"b","parentId":"a","message":{"role":"assistant","content":[{"type":"text","text":"old branch reply"},{"type":"toolCall","id":"tc-old","name":"bash","arguments":{"command":"echo old"}}]}}`,
		`{"type":"message","id":"b2","parentId":"b","message":{"role":"toolResult","toolCallId":"tc-old","content":[{"type":"text","text":"old-out"}]}}`,
		`{"type":"message","id":"c","parentId":"a","message":{"role":"assistant","content":[{"type":"text","text":"active reply"},{"type":"toolCall","id":"tc-act","name":"bash","arguments":{"command":"echo act"}}]}}`,
		`{"type":"message","id":"c2","parentId":"c","message":{"role":"toolResult","toolCallId":"tc-act","content":[{"type":"text","text":"act-out"}]}}`,
		`{"type":"message","id":"d","parentId":"b2","activeLeafId":"c2","message":{"role":"user","content":"abandoned follow-up"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	info := &protocol.SessionInfo{Agent: "omp", ConversationId: "tree"}

	// Default leaf uses journal's activeLeafId ("c2") and merges tool outputs on that branch only.
	msgs, trunc, err := ReadAllOMPBranch(info, path, "")
	if err != nil || trunc {
		t.Fatalf("ReadAllOMPBranch default: trunc=%v err=%v", trunc, err)
	}
	var gotTexts []string
	var toolResults []string
	for _, m := range msgs {
		if m.GetRole() == "tool" {
			toolResults = append(toolResults, m.GetId()+":"+m.GetResult())
		} else {
			gotTexts = append(gotTexts, m.GetRole()+":"+m.GetText())
		}
	}
	wantTexts := []string{"user:root prompt", "assistant:active reply"}
	if !slices.Equal(gotTexts, wantTexts) {
		t.Fatalf("default active texts = %q, want %q", gotTexts, wantTexts)
	}
	if !slices.Equal(toolResults, []string{"tc-act:act-out"}) {
		t.Fatalf("default active tools = %q, want [tc-act:act-out]", toolResults)
	}

	// Explicit leaf override selects the historical branch ("d") without active branch entries.
	msgs, trunc, err = ReadAllOMPBranch(info, path, "d")
	if err != nil || trunc {
		t.Fatalf("ReadAllOMPBranch(d): trunc=%v err=%v", trunc, err)
	}
	gotTexts = nil
	toolResults = nil
	for _, m := range msgs {
		if m.GetRole() == "tool" {
			toolResults = append(toolResults, m.GetId()+":"+m.GetResult())
		} else {
			gotTexts = append(gotTexts, m.GetRole()+":"+m.GetText())
		}
	}
	wantOld := []string{"user:root prompt", "assistant:old branch reply", "user:abandoned follow-up"}
	if !slices.Equal(gotTexts, wantOld) {
		t.Fatalf("explicit leaf d texts = %q, want %q", gotTexts, wantOld)
	}
	if !slices.Equal(toolResults, []string{"tc-old:old-out"}) {
		t.Fatalf("explicit leaf d tools = %q, want [tc-old:old-out]", toolResults)
	}

	// Missing explicit leaf fails closed.
	if _, _, err := ReadAllOMPBranch(info, path, "does-not-exist"); err == nil {
		t.Fatal("expected error for missing explicit leaf")
	}

	// Explicit null activeLeafId returns empty branch.
	nullLeafPath := filepath.Join(dir, "null-leaf.jsonl")
	nullLines := `{"type":"session","id":"tree"}` + "\n" +
		`{"type":"message","id":"a","parentId":null,"activeLeafId":null,"message":{"role":"user","content":"hidden"}}` + "\n"
	if err := os.WriteFile(nullLeafPath, []byte(nullLines), 0o600); err != nil {
		t.Fatal(err)
	}
	msgs, trunc, err = ReadAllOMPBranch(info, nullLeafPath, "")
	if err != nil || trunc || len(msgs) != 0 {
		t.Fatalf("null activeLeafId = %v, trunc=%v, err=%v; want empty", msgs, trunc, err)
	}

	// Cycle detection returns error.
	cyclePath := filepath.Join(dir, "cycle.jsonl")
	cycleLines := `{"type":"session","id":"tree"}` + "\n" +
		`{"type":"message","id":"a","parentId":"b","message":{"role":"user","content":"a"}}` + "\n" +
		`{"type":"message","id":"b","parentId":"a","message":{"role":"assistant","content":[{"type":"text","text":"b"}]}}` + "\n"
	if err := os.WriteFile(cyclePath, []byte(cycleLines), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadAllOMPBranch(info, cyclePath, ""); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected cycle error, got %v", err)
	}

	// An entry whose parent was lost starts the branch, said to be cut.
	missingParentPath := filepath.Join(dir, "missing-parent.jsonl")
	missingLines := `{"type":"session","id":"tree"}` + "\n" +
		`{"type":"message","id":"a","parentId":"ghost","message":{"role":"user","content":"a"}}` + "\n"
	if err := os.WriteFile(missingParentPath, []byte(missingLines), 0o600); err != nil {
		t.Fatal(err)
	}
	msgs, trunc, err = ReadAllOMPBranch(info, missingParentPath, "")
	if err != nil || !trunc || len(msgs) != 1 || msgs[0].GetText() != "a" {
		t.Fatalf("missing parent = %v, trunc=%v, err=%v; want the entry alone, truncated", msgs, trunc, err)
	}
}

func TestReadAllOMPBranchHandoffLimitsPreserveFirstTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "large.jsonl")
	var sb strings.Builder
	sb.WriteString(`{"type":"session","id":"tree"}` + "\n")
	parent := ""
	writeEntry := func(id, parentID, role, text string) {
		var content any = text
		if role == "assistant" {
			content = []map[string]string{{"type": "text", "text": text}}
		}
		var parentVal any
		if parentID != "" {
			parentVal = parentID
		}
		b, err := json.Marshal(map[string]any{
			"type":     "message",
			"id":       id,
			"parentId": parentVal,
			"message": map[string]any{
				"role":    role,
				"content": content,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		sb.Write(b)
		sb.WriteByte('\n')
	}
	// Build 12 turns on the active branch plus an off-branch detour from turn 1.
	for i := 1; i <= 12; i++ {
		uid := fmt.Sprintf("u%d", i)
		aid := fmt.Sprintf("a%d", i)
		writeEntry(uid, parent, "user", fmt.Sprintf("Turn %d user prompt", i))
		writeEntry(aid, uid, "assistant", fmt.Sprintf("Turn %d assistant reply %s", i, strings.Repeat("x", 80)))
		if i == 1 {
			// Off-branch child of u1 that must never appear in handoff output.
			writeEntry("off1", uid, "assistant", "OFF_BRANCH_SHOULD_NOT_LEAK")
			writeEntry("off2", "off1", "user", "OFF_BRANCH_USER_SHOULD_NOT_LEAK")
		}
		parent = aid
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	info := &protocol.SessionInfo{Agent: "omp", ConversationId: "tree"}

	// 1. Byte cap triggers head+tail slicing while preserving Turn 1 and latest turns.
	msgs, trunc, err := readAllOMPBranchWithLimits(info, path, "a12", 900, 400, 4000)
	if err != nil {
		t.Fatalf("byte-capped ReadAllOMPBranch: %v", err)
	}
	if !trunc {
		t.Fatal("expected truncated=true when branch exceeds maxBytes")
	}
	if len(msgs) < 3 || msgs[0].GetRole() != "user" || msgs[0].GetText() != "Turn 1 user prompt" {
		t.Fatalf("Turn 1 was not preserved at head: %+v", msgs)
	}
	last := msgs[len(msgs)-1]
	if !strings.HasPrefix(last.GetText(), "Turn 12 assistant reply") {
		t.Fatalf("latest turn was not preserved at tail: %+v", last)
	}
	for _, m := range msgs {
		if strings.Contains(m.GetText(), "OFF_BRANCH") {
			t.Fatalf("off-branch entry leaked: %+v", m)
		}
	}

	// 2. Message cap trims middle while preserving Turn 1 and latest turns.
	msgs, trunc, err = readAllOMPBranchWithLimits(info, path, "a12", maxHandoffLogRead, maxHandoffHeadRead, 6)
	if err != nil {
		t.Fatalf("message-capped ReadAllOMPBranch: %v", err)
	}
	if !trunc {
		t.Fatal("expected truncated=true when branch exceeds maxMessages")
	}
	if len(msgs) > 6 {
		t.Fatalf("len(msgs) = %d, want <= 6", len(msgs))
	}
	if msgs[0].GetRole() != "user" || msgs[0].GetText() != "Turn 1 user prompt" {
		t.Fatalf("Turn 1 was not preserved under maxMessages cap: %+v", msgs)
	}
	if !strings.HasPrefix(msgs[len(msgs)-1].GetText(), "Turn 12 assistant reply") {
		t.Fatalf("latest turn was not preserved under maxMessages cap: %+v", msgs[len(msgs)-1])
	}
}

func FuzzOMPTree(f *testing.F) {
	// Seed 1: Linear chain.
	f.Add([]byte(
		`{"type":"message","id":"a","parentId":null,"message":{"role":"user","content":"first"}}`+"\n"+
			`{"type":"message","id":"b","parentId":"a","message":{"role":"assistant","content":[{"type":"text","text":"reply"}]}}`+"\n"+
			`{"type":"message","id":"c","parentId":"b","message":{"role":"user","content":"second"}}`+"\n",
	), "")
	f.Add([]byte(
		`{"type":"message","id":"a","parentId":null,"message":{"role":"user","content":"first"}}`+"\n"+
			`{"type":"message","id":"b","parentId":"a","message":{"role":"assistant","content":[{"type":"text","text":"reply"}]}}`+"\n",
	), "a")

	// Seed 2: Branching tree with activeLeafId and off-branch entries.
	f.Add([]byte(
		`{"type":"message","id":"a","parentId":null,"message":{"role":"user","content":"q"}}`+"\n"+
			`{"type":"message","id":"b","parentId":"a","message":{"role":"assistant","content":[{"type":"text","text":"old"}]}}`+"\n"+
			`{"type":"message","id":"c","parentId":"a","message":{"role":"assistant","content":[{"type":"text","text":"new"}]}}`+"\n"+
			`{"type":"message","id":"d","parentId":"b","activeLeafId":"c","message":{"role":"user","content":"off"}}`+"\n",
	), "")
	f.Add([]byte(
		`{"type":"message","id":"a","parentId":null,"message":{"role":"user","content":"q"}}`+"\n"+
			`{"type":"message","id":"b","parentId":"a","activeLeafId":null,"message":{"role":"assistant","content":[{"type":"text","text":"old"}]}}`+"\n",
	), "b")

	// Seed 3: Cyclic parent pointers (self-cycle, 2-cycle, 3-cycle with tail).
	f.Add([]byte(
		`{"type":"message","id":"a","parentId":"a","message":{"role":"user","content":"self"}}`+"\n",
	), "a")
	f.Add([]byte(
		`{"type":"message","id":"a","parentId":"b","message":{"role":"user","content":"a"}}`+"\n"+
			`{"type":"message","id":"b","parentId":"a","message":{"role":"assistant","content":[{"type":"text","text":"b"}]}}`+"\n",
	), "")
	f.Add([]byte(
		`{"type":"message","id":"a","parentId":"b","message":{"role":"user","content":"a"}}`+"\n"+
			`{"type":"message","id":"b","parentId":"c","message":{"role":"user","content":"b"}}`+"\n"+
			`{"type":"message","id":"c","parentId":"a","message":{"role":"user","content":"c"}}`+"\n"+
			`{"type":"message","id":"d","parentId":"c","message":{"role":"user","content":"d"}}`+"\n",
	), "d")

	// Seed 4: Missing parent IDs.
	f.Add([]byte(
		`{"type":"message","id":"a","parentId":"missing-parent","message":{"role":"user","content":"orphan"}}`+"\n",
	), "")
	f.Add([]byte(
		`{"type":"message","id":"a","parentId":null,"message":{"role":"user","content":"root"}}`+"\n"+
			`{"type":"message","id":"b","parentId":"ghost","message":{"role":"assistant","content":[{"type":"text","text":"broken"}]}}`+"\n"+
			`{"type":"message","id":"c","parentId":"b","message":{"role":"user","content":"child"}}`+"\n",
	), "c")

	// Seed 5: Duplicate entry IDs (overwrite and cycle-inducing overwrite).
	f.Add([]byte(
		`{"type":"message","id":"a","parentId":null,"message":{"role":"user","content":"v1"}}`+"\n"+
			`{"type":"message","id":"b","parentId":"a","message":{"role":"assistant","content":[{"type":"text","text":"reply"}]}}`+"\n"+
			`{"type":"message","id":"a","parentId":null,"message":{"role":"user","content":"v2"}}`+"\n",
	), "b")
	f.Add([]byte(
		`{"type":"message","id":"a","parentId":null,"message":{"role":"user","content":"v1"}}`+"\n"+
			`{"type":"message","id":"b","parentId":"a","message":{"role":"assistant","content":[{"type":"text","text":"reply"}]}}`+"\n"+
			`{"type":"message","id":"a","parentId":"b","message":{"role":"user","content":"cycle-v2"}}`+"\n",
	), "a")

	// Seed 6: Edge cases (empty, malformed JSON, non-string activeLeafId, tool calls).
	f.Add([]byte{}, "")
	f.Add([]byte("not json\n"), "")
	f.Add([]byte(`{"type":"message","id":"a","parentId":null,"activeLeafId":123}`+"\n"), "")
	f.Add([]byte(
		`{"type":"message","id":"a","parentId":null,"message":{"role":"assistant","content":[{"type":"toolCall","id":"t1","name":"bash","arguments":{"command":"ls"}}]}}`+"\n"+
			`{"type":"message","id":"b","parentId":"a","message":{"role":"toolResult","toolCallId":"t1","content":[{"type":"text","text":"ok"}]}}`+"\n",
	), "")

	const header = "{\"type\":\"session\",\"id\":\"tree\"}\n"
	info := &protocol.SessionInfo{Agent: "omp", ConversationId: "tree"}

	f.Fuzz(func(t *testing.T, data []byte, leaf string) {
		if len(data) > 256<<10 {
			return
		}
		dir := t.TempDir()
		rawPath := filepath.Join(dir, "raw.jsonl")
		if err := os.WriteFile(rawPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
		// Exercise raw bytes (including malformed headers) without panicking.
		var rawCache Cache
		_, _ = rawCache.ReadOMPTree(info, rawPath, Span{})
		_, _, _ = ReadAllOMPBranch(info, rawPath, leaf)

		// Exercise with a valid OMP session header so every mutation reaches tree
		// scanning, branch collection, and handoff slicing.
		treePath := filepath.Join(dir, "tree.jsonl")
		content := make([]byte, 0, len(header)+len(data))
		content = append(content, header...)
		content = append(content, data...)
		if err := os.WriteFile(treePath, content, 0o600); err != nil {
			t.Fatal(err)
		}
		stat, err := os.Stat(treePath)
		if err != nil {
			t.Fatal(err)
		}

		// Verify direct journal scan & branch collection invariants.
		file, err := os.Open(treePath)
		if err != nil {
			t.Fatal(err)
		}
		j := &ompJournal{path: treePath, entries: make(map[string]ompRecord)}
		scanErr := j.scan(file, stat)
		_ = file.Close()
		if scanErr == nil {
			if j.end > stat.Size() {
				t.Fatalf("journal end %d exceeds file size %d", j.end, stat.Size())
			}
			for _, target := range []string{j.activeLeaf(), leaf} {
				branch, _, err := j.collectBranch(target)
				if err == nil {
					if len(branch) > len(j.entries) {
						t.Fatalf("branch length %d exceeds entries %d", len(branch), len(j.entries))
					}
					for _, rec := range branch {
						if !rec.visible || rec.start < 0 || rec.size < 0 || rec.start+rec.size > j.end {
							t.Fatalf("invalid branch record %+v (end=%d)", rec, j.end)
						}
					}
				}
			}
		}

		var cache Cache
		_, _ = cache.ReadOMPTree(info, treePath, Span{})
		cache.SetOMPTreeLeaf(leaf, stat)
		_, _ = cache.ReadOMPTree(info, treePath, Span{})

		const maxAllowedText = maxText + len("\n…")
		checkMessages := func(msgs []*protocol.ChatMessage, limit int) {
			if len(msgs) > limit {
				t.Fatalf("len(msgs) = %d, exceeds limit %d", len(msgs), limit)
			}
			for _, m := range msgs {
				if m == nil {
					t.Fatal("nil ChatMessage returned")
				}
				if len(m.GetText()) > maxAllowedText {
					t.Fatalf("message text len %d exceeds cap %d", len(m.GetText()), maxAllowedText)
				}
				if len(m.GetResult()) > maxAllowedText {
					t.Fatalf("message result len %d exceeds cap %d", len(m.GetResult()), maxAllowedText)
				}
			}
		}

		msgs1, _, err1 := ReadAllOMPBranch(info, treePath, "")
		if err1 == nil {
			checkMessages(msgs1, maxHandoffMessages)
			msgs2, _, err2 := ReadAllOMPBranch(info, treePath, "")
			if err2 != nil || len(msgs1) != len(msgs2) {
				t.Fatalf("non-deterministic ReadAllOMPBranch: err1=%v err2=%v len1=%d len2=%d", err1, err2, len(msgs1), len(msgs2))
			}
		}

		if msgs, _, err := ReadAllOMPBranch(info, treePath, leaf); err == nil {
			checkMessages(msgs, maxHandoffMessages)
		}
		if msgs, _, err := readAllOMPBranchWithLimits(info, treePath, leaf, 512, 128, 8); err == nil {
			checkMessages(msgs, 8)
		}
	})
}

package transcript

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestOMPRPCTreeChatAcrossNavigationAndAppend(t *testing.T) {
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

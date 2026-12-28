package transcript

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// ompEntry is an OMP journal's line of message id, of size bytes of text,
// under parent, "" for the root.
func ompEntry(id, parent, role string, size int) string {
	up := "null"
	if parent != "" {
		up = fmt.Sprintf("%q", parent)
	}
	content := fmt.Sprintf("%q", id+":"+strings.Repeat("x", size))
	if role == "assistant" {
		content = fmt.Sprintf(`[{"type":"text","text":%s}]`, content)
	}
	return fmt.Sprintf(`{"type":"message","id":%q,"parentId":%s,"message":{"role":%q,"content":%s}}`+"\n", id, up, role, content)
}

// ids is which of ompEntry's messages are there.
func ids(messages []*protocol.ChatMessage) []string {
	var out []string
	for _, m := range messages {
		id, _, _ := strings.Cut(m.GetText(), ":")
		out = append(out, id)
	}
	return out
}

// A line that cannot be read, as one OMP was writing when it stopped, is
// passed over: what the active branch still reaches is shown.
func TestOMPTreePassesOverATornLine(t *testing.T) {
	t.Parallel()
	const header = `{"type":"session","id":"tree"}` + "\n"
	info := &protocol.SessionInfo{Agent: "omp", ConversationId: "tree"}
	a, b, c, d := ompEntry("a", "", "user", 5), ompEntry("b", "a", "assistant", 5), ompEntry("c", "b", "user", 5), ompEntry("d", "c", "assistant", 5)
	for _, tc := range []struct {
		name, log string
		want      []string
		truncated bool
	}{
		{"whole", header + a + b + c + d, []string{"a", "b", "c", "d"}, false},
		{"torn beside the branch", header + a + b + `{"type":"mess` + "\n" + c + d, []string{"a", "b", "c", "d"}, false},
		{"of another shape", header + a + b + `{"type":"message","id":7,"parentId":"b"}` + "\n" + `{"type":"message","id":"e","parentId":"b","activeLeafId":7}` + "\n" + c + d, []string{"a", "b", "c", "d"}, false},
		{"torn in the branch", header + a + b[:20] + "\n" + c + d, []string{"c", "d"}, true},
		{"run into the next", header + a + b + c[:20] + c + d, []string{"d"}, true},
		{"torn at the end", header + a + b + c[:20], []string{"a", "b"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "tree.jsonl")
			if err := os.WriteFile(path, []byte(tc.log), 0o600); err != nil {
				t.Fatal(err)
			}
			var cache Cache
			chat, err := cache.ReadOMPTree(info, path, Span{})
			if err != nil || !slices.Equal(ids(chat.GetMessages()), tc.want) || chat.GetTruncated() != tc.truncated || chat.GetStart() != 0 {
				t.Fatalf("chat %q, truncated %v, start %d, %v", ids(chat.GetMessages()), chat.GetTruncated(), chat.GetStart(), err)
			}
			msgs, truncated, err := ReadAllOMPBranch(info, path, "")
			if err != nil || !slices.Equal(ids(msgs), tc.want) || truncated != tc.truncated {
				t.Fatalf("handoff %q, truncated %v, %v", ids(msgs), truncated, err)
			}
			seg, err := ReadFullOMPBranchSequential(t.Context(), info, path, "", nil)
			if err != nil || !slices.Equal(ids(seg.Messages), tc.want) || seg.Truncated != tc.truncated {
				t.Fatalf("branch %q, truncated %v, %v", ids(seg.Messages), seg.Truncated, err)
			}
		})
	}
}

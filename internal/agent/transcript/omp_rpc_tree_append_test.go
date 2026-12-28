package transcript

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A chat read on as its journal grows, its leaf moves and its branches
// part is the one a first read finds.
func TestOMPTreeReadOnIsAFirstRead(t *testing.T) {
	t.Parallel()
	info := &protocol.SessionInfo{Agent: "omp", ConversationId: "tree"}
	for seed := range uint64(4) {
		rnd := rand.New(rand.NewPCG(seed, 0))
		path := filepath.Join(t.TempDir(), "tree.jsonl")
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(`{"type":"session","id":"tree"}` + "\n")
		var cache Cache
		leaf := ""
		var entries, calls []string
		var given *protocol.Chat // a chat read before, and as it then was
		var was *protocol.Chat
		for step := range 300 {
			if len(entries) > 0 && rnd.IntN(25) == 0 {
				leaf = entries[rnd.IntN(len(entries))]
			}
			id := fmt.Sprintf("m%d", step)
			line := ompEntry(id, leaf, []string{"user", "assistant"}[rnd.IntN(2)], rnd.IntN(6000))
			switch rnd.IntN(8) {
			case 0:
				calls = append(calls, "t"+id)
				line = fmt.Sprintf(`{"type":"message","id":%q,"parentId":%q,"message":{"role":"assistant","content":[{"type":"toolCall","id":"t%s","name":"bash","arguments":{"command":"ls"}}]}}`+"\n", id, leaf, id)
			case 1, 2:
				if len(calls) > 0 {
					line = fmt.Sprintf(`{"type":"message","id":%q,"parentId":%q,"message":{"role":"toolResult","toolCallId":%q,"content":[{"type":"text","text":"out%d"}]}}`+"\n", id, leaf, calls[len(calls)-1], step)
				}
			case 3:
				line = fmt.Sprintf(`{"type":"model_change","id":%q,"parentId":%q}`+"\n", id, leaf)
			case 4: // written again, as another message under the same ID
				if rnd.IntN(8) == 0 && leaf != "" {
					id = leaf
					line = ompEntry(id, "", "user", 10)
				}
			}
			_, _ = f.WriteString(line)
			entries, leaf = append(entries, id), id
			if rnd.IntN(3) == 0 {
				continue
			}
			stat, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			first := new(Cache)
			if rnd.IntN(20) == 0 { // moved without a word in the journal
				leaf = entries[rnd.IntN(len(entries))]
				cache.SetOMPTreeLeaf(leaf, stat)
				first.SetOMPTreeLeaf(leaf, stat)
			}
			got, err := cache.ReadOMPTree(info, path, Span{})
			if err != nil {
				t.Fatal(err)
			}
			want, err := first.ReadOMPTree(info, path, Span{})
			if err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(got, want) {
				t.Fatalf("seed %d, step %d: read on %q from %d\nat first %q from %d", seed, step, ids(got.GetMessages()), got.GetStart(), ids(want.GetMessages()), want.GetStart())
			}
			if given != nil && !proto.Equal(given, was) {
				t.Fatalf("seed %d, step %d: a chat given out has changed", seed, step)
			}
			given, was = got, proto.CloneOf(got)
		}
		_ = f.Close()
	}
}

// What a branch already showed is not read again as it grows, but is once
// another branch is taken.
func TestOMPTreeReadsOnlyWhatIsNew(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "tree.jsonl")
	info := &protocol.SessionInfo{Agent: "omp", ConversationId: "tree"}
	log := `{"type":"session","id":"tree"}` + "\n"
	var cache Cache
	read := func(line string) *protocol.Chat {
		t.Helper()
		log += line
		if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
			t.Fatal(err)
		}
		chat, err := cache.ReadOMPTree(info, path, Span{})
		if err != nil {
			t.Fatal(err)
		}
		return chat
	}
	one := read(ompEntry("a", "", "user", 5))
	two := read(ompEntry("b", "a", "assistant", 5))
	if len(two.GetMessages()) != 2 || two.GetMessages()[0] != one.GetMessages()[0] {
		t.Fatalf("read again: %q", ids(two.GetMessages()))
	}
	if other := read(ompEntry("c", "a", "assistant", 5)); !slices.Equal(ids(other.GetMessages()), []string{"a", "c"}) {
		t.Fatalf("another branch: %q", ids(other.GetMessages()))
	}
}

// BenchmarkOMPTreeAppend reads a chat again after its journal grew by one
// entry.
func BenchmarkOMPTreeAppend(b *testing.B) {
	info := &protocol.SessionInfo{Agent: "omp", ConversationId: "tree"}
	for _, kib := range []int{128, 512, 1900} {
		b.Run(fmt.Sprintf("%dKiB", kib), func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "tree.jsonl")
			f, err := os.Create(path)
			if err != nil {
				b.Fatal(err)
			}
			defer f.Close()
			_, _ = f.WriteString(`{"type":"session","id":"tree"}` + "\n")
			n, last := 0, ""
			grow := func() {
				n++
				id := fmt.Sprintf("m%d", n)
				_, _ = f.WriteString(ompEntry(id, last, []string{"user", "assistant"}[n%2], 1000))
				last = id
			}
			for n*1100 < kib<<10 {
				grow()
			}
			var cache Cache
			b.ReportAllocs()
			for b.Loop() {
				grow()
				if _, err := cache.ReadOMPTree(info, path, Span{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

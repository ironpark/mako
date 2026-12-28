package gitops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// sent is m as the other end of a connection has it.
func sent[T proto.Message](t *testing.T, m T, err error) T {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatalf("not to be sent: %v", err)
	}
	got := m.ProtoReflect().New().Interface().(T)
	if err := proto.Unmarshal(b, got); err != nil {
		t.Fatal(err)
	}
	return got
}

// A source file in an older encoding shows its changes, and a hunk of them is
// discarded to the bytes HEAD has.
func TestDiffOfTextThatIsNotUTF8(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	old := "int a;\n// \xc7\xd1\xb1\xdb\nint b;\n" // CP949
	write(t, root, "k.c", old)
	git("add", ".")
	git("commit", "-qm", "first")
	write(t, root, "k.c", "int a;\n// \xb1\xdb\nint c;\n")
	d, err := Diff(root, "k.c", "")
	d = sent(t, d, err)
	if d.GetBinary() || len(d.GetLines()) < 5 || d.GetLines()[1].GetText() != "int a;" {
		t.Fatalf("diff %v", d)
	}
	r := &protocol.GitRun{Root: root, Op: protocol.GitOpDiscard, Paths: []string{"k.c"}, Hunk: d.GetLines()[1:]}
	if _, err := Run(t.Context(), sent(t, r, nil)); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "k.c")); string(got) != old {
		t.Fatalf("after discard: %q", got)
	}
}

// A file whose name is not UTF-8 is among the changes with the rest, and what
// is asked of the path it is listed under is done to it. The file is made in
// the index alone, for a disk that takes no such name.
func TestPathThatIsNotUTF8(t *testing.T) {
	t.Parallel()
	const name = "dir/\xc7\xd1\xb1\xdb.txt"
	root, git := cliRepo(t)
	git("commit", "-q", "--allow-empty", "-m", "first")
	git("branch", "base")
	write(t, root, "ok.txt", "one\n")
	blob := strings.TrimSpace(git("hash-object", "-w", "ok.txt"))
	git("add", "ok.txt")
	git("update-index", "--add", "--cacheinfo", "100644,"+blob+","+name)
	git("commit", "-qm", "second")

	log, err := Log(t.Context(), root, 1, "")
	hash := sent(t, log, err).GetCommits()[0].GetHash()
	info, err := Show(t.Context(), root, hash)
	files := sent(t, info, err).GetFiles()
	if len(files) != 2 || gitref.DiskPath(files[0].GetPath()) != name || files[0].GetAdded() != 1 {
		t.Fatalf("the commit's files: %v", files)
	}
	listed := files[0].GetPath()
	d, err := CommitDiff(t.Context(), root, hash, gitref.DiskPath(listed), "")
	if d = sent(t, d, err); d.GetPath() != listed || len(d.GetLines()) != 2 {
		t.Fatalf("its diff: %v", d)
	}

	// Gone from the disk, where it never was.
	st, err := Status(t.Context(), root)
	if st = sent(t, st, err); len(st.GetFiles()) != 1 || st.GetFiles()[0].GetPath() != listed || st.GetFiles()[0].GetStatus() != protocol.GitDeleted {
		t.Fatalf("status %v", st.GetFiles())
	}
	base, err := BaseStatus(t.Context(), root, "base")
	sent(t, base, err)
	r := &protocol.GitRun{Root: root, Op: protocol.GitOpCommit, Message: "gone", Paths: []string{listed}}
	res, err := Run(t.Context(), sent(t, r, nil))
	sent(t, &protocol.GitResult{Output: res}, err)
	if left := git("ls-tree", "-r", "--name-only", "HEAD"); left != "ok.txt\n" {
		t.Fatalf("after committing it: %q", left)
	}
}

// A commit in an encoding it does not name, as other programs than git write
// one, is in the history with the rest.
func TestHistoryWithACommitThatIsNotUTF8(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	git("commit", "-q", "--allow-empty", "-m", "first")
	raw := filepath.Join(t.TempDir(), "commit")
	text := git("cat-file", "commit", "HEAD")
	if err := os.WriteFile(raw, []byte(strings.Replace(text, "first\n", "caf\xe9\n\nd\xe9j\xe0 vu\n", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	git("update-ref", "HEAD", strings.TrimSpace(git("hash-object", "-t", "commit", "-w", raw)))
	h, err := Log(t.Context(), root, 10, "")
	h = sent(t, h, err)
	if len(h.GetCommits()) != 1 || h.GetCommits()[0].GetSubject() != "caf\uFFFD" {
		t.Fatalf("log %v", h)
	}
	info, err := Show(t.Context(), root, h.GetCommits()[0].GetHash())
	if info = sent(t, info, err); !strings.HasPrefix(info.GetBody(), "d\uFFFDj\uFFFD") {
		t.Fatalf("body %q", info.GetBody())
	}
}

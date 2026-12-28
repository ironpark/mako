package gitops

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func write(t *testing.T, root, name, body string) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// repo makes a repository with one commit of files.
func repo(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	r, err := git.PlainInit(root, false)
	if err != nil {
		t.Fatal(err)
	}
	wt, _ := r.Worktree()
	for name, body := range files {
		write(t, root, name, body)
		if _, err := wt.Add(name); err != nil {
			t.Fatal(err)
		}
	}
	sig := &object.Signature{Name: "t", Email: "t@t", When: time.Now()}
	if _, err := wt.Commit("init", &git.CommitOptions{Author: sig}); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestStatusCountsEachChange(t *testing.T) {
	t.Parallel()
	root := repo(t, map[string]string{
		"main.go":       "package main\n\nfunc main() {}\n",
		"gone.txt":      "a\nb\n",
		"internal/x.go": "one\ntwo\nthree\n",
	})
	write(t, root, "main.go", "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println() }\n")
	write(t, root, "internal/new.go", "a\nb\nc")
	write(t, root, "bin.dat", "\x00\x01")
	if err := os.Remove(filepath.Join(root, "gone.txt")); err != nil {
		t.Fatal(err)
	}

	got, err := Status(t.Context(), filepath.Join(root, "internal")) // from inside the tree
	if err != nil {
		t.Fatal(err)
	}
	if got.GetNotRepo() || got.GetBranch() != "master" {
		t.Fatalf("root %q branch %q not repo %v", got.GetRoot(), got.GetBranch(), got.GetNotRepo())
	}
	want := map[string]*protocol.GitFile{
		"bin.dat":         {Path: "bin.dat", Status: protocol.GitAdded, Binary: true},
		"gone.txt":        {Path: "gone.txt", Status: protocol.GitDeleted, Removed: 2},
		"internal/new.go": {Path: "internal/new.go", Status: protocol.GitAdded, Added: 3},
		"main.go":         {Path: "main.go", Status: protocol.GitModified, Added: 3, Removed: 1},
	}
	if len(got.GetFiles()) != len(want) {
		t.Fatalf("files %+v", got.GetFiles())
	}
	for _, f := range got.GetFiles() {
		if !proto.Equal(f, want[f.GetPath()]) {
			t.Errorf("%s: %+v, want %+v", f.GetPath(), f, want[f.GetPath()])
		}
	}

	if out, err := Status(t.Context(), t.TempDir()); err != nil || !out.GetNotRepo() {
		t.Fatalf("outside a repository: %+v, %v", out, err)
	}
}

func TestDiffWritesHunks(t *testing.T) {
	t.Parallel()
	var lines []string
	for i := 1; i <= 20; i++ {
		lines = append(lines, "line"+string(rune('a'+i-1)))
	}
	old := strings.Join(lines, "\n") + "\n"
	root := repo(t, map[string]string{"f.txt": old})
	lines[1] = "changed b"                                                     // near the top
	lines = append(lines[:15], append([]string{"inserted"}, lines[15:]...)...) // far below
	write(t, root, "f.txt", strings.Join(lines, "\n")+"\n")

	d, err := Diff(root, "f.txt", "")
	if err != nil {
		t.Fatal(err)
	}
	var headers []string
	for _, l := range d.GetLines() {
		if l.GetOp() == "@" {
			headers = append(headers, l.GetText())
		}
	}
	if strings.Join(headers, " | ") != "@@ -1,5 +1,5 @@ | @@ -13,6 +13,7 @@" {
		t.Fatalf("hunks %q", headers)
	}
	if d.GetLines()[1].GetOp() != " " || d.GetLines()[1].GetOld() != 1 || d.GetLines()[1].GetNew() != 1 {
		t.Fatalf("first line %+v", d.GetLines()[1])
	}
	if _, err := Diff(root, "../outside", ""); err == nil {
		t.Fatal("a path out of the tree was diffed")
	}
}

func TestParsePorcelain(t *testing.T) {
	t.Parallel()
	out := strings.Join([]string{
		"1 .M N... 100644 100644 100644 422c 422c a file",
		"1 D. N... 100644 000000 000000 587b 0000 b",
		"2 R. N... 100644 100644 100644 4286 4286 R100 c2", "c",
		"1 A. N... 000000 100644 100644 0000 b478 staged",
		"u UU N... 100644 100644 100644 100644 1 2 3 both",
		"? b",
		"? new/n",
		"",
	}, "\x00")
	got, _, _ := parsePorcelain([]byte(out))
	want := map[string]git.FileStatus{
		"a file": {Staging: git.Unmodified, Worktree: git.Modified},
		"b":      {Staging: git.Deleted, Worktree: git.Untracked}, // unstaged, kept on disk
		"c2":     {Staging: git.Renamed, Worktree: git.Unmodified, Extra: "c"},
		"staged": {Staging: git.Added, Worktree: git.Unmodified},
		"both":   {Staging: git.UpdatedButUnmerged, Worktree: git.UpdatedButUnmerged},
		"new/n":  {Staging: git.Unmodified, Worktree: git.Untracked},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d entries: %v", len(got), got)
	}
	for p, w := range want {
		if g := got[p]; g == nil || *g != w {
			t.Errorf("%s: %+v, want %+v", p, g, w)
		}
	}
}

// git's status and go-git's read a tree as the same changes, but for the
// ignored folders git does not walk.
func TestStatusMatchesGoGit(t *testing.T) {
	t.Parallel()
	root := repo(t, map[string]string{"a.go": "a\n", "b.go": "b\n", ".gitignore": "node_modules/\n"})
	write(t, root, "a.go", "a\nb\n")
	write(t, root, "src/new.go", "n\n")
	write(t, root, "node_modules/x/y.js", "y\n")
	if err := os.Remove(filepath.Join(root, "b.go")); err != nil {
		t.Fatal(err)
	}
	r, _ := git.PlainOpen(root)
	wt, _ := r.Worktree()
	fromGit, _, _, err := status(t.Context(), wt, root)
	if err != nil {
		t.Fatal(err)
	}
	fromGoGit, err := wt.Status()
	if err != nil {
		t.Fatal(err)
	}
	changes := func(st git.Status) map[string]*protocol.GitFile {
		out := map[string]*protocol.GitFile{}
		for p, fs := range st {
			if f, ok := change(p, fs); ok {
				out[p] = f
			}
		}
		return out
	}
	a, b := changes(fromGit), changes(fromGoGit)
	if len(a) != 3 || len(a) != len(b) {
		t.Fatalf("git %v, go-git %v", a, b)
	}
	for p, f := range a {
		if !proto.Equal(b[p], f) {
			t.Errorf("%s: git %+v, go-git %+v", p, f, b[p])
		}
	}
}

// A poll counts again a file changed since the last, and keeps the count
// of one that did not change.
func TestStatusCountsAFileAgainOnlyWhenItChanged(t *testing.T) {
	t.Parallel()
	root := repo(t, map[string]string{"a.txt": "one\n"})
	counted := func() (int64, int64) {
		t.Helper()
		st, err := Status(t.Context(), root)
		if err != nil || len(st.GetFiles()) != 1 {
			t.Fatalf("status %+v, %v", st, err)
		}
		f := st.GetFiles()[0]
		return f.GetAdded(), f.GetRemoved()
	}
	write(t, root, "a.txt", "one\ntwo\n")
	if a, r := counted(); a != 1 || r != 0 {
		t.Fatalf("+%d -%d, want +1 -0", a, r)
	}
	if a, r := counted(); a != 1 || r != 0 {
		t.Fatalf("again: +%d -%d, want +1 -0", a, r)
	}
	// The same size, another time: counted again.
	write(t, root, "a.txt", "uno\ntwo\n")
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(root, "a.txt"), future, future); err != nil {
		t.Fatal(err)
	}
	if a, r := counted(); a != 2 || r != 1 {
		t.Fatalf("changed: +%d -%d, want +2 -1", a, r)
	}
}

// However many files changed, a poll reads again only those that changed
// since the last, whichever list of the changes it is of, and one list does
// not cost another its counts. Files are told apart by size and time, so one
// rewritten with both kept shows its old count for as long as it is not read.
func TestStatusKeepsTheCountsOfEveryFile(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	git("commit", "-q", "--allow-empty", "-m", "first")
	git("branch", "base")
	const files = 4200
	at := time.Now().Add(-time.Hour)
	fill := func(body string) {
		for i := range files {
			name := filepath.Join(root, "new", strconv.Itoa(i%40), strconv.Itoa(i)+".txt")
			if i < 40 {
				if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(name, at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	lists := map[string]func() (*protocol.GitChanges, error){
		"uncommitted": func() (*protocol.GitChanges, error) { return Status(t.Context(), root) },
		"branch":      func() (*protocol.GitChanges, error) { return BaseStatus(t.Context(), root, "base") },
	}
	check := func(lines int64) {
		t.Helper()
		for name, read := range lists {
			st, err := read()
			if err != nil || len(st.GetFiles()) != files {
				t.Fatalf("%s: %d files, %v", name, len(st.GetFiles()), err)
			}
			again := 0
			for _, f := range st.GetFiles() {
				if f.GetAdded() != lines {
					again++
				}
			}
			if again > 0 {
				t.Errorf("%s: %d files do not count %d lines", name, again, lines)
			}
		}
	}
	fill("a\nb\n")
	check(2)
	fill("abc\n")
	check(2)
	at = at.Add(time.Minute)
	fill("abc\n")
	check(1)
}

// The counts kept are of the lists read last, and of the files they last had.
func TestCountCacheKeepsWhatWasReadLast(t *testing.T) {
	t.Parallel()
	var c countCache
	key := func(p string) countKey { return countKey{path: p, cur: true} }
	for i := range mostCounted + 1 {
		r := c.recall(strconv.Itoa(i), 1)
		r.put(key("a"), counted{added: i})
		c.keep(strconv.Itoa(i), r)
		again := c.recall("0", 1)
		again.get(key("a"))
		c.keep("0", again)
	}
	if _, ok := c.recall("1", 0).get(key("a")); ok || len(c.lists) != mostCounted {
		t.Errorf("%d lists, the oldest among them: %v", len(c.lists), ok)
	}
	if v, ok := c.recall("0", 0).get(key("a")); !ok || v.added != 0 {
		t.Errorf("the list read again and again is gone: %v %v", v, ok)
	}
	r := c.recall("0", 0)
	r.put(key("b"), counted{})
	c.keep("0", r)
	if _, ok := c.recall("0", 0).get(key("a")); ok {
		t.Error("the count of a file no longer listed is kept")
	}
	c.keep("0", c.recall("0", 0))
	if len(c.lists) != len(c.used) || len(c.lists) != mostCounted-1 {
		t.Errorf("%d lists and %d names", len(c.lists), len(c.used))
	}
}

func BenchmarkStatusAgain(b *testing.B) {
	for _, n := range []int{4000, 4200, 8000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			root := b.TempDir()
			if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
				b.Fatalf("git init: %v: %s", err, out)
			}
			body := []byte(strings.Repeat("a line of text\n", 200))
			for i := range n {
				if err := os.WriteFile(filepath.Join(root, strconv.Itoa(i)+".txt"), body, 0o600); err != nil {
					b.Fatal(err)
				}
			}
			read := func() {
				if _, err := Status(b.Context(), root); err != nil {
					b.Fatal(err)
				}
			}
			read()
			b.ReportAllocs()
			for b.Loop() {
				read()
			}
		})
	}
}

// A symbolic link is read as the path it holds, as git has it, and not
// followed to a device that never ends; nor is a hunk discarded through
// one.
func TestALinkIsNotFollowed(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/dev/zero"); err != nil {
		t.Skip("no /dev/zero")
	}
	root := t.TempDir()
	if err := os.Symlink("/dev/zero", filepath.Join(root, "zero")); err != nil {
		t.Skip(err)
	}
	if got, ok := diskContent(root, "zero"); !ok || got != "/dev/zero" {
		t.Errorf("read %.20q, %v", got, ok)
	}
	hunk := []*protocol.DiffLine{{Op: "+", New: 1, Text: "x"}}
	if err := DiscardHunk(t.Context(), root, "zero", hunk); err == nil {
		t.Error("a hunk was discarded through a link")
	}
}

func TestStatusAndDiffRejectCraftedGitPointers(t *testing.T) {
	t.Parallel()
	victim := repo(t, map[string]string{"secret.txt": "TOP_SECRET\n"})
	victimGit := filepath.Join(victim, ".git")

	cases := map[string]func(t *testing.T) string{
		"gitfile-to-victim": func(t *testing.T) string {
			dir := t.TempDir()
			write(t, dir, ".git", "gitdir: "+victimGit+"\n")
			write(t, dir, "secret.txt", "modified\n")
			return dir
		},
		"symlink-to-victim": func(t *testing.T) string {
			dir := t.TempDir()
			if err := os.Symlink(victimGit, filepath.Join(dir, ".git")); err != nil {
				t.Skip(err)
			}
			write(t, dir, "secret.txt", "modified\n")
			return dir
		},
		"dir-with-victim-commondir": func(t *testing.T) string {
			dir := t.TempDir()
			write(t, dir, ".git/HEAD", "ref: refs/heads/master\n")
			write(t, dir, ".git/commondir", victimGit+"\n")
			write(t, dir, "secret.txt", "modified\n")
			return dir
		},
		"gitfile-with-victim-commondir": func(t *testing.T) string {
			dir := t.TempDir()
			write(t, dir, ".git", "gitdir: "+filepath.Join(dir, "fakegit")+"\n")
			write(t, dir, "fakegit/HEAD", "ref: refs/heads/master\n")
			write(t, dir, "fakegit/commondir", victimGit+"\n")
			write(t, dir, "secret.txt", "modified\n")
			return dir
		},
	}

	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			attacker := setup(t)
			st, err := Status(t.Context(), attacker)
			if err != nil {
				t.Fatalf("Status(%s): unexpected err %v", name, err)
			}
			if !st.GetNotRepo() || len(st.GetFiles()) != 0 {
				t.Fatalf("Status(%s) accepted crafted .git: %+v", name, st)
			}
			if d, err := Diff(attacker, "secret.txt", ""); err == nil {
				t.Fatalf("Diff(%s) accepted crafted .git: %+v", name, d)
			}
		})
	}
}

// A new link is a change, whatever it points to: a file, a folder or nothing;
// its one line is the path it holds.
func TestStatusListsNewLinks(t *testing.T) {
	t.Parallel()
	root, _ := cliRepo(t)
	write(t, root, "dir/file.txt", "one\ntwo\n")
	for name, target := range map[string]string{"tofile": "dir/file.txt", "todir": "dir", "tonothing": "gone"} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Skip(err)
		}
	}
	st, err := Status(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, f := range st.GetFiles() {
		if f.GetStatus() != protocol.GitAdded || f.GetBinary() {
			t.Errorf("%v", f)
		}
		got[f.GetPath()] = f.GetAdded()
	}
	if want := (map[string]int64{"dir/file.txt": 2, "tofile": 1, "todir": 1, "tonothing": 1}); !maps.Equal(got, want) {
		t.Errorf("lines added: %v, want %v", got, want)
	}
	d, err := Diff(root, "todir", "")
	if err != nil || len(d.GetLines()) != 2 || d.GetLines()[1].GetText() != "dir" {
		t.Errorf("diff %v, %v", d.GetLines(), err)
	}
}

func TestDiscardHunkRejectsSymlinksAndWritesAtomically(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	victimFile := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victimFile, []byte("keep\nchange\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	root := repo(t, map[string]string{
		"nested/file.txt":       "line1\nline2\n",
		".vscode/settings.json": "{\n  \"tabSize\": 2\n}\n",
		".envrc":                "export A=1\nexport B=1\n",
	})
	write(t, root, "nested/file.txt", "line1\nmodified\n")
	if err := os.Chmod(filepath.Join(root, "nested", "file.txt"), 0o640); err != nil {
		t.Fatal(err)
	}

	// Intermediate directory symlink escaping root.
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Skip(err)
	}
	// Intra-root intermediate directory symlink.
	if err := os.Symlink("nested", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	// Target file symlink pointing to a regular file in root.
	if err := os.Symlink("nested/file.txt", filepath.Join(root, "leaf-link")); err != nil {
		t.Fatal(err)
	}

	escapeHunk := []*protocol.DiffLine{
		{Op: " ", Old: 1, New: 1, Text: "keep"},
		{Op: "-", Old: 2, Text: "old"},
		{Op: "+", New: 2, Text: "change"},
	}
	if err := DiscardHunk(t.Context(), root, "escape/victim.txt", escapeHunk); err == nil {
		t.Fatal("DiscardHunk followed intermediate symlink outside root")
	}
	if b, err := os.ReadFile(victimFile); err != nil || string(b) != "keep\nchange\n" {
		t.Fatalf("victim file mutated: %q, %v", b, err)
	}

	fileHunk := []*protocol.DiffLine{
		{Op: " ", Old: 1, New: 1, Text: "line1"},
		{Op: "-", Old: 2, Text: "line2"},
		{Op: "+", New: 2, Text: "modified"},
	}
	if err := DiscardHunk(t.Context(), root, "alias/file.txt", fileHunk); err == nil {
		t.Fatal("DiscardHunk followed intra-root intermediate symlink")
	}
	if err := DiscardHunk(t.Context(), root, "leaf-link", fileHunk); err == nil {
		t.Fatal("DiscardHunk followed target file symlink")
	}
	if err := DiscardHunk(t.Context(), root, ".git/config", fileHunk); err == nil {
		t.Fatal("DiscardHunk accepted .git path")
	}

	// Normal nested file discard succeeds, restores content, preserves mode, and leaves no temp file.
	if err := DiscardHunk(t.Context(), root, "nested/file.txt", fileHunk); err != nil {
		t.Fatalf("DiscardHunk(nested/file.txt): %v", err)
	}
	b, err := os.ReadFile(filepath.Join(root, "nested", "file.txt"))
	if err != nil || string(b) != "line1\nline2\n" {
		t.Fatalf("after DiscardHunk: %q, %v", b, err)
	}
	info, err := os.Stat(filepath.Join(root, "nested", "file.txt"))
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("mode after DiscardHunk = %v, err = %v, want 0640", info.Mode().Perm(), err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "nested"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".mako-discard-") {
			t.Errorf("leftover temp file %s", e.Name())
		}
	}

	// Normal repo dotfiles such as .vscode/settings.json and .envrc must remain discardable.
	write(t, root, ".vscode/settings.json", "{\n  \"tabSize\": 4\n}\n")
	write(t, root, ".envrc", "export A=1\nexport B=2\n")
	if err := DiscardHunk(t.Context(), root, ".vscode/settings.json", []*protocol.DiffLine{
		{Op: " ", Old: 1, New: 1, Text: "{"},
		{Op: "-", Old: 2, Text: `  "tabSize": 2`},
		{Op: "+", New: 2, Text: `  "tabSize": 4`},
		{Op: " ", Old: 3, New: 3, Text: "}"},
	}); err != nil {
		t.Fatalf("DiscardHunk(.vscode/settings.json): %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(root, ".vscode", "settings.json")); err != nil || !strings.Contains(string(got), `"tabSize": 2`) {
		t.Fatalf(".vscode/settings.json after DiscardHunk = %q, %v", got, err)
	}
	if err := DiscardHunk(t.Context(), root, ".envrc", []*protocol.DiffLine{
		{Op: " ", Old: 1, New: 1, Text: "export A=1"},
		{Op: "-", Old: 2, Text: "export B=1"},
		{Op: "+", New: 2, Text: "export B=2"},
	}); err != nil {
		t.Fatalf("DiscardHunk(.envrc): %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(root, ".envrc")); err != nil || string(got) != "export A=1\nexport B=1\n" {
		t.Fatalf(".envrc after DiscardHunk = %q, %v", got, err)
	}
}

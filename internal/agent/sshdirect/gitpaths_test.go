//go:build !windows

package sshdirect

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestGitPathsVerbatim has names git quotes when it lists them as lines:
// each is given as the file is named, so that it can be asked for.
func TestGitPathsVerbatim(t *testing.T) {
	useFakeSSH(t)
	names := []string{"한글.txt", "a \"quoted\" one", "tab\there", "line\nbreak", " spaces ", "naïve/한글 문서.md"}
	slices.Sort(names)
	repo := initSSHRepo(t)
	write := func(name, text string) {
		t.Helper()
		p := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range names {
		write(n, "one\ntwo\n")
	}
	write("옛 이름", "a file\nto be\nrenamed\n")
	runSSHGit(t, repo, "add", "-A")
	runSSHGit(t, repo, "commit", "-m", "unusual names")

	pathsOf := func(files []*protocol.GitFile) []string {
		var out []string
		for _, f := range files {
			out = append(out, f.GetPath())
		}
		slices.Sort(out)
		return out
	}
	shown, err := GitShow(t.Context(), fakeHost, "", "", &protocol.GitShow{Root: repo, Hash: "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := pathsOf(shown.GetFiles()), slices.Sorted(slices.Values(append([]string{"옛 이름"}, names...))); !slices.Equal(got, want) {
		t.Errorf("the commit's files are %q, want %q", got, want)
	}

	for _, n := range names {
		write(n, "one\ntwo\nthree\n")
	}
	runSSHGit(t, repo, "mv", "옛 이름", "새 이름")
	write("안 추적", "new\n")
	check := func(t *testing.T, ch *protocol.GitChanges) {
		t.Helper()
		want := slices.Sorted(slices.Values(append([]string{"새 이름", "안 추적"}, names...)))
		if got := pathsOf(ch.GetFiles()); !slices.Equal(got, want) {
			t.Fatalf("changed files are %q, want %q", got, want)
		}
		for _, f := range ch.GetFiles() {
			switch f.GetPath() {
			case "새 이름":
				if f.GetStatus() != protocol.GitRenamed || f.GetFrom() != "옛 이름" {
					t.Errorf("the renamed file is %v", f)
				}
			case "안 추적":
				if f.GetStatus() != protocol.GitAdded {
					t.Errorf("the untracked file is %v", f)
				}
			default:
				if f.GetStatus() != protocol.GitModified || f.GetAdded() != 1 || f.GetRemoved() != 0 {
					t.Errorf("a file with a line added is %v", f)
				}
				d, err := GitDiff(t.Context(), fakeHost, "", "", &protocol.GitDiff{Root: repo, Path: f.GetPath()})
				if err != nil || len(d.GetLines()) == 0 {
					t.Errorf("the diff of %q: %v, %v", f.GetPath(), d, err)
				}
			}
		}
		if ch.GetBranch() == "" || len(ch.GetBranches()) == 0 {
			t.Errorf("branch %q of %q", ch.GetBranch(), ch.GetBranches())
		}
	}
	t.Run("status", func(t *testing.T) {
		ch, err := GitStatus(t.Context(), fakeHost, "", "", &protocol.GitStatus{Path: repo})
		if err != nil {
			t.Fatal(err)
		}
		check(t, ch)
	})
	t.Run("snapshot", func(t *testing.T) {
		snap, err := GitSnapshot(t.Context(), fakeHost, "", "", &protocol.GitSnapshot{Path: repo, IncludeHistory: true})
		if err != nil || snap.GetStatusError() != "" {
			t.Fatal(err, snap.GetStatusError())
		}
		check(t, snap.GetStatus())
		if n := len(snap.GetHistory().GetCommits()); n == 0 {
			t.Error("no history beside the status")
		}
	})
	t.Run("files", func(t *testing.T) {
		res, err := Search(t.Context(), fakeHost, "", "", &protocol.Search{Root: repo, Files: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range names {
			if !slices.Contains(res.GetFiles(), n) {
				t.Errorf("the files %q have no %q", res.GetFiles(), n)
			}
		}
	})
}

// TestGitGrepPathsVerbatim searches as a host without ripgrep does.
func TestGitGrepPathsVerbatim(t *testing.T) {
	t.Parallel()
	repo := initSSHRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "한글: 문서.md"), []byte("one\na: needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := runSSHGit(t, repo, "grep", "-z", "-n", "--column", "--untracked", "-e", "needle")
	for name, raw := range map[string]string{
		"this git":             out,
		"NUL after the path":   "한글: 문서.md\x002:4:a: needle\n",
		"NUL after each field": "한글: 문서.md\x002\x004\x00a: needle\n",
	} {
		m := parseSearchMatches(raw).GetMatches()
		if len(m) != 1 || m[0].GetPath() != "한글: 문서.md" || m[0].GetLine() != 2 || m[0].GetCol() != 4 || m[0].GetText() != "a: needle" {
			t.Errorf("%s: %q reads as %v", name, raw, m)
		}
	}
}

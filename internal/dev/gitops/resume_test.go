package gitops

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// conflictRepo is a repository with a.txt changed on main and on side, and
// other.txt alone on both, ready for op to bring side's commit into main.
func conflictRepo(t *testing.T) (root string, git func(...string) string, side string) {
	t.Helper()
	root, git = cliRepo(t)
	write(t, root, "a.txt", "base\n")
	write(t, root, "other.txt", "other\n")
	git("add", ".")
	git("commit", "-qm", "base")
	git("switch", "-qc", "side")
	write(t, root, "a.txt", "side\n")
	git("commit", "-qam", "side change")
	side = strings.TrimSpace(git("rev-parse", "HEAD"))
	git("switch", "-q", "main")
	write(t, root, "a.txt", "main\n")
	git("commit", "-qam", "main change")
	return root, git, side
}

// startConflict begins op bringing side into main, which stops on a.txt.
func startConflict(t *testing.T, root, op, side string) {
	t.Helper()
	r := &protocol.GitRun{Root: root}
	switch op {
	case "merge":
		r.Op, r.Branch = protocol.GitOpMergeBranch, "side"
	case "rebase":
		// Rebasing side onto main stops on side's change.
		r.Op, r.Branch = protocol.GitOpRebase, "main"
	case "cherry-pick":
		r.Op, r.Commit = protocol.GitOpCherryPick, side
	case "revert":
		// Taking side's change back out of main meets main's own.
		r.Op, r.Commit = protocol.GitOpRevert, side
	}
	if op == "rebase" {
		if _, err := run(context.Background(), root, nil, "switch", "-q", "side"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Run(t.Context(), r); err == nil {
		t.Fatalf("%s: no conflict", op)
	}
	if got := Operation(t.Context(), root); got != op {
		t.Fatalf("operation %q, want %q", got, op)
	}
}

func TestResumeRefusesConflictMarkers(t *testing.T) {
	for _, op := range []string{"merge", "rebase", "cherry-pick", "revert"} {
		t.Run(op, func(t *testing.T) {
			root, git, side := conflictRepo(t)
			startConflict(t, root, op, side)
			head := git("rev-parse", "HEAD")

			_, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpContinue})
			if err == nil || !strings.Contains(err.Error(), "a.txt") || !strings.Contains(err.Error(), "conflict markers") {
				t.Fatalf("continue with markers: %v", err)
			}
			if got := Operation(t.Context(), root); got != op {
				t.Fatalf("operation after refusal %q, want %q", got, op)
			}
			if git("rev-parse", "HEAD") != head {
				t.Fatal("a commit was made of the markers")
			}
			if u := git("ls-files", "-u"); u == "" {
				t.Fatal("a.txt was staged with its markers")
			}
		})
	}
	// Taking out the sides' markers alone leaves the one between them.
	root, _, side := conflictRepo(t)
	startConflict(t, root, "merge", side)
	write(t, root, "a.txt", "main\n=======\nside\n")
	if _, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpContinue}); err == nil {
		t.Fatal("continued with a ======= marker left")
	}
}

func TestResumeStagesOnlyTheResolution(t *testing.T) {
	for _, op := range []string{"merge", "cherry-pick", "revert"} {
		t.Run(op, func(t *testing.T) {
			root, git, side := conflictRepo(t)
			startConflict(t, root, op, side)
			write(t, root, "a.txt", "both\n")
			// An edit of a file the operation did not touch is not its.
			write(t, root, "other.txt", "unrelated edit\n")

			if _, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpContinue}); err != nil {
				t.Fatalf("continue: %v", err)
			}
			if got := Operation(t.Context(), root); got != "" {
				t.Fatalf("operation %q still under way", got)
			}
			if got := git("show", "HEAD:a.txt"); got != "both\n" {
				t.Fatalf("committed a.txt %q", got)
			}
			if got := git("show", "HEAD:other.txt"); got != "other\n" {
				t.Fatalf("the unrelated edit was committed: other.txt %q", got)
			}
			if got := strings.TrimSpace(git("diff", "--name-only")); got != "other.txt" {
				t.Fatalf("unstaged after continue %q, want other.txt", got)
			}
			if got := strings.TrimSpace(git("diff", "--cached", "--name-only")); got != "" {
				t.Fatalf("staged after continue %q", got)
			}
		})
	}
}

// A rebase will not go on beside an unrelated edit, which resume neither
// sweeps into the rebased commit nor leaves git to misreport as a conflict.
func TestResumeRebaseNamesUnstagedChanges(t *testing.T) {
	root, git, side := conflictRepo(t)
	startConflict(t, root, "rebase", side)
	write(t, root, "a.txt", "both\n")
	write(t, root, "other.txt", "unrelated edit\n")

	_, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpContinue})
	if err == nil || !strings.Contains(err.Error(), "unstaged changes to other.txt") {
		t.Fatalf("continue beside an unrelated edit: %v", err)
	}
	if got := strings.TrimSpace(git("diff", "--name-only")); got != "other.txt" {
		t.Fatalf("unstaged %q, want other.txt", got)
	}

	// Stashed, the edit is out of the way and the rebase goes on.
	git("stash", "push", "-q", "--", "other.txt")
	if _, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpContinue}); err != nil {
		t.Fatalf("continue: %v", err)
	}
	if got := Operation(t.Context(), root); got != "" {
		t.Fatalf("operation %q still under way", got)
	}
	if got := git("show", "HEAD:a.txt"); got != "both\n" {
		t.Fatalf("rebased a.txt %q", got)
	}
	if got := git("show", "HEAD:other.txt"); got != "other\n" {
		t.Fatalf("other.txt %q was rebased in", got)
	}
}

func TestResumeStagesADeletingResolution(t *testing.T) {
	root, git := cliRepo(t)
	write(t, root, "a.txt", "base\n")
	git("add", ".")
	git("commit", "-qm", "base")
	git("switch", "-qc", "side")
	git("rm", "-q", "a.txt")
	git("commit", "-qm", "side removes")
	git("switch", "-q", "main")
	write(t, root, "a.txt", "main\n")
	git("commit", "-qam", "main changes")
	startConflict(t, root, "merge", "")

	// The resolution takes side's: a.txt goes.
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpContinue}); err != nil {
		t.Fatalf("continue: %v", err)
	}
	if got := strings.TrimSpace(git("ls-tree", "--name-only", "HEAD")); got != "" {
		t.Fatalf("HEAD still has %q", got)
	}
}

func TestResumeHonorsConflictMarkerSize(t *testing.T) {
	root, git, side := conflictRepo(t)
	write(t, root, ".gitattributes", "a.txt conflict-marker-size=12\n")
	git("add", ".gitattributes")
	git("commit", "-qm", "attributes")
	startConflict(t, root, "merge", side)
	if b, _ := os.ReadFile(filepath.Join(root, "a.txt")); !bytes.HasPrefix(b, []byte(strings.Repeat("<", 12)+" ")) {
		t.Fatalf("a.txt markers are not 12 long: %q", b)
	}
	// Seven long, a resolved line is text, not a marker.
	write(t, root, "a.txt", "<<<<<<< quoted\nboth\n")
	if _, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpContinue}); err != nil {
		t.Fatalf("continue: %v", err)
	}
}

func TestTagLightIgnoresGPGSign(t *testing.T) {
	root, git := cliRepo(t)
	write(t, root, "a.txt", "one\n")
	git("add", ".")
	git("commit", "-qm", "first")
	head := strings.TrimSpace(git("rev-parse", "HEAD"))
	// Signing would run a program that is not there and fail.
	git("config", "tag.gpgSign", "true")
	git("config", "gpg.program", filepath.Join(root, "no-such-gpg"))

	if _, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpTag, Tag: "light", Commit: head}); err != nil {
		t.Fatalf("light tag: %v", err)
	}
	if got := strings.TrimSpace(git("cat-file", "-t", "refs/tags/light")); got != "commit" {
		t.Fatalf("light tag is a %s", got)
	}

	git("config", "tag.gpgSign", "false")
	if _, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpTag, Tag: "annotated", Commit: head, Message: "notes"}); err != nil {
		t.Fatalf("annotated tag: %v", err)
	}
	if got := strings.TrimSpace(git("cat-file", "-t", "refs/tags/annotated")); got != "tag" {
		t.Fatalf("annotated tag is a %s", got)
	}
	if got := strings.TrimSpace(git("tag", "-l", "--format=%(contents)", "annotated")); got != "notes" {
		t.Fatalf("annotated tag message %q", got)
	}
}

func TestHasConflictMarker(t *testing.T) {
	for _, c := range []struct {
		text string
		want bool
	}{
		{"<<<<<<< HEAD\nmain\n=======\nside\n>>>>>>> side\n", true},
		{"<<<<<<< HEAD\r\nmain\r\n", true},
		{"resolved\n>>>>>>> side\n", true},
		{"a\n||||||| base\nb\n", true},
		{"<<<<<<<\n", true},
		{"text\n<<<<<<<", true},
		{"main\n=======\nside\n", true},
		{"title\n========\n", false},
		{"<<<<<<<< eight\n", false},
		{"<<<<<<x\n", false},
		{" <<<<<<< indented\n", false},
		{"a <<<<<<< b\n", false},
		{"<<<<<<< HEAD\x00binary\n", false},
		{"", false},
	} {
		if got := hasConflictMarker([]byte(c.text), defaultConflictMarkerSize); got != c.want {
			t.Errorf("hasConflictMarker(%q) = %v, want %v", c.text, got, c.want)
		}
	}
}

// FuzzHasConflictMarker checks the scan against the rule it implements,
// written as a regular expression over the text's lines.
func FuzzHasConflictMarker(f *testing.F) {
	for _, s := range []string{
		"<<<<<<< HEAD\na\n=======\nb\n>>>>>>> x\n", "|||||||\n", "<<<<<<<<\n", "=======\n", "x\r\n>>>>>>>\t\n", "\x00<<<<<<< ",
	} {
		f.Add([]byte(s), 7)
	}
	f.Fuzz(func(t *testing.T, data []byte, size int) {
		size = 1 + (size%16+16)%16
		n := strconv.Itoa(size)
		re := regexp.MustCompile(`(?m)^(?:<{` + n + `}|={` + n + `}|>{` + n + `}|\|{` + n + `})(?:[ \t\n\r\v\f]|$)`)
		want := !bytes.Contains(data, []byte{0}) && re.Match(data)
		if got := hasConflictMarker(data, size); got != want {
			t.Fatalf("hasConflictMarker(%q, %d) = %v, want %v", data, size, got, want)
		}
	})
}

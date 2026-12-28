package gitops

import (
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// saveOnCheckout has git, whenever it checks out trigger.txt, save text in
// the file name of root too: a save that lands while files are put back.
func saveOnCheckout(t *testing.T, root string, git func(...string), name, text string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell filter")
	}
	script := filepath.Join(t.TempDir(), "smudge.sh")
	body := "cat\nprintf '%s' '" + text + "' > '" + filepath.Join(root, name) + "'\n"
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "info", "attributes"), []byte("trigger.txt filter=save\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("config", "filter.save.smudge", "sh '"+script+"'")
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func noStageLeft(t *testing.T, root string) {
	t.Helper()
	if left, _ := filepath.Glob(filepath.Join(root, ".mako-restore-*")); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

func finalizeMain(t *testing.T, prep PreparedPromotion) (string, error) {
	t.Helper()
	return FinalizePromotionCleanMain(t.Context(), prep.Made.Repo, prep.SnapshotPrefix, prep.HeadSHA, prep.HeadSymRef, prep.HeadTree, prep.IndexTree, prep.WorkTree, prep.WorkCommit)
}

// A file saved in the main checkout while it is cleaned holds work that is
// nowhere else: it stays, and the warning names it.
func TestFinalizePromotionCleanMainKeepsFileSavedMeanwhile(t *testing.T) {
	t.Parallel()
	const saved = "edit, and more saved while main was cleaned\n"
	for _, name := range []string{"zz-tracked.txt", "zz-untracked 새.txt"} {
		t.Run(name, func(t *testing.T) {
			root, git := initPromoteTestRepo(t, "")
			writeFiles(t, root, map[string]string{"trigger.txt": "base\n", "zz-tracked.txt": "base\n"})
			git("add", "-A")
			git("commit", "-q", "-m", "more")
			writeFiles(t, root, map[string]string{"trigger.txt": "edit\n", "tracked.txt": "edit\n", "new.txt": "new\n", name: "edit\n"})
			prep, err := PreparePromotion(t.Context(), PromoteOptions{SessionID: "s", Project: root, Branch: "feat/save"})
			if err != nil {
				t.Fatal(err)
			}
			saveOnCheckout(t, root, git, name, saved)
			warn, err := finalizeMain(t, prep)
			if err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, root, name); got != saved {
				t.Errorf("the save was lost: %s = %q", name, got)
			}
			if !strings.Contains(warn, name) || strings.Contains(warn, "new.txt") {
				t.Errorf("warning = %q, want it to name %s only", warn, name)
			}
			// All else is as HEAD has it.
			if got := readFile(t, root, "tracked.txt") + readFile(t, root, "trigger.txt"); got != "base\nbase\n" {
				t.Errorf("tracked files after the cleanup = %q", got)
			}
			gone(t, root, "new.txt")
			noStageLeft(t, root)
		})
	}
}

func TestRestoreSnapshotKeepsFileSavedMeanwhile(t *testing.T) {
	t.Parallel()
	root, git := initPromoteTestRepo(t, "")
	writeFiles(t, root, map[string]string{"trigger.txt": "one\n", "zz.txt": "one\n"})
	cp := turn(t, root, "abc123", "p")
	writeFiles(t, root, map[string]string{"trigger.txt": "two\n", "tracked.txt": "two\n", "zz.txt": "two\n"})
	const saved = "saved while restoring\n"
	saveOnCheckout(t, root, git, "zz.txt", saved)
	safety, err := RestoreSnapshot(t.Context(), root, cp.Commit)
	if got := readFile(t, root, "zz.txt"); got != saved {
		t.Errorf("the save was lost: zz.txt = %q", got)
	}
	if err == nil || !strings.Contains(err.Error(), "zz.txt") || strings.Contains(err.Error(), "tracked.txt") || !strings.Contains(err.Error(), short(safety.Commit)) {
		t.Errorf("err = %v, want it to name zz.txt and the safety snapshot", err)
	}
	if got := readFile(t, root, "tracked.txt") + readFile(t, root, "trigger.txt"); got != "base\none\n" {
		t.Errorf("the other files = %q", got)
	}
	noStageLeft(t, root)
}

// What changes after git compared the files is found once moved aside.
func TestTreeSwapLeavesWhatIsNotAsExpected(t *testing.T) {
	t.Parallel()
	newSwap := func(t *testing.T) (*treeSwap, string) {
		root := t.TempDir()
		dir, err := os.OpenRoot(root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = dir.Close() })
		writeFiles(t, root, map[string]string{"d/f": "snapshot", ".stage/new/f": "restored", ".stage/.gitignore": "*\n"})
		if err := os.Mkdir(filepath.Join(root, ".stage", "old"), 0o700); err != nil {
			t.Fatal(err)
		}
		return &treeSwap{dir: dir, stage: ".stage"}, root
	}
	change := treeChange{Path: "d/f"}
	for _, tc := range []struct {
		name string
		do   func(root string) error
		want string // content of d/f after
		unix bool
	}{
		{"content", func(root string) error { return os.WriteFile(filepath.Join(root, "d/f"), []byte("saved!!!"), 0o644) }, "saved!!!", false},
		{"mode", func(root string) error { return os.Chmod(filepath.Join(root, "d/f"), 0o755) }, "snapshot", true},
		{"to link", func(root string) error {
			writeFiles(t, root, map[string]string{"other": "snapshot"})
			return errorsOf(os.Remove(filepath.Join(root, "d/f")), os.Symlink("../other", filepath.Join(root, "d/f")))
		}, "snapshot", true},
		{"parent to link", func(root string) error {
			return errorsOf(os.Rename(filepath.Join(root, "d"), filepath.Join(root, "e")), os.Symlink("e", filepath.Join(root, "d")))
		}, "snapshot", true},
	} {
		for _, op := range []string{"remove", "write"} {
			t.Run(tc.name+"/"+op, func(t *testing.T) {
				if tc.unix && runtime.GOOS == "windows" {
					t.Skip("POSIX modes and links")
				}
				s, root := newSwap(t)
				want := fileState(s.dir, "d/f")
				if err := tc.do(root); err != nil {
					t.Fatal(err)
				}
				before, err := os.Lstat(filepath.Join(root, "d", "f"))
				if err != nil {
					t.Fatal(err)
				}
				if op == "remove" {
					err = s.remove("d/f", want)
				} else {
					err = s.write(".stage/new/f", change, want)
				}
				if err != nil {
					t.Fatal(err)
				}
				after, err := os.Lstat(filepath.Join(root, "d", "f"))
				if err != nil || after.Mode() != before.Mode() || readFile(t, root, "d/f") != tc.want {
					t.Fatalf("d/f is not as it was left: %v, %v", after, err)
				}
				if !slices.Equal(s.kept, []string{"d/f"}) {
					t.Fatalf("kept = %q", s.kept)
				}
				s.close()
				gone(t, root, ".stage")
			})
		}
	}

	t.Run("saved again while aside", func(t *testing.T) {
		s, root := newSwap(t)
		old, err := s.take("d/f", fileState(s.dir, "d/f"))
		if err != nil || old == "" {
			t.Fatalf("take = %q, %v", old, err)
		}
		writeFiles(t, root, map[string]string{"d/f": "newer"})
		if err := s.place(".stage/new/f", "d/f"); err == nil || readFile(t, root, "d/f") != "newer" {
			t.Fatalf("place = %v over %q", err, readFile(t, root, "d/f"))
		}
		// Neither version is dropped, and close leaves the one aside where
		// git status shows it.
		if err := s.putBack(old, "d/f"); err != nil {
			t.Fatal(err)
		}
		s.close()
		if readFile(t, root, "d/f") != "newer" || readFile(t, root, filepath.ToSlash(old)) != "snapshot" {
			t.Fatal("a version was lost")
		}
		if len(s.kept) != 1 || !strings.Contains(s.kept[0], filepath.ToSlash(old)) {
			t.Fatalf("kept = %q, want it to say where the other version is", s.kept)
		}
		gone(t, root, ".stage/.gitignore")
	})
	t.Run("new file where there was none", func(t *testing.T) {
		s, root := newSwap(t)
		if err := s.write(".stage/new/f", treeChange{Path: "d/f", Added: true}, ""); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, root, "d/f"); got != "snapshot" || !slices.Equal(s.kept, []string{"d/f"}) {
			t.Fatalf("d/f = %q, kept %q", got, s.kept)
		}
	})
}

func errorsOf(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// The files promotion puts back in main are, to the byte, what git checks
// out of HEAD: with its attributes even where the promoted change is to
// them, its modes, links and names.
func TestFinalizePromotionCleanMainMatchesCheckout(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes, links and filter")
	}
	root, git := initPromoteTestRepo(t, "")
	git("config", "filter.up.clean", "tr A-Z a-z")
	git("config", "filter.up.smudge", "tr a-z A-Z")
	writeFiles(t, root, map[string]string{
		".gitattributes": "*.crlf text eol=crlf\n*.up filter=up\nmixed.txt -text\n",
		"a.crlf":         "one\r\ntwo\r\n",
		"b.up":           "SHOUT\n",
		"mixed.txt":      "a\r\nb\n",
		"run.sh":         "#!/bin/sh\n",
		"한글/é ü.txt":     "base\n",
		"q\"uo\te":       "base\n",
		"dir/in":         "base\n",
		"file":           "base\n",
	})
	if err := errorsOf(os.Chmod(filepath.Join(root, "run.sh"), 0o755), os.Symlink("한글/é ü.txt", filepath.Join(root, "link"))); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "kinds")
	want := treeOnDisk(t, root)

	writeFiles(t, root, map[string]string{
		".gitattributes": "*.crlf text eol=lf\n",
		"a.crlf":         "edit\n",
		"b.up":           "EDIT\n",
		"mixed.txt":      "edit\r\n",
		"한글/é ü.txt":     "edit\n",
		"q\"uo\te":       "edit\n",
		"새 파일.crlf":      "new\r\n",
	})
	if err := errorsOf(
		os.Chmod(filepath.Join(root, "run.sh"), 0o644),
		os.Remove(filepath.Join(root, "link")),
		os.WriteFile(filepath.Join(root, "link"), []byte("no link\n"), 0o644),
		os.RemoveAll(filepath.Join(root, "dir")),
		os.Symlink("sub", filepath.Join(root, "dir")),
		os.Remove(filepath.Join(root, "file")),
	); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, map[string]string{"file/deep/er": "new\n"})
	prep, err := PreparePromotion(t.Context(), PromoteOptions{SessionID: "s", Project: root, Branch: "feat/kinds"})
	if err != nil {
		t.Fatal(err)
	}
	if warn, err := finalizeMain(t, prep); err != nil || warn != "" {
		t.Fatalf("warn=%q err=%v", warn, err)
	}
	if got := treeOnDisk(t, root); got != want {
		t.Fatalf("main after the cleanup:\n%s\nwant:\n%s", got, want)
	}
	if st, err := gitOut(t.Context(), root, nil, "status", "--porcelain"); err != nil || len(st) != 0 {
		t.Fatalf("status = %q, %v", st, err)
	}
}

// treeOnDisk is every file under root but git's: kind, executable or not,
// and content.
func treeOnDisk(t *testing.T, root string) string {
	t.Helper()
	var out strings.Builder
	err := fs.WalkDir(os.DirFS(root), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		kind, text := "file", ""
		if info.Mode()&fs.ModeSymlink != 0 {
			kind = "link"
			text, err = os.Readlink(filepath.Join(root, p))
		} else {
			if info.Mode()&0o100 != 0 {
				kind = "exec"
			}
			var b []byte
			b, err = os.ReadFile(filepath.Join(root, p))
			text = string(b)
		}
		out.WriteString(kind + " " + p + " " + strings.ReplaceAll(text, "\r", `\r`) + "\n")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// FuzzRestoreSnapshot restores one random work tree over another, folders
// where files were and the other way round among them, from the root or a
// folder in it, and back again with the safety snapshot.
func FuzzRestoreSnapshot(f *testing.F) {
	if runtime.GOOS == "windows" {
		f.Skip("POSIX modes and links")
	}
	if _, err := exec.LookPath("git"); err != nil {
		f.Skip("git is not installed")
	}
	f.Add([]byte("\x01\x00\x02\x00\x03\x01\x02"), []byte("\x00\x01\x00\x02\x01\x03\x01"), false)
	f.Add([]byte("\x05\x00\x00\x00\x01\x02\x03"), []byte("\x00\x00\x05\x00\x02\x03\x00"), false)
	f.Add([]byte("\x00\x00\x03\x04\x05\x01\x01"), []byte("\x03\x00\x00\x05\x00\x02\x00"), true)
	f.Add([]byte(""), []byte("\x01\x01\x01\x01\x01\x01\x01"), true)
	names := []string{"s/a", "s/a/b", "s/a/b/c", "s/é 새", "s/-x\"\n", "s/*.txt", "top"}
	lay := func(t *testing.T, root string, kinds []byte) {
		if err := errorsOf(os.RemoveAll(filepath.Join(root, "s")), os.RemoveAll(filepath.Join(root, "top")), os.Mkdir(filepath.Join(root, "s"), 0o755)); err != nil {
			t.Fatal(err)
		}
		for i, name := range names {
			if i >= len(kinds) || kinds[i]%6 == 0 {
				continue
			}
			p := filepath.Join(root, name)
			if os.MkdirAll(filepath.Dir(p), 0o755) != nil {
				continue // a file laid before is where its folder would be
			}
			switch k := kinds[i] % 6; k {
			case 1, 2:
				_ = os.WriteFile(p, []byte{'0' + k, '\n'}, 0o644)
			case 3:
				_ = os.WriteFile(p, []byte("1\n"), 0o755)
			default:
				_ = os.Symlink(strings.Repeat("t", int(k)), p)
			}
		}
	}
	f.Fuzz(func(t *testing.T, from, to []byte, sub bool) {
		root := t.TempDir()
		if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
		lay(t, root, to)
		want := treeOnDisk(t, filepath.Join(root, "s"))
		cp := turn(t, root, "abc123", "p")
		lay(t, root, from)
		found := treeOnDisk(t, root)
		at := root
		if sub {
			at = filepath.Join(root, "s")
		}
		top, _ := os.ReadFile(filepath.Join(root, "top"))
		safety, err := RestoreSnapshot(t.Context(), at, cp.Commit)
		if err != nil {
			t.Fatal(err)
		}
		if got := treeOnDisk(t, filepath.Join(root, "s")); got != want {
			t.Fatalf("restored:\n%s\nwant:\n%s", got, want)
		}
		if now, _ := os.ReadFile(filepath.Join(root, "top")); sub && !bytes.Equal(now, top) {
			t.Fatalf("a restore of s changed top from %q to %q", top, now)
		}
		if _, err := RestoreSnapshot(t.Context(), at, safety.Commit); err != nil {
			t.Fatal(err)
		}
		if got := treeOnDisk(t, root); got != found {
			t.Fatalf("restored back:\n%s\nwant:\n%s", got, found)
		}
		noStageLeft(t, at)
	})
}

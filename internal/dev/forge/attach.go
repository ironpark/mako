package forge

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/dev/gitops"
)

// An agent that works on a clone of a repository, as Claude Code's cloud
// sessions do, sees no file of this computer's. The files a message to it
// goes with are put where it can fetch them: a branch of their own, with
// no history, on the repository's GitHub, for a while (Attach, Detach). A
// little text goes in the message itself.

// attachPrefix starts the names of those branches.
const attachPrefix = "mako-attachments/"

const (
	maxAttached      = 20       // files
	maxAttachedBytes = 25 << 20 // all of them together
	// A message is passed on as one argument, which takes 128 KiB with all
	// else that is in it.
	maxInlineFile = 16 << 10
	maxInline     = 32 << 10
)

// ErrNotPrivate is files that would be put where others can see them.
var ErrNotPrivate = errors.New("only text files up to 16 KB each (32 KB together) can go with this message, as its repository is not private and others could see the files. Send it without them, and add them on the session's page, which /open opens")

// ErrBranchOff is files that need a branch, which the user has turned off.
var ErrBranchOff = errors.New("only text files up to 16 KB each (32 KB together) can go with this message, as attaching pictures and larger files is off in Settings, under claude cloud")

// Attachment is a branch files were put on.
type Attachment struct {
	Repo   string `json:"repo"` // owner/name, on GitHub
	Branch string `json:"branch"`
}

var attachBranch = regexp.MustCompile(`^` + attachPrefix + `[0-9a-f]{16}$`)

type attached struct {
	name string
	data []byte
}

// Attach makes the files at paths readable to an agent working on a clone
// of the repository at root, and returns what to tell it of them. keep is
// called with the branch they go on before it is made, for it to be taken
// away again; without files for one it is not called. A nil keep allows no
// branch.
func Attach(ctx context.Context, root string, paths []string, keep func(Attachment) error) (string, error) {
	files, err := readAttached(paths)
	if err != nil {
		return "", err
	}
	var parts []string
	var rest []attached
	room := maxInline
	for _, f := range files {
		if len(f.data) <= min(maxInlineFile, room) && isText(f.data) {
			room -= len(f.data)
			parts = append(parts, inline(f))
		} else {
			rest = append(rest, f)
		}
	}
	if len(rest) > 0 {
		if keep == nil {
			return "", ErrBranchOff
		}
		note, err := putOnBranch(ctx, root, rest, keep)
		if err != nil {
			return "", err
		}
		parts = append(parts, note)
	}
	return strings.Join(parts, "\n\n"), nil
}

func readAttached(paths []string) ([]attached, error) {
	if len(paths) == 0 || len(paths) > maxAttached {
		return nil, fmt.Errorf("attach 1 to %d files", maxAttached)
	}
	var files []attached
	left := int64(maxAttachedBytes)
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("%q is not a full path", p)
		}
		data, err := readRegular(p, left)
		if err != nil {
			return nil, err
		}
		left -= int64(len(data))
		files = append(files, attached{filepath.Base(p), data})
	}
	return files, nil
}

// readRegular reads the file at path, of most bytes or fewer.
func readRegular(path string, most int64) ([]byte, error) {
	// Before it is opened: a pipe would wait for its writer.
	if info, err := os.Stat(path); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a file", filepath.Base(path))
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, most+1))
	if err == nil && int64(len(data)) > most {
		err = fmt.Errorf("the files are over %d MB together", maxAttachedBytes>>20)
	}
	return data, err
}

// isText reports whether b is safe to inline in a chat/terminal message:
// valid UTF-8 with no ASCII control characters other than tab, LF, and CR
// (so ANSI escapes or bracketed-paste markers go on a branch intact).
func isText(b []byte) bool {
	if !utf8.Valid(b) {
		return false
	}
	for _, c := range b {
		if (c < 0x20 && c != '\t' && c != '\n' && c != '\r') || c == 0x7f {
			return false
		}
	}
	return true
}

// inline is f as a part of a message, fenced by more backticks than it has
// in a row.
func inline(f attached) string {
	maxRun, run := 0, 0
	for _, b := range f.data {
		if b == '`' {
			if run++; run > maxRun {
				maxRun = run
			}
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", max(3, maxRun+1))
	return fmt.Sprintf("“%s” says:\n%s\n%s\n%s", f.name, fence, strings.TrimSuffix(string(f.data), "\n"), fence)
}

func putOnBranch(ctx context.Context, root string, files []attached, keep func(Attachment) error) (string, error) {
	// The one the clone is of, not the one pull requests go to.
	full := gitHubRepo(gitops.FetchURL(root))
	if full == "" {
		return "", errors.New("pictures and larger files go through the folder's repository, which has to be on GitHub")
	}
	g := repoNamed(full)
	var repo struct {
		Private    bool   `json:"private"`
		Visibility string `json:"visibility"`
	}
	if err := g.rest(ctx, http.MethodGet, g.path(""), nil, &repo); err != nil {
		return "", err
	}
	// An organization's internal repository says it is private too.
	if !repo.Private || repo.Visibility != "private" {
		return "", ErrNotPrivate
	}

	type entry struct {
		Path string `json:"path"`
		Mode string `json:"mode"`
		Type string `json:"type"`
		SHA  string `json:"sha"`
	}
	var made struct {
		SHA string `json:"sha"`
	}
	entries := make([]entry, len(files))
	names := make([]string, len(files))
	for i, f := range files {
		if err := g.restUpload(ctx, http.MethodPost, g.path("/git/blobs"),
			map[string]string{"encoding": "base64", "content": base64.StdEncoding.EncodeToString(f.data)}, &made); err != nil {
			return "", err
		}
		names[i] = fmt.Sprintf("%d-%s", i+1, plainName(f.name))
		entries[i] = entry{names[i], "100644", "blob", made.SHA}
	}
	if err := g.rest(ctx, http.MethodPost, g.path("/git/trees"), map[string]any{"tree": entries}, &made); err != nil {
		return "", err
	}
	if err := g.rest(ctx, http.MethodPost, g.path("/git/commits"),
		map[string]any{"message": "Files attached in mako, for a while", "tree": made.SHA, "parents": []string{}}, &made); err != nil {
		return "", err
	}
	var id [8]byte
	_, _ = rand.Read(id[:])
	a := Attachment{Repo: full, Branch: attachPrefix + hex.EncodeToString(id[:])}
	if err := keep(a); err != nil {
		return "", err
	}
	if err := g.rest(ctx, http.MethodPost, g.path("/git/refs"),
		map[string]string{"ref": "refs/heads/" + a.Branch, "sha": made.SHA}, nil); err != nil {
		return "", err
	}
	return attachNote(a, names), nil
}

// attachNote tells an agent how to get the files names of a. The names are
// in curly quotes, which keep a chat from looking for them on this computer.
func attachNote(a Attachment, names []string) string {
	dir := "/tmp/" + a.Branch
	return fmt.Sprintf("The attached files are on this repository's temporary branch %s: “%s”. Get them with\n"+
		"mkdir -p %s && git fetch origin %s && git archive FETCH_HEAD | tar -x -C %s\n"+
		"and read them in %s. Don't merge that branch.",
		a.Branch, strings.Join(names, "”, “"), dir, a.Branch, dir, dir)
}

var notPlain = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// plainName is name as any shell and file system takes it.
func plainName(name string) string {
	const most = 80
	ext := notPlain.ReplaceAllString(filepath.Ext(name), "-")
	if len(ext) > 16 {
		ext = ""
	}
	stem := notPlain.ReplaceAllString(strings.TrimSuffix(name, filepath.Ext(name)), "-")
	return stem[:min(len(stem), most)] + ext
}

// Detach takes a's branch away. One that is gone already is no error.
func Detach(ctx context.Context, a Attachment) error {
	owner, name, ok := ownerRepo(a.Repo)
	if !ok || !attachBranch.MatchString(a.Branch) {
		return fmt.Errorf("%q of %q holds no attached files", a.Branch, a.Repo)
	}
	g := &github{owner: owner, repo: name}
	err := g.rest(ctx, http.MethodDelete, g.path("/git/refs/heads/"+a.Branch), nil, nil)
	if err != nil && strings.Contains(err.Error(), "Reference does not exist") {
		return nil
	}
	return err
}

// AttachedFor is how long attached files stay: a session may be at work on
// something else for a while before it reads its next message.
const AttachedFor = 24 * time.Hour

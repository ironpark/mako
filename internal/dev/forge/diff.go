package forge

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A pull request's change is read from its forge whole, as a unified diff,
// and kept: a front-end asks for it a file at a time. It is kept by
// the head it was read at, so it never goes stale; a push to the pull
// request reads it again.

// keptDiffs is how many pull requests' changes are kept, the last read.
const keptDiffs = 8

type keptDiff struct {
	key   string
	files map[string]*protocol.Diff
}

var diffs struct {
	sync.Mutex
	kept []keptDiff // the last read last
}

// PullDiff is one file's diff in pull request n of the repository at root,
// at head, the commit the asker saw the pull request at.
func PullDiff(ctx context.Context, root string, n int64, head, path string) (*protocol.Diff, error) {
	key := root + "\x00" + strconv.FormatInt(n, 10) + "\x00" + head
	diffs.Lock()
	i := slices.IndexFunc(diffs.kept, func(k keptDiff) bool { return k.key == key })
	var files map[string]*protocol.Diff
	if i >= 0 {
		files = diffs.kept[i].files
	}
	diffs.Unlock()
	if files == nil {
		b, err := of(ctx, root)
		if err != nil {
			return nil, err
		}
		text, err := b.diff(ctx, root, n)
		if err != nil {
			return nil, err
		}
		files = ParseDiff(text)
		diffs.Lock()
		diffs.kept = append(diffs.kept, keptDiff{key, files})
		if len(diffs.kept) > keptDiffs {
			diffs.kept = slices.Delete(diffs.kept, 0, len(diffs.kept)-keptDiffs)
		}
		diffs.Unlock()
	}
	if d, ok := files[path]; ok {
		return d, nil
	}
	return nil, fmt.Errorf("pull request #%d does not change %s", n, path)
}

func (g *github) diff(ctx context.Context, _ string, n int64) (string, error) {
	out, err := githubCall(ctx, http.MethodGet, githubAPI+g.path(fmt.Sprintf("/pulls/%d", n)), "application/vnd.github.v3.diff", nil)
	return string(out), err
}

// ParseDiff reads a unified diff of many files, as git diff writes it,
// into each file's diff by its new path, a deleted file's by its old.
func ParseDiff(text string) map[string]*protocol.Diff {
	out := map[string]*protocol.Diff{}
	for _, d := range gitref.ParseUnifiedDiff(text) {
		out[d.Path] = d
	}
	return out
}

// CutDiff is the start of a unified diff, at most most bytes of it, cut
// at the start of a file's diff or else of a hunk's where one falls past
// its first half; else at a line's end; and whether it was cut.
func CutDiff(diff string, most int) (string, bool) {
	if len(diff) <= most {
		return diff, false
	}
	n := max(most, 0)
	for n > 0 && !utf8.RuneStart(diff[n]) {
		n--
	}
	head := diff[:n]
	for _, mark := range []string{"\ndiff --git ", "\n@@ "} {
		if i := strings.LastIndex(head, mark); i > len(head)/2 {
			return head[:i+1], true
		}
	}
	if i := strings.LastIndexByte(head, '\n'); i > 0 {
		return head[:i+1], true
	}
	return head, true
}

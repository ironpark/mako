package gitops

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A checkpoint is a shadow commit of a work tree: its tracked files and its
// untracked ones that are not ignored, as they were, made with an index of
// its own so that the repository's index, HEAD and stashes stay as they are.
// A turn's checkpoint is under checkpointRefs, by session; what a restore
// found, to undo it with, is under restoreRefs, scoped by worktree so
// linked worktrees never list or restore each other's pre-restore
// snapshots. Both are under refs/mako/, which the history does not list nor
// fingerprint.
const (
	makoRefs       = "refs/mako/"
	checkpointRefs = makoRefs + "checkpoints/" // <session>/<key>
	restoreRefs    = makoRefs + "pre-restore/" // <worktree>/<key>
)

// checkpointLocks serializes CaptureSnapshot and RestoreSnapshot per work
// tree (keyed by canonical git dir) so concurrent operations never race on
// work tree mutations or ref pruning.
var (
	checkpointLocksMu sync.Mutex
	checkpointLocks   = map[string]*sync.Mutex{}
)

func lockWorktree(gitDir string) func() {
	key := canonicalPath(gitDir)
	checkpointLocksMu.Lock()
	mu := checkpointLocks[key]
	if mu == nil {
		mu = &sync.Mutex{}
		checkpointLocks[key] = mu
	}
	checkpointLocksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func canonicalPath(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	return clean
}

// worktreeKey hashes the worktree's own git directory (.git or
// .git/worktrees/<name>) so linked worktrees keep their pre-restore
// snapshots isolated while subfolders of the same worktree share them.
func worktreeKey(gitDir string) string {
	sum := sha256.Sum256([]byte(canonicalPath(gitDir)))
	return hex.EncodeToString(sum[:8])
}

// worktreeGitDir returns the worktree's absolute git directory for root, or
// ErrNoWorkTree when root is outside any git work tree. Other git errors
// (such as dubious ownership or permission failures) are returned as-is.
func worktreeGitDir(ctx context.Context, root string) (string, error) {
	where, err := gitOut(ctx, root, nil, "rev-parse", "--is-inside-work-tree", "--absolute-git-dir")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "not a git repository") || strings.Contains(lower, "must be run in a work tree") {
			return "", fmt.Errorf("checkpoint: %w", ErrNoWorkTree)
		}
		return "", fmt.Errorf("checkpoint: %w", err)
	}
	inside, gitDir, ok := strings.Cut(strings.TrimRight(string(where), "\r\n"), "\n")
	inside = strings.TrimSpace(inside)
	gitDir = strings.TrimRight(gitDir, "\r")
	if !ok || inside != "true" || gitDir == "" || strings.Contains(gitDir, "\n") {
		return "", fmt.Errorf("checkpoint: %w", ErrNoWorkTree)
	}
	return gitDir, nil
}

// The kinds of checkpoint.
const (
	CheckpointTurn       = "turn"        // the work tree as a turn of the agent's found it
	CheckpointPreRestore = "pre-restore" // the work tree as a restore found it
)

// What is kept: a session's newest turns, the repository's newest restores,
// and of either nothing older than checkpointMaxAge. Their objects go with
// the repository's next gc. Tests change them.
var (
	maxTurnCheckpoints    = 100
	maxRestoreCheckpoints = 20
	checkpointMaxAge      = 30 * 24 * time.Hour
)

// checkpointSubject starts a checkpoint commit's message, which goes on
// with its fields as name=value.
const checkpointSubject = "mako checkpoint"

// ErrNoWorkTree is what a capture of a folder that is no git work tree
// fails with.
var ErrNoWorkTree = errors.New("not a git work tree")

// CheckpointEntry is one checkpoint, as ListCheckpoints finds it.
type CheckpointEntry = gitref.CheckpointEntry

// Checkpoint is what a capture is of: the session and its turn's prompt,
// as PromptKey has it, for a turn.
type Checkpoint struct {
	Kind    string
	Session string
	Prompt  string
}

// PromptKey is what a turn's checkpoint knows of the words the turn started
// with: enough to find the turn by them, "" for none.
func PromptKey(text string) string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if text == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:8])
}

// gitEnvOut is gitOut with extraEnv set too.
func gitEnvOut(ctx context.Context, root string, extraEnv []string, stdin []byte, args ...string) ([]byte, error) {
	cmd := gitCommand(ctx, root, stdin, args)
	cmd.Env = append(cmd.Env, extraEnv...)
	return outputOf(cmd)
}

// checkpointEnv is git's environment for work on the temporary index at
// index: commits made there are mako's.
func checkpointEnv(index string) []string {
	return []string{
		"GIT_INDEX_FILE=" + index,
		"GIT_AUTHOR_NAME=mako",
		"GIT_AUTHOR_EMAIL=checkpoint@mako.local",
		"GIT_COMMITTER_NAME=mako",
		"GIT_COMMITTER_EMAIL=checkpoint@mako.local",
	}
}

// tempIndex is a path for an index of its own, in a folder removed with
// done.
func tempIndex() (index string, done func(), err error) {
	dir, err := os.MkdirTemp("", "mako-checkpoint-*")
	if err != nil {
		return "", nil, err
	}
	return filepath.Join(dir, "index"), func() { _ = os.RemoveAll(dir) }, nil
}

// CaptureSnapshot commits the work tree at root, whole, as a checkpoint of
// cp's kind, and keeps it under its ref, dropping those no longer kept. A
// turn's checkpoint needs its session.
func CaptureSnapshot(ctx context.Context, root string, cp Checkpoint) (CheckpointEntry, error) {
	if strings.TrimSpace(root) == "" {
		return CheckpointEntry{}, errors.New("checkpoint: no folder")
	}
	sid := ""
	switch cp.Kind {
	case CheckpointTurn:
		if sid = sessionRefPart(cp.Session); sid == "" {
			return CheckpointEntry{}, errors.New("checkpoint: no session")
		}
	case CheckpointPreRestore:
	default:
		return CheckpointEntry{}, fmt.Errorf("checkpoint: unknown kind %q", cp.Kind)
	}
	gitDir, err := worktreeGitDir(ctx, root)
	if err != nil {
		return CheckpointEntry{}, err
	}
	unlock := lockWorktree(gitDir)
	defer unlock()
	e, err := captureCommit(ctx, root, gitDir, cp)
	if err != nil {
		return CheckpointEntry{}, err
	}
	if err := publishCheckpoint(ctx, root, gitDir, sid, e); err != nil {
		return CheckpointEntry{}, err
	}
	return e, nil
}

// captureCommit builds the shadow commit object for root without updating
// any ref or pruning yet. Caller holds the worktree lock.
func captureCommit(ctx context.Context, root, gitDir string, cp Checkpoint) (CheckpointEntry, error) {
	index, done, err := tempIndex()
	if err != nil {
		return CheckpointEntry{}, err
	}
	defer done()
	// The real index, copied, tells git which files are as they were, which
	// it then need not read again.
	if err := copyFile(filepath.Join(gitDir, "index"), index); err != nil && !errors.Is(err, os.ErrNotExist) {
		return CheckpointEntry{}, fmt.Errorf("checkpoint: %w", err)
	}
	env := checkpointEnv(index)
	top, err := worktreeTop(ctx, root)
	if err != nil {
		return CheckpointEntry{}, fmt.Errorf("checkpoint: %w", err)
	}
	if _, err := gitEnvOut(ctx, top, env, nil, "add", "-u"); err != nil {
		return CheckpointEntry{}, fmt.Errorf("checkpoint add -u: %w", cmp.Or(ctx.Err(), err))
	}
	untracked, err := gitOut(ctx, top, nil, "--no-optional-locks", "ls-files", "--others", "--exclude-standard", "--full-name", "-z", "--", ":/")
	if err != nil {
		return CheckpointEntry{}, fmt.Errorf("checkpoint ls-files: %w", cmp.Or(ctx.Err(), err))
	}
	var smallUntracked, largeUntracked []string
	if rootHandle, rerr := os.OpenRoot(top); rerr == nil {
		defer rootHandle.Close()
		for p := range strings.SplitSeq(string(untracked), "\x00") {
			if p == "" {
				continue
			}
			name := filepath.FromSlash(p)
			if !filepath.IsLocal(name) {
				continue
			}
			info, lerr := rootHandle.Lstat(name)
			if lerr != nil || info.IsDir() {
				continue
			}
			if info.Mode().IsRegular() && info.Size() > maxCounted {
				largeUntracked = append(largeUntracked, p)
			} else {
				smallUntracked = append(smallUntracked, p)
			}
		}
	}
	const addChunk = 400
	stagePaths := func(paths []string) error {
		for i := 0; i < len(paths); i += addChunk {
			batch := paths[i:min(i+addChunk, len(paths))]
			args := append([]string{"--literal-pathspecs", "add", "--"}, batch...)
			if _, err := gitEnvOut(ctx, top, env, nil, args...); err != nil {
				return err
			}
		}
		return nil
	}
	if err := stagePaths(smallUntracked); err != nil {
		return CheckpointEntry{}, fmt.Errorf("checkpoint add: %w", cmp.Or(ctx.Err(), err))
	}
	cmpTreeBytes, err := gitEnvOut(ctx, top, env, nil, "write-tree")
	if err != nil {
		return CheckpointEntry{}, fmt.Errorf("checkpoint write-tree: %w", cmp.Or(ctx.Err(), err))
	}
	cmpTree := strings.TrimSpace(string(cmpTreeBytes))
	fullTree := cmpTree
	if len(largeUntracked) > 0 {
		if err := stagePaths(largeUntracked); err != nil {
			return CheckpointEntry{}, fmt.Errorf("checkpoint add large: %w", cmp.Or(ctx.Err(), err))
		}
		fullTreeBytes, err := gitEnvOut(ctx, top, env, nil, "write-tree")
		if err != nil {
			return CheckpointEntry{}, fmt.Errorf("checkpoint write-tree: %w", cmp.Or(ctx.Err(), err))
		}
		fullTree = strings.TrimSpace(string(fullTreeBytes))
	}
	now := time.Now().UnixMilli()
	wtKey := worktreeKey(gitDir)
	rl := headReflogCount(gitDir)
	subject := fmt.Sprintf("%s kind=%s time=%d wt=%s rl=%d", checkpointSubject, cp.Kind, now, wtKey, rl)
	if len(largeUntracked) > 0 && checkHash(cmpTree) == nil {
		subject += " cmp=" + cmpTree
	}
	if key := strings.TrimSpace(cp.Prompt); cp.Kind == CheckpointTurn && key != "" && !strings.ContainsFunc(key, unicode.IsSpace) {
		subject += " prompt=" + key
	}
	args := []string{"commit-tree", "--no-gpg-sign", fullTree, "-m", subject}
	hasHead, err := repoHasHead(ctx, root)
	if err != nil {
		return CheckpointEntry{}, fmt.Errorf("checkpoint: %w", err)
	}
	if hasHead {
		args = append(args, "-p", "HEAD")
	}
	commit, err := gitEnvOut(ctx, root, env, nil, args...)
	if err != nil {
		return CheckpointEntry{}, fmt.Errorf("checkpoint commit-tree: %w", cmp.Or(ctx.Err(), err))
	}
	e := CheckpointEntry{Kind: cp.Kind, Commit: strings.TrimSpace(string(commit)), SessionID: cp.Session, WorktreeKey: wtKey, CreatedAt: now}
	if cp.Kind == CheckpointTurn {
		e.Prompt = strings.TrimSpace(cp.Prompt)
	} else {
		e.SessionID = ""
	}
	if err := checkHash(e.Commit); err != nil {
		return CheckpointEntry{}, fmt.Errorf("checkpoint commit-tree: %w", err)
	}
	e.Key = fmt.Sprintf("%d-%s", now, short(e.Commit))
	return e, nil
}

// publishCheckpoint writes e's ref under refs/mako/ and prunes old entries.
// Caller holds the worktree lock.
func publishCheckpoint(ctx context.Context, root, gitDir, sid string, e CheckpointEntry) error {
	ref := restoreRefs + worktreeKey(gitDir) + "/" + e.Key
	if e.Kind == CheckpointTurn {
		ref = checkpointRefs + sid + "/" + e.Key
	}
	if _, err := gitOut(ctx, root, nil, "update-ref", ref, e.Commit); err != nil {
		return fmt.Errorf("checkpoint update-ref: %w", cmp.Or(ctx.Err(), err))
	}
	// A prune that fails leaves more kept than need be, which the next
	// capture's prune takes up: the checkpoint is made.
	_ = pruneCheckpoints(ctx, root, time.Now(), ref)
	return nil
}

// short is a commit's hash as a message names it.
func short(hash string) string { return hash[:min(len(hash), 12)] }

// copyFile copies the file at from to a new file at to.
func copyFile(from, to string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return err
	}
	return dst.Close()
}

// sessionRefPart is a session's ID as an element of a ref, "" for none:
// a daemon's IDs are hex, kept as they are, and anything else that ref
// names cannot hold is refused.
func sessionRefPart(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || strings.HasPrefix(id, ".") || strings.HasPrefix(id, "-") || strings.ContainsFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
	}) {
		return ""
	}
	return id
}

// checkpointRef is one checkpoint's ref and what its commit's subject says.
type checkpointRef struct {
	Ref      string
	Worktree string // worktreeKey for CheckpointPreRestore refs
	CheckpointEntry
}

// readCheckpoints lists the checkpoints under the refs prefixes name.
func readCheckpoints(ctx context.Context, root string, prefixes ...string) ([]checkpointRef, error) {
	out, err := gitOut(ctx, root, nil, append([]string{"for-each-ref", "--format=%(refname)%00%(objectname)%00%(contents:subject)"}, prefixes...)...)
	if err != nil {
		return nil, cmp.Or(ctx.Err(), err)
	}
	var list []checkpointRef
	for line := range strings.SplitSeq(string(out), "\n") {
		f := strings.Split(line, "\x00")
		if len(f) != 3 {
			continue
		}
		c := checkpointRef{Ref: f[0], Commit: f[1]}
		rest, ok := strings.CutPrefix(f[2], checkpointSubject+" ")
		if !ok {
			continue // not mako's
		}
		for field := range strings.FieldsSeq(rest) {
			name, value, _ := strings.Cut(field, "=")
			switch name { // its kind is its ref's
			case "time":
				c.CreatedAt, _ = strconv.ParseInt(value, 10, 64)
			case "prompt":
				c.Prompt = value
			case "wt":
				c.WorktreeKey = value
			}
		}
		switch {
		case strings.HasPrefix(c.Ref, restoreRefs):
			tail := strings.TrimPrefix(c.Ref, restoreRefs)
			if wt, key, hasWT := strings.Cut(tail, "/"); hasWT {
				c.Worktree, c.Key = wt, key
				if c.WorktreeKey == "" {
					c.WorktreeKey = wt
				}
			} else {
				c.Key = tail
			}
			c.Kind = CheckpointPreRestore
		case strings.HasPrefix(c.Ref, checkpointRefs):
			c.SessionID, c.Key, _ = strings.Cut(strings.TrimPrefix(c.Ref, checkpointRefs), "/")
			c.Kind = CheckpointTurn
		default:
			continue
		}
		if c.CreatedAt == 0 {
			ms, _, _ := strings.Cut(c.Key, "-")
			c.CreatedAt, _ = strconv.ParseInt(ms, 10, 64)
		}
		list = append(list, c)
	}
	// Newest first; the key, which starts with the time, settles a tie.
	slices.SortFunc(list, func(a, b checkpointRef) int {
		return cmp.Or(cmp.Compare(b.CreatedAt, a.CreatedAt), strings.Compare(b.Key, a.Key))
	})
	return list, nil
}

// pruneCheckpoints drops the checkpoints of root no longer kept, as of now,
// but never keep, the ref of one just made.
func pruneCheckpoints(ctx context.Context, root string, now time.Time, keep string) error {
	list, err := readCheckpoints(ctx, root, checkpointRefs, restoreRefs)
	if err != nil {
		return err
	}
	oldest := now.Add(-checkpointMaxAge).UnixMilli()
	kept := map[string]int{} // bucketed by turn session or pre-restore worktree
	var drop strings.Builder
	for _, c := range list { // newest first
		limit := maxTurnCheckpoints
		bucket := "turn:" + c.SessionID
		if c.Kind == CheckpointPreRestore {
			limit = maxRestoreCheckpoints
			bucket = "pre-restore:" + c.Worktree
		}
		if c.Ref == keep || (c.CreatedAt >= oldest && kept[bucket] < limit) {
			kept[bucket]++
			continue
		}
		fmt.Fprintf(&drop, "delete %s\x00%s\x00", c.Ref, c.Commit)
	}
	return deleteRefs(ctx, root, drop.String())
}

// deleteRefs runs update-ref's NUL-delimited commands, if any, at once.
func deleteRefs(ctx context.Context, root, commands string) error {
	if commands == "" {
		return nil
	}
	_, err := gitOut(ctx, root, []byte(commands), "update-ref", "--stdin", "-z")
	return err
}

// DeleteCheckpoints drops the turn checkpoints of a session, as when it is
// closed for good. What restores found stays: another session may undo one.
func DeleteCheckpoints(ctx context.Context, root, sessionID string) error {
	sid := sessionRefPart(sessionID)
	if sid == "" {
		return nil
	}
	list, err := readCheckpoints(ctx, root, checkpointRefs+sid+"/")
	if err != nil {
		return err
	}
	var drop strings.Builder
	for _, c := range list {
		fmt.Fprintf(&drop, "delete %s\x00%s\x00", c.Ref, c.Commit)
	}
	return deleteRefs(ctx, root, drop.String())
}

// ListCheckpoints lists the checkpoints of the session's turns, and what
// restores of root's work tree found, newest first.
func ListCheckpoints(ctx context.Context, root, sessionID string) ([]CheckpointEntry, error) {
	gitDir, err := worktreeGitDir(ctx, root)
	if err != nil {
		return nil, err
	}
	prefixes := []string{restoreRefs + worktreeKey(gitDir) + "/"}
	if sid := sessionRefPart(sessionID); sid != "" {
		prefixes = append(prefixes, checkpointRefs+sid+"/")
	}
	refs, err := readCheckpoints(ctx, root, prefixes...)
	if err != nil {
		return nil, err
	}
	list := make([]CheckpointEntry, len(refs))
	for i, c := range refs {
		list[i] = c.CheckpointEntry
	}
	return list, nil
}

// treeChange is a path a restore changes: to remove, or to write from the
// checkpoint, which the work tree's snapshot may not have (Added).
type treeChange struct {
	Path   string
	Remove bool
	Added  bool
}

// gitlinkMode is a submodule's mode in a tree, which a restore leaves be.
const gitlinkMode = "160000"

// RestoreSnapshot puts the files at root, and under it, back as the
// checkpoint commit has them, leaving HEAD, the index and ignored files as
// they are. It captures the work tree first, as a pre-restore checkpoint
// it returns, and changes nothing if it cannot.
func RestoreSnapshot(ctx context.Context, root, commit string) (CheckpointEntry, error) {
	sha, err := commitArg(strings.TrimSpace(commit))
	if err != nil {
		return CheckpointEntry{}, err
	}
	gitDir, err := worktreeGitDir(ctx, root)
	if err != nil {
		return CheckpointEntry{}, err
	}
	unlock := lockWorktree(gitDir)
	defer unlock()
	if _, err := gitOut(ctx, root, nil, "cat-file", "-e", sha+"^{commit}"); err != nil {
		return CheckpointEntry{}, fmt.Errorf("checkpoint %s not found: %w", sha, cmp.Or(ctx.Err(), err))
	}
	// Build the safety commit before mutating anything, but hold off on
	// publishing its ref/pruning until restorable checks pass so a refused
	// restore never leaves a phantom pre-restore ref or evicts a real one.
	safety, err := captureCommit(ctx, root, gitDir, Checkpoint{Kind: CheckpointPreRestore})
	if err != nil {
		return CheckpointEntry{}, fmt.Errorf("restore: no safety snapshot, so nothing was restored: %w", err)
	}
	// The safety snapshot is the work tree as it is: what differs from the
	// checkpoint is all a restore writes or removes.
	changes, err := restoreChanges(ctx, root, safety.Commit, sha)
	if err != nil {
		return CheckpointEntry{}, err
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return CheckpointEntry{}, err
	}
	defer dir.Close()
	removed := map[string]bool{}
	var write []string
	for _, c := range changes {
		if c.Remove {
			removed[c.Path] = true
		} else {
			write = append(write, c.Path)
		}
	}
	// Nothing is changed when what is in the way of a file to write is in
	// neither snapshot, as an ignored file is: the restore would lose it.
	for _, c := range changes {
		if !c.Remove {
			if err := restorable(dir, c, removed); err != nil {
				return CheckpointEntry{}, err
			}
		}
	}
	if err := publishCheckpoint(ctx, root, gitDir, "", safety); err != nil {
		return CheckpointEntry{}, fmt.Errorf("restore: no safety snapshot, so nothing was restored: %w", err)
	}
	for _, c := range changes {
		if !c.Remove {
			continue
		}
		if err := dir.Remove(filepath.FromSlash(c.Path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return safety, fmt.Errorf("restore: %w (the work tree as it was is in safety snapshot %s)", err, short(safety.Commit))
		}
		removeEmptyParents(dir, c.Path)
	}
	if len(write) == 0 {
		return safety, nil
	}
	index, done, err := tempIndex()
	if err != nil {
		return safety, err
	}
	defer done()
	env := checkpointEnv(index)
	if _, err := gitEnvOut(ctx, root, env, nil, "read-tree", sha); err != nil {
		return safety, fmt.Errorf("restore read-tree: %w", cmp.Or(ctx.Err(), err))
	}
	// Paths are read relative to root, as the changes are.
	if _, err := gitEnvOut(ctx, root, env, []byte(strings.Join(write, "\x00")+"\x00"), "checkout-index", "-f", "-z", "--stdin"); err != nil {
		return safety, fmt.Errorf("restore checkout-index: %w (the work tree as it was is in safety snapshot %s)", cmp.Or(ctx.Err(), err), short(safety.Commit))
	}
	return safety, nil
}

// restoreChanges is what differs between the work tree's snapshot from
// and the checkpoint to, at root and under it, by paths relative to root.
func restoreChanges(ctx context.Context, root, from, to string) ([]treeChange, error) {
	out, err := gitOut(ctx, root, nil, "diff-tree", "-r", "-z", "--no-renames", "--relative", "--raw", from, to)
	if err != nil {
		return nil, fmt.Errorf("restore diff-tree: %w", cmp.Or(ctx.Err(), err))
	}
	var changes []treeChange
	fields := strings.Split(string(out), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		meta, p := strings.Fields(strings.TrimPrefix(fields[i], ":")), fields[i+1]
		if len(meta) != 5 || inWorkTree(p) != nil || p == "" || hasDotGitSegment(p) {
			return nil, fmt.Errorf("restore: cannot read the change %q of %q", fields[i], p)
		}
		if meta[0] == gitlinkMode || meta[1] == gitlinkMode {
			continue
		}
		changes = append(changes, treeChange{Path: p, Remove: meta[4] == "D", Added: meta[4] == "A"})
	}
	return changes, nil
}

// removedSameFile reports whether p (or a case-only alias of p on a
// case-insensitive filesystem that resolves to the same os.FileInfo) is
// scheduled for removal before write.
func removedSameFile(dir *os.Root, p string, info os.FileInfo, removed map[string]bool) bool {
	if removed[p] {
		return true
	}
	if info == nil {
		return false
	}
	for r := range removed {
		if !strings.EqualFold(r, p) {
			continue
		}
		if rInfo, err := dir.Lstat(filepath.FromSlash(r)); err == nil && os.SameFile(info, rInfo) {
			return true
		}
	}
	return false
}

// restorable refuses to write c's file over what is in its way, if that
// is in no snapshot and not removed first: an ignored file, or a folder
// with one left in it.
func restorable(dir *os.Root, c treeChange, removed map[string]bool) error {
	var at string
	for seg := range strings.SplitSeq(c.Path, "/") {
		at = path.Join(at, seg)
		info, err := dir.Lstat(filepath.FromSlash(at))
		switch {
		case errors.Is(err, os.ErrNotExist):
			return nil
		case err != nil:
			return fmt.Errorf("restore: %w", err)
		case removedSameFile(dir, at, info, removed):
			return nil // gone before the file is written
		case at != c.Path && info.IsDir() && info.Mode()&os.ModeSymlink == 0:
			continue
		case at != c.Path:
			return fmt.Errorf("restore: %s is in the way of %s, and in no snapshot; move it away first", at, c.Path)
		case info.IsDir():
			if left := fileLeftIn(dir, at, removed); left != "" {
				return fmt.Errorf("restore: %s would replace folder %s, which holds %s; move it away first", c.Path, at, left)
			}
		case c.Added:
			// The work tree's snapshot does not have it: it is ignored.
			return fmt.Errorf("restore: %s is in the way, and in no snapshot; move it away first", c.Path)
		}
	}
	return nil
}

// fileLeftIn is a file under folder p of dir that is not removed, "" for
// none.
func fileLeftIn(dir *os.Root, p string, removed map[string]bool) string {
	f, err := dir.Open(filepath.FromSlash(p))
	if err != nil {
		return p
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		return p
	}
	for _, e := range entries {
		name := path.Join(p, e.Name())
		switch {
		case e.IsDir():
			if left := fileLeftIn(dir, name, removed); left != "" {
				return left
			}
		default:
			if removed[name] {
				continue
			}
			if info, err := dir.Lstat(filepath.FromSlash(name)); err == nil && removedSameFile(dir, name, info, removed) {
				continue
			}
			return name
		}
	}
	return ""
}

// removeEmptyParents removes the folders p was in that it left empty, up to
// the root.
func removeEmptyParents(dir *os.Root, p string) {
	for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
		if dir.Remove(filepath.FromSlash(d)) != nil {
			return // not empty, or gone
		}
	}
}

// runCheckpointOp runs the checkpoint operations; Message names the
// session.
func runCheckpointOp(ctx context.Context, op, root, commit, session string) (string, error) {
	switch op {
	case protocol.GitOpRestoreCheckpoint:
		safety, err := RestoreSnapshot(ctx, root, commit)
		if err != nil {
			return "", err
		}
		raw, err := json.Marshal(safety)
		return string(raw), err
	case protocol.GitOpListCheckpoints:
		list, err := ListCheckpoints(ctx, root, session)
		if err != nil {
			return "", err
		}
		raw, err := json.Marshal(list)
		return string(raw), err
	}
	return "", fmt.Errorf("unknown git operation %q", op)
}

// WorktreeKey returns the stable hash key identifying root's worktree git directory.
func WorktreeKey(ctx context.Context, root string) (string, error) {
	gitDir, err := worktreeGitDir(ctx, root)
	if err != nil {
		return "", err
	}
	return worktreeKey(gitDir), nil
}

// FindCheckpoint looks up metadata for checkpoint commit sha (from refs/mako/
// or, if pruned/passed directly, from the commit's subject line).
func FindCheckpoint(ctx context.Context, root, sha string) (CheckpointEntry, bool, error) {
	sha = strings.TrimSpace(sha)
	if err := checkHash(sha); err != nil {
		return CheckpointEntry{}, false, err
	}
	// Verify object type is a commit (rejecting trees, blobs, and tags).
	objType, err := gitOut(ctx, root, nil, "--no-optional-locks", "cat-file", "-t", sha)
	if err != nil || strings.TrimSpace(string(objType)) != "commit" {
		return CheckpointEntry{}, false, nil
	}
	refs, err := readCheckpoints(ctx, root, checkpointRefs, restoreRefs)
	if err == nil {
		for _, r := range refs {
			if r.Commit == sha {
				return r.CheckpointEntry, true, nil
			}
		}
	}
	out, err := gitOut(ctx, root, nil, "--no-optional-locks", "show", "-s", "--format=%s", sha)
	if err != nil {
		return CheckpointEntry{}, false, nil
	}
	subj := strings.TrimSpace(string(out))
	rest, ok := strings.CutPrefix(subj, checkpointSubject+" ")
	if !ok {
		// Refuse ordinary commits that lack the mako checkpoint marker.
		return CheckpointEntry{}, false, nil
	}
	entry := CheckpointEntry{Commit: sha}
	for field := range strings.FieldsSeq(rest) {
		name, value, _ := strings.Cut(field, "=")
		switch name {
		case "kind":
			entry.Kind = value
		case "time":
			entry.CreatedAt, _ = strconv.ParseInt(value, 10, 64)
		case "prompt":
			entry.Prompt = value
		case "wt":
			entry.WorktreeKey = value
		}
	}
	if entry.Kind != CheckpointTurn && entry.Kind != CheckpointPreRestore {
		return CheckpointEntry{}, false, nil
	}
	return entry, true, nil
}

// CheckpointBelongsToSession reports whether sha is a recorded turn checkpoint
// under refs/mako/checkpoints/<sessionID>/ in root.
func CheckpointBelongsToSession(ctx context.Context, root, sessionID, sha string) (bool, error) {
	sid := sessionRefPart(sessionID)
	if sid == "" {
		return false, nil
	}
	if err := checkHash(sha); err != nil {
		return false, err
	}
	refs, err := readCheckpoints(ctx, root, checkpointRefs+sid+"/")
	if err != nil {
		return false, err
	}
	for _, r := range refs {
		if r.Commit == sha {
			return true, nil
		}
	}
	return false, nil
}

// LatestTurnCheckpoint returns the newest turn checkpoint for sessionID in root
// matching root's worktree key (when tagged), or ok=false if none exists.
func LatestTurnCheckpoint(ctx context.Context, root, sessionID string) (CheckpointEntry, bool, error) {
	sid := sessionRefPart(sessionID)
	if sid == "" {
		return CheckpointEntry{}, false, nil
	}
	gitDir, err := worktreeGitDir(ctx, root)
	if err != nil {
		return CheckpointEntry{}, false, err
	}
	wantWT := worktreeKey(gitDir)
	refs, err := readCheckpoints(ctx, root, checkpointRefs+sid+"/")
	if err != nil {
		return CheckpointEntry{}, false, err
	}
	for _, r := range refs {
		if r.WorktreeKey != "" && r.WorktreeKey != wantWT {
			continue
		}
		return r.CheckpointEntry, true, nil
	}
	return CheckpointEntry{}, false, nil
}

// ValidateCheckpointWorktree verifies that entry's WorktreeKey (when present)
// matches root's canonical git directory so a linked worktree's checkpoint can
// never be diffed against another worktree.
func ValidateCheckpointWorktree(ctx context.Context, root string, entry CheckpointEntry) error {
	if entry.WorktreeKey == "" {
		return nil
	}
	got, err := WorktreeKey(ctx, root)
	if err != nil {
		return err
	}
	if entry.WorktreeKey != got {
		return errors.New("checkpoint belongs to a different worktree")
	}
	return nil
}

// safeSnapshotPrefix returns read-only git flags that prevent snapshot index
// staging from invoking repository hooks, fsmonitor daemons, or external
// clean/smudge/process filters.
func safeSnapshotPrefix(ctx context.Context, top string) []string {
	args := []string{
		"--no-optional-locks",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
	}
	out, err := gitOut(ctx, top, nil, "--no-optional-locks", "config", "--name-only", "--get-regexp", `^filter\..*\.(clean|process|smudge)$`)
	if err != nil || len(out) == 0 {
		return args
	}
	seen := map[string]bool{}
	for line := range strings.SplitSeq(string(out), "\n") {
		key := strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(key, "filter.")
		if !ok {
			continue
		}
		lastDot := strings.LastIndexByte(rest, '.')
		if lastDot <= 0 {
			continue
		}
		name := rest[:lastDot]
		if seen[name] {
			continue
		}
		seen[name] = true
		args = append(args,
			"-c", "filter."+name+".clean=",
			"-c", "filter."+name+".process=",
			"-c", "filter."+name+".smudge=",
			"-c", "filter."+name+".required=false",
		)
	}
	return args
}

// comparisonBaseline returns the filtered comparison tree SHA stored in a
// checkpoint commit's subject (when oversized untracked files were present at
// capture time so C and T apply the same inclusion rule), or fromCommit itself.
func comparisonBaseline(ctx context.Context, top, fromCommit string) string {
	out, err := gitOut(ctx, top, nil, "--no-optional-locks", "show", "-s", "--format=%s", fromCommit)
	if err != nil {
		return fromCommit
	}
	rest, ok := strings.CutPrefix(strings.TrimSpace(string(out)), checkpointSubject+" ")
	if !ok {
		return fromCommit
	}
	for field := range strings.FieldsSeq(rest) {
		if k, v, ok := strings.Cut(field, "="); ok && k == "cmp" {
			if checkHash(v) == nil {
				return v
			}
		}
	}
	return fromCommit
}

// WorktreeSnapshotTree computes a temporary tree object T representing root's
// current work tree (tracked changes + non-ignored untracked files <= 4 MiB)
// using a temporary index seeded from .git/index so the real index is untouched.
func WorktreeSnapshotTree(ctx context.Context, root string) (string, error) {
	gitDir, err := worktreeGitDir(ctx, root)
	if err != nil {
		return "", err
	}
	top, err := worktreeTop(ctx, root)
	if err != nil {
		return "", err
	}
	index, done, err := tempIndex()
	if err != nil {
		return "", err
	}
	defer done()
	if err := copyFile(filepath.Join(gitDir, "index"), index); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("snapshot index: %w", err)
	}
	env := checkpointEnv(index)
	safe := safeSnapshotPrefix(ctx, top)
	// Stage tracked modifications and deletions across the entire worktree.
	// Avoid passing ":/" here because git add -u -- :/ errors on unborn repos
	// with zero tracked files; top is already the worktree root.
	addUArgs := append(slices.Clone(safe), "add", "-u")
	if _, err := gitEnvOut(ctx, top, env, nil, addUArgs...); err != nil {
		return "", fmt.Errorf("snapshot add -u: %w", cmp.Or(ctx.Err(), err))
	}
	// List non-ignored untracked files, skipping regular files > 4 MiB so giant
	// build artifacts never bloat .git/objects or blow timeouts.
	untracked, err := gitOut(ctx, top, nil, "--no-optional-locks", "ls-files", "--others", "--exclude-standard", "--full-name", "-z", "--", ":/")
	if err != nil {
		return "", fmt.Errorf("snapshot ls-files: %w", cmp.Or(ctx.Err(), err))
	}
	var addPaths []string
	if rootHandle, rerr := os.OpenRoot(top); rerr == nil {
		defer rootHandle.Close()
		for p := range strings.SplitSeq(string(untracked), "\x00") {
			if p == "" {
				continue
			}
			name := filepath.FromSlash(p)
			if !filepath.IsLocal(name) {
				continue
			}
			info, err := rootHandle.Lstat(name)
			if err != nil || info.IsDir() {
				continue
			}
			if info.Mode().IsRegular() && info.Size() > maxCounted {
				continue
			}
			addPaths = append(addPaths, p)
		}
	}
	const addChunk = 400
	for i := 0; i < len(addPaths); i += addChunk {
		batch := addPaths[i:min(i+addChunk, len(addPaths))]
		args := append(slices.Clone(safe), "--literal-pathspecs", "add", "--")
		args = append(args, batch...)
		if _, err := gitEnvOut(ctx, top, env, nil, args...); err != nil {
			return "", fmt.Errorf("snapshot add untracked: %w", cmp.Or(ctx.Err(), err))
		}
	}
	writeArgs := append(slices.Clone(safe), "write-tree")
	treeBytes, err := gitEnvOut(ctx, top, env, nil, writeArgs...)
	if err != nil {
		return "", fmt.Errorf("snapshot write-tree: %w", cmp.Or(ctx.Err(), err))
	}
	tree := strings.TrimSpace(string(treeBytes))
	if err := checkHash(tree); err != nil {
		return "", fmt.Errorf("snapshot write-tree: %w", err)
	}
	return tree, nil
}

// CheckpointChanges computes the changed files between checkpoint commit
// fromCommit and toTreeOrCommit (or a freshly computed WorktreeSnapshotTree
// when toTreeOrCommit is empty), plus any divergence warning.
func CheckpointChanges(ctx context.Context, root, fromCommit, toTreeOrCommit string, createdAtMs int64) (*protocol.GitScopedChangesResult, error) {
	return CheckpointChangesIn(ctx, root, fromCommit, toTreeOrCommit, createdAtMs, strings.TrimSpace(toTreeOrCommit) == "", "")
}

// CheckpointChangesIn is CheckpointChanges with an explicit liveCompare flag
// (so divergence checks still run when a precomputed snapshot tree T is passed)
// and an optional literal repo-relative pathPrefix restriction.
func CheckpointChangesIn(ctx context.Context, root, fromCommit, toTreeOrCommit string, createdAtMs int64, liveCompare bool, pathPrefix string) (*protocol.GitScopedChangesResult, error) {
	if err := cmp.Or(checkHash(fromCommit), inWorkTree(pathPrefix)); err != nil {
		return nil, err
	}
	top, err := worktreeTop(ctx, root)
	if err != nil {
		return nil, err
	}
	baseTree := comparisonBaseline(ctx, top, fromCommit)
	target := strings.TrimSpace(toTreeOrCommit)
	if target != "" {
		if err := checkHash(target); err != nil {
			return nil, err
		}
		if !liveCompare {
			target = comparisonBaseline(ctx, top, target)
		}
	} else {
		liveCompare = true
		target, err = WorktreeSnapshotTree(ctx, top)
		if err != nil {
			return nil, err
		}
	}
	diffTree := func(format string) ([]byte, error) {
		args := []string{"--no-optional-locks"}
		if pathPrefix != "" {
			args = append(args, "--literal-pathspecs")
		}
		args = append(args, "diff-tree", "-r", "-M", "-z", format, baseTree, target)
		if pathPrefix != "" {
			args = append(args, "--", pathPrefix)
		}
		return gitOut(ctx, top, nil, args...)
	}
	var (
		nums    []byte
		numsErr error
		warn    string
	)
	doneNums := make(chan struct{})
	go func() { defer close(doneNums); nums, numsErr = diffTree("--numstat") }()
	doneWarn := make(chan struct{})
	go func() {
		defer close(doneWarn)
		if liveCompare {
			warn = detectCheckpointDivergence(ctx, top, fromCommit, createdAtMs)
		}
	}()
	names, err := diffTree("--name-status")
	<-doneNums
	<-doneWarn
	if err = cmp.Or(err, numsErr); err != nil {
		return nil, err
	}
	out := &protocol.GitScopedChangesResult{
		Root:              top,
		Branch:            Branch(top),
		DiffScope:         protocol.DiffScopeLatestTurn,
		Files:             treeChanges(string(names), string(nums)),
		Checkpoint:        fromCommit,
		ScopeWarning:      warn,
		HasTurnCheckpoint: true,
	}
	if createdAtMs > 0 {
		out.CheckpointTime = protocol.Time(time.UnixMilli(createdAtMs))
	}
	return out, nil
}

// headReflogCount returns the number of lines currently in gitDir/logs/HEAD
// (0 when reflogs are disabled or absent).
func headReflogCount(gitDir string) int {
	b, err := os.ReadFile(filepath.Join(gitDir, "logs", "HEAD"))
	if err != nil || len(b) == 0 {
		return 0
	}
	n := strings.Count(string(b), "\n")
	if b[len(b)-1] != '\n' {
		n++
	}
	return n
}

// checkpointReflogCount extracts rl=<n> from a checkpoint commit's subject,
// returning (-1, false) when absent (legacy checkpoints).
func checkpointReflogCount(ctx context.Context, root, commit string) (int, bool) {
	out, err := gitOut(ctx, root, nil, "--no-optional-locks", "show", "-s", "--format=%s", commit)
	if err != nil {
		return -1, false
	}
	rest, ok := strings.CutPrefix(strings.TrimSpace(string(out)), checkpointSubject+" ")
	if !ok {
		return -1, false
	}
	for field := range strings.FieldsSeq(rest) {
		if k, v, ok := strings.Cut(field, "="); ok && k == "rl" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				return n, true
			}
		}
	}
	return -1, false
}

// detectCheckpointDivergence checks whether HEAD moved via a non-commit
// operation (pull, merge, rebase, checkout, reset) since the turn checkpoint
// was captured, falling back to commit ancestry when the reflog is disabled or
// stale.
func detectCheckpointDivergence(ctx context.Context, root, fromCommit string, createdAtMs int64) string {
	var parentSHA, headSHA string
	if pBytes, err := gitOut(ctx, root, nil, "--no-optional-locks", "rev-parse", "--verify", "-q", fromCommit+"^"); err == nil {
		parentSHA = strings.TrimSpace(string(pBytes))
	}
	if hBytes, err := gitOut(ctx, root, nil, "--no-optional-locks", "rev-parse", "--verify", "-q", "HEAD"); err == nil {
		headSHA = strings.TrimSpace(string(hBytes))
	}

	// 1. Scan the worktree's HEAD reflog directly (<gitDir>/logs/HEAD) so we get
	// exact reflog timestamps and operation subjects without committer-date skew.
	// Only trust the reflog as authoritative when its tail entry matches current
	// HEAD (i.e. reflog logging did not stop advancing).
	if gitDir, err := worktreeGitDir(ctx, root); err == nil {
		if raw, err := os.ReadFile(filepath.Join(gitDir, "logs", "HEAD")); err == nil && len(raw) > 0 {
			lines := strings.Split(strings.TrimRight(string(raw), "\r\n"), "\n")
			if len(lines) > 0 && lines[0] != "" {
				tailNew, _, _, tailOK := parseReflogLine(lines[len(lines)-1])
				if tailOK && (headSHA == "" || tailNew == headSHA) {
					rl, hasRL := checkpointReflogCount(ctx, root, fromCommit)
					startIdx := -1
					if hasRL && rl <= len(lines) {
						startIdx = rl
					} else if !hasRL && createdAtMs > 0 {
						cutoffSec := createdAtMs / 1000
						startIdx = len(lines)
						for i, line := range slices.Backward(lines) {
							_, ts, _, ok := parseReflogLine(line)
							if !ok || ts < cutoffSec {
								break
							}
							startIdx = i
						}
					}
					if startIdx >= 0 {
						for i := len(lines) - 1; i >= startIdx; i-- {
							_, _, subj, ok := parseReflogLine(lines[i])
							if !ok {
								continue
							}
							if op := reflogDivergenceOp(subj); op != "" {
								return fmt.Sprintf("History changed (%s) since this turn started; diff may include unrelated changes.", op)
							}
						}
						return ""
					}
				}
			}
		}
	}

	// 2. Fallback when reflog is disabled, empty, or stale: check ancestry of C^
	// (or a single amend on top of C^^) against HEAD. Parentless root C (unborn
	// HEAD at checkpoint time) is handled cleanly without error.
	if parentSHA == "" {
		return "" // unborn root checkpoint: no parent to diverge from
	}
	if _, err := gitOut(ctx, root, nil, "--no-optional-locks", "merge-base", "--is-ancestor", parentSHA, "HEAD"); err == nil {
		return ""
	}
	// Check C^^ (single amend on top of C^): require HEAD != C^^ so resetting
	// backwards to C^^ is reported as divergence rather than treated as an amend.
	if gpBytes, err := gitOut(ctx, root, nil, "--no-optional-locks", "rev-parse", "--verify", "-q", fromCommit+"^^"); err == nil {
		gp := strings.TrimSpace(string(gpBytes))
		if gp != "" && headSHA != "" && headSHA != gp {
			if _, err := gitOut(ctx, root, nil, "--no-optional-locks", "merge-base", "--is-ancestor", gp, "HEAD"); err == nil {
				return ""
			}
		}
	}
	return "HEAD diverged since this turn started; diff may include unrelated changes."
}

// parseReflogLine parses one line of .git/logs/HEAD:
// "<old> <new> <name> <<email>> <unix_sec> <tz>\t<subject>".
func parseReflogLine(line string) (newSHA string, ts int64, subject string, ok bool) {
	meta, subj, found := strings.Cut(line, "\t")
	if !found {
		return "", 0, "", false
	}
	fields := strings.Fields(meta)
	if len(fields) < 4 {
		return "", 0, "", false
	}
	sec, err := strconv.ParseInt(fields[len(fields)-2], 10, 64)
	if err != nil {
		return "", 0, "", false
	}
	return fields[1], sec, strings.TrimSpace(subj), true
}

// reflogDivergenceOp returns a human-readable operation name when a HEAD reflog
// subject represents a history divergence (whitelisting normal commits/amends).
func reflogDivergenceOp(subj string) string {
	s := strings.ToLower(strings.TrimSpace(subj))
	if s == "" {
		return ""
	}
	// Whitelist normal commits and amends made during a turn.
	if strings.HasPrefix(s, "commit:") || strings.HasPrefix(s, "commit (initial):") || strings.HasPrefix(s, "commit (amend):") {
		return ""
	}
	switch {
	case strings.HasPrefix(s, "pull"):
		return "pull"
	case strings.HasPrefix(s, "merge"):
		return "merge"
	case strings.HasPrefix(s, "rebase"):
		return "rebase"
	case strings.HasPrefix(s, "checkout: moving"):
		return "branch switch"
	case strings.HasPrefix(s, "reset:"):
		return "reset"
	}
	return ""
}

// CheckpointDiff returns one file's unified diff from checkpoint commit
// fromCommit to the current work tree (or toCommit when non-empty).
func CheckpointDiff(ctx context.Context, root, fromCommit, toCommit, p, from string) (*protocol.Diff, error) {
	if err := cmp.Or(checkHash(fromCommit), inWorkTree(p), inWorkTree(from)); err != nil {
		return nil, err
	}
	top, err := worktreeTop(ctx, root)
	if err != nil {
		return nil, err
	}
	baseTree := comparisonBaseline(ctx, top, fromCommit)
	old := blob(ctx, top, baseTree, cmp.Or(from, p))
	var cur string
	if toCommit = strings.TrimSpace(toCommit); toCommit != "" {
		if err := checkHash(toCommit); err != nil {
			return nil, err
		}
		cur = blob(ctx, top, comparisonBaseline(ctx, top, toCommit), p)
	} else {
		cur, _ = diskContent(top, p)
	}
	out := &protocol.Diff{
		Path:       p,
		DiffScope:  protocol.DiffScopeLatestTurn,
		Checkpoint: fromCommit,
	}
	if Binary(old) || Binary(cur) {
		out.Binary = true
		return out, nil
	}
	out.Lines, out.Truncated = unified(old, cur)
	return out, nil
}

// worktreeTop returns the canonical top-level work tree directory for root.
func worktreeTop(ctx context.Context, root string) (string, error) {
	out, err := gitOut(ctx, root, nil, "--no-optional-locks", "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	top := strings.TrimSpace(string(out))
	if top == "" {
		return "", ErrNoWorkTree
	}
	return top, nil
}

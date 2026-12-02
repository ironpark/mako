package gitops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A stack is branches each of which starts where the one below it ends, a
// pull request of each into the one below: the bottom's into a base, as
// main. Restacking moves each onto the one below it as that one is now,
// bottom first, so that a change low in the stack, or the base moving on,
// reaches the branches above.

// maxStack bounds the branches one restack moves.
const maxStack = 16

// StackTimeout bounds what moves a stack, one branch or pull request after
// another: a restack, a stack_merge. The daemon gives them this, not the
// bound of one git operation.
const StackTimeout = 5 * time.Minute

// stackBaseKey is the config key, under branch.<name>, of the commit a
// restack last put a branch on: where its own commits start, which the
// next restack replays from when the one below has been rewritten since.
const stackBaseKey = "mako-stack-base"

// restack rebases r.Branches, bottom first, each onto the one below it and
// the bottom onto r.Branch, a remote one fetched first. Each brings only
// its own commits, those since where it starts on the one below: the
// commit a restack last put it on, else the fork point by the reflog, as
// git rebase finds it, else their merge base, the latest of these. With
// r.Force each branch of the stack its remote has otherwise is pushed to
// its namesake there, with a lease on what the remote had before the
// restack, once the work tree has taken that in. The branch checked out is
// checked out again but for a conflict, which leaves a rebase under way,
// its branch checked out, and says which, for continue or abort to end and
// a restack again to go on from. An error says what was done before it.
func restack(ctx context.Context, r *protocol.GitRun) (string, error) {
	root := r.GetRoot()
	branches := r.GetBranches()
	if len(branches) == 0 || len(branches) > maxStack {
		return "", fmt.Errorf("a stack is 1 to %d branches", maxStack)
	}
	base := strings.TrimSpace(r.GetBranch())
	if base == "" || strings.HasPrefix(base, "-") {
		return "", errors.New("no base for the stack named")
	}
	for i, b := range branches {
		if _, err := branchArg(ctx, root, b); err != nil {
			return "", err
		}
		if _, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", "refs/heads/"+b); err != nil {
			return "", fmt.Errorf("there is no branch %s here", b)
		}
		if b == base || slices.Contains(branches[:i], b) {
			return "", fmt.Errorf("%s is in the stack twice", b)
		}
	}
	if op := Operation(ctx, root); op != "" {
		return "", fmt.Errorf("a %s is under way: continue or abort it first", op)
	}
	if err := checkStackFree(ctx, root, branches); err != nil {
		return "", err
	}
	if changed, err := gitOut(ctx, root, nil, "status", "--porcelain", "--untracked-files=no"); err != nil {
		return "", err
	} else if len(strings.TrimSpace(string(changed))) > 0 {
		return "", errors.New("the work tree has changes: commit or stash them before restacking")
	}
	if remote, name, ok := remoteBranch(ctx, root, base); ok {
		out, err := run(ctx, root, nil, "fetch", "--no-tags", remote, name)
		if err != nil {
			return out, err
		}
	}
	if _, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", base+"^{commit}"); err != nil {
		return "", fmt.Errorf("there is no %s here to stack on", base)
	}

	// Where each starts, and was, and what its remote had, before any moves.
	below := append([]string{base}, branches[:len(branches)-1]...)
	starts := make([]string, len(branches))
	guessed := make([]bool, len(branches))
	tips := make([]string, len(branches))
	for i, b := range branches {
		start, sure, err := stackStart(ctx, root, below[i], b)
		if err != nil {
			return "", err
		}
		// The base, a trunk, is not rewritten as a stack's branches are.
		starts[i], guessed[i] = start, !sure && i > 0
		tips[i] = revParse(ctx, root, "refs/heads/"+b)
	}
	var pushes []stackPush
	if r.GetForce() {
		var err error
		if pushes, err = planPushes(ctx, root, branches, tips); err != nil {
			return "", err
		}
	}

	back, _ := gitOut(ctx, root, nil, "symbolic-ref", "--quiet", "--short", "HEAD")
	detached := ""
	if len(back) == 0 {
		head, err := gitOut(ctx, root, nil, "rev-parse", "HEAD")
		if err != nil {
			return "", err
		}
		detached = strings.TrimSpace(string(head))
	}
	// checkBack checks out again what was, in a context of its own: the
	// asker's may be done.
	checkBack := func() error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if b := strings.TrimSpace(string(back)); b != "" {
			_, err := run(ctx, root, nil, "switch", "--ignore-other-worktrees", b)
			return err
		}
		if detached != "" {
			_, err := run(ctx, root, nil, "switch", "--detach", detached)
			return err
		}
		return nil
	}

	var log []string
	moved := 0
	for i, b := range branches {
		onto := revParse(ctx, root, below[i])
		// No ref of another branch is moved along, nor changes stashed:
		// the restack moves the stack's branches alone.
		out, err := run(ctx, root, nil, "-c", "rebase.updateRefs=false", "-c", "rebase.autoStash=false",
			"rebase", "--onto", below[i], starts[i], b)
		if err != nil {
			if Operation(ctx, root) == "rebase" {
				log = append(log, fmt.Sprintf("Stopped at %s, onto %s: resolve its conflicts and continue, then restack again for the rest.", b, below[i]))
				return strings.Join(append(log, out), "\n"), stepsErr(log, lastLinesOf(out, 6))
			}
			if back := checkBack(); back != nil {
				log = append(log, "Could not check out again what was: "+back.Error())
			}
			return strings.Join(append(log, out), "\n"), stepsErr(log, err.Error())
		}
		_, _ = gitOut(ctx, root, nil, "config", "branch."+b+"."+stackBaseKey, onto)
		if revParse(ctx, root, "refs/heads/"+b) != tips[i] {
			moved++
			line := fmt.Sprintf("Moved %s onto %s.", b, below[i])
			if guessed[i] {
				line += fmt.Sprintf(" Where it starts on %s was worked out from their common history: check that it brought none of %s's old commits.", below[i], below[i])
			}
			log = append(log, line)
		}
	}
	if err := checkBack(); err != nil {
		return strings.Join(log, "\n"), stepsErr(log, err.Error())
	}
	if moved == 0 {
		log = append(log, "The stack is up to date.")
	}
	for _, p := range pushes {
		if p.why != "" {
			log = append(log, p.why)
			continue
		}
		if revParse(ctx, root, "refs/heads/"+p.branch) == p.lease {
			continue // the remote has it
		}
		dst := "refs/heads/" + p.branch
		out, err := run(ctx, root, nil, "push", "--force-with-lease="+dst+":"+p.lease, p.remote, "refs/heads/"+p.branch+":"+dst)
		if err != nil {
			return strings.Join(append(log, out), "\n"), stepsErr(log, fmt.Sprintf("cannot push %s: %v", p.branch, err))
		}
		log = append(log, fmt.Sprintf("Pushed %s.", p.branch))
	}
	return strings.Join(log, "\n"), nil
}

// stackStart is where branch b's own commits start on below: the latest
// of the commit a restack last put it on, the fork point by below's
// reflog, and their merge base, each an ancestor of b; sure is false when
// only the merge base was had and b is not on below as it is, which may
// be below rewritten since b was made, its old commits taken for b's.
func stackStart(ctx context.Context, root, below, b string) (start string, sure bool, err error) {
	mb, err := gitOut(ctx, root, nil, "merge-base", below, b)
	if err != nil {
		return "", false, fmt.Errorf("%s and %s have nothing in common", below, b)
	}
	start = strings.TrimSpace(string(mb))
	tip := revParse(ctx, root, below+"^{commit}")
	sure = start == tip
	var candidates []string
	if saved, err := gitOut(ctx, root, nil, "config", "--get", "branch."+b+"."+stackBaseKey); err == nil {
		candidates = append(candidates, strings.TrimSpace(string(saved)))
	}
	if fork, err := gitOut(ctx, root, nil, "merge-base", "--fork-point", below, b); err == nil {
		candidates = append(candidates, strings.TrimSpace(string(fork)))
	}
	for _, c := range candidates {
		if !hashPattern.MatchString(c) || !isAncestor(ctx, root, c, b) {
			continue
		}
		sure = true
		if isAncestor(ctx, root, start, c) {
			start = c
		}
	}
	return start, sure, nil
}

// isAncestor says whether commit a is b or an ancestor of it.
func isAncestor(ctx context.Context, root, a, b string) bool {
	_, err := gitOut(ctx, root, nil, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

// checkStackFree refuses a stack one of whose branches another work tree
// has checked out, which git will not rebase here.
func checkStackFree(ctx context.Context, root string, branches []string) error {
	out, err := gitOut(ctx, root, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return err
	}
	top, _ := gitOut(ctx, root, nil, "rev-parse", "--show-toplevel")
	here := strings.TrimSpace(string(top))
	tree := ""
	for line := range strings.Lines(string(out)) {
		line = strings.TrimRight(line, "\r\n")
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			tree = p
			continue
		}
		ref, ok := strings.CutPrefix(line, "branch refs/heads/")
		if ok && slices.Contains(branches, ref) && !samePath(tree, here) {
			return fmt.Errorf("%s is checked out in %s: switch it away there first", ref, tree)
		}
	}
	return nil
}

// stackPush is a branch of a stack to push after a restack: to its
// namesake on remote, leased on what the remote had of it before, ""
// for none; or why it is not pushed.
type stackPush struct {
	branch, remote, lease, why string
}

// planPushes is where each branch is pushed to after a restack, checked
// before any moves: each to its namesake, the pull request's branch, on
// the remote it pushes to. It refuses a remote that has commits of a
// branch the work tree never took in, which a forced push would lose.
func planPushes(ctx context.Context, root string, branches, tips []string) ([]stackPush, error) {
	var out []stackPush
	for i, b := range branches {
		remote := gitConfig(ctx, root, "branch."+b+".pushRemote")
		if remote == "" {
			remote = gitConfig(ctx, root, "remote.pushDefault")
		}
		if remote == "" {
			remote = gitConfig(ctx, root, "branch."+b+".remote")
		}
		if remote == "" || remote == "." {
			out = append(out, stackPush{branch: b, why: b + " has no remote to push to."})
			continue
		}
		lease := revParse(ctx, root, "refs/remotes/"+remote+"/"+b)
		if lease != "" && lease != tips[i] && !isAncestor(ctx, root, lease, tips[i]) && !inReflog(ctx, root, b, lease) {
			return nil, fmt.Errorf("%s/%s has commits %s has not taken in: pull them into %s first", remote, b, b, b)
		}
		out = append(out, stackPush{branch: b, remote: remote, lease: lease})
	}
	return out, nil
}

// inReflog says whether branch b was ever at commit c here.
func inReflog(ctx context.Context, root, b, c string) bool {
	out, err := gitOut(ctx, root, nil, "log", "-g", "--format=%H", "refs/heads/"+b, "--")
	if err != nil {
		return false
	}
	return slices.Contains(strings.Fields(string(out)), c)
}

// gitConfig is key's value in the repository's config, "" when unset.
func gitConfig(ctx context.Context, root, key string) string {
	out, err := gitOut(ctx, root, nil, "config", "--get", key)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// stepsErr is an error saying what was done before it, steps, and then
// what went wrong: across a peer's reply, which an error loses the
// output of, the steps reach the asker still.
func stepsErr(steps []string, failed string) error {
	return errors.New(strings.TrimSpace(strings.Join(append(slices.Clone(steps), failed), "\n")))
}

// lastLinesOf is the last n lines of text.
func lastLinesOf(text string, n int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return strings.Join(lines[max(len(lines)-n, 0):], "\n")
}

// remoteBranch splits ref when it is a remote's branch, as origin/main.
func remoteBranch(ctx context.Context, root, ref string) (remote, name string, ok bool) {
	remote, name, ok = strings.Cut(ref, "/")
	if !ok || name == "" {
		return "", "", false
	}
	if _, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", "refs/remotes/"+ref); err != nil {
		return "", "", false
	}
	remotes, err := gitOut(ctx, root, nil, "remote")
	if err != nil || !slices.Contains(strings.Fields(string(remotes)), remote) {
		return "", "", false
	}
	return remote, name, true
}

// revParse is the commit rev names, "" for none.
func revParse(ctx context.Context, root, rev string) string {
	out, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", rev)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

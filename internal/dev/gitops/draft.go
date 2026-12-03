package gitops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	// DraftPerFileBudget caps the diff bytes included for any single file so
	// one large change cannot starve smaller files.
	DraftPerFileBudget = 4 * 1024
	// DraftTotalBudget caps total diff bytes collected for a commit or PR draft.
	DraftTotalBudget = 24 * 1024
	// draftStatBudget caps diff --stat output in PR draft context.
	draftStatBudget = 4 * 1024
	// draftRecentCommits is the number of recent commit subjects included for style.
	draftRecentCommits = 5
	// draftMaxPRCommits caps commit subjects listed for a PR draft.
	draftMaxPRCommits = 50
)

var excludedLockfiles = map[string]bool{
	"package-lock.json": true,
	"pnpm-lock.yaml":    true,
	"yarn.lock":         true,
	"go.sum":            true,
	"cargo.lock":        true,
}

// IsExcludedDraftPath reports whether a repository-relative path must never
// have its diff content sent to a text-generation model (sensitive secrets,
// private keys, credentials, lockfiles, or generated artifacts).
func IsExcludedDraftPath(relPath string) bool {
	p := strings.ToLower(path.Clean(filepath.ToSlash(strings.TrimSpace(relPath))))
	if p == "" || p == "." {
		return true
	}
	base := path.Base(p)
	// Sensitive files.
	if strings.HasPrefix(base, ".env") ||
		strings.HasSuffix(base, ".pem") ||
		strings.HasSuffix(base, ".key") ||
		strings.HasSuffix(base, ".p12") ||
		strings.HasSuffix(base, ".pfx") ||
		strings.HasPrefix(base, "id_rsa") ||
		strings.HasPrefix(base, "id_ed25519") ||
		strings.Contains(p, "credentials") {
		return true
	}
	// Lockfiles and generated artifacts.
	if excludedLockfiles[base] ||
		strings.HasSuffix(base, ".pb.go") ||
		strings.HasSuffix(base, ".min.js") {
		return true
	}
	return false
}

// CollectDraftContext gathers hardened diff/log context for kind ("commit" or "pr").
func CollectDraftContext(ctx context.Context, dir, kind, base string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "commit":
		return CollectCommitDraftContext(ctx, dir)
	case "pr":
		return CollectPRDraftContext(ctx, dir, base)
	default:
		return "", fmt.Errorf("unknown draft kind %q (want commit or pr)", kind)
	}
}

// CollectCommitDraftContext gathers hardened diff and history context mirroring
// what git commit will commit (staged changes when staged files exist, else
// working-tree changes), with untracked files listed by filename only and
// sensitive/generated files excluded. Refuses when MERGE_MSG exists.
func CollectCommitDraftContext(ctx context.Context, dir string) (string, error) {
	root, gitDir, err := resolveRepoAndGitDir(ctx, dir)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(gitDir, "MERGE_MSG")); err == nil {
		return "", errors.New("a merge is in progress (MERGE_MSG exists); edit or use the merge message directly")
	}

	stagedNames, err := gitNameList(ctx, root, "diff", "--cached", "--name-only", "-z", "--no-ext-diff", "--no-textconv")
	if err != nil {
		return "", err
	}

	staged := len(stagedNames) > 0
	var diffFiles []string
	var untracked []string
	if staged {
		diffFiles = stagedNames
	} else {
		wtNames, err := gitNameList(ctx, root, "diff", "--name-only", "-z", "--no-ext-diff", "--no-textconv")
		if err != nil {
			return "", err
		}
		diffFiles = wtNames
		untracked, _ = gitNameList(ctx, root, "ls-files", "--others", "--exclude-standard", "-z")
	}

	if len(diffFiles) == 0 && len(untracked) == 0 {
		return "", errors.New("no uncommitted changes to describe")
	}

	var out strings.Builder
	if recent := recentCommitSubjects(ctx, root, draftRecentCommits); len(recent) > 0 {
		out.WriteString("Recent commit subjects (for style):\n")
		for _, subj := range recent {
			out.WriteString("- ")
			out.WriteString(subj)
			out.WriteByte('\n')
		}
		out.WriteByte('\n')
	}

	if staged {
		out.WriteString("Scope: staged changes\n")
	} else {
		out.WriteString("Scope: working-tree changes\n")
	}

	var omitted []string
	var safeUntracked []string
	for _, u := range untracked {
		if IsExcludedDraftPath(u) {
			omitted = append(omitted, u)
		} else {
			safeUntracked = append(safeUntracked, u)
		}
	}
	if len(safeUntracked) > 0 {
		out.WriteString("\nUntracked files (filenames only):\n")
		for _, u := range safeUntracked {
			out.WriteString("- ")
			out.WriteString(u)
			out.WriteByte('\n')
		}
	}

	diffBudget := DraftTotalBudget
	var diffBuf strings.Builder
	var skippedBudget []string
	for _, f := range diffFiles {
		if IsExcludedDraftPath(f) {
			omitted = append(omitted, f)
			continue
		}
		if diffBudget <= 0 {
			skippedBudget = append(skippedBudget, f)
			continue
		}
		args := []string{"diff", "--no-ext-diff", "--no-textconv"}
		if staged {
			args = append(args, "--cached")
		}
		args = append(args, "--", f)
		raw, err := gitOut(ctx, root, nil, args...)
		if err != nil || len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		limit := min(DraftPerFileBudget, diffBudget)
		chunk := clipDraftBytes(string(raw), limit)
		diffBuf.WriteString(chunk)
		if !strings.HasSuffix(chunk, "\n") {
			diffBuf.WriteByte('\n')
		}
		diffBudget -= len(chunk)
	}

	if len(omitted) > 0 {
		out.WriteString("\nExcluded sensitive/generated files (diff omitted):\n")
		for _, f := range omitted {
			out.WriteString("- ")
			out.WriteString(f)
			out.WriteByte('\n')
		}
	}
	if len(skippedBudget) > 0 {
		out.WriteString("\nAdditional changed files (diff budget reached):\n")
		for _, f := range skippedBudget {
			out.WriteString("- ")
			out.WriteString(f)
			out.WriteByte('\n')
		}
	}
	if diffBuf.Len() > 0 {
		out.WriteString("\nDiff:\n")
		out.WriteString(diffBuf.String())
	}
	return strings.TrimSpace(out.String()), nil
}

// CollectPRDraftContext gathers commits, diff stat, and bounded hardened diffs
// for <merge-base>..HEAD against the resolved base branch.
func CollectPRDraftContext(ctx context.Context, dir, base string) (string, error) {
	root, _, err := resolveRepoAndGitDir(ctx, dir)
	if err != nil {
		return "", err
	}
	baseRef, baseLabel, err := resolvePRBaseRef(ctx, root, base)
	if err != nil {
		return "", err
	}
	mbOut, err := gitOut(ctx, root, nil, "merge-base", baseRef, "HEAD")
	if err != nil {
		return "", fmt.Errorf("cannot find merge-base between %s and HEAD: %w", baseLabel, err)
	}
	mergeBase := strings.TrimSpace(string(mbOut))
	if mergeBase == "" {
		return "", fmt.Errorf("empty merge-base for %s", baseLabel)
	}
	rangeSpec := mergeBase + "..HEAD"

	commitsOut, _ := gitOut(ctx, root, nil, "log", "--no-merges", fmt.Sprintf("-n%d", draftMaxPRCommits), "--pretty=format:%h %s", rangeSpec)
	if len(bytes.TrimSpace(commitsOut)) == 0 {
		commitsOut, _ = gitOut(ctx, root, nil, "log", fmt.Sprintf("-n%d", draftMaxPRCommits), "--pretty=format:%h %s", rangeSpec)
	}
	statOut, _ := gitOut(ctx, root, nil, "diff", "--stat", "--no-ext-diff", "--no-textconv", rangeSpec)
	files, err := gitNameList(ctx, root, "diff", "--name-only", "-z", "--no-ext-diff", "--no-textconv", rangeSpec)
	if err != nil {
		return "", err
	}
	if len(bytes.TrimSpace(commitsOut)) == 0 && len(files) == 0 {
		return "", fmt.Errorf("no commits or file changes between %s and HEAD", baseLabel)
	}

	var out strings.Builder
	curBranch := Branch(root)
	fmt.Fprintf(&out, "Branch: %s -> %s\n", curBranch, baseLabel)
	if c := strings.TrimSpace(string(commitsOut)); c != "" {
		out.WriteString("\nCommits:\n")
		out.WriteString(c)
		out.WriteByte('\n')
	}
	if st := strings.TrimSpace(string(statOut)); st != "" {
		out.WriteString("\nDiff stat:\n")
		out.WriteString(clipDraftBytes(st, draftStatBudget))
		out.WriteByte('\n')
	}

	diffBudget := DraftTotalBudget
	var diffBuf strings.Builder
	var omitted []string
	var skippedBudget []string
	for _, f := range files {
		if IsExcludedDraftPath(f) {
			omitted = append(omitted, f)
			continue
		}
		if diffBudget <= 0 {
			skippedBudget = append(skippedBudget, f)
			continue
		}
		raw, err := gitOut(ctx, root, nil, "diff", "--no-ext-diff", "--no-textconv", rangeSpec, "--", f)
		if err != nil || len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		limit := min(DraftPerFileBudget, diffBudget)
		chunk := clipDraftBytes(string(raw), limit)
		diffBuf.WriteString(chunk)
		if !strings.HasSuffix(chunk, "\n") {
			diffBuf.WriteByte('\n')
		}
		diffBudget -= len(chunk)
	}
	if len(omitted) > 0 {
		out.WriteString("\nExcluded sensitive/generated files (diff omitted):\n")
		for _, f := range omitted {
			out.WriteString("- ")
			out.WriteString(f)
			out.WriteByte('\n')
		}
	}
	if len(skippedBudget) > 0 {
		out.WriteString("\nAdditional changed files (diff budget reached):\n")
		for _, f := range skippedBudget {
			out.WriteString("- ")
			out.WriteString(f)
			out.WriteByte('\n')
		}
	}
	if diffBuf.Len() > 0 {
		out.WriteString("\nDiff:\n")
		out.WriteString(diffBuf.String())
	}
	return strings.TrimSpace(out.String()), nil
}

func resolveRepoAndGitDir(ctx context.Context, dir string) (root, gitDir string, err error) {
	topOut, err := gitOut(ctx, dir, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", fmt.Errorf("not a git repository: %w", err)
	}
	root = strings.TrimSpace(string(topOut))
	gdOut, err := gitOut(ctx, root, nil, "rev-parse", "--git-dir")
	if err != nil {
		return "", "", err
	}
	gitDir = strings.TrimSpace(string(gdOut))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(root, gitDir)
	}
	return root, gitDir, nil
}

func resolvePRBaseRef(ctx context.Context, root, base string) (ref, label string, err error) {
	b := strings.TrimSpace(base)
	if b != "" {
		if strings.HasPrefix(b, "-") {
			return "", "", fmt.Errorf("invalid base branch %q", b)
		}
		for _, cand := range []string{b, "origin/" + b} {
			if _, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", cand+"^{commit}"); err == nil {
				return cand, b, nil
			}
		}
		return "", "", fmt.Errorf("base branch %q not found", b)
	}
	def := RemoteDefaultBranch(root, "origin")
	cands := []string{}
	if def != "" {
		cands = append(cands, "origin/"+def, def)
	}
	cands = append(cands, "origin/main", "main", "origin/master", "master")
	for _, cand := range cands {
		if _, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", cand+"^{commit}"); err == nil {
			label = strings.TrimPrefix(cand, "origin/")
			return cand, label, nil
		}
	}
	return "", "", errors.New("could not resolve base branch; specify a base branch explicitly")
}

func gitNameList(ctx context.Context, root string, args ...string) ([]string, error) {
	out, err := gitOut(ctx, root, nil, args...)
	if err != nil {
		return nil, err
	}
	var names []string
	for part := range bytes.SplitSeq(out, []byte{0}) {
		if len(part) == 0 {
			continue
		}
		names = append(names, string(part))
	}
	return names, nil
}

func recentCommitSubjects(ctx context.Context, root string, n int) []string {
	out, err := gitOut(ctx, root, nil, "log", fmt.Sprintf("-n%d", n), "--pretty=format:%s")
	if err != nil {
		return nil
	}
	var subjects []string
	for line := range strings.Lines(string(out)) {
		if s := strings.TrimSpace(line); s != "" {
			subjects = append(subjects, s)
		}
	}
	return subjects
}

func clipDraftBytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	const suffix = "\n... (truncated)"
	cut := maxBytes
	if cut > len(suffix) {
		cut -= len(suffix)
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + suffix
}

package gitops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	// DraftPerFileBudget caps the diff bytes included for any single file so
	// one large change cannot starve smaller files.
	DraftPerFileBudget = 4 * 1024
	// DraftTotalBudget caps total diff bytes collected for a commit or PR draft.
	DraftTotalBudget = 24 * 1024
	// draftStatBudget caps diff --stat output in PR draft context.
	draftStatBudget = 4 * 1024
	// draftListMaxItems bounds untracked/omitted/skipped file lists.
	draftListMaxItems = 50
	// draftListMaxBytes bounds total bytes spent on file lists.
	draftListMaxBytes = 2 * 1024
	// draftCommitsBudget caps commit subject list bytes.
	draftCommitsBudget = 4 * 1024
	// draftRecentCommits is the number of recent commit subjects included for style.
	draftRecentCommits = 5
	// draftMaxPRCommits caps commit subjects listed for a PR draft.
	draftMaxPRCommits = 50
)

// DraftOptions configures hardened commit or PR diff/log context collection.
type DraftOptions struct {
	Kind        string   `json:"kind"` // "commit" or "pr"
	Base        string   `json:"base,omitempty"`
	Paths       []string `json:"paths,omitempty"`
	Amend       bool     `json:"amend,omitempty"`
	ScopeSubdir string   `json:"scope_subdir,omitempty"`
}

// DraftContextResult is the bounded prompt context and resolved metadata
// returned by CollectDraftContextWithOptions.
type DraftContextResult struct {
	Context      string `json:"context"`
	ResolvedBase string `json:"resolved_base,omitempty"`
}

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

func runDraftContextOp(ctx context.Context, r *protocol.GitRun) (string, error) {
	var opts DraftOptions
	msg := strings.TrimSpace(r.GetMessage())
	if strings.HasPrefix(msg, "{") {
		if err := json.Unmarshal([]byte(msg), &opts); err != nil {
			return "", fmt.Errorf("invalid draft_context options: %w", err)
		}
	} else {
		opts.Kind = msg
	}
	if opts.Base == "" {
		opts.Base = r.GetBranch()
	}
	if len(opts.Paths) == 0 && len(r.GetPaths()) > 0 {
		opts.Paths = slices.Clone(r.GetPaths())
	}
	if !opts.Amend {
		opts.Amend = r.GetAmend()
	}
	res, err := CollectDraftContextWithOptions(ctx, r.GetRoot(), opts)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(res)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// CollectDraftContext gathers hardened diff/log context for kind ("commit" or "pr").
func CollectDraftContext(ctx context.Context, dir, kind, base string) (string, error) {
	res, err := CollectDraftContextWithOptions(ctx, dir, DraftOptions{Kind: kind, Base: base})
	if err != nil {
		return "", err
	}
	return res.Context, nil
}

// CollectDraftContextWithOptions gathers hardened diff/log context honoring
// selected paths, amend intent, and optional subfolder authorization scoping.
func CollectDraftContextWithOptions(ctx context.Context, dir string, opts DraftOptions) (DraftContextResult, error) {
	switch strings.ToLower(strings.TrimSpace(opts.Kind)) {
	case "commit":
		c, err := CollectCommitDraftContextWithOptions(ctx, dir, opts)
		return DraftContextResult{Context: c}, err
	case "pr":
		return CollectPRDraftContextWithOptions(ctx, dir, opts)
	default:
		return DraftContextResult{}, fmt.Errorf("unknown draft kind %q (want commit or pr)", opts.Kind)
	}
}

// CollectCommitDraftContext gathers hardened diff and history context for the
// working tree at dir with default options.
func CollectCommitDraftContext(ctx context.Context, dir string) (string, error) {
	return CollectCommitDraftContextWithOptions(ctx, dir, DraftOptions{Kind: "commit"})
}

// CollectCommitDraftContextWithOptions gathers hardened commit diff and history
// context representing what Commit will commit (honoring selected Paths, Amend,
// and ScopeSubdir without mutating the git index). Refuses when MERGE_MSG exists.
func CollectCommitDraftContextWithOptions(ctx context.Context, dir string, opts DraftOptions) (string, error) {
	root, gitDir, err := resolveRepoAndGitDir(ctx, dir)
	if err != nil {
		return "", err
	}
	scopeSubdir, err := cleanScopeSubdir(opts.ScopeSubdir)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(gitDir, "MERGE_MSG")); err == nil {
		return "", errors.New("a merge is in progress (MERGE_MSG exists); edit or use the merge message directly")
	}

	hasHead, err := repoHasHead(ctx, root)
	if err != nil {
		return "", err
	}
	if opts.Amend && !hasHead {
		return "", errors.New("cannot amend without an existing HEAD commit")
	}

	untrackedAll, err := gitNameList(ctx, root, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", err
	}
	untrackedSet := make(map[string]bool, len(untrackedAll))
	for _, u := range untrackedAll {
		untrackedSet[u] = true
	}

	var diffFiles []string
	var untracked []string
	var useCachedOnly bool
	var scopeLabel string

	if len(opts.Paths) > 0 {
		selected, err := normalizeDraftPaths(opts.Paths, scopeSubdir)
		if err != nil {
			return "", err
		}
		if opts.Amend {
			scopeLabel = "amend HEAD with selected paths"
		} else {
			scopeLabel = "selected paths"
		}
		for _, p := range selected {
			if untrackedSet[p] {
				untracked = append(untracked, p)
			} else {
				diffFiles = append(diffFiles, p)
			}
		}
		useCachedOnly = !hasHead
	} else if opts.Amend {
		// gitops.commit with Amend && len(Paths)==0 amends HEAD message only (--only).
		scopeLabel = "amend HEAD commit"
	} else {
		// Default commit (no explicit path filter): mirror staged if staged files exist
		// without unstaged tracked changes, or full pending changes vs HEAD.
		stagedNames, err := gitNameList(ctx, root, "--literal-pathspecs", "diff", "--cached", "--name-only", "-z", "--no-ext-diff", "--no-textconv")
		if err != nil {
			return "", err
		}
		stagedNames = filterPathsInSubdir(stagedNames, scopeSubdir)
		if !hasHead {
			diffFiles = stagedNames
			useCachedOnly = true
			scopeLabel = "staged changes"
		} else {
			wtNames, err := gitNameList(ctx, root, "--literal-pathspecs", "diff", "--name-only", "-z", "--no-ext-diff", "--no-textconv")
			if err != nil {
				return "", err
			}
			wtNames = filterPathsInSubdir(wtNames, scopeSubdir)
			if len(stagedNames) > 0 && len(wtNames) == 0 {
				diffFiles = stagedNames
				useCachedOnly = true
				scopeLabel = "staged changes"
			} else if len(stagedNames) > 0 {
				allNames, err := gitNameList(ctx, root, "--literal-pathspecs", "diff", "--name-only", "-z", "--no-ext-diff", "--no-textconv", "HEAD")
				if err != nil {
					return "", err
				}
				diffFiles = filterPathsInSubdir(allNames, scopeSubdir)
				untracked = filterPathsInSubdir(untrackedAll, scopeSubdir)
				scopeLabel = "staged and working-tree changes"
			} else {
				diffFiles = wtNames
				untracked = filterPathsInSubdir(untrackedAll, scopeSubdir)
				scopeLabel = "working-tree changes"
			}
		}
	}

	if !opts.Amend && len(diffFiles) == 0 && len(untracked) == 0 {
		return "", errors.New("no uncommitted changes to describe")
	}

	var out strings.Builder
	if recent := recentCommitSubjects(ctx, root, scopeSubdir, draftRecentCommits); len(recent) > 0 {
		out.WriteString("Recent commit subjects (for style):\n")
		writeBoundedLines(&out, recent, draftRecentCommits, draftCommitsBudget)
		out.WriteByte('\n')
	}

	fmt.Fprintf(&out, "Scope: %s\n", scopeLabel)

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
		writeBoundedLines(&out, safeUntracked, draftListMaxItems, draftListMaxBytes)
	}

	diffBudget := DraftTotalBudget
	var diffBuf strings.Builder
	var skippedBudget []string

	// When amending, include HEAD's existing commit message and its diff first.
	if opts.Amend && hasHead {
		headMsg, _, err := gitOutLimited(ctx, root, 2*1024, "show", "-s", "--format=%B", "HEAD")
		if err != nil {
			return "", fmt.Errorf("read HEAD commit message: %w", err)
		}
		if s := strings.TrimSpace(string(headMsg)); s != "" {
			out.WriteString("\nCurrent HEAD commit message (being amended):\n")
			out.WriteString(s)
			out.WriteByte('\n')
		}
		headFiles, err := headCommitFiles(ctx, root, scopeSubdir)
		if err != nil {
			return "", err
		}
		parentRef, hasParent := headParentRef(ctx, root)
		for _, f := range headFiles {
			if IsExcludedDraftPath(f) {
				omitted = append(omitted, f)
				continue
			}
			if diffBudget <= 0 {
				skippedBudget = append(skippedBudget, f)
				continue
			}
			limit := min(DraftPerFileBudget, diffBudget)
			var args []string
			if hasParent {
				args = []string{"--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv", parentRef, "HEAD", "--", f}
			} else {
				args = []string{"--literal-pathspecs", "diff-tree", "-p", "--root", "--no-ext-diff", "--no-textconv", "HEAD", "--", f}
			}
			raw, truncated, err := gitOutLimited(ctx, root, limit, args...)
			if err != nil {
				return "", fmt.Errorf("diff HEAD for %s: %w", f, err)
			}
			if len(bytes.TrimSpace(raw)) == 0 {
				continue
			}
			chunk := formatBoundedDiff(string(raw), truncated, limit)
			diffBuf.WriteString(chunk)
			if !strings.HasSuffix(chunk, "\n") {
				diffBuf.WriteByte('\n')
			}
			diffBudget -= len(chunk)
		}
	}

	// Collect pending tracked file diffs (using --literal-pathspecs and streaming cap).
	for _, f := range diffFiles {
		if IsExcludedDraftPath(f) {
			omitted = append(omitted, f)
			continue
		}
		if diffBudget <= 0 {
			skippedBudget = append(skippedBudget, f)
			continue
		}
		limit := min(DraftPerFileBudget, diffBudget)
		var args []string
		switch {
		case useCachedOnly:
			args = []string{"--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv", "--cached", "--", f}
		case hasHead:
			args = []string{"--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv", "HEAD", "--", f}
		default:
			args = []string{"--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv", "--", f}
		}
		raw, truncated, err := gitOutLimited(ctx, root, limit, args...)
		if err != nil {
			return "", fmt.Errorf("diff %s: %w", f, err)
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		chunk := formatBoundedDiff(string(raw), truncated, limit)
		diffBuf.WriteString(chunk)
		if !strings.HasSuffix(chunk, "\n") {
			diffBuf.WriteByte('\n')
		}
		diffBudget -= len(chunk)
	}

	if len(omitted) > 0 {
		out.WriteString("\nExcluded sensitive/generated files (diff omitted):\n")
		writeBoundedLines(&out, omitted, draftListMaxItems, draftListMaxBytes)
	}
	if len(skippedBudget) > 0 {
		out.WriteString("\nAdditional changed files (diff budget reached):\n")
		writeBoundedLines(&out, skippedBudget, draftListMaxItems, draftListMaxBytes)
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
	res, err := CollectPRDraftContextWithOptions(ctx, dir, DraftOptions{Kind: "pr", Base: base})
	if err != nil {
		return "", err
	}
	return res.Context, nil
}

// CollectPRDraftContextWithOptions gathers commits, diff stat, and bounded
// hardened diffs for <merge-base>..HEAD, returning the resolved base branch.
func CollectPRDraftContextWithOptions(ctx context.Context, dir string, opts DraftOptions) (DraftContextResult, error) {
	root, _, err := resolveRepoAndGitDir(ctx, dir)
	if err != nil {
		return DraftContextResult{}, err
	}
	scopeSubdir, err := cleanScopeSubdir(opts.ScopeSubdir)
	if err != nil {
		return DraftContextResult{}, err
	}
	baseRef, baseLabel, err := resolvePRBaseRef(ctx, root, opts.Base)
	if err != nil {
		return DraftContextResult{}, err
	}
	mbOut, err := gitOut(ctx, root, nil, "merge-base", baseRef, "HEAD")
	if err != nil {
		return DraftContextResult{}, fmt.Errorf("cannot find merge-base between %s and HEAD: %w", baseLabel, err)
	}
	mergeBase := strings.TrimSpace(string(mbOut))
	if mergeBase == "" {
		return DraftContextResult{}, fmt.Errorf("empty merge-base for %s", baseLabel)
	}
	rangeSpec := mergeBase + "..HEAD"

	logArgs := []string{"--literal-pathspecs", "log", "--no-merges", fmt.Sprintf("-n%d", draftMaxPRCommits), "--pretty=format:%h %s", rangeSpec}
	if scopeSubdir != "" {
		logArgs = append(logArgs, "--", scopeSubdir)
	}
	commitsOut, commitsTrunc, err := gitOutLimited(ctx, root, draftCommitsBudget, logArgs...)
	if err != nil {
		return DraftContextResult{}, fmt.Errorf("read PR commits: %w", err)
	}
	if len(bytes.TrimSpace(commitsOut)) == 0 {
		fallbackLog := []string{"--literal-pathspecs", "log", fmt.Sprintf("-n%d", draftMaxPRCommits), "--pretty=format:%h %s", rangeSpec}
		if scopeSubdir != "" {
			fallbackLog = append(fallbackLog, "--", scopeSubdir)
		}
		commitsOut, commitsTrunc, err = gitOutLimited(ctx, root, draftCommitsBudget, fallbackLog...)
		if err != nil {
			return DraftContextResult{}, fmt.Errorf("read PR commits: %w", err)
		}
	}

	statArgs := []string{"--literal-pathspecs", "diff", "--stat", "--no-ext-diff", "--no-textconv", rangeSpec}
	if scopeSubdir != "" {
		statArgs = append(statArgs, "--", scopeSubdir)
	}
	statOut, statTrunc, err := gitOutLimited(ctx, root, draftStatBudget, statArgs...)
	if err != nil {
		return DraftContextResult{}, fmt.Errorf("read PR diff stat: %w", err)
	}

	nameArgs := []string{"--literal-pathspecs", "diff", "--name-only", "-z", "--no-ext-diff", "--no-textconv", rangeSpec}
	if scopeSubdir != "" {
		nameArgs = append(nameArgs, "--", scopeSubdir)
	}
	files, err := gitNameList(ctx, root, nameArgs...)
	if err != nil {
		return DraftContextResult{}, err
	}
	files = filterPathsInSubdir(files, scopeSubdir)
	if len(bytes.TrimSpace(commitsOut)) == 0 && len(files) == 0 {
		return DraftContextResult{}, fmt.Errorf("no commits or file changes between %s and HEAD", baseLabel)
	}

	var out strings.Builder
	curBranch := Branch(root)
	fmt.Fprintf(&out, "Branch: %s -> %s\n", curBranch, baseLabel)
	if c := strings.TrimSpace(string(commitsOut)); c != "" {
		out.WriteString("\nCommits:\n")
		out.WriteString(formatBoundedDiff(c, commitsTrunc, draftCommitsBudget))
		out.WriteByte('\n')
	}
	if st := strings.TrimSpace(string(statOut)); st != "" {
		out.WriteString("\nDiff stat:\n")
		out.WriteString(formatBoundedDiff(st, statTrunc, draftStatBudget))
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
		limit := min(DraftPerFileBudget, diffBudget)
		raw, truncated, err := gitOutLimited(ctx, root, limit, "--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv", rangeSpec, "--", f)
		if err != nil {
			return DraftContextResult{}, fmt.Errorf("diff %s: %w", f, err)
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		chunk := formatBoundedDiff(string(raw), truncated, limit)
		diffBuf.WriteString(chunk)
		if !strings.HasSuffix(chunk, "\n") {
			diffBuf.WriteByte('\n')
		}
		diffBudget -= len(chunk)
	}
	if len(omitted) > 0 {
		out.WriteString("\nExcluded sensitive/generated files (diff omitted):\n")
		writeBoundedLines(&out, omitted, draftListMaxItems, draftListMaxBytes)
	}
	if len(skippedBudget) > 0 {
		out.WriteString("\nAdditional changed files (diff budget reached):\n")
		writeBoundedLines(&out, skippedBudget, draftListMaxItems, draftListMaxBytes)
	}
	if diffBuf.Len() > 0 {
		out.WriteString("\nDiff:\n")
		out.WriteString(diffBuf.String())
	}
	return DraftContextResult{
		Context:      strings.TrimSpace(out.String()),
		ResolvedBase: baseLabel,
	}, nil
}

func cleanScopeSubdir(sub string) (string, error) {
	s := strings.TrimSpace(sub)
	if s == "" || s == "." {
		return "", nil
	}
	s = strings.Trim(path.Clean(filepath.ToSlash(s)), "/")
	if s == "" || s == "." {
		return "", nil
	}
	if strings.HasPrefix(s, "..") || strings.Contains(s, "/../") || s == ".." {
		return "", fmt.Errorf("invalid scope subdir %q", sub)
	}
	return s, nil
}

func pathInSubdir(p, subdir string) bool {
	if subdir == "" {
		return true
	}
	cp := strings.Trim(path.Clean(filepath.ToSlash(p)), "/")
	return cp == subdir || strings.HasPrefix(cp, subdir+"/")
}

func filterPathsInSubdir(paths []string, subdir string) []string {
	if subdir == "" || len(paths) == 0 {
		return paths
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if pathInSubdir(p, subdir) {
			out = append(out, p)
		}
	}
	return out
}

func normalizeDraftPaths(rawPaths []string, scopeSubdir string) ([]string, error) {
	seen := make(map[string]bool, len(rawPaths))
	out := make([]string, 0, len(rawPaths))
	for _, raw := range rawPaths {
		if err := inWorkTree(raw); err != nil || strings.TrimSpace(raw) == "" {
			return nil, fmt.Errorf("invalid path %q", raw)
		}
		clean := strings.Trim(path.Clean(filepath.ToSlash(raw)), "/")
		if clean == "" || clean == "." || strings.HasPrefix(clean, "..") {
			return nil, fmt.Errorf("invalid path %q", raw)
		}
		if scopeSubdir != "" && !pathInSubdir(clean, scopeSubdir) {
			return nil, fmt.Errorf("path %q is outside authorized subfolder %q", raw, scopeSubdir)
		}
		if !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	return out, nil
}

func headParentRef(ctx context.Context, root string) (string, bool) {
	if _, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", "HEAD~1^{commit}"); err == nil {
		return "HEAD~1", true
	}
	return "", false
}

func headCommitFiles(ctx context.Context, root, scopeSubdir string) ([]string, error) {
	args := []string{"--literal-pathspecs", "diff-tree", "--no-commit-id", "--name-only", "-r", "-z", "--root", "HEAD"}
	if scopeSubdir != "" {
		args = append(args, "--", scopeSubdir)
	}
	files, err := gitNameList(ctx, root, args...)
	if err != nil {
		return nil, err
	}
	return filterPathsInSubdir(files, scopeSubdir), nil
}

// gitOutLimited runs git streaming stdout capped to maxBytes bytes, cancelling
// the child process as soon as maxBytes+1 bytes are read so giant files never
// allocate unbounded memory.
func gitOutLimited(ctx context.Context, dir string, maxBytes int, args ...string) ([]byte, bool, error) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", append([]string{"-C", dir, "--no-optional-locks"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	if err := safeexec.Start(cmd); err != nil {
		return nil, false, err
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, int64(maxBytes+1)))
	truncated := len(data) > maxBytes
	if truncated {
		data = data[:maxBytes]
		cancel()
		_ = stdout.Close()
	}
	waitErr := cmd.Wait()
	if readErr != nil && !truncated {
		return nil, false, readErr
	}
	if waitErr != nil && !truncated {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, false, fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
		}
		return nil, false, waitErr
	}
	return data, truncated, nil
}

func formatBoundedDiff(s string, truncated bool, maxBytes int) string {
	const suffix = "\n... (truncated)"
	if !truncated && len(s) <= maxBytes {
		return s
	}
	cut := min(len(s), maxBytes)
	if cut > len(suffix) {
		cut -= len(suffix)
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + suffix
}

func writeBoundedLines(out *strings.Builder, items []string, maxItems, maxBytes int) {
	used := 0
	written := 0
	for _, it := range items {
		line := "- " + it + "\n"
		if written >= maxItems || used+len(line) > maxBytes {
			fmt.Fprintf(out, "- ... (%d more)\n", len(items)-written)
			return
		}
		out.WriteString(line)
		used += len(line)
		written++
	}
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

// resolvePRBaseRef resolves the commit ref and clean branch label for PR diffs.
// When an explicit base branch name is given (e.g. "main"), it prefers the
// remote-tracking ref ("origin/main") over a potentially diverged local branch
// so generated PR descriptions match what the forge compares against.
func resolvePRBaseRef(ctx context.Context, root, base string) (ref, label string, err error) {
	b := strings.TrimSpace(base)
	if b != "" {
		if strings.HasPrefix(b, "-") {
			return "", "", fmt.Errorf("invalid base branch %q", b)
		}
		var cands []string
		if strings.HasPrefix(b, "origin/") {
			cands = []string{b}
		} else {
			cands = []string{"origin/" + b, b}
		}
		for _, cand := range cands {
			if _, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", cand+"^{commit}"); err == nil {
				return cand, strings.TrimPrefix(b, "origin/"), nil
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

func recentCommitSubjects(ctx context.Context, root, scopeSubdir string, n int) []string {
	args := []string{"--literal-pathspecs", "log", fmt.Sprintf("-n%d", n), "--pretty=format:%s"}
	if scopeSubdir != "" {
		args = append(args, "--", scopeSubdir)
	}
	out, _, err := gitOutLimited(ctx, root, draftCommitsBudget, args...)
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

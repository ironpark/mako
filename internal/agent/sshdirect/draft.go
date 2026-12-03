package sshdirect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
)

const (
	sshDraftListMaxItems  = 50
	sshDraftListMaxBytes  = 2 * 1024
	sshDraftCommitsBudget = 4 * 1024
	sshDraftStatBudget    = 4 * 1024
)

// GitDraftContext collects hardened diff/log context over direct SSH using
// --literal-pathspecs --no-ext-diff --no-textconv, honoring selected paths,
// amend intent, subfolder scoping, sensitive/lockfile exclusions, and per-file
// streaming/byte caps before any diff content is sent to the local text model.
func GitDraftContext(ctx context.Context, h config.SSHHost, controlPath, remoteHome, root string, opts gitops.DraftOptions) (gitops.DraftContextResult, error) {
	expanded := sshremote.ExpandRemotePath(root, remoteHome)
	gitPrefix := func() string {
		if sshremote.IsRemoteAbsPath(expanded) {
			return sshremote.RemotePathPrelude + "; "
		}
		return fmt.Sprintf(`%s; _r=%s; %s; `,
			sshremote.RemotePathPrelude,
			sshremote.ShellQuote(expanded),
			sshremote.ShellExpandRemotePath("_r", `"$HOME"`),
		)
	}
	gitInvocation := func(args ...string) string {
		if sshremote.IsRemoteAbsPath(expanded) {
			return sshremote.ShellJoin(append([]string{"git", "-C", expanded, "--no-optional-locks"}, args...))
		}
		return `git -C "$_r" --no-optional-locks ` + sshremote.ShellJoin(args)
	}
	runGit := func(args ...string) ([]byte, error) {
		return sshremote.RunSSH(ctx, h, controlPath, gitPrefix()+gitInvocation(args...))
	}
	// runGitLimited caps remote stdout bytes with `head -c` (while keeping exit
	// status clean on pipe truncation) so large diffs never saturate SSH memory.
	runGitLimited := func(maxBytes int, args ...string) ([]byte, bool, error) {
		cmd := fmt.Sprintf(`%s_out=$(%s 2>&1 | head -c %d); _st=$?; if [ "$_st" -ne 0 ] && [ "$_st" -ne 141 ]; then printf '%%s' "$_out" >&2; exit "$_st"; fi; printf '%%s' "$_out"`,
			gitPrefix(), gitInvocation(args...), maxBytes+1)
		// Run without shell pipe masking git errors by capturing stderr separately.
		cmd = fmt.Sprintf(`%s_err=$(mktemp 2>/dev/null || echo /tmp/mako-git-err.$$); trap 'rm -f "$_err"' EXIT; (%s 2>"$_err") | head -c %d; _s=$(cat "$_err" 2>/dev/null); if [ -n "$_s" ]; then printf '%%s\n' "$_s" >&2; exit 1; fi`,
			gitPrefix(), gitInvocation(args...), maxBytes+1)
		out, err := sshremote.RunSSH(ctx, h, controlPath, cmd)
		if err != nil {
			return nil, false, err
		}
		if len(out) > maxBytes {
			return out[:maxBytes], true, nil
		}
		return out, false, nil
	}

	switch strings.ToLower(strings.TrimSpace(opts.Kind)) {
	case "commit":
		c, err := collectSSHCommitDraftContext(ctx, h, controlPath, expanded, opts, runGit, runGitLimited)
		return gitops.DraftContextResult{Context: c}, err
	case "pr":
		return collectSSHPRDraftContext(opts, runGit, runGitLimited)
	default:
		return gitops.DraftContextResult{}, fmt.Errorf("unknown draft kind %q", opts.Kind)
	}
}

func collectSSHCommitDraftContext(
	ctx context.Context,
	h config.SSHHost,
	controlPath, expanded string,
	opts gitops.DraftOptions,
	runGit func(args ...string) ([]byte, error),
	runGitLimited func(maxBytes int, args ...string) ([]byte, bool, error),
) (string, error) {
	scopeSubdir, err := cleanSSHSubdir(opts.ScopeSubdir)
	if err != nil {
		return "", err
	}
	// Refuse if MERGE_MSG exists.
	var mergeCheck string
	if sshremote.IsRemoteAbsPath(expanded) {
		mergeCheck = fmt.Sprintf(`%s; _gd=$(git -C %s rev-parse --git-dir 2>/dev/null) && case "$_gd" in /*) _m="$_gd/MERGE_MSG";; *) _m=%s/"$_gd/MERGE_MSG";; esac && [ -f "$_m" ] && echo MERGE_MSG || true`,
			sshremote.RemotePathPrelude, sshremote.ShellQuote(expanded), sshremote.ShellQuote(expanded))
	} else {
		mergeCheck = fmt.Sprintf(`%s; _r=%s; %s; _gd=$(git -C "$_r" rev-parse --git-dir 2>/dev/null) && case "$_gd" in /*) _m="$_gd/MERGE_MSG";; *) _m="$_r/$_gd/MERGE_MSG";; esac && [ -f "$_m" ] && echo MERGE_MSG || true`,
			sshremote.RemotePathPrelude, sshremote.ShellQuote(expanded), sshremote.ShellExpandRemotePath("_r", `"$HOME"`))
	}
	if out, err := sshremote.RunSSH(ctx, h, controlPath, mergeCheck); err == nil && strings.Contains(string(out), "MERGE_MSG") {
		return "", errors.New("a merge is in progress (MERGE_MSG exists); edit or use the merge message directly")
	}

	_, headErr := runGit("rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	hasHead := headErr == nil
	if opts.Amend && !hasHead {
		return "", errors.New("cannot amend without an existing HEAD commit")
	}

	uOut, err := runGit("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", err
	}
	untrackedAll := splitNul(uOut)
	untrackedSet := make(map[string]bool, len(untrackedAll))
	for _, u := range untrackedAll {
		untrackedSet[u] = true
	}

	var diffFiles, untracked []string
	var useCachedOnly bool
	var scopeLabel string

	if len(opts.Paths) > 0 {
		selected, err := normalizeSSHPaths(opts.Paths, scopeSubdir)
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
		scopeLabel = "amend HEAD commit"
	} else {
		stagedOut, err := runGit("--literal-pathspecs", "diff", "--cached", "--name-only", "-z", "--no-ext-diff", "--no-textconv")
		if err != nil {
			return "", err
		}
		stagedFiles := filterSSHSubdir(splitNul(stagedOut), scopeSubdir)
		if !hasHead {
			diffFiles = stagedFiles
			useCachedOnly = true
			scopeLabel = "staged changes"
		} else {
			wtOut, err := runGit("--literal-pathspecs", "diff", "--name-only", "-z", "--no-ext-diff", "--no-textconv")
			if err != nil {
				return "", err
			}
			wtFiles := filterSSHSubdir(splitNul(wtOut), scopeSubdir)
			if len(stagedFiles) > 0 && len(wtFiles) == 0 {
				diffFiles = stagedFiles
				useCachedOnly = true
				scopeLabel = "staged changes"
			} else if len(stagedFiles) > 0 {
				allOut, err := runGit("--literal-pathspecs", "diff", "--name-only", "-z", "--no-ext-diff", "--no-textconv", "HEAD")
				if err != nil {
					return "", err
				}
				diffFiles = filterSSHSubdir(splitNul(allOut), scopeSubdir)
				untracked = filterSSHSubdir(untrackedAll, scopeSubdir)
				scopeLabel = "staged and working-tree changes"
			} else {
				diffFiles = wtFiles
				untracked = filterSSHSubdir(untrackedAll, scopeSubdir)
				scopeLabel = "working-tree changes"
			}
		}
	}

	if !opts.Amend && len(diffFiles) == 0 && len(untracked) == 0 {
		return "", errors.New("no uncommitted changes to describe")
	}

	var out strings.Builder
	logArgs := []string{"--literal-pathspecs", "log", "-n5", "--pretty=format:%s"}
	if scopeSubdir != "" {
		logArgs = append(logArgs, "--", scopeSubdir)
	}
	if logOut, _, err := runGitLimited(sshDraftCommitsBudget, logArgs...); err == nil {
		var subjects []string
		for line := range strings.Lines(string(logOut)) {
			if s := strings.TrimSpace(line); s != "" {
				subjects = append(subjects, s)
			}
		}
		if len(subjects) > 0 {
			out.WriteString("Recent commit subjects (for style):\n")
			writeSSHBoundedLines(&out, subjects, 5, sshDraftCommitsBudget)
			out.WriteByte('\n')
		}
	}

	fmt.Fprintf(&out, "Scope: %s\n", scopeLabel)

	var omitted, safeUntracked []string
	for _, u := range untracked {
		if gitops.IsExcludedDraftPath(u) {
			omitted = append(omitted, u)
		} else {
			safeUntracked = append(safeUntracked, u)
		}
	}
	if len(safeUntracked) > 0 {
		out.WriteString("\nUntracked files (filenames only):\n")
		writeSSHBoundedLines(&out, safeUntracked, sshDraftListMaxItems, sshDraftListMaxBytes)
	}

	budget := gitops.DraftTotalBudget
	var diffBuf strings.Builder
	var skipped []string

	if opts.Amend && hasHead {
		headMsg, _, err := runGitLimited(2*1024, "show", "-s", "--format=%B", "HEAD")
		if err != nil {
			return "", fmt.Errorf("read HEAD commit message: %w", err)
		}
		if s := strings.TrimSpace(string(headMsg)); s != "" {
			out.WriteString("\nCurrent HEAD commit message (being amended):\n")
			out.WriteString(s)
			out.WriteByte('\n')
		}
		hfArgs := []string{"--literal-pathspecs", "diff-tree", "--no-commit-id", "--name-only", "-r", "-z", "--root", "HEAD"}
		if scopeSubdir != "" {
			hfArgs = append(hfArgs, "--", scopeSubdir)
		}
		hfOut, err := runGit(hfArgs...)
		if err != nil {
			return "", err
		}
		_, parentErr := runGit("rev-parse", "--verify", "--quiet", "HEAD~1^{commit}")
		hasParent := parentErr == nil
		for _, f := range filterSSHSubdir(splitNul(hfOut), scopeSubdir) {
			if gitops.IsExcludedDraftPath(f) {
				omitted = append(omitted, f)
				continue
			}
			if budget <= 0 {
				skipped = append(skipped, f)
				continue
			}
			limit := min(gitops.DraftPerFileBudget, budget)
			var args []string
			if hasParent {
				args = []string{"--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv", "HEAD~1", "HEAD", "--", f}
			} else {
				args = []string{"--literal-pathspecs", "diff-tree", "-p", "--root", "--no-ext-diff", "--no-textconv", "HEAD", "--", f}
			}
			raw, truncated, err := runGitLimited(limit, args...)
			if err != nil {
				return "", fmt.Errorf("diff HEAD for %s: %w", f, err)
			}
			if len(bytes.TrimSpace(raw)) == 0 {
				continue
			}
			chunk := formatSSHBoundedDiff(string(raw), truncated, limit)
			diffBuf.WriteString(chunk)
			if !strings.HasSuffix(chunk, "\n") {
				diffBuf.WriteByte('\n')
			}
			budget -= len(chunk)
		}
	}

	for _, f := range diffFiles {
		if gitops.IsExcludedDraftPath(f) {
			omitted = append(omitted, f)
			continue
		}
		if budget <= 0 {
			skipped = append(skipped, f)
			continue
		}
		limit := min(gitops.DraftPerFileBudget, budget)
		var args []string
		switch {
		case useCachedOnly:
			args = []string{"--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv", "--cached", "--", f}
		case hasHead:
			args = []string{"--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv", "HEAD", "--", f}
		default:
			args = []string{"--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv", "--", f}
		}
		raw, truncated, err := runGitLimited(limit, args...)
		if err != nil {
			return "", fmt.Errorf("diff %s: %w", f, err)
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		chunk := formatSSHBoundedDiff(string(raw), truncated, limit)
		diffBuf.WriteString(chunk)
		if !strings.HasSuffix(chunk, "\n") {
			diffBuf.WriteByte('\n')
		}
		budget -= len(chunk)
	}
	if len(omitted) > 0 {
		out.WriteString("\nExcluded sensitive/generated files (diff omitted):\n")
		writeSSHBoundedLines(&out, omitted, sshDraftListMaxItems, sshDraftListMaxBytes)
	}
	if len(skipped) > 0 {
		out.WriteString("\nAdditional changed files (diff budget reached):\n")
		writeSSHBoundedLines(&out, skipped, sshDraftListMaxItems, sshDraftListMaxBytes)
	}
	if diffBuf.Len() > 0 {
		out.WriteString("\nDiff:\n")
		out.WriteString(diffBuf.String())
	}
	return strings.TrimSpace(out.String()), nil
}

func collectSSHPRDraftContext(
	opts gitops.DraftOptions,
	runGit func(args ...string) ([]byte, error),
	runGitLimited func(maxBytes int, args ...string) ([]byte, bool, error),
) (gitops.DraftContextResult, error) {
	scopeSubdir, err := cleanSSHSubdir(opts.ScopeSubdir)
	if err != nil {
		return gitops.DraftContextResult{}, err
	}
	b := strings.TrimSpace(opts.Base)
	if err := rejectLeadingDash("base branch", b); err != nil {
		return gitops.DraftContextResult{}, err
	}
	var cands []string
	if b != "" {
		if strings.HasPrefix(b, "origin/") {
			cands = []string{b}
		} else {
			cands = []string{"origin/" + b, b}
		}
	} else {
		if sym, err := runGit("symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil {
			if def := strings.TrimPrefix(strings.TrimSpace(string(sym)), "origin/"); def != "" {
				cands = append(cands, "origin/"+def, def)
			}
		}
		cands = append(cands, "origin/main", "main", "origin/master", "master")
	}
	var baseRef, baseLabel string
	for _, cand := range cands {
		if _, err := runGit("rev-parse", "--verify", "--quiet", cand+"^{commit}"); err == nil {
			baseRef = cand
			if b != "" {
				baseLabel = strings.TrimPrefix(b, "origin/")
			} else {
				baseLabel = strings.TrimPrefix(cand, "origin/")
			}
			break
		}
	}
	if baseRef == "" {
		return gitops.DraftContextResult{}, errors.New("could not resolve base branch; specify a base branch explicitly")
	}
	mbOut, err := runGit("merge-base", baseRef, "HEAD")
	if err != nil {
		return gitops.DraftContextResult{}, fmt.Errorf("cannot find merge-base between %s and HEAD: %w", baseLabel, err)
	}
	rangeSpec := strings.TrimSpace(string(mbOut)) + "..HEAD"

	logArgs := []string{"--literal-pathspecs", "log", "--no-merges", "-n50", "--pretty=format:%h %s", rangeSpec}
	if scopeSubdir != "" {
		logArgs = append(logArgs, "--", scopeSubdir)
	}
	commitsOut, commitsTrunc, err := runGitLimited(sshDraftCommitsBudget, logArgs...)
	if err != nil {
		return gitops.DraftContextResult{}, fmt.Errorf("read PR commits: %w", err)
	}
	if len(bytes.TrimSpace(commitsOut)) == 0 {
		fallback := []string{"--literal-pathspecs", "log", "-n50", "--pretty=format:%h %s", rangeSpec}
		if scopeSubdir != "" {
			fallback = append(fallback, "--", scopeSubdir)
		}
		commitsOut, commitsTrunc, err = runGitLimited(sshDraftCommitsBudget, fallback...)
		if err != nil {
			return gitops.DraftContextResult{}, fmt.Errorf("read PR commits: %w", err)
		}
	}
	statArgs := []string{"--literal-pathspecs", "diff", "--stat", "--no-ext-diff", "--no-textconv", rangeSpec}
	if scopeSubdir != "" {
		statArgs = append(statArgs, "--", scopeSubdir)
	}
	statOut, statTrunc, err := runGitLimited(sshDraftStatBudget, statArgs...)
	if err != nil {
		return gitops.DraftContextResult{}, fmt.Errorf("read PR diff stat: %w", err)
	}
	nameArgs := []string{"--literal-pathspecs", "diff", "--name-only", "-z", "--no-ext-diff", "--no-textconv", rangeSpec}
	if scopeSubdir != "" {
		nameArgs = append(nameArgs, "--", scopeSubdir)
	}
	filesOut, err := runGit(nameArgs...)
	if err != nil {
		return gitops.DraftContextResult{}, err
	}
	files := filterSSHSubdir(splitNul(filesOut), scopeSubdir)
	if len(bytes.TrimSpace(commitsOut)) == 0 && len(files) == 0 {
		return gitops.DraftContextResult{}, fmt.Errorf("no commits or file changes between %s and HEAD", baseLabel)
	}

	curBranchOut, _ := runGit("rev-parse", "--abbrev-ref", "HEAD")
	var out strings.Builder
	fmt.Fprintf(&out, "Branch: %s -> %s\n", strings.TrimSpace(string(curBranchOut)), baseLabel)
	if c := strings.TrimSpace(string(commitsOut)); c != "" {
		out.WriteString("\nCommits:\n")
		out.WriteString(formatSSHBoundedDiff(c, commitsTrunc, sshDraftCommitsBudget))
		out.WriteByte('\n')
	}
	if st := strings.TrimSpace(string(statOut)); st != "" {
		out.WriteString("\nDiff stat:\n")
		out.WriteString(formatSSHBoundedDiff(st, statTrunc, sshDraftStatBudget))
		out.WriteByte('\n')
	}

	budget := gitops.DraftTotalBudget
	var diffBuf strings.Builder
	var omitted, skipped []string
	for _, f := range files {
		if gitops.IsExcludedDraftPath(f) {
			omitted = append(omitted, f)
			continue
		}
		if budget <= 0 {
			skipped = append(skipped, f)
			continue
		}
		limit := min(gitops.DraftPerFileBudget, budget)
		raw, truncated, err := runGitLimited(limit, "--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv", rangeSpec, "--", f)
		if err != nil {
			return gitops.DraftContextResult{}, fmt.Errorf("diff %s: %w", f, err)
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		chunk := formatSSHBoundedDiff(string(raw), truncated, limit)
		diffBuf.WriteString(chunk)
		if !strings.HasSuffix(chunk, "\n") {
			diffBuf.WriteByte('\n')
		}
		budget -= len(chunk)
	}
	if len(omitted) > 0 {
		out.WriteString("\nExcluded sensitive/generated files (diff omitted):\n")
		writeSSHBoundedLines(&out, omitted, sshDraftListMaxItems, sshDraftListMaxBytes)
	}
	if len(skipped) > 0 {
		out.WriteString("\nAdditional changed files (diff budget reached):\n")
		writeSSHBoundedLines(&out, skipped, sshDraftListMaxItems, sshDraftListMaxBytes)
	}
	if diffBuf.Len() > 0 {
		out.WriteString("\nDiff:\n")
		out.WriteString(diffBuf.String())
	}
	return gitops.DraftContextResult{
		Context:      strings.TrimSpace(out.String()),
		ResolvedBase: baseLabel,
	}, nil
}

func cleanSSHSubdir(sub string) (string, error) {
	s := strings.TrimSpace(sub)
	if s == "" || s == "." {
		return "", nil
	}
	s = strings.Trim(path.Clean(strings.ReplaceAll(s, `\`, "/")), "/")
	if s == "" || s == "." {
		return "", nil
	}
	if strings.HasPrefix(s, "..") || strings.Contains(s, "/../") || s == ".." {
		return "", fmt.Errorf("invalid scope subdir %q", sub)
	}
	return s, nil
}

func filterSSHSubdir(paths []string, subdir string) []string {
	if subdir == "" || len(paths) == 0 {
		return paths
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		cp := strings.Trim(path.Clean(strings.ReplaceAll(p, `\`, "/")), "/")
		if cp == subdir || strings.HasPrefix(cp, subdir+"/") {
			out = append(out, p)
		}
	}
	return out
}

func normalizeSSHPaths(rawPaths []string, scopeSubdir string) ([]string, error) {
	seen := make(map[string]bool, len(rawPaths))
	out := make([]string, 0, len(rawPaths))
	for _, raw := range rawPaths {
		norm := strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/")
		if norm == "" || strings.HasPrefix(norm, "/") {
			return nil, fmt.Errorf("invalid path %q", raw)
		}
		clean := strings.Trim(path.Clean(norm), "/")
		if clean == "" || clean == "." || strings.HasPrefix(clean, "..") || strings.Contains(clean, "/../") {
			return nil, fmt.Errorf("invalid path %q", raw)
		}
		if scopeSubdir != "" && clean != scopeSubdir && !strings.HasPrefix(clean, scopeSubdir+"/") {
			return nil, fmt.Errorf("path %q is outside authorized subfolder %q", raw, scopeSubdir)
		}
		if !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	return out, nil
}

func splitNul(b []byte) []string {
	var out []string
	for p := range bytes.SplitSeq(b, []byte{0}) {
		if len(p) > 0 {
			out = append(out, string(p))
		}
	}
	return out
}

func formatSSHBoundedDiff(s string, truncated bool, maxBytes int) string {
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

func writeSSHBoundedLines(out *strings.Builder, items []string, maxItems, maxBytes int) {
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

package sshdirect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
)

// GitDraftContext collects hardened diff/log context over direct SSH using
// --no-ext-diff --no-textconv, applying sensitive/lockfile exclusions and
// per-file/total byte budgets locally in Go before any diff content is sent to
// the local lightweight text model.
func GitDraftContext(ctx context.Context, h config.SSHHost, controlPath, remoteHome, root, kind, base string) (string, error) {
	expanded := sshremote.ExpandRemotePath(root, remoteHome)
	runGit := func(args ...string) ([]byte, error) {
		var cmd string
		if sshremote.IsRemoteAbsPath(expanded) {
			cmd = sshremote.RemotePathPrelude + "; " + sshremote.ShellJoin(append([]string{"git", "-C", expanded}, args...))
		} else {
			cmd = fmt.Sprintf(`%s; _r=%s; %s; git -C "$_r" %s`,
				sshremote.RemotePathPrelude,
				sshremote.ShellQuote(expanded),
				sshremote.ShellExpandRemotePath("_r", `"$HOME"`),
				sshremote.ShellJoin(args),
			)
		}
		return sshremote.RunSSH(ctx, h, controlPath, cmd)
	}

	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "commit":
		return collectSSHCommitDraftContext(ctx, h, controlPath, expanded, runGit)
	case "pr":
		return collectSSHPRDraftContext(base, runGit)
	default:
		return "", fmt.Errorf("unknown draft kind %q", kind)
	}
}

func collectSSHCommitDraftContext(ctx context.Context, h config.SSHHost, controlPath, expanded string, runGit func(args ...string) ([]byte, error)) (string, error) {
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

	stagedOut, err := runGit("diff", "--cached", "--name-only", "-z", "--no-ext-diff", "--no-textconv")
	if err != nil {
		return "", err
	}
	stagedFiles := splitNul(stagedOut)
	staged := len(stagedFiles) > 0
	var diffFiles, untracked []string
	if staged {
		diffFiles = stagedFiles
	} else {
		wtOut, err := runGit("diff", "--name-only", "-z", "--no-ext-diff", "--no-textconv")
		if err != nil {
			return "", err
		}
		diffFiles = splitNul(wtOut)
		if uOut, uErr := runGit("ls-files", "--others", "--exclude-standard", "-z"); uErr == nil {
			untracked = splitNul(uOut)
		}
	}
	if len(diffFiles) == 0 && len(untracked) == 0 {
		return "", errors.New("no uncommitted changes to describe")
	}

	var out strings.Builder
	if logOut, err := runGit("log", "-n5", "--pretty=format:%s"); err == nil {
		var subjects []string
		for line := range strings.Lines(string(logOut)) {
			if s := strings.TrimSpace(line); s != "" {
				subjects = append(subjects, s)
			}
		}
		if len(subjects) > 0 {
			out.WriteString("Recent commit subjects (for style):\n")
			for _, subj := range subjects {
				out.WriteString("- ")
				out.WriteString(subj)
				out.WriteByte('\n')
			}
			out.WriteByte('\n')
		}
	}

	if staged {
		out.WriteString("Scope: staged changes\n")
	} else {
		out.WriteString("Scope: working-tree changes\n")
	}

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
		for _, u := range safeUntracked {
			out.WriteString("- ")
			out.WriteString(u)
			out.WriteByte('\n')
		}
	}

	budget := gitops.DraftTotalBudget
	var diffBuf strings.Builder
	var skipped []string
	for _, f := range diffFiles {
		if gitops.IsExcludedDraftPath(f) {
			omitted = append(omitted, f)
			continue
		}
		if budget <= 0 {
			skipped = append(skipped, f)
			continue
		}
		args := []string{"diff", "--no-ext-diff", "--no-textconv"}
		if staged {
			args = append(args, "--cached")
		}
		args = append(args, "--", f)
		raw, err := runGit(args...)
		if err != nil || len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		chunk := clipSSHBytes(string(raw), min(gitops.DraftPerFileBudget, budget))
		diffBuf.WriteString(chunk)
		if !strings.HasSuffix(chunk, "\n") {
			diffBuf.WriteByte('\n')
		}
		budget -= len(chunk)
	}
	if len(omitted) > 0 {
		out.WriteString("\nExcluded sensitive/generated files (diff omitted):\n")
		for _, f := range omitted {
			out.WriteString("- ")
			out.WriteString(f)
			out.WriteByte('\n')
		}
	}
	if len(skipped) > 0 {
		out.WriteString("\nAdditional changed files (diff budget reached):\n")
		for _, f := range skipped {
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

func collectSSHPRDraftContext(base string, runGit func(args ...string) ([]byte, error)) (string, error) {
	b := strings.TrimSpace(base)
	if err := rejectLeadingDash("base branch", b); err != nil {
		return "", err
	}
	var cands []string
	if b != "" {
		cands = []string{b, "origin/" + b}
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
				baseLabel = b
			} else {
				baseLabel = strings.TrimPrefix(cand, "origin/")
			}
			break
		}
	}
	if baseRef == "" {
		return "", errors.New("could not resolve base branch; specify a base branch explicitly")
	}
	mbOut, err := runGit("merge-base", baseRef, "HEAD")
	if err != nil {
		return "", fmt.Errorf("cannot find merge-base between %s and HEAD: %w", baseLabel, err)
	}
	rangeSpec := strings.TrimSpace(string(mbOut)) + "..HEAD"
	commitsOut, _ := runGit("log", "--no-merges", "-n50", "--pretty=format:%h %s", rangeSpec)
	if len(bytes.TrimSpace(commitsOut)) == 0 {
		commitsOut, _ = runGit("log", "-n50", "--pretty=format:%h %s", rangeSpec)
	}
	statOut, _ := runGit("diff", "--stat", "--no-ext-diff", "--no-textconv", rangeSpec)
	filesOut, err := runGit("diff", "--name-only", "-z", "--no-ext-diff", "--no-textconv", rangeSpec)
	if err != nil {
		return "", err
	}
	files := splitNul(filesOut)
	if len(bytes.TrimSpace(commitsOut)) == 0 && len(files) == 0 {
		return "", fmt.Errorf("no commits or file changes between %s and HEAD", baseLabel)
	}

	curBranchOut, _ := runGit("rev-parse", "--abbrev-ref", "HEAD")
	var out strings.Builder
	fmt.Fprintf(&out, "Branch: %s -> %s\n", strings.TrimSpace(string(curBranchOut)), baseLabel)
	if c := strings.TrimSpace(string(commitsOut)); c != "" {
		out.WriteString("\nCommits:\n")
		out.WriteString(c)
		out.WriteByte('\n')
	}
	if st := strings.TrimSpace(string(statOut)); st != "" {
		out.WriteString("\nDiff stat:\n")
		out.WriteString(clipSSHBytes(st, 4*1024))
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
		raw, err := runGit("diff", "--no-ext-diff", "--no-textconv", rangeSpec, "--", f)
		if err != nil || len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		chunk := clipSSHBytes(string(raw), min(gitops.DraftPerFileBudget, budget))
		diffBuf.WriteString(chunk)
		if !strings.HasSuffix(chunk, "\n") {
			diffBuf.WriteByte('\n')
		}
		budget -= len(chunk)
	}
	if len(omitted) > 0 {
		out.WriteString("\nExcluded sensitive/generated files (diff omitted):\n")
		for _, f := range omitted {
			out.WriteString("- ")
			out.WriteString(f)
			out.WriteByte('\n')
		}
	}
	if len(skipped) > 0 {
		out.WriteString("\nAdditional changed files (diff budget reached):\n")
		for _, f := range skipped {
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

func splitNul(b []byte) []string {
	var out []string
	for p := range bytes.SplitSeq(b, []byte{0}) {
		if len(p) > 0 {
			out = append(out, string(p))
		}
	}
	return out
}

func clipSSHBytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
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

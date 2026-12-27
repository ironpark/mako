package gitops

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	// promotionTokenFile is written into a worktree's administrative directory
	// (.git/worktrees/<name>/mako-promotion) to prove ownership by a specific
	// Mako promotion/worktree creation token.
	promotionTokenFile = "mako-promotion"

	// retiredPrefix and a token name the folder beside a worktree's slot that
	// it is atomically quarantined in during Move-Then-Verify Retire.
	retiredPrefix = ".mako-retired-"
)

// PromotionMark identifies a single promotion attempt's Git resources and
// ownership proof (128-bit random Token, admin token file, creation reflog,
// and token-isolated snapshot ref prefix).
type PromotionMark struct {
	Token          string
	Repo           string
	SourceProject  string
	WorktreePath   string
	DestProject    string
	Branch         string
	BaseOID        string
	SnapshotPrefix string // "refs/mako/promote/" + Token
}

// NewPromotionToken generates a 128-bit cryptographically random token formatted
// as "prm_<32-hex-chars>" suitable as a primary key and Git ref component.
func NewPromotionToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate promotion token: %w", err)
	}
	return "prm_" + hex.EncodeToString(b[:]), nil
}

// promotionReflog is the exact reflog message recorded on the create-only
// update-ref that creates a promotion/worktree branch.
func promotionReflog(token string) string {
	return "mako promotion " + token
}

func validPromotionToken(token string) bool {
	if !strings.HasPrefix(token, "prm_") {
		return false
	}
	rest := strings.TrimPrefix(token, "prm_")
	if len(rest) < 8 || len(rest) > 64 {
		return false
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// markPromotionWorktree writes token into the worktree's Git administrative
// directory (.git/worktrees/<name>/mako-promotion).
func markPromotionWorktree(ctx context.Context, wtPath, token string) error {
	if token == "" {
		return errors.New("empty promotion token")
	}
	gitDir, err := worktreeGitDir(ctx, wtPath)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(gitDir, promotionTokenFile), []byte(token), 0o600)
}

// ReadPromotionToken reads the mako-promotion token from wtPath's Git
// administrative directory. Errors (including missing file, invalid git dir,
// or permission failures) are always returned, never swallowed.
func ReadPromotionToken(ctx context.Context, wtPath string) (string, error) {
	gitDir, err := worktreeGitDir(ctx, wtPath)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(gitDir, promotionTokenFile))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// WorktreeMatchesToken checks whether wtPath's administrative directory holds
// token. Unlike legacy boolean helpers, read errors are returned explicitly so
// callers retain ledger records on I/O failures (B4).
func WorktreeMatchesToken(ctx context.Context, wtPath, token string) (bool, error) {
	if token == "" || wtPath == "" {
		return false, nil
	}
	got, err := ReadPromotionToken(ctx, wtPath)
	if err != nil {
		return false, err
	}
	return got == token, nil
}

// BranchExists reports whether refs/heads/<branch> currently exists in repo.
func BranchExists(ctx context.Context, repo, branch string) (bool, error) {
	if repo == "" || branch == "" {
		return false, nil
	}
	if err := checkBranch(ctx, repo, branch); err != nil {
		return false, err
	}
	_, err := gitOut(ctx, repo, nil, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		// Check whether repo is actually readable vs ref simply missing.
		if _, revErr := gitOut(ctx, repo, nil, "rev-parse", "--git-dir"); revErr != nil {
			return false, revErr
		}
		return false, nil
	}
	return true, nil
}

// WorktreeDirtyFiles partitions non-bootstrap files found in a worktree by
// git status --porcelain=v2 --untracked-files=all --ignored=matching -z.
type WorktreeDirtyFiles struct {
	Modified  []string
	Untracked []string
	Ignored   []string
}

// Empty reports whether no modified, untracked, or ignored files remain.
func (f WorktreeDirtyFiles) Empty() bool {
	return len(f.Modified) == 0 && len(f.Untracked) == 0 && len(f.Ignored) == 0
}

// All returns a sorted slice combining modified, untracked, and ignored paths.
func (f WorktreeDirtyFiles) All() []string {
	out := make([]string, 0, len(f.Modified)+len(f.Untracked)+len(f.Ignored))
	out = append(out, f.Modified...)
	out = append(out, f.Untracked...)
	out = append(out, f.Ignored...)
	slices.Sort(out)
	return slices.Compact(out)
}

// RetireTarget names the worktree and optional ownership/bootstrap metadata
// passed to Retire.
type RetireTarget struct {
	Repo         string
	WorktreePath string
	Branch       string
	BaseOID      string
	// Token, when non-empty, requires the worktree's admin mako-promotion
	// marker (and, when allow.Branch is set, the branch's single creation
	// reflog entry) to match Token.
	Token string
	// BootstrapFiles, when non-nil, strictly restricts unmodified bootstrap
	// artifact recognition to exact recorded relPath -> digest entries
	// ("sha256:<hex>" or "symlink:<target>"). When nil, Retire falls back to
	// matching unmodified shared_paths / copy_paths from .mako/worktree.toml
	// against Repo (for legacy RemoveWorktree).
	BootstrapFiles map[string]string
}

// RetireAllow selects which categories of files (and branch deletion) the
// caller has explicitly authorized Retire to remove.
type RetireAllow struct {
	Modified  bool
	Untracked bool
	Ignored   bool
	Branch    bool
}

// RetireResult reports what Retire inspected and removed.
type RetireResult struct {
	Removed       bool
	BranchDeleted bool
	Files         WorktreeDirtyFiles
}

// RetireRefusedError is returned when Retire stops non-destructively because
// of unapproved files (modified, untracked, or ignored) or ownership mismatch.
type RetireRefusedError struct {
	WorktreePath string
	Files        WorktreeDirtyFiles
	Reason       string
}

func (e *RetireRefusedError) Error() string {
	if e == nil {
		return ""
	}
	return e.Reason
}

// hashBootstrapEntry returns the canonical digest recorded in BootstrapFiles
// for rel inside wt: "symlink:<target>" for symlinks or "sha256:<hex>" for
// regular files.
func hashBootstrapEntry(wt *os.Root, rel string) (string, error) {
	native := filepath.FromSlash(rel)
	fi, err := wt.Lstat(native)
	if err != nil {
		return "", err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		target, err := wt.Readlink(native)
		if err != nil {
			return "", err
		}
		return "symlink:" + target, nil
	}
	if fi.IsDir() {
		return "dir", nil
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is neither regular file nor symlink", rel)
	}
	f, err := wt.Open(native)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func matchesBootstrapDigest(wt *os.Root, rel, want string) bool {
	if want == "" {
		return false
	}
	got, err := hashBootstrapEntry(wt, rel)
	return err == nil && got == want
}

// statusArgs is the git status that tells all a removal would lose of a work
// tree but what is in its submodules, which inspectSubmodules looks at.
var statusArgs = []string{"status", "--porcelain=v2", "--untracked-files=all", "--ignored=matching", "--ignore-submodules=dirty", "-z"}

// InspectWorktree scans wtPath using
// `git status --porcelain=v2 --untracked-files=all --ignored=matching -z`
// and returns all modified, untracked, and ignored paths excluding unmodified
// bootstrap artifacts. Those of its submodules are among them, and a submodule
// with commits not pushed is among the modified.
func InspectWorktree(ctx context.Context, repo, wtPath string, bootstrapFiles map[string]string) (WorktreeDirtyFiles, error) {
	cfg, err := LoadWorktreeConfig(repo)
	if err != nil {
		cfg = WorktreeConfig{}
	}
	_, files, err := inspectWorktreeWithMade(ctx, repo, wtPath, cfg, bootstrapFiles)
	return files, err
}

// inspectWorktreeWithMade inspects wtPath via porcelain v2 with
// --ignored=matching -z. made holds unmodified bootstrap paths safe to unlink
// before non-forced `git worktree remove`; files holds all remaining modified,
// untracked, and ignored paths.
func inspectWorktreeWithMade(ctx context.Context, repo, wtPath string, cfg WorktreeConfig, bootstrapFiles map[string]string) (made []string, files WorktreeDirtyFiles, err error) {
	out, err := gitOut(ctx, wtPath, nil, statusArgs...)
	if err != nil {
		return nil, WorktreeDirtyFiles{}, err
	}
	adminDir, err := worktreeGitDir(ctx, wtPath)
	if err != nil {
		return nil, WorktreeDirtyFiles{}, err
	}
	rawModified, rawUntracked, rawIgnored := parsePorcelainV2Dirty(out)

	wt, err := os.OpenRoot(wtPath)
	if err != nil {
		return nil, WorktreeDirtyFiles{}, err
	}
	defer wt.Close()

	var src *os.Root
	var sharedPaths []string
	var copyPrefixes []string
	strictRecorded := bootstrapFiles != nil
	if !strictRecorded && (len(cfg.SharedPaths) > 0 || len(cfg.CopyPaths) > 0) && repo != "" {
		if opened, openErr := os.OpenRoot(repo); openErr == nil {
			src = opened
			defer src.Close()
		}
		for _, raw := range cfg.SharedPaths {
			if rel, rerr := cleanWorktreeRelPath(raw); rerr == nil {
				sharedPaths = append(sharedPaths, filepath.ToSlash(rel))
			}
		}
		for _, raw := range cfg.CopyPaths {
			if rel, rerr := cleanWorktreeRelPath(raw); rerr == nil {
				copyPrefixes = append(copyPrefixes, filepath.ToSlash(rel))
			}
		}
	}

	isRecordedPrefix := func(dirPrefix string) bool {
		if strictRecorded {
			for k := range bootstrapFiles {
				if strings.HasPrefix(k, dirPrefix) {
					return true
				}
			}
			return false
		}
		trimmed := strings.TrimSuffix(dirPrefix, "/")
		for _, c := range copyPrefixes {
			if c == trimmed || strings.HasPrefix(c, dirPrefix) || strings.HasPrefix(trimmed, c+"/") {
				return true
			}
		}
		for _, s := range sharedPaths {
			if s == trimmed || strings.HasPrefix(s, dirPrefix) {
				return true
			}
		}
		return false
	}

	isBootstrapArtifact := func(p string) bool {
		clean := strings.TrimSuffix(path.Clean(p), "/")
		if clean == "" || clean == "." {
			return false
		}
		if strictRecorded {
			want, ok := bootstrapFiles[clean]
			if !ok {
				return false
			}
			return matchesBootstrapDigest(wt, clean, want)
		}
		if src == nil {
			return false
		}
		// Shared path symlink pointing to repo.
		if slices.Contains(sharedPaths, clean) {
			if checkNoIntermediateSymlink(wt, clean, clean) == nil {
				if target, lerr := wt.Readlink(filepath.FromSlash(clean)); lerr == nil &&
					filepath.Clean(target) == filepath.Join(repo, filepath.FromSlash(clean)) {
					return true
				}
			}
		}
		// Unmodified copy_paths entry matching repo.
		within := slices.ContainsFunc(copyPrefixes, func(c string) bool {
			return clean == c || strings.HasPrefix(clean, c+"/")
		})
		if within && checkNoIntermediateSymlink(wt, clean, clean) == nil && sameEntry(src, wt, filepath.FromSlash(clean)) {
			return true
		}
		return false
	}

	madeSeen := map[string]bool{}
	addMade := func(p string) {
		if !madeSeen[p] {
			madeSeen[p] = true
			made = append(made, p)
		}
	}

	// Tracked modified/staged/deleted/unmerged entries are never bootstrap-ignored.
	files.Modified = rawModified

	// Classify untracked files.
	for _, p := range rawUntracked {
		if isBootstrapArtifact(p) {
			addMade(strings.TrimSuffix(p, "/"))
		} else {
			files.Untracked = append(files.Untracked, p)
		}
	}

	// Classify ignored files/directories. When git reports an ignored directory
	// (trailing "/") that overlaps recorded BootstrapFiles or copy_paths/shared_paths,
	// expand its contents so unmodified bootstrap copies are distinguished from
	// extra user-created ignored files (such as .env or conf/extra.json).
	for _, raw := range rawIgnored {
		if strings.HasSuffix(raw, "/") {
			trimmed := strings.TrimSuffix(raw, "/")
			// A symlink to a directory is not expanded; treat as leaf artifact.
			if fi, serr := wt.Lstat(filepath.FromSlash(trimmed)); serr == nil && fi.Mode()&fs.ModeSymlink != 0 {
				if isBootstrapArtifact(trimmed) {
					addMade(trimmed)
				} else {
					files.Ignored = append(files.Ignored, trimmed)
				}
				continue
			}
			if isRecordedPrefix(raw) || (strictRecorded && bootstrapFiles[trimmed] == "dir") {
				expanded, expErr := expandDirEntries(wt, trimmed)
				if expErr != nil {
					files.Ignored = append(files.Ignored, raw)
					continue
				}
				if len(expanded) == 0 {
					if strictRecorded && bootstrapFiles[trimmed] == "dir" {
						addMade(trimmed)
					} else {
						// Empty ignored directory not owned by bootstrap: report it.
						files.Ignored = append(files.Ignored, raw)
					}
					continue
				}
				for _, child := range expanded {
					if isBootstrapArtifact(child) {
						addMade(child)
					} else {
						files.Ignored = append(files.Ignored, child)
					}
				}
				continue
			}
			files.Ignored = append(files.Ignored, raw)
			continue
		}
		if isBootstrapArtifact(raw) {
			addMade(raw)
		} else {
			files.Ignored = append(files.Ignored, raw)
		}
	}

	if err := inspectSubmodules(ctx, wtPath, adminDir, &files); err != nil {
		return nil, WorktreeDirtyFiles{}, fmt.Errorf("inspect submodules: %w", err)
	}

	slices.Sort(files.Modified)
	slices.Sort(files.Untracked)
	slices.Sort(files.Ignored)
	files.Modified = slices.Compact(files.Modified)
	files.Untracked = slices.Compact(files.Untracked)
	files.Ignored = slices.Compact(files.Ignored)
	slices.Sort(made)
	return made, files, nil
}

// expandDirEntries walks dir inside root without following symlinks and returns
// slash-separated paths of all non-directory leaf entries (regular files,
// symlinks, etc.).
func expandDirEntries(root *os.Root, dir string) ([]string, error) {
	var out []string
	err := fs.WalkDir(root.FS(), dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir && d.IsDir() {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		out = append(out, filepath.ToSlash(p))
		return nil
	})
	return out, err
}

// parsePorcelainV2Dirty parses `git status --porcelain=v2 --ignored=matching -z`.
func parsePorcelainV2Dirty(out []byte) (modified, untracked, ignored []string) {
	fields := map[byte]int{'1': 9, '2': 10, 'u': 11}
	records := strings.Split(string(out), "\x00")
	for i := 0; i < len(records); i++ {
		r := records[i]
		if len(r) < 3 {
			continue
		}
		switch {
		case fields[r[0]] > 0:
			n := fields[r[0]]
			parts := strings.SplitN(r, " ", n)
			if len(parts) < n {
				continue
			}
			modified = append(modified, parts[n-1])
			if r[0] == '2' && i+1 < len(records) {
				i++ // skip origPath
			}
		case r[0] == '?' && r[1] == ' ':
			untracked = append(untracked, r[2:])
		case r[0] == '!' && r[1] == ' ':
			ignored = append(ignored, r[2:])
		}
	}
	return modified, untracked, ignored
}

// quarantinePath is where Retire moves the worktree at wtPath: beside it, so
// that the relative paths between it and its repositories still hold.
func quarantinePath(wtPath, token string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(wtPath)), retiredPrefix+token)
}

// RetiredPath is where the worktree of wtPath marked token is while Retire
// removes it, and stays if that was cut short; "" when it is not there.
func RetiredPath(wtPath, token string) (string, error) {
	if wtPath == "" || token == "" {
		return "", nil
	}
	at := quarantinePath(wtPath, token)
	if _, err := os.Lstat(at); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	return at, nil
}

// RecoverRetired puts the worktree of repo marked token back at wtPath if a
// Retire that was cut short left it in quarantine. It fails if the worktree
// cannot go back, or git knows what is left there as a worktree no more.
func RecoverRetired(ctx context.Context, repo, wtPath, token string) error {
	unlock, err := lockRepo(ctx, repo)
	if err != nil {
		return err
	}
	defer unlock()
	retiredPath, err := RetiredPath(wtPath, token)
	if err != nil || retiredPath == "" {
		return err
	}
	matched, err := WorktreeMatchesToken(ctx, retiredPath, token)
	if err == nil && !matched {
		err = errors.New("it belongs to a different promotion token")
	}
	if err != nil {
		return fmt.Errorf("what is left of worktree %s is at %s, and has to be removed by hand: %w", wtPath, retiredPath, err)
	}
	if err := moveBackRetired(ctx, repo, retiredPath, wtPath); err != nil {
		return fmt.Errorf("worktree %s is at %s and cannot be put back: %w", wtPath, retiredPath, err)
	}
	return nil
}

func moveBackRetired(ctx context.Context, repo, retiredPath, wtPath string) error {
	if _, err := os.Lstat(wtPath); err == nil {
		return fmt.Errorf("%s is taken", wtPath)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return moveWorktree(ctx, repo, retiredPath, wtPath)
}

// FindWorktree is the path of repo's worktree marked token, wherever it was
// moved; "" if there is none, which it only says having read every mark.
func FindWorktree(ctx context.Context, repo, token string) (string, error) {
	if _, err := os.Stat(repo); errors.Is(err, fs.ErrNotExist) {
		return "", nil // its worktrees went with it
	}
	list, _, err := worktreeListing(ctx, repo, 0)
	if err != nil {
		return "", err
	}
	var unread error
	for _, e := range list[min(1, len(list)):] {
		if _, err := os.Stat(e.GetPath()); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		matched, err := WorktreeMatchesToken(ctx, e.GetPath(), token)
		switch {
		case matched:
			return e.GetPath(), nil
		case err != nil && !errors.Is(err, fs.ErrNotExist): // one git made has no mark
			unread = errors.Join(unread, fmt.Errorf("read the token of worktree %s: %w", e.GetPath(), err))
		}
	}
	return "", unread
}

// Retire executes the Move-Then-Verify worktree retirement protocol:
//
//  1. Atomically moves target.WorktreePath to .mako-retired-<token> beside it
//     via moveWorktree (non-destructive: fails before touching files if locked
//     or held open -> closes B2).
//  2. On the isolated moved path, verifies the admin mako-promotion token (when
//     target.Token != "") and scans via `git status --porcelain=v2
//     --untracked-files=all --ignored=matching -z`, in its submodules too,
//     whose commits not pushed count as modified. Any unapproved modified,
//     untracked, or ignored file (e.g. `.env`) restores the worktree to its
//     original slot (if empty) and returns *RetireRefusedError (-> closes B1).
//  3. If allow.Branch is true, while the moved worktree registration still
//     holds refs/heads/<branch>, verifies that the branch's single-entry
//     creation reflog matches target.Token, atomically deletes the branch via
//     `git update-ref -d refs/heads/<branch> <baseOID>`, and detaches the
//     retired worktree's HEAD to <baseOID> (-> closes B3, B4).
//  4. Removes verified bootstrap artifacts (and explicitly approved files if
//     allow.* is set) inside the isolated path and runs non-forced
//     `git worktree remove`. A worktree with submodules is inspected again
//     instead and removed with --force, without which git refuses.
//
// A failure at any step puts the worktree, or what is left of it, back in its
// original slot, so that it can be looked at and retired again; the error says
// where it is if it cannot go back.
func Retire(ctx context.Context, target RetireTarget, allow RetireAllow) (RetireResult, error) {
	if strings.TrimSpace(target.Repo) == "" || strings.TrimSpace(target.WorktreePath) == "" {
		return RetireResult{}, errors.New("retire: missing repo or worktree path")
	}
	if target.Branch != "" {
		if err := checkBranch(ctx, target.Repo, target.Branch); err != nil {
			return RetireResult{}, err
		}
	}
	unlock, err := lockRepo(ctx, target.Repo)
	if err != nil {
		return RetireResult{}, err
	}
	defer unlock()
	return retireLocked(ctx, target, allow)
}

func retireLocked(ctx context.Context, target RetireTarget, allow RetireAllow) (RetireResult, error) {
	repo := target.Repo
	wtPath := target.WorktreePath

	if err := checkRegistered(ctx, repo, wtPath); err != nil {
		return RetireResult{}, err
	}
	// Pre-verify ownership token before moving so we never disturb a foreign
	// worktree replaced at wtPath. Errors are returned, never swallowed (B4).
	if target.Token != "" {
		got, err := ReadPromotionToken(ctx, wtPath)
		if err != nil {
			return RetireResult{}, fmt.Errorf("verify worktree ownership token: %w", err)
		}
		if got != target.Token {
			return RetireResult{}, &RetireRefusedError{
				WorktreePath: wtPath,
				Reason:       fmt.Sprintf("worktree %s belongs to a different promotion token", wtPath),
			}
		}
	}

	// Step 1: Atomic quarantine move to .mako-retired-<token> beside it.
	leaf := target.Token
	if leaf == "" {
		tok, err := NewPromotionToken()
		if err != nil {
			return RetireResult{}, err
		}
		leaf = tok
	}
	submodules, err := hasSubmodules(ctx, wtPath)
	if err != nil {
		return RetireResult{}, fmt.Errorf("check for submodules: %w", err)
	}
	retiredPath := quarantinePath(wtPath, leaf)
	if _, err := os.Lstat(retiredPath); err == nil {
		return RetireResult{}, fmt.Errorf("quarantine move worktree: %s is taken", retiredPath)
	}
	if err := moveWorktree(ctx, repo, wtPath, retiredPath); err != nil {
		return RetireResult{}, fmt.Errorf("quarantine move worktree: %w", err)
	}

	// putBack ends a retirement that failed for cause.
	putBack := func(cause error) error {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if err := moveBackRetired(rctx, repo, retiredPath, wtPath); err != nil {
			// Not cause's type: a caller told of a refusal takes the
			// worktree to be where it was.
			return fmt.Errorf("%v; what is left of the worktree is at %s, as it could not be put back: %w", cause, retiredPath, err)
		}
		return cause
	}

	// Step 2: Re-verify token and inspect on the isolated moved path.
	if target.Token != "" {
		got, err := ReadPromotionToken(ctx, retiredPath)
		if err != nil {
			return RetireResult{}, putBack(fmt.Errorf("re-verify quarantined worktree token: %w", err))
		}
		if got != target.Token {
			return RetireResult{}, putBack(&RetireRefusedError{
				WorktreePath: wtPath,
				Reason:       fmt.Sprintf("worktree %s ownership token changed concurrently", wtPath),
			})
		}
	}

	cfg, err := LoadWorktreeConfig(repo)
	if err != nil {
		cfg = WorktreeConfig{}
	}
	made, files, err := inspectWorktreeWithMade(ctx, repo, retiredPath, cfg, target.BootstrapFiles)
	if err != nil {
		return RetireResult{}, putBack(fmt.Errorf("inspect quarantined worktree: %w", err))
	}

	refusal := func(files WorktreeDirtyFiles) error {
		unapprovedModified := len(files.Modified) > 0 && !allow.Modified
		unapprovedUntracked := len(files.Untracked) > 0 && !allow.Untracked
		unapprovedIgnored := len(files.Ignored) > 0 && !allow.Ignored
		if !unapprovedModified && !unapprovedUntracked && !unapprovedIgnored {
			return nil
		}
		return &RetireRefusedError{
			WorktreePath: wtPath,
			Files:        files,
			Reason:       formatRetireRefusedReason(wtPath, files, allow),
		}
	}
	if err := refusal(files); err != nil {
		return RetireResult{Files: files}, putBack(err)
	}

	// Step 3: While the retired worktree registration still holds the branch,
	// verify single-entry creation reflog and atomically delete via CAS
	// `update-ref -d refs/heads/<branch> <baseOID>`.
	branchDeleted := false
	if allow.Branch && target.Branch != "" {
		deleted, berr := deleteOwnedBranchWhileHeld(ctx, repo, retiredPath, target.Branch, target.BaseOID, target.Token)
		branchDeleted = deleted
		if berr != nil {
			return RetireResult{BranchDeleted: branchDeleted, Files: files}, putBack(berr)
		}
	}

	if submodules {
		// git removes such a worktree only by force, which looks at nothing:
		// what is there is looked at once more, and need not be cleaned.
		_, now, err := inspectWorktreeWithMade(ctx, repo, retiredPath, cfg, target.BootstrapFiles)
		if err == nil {
			err = refusal(now)
		}
		if err == nil {
			_, err = run(ctx, repo, nil, "worktree", "remove", "--force", "--", retiredPath)
		}
		if err != nil {
			return RetireResult{BranchDeleted: branchDeleted, Files: files}, putBack(fmt.Errorf("remove quarantined worktree: %w", err))
		}
		return RetireResult{Removed: true, BranchDeleted: branchDeleted, Files: files}, nil
	}

	// Clean verified unmodified bootstrap artifacts inside the quarantined path.
	if len(made) > 0 {
		if err := removeMade(retiredPath, made); err != nil {
			return RetireResult{BranchDeleted: branchDeleted, Files: files}, putBack(fmt.Errorf("remove bootstrap artifacts: %w", err))
		}
	}

	// Clean explicitly approved files inside the isolated quarantined path so
	// non-forced `git worktree remove` succeeds without ever passing `--force`.
	// Use `read-tree -u --reset HEAD` rather than `reset --hard HEAD` so we
	// update only the worktree's private index/tree without locking refs/heads/*.
	if allow.Modified && len(files.Modified) > 0 {
		if _, err := run(ctx, retiredPath, nil, "read-tree", "-u", "--reset", "HEAD"); err != nil {
			return RetireResult{BranchDeleted: branchDeleted, Files: files}, putBack(fmt.Errorf("reset approved modified files: %w", err))
		}
	}
	if allow.Untracked && len(files.Untracked) > 0 {
		if err := removeApprovedPaths(retiredPath, files.Untracked); err != nil {
			return RetireResult{BranchDeleted: branchDeleted, Files: files}, putBack(fmt.Errorf("remove approved untracked files: %w", err))
		}
	}
	if allow.Ignored && len(files.Ignored) > 0 {
		if err := removeApprovedPaths(retiredPath, files.Ignored); err != nil {
			return RetireResult{BranchDeleted: branchDeleted, Files: files}, putBack(fmt.Errorf("remove approved ignored files: %w", err))
		}
	}

	// Step 4: Non-forced `git worktree remove` on the retired path.
	if _, err := run(ctx, repo, nil, "worktree", "remove", "--", retiredPath); err != nil {
		return RetireResult{BranchDeleted: branchDeleted, Files: files}, putBack(fmt.Errorf("remove quarantined worktree: %w", err))
	}

	return RetireResult{
		Removed:       true,
		BranchDeleted: branchDeleted,
		Files:         files,
	}, nil
}

// deleteOwnedBranchWhileHeld atomically deletes refs/heads/<branch> at baseOID
// while retiredPath's worktree registration still holds the branch checked out,
// verifying that the branch's reflog consists strictly of the single creation
// entry written by token. After deletion it detaches retiredPath's HEAD back
// to baseOID so non-forced `git worktree remove` sees a clean worktree.
func deleteOwnedBranchWhileHeld(ctx context.Context, repo, retiredPath, branch, baseOID, token string) (bool, error) {
	if token == "" {
		return false, errors.New("refusing branch deletion without ownership token")
	}
	if err := checkHash(baseOID); err != nil {
		return false, fmt.Errorf("refusing branch deletion with invalid base OID %q: %w", baseOID, err)
	}
	ref := "refs/heads/" + branch
	exists, err := BranchExists(ctx, repo, branch)
	if err != nil {
		return false, fmt.Errorf("check branch %s: %w", branch, err)
	}
	if !exists {
		return false, nil
	}
	if sym := symbolicHeadRef(ctx, retiredPath); sym != ref {
		return false, fmt.Errorf("refusing to delete branch %s: quarantined worktree HEAD is %q, not %q", branch, sym, ref)
	}
	out, err := gitOut(ctx, repo, nil, "reflog", "show", "--format=%gs", ref)
	if err != nil {
		return false, fmt.Errorf("read reflog for %s: %w", branch, err)
	}
	var entries []string
	for line := range strings.Lines(string(out)) {
		if s := strings.TrimSpace(line); s != "" {
			entries = append(entries, s)
		}
	}
	want := promotionReflog(token)
	if len(entries) != 1 || entries[0] != want {
		return false, fmt.Errorf("refusing to delete branch %s: reflog does not match single untouched creation entry (%d entries)", branch, len(entries))
	}
	if _, err := gitOut(ctx, repo, nil, "update-ref", "-d", ref, baseOID); err != nil {
		return false, fmt.Errorf("delete branch %s at %s: %w", branch, short(baseOID), err)
	}
	// Detach retiredPath's HEAD to baseOID so its index and tracked working
	// tree still match HEAD when non-forced `git worktree remove` runs next.
	if _, err := gitOut(ctx, retiredPath, nil, "update-ref", "--no-deref", "HEAD", baseOID); err != nil {
		return true, fmt.Errorf("detach retired worktree HEAD after deleting %s: %w", branch, err)
	}
	return true, nil
}

// removeApprovedPaths removes explicitly user-approved untracked or ignored
// files/directories inside the quarantined worktree root via os.Root.
func removeApprovedPaths(wtPath string, paths []string) error {
	wt, err := os.OpenRoot(wtPath)
	if err != nil {
		return err
	}
	defer wt.Close()
	for _, raw := range paths {
		clean := strings.TrimSuffix(path.Clean(raw), "/")
		if clean == "" || clean == "." || strings.HasPrefix(clean, "..") || dotGitPath(clean) {
			continue
		}
		native := filepath.FromSlash(clean)
		if err := wt.RemoveAll(native); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		for dir := path.Dir(clean); dir != "." && dir != ""; dir = path.Dir(dir) {
			if wt.Remove(filepath.FromSlash(dir)) != nil {
				break
			}
		}
	}
	return nil
}

func formatRetireRefusedReason(wtPath string, files WorktreeDirtyFiles, allow RetireAllow) string {
	var parts []string
	var sample []string
	if len(files.Modified) > 0 && !allow.Modified {
		parts = append(parts, fmt.Sprintf("%d modified", len(files.Modified)))
		sample = append(sample, files.Modified...)
	}
	if len(files.Untracked) > 0 && !allow.Untracked {
		parts = append(parts, fmt.Sprintf("%d untracked", len(files.Untracked)))
		sample = append(sample, files.Untracked...)
	}
	if len(files.Ignored) > 0 && !allow.Ignored {
		parts = append(parts, fmt.Sprintf("%d ignored", len(files.Ignored)))
		sample = append(sample, files.Ignored...)
	}
	slices.Sort(sample)
	shown := sample[:min(len(sample), 5)]
	more := ""
	if len(sample) > len(shown) {
		more = fmt.Sprintf(" and %d more", len(sample)-len(shown))
	}
	return fmt.Sprintf("%s has changes not committed, not tracked, or ignored (%s: %s%s): commit or remove them first",
		wtPath, strings.Join(parts, ", "), strings.Join(shown, ", "), more)
}

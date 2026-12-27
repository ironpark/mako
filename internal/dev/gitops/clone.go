package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/sys/safeexec"
)

var scpLikePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9._-]+:[^\s]+$`)

// IsGitURL reports whether raw looks like a remote git repository URL
// (https://, http://, ssh://, git://, file://, or SCP-style user@host:path).
// Unsafe forms such as leading "-" options or "ext::" remote helpers return false.
func IsGitURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "-") || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "ext::") {
		return false
	}
	for _, scheme := range []string{"https://", "http://", "ssh://", "git://", "file://"} {
		if strings.HasPrefix(lower, scheme) {
			return len(s) > len(scheme)
		}
	}
	return scpLikePattern.MatchString(s)
}

// ParseGitURL validates a git URL and extracts its default repository folder
// name, owner ("host/owner"), and normalized remote ("host/owner/repo").
func ParseGitURL(raw string) (repoName, owner, remote string, err error) {
	s := strings.TrimSpace(raw)
	if !IsGitURL(s) {
		return "", "", "", fmt.Errorf("%q is not a valid git URL", s)
	}
	lower := strings.ToLower(s)
	var rawPath string
	if strings.HasPrefix(lower, "file://") {
		rawPath = strings.TrimPrefix(s, s[:len("file://")])
	} else {
		_, repoPath := RepoPath(s)
		rawPath = repoPath
		owner = urlOwner(s)
		remote = urlRemote(s)
	}
	trimmed := strings.TrimSuffix(strings.TrimRight(rawPath, "/\\"), ".git")
	if idx := strings.LastIndexAny(trimmed, "/\\"); idx >= 0 {
		repoName = trimmed[idx+1:]
	} else {
		repoName = trimmed
	}
	repoName = strings.TrimSpace(repoName)
	if repoName == "" || repoName == "." || repoName == ".." || strings.ContainsAny(repoName, `/\`) {
		return "", "", "", fmt.Errorf("cannot determine repository folder name from %q", s)
	}
	return repoName, owner, remote, nil
}

// CloneResult describes the outcome of CloneWithInfo.
type CloneResult struct {
	Path           string
	Owner          string
	Remote         string
	AlreadyExisted bool
}

// CloneOptions configures optional behavior for CloneWithOptions.
type CloneOptions struct {
	// Credential overrides HTTPS authentication for the clone without writing
	// secrets into the URL or .git/config.
	Credential *HTTPSCredential
	// SaveCredential persists Credential into Git's credential store after a
	// successful clone (via `git credential approve`).
	SaveCredential bool
}

// Clone clones rawURL into destDir, returning the canonical repository path.
// If destDir already exists and is a git checkout of the same remote, Clone
// reuses it rather than failing.
func Clone(ctx context.Context, rawURL, destDir string) (string, error) {
	res, err := CloneWithInfo(ctx, rawURL, destDir)
	if err != nil {
		return "", err
	}
	return res.Path, nil
}

// CloneWithInfo clones rawURL into destDir and returns canonical path and
// remote metadata.
func CloneWithInfo(ctx context.Context, rawURL, destDir string) (CloneResult, error) {
	return CloneWithOptions(ctx, rawURL, destDir, CloneOptions{})
}

// CloneWithOptions clones rawURL into destDir using optional HTTPS
// credentials and returns canonical path and remote metadata.
func CloneWithOptions(ctx context.Context, rawURL, destDir string, opts CloneOptions) (CloneResult, error) {
	rawURL = strings.TrimSpace(rawURL)
	_, parsedOwner, parsedRemote, err := ParseGitURL(rawURL)
	if err != nil {
		return CloneResult{}, err
	}
	destDir = filepath.Clean(strings.TrimSpace(destDir))
	if destDir == "" || !filepath.IsAbs(destDir) {
		return CloneResult{}, errors.New("destination path must be absolute")
	}

	if fi, err := os.Stat(destDir); err == nil {
		if !fi.IsDir() {
			return CloneResult{}, fmt.Errorf("destination %s already exists and is not a directory", destDir)
		}
		entries, readErr := os.ReadDir(destDir)
		if readErr != nil {
			return CloneResult{}, readErr
		}
		if len(entries) > 0 {
			// Reuse if it's already a clone of the same repository.
			_, repo, owner, remote := Head(destDir)
			sameRemote := parsedRemote != "" && remote != "" && strings.EqualFold(parsedRemote, remote)
			sameURL := repo != "" && strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(FetchURL(destDir)), ".git"), strings.TrimSuffix(rawURL, ".git"))
			if sameRemote || sameURL {
				if err := checkCloned(ctx, rawURL, destDir, opts.Credential); err != nil {
					return CloneResult{}, err
				}
				realPath := destDir
				if r, err := filepath.EvalSymlinks(destDir); err == nil {
					realPath = r
				}
				return CloneResult{
					Path:           filepath.Clean(realPath),
					Owner:          firstNonEmpty(owner, parsedOwner),
					Remote:         firstNonEmpty(remote, parsedRemote),
					AlreadyExisted: true,
				}, nil
			}
			return CloneResult{}, fmt.Errorf("destination %s already exists and is not empty", destDir)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return CloneResult{}, err
	}

	if err := cloneInto(ctx, rawURL, destDir, opts.Credential); err != nil {
		return CloneResult{}, err
	}

	if opts.Credential != nil && opts.Credential.Password != "" && IsHTTPURL(rawURL) {
		if opts.SaveCredential {
			_ = ApproveHTTPSCredential(ctx, rawURL, opts.Credential.Username, opts.Credential.Password)
		} else {
			_ = SetHTTPSCredential(rawURL, *opts.Credential)
		}
	}

	realPath := destDir
	if r, err := filepath.EvalSymlinks(destDir); err == nil {
		realPath = r
	}
	_, _, owner, remote := Head(realPath)
	return CloneResult{
		Path:   filepath.Clean(realPath),
		Owner:  firstNonEmpty(owner, parsedOwner),
		Remote: firstNonEmpty(remote, parsedRemote),
	}, nil
}

// cloneInto clones rawURL into destDir, which is not there or an empty folder.
// The clone is made beside it and takes its name once whole, so that what is
// at destDir is never part of one, however the clone ended.
func cloneInto(ctx context.Context, rawURL, destDir string, cred *HTTPSCredential) error {
	if real, err := filepath.EvalSymlinks(destDir); err == nil {
		destDir = real // a link to an empty folder stays a link
	}
	parent := filepath.Dir(destDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".mako-clone-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	made := filepath.Join(tmp, filepath.Base(destDir))
	// Quiet: it would name the folder it clones into, not the one asked for.
	out, err := safeexec.CombinedOutput(urlCommand(ctx, rawURL, cred, "clone", "--quiet", "--", rawURL, made))
	if err := gitErr(err, string(out)); err != nil {
		return err
	}
	// Windows renames onto no folder, not even an empty one.
	if err := os.Remove(destDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(made, destDir)
}

// checkCloned refuses a repository at dir that is a clone of rawURL never
// finished: one with no ref, though the remote has some to fetch.
func checkCloned(ctx context.Context, rawURL, dir string, cred *HTTPSCredential) error {
	refs, err := gitOut(ctx, dir, nil, "for-each-ref", "--count=1")
	if err != nil || len(refs) > 0 {
		return err
	}
	heads, err := outputOf(urlCommand(ctx, rawURL, cred, "ls-remote", "--quiet", "--", rawURL))
	if err != nil {
		return err
	}
	if len(heads) > 0 {
		return fmt.Errorf("%s holds a clone of %s that was not finished: remove it to clone again", dir, rawURL)
	}
	return nil
}

// urlCommand is a git that reaches the remote at rawURL, of no repository yet,
// with cred or the credentials known for it.
func urlCommand(ctx context.Context, rawURL string, cred *HTTPSCredential, args ...string) *exec.Cmd {
	cmd := gitProcess(ctx, args...)
	if origin := HTTPSOrigin(rawURL); origin != "" {
		cmd.Env = appendHTTPSAuthEnv(cmd.Env, []string{origin}, cred)
	}
	return cmd
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

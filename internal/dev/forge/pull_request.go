package forge

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// What GitHub allows in the names of owners and repositories. A company's
// managed users have an underscore in theirs.
var (
	ownerName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,39}$`)
	repoName  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// PullRequestURL is the address of the GitHub pull request that address is
// of, or of a page of, without what follows its number. It is in lower case,
// as GitHub tells no names apart by theirs.
func PullRequestURL(address string) (string, error) {
	g, n, err := pullRequestOf(address)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("https://%s/%s/pull/%d", githubHost, g.full(), n), nil
}

func pullRequestOf(address string) (*github, int64, error) {
	bad := fmt.Errorf("%q is not a GitHub pull request, as https://%s/owner/repo/pull/1", address, githubHost)
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, githubHost) {
		return nil, 0, bad
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	// With . or .. in it, a browser takes the address for another one, and it
	// takes \ for /.
	if slices.Contains(parts, ".") || slices.Contains(parts, "..") || strings.Contains(u.Path, `\`) {
		return nil, 0, bad
	}
	if len(parts) < 4 || parts[2] != "pull" || !ownerName.MatchString(parts[0]) || !repoName.MatchString(parts[1]) {
		return nil, 0, bad
	}
	n, err := strconv.ParseInt(parts[3], 10, 32)
	if err != nil || n < 1 {
		return nil, 0, bad
	}
	return &github{owner: strings.ToLower(parts[0]), repo: strings.ToLower(parts[1])}, n, nil
}

// ErrNoPullRequest is a number that no pull request of the repository has.
// ErrPullRequestUnread is one GitHub does not answer for, though it answers
// for others, as in a repository it does not show this node's login.
var (
	ErrNoPullRequest     = errors.New("no such pull request")
	ErrPullRequestUnread = errors.New("the pull request cannot be read")
)

// PullRequestState is the state of the GitHub pull request at address: open,
// merged or closed. An error that is neither of the above is GitHub refusing
// or not reached, as it would be for any other.
func PullRequestState(ctx context.Context, address string) (string, error) {
	g, n, err := pullRequestOf(address)
	if err != nil {
		return "", err
	}
	var data struct {
		Repository struct {
			PullRequest struct {
				State string `json:"state"`
			} `json:"pullRequest"`
		} `json:"repository"`
	}
	err = g.graphql(ctx, `query($owner: String!, $repo: String!, $n: Int!) {
		repository(owner: $owner, name: $repo) { pullRequest(number: $n) { state } }
	}`, map[string]any{"owner": g.owner, "repo": g.repo, "n": n}, &data)
	if refused, ok := errors.AsType[graphqlErrors](err); ok {
		switch {
		case refused.has("RATE_LIMITED"): // it says nothing of the pull request
			return "", err
		case refused.only("NOT_FOUND", "repository", "pullRequest"):
			return "", fmt.Errorf("%w: %w", ErrNoPullRequest, err)
		case refused.about("repository"):
			return "", fmt.Errorf("%w: %w", ErrPullRequestUnread, err)
		}
	}
	if err != nil {
		return "", err
	}
	switch state := strings.ToLower(data.Repository.PullRequest.State); state {
	case protocol.PullRequestOpen, protocol.PullRequestMerged, protocol.PullRequestClosed:
		return state, nil
	default:
		return "", fmt.Errorf("%w: its state is %q", ErrPullRequestUnread, state)
	}
}

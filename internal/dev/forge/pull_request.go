package forge

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// PullRequestURL is the address of the GitHub pull request that address is
// of, or of a page of, without what follows its number.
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
	if len(parts) < 4 || parts[0] == "" || parts[1] == "" || parts[2] != "pull" {
		return nil, 0, bad
	}
	n, err := strconv.ParseInt(parts[3], 10, 32)
	if err != nil || n < 1 {
		return nil, 0, bad
	}
	return &github{owner: parts[0], repo: parts[1]}, n, nil
}

// PullRequestState is the state of the GitHub pull request at address: open,
// merged or closed.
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
	return strings.ToLower(data.Repository.PullRequest.State), err
}

package forge

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// GitHub is read and acted on through its API, REST and GraphQL, as its
// CLI, gh, does, with the login the node's user gave gh, or a token of
// theirs: see token. What gh asks of it, and how it finds a repository's
// and a branch's, is followed here, from github.com/cli/cli; gh itself is
// not needed.

const (
	githubHost    = "github.com"
	githubAPI     = "https://api.github.com"
	githubGraphQL = githubAPI + "/graphql"
)

// github is a repository on GitHub.
type github struct {
	owner, repo    string
	issuesDisabled bool
}

func (*github) name() string { return "github" }

func (g *github) ops() []string {
	ops := []string{protocol.ForgeOpCheckout, protocol.ForgeOpFetchPR, protocol.ForgeOpComment, protocol.ForgeOpReview,
		protocol.ForgeOpRerun, protocol.ForgeOpCancel, protocol.ForgeOpFailedLogs,
		protocol.ForgeOpViewed, protocol.ForgeOpUnviewed, protocol.ForgeOpBase, protocol.ForgeOpMerge,
		protocol.ForgeOpMergeStack, protocol.ForgeOpDiff,
		protocol.ForgeOpCreateRelease, protocol.ForgeOpDeleteRelease,
		protocol.ForgeOpPRDraft, protocol.ForgeOpPREdit}
	if !g.issuesDisabled {
		ops = append(ops, protocol.ForgeOpCreateIssue)
	}
	return ops
}

// full is the repository as owner/name.
func (g *github) full() string { return g.owner + "/" + g.repo }

// path is the path of the repository's REST API, with what follows it.
func (g *github) path(rest string) string {
	return "/repos/" + url.PathEscape(g.owner) + "/" + url.PathEscape(g.repo) + rest
}

// gitHubOf is the GitHub repository of the work tree at root, found as gh
// finds it: the remote gh repo set-default chose, else the first of the
// remotes that fetch from GitHub, upstream, github and origin before the
// rest; else the GitHub repository a remote pushes to. It is nil for none.
func gitHubOf(root string) *github {
	urls := gitops.RemoteURLs(root)
	var fetched []gitops.RemoteURL
	for _, u := range urls {
		if !u.Push && gitHubRepo(u.URL) != "" {
			fetched = append(fetched, u)
		}
	}
	for _, u := range fetched {
		switch resolved := gitops.Config(root, "remote", u.Remote, "gh-resolved"); {
		case resolved == "base":
			return repoNamed(gitHubRepo(u.URL))
		case resolved != "":
			if _, _, ok := ownerRepo(resolved); ok {
				return repoNamed(resolved)
			}
		}
	}
	if len(fetched) > 0 {
		rank := func(u gitops.RemoteURL) int {
			if i := slices.Index([]string{"upstream", "github", "origin"}, u.Remote); i >= 0 {
				return i
			}
			return 3
		}
		slices.SortStableFunc(fetched, func(a, b gitops.RemoteURL) int { return cmp.Compare(rank(a), rank(b)) })
		return repoNamed(gitHubRepo(fetched[0].URL))
	}
	for _, u := range urls {
		if repo := gitHubRepo(u.URL); repo != "" {
			return repoNamed(repo)
		}
	}
	return nil
}

// repoNamed is the GitHub repository owner/name.
func repoNamed(full string) *github {
	owner, repo, _ := ownerRepo(full)
	return &github{owner: owner, repo: repo}
}

// gitHubRepo is owner/name of a github.com remote URL, "" for another's.
func gitHubRepo(url string) string {
	host, path := gitops.RepoPath(url)
	if _, _, ok := ownerRepo(path); host != githubHost || !ok {
		return ""
	}
	return path
}

// remoteOf is the remote of the work tree at root that fetches from the
// GitHub repository full, owner/name, and its URL: "" and GitHub's own
// URL of it when no remote does.
func remoteOf(root, full string) (remote, fetch string) {
	for _, u := range gitops.RemoteURLs(root) {
		if !u.Push && strings.EqualFold(gitHubRepo(u.URL), full) {
			return u.Remote, u.URL
		}
	}
	for _, u := range gitops.RemoteURLs(root) {
		if strings.EqualFold(gitHubRepo(u.URL), full) {
			return "", u.URL
		}
	}
	return "", "https://" + githubHost + "/" + full + ".git"
}

// The API's.

// rest makes a request of the REST API, at path under it, its body JSON,
// and reads the reply into v.
func (g *github) rest(ctx context.Context, method, path string, body, v any) error {
	out, err := githubCall(ctx, method, githubAPI+path, "", body)
	if err != nil || v == nil || len(out) == 0 {
		return err
	}
	return json.Unmarshal(out, v)
}

// restUpload is rest without hostClient's 30s total timeout, bounded by ctx
// instead, for multi-megabyte blob uploads over slower uplinks.
func (g *github) restUpload(ctx context.Context, method, path string, body, v any) error {
	client := &http.Client{Transport: hostClient.Transport}
	out, _, err := githubResponseWith(ctx, client, method, githubAPI+path, "", body)
	if err != nil || v == nil || len(out) == 0 {
		return err
	}
	return json.Unmarshal(out, v)
}

// githubPageSize is the most items GitHub gives a page.
const githubPageSize = 100

// githubList reads a list of the repository's at path with query, a page at a
// time, to its end or to limit items. GitHub names a next page in its Link
// header, and leaves that out where all is on one.
func githubList[S ~[]E, E any](ctx context.Context, g *github, path, query string, limit int) (S, error) {
	if query != "" {
		query += "&"
	}
	u := fmt.Sprintf("%s%s?%sper_page=%d&page=", githubAPI, g.path(path), query, min(limit, githubPageSize))
	return readPages[S](limit, func(page int) ([]byte, http.Header, error) {
		return githubResponse(ctx, http.MethodGet, u+strconv.Itoa(page), "", nil)
	}, func(hdr http.Header, _ int) bool {
		_, hasNext := linkHeaderHasNext(hdr.Values("Link"))
		return hasNext
	})
}

// graphql asks the GraphQL API query, with vars, and reads its data into
// v. An error of the API's is one, though some data came with it.
func (g *github) graphql(ctx context.Context, query string, vars map[string]any, v any) error {
	out, err := githubCall(ctx, http.MethodPost, githubGraphQL, "", map[string]any{"query": query, "variables": vars})
	if err != nil {
		return err
	}
	var reply struct {
		Data   json.RawMessage `json:"data"`
		Errors []graphqlError  `json:"errors"`
	}
	if err := json.Unmarshal(out, &reply); err != nil {
		return fmt.Errorf("cannot read what GitHub answered: %w", err)
	}
	if len(reply.Errors) > 0 {
		return graphqlErrors(reply.Errors)
	}
	return json.Unmarshal(reply.Data, v)
}

// graphqlErrors is what GitHub said of a query it took but could not answer.
type graphqlErrors []graphqlError

type graphqlError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	// Path is the field of the query it is about: names, and the indexes of
	// lists.
	Path []any `json:"path"`
}

func (e graphqlErrors) Error() string {
	msgs := make([]string, len(e))
	for i, one := range e {
		msgs[i] = one.Message
	}
	return strings.Join(msgs, "; ")
}

// only reports whether each of e is a kind about the field at path.
func (e graphqlErrors) only(kind string, path ...any) bool {
	return !slices.ContainsFunc(e, func(one graphqlError) bool { return one.Type != kind || !slices.Equal(one.Path, path) })
}

// about reports whether each of e is about field of the query, or that the login
// may not see something, rather than of GitHub itself.
func (e graphqlErrors) about(field string) bool {
	return !slices.ContainsFunc(e, func(one graphqlError) bool {
		return one.Type != "NOT_FOUND" && one.Type != "FORBIDDEN" && (len(one.Path) == 0 || one.Path[0] != field)
	})
}

func (e graphqlErrors) has(kind string) bool {
	return slices.ContainsFunc(e, func(one graphqlError) bool { return one.Type == kind })
}

// githubCall makes a request of GitHub's API with the node's login, its
// body JSON, and returns the reply's, as accept asks for it, JSON by
// default. A redirect, as to a log, is followed without the login.
func githubCall(ctx context.Context, method, u, accept string, body any) ([]byte, error) {
	out, _, err := githubResponse(ctx, method, u, accept, body)
	return out, err
}

// githubResponse is githubCall, returning the reply's header too.
func githubResponse(ctx context.Context, method, u, accept string, body any) ([]byte, http.Header, error) {
	return githubResponseWith(ctx, hostClient, method, u, accept, body)
}

func githubResponseWith(ctx context.Context, client *http.Client, method, u, accept string, body any) ([]byte, http.Header, error) {
	tok, err := githubToken(ctx)
	if err != nil {
		return nil, nil, err
	}
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, in)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", cmp.Or(accept, "application/vnd.github+json"))
	req.Header.Set("Authorization", "token "+tok)
	req.Header.Set("User-Agent", "mako")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusUnauthorized {
			forgetGitHubToken()
		}
		return nil, nil, githubError(resp, out)
	}
	return out, resp.Header, nil
}

// ErrTooSlow is a request that GitHub itself gave up on, which says nothing of
// any other.
var ErrTooSlow = errors.New("the request took GitHub too long")

// githubError is what GitHub said of a request it refused.
func githubError(resp *http.Response, out []byte) error {
	var e struct {
		Message string `json:"message"`
		Errors  []struct {
			Message string `json:"message"`
			Field   string `json:"field"`
			Code    string `json:"code"`
		} `json:"errors"`
	}
	_ = json.Unmarshal(out, &e)
	msg := cmp.Or(e.Message, strings.TrimSpace(string(out)), resp.Status)
	var more []string
	for _, x := range e.Errors {
		switch {
		case x.Message != "":
			more = append(more, x.Message)
		case x.Field != "":
			more = append(more, x.Field+" "+x.Code)
		}
	}
	if len(more) > 0 {
		msg += ": " + strings.Join(more, "; ")
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return fmt.Errorf("GitHub refused this node's login (%s): %w", msg, errNoLogin)
	case http.StatusBadGateway, http.StatusGatewayTimeout:
		return fmt.Errorf("GitHub answered %s: %s: %w", resp.Status, msg, ErrTooSlow)
	}
	return fmt.Errorf("GitHub answered %s: %s", resp.Status, msg)
}

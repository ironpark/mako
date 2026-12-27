package forge

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A Forgejo or Gitea is read and acted on through its API, at https on the
// host a remote names, with the credentials git keeps for that host, as
// git credential fill gives them: the token a credential helper or manager
// was given, whatever the remote's own protocol. Without one, what is
// public is read.

// gitea is a repository on a Forgejo or Gitea.
type gitea struct {
	flavor      string // forgejo or gitea
	host        string
	owner, repo string
	url         string // the remote's, which fetches its pull requests
}

func (g *gitea) name() string { return g.flavor }

// ops leaves out what the API cannot do: run a workflow again, cancel it,
// or give its logs.
func (g *gitea) ops() []string {
	return []string{protocol.ForgeOpCheckout, protocol.ForgeOpFetchPR, protocol.ForgeOpComment, protocol.ForgeOpReview,
		protocol.ForgeOpBase, protocol.ForgeOpMerge, protocol.ForgeOpMergeStack, protocol.ForgeOpDiff,
		protocol.ForgeOpCreateRelease, protocol.ForgeOpDeleteRelease,
		protocol.ForgeOpCreateIssue, protocol.ForgeOpPRDraft, protocol.ForgeOpPREdit}
}

// hostClient asks the forges, a read asked again by the ETag it was
// answered with (etagTransport).
var hostClient = &http.Client{Timeout: 30 * time.Second, Transport: newETagTransport(http.DefaultTransport, 256)}

// How long a host's credentials are kept, and what it is: a host that is
// no Forgejo or Gitea is asked again less often. One that did not answer may
// be either, so what it is is not kept; but as each try of a host that drops
// what it is sent, as one reached over SSH alone may, takes flavorWait, it is
// left alone for silentTTL after one.
const (
	tokenTTL  = 10 * time.Minute
	flavorTTL = 10 * time.Minute
	notTTL    = time.Hour
	silentTTL = 30 * time.Second
)

// How long a lookup may take, whoever still waits for it: git's helpers may
// ask the user to unlock a keychain.
const (
	tokenWait  = 30 * time.Second
	flavorWait = 5 * time.Second
	viewerWait = 5 * time.Second
)

const maxKeptEntries = 64

type kept struct {
	value string
	err   error
	until time.Time
}

type keptCall struct {
	done  chan struct{} // closed when value and err are set
	value string
	err   error
}

// keptMap keeps values by key until they expire, releasing its mutex during
// lookup I/O, coalescing concurrent in-flight lookups per key, and bounding
// capacity to maxSize entries.
type keptMap struct {
	mu       sync.Mutex
	m        map[string]kept
	inflight map[string]*keptCall
	maxSize  int
}

func newKeptMap(maxSize int) *keptMap {
	return &keptMap{
		m:        map[string]kept{},
		inflight: map[string]*keptCall{},
		maxSize:  maxSize,
	}
}

var (
	flavors      = newKeptMap(maxKeptEntries)
	tokens       = newKeptMap(maxKeptEntries)
	giteaViewers = newKeptMap(maxKeptEntries)
)

// lookup finds a value and says how long to keep it, not at all for 0. An
// error is no value: it says that none could be found out, not that there is
// none, and is kept as itself.
type lookup func(ctx context.Context) (value string, keep time.Duration, err error)

// get is the value kept by key, or what look finds within wait. A lookup is
// everyone's who asks for the key meanwhile, so it runs on when the one who
// began it is gone; each waits for it as long as their own ctx lasts.
func (k *keptMap) get(ctx context.Context, key string, wait time.Duration, look lookup) (string, error) {
	k.mu.Lock()
	if v, ok := k.m[key]; ok && time.Now().Before(v.until) {
		k.mu.Unlock()
		return v.value, v.err
	}
	c, ok := k.inflight[key]
	if !ok {
		c = &keptCall{done: make(chan struct{})}
		if k.inflight == nil {
			k.inflight = map[string]*keptCall{}
		}
		k.inflight[key] = c
		go func() {
			lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wait)
			defer cancel()
			var keep time.Duration
			c.value, keep, c.err = look(lctx)
			k.mu.Lock()
			k.put(key, kept{value: c.value, err: c.err}, keep)
			delete(k.inflight, key)
			k.mu.Unlock()
			close(c.done)
		}()
	}
	k.mu.Unlock()

	select {
	case <-c.done:
		return c.value, c.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// put keeps v by key for d, in place of what expires first when the map is
// full, or drops what is kept by key when d is 0. k.mu is held.
func (k *keptMap) put(key string, v kept, d time.Duration) {
	delete(k.m, key)
	if d <= 0 {
		return
	}
	if k.m == nil {
		k.m = map[string]kept{}
	}
	now := time.Now()
	if k.maxSize > 0 && len(k.m) >= k.maxSize {
		maps.DeleteFunc(k.m, func(_ string, old kept) bool { return !now.Before(old.until) })
	}
	if k.maxSize > 0 && len(k.m) >= k.maxSize {
		var first string
		for ek, old := range k.m {
			if first == "" || old.until.Before(k.m[first].until) {
				first = ek
			}
		}
		delete(k.m, first)
	}
	v.until = now.Add(d)
	k.m[key] = v
}

func viewerCacheKey(host, tok string) string {
	h := sha256.New()
	h.Write([]byte(host))
	h.Write([]byte{0})
	h.Write([]byte(tok))
	return hex.EncodeToString(h.Sum(nil))
}

// version is what a version endpoint answers.
type version struct {
	Version string `json:"version"`
}

// giteaAt is what host serves, forgejo or gitea, "" for neither. Only an
// answer of the host's says that; without one, it is an error.
func giteaAt(ctx context.Context, host string) (string, error) {
	return flavors.get(ctx, host, flavorWait, func(ctx context.Context) (string, time.Duration, error) {
		var v version
		if status, err := getVersion(ctx, "https://"+host+"/api/v1/version", &v); err != nil {
			var keep time.Duration
			if ctx.Err() != nil {
				keep = silentTTL
			}
			return "", keep, fmt.Errorf("cannot tell what forge %s is: %w", host, err)
		} else if status >= 300 || v.Version == "" {
			return "", notTTL, nil
		}
		var fj version
		if _, err := getVersion(ctx, "https://"+host+"/api/forgejo/v1/version", &fj); err != nil {
			return "", 0, fmt.Errorf("cannot tell what forge %s is: %w", host, err)
		}
		if fj.Version != "" {
			return "forgejo", flavorTTL, nil
		}
		return "gitea", flavorTTL, nil
	})
}

// getVersion reads the version endpoint u into v, which stays empty when what
// answers there is not one, and returns the status answered. A server that
// says it cannot answer now has not answered.
func getVersion(ctx context.Context, u string, v *version) (int, error) {
	body, status, err := callStatus(ctx, http.MethodGet, u, "", nil)
	switch {
	case status == 0, status >= 500, status == http.StatusTooManyRequests, status == http.StatusRequestTimeout:
		return status, err
	case err == nil:
		_ = json.Unmarshal(body, v)
	}
	return status, nil
}

// token is the password git keeps for host, which for a forge is a token,
// "" for none. git asks no one: a credential it does not have is none. It is
// an error when git could not be asked, as it is not known then whether there
// is one.
func token(ctx context.Context, host string) (string, error) {
	if cred, ok := gitops.GetHTTPSCredential("https://" + host); ok && cred.Password != "" {
		return cred.Password, nil
	}
	return tokens.get(ctx, host, tokenWait, func(ctx context.Context) (string, time.Duration, error) {
		cmd := exec.CommandContext(ctx, "git", "credential", "fill")
		cmd.Stdin = strings.NewReader("protocol=https\nhost=" + host + "\n\n")
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never", "GIT_ASKPASS=", "SSH_ASKPASS=")
		cmd.WaitDelay = time.Second // a helper outlives git with its output open
		out, err := safeexec.Output(cmd)
		if err != nil {
			exit, exited := errors.AsType[*exec.ExitError](err)
			if ctx.Err() == nil && (exited && exit.Exited() || errors.Is(err, exec.ErrNotFound)) {
				return "", noLoginTTL, nil // git has none, or there is no git to keep one
			}
			return "", 0, fmt.Errorf("cannot ask git for %s's credentials: %w", host, cmp.Or(ctx.Err(), err))
		}
		for line := range strings.Lines(string(out)) {
			if p, ok := strings.CutPrefix(strings.TrimSpace(line), "password="); ok && p != "" {
				return p, tokenTTL, nil
			}
		}
		return "", noLoginTTL, nil
	})
}

// viewer returns the authenticated Forgejo/Gitea account login for g.host when
// a token is configured, or "" when unauthenticated or unknown.
func (g *gitea) viewer(ctx context.Context) string {
	tok, err := token(ctx, g.host)
	if err != nil || tok == "" {
		return ""
	}
	login, _ := giteaViewers.get(ctx, viewerCacheKey(g.host, tok), viewerWait, func(ctx context.Context) (string, time.Duration, error) {
		var u struct {
			Login    string `json:"login"`
			Username string `json:"username"`
		}
		if err := getJSON(ctx, "https://"+g.host+"/api/v1/user", tok, &u); err != nil {
			return "", 0, err
		}
		login := cmp.Or(strings.TrimSpace(u.Login), strings.TrimSpace(u.Username))
		if login == "" {
			return "", 0, nil
		}
		return login, tokenTTL, nil
	})
	return login
}

// getJSON reads a JSON document into v.
func getJSON(ctx context.Context, u, tok string, v any) error {
	body, err := call(ctx, http.MethodGet, u, tok, nil)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, v)
}

// call makes a request of an API, its body JSON, and returns the reply's.
func call(ctx context.Context, method, u, tok string, body any) ([]byte, error) {
	out, _, err := callStatus(ctx, method, u, tok, body)
	return out, err
}

// callStatus is call, saying too the status the API answered with.
func callStatus(ctx context.Context, method, u, tok string, body any) ([]byte, int, error) {
	out, status, _, err := callResponse(ctx, method, u, tok, body)
	return out, status, err
}

// callResponse is callStatus, returning the response headers as well.
func callResponse(ctx context.Context, method, u, tok string, body any) ([]byte, int, http.Header, error) {
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, nil, err
		}
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, in)
	if err != nil {
		return nil, 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tok != "" {
		req.Header.Set("Authorization", "token "+tok)
	}
	resp, err := hostClient.Do(req)
	if err != nil {
		return nil, 0, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, 0, nil, err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(out, &e)
		return nil, resp.StatusCode, resp.Header, fmt.Errorf("%s answered %s: %s", req.URL.Host, resp.Status, cmp.Or(e.Message, strings.TrimSpace(string(out))))
	}
	return out, resp.StatusCode, resp.Header, nil
}

// api makes a request of the repository's API, at path under it.
func (g *gitea) api(ctx context.Context, method, path string, body, v any) error {
	_, err := g.apiWithHeaders(ctx, method, path, body, v)
	return err
}

func (g *gitea) apiWithHeaders(ctx context.Context, method, path string, body, v any) (http.Header, error) {
	tok, err := token(ctx, g.host)
	if err != nil {
		return nil, err
	}
	out, _, hdr, err := callResponse(ctx, method, g.apiURL(path), tok, body)
	if err != nil || v == nil {
		return hdr, err
	}
	return hdr, json.Unmarshal(out, v)
}

func (g *gitea) apiURL(path string) string {
	return "https://" + g.host + "/api/v1/repos/" + url.PathEscape(g.owner) + "/" + url.PathEscape(g.repo) + path
}

// What the API gives.

type gPR struct {
	Number    int64     `json:"number"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	State     string    `json:"state"`
	Merged    bool      `json:"merged"`
	Draft     bool      `json:"draft"`
	HTMLURL   string    `json:"html_url"`
	Updated   time.Time `json:"updated_at"`
	User      user      `json:"user"`
	Labels    []label   `json:"labels"`
	Comments  int64     `json:"comments"`
	Assignee  *user     `json:"assignee"`
	Assignees []user    `json:"assignees"`
	Head      struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
	PullRequest *struct{} `json:"pull_request"` // an issue's, when it is a pull request
}

type gComment struct {
	User    user      `json:"user"`
	Body    string    `json:"body"`
	Created time.Time `json:"created_at"`
}

type gReview struct {
	ID        int64     `json:"id"`
	User      user      `json:"user"`
	Body      string    `json:"body"`
	State     string    `json:"state"`
	Submitted time.Time `json:"submitted_at"`
	Comments  int64     `json:"comments_count"`
}

type gTask struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	Title      string    `json:"display_title"`
	HeadBranch string    `json:"head_branch"`
	HeadSHA    string    `json:"head_sha"`
	Event      string    `json:"event"`
	Status     string    `json:"status"`
	URL        string    `json:"url"`
	Updated    time.Time `json:"updated_at"`
	Started    time.Time `json:"run_started_at"`
}

// proto is a pull request, or an issue, as a list shows it.
func (p gPR) proto(kind string) *protocol.ForgeItem {
	state := strings.ToUpper(p.State)
	if p.Merged {
		state = "MERGED"
	}
	it := &protocol.ForgeItem{
		Kind: kind, Number: p.Number, Title: p.Title, Author: p.User.Login, State: state, Url: p.HTMLURL,
		Updated: protocol.Time(p.Updated), Head: p.Head.Ref, Base: p.Base.Ref, HeadOid: p.Head.SHA,
		Draft: p.Draft, // titled as the server takes a draft's
	}
	if o, _, ok := ownerRepo(p.Head.Repo.FullName); ok {
		it.HeadOwner = o
	}
	if p.Comments > 0 {
		it.CommentsCount = uint32(min(p.Comments, math.MaxUint32))
	}
	for _, l := range p.Labels {
		if l.Name == "" {
			continue
		}
		it.Labels = append(it.Labels, l.Name)
		if c := normalizeLabelColor(l.Color); c != "" {
			if it.LabelColors == nil {
				it.LabelColors = make(map[string]string)
			}
			it.LabelColors[l.Name] = c
		}
	}
	seenAssignees := map[string]bool{}
	addAssignee := func(u user) {
		login := strings.TrimSpace(cmp.Or(u.Login, u.Username))
		if login != "" && !seenAssignees[login] {
			seenAssignees[login] = true
			it.Assignees = append(it.Assignees, login)
		}
	}
	for _, a := range p.Assignees {
		addAssignee(a)
	}
	if p.Assignee != nil {
		addAssignee(*p.Assignee)
	}
	return it
}

// proto is a run as a list shows it: its status split into GitHub's
// status and conclusion.
func (t gTask) proto() *protocol.ForgeItem {
	status, conclusion := "completed", t.Status
	switch t.Status {
	case "waiting", "blocked":
		status, conclusion = "queued", ""
	case "running":
		status, conclusion = "in_progress", ""
	}
	return &protocol.ForgeItem{
		Kind: protocol.ForgeRuns, Number: t.ID, Title: cmp.Or(t.Title, t.Name), State: status, Checks: conclusion,
		Url: t.URL, Updated: protocol.Time(t.Updated), Head: t.HeadBranch, HeadOid: t.HeadSHA, Workflow: t.Name, Event: t.Event,
		Started: protocol.Time(t.Started),
	}
}

// listState is what a list asks for as the API's state.
func listState(s string) (string, error) {
	switch s = cmp.Or(s, "open"); s {
	case "open", "closed", "all":
		return s, nil
	}
	return "", fmt.Errorf("%q is not a state to list", s)
}

func (g *gitea) list(ctx context.Context, r *protocol.ForgeList) (*protocol.ForgeItems, error) {
	maxItems := r.GetMax()
	if maxItems <= 0 {
		maxItems = 50
	}
	limit := strconv.FormatInt(min(maxItems, 50), 10)
	branch := r.GetBranch()
	if r.GetCurrent() && r.GetKind() != protocol.ForgeRelease {
		if branch = gitops.Branch(r.GetRoot()); branch == "" {
			return &protocol.ForgeItems{}, nil
		}
	}
	out := &protocol.ForgeItems{}
	switch r.GetKind() {
	case protocol.ForgeRuns:
		var tasks struct {
			Runs []gTask `json:"workflow_runs"`
		}
		if err := g.api(ctx, http.MethodGet, "/actions/tasks?limit="+limit, nil, &tasks); err != nil {
			return nil, err
		}
		for _, t := range tasks.Runs {
			if branch == "" || t.HeadBranch == branch {
				out.Items = append(out.Items, t.proto())
			}
		}
	case protocol.ForgePR:
		state, err := listState(r.GetState())
		if err != nil {
			return nil, err
		}
		if branch != "" && (r.GetCurrent() || r.GetAllPrs()) {
			out.BranchMatched = true
			if r.GetRoot() != "" {
				if n, ok := pullRef(gitops.Config(r.GetRoot(), "branch", branch, "merge")); ok {
					var pr gPR
					if err := g.api(ctx, http.MethodGet, fmt.Sprintf("/pulls/%d", n), nil, &pr); err != nil {
						return nil, err
					}
					if !r.GetAllPrs() {
						out.Items = append(out.Items, g.prItem(pr))
						break
					}
					var others []*protocol.ForgeItem
					if pr.Head.Ref != "" {
						prs, err := g.fetchBranchPRs(ctx, r.GetOrder())
						if err != nil {
							return nil, err
						}
						for _, cand := range g.pullRefSiblings(pr, prs) {
							others = append(others, g.prItem(cand))
						}
					}
					out.Items = branchPRList(g.prItem(pr), others, r.GetMax())
					break
				}
			}
			prs, err := g.fetchBranchPRs(ctx, r.GetOrder())
			if err != nil {
				return nil, err
			}
			p, linked, ok := g.matchBranchPRs(r.GetRoot(), branch, prs, r.GetAllPrs())
			switch {
			case !ok:
			case r.GetAllPrs():
				others := make([]*protocol.ForgeItem, 0, len(linked))
				for _, l := range linked {
					others = append(others, g.prItem(l))
				}
				out.Items = branchPRList(g.prItem(p), others, r.GetMax())
			default:
				out.Items = append(out.Items, g.prItem(p))
			}
			break
		}
		if branch != "" {
			state = "all" // the branch's, whatever became of it
		}
		var prs []gPR
		if err := g.api(ctx, http.MethodGet, pullsPath(r.GetOrder(), state, limit), nil, &prs); err != nil {
			return nil, err
		}
		for _, p := range prs {
			// The branch's own, not a fork's of the same name.
			if branch == "" || p.Head.Ref == branch && g.own(p) {
				out.Items = append(out.Items, g.prItem(p))
			}
		}
		if branch != "" && len(out.Items) > 1 {
			out.Items = out.Items[:1]
		}
	case protocol.ForgeIssue:
		state, err := listState(r.GetState())
		if err != nil {
			return nil, err
		}
		var issues []gPR
		if err := g.api(ctx, http.MethodGet, "/issues?type=issues&state="+state+"&limit="+limit, nil, &issues); err != nil {
			return nil, err
		}
		for _, i := range issues {
			if i.PullRequest == nil {
				out.Items = append(out.Items, i.proto(protocol.ForgeIssue))
			}
		}
	case protocol.ForgeRelease:
		var rels []release
		if err := g.api(ctx, http.MethodGet, "/releases?limit="+limit, nil, &rels); err != nil {
			return nil, err
		}
		for _, rel := range rels {
			out.Items = append(out.Items, rel.proto(false))
		}
		markLatestRelease(out.Items)
	}
	return out, nil
}

func (g *gitea) view(ctx context.Context, r *protocol.ForgeView) (*protocol.ForgeDetail, error) {
	n := r.GetNumber()
	switch r.GetKind() {
	case protocol.ForgeRuns:
		// The API has no run of its own to read, only the list of them.
		items, err := g.list(ctx, &protocol.ForgeList{Root: r.GetRoot(), Kind: protocol.ForgeRuns})
		if err != nil {
			return nil, err
		}
		for _, it := range items.GetItems() {
			if it.GetNumber() == n {
				return &protocol.ForgeDetail{Item: it}, nil
			}
		}
		return nil, fmt.Errorf("no run %d among the latest", n)
	case protocol.ForgeIssue:
		var issue gPR
		var comments []gComment
		var viewer string
		err := all(
			func() error { return g.api(ctx, http.MethodGet, fmt.Sprintf("/issues/%d", n), nil, &issue) },
			func() error { return g.api(ctx, http.MethodGet, fmt.Sprintf("/issues/%d/comments", n), nil, &comments) },
			func() error { viewer = g.viewer(ctx); return nil },
		)
		if err != nil {
			return nil, err
		}
		d := &protocol.ForgeDetail{Item: issue.proto(protocol.ForgeIssue), Body: issue.Body, Viewer: viewer}
		d.Comments = gComments(comments)
		return d, nil
	case protocol.ForgeRelease:
		var rel, latest release
		if err := all(
			func() error { return g.api(ctx, http.MethodGet, fmt.Sprintf("/releases/%d", n), nil, &rel) },
			func() error {
				_ = g.api(ctx, http.MethodGet, "/releases/latest", nil, &latest)
				return nil
			},
		); err != nil {
			return nil, err
		}
		return rel.detail(latest.ID != 0 && latest.ID == rel.ID), nil
	}
	if n == 0 {
		items, err := g.list(ctx, &protocol.ForgeList{Root: r.GetRoot(), Kind: protocol.ForgePR, Current: true})
		if err != nil {
			return nil, err
		}
		if len(items.GetItems()) == 0 {
			return &protocol.ForgeDetail{None: true}, nil
		}
		n = items.GetItems()[0].GetNumber()
	}
	var pr gPR
	var comments []gComment
	var reviews []gReview
	var viewer string
	var files []struct {
		Name      string `json:"filename"`
		From      string `json:"previous_filename"`
		Status    string `json:"status"`
		Additions int64  `json:"additions"`
		Deletions int64  `json:"deletions"`
	}
	err := all(
		func() error { return g.api(ctx, http.MethodGet, fmt.Sprintf("/pulls/%d", n), nil, &pr) },
		func() error { return g.api(ctx, http.MethodGet, fmt.Sprintf("/issues/%d/comments", n), nil, &comments) },
		func() error { return g.api(ctx, http.MethodGet, fmt.Sprintf("/pulls/%d/reviews", n), nil, &reviews) },
		func() error { viewer = g.viewer(ctx); return nil },
		func() error {
			if r.GetNoFiles() {
				return nil
			}
			return g.api(ctx, http.MethodGet, fmt.Sprintf("/pulls/%d/files?limit=300", n), nil, &files)
		},
	)
	if err != nil {
		return nil, err
	}
	d := &protocol.ForgeDetail{Item: g.prItem(pr), Body: pr.Body, Viewer: viewer}
	d.Comments = gComments(comments)
	// The reviews, and their comments on lines, and the checks of the
	// head, read side by side.
	lines := make([][]*protocol.ForgeComment, len(reviews))
	var reads []func() error
	for i, rv := range reviews {
		if rv.State == "PENDING" || rv.State == "REQUEST_REVIEW" {
			continue // not given yet, or only asked for
		}
		if rv.Body != "" || rv.State != "COMMENT" {
			d.Comments = append(d.Comments, &protocol.ForgeComment{Author: rv.User.Login, Body: rv.Body, Time: protocol.Time(rv.Submitted), Review: reviewState(rv.State)})
		}
		if rv.Comments > 0 {
			reads = append(reads, func() error {
				var cs []struct {
					gComment
					Path     string `json:"path"`
					Position int64  `json:"position"`
				}
				if err := g.api(ctx, http.MethodGet, fmt.Sprintf("/pulls/%d/reviews/%d/comments", n, rv.ID), nil, &cs); err != nil {
					return nil // the review shows without them
				}
				for _, c := range cs {
					lines[i] = append(lines[i], &protocol.ForgeComment{Author: c.User.Login, Body: c.Body, Time: protocol.Time(c.Created), Path: c.Path, Line: c.Position})
				}
				return nil
			})
		}
	}
	var status struct {
		Statuses []struct {
			Context   string `json:"context"`
			Status    string `json:"status"`
			TargetURL string `json:"target_url"`
		} `json:"statuses"`
	}
	if pr.Head.SHA != "" {
		reads = append(reads, func() error {
			_ = g.api(ctx, http.MethodGet, "/commits/"+url.PathEscape(pr.Head.SHA)+"/status", nil, &status)
			return nil
		})
	}
	_ = all(reads...)
	for _, l := range lines {
		d.Comments = append(d.Comments, l...)
	}
	slices.SortStableFunc(d.Comments, func(a, b *protocol.ForgeComment) int {
		return protocol.TimeOf(a.GetTime()).Compare(protocol.TimeOf(b.GetTime()))
	})
	var checks []check
	for _, s := range status.Statuses {
		c := check{Context: s.Context, TargetURL: s.TargetURL, State: strings.ToUpper(s.Status)}
		if c.State == "WARNING" {
			c.State = "SUCCESS" // a warning passes
		}
		checks = append(checks, c)
		d.Checks = append(d.Checks, c.proto())
	}
	d.Item.Checks = rollup(checks)
	for _, f := range files {
		d.Files = append(d.Files, &protocol.GitFile{Path: f.Name, From: f.From, Status: changeStatus(f.Status), Added: f.Additions, Removed: f.Deletions})
	}
	return d, nil
}

// reviewState is a review's state as GitHub names it.
func reviewState(s string) string {
	switch s {
	case "REQUEST_CHANGES":
		return "CHANGES_REQUESTED"
	case "COMMENT":
		return "COMMENTED"
	}
	return s
}

func gComments(cs []gComment) []*protocol.ForgeComment {
	var out []*protocol.ForgeComment
	for _, c := range cs {
		out = append(out, &protocol.ForgeComment{Author: c.User.Login, Body: c.Body, Time: protocol.Time(c.Created)})
	}
	return out
}

// all runs fns side by side, and returns the first error of theirs.
func all(fns ...func() error) error {
	errs := make([]error, len(fns))
	var wg sync.WaitGroup
	for i, fn := range fns {
		wg.Go(func() { errs[i] = fn() })
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (g *gitea) run(ctx context.Context, r *protocol.ForgeRun) (string, error) {
	n := r.GetNumber()
	switch r.GetOp() {
	case protocol.ForgeOpComment:
		var c struct {
			HTMLURL string `json:"html_url"`
		}
		err := g.api(ctx, http.MethodPost, fmt.Sprintf("/issues/%d/comments", n), map[string]string{"body": r.GetBody()}, &c)
		return c.HTMLURL, err
	case protocol.ForgeOpReview:
		event := map[string]string{"approve": "APPROVED", "request_changes": "REQUEST_CHANGES", "comment": "COMMENT"}[r.GetReview()]
		var rv struct {
			HTMLURL string `json:"html_url"`
		}
		err := g.api(ctx, http.MethodPost, fmt.Sprintf("/pulls/%d/reviews", n), map[string]string{"event": event, "body": r.GetBody()}, &rv)
		return rv.HTMLURL, err
	case protocol.ForgeOpCheckout:
		return g.checkout(ctx, r.GetRoot(), n)
	case protocol.ForgeOpFetchPR:
		pr, err := g.fetchHead(ctx, r.GetRoot(), n)
		return pr.Head.SHA, err
	case protocol.ForgeOpBase:
		return "", g.api(ctx, http.MethodPatch, fmt.Sprintf("/pulls/%d", n), map[string]string{"base": r.GetBase()}, nil)
	case protocol.ForgeOpMerge:
		body := map[string]string{"Do": r.GetMethod()}
		if h := r.GetHeads(); len(h) == 1 {
			body["head_commit_id"] = h[0] // refused if the head has moved since
		}
		tok, err := token(ctx, g.host)
		if err != nil {
			return "", err
		}
		_, status, err := callStatus(ctx, http.MethodPost, g.apiURL(fmt.Sprintf("/pulls/%d/merge", n)), tok, body)
		if err == nil && status == http.StatusCreated {
			// Put on the merge queue, not merged yet.
			return mergeQueued, nil
		}
		return "", err
	case protocol.ForgeOpDiff:
		return g.diff(ctx, r.GetRoot(), n)
	case protocol.ForgeOpCreateRelease:
		body := map[string]any{
			"tag_name":   r.GetTag(),
			"draft":      r.GetDraft(),
			"prerelease": r.GetPrerelease(),
		}
		if target := r.GetBase(); target != "" {
			body["target_commitish"] = target
		}
		if name := r.GetTitle(); name != "" {
			body["name"] = name
		}
		if notes := r.GetBody(); notes != "" {
			body["body"] = notes
		}
		var rel release
		err := g.api(ctx, http.MethodPost, "/releases", body, &rel)
		return cmp.Or(rel.HTMLURL, rel.TagName), err
	case protocol.ForgeOpDeleteRelease:
		return "", g.api(ctx, http.MethodDelete, fmt.Sprintf("/releases/%d", n), nil, nil)
	case protocol.ForgeOpCreateIssue:
		return g.createIssue(ctx, r)
	case protocol.ForgeOpPRDraft:
		return "", g.setPRDraft(ctx, n, r.GetDraft())
	case protocol.ForgeOpPREdit:
		return "", g.editPR(ctx, n, r)
	}
	return "", fmt.Errorf("%s's API cannot do %s", g.flavor, r.GetOp())
}

func (g *gitea) resolveLabelIDs(ctx context.Context, names []string) ([]int64, error) {
	clean := cleanForgeNames(names)
	if len(clean) == 0 {
		return []int64{}, nil
	}
	type gLabel struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	exact := map[string]int64{}
	lower := map[string]int64{}
	for page := 1; page <= 5; page++ {
		var batch []gLabel
		path := fmt.Sprintf("/labels?limit=100&page=%d", page)
		hdr, err := g.apiWithHeaders(ctx, http.MethodGet, path, nil, &batch)
		if err != nil {
			return nil, err
		}
		for _, l := range batch {
			exact[l.Name] = l.ID
			low := strings.ToLower(l.Name)
			if _, ok := lower[low]; !ok {
				lower[low] = l.ID
			}
		}
		if len(batch) < 100 {
			break
		}
		if hasLink, hasNext := linkHeaderHasNext(hdr.Values("Link")); hasLink && !hasNext {
			break
		}
	}
	ids := make([]int64, 0, len(clean))
	for _, name := range clean {
		if id, ok := exact[name]; ok {
			ids = append(ids, id)
		} else if id, ok := lower[strings.ToLower(name)]; ok {
			ids = append(ids, id)
		} else {
			return nil, fmt.Errorf("unknown label %q", name)
		}
	}
	return ids, nil
}

func (g *gitea) createIssue(ctx context.Context, r *protocol.ForgeRun) (string, error) {
	payload := map[string]any{
		"title": strings.TrimSpace(r.GetTitle()),
	}
	if b := r.GetBody(); b != "" {
		payload["body"] = b
	}
	if labels := cleanForgeNames(r.GetLabels()); len(labels) > 0 {
		ids, err := g.resolveLabelIDs(ctx, labels)
		if err != nil {
			return "", err
		}
		payload["labels"] = ids
	}
	if assignees := cleanForgeNames(r.GetAssignees()); len(assignees) > 0 {
		payload["assignees"] = assignees
	}
	var created struct {
		Number  int64  `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	if err := g.api(ctx, http.MethodPost, "/issues", payload, &created); err != nil {
		return "", err
	}
	return cmp.Or(created.HTMLURL, fmt.Sprintf("#%d", created.Number)), nil
}

// giteaWIPPrefixes are the standard Gitea/Forgejo title prefixes indicating a draft PR.
var giteaWIPPrefixes = []string{"wip:", "[wip]", "draft:", "[draft]"}

func stripGiteaWIPPrefix(title string) (string, bool) {
	trimmed := strings.TrimSpace(title)
	lower := strings.ToLower(trimmed)
	for _, pfx := range giteaWIPPrefixes {
		if strings.HasPrefix(lower, pfx) {
			return strings.TrimSpace(trimmed[len(pfx):]), true
		}
	}
	return trimmed, false
}

func (g *gitea) setPRDraft(ctx context.Context, n int64, draft bool) error {
	var pr gPR
	if err := g.api(ctx, http.MethodGet, fmt.Sprintf("/pulls/%d", n), nil, &pr); err != nil {
		return err
	}
	if pr.Draft == draft {
		return nil
	}
	var nextTitle string
	if draft {
		if _, hasPrefix := stripGiteaWIPPrefix(pr.Title); hasPrefix {
			return nil
		}
		nextTitle = "WIP: " + strings.TrimSpace(pr.Title)
	} else {
		stripped, ok := stripGiteaWIPPrefix(pr.Title)
		if !ok || stripped == "" {
			return fmt.Errorf("pull request #%d title does not have a WIP/Draft prefix to clear", n)
		}
		nextTitle = stripped
	}
	return g.api(ctx, http.MethodPatch, fmt.Sprintf("/pulls/%d", n), map[string]string{"title": nextTitle}, nil)
}

func (g *gitea) editPR(ctx context.Context, n int64, r *protocol.ForgeRun) error {
	payload := map[string]string{}
	if title := strings.TrimSpace(r.GetTitle()); title != "" {
		// A draft is a title's prefix here: renaming one keeps it a draft.
		if _, wip := stripGiteaWIPPrefix(title); !wip {
			var pr gPR
			if err := g.api(ctx, http.MethodGet, fmt.Sprintf("/pulls/%d", n), nil, &pr); err != nil {
				return err
			}
			if _, was := stripGiteaWIPPrefix(pr.Title); was {
				title = "WIP: " + title
			}
		}
		payload["title"] = title
	}
	if editsBody(r) {
		payload["body"] = r.GetBody()
	}
	if len(payload) > 0 {
		if err := g.api(ctx, http.MethodPatch, fmt.Sprintf("/pulls/%d", n), payload, nil); err != nil {
			return err
		}
	}
	if r.GetUpdateLabels() || len(r.GetLabels()) > 0 {
		ids, err := g.resolveLabelIDs(ctx, r.GetLabels())
		if err != nil {
			return err
		}
		if err := g.api(ctx, http.MethodPut, fmt.Sprintf("/issues/%d/labels", n), map[string]any{"labels": ids}, nil); err != nil {
			return err
		}
	}
	return nil
}

func (g *gitea) openPR(ctx context.Context, root, branch, base, title, body string, draft bool) (string, error) {
	if base == "" {
		var repo struct {
			Default string `json:"default_branch"`
		}
		if err := g.api(ctx, http.MethodGet, "", nil, &repo); err != nil {
			return "", err
		}
		base = repo.Default
	}
	if strings.TrimSpace(title) == "" {
		title, body = fill(ctx, root, branch, "origin/"+base)
	}
	if draft {
		title = "WIP: " + title
	}
	if pushed, err := push(ctx, root); err != nil {
		return pushed, err
	}
	var pr gPR
	err := g.api(ctx, http.MethodPost, "/pulls", map[string]string{"head": branch, "base": base, "title": title, "body": body}, &pr)
	return pr.HTMLURL, err
}

// pullsPath is the path a list of pull requests is read at: the most
// recently active first, or of order created the newest opened first, as
// the API lists them unsorted.
func pullsPath(order, state, limit string) string {
	sort := "sort=recentupdate&"
	if order == protocol.ForgeOrderCreated {
		sort = ""
	}
	return "/pulls?" + sort + "state=" + state + "&limit=" + limit
}

// prItem is pull request p as a list shows it, a fork's said to be.
func (g *gitea) prItem(p gPR) *protocol.ForgeItem {
	it := p.proto(protocol.ForgePR)
	it.Fork = !g.own(p)
	return it
}

// own reports whether a pull request is from a branch of this repository,
// not a fork's.
func (g *gitea) own(p gPR) bool {
	return strings.EqualFold(p.Head.Repo.FullName, g.owner+"/"+g.repo)
}

func (g *gitea) urlRepo(rawURL string) string {
	host, path := gitops.RepoPath(rawURL)
	if httpHost := gitops.HTTPSHost(rawURL); httpHost != "" {
		host = httpHost
	}
	if !strings.EqualFold(host, g.host) {
		return ""
	}
	if _, _, ok := ownerRepo(path); ok {
		return path
	}
	return ""
}

func (g *gitea) urlOwner(rawURL string) string {
	return repoOwner(g.urlRepo(rawURL))
}

func (g *gitea) remoteRepo(root, remote string, push bool) string {
	return g.urlRepo(remoteConfigURL(root, remote, push))
}

func (g *gitea) remoteOwner(root, remote string, push bool) string {
	return repoOwner(g.remoteRepo(root, remote, push))
}

const (
	giteaBranchPRPageSize = 50
	giteaMaxBranchPRPages = 4
)

func linkHeaderHasNext(values []string) (present, hasNext bool) {
	for _, raw := range values {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		present = true
		for part := range strings.SplitSeq(raw, ",") {
			_, params, ok := strings.Cut(part, ">")
			if !ok {
				continue
			}
			for param := range strings.SplitSeq(params, ";") {
				k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
				if !ok || !strings.EqualFold(strings.TrimSpace(k), "rel") {
					continue
				}
				v = strings.Trim(strings.TrimSpace(v), `"`)
				for tok := range strings.FieldsSeq(v) {
					if strings.EqualFold(tok, "next") {
						return true, true
					}
				}
			}
		}
	}
	return present, false
}

func (g *gitea) fetchBranchPRs(ctx context.Context, order string) ([]gPR, error) {
	var all []gPR
	base := pullsPath(order, "all", strconv.Itoa(giteaBranchPRPageSize))
	for page := 1; page <= giteaMaxBranchPRPages; page++ {
		var batch []gPR
		p := base
		if page > 1 {
			p += "&page=" + strconv.Itoa(page)
		}
		hdr, err := g.apiWithHeaders(ctx, http.MethodGet, p, nil, &batch)
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		all = append(all, batch...)
		if hasLink, hasNext := linkHeaderHasNext(hdr.Values("Link")); hasLink && !hasNext {
			break
		}
	}
	return all, nil
}

func (g *gitea) pullRefSiblings(primary gPR, prs []gPR) []gPR {
	if primary.Head.Ref == "" {
		return nil
	}
	headOwner := func(p gPR) string {
		if o, _, ok := ownerRepo(p.Head.Repo.FullName); ok {
			return o
		}
		return ""
	}
	ownP := g.own(primary)
	ownerP := headOwner(primary)
	var linked []gPR
	for _, cand := range prs {
		if cand.Head.Ref != primary.Head.Ref || g.own(cand) != ownP {
			continue
		}
		if !ownP && (ownerP == "" || !strings.EqualFold(headOwner(cand), ownerP)) {
			continue
		}
		linked = append(linked, cand)
	}
	return linked
}

// matchBranchPRs is the pull request of branch among prs: the one of its
// pull ref, else, of each head branch the branch may be pushed as, an open
// one before others, of the remote configured for it, tracked, this
// repository's, or a configured fork's. With all, it is also every one
// linked to the branch the same way, never a stranger's.
func (g *gitea) matchBranchPRs(root, branch string, prs []gPR, all bool) (gPR, []gPR, bool) {
	headOwner := func(p gPR) string {
		if o, _, ok := ownerRepo(p.Head.Repo.FullName); ok {
			return o
		}
		return ""
	}
	if root == "" {
		var (
			picked gPR
			found  bool
			linked []gPR
		)
		for _, p := range prs {
			if p.Head.Ref == branch && g.own(p) {
				if !found {
					picked, found = p, true
				}
				linked = append(linked, p)
			}
		}
		return picked, linked, found
	}
	if n, ok := pullRef(gitops.Config(root, "branch", branch, "merge")); ok {
		for _, p := range prs {
			if p.Number != n {
				continue
			}
			var linked []gPR
			if all {
				linked = g.pullRefSiblings(p, prs)
			}
			return p, linked, true
		}
	}
	lookups := branchHeadLookups(root, branch, g.owner, g.remoteRepo)

	var forkOwners []string
	for _, u := range gitops.RemoteURLs(root) {
		if o := g.urlOwner(u.URL); o != "" && !strings.EqualFold(o, g.owner) && !hasOwner(forkOwners, o) {
			forkOwners = append(forkOwners, o)
		}
	}

	tracked := trackedLookup(root, g.owner, g.remoteOwner, gitops.RemoteTrackingRemotes)

	// linkedTo says p is of the branch as pick would take it, were it the
	// only one.
	linkedTo := func(p gPR, head, explicitOwner string) bool {
		switch {
		case explicitOwner != "" && !strings.EqualFold(explicitOwner, g.owner):
			return !g.own(p) && strings.EqualFold(headOwner(p), explicitOwner)
		case explicitOwner != "" || g.own(p):
			return g.own(p)
		}
		forks, _ := tracked(head)
		return hasOwner(forks, headOwner(p)) || hasOwner(forkOwners, headOwner(p))
	}

	pick := func(pool []gPR, head, explicitOwner string) (gPR, bool) {
		if len(pool) == 0 {
			return gPR{}, false
		}
		if explicitOwner != "" {
			if !strings.EqualFold(explicitOwner, g.owner) {
				for _, p := range pool {
					if !g.own(p) && strings.EqualFold(headOwner(p), explicitOwner) {
						return p, true
					}
				}
				return gPR{}, false
			}
			for _, p := range pool {
				if g.own(p) {
					return p, true
				}
			}
			return gPR{}, false
		}
		trackedForkOwners, trackedSameRepo := tracked(head)
		if len(trackedForkOwners) > 0 {
			for _, p := range pool {
				if !g.own(p) && hasOwner(trackedForkOwners, headOwner(p)) {
					return p, true
				}
			}
		}
		if trackedSameRepo {
			for _, p := range pool {
				if g.own(p) {
					return p, true
				}
			}
		}
		for _, p := range pool {
			if g.own(p) {
				return p, true
			}
		}
		if len(forkOwners) > 0 {
			for _, p := range pool {
				if !g.own(p) && hasOwner(forkOwners, headOwner(p)) {
					return p, true
				}
			}
		}
		return gPR{}, false
	}

	for _, cand := range lookups {
		var openPRs, otherPRs []gPR
		for _, p := range prs {
			if p.Head.Ref != cand.head {
				continue
			}
			if strings.EqualFold(p.State, "open") && !p.Merged {
				openPRs = append(openPRs, p)
			} else {
				otherPRs = append(otherPRs, p)
			}
		}
		matched, ok := pick(openPRs, cand.head, cand.explicitOwner)
		if !ok {
			matched, ok = pick(otherPRs, cand.head, cand.explicitOwner)
		}
		if !ok {
			continue
		}
		var linked []gPR
		if all {
			for _, p := range slices.Concat(openPRs, otherPRs) {
				if linkedTo(p, cand.head, cand.explicitOwner) {
					linked = append(linked, p)
				}
			}
		}
		return matched, linked, true
	}
	return gPR{}, nil, false
}

// fetchHead fetches pull request n's head from the remote, and returns
// its commit and its branch.
func (g *gitea) fetchHead(ctx context.Context, root string, n int64) (gPR, error) {
	var pr gPR
	if err := g.api(ctx, http.MethodGet, fmt.Sprintf("/pulls/%d", n), nil, &pr); err != nil {
		return pr, err
	}
	if _, err := gitops.Git(ctx, root, "cat-file", "-e", pr.Head.SHA+"^{commit}"); err == nil {
		return pr, nil
	}
	_, err := gitops.Git(ctx, root, "fetch", "--no-tags", g.url, fmt.Sprintf("refs/pull/%d/head", n))
	return pr, err
}

// checkout checks out a pull request's head on its own branch: the
// pull request's, when it is from this repository and no branch of the
// name is here, else pr-n; one already here is brought up to it.
func (g *gitea) checkout(ctx context.Context, root string, n int64) (string, error) {
	pr, err := g.fetchHead(ctx, root, n)
	if err != nil {
		return "", err
	}
	branch := fmt.Sprintf("pr-%d", n)
	if g.own(pr) && pr.Head.Ref != "" {
		branch = pr.Head.Ref
	}
	return checkoutAt(ctx, root, branch, pr.Head.SHA)
}

func (g *gitea) diff(ctx context.Context, _ string, n int64) (string, error) {
	tok, err := token(ctx, g.host)
	if err != nil {
		return "", err
	}
	out, err := call(ctx, http.MethodGet, g.apiURL(fmt.Sprintf("/pulls/%d.diff", n)), tok, nil)
	return string(out), err
}

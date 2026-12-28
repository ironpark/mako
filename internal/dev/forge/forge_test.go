package forge

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A pull request's diff is read a file at a time, each line numbered on
// its sides.
func TestParseDiff(t *testing.T) {
	t.Parallel()
	files := ParseDiff(`diff --git a/a.go b/a.go
index 1..2 100644
--- a/a.go
+++ b/a.go
@@ -2,3 +2,4 @@ func f() {
 one
-two
+deux
+trois
 three
\ No newline at end of file
diff --git a/old name.txt b/new name.txt
similarity index 90%
rename from old name.txt
rename to new name.txt
diff --git a/img.png b/img.png
new file mode 100644
Binary files /dev/null and b/img.png differ
diff --git a/gone.go b/gone.go
deleted file mode 100644
--- a/gone.go
+++ /dev/null
@@ -1 +0,0 @@
-package gone
`)
	a := files["a.go"]
	if a == nil || len(a.Lines) != 6 {
		t.Fatalf("a.go %v", a)
	}
	if l := a.Lines[2]; l.Op != "-" || l.Text != "two" || l.Old != 3 || l.New != 0 {
		t.Errorf("removed %v", l)
	}
	if l := a.Lines[4]; l.Op != "+" || l.Text != "trois" || l.New != 4 {
		t.Errorf("added %v", l)
	}
	if l := a.Lines[5]; l.Op != " " || l.Old != 4 || l.New != 5 {
		t.Errorf("context %v", l)
	}
	if files["new name.txt"] == nil || !files["img.png"].GetBinary() {
		t.Errorf("files %v", files)
	}
	if g := files["gone.go"]; g == nil || len(g.Lines) != 2 || g.Lines[1].Old != 1 {
		t.Errorf("gone.go %v", g)
	}
}

// A pull request's checks sum up as their worst.
func TestRollup(t *testing.T) {
	t.Parallel()
	ok := check{Status: "COMPLETED", Conclusion: "SUCCESS"}
	for _, c := range []struct {
		checks []check
		want   string
	}{
		{nil, ""},
		{[]check{ok}, "success"},
		{[]check{ok, {Status: "IN_PROGRESS"}}, "pending"},
		{[]check{ok, {State: "PENDING"}}, "pending"},
		{[]check{{Status: "IN_PROGRESS"}, {Status: "COMPLETED", Conclusion: "FAILURE"}}, "failure"},
		{[]check{{State: "ERROR"}}, "failure"},
		{[]check{{State: "SUCCESS"}}, "success"},
	} {
		if got := rollup(c.checks); got != c.want {
			t.Errorf("rollup %v = %q, want %q", c.checks, got, c.want)
		}
	}
	if p := (check{Context: "ci/x", State: "FAILURE", TargetURL: "u"}).proto(); p.GetName() != "ci/x" || p.GetStatus() != "completed" || p.GetConclusion() != "failure" || p.GetUrl() != "u" {
		t.Errorf("status %v", p)
	}
}

// A Forgejo or Gitea run's one status reads as GitHub's status and
// conclusion, and a pull request's state as GitHub's.
func TestGiteaReadsAsGitHub(t *testing.T) {
	t.Parallel()
	for status, want := range map[string][2]string{
		"running": {"in_progress", ""}, "waiting": {"queued", ""}, "success": {"completed", "success"}, "failure": {"completed", "failure"},
	} {
		it := gTask{ID: 3, Name: "ci", Status: status}.proto()
		if it.GetState() != want[0] || it.GetChecks() != want[1] || it.GetTitle() != "ci" {
			t.Errorf("%s: %v", status, it)
		}
	}
	merged := gPR{Number: 1, State: "closed", Merged: true, Draft: true}.proto("pr")
	if merged.GetState() != "MERGED" || !merged.GetDraft() {
		t.Errorf("pull request %v", merged)
	}
	if reviewState("REQUEST_CHANGES") != "CHANGES_REQUESTED" || reviewState("COMMENT") != "COMMENTED" {
		t.Error("review states")
	}
}

func TestCustomPortHTTPSForgejoDetectionAndAuth(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	const wantTok = "forgejo-pat-999"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			w.Write([]byte(`{"version":"1.22.0"}`))
		case "/api/forgejo/v1/version":
			w.Write([]byte(`{"version":"9.0.0"}`))
		case "/api/v1/repos/team/app/pulls":
			if got := r.Header.Get("Authorization"); got != "token "+wantTok {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`[{"number":7,"title":"Custom port PR","state":"open","user":{"login":"ada"}}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origClient := hostClient
	hostClient = srv.Client()
	t.Cleanup(func() {
		hostClient = origClient
		gitops.ClearHTTPSCredential(srv.URL)
	})

	root := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", srv.URL + "/team/app.git"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}

	if err := gitops.SetHTTPSCredential(srv.URL, gitops.HTTPSCredential{Password: wantTok}); err != nil {
		t.Fatal(err)
	}

	items, err := List(t.Context(), &protocol.ForgeList{Root: root, Kind: protocol.ForgePR})
	if err != nil {
		t.Fatalf("List on custom-port Forgejo failed: %v", err)
	}
	if items.GetForge() != "forgejo" {
		t.Fatalf("forge = %q, want forgejo", items.GetForge())
	}
	if len(items.GetItems()) != 1 || items.GetItems()[0].GetNumber() != 7 || items.GetItems()[0].GetTitle() != "Custom port PR" {
		t.Fatalf("unexpected PR items: %+v", items.GetItems())
	}
}

func TestGiteaViewPopulatesAndCachesViewer(t *testing.T) {
	const wantTok = "gitea-viewer-tok"
	var userCalls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/user":
			userCalls.Add(1)
			if r.Header.Get("Authorization") != "token "+wantTok {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`{"login":"ada","username":"ada"}`))
		case "/api/v1/repos/team/app/pulls/12":
			w.Write([]byte(`{"number":12,"title":"Fix bug","state":"open","user":{"login":"ada"},"head":{"ref":"fix/bug","sha":"abc123"},"base":{"ref":"main"}}`))
		case "/api/v1/repos/team/app/issues/12/comments":
			w.Write([]byte(`[]`))
		case "/api/v1/repos/team/app/pulls/12/reviews":
			w.Write([]byte(`[]`))
		case "/api/v1/repos/team/app/commits/abc123/status":
			w.Write([]byte(`{"statuses":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	origClient := hostClient
	hostClient = srv.Client()
	t.Cleanup(func() {
		hostClient = origClient
		gitops.ClearHTTPSCredential(srv.URL)
	})

	// 1. Without a token configured, Viewer stays empty and /api/v1/user is not called.
	tokens.mu.Lock()
	tokens.m[u.Host] = kept{value: "", until: tokens.m[u.Host].until.Add(0)}
	delete(tokens.m, u.Host)
	tokens.mu.Unlock()
	g := &gitea{flavor: "gitea", host: u.Host, owner: "team", repo: "app"}
	detNoTok, err := g.view(t.Context(), &protocol.ForgeView{Kind: protocol.ForgePR, Number: 12, NoFiles: true})
	if err != nil {
		t.Fatalf("gitea view without token failed: %v", err)
	}
	if detNoTok.GetViewer() != "" {
		t.Fatalf("Viewer without token = %q, want empty", detNoTok.GetViewer())
	}
	if n := userCalls.Load(); n != 0 {
		t.Fatalf("/api/v1/user called %d times without token, want 0", n)
	}

	// 2. With a token configured, Viewer is populated via /api/v1/user and cached across calls.
	if err := gitops.SetHTTPSCredential(srv.URL, gitops.HTTPSCredential{Password: wantTok}); err != nil {
		t.Fatal(err)
	}
	det1, err := g.view(t.Context(), &protocol.ForgeView{Kind: protocol.ForgePR, Number: 12, NoFiles: true})
	if err != nil {
		t.Fatalf("gitea view with token failed: %v", err)
	}
	if det1.GetViewer() != "ada" {
		t.Fatalf("Viewer = %q, want ada", det1.GetViewer())
	}
	det2, err := g.view(t.Context(), &protocol.ForgeView{Kind: protocol.ForgePR, Number: 12, NoFiles: true})
	if err != nil {
		t.Fatalf("second gitea view failed: %v", err)
	}
	if det2.GetViewer() != "ada" {
		t.Fatalf("cached Viewer = %q, want ada", det2.GetViewer())
	}
	if n := userCalls.Load(); n != 1 {
		t.Fatalf("/api/v1/user called %d times across two views, want 1 (cached)", n)
	}

	// Verify raw token is NEVER stored as a map key in giteaViewers.
	giteaViewers.mu.Lock()
	for k := range giteaViewers.m {
		if strings.Contains(k, wantTok) {
			giteaViewers.mu.Unlock()
			t.Fatalf("giteaViewers stored raw token in cache key %q", k)
		}
	}
	wantKey := viewerCacheKey(u.Host, wantTok)
	if _, ok := giteaViewers.m[wantKey]; !ok {
		giteaViewers.mu.Unlock()
		t.Fatalf("expected sha256 viewerCacheKey %q in giteaViewers", wantKey)
	}
	giteaViewers.mu.Unlock()
}

func TestKeptMapBoundedSingleflightAndNonBlocking(t *testing.T) {
	t.Parallel()
	km := newKeptMap(4)

	// 1. Concurrent lookups for the same key coalesce into a single invocation.
	var sameCalls atomic.Int32
	gate := make(chan struct{})
	started := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]string, 5)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], _ = km.get(t.Context(), "shared", time.Minute, func(context.Context) (string, time.Duration, error) {
				if sameCalls.Add(1) == 1 {
					close(started)
				}
				<-gate
				return "coalesced", time.Minute, nil
			})
		}(i)
	}
	<-started

	// 2. While "shared" is in flight, a lookup for a DIFFERENT key must NOT block.
	otherDone := make(chan string, 1)
	go func() {
		v, _ := km.get(t.Context(), "other", time.Minute, func(context.Context) (string, time.Duration, error) {
			return "fast", time.Minute, nil
		})
		otherDone <- v
	}()
	select {
	case v := <-otherDone:
		if v != "fast" {
			t.Fatalf("other key got %q, want fast", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("keptMap held global lock across network I/O, blocking unrelated key")
	}

	close(gate)
	wg.Wait()
	if n := sameCalls.Load(); n != 1 {
		t.Fatalf("same-key concurrent calls = %d, want 1", n)
	}
	for i, v := range results {
		if v != "coalesced" {
			t.Fatalf("results[%d] = %q, want coalesced", i, v)
		}
	}

	// 3. Capacity is bounded to maxSize and evicts oldest-expiring entries.
	for i := range 10 {
		k := fmt.Sprintf("k-%d", i)
		km.get(t.Context(), k, time.Minute, func(context.Context) (string, time.Duration, error) {
			return k, time.Duration(i+1) * time.Minute, nil
		})
	}
	km.mu.Lock()
	n := len(km.m)
	km.mu.Unlock()
	if n > 4 {
		t.Fatalf("keptMap size = %d, exceeds maxSize 4", n)
	}

	// 4. Zero-TTL failures are not retained in the map.
	km.get(t.Context(), "transient-fail", time.Minute, func(context.Context) (string, time.Duration, error) {
		return "", 0, nil
	})
	km.mu.Lock()
	_, exists := km.m["transient-fail"]
	km.mu.Unlock()
	if exists {
		t.Fatal("zero-TTL entry should not be retained in keptMap")
	}
}

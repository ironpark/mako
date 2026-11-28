package plugin

import (
	"testing"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
)

// A read is given again only while its repository is watched, the watch
// settled before the read and quiet since, no job ended since, and the
// read is recent.
func TestGitCacheFreshness(t *testing.T) {
	repo := gitCacheRepo{node: "local", path: "/r"}
	key := gitStatusKey{repo: repo}
	resp := &hostapi.GitServiceStatusResponse{Branch: "main"}
	settled := time.Now().Add(-time.Minute)

	var c gitCache
	c.putStatus(key, c.stamp(repo), resp)
	if got := c.getStatus(key, settled); got != resp {
		t.Fatalf("a watched, quiet repository's read = %v; want it given again", got)
	}
	if got := c.getStatus(key, time.Time{}); got != nil {
		t.Fatal("a read of an unwatched repository was given again")
	}
	if got := c.getStatus(key, time.Now()); got != nil {
		t.Fatal("a read made before its watch settled was given again")
	}
	if got := c.getStatus(gitStatusKey{repo: repo, base: "main"}, settled); got != nil {
		t.Fatal("a read against another base was given")
	}

	c.changed(gitCacheRepo{node: "local", path: "/other"})
	if c.getStatus(key, settled) != resp {
		t.Fatal("another repository's change dropped the read")
	}
	c.changed(repo)
	if c.getStatus(key, settled) != nil {
		t.Fatal("the read was given again after its watch saw a change")
	}

	c.putStatus(key, c.stamp(repo), resp)
	c.jobEnded()
	if c.getStatus(key, settled) != nil {
		t.Fatal("the read was given again after a job ended")
	}

	// A read begun before a change is not kept.
	s := c.stamp(repo)
	c.changed(repo)
	c.putStatus(key, s, resp)
	if c.getStatus(key, settled) != nil {
		t.Fatal("a read the watch saw a change during was kept")
	}

	// Nor given again once old.
	c.putStatus(key, gitCacheStamp{epoch: c.epoch, gen: c.gen[repo], at: time.Now().Add(-gitCacheMaxAge)}, resp)
	if c.getStatus(key, settled.Add(-time.Hour)) != nil {
		t.Fatal("a read older than gitCacheMaxAge was given again")
	}
}

// A history read that knows the fingerprint kept is answered unchanged;
// one that knows another, or none, is not.
func TestGitCacheUnchangedHistory(t *testing.T) {
	repo := gitCacheRepo{node: "local", path: "/r"}
	settled := time.Now().Add(-time.Minute)
	var c gitCache
	c.putHistory(repo, c.stamp(repo), "fp1", "main")
	if got := c.unchangedHistory(repo, "fp1", settled); got == nil || !got.GetUnchanged() || got.GetFingerprint() != "fp1" || got.GetCurrent() != "main" {
		t.Fatalf("unchanged history = %v", got)
	}
	for _, known := range []string{"", "fp0"} {
		if got := c.unchangedHistory(repo, known, settled); got != nil {
			t.Fatalf("known %q answered %v", known, got)
		}
	}
	c.changed(repo)
	if got := c.unchangedHistory(repo, "fp1", settled); got != nil {
		t.Fatal("history answered unchanged after its watch saw a change")
	}
}

package pathscope

import "testing"

func TestCovers(t *testing.T) {
	for _, c := range []struct {
		loc, dir, repo string
		want           bool
	}{
		{"/w/web", "/w/web/src", "", true},
		{"/w/web", "/w/webapp", "", false},
		{"/home/me", "/home/me/src/mako", "/home/me/src/mako", false}, // a repository of its own
		{"/w/server", "/tmp/server-fix", "/w/server", true},           // its worktree
		{"/w/mono/web", "/w/mono/web/x", "/w/mono", true},             // a monorepo's folder
		{`C:\w\web`, `C:\w\web\src`, "", true},
		{"", "/w", "", false},
	} {
		if got := Covers(c.loc, c.dir, c.repo); got != c.want {
			t.Errorf("Covers(%q, %q, %q) = %v", c.loc, c.dir, c.repo, got)
		}
	}
}

func TestWithinZeroAlloc(t *testing.T) {
	for _, c := range []struct {
		dir, root string
		want      bool
	}{
		{"/a/b", "/a", true},
		{"/a/b", "/a/", true},
		{"/a", "/", true},
		{"/ab", "/a", false},
		{`C:\a\b`, `C:\a`, true},
		{`C:\a\b`, `C:\a\`, true},
		{`C:\ab`, `C:\a`, false},
	} {
		if got := Within(c.dir, c.root); got != c.want {
			t.Errorf("Within(%q, %q) = %v, want %v", c.dir, c.root, got, c.want)
		}
	}
	allocs := testing.AllocsPerRun(100, func() {
		_ = Within("/Users/ironpark/Projects/mako/internal", "/Users/ironpark/Projects/mako")
		_ = Within(`C:\Users\me\mako\src`, `C:\Users\me\mako`)
	})
	if allocs != 0 {
		t.Fatalf("Within allocated %.1f times/call, want 0", allocs)
	}
}

func TestRemoteHelpers(t *testing.T) {
	if !HasDotDot("/a/../b") || !HasDotDot(`C:\a\..\b`) || HasDotDot("/a/..b/c") {
		t.Fatal("HasDotDot mismatch")
	}
	if got := CleanRemote(`/a//b/./`); got != "/a/b" {
		t.Fatalf("CleanRemote = %q, want /a/b", got)
	}
	if got := CleanRemote("/"); got != "/" {
		t.Fatalf("CleanRemote(/) = %q, want /", got)
	}
	if !SameRemote("/a/b/", `/a\b`) || SameRemote("/a/../b", "/b") {
		t.Fatal("SameRemote mismatch")
	}
	if !WithinRemote("/a/b/c", "/a/b/") || WithinRemote("/a/../b", "/a") || WithinRemote("/a/bc", "/a/b") {
		t.Fatal("WithinRemote mismatch")
	}
	if got := JoinRemote("/a/b/", "c.go"); got != "/a/b/c.go" {
		t.Fatalf("JoinRemote posix = %q", got)
	}
	if got := JoinRemote(`C:\a\b\`, "c.go"); got != `C:\a\b\c.go` {
		t.Fatalf("JoinRemote windows = %q", got)
	}
}

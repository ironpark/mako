package plugin

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// GitService.Run restacks the branches it is given, a stack bottom first,
// and refuses what is no stack of branches.
func TestGitRunRestack(t *testing.T) {
	t.Parallel()
	fg := newFakeGitHost()
	fg.allowed[GitTarget{Path: "/repo"}] = true
	ran := make(chan *protocol.GitRun, 1)
	var once sync.Once
	fg.runFn = func(_ context.Context, _ GitTarget, r *protocol.GitRun, _ bool) (string, error) {
		once.Do(func() { ran <- r })
		return "ok", nil
	}
	m := New(Config{DataDir: t.TempDir(), Git: fg})
	defer m.shutdown()
	p := newPlugin(m, "test-restack")
	ctx := grantJobGesture(t, p, hostapi.PermGitWrite)
	h := &host{p: p}
	target := &hostapi.GitTarget{Path: "/repo"}

	for _, bad := range [][]string{nil, {"a", "-x"}, {""}, slices.Repeat([]string{"a"}, maxStackBranches+1)} {
		if _, err := h.GitRun(ctx, &hostapi.GitServiceRunRequest{Target: target, Op: hostapi.GitOperation_GIT_OPERATION_RESTACK, Branch: "main", Branches: bad}); err == nil {
			t.Errorf("restacked %q", bad)
		}
	}
	if _, err := h.GitRun(ctx, &hostapi.GitServiceRunRequest{Target: target, Op: hostapi.GitOperation_GIT_OPERATION_RESTACK, Branch: "origin/main", Branches: []string{"a", "b"}, Force: true}); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-ran:
		if r.GetBranch() != "origin/main" || strings.Join(r.GetBranches(), ",") != "a,b" || !r.GetForce() {
			t.Fatalf("restack ran as %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the restack did not run")
	}
}

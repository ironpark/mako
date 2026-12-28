package metaprompt

import (
	"context"
	"strings"
	"testing"
)

type useAwareHost struct {
	*fakeHost
	children map[string]*MetaPrompt
}

func (u *useAwareHost) UseWithHost(ctx context.Context, name string, args map[string]any, host Host) (string, error) {
	nextCtx, err := WithUseFrame(ctx, name)
	if err != nil {
		return "", err
	}
	child, ok := u.children[name]
	if !ok {
		return "", context.Canceled
	}
	return child.FillWith(nextCtx, args, nil, host)
}

func TestDryRunHostNilBase(t *testing.T) {
	t.Parallel()
	src := "```js run\n" +
		"const agents = await mako.agents();\n" +
		"const st = await mako.git.status();\n" +
		"const diff = await mako.git.diff();\n" +
		"const log = await mako.git.log();\n" +
		"const f = await mako.fs.read('a.go');\n" +
		"const g = await mako.fs.glob('*.go');\n" +
		"const gr = await mako.fs.grep('TODO');\n" +
		"const info = await mako.session.info();\n" +
		"const rec = await mako.session.recent();\n" +
		"mako.status('working');\n" +
		"const sp = await mako.spawn('claude:dev', 'do it');\n" +
		"const ans = await mako.ask('question');\n" +
		"const pick = await mako.decide.choice('s', ['alpha', 'beta']);\n" +
		"const yes = await mako.decide.yes('ok?');\n" +
		"const score = await mako.decide.score('s', ['Low', 'High']);\n" +
		"const tr = await mako.tool('custom', { a: 1 });\n" +
		"const u = await mako.use('sub', { x: 1 });\n" +
		"```\n" +
		"{{agents.agents.length}}|{{st.clean}}|{{diff}}|{{log.length}}|{{f}}|{{g.length}}|{{gr.count}}|{{info.sessionId}}|{{rec.length}}|{{sp.sessionId}}|{{ans}}|{{pick}}|{{yes}}|{{score.label}}|{{tr.dryRun}}|{{u}}"

	m, err := Parse("dry-nil", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	dry := NewDryRunHost(nil)
	got, err := m.ExpandWith(t.Context(), "", nil, dry)
	if err != nil {
		t.Fatalf("ExpandWith: %v", err)
	}
	want := "0|true||0||0|0||0|dry-run-session|[dry-run ask]|alpha|true|Low|true|[dry-run use: sub]"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	trace := dry.Trace()
	if len(trace) != 17 {
		t.Fatalf("trace len = %d, want 17: %+v", len(trace), trace)
	}
	for i, tr := range trace {
		if !tr.Stubbed {
			t.Errorf("trace[%d] (%s) Stubbed=false, want true with nil base", i, tr.Method)
		}
	}
}

func TestDryRunHostDelegatesReadOnlyAndStubsSideEffects(t *testing.T) {
	t.Parallel()
	base := &fakeHost{
		gitStatus: GitStatus{Branch: "main", Clean: true},
		fsFiles:   map[string]string{"go.mod": "module example"},
		grepOut:   FSGrepResult{Matches: []FSGrepMatch{{Path: "go.mod", Line: 1, Text: "module example"}}, Files: []string{"go.mod"}, Count: 1, Cached: true},
	}
	dry := NewDryRunHost(base)

	src := "```js run\n" +
		"const st = await mako.git.status();\n" +
		"const mod = await mako.fs.read('go.mod');\n" +
		"const hits = await mako.fs.grep('module', { paths: ['go.mod'] });\n" +
		"const sp = await mako.spawn('claude', 'run');\n" +
		"const ans = await mako.ask('hi');\n" +
		"const toolRes = await mako.tool('danger', {});\n" +
		"const u = await mako.use('nested');\n" +
		"```\n" +
		"{{st.branch}}|{{mod}}|{{hits.count}}|{{sp.sessionId}}|{{ans}}|{{toolRes.dryRun}}|{{u}}"

	m, err := Parse("dry-base", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	got, err := m.ExpandWith(t.Context(), "", nil, dry)
	if err != nil {
		t.Fatalf("ExpandWith: %v", err)
	}
	if got != "main|module example|1|dry-run-session|[dry-run ask]|true|[dry-run use: nested]" {
		t.Fatalf("got %q", got)
	}
	if len(base.spawns) != 0 || len(base.asks) != 0 || len(base.tools) != 0 || len(base.useCalls) != 0 {
		t.Fatalf("side-effectful calls leaked to base host: spawns=%d asks=%d tools=%d uses=%d",
			len(base.spawns), len(base.asks), len(base.tools), len(base.useCalls))
	}
	trace := dry.Trace()
	if len(trace) != 7 {
		t.Fatalf("trace len = %d", len(trace))
	}
	if trace[0].Stubbed || trace[1].Stubbed || trace[2].Stubbed || trace[2].Method != "mako.fs.grep" {
		t.Fatalf("read-only calls should not be stubbed: %+v", trace[:3])
	}
	for _, tr := range trace[3:] {
		if !tr.Stubbed {
			t.Fatalf("side-effectful/non-aware call %s should be stubbed", tr.Method)
		}
	}
}

func TestDryRunHostPropagatesThroughUseHostAware(t *testing.T) {
	t.Parallel()
	child, err := Parse("child", []byte("---\nargs:\n  - name: item\n---\nChild:{{item}}:{{await mako.ask('child-q')}}"))
	if err != nil {
		t.Fatalf("Parse child: %v", err)
	}
	parent, err := Parse("parent", []byte("Parent:{@use child item=\"ok\"}"))
	if err != nil {
		t.Fatalf("Parse parent: %v", err)
	}
	base := &useAwareHost{
		fakeHost: &fakeHost{},
		children: map[string]*MetaPrompt{"child": child},
	}
	dry := NewDryRunHost(base)
	got, err := parent.ExpandWith(t.Context(), "", nil, dry)
	if err != nil {
		t.Fatalf("ExpandWith: %v", err)
	}
	if got != "Parent:Child:ok:[dry-run ask]" {
		t.Fatalf("got %q", got)
	}
	if len(base.asks) != 0 {
		t.Fatalf("child mako.ask leaked to base host: %+v", base.asks)
	}
	trace := dry.Trace()
	if len(trace) != 2 {
		t.Fatalf("trace = %+v, want 2 entries", trace)
	}
	if trace[0].Method != "mako.use" || trace[0].Stubbed || trace[0].Summary != "child" {
		t.Fatalf("trace[0] = %+v", trace[0])
	}
	if trace[1].Method != "mako.ask" || !trace[1].Stubbed || !strings.Contains(trace[1].Summary, "child-q") {
		t.Fatalf("trace[1] = %+v", trace[1])
	}
}

type blockingReadHost struct {
	*fakeHost
	firstEntered chan struct{}
	secondDone   chan struct{}
}

func (h *blockingReadHost) FSRead(ctx context.Context, path string, maxBytes int) (string, error) {
	if path == "first.txt" {
		close(h.firstEntered)
		select {
		case <-h.secondDone:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		return "one", nil
	}
	res, err := h.fakeHost.FSRead(ctx, path, maxBytes)
	if path == "second.txt" {
		close(h.secondDone)
	}
	return res, err
}

func (h *blockingReadHost) Status(ctx context.Context, message string) {
	if message == "barrier" {
		select {
		case <-h.firstEntered:
		case <-ctx.Done():
		}
	}
	h.fakeHost.Status(ctx, message)
}

func TestDryRunHostDeterministicInvocationOrder(t *testing.T) {
	t.Parallel()
	base := &blockingReadHost{
		fakeHost: &fakeHost{
			gitStatus:   GitStatus{Branch: "feat/order", Clean: true},
			sessionInfo: SessionContext{SessionID: "sess-99"},
			fsFiles:     map[string]string{"second.txt": "two"},
		},
		firstEntered: make(chan struct{}),
		secondDone:   make(chan struct{}),
	}
	dry := NewDryRunHost(base)

	src := "```js run\n" +
		"const p1 = mako.fs.read('first.txt');\n" +
		"mako.status('barrier');\n" +
		"const p2 = mako.fs.read('second.txt');\n" +
		"const [a, b] = await Promise.all([p1, p2]);\n" +
		"const st = await mako.git.status();\n" +
		"const si = await mako.session.info();\n" +
		"```\n{{a}}|{{b}}|{{st.branch}}|{{si.sessionId}}"

	m, err := Parse("dry-order", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	got, err := m.ExpandWith(t.Context(), "", nil, dry)
	if err != nil {
		t.Fatalf("ExpandWith: %v", err)
	}
	if got != "one|two|feat/order|sess-99" {
		t.Fatalf("got %q", got)
	}

	trace := dry.Trace()
	if len(trace) != 5 {
		t.Fatalf("trace len = %d, want 5: %+v", len(trace), trace)
	}
	firstIdx, secondIdx := -1, -1
	for i, tr := range trace {
		if tr.Method == "mako.fs.read" && tr.Summary == "first.txt" {
			firstIdx = i
		}
		if tr.Method == "mako.fs.read" && tr.Summary == "second.txt" {
			secondIdx = i
		}
	}
	if firstIdx < 0 || secondIdx < 0 || firstIdx >= secondIdx {
		t.Fatalf("expected first.txt before second.txt in invocation order, got firstIdx=%d secondIdx=%d trace=%+v", firstIdx, secondIdx, trace)
	}
	if trace[3].Method != "mako.git.status" || trace[3].Summary != "feat/order" {
		t.Fatalf("trace[3] = %+v, want branch summary", trace[3])
	}
	if trace[4].Method != "mako.session.info" || trace[4].Summary != "sess-99" {
		t.Fatalf("trace[4] = %+v, want sessionId summary", trace[4])
	}

	// Direct concurrent Go calls also preserve strict entry order even when call #2 completes first.
	directBase := &blockingReadHost{
		fakeHost:     &fakeHost{fsFiles: map[string]string{"second.txt": "two"}},
		firstEntered: make(chan struct{}),
		secondDone:   make(chan struct{}),
	}
	directDry := NewDryRunHost(directBase)
	errCh := make(chan error, 1)
	go func() {
		_, err := directDry.FSRead(t.Context(), "first.txt", 0)
		errCh <- err
	}()
	<-directBase.firstEntered
	if _, err := directDry.FSRead(t.Context(), "second.txt", 0); err != nil {
		t.Fatalf("second FSRead: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("first FSRead: %v", err)
	}
	directTrace := directDry.Trace()
	if len(directTrace) != 2 || directTrace[0].Summary != "first.txt" || directTrace[1].Summary != "second.txt" {
		t.Fatalf("direct trace = %+v, want [first.txt, second.txt]", directTrace)
	}
}

func TestDryRunHostUseCycleAndDepthEnforcement(t *testing.T) {
	t.Parallel()
	t.Run("indirect cycle a -> b -> a caught via DryRunHost", func(t *testing.T) {
		a, err := Parse("a", []byte("```js run\nmako.status('run-a');\n```\n{@use b}"))
		if err != nil {
			t.Fatal(err)
		}
		b, err := Parse("b", []byte("```js run\nmako.status('run-b');\n```\n{@use a}"))
		if err != nil {
			t.Fatal(err)
		}
		base := &useAwareHost{
			fakeHost: &fakeHost{},
			children: map[string]*MetaPrompt{"a": a, "b": b},
		}
		dry := NewDryRunHost(base)
		_, err = a.ExpandWith(t.Context(), "", nil, dry)
		if err == nil || !strings.Contains(err.Error(), "cycle detected: a -> b -> a") {
			t.Fatalf("expected cycle a -> b -> a error, got %v", err)
		}
		if len(base.statuses) != 2 || base.statuses[0] != "run-a" || base.statuses[1] != "run-b" {
			t.Fatalf("statuses = %v, want [run-a run-b]", base.statuses)
		}
	})

	t.Run("direct DryRunHost.Use enforces cycles and MaxUseDepth", func(t *testing.T) {
		dryNil := NewDryRunHost(nil)
		ctx, err := WithUseFrame(t.Context(), "alpha")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dryNil.Use(ctx, "alpha", nil); err == nil || !strings.Contains(err.Error(), "cycle detected: alpha -> alpha") {
			t.Fatalf("expected self-cycle error on direct DryRunHost.Use, got %v", err)
		}
		for _, n := range []string{"beta", "gamma", "delta"} {
			ctx, err = WithUseFrame(ctx, n)
			if err != nil {
				t.Fatal(err)
			}
		}
		if _, err := dryNil.Use(ctx, "epsilon", nil); err == nil || !strings.Contains(err.Error(), "depth limit") {
			t.Fatalf("expected depth limit error on direct DryRunHost.Use, got %v", err)
		}
	})
}

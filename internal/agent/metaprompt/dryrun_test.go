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
	src := "```js run\n" +
		"const agents = await mako.agents();\n" +
		"const st = await mako.git.status();\n" +
		"const diff = await mako.git.diff();\n" +
		"const log = await mako.git.log();\n" +
		"const f = await mako.fs.read('a.go');\n" +
		"const g = await mako.fs.glob('*.go');\n" +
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
		"{{agents.agents.length}}|{{st.clean}}|{{diff}}|{{log.length}}|{{f}}|{{g.length}}|{{info.sessionId}}|{{rec.length}}|{{sp.sessionId}}|{{ans}}|{{pick}}|{{yes}}|{{score.label}}|{{tr.dryRun}}|{{u}}"

	m, err := Parse("dry-nil", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	dry := NewDryRunHost(nil)
	got, err := m.ExpandWith(t.Context(), "", nil, dry)
	if err != nil {
		t.Fatalf("ExpandWith: %v", err)
	}
	want := "0|true||0||0||0|dry-run-session|[dry-run ask]|alpha|true|Low|true|[dry-run use: sub]"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	trace := dry.Trace()
	if len(trace) != 16 {
		t.Fatalf("trace len = %d, want 16: %+v", len(trace), trace)
	}
	for i, tr := range trace {
		if !tr.Stubbed {
			t.Errorf("trace[%d] (%s) Stubbed=false, want true with nil base", i, tr.Method)
		}
	}
}

func TestDryRunHostDelegatesReadOnlyAndStubsSideEffects(t *testing.T) {
	base := &fakeHost{
		gitStatus: GitStatus{Branch: "main", Clean: true},
		fsFiles:   map[string]string{"go.mod": "module example"},
	}
	dry := NewDryRunHost(base)

	src := "```js run\n" +
		"const st = await mako.git.status();\n" +
		"const mod = await mako.fs.read('go.mod');\n" +
		"const sp = await mako.spawn('claude', 'run');\n" +
		"const ans = await mako.ask('hi');\n" +
		"const toolRes = await mako.tool('danger', {});\n" +
		"const u = await mako.use('nested');\n" +
		"```\n" +
		"{{st.branch}}|{{mod}}|{{sp.sessionId}}|{{ans}}|{{toolRes.dryRun}}|{{u}}"

	m, err := Parse("dry-base", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	got, err := m.ExpandWith(t.Context(), "", nil, dry)
	if err != nil {
		t.Fatalf("ExpandWith: %v", err)
	}
	if got != "main|module example|dry-run-session|[dry-run ask]|true|[dry-run use: nested]" {
		t.Fatalf("got %q", got)
	}
	if len(base.spawns) != 0 || len(base.asks) != 0 || len(base.tools) != 0 || len(base.useCalls) != 0 {
		t.Fatalf("side-effectful calls leaked to base host: spawns=%d asks=%d tools=%d uses=%d",
			len(base.spawns), len(base.asks), len(base.tools), len(base.useCalls))
	}
	trace := dry.Trace()
	if len(trace) != 6 {
		t.Fatalf("trace len = %d", len(trace))
	}
	if trace[0].Stubbed || trace[1].Stubbed {
		t.Fatalf("read-only calls should not be stubbed: %+v", trace[:2])
	}
	for _, tr := range trace[2:] {
		if !tr.Stubbed {
			t.Fatalf("side-effectful/non-aware call %s should be stubbed", tr.Method)
		}
	}
}

func TestDryRunHostPropagatesThroughUseHostAware(t *testing.T) {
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

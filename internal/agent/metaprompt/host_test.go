package metaprompt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeHost struct {
	mu sync.Mutex

	catalog AgentCatalog
	spawns  []SpawnRequest
	asks    []AskRequest
	decides [][]byte

	gitStatus   GitStatus
	gitDiffReqs []GitDiffRequest
	gitDiffOut  string
	gitLogReqs  []GitLogRequest
	gitCommits  []GitCommit

	fsReads []fsReadCall
	fsGlobs []string
	fsGreps []FSGrepRequest
	fsFiles map[string]string
	globOut []string
	grepOut FSGrepResult
	grepFn  func(context.Context, FSGrepRequest) (FSGrepResult, error)

	sessionInfo   SessionContext
	sessionLimits []int
	sessionTurns  []SessionTurn

	useCalls []useCall
	statuses []string
	tools    []toolCall

	spawnFn    func(SpawnRequest) (SpawnResult, error)
	spawnCtxFn func(context.Context, SpawnRequest) (SpawnResult, error)
	askFn      func(AskRequest) (AskResult, error)
	askCtxFn   func(context.Context, AskRequest) (AskResult, error)
	decideFn   func([]byte) ([]byte, error)
	useFn      func(context.Context, string, map[string]any) (string, error)
	toolFn     func(context.Context, string, map[string]any) (any, error)
}

type fsReadCall struct {
	Path     string
	MaxBytes int
}

type useCall struct {
	Name string
	Args map[string]any
}

type toolCall struct {
	Name string
	Args map[string]any
}

func (f *fakeHost) Agents(_ context.Context, agentName string, _ bool) (AgentCatalog, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if agentName == "" {
		return f.catalog, nil
	}
	var filtered []AgentEntry
	for _, a := range f.catalog.Agents {
		if a.Name == agentName {
			filtered = append(filtered, a)
		}
	}
	return AgentCatalog{NodeID: f.catalog.NodeID, Agents: filtered}, nil
}

func (f *fakeHost) Spawn(ctx context.Context, req SpawnRequest) (SpawnResult, error) {
	f.mu.Lock()
	f.spawns = append(f.spawns, req)
	ctxFn := f.spawnCtxFn
	fn := f.spawnFn
	f.mu.Unlock()
	if ctxFn != nil {
		return ctxFn(ctx, req)
	}
	if fn != nil {
		return fn(req)
	}
	a, p := SplitTarget(req.Target, req.Agent, req.Profile)
	return SpawnResult{SessionID: "sess-1", Agent: a, Profile: p, Name: req.Name, Project: req.Project}, nil
}

func (f *fakeHost) Ask(ctx context.Context, req AskRequest) (AskResult, error) {
	f.mu.Lock()
	f.asks = append(f.asks, req)
	ctxFn := f.askCtxFn
	fn := f.askFn
	f.mu.Unlock()
	if ctxFn != nil {
		return ctxFn(ctx, req)
	}
	if fn != nil {
		return fn(req)
	}
	if req.Format == "json" {
		return AskResult{Format: "json", Output: `{"ok":true,"count":2}`}, nil
	}
	return AskResult{Format: "text", Output: "plain answer"}, nil
}

func (f *fakeHost) Decide(_ context.Context, rawJSON []byte) ([]byte, error) {
	f.mu.Lock()
	f.decides = append(f.decides, append([]byte(nil), rawJSON...))
	fn := f.decideFn
	f.mu.Unlock()
	if fn != nil {
		return fn(rawJSON)
	}
	var req map[string]any
	_ = json.Unmarshal(rawJSON, &req)
	switch req["type"] {
	case "noul":
		return []byte(`{"provider":"typesafe","model":"jev-latest","yes":true}`), nil
	case "score":
		return []byte(`{"provider":"typesafe","model":"jev-latest","score":0.8,"level":3,"label":"High"}`), nil
	default:
		return []byte(`{"provider":"typesafe","model":"jev-latest","choice":"codex"}`), nil
	}
}

func (f *fakeHost) GitStatus(_ context.Context) (GitStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gitStatus, nil
}

func (f *fakeHost) GitDiff(_ context.Context, req GitDiffRequest) (string, error) {
	f.mu.Lock()
	f.gitDiffReqs = append(f.gitDiffReqs, req)
	out := f.gitDiffOut
	f.mu.Unlock()
	return out, nil
}

func (f *fakeHost) GitLog(_ context.Context, req GitLogRequest) ([]GitCommit, error) {
	f.mu.Lock()
	f.gitLogReqs = append(f.gitLogReqs, req)
	out := slices.Clone(f.gitCommits)
	f.mu.Unlock()
	return out, nil
}

func (f *fakeHost) FSRead(_ context.Context, path string, maxBytes int) (string, error) {
	f.mu.Lock()
	f.fsReads = append(f.fsReads, fsReadCall{Path: path, MaxBytes: maxBytes})
	content, ok := f.fsFiles[path]
	f.mu.Unlock()
	if !ok {
		return "", fmt.Errorf("missing file %s", path)
	}
	return content, nil
}

func (f *fakeHost) FSGlob(_ context.Context, pattern string) ([]string, error) {
	f.mu.Lock()
	f.fsGlobs = append(f.fsGlobs, pattern)
	out := slices.Clone(f.globOut)
	f.mu.Unlock()
	return out, nil
}

func (f *fakeHost) FSGrep(ctx context.Context, req FSGrepRequest) (FSGrepResult, error) {
	f.mu.Lock()
	f.fsGreps = append(f.fsGreps, req)
	fn := f.grepFn
	out := f.grepOut
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return out, nil
}

func (f *fakeHost) SessionInfo(_ context.Context) (SessionContext, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessionInfo, nil
}

func (f *fakeHost) SessionRecent(_ context.Context, limit int) ([]SessionTurn, error) {
	f.mu.Lock()
	f.sessionLimits = append(f.sessionLimits, limit)
	out := slices.Clone(f.sessionTurns)
	f.mu.Unlock()
	return out, nil
}

func (f *fakeHost) Use(ctx context.Context, name string, args map[string]any) (string, error) {
	f.mu.Lock()
	f.useCalls = append(f.useCalls, useCall{Name: name, Args: args})
	fn := f.useFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, name, args)
	}
	return fmt.Sprintf("used:%s(%v)", name, args["topic"]), nil
}

func (f *fakeHost) Status(_ context.Context, message string) {
	f.mu.Lock()
	f.statuses = append(f.statuses, message)
	f.mu.Unlock()
}

func (f *fakeHost) Tool(ctx context.Context, name string, args map[string]any) (any, error) {
	f.mu.Lock()
	f.tools = append(f.tools, toolCall{Name: name, Args: args})
	fn := f.toolFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, name, args)
	}
	return map[string]any{"tool": name, "ok": true}, nil
}

func TestExpandedHostAPIAndAtUse(t *testing.T) {
	t.Parallel()
	src := `---
args:
  - name: task
    type: string
    required: true
---
` + "```js run\n" +
		"mako.status('sync-step');\n" +
		"await mako.status('async-step');\n" +
		"const catalog = await mako.agents('claude');\n" +
		"const st = await mako.git.status();\n" +
		"const diff = await mako.git.diff({ staged: true, base: 'main', paths: ['a.go'], maxBytes: 4096 });\n" +
		"const commits = await mako.git.log(500);\n" +
		"const content = await mako.fs.read('README.md', 1024);\n" +
		"const content2 = await mako.fs.read('README.md', { maxBytes: 99999999 });\n" +
		"const files = await mako.fs.glob('**/*.go');\n" +
		"const g1 = await mako.fs.grep('TODO');\n" +
		"const g2 = await mako.fs.grep('TODO', { types: ['go'], maxMatches: 99999, context: 99 });\n" +
		"const g3 = await mako.fs.grep({ pattern: 'FIXME', filesOnly: true });\n" +
		"const sess = await mako.session.info();\n" +
		"const recent = await mako.session.recent(999);\n" +
		"const recentDefault = await mako.session.recent();\n" +
		"const toolRes = await mako.tool('lint', { strict: true });\n" +
		"const usedJS = await mako.use('helper', { topic: task });\n" +
		"const promptRemoved = (mako.prompt === undefined);\n" +
		"const frozen = Object.isFrozen(mako) && Object.isFrozen(mako.git) && Object.isFrozen(mako.fs) && Object.isFrozen(mako.session) && Object.isFrozen(mako.decide);\n" +
		"```\n" +
		"AllowMP={{catalog.agents[0].allowMetaPrompt}}:{{catalog.agents[0].profiles[0].allowMetaPrompt}}\n" +
		"Git={{st.branch}}:{{st.files[0].path}}:{{diff}}:{{commits[0].shortHash}}\n" +
		"FS={{content}}:{{content2}}:{{files.join(',')}}:{{g1.count}}:{{g2.cached}}:{{g3.files.join(',')}}\n" +
		"Sess={{sess.sessionId}}:{{recent[0].role}}:{{recentDefault.length}}\n" +
		"Tool={{toolRes.tool}}:{{toolRes.ok}}\n" +
		"UseJS={{usedJS}}\n" +
		"UseTag={@use child topic=task}\n" +
		"Flags={{promptRemoved}}:{{frozen}}"

	m, err := Parse("expanded", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	host := &fakeHost{
		catalog: AgentCatalog{
			NodeID: "n1",
			Agents: []AgentEntry{
				{
					Name:            "claude",
					AllowMetaPrompt: true,
					Profiles:        []ProfileEntry{{Name: "reviewer", AllowMetaPrompt: true}},
				},
			},
		},
		gitStatus: GitStatus{
			Branch: "feat/v2",
			Head:   "abc1234",
			Clean:  false,
			Files:  []GitFileStatus{{Path: "a.go", Index: "M", Worktree: " "}},
		},
		gitDiffOut: "+added",
		gitCommits: []GitCommit{{Hash: "abcdef123456", ShortHash: "abcdef1", Subject: "init"}},
		fsFiles:    map[string]string{"README.md": "hello"},
		globOut:    []string{"a.go", "b.go"},
		grepOut: FSGrepResult{
			Matches: []FSGrepMatch{{Path: "a.go", Line: 3, Text: "// TODO"}},
			Files:   []string{"a.go"},
			Count:   1,
			Cached:  true,
		},
		sessionInfo: SessionContext{
			SessionID: "s-42",
			NodeID:    "n1",
			Agent:     "claude",
		},
		sessionTurns: []SessionTurn{{Role: "user", Text: "hi"}},
	}

	got, err := m.ExpandWith(t.Context(), `"ship"`, nil, host)
	if err != nil {
		t.Fatalf("ExpandWith: %v", err)
	}
	want := strings.Join([]string{
		"AllowMP=true:true",
		"Git=feat/v2:a.go:+added:abcdef1",
		"FS=hello:hello:a.go,b.go:1:true:a.go",
		"Sess=s-42:user:1",
		"Tool=lint:true",
		"UseJS=used:helper(ship)",
		"UseTag=used:child(ship)",
		"Flags=true:true",
	}, "\n")
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}

	// Verify clamping and call recording.
	if !slices.Equal(host.statuses, []string{"sync-step", "async-step"}) {
		t.Fatalf("statuses = %v", host.statuses)
	}
	if len(host.gitLogReqs) != 1 || host.gitLogReqs[0].Limit != MaxGitLogLimit {
		t.Fatalf("gitLogReqs = %+v, want limit clamped to %d", host.gitLogReqs, MaxGitLogLimit)
	}
	if len(host.fsReads) != 2 || host.fsReads[0].MaxBytes != 1024 || host.fsReads[1].MaxBytes != MaxFSReadBytes {
		t.Fatalf("fsReads = %+v", host.fsReads)
	}
	if len(host.fsGreps) != 3 ||
		host.fsGreps[0].Pattern != "TODO" || host.fsGreps[0].MaxMatches != DefaultFSGrepMaxMatches ||
		host.fsGreps[1].MaxMatches != MaxFSGrepMatches || host.fsGreps[1].Context != MaxFSGrepContext || !slices.Equal(host.fsGreps[1].Types, []string{"go"}) ||
		host.fsGreps[2].Pattern != "FIXME" || !host.fsGreps[2].FilesOnly {
		t.Fatalf("fsGreps = %+v", host.fsGreps)
	}
	if !slices.Equal(host.sessionLimits, []int{MaxSessionRecentLimit, DefaultSessionRecentLimit}) {
		t.Fatalf("sessionLimits = %v", host.sessionLimits)
	}
	if len(host.useCalls) != 2 || host.useCalls[0].Name != "helper" || host.useCalls[1].Name != "child" {
		t.Fatalf("useCalls = %+v", host.useCalls)
	}
}

func TestHostNilBehavior(t *testing.T) {
	t.Parallel()
	// mako.status is a safe no-op when host is nil.
	m, err := Parse("status-only", []byte("```js run\nmako.status('ok');\nawait mako.status('ok2');\n```\ndone"))
	if err != nil {
		t.Fatalf("Parse status-only: %v", err)
	}
	got, err := m.Expand(t.Context(), "", nil)
	if err != nil || got != "done" {
		t.Fatalf("Expand status-only = (%q, %v), want (done, nil)", got, err)
	}

	// Other mako.* calls fail clearly when host is nil.
	m2, err := Parse("liveonly", []byte(`{{await mako.ask("hi")}}`))
	if err != nil {
		t.Fatalf("Parse liveonly: %v", err)
	}
	if _, err := m2.Expand(t.Context(), "", nil); err == nil || !strings.Contains(err.Error(), "active Mako session") {
		t.Fatalf("expected clear error without host, got %v", err)
	}
}

func TestWithUseFrameDepthAndCycles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if UseDepth(ctx) != 0 || UseStack(ctx) != nil {
		t.Fatalf("initial stack=%v depth=%d", UseStack(ctx), UseDepth(ctx))
	}
	if _, err := WithUseFrame(ctx, "  "); err == nil {
		t.Fatal("expected error for empty name")
	}

	names := []string{"a", "b", "c", "d"}
	for i, n := range names {
		var err error
		ctx, err = WithUseFrame(ctx, n)
		if err != nil {
			t.Fatalf("frame %d (%s): %v", i, n, err)
		}
		if UseDepth(ctx) != i+1 {
			t.Fatalf("depth = %d, want %d", UseDepth(ctx), i+1)
		}
	}

	// Stack returned by UseStack must be a defensive copy.
	snap := UseStack(ctx)
	snap[0] = "mutated"
	if UseStack(ctx)[0] != "a" {
		t.Fatal("UseStack did not return a defensive copy")
	}

	// Exceeding MaxUseDepth (4) fails cleanly.
	if _, err := WithUseFrame(ctx, "e"); err == nil || !strings.Contains(err.Error(), "depth limit") {
		t.Fatalf("expected depth limit error, got %v", err)
	}

	// Cycle detection (a -> b -> a and self-cycle a -> a).
	c1, err := WithUseFrame(context.Background(), "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WithUseFrame(c1, "alpha"); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected self-cycle error, got %v", err)
	}
	c2, err := WithUseFrame(c1, "beta")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WithUseFrame(c2, "alpha"); err == nil || !strings.Contains(err.Error(), "alpha -> beta -> alpha") {
		t.Fatalf("expected cycle chain error, got %v", err)
	}
}

func TestHostWallTimeoutAndCancelCause(t *testing.T) {
	t.Parallel()
	m, err := Parse("wall", []byte(`{{await mako.ask("hang")}}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	_, comp, prog, err := m.prepare()
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	var sawDeadline bool
	host := &fakeHost{
		askCtxFn: func(ctx context.Context, _ AskRequest) (AskResult, error) {
			_, sawDeadline = ctx.Deadline()
			<-ctx.Done()
			return AskResult{}, ctx.Err()
		},
	}

	b := newBudget(context.Background(), 50*time.Millisecond, 90*time.Millisecond)
	defer b.release()
	_, err = evalMetaPromptJS(b, m, comp.Program, prog, nil, nil, nil, host)
	if !sawDeadline {
		t.Fatal("host.Ask ctx did not carry a deadline")
	}
	if !errors.Is(err, errScriptWall) {
		t.Fatalf("expected errScriptWall, got %v", err)
	}

	// Cause preservation on parent cancel / deadline exceeded.
	timedOut, cancelTimedOut := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelTimedOut()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, parent := range []context.Context{timedOut, cancelled} {
		cause := parent.Err()
		b2 := newBudget(parent, time.Minute, time.Minute)
		jsErr := errors.New(`Error: {{await mako.ask("hang")}}: ` + cause.Error())
		gotErr := scriptErrorWithBudget(b2, jsErr)
		b2.release()
		if !errors.Is(gotErr, cause) {
			t.Errorf("errors.Is(%v, %v) = false", gotErr, cause)
		}
	}
}

func TestSplitTargetAndSchemaJSON(t *testing.T) {
	t.Parallel()
	a, p := SplitTarget("claude:reviewer", "", "")
	if a != "claude" || p != "reviewer" {
		t.Fatalf("SplitTarget = (%q, %q)", a, p)
	}
	a, p = SplitTarget("", "codex:fast", "")
	if a != "codex" || p != "fast" {
		t.Fatalf("SplitTarget agent colon = (%q, %q)", a, p)
	}
	s, err := SchemaJSON(map[string]any{"type": "object"})
	if err != nil || s != `{"type":"object"}` {
		t.Fatalf("SchemaJSON = (%q, %v)", s, err)
	}
	s, err = SchemaJSON("  {\"type\":\"string\"}  ")
	if err != nil || s != `{"type":"string"}` {
		t.Fatalf("SchemaJSON string = (%q, %v)", s, err)
	}
}

func TestUseRootCycleAndDepthEnforcement(t *testing.T) {
	t.Parallel()
	t.Run("direct self-cycle a -> a rejected before second run", func(t *testing.T) {
		var aRuns int
		prompts := map[string]*MetaPrompt{}
		a, err := Parse("a", []byte("```js run\nmako.status('run-a');\nconst res = await mako.use('a');\n```\n{{res}}"))
		if err != nil {
			t.Fatal(err)
		}
		prompts["a"] = a

		var host *fakeHost
		host = &fakeHost{
			useFn: func(ctx context.Context, name string, args map[string]any) (string, error) {
				child := prompts[name]
				return child.FillWith(ctx, args, nil, host)
			},
		}
		origStatus := func() int {
			host.mu.Lock()
			defer host.mu.Unlock()
			return len(host.statuses)
		}

		_, err = a.ExpandWith(t.Context(), "", nil, host)
		if err == nil || !strings.Contains(err.Error(), "cycle detected: a -> a") {
			t.Fatalf("expected self-cycle a -> a error, got %v", err)
		}
		aRuns = origStatus()
		if aRuns != 1 {
			t.Fatalf("prompt a ran %d times, want 1", aRuns)
		}
		if len(host.useCalls) != 0 {
			t.Fatalf("host.Use should not be invoked on cycle, got %+v", host.useCalls)
		}
	})

	t.Run("indirect cycle a -> b -> a rejected before a runs twice", func(t *testing.T) {
		prompts := map[string]*MetaPrompt{}
		a, err := Parse("a", []byte("```js run\nmako.status('run-a');\n```\n{@use b}"))
		if err != nil {
			t.Fatal(err)
		}
		b, err := Parse("b", []byte("```js run\nmako.status('run-b');\n```\n{@use a}"))
		if err != nil {
			t.Fatal(err)
		}
		prompts["a"] = a
		prompts["b"] = b

		// Minimal host that does NOT call WithUseFrame itself: runtime enforces it centrally.
		var host *fakeHost
		host = &fakeHost{
			useFn: func(ctx context.Context, name string, args map[string]any) (string, error) {
				return prompts[name].FillWith(ctx, args, nil, host)
			},
		}

		_, err = a.ExpandWith(t.Context(), "", nil, host)
		if err == nil || !strings.Contains(err.Error(), "cycle detected: a -> b -> a") {
			t.Fatalf("expected cycle a -> b -> a error, got %v", err)
		}
		if !slices.Equal(host.statuses, []string{"run-a", "run-b"}) {
			t.Fatalf("statuses = %v, want [run-a run-b] (a must execute only once)", host.statuses)
		}
	})

	t.Run("depth limit enforces MaxUseDepth=4", func(t *testing.T) {
		prompts := map[string]*MetaPrompt{}
		var err error
		prompts["a"], err = Parse("a", []byte("a>{@use b}"))
		if err != nil {
			t.Fatal(err)
		}
		prompts["b"], err = Parse("b", []byte("b>{@use c}"))
		if err != nil {
			t.Fatal(err)
		}
		prompts["c"], err = Parse("c", []byte("c>{@use d}"))
		if err != nil {
			t.Fatal(err)
		}
		prompts["d"], err = Parse("d", []byte("d-leaf"))
		if err != nil {
			t.Fatal(err)
		}

		var host *fakeHost
		host = &fakeHost{
			useFn: func(ctx context.Context, name string, args map[string]any) (string, error) {
				return prompts[name].FillWith(ctx, args, nil, host)
			},
		}

		got, err := prompts["a"].ExpandWith(t.Context(), "", nil, host)
		if err != nil {
			t.Fatalf("4-level chain unexpectedly failed: %v", err)
		}
		if got != "a>b>c>d-leaf" {
			t.Fatalf("got %q, want a>b>c>d-leaf", got)
		}

		// Adding a 5th level (d -> e) must exceed MaxUseDepth (4) before e executes.
		prompts["d"], err = Parse("d", []byte("d>{@use e}"))
		if err != nil {
			t.Fatal(err)
		}
		prompts["e"], err = Parse("e", []byte("```js run\nmako.status('run-e');\n```\ne-leaf"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := prompts["a"].ExpandWith(t.Context(), "", nil, host); err == nil || !strings.Contains(err.Error(), "depth limit") {
			t.Fatalf("expected depth limit error for 5-level chain, got %v", err)
		}
		if slices.Contains(host.statuses, "run-e") {
			t.Fatal("prompt e executed despite exceeding MaxUseDepth")
		}
	})

	t.Run("sibling use calls to same child succeed", func(t *testing.T) {
		leaf, err := Parse("leaf", []byte("---\nargs:\n  - name: v\n---\n[{{v}}]"))
		if err != nil {
			t.Fatal(err)
		}
		root, err := Parse("root", []byte("```js run\nconst [x, y] = await Promise.all([mako.use('leaf', {v: '1'}), mako.use('leaf', {v: '2'})]);\nconst z = await mako.use('leaf', {v: '3'});\n```\n{{x}}{{y}}{{z}}"))
		if err != nil {
			t.Fatal(err)
		}
		var host *fakeHost
		host = &fakeHost{
			useFn: func(ctx context.Context, name string, args map[string]any) (string, error) {
				return leaf.FillWith(ctx, args, nil, host)
			},
		}
		got, err := root.ExpandWith(t.Context(), "", nil, host)
		if err != nil || got != "[1][2][3]" {
			t.Fatalf("sibling reuse = (%q, %v), want ([1][2][3], nil)", got, err)
		}
	})
}

func TestGitArgumentHardening(t *testing.T) {
	t.Parallel()
	badBases := []string{
		"--output=/tmp/pwn",
		"-p",
		"  -n",
		"main\x00evil",
		"main\n--stat",
	}
	for _, base := range badBases {
		host := &fakeHost{}
		raw, _ := json.Marshal(GitDiffRequest{Base: base})
		if _, err := dispatchHostCall(t.Context(), host, "git.diff", raw); err == nil {
			t.Errorf("git.diff accepted malicious base %q", base)
		}
		if len(host.gitDiffReqs) != 0 {
			t.Errorf("git.diff invoked host for malicious base %q", base)
		}

		rawLog, _ := json.Marshal(GitLogRequest{Base: base})
		if _, err := dispatchHostCall(t.Context(), host, "git.log", rawLog); err == nil {
			t.Errorf("git.log accepted malicious base %q", base)
		}
		if len(host.gitLogReqs) != 0 {
			t.Errorf("git.log invoked host for malicious base %q", base)
		}
	}

	badPaths := []string{
		"",
		"   ",
		"-foo",
		" -foo",
		"../secret",
		"/etc/passwd",
		"\\etc\\passwd",
		"a/../b",
		"a/../../b",
		"a\\..\\b",
		"a\x00b",
	}
	for _, p := range badPaths {
		host := &fakeHost{}
		raw, _ := json.Marshal(GitDiffRequest{Paths: []string{"ok.go", p}})
		if _, err := dispatchHostCall(t.Context(), host, "git.diff", raw); err == nil {
			t.Errorf("git.diff accepted malicious path %q", p)
		}
		if len(host.gitDiffReqs) != 0 {
			t.Errorf("git.diff invoked host for malicious path %q", p)
		}

		if p != "" {
			rawLog, _ := json.Marshal(GitLogRequest{Path: p})
			if _, err := dispatchHostCall(t.Context(), host, "git.log", rawLog); err == nil {
				t.Errorf("git.log accepted malicious path %q", p)
			}
			if len(host.gitLogReqs) != 0 {
				t.Errorf("git.log invoked host for malicious path %q", p)
			}
		}
	}

	// Valid arguments pass and trim base cleanly.
	host := &fakeHost{gitDiffOut: "ok"}
	raw, _ := json.Marshal(GitDiffRequest{Base: "  origin/main...HEAD  ", Paths: []string{"internal/agent/metaprompt/host.go"}})
	if _, err := dispatchHostCall(t.Context(), host, "git.diff", raw); err != nil {
		t.Fatalf("valid git.diff failed: %v", err)
	}
	if len(host.gitDiffReqs) != 1 || host.gitDiffReqs[0].Base != "origin/main...HEAD" {
		t.Fatalf("gitDiffReqs = %+v", host.gitDiffReqs)
	}
}

func TestActiveJSCPUBudgetUnderConcurrentAsyncHostCalls(t *testing.T) {
	origTimeout := scriptTimeout
	scriptTimeout = 150 * time.Millisecond
	t.Cleanup(func() { scriptTimeout = origTimeout })

	makeHost := func() *fakeHost {
		return &fakeHost{
			askCtxFn: func(ctx context.Context, req AskRequest) (AskResult, error) {
				delay := 2 * time.Second
				switch req.Prompt {
				case "fast":
					delay = 5 * time.Millisecond
				case "medium", "slow1", "slow2":
					delay = 400 * time.Millisecond
				}
				timer := time.NewTimer(delay)
				defer timer.Stop()
				select {
				case <-timer.C:
					return AskResult{Format: "text", Output: req.Prompt + "-ok"}, nil
				case <-ctx.Done():
					return AskResult{}, ctx.Err()
				}
			},
		}
	}

	cases := []struct {
		name string
		src  string
	}{
		{
			name: "Promise.all spin while slow host call in flight",
			src:  "```js run\nawait Promise.all([mako.ask('slow'), (async () => { while (true) {} })()]);\n```\nok",
		},
		{
			name: "spin after fast host call while slow host call still in flight",
			src:  "```js run\nconst s = mako.ask('slow');\nawait mako.ask('fast');\nwhile (true) {}\n```\nok",
		},
		{
			name: "setTimeout spin while slow host call in flight",
			src:  "```js run\nconst s = mako.ask('slow');\nsetTimeout(() => { while (true) {} }, 10);\nawait s;\n```\nok",
		},
		{
			name: "os.setTimeout spin while slow host call in flight",
			src:  "```js run\nconst s = mako.ask('slow');\nos.setTimeout(() => { while (true) {} }, 10);\nawait s;\n```\nok",
		},
		{
			name: "os.sleepAsync spin while slow host call in flight",
			src:  "```js run\nconst p = mako.ask('slow');\nawait os.sleepAsync(10);\nwhile (true) {}\n```\nok",
		},
		{
			name: "qjs:os setTimeout spin while slow host call in flight",
			src:  "```js run\nconst p = mako.ask('slow');\n(await import('qjs:os')).setTimeout(() => { while (true) {} }, 10);\nawait p;\n```\nok",
		},
		{
			name: "qjs:os sleepAsync spin while slow host call in flight",
			src:  "```js run\nconst p = mako.ask('slow');\nawait (await import('qjs:os')).sleepAsync(10);\nwhile (true) {}\n```\nok",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := Parse("cpu-spin", []byte(tc.src))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			start := time.Now()
			_, err = m.ExpandWith(t.Context(), "", nil, makeHost())
			elapsed := time.Since(start)
			if !errors.Is(err, errScriptCPU) {
				t.Fatalf("expected errScriptCPU, got %v (elapsed %v)", err, elapsed)
			}
			if elapsed > 1200*time.Millisecond {
				t.Fatalf("took %v to interrupt active JS spin, expected ~150ms", elapsed)
			}
		})
	}

	t.Run("genuine concurrent async host waits do not consume JS CPU budget", func(t *testing.T) {
		origLeak := jsLeakCheck
		origErr := onJSCloseErr
		var closeErr error
		jsLeakCheck = true
		onJSCloseErr = func(err error) { closeErr = err }
		t.Cleanup(func() {
			jsLeakCheck = origLeak
			onJSCloseErr = origErr
		})

		m, err := Parse("cpu-wait", []byte("```js run\nconst [a, b] = await Promise.all([mako.ask('slow1'), mako.ask('slow2')]);\n```\n{{a}}|{{b}}"))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		got, err := m.ExpandWith(t.Context(), "", nil, makeHost())
		if err != nil {
			t.Fatalf("ExpandWith failed: %v", err)
		}
		if got != "slow1-ok|slow2-ok" {
			t.Fatalf("got %q, want slow1-ok|slow2-ok", got)
		}
		if closeErr != nil {
			t.Fatalf("QuickJS leaked values across long idle wait: %v", closeErr)
		}
	})

	t.Run("no QuickJS value leaks across async host calls", func(t *testing.T) {
		origLeak := jsLeakCheck
		origErr := onJSCloseErr
		var closeErr error
		jsLeakCheck = true
		onJSCloseErr = func(err error) { closeErr = err }
		t.Cleanup(func() {
			jsLeakCheck = origLeak
			onJSCloseErr = origErr
		})

		m, err := Parse("leak-check", []byte("```js run\nconst a = await mako.ask('fast');\nmako.status('ok');\n```\n{{a}}"))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		got, err := m.ExpandWith(t.Context(), "", nil, makeHost())
		if err != nil || got != "fast-ok" {
			t.Fatalf("ExpandWith = (%q, %v)", got, err)
		}
		if closeErr != nil {
			t.Fatalf("QuickJS leaked values: %v", closeErr)
		}
	})

	t.Run("newBudget short CPU budget has no timer initialization race", func(t *testing.T) {
		for range 50 {
			b := newBudget(context.Background(), time.Nanosecond, time.Second)
			<-b.Done()
			if !errors.Is(b.exceeded(), errScriptCPU) {
				b.release()
				t.Fatalf("expected errScriptCPU, got %v", b.exceeded())
			}
			b.release()
		}
	})
}

func TestDetachedAsyncHostCallCancelledBeforeExpandReturns(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		src     string
		wantOut string
		wantErr string
	}{
		{
			name:    "unawaited spawn when script completes normally",
			src:     "```js run\nvoid mako.spawn({ agent: 'claude', prompt: 'slow' });\nawait mako.ask('barrier');\n```\ndone",
			wantOut: "done",
		},
		{
			name:    "unawaited spawn when script throws",
			src:     "```js run\nvoid mako.spawn({ agent: 'claude', prompt: 'slow' });\nawait mako.ask('barrier');\nthrow new Error('early-boom');\n```\ndone",
			wantErr: "early-boom",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := Parse("detached", []byte(tc.src))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}

			spawnStarted := make(chan struct{})
			var (
				cancelled atomic.Bool
				finished  atomic.Bool
			)
			host := &fakeHost{
				spawnCtxFn: func(ctx context.Context, _ SpawnRequest) (SpawnResult, error) {
					close(spawnStarted)
					<-ctx.Done()
					cancelled.Store(errors.Is(ctx.Err(), context.Canceled))
					time.Sleep(15 * time.Millisecond)
					finished.Store(true)
					return SpawnResult{}, ctx.Err()
				},
				askCtxFn: func(ctx context.Context, _ AskRequest) (AskResult, error) {
					select {
					case <-spawnStarted:
						return AskResult{Format: "text", Output: "ok"}, nil
					case <-ctx.Done():
						return AskResult{}, ctx.Err()
					}
				},
			}

			got, err := m.ExpandWith(t.Context(), "", nil, host)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ExpandWith err = %v, want %q", err, tc.wantErr)
				}
			} else {
				if err != nil || got != tc.wantOut {
					t.Fatalf("ExpandWith = (%q, %v), want (%q, nil)", got, err, tc.wantOut)
				}
			}
			if !cancelled.Load() {
				t.Fatal("detached spawn host callback context was not cancelled")
			}
			if !finished.Load() {
				t.Fatal("ExpandWith returned before detached spawn goroutine completed")
			}
		})
	}
}

type testTypedHostError struct {
	Code string
}

func (e *testTypedHostError) Error() string {
	return "typed host failure: " + e.Code
}

func TestStructuredHostErrorPreservationAcrossQuickJS(t *testing.T) {
	t.Parallel()
	t.Run("uncaught typed host error unwraps cleanly via errors.As", func(t *testing.T) {
		m, err := Parse("err-direct", []byte("```js\nawait mako.ask('boom');\n```"))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		want := &testTypedHostError{Code: "E_DIRECT"}
		host := &fakeHost{
			askFn: func(AskRequest) (AskResult, error) {
				return AskResult{}, want
			},
		}
		_, err = m.ExpandWith(t.Context(), "", nil, host)
		if err == nil {
			t.Fatal("expected error")
		}
		var got *testTypedHostError
		if !errors.As(err, &got) || got.Code != "E_DIRECT" {
			t.Fatalf("errors.As(%v, *testTypedHostError) = (%v, %+v), want E_DIRECT", err, errors.As(err, &got), got)
		}
		if strings.Contains(err.Error(), "11:") {
			t.Fatalf("error message polluted with wire prefix: %q", err.Error())
		}
	})

	t.Run("nested Use 2+ levels deep preserves typed host error", func(t *testing.T) {
		root, err := Parse("root", []byte("A>{@use mid}"))
		if err != nil {
			t.Fatal(err)
		}
		mid, err := Parse("mid", []byte("B>{@use leaf}"))
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := Parse("leaf", []byte("```js\nawait mako.ask('deep');\n```"))
		if err != nil {
			t.Fatal(err)
		}
		prompts := map[string]*MetaPrompt{"root": root, "mid": mid, "leaf": leaf}
		want := &testTypedHostError{Code: "E_DEEP"}
		var host *fakeHost
		host = &fakeHost{
			askFn: func(AskRequest) (AskResult, error) {
				return AskResult{}, want
			},
			useFn: func(ctx context.Context, name string, args map[string]any) (string, error) {
				return prompts[name].FillWith(ctx, args, nil, host)
			},
		}
		_, err = root.ExpandWith(t.Context(), "", nil, host)
		if err == nil {
			t.Fatal("expected error from nested Use")
		}
		var got *testTypedHostError
		if !errors.As(err, &got) || got.Code != "E_DEEP" {
			t.Fatalf("nested errors.As(%v) = %+v, want E_DEEP", err, got)
		}
	})

	t.Run("caught and swallowed host error followed by unrelated throw does not unwrap to swallowed error", func(t *testing.T) {
		src := "```js\n" +
			"try {\n" +
			"  await mako.ask('boom');\n" +
			"} catch (e) {\n" +
			"  // swallow typed host error\n" +
			"}\n" +
			"throw new Error('other');\n" +
			"```"
		m, err := Parse("err-swallowed", []byte(src))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		host := &fakeHost{
			askFn: func(AskRequest) (AskResult, error) {
				return AskResult{}, &testTypedHostError{Code: "E_SWALLOWED"}
			},
		}
		_, err = m.ExpandWith(t.Context(), "", nil, host)
		if err == nil || !strings.Contains(err.Error(), "other") {
			t.Fatalf("expected 'other' error, got %v", err)
		}
		if got, ok := errors.AsType[*testTypedHostError](err); ok {
			t.Fatalf("swallowed host error leaked into errors.As: %+v (err=%v)", got, err)
		}
	})

	t.Run("caught and rethrown host error still unwraps via errors.As", func(t *testing.T) {
		src := "```js\n" +
			"try {\n" +
			"  await mako.ask('boom');\n" +
			"} catch (e) {\n" +
			"  throw e;\n" +
			"}\n" +
			"```"
		m, err := Parse("err-rethrow", []byte(src))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		host := &fakeHost{
			askFn: func(AskRequest) (AskResult, error) {
				return AskResult{}, &testTypedHostError{Code: "E_RETHROW"}
			},
		}
		_, err = m.ExpandWith(t.Context(), "", nil, host)
		if err == nil {
			t.Fatal("expected error")
		}
		var got *testTypedHostError
		if !errors.As(err, &got) || got.Code != "E_RETHROW" {
			t.Fatalf("rethrown errors.As(%v) = %+v, want E_RETHROW", err, got)
		}
	})
}

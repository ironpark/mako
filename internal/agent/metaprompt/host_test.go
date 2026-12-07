package metaprompt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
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
	fsFiles map[string]string
	globOut []string

	sessionInfo   SessionContext
	sessionLimits []int
	sessionTurns  []SessionTurn

	useCalls []useCall
	statuses []string
	tools    []toolCall

	spawnFn  func(SpawnRequest) (SpawnResult, error)
	askFn    func(AskRequest) (AskResult, error)
	askCtxFn func(context.Context, AskRequest) (AskResult, error)
	decideFn func([]byte) ([]byte, error)
	useFn    func(context.Context, string, map[string]any) (string, error)
	toolFn   func(context.Context, string, map[string]any) (any, error)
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

func (f *fakeHost) Spawn(_ context.Context, req SpawnRequest) (SpawnResult, error) {
	f.mu.Lock()
	f.spawns = append(f.spawns, req)
	fn := f.spawnFn
	f.mu.Unlock()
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
		"FS={{content}}:{{content2}}:{{files.join(',')}}\n" +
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
		"FS=hello:hello:a.go,b.go",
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
	if !slices.Equal(host.sessionLimits, []int{MaxSessionRecentLimit, DefaultSessionRecentLimit}) {
		t.Fatalf("sessionLimits = %v", host.sessionLimits)
	}
	if len(host.useCalls) != 2 || host.useCalls[0].Name != "helper" || host.useCalls[1].Name != "child" {
		t.Fatalf("useCalls = %+v", host.useCalls)
	}
}

func TestHostNilBehavior(t *testing.T) {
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
	m, err := Parse("wall", []byte(`{{await mako.ask("hang")}}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	_, comp, err := m.prepare()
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
	_, err = evalMetaPromptJS(b, m, comp.Program, nil, nil, nil, host)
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

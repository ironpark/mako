package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	metaspec "github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/sys/repotrust"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func metaTestNode() *protocol.Node {
	return &protocol.Node{
		Id:       "local-node",
		Name:     "local-box",
		Revision: protocol.RevisionMetaPrompts,
	}
}

func TestMetaListTableAndJSON(t *testing.T) {
	var (
		mu      sync.Mutex
		gotReqs []*protocol.ListMetaPrompts
	)
	items := []*protocol.MetaPromptInfo{
		{
			Name:        "review",
			Scope:       "project",
			Mode:        "prompt",
			Description: "Review PR changes",
			NeedsTrust:  true,
			Trusted:     false,
			Args: []*protocol.MetaPromptArg{
				{Name: "base", Type: "branch", Required: true},
				{Name: "files", Type: "files", Rest: true},
			},
		},
		{
			Name:        "review",
			Scope:       "user",
			Mode:        "prompt",
			Description: "User fallback review",
			ShadowedBy:  "project",
		},
		{
			Name:       "broken",
			Scope:      "user",
			Mode:       "workflow",
			ParseError: "unexpected {/if}",
		},
	}

	c := dialFakeDaemon(t, metaTestNode(), func(s *transport.Stream, env *protocol.Envelope) {
		if env.Type() != protocol.TypeListMetaPrompts {
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected " + string(env.Type())})
			return
		}
		req, _ := protocol.Body[*protocol.ListMetaPrompts](env)
		mu.Lock()
		gotReqs = append(gotReqs, req)
		mu.Unlock()
		resp := &protocol.MetaPrompts{}
		for _, it := range items {
			if !req.GetIncludeShadowed() && it.GetShadowedBy() != "" {
				continue
			}
			resp.Items = append(resp.Items, it)
		}
		_ = s.Send(protocol.TypeMetaPrompts, env.GetId(), resp)
	})

	projDir := t.TempDir()
	var out, errBuf bytes.Buffer
	if err := metaCmd(t.Context(), c, "", "", []string{"list", "--project", projDir, "--all"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("meta list --all: %v", err)
	}
	text := out.String()
	for _, want := range []string{
		"NAME", "SCOPE", "MODE", "ARGS", "DESCRIPTION",
		"review", "project (untrusted)", "<base> [files...]", "Review PR changes",
		"user (shadowed by project)",
		"broken", "workflow", "[parse error: unexpected {/if}]",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("meta list output missing %q:\n%s", want, text)
		}
	}

	mu.Lock()
	if len(gotReqs) != 1 || !gotReqs[0].GetIncludeShadowed() || gotReqs[0].GetProjectDir() != filepath.Clean(projDir) {
		mu.Unlock()
		t.Fatalf("unexpected ListMetaPrompts req: %+v", gotReqs)
	}
	mu.Unlock()

	// --json without --all omits shadowed items and outputs structured JSON.
	out.Reset()
	if err := metaCmd(t.Context(), c, "", projDir, []string{"list", "--json"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("meta list --json: %v", err)
	}
	var doc struct {
		Items []metaPromptJSON `json:"items"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("unmarshal meta list JSON: %v\n%s", err, out.String())
	}
	if len(doc.Items) != 2 || doc.Items[0].Name != "review" || doc.Items[0].Scope != "project" || doc.Items[1].ParseError != "unexpected {/if}" {
		t.Fatalf("unexpected JSON items: %+v", doc.Items)
	}
}

func TestMetaShowTextAndJSON(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX allow command assertion")
	}
	source := "---\ndescription: Project workflow\ntags: [ci, release]\nmode: workflow\n---\nRun checks.\n"
	item := &protocol.MetaPromptInfo{
		Name:             "release",
		Scope:            "project",
		Mode:             "workflow",
		Description:      "Project workflow",
		Tags:             []string{"ci", "release"},
		Agents:           []string{"claude", "codex:fast"},
		Path:             "/repo/.mako/meta-prompts/release.md",
		RepoRoot:         "/repo",
		RelPath:          ".mako/meta-prompts/release.md",
		Sha256:           "deadbeef",
		NeedsTrust:       true,
		Trusted:          false,
		OverridesBuiltin: false,
		Content:          []byte(source),
	}

	var gotIncludeContent bool
	c := dialFakeDaemon(t, metaTestNode(), func(s *transport.Stream, env *protocol.Envelope) {
		req, _ := protocol.Body[*protocol.ListMetaPrompts](env)
		gotIncludeContent = req.GetIncludeContent()
		_ = s.Send(protocol.TypeMetaPrompts, env.GetId(), &protocol.MetaPrompts{Items: []*protocol.MetaPromptInfo{item}})
	})

	var out, errBuf bytes.Buffer
	// Accepts optional // prefix.
	if err := metaCmd(t.Context(), c, "", "", []string{"show", "//release"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("meta show: %v", err)
	}
	if !gotIncludeContent {
		t.Fatal("expected IncludeContent=true")
	}
	wantAllow := repotrust.AllowCommand("", "/repo/.mako/meta-prompts/release.md")
	for _, want := range []string{
		"Name:        release",
		"Scope:       project",
		"Mode:        workflow",
		"Path:        /repo/.mako/meta-prompts/release.md",
		"untrusted (allow with: " + wantAllow + ")",
		"Tags:        ci, release",
		"Agents:      claude, codex:fast",
		"Run checks.",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("meta show missing %q:\n%s", want, out.String())
		}
	}

	// JSON output returns readable UTF-8 content (not base64).
	out.Reset()
	if err := metaCmd(t.Context(), c, "", "", []string{"show", "release", "--json"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("meta show --json: %v", err)
	}
	var got metaPromptJSON
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal show JSON: %v\n%s", err, out.String())
	}
	if got.Name != "release" || got.Content != source || !got.NeedsTrust || got.Trusted {
		t.Fatalf("unexpected show JSON: %+v", got)
	}

	// Missing meta prompt returns an error.
	if err := metaCmd(t.Context(), c, "", "", []string{"show", "missing"}, strings.NewReader(""), &out, &errBuf); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found error, got %v", err)
	}
}

func TestMetaCheckLocalFilesNamedAndAll(t *testing.T) {
	dir := t.TempDir()
	goodFile := filepath.Join(dir, "good-local.md")
	badFile := filepath.Join(dir, "bad-js.md")
	if err := os.WriteFile(goodFile, []byte("---\ndescription: Good\n---\nHello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badFile, []byte("```js run\nreturn 1;\n```\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu         sync.Mutex
		savedReqs  []*protocol.SaveMetaPrompt
		sawMigFlag bool
	)
	c := dialFakeDaemon(t, metaTestNode(), func(s *transport.Stream, env *protocol.Envelope) {
		switch env.Type() {
		case protocol.TypeSaveMetaPrompt:
			req, _ := protocol.Body[*protocol.SaveMetaPrompt](env)
			mu.Lock()
			savedReqs = append(savedReqs, req)
			mu.Unlock()
			if !req.GetCheckOnly() {
				_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "meta check must set check_only=true"})
				return
			}
			if strings.Contains(string(req.GetContent()), "return 1;") {
				_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "top-level return is not allowed in js run"})
				return
			}
			_ = s.Send(protocol.TypeMetaPromptSaved, env.GetId(), &protocol.MetaPromptSaved{
				Item: &protocol.MetaPromptInfo{Name: req.GetName(), Scope: req.GetScope()},
			})
		case protocol.TypeListMetaPrompts:
			req, _ := protocol.Body[*protocol.ListMetaPrompts](env)
			mu.Lock()
			sawMigFlag = sawMigFlag || req.GetIncludeMigration()
			mu.Unlock()
			resp := &protocol.MetaPrompts{
				Items: []*protocol.MetaPromptInfo{
					{Name: "ok-user", Scope: "user", Content: []byte("Hello\n")},
					{Name: "bad-proj", Scope: "project", ParseError: "unknown field foo"},
					{Name: "meta", Scope: "builtin", Content: []byte("builtin\n")},
				},
			}
			if req.GetIncludeMigration() {
				resp.MigrationItems = []*protocol.MigrationItemInfo{
					{
						Kind:        "meta-prompt",
						Name:        "legacy-one",
						Path:        "/home/.mako/templates/legacy-one.md",
						Status:      "needs_agent",
						Diagnostics: []string{"uses globalThis assignment"},
					},
				}
			}
			_ = s.Send(protocol.TypeMetaPrompts, env.GetId(), resp)
		default:
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected " + string(env.Type())})
		}
	})

	// 1. Local valid file succeeds.
	var out, errBuf bytes.Buffer
	if err := metaCmd(t.Context(), c, "", "", []string{"check", goodFile}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("meta check goodFile: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "OK") || !strings.Contains(out.String(), goodFile) {
		t.Fatalf("unexpected check output:\n%s", out.String())
	}

	// 2. Local invalid file + named prompt returns non-zero exit error.
	out.Reset()
	err := metaCmd(t.Context(), c, "", "", []string{"check", badFile, "ok-user", "--json"}, strings.NewReader(""), &out, &errBuf)
	var exitErr *exitCodeError
	if !errors.As(err, &exitErr) || exitErr.code != 1 {
		t.Fatalf("expected exitCodeError(1), got %v", err)
	}
	var report metaCheckReport
	if jerr := json.Unmarshal(out.Bytes(), &report); jerr != nil {
		t.Fatalf("unmarshal check JSON: %v\n%s", jerr, out.String())
	}
	if report.OK || len(report.Results) != 2 || report.Results[0].OK || !strings.Contains(report.Results[0].Error, "top-level return") || !report.Results[1].OK {
		t.Fatalf("unexpected check JSON report: %+v", report)
	}

	// 3. No-arg check validates all resolved items and reports needs_agent migration items.
	out.Reset()
	err = metaCmd(t.Context(), c, "", "", []string{"check"}, strings.NewReader(""), &out, &errBuf)
	exitErr = nil
	if !errors.As(err, &exitErr) || exitErr.code != 1 {
		t.Fatalf("no-arg check with bad-proj should exit 1, got %v", err)
	}
	if !sawMigFlag {
		t.Fatal("expected IncludeMigration=true on no-arg meta check")
	}
	for _, want := range []string{"OK", "ok-user", "FAIL", "bad-proj", "unknown field foo", "Needs agent migration (1):", "legacy-one", "uses globalThis assignment"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no-arg check missing %q:\n%s", want, out.String())
		}
	}
}

func TestMetaRunStreamingDryRunAndUntrusted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX allow command assertion")
	}

	var (
		mu     sync.Mutex
		gotReq *protocol.RunMetaPrompt
	)
	c := dialFakeDaemon(t, metaTestNode(), func(s *transport.Stream, env *protocol.Envelope) {
		if env.Type() != protocol.TypeRunMetaPrompt {
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected " + string(env.Type())})
			return
		}
		req, _ := protocol.Body[*protocol.RunMetaPrompt](env)
		mu.Lock()
		gotReq = req
		mu.Unlock()

		switch req.GetName() {
		case "review":
			_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{
				Done:    false,
				Message: "Reading git diff...",
			})
			_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{
				Done:    false,
				Message: "Consulting helper...",
			})
			_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{
				Done:   true,
				Output: "Rendered prompt body",
				Mode:   "prompt",
				Trace: []*protocol.MetaPromptTrace{
					{Method: "mako.git.diff", Summary: "staged=true", Stubbed: false, DurationMs: 12},
					{Method: "mako.ask", Summary: "claude: summary", Stubbed: true, DurationMs: 0},
				},
			})
		case "untrusted-proj":
			_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{
				Done: true,
				UntrustedFile: &protocol.TrustedFile{
					Root:   "/Users/me/My Repo",
					Path:   ".mako/meta-prompts/untrusted-proj.md",
					Sha256: "abc123def456",
				},
			})
		default:
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unknown meta prompt"})
		}
	})

	// 1. Streaming progress to stderr + dry-run output and trace to stdout.
	var out, errBuf bytes.Buffer
	err := metaCmd(t.Context(), c, "", "", []string{"run", "review", "base=main", "note=check spaces", "--dry-run", "--session", "sess-1"}, strings.NewReader(""), &out, &errBuf)
	if err != nil {
		t.Fatalf("meta run --dry-run: %v", err)
	}
	if !strings.Contains(errBuf.String(), "[meta] Reading git diff...") || !strings.Contains(errBuf.String(), "[meta] Consulting helper...") {
		t.Errorf("stderr missing streamed progress:\n%s", errBuf.String())
	}
	for _, want := range []string{"Rendered prompt body", "Dry-run trace:", "[live] mako.git.diff (12ms): staged=true", "[stubbed] mako.ask (0ms): claude: summary"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("stdout missing %q:\n%s", want, out.String())
		}
	}
	mu.Lock()
	if gotReq == nil || !gotReq.GetDryRun() || gotReq.GetSessionId() != "sess-1" || gotReq.GetProjectDir() != "" || gotReq.GetArgs() != "base=main note='check spaces'" {
		mu.Unlock()
		t.Fatalf("unexpected RunMetaPrompt req: %+v", gotReq)
	}
	mu.Unlock()

	// 2. --json returns structured result with trace and keeps stderr for progress.
	out.Reset()
	errBuf.Reset()
	if err := metaCmd(t.Context(), c, "", "", []string{"run", "review", "--dry-run", "--json"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("meta run --json: %v", err)
	}
	var jsonRes metaRunResultJSON
	if err := json.Unmarshal(out.Bytes(), &jsonRes); err != nil {
		t.Fatalf("unmarshal run JSON: %v\n%s", err, out.String())
	}
	if jsonRes.Output != "Rendered prompt body" || !jsonRes.DryRun || len(jsonRes.Trace) != 2 || !jsonRes.Trace[1].Stubbed {
		t.Fatalf("unexpected run JSON: %+v", jsonRes)
	}

	// 3. Untrusted project meta prompt prints exact repotrust.AllowCommand + path + sha256 to stderr and exits non-zero.
	out.Reset()
	errBuf.Reset()
	err = metaCmd(t.Context(), c, "", "", []string{"run", "untrusted-proj"}, strings.NewReader(""), &out, &errBuf)
	var exitErr *exitCodeError
	if !errors.As(err, &exitErr) || exitErr.code != 1 {
		t.Fatalf("untrusted meta run err = %v, want exitCodeError(1)", err)
	}
	wantAllow := repotrust.AllowCommand("", "/Users/me/My Repo/.mako/meta-prompts/untrusted-proj.md")
	for _, want := range []string{"/Users/me/My Repo/.mako/meta-prompts/untrusted-proj.md", "abc123def456", wantAllow} {
		if !strings.Contains(errBuf.String(), want) {
			t.Errorf("untrusted stderr missing %q:\n%s", want, errBuf.String())
		}
	}

	// 4. Revision gate rejects old daemons before sending any RPC.
	oldNode := &protocol.Node{Id: "old", Name: "old-box", Revision: protocol.RevisionMetaPrompts - 1}
	oldClient := dialFakeDaemon(t, oldNode, func(s *transport.Stream, env *protocol.Envelope) {
		t.Errorf("unexpected RPC %s sent to old daemon", env.Type())
		_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected"})
	})
	if err := metaCmd(t.Context(), oldClient, "", "", []string{"run", "review"}, strings.NewReader(""), &out, &errBuf); err == nil || !strings.Contains(err.Error(), "protocol revision") {
		t.Fatalf("old daemon err = %v, want revision gate error", err)
	}
}

func TestEncodeMetaPromptArgsRoundTrip(t *testing.T) {
	src := `---
args:
  - name: who
    type: string
  - name: note
    type: string
  - name: files
    type: files
---
{{who}} {{note}} {{files}}
`
	mp, err := metaspec.ParseStatic("greet", []byte(src))
	if err != nil {
		t.Fatalf("ParseStatic: %v", err)
	}

	encoded := encodeMetaPromptArgs([]string{
		"Ada Lovelace",
		`note=it's a "great" test`,
		`files=["a.go", "b,c.go"]`,
	})
	bound, err := mp.BindArgs(encoded)
	if err != nil {
		t.Fatalf("BindArgs(%q): %v", encoded, err)
	}
	if bound["who"] != "Ada Lovelace" {
		t.Errorf("who = %q, want %q", bound["who"], "Ada Lovelace")
	}
	if bound["note"] != `it's a "great" test` {
		t.Errorf("note = %q, want %q", bound["note"], `it's a "great" test`)
	}
	if !reflect.DeepEqual(bound["files"], []string{"a.go", "b,c.go"}) {
		t.Errorf("files = %#v, want [a.go b,c.go]", bound["files"])
	}

	// Positional JSON array and empty string arg also round-trip cleanly.
	encoded2 := encodeMetaPromptArgs([]string{"", `C:\src\app`, `["x.go", "y.go"]`})
	bound2, err := mp.BindArgs(encoded2)
	if err != nil {
		t.Fatalf("BindArgs(%q): %v", encoded2, err)
	}
	if bound2["who"] != "" || bound2["note"] != `C:\src\app` || !reflect.DeepEqual(bound2["files"], []string{"x.go", "y.go"}) {
		t.Fatalf("unexpected bound2: %#v", bound2)
	}
}

func TestExtractRewrittenMetaPrompt(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "raw front matter",
			in:   "---\ndescription: Direct\n---\nHello {{name}}",
			want: "---\ndescription: Direct\n---\nHello {{name}}\n",
		},
		{
			name: "3-backtick markdown fence containing nested js run block",
			in:   "Here is the migrated file:\n\n```markdown\n---\ndescription: Nested\n---\n```js run\nconst x = 1;\n```\nVal: {{x}}\n```\n",
			want: "---\ndescription: Nested\n---\n```js run\nconst x = 1;\n```\nVal: {{x}}\n",
		},
		{
			name: "4-backtick markdown fence with trailing prose",
			in:   "Migrated:\n````md\n---\ndescription: Four\n---\n```js\nreturn 'ok';\n```\n````\nAll done!",
			want: "---\ndescription: Four\n---\n```js\nreturn 'ok';\n```\n",
		},
		{
			name: "empty",
			in:   "   \r\n  ",
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractRewrittenMetaPrompt(tc.in); got != tc.want {
				t.Errorf("extractRewrittenMetaPrompt =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

func TestMetaMigrateDeterministicAndWithAgent(t *testing.T) {
	var (
		mu            sync.Mutex
		agentCalls    int
		agentPrompts  []string
		checkCalls    int
		writeCalls    []*protocol.SaveMetaPrompt
		failFirstN    = 1 // fail first CheckOnly attempt, succeed on retry
		lastMigrateIn *protocol.MigrateMetaPrompts
	)

	c := dialFakeDaemon(t, metaTestNode(), func(s *transport.Stream, env *protocol.Envelope) {
		switch env.Type() {
		case protocol.TypeMigrateMetaPrompts:
			req, _ := protocol.Body[*protocol.MigrateMetaPrompts](env)
			mu.Lock()
			lastMigrateIn = req
			mu.Unlock()
			_ = s.Send(protocol.TypeMetaPromptMigrationResult, env.GetId(), &protocol.MetaPromptMigrationResult{
				Items: []*protocol.MigrationItemInfo{
					{Kind: "meta-prompt", Name: "simple", Path: "/home/.mako/meta-prompts/simple.md", Status: "migrated"},
					{
						Kind:        "meta-prompt",
						Name:        "tricky",
						Path:        "/home/.mako/templates/tricky.md",
						Status:      "needs_agent",
						Original:    "```js run\nreturn 1;\n```\n",
						Diagnostics: []string{"top-level return in js run"},
					},
					{Kind: "plugin", Name: "legacy-plug", Path: "/home/.mako/plugins/legacy-plug/plugin.toml", Status: "needs_agent", Diagnostics: []string{"api = 1"}},
				},
			})
		case protocol.TypeRunAgentPrompt:
			req, _ := protocol.Body[*protocol.RunAgentPrompt](env)
			mu.Lock()
			agentCalls++
			callNum := agentCalls
			agentPrompts = append(agentPrompts, req.GetPrompt())
			mu.Unlock()
			if req.GetAgent() != "claude" || req.GetProfile() != "fast" {
				_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected agent/profile"})
				return
			}
			var out string
			if callNum <= failFirstN {
				out = "```markdown\n---\ndescription: Attempt 1\n---\n```js run\nreturn 1;\n```\n```"
			} else {
				out = "````markdown\n---\ndescription: Fixed\n---\n```js run\nconst ok = true;\n```\nOK: {{ok}}\n````"
			}
			_ = s.Send(protocol.TypeAgentPromptResult, env.GetId(), &protocol.AgentPromptResult{Output: out, Format: "text"})
		case protocol.TypeSaveMetaPrompt:
			req, _ := protocol.Body[*protocol.SaveMetaPrompt](env)
			mu.Lock()
			if req.GetCheckOnly() {
				checkCalls++
				if strings.Contains(string(req.GetContent()), "return 1;") {
					mu.Unlock()
					_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "top-level return is not allowed"})
					return
				}
				mu.Unlock()
				_ = s.Send(protocol.TypeMetaPromptSaved, env.GetId(), &protocol.MetaPromptSaved{
					Item: &protocol.MetaPromptInfo{Name: req.GetName(), Scope: req.GetScope()},
				})
				return
			}
			writeCalls = append(writeCalls, req)
			mu.Unlock()
			_ = s.Send(protocol.TypeMetaPromptSaved, env.GetId(), &protocol.MetaPromptSaved{
				Item: &protocol.MetaPromptInfo{Name: req.GetName(), Scope: req.GetScope(), Path: "/home/.mako/meta-prompts/" + req.GetName() + ".md"},
			})
		default:
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected " + string(env.Type())})
		}
	})

	// 1. Declining confirmation skips agent rewrite cleanly.
	var out, errBuf bytes.Buffer
	if err := metaCmd(t.Context(), c, "", "", []string{"migrate", "--with-agent", "claude:fast"}, strings.NewReader("n\n"), &out, &errBuf); err != nil {
		t.Fatalf("meta migrate decline: %v", err)
	}
	if !strings.Contains(errBuf.String(), "Skipped agent-assisted migration") {
		t.Errorf("expected skip message on stderr, got:\n%s", errBuf.String())
	}
	if agentCalls != 0 || len(writeCalls) != 0 {
		t.Fatalf("declined migration should not invoke agent or save: agent=%d writes=%d", agentCalls, len(writeCalls))
	}

	// 2. --dry-run with --with-agent retries validation with error feedback and does NOT write to disk.
	out.Reset()
	errBuf.Reset()
	if err := metaCmd(t.Context(), c, "", "", []string{"migrate", "--dry-run", "--with-agent", "claude:fast", "--json"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("meta migrate --dry-run --with-agent: %v", err)
	}
	var dryReport metaMigrateReport
	if err := json.Unmarshal(out.Bytes(), &dryReport); err != nil {
		t.Fatalf("unmarshal dry migrate JSON: %v\n%s", err, out.String())
	}
	if !lastMigrateIn.GetDryRun() || len(dryReport.AgentResults) != 1 || dryReport.AgentResults[0].Status != "validated" || dryReport.AgentResults[0].Attempts != 2 {
		t.Fatalf("unexpected dry-run report: %+v", dryReport)
	}
	if len(writeCalls) != 0 {
		t.Fatalf("dry-run must not persist files, got %d writes", len(writeCalls))
	}
	if len(agentPrompts) != 2 || !strings.Contains(agentPrompts[1], "top-level return is not allowed") {
		t.Fatalf("retry prompt missing validation error feedback: %+v", agentPrompts)
	}

	// 3. --yes writes validated rewrite with Scope="user" and Replace=true.
	mu.Lock()
	agentCalls, checkCalls, failFirstN = 0, 0, 1
	agentPrompts, writeCalls = nil, nil
	mu.Unlock()
	out.Reset()
	errBuf.Reset()
	if err := metaCmd(t.Context(), c, "", "", []string{"migrate", "--force", "--with-agent", "claude:fast", "--yes"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("meta migrate --yes: %v", err)
	}
	if !lastMigrateIn.GetForce() || len(writeCalls) != 1 {
		t.Fatalf("expected force=true and 1 write call, got force=%v writes=%d", lastMigrateIn.GetForce(), len(writeCalls))
	}
	if writeCalls[0].GetScope() != "user" || writeCalls[0].GetName() != "tricky" || !writeCalls[0].GetReplace() || writeCalls[0].GetCheckOnly() {
		t.Fatalf("unexpected SaveMetaPrompt write req: %+v", writeCalls[0])
	}
	if !strings.Contains(out.String(), "Agent-assisted migration:") || !strings.Contains(out.String(), "migrated") {
		t.Errorf("missing agent migration summary:\n%s", out.String())
	}

	// 4. Exhausting all retries returns exitCodeError(1).
	mu.Lock()
	agentCalls, checkCalls, failFirstN = 0, 0, 10
	agentPrompts, writeCalls = nil, nil
	mu.Unlock()
	out.Reset()
	errBuf.Reset()
	err := metaCmd(t.Context(), c, "", "", []string{"migrate", "--with-agent", "claude:fast", "--yes"}, strings.NewReader(""), &out, &errBuf)
	var exitErr *exitCodeError
	if !errors.As(err, &exitErr) || exitErr.code != 1 {
		t.Fatalf("exhausted retries err = %v, want exitCodeError(1)", err)
	}
	if agentCalls != maxAgentMigrationRetries+1 || len(writeCalls) != 0 {
		t.Fatalf("expected %d attempts and 0 writes, got attempts=%d writes=%d", maxAgentMigrationRetries+1, agentCalls, len(writeCalls))
	}
}

func TestMetaEndToEndAgainstRealDaemon(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX git/daemon integration test")
	}
	c, _ := startTerminalTestDaemon(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Create a real git repository with an untrusted scripted project meta prompt.
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	projMetaDir := filepath.Join(repo, ".mako", "meta-prompts")
	if err := os.MkdirAll(projMetaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scripted := "---\ndescription: Scripted project prompt\nargs:\n  - name: who\n    required: true\n---\n```js run\nmako.status(\"preparing greeting\");\nconst msg = \"Hello \" + who;\n```\n{{msg}}!\n"
	projFile := filepath.Join(projMetaDir, "greet.md")
	if err := os.WriteFile(projFile, []byte(scripted), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. meta check validates local file (including QuickJS syntax) on daemon.
	var out, errBuf bytes.Buffer
	if err := metaCmd(ctx, c, "", repo, []string{"check", projFile}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("meta check local file: %v\n%s", err, out.String())
	}

	// 2. meta list shows the project prompt as untrusted.
	out.Reset()
	if err := metaCmd(ctx, c, "", repo, []string{"list"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("meta list: %v", err)
	}
	if !strings.Contains(out.String(), "greet") || !strings.Contains(out.String(), "project (untrusted)") {
		t.Fatalf("expected untrusted project greet in list:\n%s", out.String())
	}

	// 3. meta run blocks untrusted project prompt with repotrust.AllowCommand and non-zero exit.
	out.Reset()
	errBuf.Reset()
	err := metaCmd(ctx, c, "", repo, []string{"run", "greet", "Ada Lovelace"}, strings.NewReader(""), &out, &errBuf)
	var exitErr *exitCodeError
	if !errors.As(err, &exitErr) || exitErr.code != 1 {
		t.Fatalf("untrusted run err = %v, want exitCodeError(1)", err)
	}
	if !strings.Contains(errBuf.String(), "mako repo-trust allow") {
		t.Fatalf("expected allow command hint on stderr:\n%s", errBuf.String())
	}

	// 4. Trust the file via repo-trust RPC and re-run: streams progress and prints rendered output.
	info, err := c.RepoTrust(ctx, &protocol.RepoTrust{Path: projFile})
	if err != nil || len(info.GetFiles()) != 1 {
		t.Fatalf("RepoTrust show: %v %+v", err, info)
	}
	if _, err := c.RepoTrust(ctx, &protocol.RepoTrust{
		Op:     protocol.RepoTrustAllow,
		Path:   projFile,
		Sha256: info.GetFiles()[0].GetSha256(),
	}); err != nil {
		t.Fatalf("RepoTrust allow: %v", err)
	}

	out.Reset()
	errBuf.Reset()
	if err := metaCmd(ctx, c, "", repo, []string{"run", "greet", "Ada Lovelace"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("trusted meta run: %v\nstderr=%s", err, errBuf.String())
	}
	if strings.TrimSpace(out.String()) != "Hello Ada Lovelace!" {
		t.Fatalf("stdout = %q, want %q", out.String(), "Hello Ada Lovelace!")
	}
	if !strings.Contains(errBuf.String(), "[meta] preparing greeting") {
		t.Fatalf("stderr missing mako.status progress:\n%s", errBuf.String())
	}
}

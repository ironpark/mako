package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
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
		switch env.Type() {
		case protocol.TypeListSess:
			_ = s.Send(protocol.TypeSessions, env.GetId(), &protocol.Sessions{
				Sessions: []*protocol.SessionInfo{{Id: "sess-1", NodeId: "local-node"}},
			})
			return
		case protocol.TypeListMetaPrompts:
			_ = s.Send(protocol.TypeMetaPrompts, env.GetId(), &protocol.MetaPrompts{
				Items: []*protocol.MetaPromptInfo{
					{
						Name:  "review",
						Scope: "user",
						Args: []*protocol.MetaPromptArg{
							{Name: "base", Type: "string"},
							{Name: "note", Type: "string"},
						},
					},
				},
			})
			return
		case protocol.TypeRunMetaPrompt:
		default:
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

	encoded := encodeMetaPromptArgs(mp.Args, []string{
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
	encoded2 := encodeMetaPromptArgs(mp.Args, []string{"", `C:\src\app`, `["x.go", "y.go"]`})
	bound2, err := mp.BindArgs(encoded2)
	if err != nil {
		t.Fatalf("BindArgs(%q): %v", encoded2, err)
	}
	if bound2["who"] != "" || bound2["note"] != `C:\src\app` || !reflect.DeepEqual(bound2["files"], []string{"x.go", "y.go"}) {
		t.Fatalf("unexpected bound2: %#v", bound2)
	}

	// m4: JSON array literals on scalar args are shell-quoted so BindArgs keeps
	// them intact as literal strings, while multi args keep unquoted JSON arrays.
	encodedScalarJSON := encodeMetaPromptArgs(mp.Args, []string{
		`["not", "a list"]`,
		`note=["a b", "c d"]`,
		`["real 1.go", "real 2.go"]`,
	})
	boundScalarJSON, err := mp.BindArgs(encodedScalarJSON)
	if err != nil {
		t.Fatalf("BindArgs(%q): %v", encodedScalarJSON, err)
	}
	if boundScalarJSON["who"] != `["not", "a list"]` {
		t.Errorf("scalar positional JSON who = %q, want literal JSON string", boundScalarJSON["who"])
	}
	if boundScalarJSON["note"] != `["a b", "c d"]` {
		t.Errorf("scalar named JSON note = %q, want literal JSON string", boundScalarJSON["note"])
	}
	if !reflect.DeepEqual(boundScalarJSON["files"], []string{"real 1.go", "real 2.go"}) {
		t.Errorf("multi files = %#v, want [real 1.go real 2.go]", boundScalarJSON["files"])
	}

	// M1: rest: true scalar prompt (like built-in //meta) joins remaining words
	// unquoted so surrounding quotes are never bound literally.
	metaBuiltin := metaspec.BuiltinMetaPrompt(metaspec.MetaName)
	if metaBuiltin == nil {
		t.Fatal("missing built-in //meta")
	}
	encodedMeta := encodeMetaPromptArgs(metaBuiltin.Args, []string{"a prompt that reviews code"})
	if encodedMeta != "a prompt that reviews code" {
		t.Fatalf("encoded //meta rest arg = %q, want unquoted %q", encodedMeta, "a prompt that reviews code")
	}
	boundMeta, err := metaBuiltin.BindArgs(encodedMeta)
	if err != nil {
		t.Fatalf("BindArgs(%q): %v", encodedMeta, err)
	}
	if boundMeta["text"] != "a prompt that reviews code" {
		t.Fatalf("text = %q, want %q", boundMeta["text"], "a prompt that reviews code")
	}

	// M1: rest: true after preceding named/positional args, with quotes & equals in rest.
	restPrompt, err := metaspec.ParseStatic("note", []byte(`---
args:
  - name: mode
    type: string
  - name: tag
    type: string
  - name: body
    type: text
    rest: true
---
{{mode}} {{tag}} {{body}}
`))
	if err != nil {
		t.Fatalf("ParseStatic restPrompt: %v", err)
	}
	encodedRest := encodeMetaPromptArgs(restPrompt.Args, []string{
		"tag=high priority",
		"fast",
		`keep "quotes" and user's`,
		"k=v",
	})
	boundRest, err := restPrompt.BindArgs(encodedRest)
	if err != nil {
		t.Fatalf("BindArgs(%q): %v", encodedRest, err)
	}
	if boundRest["mode"] != "fast" || boundRest["tag"] != "high priority" || boundRest["body"] != `keep "quotes" and user's k=v` {
		t.Fatalf("unexpected boundRest = %#v (encoded=%q)", boundRest, encodedRest)
	}

	// M1: rest: true multi-value (files/list) preserves spaces, commas, and quotes.
	restFilesPrompt, err := metaspec.ParseStatic("review", []byte(`---
args:
  - name: base
    type: branch
  - name: files
    type: files
    rest: true
---
{{base}} {{files}}
`))
	if err != nil {
		t.Fatalf("ParseStatic restFilesPrompt: %v", err)
	}
	encodedFiles := encodeMetaPromptArgs(restFilesPrompt.Args, []string{"main", "src/a b.go", "src/c,d.go", "it's.go"})
	boundFiles, err := restFilesPrompt.BindArgs(encodedFiles)
	if err != nil {
		t.Fatalf("BindArgs(%q): %v", encodedFiles, err)
	}
	if boundFiles["base"] != "main" || !reflect.DeepEqual(boundFiles["files"], []string{"src/a b.go", "src/c,d.go", "it's.go"}) {
		t.Fatalf("unexpected boundFiles = %#v (encoded=%q)", boundFiles, encodedFiles)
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
			if req.Yolo == nil || req.GetYolo() {
				_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "expected Yolo=false on migration one-shot"})
				return
			}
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

	// 2a. --dry-run with --with-agent WITHOUT --yes still prompts and skips when declined.
	out.Reset()
	errBuf.Reset()
	if err := metaCmd(t.Context(), c, "", "", []string{"migrate", "--dry-run", "--with-agent", "claude:fast"}, strings.NewReader("n\n"), &out, &errBuf); err != nil {
		t.Fatalf("meta migrate --dry-run decline: %v", err)
	}
	if !strings.Contains(errBuf.String(), "dry-run") || !strings.Contains(errBuf.String(), "Skipped agent-assisted migration") {
		t.Errorf("expected dry-run confirmation prompt and skip message, got:\n%s", errBuf.String())
	}
	if agentCalls != 0 || len(writeCalls) != 0 {
		t.Fatalf("declined dry-run migration should not invoke agent or save: agent=%d writes=%d", agentCalls, len(writeCalls))
	}

	// 2b. --dry-run with --with-agent --yes retries validation with error feedback and does NOT write to disk.
	out.Reset()
	errBuf.Reset()
	if err := metaCmd(t.Context(), c, "", "", []string{"migrate", "--dry-run", "--with-agent", "claude:fast", "--yes", "--json"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("meta migrate --dry-run --with-agent --yes: %v", err)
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

func TestMetaRunRoutesRemoteSessionToOwningNode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX allow command assertion")
	}

	var (
		mu         sync.Mutex
		gotListReq *protocol.ListMetaPrompts
		gotRunReq  *protocol.RunMetaPrompt
	)
	c := dialFakeDaemon(t, metaTestNode(), func(s *transport.Stream, env *protocol.Envelope) {
		switch env.Type() {
		case protocol.TypeListSess:
			_ = s.Send(protocol.TypeSessions, env.GetId(), &protocol.Sessions{
				Sessions: []*protocol.SessionInfo{
					{Id: "sess-remote", NodeId: "peer-remote"},
					{Id: "sess-old", NodeId: "peer-old"},
				},
			})
		case protocol.TypeListNodes:
			_ = s.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{
				Nodes: []*protocol.Node{
					metaTestNode(),
					{Id: "peer-remote", Name: "remote-box", Revision: protocol.RevisionMetaPrompts},
					{Id: "peer-old", Name: "old-box", Revision: protocol.RevisionMetaPrompts - 1},
				},
			})
		case protocol.TypeListMetaPrompts:
			req, _ := protocol.Body[*protocol.ListMetaPrompts](env)
			mu.Lock()
			gotListReq = req
			mu.Unlock()
			_ = s.Send(protocol.TypeMetaPrompts, env.GetId(), &protocol.MetaPrompts{
				Items: []*protocol.MetaPromptInfo{
					{
						Name:  "meta",
						Scope: "builtin",
						Args:  []*protocol.MetaPromptArg{{Name: "text", Type: "text", Rest: true}},
					},
				},
			})
		case protocol.TypeRunMetaPrompt:
			req, _ := protocol.Body[*protocol.RunMetaPrompt](env)
			mu.Lock()
			gotRunReq = req
			mu.Unlock()
			if req.GetName() == "untrusted-proj" {
				_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{
					Done: true,
					UntrustedFile: &protocol.TrustedFile{
						Root:   "/srv/repo",
						Path:   ".mako/meta-prompts/untrusted-proj.md",
						Sha256: "feedbeef",
					},
				})
				return
			}
			_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{
				Done:   true,
				Output: "ran:" + req.GetArgs(),
				Mode:   "prompt",
			})
		default:
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected " + string(env.Type())})
		}
	})

	// 1. Remote session routes ListMetaPrompts and RunMetaPrompt to peer-remote
	// without leaking local cwd, and encodes rest: true args unquoted.
	var out, errBuf bytes.Buffer
	if err := metaCmd(t.Context(), c, "", "", []string{"run", "meta", "a prompt that reviews code", "--session", "sess-remote"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("meta run remote session: %v", err)
	}
	if strings.TrimSpace(out.String()) != "ran:a prompt that reviews code" {
		t.Fatalf("stdout = %q, want %q", out.String(), "ran:a prompt that reviews code")
	}
	mu.Lock()
	if gotListReq == nil || gotListReq.GetNodeId() != "peer-remote" || gotListReq.GetSessionId() != "sess-remote" || gotListReq.GetProjectDir() != "" {
		mu.Unlock()
		t.Fatalf("unexpected ListMetaPrompts req: %+v", gotListReq)
	}
	if gotRunReq == nil || gotRunReq.GetNodeId() != "peer-remote" || gotRunReq.GetSessionId() != "sess-remote" || gotRunReq.GetProjectDir() != "" || gotRunReq.GetArgs() != "a prompt that reviews code" {
		mu.Unlock()
		t.Fatalf("unexpected RunMetaPrompt req: %+v", gotRunReq)
	}
	mu.Unlock()

	// 2. Untrusted remote project meta prompt prints AllowCommand with -node peer-remote.
	out.Reset()
	errBuf.Reset()
	err := metaCmd(t.Context(), c, "", "", []string{"run", "untrusted-proj", "--session", "sess-remote"}, strings.NewReader(""), &out, &errBuf)
	var exitErr *exitCodeError
	if !errors.As(err, &exitErr) || exitErr.code != 1 {
		t.Fatalf("untrusted remote err = %v, want exitCodeError(1)", err)
	}
	wantAllow := repotrust.AllowCommand("peer-remote", "/srv/repo/.mako/meta-prompts/untrusted-proj.md")
	if !strings.Contains(errBuf.String(), wantAllow) {
		t.Fatalf("stderr missing remote allow command %q:\n%s", wantAllow, errBuf.String())
	}

	// 3. Remote session on an outdated node is rejected by ensureRevisionSupport.
	out.Reset()
	errBuf.Reset()
	if err := metaCmd(t.Context(), c, "", "", []string{"run", "meta", "--session", "sess-old"}, strings.NewReader(""), &out, &errBuf); err == nil || !strings.Contains(err.Error(), "protocol revision") {
		t.Fatalf("old remote session err = %v, want revision gate error", err)
	}
}

func TestMetaMigrateSkipsInvalidV2Names(t *testing.T) {
	var (
		mu          sync.Mutex
		agentCalls  []string
		saveCalls   []string
		itemsToSend []*protocol.MigrationItemInfo
	)
	itemsToSend = []*protocol.MigrationItemInfo{
		{
			Kind:        "meta-prompt",
			Name:        "리뷰",
			Path:        "/home/.mako/templates/리뷰.md",
			Status:      "needs_agent",
			Original:    "Review {{target}}\n",
			Diagnostics: []string{"invalid v2 name"},
		},
		{
			Kind:        "meta-prompt",
			Name:        "_draft",
			Path:        "/home/.mako/templates/_draft.md",
			Status:      "needs_agent",
			Original:    "Draft\n",
			Diagnostics: []string{"invalid v2 name"},
		},
		{
			Kind:        "meta-prompt",
			Name:        "valid-one",
			Path:        "/home/.mako/templates/valid-one.md",
			Status:      "needs_agent",
			Original:    "```js run\nreturn 1;\n```\n",
			Diagnostics: []string{"top-level return"},
		},
	}

	c := dialFakeDaemon(t, metaTestNode(), func(s *transport.Stream, env *protocol.Envelope) {
		switch env.Type() {
		case protocol.TypeMigrateMetaPrompts:
			mu.Lock()
			items := itemsToSend
			mu.Unlock()
			_ = s.Send(protocol.TypeMetaPromptMigrationResult, env.GetId(), &protocol.MetaPromptMigrationResult{Items: items})
		case protocol.TypeRunAgentPrompt:
			req, _ := protocol.Body[*protocol.RunAgentPrompt](env)
			mu.Lock()
			agentCalls = append(agentCalls, req.GetPrompt())
			mu.Unlock()
			_ = s.Send(protocol.TypeAgentPromptResult, env.GetId(), &protocol.AgentPromptResult{
				Output: "---\ndescription: Valid\n---\nOK\n",
				Format: "text",
			})
		case protocol.TypeSaveMetaPrompt:
			req, _ := protocol.Body[*protocol.SaveMetaPrompt](env)
			mu.Lock()
			saveCalls = append(saveCalls, req.GetName())
			mu.Unlock()
			_ = s.Send(protocol.TypeMetaPromptSaved, env.GetId(), &protocol.MetaPromptSaved{
				Item: &protocol.MetaPromptInfo{Name: req.GetName(), Scope: req.GetScope(), Path: "/home/.mako/meta-prompts/" + req.GetName() + ".md"},
			})
		default:
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected " + string(env.Type())})
		}
	})

	// Mixed invalid + valid names: invalid names are skipped immediately (0 agent/save calls),
	// valid name proceeds normally.
	var out, errBuf bytes.Buffer
	if err := metaCmd(t.Context(), c, "", "", []string{"migrate", "--with-agent", "claude", "--yes", "--json"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("meta migrate invalid+valid: %v", err)
	}
	var report metaMigrateReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal report: %v\n%s", err, out.String())
	}
	if len(report.AgentResults) != 3 {
		t.Fatalf("expected 3 agent results, got %+v", report.AgentResults)
	}
	if report.AgentResults[0].Name != "리뷰" || report.AgentResults[0].Status != "skipped" || report.AgentResults[0].Attempts != 0 || !strings.Contains(report.AgentResults[0].Error, "rename") {
		t.Fatalf("unexpected invalid result[0]: %+v", report.AgentResults[0])
	}
	if report.AgentResults[1].Name != "_draft" || report.AgentResults[1].Status != "skipped" || report.AgentResults[1].Attempts != 0 {
		t.Fatalf("unexpected invalid result[1]: %+v", report.AgentResults[1])
	}
	if report.AgentResults[2].Name != "valid-one" || report.AgentResults[2].Status != "migrated" || report.AgentResults[2].Attempts != 1 {
		t.Fatalf("unexpected valid result[2]: %+v", report.AgentResults[2])
	}
	mu.Lock()
	if len(agentCalls) != 1 || !strings.Contains(agentCalls[0], "Name: valid-one") {
		mu.Unlock()
		t.Fatalf("expected agent invoked only for valid-one, got %d calls", len(agentCalls))
	}
	for _, name := range saveCalls {
		if name != "valid-one" {
			mu.Unlock()
			t.Fatalf("unexpected SaveMetaPrompt for invalid name %q", name)
		}
	}
	// Only invalid names: does not prompt or invoke agent at all.
	itemsToSend = itemsToSend[:1]
	agentCalls = nil
	saveCalls = nil
	mu.Unlock()

	out.Reset()
	errBuf.Reset()
	if err := metaCmd(t.Context(), c, "", "", []string{"migrate", "--with-agent", "claude"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("meta migrate only-invalid: %v", err)
	}
	if strings.Contains(errBuf.String(), "[y/N]") {
		t.Errorf("should not prompt when all items have invalid names:\n%s", errBuf.String())
	}
	if !strings.Contains(out.String(), "skipped") || !strings.Contains(out.String(), "rename") {
		t.Errorf("expected actionable rename guidance in output:\n%s", out.String())
	}
	if len(agentCalls) != 0 || len(saveCalls) != 0 {
		t.Fatalf("expected 0 agent/save calls, got agent=%d save=%d", len(agentCalls), len(saveCalls))
	}
}

func TestMetaCheckInvalidFilenameStemStillValidatesContent(t *testing.T) {
	dir := t.TempDir()
	validBodyFile := filepath.Join(dir, "My Draft.md")
	badBodyFile := filepath.Join(dir, "_bad_draft.md")
	if err := os.WriteFile(validBodyFile, []byte("---\ndescription: Good body\n---\nHello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badBodyFile, []byte("```js run\nreturn 1;\n```\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu        sync.Mutex
		savedReqs []*protocol.SaveMetaPrompt
	)
	c := dialFakeDaemon(t, metaTestNode(), func(s *transport.Stream, env *protocol.Envelope) {
		if env.Type() != protocol.TypeSaveMetaPrompt {
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected " + string(env.Type())})
			return
		}
		req, _ := protocol.Body[*protocol.SaveMetaPrompt](env)
		mu.Lock()
		savedReqs = append(savedReqs, req)
		mu.Unlock()
		if !metaspec.ValidName(req.GetName()) {
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "invalid name"})
			return
		}
		if strings.Contains(string(req.GetContent()), "return 1;") {
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "top-level return is not allowed in js run"})
			return
		}
		_ = s.Send(protocol.TypeMetaPromptSaved, env.GetId(), &protocol.MetaPromptSaved{
			Item: &protocol.MetaPromptInfo{Name: req.GetName(), Scope: req.GetScope()},
		})
	})

	var out, errBuf bytes.Buffer
	err := metaCmd(t.Context(), c, "", "", []string{"check", validBodyFile, badBodyFile, "--json"}, strings.NewReader(""), &out, &errBuf)
	var exitErr *exitCodeError
	if !errors.As(err, &exitErr) || exitErr.code != 1 {
		t.Fatalf("expected exitCodeError(1), got %v", err)
	}
	var report metaCheckReport
	if jerr := json.Unmarshal(out.Bytes(), &report); jerr != nil {
		t.Fatalf("unmarshal check JSON: %v\n%s", jerr, out.String())
	}
	if report.OK || len(report.Results) != 2 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if report.Results[0].OK || !strings.Contains(report.Results[0].Error, "not a valid //name") {
		t.Errorf("validBodyFile result = %+v, want invalid filename stem error", report.Results[0])
	}
	if report.Results[1].OK || !strings.Contains(report.Results[1].Error, "not a valid //name") || !strings.Contains(report.Results[1].Error, "top-level return") {
		t.Errorf("badBodyFile result = %+v, want BOTH invalid filename stem and JS syntax error", report.Results[1])
	}
	mu.Lock()
	defer mu.Unlock()
	if len(savedReqs) != 2 || savedReqs[0].GetName() != "check-file" || savedReqs[1].GetName() != "check-file" || !savedReqs[0].GetCheckOnly() || !savedReqs[1].GetCheckOnly() {
		t.Fatalf("expected SaveMetaPrompt fallback name=check-file check_only=true, got %+v", savedReqs)
	}
}

func TestParseInterleavedDashDashAndHelp(t *testing.T) {
	// 1. parseInterleaved stops flag parsing at "--" without consuming flags after "--",
	// and preserves "--" when it is the value of a preceding value flag.
	t.Run("dash-dash after positional", func(t *testing.T) {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		dryRun := fs.Bool("dry-run", false, "")
		pos, err := parseInterleaved(fs, []string{"calc", "--", "-5", "-6", "--dry-run"})
		if err != nil {
			t.Fatalf("parseInterleaved: %v", err)
		}
		if *dryRun {
			t.Fatal("dry-run after -- must not be parsed as a flag")
		}
		want := []string{"calc", "-5", "-6", "--dry-run"}
		if !reflect.DeepEqual(pos, want) {
			t.Fatalf("pos = %v, want %v", pos, want)
		}
	})

	t.Run("flag value equals dash-dash then real terminator", func(t *testing.T) {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		proj := fs.String("project", "", "")
		asJSON := fs.Bool("json", false, "")
		pos, err := parseInterleaved(fs, []string{"--project", "--", "foo", "--", "-bar", "--json"})
		if err != nil {
			t.Fatalf("parseInterleaved: %v", err)
		}
		if *proj != "--" || *asJSON {
			t.Fatalf("proj=%q asJSON=%v", *proj, *asJSON)
		}
		want := []string{"foo", "-bar", "--json"}
		if !reflect.DeepEqual(pos, want) {
			t.Fatalf("pos = %v, want %v", pos, want)
		}
	})

	// 2. End-to-end `meta run calc -- -5` passes "-5" as positional arg.
	var gotArgs string
	c := dialFakeDaemon(t, metaTestNode(), func(s *transport.Stream, env *protocol.Envelope) {
		switch env.Type() {
		case protocol.TypeListMetaPrompts:
			_ = s.Send(protocol.TypeMetaPrompts, env.GetId(), &protocol.MetaPrompts{
				Items: []*protocol.MetaPromptInfo{{Name: "calc", Scope: "user", Args: []*protocol.MetaPromptArg{{Name: "n", Type: "integer"}}}},
			})
		case protocol.TypeRunMetaPrompt:
			req, _ := protocol.Body[*protocol.RunMetaPrompt](env)
			gotArgs = req.GetArgs()
			_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{Done: true, Output: "ok"})
		default:
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected " + string(env.Type())})
		}
	})
	var out, errBuf bytes.Buffer
	if err := metaCmd(t.Context(), c, "", "", []string{"run", "calc", "--", "-5"}, strings.NewReader(""), &out, &errBuf); err != nil {
		t.Fatalf("meta run calc -- -5: %v", err)
	}
	if gotArgs != "-5" {
		t.Fatalf("gotArgs = %q, want %q", gotArgs, "-5")
	}

	// 3. -h and --help on every meta subcommand and plugins migrate exit 0 (nil error)
	// and write usage without making any daemon RPCs.
	noRPCClient := dialFakeDaemon(t, metaTestNode(), func(s *transport.Stream, env *protocol.Envelope) {
		t.Errorf("unexpected RPC %s on --help", env.Type())
		_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected"})
	})
	for _, sub := range []string{"list", "show", "check", "run", "migrate"} {
		for _, helpFlag := range []string{"-h", "--help"} {
			out.Reset()
			errBuf.Reset()
			if err := metaCmd(t.Context(), noRPCClient, "", "", []string{sub, helpFlag}, strings.NewReader(""), &out, &errBuf); err != nil {
				t.Errorf("meta %s %s returned error: %v", sub, helpFlag, err)
			}
			if !strings.Contains(out.String(), "Usage: mako meta") {
				t.Errorf("meta %s %s missing usage:\n%s", sub, helpFlag, out.String())
			}
		}
	}
	for _, helpFlag := range []string{"-h", "--help"} {
		out.Reset()
		errBuf.Reset()
		if err := migratePluginsCmd(t.Context(), noRPCClient, "", []string{helpFlag}, &out, &errBuf); err != nil {
			t.Errorf("plugins migrate %s returned error: %v", helpFlag, err)
		}
		if !strings.Contains(out.String(), "Usage: mako plugins migrate") {
			t.Errorf("plugins migrate %s missing usage:\n%s", helpFlag, out.String())
		}
	}
}

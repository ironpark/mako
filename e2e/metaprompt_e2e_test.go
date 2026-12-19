package e2e_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Mako E2E",
			"GIT_AUTHOR_EMAIL=e2e@mako.test",
			"GIT_COMMITTER_NAME=Mako E2E",
			"GIT_COMMITTER_EMAIL=e2e@mako.test",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello mako e2e\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial commit")
	return dir
}

func TestMetaPromptE2EDaemonAndClient(t *testing.T) {
	env := newTestEnv(t, func(o *testConfigOpts) {
		o.NodeID = "mp-e2e-node"
		o.Name = "mp-e2e-daemon"
	})
	d := startDaemon(t, env)
	c := d.dial(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	repoDir := initTestGitRepo(t)

	t.Run("shared_js_run_scope_and_crud", func(t *testing.T) {
		src := `---
description: Shared scope arithmetic and formatting
tags: [e2e, scripting]
args:
  - name: target
    type: file
    required: true
  - name: files
    type: files
    default: "a.go,b.go"
---
` + "```js run\n" +
			"const prefix = \"TARGET:\";\n" +
			"const count = files.length;\n" +
			"function label(x) { return prefix + x + \"(\" + count + \")\"; }\n" +
			"```\n" +
			"Header={{label(target)}} List={{files}}\n" +
			"```js\n" +
			"return \"Summary=\" + prefix + count;\n" +
			"```\n"

		saved, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
			Name:    "shared-scope",
			Scope:   "user",
			Content: []byte(src),
		})
		if err != nil {
			t.Fatalf("SaveMetaPrompt: %v", err)
		}
		if saved.GetItem().GetName() != "shared-scope" || saved.GetItem().GetScope() != "user" {
			t.Fatalf("unexpected saved item: %+v", saved.GetItem())
		}

		// Verify ListMetaPrompts includes user item and builtins (meta, migrate, plugin).
		list, err := c.ListMetaPrompts(ctx, &protocol.ListMetaPrompts{
			ProjectDir:     repoDir,
			IncludeContent: true,
		})
		if err != nil {
			t.Fatalf("ListMetaPrompts: %v", err)
		}
		found := map[string]string{}
		for _, it := range list.GetItems() {
			found[it.GetName()] = it.GetScope()
		}
		if found["shared-scope"] != "user" || found["meta"] != "builtin" || found["migrate"] != "builtin" || found["plugin"] != "builtin" {
			t.Fatalf("unexpected resolved scopes: %+v", found)
		}

		ev, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
			Name:       "shared-scope",
			ProjectDir: repoDir,
			Args:       "main.go files=x.go,y.go,z.go",
		}, nil)
		if err != nil {
			t.Fatalf("RunMetaPrompt(shared-scope): %v", err)
		}
		if !ev.GetDone() || ev.GetMode() != "prompt" {
			t.Fatalf("unexpected final event: %+v", ev)
		}
		out := ev.GetOutput()
		for _, want := range []string{"Header=TARGET:main.go(3)", "List=x.go, y.go, z.go", "Summary=TARGET:3"} {
			if !strings.Contains(out, want) {
				t.Fatalf("output missing %q:\n%s", want, out)
			}
		}

		// Delete cleans up user item.
		if _, err := c.DeleteMetaPrompt(ctx, &protocol.DeleteMetaPrompt{
			Name:  "shared-scope",
			Scope: "user",
		}); err != nil {
			t.Fatalf("DeleteMetaPrompt: %v", err)
		}
	})

	t.Run("use_composition_and_three_tier_resolution", func(t *testing.T) {
		// Save user-level child and parent that composes child via {@use}.
		userChild := "---\ndescription: User helper\nargs:\n  - name: item\n    type: string\n    required: true\n---\nUSER-HELPER({{item}})"
		if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
			Name:    "helper-item",
			Scope:   "user",
			Content: []byte(userChild),
			Replace: true,
		}); err != nil {
			t.Fatalf("SaveMetaPrompt(user helper-item): %v", err)
		}

		parentSrc := "---\ndescription: Parent composer\nargs:\n  - name: subject\n    type: string\n    required: true\n---\nTOP: {@use helper-item item=subject} | BUILTIN: {@use migrate kind=\"meta-prompt\" target=subject}"
		if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
			Name:    "compose-parent",
			Scope:   "user",
			Content: []byte(parentSrc),
			Replace: true,
		}); err != nil {
			t.Fatalf("SaveMetaPrompt(compose-parent): %v", err)
		}

		// Without project override, {@use helper-item} resolves to user scope.
		ev1, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
			Name:       "compose-parent",
			ProjectDir: repoDir,
			Args:       "alpha",
		}, nil)
		if err != nil {
			t.Fatalf("RunMetaPrompt(compose-parent user): %v", err)
		}
		if !strings.Contains(ev1.GetOutput(), "TOP: USER-HELPER(alpha)") {
			t.Fatalf("expected user helper output, got:\n%s", ev1.GetOutput())
		}
		if !strings.Contains(ev1.GetOutput(), "Focus specifically on target: `alpha`.") {
			t.Fatalf("expected builtin migrate output via {@use}, got:\n%s", ev1.GetOutput())
		}

		// Add a static project-scoped override for helper-item (project > user).
		projChild := "---\ndescription: Project helper override\nargs:\n  - name: item\n    type: string\n    required: true\n---\nPROJECT-HELPER({{item}})"
		projMetaDir := filepath.Join(repoDir, ".mako", "meta-prompts")
		if err := os.MkdirAll(projMetaDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projMetaDir, "helper-item.md"), []byte(projChild), 0o644); err != nil {
			t.Fatal(err)
		}

		ev2, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
			Name:       "compose-parent",
			ProjectDir: repoDir,
			Args:       "beta",
		}, nil)
		if err != nil {
			t.Fatalf("RunMetaPrompt(compose-parent project override): %v", err)
		}
		if !strings.Contains(ev2.GetOutput(), "TOP: PROJECT-HELPER(beta)") {
			t.Fatalf("expected project override helper output, got:\n%s", ev2.GetOutput())
		}

		// Verify shadowed listing exposes both project winner and shadowed user item.
		shadowed, err := c.ListMetaPrompts(ctx, &protocol.ListMetaPrompts{
			ProjectDir:      repoDir,
			IncludeShadowed: true,
		})
		if err != nil {
			t.Fatalf("ListMetaPrompts(IncludeShadowed): %v", err)
		}
		var sawProjWinner, sawUserShadowed bool
		for _, it := range shadowed.GetItems() {
			if it.GetName() != "helper-item" {
				continue
			}
			if it.GetScope() == "project" && it.GetShadowedBy() == "" {
				sawProjWinner = true
			}
			if it.GetScope() == "user" && it.GetShadowedBy() == "project" {
				sawUserShadowed = true
			}
		}
		if !sawProjWinner || !sawUserShadowed {
			t.Fatalf("expected project winner & user shadowed_by=project, got %+v", shadowed.GetItems())
		}
	})

	t.Run("workflow_mode_and_streaming_status_frames", func(t *testing.T) {
		cleanRepoDir := initTestGitRepo(t)
		workflowSrc := `---
description: Streaming workflow meta prompt
mode: workflow
tags: [workflow, status]
---
` + "```js run\n" +
			"mako.status(\"step 1: inspecting git\");\n" +
			"const st = await mako.git.status();\n" +
			"mako.status(\"step 2: reading README\");\n" +
			"const readme = (await mako.fs.read(\"README.md\")).trim();\n" +
			"mako.status(\"step 3: done\");\n" +
			"```\n" +
			"branch={{st.branch}} clean={{st.clean}} readme={{readme}}"

		if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
			Name:    "repo-check-wf",
			Scope:   "user",
			Content: []byte(workflowSrc),
			Replace: true,
		}); err != nil {
			t.Fatalf("SaveMetaPrompt(repo-check-wf): %v", err)
		}

		var progress []string
		ev, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
			Name:       "repo-check-wf",
			ProjectDir: cleanRepoDir,
		}, func(frame *protocol.MetaPromptEvent) {
			if !frame.GetDone() && frame.GetMessage() != "" {
				progress = append(progress, frame.GetMessage())
			}
		})
		if err != nil {
			t.Fatalf("RunMetaPrompt(repo-check-wf): %v", err)
		}
		if !ev.GetDone() {
			t.Fatal("expected final event Done=true")
		}
		if ev.GetMode() != "workflow" {
			t.Fatalf("mode = %q, want workflow", ev.GetMode())
		}
		wantProgress := []string{"step 1: inspecting git", "step 2: reading README", "step 3: done"}
		if !slices.Equal(progress, wantProgress) {
			t.Fatalf("streamed status frames = %v, want %v", progress, wantProgress)
		}
		if got := strings.TrimSpace(ev.GetOutput()); got != "branch=main clean=true readme=hello mako e2e" {
			t.Fatalf("workflow output = %q", got)
		}
	})

	t.Run("project_repotrust_gate_static_vs_scripted", func(t *testing.T) {
		projMetaDir := filepath.Join(repoDir, ".mako", "meta-prompts")
		if err := os.MkdirAll(projMetaDir, 0o755); err != nil {
			t.Fatal(err)
		}

		// 1. Pure static project meta prompt runs without trust approval.
		staticSrc := "---\ndescription: Static project prompt\nargs:\n  - name: msg\n    type: string\n    required: true\n---\nSTATIC: {{msg}}"
		if err := os.WriteFile(filepath.Join(projMetaDir, "proj-static.md"), []byte(staticSrc), 0o644); err != nil {
			t.Fatal(err)
		}
		staticEv, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
			Name:       "proj-static",
			ProjectDir: repoDir,
			Args:       "no-trust-needed",
		}, nil)
		if err != nil {
			t.Fatalf("RunMetaPrompt(proj-static): %v", err)
		}
		if staticEv.GetUntrustedFile() != nil {
			t.Fatalf("static project prompt unexpectedly required trust: %+v", staticEv.GetUntrustedFile())
		}
		if strings.TrimSpace(staticEv.GetOutput()) != "STATIC: no-trust-needed" {
			t.Fatalf("proj-static output = %q", staticEv.GetOutput())
		}

		// 2. Scripted project meta prompt is blocked until trusted (even in DryRun).
		scriptedSrc := "---\ndescription: Scripted project prompt\n---\n```js run\nconst st = await mako.git.status();\n```\nTRUSTED-BRANCH={{st.branch}}"
		if err := os.WriteFile(filepath.Join(projMetaDir, "proj-scripted.md"), []byte(scriptedSrc), 0o644); err != nil {
			t.Fatal(err)
		}

		untrustedEv, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
			Name:       "proj-scripted",
			ProjectDir: repoDir,
			DryRun:     true,
		}, nil)
		if err != nil {
			t.Fatalf("RunMetaPrompt(proj-scripted untrusted): %v", err)
		}
		tf := untrustedEv.GetUntrustedFile()
		if tf == nil || tf.GetTrusted() || tf.GetSha256() == "" || tf.GetPath() != ".mako/meta-prompts/proj-scripted.md" {
			t.Fatalf("expected UntrustedFile for proj-scripted, got %+v", untrustedEv)
		}

		// 3. Approve via RepoTrustAllow using the exact reported path and sha256.
		absFile := filepath.Join(tf.GetRoot(), filepath.FromSlash(tf.GetPath()))
		if _, err := c.RepoTrust(ctx, &protocol.RepoTrust{
			Op:     protocol.RepoTrustAllow,
			Path:   absFile,
			Sha256: tf.GetSha256(),
		}); err != nil {
			t.Fatalf("RepoTrustAllow: %v", err)
		}

		// 4. Execution now succeeds.
		trustedEv, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
			Name:       "proj-scripted",
			ProjectDir: repoDir,
		}, nil)
		if err != nil {
			t.Fatalf("RunMetaPrompt(proj-scripted trusted): %v", err)
		}
		if trustedEv.GetUntrustedFile() != nil {
			t.Fatalf("expected trusted execution, got UntrustedFile: %+v", trustedEv.GetUntrustedFile())
		}
		if strings.TrimSpace(trustedEv.GetOutput()) != "TRUSTED-BRANCH=main" {
			t.Fatalf("proj-scripted output = %q, want TRUSTED-BRANCH=main", trustedEv.GetOutput())
		}
	})

	t.Run("dry_run_returns_stubbed_trace_and_live_reads", func(t *testing.T) {
		drySrc := `---
description: Dry-run trace check
---
` + "```js run\n" +
			"mako.status(\"dry-run starting\");\n" +
			"const st = await mako.git.status();\n" +
			"const ans = await mako.ask(\"claude\", \"summarize diff\");\n" +
			"const child = await mako.spawn(\"claude:fast\", \"worker task\");\n" +
			"const pick = await mako.decide.choice(\"state\", [\"ship\", \"hold\"]);\n" +
			"const toolRes = await mako.tool(\"demo/check\", { strict: true });\n" +
			"```\n" +
			"branch={{st.branch}} ask={{ans}} spawned={{child.sessionId}} pick={{pick}} tool={{toolRes.dryRun}}"

		ev, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
			Name:       "dry-preview",
			ProjectDir: repoDir,
			Source:     []byte(drySrc),
			DryRun:     true,
		}, nil)
		if err != nil {
			t.Fatalf("RunMetaPrompt(dry-run): %v", err)
		}
		if !ev.GetDone() {
			t.Fatal("expected Done=true")
		}
		out := strings.TrimSpace(ev.GetOutput())
		for _, want := range []string{"branch=main", "ask=[dry-run ask]", "spawned=dry-run-session", "pick=ship", "tool=true"} {
			if !strings.Contains(out, want) {
				t.Fatalf("dry-run output missing %q:\n%s", want, out)
			}
		}

		traceByMethod := map[string]*protocol.MetaPromptTrace{}
		for _, tr := range ev.GetTrace() {
			traceByMethod[tr.GetMethod()] = tr
		}
		if tr := traceByMethod["mako.git.status"]; tr == nil || tr.GetStubbed() {
			t.Fatalf("expected live (stubbed=false) trace for mako.git.status, got %+v", traceByMethod)
		}
		for _, method := range []string{"mako.ask", "mako.spawn", "mako.decide", "mako.tool"} {
			tr := traceByMethod[method]
			if tr == nil || !tr.GetStubbed() {
				t.Fatalf("expected stubbed=true trace for %s, got %+v", method, traceByMethod)
			}
		}
	})

	d.stop(t)
}

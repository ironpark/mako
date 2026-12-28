//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/metaprompt"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func initMetaPromptTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Mako Test",
			"GIT_AUTHOR_EMAIL=test@mako.local",
			"GIT_COMMITTER_NAME=Mako Test",
			"GIT_COMMITTER_EMAIL=test@mako.local",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "code.go"), []byte("package sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial commit")
	return dir
}

func startTestMetaPromptDaemon(t *testing.T, mutate func(*config.Config)) (*Daemon, *client.Client) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.P2P.Disabled = true
	cfg.Discovery = config.Discovery{}
	if mutate != nil {
		mutate(cfg)
	}
	d := New(cfg, slog.New(slog.DiscardHandler))
	dctx, dcancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(dctx) }()
	t.Cleanup(func() {
		dcancel()
		<-done
	})
	select {
	case <-d.Ready():
	case err := <-done:
		t.Fatalf("daemon exited before ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not become ready")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	c, err := client.Dial(ctx, d.Socket())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return d, c
}

func TestMetaPromptsThreeTierResolutionAndCRUD(t *testing.T) {
	repo := initMetaPromptTestRepo(t)
	d, c := startTestMetaPromptDaemon(t, nil)
	ctx := t.Context()

	// Seed a user-scoped override of "meta" (builtin) and a user-scoped "review".
	userReview := "---\ndescription: User review\ntags: [review]\n---\nUser review body\n"
	if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
		Scope:   "user",
		Name:    "review",
		Content: []byte(userReview),
	}); err != nil {
		t.Fatalf("SaveMetaPrompt user review: %v", err)
	}
	// Saving over builtin without replace must fail.
	if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
		Scope:   "user",
		Name:    metaprompt.MetaName,
		Content: []byte("Custom meta"),
	}); err == nil {
		t.Fatal("expected error saving over builtin without replace")
	}
	// Saving over builtin with replace succeeds.
	if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
		Scope:   "user",
		Name:    metaprompt.MetaName,
		Content: []byte("---\ndescription: User meta override\n---\nCustom meta\n"),
		Replace: true,
	}); err != nil {
		t.Fatalf("SaveMetaPrompt override builtin: %v", err)
	}

	// check_only validates without touching disk.
	if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
		Scope:     "user",
		Name:      "only-checked",
		Content:   []byte("```js\nconst = ;\n```\n"),
		CheckOnly: true,
	}); err == nil {
		t.Fatal("expected JS syntax error in check_only")
	}
	saved, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
		Scope:     "user",
		Name:      "only-checked",
		Content:   []byte("---\ndescription: Valid check\n---\nHello {{agent}}\n"),
		CheckOnly: true,
	})
	if err != nil || saved.GetItem().GetDescription() != "Valid check" {
		t.Fatalf("check_only valid: %v %+v", err, saved)
	}
	if _, err := os.Stat(filepath.Join(d.metaPromptsDir(), "only-checked.md")); !os.IsNotExist(err) {
		t.Fatalf("check_only should not write to disk, err=%v", err)
	}

	// Add a project-scoped "review" that shadows user "review".
	projReview := "---\ndescription: Project review\ntags: [project]\n---\nProject review body\n"
	projDir := filepath.Join(repo, ".mako", "meta-prompts")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "review.md"), []byte(projReview), 0o644); err != nil {
		t.Fatal(err)
	}

	// List without shadowed: project wins over user; user wins over builtin.
	list, err := c.ListMetaPrompts(ctx, &protocol.ListMetaPrompts{
		ProjectDir:     repo,
		IncludeContent: true,
	})
	if err != nil {
		t.Fatalf("ListMetaPrompts: %v", err)
	}
	byName := map[string]*protocol.MetaPromptInfo{}
	for _, it := range list.GetItems() {
		byName[it.GetName()] = it
	}
	if got := byName["review"]; got == nil || got.GetScope() != "project" || string(got.GetContent()) != projReview || got.GetNeedsTrust() || !got.GetTrusted() {
		t.Fatalf("winning review = %+v", got)
	}
	if got := byName[metaprompt.MetaName]; got == nil || got.GetScope() != "user" || !got.GetOverridesBuiltin() {
		t.Fatalf("winning meta = %+v", got)
	}
	if got := byName[metaprompt.PluginName]; got == nil || got.GetScope() != "builtin" {
		t.Fatalf("builtin plugin = %+v", got)
	}

	// List with include_shadowed returns shadowed lower tiers with ShadowedBy set.
	listAll, err := c.ListMetaPrompts(ctx, &protocol.ListMetaPrompts{
		ProjectDir:      repo,
		IncludeShadowed: true,
	})
	if err != nil {
		t.Fatalf("ListMetaPrompts include_shadowed: %v", err)
	}
	var foundShadowedUserReview, foundShadowedBuiltinMeta bool
	for _, it := range listAll.GetItems() {
		if it.GetName() == "review" && it.GetScope() == "user" && it.GetShadowedBy() == "project" {
			foundShadowedUserReview = true
		}
		if it.GetName() == metaprompt.MetaName && it.GetScope() == "builtin" && it.GetShadowedBy() == "user" {
			foundShadowedBuiltinMeta = true
		}
	}
	if !foundShadowedUserReview || !foundShadowedBuiltinMeta {
		t.Fatalf("missing shadowed entries: userReview=%v builtinMeta=%v", foundShadowedUserReview, foundShadowedBuiltinMeta)
	}

	// Delete project review -> user review now wins.
	if _, err := c.DeleteMetaPrompt(ctx, &protocol.DeleteMetaPrompt{
		ProjectDir: repo,
		Scope:      "project",
		Name:       "review",
	}); err != nil {
		t.Fatalf("DeleteMetaPrompt project review: %v", err)
	}
	ev, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		ProjectDir: repo,
		Name:       "review",
	}, nil)
	if err != nil || ev.GetOutput() != "User review body" {
		t.Fatalf("RunMetaPrompt after project delete: output=%q err=%v", ev.GetOutput(), err)
	}

	// Deleting builtin is rejected.
	if _, err := c.DeleteMetaPrompt(ctx, &protocol.DeleteMetaPrompt{
		Scope: "builtin",
		Name:  metaprompt.PluginName,
	}); err == nil {
		t.Fatal("expected error deleting builtin")
	}
}

func TestMetaPromptsRepoTrustGateAndLinkedWorktree(t *testing.T) {
	repo := initMetaPromptTestRepo(t)
	wtPath := filepath.Join(t.TempDir(), "wt1")
	cmd := exec.Command("git", "worktree", "add", "-b", "wt-branch", wtPath)
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}

	_, c := startTestMetaPromptDaemon(t, nil)
	ctx := t.Context()

	projDir := filepath.Join(repo, ".mako", "meta-prompts")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Static project meta prompt in main checkout runs without trust (normal and dry-run).
	if err := os.WriteFile(filepath.Join(projDir, "static-mp.md"), []byte("---\nargs: [{name: who}]\n---\nHi {{who}}!\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{false, true} {
		ev, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
			ProjectDir: repo,
			Name:       "static-mp",
			Args:       "Mako",
			DryRun:     dry,
		}, nil)
		if err != nil || ev.GetUntrustedFile() != nil || ev.GetOutput() != "Hi Mako!" {
			t.Fatalf("static dry=%v: ev=%+v err=%v", dry, ev, err)
		}
	}

	// 2. Dynamic project meta prompt in main checkout is blocked BOTH when dry_run=false AND dry_run=true!
	dynPath := filepath.Join(projDir, "dyn.md")
	dynContent := []byte("```js\nconst st = await mako.git.status();\nreturn 'branch:' + st.branch;\n```\n")
	if err := os.WriteFile(dynPath, dynContent, 0o644); err != nil {
		t.Fatal(err)
	}
	var tf *protocol.TrustedFile
	for _, dry := range []bool{false, true} {
		var statusSeen bool
		ev, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
			ProjectDir: repo,
			Name:       "dyn",
			DryRun:     dry,
		}, func(*protocol.MetaPromptEvent) { statusSeen = true })
		if err != nil {
			t.Fatalf("untrusted dyn dry=%v returned error instead of UntrustedFile: %v", dry, err)
		}
		if statusSeen {
			t.Fatalf("untrusted dyn dry=%v emitted status frame (JS ran!)", dry)
		}
		if ev.GetUntrustedFile() == nil || ev.GetOutput() != "" || ev.GetUntrustedFile().GetTrusted() {
			t.Fatalf("untrusted dyn dry=%v: expected UntrustedFile, got %+v", dry, ev)
		}
		tf = ev.GetUntrustedFile()
	}

	// 3. Trust via standard RepoTrustAllow RPC using the exact path/sha256 from UntrustedFile.
	trustPath := filepath.Join(tf.GetRoot(), filepath.FromSlash(tf.GetPath()))
	if _, err := c.RepoTrust(ctx, &protocol.RepoTrust{
		Op:     protocol.RepoTrustAllow,
		Path:   trustPath,
		Sha256: tf.GetSha256(),
	}); err != nil {
		t.Fatalf("RepoTrustAllow: %v", err)
	}

	ev, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		ProjectDir: repo,
		Name:       "dyn",
	}, nil)
	if err != nil || ev.GetUntrustedFile() != nil || ev.GetOutput() != "branch:main" {
		t.Fatalf("trusted dyn from main checkout: ev=%+v err=%v", ev, err)
	}

	// 3b. Linked worktree has its OWN .mako/meta-prompts/wt-dyn.md (does NOT exist in main checkout).
	wtProjDir := filepath.Join(wtPath, ".mako", "meta-prompts")
	if err := os.MkdirAll(wtProjDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wtDynPath := filepath.Join(wtProjDir, "wt-dyn.md")
	wtDynContent := []byte("```js\nconst st = await mako.git.status();\nreturn 'wt:' + st.branch;\n```\n")
	if err := os.WriteFile(wtDynPath, wtDynContent, 0o644); err != nil {
		t.Fatal(err)
	}
	wtEv, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		ProjectDir: wtPath,
		Name:       "wt-dyn",
	}, nil)
	if err != nil || wtEv.GetUntrustedFile() == nil || wtEv.GetOutput() != "" {
		t.Fatalf("untrusted wt-dyn: ev=%+v err=%v", wtEv, err)
	}
	realWT, _ := filepath.EvalSymlinks(wtPath)
	wtTF := wtEv.GetUntrustedFile()
	if wtTF.GetRoot() != realWT || wtTF.GetPath() != ".mako/meta-prompts/wt-dyn.md" {
		t.Fatalf("wt-dyn UntrustedFile root/path = (%q, %q), want (%q, .mako/meta-prompts/wt-dyn.md)", wtTF.GetRoot(), wtTF.GetPath(), realWT)
	}
	// Trust wt-dyn via RepoTrustAllow and verify it runs in the linked worktree.
	wtTrustPath := filepath.Join(wtTF.GetRoot(), filepath.FromSlash(wtTF.GetPath()))
	if _, err := c.RepoTrust(ctx, &protocol.RepoTrust{
		Op:     protocol.RepoTrustAllow,
		Path:   wtTrustPath,
		Sha256: wtTF.GetSha256(),
	}); err != nil {
		t.Fatalf("RepoTrustAllow wt-dyn: %v", err)
	}
	wtEv, err = c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		ProjectDir: wtPath,
		Name:       "wt-dyn",
	}, nil)
	if err != nil || wtEv.GetUntrustedFile() != nil || wtEv.GetOutput() != "wt:wt-branch" {
		t.Fatalf("trusted wt-dyn: ev=%+v err=%v", wtEv, err)
	}

	// 3c. SaveMetaPrompt(scope="project", projectDir=wtPath) writes into wtPath/.mako/meta-prompts/ and auto-trusts it!
	wtSavedSrc := []byte("```js\nconst st = await mako.git.status();\nreturn 'saved:' + st.branch;\n```\n")
	savedWT, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
		Scope:      "project",
		ProjectDir: wtPath,
		Name:       "wt-saved",
		Content:    wtSavedSrc,
	})
	if err != nil {
		t.Fatalf("SaveMetaPrompt in linked worktree: %v", err)
	}
	wantWTSavedPath := filepath.Join(realWT, ".mako", "meta-prompts", "wt-saved.md")
	if savedWT.GetItem().GetPath() != wantWTSavedPath || !savedWT.GetItem().GetTrusted() {
		t.Fatalf("savedWT item = %+v, want path %q trusted=true", savedWT.GetItem(), wantWTSavedPath)
	}
	if _, err := os.Stat(filepath.Join(projDir, "wt-saved.md")); !os.IsNotExist(err) {
		t.Fatalf("linked worktree SaveMetaPrompt leaked into main checkout: err=%v", err)
	}
	wtRunSaved, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		ProjectDir: wtPath,
		Name:       "wt-saved",
	}, nil)
	if err != nil || wtRunSaved.GetUntrustedFile() != nil || wtRunSaved.GetOutput() != "saved:wt-branch" {
		t.Fatalf("running auto-trusted wt-saved: ev=%+v err=%v", wtRunSaved, err)
	}

	// 4. Tampering with the file on disk invalidates trust immediately!
	if err := os.WriteFile(dynPath, []byte("```js\nreturn 'tampered';\n```\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ev, err = c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		ProjectDir: repo,
		Name:       "dyn",
	}, nil)
	if err != nil || ev.GetUntrustedFile() == nil || ev.GetOutput() != "" {
		t.Fatalf("tampered dyn should be blocked: ev=%+v err=%v", ev, err)
	}

	// 5. Nested {@use} targeting an untrusted project meta prompt is blocked (both normal and dry-run),
	//    including 2+ levels deep!
	nestedPath := filepath.Join(projDir, "nested-secret.md")
	if err := os.WriteFile(nestedPath, []byte("```js\nreturn 'secret-ran';\n```\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	midPath := filepath.Join(projDir, "nested-mid.md")
	if err := os.WriteFile(midPath, []byte("Mid:{@use nested-secret}"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Trust nested-mid so execution reaches nested-secret two levels deep.
	midShow, err := c.RepoTrust(ctx, &protocol.RepoTrust{Op: protocol.RepoTrustShow, Path: midPath})
	if err != nil || len(midShow.GetFiles()) != 1 {
		t.Fatalf("RepoTrustShow nested-mid: %+v err=%v", midShow, err)
	}
	if _, err := c.RepoTrust(ctx, &protocol.RepoTrust{
		Op:     protocol.RepoTrustAllow,
		Path:   midPath,
		Sha256: midShow.GetFiles()[0].GetSha256(),
	}); err != nil {
		t.Fatalf("RepoTrustAllow nested-mid: %v", err)
	}

	callerSrc := []byte("Before {@use nested-mid} After")
	for _, dry := range []bool{false, true} {
		ev, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
			ProjectDir: repo,
			Name:       "caller",
			Source:     callerSrc,
			DryRun:     dry,
		}, nil)
		if err != nil {
			t.Fatalf("nested untrusted dry=%v error: %v", dry, err)
		}
		if ev.GetUntrustedFile() == nil || ev.GetUntrustedFile().GetPath() != ".mako/meta-prompts/nested-secret.md" {
			t.Fatalf("nested untrusted dry=%v: expected UntrustedFile for nested-secret, got %+v", dry, ev)
		}
		if strings.Contains(ev.GetOutput(), "secret-ran") {
			t.Fatalf("nested untrusted JS executed!")
		}
	}

	// 5b. Swallowing an untrusted nested error in JS try/catch and throwing a different error
	//     must NOT falsely return UntrustedFile!
	swallowSrc := []byte("```js\ntry { await mako.use('nested-secret'); } catch (e) {}\nthrow new Error('unrelated-failure');\n```\n")
	evSwallow, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		ProjectDir: repo,
		Name:       "swallow-caller",
		Source:     swallowSrc,
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "unrelated-failure") {
		t.Fatalf("swallowed untrusted error: expected unrelated-failure error, got ev=%+v err=%v", evSwallow, err)
	}
	if evSwallow.GetUntrustedFile() != nil {
		t.Fatalf("swallowed untrusted error leaked UntrustedFile: %+v", evSwallow.GetUntrustedFile())
	}

	// Trust nested-secret and re-run: succeeds!
	evNeed, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{ProjectDir: repo, Name: "caller", Source: callerSrc}, nil)
	if err != nil || evNeed.GetUntrustedFile() == nil {
		t.Fatalf("expected UntrustedFile before trusting nested-secret: ev=%+v err=%v", evNeed, err)
	}
	if _, err := c.RepoTrust(ctx, &protocol.RepoTrust{
		Op:     protocol.RepoTrustAllow,
		Path:   filepath.Join(evNeed.GetUntrustedFile().GetRoot(), filepath.FromSlash(evNeed.GetUntrustedFile().GetPath())),
		Sha256: evNeed.GetUntrustedFile().GetSha256(),
	}); err != nil {
		t.Fatalf("RepoTrustAllow nested: %v", err)
	}
	ev, err = c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		ProjectDir: repo,
		Name:       "caller",
		Source:     callerSrc,
	}, nil)
	if err != nil || ev.GetUntrustedFile() != nil || ev.GetOutput() != "Before Mid:secret-ran After" {
		t.Fatalf("trusted nested caller: ev=%+v err=%v", ev, err)
	}

	// 6. Symlink escaping repo root is rejected!
	outside := filepath.Join(t.TempDir(), "escape.md")
	if err := os.WriteFile(outside, []byte("escaped content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(projDir, "escape.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		ProjectDir: repo,
		Name:       "escape",
	}, nil); err == nil {
		t.Fatal("expected error reading symlink escaping repo root")
	}
}

func TestMetaPromptsStreamingStatusAndCancel(t *testing.T) {
	_, c := startTestMetaPromptDaemon(t, nil)

	// 1. Streaming mako.status frames arrive before Done=true.
	var statuses []string
	ev, err := c.RunMetaPrompt(t.Context(), &protocol.RunMetaPrompt{
		Name: "stream-test",
		Source: []byte("```js run\n" +
			"mako.status('step 1');\n" +
			"mako.status('step 2');\n" +
			"```\n" +
			"Finished.\n"),
	}, func(e *protocol.MetaPromptEvent) {
		statuses = append(statuses, e.GetMessage())
	})
	if err != nil {
		t.Fatalf("RunMetaPrompt stream-test: %v", err)
	}
	if !slices.Equal(statuses, []string{"step 1", "step 2"}) {
		t.Fatalf("statuses = %v, want [step 1 step 2]", statuses)
	}
	if ev.GetOutput() != "Finished." || ev.GetMode() != "prompt" {
		t.Fatalf("final ev = %+v", ev)
	}

	// 2. Client context cancellation immediately cancels an in-flight script.
	runCtx, runCancel := context.WithCancel(t.Context())
	defer runCancel()
	started := make(chan struct{}, 1)
	errCh := make(chan error, 1)
	go func() {
		_, err := c.RunMetaPrompt(runCtx, &protocol.RunMetaPrompt{
			Name: "hang-test",
			Source: []byte("```js run\n" +
				"mako.status('running');\n" +
				"await new Promise(resolve => setTimeout(resolve, 60000));\n" +
				"```\nDone\n"),
		}, func(e *protocol.MetaPromptEvent) {
			if e.GetMessage() == "running" {
				select {
				case started <- struct{}{}:
				default:
				}
			}
		})
		errCh <- err
	}()
	select {
	case <-started:
	case err := <-errCh:
		t.Fatalf("script exited before status: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("script never emitted running status")
	}
	runCancel()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected cancellation error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight meta prompt did not cancel promptly after client hangup")
	}
}

func TestMetaPromptsHostGitFSPluginToolDryRunAndEvents(t *testing.T) {
	repo := initMetaPromptTestRepo(t)
	// Modify hello.txt for git status + diff.
	if err := os.WriteFile(filepath.Join(repo, "hello.txt"), []byte("hello world\nsecond line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	off := false
	on := true
	d, c := startTestMetaPromptDaemon(t, func(cfg *config.Config) {
		cfg.Agents = map[string]agentspec.Agent{
			"claude": {
				Command:         []string{exe},
				Enabled:         &on,
				AllowMetaPrompt: &off,
				Profiles: []agentspec.Profile{
					{Name: "manual-only", AllowMetaPrompt: &off},
					{Name: "auto", AllowMetaPrompt: &on},
				},
			},
		}
	})

	// Install a Plugin API v2 plugin that contributes a tool AND subscribes to meta.* events!
	pDir := filepath.Join(d.dir, "plugins", "metatest")
	if err := os.MkdirAll(pDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `id = "metatest"
version = "1.0.0"
publisher = "local"
api = 2
entry = "main.js"
permissions = ["storage"]

[[contributes.tool]]
id = "greet"
description = "Return a greeting object"
scope = "global"
[contributes.tool.params]
who = { type = "string", required = true, description = "Name" }

[[contributes.tool]]
id = "events"
description = "Return recorded meta.* events"
scope = "global"

[[contributes.events]]
id = "meta-watch"
wake = true
topics = ["meta.*"]
`
	mainJS := `let mako;
async function record(entry) {
  const cur = await mako.storage.getItem({ key: "events" });
  const list = cur.found ? JSON.parse(cur.value) : [];
  list.push(entry);
  await mako.storage.setItem({ key: "events", value: JSON.stringify(list) });
}
export default {
  activate(m) {
    mako = m;
    m.tools.register("greet", (args) => ({ greeting: "hi " + args.who }));
    m.tools.register("events", async () => {
      const cur = await mako.storage.getItem({ key: "events" });
      return cur.found ? JSON.parse(cur.value) : [];
    });
    m.events.on("meta.completed", e => record({ topic: "meta.completed", name: e.payload.name, scope: e.payload.scope, mode: e.payload.mode, spawned: e.payload.spawnedCount }));
    m.events.on("meta.failed", e => record({ topic: "meta.failed", name: e.payload.name, scope: e.payload.scope, error: e.payload.error }));
  },
};
`
	if err := os.WriteFile(filepath.Join(pDir, "plugin.toml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pDir, "main.js"), []byte(mainJS), 0o644); err != nil {
		t.Fatal(err)
	}
	// Grant permission and wait for plugin ready.
	waitForWithin(t, 5*time.Second, "metatest plugin discovered", func() bool {
		for _, p := range d.plugins.List() {
			if p.GetId() == "metatest" {
				return true
			}
		}
		return false
	})
	if _, err := d.plugins.Act(t.Context(), &protocol.PluginAction{PluginId: "metatest", Op: protocol.PluginGrant}); err != nil {
		t.Fatalf("allow metatest plugin: %v", err)
	}
	waitForWithin(t, 5*time.Second, "metatest plugin ready", func() bool {
		for _, p := range d.plugins.List() {
			if p.GetId() == "metatest" && (p.GetState() == protocol.PluginReady || p.GetState() == protocol.PluginRunning) {
				return true
			}
		}
		return false
	})

	ctx := t.Context()

	// 1. Live git + fs + session + plugin tool + allowMetaPrompt agents check.
	ev, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		ProjectDir: repo,
		Name:       "host-all",
		Builtins:   map[string]string{"agent": "claude", "model": "sonnet"},
		Source: []byte("---\nmode: workflow\n---\n```js\n" +
			"const st = await mako.git.status();\n" +
			"const diff = await mako.git.diff({ paths: ['hello.txt'] });\n" +
			"const log = await mako.git.log(5);\n" +
			"const content = await mako.fs.read('hello.txt');\n" +
			"const files = await mako.fs.glob('**/*.go');\n" +
			"const grepRes = await mako.fs.grep('second line', { fixedStrings: true });\n" +
			"const sess = await mako.session.info();\n" +
			"const toolRes = await mako.tool('metatest:greet', { who: 'v2' });\n" +
			"const cat = await mako.agents();\n" +
			"const cl = cat.agents.find(a => a.name === 'claude');\n" +
			"return JSON.stringify({\n" +
			"  branch: st.branch, clean: st.clean, changed: st.files.map(f => f.path),\n" +
			"  hasDiff: diff.includes('+second line'),\n" +
			"  commits: log.map(c => c.subject),\n" +
			"  readOK: content.includes('second line'),\n" +
			"  glob: files,\n" +
			"  grepFiles: grepRes.files,\n" +
			"  grepCached: grepRes.cached,\n" +
			"  agent: sess.agent,\n" +
			"  tool: toolRes.greeting,\n" +
			"  allowMP: cl.allowMetaPrompt,\n" +
			"  profs: cl.profiles.map(p => p.name + '=' + p.allowMetaPrompt),\n" +
			"});\n" +
			"```\n"),
	}, nil)
	if err != nil {
		t.Fatalf("RunMetaPrompt host-all: %v", err)
	}
	if ev.GetMode() != "workflow" {
		t.Fatalf("mode = %q, want workflow", ev.GetMode())
	}
	var got struct {
		Branch     string   `json:"branch"`
		Clean      bool     `json:"clean"`
		Changed    []string `json:"changed"`
		HasDiff    bool     `json:"hasDiff"`
		Commits    []string `json:"commits"`
		ReadOK     bool     `json:"readOK"`
		Glob       []string `json:"glob"`
		GrepFiles  []string `json:"grepFiles"`
		GrepCached bool     `json:"grepCached"`
		Agent      string   `json:"agent"`
		Tool       string   `json:"tool"`
		AllowMP    bool     `json:"allowMP"`
		Profs      []string `json:"profs"`
	}
	if err := json.Unmarshal([]byte(ev.GetOutput()), &got); err != nil {
		t.Fatalf("unmarshal host-all output %q: %v", ev.GetOutput(), err)
	}
	if got.Branch != "main" || got.Clean || !slices.Equal(got.Changed, []string{"hello.txt"}) ||
		!got.HasDiff || !slices.Equal(got.Commits, []string{"initial commit"}) ||
		!got.ReadOK || !slices.Equal(got.Glob, []string{"sub/code.go"}) ||
		!slices.Equal(got.GrepFiles, []string{"hello.txt"}) || !got.GrepCached ||
		got.Agent != "claude" || got.Tool != "hi v2" || got.AllowMP ||
		!slices.Equal(got.Profs, []string{"manual-only=false", "auto=true"}) {
		t.Fatalf("unexpected host-all result: %+v", got)
	}

	// 2. Disallowed agent/profile rejected for spawn/ask.
	if _, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		Name:   "blocked-spawn",
		Source: []byte("```js\nawait mako.spawn({ agent: 'claude', prompt: 'hi' });\n```\n"),
	}, nil); err == nil || !strings.Contains(err.Error(), "not enabled for meta prompts") {
		t.Fatalf("expected disallowed default agent error, got: %v", err)
	}
	if _, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		Name:   "blocked-profile",
		Source: []byte("```js\nawait mako.ask({ agent: 'claude', profile: 'manual-only', prompt: 'hi' });\n```\n"),
	}, nil); err == nil || !strings.Contains(err.Error(), "not enabled for meta prompts") {
		t.Fatalf("expected disallowed profile error, got: %v", err)
	}

	// 3. Git flag-injection defense & FS sandbox confinement.
	if _, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		ProjectDir: repo,
		Name:       "git-inject",
		Source:     []byte("```js\nawait mako.git.diff({ base: '--output=/tmp/pwn' });\n```\n"),
	}, nil); err == nil {
		t.Fatal("expected flag injection rejection in mako.git.diff")
	}
	if _, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		ProjectDir: repo,
		Name:       "fs-escape",
		Source:     []byte("```js\nawait mako.fs.read('../etc/passwd');\n```\n"),
	}, nil); err == nil {
		t.Fatal("expected sandbox escape rejection in mako.fs.read")
	}
	if _, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		ProjectDir: repo,
		Name:       "fs-grep-escape",
		Source:     []byte("```js\nawait mako.fs.grep('root', { paths: ['../etc'] });\n```\n"),
	}, nil); err == nil {
		t.Fatal("expected sandbox escape rejection in mako.fs.grep")
	}

	// 4. Dry-Run stubs side-effectful calls, runs read-only git/fs, records Trace, and does NOT emit events.
	dryEv, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		ProjectDir: repo,
		Name:       "dry-preview",
		DryRun:     true,
		Source: []byte("```js\n" +
			"const st = await mako.git.status();\n" +
			"const sp = await mako.spawn({ agent: 'claude', prompt: 'hi' });\n" +
			"const ak = await mako.ask({ agent: 'claude', prompt: 'hi' });\n" +
			"const dc = await mako.decide.yes('ok?');\n" +
			"const tl = await mako.tool('metatest:greet', { who: 'dry' });\n" +
			"return `${st.branch}|${sp.sessionId}|${ak}|${dc}|${tl.dryRun}`;\n" +
			"```\n"),
	}, nil)
	if err != nil {
		t.Fatalf("RunMetaPrompt dry-preview: %v", err)
	}
	if dryEv.GetOutput() != "main|dry-run-session|[dry-run ask]|true|true" {
		t.Fatalf("dry-run output = %q", dryEv.GetOutput())
	}
	if len(dryEv.GetTrace()) < 5 {
		t.Fatalf("expected >=5 trace entries, got %+v", dryEv.GetTrace())
	}
	for _, tr := range dryEv.GetTrace() {
		switch tr.GetMethod() {
		case "mako.git.status":
			if tr.GetStubbed() {
				t.Fatalf("mako.git.status should run live in dry-run: %+v", tr)
			}
		case "mako.spawn", "mako.ask", "mako.decide", "mako.tool":
			if !tr.GetStubbed() {
				t.Fatalf("%s should be stubbed in dry-run: %+v", tr.GetMethod(), tr)
			}
		}
	}

	// 5. Verify event bus received meta.completed (for host-all) and meta.failed (for blocked-spawn),
	//    and NEVER received dry-preview!
	type recordedEv struct {
		Topic   string `json:"topic"`
		Name    string `json:"name"`
		Scope   string `json:"scope"`
		Mode    string `json:"mode"`
		Error   string `json:"error"`
		Spawned uint32 `json:"spawned"`
	}
	waitForWithin(t, 5*time.Second, "meta.completed and meta.failed plugin events", func() bool {
		raw, err := d.plugins.CallTool(ctx, "metatest", "events", nil)
		if err != nil {
			return false
		}
		var evs []recordedEv
		if json.Unmarshal([]byte(raw), &evs) != nil {
			return false
		}
		var sawCompleted, sawFailed bool
		for _, e := range evs {
			if e.Name == "dry-preview" {
				t.Errorf("dry-run must not publish plugin event: %+v", e)
			}
			if e.Topic == "meta.completed" && e.Name == "host-all" && e.Mode == "workflow" {
				sawCompleted = true
			}
			if e.Topic == "meta.failed" && e.Name == "blocked-spawn" {
				sawFailed = true
			}
		}
		return sawCompleted && sawFailed
	})
}

func TestMetaPromptsRemotePeerForwardingAndAuth(t *testing.T) {
	a := meshDaemon(t, "a")
	b := meshDaemon(t, "b", p2pAddr(a))
	letIn(t, a, b)
	letIn(t, b, a)

	// Wait until A sees B as mutually trusted with Revision >= RevisionMetaPrompts.
	waitFor(t, "a sees b mutually trusted with revision", func() bool {
		for _, n := range a.nodes() {
			if n.GetId() == b.config().NodeID && n.GetTrusted() && n.GetTrustsUs() && n.GetRevision() >= protocol.RevisionMetaPrompts {
				return true
			}
		}
		return false
	})

	c := dialDaemon(t, a)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	// Save a user meta prompt on remote node B via A!
	if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
		NodeId: b.config().NodeID,
		Scope:  "user",
		Name:   "remote-hi",
		Content: []byte("```js run\n" +
			"mako.status('from-remote');\n" +
			"```\n" +
			"Hello from B!\n"),
	}); err != nil {
		t.Fatalf("remote SaveMetaPrompt: %v", err)
	}

	// List on remote node B via A.
	list, err := c.ListMetaPrompts(ctx, &protocol.ListMetaPrompts{NodeId: b.config().NodeID})
	if err != nil {
		t.Fatalf("remote ListMetaPrompts: %v", err)
	}
	found := false
	for _, it := range list.GetItems() {
		if it.GetName() == "remote-hi" && it.GetScope() == "user" {
			found = true
		}
	}
	if !found {
		t.Fatalf("remote-hi not found in remote ListMetaPrompts: %+v", list.GetItems())
	}

	// Streaming RunMetaPrompt forwarded to B relays progress frames and final output!
	var mu sync.Mutex
	var progress []string
	ev, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		NodeId: b.config().NodeID,
		Name:   "remote-hi",
	}, func(e *protocol.MetaPromptEvent) {
		mu.Lock()
		progress = append(progress, e.GetMessage())
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("remote RunMetaPrompt: %v", err)
	}
	if ev.GetOutput() != "Hello from B!" {
		t.Fatalf("remote output = %q", ev.GetOutput())
	}
	if !slices.Equal(progress, []string{"from-remote"}) {
		t.Fatalf("remote progress = %v, want [from-remote]", progress)
	}

	// Delete on remote node B via A.
	if _, err := c.DeleteMetaPrompt(ctx, &protocol.DeleteMetaPrompt{
		NodeId: b.config().NodeID,
		Scope:  "user",
		Name:   "remote-hi",
	}); err != nil {
		t.Fatalf("remote DeleteMetaPrompt: %v", err)
	}

	// Untrusted / non-mutual peer calling dispatch with fromPeer=true MUST be rejected on all 4 handlers!
	for _, tc := range []struct {
		typ protocol.Type
		msg proto.Message
	}{
		{protocol.TypeListMetaPrompts, &protocol.ListMetaPrompts{}},
		{protocol.TypeSaveMetaPrompt, &protocol.SaveMetaPrompt{Name: "x", Content: []byte("hi")}},
		{protocol.TypeDeleteMetaPrompt, &protocol.DeleteMetaPrompt{Scope: "user", Name: "x"}},
		{protocol.TypeRunMetaPrompt, &protocol.RunMetaPrompt{Name: "x"}},
	} {
		env, err := protocol.Encode(tc.typ, "1", tc.msg)
		if err != nil {
			t.Fatal(err)
		}
		if err := b.dispatch(context.Background(), nil, env, true); err == nil || !strings.Contains(err.Error(), "mutually trusted") {
			t.Fatalf("%s from untrusted peer: got %v, want mutual trust error", tc.typ, err)
		}
	}
}

func TestMetaPromptsSessionContextAndDirectSSHRejection(t *testing.T) {
	repo := initMetaPromptTestRepo(t)
	d, c := startTestMetaPromptDaemon(t, nil)

	// Start a local session in repo to verify session_id resolves project_dir & session.info().
	s, err := session.Start(session.Spec{
		ID: "sess-mp-1", NodeID: d.config().NodeID, Agent: "claude", Project: repo,
		Command: []string{"/bin/sh", "-c", "sleep 30"},
		Cols:    80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	d.sessions.add(s)

	ev, err := c.RunMetaPrompt(t.Context(), &protocol.RunMetaPrompt{
		SessionId: s.ID(),
		Name:      "sess-info",
		Source: []byte("```js\n" +
			"const info = await mako.session.info();\n" +
			"return `${info.sessionId}|${info.agent}|${info.branch}`;\n" +
			"```\n"),
	}, nil)
	if err != nil {
		t.Fatalf("RunMetaPrompt sess-info: %v", err)
	}
	if ev.GetOutput() != "sess-mp-1|claude|main" {
		t.Fatalf("session info output = %q", ev.GetOutput())
	}
}

// An SSH host without makod says by a code that it has no meta prompts. One
// not connected may have some, so it says no such thing.
func TestMetaPromptsOnSSHHostWithoutDaemon(t *testing.T) {
	d, c := startTestMetaPromptDaemon(t, nil)
	for mode, unsupported := range map[string]bool{sshremote.FeatureSSHDirect: true, "": false} {
		id := "ssh:box" + strings.TrimPrefix(mode, "ssh:")
		d.ssh.mu.Lock()
		d.ssh.entries[id] = &sshEntry{nodeID: id, activeMode: mode}
		d.ssh.mu.Unlock()
		_, listErr := c.ListMetaPrompts(t.Context(), &protocol.ListMetaPrompts{NodeId: id})
		_, runErr := c.RunMetaPrompt(t.Context(), &protocol.RunMetaPrompt{NodeId: id, Name: "meta"}, nil)
		for _, err := range []error{listErr, runErr} {
			if err == nil || protocol.HasCode(err, protocol.CodeUnsupported) != unsupported {
				t.Errorf("a host reached as %q: %v, want unsupported %v", mode, err, unsupported)
			}
		}
	}
}

func TestMetaPromptsNonGitAndUserDirAliasing(t *testing.T) {
	t.Run("non-git project dir skips project tier and rejects project CRUD", func(t *testing.T) {
		nonGitHome := t.TempDir()
		t.Setenv("MAKO_HOME", filepath.Join(nonGitHome, ".mako"))
		cfg := config.Default()
		cfg.P2P.Disabled = true
		cfg.Discovery = config.Discovery{}
		d := New(cfg, slog.New(slog.DiscardHandler))
		dctx, dcancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- d.Run(dctx) }()
		t.Cleanup(func() { dcancel(); <-done })
		<-d.Ready()

		c, err := client.Dial(t.Context(), d.Socket())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		ctx := t.Context()

		// Save a dynamic user-scoped meta prompt in $HOME/.mako/meta-prompts.
		if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
			Scope:   "user",
			Name:    "my-user-dyn",
			Content: []byte("```js\nreturn 'user-ran';\n```\n"),
		}); err != nil {
			t.Fatalf("SaveMetaPrompt user: %v", err)
		}

		// Listing with ProjectDir == nonGitHome ($HOME) must show my-user-dyn strictly as user scope, never project.
		list, err := c.ListMetaPrompts(ctx, &protocol.ListMetaPrompts{
			ProjectDir:      nonGitHome,
			IncludeShadowed: true,
		})
		if err != nil {
			t.Fatalf("ListMetaPrompts: %v", err)
		}
		var sawUser bool
		for _, it := range list.GetItems() {
			if it.GetScope() == "project" {
				t.Fatalf("non-git session exposed project scope item: %+v", it)
			}
			if it.GetName() == "my-user-dyn" && it.GetScope() == "user" {
				sawUser = true
			}
		}
		if !sawUser {
			t.Fatalf("expected my-user-dyn in user scope, got %+v", list.GetItems())
		}

		// Running my-user-dyn from nonGitHome executes as user scope (not blocked by repotrust).
		ev, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
			ProjectDir: nonGitHome,
			Name:       "my-user-dyn",
		}, nil)
		if err != nil || ev.GetUntrustedFile() != nil || ev.GetOutput() != "user-ran" {
			t.Fatalf("RunMetaPrompt user from $HOME: ev=%+v err=%v", ev, err)
		}

		// SaveMetaPrompt and DeleteMetaPrompt with scope=project must fail with clear git requirement error.
		if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
			Scope:      "project",
			ProjectDir: nonGitHome,
			Name:       "proj-nope",
			Content:    []byte("hi\n"),
		}); err == nil || !strings.Contains(err.Error(), "project meta prompts require a git repository") {
			t.Fatalf("SaveMetaPrompt project in non-git dir: got %v", err)
		}
		if _, err := c.DeleteMetaPrompt(ctx, &protocol.DeleteMetaPrompt{
			Scope:      "project",
			ProjectDir: nonGitHome,
			Name:       "my-user-dyn",
		}); err == nil || !strings.Contains(err.Error(), "project meta prompts require a git repository") {
			t.Fatalf("DeleteMetaPrompt project in non-git dir: got %v", err)
		}
		// Empty project_dir fails with project_dir required error.
		if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
			Scope:   "project",
			Name:    "proj-empty",
			Content: []byte("hi\n"),
		}); err == nil || !strings.Contains(err.Error(), "project_dir is required for project scope") {
			t.Fatalf("SaveMetaPrompt project with empty project_dir: got %v", err)
		}
	})

	t.Run("git repo aliasing MAKO_HOME/.mako skips project tier and preserves user scope", func(t *testing.T) {
		gitHome := initMetaPromptTestRepo(t)
		t.Setenv("MAKO_HOME", filepath.Join(gitHome, ".mako"))
		cfg := config.Default()
		cfg.P2P.Disabled = true
		cfg.Discovery = config.Discovery{}
		d := New(cfg, slog.New(slog.DiscardHandler))
		dctx, dcancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- d.Run(dctx) }()
		t.Cleanup(func() { dcancel(); <-done })
		<-d.Ready()

		c, err := client.Dial(t.Context(), d.Socket())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		ctx := t.Context()

		if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
			Scope:   "user",
			Name:    "home-dyn",
			Content: []byte("```js\nreturn 'home-user-ok';\n```\n"),
		}); err != nil {
			t.Fatalf("SaveMetaPrompt user: %v", err)
		}

		// ListMetaPrompts must NOT treat $HOME/.mako/meta-prompts as project scope even though $HOME is a git repo.
		list, err := c.ListMetaPrompts(ctx, &protocol.ListMetaPrompts{
			ProjectDir:      gitHome,
			IncludeShadowed: true,
		})
		if err != nil {
			t.Fatalf("ListMetaPrompts: %v", err)
		}
		var sawUser bool
		for _, it := range list.GetItems() {
			if it.GetScope() == "project" {
				t.Fatalf("aliased git repo exposed project scope item: %+v", it)
			}
			if it.GetName() == "home-dyn" && it.GetScope() == "user" {
				sawUser = true
			}
		}
		if !sawUser {
			t.Fatalf("expected home-dyn in user scope, got %+v", list.GetItems())
		}

		// Running home-dyn succeeds directly as user scope (not blocked by repotrust).
		ev, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
			ProjectDir: gitHome,
			Name:       "home-dyn",
		}, nil)
		if err != nil || ev.GetUntrustedFile() != nil || ev.GetOutput() != "home-user-ok" {
			t.Fatalf("RunMetaPrompt aliased home-dyn: ev=%+v err=%v", ev, err)
		}

		// Project-scope Save/Delete against aliased repo must fail cleanly.
		if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
			Scope:      "project",
			ProjectDir: gitHome,
			Name:       "aliased-save",
			Content:    []byte("hi\n"),
		}); err == nil || !strings.Contains(err.Error(), "aliases") {
			t.Fatalf("SaveMetaPrompt on aliased repo: got %v", err)
		}
		if _, err := c.DeleteMetaPrompt(ctx, &protocol.DeleteMetaPrompt{
			Scope:      "project",
			ProjectDir: gitHome,
			Name:       "home-dyn",
		}); err == nil || !strings.Contains(err.Error(), "aliases") {
			t.Fatalf("DeleteMetaPrompt on aliased repo: got %v", err)
		}
	})
}

func TestMetaPromptsProjectSavePermissionsSymlinkConfinementAndBuiltinReplace(t *testing.T) {
	repo := initMetaPromptTestRepo(t)
	d, c := startTestMetaPromptDaemon(t, nil)
	ctx := t.Context()

	// 1. Project-scoped save writes via os.Root with mode 0o644 (masked by process umask);
	//    user-scoped save writes with mode 0o600.
	savedProj, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
		Scope:      "project",
		ProjectDir: repo,
		Name:       "perm-check",
		Content:    []byte("Hello project\n"),
	})
	if err != nil {
		t.Fatalf("SaveMetaPrompt project: %v", err)
	}
	probePath := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(probePath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	probeInfo, err := os.Stat(probePath)
	if err != nil {
		t.Fatal(err)
	}
	projInfo, err := os.Stat(savedProj.GetItem().GetPath())
	if err != nil {
		t.Fatal(err)
	}
	if projInfo.Mode().Perm() != probeInfo.Mode().Perm() {
		t.Fatalf("project file perm = %04o, want %04o (0644 masked by umask)", projInfo.Mode().Perm(), probeInfo.Mode().Perm())
	}

	if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
		Scope:   "user",
		Name:    "user-perm-check",
		Content: []byte("Hello user\n"),
	}); err != nil {
		t.Fatalf("SaveMetaPrompt user: %v", err)
	}
	userInfo, err := os.Stat(filepath.Join(d.metaPromptsDir(), "user-perm-check.md"))
	if err != nil {
		t.Fatal(err)
	}
	if userInfo.Mode().Perm() != 0o600 {
		t.Fatalf("user file perm = %04o, want 0600", userInfo.Mode().Perm())
	}

	// 2. Saving a builtin name in project scope requires replace=true (consistent with user scope).
	if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
		Scope:      "project",
		ProjectDir: repo,
		Name:       metaprompt.MetaName,
		Content:    []byte("Custom project meta\n"),
	}); err == nil || !strings.Contains(err.Error(), "built-in meta prompt") {
		t.Fatalf("expected builtin replace error in project scope, got %v", err)
	}
	if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
		Scope:      "project",
		ProjectDir: repo,
		Name:       metaprompt.MetaName,
		Content:    []byte("Custom project meta\n"),
		Replace:    true,
	}); err != nil {
		t.Fatalf("SaveMetaPrompt builtin override in project scope with replace=true: %v", err)
	}

	// 3. Symlink file inside .mako/meta-prompts cannot be overwritten even with replace=true.
	outsideFile := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outsideFile, []byte("untouched\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(repo, ".mako", "meta-prompts", "sym-target.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
		Scope:      "project",
		ProjectDir: repo,
		Name:       "sym-target",
		Content:    []byte("pwned\n"),
		Replace:    true,
	}); err == nil {
		t.Fatal("expected error overwriting symlink in project scope")
	}
	if data, _ := os.ReadFile(outsideFile); string(data) != "untouched\n" {
		t.Fatalf("outside symlink target was modified: %q", string(data))
	}

	// 4. Symlink directory at .mako/meta-prompts cannot escape repo root.
	repo2 := initMetaPromptTestRepo(t)
	outsideDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo2, ".mako"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(repo2, ".mako", "meta-prompts")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SaveMetaPrompt(ctx, &protocol.SaveMetaPrompt{
		Scope:      "project",
		ProjectDir: repo2,
		Name:       "dir-escape",
		Content:    []byte("escaped\n"),
	}); err == nil {
		t.Fatal("expected error when .mako/meta-prompts is a symlink")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "dir-escape.md")); !os.IsNotExist(err) {
		t.Fatalf("file escaped through symlinked .mako/meta-prompts: err=%v", err)
	}
}

func TestMetaPromptsGitHostTruncationHandling(t *testing.T) {
	repo := initMetaPromptTestRepo(t)
	// Produce a sizeable diff in hello.txt.
	var big strings.Builder
	for range 40 {
		big.WriteString("a fairly long changed line for git diff truncation testing\n")
	}
	if err := os.WriteFile(filepath.Join(repo, "hello.txt"), []byte(big.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	_, c := startTestMetaPromptDaemon(t, nil)
	ctx := t.Context()

	// 1. GitDiff appends explicit truncation marker when output exceeds maxBytes.
	ev, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		ProjectDir: repo,
		Name:       "diff-trunc",
		Source:     []byte("```js\nreturn await mako.git.diff({ maxBytes: 64 });\n```\n"),
	}, nil)
	if err != nil {
		t.Fatalf("RunMetaPrompt diff-trunc: %v", err)
	}
	if !strings.HasSuffix(ev.GetOutput(), "\n... [diff truncated]") {
		t.Fatalf("expected diff truncation marker, got %q", ev.GetOutput())
	}

	// 2. GitStatus fails clearly when porcelain output exceeds metaPromptGitStatusCap.
	origCap := metaPromptGitStatusCap
	metaPromptGitStatusCap = 8
	t.Cleanup(func() { metaPromptGitStatusCap = origCap })

	if _, err := c.RunMetaPrompt(ctx, &protocol.RunMetaPrompt{
		ProjectDir: repo,
		Name:       "status-trunc",
		Source:     []byte("```js\nawait mako.git.status();\n```\n"),
	}, nil); err == nil || !strings.Contains(err.Error(), "mako.git.status: output exceeded") {
		t.Fatalf("expected git.status truncation error, got %v", err)
	}
}

// A new session's first prompt can't spawn agents, which would report to none;
// a workflow, whose agents are nobody's, can, and so can a prompt that goes to
// no session, as `mako meta run` prints one.
func TestMetaPromptSpawnBeforeSession(t *testing.T) {
	repo := initMetaPromptTestRepo(t)
	d, c := startTestMetaPromptDaemon(t, func(cfg *config.Config) {
		cfg.Agents = map[string]agentspec.Agent{"waiter": {Command: []string{"sleep", "60"}}}
	})
	run := func(mode string, first bool) (*protocol.MetaPromptEvent, error) {
		return c.RunMetaPrompt(t.Context(), &protocol.RunMetaPrompt{
			ProjectDir:  repo,
			Name:        "workers",
			FirstPrompt: first,
			Source:      []byte("---\nmode: " + mode + "\n---\n```js\nawait mako.spawn({ agent: 'waiter' });\nreturn 'Wait for them.';\n```\n"),
		}, nil)
	}
	if ev, err := run("prompt", true); err == nil || !strings.Contains(err.Error(), "needs an open session") {
		t.Errorf("a prompt spawned %v: %v", ev.GetSpawned(), err)
	}
	if n := len(d.sessions.list()); n != 0 {
		t.Errorf("%d agents started for a prompt", n)
	}
	for _, may := range []struct {
		mode  string
		first bool
	}{{"workflow", true}, {"prompt", false}} {
		if ev, err := run(may.mode, may.first); err != nil || len(ev.GetSpawned()) != 1 {
			t.Errorf("a %s, first %v, spawned %v: %v", may.mode, may.first, ev.GetSpawned(), err)
		}
	}
}

// The branch and the repository a caller leaves out are the folder's; one it
// gives, even empty, stays.
func TestMetaPromptBuiltinsOfFolder(t *testing.T) {
	repo := initMetaPromptTestRepo(t)
	cmd := exec.Command("git", "remote", "add", "origin", "https://example.com/acme/app.git")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote: %v\n%s", err, out)
	}
	_, c := startTestMetaPromptDaemon(t, nil)
	for _, tc := range []struct {
		given map[string]string
		want  string
	}{
		{nil, "main of example.com/acme/app"},
		{map[string]string{"branch": ""}, " of example.com/acme/app"},
		{map[string]string{"branch": "agent/x", "repo": "r"}, "agent/x of r"},
	} {
		ev, err := c.RunMetaPrompt(t.Context(), &protocol.RunMetaPrompt{
			ProjectDir: repo, Name: "where", Builtins: tc.given,
			Source: []byte("```js\nreturn `${vars.branch} of ${vars.repo}|${(await mako.session.info()).branch ?? ''}`;\n```\n"),
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		branch, _, _ := strings.Cut(tc.want, " of ")
		if got := ev.GetOutput(); got != tc.want+"|"+branch {
			t.Errorf("given %v: %q, want %q", tc.given, got, tc.want)
		}
	}
	cmd = exec.Command("git", "switch", "-c", "other")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git switch: %v\n%s", err, out)
	}
	ev, err := c.RunMetaPrompt(t.Context(), &protocol.RunMetaPrompt{ProjectDir: repo, Name: "where", Source: []byte("```js\nreturn vars.branch;\n```\n")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(ev.GetOutput()); got != "other" {
		t.Errorf("right after a switch the branch is %q", got)
	}
}

// A folder of meta prompts that can't be read is told, with what the others
// hold. One that is not there, or is no folder, has none.
func TestMetaPromptFolderNotRead(t *testing.T) {
	loop := func(path string) error { return os.Symlink(filepath.Base(path), path) }
	none := func(string) error { return nil }
	file := func(path string) error { return os.WriteFile(path, nil, 0o644) }
	for _, tc := range []struct {
		name          string
		user, project func(path string) error
		told          bool
	}{
		{"not there", none, none, false},
		{"no folder", file, file, false},
		{"the user's", loop, none, true},
		{"the project's", none, loop, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := initMetaPromptTestRepo(t)
			d, c := startTestMetaPromptDaemon(t, nil)
			if err := os.Mkdir(filepath.Join(repo, ".mako"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(d.metaPromptsDir()); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(tc.user(d.metaPromptsDir()), tc.project(filepath.Join(repo, filepath.FromSlash(projectMetaPrompts)))); err != nil {
				t.Skipf("can't make the folder: %v", err)
			}
			res, err := c.ListMetaPrompts(t.Context(), &protocol.ListMetaPrompts{ProjectDir: repo})
			if err != nil {
				t.Fatal(err)
			}
			if got := res.GetReadError(); (got != "") != tc.told || len(res.GetItems()) == 0 {
				t.Errorf("told %q with %d meta prompts", got, len(res.GetItems()))
			}
		})
	}
}

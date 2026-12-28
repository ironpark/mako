package main

import (
	"runtime"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// mako run says when its worktree was made without the repository's
// setup_cmd, and the command that trusts it, on the node it ran on.
func TestSkippedHooksNotice(t *testing.T) {
	t.Parallel()
	if got := skippedHooksNotice("", &protocol.Worktree{Path: "/w"}); got != "" {
		t.Fatalf("notice without a skip: %q", got)
	}
	got := skippedHooksNotice("n1", &protocol.Worktree{SkippedHooks: "/repo/.mako/worktree.toml"})
	if !strings.Contains(got, "did not run") || !strings.Contains(got, "mako -node n1 repo-trust allow /repo/.mako/worktree.toml") {
		t.Fatalf("notice = %q", got)
	}
	// A path with a space pastes as one word.
	if runtime.GOOS != "windows" {
		got = skippedHooksNotice("", &protocol.Worktree{SkippedHooks: "/my repo/.mako/worktree.toml"})
		if !strings.Contains(got, "trust it with: mako repo-trust allow '/my repo/.mako/worktree.toml'") {
			t.Fatalf("notice = %q", got)
		}
	}
}

func TestParseWorktreePromoteArgs(t *testing.T) {
	t.Parallel()
	got, err := parseWorktreePromoteArgs([]string{"sess-1", "-branch", "feat/x", "-base=main", "-keep-main", "-setup-sync"})
	if err != nil {
		t.Fatalf("parseWorktreePromoteArgs: %v", err)
	}
	if got.sessionID != "sess-1" || got.branch != "feat/x" || got.base != "main" || !got.keepMain || !got.setupSync {
		t.Fatalf("parsed = %+v", got)
	}

	got2, err := parseWorktreePromoteArgs([]string{"--branch=feat/y", "--keep-main", "sess-2"})
	if err != nil {
		t.Fatalf("parseWorktreePromoteArgs flags before id: %v", err)
	}
	if got2.sessionID != "sess-2" || got2.branch != "feat/y" || !got2.keepMain || got2.setupSync {
		t.Fatalf("parsed2 = %+v", got2)
	}

	if _, err := parseWorktreePromoteArgs(nil); err == nil {
		t.Fatal("expected error when session ID missing")
	}
	if _, err := parseWorktreePromoteArgs([]string{"sess-1", "-unknown"}); err == nil {
		t.Fatal("expected error for unknown flag")
	}
	if _, err := parseWorktreePromoteArgs([]string{"sess-1", "-branch"}); err == nil {
		t.Fatal("expected error when -branch missing value")
	}
}

func TestParseWorktreeLeftoversArgs(t *testing.T) {
	t.Parallel()
	got, err := parseWorktreeLeftoversArgs(nil)
	if err != nil || got.sub != "list" {
		t.Fatalf("default leftovers = %+v, err=%v", got, err)
	}
	got, err = parseWorktreeLeftoversArgs([]string{"list", "--repo", "/repo", "--session=s1"})
	if err != nil || got.sub != "list" || got.repo != "/repo" || got.sessionID != "s1" {
		t.Fatalf("list leftovers = %+v, err=%v", got, err)
	}
	got, err = parseWorktreeLeftoversArgs([]string{"adopt", "prm_abc12345"})
	if err != nil || got.sub != "adopt" || got.token != "prm_abc12345" {
		t.Fatalf("adopt leftovers = %+v, err=%v", got, err)
	}
	got, err = parseWorktreeLeftoversArgs([]string{"keep", "prm_abc12345"})
	if err != nil || got.sub != "keep" || got.token != "prm_abc12345" {
		t.Fatalf("keep leftovers = %+v, err=%v", got, err)
	}
	got, err = parseWorktreeLeftoversArgs([]string{"retire", "prm_abc12345", "--allow-ignored", "--allow-untracked", "--allow-modified", "--delete-branch"})
	if err != nil || got.sub != "retire" || got.token != "prm_abc12345" || !got.allowIgnored || !got.allowUntracked || !got.allowModified || !got.deleteBranch {
		t.Fatalf("retire leftovers = %+v, err=%v", got, err)
	}
	if _, err := parseWorktreeLeftoversArgs([]string{"retire"}); err == nil {
		t.Fatal("expected error when retire token missing")
	}
	if _, err := parseWorktreeLeftoversArgs([]string{"bogus"}); err == nil {
		t.Fatal("expected error for unknown leftovers subcommand")
	}
}

func TestParseRunCmdArgs(t *testing.T) {
	t.Parallel()
	got, err := parseRunCmdArgs([]string{"-worktree", "-branch", "feat/a", "-setup-sync", "--wait", "--timeout=30s", "claude:opus", "--", "--verbose"}, false, "", false, false)
	if err != nil {
		t.Fatalf("parseRunCmdArgs: %v", err)
	}
	if !got.useWorktree || got.branch != "feat/a" || !got.setupSync || !got.wait || got.timeout.String() != "30s" || got.agent != "claude:opus" {
		t.Fatalf("parsed = %+v", got)
	}
	if strings.Join(got.extraArgs, "|") != "--|--verbose" {
		t.Fatalf("extraArgs = %v", got.extraArgs)
	}

	got2, err := parseRunCmdArgs([]string{"--branch=feat/b", "codex"}, false, "", false, true)
	if err != nil {
		t.Fatalf("parseRunCmdArgs --branch=: %v", err)
	}
	if !got2.useWorktree || got2.branch != "feat/b" || !got2.wait || got2.agent != "codex" {
		t.Fatalf("parsed2 = %+v", got2)
	}

	if _, err := parseRunCmdArgs([]string{"-worktree"}, false, "", false, false); err == nil {
		t.Fatal("expected error when agent missing")
	}
	if _, err := parseRunCmdArgs([]string{"-unknown", "claude"}, false, "", false, false); err == nil {
		t.Fatal("expected error for unknown run flag")
	}
	if _, err := parseRunCmdArgs([]string{"--timeout=bad", "claude"}, false, "", false, false); err == nil {
		t.Fatal("expected error for invalid timeout")
	}
	if _, err := parseRunCmdArgs([]string{"-timeout", "5s", "shell"}, false, "", false, false); err == nil || !strings.Contains(err.Error(), "requires -wait") {
		t.Fatalf("expected error for -timeout without -wait, got %v", err)
	}
	if _, err := parseRunCmdArgs([]string{"--timeout=0s", "shell"}, false, "", false, false); err == nil || !strings.Contains(err.Error(), "requires -wait") {
		t.Fatalf("expected error for --timeout=0s without -wait, got %v", err)
	}
	got3, err := parseRunCmdArgs([]string{"-wait", "-timeout", "5s", "shell"}, false, "", false, false)
	if err != nil {
		t.Fatalf("parseRunCmdArgs -wait -timeout: %v", err)
	}
	if !got3.wait || got3.timeout.String() != "5s" || got3.agent != "shell" {
		t.Fatalf("parsed3 = %+v", got3)
	}
	got4, err := parseRunCmdArgs([]string{"-timeout", "5s", "-wait", "shell"}, false, "", false, false)
	if err != nil {
		t.Fatalf("parseRunCmdArgs -timeout -wait: %v", err)
	}
	if !got4.wait || got4.timeout.String() != "5s" || got4.agent != "shell" {
		t.Fatalf("parsed4 = %+v", got4)
	}
	got5, err := parseRunCmdArgs([]string{"-timeout", "5s", "shell"}, false, "", false, true)
	if err != nil {
		t.Fatalf("parseRunCmdArgs top-level wait + -timeout: %v", err)
	}
	if !got5.wait || got5.timeout.String() != "5s" || got5.agent != "shell" {
		t.Fatalf("parsed5 = %+v", got5)
	}
	got6, err := parseRunCmdArgs([]string{"-auto-name", "claude"}, false, "", false, false)
	if err != nil {
		t.Fatalf("parseRunCmdArgs -auto-name: %v", err)
	}
	if !got6.autoName || got6.agent != "claude" {
		t.Fatalf("parsed6 = %+v", got6)
	}
	got7, err := parseRunCmdArgs([]string{"--auto-name", "codex"}, false, "", false, false)
	if err != nil {
		t.Fatalf("parseRunCmdArgs --auto-name: %v", err)
	}
	if !got7.autoName || got7.agent != "codex" {
		t.Fatalf("parsed7 = %+v", got7)
	}
}

func TestCheckWorktreeLifecycleSupport(t *testing.T) {
	t.Parallel()
	oldLocal := &protocol.Node{Id: "local", Revision: protocol.RevisionWorktreeLifecycle - 1}
	newLocal := &protocol.Node{Id: "local", Revision: protocol.RevisionWorktreeLifecycle}
	oldPeer := &protocol.Node{Id: "peer", Name: "build-box", Revision: protocol.RevisionWorktreeLifecycle - 1}
	newPeer := &protocol.Node{Id: "peer", Name: "build-box", Revision: protocol.RevisionWorktreeLifecycle}

	if err := checkWorktreeLifecycleSupport(oldLocal, nil, "local"); err == nil || !strings.Contains(err.Error(), "local daemon") {
		t.Fatalf("old local err = %v", err)
	}
	if err := checkWorktreeLifecycleSupport(newLocal, []*protocol.Node{oldPeer}, "peer"); err == nil || !strings.Contains(err.Error(), "build-box") {
		t.Fatalf("old peer err = %v", err)
	}
	if err := checkWorktreeLifecycleSupport(newLocal, []*protocol.Node{newPeer}, "peer"); err != nil {
		t.Fatalf("new peer err = %v", err)
	}
	if err := checkWorktreeLifecycleSupport(newLocal, nil, "local"); err != nil {
		t.Fatalf("new local err = %v", err)
	}
}

func TestCheckRevisionSupport(t *testing.T) {
	t.Parallel()
	zeroLocal := &protocol.Node{Id: "local", Revision: 0}
	oldLocal := &protocol.Node{Id: "local", Revision: protocol.RevisionTerminalIO - 1}
	exactLocal := &protocol.Node{Id: "local", Revision: protocol.RevisionTerminalIO}
	zeroPeer := &protocol.Node{Id: "peer", Name: "remote-box", Revision: 0}
	oldPeer := &protocol.Node{Id: "peer", Name: "remote-box", Revision: protocol.RevisionTerminalIO - 1}
	unnamedOldPeer := &protocol.Node{Id: "peer-id-only", Revision: protocol.RevisionTerminalIO - 1}
	exactPeer := &protocol.Node{Id: "peer", Name: "remote-box", Revision: protocol.RevisionTerminalIO}

	if err := checkRevisionSupport(oldLocal, nil, "local", protocol.RevisionTerminalIO, "capture"); err == nil ||
		!strings.Contains(err.Error(), "local daemon") ||
		!strings.Contains(err.Error(), "capture") ||
		!strings.Contains(err.Error(), "71") {
		t.Fatalf("old local err = %v", err)
	}
	if err := checkRevisionSupport(exactLocal, []*protocol.Node{oldPeer}, "peer", protocol.RevisionTerminalIO, "send-key"); err == nil ||
		!strings.Contains(err.Error(), "remote-box") ||
		!strings.Contains(err.Error(), "send-key") ||
		!strings.Contains(err.Error(), "71") {
		t.Fatalf("old peer err = %v", err)
	}
	if err := checkRevisionSupport(exactLocal, []*protocol.Node{unnamedOldPeer}, "peer-id-only", protocol.RevisionTerminalIO, "wait"); err == nil ||
		!strings.Contains(err.Error(), "peer-id-only") ||
		!strings.Contains(err.Error(), "wait") {
		t.Fatalf("unnamed old peer err = %v", err)
	}
	if err := checkRevisionSupport(zeroLocal, nil, "local", protocol.RevisionTerminalIO, "capture"); err != nil {
		t.Fatalf("rev 0 local should be allowed, got %v", err)
	}
	if err := checkRevisionSupport(exactLocal, []*protocol.Node{zeroPeer}, "peer", protocol.RevisionTerminalIO, "capture"); err != nil {
		t.Fatalf("rev 0 peer should be allowed, got %v", err)
	}
	if err := checkRevisionSupport(exactLocal, nil, "local", protocol.RevisionTerminalIO, "run --wait"); err != nil {
		t.Fatalf("exact local rev should be allowed, got %v", err)
	}
	if err := checkRevisionSupport(exactLocal, []*protocol.Node{exactPeer}, "peer", protocol.RevisionTerminalIO, "send --raw"); err != nil {
		t.Fatalf("exact peer rev should be allowed, got %v", err)
	}
}

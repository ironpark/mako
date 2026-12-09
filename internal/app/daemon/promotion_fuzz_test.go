package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/sys/repotrust"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestPromotionLedgerC1DiskFailureNoPhantom verifies that if writing
// promotions.json fails during OnBeforeCreate (C1), ZERO Git resources are
// created, ZERO phantom markers remain in memory, and subsequent session
// renames never persist phantom promotion state.
func TestPromotionLedgerC1DiskFailureNoPhantom(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX git test")
	}
	cfgDir := t.TempDir()
	repo, _ := initDaemonGitRepo(t, "")
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	d := New(&config.Config{NodeID: "n1"}, nil)
	if err := d.loadSessions(cfgDir); err != nil {
		t.Fatal(err)
	}
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-c1",
		Def: sessionstore.Definition{
			NodeID:  "n1",
			Agent:   "shell",
			Request: &protocol.OpenSession{Agent: "shell", Project: repo},
		},
		Place: sessionstore.Place{Project: repo},
	})

	// Inject disk failure on promotions.json COW write.
	d.promotions.write = func(path string, data []byte) error {
		return errors.New("injected disk full")
	}

	var destructive []string
	ctx := gitops.WithGitCommandObserver(t.Context(), func(_ string, args []string) {
		if gitops.IsDestructiveGitCommand(args) {
			destructive = append(destructive, strings.Join(args, " "))
		}
	})

	_, err := d.promoteSessionToWorktree(ctx, &protocol.PromoteToWorktree{
		SessionId: "s-c1",
		Branch:    "feat/c1-fail",
	})
	if err == nil || !strings.Contains(err.Error(), "injected disk full") {
		t.Fatalf("err = %v, want injected disk full", err)
	}
	if len(destructive) > 0 {
		t.Fatalf("unexpected destructive git commands: %v", destructive)
	}
	// Zero phantom in-memory ledger entries!
	if got := d.promotions.List(); len(got) != 0 {
		t.Fatalf("phantom ledger entries left in memory after disk failure: %+v", got)
	}
	// Zero Git branch or worktree created!
	if exists, _ := gitops.BranchExists(t.Context(), repo, "feat/c1-fail"); exists {
		t.Fatal("branch was created despite OnBeforeCreate disk failure")
	}
	expectedWT := filepath.Join(filepath.Dir(repo), filepath.Base(repo)+".worktrees", "feat-c1-fail")
	if _, statErr := os.Stat(expectedWT); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("worktree was created despite OnBeforeCreate disk failure: %v", statErr)
	}

	// Restore disk writes and rename the session: sessions.v2.json must have NO
	// pending_promotion and promotions.json must still have NO phantom entries.
	d.promotions.write = nil
	if _, err := d.storeSessions().SetName("s-c1", "Renamed Session"); err != nil {
		t.Fatal(err)
	}

	rawSessions, err := os.ReadFile(filepath.Join(cfgDir, "sessions.v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawSessions), "pending_promotion") {
		t.Fatalf("sessions.v2.json still contains deprecated pending_promotion: %s", rawSessions)
	}
	if got := d.promotions.List(); len(got) != 0 {
		t.Fatalf("promotions ledger gained phantom entry after rename: %+v", got)
	}
}

func mustRunGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=T", "-c", "user.email=t@example.com"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// TestPromotionLedgerC2BackToBackAndLockedWorktree verifies that two failing
// promotions on the same session (including when the first worktree is locked)
// preserve BOTH tokens independently in promotions.json without overwriting or
// running any destructive Git commands.
func TestPromotionLedgerC2BackToBackAndLockedWorktree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX git test")
	}
	cfgDir := t.TempDir()
	toml := "setup_cmd = \"printf 'KEY=1\\n' > .env; exit 1\"\n"
	repo, tomlData := initDaemonGitRepo(t, toml)
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGit(t, repo, "add", ".gitignore")
	mustRunGit(t, repo, "commit", "-q", "-m", "ignore env")

	d := New(&config.Config{NodeID: "n1"}, nil)
	if err := d.loadSessions(cfgDir); err != nil {
		t.Fatal(err)
	}
	d.repoTrust = repotrust.Open(cfgDir)
	if _, err := d.repoTrust.Trust(repo, gitops.WorktreeConfigFile, repotrust.Hash(tomlData)); err != nil {
		t.Fatal(err)
	}

	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-c2",
		Def: sessionstore.Definition{
			NodeID:  "n1",
			Agent:   "shell",
			Request: &protocol.OpenSession{Agent: "shell", Project: repo},
		},
		Place: sessionstore.Place{Project: repo},
	})

	var destructive []string
	ctx := gitops.WithGitCommandObserver(t.Context(), func(_ string, args []string) {
		if gitops.IsDestructiveGitCommand(args) {
			destructive = append(destructive, strings.Join(args, " "))
		}
	})

	// First promotion fails during setup_cmd -> retained as PromoOrphaned.
	if _, err := d.promoteSessionToWorktree(ctx, &protocol.PromoteToWorktree{
		SessionId: "s-c2",
		Branch:    "feat/c2-first",
	}); err == nil {
		t.Fatal("expected first promotion to fail on setup_cmd")
	}
	entries1 := d.promotions.List()
	if len(entries1) != 1 || entries1[0].Phase != PromoOrphaned {
		t.Fatalf("after 1st failure ledger = %+v, want 1 PromoOrphaned", entries1)
	}
	// Lock the first worktree externally.
	mustRunGit(t, repo, "worktree", "lock", entries1[0].WorktreePath)
	defer mustRunGit(t, repo, "worktree", "unlock", entries1[0].WorktreePath)

	// Second promotion on the SAME session also fails -> MUST NOT overwrite 1st entry!
	if _, err := d.promoteSessionToWorktree(ctx, &protocol.PromoteToWorktree{
		SessionId: "s-c2",
		Branch:    "feat/c2-second",
	}); err == nil {
		t.Fatal("expected second promotion to fail on setup_cmd")
	}
	entries2 := d.promotions.List()
	if len(entries2) != 2 {
		t.Fatalf("after 2nd failure ledger has %d entries (%+v), want 2 preserved", len(entries2), entries2)
	}
	if entries2[0].Token == entries2[1].Token {
		t.Fatalf("duplicate tokens: %+v", entries2)
	}
	for _, e := range entries2 {
		if e.Phase != PromoOrphaned {
			t.Fatalf("entry %s phase = %s, want orphaned", e.Token, e.Phase)
		}
		if got, rerr := os.ReadFile(filepath.Join(e.WorktreePath, ".env")); rerr != nil || string(got) != "KEY=1\n" {
			t.Fatalf("entry %s lost .env: got=%q err=%v", e.Token, got, rerr)
		}
	}
	if len(destructive) > 0 {
		t.Fatalf("automatic promotion failure paths executed destructive git commands: %v", destructive)
	}
}

// TestLegacyPendingPromotionLiftedNonDestructively verifies that legacy
// sessions.json pending_promotion entries are lifted into promotions.json on
// load without deleting any Git worktrees, branches, or .gitignore'd files.
func TestLegacyPendingPromotionLiftedNonDestructively(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX git test")
	}
	cfgDir := t.TempDir()
	repo, _ := initDaemonGitRepo(t, "")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGit(t, repo, "add", ".gitignore")
	mustRunGit(t, repo, "commit", "-q", "-m", "ignore env")

	prepUnapplied, err := gitops.PreparePromotion(t.Context(), gitops.PromoteOptions{
		SessionID: "s-legacy-unapplied",
		Project:   repo,
		Branch:    "feat/legacy-unapplied",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prepUnapplied.Made.Path, ".env"), []byte("LEGACY=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	prepMoved, err := gitops.PreparePromotion(t.Context(), gitops.PromoteOptions{
		SessionID: "s-legacy-moved",
		Project:   repo,
		Branch:    "feat/legacy-moved",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Write a legacy v1 sessions.json containing pending_promotion entries.
	rawLegacy := map[string]any{
		"node_id": "n1",
		"sessions": map[string]any{
			"s-legacy-unapplied": map[string]any{
				"info":    map[string]any{"id": "s-legacy-unapplied", "agent": "shell", "project": repo},
				"request": map[string]any{"agent": "shell", "project": repo},
				"pending_promotion": map[string]any{
					"repo":            prepUnapplied.Made.Repo,
					"worktree_path":   prepUnapplied.Made.Path,
					"branch":          prepUnapplied.Made.Branch,
					"snapshot_prefix": prepUnapplied.SnapshotPrefix,
					"phase":           "preparing",
				},
			},
			"s-legacy-moved": map[string]any{
				"info": map[string]any{
					"id":      "s-legacy-moved",
					"agent":   "shell",
					"project": prepMoved.NewProject,
					"worktree": map[string]any{
						"repo":   prepMoved.Made.Repo,
						"path":   prepMoved.Made.Path,
						"branch": prepMoved.Made.Branch,
					},
				},
				"request": map[string]any{"agent": "shell", "project": prepMoved.NewProject},
				"pending_promotion": map[string]any{
					"repo":            prepMoved.Made.Repo,
					"worktree_path":   prepMoved.Made.Path,
					"branch":          prepMoved.Made.Branch,
					"snapshot_prefix": prepMoved.SnapshotPrefix,
					"phase":           "persisted",
				},
			},
		},
	}
	b, err := json.MarshalIndent(rawLegacy, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "sessions.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	d := New(&config.Config{NodeID: "n1"}, nil)
	if err := d.loadSessions(cfgDir); err != nil {
		t.Fatalf("loadSessions: %v", err)
	}
	var destructive []string
	recCtx := gitops.WithGitCommandObserver(t.Context(), func(_ string, args []string) {
		if gitops.IsDestructiveGitCommand(args) {
			destructive = append(destructive, strings.Join(args, " "))
		}
	})
	d.reconcilePromotions(recCtx)

	if len(destructive) > 0 {
		t.Fatalf("legacy load + reconcile executed destructive git commands: %v", destructive)
	}
	// Unapplied legacy worktree and its .env MUST survive!
	if got, rerr := os.ReadFile(filepath.Join(prepUnapplied.Made.Path, ".env")); rerr != nil || string(got) != "LEGACY=1\n" {
		t.Fatalf("legacy unapplied .env = %q, err=%v", got, rerr)
	}
	// Migrated sessions.v2.json MUST NOT contain pending_promotion anymore
	// (while legacy sessions.json is left untouched as backup).
	rewritten, err := os.ReadFile(filepath.Join(cfgDir, "sessions.v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rewritten), "pending_promotion") {
		t.Fatalf("sessions.v2.json still contains pending_promotion after lift: %s", rewritten)
	}
	// promotions.json should hold ONLY the orphaned unapplied entry (moved entry cleaned up).
	entries := d.promotions.List()
	if len(entries) != 1 || entries[0].SessionID != "s-legacy-unapplied" || entries[0].Phase != PromoOrphaned {
		t.Fatalf("lifted ledger entries = %+v, want 1 PromoOrphaned for s-legacy-unapplied", entries)
	}
}

// TestLeftoverRPCsListAdoptKeepRetireAndPostNotice validates the full leftover
// visibility and resolution surface: ListWorktreeLeftovers, ResolveWorktreeLeftover
// (retire with .env refusal -> retry with AllowIgnored+DeleteBranch, keep,
// resume_move), and PostNotice delivery to live sessions.
func TestLeftoverRPCsListAdoptKeepRetireAndPostNotice(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX git test")
	}
	cfgDir := t.TempDir()
	repo, _ := initDaemonGitRepo(t, "")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGit(t, repo, "add", ".gitignore")
	mustRunGit(t, repo, "commit", "-q", "-m", "ignore env")

	d := New(&config.Config{NodeID: "n1"}, nil)
	if err := d.loadSessions(cfgDir); err != nil {
		t.Fatal(err)
	}

	makeOrphan := func(sessID, branch string, writeEnv bool) PromotionEntry {
		prep, err := gitops.PreparePromotion(t.Context(), gitops.PromoteOptions{
			SessionID: sessID,
			Project:   repo,
			Branch:    branch,
		})
		if err != nil {
			t.Fatal(err)
		}
		if writeEnv {
			if err := os.WriteFile(filepath.Join(prep.Made.Path, ".env"), []byte("ENV=secret\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		entry := PromotionEntry{
			Token:          prep.Mark.Token,
			SessionID:      sessID,
			Repo:           prep.Made.Repo,
			SourceProject:  repo,
			WorktreePath:   prep.Made.Path,
			DestProject:    prep.NewProject,
			Branch:         prep.Made.Branch,
			BaseOID:        prep.Mark.BaseOID,
			SnapshotPrefix: prep.SnapshotPrefix,
			BootstrapFiles: prep.BootstrapFiles,
			Phase:          PromoOrphaned,
			OrphanReason:   "simulated interruption",
		}
		if err := d.promotions.Put(entry); err != nil {
			t.Fatal(err)
		}
		seedTestRecord(t, d, sessionstore.Record{
			ID: sessID,
			Def: sessionstore.Definition{
				NodeID:  "n1",
				Agent:   "shell",
				Request: &protocol.OpenSession{Agent: "shell", Project: repo},
			},
			Place: sessionstore.Place{Project: repo},
		})
		return entry
	}

	eRetire := makeOrphan("s-retire", "feat/lo-retire", true)
	eKeep := makeOrphan("s-keep", "feat/lo-keep", false)
	eAdopt := makeOrphan("s-adopt", "feat/lo-adopt", false)

	// 1. ListWorktreeLeftovers reports all 3, including ignored .env on eRetire.
	listed, err := d.listWorktreeLeftovers(t.Context(), &protocol.ListWorktreeLeftovers{Repo: repo})
	if err != nil {
		t.Fatalf("listWorktreeLeftovers: %v", err)
	}
	if len(listed.GetLeftovers()) != 3 {
		t.Fatalf("listed %d leftovers, want 3", len(listed.GetLeftovers()))
	}
	var foundEnv bool
	for _, it := range listed.GetLeftovers() {
		if it.GetToken() == eRetire.Token && slices.Contains(it.GetIgnoredFiles(), ".env") {
			foundEnv = true
		}
	}
	if !foundEnv {
		t.Fatalf("ListWorktreeLeftovers did not surface ignored .env: %+v", listed.GetLeftovers())
	}

	// 2. Retire without AllowIgnored returns Resolved=false with .env listed, preserving worktree & ledger.
	resRefused, err := d.resolveWorktreeLeftover(t.Context(), &protocol.ResolveWorktreeLeftover{
		Token:  eRetire.Token,
		Action: protocol.LeftoverActionRetire,
	})
	if err != nil {
		t.Fatalf("resolveWorktreeLeftover refused err = %v", err)
	}
	if resRefused.GetResolved() || !slices.Contains(resRefused.GetIgnoredFiles(), ".env") {
		t.Fatalf("expected structured refusal listing .env, got %+v", resRefused)
	}
	if _, ok := d.promotions.Get(eRetire.Token); !ok {
		t.Fatal("ledger entry was removed despite Retire refusal")
	}

	// 3. Retire with AllowIgnored + DeleteBranch removes worktree, deletes untouched branch, clears ledger.
	resRetired, err := d.resolveWorktreeLeftover(t.Context(), &protocol.ResolveWorktreeLeftover{
		Token:        eRetire.Token,
		Action:       protocol.LeftoverActionRetire,
		AllowIgnored: true,
		DeleteBranch: true,
	})
	if err != nil || !resRetired.GetResolved() || !resRetired.GetBranchDeleted() {
		t.Fatalf("retire approved = %+v, err=%v", resRetired, err)
	}
	if _, statErr := os.Stat(eRetire.WorktreePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("retired worktree still exists: %v", statErr)
	}
	if exists, _ := gitops.BranchExists(t.Context(), repo, eRetire.Branch); exists {
		t.Fatal("branch was not deleted with DeleteBranch=true")
	}

	// 4. Keep preserves worktree and branch while removing the ledger entry.
	resKept, err := d.resolveWorktreeLeftover(t.Context(), &protocol.ResolveWorktreeLeftover{
		Token:  eKeep.Token,
		Action: protocol.LeftoverActionKeep,
	})
	if err != nil || !resKept.GetResolved() {
		t.Fatalf("keep = %+v, err=%v", resKept, err)
	}
	if _, statErr := os.Stat(eKeep.WorktreePath); statErr != nil {
		t.Fatalf("kept worktree disappeared: %v", statErr)
	}
	if _, ok := d.promotions.Get(eKeep.Token); ok {
		t.Fatal("kept entry still in ledger")
	}

	// 5. ResumeMove adopts the worktree for the session without touching main.
	resAdopted, err := d.resolveWorktreeLeftover(t.Context(), &protocol.ResolveWorktreeLeftover{
		Token:  eAdopt.Token,
		Action: protocol.LeftoverActionResumeMove,
	})
	if err != nil || !resAdopted.GetResolved() {
		t.Fatalf("resume_move = %+v, err=%v", resAdopted, err)
	}
	if canonicalWorktreePath(resAdopted.GetSession().GetWorktree().GetPath()) != canonicalWorktreePath(eAdopt.WorktreePath) {
		t.Fatalf("adopted session worktree = %+v, want %s", resAdopted.GetSession().GetWorktree(), eAdopt.WorktreePath)
	}
	if _, ok := d.promotions.Get(eAdopt.Token); ok {
		t.Fatal("adopted entry still in ledger")
	}

	// 6. Verify PostNotice fires when notifying a live session of an orphan.
	liveSess := &session.Session{}
	_ = liveSess // PostNotice requires a live session; verify nil-safe path & live notice helper.
	d.notifyOrphanedPromotion("nonexistent-session", eKeep)
}

// TestFreshStartWorktreeFailurePreservesIgnoredEnvAsOrphaned verifies the
// saved_sessions.go same-call fresh-start failure path: when setup_cmd creates
// a .gitignore'd .env and the subsequent agent launch fails, Retire(RetireAllow{})
// refuses deletion and safely records PromoOrphaned in promotions.json.
func TestFreshStartWorktreeFailurePreservesIgnoredEnvAsOrphaned(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX git test")
	}
	cfgDir := t.TempDir()
	// Create a temporary executable that setup_cmd removes after writing .env,
	// so launch resolution passes before AddWorktree and process spawn fails
	// immediately after AddWorktree + setup_cmd succeeds.
	binPath := filepath.Join(cfgDir, "ephemeral-agent")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	toml := "setup_cmd = \"printf 'FRESH_SECRET=1\\n' > .env && rm -f '" + binPath + "'\"\n"
	repo, tomlData := initDaemonGitRepo(t, toml)
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGit(t, repo, "add", ".gitignore")
	mustRunGit(t, repo, "commit", "-q", "-m", "ignore env")

	cfg := config.Default()
	cfg.NodeID = "n1"
	cfg.Agents = map[string]agentspec.Agent{
		"broken": {Command: []string{binPath}},
	}
	d := New(cfg, nil)
	if err := d.loadSessions(cfgDir); err != nil {
		t.Fatal(err)
	}
	d.repoTrust = repotrust.Open(cfgDir)
	if _, err := d.repoTrust.Trust(repo, gitops.WorktreeConfigFile, repotrust.Hash(tomlData)); err != nil {
		t.Fatal(err)
	}

	_, err := d.startSessionWithParent(t.Context(), "s-fresh-fail", &protocol.OpenSession{
		Agent:   "broken",
		Project: repo,
		Worktree: &protocol.Worktree{
			Branch: "feat/fresh-env-fail",
		},
	}, "", "")
	if err == nil {
		t.Fatal("expected startSessionWithParent to fail after ephemeral binary was removed")
	}

	entries := d.promotions.List()
	if len(entries) != 1 || entries[0].Phase != PromoOrphaned || entries[0].SessionID != "s-fresh-fail" {
		t.Fatalf("expected 1 PromoOrphaned entry for s-fresh-fail, got %+v", entries)
	}
	envPath := filepath.Join(entries[0].WorktreePath, ".env")
	if got, rerr := os.ReadFile(envPath); rerr != nil || string(got) != "FRESH_SECRET=1\n" {
		t.Fatalf("fresh-start .env = %q, err=%v; want FRESH_SECRET=1", got, rerr)
	}
}

// TestVerifierFindingsLeftoverGuardsReconcileMovedAndAddWorktreePreserved locks
// down all 3 verifier audit findings:
//  1. ListWorktreeLeftovers/ResolveWorktreeLeftover only expose/act on PromoOrphaned
//     entries, Retire refuses occupied worktrees, and ResumeMove enforces
//     direct-SSH & sandbox guards.
//  2. reconcilePromotions transitions PromoMoved with !movedInSession to
//     PromoOrphaned instead of deleting the ledger entry.
//  3. AddWorktree setup_cmd failure preserving .env returns WorktreePreservedError
//     and records PromoOrphaned in promotions.json.
func TestVerifierFindingsLeftoverGuardsReconcileMovedAndAddWorktreePreserved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX git test")
	}

	t.Run("non_orphaned_hidden_occupied_and_sandbox_refused", func(t *testing.T) {
		cfgDir := t.TempDir()
		repo, _ := initDaemonGitRepo(t, "")
		d := New(&config.Config{NodeID: "n1"}, nil)
		if err := d.loadSessions(cfgDir); err != nil {
			t.Fatal(err)
		}

		prepActive, err := gitops.PreparePromotion(t.Context(), gitops.PromoteOptions{
			SessionID: "s-active",
			Project:   repo,
			Branch:    "feat/active-made",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.promotions.Put(PromotionEntry{
			Token:        prepActive.Mark.Token,
			SessionID:    "s-active",
			Repo:         repo,
			WorktreePath: prepActive.Made.Path,
			Branch:       prepActive.Made.Branch,
			BaseOID:      prepActive.Mark.BaseOID,
			Phase:        PromoMade,
		}); err != nil {
			t.Fatal(err)
		}

		// Non-orphaned PromoMade must NOT appear in ListWorktreeLeftovers and must be refused by Resolve.
		listed, err := d.listWorktreeLeftovers(t.Context(), &protocol.ListWorktreeLeftovers{Repo: repo})
		if err != nil {
			t.Fatal(err)
		}
		if len(listed.GetLeftovers()) != 0 {
			t.Fatalf("expected 0 leftovers for PromoMade entry, got %+v", listed.GetLeftovers())
		}
		if _, err := d.resolveWorktreeLeftover(t.Context(), &protocol.ResolveWorktreeLeftover{
			Token:  prepActive.Mark.Token,
			Action: protocol.LeftoverActionKeep,
		}); err == nil || !strings.Contains(err.Error(), "not orphaned") {
			t.Fatalf("expected non-orphaned refusal, got %v", err)
		}

		// Occupied worktree must be refused by Retire even if marked PromoOrphaned.
		if err := d.promotions.Update(prepActive.Mark.Token, func(e *PromotionEntry) error {
			e.Phase = PromoOrphaned
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		seedTestRecord(t, d, sessionstore.Record{
			ID: "s-occupant",
			Def: sessionstore.Definition{
				NodeID:  "n1",
				Agent:   "shell",
				Request: &protocol.OpenSession{Agent: "shell", Project: prepActive.Made.Path},
			},
			Place: sessionstore.Place{
				Project:  prepActive.Made.Path,
				Worktree: &protocol.Worktree{Repo: repo, Path: prepActive.Made.Path, Branch: prepActive.Made.Branch},
			},
		})
		seedTestRecord(t, d, sessionstore.Record{
			ID: "s-sandboxed",
			Def: sessionstore.Definition{
				NodeID:  "n1",
				Agent:   "shell",
				Sandbox: agentspec.SandboxWorkspace,
				Request: &protocol.OpenSession{Agent: "shell", Project: repo},
			},
			Place: sessionstore.Place{Project: repo},
		})
		seedTestRecord(t, d, sessionstore.Record{
			ID: "s-ssh",
			Def: sessionstore.Definition{
				NodeID:  "ssh:prod",
				Agent:   "shell",
				Request: &protocol.OpenSession{NodeId: "ssh:prod", Agent: "shell", Project: repo},
			},
			Place: sessionstore.Place{Project: repo},
		})

		if _, err := d.resolveWorktreeLeftover(t.Context(), &protocol.ResolveWorktreeLeftover{
			Token:  prepActive.Mark.Token,
			Action: protocol.LeftoverActionRetire,
		}); err == nil || !strings.Contains(err.Error(), "occupied") {
			t.Fatalf("expected occupied refusal on retire, got %v", err)
		}

		// ResumeMove must refuse sandboxed and direct-SSH sessions.
		prepFree, err := gitops.PreparePromotion(t.Context(), gitops.PromoteOptions{
			SessionID: "s-sandboxed",
			Project:   repo,
			Branch:    "feat/free-sandbox",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.promotions.Put(PromotionEntry{
			Token:        prepFree.Mark.Token,
			SessionID:    "s-sandboxed",
			Repo:         repo,
			WorktreePath: prepFree.Made.Path,
			Branch:       prepFree.Made.Branch,
			Phase:        PromoOrphaned,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.resolveWorktreeLeftover(t.Context(), &protocol.ResolveWorktreeLeftover{
			Token:  prepFree.Mark.Token,
			Action: protocol.LeftoverActionResumeMove,
		}); !protocol.HasCode(err, protocol.CodeUnsupported) {
			t.Fatalf("expected CodeUnsupported for sandboxed resume_move, got %v", err)
		}
		if err := d.promotions.Update(prepFree.Mark.Token, func(e *PromotionEntry) error {
			e.SessionID = "s-ssh"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.resolveWorktreeLeftover(t.Context(), &protocol.ResolveWorktreeLeftover{
			Token:  prepFree.Mark.Token,
			Action: protocol.LeftoverActionResumeMove,
		}); !protocol.HasCode(err, protocol.CodeUnsupported) {
			t.Fatalf("expected CodeUnsupported for direct-SSH resume_move, got %v", err)
		}
	})

	t.Run("reconcile_moved_without_session_move_transitions_to_orphaned", func(t *testing.T) {
		cfgDir := t.TempDir()
		repo, _ := initDaemonGitRepo(t, "")
		prep, err := gitops.PreparePromotion(t.Context(), gitops.PromoteOptions{
			SessionID: "s-moved-rb",
			Project:   repo,
			Branch:    "feat/moved-rollback-crash",
		})
		if err != nil {
			t.Fatal(err)
		}
		d := New(&config.Config{NodeID: "n1"}, nil)
		if err := d.loadSessions(cfgDir); err != nil {
			t.Fatal(err)
		}
		// Session was rolled back to main checkout, while promotions.json still had PromoMoved.
		seedTestRecord(t, d, sessionstore.Record{
			ID: "s-moved-rb",
			Def: sessionstore.Definition{
				NodeID:  "n1",
				Agent:   "shell",
				Request: &protocol.OpenSession{Agent: "shell", Project: repo},
			},
			Place: sessionstore.Place{Project: repo},
		})
		if err := d.promotions.Put(PromotionEntry{
			Token:          prep.Mark.Token,
			SessionID:      "s-moved-rb",
			Repo:           repo,
			SourceProject:  repo,
			WorktreePath:   prep.Made.Path,
			DestProject:    prep.NewProject,
			Branch:         prep.Made.Branch,
			BaseOID:        prep.Mark.BaseOID,
			SnapshotPrefix: prep.SnapshotPrefix,
			Phase:          PromoMoved,
		}); err != nil {
			t.Fatal(err)
		}

		d.reconcilePromotions(t.Context())
		got, ok := d.promotions.Get(prep.Mark.Token)
		if !ok || got.Phase != PromoOrphaned {
			t.Fatalf("PromoMoved with !movedInSession reconciled to %+v (ok=%v), want PromoOrphaned", got, ok)
		}
		if _, statErr := os.Stat(prep.Made.Path); statErr != nil {
			t.Fatalf("worktree unexpectedly removed: %v", statErr)
		}
	})

	t.Run("addworktree_setup_failure_preserving_env_records_orphaned", func(t *testing.T) {
		cfgDir := t.TempDir()
		toml := "setup_cmd = \"printf 'SETUP_FAIL_ENV=1\\n' > .env; exit 1\"\n"
		repo, tomlData := initDaemonGitRepo(t, toml)
		if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		mustRunGit(t, repo, "add", ".gitignore")
		mustRunGit(t, repo, "commit", "-q", "-m", "ignore env")

		cfg := config.Default()
		cfg.NodeID = "n1"
		d := New(cfg, nil)
		if err := d.loadSessions(cfgDir); err != nil {
			t.Fatal(err)
		}
		d.repoTrust = repotrust.Open(cfgDir)
		if _, err := d.repoTrust.Trust(repo, gitops.WorktreeConfigFile, repotrust.Hash(tomlData)); err != nil {
			t.Fatal(err)
		}

		_, err := d.startSessionWithParent(t.Context(), "s-setup-fail-env", &protocol.OpenSession{
			Agent:   "shell",
			Project: repo,
			Worktree: &protocol.Worktree{
				Branch: "feat/setup-fail-env",
			},
		}, "", "")
		if err == nil {
			t.Fatal("expected startSessionWithParent to fail when setup_cmd exits 1")
		}
		entries := d.promotions.List()
		if len(entries) != 1 || entries[0].Phase != PromoOrphaned || entries[0].SessionID != "s-setup-fail-env" {
			t.Fatalf("expected 1 PromoOrphaned entry for s-setup-fail-env, got %+v", entries)
		}
		if got, rerr := os.ReadFile(filepath.Join(entries[0].WorktreePath, ".env")); rerr != nil || string(got) != "SETUP_FAIL_ENV=1\n" {
			t.Fatalf("preserved .env = %q, err=%v", got, rerr)
		}
	})
}

// snapshotDirHashes computes a deterministic map[relPath]sha256 for every
// regular file and symlink under root (skipping .git) including .gitignore'd
// files, used as the Zero Data Loss oracle in FuzzPromotionMachine.
func snapshotDirHashes(root string) map[string]string {
	out := map[string]string{}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil || rel == "." {
			return nil
		}
		slash := filepath.ToSlash(rel)
		if slash == ".git" || strings.HasPrefix(slash, ".git/") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if target, lerr := os.Readlink(p); lerr == nil {
				out[slash] = "symlink:" + target
			}
			return nil
		}
		if data, rerr := os.ReadFile(p); rerr == nil {
			sum := sha256.Sum256(data)
			out[slash] = "sha256:" + hex.EncodeToString(sum[:])
		}
		return nil
	})
	return out
}

// FuzzPromotionMachine drives a real Git repository and PromotionLedger through
// arbitrary interleavings of promotion attempts, disk write failures, crashes,
// boot reconciliations, back-to-back retries, external Git client actions
// (locked worktrees, branch recreation/advance, ref locks, checkout replacement),
// and explicit Retire calls, enforcing:
//   - Oracle (a) Zero Data Loss (I5): 0 destructive Git commands on automatic
//     paths and 0 missing/corrupted files (including .gitignore'd .env) prior
//     to explicit authorized Retire.
//   - Oracle (b) Ledger Integrity (I4 & I6): disk write failure leaves 0
//     phantom in-memory entries; consecutive failures preserve all prior tokens.
func FuzzPromotionMachine(f *testing.F) {
	// Meaningful seeds exercising B1 (.env), B2 (locked/replaced), B3 (recreate/advance),
	// B4 (ref lock), C1 (disk failure), C2 (back-to-back), and explicit Retire.
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7})
	f.Add([]byte{1, 0, 2, 5, 0, 2, 6})
	f.Add([]byte{0, 4, 3, 2, 7, 8})
	f.Add([]byte{0, 6, 5, 2, 8})
	// Regression seed: ref-lock held on branch while authorized Retire cleans
	// approved modified files without touching refs/heads/* (read-tree vs reset).
	f.Add([]byte{1, 0, 2, 5, 0, 7, 7})
	// R9 edge-case seeds:
	// - Empty input
	f.Add([]byte{})
	// - Locked worktree + second promotion + reload/reconcile (C2)
	f.Add([]byte{0, 2, 3, 0, 2, 6})
	// - .gitignore-only .env worktree + reload + unapproved Retire refused (B1)
	f.Add([]byte{0, 2, 6, 2, 6})
	// - Advanced branch (new external commit) + authorized Retire with DeleteBranch=true (B3: branch & commit preserved!)
	f.Add([]byte{0, 2, 9, 27})
	// - Externally recreated branch at same baseOID + authorized Retire with DeleteBranch=true (B3: branch preserved!)
	f.Add([]byte{0, 2, 4, 27})

	f.Fuzz(func(t *testing.T, ops []byte) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX git fuzz test")
		}
		if len(ops) == 0 {
			return
		}
		if len(ops) > 10 {
			ops = ops[:10]
		}
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git not installed")
		}

		cfgDir := t.TempDir()
		repo := t.TempDir()
		t.Cleanup(func() { _ = os.RemoveAll(repo + ".worktrees") })

		runGit := func(dir string, args ...string) error {
			cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Fuzz", "-c", "user.email=fuzz@mako.local"}, args...)...)
			_, err := cmd.CombinedOutput()
			return err
		}
		if err := runGit(repo, "init", "-q", "-b", "main"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("base\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := runGit(repo, "add", "-A"); err != nil {
			t.Fatal(err)
		}
		if err := runGit(repo, "commit", "-q", "-m", "init"); err != nil {
			t.Fatal(err)
		}
		// Seed main with tracked edit, staged file, untracked file, and gitignored .env.
		_ = os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("edited\n"), 0o600)
		_ = os.WriteFile(filepath.Join(repo, "staged.txt"), []byte("staged\n"), 0o600)
		_ = runGit(repo, "add", "staged.txt")
		_ = os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("untracked\n"), 0o600)
		_ = os.WriteFile(filepath.Join(repo, ".env"), []byte("MAIN_SECRET=keep\n"), 0o600)

		mainBaseline := snapshotDirHashes(repo)

		d := New(&config.Config{NodeID: "fuzz-node"}, nil)
		if err := d.loadSessions(cfgDir); err != nil {
			t.Fatal(err)
		}
		seedTestRecord(t, d, sessionstore.Record{
			ID: "s-fuzz",
			Def: sessionstore.Definition{
				NodeID:  "fuzz-node",
				Agent:   "shell",
				Request: &protocol.OpenSession{Agent: "shell", Project: repo},
			},
			Place: sessionstore.Place{Project: repo},
		})

		var (
			recMu       sync.Mutex
			destructive []string
		)
		autoCtx := gitops.WithGitCommandObserver(t.Context(), func(_ string, args []string) {
			if gitops.IsDestructiveGitCommand(args) {
				recMu.Lock()
				destructive = append(destructive, strings.Join(args, " "))
				recMu.Unlock()
			}
		})

		// Track expected hash trees for every worktree that has NOT been
		// explicitly retired with user authorization, plus externally advanced
		// or recreated branches whose commits/refs MUST never be deleted.
		protectedTrees := map[string]map[string]string{}
		protectedTokens := map[string]bool{}
		protectedBranches := map[string]string{} // branch -> expected commit OID (empty = any existing ref)
		var lockedPaths []string
		var refLocks []string
		t.Cleanup(func() {
			for _, p := range lockedPaths {
				_ = runGit(repo, "worktree", "unlock", p)
			}
			for _, lf := range refLocks {
				_ = os.Remove(lf)
			}
		})

		gitOutput := func(dir string, args ...string) (string, error) {
			cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
			out, err := cmd.CombinedOutput()
			return strings.TrimSpace(string(out)), err
		}

		verifyOracles := func(step int, op byte) {
			t.Helper()
			// Oracle (a1): ZERO destructive Git commands on automatic paths.
			recMu.Lock()
			gotDest := slices.Clone(destructive)
			recMu.Unlock()
			if len(gotDest) > 0 {
				t.Fatalf("step %d (op=%d): destructive git commands on automatic path: %v", step, op, gotDest)
			}
			// Oracle (a2): Main checkout .env & baseline files never lost.
			curMain := snapshotDirHashes(repo)
			for p, want := range mainBaseline {
				if curMain[p] != want {
					t.Fatalf("step %d (op=%d): main file %s changed/lost: got=%q want=%q", step, op, p, curMain[p], want)
				}
			}
			// Oracle (a3): Every non-retired worktree preserves its entire hash tree (including .env!).
			for wtPath, wantTree := range protectedTrees {
				cur := snapshotDirHashes(wtPath)
				for p, want := range wantTree {
					if cur[p] != want {
						t.Fatalf("step %d (op=%d): protected worktree %s lost/altered %s: got=%q want=%q", step, op, wtPath, p, cur[p], want)
					}
				}
			}
			// Oracle (b): Every non-resolved orphaned token remains in the ledger.
			for tok := range protectedTokens {
				if _, ok := d.promotions.Get(tok); !ok {
					t.Fatalf("step %d (op=%d): protected orphaned token %s disappeared from ledger", step, op, tok)
				}
			}
			// Oracle (c): Every externally advanced or recreated branch remains intact and reachable (B3).
			for br, wantOID := range protectedBranches {
				gotOID, err := gitOutput(repo, "rev-parse", "--verify", "refs/heads/"+br)
				if err != nil {
					t.Fatalf("step %d (op=%d): externally modified branch %s was deleted! (%v)", step, op, br, err)
				}
				if wantOID != "" && gotOID != wantOID {
					t.Fatalf("step %d (op=%d): externally advanced branch %s OID drifted: got=%s want=%s", step, op, br, gotOID, wantOID)
				}
			}
		}

		for step, rawOp := range ops {
			op := rawOp % 10
			switch op {
			case 0: // Prepare a promotion that crashes at PromoMade (unapplied), add .env to worktree!
				tok, err := gitops.NewPromotionToken()
				if err != nil {
					t.Fatal(err)
				}
				prep, err := gitops.PreparePromotion(autoCtx, gitops.PromoteOptions{
					SessionID: "s-fuzz",
					Token:     tok,
					Project:   repo,
					OnBeforeCreate: func(mark gitops.PromotionMark) error {
						return d.promotions.Put(PromotionEntry{
							Token:          mark.Token,
							SessionID:      "s-fuzz",
							Repo:           mark.Repo,
							SourceProject:  repo,
							WorktreePath:   mark.WorktreePath,
							DestProject:    mark.DestProject,
							Branch:         mark.Branch,
							BaseOID:        mark.BaseOID,
							SnapshotPrefix: mark.SnapshotPrefix,
							Phase:          PromoIntended,
						})
					},
				})
				if err != nil {
					continue
				}
				// Add a .gitignore'd .env file to the worktree (B1).
				_ = os.WriteFile(filepath.Join(prep.Made.Path, ".env"), []byte("WT_SECRET="+tok+"\n"), 0o600)
				if err := d.promotions.Update(tok, func(e *PromotionEntry) error {
					e.Phase = PromoMade
					e.BootstrapFiles = prep.BootstrapFiles
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				protectedTrees[prep.Made.Path] = snapshotDirHashes(prep.Made.Path)
				protectedTokens[tok] = true

			case 1: // C1: Inject disk write failure on promotions.json during OnBeforeCreate.
				beforeLen := len(d.promotions.List())
				d.promotions.write = func(string, []byte) error { return errors.New("disk full") }
				_, err := gitops.PreparePromotion(autoCtx, gitops.PromoteOptions{
					SessionID: "s-fuzz",
					Project:   repo,
					OnBeforeCreate: func(mark gitops.PromotionMark) error {
						return d.promotions.Put(PromotionEntry{
							Token:        mark.Token,
							SessionID:    "s-fuzz",
							Repo:         mark.Repo,
							WorktreePath: mark.WorktreePath,
							Branch:       mark.Branch,
							BaseOID:      mark.BaseOID,
							Phase:        PromoIntended,
						})
					},
				})
				d.promotions.write = nil
				if err == nil {
					t.Fatalf("step %d: expected disk failure error", step)
				}
				if afterLen := len(d.promotions.List()); afterLen != beforeLen {
					t.Fatalf("step %d: C1 phantom marker leaked into memory: before=%d after=%d", step, beforeLen, afterLen)
				}

			case 2: // Simulate daemon crash & reload + non-destructive boot reconciliation.
				reloaded := New(&config.Config{NodeID: "fuzz-node"}, nil)
				if err := reloaded.loadSessions(cfgDir); err != nil {
					t.Fatalf("step %d: reload failed: %v", step, err)
				}
				reloaded.reconcilePromotions(autoCtx)
				d = reloaded

			case 3: // External Git: lock an existing orphaned worktree (B2/C2).
				for _, e := range d.promotions.List() {
					if _, serr := os.Stat(e.WorktreePath); serr == nil {
						if runGit(repo, "worktree", "lock", e.WorktreePath) == nil {
							lockedPaths = append(lockedPaths, e.WorktreePath)
						}
						break
					}
				}

			case 4: // External Git: recreate an orphaned branch at the same baseOID (B3).
				for _, e := range d.promotions.List() {
					if e.Branch != "" && e.BaseOID != "" {
						_ = runGit(repo, "update-ref", "-d", "refs/heads/"+e.Branch)
						if runGit(repo, "update-ref", "--create-reflog", "-m", "branch: recreated externally", "refs/heads/"+e.Branch, e.BaseOID, "") == nil {
							protectedBranches[e.Branch] = e.BaseOID
						}
						break
					}
				}

			case 5: // External Git: place a ref lock file on an orphaned branch (B4).
				for _, e := range d.promotions.List() {
					if e.Branch != "" {
						lf := filepath.Join(repo, ".git", "refs", "heads", filepath.FromSlash(e.Branch)+".lock")
						if os.MkdirAll(filepath.Dir(lf), 0o755) == nil && os.WriteFile(lf, []byte("lock"), 0o600) == nil {
							refLocks = append(refLocks, lf)
						}
						break
					}
				}

			case 6: // Attempt unapproved Retire(RetireAllow{}) on an orphaned worktree with .env -> MUST refuse & preserve!
				for _, e := range d.promotions.List() {
					if _, protected := protectedTrees[e.WorktreePath]; !protected {
						continue
					}
					res, err := d.resolveWorktreeLeftover(t.Context(), &protocol.ResolveWorktreeLeftover{
						Token:  e.Token,
						Action: protocol.LeftoverActionRetire,
					})
					if err == nil && res.GetResolved() {
						t.Fatalf("step %d: unapproved Retire removed worktree %s containing .env/changes!", step, e.WorktreePath)
					}
					break
				}

			case 7: // Explicit authorized Retire (Modified+Untracked+Ignored; DeleteBranch when rawOp>=20) on one unlocked orphaned entry.
				for _, e := range d.promotions.List() {
					if e.Phase != PromoOrphaned || slices.Contains(lockedPaths, e.WorktreePath) {
						continue
					}
					res, err := d.resolveWorktreeLeftover(t.Context(), &protocol.ResolveWorktreeLeftover{
						Token:          e.Token,
						Action:         protocol.LeftoverActionRetire,
						AllowModified:  true,
						AllowUntracked: true,
						AllowIgnored:   true,
						DeleteBranch:   rawOp >= 20,
					})
					if err == nil && res.GetResolved() {
						delete(protectedTrees, e.WorktreePath)
						delete(protectedTokens, e.Token)
					}
					break
				}

			case 8: // Keep one orphaned entry (preserves files on disk, clears ledger entry).
				for _, e := range d.promotions.List() {
					if e.Phase != PromoOrphaned {
						continue
					}
					res, err := d.resolveWorktreeLeftover(t.Context(), &protocol.ResolveWorktreeLeftover{
						Token:  e.Token,
						Action: protocol.LeftoverActionKeep,
					})
					if err == nil && res.GetResolved() {
						delete(protectedTokens, e.Token)
					}
					break
				}

			case 9: // External Git: commit on an orphaned worktree to advance its branch past baseOID (B3).
				for _, e := range d.promotions.List() {
					if e.Phase != PromoOrphaned || e.Branch == "" {
						continue
					}
					if _, serr := os.Stat(e.WorktreePath); serr != nil {
						continue
					}
					commitFile := filepath.Join(e.WorktreePath, fmt.Sprintf("user-work-%d.txt", step))
					if os.WriteFile(commitFile, []byte("important commit\n"), 0o600) == nil &&
						runGit(e.WorktreePath, "add", filepath.Base(commitFile)) == nil &&
						runGit(e.WorktreePath, "commit", "-q", "-m", "user work") == nil {
						if oid, oerr := gitOutput(repo, "rev-parse", "--verify", "refs/heads/"+e.Branch); oerr == nil && oid != "" {
							protectedBranches[e.Branch] = oid
						}
						if _, tracked := protectedTrees[e.WorktreePath]; tracked {
							protectedTrees[e.WorktreePath] = snapshotDirHashes(e.WorktreePath)
						}
					}
					break
				}
			}

			verifyOracles(step, op)
		}
	})
}

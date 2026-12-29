//go:build mutation_gate

package daemon

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type semanticMutant struct {
	name       string
	invariant  string
	relFile    string // repo-relative path to production .go file
	target     string // exact snippet to replace
	mutated    string // injected invariant-breaking mutation
	pkg        string // Go package to run target test in
	testRegexp string // -run regexp of oracle / integration test that MUST kill this mutant
}

// TestPR173SemanticMutationGate applies concrete invariant-breaking mutations
// to real production source files via `go test -overlay` (leaving the working
// tree untouched) and verifies that our fuzzer oracles and integration tests
// reliably compile and KILL every single mutant (pr173-plan.md §7.4 #5, AGENTS.md #5).
func TestPR173SemanticMutationGate(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping overlay compilation mutation gate in -short mode")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not in PATH")
	}
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", "..", ".."))

	mutants := []semanticMutant{
		{
			name:      "1_unguarded_shutdown_capture",
			invariant: "I1 (CaptureShutdown must skip PhaseStarting/stopped runs)",
			relFile:   "internal/app/daemon/sessionstore/sinks.go",
			target: `			r := s.runs[snap.SessionID]
			if r == nil || !r.reportsToRecord(r.persist.Phase) {
				continue
			}`,
			mutated:    `			_ = s.runs[snap.SessionID]`,
			pkg:        "./internal/app/daemon/sessionstore",
			testRegexp: "^FuzzStoreOps$",
		},
		{
			name:       "2_missing_home_gate_exclusion",
			invariant:  "I3 / #187-2 (TryAcquireHomeExclusive must block while HomeReadGate or active Run holds agent)",
			relFile:    "internal/app/daemon/sessionstore/lease.go",
			target:     `busy += s.activeAgentCountLocked(a)`,
			mutated:    `if false { busy += s.activeAgentCountLocked(a) }`,
			pkg:        "./internal/app/daemon/sessionstore",
			testRegexp: "^TestHomeGateSharedAndExclusive$",
		},
		{
			name:       "3_dropped_sandbox_floor_on_parent_close",
			invariant:  "I8 / #187-3 (immutable ExecRef parent sandbox floor must survive parent close)",
			relFile:    "internal/app/daemon/launchgate/origin.go",
			target:     `if !o.Parent.IsZero() {`,
			mutated:    `if !o.Parent.IsZero() && o.Parent.Active() {`,
			pkg:        "./internal/app/daemon/launchgate",
			testRegexp: "^FuzzSandboxForLattice$",
		},
		{
			name:      "4_abort_run_clobbers_independent_meta",
			invariant: "I1 (AbortRun must never mutate committed Record.Meta or Record.Checkpoint)",
			relFile:   "internal/app/daemon/sessionstore/store.go",
			target: `	if b, ok := tx.baseRuns[id]; ok && b.run == r && !tx.deletedRuns[id] {
		if tx.nextPersists[id].Phase != PhaseStarting {
			return nil
		}
		delete(tx.nextPersists, id)
		delete(tx.nextPersistTokens, id)
		delete(tx.updatedRuns, id)
		markFlag(&tx.deletedRuns, id)
		tx.dirty = true
	}`,
			mutated: `	if b, ok := tx.baseRuns[id]; ok && b.run == r && !tx.deletedRuns[id] {
		if tx.nextPersists[id].Phase != PhaseStarting {
			return nil
		}
		delete(tx.nextPersists, id)
		delete(tx.nextPersistTokens, id)
		delete(tx.updatedRuns, id)
		markFlag(&tx.deletedRuns, id)
		if rec := tx.mutRecord(id); rec != nil {
			rec.Meta.Name = ""
			rec.Checkpoint = nil
		}
		tx.dirty = true
	}`,
			pkg:        "./internal/app/daemon/sessionstore",
			testRegexp: "^FuzzStoreOps$",
		},
		{
			name:       "5_destructive_cleanup_deletes_ignored_env",
			invariant:  "I5 / B1 (Retire must refuse unapproved .gitignore'd .env files)",
			relFile:    "internal/dev/gitops/retire.go",
			target:     `unapprovedIgnored := len(files.Ignored) > 0 && !allow.Ignored`,
			mutated:    `unapprovedIgnored := false`,
			pkg:        "./internal/dev/gitops",
			testRegexp: "^TestRetireB1IgnoredEnvSurvival$",
		},
		{
			name:       "6a_scope_probe_leaks_into_run_sinks",
			invariant:  "I8 / D2 (ScopeProbe must be barred from all Run* sinks)",
			relFile:    "internal/app/daemon/sessionstore/sinks.go",
			target:     `return !r.exec.ended.Load() && ExecScope(r.exec.scope.Load()) >= ScopeBootstrap`,
			mutated:    `return !r.exec.ended.Load()`,
			pkg:        "./internal/app/daemon/sessionstore",
			testRegexp: "^FuzzExecAuthority$",
		},
		{
			name:       "6b_scope_probe_promoted_by_commit_run",
			invariant:  "I8 / D2 (CommitRun must promote ScopeBootstrap only, never ScopeProbe)",
			relFile:    "internal/app/daemon/sessionstore/store.go",
			target:     `if e := upd.run.exec; e != nil && !e.ended.Load() && ExecScope(e.scope.Load()) == ScopeBootstrap {`,
			mutated:    `if e := upd.run.exec; e != nil && !e.ended.Load() && ExecScope(e.scope.Load()) <= ScopeBootstrap {`,
			pkg:        "./internal/app/daemon/sessionstore",
			testRegexp: "^FuzzExecAuthority$",
		},
		{
			name:      "6c_stale_exec_ref_admitted_after_end",
			invariant: "I7 / D1-D3 (ExecRef.Check must reject ended/replaced Exec handles)",
			relFile:   "internal/app/daemon/sessionstore/exec.go",
			target: `	if e.ended.Load() {
		return ErrExecEnded
	}
	s := e.store
	s.mu.RLock()
	curRun := s.runs[e.run.sessionID]
	current := curRun == e.run && curRun.exec == e && !e.ended.Load()
	sc := ExecScope(e.scope.Load())
	s.mu.RUnlock()
	if !current {
		return ErrExecEnded
	}`,
			mutated: `	s := e.store
	s.mu.RLock()
	sc := ExecScope(e.scope.Load())
	s.mu.RUnlock()`,
			pkg:        "./internal/app/daemon/sessionstore",
			testRegexp: "^FuzzExecAuthority$",
		},
		{
			name:      "7_reattached_codex_ignores_record_sandbox",
			invariant: "I9 / #184-4 (reattached sandboxed Codex controls must honor Record.Def.Sandbox)",
			relFile:   "internal/app/daemon/codexbridge/controls.go",
			target: `func (b *Bridge) isSandboxedLocked() bool {
	if b.sandboxed {
		return true
	}
	if b.launchCfg != nil && (b.launchCfg.Sandboxed || b.launchCfg.Sandbox != nil) {
		return true
	}
	if b.run != nil && b.run.Persist().Launch.Sandbox != "" {
		return true
	}
	if b.store != nil && b.sessionID != "" {
		if mode, known := b.store.Sandbox(b.sessionID); known && mode != "" {
			return true
		}
	}
	return false
}`,
			mutated: `func (b *Bridge) isSandboxedLocked() bool {
	return b.launchCfg != nil && b.launchCfg.Sandbox != nil
}`,
			pkg:        "./internal/app/daemon",
			testRegexp: "^TestReattachedSandboxedCodexControls184$",
		},
	}

	for _, m := range mutants {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			origPath := filepath.Join(repoRoot, filepath.FromSlash(m.relFile))
			raw, err := os.ReadFile(origPath)
			if err != nil {
				t.Fatalf("read %s: %v", m.relFile, err)
			}
			src := string(raw)
			if cnt := strings.Count(src, m.target); cnt != 1 {
				t.Fatalf("mutant %s target matched %d times in %s (want exactly 1)", m.name, cnt, m.relFile)
			}
			mutSrc := strings.Replace(src, m.target, m.mutated, 1)

			tmpDir := t.TempDir()
			mutPath := filepath.Join(tmpDir, filepath.Base(origPath))
			if err := os.WriteFile(mutPath, []byte(mutSrc), 0o600); err != nil {
				t.Fatalf("write mutated file: %v", err)
			}
			overlay := struct {
				Replace map[string]string `json:"Replace"`
			}{
				Replace: map[string]string{origPath: mutPath},
			}
			overlayBytes, err := json.Marshal(overlay)
			if err != nil {
				t.Fatalf("marshal overlay: %v", err)
			}
			overlayPath := filepath.Join(tmpDir, "overlay.json")
			if err := os.WriteFile(overlayPath, overlayBytes, 0o600); err != nil {
				t.Fatalf("write overlay: %v", err)
			}

			cmd := exec.CommandContext(t.Context(), goBin, "test", "-count=1", "-overlay="+overlayPath, "-run", m.testRegexp, m.pkg)
			cmd.Dir = repoRoot
			outBytes, runErr := cmd.CombinedOutput()
			out := string(outBytes)

			if runErr == nil {
				t.Fatalf("MUTANT SURVIVED (%s — %s)!\nExpected %s (%s) to fail, but it passed:\n%s",
					m.name, m.invariant, m.pkg, m.testRegexp, out)
			}
			if strings.Contains(out, "[build failed]") || strings.Contains(out, "[setup failed]") {
				t.Fatalf("INVALID MUTANT (%s): failed to compile instead of failing invariant test:\n%s", m.name, out)
			}
			if !strings.Contains(out, "--- FAIL:") {
				t.Fatalf("MUTANT %s exited non-zero without a test failure (--- FAIL:):\n%s", m.name, out)
			}
		})
	}
}

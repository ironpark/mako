package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func assertDirContainsNone(t *testing.T, dir string, markers []string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			// Skip transient unix sockets or files removed concurrently.
			if os.IsNotExist(err) {
				return nil
			}
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		for _, marker := range markers {
			if bytes.Contains(data, []byte(marker)) {
				t.Errorf("file %s under state dir contains forbidden OpenSession.Env marker %q", rel, marker)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
}

// TestOpenSessionEnvSecretsNeverTouchDisk opens a session with secret-bearing
// OpenSession.Env values (including ANTHROPIC_API_KEY, OPENAI_API_KEY, HOME,
// MAKO_PLUGINS, and a custom marker) and walks the entire daemon state dir at
// every lifecycle phase (Open, PhaseStarting, PhaseLive, Sleep, Resume,
// Promote, Close) asserting 0 bytes of any marker ever touch disk.
func TestOpenSessionEnvSecretsNeverTouchDisk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a unix shell agent")
	}

	const (
		anthropicMarker = "sk-ant-api03-TEST-SECRET-MARKER-181-ALPHA"
		openaiMarker    = "sk-proj-TEST-SECRET-MARKER-181-BRAVO"
		homeMarker      = "TEST-HOME-SECRET-MARKER-181-CHARLIE"
		pluginsMarker   = "TEST-PLUGINS-SECRET-MARKER-181-DELTA"
		customMarker    = "TEST-CUSTOM-CREDS-MARKER-181-ECHO"
	)
	markers := []string{
		anthropicMarker,
		openaiMarker,
		homeMarker,
		pluginsMarker,
		customMarker,
	}
	fakeHome := filepath.Join(t.TempDir(), homeMarker)
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	secretEnv := map[string]string{
		"ANTHROPIC_API_KEY": anthropicMarker,
		"OPENAI_API_KEY":    openaiMarker,
		"HOME":              fakeHome,
		"MAKO_PLUGINS":      pluginsMarker,
		"MY_CUSTOM_CREDS":   customMarker,
	}

	// Sub-check 1: PhaseStarting (paused in-flight RunPersist on disk via gated ACP).
	t.Run("phase_starting", func(t *testing.T) {
		gateDir := t.TempDir()
		a, gateEnv, ready, release := gatedACPAgentSpec(gateDir)
		d, project := newACPTestDaemon(t, map[string]agentspec.Agent{"gated": a})
		env := map[string]string{}
		for k, v := range gateEnv {
			env[k] = v
		}
		for k, v := range secretEnv {
			env[k] = v
		}

		done := make(chan error, 1)
		var sid string
		go func() {
			s, err := d.openSession(t.Context(), &protocol.OpenSession{
				Agent:   "gated",
				Project: project,
				Env:     env,
			})
			if err == nil {
				sid = s.ID()
				t.Cleanup(func() { _ = d.closeSession(sid) })
			}
			done <- err
		}()

		waitForWithin(t, 20*time.Second, "gated ACP agent to enter PhaseStarting", func() bool {
			_, err := os.Stat(ready)
			return err == nil
		})
		// While PhaseStarting is persisted in sessions.v2.json, assert 0 bytes on disk.
		assertDirContainsNone(t, d.dir, markers)
		for _, rp := range d.storeSessions().AllRuns() {
			if len(rp.Launch.Request.GetEnv()) != 0 {
				t.Fatalf("PhaseStarting RunPersist retained Request.Env in memory: %v", rp.Launch.Request.GetEnv())
			}
		}

		if err := os.WriteFile(release, []byte("go"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("openSession gated: %v", err)
		}
		assertDirContainsNone(t, d.dir, markers)
		if got := mustTestRecord(t, d, sid).Def.Request.GetEnv(); len(got) != 0 {
			t.Fatalf("PhaseLive Record retained Request.Env in memory: %v", got)
		}
	})

	// Sub-check 2: Full Open -> Live -> Sleep -> Resume -> Promote -> Close lifecycle.
	t.Run("full_lifecycle", func(t *testing.T) {
		stateDir := t.TempDir()
		t.Setenv("MAKO_HOME", stateDir)
		repo, _ := initDaemonGitRepo(t, "")
		a := agentspec.Agent{
			Protocol: agentspec.ProtocolACP,
			Command:  []string{os.Args[0]},
			Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v2"},
			ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
		}
		cfg := config.Default()
		cfg.NodeID = "node-181"
		cfg.P2P.Disabled = true
		cfg.Agents = map[string]agentspec.Agent{"acp-test": a}
		d := New(cfg, nil)
		d.dir = stateDir
		d.ctx = t.Context()
		d.mcp = nil
		if err := d.loadSessions(stateDir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(d.sessions.closeAll)

		// Open -> PhaseLive.
		s, err := d.openSession(t.Context(), &protocol.OpenSession{
			Agent:   "acp-test",
			Project: repo,
			Env:     secretEnv,
		})
		if err != nil {
			t.Fatalf("openSession: %v", err)
		}
		id := s.ID()
		if len(mustTestRecord(t, d, id).Def.Request.GetEnv()) != 0 {
			t.Fatalf("live record retained Request.Env")
		}
		assertDirContainsNone(t, stateDir, markers)

		// Sleep.
		if _, err := d.sleepSession(id); err != nil {
			t.Fatalf("sleepSession: %v", err)
		}
		assertDirContainsNone(t, stateDir, markers)

		// Resume.
		if _, err := d.resumeSession(t.Context(), id); err != nil {
			t.Fatalf("resumeSession: %v", err)
		}
		assertDirContainsNone(t, stateDir, markers)

		// Promote to worktree.
		if _, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{
			SessionId:       id,
			Branch:          "sec181-promote",
			KeepMainChanges: true,
		}); err != nil {
			t.Fatalf("promoteSessionToWorktree: %v", err)
		}
		if len(mustTestRecord(t, d, id).Def.Request.GetEnv()) != 0 {
			t.Fatalf("promoted record retained Request.Env")
		}
		assertDirContainsNone(t, stateDir, markers)

		// Close.
		if err := d.closeSession(id); err != nil {
			t.Fatalf("closeSession: %v", err)
		}
		assertDirContainsNone(t, stateDir, markers)
		if got := d.sessionRequestEnv(id); len(got) != 0 {
			t.Fatalf("closeSession did not clear ephemeral reqEnv: %v", got)
		}
	})
}

// TestStoreLoadScrubsLegacyPlaintextRequestEnv verifies automatic upgrade
// scrubbing of pre-existing sessions.v2.json (both records and runs), legacy v1
// sessions.json and sessions.json.bak (+ matching .bak.sha256), while keeping
// clean legacy v1 files byte-for-byte identical.
func TestStoreLoadScrubsLegacyPlaintextRequestEnv(t *testing.T) {
	const (
		recSecret  = "sk-ant-legacy-v2-record-secret-9911"
		runSecret  = "sk-proj-legacy-v2-run-secret-9922"
		v1Secret   = "sk-ant-legacy-v1-secret-9933"
		v1Home     = "/tmp/legacy-v1-secret-home-9944"
		v1Plug     = "legacy-v1-secret-plugins-9955"
		leftoverV1 = "sk-ant-leftover-v1-secret-9966"
	)

	t.Run("v2_records_runs_and_leftover_v1", func(t *testing.T) {
		dir := t.TempDir()
		v2Payload := map[string]any{
			"version": sessionstore.FormatVersion,
			"node_id": "node-upgrade",
			"records": map[string]any{
				"s1": map[string]any{
					"id":  "s1",
					"rev": 3,
					"def": map[string]any{
						"node_id": "node-upgrade",
						"agent":   "claude",
						"sandbox": "workspace",
						"request": map[string]any{
							"agent":   "claude",
							"project": "/repo/app",
							"env": map[string]string{
								"ANTHROPIC_API_KEY": recSecret,
							},
						},
					},
					"meta":  map[string]any{"name": "Kept Name"},
					"place": map[string]any{"project": "/repo/app"},
				},
			},
			"runs": map[string]any{
				"s2": map[string]any{
					"session_id": "s2",
					"phase":      string(sessionstore.PhaseStarting),
					"launch": map[string]any{
						"node_id": "node-upgrade",
						"agent":   "codex",
						"request": map[string]any{
							"agent":   "codex",
							"project": "/repo/app",
							"env": map[string]string{
								"OPENAI_API_KEY": runSecret,
							},
						},
					},
					"place": map[string]any{"project": "/repo/app"},
				},
			},
		}
		v2Bytes, err := json.MarshalIndent(v2Payload, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		v2Path := filepath.Join(dir, sessionstore.V2Filename)
		if err := os.WriteFile(v2Path, v2Bytes, 0o600); err != nil {
			t.Fatal(err)
		}
		// Also seed leftover un-scrubbed v1 sessions.json + .bak from an earlier v2 upgrade.
		v1Leftover := map[string]any{
			"node_id": "node-upgrade",
			"sessions": map[string]any{
				"s1": map[string]any{
					"info":    map[string]any{"id": "s1", "node_id": "node-upgrade", "agent": "claude"},
					"request": map[string]any{"agent": "claude", "project": "/repo/app", "env": map[string]string{"ANTHROPIC_API_KEY": leftoverV1}},
				},
			},
		}
		v1LeftBytes, _ := json.MarshalIndent(v1Leftover, "", "  ")
		v1Path := filepath.Join(dir, sessionstore.V1Filename)
		bakPath := v1Path + ".bak"
		shaPath := bakPath + ".sha256"
		if err := os.WriteFile(v1Path, v1LeftBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bakPath, v1LeftBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		oldSum := sha256.Sum256(v1LeftBytes)
		if err := os.WriteFile(shaPath, []byte(hex.EncodeToString(oldSum[:])+"  "+sessionstore.V1Filename+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		d := New(&config.Config{NodeID: "node-upgrade"}, nil)
		if err := d.loadSessions(dir); err != nil {
			t.Fatalf("loadSessions: %v", err)
		}
		rec := mustTestRecord(t, d, "s1")
		if rec.Meta.Name != "Kept Name" || rec.Def.Sandbox != "workspace" || rec.Def.Request.GetProject() != "/repo/app" {
			t.Fatalf("record metadata corrupted during scrub: %+v", rec)
		}
		if len(rec.Def.Request.GetEnv()) != 0 {
			t.Fatalf("record Def.Request.Env not stripped: %v", rec.Def.Request.GetEnv())
		}
		rp, ok := d.storeSessions().RunPersist("s2")
		if !ok || len(rp.Launch.Request.GetEnv()) != 0 {
			t.Fatalf("run Launch.Request.Env not stripped: ok=%v env=%v", ok, rp.Launch.Request.GetEnv())
		}

		assertDirContainsNone(t, dir, []string{recSecret, runSecret, leftoverV1})

		if runtime.GOOS != "windows" {
			st, err := os.Stat(v2Path)
			if err != nil || st.Mode().Perm() != 0o600 {
				t.Fatalf("sessions.v2.json mode = %v, err = %v (want 0600)", st.Mode().Perm(), err)
			}
		}
		bakAfter, err := os.ReadFile(bakPath)
		if err != nil {
			t.Fatal(err)
		}
		wantSum := sha256.Sum256(bakAfter)
		shaAfter, err := os.ReadFile(shaPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(shaAfter) != hex.EncodeToString(wantSum[:])+"  "+sessionstore.V1Filename+"\n" {
			t.Fatalf("updated .bak.sha256 mismatch: got %q", string(shaAfter))
		}
	})

	t.Run("v1_with_plaintext_env_scrubs_json_and_bak", func(t *testing.T) {
		dir := t.TempDir()
		v1Payload := map[string]any{
			"node_id": "node-v1",
			"sessions": map[string]any{
				"s1": map[string]any{
					"info": map[string]any{
						"id": "s1", "node_id": "node-v1", "agent": "claude",
						"name": "Legacy Session", "project": "/repo/v1",
					},
					"request": map[string]any{
						"agent":   "claude",
						"project": "/repo/v1",
						"env": map[string]string{
							"ANTHROPIC_API_KEY": v1Secret,
							"HOME":              v1Home,
							"MAKO_PLUGINS":      v1Plug,
						},
					},
					"sandbox": "workspace",
				},
			},
		}
		v1Bytes, err := json.MarshalIndent(v1Payload, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		v1Path := filepath.Join(dir, sessionstore.V1Filename)
		if err := os.WriteFile(v1Path, v1Bytes, 0o600); err != nil {
			t.Fatal(err)
		}

		store := sessionstore.New("node-v1", nil)
		res, err := store.Load(dir, "node-v1")
		if err != nil {
			t.Fatalf("Store.Load v1: %v", err)
		}
		if !res.Migrated {
			t.Fatal("expected Migrated=true")
		}

		rec, ok := store.Get("s1")
		if !ok || rec.Meta.Name != "Legacy Session" || rec.Def.Sandbox != "workspace" {
			t.Fatalf("migrated record mismatch: ok=%v rec=%+v", ok, rec)
		}
		if len(rec.Def.Request.GetEnv()) != 0 {
			t.Fatalf("migrated record retained Request.Env: %v", rec.Def.Request.GetEnv())
		}

		assertDirContainsNone(t, dir, []string{v1Secret, v1Home, v1Plug})

		bakBytes, err := os.ReadFile(res.BackupPath)
		if err != nil {
			t.Fatalf("read .bak: %v", err)
		}
		v1After, err := os.ReadFile(v1Path)
		if err != nil {
			t.Fatalf("read sessions.json: %v", err)
		}
		if !bytes.Equal(v1After, bakBytes) {
			t.Fatal("scrubbed sessions.json and sessions.json.bak diverged")
		}
		wantSum := sha256.Sum256(bakBytes)
		wantHex := hex.EncodeToString(wantSum[:])
		if res.BackupSHA256 != wantHex {
			t.Fatalf("BackupSHA256 = %q, want %q", res.BackupSHA256, wantHex)
		}
		shaBytes, err := os.ReadFile(res.BackupPath + ".sha256")
		if err != nil || string(shaBytes) != wantHex+"  "+sessionstore.V1Filename+"\n" {
			t.Fatalf(".bak.sha256 mismatch: err=%v got=%q", err, string(shaBytes))
		}
		if runtime.GOOS != "windows" {
			for _, p := range []string{v1Path, res.BackupPath, filepath.Join(dir, sessionstore.V2Filename)} {
				st, err := os.Stat(p)
				if err != nil || st.Mode().Perm() != 0o600 {
					t.Fatalf("%s mode = %v, err = %v (want 0600)", filepath.Base(p), st.Mode().Perm(), err)
				}
			}
		}
	})

	t.Run("v1_without_env_preserves_exact_bytes", func(t *testing.T) {
		dir := t.TempDir()
		rawV1 := []byte("{\n  \"node_id\": \"node-clean\",\n  \"sessions\": {\n    \"s1\": {\n      \"info\": {\"id\": \"s1\", \"node_id\": \"node-clean\", \"agent\": \"shell\", \"project\": \"/repo/clean\"},\n      \"request\": {\"agent\": \"shell\", \"project\": \"/repo/clean\", \"env\": {}}\n    }\n  }\n}\n")
		v1Path := filepath.Join(dir, sessionstore.V1Filename)
		if err := os.WriteFile(v1Path, rawV1, 0o600); err != nil {
			t.Fatal(err)
		}

		store := sessionstore.New("node-clean", nil)
		res, err := store.Load(dir, "node-clean")
		if err != nil {
			t.Fatalf("Store.Load clean v1: %v", err)
		}
		if !res.Migrated {
			t.Fatal("expected Migrated=true")
		}
		afterV1, err := os.ReadFile(v1Path)
		if err != nil || !bytes.Equal(afterV1, rawV1) {
			t.Fatalf("clean legacy sessions.json was modified: err=%v", err)
		}
		bakBytes, err := os.ReadFile(res.BackupPath)
		if err != nil || !bytes.Equal(bakBytes, rawV1) {
			t.Fatalf("clean legacy sessions.json.bak mismatch: err=%v", err)
		}
	})
}

// TestRequestEnvLifecycleAndForkIsolation verifies:
//   - Same-daemon sleep -> resume preserves OpenSession.Env while keeping disk clean.
//   - closeSession and failed brand-new openSession immediately delete d.reqEnv[id].
//   - Same-agent & same-profile branch copies reqEnv; cross-agent / cross-profile branch does NOT.
//   - Same-agent rewind copies reqEnv to the forked session.
//   - SwitchAgent clears d.reqEnv and never propagates secrets across switch.
//   - restartRecoveredCodex preserves custom CODEX_HOME from live core TranscriptEnv
//     across a daemon restart even when d.reqEnv is empty.
func TestRequestEnvLifecycleAndForkIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires unix shell scripts and mako-core")
	}

	t.Run("same_daemon_sleep_resume_and_cleanup", func(t *testing.T) {
		dir, project := t.TempDir(), t.TempDir()
		envLog := filepath.Join(t.TempDir(), "env.log")
		bin := filepath.Join(t.TempDir(), "env-acp")
		fakeACP, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\n" +
			"printf '%s\\n' \"$MY_EPHEMERAL_SECRET\" >> " + envLog + "\n" +
			"export MAKO_TEST_ACP_SERVER=v2\n" +
			"exec \"" + fakeACP + "\"\n"
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := config.Default()
		cfg.NodeID = "node-life"
		cfg.P2P.Disabled = true
		cfg.Agents = map[string]agentspec.Agent{
			"envacp": {
				Protocol: agentspec.ProtocolACP,
				Command:  []string{bin},
				ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
			},
			"failagent": {
				Command: []string{filepath.Join(t.TempDir(), "does-not-exist-bin")},
			},
		}
		d := New(cfg, nil)
		d.dir = dir
		d.ctx = t.Context()
		d.mcp = nil
		if err := d.loadSessions(dir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(d.sessions.closeAll)

		const secret = "ephemeral-secret-sleep-resume-181"
		s, err := d.openSession(t.Context(), &protocol.OpenSession{
			Agent:   "envacp",
			Project: project,
			Env:     map[string]string{"MY_EPHEMERAL_SECRET": secret},
		})
		if err != nil {
			t.Fatalf("openSession: %v", err)
		}
		id := s.ID()

		if _, err := d.sleepSession(id); err != nil {
			t.Fatalf("sleepSession: %v", err)
		}
		if _, err := d.resumeSession(t.Context(), id); err != nil {
			t.Fatalf("resumeSession: %v", err)
		}

		// Both initial open and same-daemon resume must receive MY_EPHEMERAL_SECRET.
		rawLog, err := os.ReadFile(envLog)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
		if len(lines) != 2 || lines[0] != secret || lines[1] != secret {
			t.Fatalf("expected 2 launches with %q, got %q", secret, lines)
		}
		assertDirContainsNone(t, dir, []string{secret})

		// closeSession must immediately delete reqEnv.
		if err := d.closeSession(id); err != nil {
			t.Fatalf("closeSession: %v", err)
		}
		if got := d.sessionRequestEnv(id); len(got) != 0 {
			t.Fatalf("closeSession leaked reqEnv: %v", got)
		}

		// Failed brand-new openSession must roll back reqEnv (zero leak).
		if _, err := d.openSession(t.Context(), &protocol.OpenSession{
			Agent:   "failagent",
			Project: project,
			Env:     map[string]string{"MY_EPHEMERAL_SECRET": "leaked-on-fail"},
		}); err == nil {
			t.Fatal("expected failagent openSession to fail")
		}
		d.reqEnv.mu.RLock()
		remaining := len(d.reqEnv.envs)
		d.reqEnv.mu.RUnlock()
		if remaining != 0 {
			t.Fatalf("failed openSession leaked %d entries in d.reqEnv", remaining)
		}
	})

	t.Run("branch_and_switch_isolation", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		dir, project := t.TempDir(), t.TempDir()
		t.Setenv("MAKO_HOME", dir)

		envDumpDir := t.TempDir()
		// Wrapper script records MAKO_SESSION + MY_BRANCH_SECRET into a per-session
		// file, which takes its name once written: an empty one says there is no secret.
		bin := filepath.Join(t.TempDir(), "dump-agent")
		script := "#!/bin/sh\n" +
			"dump=\"" + envDumpDir + "/$MAKO_SESSION\"\n" +
			"printf '%s' \"$MY_BRANCH_SECRET\" > \"$dump.new\" && mv \"$dump.new\" \"$dump\"\n" +
			"exec cat\n"
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		cfg := config.Default()
		cfg.NodeID = "node-fork"
		cfg.P2P.Disabled = true
		cfg.Agents = map[string]agentspec.Agent{
			"agy": {
				Command:  []string{bin},
				Profiles: []agentspec.Profile{{Name: "alt"}},
			},
			"claude": {
				Command: []string{bin},
			},
		}
		d := New(cfg, nil)
		d.dir = dir
		d.ctx = t.Context()
		d.mcp = nil
		if err := d.loadSessions(dir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(d.sessions.closeAll)

		const branchSecret = "branch-secret-isolation-181"
		src, err := d.openSession(t.Context(), &protocol.OpenSession{
			Agent:   "agy",
			Project: project,
			Env:     map[string]string{"MY_BRANCH_SECRET": branchSecret},
		})
		if err != nil {
			t.Fatalf("open source: %v", err)
		}
		srcID := src.ID()

		// Bind a minimal 1-turn agy transcript at its canonical path so
		// BranchSessionFromTurn can verify and anchor on turn 0.
		convID := "11111111-2222-3333-4444-555555555555"
		trPath := filepath.Join(home, ".gemini", "antigravity-cli", "brain", convID, ".system_generated", "logs", "transcript_full.jsonl")
		if err := os.MkdirAll(filepath.Dir(trPath), 0o700); err != nil {
			t.Fatal(err)
		}
		trData := writeAgyTurnLine(1, "user", "hello branch", "") +
			writeAgyTurnLine(2, "assistant", "hi there", "")
		if err := os.WriteFile(trPath, []byte(trData), 0o600); err != nil {
			t.Fatal(err)
		}
		src.SetConversation(convID, trPath)
		if run, ok := d.storeSessions().Run(srcID); ok {
			_, _ = d.storeSessions().RunBindConversation(run, sessionstore.ConversationUpdate{
				ConversationID: &convID,
				TranscriptPath: &trPath,
			})
		}

		waitDump := func(sid string) string {
			t.Helper()
			p := filepath.Join(envDumpDir, sid)
			waitForWithin(t, 10*time.Second, "env dump for "+sid, func() bool {
				_, err := os.Stat(p)
				return err == nil
			})
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
		if got := waitDump(srcID); got != branchSecret {
			t.Fatalf("source env = %q, want %q", got, branchSecret)
		}

		turn0 := uint32(0)
		// 1. Same agent + same profile branch MUST inherit reqEnv.
		sameRes, err := d.branchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
			SourceSessionId:        srcID,
			ExpectedConversationId: convID,
			SegmentUserTurn:        &turn0,
			PromptSha256:           protocol.PromptSHA256("hello branch"),
			TargetAgent:            "agy",
		})
		if err != nil {
			t.Fatalf("same-agent branch: %v", err)
		}
		sameID := sameRes.GetSession().GetId()
		if got := waitDump(sameID); got != branchSecret {
			t.Fatalf("same-agent branch env = %q, want %q", got, branchSecret)
		}
		if d.sessionRequestEnv(sameID)["MY_BRANCH_SECRET"] != branchSecret {
			t.Fatalf("same-agent branch missing d.reqEnv entry")
		}

		// 2. Same agent + DIFFERENT profile branch MUST NOT inherit reqEnv.
		diffProfRes, err := d.branchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
			SourceSessionId:        srcID,
			ExpectedConversationId: convID,
			SegmentUserTurn:        &turn0,
			PromptSha256:           protocol.PromptSHA256("hello branch"),
			TargetAgent:            "agy",
			TargetProfile:          "alt",
		})
		if err != nil {
			t.Fatalf("diff-profile branch: %v", err)
		}
		diffProfID := diffProfRes.GetSession().GetId()
		if got := waitDump(diffProfID); got != "" {
			t.Fatalf("diff-profile branch leaked env %q (want empty)", got)
		}
		if got := d.sessionRequestEnv(diffProfID); len(got) != 0 {
			t.Fatalf("diff-profile branch leaked d.reqEnv: %v", got)
		}

		// 3. Cross-agent branch MUST NOT inherit reqEnv.
		crossRes, err := d.branchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
			SourceSessionId:        srcID,
			ExpectedConversationId: convID,
			SegmentUserTurn:        &turn0,
			PromptSha256:           protocol.PromptSHA256("hello branch"),
			TargetAgent:            "claude",
		})
		if err != nil {
			t.Fatalf("cross-agent branch: %v", err)
		}
		crossID := crossRes.GetSession().GetId()
		if got := waitDump(crossID); got != "" {
			t.Fatalf("cross-agent branch leaked env %q (want empty)", got)
		}
		if got := d.sessionRequestEnv(crossID); len(got) != 0 {
			t.Fatalf("cross-agent branch leaked d.reqEnv: %v", got)
		}

		// 4. SwitchAgent on sameID MUST clear d.reqEnv and NOT propagate secrets.
		_ = os.Remove(filepath.Join(envDumpDir, sameID))
		if _, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{
			SessionId: sameID,
			Agent:     "claude",
		}); err != nil {
			t.Fatalf("switchSessionAgent: %v", err)
		}
		if got := waitDump(sameID); got != "" {
			t.Fatalf("SwitchAgent leaked env %q to new agent (want empty)", got)
		}
		if got := d.sessionRequestEnv(sameID); len(got) != 0 {
			t.Fatalf("SwitchAgent left stale d.reqEnv: %v", got)
		}

		assertDirContainsNone(t, dir, []string{branchSecret})
	})

	t.Run("rewind_copies_req_env_for_same_agent", func(t *testing.T) {
		dir, project := t.TempDir(), t.TempDir()
		envLog := filepath.Join(t.TempDir(), "rewind-env.log")
		bin := filepath.Join(t.TempDir(), "rewind-acp")
		fakeACP, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\n" +
			"printf '%s\\n' \"$MY_REWIND_SECRET\" >> " + envLog + "\n" +
			"export MAKO_TEST_ACP_SERVER=v2\n" +
			"exec \"" + fakeACP + "\"\n"
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		d, _ := newACPTestDaemon(t, map[string]agentspec.Agent{
			"acp-rewind": {
				Protocol: agentspec.ProtocolACP,
				Command:  []string{bin},
				ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
			},
		})
		_ = dir

		const rewindSecret = "rewind-secret-181"
		s, err := d.openSession(t.Context(), &protocol.OpenSession{
			Agent:   "acp-rewind",
			Project: project,
			Env:     map[string]string{"MY_REWIND_SECRET": rewindSecret},
		})
		if err != nil {
			t.Fatalf("openSession: %v", err)
		}
		rewound, err := d.rewindSession(t.Context(), &protocol.RewindSession{
			SessionId:              s.ID(),
			ForkTip:                true,
			ExpectedConversationId: s.Info().GetConversationId(),
		})
		if err != nil {
			t.Fatalf("rewindSession: %v", err)
		}
		if d.sessionRequestEnv(rewound.GetId())["MY_REWIND_SECRET"] != rewindSecret {
			t.Fatalf("rewound session missing reqEnv: %v", d.sessionRequestEnv(rewound.GetId()))
		}
		rawLog, err := os.ReadFile(envLog)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
		if len(lines) < 2 || lines[len(lines)-1] != rewindSecret {
			t.Fatalf("rewound process did not receive %q: %q", rewindSecret, lines)
		}
		assertDirContainsNone(t, d.dir, []string{rewindSecret})
	})

	t.Run("restart_recovered_codex_preserves_custom_codex_home", func(t *testing.T) {
		core, hash, fake, dir, run := buildTestMakoCoreAndFakeCodex(t)
		t.Cleanup(func() { _, _ = corewire.CloseAllInDir(context.Background(), run, time.Second) })
		codexEnvLog := filepath.Join(t.TempDir(), "codex-env.log")
		wrappedCodex := filepath.Join(filepath.Dir(fake), "codex-wrap")
		wrapper := "#!/bin/sh\n" +
			"if [ \"$1\" = app-server ]; then printf '%s\\n' \"$CODEX_HOME\" >> \"" + codexEnvLog + "\"; fi\n" +
			"exec \"" + fake + "\" \"$@\"\n"
		if err := os.WriteFile(wrappedCodex, []byte(wrapper), 0o755); err != nil {
			t.Fatal(err)
		}
		// Keep native basename "codex" so isNative("codex", ...) recognizes it.
		nativeDir := t.TempDir()
		nativeCodex := filepath.Join(nativeDir, "codex")
		if err := os.Rename(wrappedCodex, nativeCodex); err != nil {
			t.Fatal(err)
		}
		cfg := config.Default()
		cfg.Agents = map[string]agentspec.Agent{"codex": {Command: []string{nativeCodex}}}
		project := t.TempDir()
		customCodexHome := filepath.Join(t.TempDir(), "custom-codex-home-181")
		if err := os.MkdirAll(customCodexHome, 0o700); err != nil {
			t.Fatal(err)
		}
		const apiSecret = "sk-proj-codex-restart-secret-181"

		newDaemon := func() *Daemon {
			d := New(cfg, nil)
			d.dir, d.coreBinary, d.coreBuildHash = dir, core, hash
			if err := d.loadSessions(dir); err != nil {
				t.Fatal(err)
			}
			return d
		}

		d := newDaemon()
		s, err := d.openSession(t.Context(), &protocol.OpenSession{
			Agent:   "codex",
			Project: project,
			Env: map[string]string{
				"CODEX_HOME":     customCodexHome,
				"OPENAI_API_KEY": apiSecret,
			},
		})
		if err != nil {
			t.Fatalf("openSession codex: %v", err)
		}
		id := s.ID()

		// sessions.v2.json must never contain either OPENAI_API_KEY or CODEX_HOME from OpenSession.Env.
		v2Raw, err := os.ReadFile(filepath.Join(dir, sessionstore.V2Filename))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(v2Raw), apiSecret) || strings.Contains(string(v2Raw), customCodexHome) {
			t.Fatalf("sessions.v2.json leaked OpenSession.Env: %s", string(v2Raw))
		}

		// Simulate daemon restart: detach live cores, create fresh Daemon (empty d.reqEnv).
		d.detachAllCodexBridges()
		d.sessions.detachAll()
		d.waitSessionCleanup(s)
		d.conversations.stopAndWait()

		recovered := newDaemon()
		defer recovered.conversations.stopAndWait()
		if got := recovered.sessionRequestEnv(id); len(got) != 0 {
			t.Fatalf("fresh daemon unexpectedly had reqEnv: %v", got)
		}
		live, metas, q, err := recovered.reattachCores(t.Context(), run)
		if err != nil || !live[id] || len(metas) != 2 || len(q) != 0 {
			t.Fatalf("reattach: live %v metas %d quarantine %d err %v", live, len(metas), len(q), err)
		}
		s, _ = recovered.sessions.get(id)
		defer func() { _ = s.Close(); recovered.waitSessionCleanup(s) }()
		bridge := recovered.codexBridge(id)
		if bridge == nil {
			t.Fatal("missing recovered codex bridge")
		}

		// Force restart of the recovered Codex server (exercises restartRecoveredCodex).
		if _, err := recovered.forceRestartCodexBridge(s, bridge); err != nil {
			t.Fatalf("forceRestartCodexBridge: %v", err)
		}
		next, ok := recovered.storeSessions().RunPersist(id)
		if !ok || next.Exec.RunID == "" || next.Exec.CodexRunID == "" {
			t.Fatalf("missing restarted RunID/CodexRunID: ok=%v rp=%+v", ok, next)
		}
		// 1. Verify the restarted PTY core metadata preserved custom CODEX_HOME.
		ptyMetaPath, err := corewire.MetadataPath(run, id, next.Exec.RunID)
		if err != nil {
			t.Fatal(err)
		}
		rawPTYMeta, err := os.ReadFile(ptyMetaPath)
		if err != nil {
			t.Fatalf("read restarted codex pty metadata: %v", err)
		}
		var ptyMeta corewire.Metadata
		if err := json.Unmarshal(rawPTYMeta, &ptyMeta); err != nil {
			t.Fatalf("unmarshal codex pty metadata: %v", err)
		}
		if got := ptyMeta.TranscriptEnv["CODEX_HOME"]; got != customCodexHome {
			t.Fatalf("restarted Codex PTY lost custom CODEX_HOME: got %q, want %q (meta.TranscriptEnv=%v)", got, customCodexHome, ptyMeta.TranscriptEnv)
		}
		if strings.Contains(string(rawPTYMeta), apiSecret) {
			t.Fatalf("restarted codex PTY metadata leaked OPENAI_API_KEY")
		}
		// 2. Verify the restarted codex app-server process itself received custom CODEX_HOME.
		rawCodexLog, err := os.ReadFile(codexEnvLog)
		if err != nil {
			t.Fatalf("read codex env log: %v", err)
		}
		envLines := strings.Split(strings.TrimSpace(string(rawCodexLog)), "\n")
		if len(envLines) < 2 || envLines[0] != customCodexHome || envLines[len(envLines)-1] != customCodexHome {
			t.Fatalf("codex app-server CODEX_HOME log = %q, want %q on both initial and restarted runs", envLines, customCodexHome)
		}
	})
}

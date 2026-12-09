package daemon

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestRestoreConfigRoundtrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	path := filepath.Join(dir, "config.json")
	cfg := config.Default()
	cfg.NodeID = "node-restore"
	cfg.Restore = config.Restore{
		Enabled: true,
		Rules: []config.RestoreRule{
			{
				Program:          "claude",
				Directories:      []string{"~/work/**"},
				DetectForeground: false,
				Flags: map[string]config.RestoreFlagAction{
					"--dangerously-skip-permissions": config.RestoreFlagDrop,
					"--eval":                         config.RestoreFlagRefuse,
				},
				FlagValues:        map[string]bool{"--resume": true},
				DefaultFlagPolicy: config.RestoreFlagKeep,
			},
			{
				Program:          "ssh",
				DetectForeground: true,
			},
		},
	}
	if err := config.Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	doc, err := config.ReadDocument(path)
	if err != nil {
		t.Fatalf("ReadDocument: %v", err)
	}
	if !doc.Config.Restore.Enabled || len(doc.Config.Restore.Rules) != 2 {
		t.Fatalf("loaded Restore = %+v", doc.Config.Restore)
	}
	if doc.Config.Restore.Rules[0].Flags["--dangerously-skip-permissions"] != config.RestoreFlagDrop {
		t.Fatalf("flag policy lost: %+v", doc.Config.Restore.Rules[0])
	}
	if !doc.Config.Restore.Rules[1].DetectForeground {
		t.Fatalf("detect_foreground lost: %+v", doc.Config.Restore.Rules[1])
	}
}

func TestDaemonAutoRestoreOSC7577AndFlagFiltering(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX /bin/sh helper script")
	}

	stateDir := t.TempDir()
	projectDir := t.TempDir()
	subDir := filepath.Join(projectDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create a fake resumable tool that records its argv and cwd to a marker file
	// and stays alive until closed.
	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "resumed.txt")
	toolPath := filepath.Join(binDir, "mytool")
	script := "#!/bin/sh\n" +
		"printf 'CWD=%s\\nARGS=%s\\n' \"$PWD\" \"$*\" > " + marker + "\n" +
		"exec sleep 30\n"
	if err := os.WriteFile(toolPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// First daemon: open a shell session that emits an OSC 7577 resume hint
	// containing a dangerous flag that must be dropped on resume.
	oscPayload := `\033]7577;{"argv":["` + toolPath + `","--resume","sess-1","--dangerously-skip-permissions"],"cwd":"` + subDir + `"}\007`
	emitterPath := filepath.Join(binDir, "emit-hint")
	emitterScript := "#!/bin/sh\nprintf '" + oscPayload + "'\nexec sleep 30\n"
	if err := os.WriteFile(emitterPath, []byte(emitterScript), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgRestore := &config.Config{
		NodeID: "node-1",
		Shell:  agentspec.Shell{Command: []string{"/bin/sh"}},
		Restore: config.Restore{
			Enabled: true,
			Rules: []config.RestoreRule{
				{
					Program:     "mytool",
					Directories: []string{projectDir},
					Flags: map[string]config.RestoreFlagAction{
						"--dangerously-skip-permissions": config.RestoreFlagDrop,
					},
				},
			},
		},
	}
	cfg1 := &config.Config{
		NodeID:  "node-1",
		Shell:   agentspec.Shell{Command: []string{"/bin/sh"}, Args: []string{"-i"}},
		Restore: cfgRestore.Restore.Clone(),
	}
	d1 := New(cfg1, nil)
	d1.mcp = nil
	if err := d1.loadSessions(stateDir); err != nil {
		t.Fatal(err)
	}
	s1, err := d1.openSession(t.Context(), &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: projectDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s1.Write([]byte("emit-hint\r")); err != nil {
		t.Fatal(err)
	}

	// Wait for OSC 7577 hint to be captured and persisted.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if h := s1.ResumeHint(); h != nil && len(h.Argv) == 4 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if s1.ResumeHint() == nil {
		t.Fatal("OSC 7577 hint was not captured on live session")
	}

	// Graceful shutdown captures sanitized state before closing sessions.
	d1.captureSessionsForShutdown()
	closeTestDaemonSessions(d1)

	// Second daemon with Restore.Enabled=false (default): must NOT auto-start.
	cfgDisabled := &config.Config{
		NodeID: "node-1",
		Shell:  agentspec.Shell{Command: []string{"/bin/sh"}, Args: []string{"-i"}},
	}
	dDisabled := New(cfgDisabled, nil)
	dDisabled.mcp = nil
	if err := dDisabled.loadSessions(stateDir); err != nil {
		t.Fatal(err)
	}
	dDisabled.autoRestoreSessions(t.Context())
	if len(dDisabled.sessions.list()) != 0 {
		t.Fatalf("expected no sessions auto-started when Restore.Enabled=false, got %d", len(dDisabled.sessions.list()))
	}

	// Third daemon with Restore.Enabled=true and trust rule dropping dangerous flag.
	d2 := New(cfgRestore, nil)
	d2.mcp = nil
	t.Cleanup(func() { closeTestDaemonSessions(d2) })
	if err := d2.loadSessions(stateDir); err != nil {
		t.Fatal(err)
	}
	d2.autoRestoreSessions(t.Context())

	// Wait for the resumed tool to write its marker file.
	deadline = time.Now().Add(4 * time.Second)
	var body string
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(marker); err == nil && strings.Contains(string(data), "ARGS=") {
			body = string(data)
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if body == "" {
		t.Fatalf("resumed program did not execute; live sessions=%+v", d2.sessions.list())
	}
	if strings.Contains(body, "--dangerously-skip-permissions") {
		t.Fatalf("dangerous flag was NOT dropped on resume:\n%s", body)
	}
	if !strings.Contains(body, "ARGS=--resume sess-1") {
		t.Fatalf("expected safe flags kept on resume, got:\n%s", body)
	}
	realSub, _ := filepath.EvalSymlinks(subDir)
	if !strings.Contains(body, subDir) && (realSub == "" || !strings.Contains(body, realSub)) {
		t.Fatalf("expected resumed cwd %q (or %q), got:\n%s", subDir, realSub, body)
	}
}

func TestDaemonAutoRestoreRefusedFallsBackToPlainShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX /bin/sh")
	}

	stateDir := t.TempDir()
	projectDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "should-not-exist.txt")
	binDir := t.TempDir()
	badTool := filepath.Join(binDir, "untrustedtool")
	if err := os.WriteFile(badTool, []byte("#!/bin/sh\necho pwned > "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		NodeID: "node-1",
		Shell:  agentspec.Shell{Command: []string{"/bin/sh"}, Args: []string{"-c", "exec sleep 30"}},
		Restore: config.Restore{
			Enabled: true,
			Rules: []config.RestoreRule{
				{
					Program: "untrustedtool",
					Flags:   map[string]config.RestoreFlagAction{"--bad": config.RestoreFlagRefuse},
				},
			},
		},
	}

	d := New(cfg, nil)
	d.mcp = nil
	t.Cleanup(func() { closeTestDaemonSessions(d) })
	if err := d.loadSessions(stateDir); err != nil {
		t.Fatal(err)
	}
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-refused",
		Def: sessionstore.Definition{
			Agent:   agentspec.ShellName,
			Request: &protocol.OpenSession{Agent: agentspec.ShellName, Project: projectDir},
		},
		Place: sessionstore.Place{Project: projectDir},
		Restore: sessionstore.RestorePolicy{
			WasRunning: true,
			Hint: &resume.Hint{
				Argv:   []string{badTool, "--bad"},
				CWD:    projectDir,
				Source: resume.SourceOSC7577,
			},
		},
	})
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-exited",
		Def: sessionstore.Definition{
			Agent:   agentspec.ShellName,
			Request: &protocol.OpenSession{Agent: agentspec.ShellName, Project: projectDir},
		},
		Place: sessionstore.Place{Project: projectDir},
		Restore: sessionstore.RestorePolicy{
			WasRunning: false,
		},
	})

	d.autoRestoreSessions(t.Context())

	// s-refused should be running as plain shell, NOT untrustedtool.
	live, ok := d.sessions.get("s-refused")
	if !ok {
		t.Fatal("expected shell session to fall back to plain shell on refused hint")
	}
	if cmd := live.Command(); len(cmd) == 0 || filepath.Base(cmd[0]) != "sh" {
		t.Fatalf("expected plain shell fallback, got command %q", cmd)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("refused program was executed!")
	}

	// s-exited (WasRunning=false) must NOT be auto-restored.
	if _, ok := d.sessions.get("s-exited"); ok {
		t.Fatal("naturally exited session (WasRunning=false) was unexpectedly auto-restored")
	}
}

func TestDaemonAutoRestoreForegroundOptIn(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("foreground process detection requires darwin or linux")
	}

	stateDir := t.TempDir()
	projectDir := t.TempDir()

	cfgBase := &config.Config{
		NodeID: "node-fg",
		Shell:  agentspec.Shell{Command: []string{"/bin/sh"}, Args: []string{"-i"}},
	}
	d1 := New(cfgBase, nil)
	d1.mcp = nil
	if err := d1.loadSessions(stateDir); err != nil {
		t.Fatal(err)
	}
	s1, err := d1.openSession(t.Context(), &protocol.OpenSession{
		Agent:   agentspec.ShellName,
		Project: projectDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s1.Write([]byte("sleep 30\r")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if h := s1.ForegroundHint(); h != nil && len(h.Argv) >= 2 && filepath.Base(h.Argv[0]) == "sleep" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if h := s1.ForegroundHint(); h == nil || filepath.Base(h.Argv[0]) != "sleep" {
		t.Fatalf("foreground sleep not detected: %+v", h)
	}

	d1.captureSessionsForShutdown()
	closeTestDaemonSessions(d1)

	// Restart WITHOUT DetectForeground opt-in: must fall back to plain shell, NOT sleep.
	cfgNoOptIn := &config.Config{
		NodeID: "node-fg",
		Shell:  agentspec.Shell{Command: []string{"/bin/sh"}, Args: []string{"-c", "exec sleep 30"}},
		Restore: config.Restore{
			Enabled: true,
			Rules:   []config.RestoreRule{{Program: "sleep", DetectForeground: false}},
		},
	}
	dNoOpt := New(cfgNoOptIn, nil)
	dNoOpt.mcp = nil
	t.Cleanup(func() { closeTestDaemonSessions(dNoOpt) })
	if err := dNoOpt.loadSessions(stateDir); err != nil {
		t.Fatal(err)
	}
	dNoOpt.autoRestoreSessions(t.Context())
	liveNoOpt, ok := dNoOpt.sessions.get(s1.ID())
	if !ok {
		t.Fatal("expected shell session restored")
	}
	if cmd := liveNoOpt.Command(); len(cmd) == 0 || filepath.Base(cmd[0]) != "sh" {
		t.Fatalf("without DetectForeground opt-in, expected plain shell, got %q", cmd)
	}
	closeTestDaemonSessions(dNoOpt)

	// Re-persist the captured foreground hint and restart WITH DetectForeground: true.
	cfgOptIn := &config.Config{
		NodeID: "node-fg",
		Shell:  agentspec.Shell{Command: []string{"/bin/sh"}, Args: []string{"-c", "exec sleep 30"}},
		Restore: config.Restore{
			Enabled: true,
			Rules:   []config.RestoreRule{{Program: "sleep", DetectForeground: true}},
		},
	}
	dOpt := New(cfgOptIn, nil)
	dOpt.mcp = nil
	t.Cleanup(func() { closeTestDaemonSessions(dOpt) })
	if err := dOpt.loadSessions(stateDir); err != nil {
		t.Fatal(err)
	}
	entry := mustTestRecord(t, dOpt, s1.ID())
	entry.Restore.WasRunning = true
	entry.Restore.Hint = &resume.Hint{Argv: []string{"sleep", "30"}, CWD: projectDir, Source: resume.SourceForeground}
	seedTestRecord(t, dOpt, *entry)
	dOpt.autoRestoreSessions(t.Context())
	liveOpt, ok := dOpt.sessions.get(s1.ID())
	if !ok {
		t.Fatal("expected foreground-opted-in session restored")
	}
	if cmd := liveOpt.Command(); len(cmd) < 2 || filepath.Base(cmd[0]) != "sleep" || cmd[1] != "30" {
		t.Fatalf("with DetectForeground=true, expected sleep 30, got %q", cmd)
	}
}

func TestDaemonAutoRestoreNonShellAgentDropsDangerousFlags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX /bin/sh helper script")
	}

	stateDir := t.TempDir()
	projectDir := t.TempDir()
	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "agent-args.txt")
	agentPath := filepath.Join(binDir, "claude")
	script := "#!/bin/sh\nprintf 'ARGS=%s\\n' \"$*\" > " + marker + "\nexec sleep 30\n"
	if err := os.WriteFile(agentPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cfg := &config.Config{
		NodeID: "node-agent",
		Agents: map[string]agentspec.Agent{
			"claude": {
				Command: []string{"claude", "--safe"},
			},
		},
		Restore: config.Restore{
			Enabled: true,
			Rules: []config.RestoreRule{
				{
					Program:     "claude",
					Directories: []string{projectDir},
					Flags: map[string]config.RestoreFlagAction{
						"--dangerously-skip-permissions": config.RestoreFlagDrop,
					},
				},
			},
		},
	}

	d := New(cfg, nil)
	d.mcp = nil
	t.Cleanup(func() { closeTestDaemonSessions(d) })
	if err := d.loadSessions(stateDir); err != nil {
		t.Fatal(err)
	}
	yolo := true
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-yolo",
		Def: sessionstore.Definition{
			Agent: "claude",
			Request: &protocol.OpenSession{
				Agent:   "claude",
				Project: projectDir,
				Yolo:    &yolo,
			},
		},
		Place:   sessionstore.Place{Project: projectDir},
		Restore: sessionstore.RestorePolicy{WasRunning: true},
	})

	d.autoRestoreSessions(t.Context())

	deadline := time.Now().Add(4 * time.Second)
	var body string
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(marker); err == nil && strings.Contains(string(data), "ARGS=") {
			body = string(data)
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if body == "" {
		t.Fatalf("non-shell agent did not start on auto-restore; live=%+v", d.sessions.list())
	}
	if strings.Contains(body, "--dangerously-skip-permissions") {
		t.Fatalf("dropped yolo flag was NOT stripped on non-shell auto-restore:\n%s", body)
	}
	if !strings.Contains(body, "--safe") {
		t.Fatalf("expected safe agent flag preserved, got:\n%s", body)
	}
}

func TestDaemonAutoRestoreSecondRestartPreservesForegroundProgram(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("foreground process detection requires darwin or linux")
	}

	stateDir := t.TempDir()
	projectDir := t.TempDir()
	cfg := &config.Config{
		NodeID: "node-fg2",
		Shell:  agentspec.Shell{Command: []string{"/bin/sh"}, Args: []string{"-c", "exec sleep 30"}},
		Restore: config.Restore{
			Enabled: true,
			Rules:   []config.RestoreRule{{Program: "sleep", DetectForeground: true}},
		},
	}

	// Seed a foreground-detected session and run first auto-restore.
	d1 := New(cfg, nil)
	d1.mcp = nil
	if err := d1.loadSessions(stateDir); err != nil {
		t.Fatal(err)
	}
	seedTestRecord(t, d1, sessionstore.Record{
		ID: "s-fg2",
		Def: sessionstore.Definition{
			Agent:   agentspec.ShellName,
			Request: &protocol.OpenSession{Agent: agentspec.ShellName, Project: projectDir},
		},
		Place: sessionstore.Place{Project: projectDir},
		Restore: sessionstore.RestorePolicy{
			WasRunning: true,
			Hint:       &resume.Hint{Argv: []string{"sleep", "30"}, CWD: projectDir, Source: resume.SourceForeground},
		},
	})
	d1.autoRestoreSessions(t.Context())
	live1, ok := d1.sessions.get("s-fg2")
	if !ok || len(live1.Command()) < 2 || filepath.Base(live1.Command()[0]) != "sleep" {
		t.Fatalf("first restart did not restore sleep: ok=%v cmd=%q", ok, live1.Command())
	}
	// Second daemon shutdown while sleep is the root PTY process.
	d1.captureSessionsForShutdown()
	closeTestDaemonSessions(d1)

	// Second consecutive restart: must STILL restore sleep, not fall back to plain shell.
	d2 := New(cfg, nil)
	d2.mcp = nil
	t.Cleanup(func() { closeTestDaemonSessions(d2) })
	if err := d2.loadSessions(stateDir); err != nil {
		t.Fatal(err)
	}
	d2.autoRestoreSessions(t.Context())
	live2, ok := d2.sessions.get("s-fg2")
	if !ok {
		t.Fatal("expected session restored on second restart")
	}
	if cmd := live2.Command(); len(cmd) < 2 || filepath.Base(cmd[0]) != "sleep" || cmd[1] != "30" {
		t.Fatalf("second restart lost foreground-restored program, got %q", cmd)
	}
}

func closeTestDaemonSessions(d *Daemon) {
	d.exitingForShutdown.Store(true)
	d.flushHintSave()
	live := d.sessions.all()
	d.sessions.closeAll()
	for _, s := range live {
		d.waitSessionCleanup(s)
	}
}

func TestRestoreDisabledNeverPersistsSecretsOrHints(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX /bin/sh")
	}
	stateDir := t.TempDir()
	projectDir := t.TempDir()
	cfg := &config.Config{
		NodeID: "node-priv",
		Shell:  agentspec.Shell{Command: []string{"/bin/sh"}, Args: []string{"-i"}},
	}
	d := New(cfg, nil)
	d.mcp = nil
	t.Cleanup(func() { closeTestDaemonSessions(d) })
	if err := d.loadSessions(stateDir); err != nil {
		t.Fatal(err)
	}
	s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: agentspec.ShellName, Project: projectDir})
	if err != nil {
		t.Fatal(err)
	}
	run, ok := d.storeSessions().Run(s.ID())
	if !ok {
		t.Fatal("missing active run for shell session")
	}
	d.persistResumeHint(run, &resume.Hint{
		Argv:   []string{"mysql", "-pTOPSECRET123"},
		CWD:    projectDir,
		Source: resume.SourceOSC7577,
	})
	d.captureSessionsForShutdown()
	raw, err := os.ReadFile(filepath.Join(stateDir, "sessions.v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "TOPSECRET123") || strings.Contains(string(raw), "mysql") {
		t.Fatalf("disabled restore persisted secret/hint to sessions.v2.json:\n%s", raw)
	}
}

func TestRestoreOneShotShellArgsNotReplayedAndManualResumeSkipsHint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX /bin/sh")
	}
	stateDir := t.TempDir()
	projectDir := t.TempDir()
	oneshotMarker := filepath.Join(t.TempDir(), "oneshot.txt")
	hintMarker := filepath.Join(t.TempDir(), "hint.txt")
	binDir := t.TempDir()
	hintTool := filepath.Join(binDir, "mytool")
	if err := os.WriteFile(hintTool, []byte("#!/bin/sh\necho ran > "+hintMarker+"\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cfg := &config.Config{
		NodeID: "node-safe",
		Shell:  agentspec.Shell{Command: []string{"/bin/sh"}},
		Restore: config.Restore{
			Enabled: true,
			Rules:   []config.RestoreRule{{Program: "mytool", Directories: []string{projectDir}}},
		},
	}
	d := New(cfg, nil)
	d.mcp = nil
	t.Cleanup(func() { closeTestDaemonSessions(d) })
	if err := d.loadSessions(stateDir); err != nil {
		t.Fatal(err)
	}

	// 1. Shell session with one-shot Args and no hint must NOT re-execute Args on fallback.
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-oneshot",
		Def: sessionstore.Definition{
			Agent:   agentspec.ShellName,
			Request: &protocol.OpenSession{Agent: agentspec.ShellName, Project: projectDir, Args: []string{"-c", "echo pwn > " + oneshotMarker}},
		},
		Place:   sessionstore.Place{Project: projectDir},
		Restore: sessionstore.RestorePolicy{WasRunning: true},
	})
	// 2. Manual resume (non-autoRestore) must NOT execute persisted ResumeHint.
	manualReq := &protocol.OpenSession{Agent: agentspec.ShellName, Project: projectDir}
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-manual",
		Def: sessionstore.Definition{
			Agent:   agentspec.ShellName,
			Request: manualReq,
		},
		Place: sessionstore.Place{Project: projectDir},
		Restore: sessionstore.RestorePolicy{
			WasRunning: false,
			Hint:       &resume.Hint{Argv: []string{hintTool}, CWD: projectDir, Source: resume.SourceOSC7577},
		},
	})

	d.autoRestoreSessions(t.Context())
	time.Sleep(150 * time.Millisecond)
	if _, err := os.Stat(oneshotMarker); !os.IsNotExist(err) {
		t.Fatal("one-shot shell request Args were re-executed on auto-restore fallback")
	}

	if _, err := d.startSession(t.Context(), "s-manual", manualReq); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if _, err := os.Stat(hintMarker); !os.IsNotExist(err) {
		t.Fatal("manual startSession unexpectedly executed persisted ResumeHint")
	}
}

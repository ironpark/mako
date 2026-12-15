package gui

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/wire/config"
)

// Every Settings save path merges with config.json on disk rather than
// overwriting changes synced or written there since the window read it,
// producing identical results whether reloadSyncedConfig ran first or not.
func TestAllSettingsSavesMergeWithDiskAndRespectSyncTimingInvariance(t *testing.T) {
	for _, syncBeforeSave := range []bool{false, true} {
		t.Run(pick(syncBeforeSave, "with_sync_before_save", "without_sync_before_save"), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("MAKO_HOME", t.TempDir())

			initCfg := config.Default()
			initCfg.Name = "mbp"
			initCfg.ProjectDirs = []string{"~/Projects"}
			initCfg.SSHHosts = []config.SSHHost{{ID: "h1", Name: "GPU", Host: "gpu.local", Port: 22}}
			initCfg.ContextServers = map[string]mcp.Server{
				"gh": {Settings: json.RawMessage(`{"org":"acme","timeout":10}`)},
			}
			initCfg.Agents["claude"] = agentspec.Agent{
				Command: []string{"claude"},
				Model:   "sonnet",
				Env:     map[string]string{"SHARED": "1"},
				Profiles: []agentspec.Profile{
					{Name: "work", Model: "sonnet", Effort: "low"},
					{Name: "keep-on-disk-edit", Model: "haiku"},
					{Name: "revive-on-page-edit", Model: "sonnet"},
				},
			}
			m := newModel(onDisk(t, initCfg), "")
			_ = m.mcpText("gh") // prime cached MCP settings editor

			// Local edits in the shared Host + Agents draft:
			// - ShellEnv adds LOCAL="quoted"
			// - Profile work renamed -> ops + Effort changed to high
			// - Profile keep-on-disk-edit deleted on page
			// - Profile revive-on-page-edit edited on page (Effort=medium)
			hd := signal.Peek(m.settings.Host)
			hd.ShellEnv = `LOCAL="quoted"`
			signal.Set(m.settings.Host, hd)

			rows := slices.Clone(signal.Peek(m.settings.AgentDraft))
			var editedRows []agentDraft
			for _, r := range rows {
				if r.Agent == "claude" && r.IsProfile {
					switch r.Profile {
					case "work":
						r.Profile = "ops"
						r.Effort = "high"
					case "keep-on-disk-edit":
						continue // delete on page
					case "revive-on-page-edit":
						r.Effort = "medium"
					}
				}
				editedRows = append(editedRows, r)
			}
			signal.Set(m.settings.AgentDraft, editedRows)

			// Concurrent external/synced changes written directly to config.json:
			// - New MCP server "linear" added + "gh" gains Command and updated timeout
			// - claude:work Model changed to "opus" + env PEER="2"
			// - claude:keep-on-disk-edit Model changed to "opus" (Case 5B -> Kept!)
			// - claude:revive-on-page-edit removed on disk (Case 5A -> Revived!)
			// - ShellEnv gains DISK_ENV="yes"
			// - SSHHost h1 Port changed to 2222, and h2 added
			// - ProjectDirs gains ~/Scratch
			// - AHPListen set on disk (unmanaged by GUI)
			disk := initCfg.Clone()
			disk.AHP.Listen = "127.0.0.1:8787"
			disk.Shell.Env = map[string]string{"DISK_ENV": "yes"}
			disk.ProjectDirs = []string{"~/Projects", "~/Scratch"}
			disk.SSHHosts = []config.SSHHost{
				{ID: "h1", Name: "GPU", Host: "gpu.local", Port: 2222},
				{ID: "h2", Name: "Build", Host: "build.local"},
			}
			disk.ContextServers["gh"] = mcp.Server{
				Settings: json.RawMessage(`{"org":"acme","timeout":30}`),
				Command:  &mcp.Command{Path: "/usr/local/bin/gh-mcp"},
			}
			disk.ContextServers["linear"] = mcp.Server{
				Settings: json.RawMessage(`{"team":"platform"}`),
			}
			disk.Agents["claude"] = agentspec.Agent{
				Command: []string{"claude"},
				Model:   "sonnet",
				Env:     map[string]string{"SHARED": "1", "PEER": "2"},
				Profiles: []agentspec.Profile{
					{Name: "work", Model: "opus", Effort: "low"},
					{Name: "keep-on-disk-edit", Model: "opus"},
				},
			}
			if err := config.Save(disk); err != nil {
				t.Fatal(err)
			}

			if syncBeforeSave {
				m.reloadSyncedConfig()
			}

			// Trigger immediate saves BEFORE saveHost to ensure immediate saves
			// neither drop external disk changes nor corrupt m.formBase!
			m.setMCPServerEnabled("gh", false)
			m.setHandoffBudget(8000)
			m.persistIsolateHome(true)
			m.addProjectDir("~/Work")

			// Edit SSH host h1's Name via dialog from an earlier snapshot.
			m.openEditSSHHost(initCfg.SSHHosts[0])
			signal.Set(m.settings.SSH.Name, "Primary GPU")
			m.submitSSHHost()

			// Finally save the shared Host + Agents form.
			m.saveHost()

			got, err := config.Load()
			if err != nil {
				t.Fatalf("Load after saves: %v", err)
			}
			if got.AHP.Listen != "127.0.0.1:8787" {
				t.Fatalf("unmanaged AHP clobbered: %+v", got.AHP)
			}
			if !got.IsolateHome || got.Handoff.BudgetTokens != 8000 {
				t.Fatalf("immediate saves lost: isolate=%v handoff=%+v", got.IsolateHome, got.Handoff)
			}
			if _, ok := got.ContextServers["linear"]; !ok {
				t.Fatalf("synced MCP server 'linear' was dropped: %+v", got.ContextServers)
			}
			gh := got.ContextServers["gh"]
			if gh.On() || gh.Command == nil || gh.Command.Path != "/usr/local/bin/gh-mcp" {
				t.Fatalf("gh server fields lost: %+v", gh)
			}
			if !mcp.SameSettings(gh.Settings, json.RawMessage(`{"org":"acme","timeout":30}`)) {
				t.Fatalf("gh settings clobbered by Enabled toggle: %s", gh.Settings)
			}
			if got.Shell.Env["LOCAL"] != "quoted" || got.Shell.Env["DISK_ENV"] != "yes" {
				t.Fatalf("Shell.Env not merged by key: %#v", got.Shell.Env)
			}
			if !slices.Equal(got.ProjectDirs, []string{"~/Projects", "~/Scratch", "~/Work"}) {
				t.Fatalf("ProjectDirs = %v", got.ProjectDirs)
			}
			if len(got.SSHHosts) != 2 || got.SSHHosts[0].Name != "Primary GPU" || got.SSHHosts[0].Port != 2222 {
				t.Fatalf("SSHHosts = %+v", got.SSHHosts)
			}

			claude := got.Agents["claude"]
			if claude.Env["PEER"] != "2" || claude.Env["SHARED"] != "1" {
				t.Fatalf("claude.Env = %#v", claude.Env)
			}
			ops, ok := claude.Profile("ops")
			if !ok || ops.Model != "opus" || ops.Effort != "high" {
				t.Fatalf("renamed profile ops failed 3-way merge: ok=%v %+v", ok, ops)
			}
			if kept, ok := claude.Profile("keep-on-disk-edit"); !ok || kept.Model != "opus" {
				t.Fatalf("Case 5B profile not kept: ok=%v %+v", ok, kept)
			}
			if revived, ok := claude.Profile("revive-on-page-edit"); !ok || revived.Effort != "medium" {
				t.Fatalf("Case 5A profile not revived: ok=%v %+v", ok, revived)
			}
		})
	}
}

// Case 1 & Case 2: Cosmetic edits (env quotes, arg quotes, case, spacing, 042)
// are not dirty, and a sync bringing the same value clears the edit so a later
// sync is followed.
func TestCosmeticNonEditsAndSyncConvergenceAcrossAllSections(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.Shell = agentspec.Shell{
		Args: []string{"--login", "hello world"},
		Env:  map[string]string{"A": "1", "B": "two"},
	}
	cfg.Agents["claude"] = agentspec.Agent{
		Command:  []string{"claude"},
		Protocol: "acp",
		Env:      map[string]string{"K": "val"},
	}
	m := newModel(onDisk(t, cfg), "")

	// Apply purely cosmetic variations to Shell and Agent drafts.
	hd := signal.Peek(m.settings.Host)
	hd.Name = "  mbp  "
	hd.ShellArgs = `--login "hello world"`
	hd.ShellEnv = "# comment\nB = 'two'\nA = \"1\"\n"
	signal.Set(m.settings.Host, hd)

	rows := slices.Clone(signal.Peek(m.settings.AgentDraft))
	for i := range rows {
		if rows[i].Agent == "claude" && !rows[i].IsProfile {
			rows[i].Protocol = "  ACP "
			rows[i].Env = `K = "val"`
		}
	}
	signal.Set(m.settings.AgentDraft, rows)

	if m.settings.dirty(signal.Peek(m.settings.Host), signal.Peek(m.settings.AgentDraft)) {
		t.Fatal("cosmetic differences in quotes/case/spacing marked hostDirty=true")
	}

	// Now make a real edit on page (Model = "opus"), then sync brings "opus",
	// then a second sync brings "haiku": page must converge and follow to "haiku".
	rows = slices.Clone(signal.Peek(m.settings.AgentDraft))
	for i := range rows {
		if rows[i].Agent == "claude" && !rows[i].IsProfile {
			rows[i].Model = "  opus  "
		}
	}
	signal.Set(m.settings.AgentDraft, rows)
	if !m.settings.dirty(signal.Peek(m.settings.Host), signal.Peek(m.settings.AgentDraft)) {
		t.Fatal("real edit to Model did not mark hostDirty=true")
	}

	writeModel := func(model string) {
		c, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		a := c.Agents["claude"]
		a.Model = model
		c.Agents["claude"] = a
		if err := config.Save(c); err != nil {
			t.Fatal(err)
		}
	}
	writeModel("opus")
	m.reloadSyncedConfig()
	if m.settings.dirty(signal.Peek(m.settings.Host), signal.Peek(m.settings.AgentDraft)) {
		t.Fatal("sync agreeing with edited Model left hostDirty=true")
	}

	writeModel("haiku")
	m.reloadSyncedConfig()
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if r.Agent == "claude" && !r.IsProfile && r.Model != "haiku" {
			t.Fatalf("after convergence, second sync was not followed: Model=%q, want haiku", r.Model)
		}
	}
}

// Incomplete typing in ShellEnv during background sync pins the field's base so
// keys added by the sync are not lost once the user finishes typing and saves.
func TestIncompleteInputBasePinningAcrossSync(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "mbp"
	cfg.Shell.Env = map[string]string{"INIT": "0"}
	m := newModel(onDisk(t, cfg), "")

	// User is mid-typing a second line without '=' yet.
	hd := signal.Peek(m.settings.Host)
	hd.ShellEnv = "INIT=0\nHALF_TYPED"
	signal.Set(m.settings.Host, hd)

	// Meanwhile a sync adds SYNCED=1 on disk.
	disk := cfg.Clone()
	disk.Shell.Env = map[string]string{"INIT": "0", "SYNCED": "1"}
	if err := config.Save(disk); err != nil {
		t.Fatal(err)
	}
	m.reloadSyncedConfig()

	// User's incomplete text must not be wiped out while typing.
	if got := signal.Peek(m.settings.Host).ShellEnv; got != "INIT=0\nHALF_TYPED" {
		t.Fatalf("in-progress ShellEnv wiped by sync: %q", got)
	}

	// User completes the line and clicks Save.
	hd = signal.Peek(m.settings.Host)
	hd.ShellEnv = "INIT=0\nHALF_TYPED=\"done\""
	signal.Set(m.settings.Host, hd)
	m.saveHost()

	got, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got.Shell.Env["INIT"] != "0" || got.Shell.Env["SYNCED"] != "1" || got.Shell.Env["HALF_TYPED"] != "done" {
		t.Fatalf("Shell.Env lost synced or completed entry: %#v", got.Shell.Env)
	}
}

// Case 6 & Case 7: Three windows opened from different reads save in turn, and
// a broken section on disk ("ssh_hosts": "broken") stays untouched as written.
func TestMultipleWindowsSequentialSavesAndBrokenSectionPreservation(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	s0 := config.Default()
	s0.Name = "node-0"
	onDisk(t, s0)

	// Window 1 and Window 2 both read at S0.
	w1 := newModel(s0.Clone(), "")
	w2 := newModel(s0.Clone(), "")

	// External sync writes an MCP server at S1; Window 3 opens at S1.
	s1, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	s1.ContextServers = map[string]mcp.Server{
		"sentry": {Settings: json.RawMessage(`{"dsn":"https://example"}`)},
	}
	if err := config.Save(s1); err != nil {
		t.Fatal(err)
	}
	w3 := newModel(s1.Clone(), "")

	// Hand-corrupt ssh_hosts on disk before the three windows save their sections.
	path, _ := config.Path()
	raw, _ := os.ReadFile(path)
	broken := bytes.Replace(raw, []byte("{\n"), []byte("{\n  \"ssh_hosts\": \"broken-on-disk\",\n"), 1)
	if err := os.WriteFile(path, broken, 0o600); err != nil {
		t.Fatal(err)
	}

	// Window 1 edits Shell.
	d1 := signal.Peek(w1.settings.Host)
	d1.ShellArgs = "-l"
	signal.Set(w1.settings.Host, d1)
	w1.saveHost()

	// Window 2 edits claude's Model.
	rows2 := slices.Clone(signal.Peek(w2.settings.AgentDraft))
	for i := range rows2 {
		if rows2[i].Agent == "claude" && !rows2[i].IsProfile {
			rows2[i].Model = "opus"
		}
	}
	signal.Set(w2.settings.AgentDraft, rows2)
	w2.saveHost()

	// Window 3 adds a ProjectDir and updates Name.
	w3.addProjectDir("~/Code")
	d3 := signal.Peek(w3.settings.Host)
	d3.Name = "node-final"
	signal.Set(w3.settings.Host, d3)
	w3.saveHost()

	finalBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	finalText := string(finalBytes)
	if !strings.Contains(finalText, `"ssh_hosts": "broken-on-disk"`) {
		t.Fatalf("broken ssh_hosts section was overwritten:\n%s", finalText)
	}

	doc, err := config.ReadDocument(path)
	if err != nil {
		t.Fatalf("ReadDocument failed: %v", err)
	}
	if doc.Config.Name != "node-final" {
		t.Fatalf("Name = %q, want node-final", doc.Config.Name)
	}
	if !slices.Equal(doc.Config.Shell.Args, []string{"-l"}) {
		t.Fatalf("Shell.Args = %v, want [-l]", doc.Config.Shell.Args)
	}
	if doc.Config.Agents["claude"].Model != "opus" {
		t.Fatalf("claude.Model = %q, want opus", doc.Config.Agents["claude"].Model)
	}
	if _, ok := doc.Config.ContextServers["sentry"]; !ok {
		t.Fatalf("sentry MCP server lost across multi-window saves: %+v", doc.Config.ContextServers)
	}
	if !slices.Equal(doc.Config.ProjectDirs, []string{"~/Code"}) {
		t.Fatalf("ProjectDirs = %v, want [~/Code]", doc.Config.ProjectDirs)
	}
}

func TestSettingsSavesPreserveLimitsSection(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MAKO_HOME", t.TempDir())

	initCfg := config.Default()
	initCfg.Name = "limits-gui-box"
	initCfg.Limits = config.Limits{MaxSessions: 16, MaxDetachedLogBytes: 4 << 20}
	m := newModel(onDisk(t, initCfg), "")

	if !config.SameLimits(m.cfg.Limits, initCfg.Limits) {
		t.Fatalf("initial model Limits = %+v, want %+v", m.cfg.Limits, initCfg.Limits)
	}

	// Update limits externally on disk while GUI is open, then run both immediate
	// saves and shared Host+Agents save.
	disk := initCfg.Clone()
	disk.Limits = config.Limits{MaxSessions: 24, MaxDetachedLogBytes: 8 << 20}
	if err := config.Save(disk); err != nil {
		t.Fatal(err)
	}

	m.setHandoffBudget(12000)
	m.persistIsolateHome(true)
	hd := signal.Peek(m.settings.Host)
	hd.Name = "limits-gui-renamed"
	signal.Set(m.settings.Host, hd)
	m.saveHost()

	wantLimits := config.Limits{MaxSessions: 24, MaxDetachedLogBytes: 8 << 20}
	if !config.SameLimits(m.cfg.Limits, wantLimits) {
		t.Fatalf("in-memory m.cfg.Limits after GUI save = %+v, want %+v", m.cfg.Limits, wantLimits)
	}
	loaded, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load after GUI save: %v", err)
	}
	if loaded.Name != "limits-gui-renamed" || !loaded.IsolateHome || loaded.Handoff.BudgetTokens != 12000 {
		t.Fatalf("GUI edits did not persist: %+v", loaded)
	}
	if !config.SameLimits(loaded.Limits, wantLimits) {
		t.Fatalf("on-disk Limits wiped/altered by GUI save: got %+v, want %+v", loaded.Limits, wantLimits)
	}
}

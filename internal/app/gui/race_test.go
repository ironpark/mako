package gui

import (
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestRaceTargetSetAndPartition(t *testing.T) {
	got := raceTargetSet("claude", []string{"codex", "claude", "shell", "claude:opus", "codex"})
	want := []string{"claude", "codex", "claude:opus"}
	if !slices.Equal(got, want) {
		t.Fatalf("raceTargetSet = %v, want %v", got, want)
	}

	entries := []raceEntry{
		{Target: "claude", SessionID: "s1"},
		{Target: "codex", SessionID: "s2"},
		{Target: "agy", SessionID: "s3"},
	}
	w, losers, ok := partitionRaceEntries(entries, "s2")
	if !ok || w.SessionID != "s2" || len(losers) != 2 {
		t.Fatalf("partition = %+v, %+v, %v", w, losers, ok)
	}
}

func TestRaceTargetSetIsNoRaceForAShell(t *testing.T) {
	// Agents picked to compare with, left over after the primary became a
	// shell, start no race of AI agents.
	for _, primary := range []string{"shell", "shell:zsh", "", "  "} {
		if got := raceTargetSet(primary, []string{"claude", "codex"}); got != nil {
			t.Errorf("raceTargetSet(%q) = %v, want no race", primary, got)
		}
	}
	// The primary picked again among the extras counts once.
	if n := len(raceTargetSet("claude", []string{"claude", "codex"})); n != 2 {
		t.Fatalf("contestants = %d, want 2", n)
	}
	if n := len(raceTargetSet("claude", []string{"claude"})); n != 1 {
		t.Fatalf("contestants = %d, want 1: no race", n)
	}
}

func TestRaceBranchNameIsAValidRef(t *testing.T) {
	valid := regexp.MustCompile(`^race/[a-z0-9_]+(-[a-z0-9_]+)*-20261128-101500-k3x9-[0-9]+$`)
	for target, hint := range map[string]string{
		"claude":                  "claude",
		"claude:opus 4.5":         "claude-opus-4-5",
		"Codex:Fast~^?*[x]":       "codex-fast-x",
		"agy:..lock@{1}\\a//b":    "agy-lock-1-a-b",
		"-.lock":                  "lock",
		"한글":                      "agent",
		":::":                     "agent",
		strings.Repeat("ab", 40):  strings.Repeat("ab", 16),
		strings.Repeat("a-", 40):  strings.TrimRight(strings.Repeat("a-", 16), "-"),
		"claude:profile_with_und": "claude-profile_with_und",
	} {
		got := raceBranchName(target, "20261128-101500", "k3x9", 1)
		if !valid.MatchString(got) || strings.Contains(got, "..") || strings.Contains(got, "--") {
			t.Errorf("raceBranchName(%q) = %q, not a clean ref", target, got)
		}
		if want := "race/" + hint + "-20261128-101500-k3x9-2"; got != want {
			t.Errorf("raceBranchName(%q) = %q, want %q", target, got, want)
		}
	}
}

func TestRaceSuffixIsRandomAndRefSafe(t *testing.T) {
	ok := regexp.MustCompile(`^[0-9a-z]{4}$`)
	seen := map[string]bool{}
	for range 50 {
		s := raceSuffix()
		if !ok.MatchString(s) {
			t.Fatalf("raceSuffix() = %q", s)
		}
		seen[s] = true
	}
	if len(seen) < 45 {
		t.Fatalf("only %d distinct suffixes of 50", len(seen))
	}
}

func TestRaceCommitMessage(t *testing.T) {
	if got := raceCommitMessage("codex", "  Fix the login bug\nand add a test"); got != "Race winner codex: Fix the login bug" {
		t.Fatalf("message %q", got)
	}
	if got := raceCommitMessage("claude:opus", ""); got != "Race winner claude:opus" {
		t.Fatalf("message without a prompt %q", got)
	}
	long := strings.Repeat("가", 100)
	if got := raceCommitMessage("agy", long); got != "Race winner agy: "+strings.Repeat("가", raceCommitSubjectLen)+"..." {
		t.Fatalf("long prompt cut to %q", got)
	}
}

func TestRaceWinnerBodySaysWhatIsCommitted(t *testing.T) {
	useEnglish(t)
	winner := raceEntry{Target: "codex", Branch: "race/codex-1"}
	wt := &protocol.Worktree{Branch: "race/codex-1", Base: "main"}
	clean := raceWinnerBody(winner, wt, "Fix it", 0)
	if strings.Contains(clean, "uncommitted") || !strings.Contains(clean, "race/codex-1") || !strings.Contains(clean, "main") {
		t.Fatalf("clean body %q", clean)
	}
	dirty := raceWinnerBody(winner, wt, "Fix it", 3)
	if !strings.Contains(dirty, "3 uncommitted") || !strings.Contains(dirty, `"Race winner codex: Fix it"`) {
		t.Fatalf("dirty body %q", dirty)
	}
}

func TestRemoveRaceGroup(t *testing.T) {
	list := []raceGroup{{ID: "race-2"}, {ID: "race-1"}}
	left := removeRaceGroup(list, "race-2")
	if len(left) != 1 || left[0].ID != "race-1" || len(list) != 2 {
		t.Fatalf("removeRaceGroup = %+v, list %+v", left, list)
	}
}

func TestActiveRace(t *testing.T) {
	list := []raceGroup{{ID: "race-2"}, {ID: "race-1"}}
	if g, ok := activeRace(list, "race-1"); !ok || g.ID != "race-1" {
		t.Fatalf("activeRace(race-1) = %+v %v", g, ok)
	}
	if g, ok := activeRace(list, "gone"); !ok || g.ID != "race-2" {
		t.Fatalf("activeRace(gone) = %+v %v, want the newest", g, ok)
	}
	if _, ok := activeRace(nil, "race-1"); ok {
		t.Fatal("an active race without races")
	}
}

func TestSetAgentDropsTheComparison(t *testing.T) {
	m := model{sessions: &sessionViewState{launches: map[string]*launchState{}}}
	l := m.launchOf(launchPrefix + "1")
	signal.Set(l.Form, newSession{Agent: "claude", RaceTargets: []string{"codex", "agy"}})
	l.setAgent("claude")
	if got := signal.Peek(l.Form).RaceTargets; len(got) != 2 {
		t.Fatalf("the same agent dropped the comparison: %v", got)
	}
	l.setAgent("shell")
	if f := signal.Peek(l.Form); f.Agent != "shell" || f.RaceTargets != nil {
		t.Fatalf("form %+v after picking a shell", f)
	}
}

func TestRaceChangedSinceTheAsk(t *testing.T) {
	entries := []raceEntry{{SessionID: "s1"}, {SessionID: "s2"}}
	ask := raceAsk{Group: "race-1", Winner: "s1", Entries: []string{"s1", "s2"}}
	for _, tc := range []struct {
		name   string
		groups []raceGroup
		ok     bool
	}{
		{"unchanged", []raceGroup{{ID: "race-1", Entries: entries}}, true},
		{"dismissed", nil, false},
		{"merged", []raceGroup{{ID: "race-1", Entries: entries, WinnerID: "s2"}}, false},
		{"starting", []raceGroup{{ID: "race-1", Entries: entries, Starting: 1}}, false},
		{"late contestant", []raceGroup{{ID: "race-1", Entries: append(slices.Clone(entries), raceEntry{SessionID: "s3"})}}, false},
	} {
		if got := raceChanged(tc.groups, ask); (got == "") != tc.ok {
			t.Errorf("%s: raceChanged = %q", tc.name, got)
		}
	}
	gone := ask
	gone.Winner = "s9"
	if raceChanged([]raceGroup{{ID: "race-1", Entries: entries}}, gone) == "" {
		t.Error("a winner not in the race was not refused")
	}
}

func TestRaceFilesKeyFollowsEveryFile(t *testing.T) {
	one := &protocol.GitChanges{Files: []*protocol.GitFile{{Path: "a.go", Status: protocol.GitModified, Added: 1}}}
	key, n, blocked := raceFiles(one)
	if n != 1 || blocked != "" || key == "" {
		t.Fatalf("raceFiles = %q, %d, %q", key, n, blocked)
	}
	edited := &protocol.GitChanges{Files: []*protocol.GitFile{{Path: "a.go", Status: protocol.GitModified, Added: 2}}}
	more := &protocol.GitChanges{Files: []*protocol.GitFile{{Path: "b.go", Status: protocol.GitAdded}, {Path: "a.go", Status: protocol.GitModified, Added: 1}}}
	for name, ch := range map[string]*protocol.GitChanges{"edited": edited, "more": more, "clean": {}} {
		if k, _, _ := raceFiles(ch); k == key {
			t.Errorf("%s: key unchanged", name)
		}
	}
	reordered := &protocol.GitChanges{Files: []*protocol.GitFile{{Path: "a.go", Status: protocol.GitModified, Added: 1}, {Path: "b.go", Status: protocol.GitAdded}}}
	if k1, _, _ := raceFiles(more); k1 != func() string { k, _, _ := raceFiles(reordered); return k }() {
		t.Error("the same files in another order changed the key")
	}
	if _, _, blocked := raceFiles(&protocol.GitChanges{Files: []*protocol.GitFile{{Path: "a.go", Status: protocol.GitConflicted}}}); blocked == "" {
		t.Error("a conflicted file did not stop the merge")
	}
	if _, _, blocked := raceFiles(&protocol.GitChanges{Operation: "rebase"}); blocked == "" {
		t.Error("a rebase under way did not stop the merge")
	}
}

func TestDismissRaceForgetsOnlyTheComparison(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s1"}, {Id: "s2"}, {Id: "s3"}})
	signal.Set(m.Races.Groups, []raceGroup{
		{ID: "race-2", Entries: []raceEntry{{SessionID: "s3"}}, Starting: 1},
		{ID: "race-1", Entries: []raceEntry{{SessionID: "s1"}, {SessionID: "s2"}}},
	})
	signal.Set(m.Races.Active, "race-1")
	signal.Set(m.Races.Changes, map[string]*protocol.GitChanges{"s1": {}, "s3": {}})
	signal.Set(m.Races.Errs, map[string]string{"s2": "offline"})

	signal.Set(m.Races.Busy, "race-1")
	m.dismissRace("race-1")
	if len(signal.Peek(m.Races.Groups)) != 2 {
		t.Fatal("a race was dismissed while its winner was merged")
	}
	signal.Set(m.Races.Busy, "")
	m.dismissRace("race-2")
	if len(signal.Peek(m.Races.Groups)) != 2 {
		t.Fatal("a race was dismissed while its agents were starting")
	}
	m.dismissRace("race-1")
	if groups := signal.Peek(m.Races.Groups); len(groups) != 1 || groups[0].ID != "race-2" {
		t.Fatalf("groups after dismissing race-1 = %+v", groups)
	}
	if got := signal.Peek(m.Races.Active); got != "race-2" {
		t.Fatalf("active race = %q, want race-2", got)
	}
	if ch := signal.Peek(m.Races.Changes); len(ch) != 1 || ch["s3"] == nil {
		t.Fatalf("changes left = %v", ch)
	}
	if len(signal.Peek(m.Races.Errs)) != 0 {
		t.Fatalf("errors left = %v", signal.Peek(m.Races.Errs))
	}
	if len(signal.Peek(m.sessions.Sessions)) != 3 {
		t.Fatal("dismissing a race stopped its sessions")
	}
}

func TestNoRaceStartsOnAnSSHHostWithoutMakod(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "ssh:box", Name: "box", Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDirect}}})
	f := newSession{NodeID: "ssh:box", Project: "~/repo", Agent: "claude", RaceTargets: []string{"codex"}, Prompt: "Fix it", Worktree: true}
	tab, l := m.newLaunch(f)
	m.startRace(tab, f, outgoing{})
	if len(signal.Peek(m.Races.Groups)) != 0 {
		t.Fatal("a race was started on an SSH host without makod")
	}
	if err := signal.Peek(l.Err); !strings.Contains(err, "makod") || signal.Peek(l.Starting) {
		t.Fatalf("launch tab err=%q starting=%v", err, signal.Peek(l.Starting))
	}

	// With makod on the host, the same race is let start.
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "ssh:box", Name: "box", Features: []string{sshremote.FeatureSSH, sshremote.FeatureSSHDaemon}}})
	if m.directSSH("ssh:box") {
		t.Fatal("a host with makod taken for one without")
	}
}

func TestSpaceWindowCloseClearsRaceDialogAndOpenDiffClearsSidebarPage(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	sw := m.openSpaceWindow(allSpaceID)
	if sw == nil {
		t.Fatal("expected space window state")
	}
	signal.Set(sw.sidebarPage, sidebarPageInbox)
	m.openDiffIn(sw, diffTab{Root: fileRoot{Node: "n", Path: "/repo"}, Repo: "/repo"}, &protocol.GitFile{Path: "a.go", Status: protocol.GitModified})
	if got := signal.Peek(sw.sidebarPage); got != "" {
		t.Fatalf("openDiffIn left sidebarPage = %q, want empty", got)
	}

	m.openRaceDialogIn(allSpaceID)
	if !signal.Peek(m.Races.Open) || signal.Peek(m.Races.Owner) != allSpaceID {
		t.Fatalf("race dialog open=%v owner=%q", signal.Peek(m.Races.Open), signal.Peek(m.Races.Owner))
	}
	m.closeSpaceWindow(allSpaceID)
	if signal.Peek(m.Races.Open) || signal.Peek(m.Races.Owner) != "" {
		t.Fatalf("after closing space window: race dialog open=%v owner=%q", signal.Peek(m.Races.Open), signal.Peek(m.Races.Owner))
	}
}

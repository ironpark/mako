package gui

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A commit's runs sum up as the worst of them, pending while any runs.
func TestRunsState(t *testing.T) {
	run := func(state, conclusion string) *protocol.ForgeItem {
		return &protocol.ForgeItem{State: state, Checks: conclusion}
	}
	for _, c := range []struct {
		runs []*protocol.ForgeItem
		want string
	}{
		{nil, ""},
		{[]*protocol.ForgeItem{run("completed", "success"), run("completed", "skipped")}, "success"},
		{[]*protocol.ForgeItem{run("completed", "failure"), run("in_progress", "")}, "pending"},
		{[]*protocol.ForgeItem{run("completed", "success"), run("completed", "cancelled")}, "failure"},
	} {
		if got := runsState(c.runs); got != c.want {
			t.Errorf("runsState = %q, want %q", got, c.want)
		}
	}
}

// The runs seen are kept for each project's newest commit alone, however
// many commits the branch moves through.
func TestRunsSeenAreKeptForTheNewestCommit(t *testing.T) {
	m := newModel(config.Default(), "")
	signal.Update(m.Prefs, func(p prefs) prefs { p.Notify = false; return p })
	root := fileRoot{Node: "n", Path: "/p"}
	for i := range 50 {
		sha := strconv.Itoa(i)
		for _, state := range []string{"in_progress", "completed"} {
			m.noteRuns(forgeBranch{Root: root, Runs: []*protocol.ForgeItem{{HeadOid: sha, State: state, Checks: "success"}}})
		}
	}
	m.noteRuns(forgeBranch{Root: fileRoot{Node: "n", Path: "/q"}, Runs: []*protocol.ForgeItem{{HeadOid: "x", State: "queued"}}})
	if len(m.Forge.seen) != 2 || m.Forge.seen[root] != (seenRuns{"49", "success"}) {
		t.Fatalf("seen %v", m.Forge.seen)
	}
}

// Each kind of editor is told the line as it takes it.
func TestEditorsOpenAtALine(t *testing.T) {
	if got := atColon("-g")("/a.go", 3); strings.Join(got, " ") != "-g /a.go:3" {
		t.Errorf("VS Code %q", got)
	}
	if got := atColon()("/a.go", 0); strings.Join(got, " ") != "/a.go" {
		t.Errorf("no line %q", got)
	}
	if got := jetBrains("/a.go", 7); strings.Join(got, " ") != "--line 7 /a.go" {
		t.Errorf("JetBrains %q", got)
	}
}

func TestBranchPollWaitChecksAllPRs(t *testing.T) {
	root := fileRoot{Node: "n", Path: "/p"}
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	oldMoved := now.Add(-10 * time.Minute)

	idleBranch := forgeBranch{
		Root: root,
		PR:   &protocol.ForgeItem{Number: 42, Checks: "success"},
		PRs: []*protocol.ForgeItem{
			{Number: 42, Checks: "success"},
			{Number: 45, Checks: "failure"},
		},
	}
	if got := branchPollWait(idleBranch, root, oldMoved, now); got != forgeIdle {
		t.Fatalf("idle branch wait = %v, want %v", got, forgeIdle)
	}

	// Secondary PR pending checks must trigger the faster forgeBusy poll cadence.
	secondaryPending := forgeBranch{
		Root: root,
		PR:   &protocol.ForgeItem{Number: 42, Checks: "success"},
		PRs: []*protocol.ForgeItem{
			{Number: 42, Checks: "success"},
			{Number: 45, Checks: "pending"},
		},
	}
	if got := branchPollWait(secondaryPending, root, oldMoved, now); got != forgeBusy {
		t.Fatalf("secondary pending PR wait = %v, want %v", got, forgeBusy)
	}
}

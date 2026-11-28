package gui

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/protocol"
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
	m.Prefs.Update(func(p prefs) prefs { p.Notify = false; return p })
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

// A review handed to an agent names each line comment where it is, and
// leaves the conversation out.
func TestReviewPrompt(t *testing.T) {
	got := reviewPrompt(&protocol.ForgeDetail{
		Item: &protocol.ForgeItem{Number: 7, Title: "Fix it", Url: "https://github.com/o/r/pull/7"},
		Comments: []*protocol.ForgeComment{
			{Author: "a", Body: "Thanks!"},
			{Author: "b", Body: "Please split this.", Review: "CHANGES_REQUESTED"},
			{Author: "c", Body: "Off by one.", Path: "x.go", Line: 12},
		},
	})
	for _, want := range []string{"#7: Fix it", "- CHANGES_REQUESTED (b): Please split this.", "- x.go:12 (c): Off by one."} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "Thanks!") {
		t.Errorf("the conversation is in\n%s", got)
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

// The forge tab names every pull request of the branch checked out: how
// many, the first as chips that open each, the rest in a menu; one alone
// shows as one, and none shows nothing.
func TestTheBranchsPullRequestsShowAboveTheList(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	root := fileRoot{Node: "n", Path: "/p"}
	at := ggui.State(root)
	pr := func(n int64, state string, draft bool, base, owner string) *protocol.ForgeItem {
		return &protocol.ForgeItem{Kind: protocol.ForgePR, Number: n, Title: fmt.Sprintf("PR %d", n), State: state, Draft: draft,
			Base: base, Head: "feat", Author: "ada", Fork: owner != "", HeadOwner: owner, Checks: "success", Review: "APPROVED"}
	}
	prs := []*protocol.ForgeItem{pr(42, "OPEN", false, "main", ""), pr(45, "OPEN", true, "release", "me"), pr(40, "CLOSED", false, "main", ""), pr(39, "MERGED", false, "main", "")}
	m.Forge.Branch.Set(forgeBranch{Root: root, PR: prs[0], PRs: prs})
	p := ggui.ProbeBuilder(func() ggui.Widget { return forgeBranchPRs(m, at) }, ggui.Sz(600, 80))
	defer p.Close()
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleText, Tf("This branch's %d pull requests", 4)); !ok {
		t.Fatalf("no count:\n%s", p.Semantics().String())
	}
	for _, n := range []int{42, 45} {
		if _, ok := p.Semantics().Find(ggui.RoleButton, Tf("Open pull request #%d", n)); !ok {
			t.Fatalf("no chip for #%d:\n%s", n, p.Semantics().String())
		}
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, Tf("Open pull request #%d", 40)); ok {
		t.Fatal("#40 shows as a chip past the first ones")
	}
	if _, ok := p.Semantics().Find(ggui.RoleMenu, T("More pull requests of this branch")); !ok {
		t.Fatalf("no menu of the rest:\n%s", p.Semantics().String())
	}
	if got, want := branchPRTip(prs[1]), "#45 PR 45, Draft, into release, from me, Checks passed, Approved"; got != want {
		t.Fatalf("tip = %q, want %q", got, want)
	}

	// A chip opens its pull request.
	b, _ := p.Semantics().Find(ggui.RoleButton, Tf("Open pull request #%d", 45))
	p.Click(b.Rect.Origin.Add(ggui.Pt(b.Rect.Size.W/2, b.Rect.Size.H/2)))
	p.Frame()
	if o := ggui.Peek(m.Forge.Open); o.Kind != protocol.ForgePR || o.Number != 45 || o.Root != root {
		t.Fatalf("open = %+v; want #45", o)
	}

	// One shows as one.
	m.Forge.Branch.Set(forgeBranch{Root: root, PR: prs[0], PRs: prs[:1]})
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleText, T("This branch's pull request")); !ok {
		t.Fatalf("no line for one:\n%s", p.Semantics().String())
	}
	if _, ok := p.Semantics().Find(ggui.RoleMenu, T("More pull requests of this branch")); ok {
		t.Fatal("a menu for one pull request")
	}

	// Another project's, or none, shows nothing.
	m.Forge.Branch.Set(forgeBranch{Root: fileRoot{Node: "n", Path: "/q"}, PRs: prs})
	p.Frame()
	if len(p.FindAll(ggui.RoleText)) != 0 {
		t.Fatalf("another project's pull requests show:\n%s", p.Semantics().String())
	}

	// Narrow panes wrap the PR chips onto a new line instead of clipping them past the width.
	m.Forge.Branch.Set(forgeBranch{Root: root, PR: prs[0], PRs: prs})
	narrow := ggui.ProbeBuilder(func() ggui.Widget { return forgeBranchPRs(m, at) }, ggui.Sz(220, 120))
	defer narrow.Close()
	narrow.Frame()
	menu, ok := narrow.Semantics().Find(ggui.RoleMenu, T("More pull requests of this branch"))
	if !ok {
		t.Fatalf("narrow pane missing overflow menu:\n%s", narrow.Semantics().String())
	}
	if menu.Rect.Origin.X+menu.Rect.Size.W > 220 {
		t.Fatalf("narrow pane menu clips past 220px width: rect=%+v", menu.Rect)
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

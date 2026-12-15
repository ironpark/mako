package gui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The forge of the project's repository, GitHub, or a Forgejo or Gitea, is
// shown by the source control tab, the bundled mako-git plugin's block, as
// its node reaches it. The window itself watches the runs of the branch
// checked out while it is open: one that finishes says so, and its
// notification opens the run in that tab.

// forgeBranch is the branch checked out's pull request, and the runs of its
// newest commit. PR is the one picked for the branch; PRs are every pull
// request of the branch, that one first, or that one alone from a daemon
// that lists only it.
type forgeBranch struct {
	Root  fileRoot
	Forge string
	PR    *protocol.ForgeItem
	PRs   []*protocol.ForgeItem
	Runs  []*protocol.ForgeItem
	Err   string
}

// maxBranchPRs is how many pull requests of the branch are read.
const maxBranchPRs = 10

// runsState sums runs up: pending while any is not done, else failure if
// any failed, else success; "" for none.
func runsState(runs []*protocol.ForgeItem) string {
	if len(runs) == 0 {
		return ""
	}
	out := "success"
	for _, r := range runs {
		switch {
		case r.GetState() != "completed":
			return "pending"
		case protocol.Failed(r.GetChecks()):
			out = "failure"
		}
	}
	return out
}

// forgeState is the watch on the branch's runs.
type forgeState struct {
	Branch *ggui.StateValue[forgeBranch]

	// UI goroutine only: the newest commit of each project whose runs were
	// seen, and the state they were last seen in, and when the branch was
	// last read.
	seen     map[fileRoot]seenRuns
	branchAt time.Time
	// The reads of the branch; see latestRead.
	branchRead latestRead[fileRoot]
}

func newForgeState() forgeState {
	return forgeState{
		Branch: ggui.State(forgeBranch{}).WithEqual(deepEqual),
		seen:   map[fileRoot]seenRuns{},
	}
}

// Watching the branch ---------------------------------------------------------

// The branch is looked at every forgeTick: read again after forgeIdle,
// or forgeBusy while its runs are under way or for forgeEager after the
// repository moved, as a push does before the runs it starts show. A
// project its forge will not answer for is asked again after
// forgeBackoff. The runs are read by their ETags, so a close look at them
// costs nothing of the rate limit while they have not changed.
const (
	forgeTick    = 5 * time.Second
	forgeBusy    = 10 * time.Second
	forgeIdle    = time.Minute
	forgeEager   = 2 * time.Minute
	forgeBackoff = 5 * time.Minute
)

// watchForge follows the selected project's branch on its forge while the window
// is open: at once when the repository moves, and then closely for a while.
func watchForge(m *model) {
	root := signal.Derived(m.repoFolder)
	type stamped struct {
		Root  fileRoot
		Stamp string
	}
	// The stamp of the repository, which moves with its history: a
	// commit, a push, a fetch.
	stamp := ggui.Derived(func(read ggui.Read) stamped {
		r := read.Get(root)
		return stamped{r, repoStamp(m.sessions.list(), r, "")}
	})
	var moved time.Time
	last := signal.Peek(stamp)
	signal.Watch(stamp, func(now stamped) {
		// Another project is read as it is picked, below; this one moved.
		if now.Root == last.Root && now.Stamp != "" && last.Stamp != "" {
			moved = time.Now()
			m.loadForgeBranch(now.Root)
		}
		last = now
	})
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		r := read.Get(root)
		if r.Path == "" {
			return nil
		}
		m.loadForgeBranch(r)
		return m.every(forgeTick, func() {
			b := signal.Peek(m.Forge.Branch)
			wait := branchPollWait(b, r, moved, time.Now())
			if time.Since(m.Forge.branchAt) >= wait {
				m.loadForgeBranch(r)
			}
		})
	})
}

func branchPRPending(b forgeBranch) bool {
	if b.PR.GetChecks() == "pending" {
		return true
	}
	for _, pr := range b.PRs {
		if pr.GetChecks() == "pending" {
			return true
		}
	}
	return false
}

func branchPollWait(b forgeBranch, r fileRoot, moved, now time.Time) time.Duration {
	switch {
	case b.Root != r:
		return 0
	case b.Err != "":
		return forgeBackoff
	case runsState(b.Runs) == "pending" || branchPRPending(b) || now.Sub(moved) < forgeEager:
		return forgeBusy
	}
	return forgeIdle
}

// loadForgeBranch reads the branch's pull request and its newest commit's
// runs, telling the desktop of runs that finished since the last read.
func (m *model) loadForgeBranch(root fileRoot) {
	if root.Path == "" || !m.Forge.branchRead.ask(root) {
		return
	}
	m.Forge.branchAt = time.Now()
	node := m.remoteID(root.Node)
	type read struct {
		pr   *protocol.ForgeItems
		runs *protocol.ForgeItems
	}
	fetch(m, 40*time.Second, func(ctx context.Context, c *client.Client) (read, error) {
		var r read
		var prErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.pr, prErr = c.ForgeList(ctx, &protocol.ForgeList{NodeId: node, Root: root.Path, Kind: protocol.ForgePR, Current: true, AllPrs: true, Max: maxBranchPRs})
		}()
		runs, err := c.ForgeList(ctx, &protocol.ForgeList{NodeId: node, Root: root.Path, Kind: protocol.ForgeRuns, Current: true, Max: 20})
		<-done
		r.runs = runs
		return r, cmp.Or(prErr, err)
	}, func(r read, err error) {
		// Another project picked meanwhile is read now, whether or not
		// its read was asked for while this one's was under way.
		next, again := m.Forge.branchRead.done()
		if !again {
			next = signal.Untrack(m.repoFolder)
			again = next != root
		}
		if again {
			m.loadForgeBranch(next)
			return
		}
		b := forgeBranch{Root: root, Forge: cmp.Or(r.runs.GetForge(), r.pr.GetForge())}
		if err != nil {
			b.Err = nodeErr(err)
			signal.Set(m.Forge.Branch, b)
			return
		}
		if items := r.pr.GetItems(); len(items) > 0 {
			b.PR = items[0]
			limit := min(len(items), maxBranchPRs)
			if !r.pr.GetBranchMatched() {
				limit = 1
			}
			b.PRs = items[:limit]
		}
		// The newest commit's runs: those of the commit the newest run is
		// of.
		if runs := r.runs.GetItems(); len(runs) > 0 {
			sha := runs[0].GetHeadOid()
			for _, run := range runs {
				if run.GetHeadOid() == sha {
					b.Runs = append(b.Runs, run)
				}
			}
		}
		signal.Set(m.Forge.Branch, b)
		m.noteRuns(b)
	})
}

// noteRuns tells the desktop when the runs of a commit it saw under way
// have finished.
func (m *model) noteRuns(b forgeBranch) {
	if len(b.Runs) == 0 {
		return
	}
	run := b.Runs[0]
	state, was := runsState(b.Runs), ""
	if seen := m.Forge.seen[b.Root]; seen.Commit == run.GetHeadOid() {
		was = seen.State
	}
	// Only the newest commit is kept: the runs of one before it are not
	// read again.
	m.Forge.seen[b.Root] = seenRuns{run.GetHeadOid(), state}
	if was != "pending" || state == "pending" || !signal.Peek(m.Prefs).Notify {
		return
	}
	title := Tf("Checks passed on %s", run.GetHead())
	if state == "failure" {
		title = Tf("Checks failed on %s", run.GetHead())
	}
	var names []string
	for _, r := range b.Runs {
		names = append(names, r.GetWorkflow())
	}
	m.notify(title, projectName(b.Root.Path)+" · "+strings.Join(names, ", "), forgeTarget(b.Root, run.GetNumber()))
}

// seenRuns is the state a commit's runs were last seen in.
type seenRuns struct{ Commit, State string }

// forgeTarget names a run, for reveal to open when its notification is
// clicked.
func forgeTarget(root fileRoot, run int64) string {
	return fmt.Sprintf("forge:%d:%s\x00%s", run, root.Node, root.Path)
}

// revealForge opens the run a notification named, in the source control
// tab.
func (m *model) revealForge(target string) {
	num, rest, _ := strings.Cut(target, ":")
	node, path, _ := strings.Cut(rest, "\x00")
	var n int64
	fmt.Sscan(num, &n)
	signal.Set(m.settings.Page, "workspace")
	m.openSourceControl(fileRoot{Node: node, Path: path}, fmt.Sprintf("run:%d", n))
}

// Handing work to agents ----------------------------------------------------

// sendToSession puts text in the message box of the session a message
// would go to, or of the session shown, showing its chat.
func (m *model) sendToSession(text string) {
	id := m.chatTarget()
	if id == "" {
		if sel := m.layout.peekActiveTab(); isSessionTab(sel) {
			id = sel
		} else if last := m.layout.lastSessionID(); isSessionTab(last) {
			id = last
		}
	}
	if id == "" {
		m.showPluginToast(T("Open a session to send this to."))
		return
	}
	m.askAgent(id, text)
}

func joinNonEmpty(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), " · ")
}

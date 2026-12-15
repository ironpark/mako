package gui

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A changed file's diff, chosen in the Changes tab or in a commit of the
// History tab, shows as a tab of its own, as an open file does: beside the
// terminals and arranged into panes as they are.
//
// A diff tab's ID is diffPrefix, the commit ("" for the work tree's
// changes, or the base they are read against), the node and the file's
// path.
//
// A diff opened with a click is a preview: the next file clicked takes its
// tab rather than opening another, until the tab is kept, with a double
// click on it or its menu, or the diff is worked on.

const diffPrefix = "diff\x00"

// isDiffTab reports whether a tab shows a diff.
func isDiffTab(id string) bool { return strings.HasPrefix(id, diffPrefix) }

// isSessionTab reports whether a tab shows a session, rather than a file,
// a diff, a launcher, or a custom plugin tab.
func isSessionTab(id string) bool {
	return id != "" && !isDocTab(id) && !isDiffTab(id) && !isLaunchTab(id) && !isPluginTab(id)
}

// How each kind of tab goes with the workspace (workspace.go): whether it
// is written down, and how it comes back.

// keptTab reports whether a tab is written down with the workspace: a
// session's and a file's are; a diff's, launcher's, or plugin tab's is not.
func keptTab(id string) bool { return !isDiffTab(id) && !isLaunchTab(id) && !isPluginTab(id) }

// bringBack makes ready what a tab of a layout brought back shows, and
// reports whether it can show it: a file is read again, unless it is open
// already; a diff or plugin tab comes back only while it is still open.
func (m *model) bringBack(id string) bool {
	switch {
	case isDiffTab(id):
		_, open := m.layout.diffInfo(id)
		return open
	case isPluginTab(id):
		_, open := m.layout.pluginTabInfo(id)
		return open
	case isLaunchTab(id):
		return m.sessions.peekLaunch(id) != nil
	case isDocTab(id):
		node, path := splitKey(strings.TrimPrefix(id, docPrefix))
		m.ensureDoc(fileItem{Node: node, Path: path, Name: baseName(path)}, fileRoot{Node: node, Path: parentDir(path)})
	}
	return true
}

// diffTab is what a diff tab shows.
type diffTab struct {
	Root       fileRoot // the project it was opened from, which the panels keep showing
	Repo       string   // the work tree on the node
	Scope      string   // "", "uncommitted", "latest_turn", "commit", "branch"
	Commit     string   // the commit whose change it is, "" for non-commit
	Base       string   // the branch the work tree's changes are read since, "" for HEAD
	SessionID  string   // symbolic session ID for latest_turn scope
	Checkpoint string   // resolved checkpoint commit SHA for latest_turn scope
	Pull       int64    // the pull request whose change it is, read from its forge at Commit, its head
	File       *protocol.GitFile
	Diff       *protocol.Diff
	Err        string
	Loading    bool
	Preview    bool // the next file opened takes this tab
	readGen    uint64
}

// Name is the file's name.
func (d diffTab) Name() string { return baseName(d.File.GetPath()) }

// effectiveScope returns the canonical scope for d.
func (d diffTab) effectiveScope() string {
	if d.Pull > 0 {
		return "pull"
	}
	switch d.Scope {
	case protocol.DiffScopeUncommitted, protocol.DiffScopeLatestTurn, protocol.DiffScopeCommit, protocol.DiffScopeBranch:
		return d.Scope
	}
	if d.Commit != "" {
		return protocol.DiffScopeCommit
	}
	if d.Checkpoint != "" || d.SessionID != "" {
		return protocol.DiffScopeLatestTurn
	}
	if d.Base != "" {
		return protocol.DiffScopeBranch
	}
	return protocol.DiffScopeUncommitted
}

// workTree reports whether the diff is of the mutable work tree against HEAD
// ("uncommitted"), the only scope where Discard Hunk is permitted.
func (d diffTab) workTree() bool {
	return d.effectiveScope() == protocol.DiffScopeUncommitted &&
		d.Pull == 0 && d.Commit == "" && d.Base == "" && d.Checkpoint == "" && d.SessionID == ""
}

// against is the scope-tagged identity segment used in a diff tab's ID:
// uncommitted | turn:<sessionID> | commit:<hash> | branch:<base> | #<pull>@<head>.
func (d diffTab) against() string {
	if d.Pull > 0 {
		return fmt.Sprintf("#%d@%s", d.Pull, d.Commit)
	}
	switch d.effectiveScope() {
	case protocol.DiffScopeLatestTurn:
		if d.SessionID != "" {
			return "turn:" + d.SessionID
		}
		return "turn@" + d.Checkpoint
	case protocol.DiffScopeCommit:
		return "commit:" + d.Commit
	case protocol.DiffScopeBranch:
		return "branch:" + d.Base
	default:
		return protocol.DiffScopeUncommitted
	}
}

func diffTabID(node, repo, against, path string) string {
	return diffPrefix + against + "\x00" + dirKey(node, joinPath(repo, path))
}

// openDiffTab shows a file's diff in a tab, reading it again when the tab
// is already open. A preview takes the tab of the last preview, if any.
func (m *model) openDiffTab(root fileRoot, repo, commit, base string, f *protocol.GitFile, preview bool) {
	m.openDiffFrom(diffTab{Root: root, Repo: repo, Commit: commit, Base: base}, f, preview)
}

// openDiffFrom shows a file's diff in a tab, read as from says: from what
// project and repository, and against what.
func (m *model) openDiffFrom(from diffTab, f *protocol.GitFile, preview bool) {
	id := diffTabID(from.Root.Node, from.Repo, from.against(), f.GetPath())
	var replaced string
	if _, open := m.layout.diffInfo(id); !open && preview {
		for other, d := range signal.Peek(m.layout.Diffs) {
			if d.Preview && m.layout.hasTab(other) {
				replaced = other
			}
		}
	}
	m.putDiff(from, f, preview)
	if replaced != "" {
		m.replaceTab(replaced, id)
		if m.diffSearch != nil {
			m.diffSearch.dropScroll(replaced)
		}
		signal.Update(m.layout.Diffs, func(v map[string]diffTab) map[string]diffTab {
			v = maps.Clone(v)
			delete(v, replaced)
			return v
		})
	}
	m.showTab(id)
	m.readDiffFrom(id, from)
}

// openDiffIn is openDiffFrom in window sw: a Space window, whose layout
// the diff's tab then opens in, as no preview, leaving the main window as
// it is; or the main window for nil.
func (m *model) openDiffIn(sw *spaceWindowState, from diffTab, f *protocol.GitFile) {
	if sw == nil {
		m.openDiffFrom(from, f, false)
		return
	}
	if sw.sidebarPage != nil && signal.Peek(sw.sidebarPage) != "" {
		signal.Set(sw.sidebarPage, "")
	}
	id := m.putDiff(from, f, false)
	signal.Set(sw.focusGroup, m.activateTabInKey(sw.peekLayoutKey(), signal.Peek(sw.focusGroup), id))
	m.readDiffFrom(id, from)
}

// putDiff keeps the diff tab of f, read as from says, as a preview or
// not, and gives its ID.
func (m *model) putDiff(from diffTab, f *protocol.GitFile, preview bool) string {
	id := diffTabID(from.Root.Node, from.Repo, from.against(), f.GetPath())
	signal.Update(m.layout.Diffs, func(v map[string]diffTab) map[string]diffTab {
		v = maps.Clone(v)
		d, ok := v[id]
		if !ok {
			d = diffTab{
				Root:       from.Root,
				Repo:       from.Repo,
				Scope:      from.Scope,
				Commit:     from.Commit,
				Base:       from.Base,
				SessionID:  from.SessionID,
				Checkpoint: from.Checkpoint,
				Pull:       from.Pull,
				Loading:    true,
				Preview:    preview,
			}
		} else {
			if !preview {
				d.Preview = false
			}
			if from.SessionID == "" && from.Checkpoint != "" {
				d.Checkpoint = from.Checkpoint
			}
		}
		d.File = f
		v[id] = d
		return v
	})
	return id
}

// readDiffFrom reads diff tab id's diff, and the list of files from
// changed that it steps through.
func (m *model) readDiffFrom(id string, from diffTab) {
	m.readDiff(id)
	if from.Pull == 0 {
		if from.Commit != "" {
			m.loadDiffCommit(from.commitKey())
		} else {
			m.loadDiffChanges(from.group(), false)
		}
	}
}

// doubleTap is how soon a second tap on a tab makes a double tap.
const doubleTap = 400 * time.Millisecond

// tabTap is the last tap on a tab, and when.
type tabTap struct {
	id string
	at time.Time
}

// keepDiff makes a preview diff's tab its own.
func (m *model) keepDiff(id string) {
	m.updateDiff(id, func(d *diffTab) { d.Preview = false })
}

// readDiff reads a diff tab's diff, keeping the last on show until it
// comes.
func (m *model) readDiff(id string) {
	d, ok := m.layout.diffInfo(id)
	if !ok {
		return
	}
	gen := d.readGen + 1
	m.updateDiff(id, func(cur *diffTab) { cur.readGen = gen })

	req := &protocol.GitDiff{
		NodeId: m.remoteID(d.Root.Node),
		Root:   d.Repo,
		Path:   d.File.GetPath(),
		From:   d.File.GetFrom(),
	}
	wantScope := d.effectiveScope()
	switch wantScope {
	case "pull":
		req.Pull = d.Pull
		req.Commit = d.Commit
	case protocol.DiffScopeCommit:
		req.Commit = d.Commit
	case protocol.DiffScopeLatestTurn:
		if !m.supportsDiffScopes(d.Root.Node) {
			m.updateDiff(id, func(cur *diffTab) {
				if cur.readGen != gen {
					return
				}
				cur.Diff, cur.Loading = nil, false
				cur.Err = T("The mako on this node is older and cannot do this. Update it there.")
			})
			return
		}
		// Keep symbolic session requests symbolic so a failed turn capture
		// never falls back to a prior turn's resolved SHA.
		if d.SessionID != "" {
			req.SessionId = d.SessionID
		} else {
			req.Checkpoint = d.Checkpoint
		}
	case protocol.DiffScopeBranch:
		if d.Base == "auto" && !m.supportsDiffScopes(d.Root.Node) {
			m.updateDiff(id, func(cur *diffTab) {
				if cur.readGen != gen {
					return
				}
				cur.Diff, cur.Loading = nil, false
				cur.Err = T("The mako on this node is older and cannot do this. Update it there.")
			})
			return
		}
		req.Base = d.Base
	}
	fetch(m, 20*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Diff, error) {
		return c.GitDiff(ctx, req)
	}, func(diff *protocol.Diff, err error) {
		m.updateDiff(id, func(cur *diffTab) {
			if cur.readGen != gen {
				return // discard late reply for a superseded read generation
			}
			if err == nil && diff != nil && wantScope == protocol.DiffScopeLatestTurn {
				if diff.GetDiffScope() != protocol.DiffScopeLatestTurn ||
					(cur.SessionID == "" && cur.Checkpoint != "" && diff.GetCheckpoint() != cur.Checkpoint) {
					cur.Diff, cur.Loading = nil, false
					cur.Err = T("The mako on this node is older and cannot do this. Update it there.")
					return
				}
			}
			cur.Diff, cur.Err, cur.Loading = diff, "", false
			if err != nil {
				cur.Diff = nil
				if cur.SessionID != "" {
					cur.Checkpoint = ""
				}
				cur.Err = nodeErr(err)
				return
			}
			if diff != nil && diff.GetCheckpoint() != "" {
				cur.Checkpoint = diff.GetCheckpoint()
			}
		})
	})
}

func (m *model) updateDiff(id string, fn func(*diffTab)) {
	signal.Update(m.layout.Diffs, func(v map[string]diffTab) map[string]diffTab {
		d, ok := v[id]
		if !ok {
			return v // closed meanwhile
		}
		v = maps.Clone(v)
		fn(&d)
		v[id] = d
		return v
	})
}

// followChanges reads again the open diffs of a work tree's changes, as
// its changes are read again: a file may have changed with the rest, or
// have none left.
func (m *model) followChanges(g diffGroup, ch *protocol.GitChanges) {
	m.followChangesWithCheckpoint(g, ch, "", "")
}

func (m *model) followChangesWithCheckpoint(g diffGroup, ch *protocol.GitChanges, newCheckpoint, disabledReason string) {
	for id, d := range signal.Peek(m.layout.Diffs) {
		if d.Pull > 0 || d.Commit != "" || d.group() != g {
			continue
		}
		if disabledReason != "" {
			m.updateDiff(id, func(cur *diffTab) {
				cur.readGen++
				if cur.SessionID != "" {
					cur.Checkpoint = ""
				}
				cur.Diff = nil
				cur.Loading = false
				cur.Err = disabledReason
			})
			continue
		}
		i := slices.IndexFunc(ch.GetFiles(), func(f *protocol.GitFile) bool { return f.GetPath() == d.File.GetPath() })
		if i < 0 {
			m.updateDiff(id, func(cur *diffTab) {
				cur.readGen++
				if cur.SessionID != "" {
					cur.Checkpoint = newCheckpoint
				} else if newCheckpoint != "" {
					cur.Checkpoint = newCheckpoint
				}
				cur.Diff, cur.Err, cur.Loading = &protocol.Diff{}, "", false
			})
			continue
		}
		m.updateDiff(id, func(cur *diffTab) {
			cur.File = ch.GetFiles()[i]
			if cur.SessionID != "" {
				cur.Checkpoint = newCheckpoint
			} else if newCheckpoint != "" {
				cur.Checkpoint = newCheckpoint
			}
		})
		m.readDiff(id)
	}
}

// closeDiff closes a diff's tab.
func (m *model) closeDiff(id string) {
	m.clearFindForTab(id)
	m.closeTab(id)
	if m.diffSearch != nil {
		m.diffSearch.dropScroll(id)
	}
	signal.Update(m.layout.Diffs, func(v map[string]diffTab) map[string]diffTab {
		v = maps.Clone(v)
		delete(v, id)
		return v
	})
}

// siblings are the files a diff steps through: the changes it is one of,
// or the commit's files.
func (m *model) siblings(d diffTab) []*protocol.GitFile {
	if d.Pull > 0 {
		return nil // the source control tab lists a pull request's files
	}
	if d.Commit != "" {
		return signal.Peek(m.diffChanges.Commits)[d.commitKey()]
	}
	return signal.Peek(m.diffChanges.Groups)[d.group()].GetFiles()
}

// stepDiff shows the next changed file's diff, or with -1 the one before,
// in the tab the diff shown is in when it is a preview.
func (m *model) stepDiff(dir int) {
	id := m.layout.peekActiveTab()
	d, ok := m.layout.diffInfo(id)
	if !ok {
		return
	}
	files := m.siblings(d)
	i := slices.IndexFunc(files, func(f *protocol.GitFile) bool { return f.GetPath() == d.File.GetPath() })
	if i < 0 || i+dir < 0 || i+dir >= len(files) {
		return
	}
	m.openDiffFrom(d, files[i+dir], d.Preview)
}

// askDiscardHunk undoes a hunk of a work tree's diff, once confirmed.
func (m *model) askDiscardHunk(id string, hunk []*protocol.DiffLine) {
	discard := func() {
		d, ok := m.layout.diffInfo(id)
		if !ok {
			return
		}
		m.keepDiff(id)
		req := &protocol.GitRun{NodeId: m.remoteID(d.Root.Node), Root: d.Repo, Op: protocol.GitOpDiscard, Paths: []string{d.File.GetPath()}, Hunk: hunk}
		fetch(m, gitOpTimeout, func(ctx context.Context, c *client.Client) (*protocol.GitResult, error) {
			return c.GitRun(ctx, req)
		}, func(_ *protocol.GitResult, err error) {
			if err != nil {
				m.updateDiff(id, func(d *diffTab) { d.Err = nodeErr(err) })
				return
			}
			m.readDiff(id)
			m.loadDiffChanges(d.group(), true)
		})
	}
	m.askConfirm(confirmation{
		Title:  T("Discard this hunk?"),
		Body:   T("Its lines go back to what the last commit has. The change is lost."),
		Action: T("Discard hunk"),
		Run:    discard,
	})
}

// View --------------------------------------------------------------------------

// firstChange is the line of a diff's first change in the file as it is
// now, 0 for none.
func firstChange(d *protocol.Diff) int {
	for _, l := range d.GetLines() {
		if l.GetOp() == "+" || l.GetOp() == "-" {
			return int(max(l.GetNew(), 1))
		}
	}
	return 0
}

// diffTabFace is a diff's tab: how the file changed, its name, and in a
// commit, which. A preview's name is in italics, and a double click keeps it.
func diffTabFace(m *model, id string, d diffTab, selected, focused bool) ggui.Widget {
	name := d.Name()
	label := name
	switch {
	case d.Pull > 0:
		label += fmt.Sprintf(" · #%d", d.Pull)
	case d.effectiveScope() == protocol.DiffScopeLatestTurn:
		label += " · " + T("Turn")
	case d.Commit != "":
		label += " @ " + shortHash(d.Commit)
	case d.Base != "":
		label += " ← " + d.Base
	}
	t := ui.EditorTab(label, func() {
		// The bar is drawn again as the first tap shows the tab, so the
		// last tap is kept with the layout state.
		if m.layout.tapTab(id, time.Now()) {
			m.keepDiff(id)
		}
		m.showTab(id)
	}).Icon(statusIcon(d.File.GetStatus())).MaxLabelWidth(190).
		Status(nil).Selected(selected).Current(focused).Preview(d.Preview).
		OnClose(func() { m.closeDiff(id) }).CloseName(Tf("Close %s", label))
	return diffTabMenu(m, t, id, func() { m.closeDiff(id) })
}

// diffTabView is a diff tab's content: the file's line and the diff's
// tools over its lines, and while lines are picked, what to do with them.
func diffTabView(m *model, id string) ggui.Widget {
	d := ggui.Map(m.layout.Diffs, func(v map[string]diffTab) diffTab { return v[id] }).WithEqual(func(a, b diffTab) bool {
		return a.Err == b.Err && a.Loading == b.Loading && protocol.Same(a.File, b.File) && protocol.Same(a.Diff, b.Diff)
	})
	mode := ggui.Map(m.Prefs, func(p prefs) diffMode { return diffMode{Split: p.DiffSplit, Wrap: p.DiffWrap} })
	sel := ggui.State(noSel)
	sibs := ggui.Derived(func(read ggui.Read) int {
		cur := read.Get(d)
		if cur.Pull > 0 {
			return 0
		}
		if cur.Commit != "" {
			return len(read.Get(m.diffChanges.Commits)[cur.commitKey()])
		}
		return len(read.Get(m.diffChanges.Groups)[cur.group()].GetFiles())
	})
	type shown struct {
		D          diffTab
		Mode       diffMode
		Sel        lineSel
		Sibs       int
		SearchQ    string
		ActiveJump diffSearchActiveForTab
	}
	state := ggui.Derived(func(read ggui.Read) shown {
		cur := read.Get(d)
		s := read.Get(sel)
		if s.To >= len(cur.Diff.GetLines()) {
			s = noSel // the diff was read again, shorter
		}
		sq, aj := "", diffSearchActiveForTab{}
		if m.diffSearch != nil && read.Get(m.diffSearch.Open) {
			target := read.Get(m.diffSearch.Target)
			if target.matchesTab(cur) {
				res := read.Get(m.diffSearch.Result)
				sq = res.Query
				if sq == "" {
					sq = read.Get(m.diffSearch.Query)
				}
				if res.ActiveIdx >= 0 && res.ActiveIdx < len(res.Matches) {
					mt := res.Matches[res.ActiveIdx]
					if mt.GetPath() == cur.File.GetPath() && !mt.GetDrawerOnly() {
						aj = diffSearchActiveForTab{Match: mt, JumpSeq: res.JumpSeq}
					}
				}
			}
		}
		return shown{cur, read.Get(mode), s, read.Get(sibs), sq, aj}
	}).WithEqual(func(a, b shown) bool {
		return a.Mode == b.Mode && a.Sel == b.Sel && a.Sibs == b.Sibs &&
			a.SearchQ == b.SearchQ && a.ActiveJump.JumpSeq == b.ActiveJump.JumpSeq &&
			protocol.Same(a.ActiveJump.Match, b.ActiveJump.Match) &&
			a.D.Err == b.D.Err && a.D.Loading == b.D.Loading &&
			protocol.Same(a.D.File, b.D.File) && protocol.Same(a.D.Diff, b.D.Diff)
	})
	return ggui.View(state, func(v shown) ggui.Widget {
		dt := v.D
		pick := func(i int, extend bool) {
			cur := signal.Peek(sel)
			switch {
			case extend && !cur.empty():
				signal.Set(sel, lineSel{min(cur.From, i), max(cur.To, i)})
			case cur.From == i && cur.To == i:
				signal.Set(sel, noSel)
			default:
				signal.Set(sel, lineSel{i, i})
			}
		}
		hunk := func(i int) ggui.Widget {
			start, lines := hunkAt(dt.Diff.GetLines(), i)
			actions := []ggui.Widget{
				iconButton("send-horizontal", T("Ask an agent about this hunk"), func() { signal.Set(sel, lineSel{start + 1, start + len(lines)}) }),
			}
			if dt.workTree() && (dt.File.GetStatus() == protocol.GitModified || dt.File.GetStatus() == protocol.GitRenamed) {
				actions = append(actions, iconButton("undo-2", T("Discard this hunk"), func() { m.askDiscardHunk(id, lines) }))
			}
			return widget.Row(actions...).Gap(2)
		}
		var body ggui.Widget
		if note := diffNote(dt.Loading, dt.Err, dt.Diff); note != nil {
			body = note
		} else {
			scrollState := m.diffSearch.scrollFor(id)
			body = diffRowsWithSearch(dt.Diff, v.Mode, v.Sel, pick, hunk, diffRowSearchOpts{
				Query:       v.SearchQ,
				ActiveMatch: v.ActiveJump.Match,
				JumpSeq:     v.ActiveJump.JumpSeq,
				Scroll:      scrollState,
			})
		}
		rows := []ggui.Widget{
			diffHeader(dt.File, diffTools(m, id, dt, v.Mode)),
			hline(),
			widget.Expanded(widget.Box(body).Fill(skin.Surface1)),
		}
		if !v.Sel.empty() {
			rows = append(rows, selectionBar(m, dt.Root, joinPath(subfolder(dt.Repo, dt.Root.Path), dt.File.GetPath()), dt.Diff.GetLines(), sel))
		}
		rows = append(rows, draftReviewBar(m, dt.Root))
		return widget.Column(rows...).Stretch()
	})
}

// diffNote is what a diff shows in place of its lines, nil when it has
// lines to show.
func diffNote(loading bool, err string, d *protocol.Diff) ggui.Widget {
	switch {
	case loading:
		return widget.Center(ui.Spinner())
	case err != "":
		return paneNote(err)
	case d.GetBinary():
		return paneNote(T("A binary file; no lines to show."))
	case len(d.GetLines()) == 0:
		return paneNote(T("No changes in its lines."))
	}
	return nil
}

// diffTools are a diff's controls: the files before and after it, how it
// is drawn, and reading it again.
func diffTools(m *model, id string, d diffTab, mode diffMode) ggui.Widget {
	toggle := func(glyph, label string, on bool, set func(*prefs)) ggui.Widget {
		c := skin.ExtraMuted
		if on {
			c = skin.Fg
		}
		return ui.Tooltip(ui.ButtonWith(icon(glyph).Color(c), func(turn ggui.UI) {
			turn.Update(m.Prefs, func(p prefs) prefs { set(&p); return p })
		}).Ghost().Pad(6).Radius(6).Name(label), label)
	}
	tools := []ggui.Widget{}
	if len(m.siblings(d)) > 1 {
		tools = append(tools,
			iconButton("chevron-up", T("Previous file (⌥⌘↑)"), func() { m.showTab(id); m.stepDiff(-1) }),
			iconButton("chevron-down", T("Next file (⌥⌘↓)"), func() { m.showTab(id); m.stepDiff(1) }),
		)
	}
	return widget.Row(append(tools,
		iconButton("search", T("Search diff"), func() { m.openDiffSearchForTab(id) }),
		toggle("columns-2", T("Side by side"), mode.Split, func(p *prefs) { p.DiffSplit = !p.DiffSplit }),
		toggle("wrap-text", T("Wrap long lines"), mode.Wrap, func(p *prefs) { p.DiffWrap = !p.DiffWrap }),
		iconButton("refresh-cw", T("Refresh"), func() { m.readDiff(id) }),
	)...).Gap(2)
}

// diffHeaderBar is the workspace header over a diff tab: the file, where
// it is, and in a commit, which.
func diffHeaderBar(m *model, id string, d diffTab) ggui.Widget {
	host := nodeName(m.sessions.peekNodes(), d.Root.Node)
	what := T("Changes")
	switch {
	case d.effectiveScope() == protocol.DiffScopeLatestTurn:
		what = T("Latest turn")
	case d.Commit != "":
		what = shortHash(d.Commit)
	case d.Base != "":
		what = Tf("Since %s", d.Base)
	}
	path := joinPath(d.Repo, d.File.GetPath())
	items := []ui.MenuEntry{
		ui.MenuItem(T("Open file"), func(ggui.UI) {
			m.openFile(fileItem{Key: dirKey(d.Root.Node, path), Node: d.Root.Node, Path: path, Name: d.Name()})
		}),
		ui.MenuItem(T("Copy path"), func(ggui.UI) { ggui.CurrentClipboard().Write(path) }),
		ui.MenuItem(T("Refresh"), func(ggui.UI) { m.readDiff(id) }),
	}
	items = append(items, m.editorItems(d.Root.Node, path, func() int { return firstChange(d.Diff) }, nil)...)
	if d.Preview {
		items = append(items, ui.MenuItem(T("Keep open"), func(ggui.UI) { m.keepDiff(id) }))
	}
	items = append(items, ui.MenuSeparator(), ui.MenuItem(T("Close diff"), func(ggui.UI) { m.closeDiff(id) }))
	return widget.Row(
		widget.Text(d.Name()).Size(13.5).Weight(ggui.WeightMedium).NoWrap(),
		widget.Expanded(widget.HugY(widget.Align(whereCrumb(host, prettyPath(path))).Left())),
		muted(widget.Text(what).Size(12.5).NoWrap()),
		iconMenu(ui.MenuWith(icon("ellipsis"), items...).Name(T("Diff actions")), 6),
	).Gap(10)
}

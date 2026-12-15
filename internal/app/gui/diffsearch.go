package gui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// diffSearchDebounce is how long typing pauses before issuing GitDiffSearch.
var diffSearchDebounce = 200 * time.Millisecond

// diffSearchTarget identifies the diff scope being searched across files.
type diffSearchTarget struct {
	Root       fileRoot
	Repo       string
	Scope      string // uncommitted, latest_turn, commit, branch
	Base       string
	Commit     string
	Checkpoint string
	SessionID  string
}

func (t diffSearchTarget) effectiveScope() string {
	switch t.Scope {
	case protocol.DiffScopeUncommitted, protocol.DiffScopeLatestTurn, protocol.DiffScopeCommit, protocol.DiffScopeBranch:
		return t.Scope
	}
	if t.Commit != "" {
		return protocol.DiffScopeCommit
	}
	if t.Checkpoint != "" || t.SessionID != "" {
		return protocol.DiffScopeLatestTurn
	}
	if t.Base != "" {
		return protocol.DiffScopeBranch
	}
	return protocol.DiffScopeUncommitted
}

func (t diffSearchTarget) matchesTab(d diffTab) bool {
	if t.Root.Node != d.Root.Node || cmp.Or(t.Repo, t.Root.Path) != cmp.Or(d.Repo, d.Root.Path) {
		return false
	}
	sc := t.effectiveScope()
	if sc != d.effectiveScope() {
		return false
	}
	switch sc {
	case protocol.DiffScopeCommit:
		return t.Commit == d.Commit
	case protocol.DiffScopeLatestTurn:
		if t.SessionID != "" && d.SessionID != "" {
			return t.SessionID == d.SessionID
		}
		return t.Checkpoint != "" && t.Checkpoint == d.Checkpoint
	case protocol.DiffScopeBranch:
		return t.Base == d.Base || t.Base == "auto" || d.Base == "auto"
	default:
		return true
	}
}

func (t diffSearchTarget) matchesGroup(g diffGroup) bool {
	if t.Root.Node != g.Root.Node || cmp.Or(t.Repo, t.Root.Path) != cmp.Or(g.Repo, g.Root.Path) {
		return false
	}
	sc := t.effectiveScope()
	if sc != g.effectiveScope() {
		return false
	}
	switch sc {
	case protocol.DiffScopeLatestTurn:
		if t.SessionID != "" || g.SessionID != "" {
			return t.SessionID == g.SessionID
		}
		return t.Checkpoint != "" && t.Checkpoint == g.Checkpoint
	case protocol.DiffScopeBranch:
		return t.Base == g.Base || t.Base == "auto" || g.Base == "auto"
	default:
		return true
	}
}

func (t diffSearchTarget) scopeLabel() string {
	switch t.effectiveScope() {
	case protocol.DiffScopeLatestTurn:
		return T("Latest turn")
	case protocol.DiffScopeCommit:
		if t.Commit != "" {
			return "@ " + shortHash(t.Commit)
		}
		return T("Commit")
	case protocol.DiffScopeBranch:
		if t.Base != "" && t.Base != "auto" {
			return "← " + t.Base
		}
		return T("Branch")
	default:
		return T("Uncommitted")
	}
}

// diffSearchActiveForTab carries the active match and jump sequence for an open diff tab.
type diffSearchActiveForTab struct {
	Match   *protocol.GitDiffSearchMatch
	JumpSeq uint64
}

// diffSearchSnapshot holds the reactive result set of a workspace diff search,
// bound to the exact Target, Query, and request generation that produced it.
type diffSearchSnapshot struct {
	Target     diffSearchTarget
	Query      string
	Gen        uint64
	Complete   bool
	Matches    []*protocol.GitDiffSearchMatch
	TotalFiles int32
	Truncated  bool
	Loading    bool
	Err        string
	ActiveIdx  int
	JumpSeq    uint64
}

// diffSearchState stores workspace-level cross-file diff search state on *model
// so stepping across files (reusing the preview diff tab) never unmounts the
// search bar, drops focus, or resets match index. UI goroutine only.
type diffSearchState struct {
	Open       *ggui.StateValue[bool]
	Owner      *ggui.StateValue[string] // "" = main window, spaceID = owning Space window
	Query      *ggui.StateValue[string]
	Target     *ggui.StateValue[diffSearchTarget]
	Result     *ggui.StateValue[diffSearchSnapshot]
	DrawerOpen *ggui.StateValue[bool]

	ownerSW        *spaceWindowState
	openedOverTab  string // non-diff tab active when search_diff intent opened the bar
	focusField     ggui.FocusRef
	debounceTimer  *time.Timer
	inFlightCancel context.CancelFunc
	reqSeq         uint64
	jumpSeq        uint64
	scrolls        map[string]*diffScrollState
}

func newDiffSearchState() *diffSearchState {
	return &diffSearchState{
		Open:       ggui.State(false),
		Owner:      ggui.State(""),
		Query:      ggui.State(""),
		Target:     ggui.State(diffSearchTarget{}),
		Result:     ggui.State(diffSearchSnapshot{ActiveIdx: -1}),
		DrawerOpen: ggui.State(true),
		scrolls:    map[string]*diffScrollState{},
	}
}

func (s *diffSearchState) scrollFor(tabID string) *diffScrollState {
	if s == nil {
		return nil
	}
	if s.scrolls == nil {
		s.scrolls = map[string]*diffScrollState{}
	}
	st := s.scrolls[tabID]
	if st == nil {
		st = newDiffScrollState()
		s.scrolls[tabID] = st
	}
	return st
}

func (s *diffSearchState) dropScroll(tabID string) {
	if s != nil {
		delete(s.scrolls, tabID)
	}
}

func (s *diffSearchState) pruneScrolls(open map[string]diffTab) {
	if s == nil || len(s.scrolls) == 0 {
		return
	}
	for id := range s.scrolls {
		if _, ok := open[id]; !ok {
			delete(s.scrolls, id)
		}
	}
}

func (s *diffSearchState) cancelPending() {
	if s == nil {
		return
	}
	if s.debounceTimer != nil {
		s.debounceTimer.Stop()
		s.debounceTimer = nil
	}
	if s.inFlightCancel != nil {
		s.inFlightCancel()
		s.inFlightCancel = nil
	}
}

// supportsDiffScopes reports whether both the local forwarding daemon and
// nodeID's target daemon advertise at least RevisionDiffScopes, using the
// shared nodeSupportsRevision helper from resume.go.
func (m *model) supportsDiffScopes(nodeID string) bool {
	conn := m.sessions.peekConn()
	target := nodeID
	if target == "" {
		target = conn.Self.GetId()
	}
	return nodeSupportsRevision(conn, m.sessions.peekNodes(), target, protocol.RevisionDiffScopes)
}

// openDiffSearchForTab opens the workspace-level diff search bar scoped to the
// given open diff tab.
func (m *model) openDiffSearchForTab(tabID string) {
	d, ok := m.layout.diffInfo(tabID)
	if !ok {
		return
	}
	if d.Pull > 0 {
		// Pull-request diffs are forge-sourced; only local/node git scopes are searched.
		return
	}
	target := diffSearchTarget{
		Root:      d.Root,
		Repo:      cmp.Or(d.Repo, d.Root.Path),
		Scope:     d.effectiveScope(),
		Base:      d.Base,
		Commit:    d.Commit,
		SessionID: d.SessionID,
	}
	if d.SessionID == "" {
		target.Checkpoint = d.Checkpoint
	}
	m.openDiffSearchTargetIn(nil, target)
}

// openDiffSearchTarget opens (or retargets) the workspace-level diff search bar
// in the main window.
func (m *model) openDiffSearchTarget(target diffSearchTarget) {
	m.openDiffSearchTargetIn(nil, target)
}

// openDiffSearchTargetIn opens (or retargets) the workspace-level diff search
// bar owned by sw (or the main window when sw is nil).
func (m *model) openDiffSearchTargetIn(sw *spaceWindowState, target diffSearchTarget) {
	if m.diffSearch == nil {
		return
	}
	target.Scope = target.effectiveScope()
	// Keep symbolic session targets symbolic.
	if target.Scope == protocol.DiffScopeLatestTurn && target.SessionID != "" {
		target.Checkpoint = ""
	}
	prev := signal.Peek(m.diffSearch.Target)
	retargeted := prev != target
	if retargeted {
		m.diffSearch.reqSeq++
		m.diffSearch.cancelPending()
	}

	ownerID := ""
	activeTab := m.layout.peekActiveTab()
	if sw != nil {
		ownerID = sw.spaceID
		activeTab = m.peekSpaceWindowActiveTab(sw)
	}
	m.diffSearch.ownerSW = sw
	signal.Set(m.diffSearch.Owner, ownerID)
	if activeTab != "" && !isDiffTab(activeTab) {
		m.diffSearch.openedOverTab = activeTab
	} else {
		m.diffSearch.openedOverTab = ""
	}

	signal.Set(m.diffSearch.Target, target)
	m.diffSearch.focusField.Focus()
	signal.Set(m.diffSearch.Open, true)

	q := signal.Peek(m.diffSearch.Query)
	curRes := signal.Peek(m.diffSearch.Result)
	if retargeted {
		// Immediately clear stale matches from the previous scope/repo so
		// clicking an old match cannot open the wrong path under the new scope.
		signal.Set(m.diffSearch.Result, diffSearchSnapshot{
			Target:    target,
			Query:     q,
			Gen:       m.diffSearch.reqSeq,
			ActiveIdx: -1,
		})
	}
	if q != "" {
		if retargeted || curRes.Target != target || curRes.Query != q || !curRes.Complete {
			m.runDiffSearchNow(false)
		}
	}
}

// closeDiffSearch closes the workspace-level diff search bar, bumps the request
// generation, cancels any pending or in-flight request, and marks an in-flight
// read incomplete so reopening with the same query restarts cleanly.
func (m *model) closeDiffSearch() {
	if m.diffSearch == nil {
		return
	}
	m.diffSearch.reqSeq++
	m.diffSearch.cancelPending()
	cur := signal.Peek(m.diffSearch.Result)
	if cur.Loading {
		cur.Loading = false
		cur.Complete = false
		signal.Set(m.diffSearch.Result, cur)
	}
	signal.Set(m.diffSearch.Open, false)
}

// setDiffSearchQuery updates the search query (preserving literal whitespace)
// and schedules a debounced search.
func (m *model) setDiffSearchQuery(q string) {
	if m.diffSearch == nil {
		return
	}
	signal.Set(m.diffSearch.Query, q)
	m.diffSearch.reqSeq++
	m.diffSearch.cancelPending()
	if q == "" {
		signal.Set(m.diffSearch.Result, diffSearchSnapshot{
			Target:    signal.Peek(m.diffSearch.Target),
			Gen:       m.diffSearch.reqSeq,
			Complete:  true,
			ActiveIdx: -1,
		})
		return
	}
	delay := diffSearchDebounce
	if delay <= 0 {
		m.runDiffSearchNow(true)
		return
	}
	m.diffSearch.debounceTimer = time.AfterFunc(delay, func() {
		if m.post != nil {
			m.post(func() {
				if signal.Peek(m.diffSearch.Open) {
					m.runDiffSearchNow(true)
				}
			})
		}
	})
}

// runDiffSearchNow cancels any previous in-flight GitDiffSearch request and
// runs a new search for the current target and literal query.
func (m *model) runDiffSearchNow(jumpFirst bool) {
	if m.diffSearch == nil {
		return
	}
	q := signal.Peek(m.diffSearch.Query)
	target := signal.Peek(m.diffSearch.Target)
	if q == "" {
		m.diffSearch.reqSeq++
		m.diffSearch.cancelPending()
		signal.Set(m.diffSearch.Result, diffSearchSnapshot{
			Target:    target,
			Gen:       m.diffSearch.reqSeq,
			Complete:  true,
			ActiveIdx: -1,
		})
		return
	}
	repo := cmp.Or(target.Repo, target.Root.Path)
	if repo == "" {
		return
	}
	if !m.supportsDiffScopes(target.Root.Node) {
		m.diffSearch.reqSeq++
		m.diffSearch.cancelPending()
		signal.Set(m.diffSearch.Result, diffSearchSnapshot{
			Target:    target,
			Query:     q,
			Gen:       m.diffSearch.reqSeq,
			Complete:  true,
			Err:       T("The mako on this node is older and cannot do this. Update it there."),
			ActiveIdx: -1,
		})
		return
	}
	m.diffSearch.cancelPending()
	m.diffSearch.reqSeq++
	seq := m.diffSearch.reqSeq

	prev := signal.Peek(m.diffSearch.Result)
	sameTarget := prev.Target == target
	var prevMatches []*protocol.GitDiffSearchMatch
	prevFiles := int32(0)
	prevTrunc := false
	prevActive := -1
	if sameTarget {
		prevMatches = prev.Matches
		prevFiles = prev.TotalFiles
		prevTrunc = prev.Truncated
		prevActive = prev.ActiveIdx
	}
	signal.Set(m.diffSearch.Result, diffSearchSnapshot{
		Target:     target,
		Query:      q,
		Gen:        seq,
		Complete:   false,
		Matches:    prevMatches,
		TotalFiles: prevFiles,
		Truncated:  prevTrunc,
		Loading:    true,
		ActiveIdx:  prevActive,
		JumpSeq:    prev.JumpSeq,
	})

	reqCtx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	m.diffSearch.inFlightCancel = cancel

	req := &protocol.GitDiffSearch{
		NodeId:     m.remoteID(target.Root.Node),
		Root:       repo,
		Query:      q,
		DiffScope:  target.effectiveScope(),
		Base:       target.Base,
		Commit:     target.Commit,
		SessionId:  target.SessionID,
		MaxMatches: gitref.DefaultSearchMaxMatches,
	}
	// Keep symbolic session requests symbolic; only send Checkpoint when pinned.
	if target.SessionID == "" {
		req.Checkpoint = target.Checkpoint
	}

	if m.post == nil || m.link == nil {
		cancel()
		return
	}
	go func() {
		defer cancel()
		c, err := m.link.client(reqCtx)
		var res *protocol.GitDiffSearchResult
		if err == nil {
			res, err = c.GitDiffSearch(reqCtx, req)
		}
		if reqCtx.Err() != nil && err != nil {
			// Cancelled by newer query or close; ignore unless timeout.
			if reqCtx.Err() == context.Canceled {
				return
			}
		}
		m.post(func() {
			if m.diffSearch == nil || m.diffSearch.reqSeq != seq || !signal.Peek(m.diffSearch.Open) {
				return
			}
			m.diffSearch.inFlightCancel = nil
			if err != nil {
				signal.Set(m.diffSearch.Result, diffSearchSnapshot{
					Target:    target,
					Query:     q,
					Gen:       seq,
					Complete:  true,
					Err:       nodeErr(err),
					ActiveIdx: -1,
				})
				return
			}
			if dis := res.GetDisabledReason(); dis != "" {
				signal.Set(m.diffSearch.Result, diffSearchSnapshot{
					Target:    target,
					Query:     q,
					Gen:       seq,
					Complete:  true,
					Err:       dis,
					ActiveIdx: -1,
				})
				return
			}
			// Verify echoed diff scope to guard against stale/older daemons.
			if res.GetDiffScope() != "" && res.GetDiffScope() != target.effectiveScope() {
				signal.Set(m.diffSearch.Result, diffSearchSnapshot{
					Target:    target,
					Query:     q,
					Gen:       seq,
					Complete:  true,
					Err:       T("The mako on this node is older and cannot do this. Update it there."),
					ActiveIdx: -1,
				})
				return
			}
			matches := res.GetMatches()
			// Update target with resolved base from daemon (keep symbolic
			// latest_turn targets symbolic without pinning Checkpoint).
			curT := signal.Peek(m.diffSearch.Target)
			if res.GetResolvedBase() != "" && (curT.Base == "" || curT.Base == "auto") {
				curT.Base = res.GetResolvedBase()
				signal.Set(m.diffSearch.Target, curT)
			}
			activeIdx := -1
			if len(matches) > 0 {
				if !jumpFirst && sameTarget && prevActive >= 0 && prevActive < len(matches) {
					activeIdx = prevActive
				} else {
					activeIdx = 0
				}
			}
			signal.Set(m.diffSearch.Result, diffSearchSnapshot{
				Target:     curT,
				Query:      q,
				Gen:        seq,
				Complete:   true,
				Matches:    matches,
				TotalFiles: res.GetTotalFiles(),
				Truncated:  res.GetTruncated(),
				ActiveIdx:  activeIdx,
				JumpSeq:    m.diffSearch.jumpSeq,
			})
			if jumpFirst && activeIdx >= 0 {
				m.navigateDiffSearchMatch(activeIdx)
			}
		})
	}()
}

// diffSearchGroupReloaded re-runs an open cross-file diff search when
// followDiffChanges reloads the matching scope group, clearing matches and
// resolved checkpoints on disabled/failed turn responses.
func (m *model) diffSearchGroupReloaded(g diffGroup, newCheckpoint, disabledReason string) {
	if m.diffSearch == nil || !signal.Peek(m.diffSearch.Open) {
		return
	}
	target := signal.Peek(m.diffSearch.Target)
	if !target.matchesGroup(g) {
		return
	}
	if disabledReason != "" {
		m.diffSearch.reqSeq++
		m.diffSearch.cancelPending()
		if target.SessionID != "" {
			target.Checkpoint = ""
			signal.Set(m.diffSearch.Target, target)
		}
		signal.Set(m.diffSearch.Result, diffSearchSnapshot{
			Target:    target,
			Query:     signal.Peek(m.diffSearch.Query),
			Gen:       m.diffSearch.reqSeq,
			Complete:  true,
			Err:       disabledReason,
			ActiveIdx: -1,
		})
		return
	}
	if target.SessionID == "" && newCheckpoint != "" && target.Checkpoint != newCheckpoint {
		target.Checkpoint = newCheckpoint
		signal.Set(m.diffSearch.Target, target)
	}
	if signal.Peek(m.diffSearch.Query) != "" {
		m.runDiffSearchNow(false)
	}
}

// stepDiffSearch moves to the next (+1) or previous (-1) diff search match,
// wrapping around and opening/reusing the preview diff tab without dropping
// search focus.
func (m *model) stepDiffSearch(dir int) {
	if m.diffSearch == nil || !signal.Peek(m.diffSearch.Open) {
		return
	}
	res := signal.Peek(m.diffSearch.Result)
	if len(res.Matches) == 0 {
		return
	}
	next := res.ActiveIdx + dir
	if res.ActiveIdx < 0 {
		if dir >= 0 {
			next = 0
		} else {
			next = len(res.Matches) - 1
		}
	} else {
		next = (next%len(res.Matches) + len(res.Matches)) % len(res.Matches)
	}
	m.navigateDiffSearchMatch(next)
}

// navigateDiffSearchMatch selects match idx and opens/reuses the preview diff
// tab to scroll to it (unless drawer_only).
func (m *model) navigateDiffSearchMatch(idx int) {
	if m.diffSearch == nil {
		return
	}
	res := signal.Peek(m.diffSearch.Result)
	if idx < 0 || idx >= len(res.Matches) {
		return
	}
	match := res.Matches[idx]
	m.diffSearch.jumpSeq++
	res.ActiveIdx = idx
	res.JumpSeq = m.diffSearch.jumpSeq
	signal.Set(m.diffSearch.Result, res)

	if match.GetDrawerOnly() {
		return
	}
	target := signal.Peek(m.diffSearch.Target)
	if res.Target != target {
		return
	}
	from := diffTab{
		Root:      target.Root,
		Repo:      cmp.Or(target.Repo, target.Root.Path),
		Scope:     target.effectiveScope(),
		Commit:    target.Commit,
		Base:      target.Base,
		SessionID: target.SessionID,
	}
	if target.SessionID == "" {
		from.Checkpoint = target.Checkpoint
	}
	file := m.diffSearchFileEntry(from, match)
	m.diffSearch.openedOverTab = ""
	if m.diffSearch.ownerSW != nil {
		m.openDiffIn(m.diffSearch.ownerSW, from, file)
	} else {
		m.openDiffFrom(from, file, true)
	}
}

func (m *model) diffSearchFileEntry(from diffTab, match *protocol.GitDiffSearchMatch) *protocol.GitFile {
	for _, f := range m.siblings(from) {
		if f.GetPath() == match.GetPath() {
			return f
		}
	}
	return &protocol.GitFile{
		Path:   match.GetPath(),
		From:   match.GetFrom(),
		Status: cmp.Or(match.GetStatus(), protocol.GitModified),
	}
}

// View -----------------------------------------------------------------------

// diffSearchOverlay renders the workspace-level cross-file diff search bar and
// grouped results drawer for the main window.
func diffSearchOverlay(m *model) ggui.Widget {
	return diffSearchOverlayIn(m, nil)
}

// diffSearchOverlayIn renders the cross-file diff search overlay bound to its
// owning window (main when sw == nil, or Space window sw) and hides it over
// non-diff surfaces such as Settings, session Find, or another switched tab.
func diffSearchOverlayIn(m *model, sw *spaceWindowState) ggui.Widget {
	if m.diffSearch == nil {
		return widget.EmptyBox()
	}
	wantOwner := ""
	if sw != nil {
		wantOwner = sw.spaceID
	}
	visible := ggui.Derived(func(read ggui.Read) bool {
		ds := m.diffSearch
		if !read.Get(ds.Open) || read.Get(ds.Owner) != wantOwner {
			return false
		}
		if sw == nil {
			if read.Get(m.settings.Page) == "settings" || read.Get(m.overlays.FindOpen) {
				return false
			}
			sel := m.layout.activeTab()
			if sel != "" && !isDiffTab(sel) && sel != ds.openedOverTab {
				return false
			}
			return true
		}
		if sw.sidebarPage != nil && read.Get(sw.sidebarPage) != "" {
			return false
		}
		tab := m.spaceWindowActiveTab(sw)
		if tab != "" && !isDiffTab(tab) && tab != ds.openedOverTab {
			return false
		}
		return true
	})
	return ggui.If(visible, func() ggui.Widget {
		ds := m.diffSearch
		field := m.bindKeymapTextField(
			ui.TextField(ds.Query).Placeholder(T("Search across changed files…")).Name(T("Search diff")).
				OnChange(func(q string) { m.setDiffSearchQuery(q) }).
				OnSubmit(func(string) {
					if len(signal.Peek(ds.Result).Matches) > 0 {
						m.stepDiffSearch(1)
					} else {
						m.runDiffSearchNow(true)
					}
				}),
			nil,
			func(ev ggui.KeyEvent) bool {
				if ev.Kind != ggui.KeyPress {
					return false
				}
				switch {
				case ev.Key == ggui.KeyEscape:
					m.closeDiffSearch()
					return true
				case ev.Key == ggui.KeyEnter && ev.Mods.Shift:
					m.stepDiffSearch(-1)
					return true
				case ev.Key == ggui.KeyG && (ev.Mods.Meta || ev.Mods.Ctrl):
					if ev.Mods.Shift {
						m.stepDiffSearch(-1)
					} else {
						m.stepDiffSearch(1)
					}
					return true
				}
				return false
			},
		)

		focus := ds.focusField.Attach(widget.Box(field).Width(240))

		scopeChip := ggui.View(ds.Target, func(t diffSearchTarget) ggui.Widget {
			return widget.Box(widget.Text(t.scopeLabel()).Size(11).Color(skin.Muted).NoWrap()).
				Pad(2, 6).Radius(4).Fill(skin.Surface2)
		})

		summary := ggui.View(ds.Result, func(r diffSearchSnapshot) ggui.Widget {
			if r.Loading && len(r.Matches) == 0 {
				return ui.Spinner().Size(12)
			}
			if r.Err != "" {
				return widget.Text(T("Error")).Size(11.5).Color(skin.DotDown).NoWrap()
			}
			if signal.Peek(ds.Query) == "" {
				return widget.EmptyBox()
			}
			if len(r.Matches) == 0 {
				return muted(widget.Text(T("No matches")).Size(11.5).NoWrap())
			}
			countStr := fmt.Sprintf("%d/%d", r.ActiveIdx+1, len(r.Matches))
			if r.Truncated {
				countStr += "+"
			}
			if r.TotalFiles > 0 {
				countStr += fmt.Sprintf(" · %df", r.TotalFiles)
			}
			return muted(widget.Text(countStr).Size(11.5).NoWrap())
		})

		drawerToggle := ggui.View(ds.DrawerOpen, func(open bool) ggui.Widget {
			glyph := "panel-top-open"
			label := T("Show results")
			if open {
				glyph = "panel-top-close"
				label = T("Hide results")
			}
			return iconButton(glyph, label, func() { signal.Toggle(ds.DrawerOpen) })
		})

		bar := widget.Row(
			icon("search").Size(14).Color(skin.Muted),
			focus,
			scopeChip,
			summary,
			iconButton("chevron-up", T("Previous match (⇧⌘G)"), func() { m.stepDiffSearch(-1) }),
			iconButton("chevron-down", T("Next match (⌘G)"), func() { m.stepDiffSearch(1) }),
			drawerToggle,
			iconButton("x", T("Close diff search"), m.closeDiffSearch),
		).Gap(6).Align(widget.AlignCenter)

		drawer := ggui.Reactive(func() ggui.Widget {
			if !signal.Get(ds.DrawerOpen) {
				return widget.EmptyBox()
			}
			r := signal.Get(ds.Result)
			if r.Err != "" {
				return widget.Column(
					hline(),
					widget.Box(widget.Text(r.Err).Size(12).Color(skin.DotDown)).Pad(8, 12),
				).Stretch()
			}
			if len(r.Matches) == 0 {
				return widget.EmptyBox()
			}
			return diffSearchDrawer(m, r)
		})

		panel := widget.Box(widget.Column(
			widget.Box(bar).Pad(6, 8, 6, 10),
			drawer,
		).Stretch()).Fill(skin.Surface1).Border(1, skin.Border).Radius(10).MaxWidth(560)

		return widget.Align(widget.Padding(panel, 44, 16, 16, 16)).At(1, 0)
	})
}

type diffSearchFileGroup struct {
	Path    string
	Status  string
	Indices []int
}

func groupDiffSearchMatches(matches []*protocol.GitDiffSearchMatch) []diffSearchFileGroup {
	var groups []diffSearchFileGroup
	byPath := map[string]int{}
	for i, mt := range matches {
		p := mt.GetPath()
		gi, ok := byPath[p]
		if !ok {
			gi = len(groups)
			byPath[p] = gi
			groups = append(groups, diffSearchFileGroup{Path: p, Status: mt.GetStatus()})
		}
		groups[gi].Indices = append(groups[gi].Indices, i)
	}
	return groups
}

func diffSearchDrawer(m *model, r diffSearchSnapshot) ggui.Widget {
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: 11.5}
	groups := groupDiffSearchMatches(r.Matches)
	var rows []ggui.Widget
	for _, g := range groups {
		rows = append(rows, widget.Box(widget.Row(
			statusIcon(g.Status),
			widget.Expanded(widget.Text(g.Path).Size(12).Weight(ggui.WeightMedium).NoWrap().Ellipsis()),
			muted(widget.Text(fmt.Sprint(len(g.Indices))).Size(11).NoWrap()),
		).Gap(6).Align(widget.AlignCenter)).Pad(4, 10).Fill(skin.Surface2))

		for _, idx := range g.Indices {
			mt := r.Matches[idx]
			matchIdx := idx
			active := idx == r.ActiveIdx
			lineNo := mt.GetNewLine()
			if lineNo == 0 {
				lineNo = mt.GetOldLine()
			}
			opColor := skin.Muted
			switch mt.GetOp() {
			case "+":
				opColor = skin.DiffAdded
			case "-":
				opColor = skin.DiffRemoved
			}
			kids := []ggui.Widget{
				widget.Box(widget.Text(fmt.Sprint(lineNo)).Style(mono).Color(skin.ExtraMuted).NoWrap()).Width(34),
				widget.Text(mt.GetOp()).Style(mono).Color(opColor).NoWrap(),
				widget.Expanded(diffSearchSnippetWidget(mt.GetText(), r.Query, mono, active)),
			}
			if mt.GetDrawerOnly() {
				kids = append(kids, widget.Box(widget.Text(T("drawer only")).Size(10).Color(skin.Muted).NoWrap()).
					Pad(1, 5).Radius(4).Fill(skin.Surface3))
			}
			item := widget.Box(widget.Row(kids...).Gap(6).Align(widget.AlignCenter)).Pad(3, 10)
			if active {
				item = item.Fill(skin.AccentBright.Alpha(0.18))
			}
			rows = append(rows, widget.Pointer(item).OnDown(func(ggui.PointerEvent) {
				m.navigateDiffSearchMatch(matchIdx)
			}))
		}
	}
	if r.Truncated {
		rows = append(rows, widget.Box(muted(widget.Text(T("Results truncated; refine your search.")).Size(11))).Pad(6, 10))
	}
	list := widget.Column(rows...).Stretch()
	return widget.Column(
		hline(),
		widget.Box(skin.Scroll(list)).MaxHeight(320),
	).Stretch()
}

// diffSearchSnippetWidget renders a match snippet with local case-folded
// highlighting computed after untab() via gitref.FindFoldSpans.
func diffSearchSnippetWidget(raw, query string, mono ggui.TextStyle, active bool) ggui.Widget {
	text := untab(raw)
	spans := gitref.FindFoldSpans(text, query)
	if len(spans) == 0 {
		return widget.Text(text).Style(mono).NoWrap().Ellipsis()
	}
	hl := skin.AccentBright
	if active {
		hl = skin.DotWaiting
	}
	rich := make([]widget.TextSpan, 0, len(spans)*2+1)
	pos := 0
	for _, sp := range spans {
		if sp[0] > pos {
			rich = append(rich, widget.Span(text[pos:sp[0]]))
		}
		rich = append(rich, widget.Span(text[sp[0]:sp[1]]).Color(hl).Weight(ggui.WeightBold))
		pos = sp[1]
	}
	if pos < len(text) {
		rich = append(rich, widget.Span(text[pos:]))
	}
	return widget.RichText(rich...).Style(mono).NoWrap().Ellipsis()
}

var _ = slices.Contains[[]string, string]

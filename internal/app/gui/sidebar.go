package gui

import (
	"cmp"
	"fmt"
	"image/color"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// projectLabels names the project sections whose folders share a name by
// as much of their paths as tells them apart, "work/api" and "oss/api", or
// where the paths are the same, on hosts of their own, by their hosts. The
// rest go by their names, and are left out.
func projectLabels(groups []sessionGroup, nodes []*protocol.Node) map[string]string {
	byName := map[string][]sessionGroup{}
	for _, g := range groups {
		if g.Project != "" && g.Name == "" && !g.None {
			byName[projectName(g.Project)] = append(byName[projectName(g.Project)], g)
		}
	}
	out := map[string]string{}
	for name, same := range byName {
		if len(same) < 2 {
			continue
		}
		depth := 2
		for ; depth <= 4; depth++ {
			labels := map[string]bool{}
			for _, g := range same {
				labels[tail(g.Project, depth)] = true
			}
			if len(labels) == len(same) {
				break
			}
		}
		for _, g := range same {
			if depth <= 4 {
				out[g.Key] = tail(g.Project, depth)
			} else {
				out[g.Key] = name + " · " + nodeName(nodes, g.NodeID)
			}
		}
	}
	return out
}

// tail is the last n elements of path, slash-separated.
func tail(path string, n int) string {
	parts := strings.FieldsFunc(filepath.ToSlash(path), func(r rune) bool { return r == '/' })
	if len(parts) > n {
		parts = parts[len(parts)-n:]
	}
	return strings.Join(parts, "/")
}

// ownerMenu is what an owner's heading offers: ending the sessions in its
// folders, or taking the folders off the sidebar, their sessions ended
// too, as they would bring the folders back. Either names the sessions it
// ends and asks first. Folders with sessions listed in another space are
// not taken off, nor those a session is waiting to move into or out of: one
// not there yet is not theirs to end.
func ownerMenu(m *model, o ownerSection, name string) []ui.MenuEntry {
	var ids []string
	coming, apart := m.movers(o.Groups) // apart: sessions of the folders are listed elsewhere, or the other way round
	apart = apart || len(coming) > 0
	for _, g := range o.Groups {
		apart = apart || g.Elsewhere > 0
		for _, s := range g.Sessions {
			if !slices.Contains(coming, s.GetId()) {
				ids = append(ids, s.GetId())
			}
		}
	}
	remove := func() { m.removeOwner(ids, o.Groups) }
	var items []ui.MenuEntry
	if !apart {
		items = append(items, ui.MenuItem(T("Remove from sidebar"), func(ggui.UI) {
			if len(ids) == 0 {
				remove()
				return
			}
			body := T("Its folders leave the sidebar, and these sessions end, their output lost:")
			if names := projectNamesList(o.Groups); len(names) == 1 {
				body = Tf("Its folders leave the sidebar, %s is ungrouped, and these sessions end, their output lost:", names[0])
			} else if len(names) > 1 {
				body = Tf("Its folders leave the sidebar, %s are ungrouped, and these sessions end, their output lost:", strings.Join(names, ", "))
			}
			m.askConfirm(confirmation{
				Title:  Tf("Remove %s from the sidebar?", name),
				Body:   body + "\n" + sessionList(m, ids),
				Action: T("Remove"), Run: remove,
			})
		}))
	}
	if len(ids) > 0 {
		items = append(items, ui.MenuItem(T("End all sessions…"), func(ggui.UI) {
			m.askConfirm(confirmation{
				Title:  Tf("End %d sessions of %s?", len(ids), name),
				Body:   T("These sessions end, their output lost:") + "\n" + sessionList(m, ids),
				Action: T("End sessions"), Run: func() { m.killAll(ids, killAsked, nil) },
			})
		}))
	}
	return items
}

// removeOwner takes an owner's sections, groups, off the sidebar, the
// projects among them ungrouped, with a notice of it, ending the sessions ids
// in them.
func (m *model) removeOwner(ids []string, groups []sessionGroup) {
	var roots []fileRoot
	for _, g := range groups {
		roots = append(roots, g.Roots...)
	}
	restore := restoreAll(m.forgetProjects(roots), m.dropProjects(groups...))
	if restore == nil && len(ids) == 0 {
		return
	}
	ended, undone, gen := false, false, m.link.generation()
	// A poll before the sessions are gone keeps their folders again.
	m.killAll(ids, killAsked, func() {
		ended = true
		if !undone && m.link.generation() == gen { // else they are another daemon's by now
			m.forgetProjects(roots)
		}
	})
	putBack := func() bool {
		undone = true
		restored := restore != nil && restore()
		// Until the sessions have ended this keeps their folders from
		// leaving, though a poll may have kept them again already.
		return restored || !ended
	}
	// Noted after the sessions, so the folders are the first to come back.
	if projects := projectNames(groups); projects != "" {
		m.toastRemoved(Tf("Ungrouped %s", projects), putBack)
	} else {
		m.noteRemoved(putBack)
	}
}

// projectNamesList names the projects among groups.
func projectNamesList(groups []sessionGroup) []string {
	var names []string
	for _, g := range groups {
		if g.Def != nil {
			names = append(names, groupName(g))
		}
	}
	return names
}

// projectNames names the projects among groups; "" for none.
func projectNames(groups []sessionGroup) string {
	return strings.Join(projectNamesList(groups), ", ")
}

// sessionList names sessions a line each, by title and where they run,
// as many as a dialog has room for.
func sessionList(m *model, ids []string) string {
	const most = 12
	nodes, titles := m.sessions.peekNodes(), m.sessions.peekTitles()
	var lines []string
	for _, id := range ids[:min(len(ids), most)] {
		s, ok := m.session(id)
		if !ok {
			continue
		}
		lines = append(lines, "• "+sessionTitle(s, titles[id])+" — "+nodeName(nodes, s.GetNodeId())+" · "+m.sessionPlace(s))
	}
	if len(ids) > most {
		lines = append(lines, Tf("and %d more", len(ids)-most))
	}
	return strings.Join(lines, "\n")
}

// pinned reports whether the sidebar lists a session first.
func (m *model) pinned(id string) bool { return slices.Contains(signal.Peek(m.Spaces).Pinned, id) }

// togglePin pins a session to the top of the sidebar, or unpins it.
func (m *model) togglePin(id string) {
	signal.Update(m.Spaces, func(l spaceList) spaceList { l.Pinned = toggled(l.Pinned, id); return l })
	m.arrangeTabs()
}

// toggled is list with v taken out, or put at its end when it is not in
// it: a copy, so the list a setting held stays as it was.
func toggled[T comparable](list []T, v T) []T {
	if slices.Contains(list, v) {
		return slices.DeleteFunc(slices.Clone(list), func(o T) bool { return o == v })
	}
	return append(slices.Clone(list), v)
}

// sectionDrop moves a session dropped on a section's heading there.
func sectionDrop(m *model, w ggui.Widget, g sessionGroup) ggui.Widget {
	over := ggui.State(false)
	marked := ggui.View(over, func(o bool) ggui.Widget {
		if o {
			return widget.Box(w).Border(1, skin.AccentBright).Radius(7)
		}
		return widget.Box(w).Border(1, color.Transparent).Radius(7)
	})
	return widget.DropZone(marked, func(d widget.Dropped[tabDrag]) {
		signal.Set(over, false)
		m.endDrag()
		target := g
		if groups := m.sections(); len(groups) > 0 {
			if idx := slices.IndexFunc(groups, func(o sessionGroup) bool { return o.Key == g.Key }); idx >= 0 {
				target = groups[idx]
			}
		}
		m.moveSession(d.Value.ID, target)
	}).Accept(func(d tabDrag) bool { return d.ID != "" }).OnHover(signal.Setter(over))
}

// ownerName splits an owner as the daemon gives it, host/name, into the
// name and the host serving it; a local remote's owner has no host.
func ownerName(owner string) (name, host string) {
	if i := strings.LastIndex(owner, "/"); i >= 0 {
		return owner[i+1:], owner[:i]
	}
	return owner, ""
}

// ownerGlyph is an owner's heading's icon: GitHub's mark for an owner on
// GitHub, git's for one anywhere else.
func ownerGlyph(host string) string {
	if host == "github.com" {
		return "github"
	}
	return "lang-git"
}

type kindCount struct {
	kind  string
	count int
}

// countKinds tallies sessions and pending launches by normalized agent kind:
// shells first, then agents in order of first appearance.
func countKinds(sessions []*protocol.SessionInfo, launches []launchTarget) []kindCount {
	if len(sessions) == 0 && len(launches) == 0 {
		return nil
	}
	var out []kindCount
	add := func(k string) {
		if agentIcon(k) == agentIcon("shell") {
			k = "shell"
		}
		for i := range out {
			if out[i].kind == k {
				out[i].count++
				return
			}
		}
		out = append(out, kindCount{kind: k, count: 1})
	}
	for _, s := range sessions {
		add(s.GetAgent())
	}
	for _, l := range launches {
		add(l.Agent)
	}
	slices.SortStableFunc(out, func(a, b kindCount) int {
		return cmp.Compare(pick(a.kind == "shell", 0, 1), pick(b.kind == "shell", 0, 1))
	})
	return out
}

// renderKindBadges draws a compact badge row for each normalized agent kind.
func renderKindBadges(counts []kindCount) ggui.Widget {
	badges := make([]ggui.Widget, len(counts))
	for i, c := range counts {
		badges[i] = widget.Box(widget.Row(
			agentGlyph(c.kind, skin.Muted).Size(11),
			widget.Text(fmt.Sprint(c.count)).Size(11).Color(skin.Muted).NoWrap(),
		).Gap(2).Align(widget.AlignCenter)).Pad(1, 4).Radius(4).Fill(skin.Surface2)
	}
	return widget.Row(badges...).Gap(2).Align(widget.AlignCenter)
}

// kindBadges counts a folded group's sessions by kind, a badge for each
// with the kind's icon: shells first, then agents as they first appear. The
// new sessions launches count as what they are to start.
func kindBadges(sessions []*protocol.SessionInfo, launches []launchTarget) ggui.Widget {
	return renderKindBadges(countKinds(sessions, launches))
}

// subfolder is where dir is inside root, or "" for root itself.
func subfolder(dir, root string) string {
	if dir == root || !pathscope.Within(dir, root) {
		return ""
	}
	return strings.TrimLeft(dir[len(root):], `/\`)
}

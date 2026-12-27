package gui

import (
	"maps"
	"strconv"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// What the workspace's header says of the session it shows: a tile lit
// while its agent is at a turn, its title, what runs it, how many of the
// agents it spawned wait on the user, its branch, and what its work tree
// has changed.

// sessionLiveTile is a small tile lit in the accent while session id's
// agent is at a turn, plain otherwise.
func sessionLiveTile(m *model, id string) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		on := dockWorking(m, id)
		fill, ink := skin.Surface3, skin.Muted
		if on {
			fill, ink = skin.AccentBright, skin.Surface0
		}
		return widget.Box(widget.Center(icon("terminal").Size(13).Color(ink))).Size(22, 22).Radius(7).Fill(fill)
	})
}

// sessionRunsWith is what runs session s: its agent, and the model and
// effort its latest reply says, as "claude · opus-5 · high".
func sessionRunsWith(m *model, s *protocol.SessionInfo) ggui.Widget {
	state := m.chatState(s.GetId())
	return ggui.Reactive(func() ggui.Widget {
		u := signal.Get(state.result).Chat.GetUsage()
		var parts []string
		for _, p := range []string{targetLabel(s.GetAgent()), u.GetModel(), u.GetEffort()} {
			if p != "" {
				parts = append(parts, p)
			}
		}
		return muted(widget.Text(strings.Join(parts, " · ")).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap().Ellipsis())
	})
}

// teamAsks is how many of the agents session id spawned wait on the
// user, as a mark that opens the first; nothing for none.
func teamAsks(m *model, id string) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		var asking []string
		for _, s := range teamOf(m.sessions.list(), id) {
			if waitsOnUser(s) {
				asking = append(asking, s.GetId())
			}
		}
		if len(asking) == 0 {
			return widget.EmptyBox()
		}
		label := Tf("Needs you %d", len(asking))
		face := widget.Row(
			pulseDot(6, skin.DotWaiting),
			widget.Text(label).Size(12).Color(skin.DotWaiting).NoWrap(),
		).Gap(7).Align(widget.AlignCenter)
		first := asking[0]
		return ui.ButtonWith(widget.Box(face).Pad(3, 10).Radius(7).Border(1, skin.DotWaiting.Alpha(.45)), func(ggui.UI) { m.openThread(id, first) }).
			Ghost().Pad(0).Radius(7).Name(label)
	})
}

// sessionBranch is the branch session s works on, with its glyph; nothing
// outside a repository.
func sessionBranch(s *protocol.SessionInfo) ggui.Widget {
	if s.GetBranch() == "" {
		return widget.EmptyBox()
	}
	return widget.Row(icon("git-branch").Size(13).Color(skin.Muted),
		muted(widget.Text(s.GetBranch()).Size(11.5).Font(ggui.DefaultMonoFont()).NoWrap().Ellipsis())).Gap(6).Align(widget.AlignCenter)
}

// treeLines are the lines work trees have added and removed, by session,
// as last read for the repository's stamp the session gave.
type treeLines struct {
	counts *ggui.StateValue[map[string]treeCount]
}

// treeCount is a work tree's lines added and removed, as read at stamp.
type treeCount struct {
	stamp          string
	added, removed int64
}

// workTreeLines are the lines session s's work tree has added and
// removed, read again only when the stamp of its repository changes.
func (m *model) workTreeLines(s *protocol.SessionInfo) (added, removed int64) {
	if m.treeLines == nil {
		m.treeLines = &treeLines{counts: ggui.State(map[string]treeCount{})}
	}
	id, stamp := s.GetId(), s.GetNodeId()+"\x00"+s.GetProject()+"\x00"+s.GetGitStamp()
	c, ok := signal.Get(m.treeLines.counts)[id]
	if !ok || c.stamp != stamp {
		// Asked once a stamp: what it reads lands under the same.
		signal.Untrack(func() struct{} {
			signal.Update(m.treeLines.counts, func(cur map[string]treeCount) map[string]treeCount {
				next := maps.Clone(cur)
				next[id] = treeCount{stamp: stamp, added: c.added, removed: c.removed}
				return next
			})
			return struct{}{}
		})
		m.readUncommitted(s.GetNodeId(), s.GetProject(), func(ch *protocol.GitChanges, err error) {
			if err != nil {
				return
			}
			read := treeCount{stamp: stamp}
			for _, f := range ch.GetFiles() {
				read.added += f.GetAdded()
				read.removed += f.GetRemoved()
			}
			signal.Update(m.treeLines.counts, func(cur map[string]treeCount) map[string]treeCount {
				if cur[id].stamp != stamp {
					return cur // a later stamp asked again
				}
				next := maps.Clone(cur)
				next[id] = read
				return next
			})
		})
	}
	return c.added, c.removed
}

// workTreeChanges are the lines session s's work tree has added and
// removed; nothing for a clean tree, or none.
func workTreeChanges(m *model, s *protocol.SessionInfo) ggui.Widget {
	if s.GetRepo() == "" && s.GetBranch() == "" {
		return widget.EmptyBox()
	}
	added, removed := m.workTreeLines(s)
	if added+removed == 0 {
		return widget.EmptyBox()
	}
	return widget.Row(
		widget.Text("+"+strconv.FormatInt(added, 10)).Size(11.5).Font(ggui.DefaultMonoFont()).Color(skin.DiffAdded).NoWrap(),
		widget.Text("−"+strconv.FormatInt(removed, 10)).Size(11.5).Font(ggui.DefaultMonoFont()).Color(skin.DiffRemoved).NoWrap(),
	).Gap(6).Align(widget.AlignCenter)
}

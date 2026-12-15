package gui

import (
	"image/color"
	"path/filepath"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Files follows uncommitted changes only, regardless of the comparison
// selected in Source Control. Reuse the diff tabs' reads and tree watches.
func (m *model) fileGitGroups() []diffGroup {
	if !m.blockShown(filesTab) {
		return nil
	}
	for _, plugin := range signal.Get(m.plugins.List) {
		if plugin.GetId() != sourceControlPlugin {
			continue
		}
		if plugin.GetState() != protocol.PluginReady && plugin.GetState() != protocol.PluginRunning {
			return nil
		}
		var groups []diffGroup
		for _, r := range signal.Get(m.Roots).Roots {
			groups = append(groups, diffGroup{Root: r.fileRoot, Repo: r.Path})
		}
		return groups
	}
	return nil
}

// Index ancestors even for collapsed directories and files no longer on disk.
// A mix of changes marks a directory modified. Conflicts take precedence.
func (m *model) fileGitMarks(groups []diffGroup, changes map[diffGroup]*protocol.GitChanges) map[string]string {
	marks := map[string]string{}
	for _, g := range groups {
		ch := changes[g]
		if ch.GetNotRepo() || ch.GetRoot() == "" {
			continue
		}
		root := g.Root
		// Git reports the physical worktree root, while Files keeps the
		// selected spelling (for example /var vs /private/var on macOS).
		base := root.Path
		if !pathscope.Within(base, ch.GetRoot()) && m.onThisMachine(root.Node) {
			if real, err := filepath.EvalSymlinks(base); err == nil {
				base = real
			}
		}
		sep := pathSep(base)
		prefix := strings.TrimSuffix(base, sep) + sep
		mark := func(rel, status string, parentsOnly bool) {
			path := resolvePath(ch.GetRoot(), rel)
			suffix, ok := strings.CutPrefix(path, prefix)
			if !ok {
				return
			}
			parent := func(s string) string { return s[:max(0, strings.LastIndex(s, sep))] }
			if parentsOnly {
				suffix = parent(suffix)
			}
			for ; ; suffix = parent(suffix) {
				path := root.Path
				if suffix != "" {
					path = joinPath(root.Path, suffix)
				}
				key := dirKey(root.Node, path)
				prev := marks[key]
				if prev == protocol.GitConflicted || prev == status {
					break
				}
				if prev != "" && status != protocol.GitConflicted {
					status = protocol.GitModified
				}
				marks[key] = status
				if suffix == "" {
					break
				}
			}
		}
		for _, f := range ch.GetFiles() {
			mark(f.GetPath(), f.GetStatus(), false)
			if f.GetFrom() != "" {
				mark(f.GetFrom(), protocol.GitRenamed, true)
			}
		}
	}
	return marks
}

func fileGitStyle(status string) (string, color.Color) {
	switch status {
	case protocol.GitAdded:
		return "A", skin.DiffAdded
	case protocol.GitModified:
		return "M", skin.DiffModified
	case protocol.GitRenamed:
		return "R", skin.DiffModified
	case protocol.GitDeleted:
		return "D", skin.DiffRemoved
	case protocol.GitConflicted:
		return "!", skin.DotDown
	}
	return "", nil
}

func fileTreeLabel(m *model, it fileItem, status string) ggui.Widget {
	badge, tint := fileGitStyle(status)
	if it.Ignored {
		badge, tint = "", skin.ExtraMuted
	}
	label := widget.Text(it.Name).Size(12.5).NoWrap().Ellipsis()
	if tint != nil {
		label = label.Color(tint)
	}
	leadIcon := func(open bool) ggui.Widget {
		w := fileTypeIcon(it.Name, it.Dir, open).Size(14)
		if tint != nil {
			w = w.Color(tint)
		}
		return w
	}
	lead := leadIcon(false)
	if it.Dir {
		lead = ggui.View(ggui.Map(m.files.Open, func(o map[string]bool) bool { return o[it.Key] }), leadIcon)
	}
	parts := []ggui.Widget{lead, widget.Expanded(label)}
	if badge != "" {
		var tail ggui.Widget = widget.Text(badge).Size(11).Weight(ggui.WeightSemibold).Color(tint)
		if it.Dir && status != protocol.GitConflicted {
			tail = sizedDot(6, tint)
		}
		parts = append(parts, widget.Padding(tail, 0, 5, 0, 0))
	}
	return widget.Row(parts...).Gap(7)
}

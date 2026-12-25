package gui

import (
	"cmp"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
	"mvdan.cc/sh/v3/syntax"
)

const (
	activityVerbose  = "verbose"
	activityCompact  = "compact"
	activityBalanced = "balanced"
	activityQuiet    = "quiet"
	activityGhost    = "ghost"
)

var activityLevels = []string{activityVerbose, activityCompact, activityBalanced, activityQuiet, activityGhost}

func activityLabel(level string) string {
	switch level {
	case activityVerbose:
		return T("Verbose · individual calls")
	case activityCompact:
		return T("Compact · same tool")
	case activityQuiet:
		return T("Quiet · per request")
	case activityGhost:
		return T("Ghost · issues only")
	default:
		return T("Balanced · per step")
	}
}

func activityMenu(m *model, s *chatState) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		override := signal.Get(s.activity)
		standard := signal.Get(m.Prefs).ToolActivity
		items := []ui.MenuEntry{ui.MenuItem(T("Use appearance setting"), func(turn ggui.UI) { turn.Set(s.activity, "") }).Checked(override == ""), ui.MenuSeparator()}
		for _, level := range activityLevels {
			items = append(items, ui.MenuItem(activityLabel(level), func(turn ggui.UI) { turn.Set(s.activity, level) }).Checked(level == override))
		}
		label := T("Tool activity")
		face := icon("list").Size(14).Color(pick(override != "", skin.Fg, skin.Muted))
		menu := iconMenu(ui.MenuWith(face, items...).Name(label).Width(260), 5)
		return raisedChip(ui.Tooltip(menu, label+" · "+activityLabel(cmp.Or(override, standard)))).Radius(viewChipHeight / 2).Pad(viewChipPad)
	})
}

func activityFeed(m *model, s *chatState, raw ggui.Readable[[]chatTurnItem]) ggui.Readable[[]chatTurnItem] {
	level := ggui.Map(m.Prefs, func(p prefs) string { return p.ToolActivity })
	images := toolImagesShown(m)
	return ggui.Derived(func(read ggui.Read) []chatTurnItem {
		return presentActivity(read.Get(raw), cmp.Or(read.Get(s.activity), read.Get(level), activityBalanced), read.Get(images))
	})
}

// Project only after pagination, handoff indexing and live updates. The
// source slices are shared by the reader, the turn rail and the composer.
// With images, a call that gave some back stays in view.
func presentActivity(raw []chatTurnItem, level string, images bool) []chatTurnItem {
	if level == activityVerbose {
		return raw
	}
	out := make([]chatTurnItem, 0, len(raw))
	var footer chatTurnItem
	flush := func() {
		if len(footer.Messages) > 0 {
			out = append(out, footer)
			footer = chatTurnItem{}
		}
	}
	for _, t := range raw {
		if len(t.Messages) == 0 {
			out = append(out, t)
			continue
		}
		role := t.Messages[0].GetRole()
		if role != "tool" || t.Excerpt != "" {
			if role != "assistant" {
				flush()
			}
			out = append(out, t)
			continue
		}
		t.Activity = level
		// A prompt or a user-invoked command must stay at its original position.
		// Split a run around these rather than burying them in the summary.
		start := 0
		for i := 0; i <= len(t.Messages); i++ {
			if i < len(t.Messages) && !activityStandalone(t.Messages[i], images) {
				continue
			}
			if start < i {
				part := activitySlice(t, start, i)
				switch level {
				case activityQuiet:
					if len(footer.Messages) == 0 {
						footer = chatTurnItem{Key: "quiet:" + part.Key, Activity: level, UserTurnIndex: -1}
					}
					footer.Messages = append(footer.Messages, part.Messages...)
					footer.Agents = append(footer.Agents, part.Agents...)
				case activityGhost:
					keep := chatTurnItem{Key: part.Key, Activity: level, UserTurnIndex: -1}
					for j, msg := range part.Messages {
						if msg.GetError() || activityWarning(msg) {
							keep.Messages = append(keep.Messages, msg)
							keep.Agents = append(keep.Agents, part.Agents[j])
						}
					}
					if len(keep.Messages) > 0 {
						out = append(out, keep)
					}
				default:
					out = append(out, part)
				}
			}
			if i < len(t.Messages) {
				flush()
				single := activitySlice(t, i, i+1)
				single.Activity = activityVerbose
				out = append(out, single)
			}
			start = i + 1
		}
	}
	flush()
	return out
}

func activitySlice(t chatTurnItem, lo, hi int) chatTurnItem {
	if lo != 0 {
		t.Key = "part:" + t.Key + ":" + strconv.Itoa(lo)
	}
	t.Messages = t.Messages[lo:hi]
	t.Agents = t.Agents[lo:hi]
	return t
}

func activityStandalone(msg *protocol.ChatMessage, images bool) bool {
	switch msg.GetKind() {
	case protocol.ToolQuestion, protocol.ToolExitPlan, protocol.ToolSecret, protocol.ToolCommand, protocol.ToolSummary:
		return true
	}
	return len(msg.GetQuestions()) > 0 || images && len(msg.GetImages()) > 0
}

// toolImagesShown is whether calls show the images they gave back unopened.
func toolImagesShown(m *model) ggui.Readable[bool] {
	return ggui.Map(m.Prefs, func(p prefs) bool { return p.ToolImages })
}

// Only an unambiguous standalone grep/rg with no output gets the
// no-match interpretation. In a pipeline the exit may belong to another program.
func activityWarning(msg *protocol.ChatMessage) bool {
	if msg.GetExitCode() == 0 || msg.GetError() {
		return false
	}
	if msg.GetExitCode() != 1 || msg.GetKind() != protocol.ToolShell || strings.TrimSpace(msg.GetResult()) != "" {
		return true
	}
	c := activityCommand(agent.Str(toolArgs(msg), "command"))
	if c == nil || len(c.Args) < 2 {
		return true
	}
	name := c.Args[0].Lit()
	return name != "rg" && name != "grep"
}

func activityCommand(cmd string) *syntax.CallExpr {
	if len(cmd) > 2048 {
		return nil
	}
	f, err := syntax.NewParser().Parse(strings.NewReader(cmd), "")
	if err != nil || len(f.Stmts) != 1 {
		return nil
	}
	st := f.Stmts[0]
	c, ok := st.Cmd.(*syntax.CallExpr)
	if !ok || len(c.Args) == 0 || len(c.Assigns) > 0 || st.Negated || st.Background || len(st.Redirs) > 0 {
		return nil
	}
	return c
}

func activityLog(m *model, id string, s *chatState, t chatTurnItem) ggui.Widget {
	switch t.Activity {
	case activityCompact:
		rows := workRows(t.Messages, t.Agents)
		views := make([]ggui.Widget, 0, len(rows))
		for i, row := range rows {
			views = append(views, activityFold(m, id, s, row, "compact:"+t.Key+":"+strconv.Itoa(i), activityCompact, workLinks{before: i > 0, after: i+1 < len(rows)}))
		}
		return workColumn(views)
	case activityBalanced, activityQuiet, activityGhost:
		return activityFold(m, id, s, workRow{t.Messages, t.Agents}, t.Activity+":"+t.Key, t.Activity, workLinks{})
	}
	return workLog(m, id, s, t)
}

func activityFold(m *model, id string, s *chatState, r workRow, key, level string, links workLinks) ggui.Widget {
	open := s.toolOpen(key, false)
	title, detail := activitySummary(r.msgs, level)
	label := strings.TrimSpace(title + "  " + detail)
	head := ggui.View(open, func(expanded bool) ggui.Widget {
		header := workHead(open, workTile(m, id, r, workTileSize), title, workMid(detail, skin.Muted), nil, label)
		return surface.Widget(&workSpine{child: header, before: links.before, after: links.after || expanded})
	})
	body := reveal(open, func() ggui.Widget {
		if msg := r.msgs[0]; len(r.msgs) == 1 && msg.GetKind() == protocol.ToolShell && !msg.GetOutput() {
			if cmd, cwd, ok := formatShellToolInput(toolArgs(msg)); ok {
				card := workCard(shellCard(m, id, msg, cmd, cwd))
				return surface.Widget(&workSpine{child: card, before: true, after: links.after})
			}
		}
		if level == activityCompact {
			return workRowView(m, id, s, r, workLinks{before: true, after: links.after, continuation: true})
		}
		rows := workRows(r.msgs, r.agents)
		views := make([]ggui.Widget, len(rows))
		for i, row := range rows {
			views[i] = workRowView(m, id, s, row, workLinks{before: true, after: i+1 < len(rows), continuation: len(rows) == 1})
		}
		return workColumn(views)
	})
	return widget.Column(head, body).Stretch()
}

func activitySummary(msgs []*protocol.ChatMessage, level string) (string, string) {
	var counts [workKinds]int
	var order []workKind
	failed, warnings := 0, 0
	for _, msg := range msgs {
		k := workKindOf(msg)
		if counts[k] == 0 {
			order = append(order, k)
		}
		counts[k]++
		if msg.GetError() {
			failed++
		} else if activityWarning(msg) {
			warnings++
		}
	}
	title := Tf("%d tool calls", len(msgs))
	var details []string
	last := msgs[len(msgs)-1]
	if level == activityCompact || len(msgs) == 1 {
		title = activityKind(workKindOf(last))
		if len(msgs) > 1 {
			title += " ×" + strconv.Itoa(len(msgs))
		}
		if detail := activityDetail(last); detail != "" && detail != title {
			details = append(details, detail)
		}
	} else if level == activityQuiet {
		if n := activityEditPaths(msgs); n > 0 {
			details = append(details, Tf("Files edited ×%d", n))
		} else if n := counts[workEdit]; n > 0 {
			details = append(details, T("Edit")+" ×"+strconv.Itoa(n))
		}
	} else {
		for _, k := range order {
			details = append(details, activityKind(k)+" "+strconv.Itoa(counts[k]))
		}
	}
	if failed > 0 {
		details = slices.Insert(details, 0, title)
		title = Tf("Failed ×%d", failed)
	}
	if warnings > 0 {
		if failed > 0 {
			details = slices.Insert(details, 0, Tf("Check ×%d", warnings))
		} else {
			details = slices.Insert(details, 0, title)
			title = Tf("Check ×%d", warnings)
		}
	}
	return title, strings.Join(details, " · ")
}

// Count paths only if every edit identifies its target and completed
// successfully. In particular, a patch can address more than one file.
func activityEditPaths(msgs []*protocol.ChatMessage) int {
	paths := map[string]bool{}
	for _, msg := range msgs {
		if workKindOf(msg) != workEdit {
			continue
		}
		if msg.GetPending() || msg.GetError() || msg.GetExitCode() != 0 || msg.GetKind() == protocol.ToolPatch {
			return 0
		}
		p := agent.Str(toolArgs(msg), "path")
		if p == "" {
			return 0
		}
		paths[path.Clean(strings.ReplaceAll(p, "\\", "/"))] = true
	}
	return len(paths)
}

func activityKind(k workKind) string {
	switch k {
	case workRead:
		return T("Read")
	case workSearch:
		return T("Search")
	case workEdit:
		return T("Edit")
	case workRun:
		return T("Command")
	case workDelegate:
		return T("Agents")
	case workWeb:
		return T("Web")
	case workPlan:
		return T("Plan")
	case workMessage:
		return T("Messages")
	default:
		return T("Tool")
	}
}

// Avoid rendering raw shell arguments, message contents and long paths
// until the reader deliberately opens the log.
func activityDetail(msg *protocol.ChatMessage) string {
	if msg.GetOutput() {
		return T("Output")
	}
	switch msg.GetKind() {
	case protocol.ToolShell:
		in := toolArgs(msg)
		if d := agent.Str(in, "description"); d != "" {
			return agent.OneLine(d, 100)
		}
		if c := activityCommand(agent.Str(in, "command")); c != nil {
			switch name := path.Base(c.Args[0].Lit()); name {
			case "rg", "grep", "cat", "nl", "ls", "pwd", "git", "go", "sed", "make", "npm", "cargo", "python3", "gh":
				if name == "go" && len(c.Args) > 1 && c.Args[1].Lit() == "test" {
					return "go test"
				}
				return name
			}
		}
	case protocol.ToolRead, protocol.ToolEdit, protocol.ToolWrite, protocol.ToolMultiEdit:
		if p := agent.Str(toolArgs(msg), "path"); p != "" {
			return path.Base(strings.ReplaceAll(p, "\\", "/"))
		}
	}
	return msg.GetTool()
}

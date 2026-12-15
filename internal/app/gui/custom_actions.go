package gui

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"image/color"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/hangul"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	customActionRunTimeout = 10 * time.Minute
	maxQueuedGUIPrompts    = 32
)

type customActionsState struct {
	List         *ggui.StateValue[[]*protocol.CustomActionInfo]
	LoadError    *ggui.StateValue[string]
	ActivePrompt *ggui.StateValue[*protocol.ActionPrompt]
	PromptHidden *ggui.StateValue[bool]
	PromptQuery  *ggui.StateValue[string]
	PromptSel    *ggui.StateValue[int]
	PromptOffset *ggui.StateValue[float64]

	// UI goroutine only:
	queue        []*protocol.ActionPrompt
	answered     map[string]bool
	answeredKeys []string
	localRuns    map[string]bool
	localRunKeys []string
	// Test/observer hook invoked when RunCustomAction finishes (nil in production).
	onActionResult func(*protocol.CustomActionResult, error)
}

func newCustomActionsState() *customActionsState {
	return &customActionsState{
		List: ggui.State([]*protocol.CustomActionInfo(nil)).WithEqual(func(a, b []*protocol.CustomActionInfo) bool {
			if len(a) != len(b) {
				return false
			}
			for i := range a {
				if !proto.Equal(a[i], b[i]) {
					return false
				}
			}
			return true
		}),
		LoadError:    ggui.State(""),
		ActivePrompt: ggui.State[*protocol.ActionPrompt](nil).WithEqual(func(a, b *protocol.ActionPrompt) bool { return proto.Equal(a, b) }),
		PromptHidden: ggui.State(false),
		PromptQuery:  ggui.State(""),
		PromptSel:    ggui.State(0),
		PromptOffset: ggui.State(0.0),
		answered:     map[string]bool{},
		localRuns:    map[string]bool{},
	}
}

func randomGUIRunID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "gui-run-" + hex.EncodeToString(b[:])
}

func (m *model) rememberLocalActionRun(runID string) {
	if runID == "" || m.customActions.localRuns[runID] {
		return
	}
	m.customActions.localRuns[runID] = true
	m.customActions.localRunKeys = append(m.customActions.localRunKeys, runID)
	if len(m.customActions.localRunKeys) > 256 {
		evict := m.customActions.localRunKeys[0]
		m.customActions.localRunKeys = m.customActions.localRunKeys[1:]
		delete(m.customActions.localRuns, evict)
	}
}

func (m *model) setCustomActions(ca *protocol.CustomActions) {
	if ca == nil {
		signal.Set(m.customActions.List, nil)
		signal.Set(m.customActions.LoadError, "")
		m.syncShortcuts()
		return
	}
	signal.Set(m.customActions.List, ca.GetActions())
	signal.Set(m.customActions.LoadError, ca.GetLoadError())
	m.syncShortcuts()
}

func (m *model) revealActiveActionPrompt() {
	if signal.Peek(m.customActions.ActivePrompt) == nil {
		return
	}
	signal.Set(m.customActions.PromptHidden, false)
	signal.Set(m.pickers.PaletteOpen, true)
}

func (m *model) dismissActionPromptLocally() {
	if signal.Peek(m.customActions.ActivePrompt) == nil {
		return
	}
	signal.Set(m.customActions.PromptHidden, true)
	signal.Set(m.pickers.PaletteOpen, false)
}

func (m *model) actionPromptOriginLabel(ap *protocol.ActionPrompt) (label string, remote bool) {
	if ap == nil {
		return "", false
	}
	nodes := m.sessions.peekNodes()
	selfID := selfNode(nodes)
	nid := strings.TrimSpace(ap.GetNodeId())
	remote = nid != "" && selfID != "" && nid != selfID
	var parts []string
	if nid != "" {
		if name := cmp.Or(strings.TrimSpace(nodeName(nodes, nid)), short(nid)); name != "" {
			parts = append(parts, name)
		}
	}
	if aid := strings.TrimSpace(ap.GetActionId()); aid != "" {
		parts = append(parts, aid)
	}
	return strings.Join(parts, " · "), remote
}

func (m *model) customActionCommands() []command {
	var out []command
	if pending := signal.Peek(m.customActions.ActivePrompt); pending != nil {
		origin, _ := m.actionPromptOriginLabel(pending)
		detail := cmp.Or(strings.TrimSpace(pending.GetTitle()), strings.TrimSpace(pending.GetPrompt()), origin)
		if origin != "" && detail != origin {
			detail = origin + " — " + detail
		}
		out = append(out, command{
			ID:       "Answer pending prompt…",
			Category: "Action",
			Detail:   detail,
			Keys:     []string{"prompt", "input", "pick", "answer", "pending", pending.GetActionId(), pending.GetNodeId()},
			Run:      m.revealActiveActionPrompt,
		})
	}

	list := signal.Peek(m.customActions.List)
	for _, info := range list {
		id := info.GetId()
		if id == "" {
			continue
		}
		title := cmp.Or(strings.TrimSpace(info.GetTitle()), id)
		desc := strings.TrimSpace(info.GetDescription())
		keys := []string{"action", "custom", id, title}
		if desc != "" {
			keys = append(keys, desc)
		}
		actionID := id
		out = append(out, command{
			ID:       title,
			Category: "Action",
			Detail:   desc,
			Keys:     keys,
			Shortcut: m.customActionShortcut(actionID),
			Run:      func() { m.runCustomAction(actionID) },
		})
	}
	return out
}

func (m *model) runCustomAction(actionID string) {
	actionID = strings.TrimSpace(actionID)
	if actionID == "" || m.post == nil {
		return
	}
	selected := m.layout.peekActiveTab()
	selfID := selfNode(m.sessions.peekNodes())
	var nodeID, sessionID, project string
	if isSessionTab(selected) {
		if s, ok := m.session(selected); ok {
			project = s.GetProject()
			if s.GetCaps()&protocol.CapDirectSSH == 0 {
				sessionID = selected
				if nid := strings.TrimSpace(s.GetNodeId()); nid != "" && (selfID == "" || nid != selfID) {
					nodeID = nid
				}
			}
		} else {
			sessionID = selected
		}
	}
	if project == "" && m.Roots != nil {
		if pr := signal.Peek(m.Roots); pr.Own >= 0 && pr.Own < len(pr.Roots) {
			project = pr.Roots[pr.Own].Path
		}
	}
	runID := randomGUIRunID()
	m.rememberLocalActionRun(runID)
	req := &protocol.RunCustomAction{
		NodeId:    nodeID,
		ActionId:  actionID,
		SessionId: sessionID,
		Project:   project,
		RunId:     runID,
	}
	fetch(m, customActionRunTimeout, func(ctx context.Context, c *client.Client) (*protocol.CustomActionResult, error) {
		return c.RunCustomAction(ctx, req)
	}, func(res *protocol.CustomActionResult, err error) {
		delete(m.customActions.localRuns, runID)
		if m.customActions.onActionResult != nil {
			m.customActions.onActionResult(res, err)
		}
		if err != nil {
			m.connErr(errors.New(errorText(err)))
		}
	})
}

// watchActionPrompts subscribes to live WatchActionPrompts events from makod
// while connected, surfacing incoming input/pick prompts in the Command Palette
// and auto-dismissing them when answered on another device. As an auxiliary
// stream, transient errors back off locally without tearing down the daemon link.
func (m *model) watchActionPrompts(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		wait := backoff
		if m.link.isLinked() {
			gen := m.link.generation()
			if c, err := m.link.client(ctx); err == nil {
				received := false
				err = c.WatchActionPrompts(ctx, nil, func(ev *protocol.ActionPromptEvent) {
					received = true
					cloned := proto.CloneOf(ev)
					m.post(func() {
						if m.link.generation() != gen {
							return
						}
						m.handleActionPromptEvent(cloned)
					})
				})
				if ctx.Err() != nil {
					return
				}
				m.post(func() {
					if m.link.generation() == gen {
						m.clearAllActionPrompts()
					}
				})
				switch {
				case protocol.HasCode(err, protocol.CodeUnsupported):
					wait = time.Minute
					backoff = time.Second
				case received:
					backoff = time.Second
					wait = backoff
				default:
					wait = backoff
					backoff = min(backoff*2, 5*time.Second)
				}
			}
		} else {
			backoff = time.Second
			wait = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (m *model) markPromptAnswered(promptID string) {
	if promptID == "" || m.customActions.answered[promptID] {
		return
	}
	m.customActions.answered[promptID] = true
	m.customActions.answeredKeys = append(m.customActions.answeredKeys, promptID)
	if len(m.customActions.answeredKeys) > 256 {
		evict := m.customActions.answeredKeys[0]
		m.customActions.answeredKeys = m.customActions.answeredKeys[1:]
		delete(m.customActions.answered, evict)
	}
}

func (m *model) clearAllActionPrompts() {
	m.customActions.queue = nil
	if signal.Peek(m.customActions.ActivePrompt) != nil {
		wasVisible := !signal.Peek(m.customActions.PromptHidden)
		signal.Set(m.customActions.ActivePrompt, nil)
		signal.Set(m.customActions.PromptHidden, false)
		if wasVisible {
			signal.Set(m.pickers.PaletteOpen, false)
		}
	}
}

// shouldAutoOpenActionPrompt reports whether p should immediately open the
// Command Palette dialog rather than queuing quietly behind ⌘K. Prompts from
// runs initiated by this window or interactive local-node actions auto-open;
// unsolicited remote-peer prompts and background mako.on / mako.every prompts
// stay queued behind ⌘K so they never steal keyboard focus while typing.
func (m *model) shouldAutoOpenActionPrompt(p *protocol.ActionPrompt) bool {
	if p == nil {
		return false
	}
	runID := strings.TrimSpace(p.GetRunId())
	if runID != "" && m.customActions.localRuns[runID] {
		return true
	}
	if strings.HasPrefix(runID, "tm-") || strings.HasPrefix(runID, "ev-") {
		return false
	}
	selfID := selfNode(m.sessions.peekNodes())
	nid := strings.TrimSpace(p.GetNodeId())
	if nid != "" && selfID != "" && nid != selfID {
		return false
	}
	return true
}

func (m *model) handleActionPromptEvent(ev *protocol.ActionPromptEvent) {
	if ev == nil {
		return
	}
	pid := strings.TrimSpace(ev.GetPromptId())
	if pid == "" && ev.GetPrompt() != nil {
		pid = strings.TrimSpace(ev.GetPrompt().GetPromptId())
	}
	if pid == "" {
		return
	}

	if ev.GetClosed() {
		m.markPromptAnswered(pid)
		m.customActions.queue = slices.DeleteFunc(m.customActions.queue, func(q *protocol.ActionPrompt) bool {
			return q.GetPromptId() == pid
		})
		if cur := signal.Peek(m.customActions.ActivePrompt); cur != nil && cur.GetPromptId() == pid {
			m.advanceActionPromptQueue()
		}
		return
	}

	if !ev.GetOpened() || ev.GetPrompt() == nil {
		return
	}
	if m.customActions.answered[pid] {
		return
	}
	if cur := signal.Peek(m.customActions.ActivePrompt); cur != nil && cur.GetPromptId() == pid {
		return
	}
	for _, q := range m.customActions.queue {
		if q.GetPromptId() == pid {
			return
		}
	}

	incoming := proto.CloneOf(ev.GetPrompt())
	if incoming.PromptId == "" {
		incoming.PromptId = pid
	}
	if incoming.NodeId == "" {
		incoming.NodeId = ev.GetNodeId()
	}

	if signal.Peek(m.customActions.ActivePrompt) == nil {
		m.activateActionPrompt(incoming)
	} else if len(m.customActions.queue) < maxQueuedGUIPrompts {
		m.customActions.queue = append(m.customActions.queue, incoming)
	}
}

func (m *model) activateActionPrompt(p *protocol.ActionPrompt) {
	if p == nil {
		wasVisible := !signal.Peek(m.customActions.PromptHidden)
		signal.Set(m.customActions.ActivePrompt, nil)
		signal.Set(m.customActions.PromptHidden, false)
		if wasVisible {
			signal.Set(m.pickers.PaletteOpen, false)
		}
		return
	}
	if p.GetKind() == protocol.ActionPromptKindInput {
		signal.Set(m.customActions.PromptQuery, p.GetDefaultValue())
	} else {
		signal.Set(m.customActions.PromptQuery, "")
	}
	signal.Set(m.customActions.PromptSel, 0)
	signal.Set(m.customActions.PromptOffset, 0)
	autoOpen := m.shouldAutoOpenActionPrompt(p)
	signal.Set(m.customActions.PromptHidden, !autoOpen)
	signal.Set(m.customActions.ActivePrompt, p)
	if autoOpen {
		signal.Set(m.pickers.PaletteOpen, true)
	}
}

func (m *model) advanceActionPromptQueue() {
	if len(m.customActions.queue) > 0 {
		next := m.customActions.queue[0]
		m.customActions.queue = m.customActions.queue[1:]
		m.activateActionPrompt(next)
		return
	}
	wasVisible := !signal.Peek(m.customActions.PromptHidden)
	signal.Set(m.customActions.ActivePrompt, nil)
	signal.Set(m.customActions.PromptHidden, false)
	if wasVisible {
		signal.Set(m.pickers.PaletteOpen, false)
	}
}

func (m *model) submitActionPrompt(p *protocol.ActionPrompt, value string) {
	m.sendActionPromptReply(p, value, false)
}

func (m *model) cancelActionPrompt(p *protocol.ActionPrompt) {
	m.sendActionPromptReply(p, "", true)
}

func (m *model) sendActionPromptReply(p *protocol.ActionPrompt, value string, cancelled bool) {
	if p == nil {
		return
	}
	pid := strings.TrimSpace(p.GetPromptId())
	if pid == "" || m.customActions.answered[pid] {
		return
	}
	m.markPromptAnswered(pid)
	if cur := signal.Peek(m.customActions.ActivePrompt); cur != nil && cur.GetPromptId() == pid {
		m.advanceActionPromptQueue()
	} else {
		m.customActions.queue = slices.DeleteFunc(m.customActions.queue, func(q *protocol.ActionPrompt) bool {
			return q.GetPromptId() == pid
		})
	}
	if m.post == nil {
		return
	}
	req := &protocol.AnswerActionPrompt{
		NodeId:    p.GetNodeId(),
		PromptId:  pid,
		Value:     value,
		Cancelled: cancelled,
	}
	fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.AnswerActionPromptResult, error) {
		return c.AnswerActionPrompt(ctx, req)
	}, func(_ *protocol.AnswerActionPromptResult, err error) {
		if err != nil {
			m.connErr(errors.New(errorText(err)))
		}
	})
}

type filteredPromptItem struct {
	item       *protocol.ActionPromptItem
	labelHits  []int
	detailHits []int
	score      int
}

func filterActionPromptItems(items []*protocol.ActionPromptItem, q string) []filteredPromptItem {
	queries := []string{q}
	if typed, ok := hangul.Qwerty(q); ok {
		queries = append(queries, typed)
	}
	out := make([]filteredPromptItem, 0, len(items))
	for _, it := range items {
		label := cmp.Or(it.GetLabel(), it.GetId())
		desc := it.GetDescription()
		if q == "" {
			out = append(out, filteredPromptItem{item: it})
			continue
		}
		var (
			matched    bool
			bestScore  int
			lHits      []int
			detailHits []int
		)
		for _, query := range queries {
			if sc, hits, ok := fuzzyMatch(label, query); ok {
				matched = true
				bestScore = sc
				lHits = hits
				break
			}
			if desc != "" {
				if sc, hits, ok := fuzzyMatch(desc, query); ok {
					matched = true
					bestScore = sc - 10
					detailHits = hits
					break
				}
			}
			if it.GetId() != "" && it.GetId() != label {
				if sc, _, ok := fuzzyMatch(it.GetId(), query); ok {
					matched = true
					bestScore = sc - 15
					break
				}
			}
		}
		if matched {
			out = append(out, filteredPromptItem{
				item:       it,
				labelHits:  lHits,
				detailHits: detailHits,
				score:      bestScore,
			})
		}
	}
	if q != "" {
		slices.SortStableFunc(out, func(a, b filteredPromptItem) int {
			return b.score - a.score
		})
	}
	return out
}

func (m *model) actionPromptDialog(ap *protocol.ActionPrompt) ggui.Widget {
	rawTitle := strings.TrimSpace(ap.GetTitle())
	rawPrompt := strings.TrimSpace(ap.GetPrompt())
	heading := cmp.Or(rawTitle, rawPrompt, ap.GetActionId(), T("Custom action prompt"))
	subtitle := ""
	if rawTitle != "" && rawPrompt != "" && rawPrompt != rawTitle {
		subtitle = rawPrompt
	}

	originLabel, isRemote := m.actionPromptOriginLabel(ap)

	var headerCol []ggui.Widget
	titleRow := []ggui.Widget{
		widget.Expanded(widget.Text(heading).Size(13.5).Weight(ggui.WeightSemibold).Color(skin.Fg)),
	}
	if originLabel != "" {
		badgeColor := skin.Muted
		if isRemote {
			badgeColor = skin.DotWaiting
		}
		titleRow = append(titleRow, widget.Text(originLabel).Size(12).Color(badgeColor).NoWrap())
	}
	headerCol = append(headerCol, widget.Row(titleRow...).Gap(8).Align(widget.AlignCenter))
	if subtitle != "" {
		headerCol = append(headerCol, muted(widget.Text(subtitle).Size(12.5)))
	}
	header := widget.Box(widget.Column(headerCol...).Gap(3).Stretch()).Pad(12, 16)

	if ap.GetKind() == protocol.ActionPromptKindPick {
		return m.actionPickPromptDialog(ap, heading, header)
	}
	return m.actionInputPromptDialog(ap, heading, header)
}

func (m *model) actionInputPromptDialog(ap *protocol.ActionPrompt, heading string, header ggui.Widget) ggui.Widget {
	placeholder := cmp.Or(strings.TrimSpace(ap.GetPlaceholder()), strings.TrimSpace(ap.GetPrompt()), T("Type a value…"))
	input := widget.TextInput(m.customActions.PromptQuery).
		Placeholder(placeholder).
		Name(heading).
		Style(ggui.TextStyle{Size: 15}).
		OnKey(func(ev ggui.KeyEvent) bool {
			if ev.Mods != (ggui.Mods{}) {
				return false
			}
			switch ev.Key {
			case ggui.KeyEnter, ggui.KeyNumpadEnter:
				m.submitActionPrompt(ap, signal.Peek(m.customActions.PromptQuery))
				return true
			}
			return false
		})

	footer := widget.Row(
		ui.Button(T("Hide"), signal.Action(m.dismissActionPromptLocally)).Ghost().Pad(4, 10).Radius(6),
		ui.Button(T("Cancel"), func(ggui.UI) { m.cancelActionPrompt(ap) }).Ghost().Pad(4, 10).Radius(6),
		widget.Spacer(),
		ui.Button(T("Submit"), func(turn ggui.UI) { m.submitActionPrompt(ap, turn.Peek(m.customActions.PromptQuery)) }).Pad(4, 12).Radius(6),
	).Gap(8).Align(widget.AlignCenter)

	body := widget.Column(
		header,
		hline(),
		widget.Box(input).Pad(14, 16),
		hline(),
		widget.Box(footer).Pad(8, 16),
	).Gap(0).Stretch()

	return surface.Present(m.pickers.PaletteOpen, ui.Dialog("", body).Compact().Top(pickerTop).Name(heading).Width(620))
}

func (m *model) actionPickPromptDialog(ap *protocol.ActionPrompt, heading string, header ggui.Widget) ggui.Widget {
	const maxHeight = 360.0
	filtered := ggui.Derived(func(read ggui.Read) []filteredPromptItem {
		return filterActionPromptItems(ap.GetItems(), read.Get(m.customActions.PromptQuery))
	}).WithEqual(func(_, _ []filteredPromptItem) bool { return false })

	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		_ = read.Get(filtered)
		signal.UntrackDo(func() {
			signal.Set(m.customActions.PromptSel, 0)
			signal.Set(m.customActions.PromptOffset, 0)
		})
		return nil
	})

	move := func(delta int) {
		rows := signal.Peek(filtered)
		if len(rows) == 0 {
			return
		}
		cur := signal.Peek(m.customActions.PromptSel)
		next := (cur + delta + len(rows)) % len(rows)
		signal.Set(m.customActions.PromptSel, next)
		top, bottom := float64(next)*pickRowHeight, float64(next+1)*pickRowHeight
		view := min(maxHeight, float64(len(rows))*pickRowHeight)
		switch off := signal.Peek(m.customActions.PromptOffset); {
		case top < off:
			signal.Set(m.customActions.PromptOffset, top)
		case bottom > off+view:
			signal.Set(m.customActions.PromptOffset, bottom-view)
		}
	}

	chooseAt := func(idx int) {
		rows := signal.Peek(filtered)
		if idx < 0 || idx >= len(rows) {
			return
		}
		it := rows[idx].item
		val := cmp.Or(it.GetId(), it.GetLabel())
		m.submitActionPrompt(ap, val)
	}

	placeholder := cmp.Or(strings.TrimSpace(ap.GetPlaceholder()), T("Filter options…"))
	input := widget.TextInput(m.customActions.PromptQuery).
		Placeholder(placeholder).
		Name(heading).
		Style(ggui.TextStyle{Size: 15}).
		OnKey(func(ev ggui.KeyEvent) bool {
			if ev.Mods != (ggui.Mods{}) {
				return false
			}
			switch ev.Key {
			case ggui.KeyArrowDown:
				move(1)
				return true
			case ggui.KeyArrowUp:
				move(-1)
				return true
			case ggui.KeyPageDown:
				move(8)
				return true
			case ggui.KeyPageUp:
				move(-8)
				return true
			case ggui.KeyEnter, ggui.KeyNumpadEnter:
				chooseAt(signal.Peek(m.customActions.PromptSel))
				return true
			}
			return false
		})

	list := ggui.View(filtered, func(rows []filteredPromptItem) ggui.Widget {
		if len(rows) == 0 {
			return widget.Box(muted(widget.Text(T("No matching options")).Size(13))).Pad(14, 16)
		}
		out := make([]ggui.Widget, len(rows))
		for i, entry := range rows {
			idx := i
			label := cmp.Or(entry.item.GetLabel(), entry.item.GetId())
			desc := entry.item.GetDescription()
			text := []ggui.Widget{hitText(label, entry.labelHits, skin.Fg)}
			if desc != "" {
				text = append(text, widget.Expanded(hitText(desc, entry.detailHits, skin.Muted)))
			} else {
				text = append(text, widget.Spacer())
			}
			rowContent := widget.Box(widget.Row(text...).Gap(10).Align(widget.AlignCenter)).Height(pickRowHeight).Pad(0, 10)
			btn := ui.ButtonWith(rowContent, func(ggui.UI) { chooseAt(idx) }).Ghost().Pad(0).Radius(6).Name(label)
			picked := ggui.Map(m.customActions.PromptSel, func(s int) bool { return s == idx })
			out[i] = ggui.View(picked, func(on bool) ggui.Widget {
				return widget.Box(btn).Fill(pick[color.Color](on, skin.Surface3, color.Transparent)).Radius(6)
			})
		}
		return widget.Column(out...).Gap(0).Stretch()
	})

	scroll := skin.Scroll(widget.Padding(list, 6, 0, 6, 6)).BindOffset(m.customActions.PromptOffset).Gutter()
	footer := widget.Row(
		ui.Button(T("Hide"), signal.Action(m.dismissActionPromptLocally)).Ghost().Pad(4, 10).Radius(6),
		ui.Button(T("Cancel"), func(ggui.UI) { m.cancelActionPrompt(ap) }).Ghost().Pad(4, 10).Radius(6),
		widget.Spacer(),
		widget.Text(T("Choose")).Size(12.5).Color(skin.Fg).NoWrap(),
		widget.Text("↵").Size(12.5).Color(skin.Muted).NoWrap(),
	).Gap(6).Align(widget.AlignCenter)

	body := widget.Column(
		header,
		hline(),
		widget.Box(input).Pad(12, 16),
		hline(),
		widget.Box(scroll).BindHeight(ggui.Map(filtered, func(rows []filteredPromptItem) float64 {
			return min(maxHeight, float64(max(len(rows), 1))*pickRowHeight) + 12
		})),
		hline(),
		widget.Box(footer).Pad(8, 16),
	).Gap(0).Stretch()

	return surface.Present(m.pickers.PaletteOpen, ui.Dialog("", body).Compact().Top(pickerTop).Name(heading).Width(620))
}

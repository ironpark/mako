package gui

import (
	"context"
	"image/color"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The composer's menu: a draft that begins with a slash, and has no space
// yet, lists the commands of the session's agent that it begins, or holds;
// one that begins with two lists the meta prompts for it (metaprompts.go). ↑
// and ↓ choose, Enter takes the one chosen and Tab completes the draft to
// it. The commands are those the session's node finds for its agent, read
// when a draft first begins with a slash, and again once they are a while
// old.

type commandLoad struct {
	loading bool
	err     error
}

// commandMenu is the composer's list of the commands its draft matches.
type commandMenu struct {
	files    *mentionMenu
	commands *ggui.StateValue[[]*protocol.Command]
	read     time.Time // when the commands were last asked for
	load     *ggui.StateValue[*commandLoad]
	pick     *ggui.StateValue[int] // the one chosen, of those matched
	// navigated is set once ↑ or ↓ moves the pick on the current draft.
	navigated bool
	// closed is the draft Escape closed the menu over; it opens again
	// once the draft changes.
	closed *ggui.StateValue[string]
}

func newCommandMenu() *commandMenu {
	return &commandMenu{
		files: newMentionMenu(),
		commands: ggui.State[[]*protocol.Command](nil).WithEqual(func(a, b []*protocol.Command) bool {
			return slices.EqualFunc(a, b, protocol.Same)
		}),
		load:   ggui.State[*commandLoad](nil),
		pick:   ggui.State(0),
		closed: ggui.State(""),
	}
}

// commandsStale is how old the commands are before a draft that begins
// with a slash asks for them again, for those written since.
const (
	commandsStale    = time.Minute
	ompCommandsStale = 2 * time.Second
	skillPrefix      = "skill:"
)

// maxMenuItems bounds what the menu lists.
const maxMenuItems = 8

const (
	modelCommand      = "/model"
	modelCommandAlias = "/models"
)

func isModelCommand(text string) bool {
	text = strings.TrimSpace(text)
	return strings.EqualFold(text, modelCommand) || strings.EqualFold(text, modelCommandAlias)
}

// commandQuery is what draft asks of the commands: the name it begins,
// without its slash, and whether it asks at all.
func commandQuery(draft string) (string, bool) {
	if !strings.HasPrefix(draft, "/") || strings.ContainsAny(draft, " \t\n") {
		return "", false
	}
	return strings.ToLower(draft[1:]), true
}

// matchByName are the items whose names begin with query, then those that
// hold it elsewhere, each in the order given.
func matchByName[T any](items []T, query string, name func(T) string) []T {
	var begins, holds []T
	for _, it := range items {
		n := strings.ToLower(name(it))
		switch {
		case strings.HasPrefix(n, query):
			begins = append(begins, it)
		case strings.Contains(n, query):
			holds = append(holds, it)
		}
	}
	out := append(begins, holds...)
	if len(out) > maxMenuItems {
		out = out[:maxMenuItems]
	}
	return out
}

// menuBadge is a small colored badge shown in a composer menu row (e.g. scope
// or workflow mode).
type menuBadge struct {
	label string
	color color.Color
}

// menuItem is a line of the composer's menu: a command, meta prompt, or arg value.
type menuItem struct {
	file                          *rankedFile
	name, usage, description, tag string
	badges                        []menuBadge
	tags                          []string
	complete                      string // draft for Tab, or empty to take the item
	passEnter                     bool   // plain Enter submits when not navigated via arrows
	take                          func() // what Enter or a click does
}

// menuItems are what the composer's draft lists: the meta prompts it calls,
// or the commands it begins; none while the menu is closed. Reactive.
func (m *model) menuItems(id string, state *chatState) []menuItem {
	draft := signal.Get(state.draft)
	if draft == signal.Get(state.menu.closed) {
		return nil
	}
	if _, ok := spec.ParseDraft(draft); ok {
		return m.metaPromptItems(m.chatMetaPrompts(id, state), draft)
	}
	if q := signal.Get(state.menu.files.query); q.input != nil && q.text == state.menu.files.refs.display(draft) {
		return state.menu.files.items(state, q)
	}
	query, ok := commandQuery(draft)
	if !ok {
		return nil
	}
	session, _ := sessionIn(m.sessions.list(), id)
	structuredOMP := isOMPStructuredSession(session)
	ompRunning := isRunningOMPStructuredSession(session)
	side, _ := m.sideQuestionCapable(id)
	if structuredOMP && (query == "side" || (query == "btw" && !side)) {
		return nil
	}
	all := signal.Get(state.menu.commands)
	var builtins []*protocol.Command
	rpc := m.ompRPCControls(id)
	rpcCommands := ompDesktopCommands()
	if side {
		builtins = append(builtins, &protocol.Command{
			Name:        sideChatCommand(session)[1:],
			Args:        "[question]",
			Description: T("Open side chat panel for quick off-topic questions"),
			Source:      "mako",
		})
	}
	if ok, _ := m.canSwitchAgent(id); ok {
		builtins = append(builtins, &protocol.Command{
			Name:        "switch",
			Args:        "[agent[:profile]] [note]",
			Description: T("Switch active agent mid-session with budgeted context handoff"),
			Source:      "mako",
		})
	}
	if len(builtins) > 0 || structuredOMP {
		combined := make([]*protocol.Command, 0, len(builtins)+len(all))
		combined = append(combined, builtins...)
		for _, c := range all {
			n := strings.ToLower(c.GetName())
			if structuredOMP && (isSkillCommand(c) || n == "skill" || n == "skills" || n == skillPrefix || n == "side" || n == "btw") {
				continue
			}
			if isOMPRPCSession(session) {
				switch n {
				case "login", "logout", "slow", "live", "dictation":
					continue
				}
				if rpc && slices.ContainsFunc(rpcCommands[:], func(action ompDesktopCommand) bool { return n == action.name }) {
					continue
				}
			}
			if (len(builtins) > 0 && (n == "side" || n == "switch")) ||
				(ompRunning && (n == modelCommand[1:] || n == modelCommandAlias[1:])) {
				continue
			}
			combined = append(combined, c)
		}
		all = combined
	}
	var items []menuItem
	if ompRunning {
		name := modelCommand
		if query == modelCommandAlias[1:] {
			name = modelCommandAlias
		}
		if strings.HasPrefix(name[1:], query) {
			items = append(items, menuItem{
				name: name, description: T("Choose a model"), tag: commandSource("mako"),
				complete: name, take: state.openModelPicker,
			})
		}

		if item, ok := skillMenuItem(query, state.openSkillPicker); ok {
			items = append(items, item)
		}
	}
	if rpc && query != "" {
		for _, action := range rpcCommands {
			if !strings.HasPrefix(action.name, query) || len(items) >= maxMenuItems {
				continue
			}
			name := "/" + action.name
			items = append(items, menuItem{
				name: name, description: action.label, tag: commandSource("mako"), complete: name,
				take: func() { m.takeOMPRPCCommand(id, state, name) },
			})
		}
	}
	for _, item := range m.tuiActionMenuItems(id, query, state, all) {
		if len(items) >= maxMenuItems {
			break
		}
		items = append(items, item)
	}
	cmds := matchByName(all, query, (*protocol.Command).GetName)
	for _, c := range cmds[:min(len(cmds), maxMenuItems-len(items))] {
		tag := ""
		if c.GetSource() != "" {
			tag = commandSource(c.GetSource())
		}
		take := func() { m.takeCommand(id, c) }
		if structuredOMP && c.GetName() == "btw" {
			take = func() {
				m.setComposerDraft(id, "/btw")
				m.sendComposer(id)
			}
		}
		items = append(items, menuItem{
			name: "/" + c.GetName(), usage: c.GetArgs(), description: c.GetDescription(), tag: tag,
			complete: "/" + c.GetName() + " ", take: take,
		})
	}
	return items
}

func isSkillCommand(c *protocol.Command) bool { return strings.HasPrefix(c.GetName(), skillPrefix) }

func isOMPRPCSession(s *protocol.SessionInfo) bool {
	if s == nil {
		return false
	}
	return s.GetCaps()&protocol.CapOMPRPC != 0 || s.GetAgentProtocol() == agentspec.ProtocolOMPRPC
}

func isOMPStructuredSession(s *protocol.SessionInfo) bool {
	if s.GetAgent() != "omp" {
		return false
	}
	switch s.GetAgentProtocol() {
	case agentspec.ProtocolOMPRPC, agentspec.ProtocolACP:
		return true
	case "":
		return s.GetHeadless()
	default:
		return false
	}
}

func isRunningOMPStructuredSession(s *protocol.SessionInfo) bool {
	return isOMPStructuredSession(s) && s.GetState() == protocol.StateRunning
}

// readCommands asks the session's node for its agent's commands, unless
// they were asked for lately.
func (m *model) readCommands(id string, state *chatState, refresh bool) {
	menu := state.menu
	if load := signal.Peek(menu.load); load != nil && load.loading {
		return
	}
	info, ok := m.session(id)
	if !ok || !m.nodeHas(id, protocol.RevisionCommands) {
		return
	}
	stale := commandsStale
	if isOMPStructuredSession(info) {
		stale = ompCommandsStale
	}
	if !refresh && time.Since(menu.read) < stale {
		return
	}
	menu.read = time.Now()
	signal.Set(menu.load, &commandLoad{loading: true})
	req := &protocol.ListCommands{NodeId: m.remoteID(info.GetNodeId()), SessionId: id}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Commands, error) {
		return c.Commands(ctx, req)
	}, func(cmds *protocol.Commands, err error) {
		if err == nil {
			signal.Set(menu.commands, cmds.GetCommands())
		}
		signal.Set(menu.load, &commandLoad{err: err})
	})
}

// menuKey is the composer's keys while its menu lists anything: ↑ and ↓
// choose, Enter takes the one chosen, Tab completes the draft to it to
// write on, and Escape closes the menu. It reports whether it took the
// key.
func (m *model) menuKey(id string, state *chatState, ev ggui.KeyEvent) bool {
	items := m.menuKeys(id, state, ev)
	if len(items) == 0 {
		if plainKey(ev) {
			if files := signal.Untrack(func() *quickFiles { return state.menu.files.active(state) }); files != nil {
				if ev.Key == ggui.KeyEscape {
					signal.Set(state.menu.closed, signal.Peek(state.draft))
					return true
				}
				// Do not send a partially typed path while the node is still listing files.
				return files.Loading && (ev.Key == ggui.KeyEnter || ev.Key == ggui.KeyNumpadEnter || ev.Key == ggui.KeyTab)
			}
		}
		return false
	}
	return pressMenu(items, state.menu.pick, &state.menu.navigated, state.menu.closed, state.draft, ev)
}

// pressMenu is ev, a plain key, pressed while a menu lists items for draft:
// pick is the one chosen, navigated whether ↑ or ↓ chose it, and closed the
// draft Escape closed the menu over. It reports whether it took the key.
func pressMenu(items []menuItem, pick *ggui.StateValue[int], navigated *bool, closed, draft ggui.Binding[string], ev ggui.KeyEvent) bool {
	if stepPick(pick, len(items), ev.Key) {
		*navigated = true
		return true
	}
	item := items[min(signal.Peek(pick), len(items)-1)]
	switch ev.Key {
	case ggui.KeyEnter, ggui.KeyNumpadEnter:
		if item.passEnter && !*navigated {
			return false
		}
		item.take()
	case ggui.KeyTab:
		if item.complete != "" {
			signal.Set(draft, item.complete)
		} else {
			item.take()
		}
	case ggui.KeyEscape:
		signal.Set(closed, signal.Peek(draft))
	default:
		return false
	}
	return true
}

// stepPick moves pick, the row chosen among n, up for ↑ and down for ↓,
// round from either end; it reports whether key was either.
func stepPick(pick *ggui.StateValue[int], n int, key ggui.KeyboardKey) bool {
	at := min(signal.Peek(pick), n-1)
	switch key {
	case ggui.KeyArrowUp:
		signal.Set(pick, (at+n-1)%n)
	case ggui.KeyArrowDown:
		signal.Set(pick, (at+1)%n)
	default:
		return false
	}
	return true
}

// plainKey reports whether ev is a key pressed with no modifier, as a
// menu's keys are.
func plainKey(ev ggui.KeyEvent) bool {
	return !ev.Mods.Shift && !ev.Mods.Alt && !ev.Mods.Ctrl && !ev.Mods.Meta
}

// menuKeys are what the menu lists while it takes ev, a key pressed with
// no modifier; none when it does not.
func (m *model) menuKeys(id string, state *chatState, ev ggui.KeyEvent) []menuItem {
	if !plainKey(ev) {
		return nil
	}
	return signal.Untrack(func() []menuItem { return m.menuItems(id, state) })
}

// menuClaims reports whether the composer keeps ev from the window while
// its menu lists anything: Tab, which would move the focus.
func (m *model) menuClaims(id string, state *chatState, ev ggui.KeyEvent) bool {
	if !plainKey(ev) || (ev.Key != ggui.KeyTab && ev.Key != ggui.KeyEscape) {
		return false
	}
	if files := signal.Untrack(func() *quickFiles { return state.menu.files.active(state) }); files != nil && (files.Loading || ev.Key == ggui.KeyEscape) {
		return true
	}
	return ev.Key == ggui.KeyTab && len(m.menuKeys(id, state, ev)) > 0
}

// takeCommand leaves space for arguments.
// Other commands are sent at once.
func (m *model) takeCommand(id string, c *protocol.Command) {
	if c.GetArgs() != "" {
		m.setComposerDraft(id, "/"+c.GetName()+" ")
		return
	}
	m.setComposerDraft(id, "/"+c.GetName())
	m.sendComposer(id)
}

// composerMenu shows what the composer's draft lists, over it, the one
// chosen marked; or, once a meta prompt's name has arguments after it, what
// the meta prompt takes.
func composerMenu(m *model, id string, state *chatState) ggui.Widget {
	// A draft that begins with two slashes reads the meta prompts, one with a
	// slash the commands, and a new query chooses its first match again.
	prompts := m.chatMetaPrompts(id, state)
	m.followMetaPrompts(prompts)
	signal.Watch(state.draft, func(draft string) {
		if _, ok := commandQuery(draft); ok && !strings.HasPrefix(draft, "//") {
			m.readCommands(id, state, false)
		}
		if signal.Peek(state.menu.closed) != draft {
			signal.Set(state.menu.closed, "")
		}
		signal.Set(state.menu.pick, 0)
		state.menu.navigated = false
	})
	refresh := ggui.Derived(func(read ggui.Read) bool {
		s, _ := sessionIn(m.sessions.list(), id)
		draft := read.Get(state.draft)
		_, querying := commandQuery(draft)
		return isOMPStructuredSession(s) && querying && !read.Get(state.skillPicker.open) && draft != read.Get(state.menu.closed)
	})
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		if !read.Get(refresh) || m.post == nil {
			return nil
		}
		return m.every(ompCommandsStale, func() { m.readCommands(id, state, false) })
	})
	return ggui.Reactive(func() ggui.Widget {
		// File suggestions float at the caret and never resize the composer.
		if signal.Get(state.menu.files.query).input != nil {
			return ggui.Empty()
		}
		return menuList(m.menuItems(id, state), state.menu.pick, m.metaPromptHint(prompts))
	})
}

// menuList shows items over a composer, the one pick chooses marked, under
// hint; nothing without either. Reactive.
func menuList(items []menuItem, pick ggui.Readable[int], hint ggui.Widget) ggui.Widget {
	content := hint
	if len(items) > 0 {
		at := min(signal.Get(pick), len(items)-1)
		rows := make([]ggui.Widget, len(items))
		for i, it := range items {
			rows[i] = menuRow(it, i == at)
		}
		content = widget.Column(rows...).Gap(2).Stretch()
		if hint != nil {
			content = widget.Column(hint, hline(), content).Gap(4).Stretch()
		}
	}
	if content == nil {
		return widget.EmptyBox()
	}
	return widget.Box(menuPanel(content)).Pad(0, 0, 6, 0)
}

func menuBadgeWidget(b menuBadge) ggui.Widget {
	return widget.Box(widget.Text(b.label).Size(10.5).Color(b.color).NoWrap()).
		Pad(1, 5).Border(1, b.color).Radius(4)
}

func menuRow(it menuItem, chosen bool) ggui.Widget {
	if f := it.file; f != nil {
		dir := strings.HasSuffix(f.Path, "/")
		line := widget.Row(fileTypeIcon(baseName(f.Path), dir, false).Size(14).Color(skin.Muted), widget.Expanded(hitText(f.Path, f.Hits, skin.Fg))).Gap(8).Align(widget.AlignCenter)
		return menuRowBox(line, chosen, it.take)
	}
	name := []ggui.Widget{widget.Text(it.name).Size(13).Weight(ggui.WeightMedium).NoWrap()}
	if it.usage != "" {
		name = append(name, widget.Text(it.usage).Size(12).Color(skin.ExtraMuted).NoWrap())
	}
	parts := []ggui.Widget{
		widget.Row(name...).Gap(6),
		widget.Expanded(muted(widget.Text(it.description).Size(12).NoWrap().Ellipsis())),
	}
	for i, tag := range it.tags {
		if i >= 3 {
			break
		}
		parts = append(parts, widget.Text("#"+tag).Size(11).Color(skin.ExtraMuted).NoWrap())
	}
	for _, b := range it.badges {
		parts = append(parts, menuBadgeWidget(b))
	}
	if it.tag != "" {
		parts = append(parts, widget.Text(it.tag).Size(11).Color(skin.ExtraMuted).NoWrap())
	}
	return menuRowBox(widget.Row(parts...).Gap(8).Align(widget.AlignCenter), chosen, it.take)
}

// menuPanel is the box a menu's rows are listed in, as the composer's
// and a template prompt's are.
func menuPanel(rows ggui.Widget) ggui.Widget {
	return widget.Box(rows).Fill(skin.Surface1).Border(1, skin.Border).Radius(10).Pad(4)
}

// menuRowBox is a row of a menu, marked when chosen, which a tap takes.
func menuRowBox(content ggui.Widget, chosen bool, take func()) ggui.Widget {
	row := widget.Box(content).Pad(6, 10).Radius(6)
	if chosen {
		// As plain as a selected row in the sidebar, and as plain to see.
		row = row.Fill(skin.SidebarSel).Border(1, skin.BorderAccent)
	}
	return widget.Tap(row, signal.Action(take))
}

// commandSource names where a command comes from, for the menu.
func commandSource(source string) string {
	switch source {
	case "user":
		return T("user")
	case "project":
		return T("project")
	}
	return source // a plugin's name
}

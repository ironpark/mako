package gui

import (
	"cmp"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/fonts/gofont"
	"github.com/ironpark/ggui/inspect"
	"github.com/ironpark/ggui/wdfx"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/ggwd"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/sys/secretseal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// writeGradient writes a diagonal gradient from a to b as a PNG, a
// stand-in background image for the preview.
func writeGradient(path string, a, b color.RGBA) error {
	const w, h = 640, 400
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			t := float64(x+y) / float64(w+h)
			mix := func(p, q uint8) uint8 { return uint8(float64(p)*(1-t) + float64(q)*t) }
			img.SetRGBA(x, y, color.RGBA{mix(a.R, b.R), mix(a.G, b.G), mix(a.B, b.B), 0xff})
		}
	}
	return writePNG(path, img)
}

func writePNG(path string, img image.Image) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return png.Encode(f, img)
}

// newPreviewModel is the model of a preview, which runs over the user's own
// folder: it neither shows the new sessions kept there nor adds its own.
func newPreviewModel(cfg *config.Config, addr string) *model {
	m := newModel(cfg, addr)
	m.launches.name = ""
	return m
}

// Preview renders the window against a live daemon into PNGs in dir,
// without showing it, for reviewing layout: the workspace with a session
// attached, the dialogs, the settings pages, and the light theme. It is a
// development aid; the daemon should be running a session or two. The theme
// setting it switches through is put back when it is done.
func Preview(cfg *config.Config, addr, dir string, width, height int) error {
	agentsOnly := os.Getenv("MAKO_PREVIEW_AGENTS") != ""
	// MAKO_PREVIEW_RAIL renders a long conversation's turn rail, with no
	// daemon: at a prompt part way up, and with a tick hovered.
	railOnly := os.Getenv("MAKO_PREVIEW_RAIL") != ""
	// MAKO_PREVIEW_SIDEBAR renders the sidebar alone, with no daemon: its
	// projects over its agents, a project picked, and the agents grouped
	// by machine and in compact rows.
	sidebarOnly := os.Getenv("MAKO_PREVIEW_SIDEBAR") != ""
	// MAKO_PREVIEW_SETTINGS renders every settings page, with no daemon,
	// in a wide window and then a narrow one.
	settingsOnly := os.Getenv("MAKO_PREVIEW_SETTINGS") != ""
	// MAKO_PREVIEW_CHAT renders a session's chat with a turn of an
	// agent's work in it, with no daemon: its work log folded, opened,
	// and in the light theme.
	chatOnly := os.Getenv("MAKO_PREVIEW_CHAT") != ""
	if chatOnly {
		railOnly = true // no daemon either
		width, height = 960, 1600
	}
	// MAKO_PREVIEW_ANNOTATE names an image rendered attached to a draft,
	// with no daemon: as it is drawn on, and the copy of it sent.
	annotatePath, annotateState := os.Getenv("MAKO_PREVIEW_ANNOTATE"), newChatState()
	if annotatePath != "" {
		railOnly = true // no daemon either
		width, height = 1280, 900
	}
	// MAKO_PREVIEW_LIVE has the settings pages talk to the daemon, for the
	// ones that list what it runs.
	if settingsOnly {
		railOnly = os.Getenv("MAKO_PREVIEW_LIVE") == "" // no daemon either
		width, height = 1440, 1400
	}
	if sidebarOnly {
		railOnly = true // no daemon either
		width, height = sidebarWidth+8, 900
		// MAKO_PREVIEW_WIDTH is the sidebar's width, as one dragged has.
		if w, err := strconv.Atoi(os.Getenv("MAKO_PREVIEW_WIDTH")); err == nil && w >= minSidebarWidth && w <= maxSidebarWidth {
			width = w
		}
	}
	var rail *turnRail
	if agentsOnly {
		width = 360
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		m      *model
		p      *ggui.Probe
		img    *ggfx.Image
		window *ggwd.Window
		steps  []previewStep
		since  time.Time
	)
	// MAKO_PREVIEW_SCALE is the device pixels per logical pixel to draw at,
	// as a HiDPI or fractionally scaled monitor has: 1 by default.
	deviceScale, _ := strconv.ParseFloat(os.Getenv("MAKO_PREVIEW_SCALE"), 64)
	// MAKO_PREVIEW_AUDIT names a file to list, as JSON lines, the text of
	// each rendered image that overlaps, spills or wraps: see layoutAudit.
	var audit *layoutAudit
	if path := os.Getenv("MAKO_PREVIEW_AUDIT"); path != "" {
		audit = &layoutAudit{path: path}
	}
	checked := func(name string, err error) (bool, error) {
		if audit != nil {
			audit.check(name)
		}
		return true, err
	}
	shot := func(name string) previewStep {
		return func() (bool, error) {
			if deviceScale > 0 && deviceScale != 1 {
				size := p.Frame()
				scaled := ggfx.NewImage(int(math.Ceil(size.W*deviceScale)), int(math.Ceil(size.H*deviceScale)))
				p.Draw(scaled)
				return checked(name, writePNG(filepath.Join(dir, name+".png"), scaled))
			}
			img.Clear()
			p.Draw(img)
			return checked(name, writePNG(filepath.Join(dir, name+".png"), img))
		}
	}
	do := func(fn func()) previewStep { return func() (bool, error) { fn(); return true, nil } }
	frames := func(n int) previewStep {
		left := n
		return func() (bool, error) {
			time.Sleep(20 * time.Millisecond)
			left--
			return left <= 0, nil
		}
	}
	until := func(what string, cond func() bool) previewStep {
		return func() (bool, error) {
			if since.IsZero() {
				since = time.Now()
			}
			if cond() {
				since = time.Time{}
				return true, nil
			}
			if time.Since(since) > 10*time.Second {
				return false, fmt.Errorf("preview: timed out waiting for %s", what)
			}
			return false, nil
		}
	}
	setTheme := func(theme string) func() {
		return func() { signal.Update(m.Prefs, func(p prefs) prefs { p.Theme = theme; return p }) }
	}

	return wdfx.Run(ggwd.HandlerFunc(func(ev ggwd.Event) error {
		switch ev.(type) {
		case ggwd.StartEvent:
			w, err := ggwd.NewWindow(&ggwd.WindowOptions{Title: "mako preview", Width: 64, Height: 64, Hidden: true})
			if err != nil {
				return err
			}
			window = w
			// A probe draws in Go Regular; Go Mono stands in for the
			// platform's monospaced font so the grid lines up as it will.
			ggui.SetDefaultMonoFont(gofont.Mono())
			// MAKO_PREVIEW_UI_FONT names font files, separated like PATH,
			// to draw the interface in instead of Go Regular: the regular
			// face, then its bold one. It is for seeing the window as a
			// platform's own interface font lays it out.
			if files := filepath.SplitList(os.Getenv("MAKO_PREVIEW_UI_FONT")); len(files) > 0 {
				base, err := ggui.LoadFontFile(files[0])
				if err != nil {
					return err
				}
				if len(files) > 1 {
					bold, err := ggui.LoadFontFile(files[1])
					if err != nil {
						return err
					}
					base.WithWeight(ggui.WeightBold, bold)
				}
				ggui.SetDefaultFont(base)
			}
			m = newPreviewModel(cfg, addr)
			saved := signal.Peek(m.Prefs)
			agentsRoot := fileRoot{Node: "preview", Path: "/workspace/mako"}
			if agentsOnly {
				i18n.Set(i18n.Resolve(saved.Language))
				signal.Set(m.chrome.DetailTab, agentsTab)
				signal.Set(m.sessions.ProjectAgents, projectAgentsView{Root: agentsRoot, Data: projectAgentsPreviewData(agentsRoot), Loaded: true, Updated: time.Now()})
			}
			window, session := filepath.Join(dir, "backdrop-window.png"), filepath.Join(dir, "backdrop-session.png")
			// MAKO_PREVIEW_BROWSER names a folder of this machine, which a
			// node's file browser shows in place of the window.
			browse := os.Getenv("MAKO_PREVIEW_BROWSER")
			// MAKO_PREVIEW_MARKDOWN names a Markdown file rendered in place
			// of the window, then with its first details opened.
			var mdSrc string
			if path := os.Getenv("MAKO_PREVIEW_MARKDOWN"); path != "" {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				mdSrc = string(data)
			}
			var b *browser
			p = ggui.ProbeBuilder(func() ggui.Widget {
				if sidebarOnly {
					sidebarPreview(m)
					return ggui.Provide(ggui.ReducedMotionKey, true, sidebar(m))
				}
				if settingsOnly {
					sidebarPreview(m) // projects and spaces for the pages to list
					signal.Set(m.settings.Page, "settings")
					i18n.Set(i18n.Resolve(signal.Peek(m.Prefs).Language))
					return ggui.Provide(ggui.ReducedMotionKey, true, m.themed(widget.Stack(widget.EmptyBox().Fill(skin.SolidBg), settingsDialog(m)).Expand()))
				}
				if chatOnly {
					return ggui.Provide(ggui.ReducedMotionKey, true, widget.Box(chatPreview(m)).Fill(skin.Surface0))
				}
				if annotatePath != "" {
					return annotatePreview(m, annotateState, annotatePath)
				}
				if railOnly {
					var feed ggui.Widget
					feed, rail = railPreview(m)
					return feed
				}
				if agentsOnly {
					tabs := panelTabs(ggui.Const(2), func(int) {}, T("Files"), T("Git"), T("Agents"), "GitHub")
					return widget.Box(widget.Column(tabs, hline(), widget.Expanded(projectAgentsBody(m, agentsRoot))).Stretch()).Fill(skin.Surface0)
				}
				if mdSrc != "" {
					return ggui.Provide(ggui.ReducedMotionKey, true, markdownView(m, "", mdSrc))
				}
				if browse != "" {
					b = newBrowser(m, "", browse)
					return ggui.Provide(ggui.ReducedMotionKey, true, browserWindow(b))
				}
				return ggui.Provide(ggui.ReducedMotionKey, true, build(m))
			},
				ggui.Sz(float64(width), float64(height)))
			p.SetScale(deviceScale)
			if audit != nil {
				p.OnInspect(audit.observe)
			}
			// MAKO_PREVIEW_DUMP is the label of a widget to print the place of.
			if want := os.Getenv("MAKO_PREVIEW_DUMP"); want != "" {
				p.OnInspect(func(f *inspect.Frame) { dumpNodes(f, want) })
			}
			p.Setup(func() {
				setup(m)
				if !agentsOnly && !railOnly {
					m.start(ctx, p.Post)
				} else {
					m.post = func(func()) {} // the panel's refreshes, with no daemon, keep the fixed data
				}
				if annotatePath != "" {
					m.post = p.Post // for the image, read as it opens
				}
			})
			img = ggfx.NewImage(width, height)
			steps = []previewStep{
				do(setTheme("dark")),
				until("the daemon", func() bool { return m.sessions.peekConn().OK || m.sessions.peekConn().Err != "" }),
				frames(2),
				shot("01-empty"),
				do(func() {
					if len(m.sessions.peekList()) == 0 { // a fresh daemon, as the app's own is
						home, _ := os.UserHomeDir()
						m.launch("shell", "", home)
					}
				}),
				until("a session", func() bool { return len(m.sessions.peekList()) > 0 }),
				do(func() {
					sessions := m.sessions.peekList()
					for _, session := range slices.Backward(sessions) {
						m.selectSession(session.GetId())
					}
				}),
				until("a terminal", func() bool { return slices.Contains(m.sessions.peekAttached(), m.layout.peekActiveTab()) }),
				frames(30), // the resize reaches the program and its redraw comes back
				shot("02-session"),
				// A fixed transcript makes chat layout review independent of
				// installed agents and personal conversation logs.
				do(func() {
					id := m.layout.peekActiveTab()
					chat := m.chatState(id)
					chat.loading = true
					signal.Set(chat.result, chatResult{Loaded: true, Chat: &protocol.Chat{
						Supported: true, Conversation: "preview",
						Messages: []*protocol.ChatMessage{
							{Role: "user", Text: "Add a chat view while keeping the terminal session running."},
							{Role: "assistant", Text: "The session now has **Chat** and **Terminal** views.\n\n- Switch views without restarting the agent.\n- Read the conversation and send a reply here.\n- Use the terminal for approvals and interactive commands."},
							{Role: "tool", Text: "go test ./internal/transcript\nok   github.com/ironpark/mako/internal/transcript"},
							{Role: "assistant", Text: "Ready to try. Use **⌘⇧J** to switch views."},
						},
					}})
					m.setChatMode(id, true)
				}),
				frames(5), shot("02-chat"),
				// The pointer over the agent's first reply shows its copy button.
				do(func() { p.Move(ggui.Pt(420, 190)) }), frames(3), do(func() { p.Move(ggui.Pt(430, 192)) }), frames(5), shot("02-chat-hover"),
				// An agent asking for an approval, and a long run of tools.
				do(func() {
					id := m.layout.peekActiveTab()
					chat := m.chatState(id)
					v := signal.Peek(chat.result)
					v.Chat = proto.CloneOf(v.Chat) // the result held is shared
					for _, cmd := range []string{"ls internal", "go vet ./...", "go test ./internal/gui", "git status --short"} {
						v.Chat.Messages = append(v.Chat.Messages, &protocol.ChatMessage{Role: "tool", Tool: "Bash", Kind: protocol.ToolShell, Detail: cmd, Text: `{"command": ` + strconv.Quote(cmd) + `}`})
					}
					// A subagent at work, and the call still waiting on it.
					v.Chat.Messages = append(v.Chat.Messages,
						&protocol.ChatMessage{Role: "tool", Id: "agent", Tool: "Agent", Kind: protocol.ToolTask, Detail: "Find the flaky tests", Pending: true},
						&protocol.ChatMessage{Role: "tool", Id: "build", Tool: "Bash", Kind: protocol.ToolShell, Detail: "go build ./...", Text: `{"command": "go build ./..."}`, Pending: true})
					v.Chat.Agents = []*protocol.SubAgent{{Id: "a1", CallId: "agent", Kind: "Explore", Description: "Find the flaky tests",
						Running: true, ToolCalls: 7, Tool: "Grep", ToolKind: protocol.ToolSearch, Detail: "probeUntil", Started: time.Now().Add(-3 * time.Minute).Unix()}}
					v.Chat.Usage = &protocol.Usage{Input: 41200, CachedInput: 380000, Output: 9800, Context: 96000, Window: 258400,
						Model: "claude-opus-5-5", Effort: "high", PermissionMode: "acceptEdits",
						Limits: []*protocol.RateLimit{
							{Minutes: protocol.FiveHours, Used: 23, Resets: time.Now().Add(2*time.Hour + 10*time.Minute).Unix()},
							{Minutes: protocol.Week, Used: 84, Resets: time.Now().Add(76 * time.Hour).Unix()},
						}}
					signal.Set(chat.result, v)
					usage := m.usageState(id)
					usage.loading = true
					signal.Set(usage.usage, v.Chat.GetUsage())
					signal.Set(m.sessions.Sessions, previewStatus(m.sessions.peekList(), id))
					unread := map[string]bool{}
					for _, s := range m.sessions.peekList() {
						unread[s.GetId()] = s.GetStatus() == protocol.AgentDone
					}
					m.sessions.setUnread(unread)
				}),
				frames(5), shot("02-chat-approval"),
				// An edit, as a diff, and a plan put to the user.
				do(func() { setPreviewApproval(m, previewApprovals()[1]) }), frames(5), shot("02-chat-approval-edit"),
				do(func() { setPreviewApproval(m, previewApprovals()[2]) }), frames(10), shot("02-chat-approval-plan"),
				// A secret asked for, typed.
				do(func() {
					a := previewSecretApproval()
					setPreviewApproval(m, a)
					signal.Set(m.secretDraftOf(m.layout.peekActiveTab(), a).text, "ghp_preview")
				}), frames(5), shot("02-chat-approval-secret"),
				// A dialog in the terminal no hook holds, as a folder's trust.
				do(func() {
					setPreviewApproval(m, nil)
					m.editSession(m.layout.peekActiveTab(), func(s *protocol.SessionInfo) {
						s.Dialog = &protocol.ScreenDialog{Id: "preview", Text: "Accessing workspace:\n/workspace/mako\nQuick safety check: Is this a project you created or one you trust?",
							Options: []string{"No, exit", "Yes, I trust this folder"}}
					})
				}), frames(5), shot("02-chat-dialog"),
				do(func() { m.editSession(m.layout.peekActiveTab(), func(s *protocol.SessionInfo) { s.Dialog = nil }) }),
				do(func() { setPreviewApproval(m, previewApprovals()[0]) }),
				// Tool calls as each tool's view reads them, their folds open.
				do(func() {
					id := m.layout.peekActiveTab()
					chat := m.chatState(id)
					v := signal.Peek(chat.result)
					v.Chat = proto.CloneOf(v.Chat)
					v.Chat.Messages = append(v.Chat.Messages[:4], previewTools()...)
					signal.Set(chat.result, v)
					open := map[string]bool{}
					for _, msg := range v.Chat.Messages {
						open[chatMessageKey(msg)] = msg.GetRole() == "tool"
					}
					signal.Set(chat.tools, open)
				}),
				frames(30), shot("02-chat-tools"),
				do(func() {
					id := m.layout.peekActiveTab()
					m.setChatMode(id, false)
					signal.Set(m.sessions.Sessions, previewStatus(m.sessions.peekList(), id))
				}),
				frames(5), shot("02-terminal-approval"),
				do(func() {
					id := m.layout.peekActiveTab()
					m.sessions.deleteChat(id)
				}),
				// A second session, dragged to the right of the first.
				do(func() {
					s, _ := m.session(m.layout.peekActiveTab())
					m.launch("shell", s.GetNodeId(), s.GetProject())
				}),
				until("a second tab", func() bool { return len(m.layout.peekTabs()) > 1 }),
				do(func() { m.splitTab(m.layout.peekActiveTab(), m.layout.peekFocusGroup(), dropRight) }),
				until("its terminal", func() bool { return slices.Contains(m.sessions.peekAttached(), m.layout.peekActiveTab()) }),
				frames(30), shot("03-split"),
				// The pane in hand marked, as the settings may ask.
				do(func() { signal.Update(m.Prefs, func(p prefs) prefs { p.PaneGlow = true; return p }) }), frames(4), shot("03-split-outline"),
				do(func() { signal.Update(m.Prefs, func(p prefs) prefs { p.PaneGlow = false; return p }) }),
				// The project's files, a folder open and a file previewed.
				do(func() {
					r := signal.Untrack(m.filesRoot)
					dir := joinPath(r.Path, "internal")
					m.toggleDir(fileItem{Key: dirKey(r.Node, dir), Node: r.Node, Path: dir, Dir: true})
					readme := joinPath(r.Path, "README.md")
					m.openPreview(fileItem{Key: dirKey(r.Node, readme), Node: r.Node, Path: readme, Name: "README.md"})
				}),
				until("the preview", func() bool { return !signal.Peek(m.files.Preview).Loading }),
				frames(5), shot("03-files"),
				// Files of a few kinds, each with its type's icon.
				do(func() {
					r := signal.Untrack(m.filesRoot)
					for _, sub := range []string{"internal", "internal/gitops"} {
						dir := joinPath(r.Path, sub)
						m.toggleDir(fileItem{Key: dirKey(r.Node, dir), Node: r.Node, Path: dir, Dir: true})
					}
					signal.Set(m.files.Preview, filePreview{})
				}),
				frames(30), shot("03-file-icons"),
				// README.md opened in a tab of its own.
				do(func() {
					r := signal.Untrack(m.filesRoot)
					readme := joinPath(r.Path, "README.md")
					m.openFile(fileItem{Key: dirKey(r.Node, readme), Node: r.Node, Path: readme, Name: "README.md"})
				}),
				until("the file", func() bool { d, ok := m.doc(m.layout.peekActiveTab()); return ok && !d.Loading }),
				frames(60), shot("03-file-tab"),
				do(m.toggleSelectedPreview), frames(30), shot("03-markdown-preview"),
				do(m.toggleSelectedPreview), do(m.openPalette), frames(10), shot("03-palette"),
				do(func() { signal.Set(m.pickers.PaletteQuery, "side") }), frames(4), shot("03-palette-search"),
				do(func() { signal.Set(m.pickers.PaletteOpen, false); m.openSettings(addonStoresSection) }),
				until("the extension store", func() bool { r := signal.Peek(m.ext.Results); return r.Listings != nil || r.Err != "" }),
				frames(10), shot("03-extensions"),
				do(func() {
					signal.Set(m.settings.Page, "workspace")
					m.setAgentView(func(p *prefs) { p.AgentGroup = agentGroupMachine })
				}), frames(10), shot("03-sidebar-machine"),
				do(func() { m.setAgentView(func(p *prefs) { p.AgentGroup, p.AgentCompact = agentGroupNone, true }) }), frames(4), shot("03-sidebar-compact"),
				do(func() { m.setAgentView(func(p *prefs) { p.AgentGroup, p.AgentCompact = agentGroupFolder, false }) }), frames(2),
				do(func() { m.togglePin(m.sessions.peekList()[0].GetId()) }), frames(4), shot("03-sidebar-pinned"),
				do(func() { m.togglePin(m.sessions.peekList()[0].GetId()) }), frames(2),
				// The right pane's tab dragged over the bottom of the left
				// pane, then let go where nothing takes it.
				do(func() {
					var tab ggui.Found
					for _, f := range p.FindAll(ggui.RoleButton) {
						if f.Label == sessionLabel(&protocol.SessionInfo{Agent: "shell"}) && f.Rect.Origin.Y < headerHeight+tabBarHeight {
							tab = f // the last is the right pane's
						}
					}
					at := tab.Center()
					p.Press(at)
					p.Move(ggui.Pt(at.X-12, at.Y+6))
					to := ggui.Pt(float64(width)*0.33, float64(height)*0.75)
					p.Move(to)
					p.Move(to)
				}),
				frames(2), shot("03-drag"),
				do(func() { p.Release(ggui.Pt(float64(width)/2, headerHeight/2)) }),
				do(func() { signal.Set(m.chrome.DetailTab, gitTab) }), frames(30), shot("03-changes"),
				// The history of a project on this node's own daemon, which
				// another on the mesh may predate.
				do(func() {
					wd, _ := os.Getwd()
					m.launch("shell", m.sessions.selfID(), wd)
					signal.Set(m.chrome.DetailTab, gitTab)
				}),
				until("its session", func() bool {
					s, ok := m.session(m.layout.peekActiveTab())
					return ok && s.GetNodeId() == m.sessions.selfID()
				}),
				until("the history", func() bool {
					dag := findUiNodeSuffix(m.blockTreeFor(gitPluginBlock), "history-dag")
					return dag != nil && len(dag.GetRows()) > 0
				}),
				frames(5), shot("03-history"),
				// The changes folded, the stashes and branches open.
				do(func() {
					scope := signal.Untrack(func() string { return m.resolveActiveScope(protocol.ScopeFolder) })
					tree := m.blockTreeFor(gitPluginBlock, scope)
					for _, key := range []string{"sec-changes-toggle", "sec-stashes-toggle", "sec-branches-toggle"} {
						if n := findUiNodeSuffix(tree, key); n != nil {
							m.blockEvent(gitPluginBlock, scope, n.GetId(), protocol.UiTap, "", nil)
						}
					}
				}),
				frames(5), shot("03-git-sections"),
				do(func() {
					scope := signal.Untrack(func() string { return m.resolveActiveScope(protocol.ScopeFolder) })
					tree := m.blockTreeFor(gitPluginBlock, scope)
					for _, key := range []string{"sec-changes-toggle", "sec-stashes-toggle", "sec-branches-toggle"} {
						if n := findUiNodeSuffix(tree, key); n != nil {
							m.blockEvent(gitPluginBlock, scope, n.GetId(), protocol.UiTap, "", nil)
						}
					}
				}),
				do(func() {
					scope := signal.Untrack(func() string { return m.resolveActiveScope(protocol.ScopeFolder) })
					if dag := findUiNodeSuffix(m.blockTreeFor(gitPluginBlock, scope), "history-dag"); dag != nil && len(dag.GetRows()) > 0 {
						m.blockEvent(gitPluginBlock, scope, dag.GetId(), protocol.UiChange, dag.GetRows()[0].GetId(), nil)
					}
				}),
				until("the commit", func() bool {
					return findUiNodeSuffix(m.blockTreeFor(gitPluginBlock), "cd-files") != nil
				}),
				frames(5), shot("03-commit"),
				// A file of it, its diff in a tab, beside a wider panel.
				do(func() {
					scope := signal.Untrack(func() string { return m.resolveActiveScope(protocol.ScopeFolder) })
					if files := findUiNodeSuffix(m.blockTreeFor(gitPluginBlock, scope), "cd-files"); files != nil && len(files.GetChildren()) > 0 {
						if btn := files.GetChildren()[0]; btn.GetKind() == "button" {
							m.blockEvent(gitPluginBlock, scope, btn.GetId(), protocol.UiTap, "", nil)
						}
					}
					signal.Set(m.chrome.DetailsWidth, 440)
				}),
				until("the diff", func() bool { d, ok := signal.Peek(m.layout.Diffs)[m.layout.peekActiveTab()]; return !ok || !d.Loading }),
				frames(30), shot("03-diff-tab"),
				do(func() { signal.Update(m.Prefs, func(p prefs) prefs { p.DiffSplit = true; return p }) }),
				frames(10), shot("03-diff-split"),
				do(func() { signal.Update(m.Prefs, func(p prefs) prefs { p.DiffSplit = false; return p }) }),
				do(func() {
					signal.Set(m.overlays.SearchQuery, "func")
					m.openSearch()
					m.runSearch()
				}),
				until("the search", func() bool { return !signal.Peek(m.overlays.Search).Loading }),
				frames(5), shot("03-search"),
				do(func() { signal.Set(m.overlays.SearchOpen, false) }),
				do(m.openQuickOpen), do(func() { signal.Set(m.pickers.QuickQuery, "view") }), frames(30), shot("03-quick-open"),
				do(func() { signal.Set(m.pickers.QuickOpen, false); signal.Set(m.chrome.DetailTab, gitTab) }),
				do(func() { signal.Set(m.chrome.DetailsWidth, m.restingSize(layoutdoc.DetailsNode, detailsWidth)) }),
				do(func() { signal.Set(m.chrome.DetailTab, agentsTab) }), frames(2), shot("03-details"),
				do(func() { signal.Set(m.chrome.DetailTab, filesTab); m.openNew("", "") }), frames(2), shot("04-new-session"),
				do(func() { m.closeLaunch(m.layout.peekActiveTab()); m.openSettings("general") }), frames(2), shot("05-settings-general"),
				do(func() { signal.Set(m.settings.Section, "appearance") }), frames(2), shot("06-settings-appearance"),
				do(func() { signal.Set(m.settings.Section, "daemon") }), frames(2), shot("08-settings-daemon"),
				do(func() { signal.Set(m.settings.Section, "agents") }), frames(2), shot("08-settings-agents"),
				do(func() { signal.Set(m.settings.Section, "shortcuts") }), frames(2), shot("09-settings-shortcuts"),
				do(func() { signal.Set(m.settings.Section, addonStoresSection) }), frames(5), shot("09-settings-extensions"),
				do(setTheme("light")), frames(2), shot("10-light-settings"),
				do(func() { signal.Set(m.settings.Page, "workspace") }), frames(10), shot("11-light-session"),
				// Background images under the window and the sessions,
				// then a theme of the user's in its editor, both kept in
				// memory: the themes folder is not touched.
				do(func() {
					_ = writeGradient(window, skin.Hex(0x2563EB), skin.Hex(0xE07070))
					_ = writeGradient(session, skin.Hex(0x35C264), skin.Hex(0xE2B04A))
					signal.Update(m.Prefs, func(p prefs) prefs {
						p.Theme = "dark"
						p.WindowBackdrop = backdrop{Image: window, Opacity: 0.35}
						p.SessionBackdrop = backdrop{Image: session, Opacity: 0.2}
						return p
					})
				}), frames(40), shot("12-backdrop"),
				do(func() {
					pal := skin.Dark
					pal.Name, pal.AccentBright, pal.Sidebar = "Preview", skin.Hex(0xE2B04A), skin.Hex(0x101826)
					signal.Set(m.Themes, map[string]skin.Palette{"Preview": pal})
					signal.Update(m.Prefs, func(p prefs) prefs {
						p.Theme, p.WindowBackdrop, p.SessionBackdrop = "Preview", backdrop{}, backdrop{}
						return p
					})
					signal.Set(m.settings.Page, "settings")
					signal.Set(m.settings.Section, "appearance")
				}), frames(10), shot("13-theme-editor"),
				do(func() {
					signal.Update(m.Prefs, func(p prefs) prefs {
						p.Theme = "dark"
						p.WindowBackdrop = backdrop{Image: window, Opacity: 0.6, Fit: "contain", Position: "bottom-right", Width: 420, MarginX: 24, MarginY: 24}
						return p
					})
				}), frames(40), shot("14-appearance-backdrop"),
				do(func() { signal.Set(m.Prefs, saved); m.reloadThemes() }), frames(2),
			}
			// MAKO_PREVIEW_LAYOUT renders a change of the window layout an
			// agent asks for, as something else drives it: before, while it
			// waits to be allowed, while it waits to be kept, and after;
			// set to "shown", the window as the workspace lays it out.
			if mode := os.Getenv("MAKO_PREVIEW_LAYOUT"); mode != "" {
				steps = layoutPreview(m, mode == "shown", do, frames, shot)
			}
			// MAKO_PREVIEW_PLUGINS names a folder of signals between this
			// and the driver of a plugin, ci-status, in the daemon's
			// plugins folder; see pluginsPreview.
			if sig := os.Getenv("MAKO_PREVIEW_PLUGINS"); sig != "" {
				steps = pluginsPreview(m, "ci-status", func() string { return p.Semantics().String() }, sig, do, frames, shot)
			}
			// MAKO_PREVIEW_DRIVE names a folder of commands from a driver,
			// which brings the daemon to what is to be rendered; see
			// drivePreview.
			if sig := os.Getenv("MAKO_PREVIEW_DRIVE"); sig != "" {
				steps = drivePreview(m, func() *ggui.Probe { return p }, sig, do, frames, shot)
			}
			// MAKO_PREVIEW_STORE names a folder of signals between this and
			// the driver of a registry listing ci-status; see storePreview.
			if sig := os.Getenv("MAKO_PREVIEW_STORE"); sig != "" {
				steps = storePreview(m, "ci-status", func() string { return p.Semantics().String() }, sig, do, frames, shot)
			}
			// MAKO_PREVIEW_AGENTUI names a folder of signals between this
			// and an agent showing UI; see agentUIPreview.
			if sig := os.Getenv("MAKO_PREVIEW_AGENTUI"); sig != "" {
				steps = agentUIPreview(m, func() *ggui.Probe { return p }, sig, do, frames, shot)
			}
			// MAKO_PREVIEW_TEMPLATE names a folder of signals between this
			// and an agent answering //meta; see metaPromptPreview.
			if sig := os.Getenv("MAKO_PREVIEW_TEMPLATE"); sig != "" {
				steps = metaPromptPreview(m, func() *ggui.Probe { return p }, sig, os.Getenv("MAKO_PREVIEW_TEMPLATE_CALL"), do, frames, shot)
			}
			// MAKO_PREVIEW_FORGE names a clone of a repository on a forge,
			// whose forge tab is rendered in place of the rest.
			if dir := os.Getenv("MAKO_PREVIEW_FORGE"); dir != "" {
				steps = forgePreview(m, func() *ggui.Probe { return p }, dir, do, until, frames, shot)
			}
			if mdSrc != "" {
				steps = []previewStep{
					do(setTheme("dark")), frames(200), shot("50-markdown"),
					do(func() {
						if n, ok := p.Semantics().Find(ggui.RoleDisclosure, ""); ok {
							p.Click(n.Rect.Center())
						}
					}), frames(20), shot("51-markdown-details"),
				}
			}
			if browse != "" {
				steps = browserPreview(m, func() *browser { return b }, do, until, frames, shot)
			}
			// MAKO_PREVIEW_TABS names folders, as a path list, whose
			// sessions' and files' tabs share a pane.
			if dirs := os.Getenv("MAKO_PREVIEW_TABS"); dirs != "" {
				steps = tabsPreview(m, func() *ggui.Probe { return p }, filepath.SplitList(dirs), do, until, frames, shot)
			}
			// MAKO_PREVIEW_PDF names a PDF whose tab is rendered in place of
			// the rest.
			if path := os.Getenv("MAKO_PREVIEW_PDF"); path != "" {
				steps = pdfPreviewSteps(m, path, setTheme("dark"), do, until, frames, shot)
			}
			// MAKO_PREVIEW_PICK names a folder the New session dialog's
			// picker starts in.
			if dir := os.Getenv("MAKO_PREVIEW_PICK"); dir != "" {
				steps = []previewStep{
					do(setTheme("dark")),
					until("the daemon", func() bool { return m.sessions.peekConn().OK }),
					do(func() { m.openNew("", dir) }), frames(20), shot("40-new-session"),
					do(func() { m.pickFolder(m.launchShown()) }), until("the picker", func() bool { return signal.Peek(m.Pick.On) }), frames(20), shot("41-pick-folder"),
				}
			}
			if chatOnly {
				tap := func(prefix string) previewStep {
					return do(func() {
						for _, f := range p.FindAll(ggui.RoleButton) {
							if strings.HasPrefix(f.Label, prefix) {
								p.Click(f.Center())
								return
							}
						}
					})
				}
				steps = []previewStep{
					do(setTheme("dark")), frames(5), shot("chat-worklog"),
					tap("Edit  "), frames(3), tap("Grep  model"), frames(3), tap("Bash  "), frames(8), shot("chat-worklog-open"),
					tap("Bash  "), tap("Bash  sed"), frames(8), shot("chat-code"),
					do(setTheme("light")), frames(5), shot("chat-worklog-light"),
					do(setTheme("dark")), do(func() { m.openThread("preview", "peer-codex") }), frames(8),
					do(func() {
						signal.Set(m.chatState("preview").thread.messages, []*protocol.AgentMessage{
							{Id: 9, FromSessionId: "user", ToSessionId: "peer-codex", Text: "Read the port from the env first.", State: "pending"},
						})
					}), frames(5), shot("chat-thread"),
					do(func() {
						signal.Set(m.chatState("preview").thread.peer, "")
						signal.Set(m.chatState("preview").sonarOpen, true)
					}), frames(8), shot("chat-sonar"),
					do(func() { signal.Set(m.chatState("preview").sonar.selected, "agent:peer-codex") }), do(func() { signal.Set(m.chatState("preview").sonar.view, sonarAll) }), frames(5), shot("chat-sonar-pick"),
				}
			}
			if annotatePath != "" {
				steps = annotateSteps(m, annotateState, func() *ggui.Probe { return p }, annotatePath, dir, do, frames, shot, setTheme)
			}
			if railOnly && !sidebarOnly && !settingsOnly && !chatOnly && annotatePath == "" {
				tick := func(i int) ggui.Point {
					return ggui.Pt(10, (float64(height)-rail.gap*float64(len(signal.Peek(rail.prompts))))/2+rail.gap*(float64(i)+0.5))
				}
				steps = []previewStep{
					do(setTheme("dark")), frames(5),
					do(func() { rail.find.jumpTo(signal.Peek(rail.prompts)[12].Key) }), frames(10), shot("rail"),
					do(func() { p.Move(tick(15)) }), frames(5), do(func() { p.Move(tick(16)) }), frames(5),
					do(func() { p.Move(tick(17)) }), frames(10), shot("rail-hover"),
				}
			}
			if sidebarOnly {
				steps = []previewStep{
					do(setTheme("dark")), frames(5), shot("sidebar"),
					do(func() { m.post = func(fn func()) { p.Post(fn) }; chatSearchPreview(m) }), frames(5), shot("sidebar-search-empty"),
					do(func() { signal.Set(m.chatSearch.query, "range"); m.chatSearch.changed() }), frames(15), shot("sidebar-search"),
					do(setTheme("light")), frames(5), shot("sidebar-search-light"),
					do(m.chatSearch.hide), do(setTheme("dark")), frames(5),
					do(func() { m.setScope(scopeKey{Section: "xxgg"}) }), frames(5), shot("sidebar-project"),
					do(func() { m.togglePinScope(scopeKey{Section: "xxgg"}) }), frames(5), shot("sidebar-pinned-project"),
					do(func() { m.togglePinScope(scopeKey{Section: "xxgg"}) }),
					do(func() { m.setAgentView(func(p *prefs) { p.AgentGroup = agentGroupMachine }) }), frames(5), shot("sidebar-machine"),
					do(func() { m.setAgentView(func(p *prefs) { p.AgentGroup, p.AgentCompact = agentGroupNone, true }) }), frames(5), shot("sidebar-compact"),
					do(setTheme("light")), frames(5), shot("sidebar-light"),
					do(func() { m.setSpace(1) }), frames(5), shot("sidebar-space-light"),
					do(func() { m.foldTeam("0b14e2aa00000000", true) }), frames(5), shot("sidebar-team-folded-light"),
					do(setTheme("dark")), frames(5), shot("sidebar-team-folded"),
					do(func() { m.foldTeam("0b14e2aa00000000", false) }), frames(5), shot("sidebar-space"),
					do(func() { m.setSpace(2) }), frames(5), shot("sidebar-space-default"),
				}
			}
			if settingsOnly {
				// In the theme and the language its settings have.
				steps = []previewStep{do(setTheme(saved.Theme))}
				for _, w := range settingsPreviewWidths(width) {
					steps = append(steps, do(func() { p.Resize(ggui.Sz(float64(w), float64(height))); img = ggfx.NewImage(w, height) }))
					for _, g := range settingsNav {
						for _, p := range g.pages {
							for _, s := range p.sections {
								steps = append(steps, do(func() { m.settings.show(s.id, "") }), frames(3), shot(fmt.Sprintf("settings-%d-%s", w, s.id)))
							}
						}
					}
				}
				// A search, and the setting it leads to, marked.
				steps = append(steps,
					do(func() { p.Resize(ggui.Sz(float64(width), 1000)); img = ggfx.NewImage(width, 1000) }),
					do(func() { signal.Set(m.settings.Query, "font") }), frames(3), shot("settings-search"),
					do(func() { m.settings.show("terminal", "Terminal font") }), frames(6), shot("settings-search-found"),
				)
				// The add-ons, as they are with some installed and found.
				steps = append(steps, do(func() { previewAddons(m) }))
				for _, id := range []string{pluginsSection, addonStoresSection, addonSourcesSection} {
					steps = append(steps, do(func() { m.settings.show(id, "") }), frames(3), shot("settings-addons-"+id))
				}
				// A profile, if there is one, beside its agent's list.
				if i := slices.IndexFunc(signal.Peek(m.settings.AgentDraft), func(r agentDraft) bool { return r.IsProfile }); i >= 0 {
					target := signal.Peek(m.settings.AgentDraft)[i].target()
					steps = append(steps, do(func() { m.settings.show("agents", "") }), frames(3), do(func() { p.Tap(Tf("%s settings", target)) }), frames(3), shot("settings-agents-profile"))
				}
			}
			if agentsOnly {
				steps = []previewStep{
					do(setTheme(saved.Theme)), frames(3), shot("agents-panel"),
					do(func() { p.Tap(Tf("Filter messages for %s", "Coordinator")) }), frames(3), shot("agents-panel-filtered"),
					do(func() { p.Resize(ggui.Sz(260, float64(height))); img = ggfx.NewImage(260, height) }), frames(3), shot("agents-panel-narrow"),
				}
			}
		case ggwd.FrameEvent:
			p.Frame()
			if len(steps) == 0 {
				if audit != nil {
					if err := audit.write(); err != nil {
						return err
					}
				}
				m.shutdown()
				p.Close()
				return ggwd.Termination
			}
			done, err := steps[0]()
			if err != nil {
				m.shutdown()
				p.Close()
				return err
			}
			if done {
				steps = steps[1:]
			}
			window.RequestFrame()
		}
		return nil
	}), nil, nil)
}

// layoutPreview renders the window as an agent's change of its layout
// goes through, waiting up to two minutes for each phase.
func layoutPreview(m *model, shown bool, do func(func()) previewStep, frames func(int) previewStep, shot func(string) previewStep) []previewStep {
	waitFor := func(what string, cond func() bool) previewStep {
		var since time.Time
		return func() (bool, error) {
			if since.IsZero() {
				since = time.Now()
			}
			if cond() {
				return true, nil
			}
			if time.Since(since) > 2*time.Minute {
				return false, fmt.Errorf("preview: timed out waiting for %s", what)
			}
			return false, nil
		}
	}
	phase := func(p string) func() bool { return func() bool { return m.layout.peekStage().GetPhase() == p } }
	if shown {
		return []previewStep{
			do(func() { signal.Update(m.Prefs, func(p prefs) prefs { p.Theme = "dark"; return p }) }),
			waitFor("the workspace", func() bool { return m.ws.state != nil }),
			frames(30), shot("74-layout-shown"),
		}
	}
	return []previewStep{
		do(func() { signal.Update(m.Prefs, func(p prefs) prefs { p.Theme = "dark"; return p }) }),
		waitFor("the daemon", func() bool { return m.sessions.peekConn().OK }),
		frames(20), shot("70-layout-before"),
		waitFor("a change to allow", phase(protocol.LayoutApprove)), frames(20), shot("71-layout-approve"),
		waitFor("a change to keep", phase(protocol.LayoutKeep)), frames(20), shot("72-layout-keep"),
		waitFor("the change answered", func() bool { return m.layout.peekStage() == nil }), frames(30), shot("73-layout-after"),
	}
}

// forgePreview renders the source control tab of the repository cloned in
// dir: its changes, history, pull requests, a pull request in full, its
// issues, Actions, and the new pull request dialog. The tab is a plugin's
// block, which reads the forge as it pleases: each view is given time.
func forgePreview(m *model, probe func() *ggui.Probe, dir string, do func(func()) previewStep, until func(string, func() bool) previewStep,
	frames func(int) previewStep, shot func(string) previewStep) []previewStep {
	root := func() fileRoot { return fileRoot{Node: m.sessions.selfID(), Path: dir} }
	view := func(what, name string) []previewStep {
		return []previewStep{do(func() { m.openSourceControl(root(), what) }), frames(240), shot(name)}
	}
	steps := []previewStep{
		do(func() { signal.Update(m.Prefs, func(p prefs) prefs { p.Theme = "dark"; return p }) }),
		until("the daemon", func() bool { return m.sessions.peekConn().OK || m.sessions.peekConn().Err != "" }),
		do(func() {
			m.launch("shell", m.sessions.selfID(), dir)
			// MAKO_PREVIEW_FORGE_WIDTH is how wide the tab's panel is.
			width := 420.0
			if w, err := strconv.ParseFloat(os.Getenv("MAKO_PREVIEW_FORGE_WIDTH"), 64); err == nil && w >= 280 && w <= 1200 {
				width = w
			}
			signal.Set(m.chrome.DetailsWidth, width)
			signal.Set(m.chrome.DetailTab, gitTab)
		}),
		until("its session", func() bool { s, ok := m.session(m.layout.peekActiveTab()); return ok && s.GetProject() == dir }),
	}
	// MAKO_PREVIEW_FORGE_FOLDERS names more folders, split by the path
	// list separator, of a project the repository is one folder of.
	if more := filepath.SplitList(os.Getenv("MAKO_PREVIEW_FORGE_FOLDERS")); len(more) > 0 {
		steps = append(steps[:2:2], append([]previewStep{do(func() {
			self := m.sessions.selfID()
			p := project{ID: "preview-forge", Name: "forge"}
			for _, d := range append([]string{dir}, more...) {
				p.Roots = append(p.Roots, projectRoot{Locations: []fileRoot{{Node: self, Path: d}}})
			}
			signal.Update(m.Spaces, func(l spaceList) spaceList { l.Projects = setProject(l.Projects, p); return l })
		}), frames(30)}, steps[2:]...)...)
	}
	steps = append(steps, view("view:changes", "20-source-changes")...)
	steps = append(steps, view("view:history", "21-source-history")...)
	// MAKO_PREVIEW_FORGE_COMMIT names a commit, by its whole hash, shown
	// open in the history.
	if hash := os.Getenv("MAKO_PREVIEW_FORGE_COMMIT"); hash != "" {
		steps = append(steps, view("commit:"+hash, "21-source-history-commit")...)
	}
	steps = append(steps, view("view:prs", "22-source-prs")...)
	// MAKO_PREVIEW_FORGE_PR names the pull request shown in full; the
	// branch's by default.
	steps = append(steps, view("pr:"+cmp.Or(os.Getenv("MAKO_PREVIEW_FORGE_PR"), "0"), "23-source-pr")...)
	steps = append(steps, view("view:issues", "24-source-issues")...)
	steps = append(steps, view("view:actions", "25-source-actions")...)
	// MAKO_PREVIEW_FORGE_RUN names a run, by its ID, shown in full.
	if run := os.Getenv("MAKO_PREVIEW_FORGE_RUN"); run != "" {
		steps = append(steps, view("run:"+run, "29-source-run")...)
	}
	if more := filepath.SplitList(os.Getenv("MAKO_PREVIEW_FORGE_FOLDERS")); len(more) > 0 {
		// The folder's menu open, the project's folders in it; another
		// picked, and the first again.
		steps = append(steps, view("view:changes", "27-source-folders")[:2]...)
		tap := func(label string) previewStep {
			return do(func() {
				// The panel's, rightmost of those named so.
				var at *ggui.Found
				for _, f := range probe().FindAll("") {
					if f.Label == label && (at == nil || f.Rect.Origin.X > at.Rect.Origin.X) {
						at = &f
					}
				}
				if at != nil {
					probe().Click(at.Center())
				}
			})
		}
		other := filepath.Base(more[0])
		steps = append(steps, tap(filepath.Base(dir)), frames(30), shot("27-source-folders"),
			tap(other), frames(240), shot("28-source-other-folder"),
			tap(other), frames(30), tap(filepath.Base(dir)), frames(240))
	}
	return append(steps, view("create_pr", "26-source-new-pr")...)
}

// tabsPreview renders a pane's tabs of a project merged of the folders
// dirs, kept together by folder: a session in each folder, and a second
// in the first, then a file of the last previewed and one of the first
// opened.
func tabsPreview(m *model, p func() *ggui.Probe, dirs []string, do func(func()) previewStep, until func(string, func() bool) previewStep,
	frames func(int) previewStep, shot func(string) previewStep) []previewStep {
	steps := []previewStep{
		do(func() { signal.Update(m.Prefs, func(p prefs) prefs { p.Theme = "dark"; return p }) }),
		until("the daemon", func() bool { return m.sessions.peekConn().OK || m.sessions.peekConn().Err != "" }),
		do(func() {
			self := m.sessions.selfID()
			p := project{ID: "preview-merged", Name: "merged"}
			for _, dir := range dirs {
				p.Roots = append(p.Roots, projectRoot{Locations: []fileRoot{{Node: self, Path: dir}}})
			}
			signal.Update(m.Spaces, func(l spaceList) spaceList { l.Projects = setProject(l.Projects, p); return l })
		}),
	}
	launch := func(dir string, n int) []previewStep {
		return []previewStep{
			do(func() { m.launch("shell", m.sessions.selfID(), dir) }),
			until("its session", func() bool { return len(m.layout.peekTabs()) >= n }),
			frames(10),
		}
	}
	for i, dir := range dirs {
		steps = append(steps, launch(dir, i+1)...)
	}
	steps = append(steps, launch(dirs[0], len(dirs)+1)...)
	file := func(dir, name string) fileItem {
		self := m.sessions.selfID()
		path := joinPath(dir, name)
		return fileItem{Key: dirKey(self, path), Node: self, Path: path, Name: name}
	}
	return append(steps,
		frames(20), shot("60-tabs"),
		do(func() { m.previewFile(file(dirs[len(dirs)-1], "README.md")) }),
		frames(30), shot("61-tabs-preview"),
		do(func() { m.openFile(file(dirs[0], "README.md")) }),
		frames(30), shot("62-tabs-file"),
		// The pointer over a tab not shown: tinted, its close button out.
		do(func() {
			// The sidebar names sessions too: the tab is the one in a bar.
			for _, f := range p().FindAll("") {
				if f.Label == "shell" && f.Rect.Origin.Y < 2*tabBarHeight && f.Rect.Origin.X > sidebarWidth {
					p().Move(f.Center())
					break
				}
			}
		}), frames(5), shot("62-tabs-hover"),
		do(func() { p().Move(ggui.Pt(600, 500)) }),
		// The palette, its commands' English names after them, and found
		// as typed with the input method left on Korean.
		do(m.openPalette), frames(10), shot("63-palette"),
		do(func() { signal.Set(m.pickers.PaletteQuery, "ㄴㄷㅅ샤") }), frames(5), shot("64-palette-as-typed"),
	)
}

// browserPreview renders a node's file browser: a folder, one open in it,
// a copy under way and done, and the rename prompt.
func browserPreview(m *model, b func() *browser, do func(func()) previewStep, until func(string, func() bool) previewStep,
	frames func(int) previewStep, shot func(string) previewStep) []previewStep {
	rows := func() []fileItem { return m.children(dirItem("", signal.Peek(b().Path))) }
	read := func() bool { r := rows(); return len(r) > 0 && !r[0].Stub }
	firstDir := func() (fileItem, bool) {
		for _, it := range rows() {
			if it.Dir {
				return it, true
			}
		}
		return fileItem{}, false
	}
	return []previewStep{
		do(func() { signal.Update(m.Prefs, func(p prefs) prefs { p.Theme = "dark"; return p }) }),
		until("the folder", read), frames(5), shot("30-browser"),
		do(func() {
			if it, ok := firstDir(); ok {
				signal.Set(b().Open, map[string]bool{it.Key: true})
				m.loadDir(it.Node, it.Path, false)
				signal.Set(b().Sel, it.Key)
			}
		}),
		frames(30), shot("31-browser-open"),
		do(func() { signal.Set(b().Sort, browserSort{By: sortSize, Desc: true}); signal.Set(b().Query, "go") }), frames(5), shot("31-browser-sorted"),
		do(func() { signal.Set(b().Query, "no such file") }), frames(5), shot("31-browser-filtered-out"),
		do(func() { signal.Set(b().Sort, browserSort{}); signal.Set(b().Query, "") }),
		do(func() { signal.Set(b().Busy, Tf("Uploading %s", "build.zip")+" · 12.4 MB / 48.0 MB") }), frames(3), shot("32-browser-busy"),
		do(func() { signal.Set(b().Busy, ""); b().say(Tf("Downloaded to %s.", "~/Downloads/build.zip"), "/tmp") }), frames(3), shot("33-browser-done"),
		do(func() {
			if r := rows(); len(r) > 0 {
				b().askFile(protocol.FileRename, r[len(r)-1])
			}
		}), frames(10), shot("34-browser-rename"),
	}
}

// previewStatus has the session id ask for an approval, and the others
// show the states their agents can be in, for the preview.
func previewStatus(sessions []*protocol.SessionInfo, id string) []*protocol.SessionInfo {
	out := make([]*protocol.SessionInfo, len(sessions))
	for i, s := range sessions {
		out[i] = proto.CloneOf(s) // the listing held is shared
	}
	states := []protocol.AgentStatus{protocol.AgentWorking, protocol.AgentDone, protocol.AgentIdle}
	n := 0
	for i := range out {
		out[i].State = protocol.StateRunning
		if out[i].GetId() == id {
			out[i].Status = protocol.AgentWaiting
			out[i].Approval = previewApprovals()[0]
			out[i].Controls = &protocol.AgentControls{Modes: []string{"default", "acceptEdits", "plan", "auto"},
				Models: []string{"opus", "sonnet", "haiku"}, Efforts: []string{"low", "medium", "high"}}
			continue
		}
		out[i].Status = states[n%len(states)]
		n++
	}
	return out
}

// previewApprovals are approvals of the kinds a card shows its own way: a
// command offered a rule, an edit offered a mode, a plan.
func previewApprovals() []*protocol.Approval {
	return []*protocol.Approval{
		{Id: "preview", Tool: "Bash", Kind: protocol.ToolShell, Detail: "rm -rf build && go build ./...",
			Input:   "{\n  \"command\": \"rm -rf build && go build ./...\",\n  \"description\": \"Rebuild from scratch\"\n}",
			Options: []*protocol.ApprovalOption{{Id: "0", Rules: []string{"Bash(go build *)"}}}},
		{Id: "preview-edit", Tool: "Edit", Kind: protocol.ToolEdit, Detail: "internal/gui/approval.go",
			Input:   `{"new": "func approvalCard(m *model, id string) ggui.Widget {\n\treturn planCard(m, id)\n}", "old": "func approvalCard(m *model, id string) ggui.Widget {\n\treturn nil\n}", "path": "internal/gui/approval.go"}`,
			Options: []*protocol.ApprovalOption{{Id: "0", Mode: "acceptEdits"}}},
		{Id: "preview-plan", Tool: "ExitPlanMode", Kind: protocol.ToolExitPlan, Detail: "Plan: Show plans in the window",
			Input:   `{"plan": "# Plan: Show plans in the window\n\n## Context\nA plan Claude puts to the user shows only its first line.\n\n## Steps\n1. Read ExitPlanMode as a kind of its own.\n2. Render the plan as **Markdown** in its approval card.\n3. Offer the modes the work goes on in."}`,
			Options: []*protocol.ApprovalOption{{Id: "auto", Mode: "auto"}, {Id: "acceptEdits", Mode: "acceptEdits"}, {Id: "default", Mode: "default"}}},
	}
}

// previewSecretApproval is a secret asked for, as request_secret asks.
func previewSecretApproval() *protocol.Approval {
	key, _ := secretseal.NewKey()
	return &protocol.Approval{Id: "preview-secret", Tool: "request_secret", Kind: protocol.ToolSecret, Detail: "GitHub token",
		SecretPub: key.PublicKey().Bytes(),
		Input: `{"name": "GitHub token", "prompt": "To push the v0.9.0 tag and open the release.\nA fine-grained token with contents: write.", "env": "GITHUB_TOKEN",` +
			` "node_name": "studio", "session_name": "release", "agent": "claude", "project": "/workspace/mako", "sandboxed": true, "ttl_seconds": 300, "single_use": false}`}
}

// setPreviewApproval puts a in place of the selected session's approval.
func setPreviewApproval(m *model, a *protocol.Approval) {
	id := m.layout.peekActiveTab()
	m.editSession(id, func(s *protocol.SessionInfo) { s.Approval = a })
}

// previewStep runs on a frame and reports whether it is finished.
type previewStep func() (done bool, err error)

// previewTools are tool calls of the kinds the chat reads, as Claude Code
// and Codex write them.
func previewTools() []*protocol.ChatMessage {
	return []*protocol.ChatMessage{
		{Role: "tool", Id: "t1", Tool: "Bash", Detail: "go test ./internal/gui", Text: `{"command": "go test ./internal/gui", "description": "Run the GUI tests"}`,
			Result: "ok  \tgithub.com/ironpark/mako/internal/gui\t7.450s\n"},
		{Role: "tool", Id: "t2", Tool: "Edit", Detail: "internal/gui/view.go", Text: `{"file_path": "internal/gui/view.go", "old_string": "\tsidebarWidth = 272\n\tdetailsWidth = 320", "new_string": "\tsidebarWidth = 272 // until dragged\n\tdetailsWidth = 320"}`},
		{Role: "tool", Id: "t3", Tool: "TodoWrite", Kind: protocol.ToolTodo, Text: `{"items": [{"text": "Resize the sidebar", "status": "completed"}, {"text": "Fold sidebar groups", "status": "in_progress"}, {"text": "Render tool calls", "status": "pending"}]}`},
		{Role: "tool", Id: "t4", Tool: "exec_command", Detail: "git status --short", Text: `{"cmd": "git status --short", "workdir": "/Users/me/mako"}`,
			Result: "Chunk ID: 1\nWall time: 0.1 seconds\nProcess exited with code 0\nOutput:\n M internal/gui/view.go\n?? internal/gui/toolview.go\n"},
		{Role: "tool", Id: "t5", Tool: "apply_patch", Text: "*** Begin Patch\n*** Update File: internal/gui/prefs.go\n@@ type prefs struct {\n-\tDetailsWidth float64\n+\tSidebarWidth float64\n+\tDetailsWidth float64\n*** End Patch"},
	}
}

func projectAgentsPreviewData(root fileRoot) *protocol.ProjectAgents {
	return &protocol.ProjectAgents{Project: root.Path,
		Agents: []*protocol.ProjectAgent{
			{Session: &protocol.SessionInfo{Id: "coordinator", NodeId: root.Node, Project: root.Path, Name: "Coordinator", Agent: "claude", State: protocol.StateRunning, Status: protocol.AgentWorking}, Messaging: true},
			{Session: &protocol.SessionInfo{Id: "reviewer", NodeId: root.Node, Project: root.Path, Name: "Reviewer", Agent: "codex", State: protocol.StateRunning, Status: protocol.AgentWaiting}, ParentSessionId: "coordinator", Messaging: true, PendingMessages: 1},
			{Session: &protocol.SessionInfo{Id: "builder", NodeId: root.Node, Project: root.Path, Name: "Builder", Agent: "claude", State: protocol.StateRunning, Status: protocol.AgentDone}, ParentSessionId: "coordinator", Messaging: true},
		},
		Messages: []*protocol.AgentMessage{
			{Id: 1, FromSessionId: "coordinator", ToSessionId: "reviewer", Text: "Review cancellation", State: "pending", CreatedAt: protocol.Time(time.Now())},
			{Id: 2, FromSessionId: "coordinator", ToSessionId: "builder", Text: "Build passed", State: "acknowledged", CreatedAt: protocol.Time(time.Now())},
			{Id: 3, FromSessionId: "builder", ToSessionId: "coordinator", Text: "The GUI and daemon packages build and their tests pass.\nThe one flaky test left is the tunnel's, which times out under -race.", State: "delivered", CreatedAt: protocol.Time(time.Now())},
			{Id: 4, FromSessionId: "reviewer", ToSessionId: "coordinator", Text: "On it", State: "delivered", CreatedAt: protocol.Time(time.Now())},
		},
	}
}

// railPreview is a long conversation's feed with its turn rail, for
// MAKO_PREVIEW_RAIL.
func railPreview(m *model) (ggui.Widget, *turnRail) {
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "preview", Agent: "claude", Project: "/workspace/mako"}})
	state := m.chatState("preview")
	var messages []*protocol.ChatMessage
	for i := range 30 {
		messages = append(messages,
			&protocol.ChatMessage{Role: "user", Id: fmt.Sprintf("u%d", i), Text: fmt.Sprintf("C%d를 완료하려면?", i)},
			&protocol.ChatMessage{Role: "assistant", Id: fmt.Sprintf("a%d", i), Text: fmt.Sprintf(
				"현재 남은 항목은 **C5.%d 원격 CI**, **C6.1 전체 검증**, **C6.7 종료 판정**입니다. 기능 수정과 로컬 build/check는 통과했습니다.\n\n- 대상 브랜치는 main입니다.\n- 전체 검증은 CI에서 다시 돕니다.\n- 바이너리는 릴리스에 올립니다.", i)})
	}
	turns := ggui.State(chatTurns(messages, nil))
	scroll := &widget.ScrollController{}
	find := &chatFinder{turns: turns, scroll: scroll, marks: map[string]rowMark{}}
	rail := newTurnRail(m, find, turns)
	scrolling, feed := chatFeed(m, "preview", state, turns, widget.EmptyBox(), nil, find)
	scrolling.Controller(scroll)
	return widget.Box(widget.Stack(feed, surface.Widget(rail), surface.Widget(&afterPaint{fn: find.painted})).Expand()).Fill(skin.Surface0), rail
}

// chatSearchPreview opens the sidebar's search over conversations of its own.
func chatSearchPreview(m *model) {
	signal.Update(m.sessions.Sessions, func(list []*protocol.SessionInfo) []*protocol.SessionInfo {
		list = slices.Clone(list)
		for i, s := range list {
			list[i] = proto.CloneOf(s)
			list[i].Caps |= protocol.CapChat
		}
		return list
	})
	m.chatSearch.read = func(_ context.Context, req *protocol.ReadChat, done func(*protocol.Chat, error)) {
		chat := &protocol.Chat{Supported: true, Conversation: req.GetSessionId(), Digest: 1}
		if req.GetSessionId()[0] == '5' {
			at := time.Now().Add(-40 * time.Minute).UnixMilli()
			for i, text := range []string{
				"The range drawer should close when I tap outside it.",
				"Done. The range drawer now closes on a tap outside.",
				"I found the bug: when the list is shorter than the window, the visible range is computed before the layout, so the last rows stay blank.\n\nI moved it after the layout.",
				"Can the range also be typed in?",
				"Yes, the range has a text field now.",
			} {
				chat.Messages = append(chat.Messages, &protocol.ChatMessage{Role: pick(i%3 == 0, "user", "assistant"), Text: text, At: at + int64(i)*60000})
			}
		}
		done(chat, nil)
	}
	m.chatSearch.show()
}

// sidebarPreview gives the sidebar a mesh of four machines, a project of
// four repositories and a few of one, and sessions across them, for
// MAKO_PREVIEW_SIDEBAR.
func sidebarPreview(m *model) {
	self := &protocol.Node{Id: "studio", Name: "MacStudio.local", Os: "darwin", Source: "self"}
	nodes := []*protocol.Node{self,
		{Id: "air", Name: "MacBook-Air", Os: "darwin", Source: "mesh"},
		{Id: "box", Name: "build-box", Os: "linux", Source: "mesh"},
		{Id: "desk", Name: "desktop", Os: "windows", Source: "mesh"},
	}
	signal.Set(m.sessions.Nodes, nodes)
	m.sessions.setConnected(self)
	root := func(name string) projectRoot {
		return projectRoot{Remote: "github.com/xxgg/" + name, Owner: "github.com/xxgg", Locations: []fileRoot{{Node: "studio", Path: "/w/" + name}}}
	}
	signal.Set(m.Spaces, spaceList{Default: "side", Spaces: []space{
		{ID: "work", Name: "Work", Color: "blue", Owners: []string{"github.com/xxgg"}},
		{ID: "side", Name: "Side projects", Color: "green"},
	}, Projects: []project{{ID: "xxgg", Name: "XXGG/MAKO", Roots: []projectRoot{root("mako"), root("ggui"), root("ggfx"), root("ggwd")}}}})
	type row struct{ id, node, dir, agent, title, status, branch string }
	rows := []row{
		{"50518a4e", "studio", "/w/mako", "claude", "메모리 개선", "", "main"},
		{"a6660693", "studio", "/w/mako", "claude", "프롬프트 템플릿 인자 및 자동완성", protocol.AgentDone, "main"},
		{"5d09dc58", "box", "/w/ggui", "codex", "range-drawer", "", "ci/release"},
		{"9593a6cb", "studio", "/w/ggui", "claude", "Ggui 루트 Go 파일 구조", protocol.AgentWorking, "main"},
		{"31d6d43d", "studio", "/w/ggui", "claude", "claude", protocol.AgentWaiting, "main"},
		{"6a3b0c59", "air", "/w/ggui", "codex", "code-trace", "", "main"},
		{"e81f22c0", "box", "/w/mako", "codex", "Linux 패키징", protocol.AgentWorking, "ci/release"},
		{"4d2a9b17", "air", "/w/ggwd", "claude", "Wayland 입력 메서드", protocol.AgentWaiting, "main"},
		{"19c675d2", "studio", "/w/ggfx", "claude", "gogpu/naga 의존성 업데이트", "", "main"},
		{"6f0e3d21", "desk", "/w/ggwd", "codex", "Windows IME 조합 창 위치", protocol.AgentWorking, "windows-ime"},
		{"0b14e2aa", "studio", "/w/acp-go", "claude", "ACP 핸드셰이크 정리", "", "main"},
		{"7e01c9d3", "studio", "/w/gostty", "claude", "키 인코딩 회귀 수정", "", "main"},
		{"aa31b7e2", "studio", "/w/qngg", "claude", "렌더 루프 프로파일링", protocol.AgentWorking, "main"},
	}
	var sessions []*protocol.SessionInfo
	titles := map[string]string{}
	printed := map[string]time.Time{}
	now := time.Now().Truncate(time.Minute)
	for i, r := range rows {
		owner, remote := "", ""
		if slices.Contains([]string{"/w/mako", "/w/ggui", "/w/ggfx", "/w/ggwd"}, r.dir) {
			owner, remote = "github.com/xxgg", "github.com/xxgg/"+projectName(r.dir)
		}
		sessions = append(sessions, &protocol.SessionInfo{Id: r.id + "00000000", NodeId: r.node, Project: r.dir, Repo: r.dir, Owner: owner, Remote: remote,
			Agent: r.agent, State: protocol.StateRunning, Status: r.status, Branch: r.branch})
		if r.status != "" {
			sessions[i].JobProgress = &protocol.JobProgress{Done: uint32(1 + i%4), Total: 4, At: protocol.Time(now), LeftMs: (time.Duration(4+i*9) * time.Minute).Milliseconds()}
		}
		if lead := map[string]string{"7e01c9d3": "0b14e2aa", "aa31b7e2": "0b14e2aa"}[r.id]; lead != "" {
			sessions[i].ParentSessionId = lead + "00000000"
		}
		titles[r.id+"00000000"] = r.title
		printed[r.id+"00000000"] = now.Add(-time.Duration(i*i*17) * time.Minute)
	}
	m.sessions.noteJobs(sessions, now)
	signal.Set(m.sessions.Sessions, sessions)
	signal.Set(m.sessions.Titles, titles)
	signal.Set(m.sessions.Printed, printed)
	signal.Update(m.Spaces, func(l spaceList) spaceList {
		l.Pinned = []string{"9593a6cb00000000"}
		l.PinnedProjects = []scopeKey{{Section: "xxgg", Root: "github.com/xxgg/ggui"}}
		return l
	})
}

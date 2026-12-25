package gui

import (
	"image/color"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// settleClosed runs a closed-state frame + input dispatch so ggui's FocusTrap
// observes the dialog closing before the same test opens it again.
func settleClosed(p *ggui.Probe) {
	p.Advance(2 * motionDuration)
	p.Move(ggui.Pt(0, 0))
}

func TestConfirmDialogKeyboardNav(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")

	confirmed := 0
	bgClicks := 0
	open := func() {
		m.askConfirm(confirmation{
			Title:  "Kill session?",
			Body:   "Running work will stop.",
			Action: "Kill",
			Run:    func() { confirmed++ },
		})
	}

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Stack(
			widget.Column(
				ui.Button("Open confirm", signal.Action(open)),
				ui.Button("Background", func(ggui.UI) { bgClicks++ }),
			).Gap(8),
			confirmDialog(m),
		).Expand()
	}, ggui.Sz(640, 480))
	defer p.Close()
	p.Frame()

	// Open via keyboard on the opener button so focus-return is exercised too.
	p.Type(ggui.Mods{}, ggui.KeyTab, ggui.KeyEnter)
	if signal.Peek(m.overlays.Confirmation).Title == "" {
		t.Fatal("confirm dialog did not open")
	}

	// Default focus is on Cancel (safe default); Enter cancels without confirming.
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	if signal.Peek(m.overlays.Confirmation).Title != "" || confirmed != 0 {
		t.Fatalf("Enter on initial focus: title=%q confirmed=%d, want closed and 0", signal.Peek(m.overlays.Confirmation).Title, confirmed)
	}

	// Focus returned to the opener button, so Enter re-opens the dialog.
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	if signal.Peek(m.overlays.Confirmation).Title == "" {
		t.Fatal("focus did not return to opener after confirmDialog closed")
	}

	// ArrowRight moves from Cancel -> Kill; Enter confirms and closes.
	p.Type(ggui.Mods{}, ggui.KeyArrowRight, ggui.KeyEnter)
	if signal.Peek(m.overlays.Confirmation).Title != "" || confirmed != 1 {
		t.Fatalf("ArrowRight+Enter: title=%q confirmed=%d, want closed and 1", signal.Peek(m.overlays.Confirmation).Title, confirmed)
	}

	// ArrowRight -> ArrowLeft moves to Kill and back to Cancel; Space cancels.
	settleClosed(p)
	open()
	p.Type(ggui.Mods{}, ggui.KeyArrowRight, ggui.KeyArrowLeft, ggui.KeySpace)
	if signal.Peek(m.overlays.Confirmation).Title != "" || confirmed != 1 {
		t.Fatalf("ArrowRight+ArrowLeft+Space: title=%q confirmed=%d, want closed and 1", signal.Peek(m.overlays.Confirmation).Title, confirmed)
	}

	// Tab + Space confirms; focus stays trapped (Tab never escapes to Background).
	settleClosed(p)
	open()
	p.Type(ggui.Mods{}, ggui.KeyTab, ggui.KeyTab, ggui.KeyTab, ggui.KeySpace)
	if signal.Peek(m.overlays.Confirmation).Title != "" || confirmed != 2 {
		t.Fatalf("Tab cycle + Space: title=%q confirmed=%d, want closed and 2", signal.Peek(m.overlays.Confirmation).Title, confirmed)
	}
	if bgClicks != 0 {
		t.Fatalf("background button received %d clicks while dialog was open", bgClicks)
	}

	// Shift+Tab wraps from Cancel to Kill; Space confirms.
	settleClosed(p)
	open()
	p.Type(ggui.Mods{Shift: true}, ggui.KeyTab)
	p.Type(ggui.Mods{}, ggui.KeySpace)
	if signal.Peek(m.overlays.Confirmation).Title != "" || confirmed != 3 {
		t.Fatalf("Shift+Tab + Space: title=%q confirmed=%d, want closed and 3", signal.Peek(m.overlays.Confirmation).Title, confirmed)
	}

	// Scrim click must NOT dismiss AlertDialog, and Escape cancels cleanly afterward.
	settleClosed(p)
	open()
	p.Click(ggui.Pt(5, 5))
	if signal.Peek(m.overlays.Confirmation).Title == "" {
		t.Fatal("clicking the scrim dismissed confirmDialog")
	}
	p.Type(ggui.Mods{}, ggui.KeyEscape)
	if signal.Peek(m.overlays.Confirmation).Title != "" || confirmed != 3 {
		t.Fatalf("Escape after scrim click: title=%q confirmed=%d, want closed and 3", signal.Peek(m.overlays.Confirmation).Title, confirmed)
	}
}

func TestNameDialogKeyboardNav(t *testing.T) {
	open := ggui.State(false)
	text := ggui.State("")
	errMsg := ggui.State("")
	submitted := []string{}
	bgClicks := 0

	dlg := nameDialog(nameAsk{
		Open:        open,
		Text:        text,
		Err:         errMsg,
		Title:       "Rename session",
		Field:       "Session name",
		Action:      "Rename",
		Placeholder: "Name",
		Submit: func() {
			submitted = append(submitted, signal.Peek(text))
			signal.Set(open, false)
		},
	})

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Stack(
			ui.Button("Background", func(ggui.UI) { bgClicks++ }),
			dlg,
		).Expand()
	}, ggui.Sz(640, 480))
	defer p.Close()
	p.Frame()

	// Opening moves focus into the TextField; arrow keys edit text, not dialog buttons.
	signal.Set(open, true)
	p.Text("ac")
	p.Type(ggui.Mods{}, ggui.KeyArrowLeft)
	p.Text("b")
	if got := signal.Peek(text); got != "abc" {
		t.Fatalf("text after ArrowLeft edit = %q, want %q", got, "abc")
	}

	// Enter inside the single-line TextField submits.
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	if signal.Peek(open) || len(submitted) != 1 || submitted[0] != "abc" {
		t.Fatalf("Enter in TextField: open=%v submitted=%v", signal.Peek(open), submitted)
	}

	// Tab to Cancel, ArrowRight to Rename, Space submits.
	settleClosed(p)
	signal.Set(text, "next")
	signal.Set(open, true)
	p.Type(ggui.Mods{}, ggui.KeyTab, ggui.KeyArrowRight, ggui.KeySpace)
	if signal.Peek(open) || len(submitted) != 2 || submitted[1] != "next" {
		t.Fatalf("Tab+ArrowRight+Space: open=%v submitted=%v", signal.Peek(open), submitted)
	}

	// Tab to Cancel, ArrowRight to Rename, ArrowLeft back to Cancel, Enter cancels.
	settleClosed(p)
	signal.Set(text, "cancelled")
	signal.Set(open, true)
	p.Type(ggui.Mods{}, ggui.KeyTab, ggui.KeyArrowRight, ggui.KeyArrowLeft, ggui.KeyEnter)
	if signal.Peek(open) || len(submitted) != 2 {
		t.Fatalf("ArrowLeft back to Cancel: open=%v submitted=%v", signal.Peek(open), submitted)
	}

	// Escape while TextField is focused dismisses the dialog.
	settleClosed(p)
	signal.Set(open, true)
	p.Type(ggui.Mods{}, ggui.KeyEscape)
	if signal.Peek(open) {
		t.Fatal("Escape in TextField did not close nameDialog")
	}
	if bgClicks != 0 {
		t.Fatalf("background button received %d clicks", bgClicks)
	}
}

func TestHomeMigrateDialogKeyboardNav(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	h := m.settings.HomeMigrate
	signal.Set(h.TargetIsolate, true)
	signal.Set(h.Info, &protocol.AgentHomeInfo{
		Supported:     true,
		FromDir:       "/Users/me",
		ToDir:         "/Users/me/.mako/home",
		SavedSessions: 2,
		HasConfig:     true,
	})
	signal.Set(h.CopyConfig, true)
	signal.Set(h.MoveSessions, true)
	signal.Set(h.Busy, false)
	signal.Set(h.Err, "")

	bgClicks := 0
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Stack(
			ui.Button("Background", func(ggui.UI) { bgClicks++ }),
			homeMigrateDialog(m),
		).Expand()
	}, ggui.Sz(800, 600))
	defer p.Close()
	p.Frame()

	// Open: focus lands on the first checkbox (Copy configuration and credentials).
	// Space toggles it off; ArrowDown moves to Move Mako sessions; Enter toggles it off.
	signal.Set(h.Open, true)
	p.Type(ggui.Mods{}, ggui.KeySpace, ggui.KeyArrowDown, ggui.KeyEnter)
	if signal.Peek(h.CopyConfig) {
		t.Fatal("Space did not toggle CopyConfig checkbox")
	}
	if signal.Peek(h.MoveSessions) {
		t.Fatal("ArrowDown+Enter did not toggle MoveSessions checkbox")
	}

	// ArrowDown moves to Cancel, ArrowRight to Switch without migrating,
	// ArrowLeft back to Cancel, Space closes without migrating.
	p.Type(ggui.Mods{}, ggui.KeyArrowDown, ggui.KeyArrowRight, ggui.KeyArrowLeft, ggui.KeySpace)
	if signal.Peek(h.Open) {
		t.Fatal("activating Cancel via keyboard did not close homeMigrateDialog")
	}

	// Re-open, navigate via Tab and ArrowRight to "Switch without migrating" and activate.
	// Stops: [0: CopyConfig, 1: MoveSessions, 2: Cancel, 3: Switch without migrating, 4: Migrate & apply]
	settleClosed(p)
	signal.Set(h.Open, true)
	p.Type(ggui.Mods{}, ggui.KeyTab, ggui.KeyTab, ggui.KeyArrowRight, ggui.KeyEnter)
	if signal.Peek(h.Open) {
		t.Fatal("activating Switch without migrating did not close homeMigrateDialog")
	}
	if !signal.Peek(m.settings.IsolateHome) {
		t.Fatal("Switch without migrating did not persist IsolateHome=true")
	}

	// While Busy is true, disabled buttons cannot be activated; Escape still closes.
	settleClosed(p)
	signal.Set(h.Busy, true)
	signal.Set(h.Open, true)
	p.Type(ggui.Mods{}, ggui.KeyArrowDown, ggui.KeyArrowDown, ggui.KeyEnter)
	if !signal.Peek(h.Open) {
		t.Fatal("disabled Cancel button closed homeMigrateDialog while Busy")
	}
	p.Type(ggui.Mods{}, ggui.KeyEscape)
	if signal.Peek(h.Open) {
		t.Fatal("Escape did not close homeMigrateDialog")
	}
	if bgClicks != 0 {
		t.Fatalf("background button received %d clicks", bgClicks)
	}
}

func TestAddFolderDialogSelectAndKeys(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n1", Name: "local", Source: "self"}})
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		{Id: "n1", Name: "local", Source: "self"},
		{Id: "n2", Name: "remote", Source: "lan"},
	})
	signal.Set(m.Proj.AddNode, "n1")
	signal.Set(m.Proj.AddPath, "")
	signal.Set(m.Proj.AddErr, "")

	p := ggui.ProbeBuilder(func() ggui.Widget { return addFolderDialog(m) }, ggui.Sz(800, 600))
	defer p.Close()
	p.Frame()

	// Open: focus lands on Node Select. ArrowDown opens the dropdown (NOT stolen by dialog nav),
	// Escape closes only the dropdown, leaving the dialog open.
	signal.Set(m.Proj.AddOpen, true)
	p.Type(ggui.Mods{}, ggui.KeyArrowDown)
	p.Type(ggui.Mods{}, ggui.KeyEscape)
	if !signal.Peek(m.Proj.AddOpen) {
		t.Fatal("first Escape while Select popup was open closed the entire dialog")
	}

	// Second Escape closes the dialog.
	p.Type(ggui.Mods{}, ggui.KeyEscape)
	if signal.Peek(m.Proj.AddOpen) {
		t.Fatal("second Escape did not close addFolderDialog")
	}
}

func TestFileDeleteDialogKeyboardNav(t *testing.T) {
	ops := newFileOps()
	submitted := 0
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ops.dialogs(func() { submitted++ })
	}, ggui.Sz(640, 480))
	defer p.Close()
	p.Frame()

	ops.ask(protocol.FileDelete, fileItem{Name: "notes.txt", Path: "/tmp/notes.txt"})
	// ArrowRight moves Cancel -> Delete; Enter confirms and closes.
	p.Type(ggui.Mods{}, ggui.KeyArrowRight, ggui.KeyEnter)
	if signal.Peek(ops.DeleteOpen) || submitted != 1 {
		t.Fatalf("Delete confirm: open=%v submitted=%d, want false and 1", signal.Peek(ops.DeleteOpen), submitted)
	}
}

func TestShellDialogKeyboardNav(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
		Id:    "s1",
		State: protocol.StateRunning,
		Tasks: []*protocol.BackgroundTask{{
			Id:      "t1",
			Command: "echo hi",
			Started: time.Now().Unix(),
		}},
	}})

	p := ggui.ProbeBuilder(func() ggui.Widget { return shellDialog(m) }, ggui.Sz(760, 600))
	defer p.Close()
	m.post = p.Post
	p.Frame()

	m.Shell.open("s1", "t1")
	p.Type(ggui.Mods{}, ggui.KeyEscape)
	if signal.Peek(m.Shell.Open) {
		t.Fatal("Escape did not close shellDialog")
	}
}

func TestFolderPickerInlineNamingEscape(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "n1", Name: "box", Source: "lan"}})
	m.Pick.Node = "n1"
	m.Pick.Home = "/home/me"

	p := ggui.ProbeBuilder(func() ggui.Widget { return folderPickerDialog(m) }, ggui.Sz(840, 600))
	defer p.Close()
	m.post = p.Post
	m.Pick.reset("/home/me")
	signal.Set(m.Pick.On, true)
	p.Frame()

	// Tap "New folder" to enter inline folder naming; focus moves into the new
	// folder TextField automatically, and Esc cancels naming without closing picker.
	p.Tap(T("New folder"))
	if !signal.Peek(m.Pick.Naming) {
		t.Fatal("New folder did not enter naming mode")
	}
	p.Frame()
	p.Text("sub")
	if got := signal.Peek(m.Pick.NewName); got != "sub" {
		t.Fatalf("NewName after auto-focus typing = %q, want %q", got, "sub")
	}
	p.Type(ggui.Mods{}, ggui.KeyEscape)
	if signal.Peek(m.Pick.Naming) {
		t.Fatal("first Escape did not exit inline folder naming")
	}
	if !signal.Peek(m.Pick.On) {
		t.Fatal("first Escape while naming closed the entire folder picker")
	}
	// Second Escape closes the folder picker.
	p.Type(ggui.Mods{}, ggui.KeyEscape)
	if signal.Peek(m.Pick.On) {
		t.Fatal("second Escape did not close folderPickerDialog")
	}
}

func TestProjectSettingsDialogKeyboardNav(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "n1", Name: "local", Source: "self"}})
	g := sessionGroup{
		Key:     "n1\x00/tmp/demo",
		NodeID:  "n1",
		Project: "/tmp/demo",
		Roots:   []fileRoot{{Node: "n1", Path: "/tmp/demo"}},
	}

	p := ggui.ProbeBuilder(func() ggui.Widget { return projectSettingsDialog(m) }, ggui.Sz(800, 640))
	defer p.Close()
	p.Frame()

	m.openProjectSettings(g)
	// Stops: [0: Project name TextField, 1: Folder label TextField, 2: Connect new clones Switch,
	//         3: Give agents its other folders Switch, 4: Cancel, 5: Save]
	p.Type(ggui.Mods{}, ggui.KeyTab, ggui.KeyTab, ggui.KeySpace)
	if !signal.Peek(m.Proj.Draft).NoJoin {
		t.Fatal("Space on 'Connect new clones' switch did not toggle NoJoin")
	}
	// ArrowDown to 'Give agents its other folders' switch; Enter toggles GiveDirs on.
	p.Type(ggui.Mods{}, ggui.KeyArrowDown, ggui.KeyEnter)
	if !signal.Peek(m.Proj.Draft).GiveDirs {
		t.Fatal("ArrowDown+Enter on 'Give agents its other folders' switch did not toggle GiveDirs")
	}
	// ArrowDown to Cancel, ArrowRight to Save, ArrowLeft back to Cancel, Enter closes without saving.
	p.Type(ggui.Mods{}, ggui.KeyArrowDown, ggui.KeyArrowRight, ggui.KeyArrowLeft, ggui.KeyEnter)
	if signal.Peek(m.Proj.SettingsOpen) {
		t.Fatal("Enter on Cancel did not close projectSettingsDialog")
	}
}

// Closing a session's tab asks with the keyboard on Kill session, so Enter or
// Space goes through with it, and Escape or moving to Cancel does not.
func TestCloseTabKillDialogConfirmsWithEnterAndSpace(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys []ggui.KeyboardKey
		want bool
	}{
		{"enter", []ggui.KeyboardKey{ggui.KeyEnter}, true},
		{"space", []ggui.KeyboardKey{ggui.KeySpace}, true},
		{"escape", []ggui.KeyboardKey{ggui.KeyEscape}, false},
		{"cancel", []ggui.KeyboardKey{ggui.KeyArrowLeft, ggui.KeyEnter}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newShortcutsTestModel(t)
			p := newShortcutsProbe(t, m)
			attachFakeShellSession(t, m, "s1", "")
			for _, s := range m.sessions.peekList() {
				s.Agent = "claude"
			}
			m.showTab("s1")
			p.Frame()

			// Twice, as the second dialog must open on Kill session too. Asked
			// directly, as a focused terminal keeps Ctrl+W off macOS.
			for range 2 {
				m.askKill("s1")
				c := signal.Peek(m.overlays.Confirmation)
				if c.Title != T("Kill this session?") {
					t.Fatalf("closing the tab asked %q", c.Title)
				}
				killed := false
				c.Run = func() { killed = true }
				signal.Set(m.overlays.Confirmation, c)
				p.Frame()
				p.Type(ggui.Mods{}, tc.keys...)
				if open := signal.Peek(m.overlays.Confirmation).Title != ""; open || killed != tc.want {
					t.Fatalf("killed=%v open=%v, want killed=%v and closed", killed, open, tc.want)
				}
				settleClosed(p)
			}
		})
	}
}

// Whether a shell is busy is asked of its node first, so its dialog opens
// later, over whatever the user went on to type: it opens on Cancel.
func TestKillDialogOpenedLateIsNotConfirmedByTyping(t *testing.T) {
	m := newShortcutsTestModel(t)
	p := newShortcutsProbe(t, m)
	attachFakeShellSession(t, m, "s1", "")
	m.showTab("s1")
	posted := make(chan func(), 64)
	m.post = func(fn func()) { posted <- fn }
	p.Frame()

	m.askKill("s1")
	if c := signal.Peek(m.overlays.Confirmation); c.Title != "" {
		t.Fatalf("asked %q before the node answered", c.Title)
	}
	// There is no daemon, so whether it is idle is not known, and it asks.
	for signal.Peek(m.overlays.Confirmation).Title != T("Kill this session?") {
		select {
		case fn := <-posted:
			fn()
		case <-time.After(10 * time.Second):
			t.Fatal("never asked")
		}
	}
	c := signal.Peek(m.overlays.Confirmation)
	killed := false
	c.Run = func() { killed = true }
	signal.Set(m.overlays.Confirmation, c)
	p.Frame()
	p.Type(ggui.Mods{}, ggui.KeySpace)
	if killed {
		t.Fatal("a space typed as the dialog opened killed the session")
	}
}

// A dialog that opens over something the system animates, such as the dot of
// an agent at work, is painted twice in its first frame. It still opens on its
// action, and going to Cancel after that keeps the keyboard there.
func TestDialogOpensOnItsActionOverAnAnimation(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys []string
		want bool
	}{
		{"enter", []string{"enter"}, true},
		{"space", []string{"space"}, true},
		{"cancel", []string{"left", "enter"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			open := ggui.State(false)
			confirmed, paints := false, 0
			loop := ggui.NextNativeLoopID()
			animated := ggui.FromFuncs(func(c ggui.Constraints, _ ggui.Env) ggui.Size {
				return c.Max()
			}, func(dst *ggui.Canvas, r ggui.Rect) {
				paints++
				dst.NativeLoop(ggui.Rct(r.Center(), ggui.Sz(20, 20)), ggui.NativeLoopSpec{
					ID: loop, Color: color.White, Kind: ggui.NativeLoopPulse, Period: time.Second,
				})
			})
			p := ggui.NewWindowProbe(func() ggui.Widget {
				return widget.Stack(animated, alertDialog(alertAsk{
					Open:         open,
					Title:        "Kill this session?",
					Confirm:      func() { confirmed = true },
					FocusConfirm: true,
				})).Expand()
			}, ggui.Sz(640, 480))
			defer p.Close()
			p.SetMotionHook(func([]ggui.MotionLayer) bool { return true })
			p.Step(0)

			signal.Set(open, true)
			paints = 0
			p.Step(16 * time.Millisecond)
			if paints != 2 {
				t.Fatalf("the frame the dialog opened in was painted %d times, want 2", paints)
			}
			for _, key := range tc.keys {
				p.Key(key)
				p.Step(16 * time.Millisecond)
			}
			if signal.Peek(open) || confirmed != tc.want {
				t.Fatalf("confirmed=%v open=%v, want confirmed=%v and closed", confirmed, signal.Peek(open), tc.want)
			}
		})
	}
}

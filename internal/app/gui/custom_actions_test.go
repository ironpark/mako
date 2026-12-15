package gui

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestCustomActionShortcutsNormalizeAndPersist(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	p := prefs{
		Shortcuts: map[string]string{
			"action:deploy":     "Cmd+Shift+Y",
			"action:bad id":     "cmd+shift+u",
			"action:bad_chord":  "z",
			"toggle_sidebar":    "cmd+shift+b",
			"unknown_not_prefx": "cmd+y",
		},
	}.normalized()

	if len(p.Shortcuts) != 2 {
		t.Fatalf("normalized shortcuts = %#v, want 2 entries", p.Shortcuts)
	}
	if !sameShortcutChord(p.Shortcuts["action:deploy"], "cmd+shift+y") {
		t.Fatalf("action:deploy = %q, want cmd+shift+y", p.Shortcuts["action:deploy"])
	}
	if err := savePrefs(p); err != nil {
		t.Fatalf("savePrefs: %v", err)
	}
	reloaded := loadPrefs()
	if !sameShortcutChord(reloaded.Shortcuts["action:deploy"], "cmd+shift+y") {
		t.Fatalf("reloaded action:deploy = %q, want cmd+shift+y", reloaded.Shortcuts["action:deploy"])
	}
}

func TestCustomActionsPaletteShortcutsAndCrossDevicePrompts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)

	// Write gui.json binding action:quick-ping to cmd+shift+y
	if err := savePrefs(prefs{
		Shortcuts: map[string]string{
			"action:quick-ping": "cmd+shift+y",
		},
	}.normalized()); err != nil {
		t.Fatal(err)
	}

	actionsJS := `
let pingCount = 0;

mako.action("quick-ping", {
  title: "Quick Ping",
  description: "Increment counter via shortcut",
}, () => {
  pingCount++;
  return { pingCount };
});

mako.action("interactive-deploy", {
  title: "Interactive Deploy",
  description: "Ask env and branch across devices",
  shortcut: "cmd+shift+u",
}, async () => {
  const env = await mako.pick("Select environment", [
    { id: "staging", label: "Staging Env", description: "Pre-production" },
    { id: "prod", label: "Production Env", description: "Live cluster" },
  ]);
  if (!env) {
    return { cancelled: true };
  }
  const branch = await mako.input("Branch name?", {
    title: "Deploy Branch",
    defaultValue: "main",
  });
  if (!branch) {
    return { cancelled: true, env };
  }
  return { env, branch };
});
`
	if err := os.WriteFile(filepath.Join(home, "actions.js"), []byte(actionsJS), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Name = "gui-actions-host"
	cfg.P2P.Disabled = true
	cfg.Discovery = config.Discovery{}
	useTestDaemon(t, cfg)

	m := newModel(cfg, "")
	results := make(chan string, 8)
	m.customActions.onActionResult = func(res *protocol.CustomActionResult, err error) {
		if err == nil && res != nil {
			results <- res.GetValueJson()
		}
	}

	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1200, 800))
	p.Setup(func() {
		setup(m)
		shortcuts(p, m)
		m.start(t.Context(), p.Post)
	})
	defer p.Close()
	defer m.shutdown()

	probeUntil(t, p, "daemon connected and custom actions loaded", func() bool {
		return ggui.Peek(m.sessions.Conn).OK && len(ggui.Peek(m.customActions.List)) == 2
	})

	// 1. Command Palette lists both custom actions with their effective shortcuts.
	m.openPalette()
	p.Frame()
	rows := ggui.Peek(m.pickers.palette.rows)
	pingIdx := slices.IndexFunc(rows, func(r pickRow) bool {
		return r.Label == T("Action")+": Quick Ping"
	})
	if pingIdx < 0 {
		t.Fatalf("Command Palette missing Action: Quick Ping in %+v", rows)
	}
	if !sameShortcutChord(rows[pingIdx].Shortcut, "cmd+shift+y") {
		t.Fatalf("Quick Ping shortcut = %q, want cmd+shift+y", rows[pingIdx].Shortcut)
	}
	deployIdx := slices.IndexFunc(rows, func(r pickRow) bool {
		return r.Label == T("Action")+": Interactive Deploy"
	})
	if deployIdx < 0 || !sameShortcutChord(rows[deployIdx].Shortcut, "cmd+shift+u") {
		t.Fatalf("Interactive Deploy row = %+v", rows)
	}
	m.pickers.PaletteOpen.Set(false)
	p.Frame()

	// 2. Triggering gui.json shortcut action:quick-ping (cmd+shift+y) executes the QuickJS action!
	p.Key("cmd+shift+y")
	var gotPing string
	probeUntil(t, p, "quick-ping shortcut execution", func() bool {
		select {
		case gotPing = <-results:
			return true
		default:
			return false
		}
	})
	if gotPing != `{"pingCount":1}` {
		t.Fatalf("quick-ping result = %s, want {\"pingCount\":1}", gotPing)
	}

	// 3. Interactive pick + input prompt flow inside the Command Palette!
	m.openPalette()
	m.pickers.PaletteQuery.Set("Interactive Deploy")
	p.Frame()
	p.Tap(T("Action") + ": Interactive Deploy")
	p.Frame()

	// Wait for WatchActionPrompts to open the pick prompt in the Command Palette.
	probeUntil(t, p, "pick prompt opens in command palette", func() bool {
		ap := ggui.Peek(m.customActions.ActivePrompt)
		return ggui.Peek(m.pickers.PaletteOpen) && ap != nil && ap.GetKind() == protocol.ActionPromptKindPick
	})
	if _, ok := p.Find("Production Env"); !ok {
		t.Fatal("pick prompt did not render Production Env option")
	}
	p.Tap("Production Env")
	p.Frame()

	// Next, the input prompt opens in the Command Palette with defaultValue = "main"!
	probeUntil(t, p, "input prompt opens in command palette", func() bool {
		ap := ggui.Peek(m.customActions.ActivePrompt)
		return ggui.Peek(m.pickers.PaletteOpen) && ap != nil && ap.GetKind() == protocol.ActionPromptKindInput
	})
	if got := ggui.Peek(m.customActions.PromptQuery); got != "main" {
		t.Fatalf("input prompt default query = %q, want main", got)
	}
	m.customActions.PromptQuery.Set("feat/101")
	p.Frame()
	p.Tap(T("Submit"))
	p.Frame()

	var gotDeploy string
	probeUntil(t, p, "interactive-deploy result", func() bool {
		select {
		case gotDeploy = <-results:
			return true
		default:
			return false
		}
	})
	var parsed map[string]any
	if err := json.Unmarshal([]byte(gotDeploy), &parsed); err != nil {
		t.Fatalf("unmarshal deploy result %q: %v", gotDeploy, err)
	}
	if parsed["env"] != "prod" || parsed["branch"] != "feat/101" {
		t.Fatalf("deploy result = %+v, want prod & feat/101", parsed)
	}
	probeUntil(t, p, "palette closed after submit", func() bool {
		return !ggui.Peek(m.pickers.PaletteOpen) && ggui.Peek(m.customActions.ActivePrompt) == nil
	})

	// 4. Cross-device auto-dismiss: trigger interactive-deploy from a second external client,
	// verify the prompt pops up in this GUI window, answer it from the second client, and
	// verify the GUI Command Palette auto-dismisses when the closed event arrives!
	sock, err := config.SocketPath("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	extCli, err := client.Dial(ctx, sock)
	if err != nil {
		t.Fatalf("dial external client: %v", err)
	}
	defer extCli.Close()

	extDone := make(chan *protocol.CustomActionResult, 1)
	go func() {
		res, _ := extCli.RunCustomAction(ctx, &protocol.RunCustomAction{ActionId: "interactive-deploy"})
		extDone <- res
	}()

	var firstPromptID string
	probeUntil(t, p, "external run opens pick prompt in GUI", func() bool {
		ap := ggui.Peek(m.customActions.ActivePrompt)
		if ggui.Peek(m.pickers.PaletteOpen) && ap != nil {
			firstPromptID = ap.GetPromptId()
			return true
		}
		return false
	})

	// Second device cancels/answers the prompt first -> GUI auto-dismisses!
	if _, err := extCli.AnswerActionPrompt(ctx, &protocol.AnswerActionPrompt{
		PromptId:  firstPromptID,
		Cancelled: true,
	}); err != nil {
		t.Fatalf("extCli AnswerActionPrompt: %v", err)
	}

	probeUntil(t, p, "GUI auto-dismisses prompt answered by another device", func() bool {
		return !ggui.Peek(m.pickers.PaletteOpen) && ggui.Peek(m.customActions.ActivePrompt) == nil
	})

	extRes := <-extDone
	if extRes == nil || extRes.GetValueJson() != `{"cancelled":true}` {
		t.Fatalf("external cancelled result = %+v", extRes)
	}
}

package gui

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	actionspec "github.com/ironpark/mako/internal/customactions/spec"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func collectStructJSONTags(t reflect.Type) map[string]reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	out := map[string]reflect.Type{}
	var walk func(st reflect.Type)
	walk = func(st reflect.Type) {
		for i := range st.NumField() {
			f := st.Field(i)
			if f.Anonymous {
				ft := f.Type
				for ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if ft.Kind() == reflect.Struct && f.Tag.Get("json") == "" {
					walk(ft)
					continue
				}
			}
			if !f.IsExported() {
				continue
			}
			tag := f.Tag.Get("json")
			if tag == "-" {
				continue
			}
			name, _, _ := strings.Cut(tag, ",")
			if name == "" {
				name = f.Name
			}
			out[name] = f.Type
		}
	}
	walk(t)
	return out
}

func assertReflectedJSONSchemaParity(t *testing.T, path string, liveType, specType reflect.Type, allowExtraOnSpec map[string]bool) {
	t.Helper()
	for liveType.Kind() == reflect.Pointer {
		liveType = liveType.Elem()
	}
	for specType.Kind() == reflect.Pointer {
		specType = specType.Elem()
	}
	if liveType.Kind() != specType.Kind() {
		t.Fatalf("%s: kind mismatch: live=%s vs spec=%s", path, liveType.Kind(), specType.Kind())
	}
	switch liveType.Kind() {
	case reflect.Struct:
		liveFields := collectStructJSONTags(liveType)
		specFields := collectStructJSONTags(specType)
		for k, lft := range liveFields {
			sft, ok := specFields[k]
			if !ok {
				t.Errorf("%s: gui.prefs JSON key %q is missing from spec.CheckGUIJSON schema", path, k)
				continue
			}
			subPath := k
			if path != "" {
				subPath = path + "." + k
			}
			assertReflectedJSONSchemaParity(t, subPath, lft, sft, nil)
		}
		for k := range specFields {
			if _, ok := liveFields[k]; !ok && !allowExtraOnSpec[k] {
				t.Errorf("%s: spec.CheckGUIJSON schema has unexpected key %q absent from gui.prefs", path, k)
			}
		}
	case reflect.Slice:
		assertReflectedJSONSchemaParity(t, path+"[]", liveType.Elem(), specType.Elem(), nil)
	case reflect.Map:
		assertReflectedJSONSchemaParity(t, path+"[key]", liveType.Key(), specType.Key(), nil)
		assertReflectedJSONSchemaParity(t, path+"[val]", liveType.Elem(), specType.Elem(), nil)
	}
}

func TestGUIPrefsAndShortcutsSpecParity(t *testing.T) {
	t.Parallel()

	// 1. 100% reflection parity between gui.prefs (and all nested structs) and spec.GUIPrefsSchemaType().
	allowExtra := map[string]bool{}
	for _, k := range actionspec.ForwardCompatGUIFields {
		allowExtra[k] = true
	}
	assertReflectedJSONSchemaParity(t, "gui.json", reflect.TypeFor[prefs](), actionspec.GUIPrefsSchemaType(), allowExtra)

	// 2. Marshaled defaultPrefs() passes spec.CheckGUIJSON with zero diagnostics.
	_, body, err := prefsFile(defaultPrefs())
	if err != nil {
		t.Fatalf("prefsFile(defaultPrefs): %v", err)
	}
	if diags := actionspec.CheckGUIJSON(body); len(diags) != 0 {
		t.Fatalf("defaultPrefs() failed spec.CheckGUIJSON: %v", diags)
	}

	// 3. 100% parity between GUI shortcutList IDs and spec.BuiltinShortcutIDs.
	guiIDs := make([]string, len(shortcutList))
	for i, s := range shortcutList {
		guiIDs[i] = s.ID
	}
	specIDs := slices.Clone(actionspec.BuiltinShortcutIDs)
	slices.Sort(guiIDs)
	slices.Sort(specIDs)
	if !slices.Equal(guiIDs, specIDs) {
		t.Fatalf("shortcut ID drift:\n  gui:  %v\n  spec: %v", guiIDs, specIDs)
	}

	// 4. Chord parser parity between spec.ValidateChord and canonicalShortcutChord (ggui.ParseChord).
	var sampleChords []string
	for _, s := range shortcutList {
		sampleChords = append(sampleChords, s.Chord)
	}
	for _, sec := range secondaryShortcuts {
		sampleChords = append(sampleChords, sec.chord)
	}
	sampleChords = append(sampleChords,
		"Cmd+Shift+Y", "ctrl+alt+delete", "f1", "f12", "f24", "cmd++", "cmd+-", "cmd+0",
		"alt+shift+arrowup", "ctrl+backslash", "cmd+backquote",
		// Invalid chords:
		"", "a", "1", "escape", "enter", "cmd+", "shift", "cmd+unknownkey", "+++",
	)
	for _, raw := range sampleChords {
		guiCanon, guiOK := canonicalShortcutChord(raw)
		specCanon, specErr := actionspec.ValidateChord(raw)
		specOK := specErr == nil
		if guiOK != specOK {
			t.Errorf("chord %q validity mismatch: gui=(%q, %v) vs spec=(%q, %v)", raw, guiCanon, guiOK, specCanon, specErr)
			continue
		}
		if guiOK && !sameShortcutChord(guiCanon, specCanon) {
			t.Errorf("chord %q canonical mismatch: gui=%q vs spec=%q", raw, guiCanon, specCanon)
		}
	}
}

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
		return signal.Peek(m.sessions.Conn).OK && len(signal.Peek(m.customActions.List)) == 2
	})

	// 1. Command Palette lists both custom actions with their effective shortcuts.
	m.openPalette()
	p.Frame()
	rows := signal.Peek(m.pickers.palette.rows)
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
	signal.Set(m.pickers.PaletteOpen, false)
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
	signal.Set(m.pickers.PaletteQuery, "Interactive Deploy")
	p.Frame()
	p.Tap(T("Action") + ": Interactive Deploy")
	p.Frame()

	probeUntil(t, p, "pick prompt opens in command palette", func() bool {
		ap := signal.Peek(m.customActions.ActivePrompt)
		return signal.Peek(m.pickers.PaletteOpen) && ap != nil && ap.GetKind() == protocol.ActionPromptKindPick
	})
	if _, ok := p.Find("Production Env"); !ok {
		t.Fatal("pick prompt did not render Production Env option")
	}
	p.Tap("Production Env")
	p.Frame()

	probeUntil(t, p, "input prompt opens in command palette", func() bool {
		ap := signal.Peek(m.customActions.ActivePrompt)
		return signal.Peek(m.pickers.PaletteOpen) && ap != nil && ap.GetKind() == protocol.ActionPromptKindInput
	})
	if got := signal.Peek(m.customActions.PromptQuery); got != "main" {
		t.Fatalf("input prompt default query = %q, want main", got)
	}
	signal.Set(m.customActions.PromptQuery, "feat/101")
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
		return !signal.Peek(m.pickers.PaletteOpen) && signal.Peek(m.customActions.ActivePrompt) == nil
	})

	// 4. Local dismiss (Esc / PaletteOpen=false) vs cross-device answer:
	// Closing PaletteOpen locally hides the dialog on this window WITHOUT
	// cancelling the prompt globally on the daemon; the second client can still
	// answer/cancel it!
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
		ap := signal.Peek(m.customActions.ActivePrompt)
		if signal.Peek(m.pickers.PaletteOpen) && ap != nil {
			firstPromptID = ap.GetPromptId()
			return true
		}
		return false
	})

	// Dismiss locally (simulating Esc / clicking outside): prompt must remain active on daemon!
	signal.Set(m.pickers.PaletteOpen, false)
	p.Frame()
	if !signal.Peek(m.customActions.PromptHidden) {
		t.Fatal("expected PromptHidden=true after local palette dismiss")
	}
	select {
	case early := <-extDone:
		t.Fatalf("local palette dismiss unexpectedly cancelled prompt globally: %+v", early)
	case <-time.After(60 * time.Millisecond):
	}

	// Second device cancels/answers the prompt -> GUI clears ActivePrompt!
	if _, err := extCli.AnswerActionPrompt(ctx, &protocol.AnswerActionPrompt{
		PromptId:  firstPromptID,
		Cancelled: true,
	}); err != nil {
		t.Fatalf("extCli AnswerActionPrompt: %v", err)
	}

	probeUntil(t, p, "GUI clears prompt answered by another device", func() bool {
		return !signal.Peek(m.pickers.PaletteOpen) && signal.Peek(m.customActions.ActivePrompt) == nil
	})

	extRes := <-extDone
	if extRes == nil || extRes.GetValueJson() != `{"cancelled":true}` {
		t.Fatalf("external cancelled result = %+v", extRes)
	}

	// 5. Unsolicited remote-peer prompts and background timer prompts do NOT force
	// PaletteOpen open (preventing keyboard focus stealing), while showing remote origin when revealed!
	m.handleActionPromptEvent(&protocol.ActionPromptEvent{
		PromptId: "remote-p-1",
		NodeId:   "peer-workstation",
		Opened:   true,
		Prompt: &protocol.ActionPrompt{
			PromptId: "remote-p-1",
			NodeId:   "peer-workstation",
			ActionId: "nightly-check",
			RunId:    "tm-99",
			Kind:     protocol.ActionPromptKindInput,
			Title:    "Remote Prompt",
		},
	})
	p.Frame()
	if signal.Peek(m.pickers.PaletteOpen) {
		t.Fatal("unsolicited remote/timer prompt forced PaletteOpen and stole focus")
	}
	if !signal.Peek(m.customActions.PromptHidden) || signal.Peek(m.customActions.ActivePrompt) == nil {
		t.Fatal("expected unsolicited remote prompt queued behind ⌘K")
	}
	originLabel, isRemote := m.actionPromptOriginLabel(signal.Peek(m.customActions.ActivePrompt))
	if !isRemote || originLabel != "peer-wor · nightly-check" {
		t.Fatalf("expected remote origin label %q, got (%q, remote=%v)", "peer-wor · nightly-check", originLabel, isRemote)
	}
}

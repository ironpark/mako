package gui

import (
	"encoding/json"
	"math"
	"runtime"
	"slices"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

func TestUIScaleAndFontPrefsPersistenceAndNormalize(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	cases := []struct {
		in   int
		want int
	}{
		{0, 100},
		{-25, 50},
		{49, 50},
		{50, 50},
		{100, 100},
		{135, 135},
		{200, 200},
		{201, 200},
		{999, 200},
	}
	for _, tc := range cases {
		got := (prefs{UIScale: tc.in}).normalized()
		if got.UIScale != tc.want {
			t.Fatalf("normalized UIScale(%d) = %d, want %d", tc.in, got.UIScale, tc.want)
		}
		wantFactor := float64(tc.want) / 100.0
		if math.Abs(got.uiScaleFactor()-wantFactor) > 1e-9 {
			t.Fatalf("uiScaleFactor(%d) = %v, want %v", tc.in, got.uiScaleFactor(), wantFactor)
		}
	}

	p := defaultPrefs()
	p.UIScale = 125
	p.ChatFontSize = 18
	p.UIFont = "  Inter  "
	p.TerminalFont = "  JetBrains Mono  "
	p = p.normalized()
	if p.UIFont != "Inter" || p.TerminalFont != "JetBrains Mono" {
		t.Fatalf("trimmed fonts = (%q, %q), want (Inter, JetBrains Mono)", p.UIFont, p.TerminalFont)
	}
	if err := savePrefs(p); err != nil {
		t.Fatalf("savePrefs: %v", err)
	}
	loaded := loadPrefs()
	if loaded.ChatFontSize != 18 || loaded.FontSize != p.FontSize {
		t.Fatalf("loaded chat size %v, terminal size %v", loaded.ChatFontSize, loaded.FontSize)
	}
	if loaded.UIScale != 125 || loaded.UIFont != "Inter" || loaded.TerminalFont != "JetBrains Mono" {
		t.Fatalf("loaded = (%d, %q, %q), want (125, Inter, JetBrains Mono)", loaded.UIScale, loaded.UIFont, loaded.TerminalFont)
	}
}

type envSpyWidget struct {
	child ggui.Widget
	env   *ggui.Env
}

func (s *envSpyWidget) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	*s.env = env
	return ggui.MeasureWidget(s.child, c, env)
}

func (s *envSpyWidget) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(s.child, r)
}

func newSpyProbe(t *testing.T, m *model) (*ggui.Probe, *ggui.Env) {
	t.Helper()
	var env ggui.Env
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return m.themed(surface.Widget(&envSpyWidget{child: window(m), env: &env}))
	}, ggui.Sz(1280, 800))
	p.Setup(func() { setup(m) })
	shortcuts(p, m)
	p.Frame()
	t.Cleanup(p.Close)
	return p, &env
}

func TestZoomShortcutsAndClamping(t *testing.T) {
	m := newShortcutsTestModel(t)
	p, env := newSpyProbe(t, m)

	assertScale := func(want int) {
		t.Helper()
		p.Frame()
		got := signal.Peek(m.Prefs).UIScale
		if got != want {
			t.Fatalf("UIScale = %d, want %d", got, want)
		}
		ts := env.TextScale()
		wantFactor := float64(want) / 100.0
		if math.Abs(ts-wantFactor) > 1e-9 {
			t.Fatalf("Env.TextScale() = %v, want %v", ts, wantFactor)
		}
		termFont := m.termStyle().FontSize
		wantTermFont := signal.Peek(m.Prefs).FontSize * wantFactor
		if math.Abs(termFont-wantTermFont) > 1e-9 {
			t.Fatalf("termStyleOf.FontSize = %v, want %v", termFont, wantTermFont)
		}
	}

	assertScale(100)

	// Primary zoom-in chord, shifted literal '+', and numpad '+'.
	p.Key("cmd+=")
	assertScale(110)
	p.Key("cmd+shift+=")
	assertScale(120)
	p.Key("cmd+numpadadd")
	assertScale(130)

	// Clamp at 200%.
	for range 12 {
		p.Key("cmd+=")
	}
	assertScale(200)

	// Primary zoom-out chord and numpad '-'.
	p.Key("cmd+-")
	assertScale(190)
	p.Key("cmd+numpadsubtract")
	assertScale(180)

	// Clamp at 50%.
	for range 20 {
		p.Key("cmd+-")
	}
	assertScale(50)

	// Reset with cmd+0 and cmd+numpad0.
	p.Key("cmd+0")
	assertScale(100)

	p.Key("cmd+=")
	p.Key("cmd+=")
	assertScale(120)
	p.Key("cmd+numpad0")
	assertScale(100)

	// Intermediate slider value snaps cleanly onto 10% steps.
	signal.Update(m.Prefs, func(pr prefs) prefs { pr.UIScale = 115; return pr.normalized() })
	m.zoomIn()
	assertScale(120)
	signal.Update(m.Prefs, func(pr prefs) prefs { pr.UIScale = 115; return pr.normalized() })
	m.zoomOut()
	assertScale(110)

	// Rebinding zoom_in moves the binding and releases the secondary chords.
	if !m.setShortcut("zoom_in", "cmd+shift+]") {
		t.Fatal("setShortcut zoom_in failed")
	}
	p.Frame()
	p.Key("cmd+=")
	p.Key("cmd+shift+=")
	p.Key("cmd+numpadadd")
	assertScale(110)
	p.Key("cmd+shift+]")
	assertScale(120)

	// Command palette exposes zoom commands.
	cmds := m.commands()
	for _, id := range []string{"Zoom in", "Zoom out", "Reset zoom"} {
		idx := slices.IndexFunc(cmds, func(c command) bool { return c.ID == id })
		if idx < 0 {
			t.Fatalf("command palette missing %q", id)
		}
	}
	idx := slices.IndexFunc(cmds, func(c command) bool { return c.ID == "Reset zoom" })
	cmds[idx].Run()
	assertScale(100)
}

func TestSecondaryWindowZoomShortcutsWorkWithoutActiveTab(t *testing.T) {
	m := newShortcutsTestModel(t)
	sec := ggui.ProbeBuilder(func() ggui.Widget {
		m.bindWindowShortcuts(ggui.CurrentHost(), "space-1", nil, func() (string, string) { return "", "" })
		return widget.EmptyBox()
	}, ggui.Sz(640, 480))
	t.Cleanup(sec.Close)
	sec.Frame()

	sec.Key("cmd+=")
	if got := signal.Peek(m.Prefs).UIScale; got != 110 {
		t.Fatalf("secondary window cmd+= gave UIScale %d, want 110", got)
	}
	sec.Key("cmd+shift+=")
	if got := signal.Peek(m.Prefs).UIScale; got != 120 {
		t.Fatalf("secondary window cmd+shift+= gave UIScale %d, want 120", got)
	}
	sec.Key("cmd+-")
	if got := signal.Peek(m.Prefs).UIScale; got != 110 {
		t.Fatalf("secondary window cmd+- gave UIScale %d, want 110", got)
	}
	sec.Key("cmd+0")
	if got := signal.Peek(m.Prefs).UIScale; got != 100 {
		t.Fatalf("secondary window cmd+0 gave UIScale %d, want 100", got)
	}
}

func TestThemeScaledGeometryWithoutDoubleScalingText(t *testing.T) {
	base := skin.ThemeScaled(skin.Dark, 1)
	small := skin.ThemeScaled(skin.Dark, 0.5)
	large := skin.ThemeScaled(skin.Dark, 2.0)

	if small.Text.Size != base.Text.Size || large.Text.Size != base.Text.Size {
		t.Fatalf("Text.Size must stay unscaled for TextScaleKey: base=%v small=%v large=%v", base.Text.Size, small.Text.Size, large.Text.Size)
	}
	if math.Abs(small.Space-base.Space*0.5) > 1e-6 || math.Abs(large.Space-base.Space*2.0) > 1e-6 {
		t.Fatalf("Space scaling mismatch: base=%v small=%v large=%v", base.Space, small.Space, large.Space)
	}
	if math.Abs(small.IconSize-base.IconSize*0.5) > 1e-6 || math.Abs(large.IconSize-base.IconSize*2.0) > 1e-6 {
		t.Fatalf("IconSize scaling mismatch: base=%v small=%v large=%v", base.IconSize, small.IconSize, large.IconSize)
	}
	if math.Abs(small.Radius-base.Radius*0.5) > 1e-6 || math.Abs(large.Radius-base.Radius*2.0) > 1e-6 {
		t.Fatalf("Radius scaling mismatch: base=%v small=%v large=%v", base.Radius, small.Radius, large.Radius)
	}
	if math.Abs(large.ButtonPad.Top-base.ButtonPad.Top*2.0) > 1e-6 {
		t.Fatalf("ButtonPad scaling mismatch: base=%v large=%v", base.ButtonPad, large.ButtonPad)
	}
	if titlebarHidden && scaledHeaderHeight(0.5) < 30 {
		t.Fatalf("scaledHeaderHeight(0.5) = %v, want >= 30 on macOS for traffic lights", scaledHeaderHeight(0.5))
	}
}

func TestSystemFontDiscoveryLoadingAndAppearanceControls(t *testing.T) {
	cat := discoverSystemFonts()
	if !cat.ready {
		t.Fatal("discoverSystemFonts returned ready=false")
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		if len(cat.Families) == 0 {
			t.Fatal("expected discovered system fonts on desktop OS")
		}
	}

	var uiFam, monoFam string
	for _, fam := range cat.Families {
		if uiFam == "" && !fam.Mono {
			uiFam = fam.Name
		}
		if monoFam == "" && fam.Mono {
			monoFam = fam.Name
		}
	}
	if runtime.GOOS == "darwin" && (uiFam == "" || monoFam == "") {
		t.Fatalf("expected both proportional and monospace fonts on macOS, got ui=%q mono=%q (total=%d)", uiFam, monoFam, len(cat.Families))
	}

	// Options helpers always put "" first and preserve unknown custom entries.
	uiOpts := uiFontOptions(cat, "Custom Missing Font")
	if len(uiOpts) < 2 || uiOpts[0] != "" || uiOpts[len(uiOpts)-1] != "Custom Missing Font" {
		t.Fatalf("unexpected uiFontOptions: %v", uiOpts[:min(len(uiOpts), 5)])
	}
	termOpts := monoFontOptions(cat, "Missing Mono")
	if len(termOpts) < 2 || termOpts[0] != "" || termOpts[len(termOpts)-1] != "Missing Mono" {
		t.Fatalf("unexpected monoFontOptions: %v", termOpts[:min(len(termOpts), 5)])
	}

	m := newShortcutsTestModel(t)
	signal.Set(m.Fonts, cat)
	signal.Set(m.FontsGen, 1)
	signal.Set(m.settings.Page, "settings")
	signal.Set(m.settings.Section, "appearance")

	p, env := newSpyProbe(t, m)

	// Verify Appearance controls exist in the accessibility tree.
	sem := p.Semantics()
	if _, ok := p.Find("Chat font size"); !ok {
		t.Fatal("missing chat font size control")
	}
	if _, ok := sem.Find(ggui.RoleSlider, "UI scale"); !ok {
		t.Fatal("missing UI scale slider in Appearance settings")
	}
	if _, ok := sem.Find(ggui.RoleCombobox, "UI font"); !ok {
		t.Fatal("missing UI font combobox in Appearance settings")
	}
	for _, name := range []string{"Code font", "Terminal font"} {
		if _, ok := sem.Find(ggui.RoleCombobox, name); !ok {
			t.Fatalf("missing %s combobox in Appearance settings", name)
		}
	}

	if uiFam != "" && monoFam != "" {
		origDefault := *env
		signal.Update(m.Prefs, func(pr prefs) prefs {
			pr.UIFont = uiFam
			pr.CodeFont = monoFam
			pr.TerminalFont = monoFam
			return pr.normalized()
		})
		p.Frame()
		afterEnv := *env
		sig, ok := afterEnv.Get(fontEnvKey)
		if !ok || sig.ui == nil || sig.code == nil || sig.term == nil {
			t.Fatalf("expected resolved UI and terminal fonts in Env, got %+v (ok=%v)", sig, ok)
		}
		if afterEnv == origDefault {
			t.Fatal("changing UI/terminal fonts did not update Env")
		}

		// Clearing back to system default restores nil overrides.
		signal.Update(m.Prefs, func(pr prefs) prefs {
			pr.UIFont = ""
			pr.CodeFont = ""
			pr.TerminalFont = ""
			return pr.normalized()
		})
		p.Frame()
		sig, _ = env.Get(fontEnvKey)
		if sig.ui != nil || sig.code != nil || sig.term != nil {
			t.Fatalf("clearing fonts left overrides in Env: %+v", sig)
		}
	}
}

func FuzzParseSubfamilyStyle(f *testing.F) {
	seeds := []string{
		"", "Regular", "Bold", "Italic", "Bold Italic", "SemiBold", "Semi-Bold Italic",
		"ExtraLight", "Ultra Light Oblique", "Medium", "Heavy", "Black", "Thin Slanted",
		"DemiBold", "Hairline", "Condensed Bold", "12345", "가나다 Bold",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		w, _ := parseSubfamilyStyle(s)
		if w < ggui.WeightThin || w > ggui.WeightBlack {
			t.Fatalf("parseSubfamilyStyle(%q) returned out-of-range weight %d", s, w)
		}
	})
}

func FuzzStepUIScale(f *testing.F) {
	f.Add(100, []byte{1, 1, 0, 2, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1})
	f.Add(50, []byte{0, 0, 0, 1})
	f.Add(117, []byte{1, 0, 0, 2})
	f.Add(0, []byte{1, 0})
	f.Fuzz(func(t *testing.T, initial int, ops []byte) {
		p0 := defaultPrefs()
		p0.UIScale = initial
		m := &model{Prefs: ggui.State(p0.normalized())}
		check := func() {
			p := signal.Peek(m.Prefs)
			if p.UIScale < minUIScale || p.UIScale > maxUIScale {
				t.Fatalf("UIScale out of range: %d", p.UIScale)
			}
			f := p.uiScaleFactor()
			if f < 0.5 || f > 2.0 {
				t.Fatalf("uiScaleFactor out of range: %v", f)
			}
		}
		check()
		for _, op := range ops {
			switch op % 3 {
			case 0:
				m.zoomOut()
			case 1:
				m.zoomIn()
			case 2:
				m.zoomReset()
				if got := signal.Peek(m.Prefs).UIScale; got != defaultUIScale {
					t.Fatalf("zoomReset gave %d, want %d", got, defaultUIScale)
				}
			}
			check()
		}
	})
}

// Settings from before the code font keep code in the terminal's font,
// which was then every monospaced font's; once written down, an empty code
// font stays the platform's.
func TestSettingsFromBeforeTheCodeFontKeepCodeInTheTerminals(t *testing.T) {
	cases := []struct{ body, code string }{
		{`{"terminal_font": "JetBrains Mono"}`, "JetBrains Mono"},
		{`{"terminal_font": "JetBrains Mono", "code_font": ""}`, ""},
		{`{"terminal_font": "JetBrains Mono", "code_font": "Iosevka"}`, "Iosevka"},
		{`{}`, ""},
		{`not json`, ""},
	}
	for _, c := range cases {
		p := defaultPrefs()
		_ = json.Unmarshal([]byte(c.body), &p)
		if got := splitCodeFont(p, []byte(c.body)).CodeFont; got != c.code {
			t.Errorf("%s: code font %q, want %q", c.body, got, c.code)
		}
	}
}

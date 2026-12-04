package blockview

import (
	"image/color"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/inspect"
	uitheme "github.com/ironpark/ggui/ui/theme"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestPluginChartNewTypesSizingAndOnChange(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")

	tree := &protocol.UiNode{
		Kind: "column",
		Gap:  8,
		Children: []*protocol.UiNode{
			{
				Id:        "/area",
				Kind:      "chart",
				Chart:     "area",
				Text:      "Latency Area",
				MaxHeight: 150,
				Change:    true,
				Labels:    []string{"T1", "T2", "T3", "T4"},
				Series:    []*protocol.UiSeries{{Name: "Latency", Tone: "accent", Values: []float64{12, 34, 22, 48}}},
			},
			{
				Id:        "/stack",
				Kind:      "chart",
				Chart:     "stacked-bar",
				Text:      "Build Stack",
				MaxHeight: 150,
				Labels:    []string{"W1", "W2"},
				Series: []*protocol.UiSeries{
					{Name: "Pass", Tone: "success", Values: []float64{10, 14}},
					{Name: "Fail", Tone: "danger", Values: []float64{2, 1}},
				},
			},
			{
				Id:        "/heat",
				Kind:      "chart",
				Chart:     "heatmap",
				Text:      "Heat Grid",
				MaxHeight: 150,
				Change:    true,
				Labels:    []string{"C1", "C2", "C3"},
				Series: []*protocol.UiSeries{
					{Name: "R1", Tone: "accent", Values: []float64{1, 5, 9}},
					{Name: "R2", Tone: "success", Values: []float64{4, 8, 2}},
				},
			},
		},
	}

	type ev struct{ id, kind, value string }
	var evs []ev
	p := NewUiTreeProbe(tree, func(id, kind, value string) {
		evs = append(evs, ev{id, kind, value})
	}, ggui.Sz(560, 520))
	defer p.Close()

	p.Draw(ggfx.NewImage(560, 520))
	sem := p.Semantics()
	semStr := sem.String()
	for _, want := range []string{"Latency Area", "Build Stack", "Heat Grid"} {
		if !strings.Contains(semStr, want) {
			t.Fatalf("chart semantics missing %q:\n%s", want, semStr)
		}
	}

	center := func(r ggui.Rect) ggui.Point {
		return ggui.Pt(r.Origin.X+r.Size.W/2, r.Origin.Y+r.Size.H/2)
	}
	areaSem, ok := sem.Find(ggui.RoleGroup, "Latency Area")
	if !ok {
		t.Fatalf("Latency Area RoleGroup not found:\n%s", semStr)
	}
	p.Click(center(areaSem.Rect))
	p.Frame()

	heatSem, ok := sem.Find(ggui.RoleGroup, "Heat Grid")
	if !ok {
		t.Fatalf("Heat Grid RoleGroup not found:\n%s", semStr)
	}
	p.Click(center(heatSem.Rect))
	p.Frame()

	var gotArea, gotHeat bool
	for _, e := range evs {
		if e.id == "/area" && e.kind == protocol.UiChange && e.value != "" {
			gotArea = true
		}
		if e.id == "/heat" && e.kind == protocol.UiChange && e.value != "" {
			gotHeat = true
		}
	}
	if !gotArea || !gotHeat {
		t.Fatalf("expected area and heatmap onChange events, got %+v", evs)
	}
}

func TestPluginChartSizingAndBoundarySafety(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")

	capTree := &protocol.UiNode{
		Kind: "column",
		Children: []*protocol.UiNode{
			{
				Id:        "/cap",
				Kind:      "chart",
				Chart:     "area",
				Text:      "Capped",
				MaxHeight: 110,
				Labels:    []string{"A", "B", "C"},
				Series:    []*protocol.UiSeries{{Name: "S", Values: []float64{1, 2, 3}}},
			},
		},
	}
	pCap := NewUiTreeProbe(capTree, nil, ggui.Sz(560, 480))
	defer pCap.Close()
	szCap := pCap.Draw(ggfx.NewImage(560, 480))
	if szCap.H > 160 {
		t.Fatalf("expected maxHeight=110 chart height <= 160, got %v", szCap.H)
	}

	expTree := &protocol.UiNode{
		Kind: "column",
		Fill: true,
		Children: []*protocol.UiNode{
			{
				Id:     "/exp",
				Kind:   "chart",
				Chart:  "area",
				Text:   "Expanded",
				Grow:   1,
				Labels: []string{"A", "B", "C"},
				Series: []*protocol.UiSeries{{Name: "S", Values: []float64{1, 2, 3}}},
			},
		},
	}
	pExp := NewUiTreeProbe(expTree, nil, ggui.Sz(560, 480))
	defer pExp.Close()
	szExp := pExp.Draw(ggfx.NewImage(560, 480))
	if szExp.H <= szCap.H+100 {
		t.Fatalf("expected fill+grow chart (%v) taller than capped chart (%v)", szExp.H, szCap.H)
	}

	// Empty series & uneven series + disabled onChange click safety.
	for _, node := range []*protocol.UiNode{
		{Id: "/empty", Kind: "chart", Chart: "heatmap", Text: "Empty", Change: true},
		{
			Id:     "/uneven",
			Kind:   "chart",
			Chart:  "heatmap",
			Text:   "Uneven",
			Change: false,
			Labels: []string{"C1", "C2", "C3"},
			Series: []*protocol.UiSeries{
				{Name: "A", Values: []float64{1, 2, 3}},
				{Name: "B", Values: []float64{4}},
			},
		},
	} {
		var fired int
		p := NewUiTreeProbe(node, func(_, _, _ string) { fired++ }, ggui.Sz(480, 240))
		p.Draw(ggfx.NewImage(480, 240))
		p.Click(ggui.Pt(240, 120))
		p.Frame()
		p.Close()
		if fired != 0 {
			t.Fatalf("expected 0 events for %s, got %d", node.GetId(), fired)
		}
	}
}

func TestSeriesToneColorUsesThemeChartPalette(t *testing.T) {
	for _, tc := range []struct {
		name string
		th   *uitheme.Theme
	}{
		{"dark", skin.Theme(skin.Dark)},
		{"light", skin.Theme(skin.Light)},
	} {
		env := tc.th.Apply(ggui.Env{})
		var resolved [5]color.NRGBA
		for i := range 5 {
			got := ggui.ResolveColor(seriesToneColor(i, ""), env)
			want := ggui.ResolveColor(uitheme.ChartColor(i), env)
			if got == nil || want == nil {
				t.Fatalf("%s chart color %d resolved nil: got=%v want=%v", tc.name, i, got, want)
			}
			g := color.NRGBAModel.Convert(got).(color.NRGBA)
			w := color.NRGBAModel.Convert(want).(color.NRGBA)
			if g != w {
				t.Fatalf("%s series %d color = %+v, want theme ChartColor(%d) %+v", tc.name, i, g, i, w)
			}
			resolved[i] = g
		}
		// Wraps cleanly for indices >= 5 and negative indices.
		wrap := color.NRGBAModel.Convert(ggui.ResolveColor(seriesToneColor(7, ""), env)).(color.NRGBA)
		if wrap != resolved[2] {
			t.Fatalf("%s series 7 wrapped to %+v, want %+v", tc.name, wrap, resolved[2])
		}
		// Explicit tone overrides the chart palette.
		danger := color.NRGBAModel.Convert(ggui.ResolveColor(seriesToneColor(0, "danger"), env)).(color.NRGBA)
		wantDanger := color.NRGBAModel.Convert(ggui.ResolveColor(toneColor("danger"), env)).(color.NRGBA)
		if danger != wantDanger {
			t.Fatalf("%s explicit danger tone = %+v, want %+v", tc.name, danger, wantDanger)
		}
	}

	// Untoned multi-series heatmap resolves distinct per-row palette colors
	// from theme.ChartColor rather than one shared accent color, and paints
	// both rows' cells cleanly in headless probe rendering.
	node := &protocol.UiNode{
		Id:     "/hm-palette",
		Kind:   "chart",
		Chart:  "heatmap",
		Labels: []string{"A", "B"},
		Series: []*protocol.UiSeries{
			{Name: "S0", Values: []float64{10, 10}},
			{Name: "S1", Values: []float64{10, 10}},
		},
	}
	for _, tc := range []struct {
		name string
		th   *uitheme.Theme
	}{
		{"dark", skin.Theme(skin.Dark)},
		{"light", skin.Theme(skin.Light)},
	} {
		v := newTreeView(nil, "test:chart", "", newBlockForm(), node)
		box, ok := v.chartNode(node).(*pluginChartBox)
		if !ok {
			t.Fatalf("%s: expected *pluginChartBox, got %T", tc.name, v.chartNode(node))
		}
		hm, ok := box.inner.(*pluginHeatmapCanvas)
		if !ok {
			t.Fatalf("%s: expected *pluginHeatmapCanvas, got %T", tc.name, box.inner)
		}
		env := tc.th.Apply(ggui.Env{})
		box.Layout(ggui.Constraints{MaxW: 360, MaxH: 180}, env)
		if len(hm.rowTones) != 2 {
			t.Fatalf("%s: expected 2 resolved heatmap row tones, got %d", tc.name, len(hm.rowTones))
		}
		r0 := color.NRGBAModel.Convert(hm.rowTones[0]).(color.NRGBA)
		r1 := color.NRGBAModel.Convert(hm.rowTones[1]).(color.NRGBA)
		w0 := color.NRGBAModel.Convert(ggui.ResolveColor(uitheme.ChartColor(0), env)).(color.NRGBA)
		w1 := color.NRGBAModel.Convert(ggui.ResolveColor(uitheme.ChartColor(1), env)).(color.NRGBA)
		if r0 != w0 || r1 != w1 {
			t.Fatalf("%s: heatmap row tones = (%+v, %+v), want (%+v, %+v)", tc.name, r0, r1, w0, w1)
		}
		if r0 == r1 {
			t.Fatalf("%s: expected untoned heatmap rows 0 and 1 to use distinct theme chart colors, both resolved %+v", tc.name, r0)
		}
		c0 := color.NRGBAModel.Convert(blendHeatmapColor(hm.colSurface2, hm.rowTones[0], 1)).(color.NRGBA)
		c1 := color.NRGBAModel.Convert(blendHeatmapColor(hm.colSurface2, hm.rowTones[1], 1)).(color.NRGBA)
		if c0 == c1 {
			t.Fatalf("%s: expected blended heatmap cell fills for rows 0 and 1 to differ, both %+v", tc.name, c0)
		}
	}

	p := NewUiTreeProbe(node, nil, ggui.Sz(360, 180))
	defer p.Close()
	p.Frame()
	sem := p.Semantics()
	if _, ok := sem.Find(ggui.RoleCell, "S0 A: 10"); !ok {
		t.Fatalf("missing heatmap cell S0 A in semantics:\n%s", sem.String())
	}
	if _, ok := sem.Find(ggui.RoleCell, "S1 A: 10"); !ok {
		t.Fatalf("missing heatmap cell S1 A in semantics:\n%s", sem.String())
	}
}

func TestBlockviewShrinkableAndOverflowTooltip(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")

	const longPill = "very-long-status-pill-label-that-definitely-overflows-narrow-row"
	const shortPill = "ok"

	tree := &protocol.UiNode{
		Kind: "column",
		Gap:  8,
		Children: []*protocol.UiNode{
			{
				Id:   "/row-overflow",
				Kind: "row",
				Gap:  6,
				Children: []*protocol.UiNode{
					{Id: "/p-long", Kind: "pill", Text: longPill},
					{Id: "/sp", Kind: "spacer"},
					{Id: "/act", Kind: "button", Text: "Run", Tap: true},
				},
			},
			{
				Id:   "/row-fits",
				Kind: "row",
				Gap:  6,
				Children: []*protocol.UiNode{
					{Id: "/p-short", Kind: "pill", Text: shortPill},
					{Id: "/sp2", Kind: "spacer"},
				},
			},
			{
				Id:      "/ghost-btn",
				Kind:    "button",
				Variant: "ghost",
				Text:    "Deploy service",
				Tap:     true,
				Badges:  []*protocol.UiBadge{{Text: "v2", Variant: "soft"}},
			},
		},
	}

	p := NewUiTreeProbe(tree, nil, ggui.Sz(280, 220))
	defer p.Close()
	var deployRect ggui.Rect
	var foundDeploy bool
	p.OnInspect(func(f *inspect.Frame) {
		f.DescribeAll()
		for _, n := range f.Nodes {
			if n.Label == "Deploy service" && n.Name == "Text" {
				deployRect = n.Rect
				foundDeploy = true
			}
		}
	})
	p.Frame()
	p.Settle(time.Second)

	// Run button stays completely inside the 280px viewport while pills shrink.
	runBtn, ok := p.Semantics().Find(ggui.RoleButton, "Run")
	if !ok {
		t.Fatalf("Run button missing:\n%s", p.Semantics().String())
	}
	if runBtn.Rect.Origin.X+runBtn.Rect.Size.W > 280.5 {
		t.Fatalf("Run button pushed out of 280px row: rect=%v", runBtn.Rect)
	}

	// Stretched ghost button with non-mono badge stays left-aligned (without leftFill).
	ghostBtn, ok := p.Semantics().Find(ggui.RoleButton, "Deploy service")
	if !ok {
		t.Fatalf("Deploy service ghost button missing:\n%s", p.Semantics().String())
	}
	if !foundDeploy {
		t.Fatalf("Deploy service text widget missing from inspect frame")
	}
	if deployRect.Origin.X-ghostBtn.Rect.Origin.X > 24 {
		t.Fatalf("expected left-aligned ghost button label, got labelX=%.1f btnX=%.1f", deployRect.Origin.X, ghostBtn.Rect.Origin.X)
	}

	countText := func(label string) int {
		n := 0
		for _, node := range p.Semantics().Nodes(ggui.RoleText) {
			if node.Name == label {
				n++
			}
		}
		return n
	}

	// Hovering the short (untruncated) pill must NOT open an overflow tooltip.
	shortNode, ok := p.Semantics().Find(ggui.RoleText, shortPill)
	if !ok {
		t.Fatalf("short pill text missing:\n%s", p.Semantics().String())
	}
	p.Move(shortNode.Rect.Center())
	p.Advance(time.Second)
	p.Frame()
	if got := countText(shortPill); got != 1 {
		t.Fatalf("untruncated pill opened unexpected tooltip (text count=%d)", got)
	}

	// Hovering the truncated long pill opens the overflow tooltip with full text.
	longNode, ok := p.Semantics().Find(ggui.RoleText, longPill)
	if !ok {
		t.Fatalf("long pill text missing:\n%s", p.Semantics().String())
	}
	p.Move(longNode.Rect.Center())
	p.Advance(time.Second)
	p.Frame()
	if got := countText(longPill); got < 2 {
		t.Fatalf("truncated pill did not open overflow tooltip (text count=%d):\n%s", got, p.Semantics().String())
	}
}

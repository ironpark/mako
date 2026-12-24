package svgdraw

import (
	"image/color"
	"testing"
)

func TestPrefersColorSchemeDarkAndLight(t *testing.T) {
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="120" height="60" viewBox="0 0 120 60">
  <style>
    :root { --bg: #ffffff; --fg: #111111; }
    .bg { fill: var(--bg); }
    .box { fill: #222222; }
    .label { fill: #111111; font: 700 20px sans-serif; }
    @media (prefers-color-scheme: dark) {
      :root { --bg: #0d1117; --fg: #f0f6fc; }
      .label { fill: var(--fg); }
    }
    @media screen and (prefers-color-scheme: dark) {
      .box { fill: #3fb950; }
    }
    @media (prefers-color-scheme: light) {
      .box { fill: #cf222e; }
    }
  </style>
  <rect class="bg" width="120" height="60"/>
  <rect class="box" x="6" y="6" width="30" height="30"/>
  <text class="label" x="45" y="38">OK</text>
</svg>`)

	lightPic, ok := DrawWithOptions(svg, Options{Dark: false, CurrentColor: color.NRGBA{0x1a, 0x1a, 0x1e, 0xff}})
	if !ok || lightPic.Pixels == nil {
		t.Fatal("light SVG failed to draw")
	}
	darkPic, ok := DrawWithOptions(svg, Options{Dark: true, CurrentColor: color.NRGBA{0xfa, 0xfa, 0xfa, 0xff}})
	if !ok || darkPic.Pixels == nil {
		t.Fatal("dark SVG failed to draw")
	}

	// Background at (2, 2): white in light mode, #0d1117 in dark mode.
	lbg := lightPic.Pixels.RGBAAt(2, 2)
	dbg := darkPic.Pixels.RGBAAt(2, 2)
	if lbg.R < 240 || lbg.G < 240 || lbg.B < 240 {
		t.Errorf("light bg = %v, want white", lbg)
	}
	if dbg.R > 30 || dbg.G > 30 || dbg.B > 40 || dbg.A != 255 {
		t.Errorf("dark bg = %v, want #0d1117", dbg)
	}

	// Box at (20, 20) scaled by Scale: #cf222e (red) in light mode, #3fb950 (green) in dark mode.
	lbox := lightPic.Pixels.RGBAAt(20*Scale, 20*Scale)
	dbox := darkPic.Pixels.RGBAAt(20*Scale, 20*Scale)
	if lbox.R < 180 || lbox.G > 60 {
		t.Errorf("light box = %v, want red (#cf222e)", lbox)
	}
	if dbox.G < 160 || dbox.R > 90 {
		t.Errorf("dark box = %v, want green (#3fb950)", dbox)
	}

	// CSS-styled <text class="label"> stays in svgx (0 extracted static Labels)
	// and renders bright pixels in dark mode.
	if len(darkPic.Labels) != 0 {
		t.Errorf("expected CSS-styled text to render in svgx (0 Labels), got %d", len(darkPic.Labels))
	}
	brightTextPx := 0
	for y := 10 * Scale; y < 50*Scale; y++ {
		for x := 42 * Scale; x < 115*Scale; x++ {
			c := darkPic.Pixels.RGBAAt(x, y)
			if c.R > 200 && c.G > 200 && c.B > 200 {
				brightTextPx++
			}
		}
	}
	if brightTextPx < 20 {
		t.Errorf("dark mode CSS-styled text bright pixels = %d, want >= 20", brightTextPx)
	}
}

func TestCurrentColorStaticAndAnimated(t *testing.T) {
	ink := color.NRGBA{0xfa, 0xfa, 0xfa, 0xff}

	// Static SVG using fill="currentColor" on both shape and text.
	staticSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="80" height="40" viewBox="0 0 80 40">
  <rect x="4" y="4" width="24" height="24" fill="currentColor"/>
  <text x="36" y="24" fill="currentColor">Hi</text>
</svg>`)

	pic, ok := DrawWithOptions(staticSVG, Options{Dark: true, CurrentColor: ink})
	if !ok || pic.Pixels == nil {
		t.Fatal("currentColor static SVG failed to draw")
	}
	px := pic.Pixels.RGBAAt(16*Scale, 16*Scale)
	if px.R < 240 || px.G < 240 || px.B < 240 || px.A != 255 {
		t.Errorf("currentColor rect pixel = %v, want near-white %v", px, ink)
	}
	if len(pic.Labels) != 1 {
		t.Fatalf("expected 1 static label, got %d", len(pic.Labels))
	}
	lc := color.NRGBAModel.Convert(pic.Labels[0].color).(color.NRGBA)
	if lc != ink {
		t.Errorf("currentColor label color = %v, want %v", lc, ink)
	}

	// Animated SVG must preserve currentColor in the parsed svgx.Document so
	// widget.SVG resolves it dynamically against the live theme.
	animSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 40 40">
  <circle cx="20" cy="20" r="10" fill="currentColor">
    <animate attributeName="r" values="8;12;8" dur="1s" repeatCount="indefinite"/>
  </circle>
</svg>`)
	animPic, ok := DrawWithOptions(animSVG, Options{Dark: true, CurrentColor: ink})
	if !ok || animPic.Doc == nil {
		t.Fatal("animated currentColor SVG failed to draw")
	}
	if !animPic.Doc.UsesCurrentColor() {
		t.Fatal("animated svgx.Document lost currentColor during cleaning")
	}
}

func TestRewriteColorSchemeCSSMediaNegationAndNesting(t *testing.T) {
	css := `
/* @media (prefers-color-scheme: dark) { .commented { fill: red; } } */
.base { content: "}"; fill: #111; }
@media not (prefers-color-scheme: light) { .not-light { fill: #eee; } }
@supports (fill: red) {
  @media (prefers-color-scheme: dark) { .nested-dark { fill: #0f0; } }
  @media (prefers-color-scheme: light) { .nested-light { fill: #f00; } }
}
@media (prefers-reduced-motion: reduce) { .motion { animation: none; } }
`
	darkOut := rewriteColorSchemeCSS(css, true)
	lightOut := rewriteColorSchemeCSS(css, false)

	for _, want := range []string{".not-light { fill: #eee; }", ".nested-dark { fill: #0f0; }", "@media (prefers-reduced-motion: reduce)"} {
		if !containsFold(darkOut, want) {
			t.Errorf("dark CSS missing %q:\n%s", want, darkOut)
		}
	}
	if containsFold(darkOut, ".nested-light") {
		t.Errorf("dark CSS kept light-only rule:\n%s", darkOut)
	}
	if containsFold(lightOut, ".not-light") || containsFold(lightOut, ".nested-dark") {
		t.Errorf("light CSS kept dark-only rule:\n%s", lightOut)
	}
	if !containsFold(lightOut, ".nested-light { fill: #f00; }") {
		t.Errorf("light CSS missing light rule:\n%s", lightOut)
	}
}

func FuzzRewriteColorSchemeCSS(f *testing.F) {
	f.Add(`@media (prefers-color-scheme: dark) { .a { fill: #fff; } }`)
	f.Add(`@media screen and (prefers-color-scheme: light), print { .b { content: "{"; } }`)
	f.Add(`@supports (x: 1) { @media not (prefers-color-scheme: dark) { :root { --c: #000; } } }`)
	f.Add(`@media (prefers-color-scheme: dark) { /* unclosed`)
	f.Fuzz(func(t *testing.T, css string) {
		if len(css) > 16<<10 {
			return
		}
		_ = rewriteColorSchemeCSS(css, true)
		_ = rewriteColorSchemeCSS(css, false)
	})
}

package mdview

import (
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

type themeSpyHost struct {
	Base
	dark      bool
	requested []string
}

func (h *themeSpyHost) Dark() bool { return h.dark }

func (h *themeSpyHost) Image(dest string) *ggui.StateValue[Image] {
	h.requested = append(h.requested, dest)
	return ggui.State(Image{Loading: true})
}

func TestPictureSourcePrefersColorScheme(t *testing.T) {
	blockHTML := `<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/logo-dark.svg 2x, assets/logo-dark-1x.svg 1x">
    <source media="(prefers-color-scheme: light)" srcset="assets/logo-light.svg">
    <img alt="Logo" src="assets/logo-fallback.svg" width="200">
  </picture>
</p>`

	inlineHTML := `Check <picture><source media="(prefers-color-scheme: dark)" srcset="dark.svg"><img alt="icon" src="light.svg"></picture> here.`

	for _, tc := range []struct {
		name string
		src  string
		dark bool
		want []string
	}{
		{name: "block dark", src: blockHTML, dark: true, want: []string{"assets/logo-dark.svg"}},
		{name: "block light", src: blockHTML, dark: false, want: []string{"assets/logo-light.svg"}},
		{name: "inline dark", src: inlineHTML, dark: true, want: []string{"dark.svg"}},
		{name: "inline light", src: inlineHTML, dark: false, want: []string{"light.svg"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &themeSpyHost{dark: tc.dark}
			if tc.src == inlineHTML {
				p := ggui.NewProbe(Column(expandHost{h}, tc.src), ggui.Sz(600, 200))
				defer p.Close()
				p.Frame()
			} else {
				p := ggui.NewProbe(Column(h, tc.src), ggui.Sz(600, 200))
				defer p.Close()
				p.Frame()
			}
			if !slices.Equal(h.requested, tc.want) {
				t.Fatalf("requested = %v, want %v", h.requested, tc.want)
			}
		})
	}
}

type expandHost struct {
	*themeSpyHost
}

func (expandHost) ExpandInlineImages() bool { return true }

func TestGitHubModeOnlyFragments(t *testing.T) {
	src := "![Logo](banner-dark.svg#gh-dark-mode-only)\n![Logo](banner-light.svg#gh-light-mode-only)\n"

	darkHost := &themeSpyHost{dark: true}
	pDark := ggui.NewProbe(Column(darkHost, src), ggui.Sz(600, 200))
	defer pDark.Close()
	pDark.Frame()
	if !slices.Equal(darkHost.requested, []string{"banner-dark.svg#gh-dark-mode-only"}) {
		t.Fatalf("dark mode requested %v", darkHost.requested)
	}

	lightHost := &themeSpyHost{dark: false}
	pLight := ggui.NewProbe(Column(lightHost, src), ggui.Sz(600, 200))
	defer pLight.Close()
	pLight.Frame()
	if !slices.Equal(lightHost.requested, []string{"banner-light.svg#gh-light-mode-only"}) {
		t.Fatalf("light mode requested %v", lightHost.requested)
	}
}

// inlineSVGs is a host that draws an <svg> as img, noting what it was given.
type inlineSVGs struct {
	Base
	img *ggui.StateValue[Image]
	got *[]string
}

func (h inlineSVGs) SVG(src string) *ggui.StateValue[Image] {
	*h.got = append(*h.got, src)
	return h.img
}

// An <svg> in the page is the host's to draw, whole; its own text and styles
// never show, drawn or not.
func TestInlineSVGIsDrawnByTheHost(t *testing.T) {
	const svg = `<svg xmlns="http://www.w3.org/2000/svg" width="60" height="30" viewBox="0 0 60 30">
  <style>
    @media (prefers-color-scheme: dark) { rect { fill: #112233; } }
  </style>
  <rect width="60" height="30"/>
</svg>`
	const src = "<div align=\"center\">\n" + svg + "\n</div>\n\nAfter"
	pic := ggfx.NewImage(60, 30)
	defer pic.Deallocate()

	var got []string
	img := ggui.State(Image{Loading: true})
	p := ggui.NewProbe(Column(inlineSVGs{img: img, got: &got}, src), ggui.Sz(400, 120))
	defer p.Close()
	shown := func() (picture bool) {
		t.Helper()
		p.Frame()
		if page := p.Semantics().String(); strings.Contains(page, "prefers-color-scheme") || !strings.Contains(page, "After") {
			t.Fatalf("the page does not read as it should:\n%s", page)
		}
		_, picture = p.Semantics().Find(ggui.RoleImage, "svg")
		return picture
	}
	if shown() {
		t.Fatal("a picture shows before it is drawn")
	}
	if !slices.Equal(got, []string{svg}) {
		t.Fatalf("the host was given %q", got)
	}
	signal.Set(img, Image{Img: pic, Size: ggui.Sz(60, 30)})
	if !shown() {
		t.Fatal("the drawn <svg> does not show")
	}
	signal.Set(img, Image{Err: "not an SVG"})
	if shown() {
		t.Fatal("an <svg> that cannot be drawn shows")
	}
}

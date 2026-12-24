package mdview

import (
	"slices"
	"testing"

	"github.com/ironpark/ggui"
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

func TestInlineSVGBlockDarkAndLight(t *testing.T) {
	src := `<div align="center">
<svg xmlns="http://www.w3.org/2000/svg" width="60" height="30" viewBox="0 0 60 30">
  <style>
    rect { fill: #ffffff; }
    @media (prefers-color-scheme: dark) { rect { fill: #112233; } }
  </style>
  <rect width="60" height="30"/>
</svg>
</div>`

	for _, dark := range []bool{false, true} {
		h := &themeSpyHost{dark: dark}
		p := ggui.NewProbe(Column(h, src), ggui.Sz(400, 120))
		p.Frame()
		if _, ok := p.Semantics().Find(ggui.RoleImage, "svg"); !ok {
			t.Fatalf("dark=%v: inline <svg> block was not rendered as RoleImage", dark)
		}
		if _, leaked := p.Semantics().Find(ggui.RoleText, "prefers-color-scheme"); leaked {
			t.Fatalf("dark=%v: raw CSS leaked into rendered text", dark)
		}
		p.Close()
	}
}

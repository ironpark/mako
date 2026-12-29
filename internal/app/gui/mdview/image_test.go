package mdview

import (
	"bytes"
	"image"
	"image/color"
	"image/gif"
	"testing"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"github.com/yuin/goldmark/text"

	"github.com/ironpark/mako/internal/app/gui/svgdraw"
)

// A paragraph of images alone, a README's badges in their links or an
// <img> among them, shows as images; one with words among them does not.
func TestAParagraphOfImagesShowsThem(t *testing.T) {
	r := &mdRenderer{host: Base{}}
	pics := func(src string) ([]mdPicture, bool) {
		r.src = []byte(src)
		doc := markdown.Parser().Parse(text.NewReader(r.src))
		return r.picturesOnly(doc.FirstChild())
	}
	got, ok := pics("[![CI](https://ci/badge.svg)](https://ci) ![logo](logo.png)\n<img src=\"shot.png\" width=\"300\">")
	if !ok || len(got) != 3 {
		t.Fatalf("pictures %+v, %v", got, ok)
	}
	if got[0].dest != "https://ci/badge.svg" || got[0].link != "https://ci" || got[0].alt != "CI" {
		t.Errorf("a badge in its link: %+v", got[0])
	}
	if got[1].dest != "logo.png" || got[1].link != "" {
		t.Errorf("an image: %+v", got[1])
	}
	if got[2].dest != "shot.png" || got[2].width != 300 {
		t.Errorf("an <img>: %+v", got[2])
	}
	if _, ok := pics("See ![logo](logo.png) here."); ok {
		t.Error("an image among words shows as an image")
	}
}

// Inline HTML tags style the text up to the tag that closes them.
func TestInlineTagsStyleTheirText(t *testing.T) {
	for tag, want := range map[string]func(mdStyle) bool{
		"<b>":                  func(s mdStyle) bool { return s.text.Weight == ggui.WeightBold },
		"<em>":                 func(s mdStyle) bool { return s.italic },
		"<kbd>":                func(s mdStyle) bool { return s.code },
		"<del>":                func(s mdStyle) bool { return s.strike },
		`<a href="https://x">`: func(s mdStyle) bool { return s.link == "https://x" },
	} {
		name, closing, ok := htmlTagName(tag)
		if !ok || closing || !want(mdStyle{}.tagged(name, tag)) {
			t.Errorf("%s: name %q, closing %v, ok %v", tag, name, closing, ok)
		}
	}
	if name, closing, ok := htmlTagName("</B>"); !ok || !closing || name != "b" {
		t.Errorf("a closing tag: %q %v %v", name, closing, ok)
	}
	if _, _, ok := htmlTagName("<br/>"); ok {
		t.Error("a tag that closes itself opens one")
	}
}

// An image is drawn at its own size, or the one asked for keeping its
// shape, and no wider than the page.
func TestAnImageFitsThePage(t *testing.T) {
	img := ggfx.NewImage(4, 2)
	defer img.Deallocate()
	for _, c := range []struct {
		size, want ggui.Size
		room       float64
		got        ggui.Size
	}{
		{ggui.Sz(400, 200), ggui.Size{}, 800, ggui.Sz(400, 200)},
		{ggui.Sz(2000, 1000), ggui.Size{}, 800, ggui.Sz(800, 400)},
		{ggui.Sz(400, 200), ggui.Sz(100, 0), 800, ggui.Sz(100, 50)},
		{ggui.Sz(400, 200), ggui.Sz(0, 50), 800, ggui.Sz(100, 50)},
	} {
		f := &fitImage{media: Image{Img: img, Size: c.size}, size: c.size, want: c.want}
		if got := f.Layout(ggui.Loose(ggui.Sz(c.room, 2000)), ggui.Env{}); got != c.got {
			t.Errorf("%v asked %v in %v: %v, want %v", c.size, c.want, c.room, got, c.got)
		}
	}
}

// An SVG is drawn from its paths, sized as its view box; one that cannot
// be drawn is none.
func TestAnSVGIsDrawn(t *testing.T) {
	p, ok := svgdraw.Draw([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 40 20"><rect width="40" height="20" fill="#f00"/></svg>`))
	if !ok {
		t.Fatal("the SVG was not drawn")
	}
	v := ImageOf(nil, &p)
	if v.Img == nil || v.Size != ggui.Sz(40, 20) {
		t.Fatalf("drawn %+v", v)
	}
	if b := v.Img.Bounds(); b.Dx() != 40*svgdraw.Scale || b.Dy() != 20*svgdraw.Scale {
		t.Fatalf("drawn %v pixels", b)
	}
	if _, ok := svgdraw.Draw([]byte("not svg")); ok || ImageOf(nil, nil).Img != nil {
		t.Fatal("drew what is no SVG")
	}
}

func TestAnimatedMediaWidgetsAndProbe(t *testing.T) {
	// 1. Animated SMIL SVG produces live SVG document, not static pixels.
	animSVG := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 80 40"><circle cx="20" cy="20" r="10" fill="#f00"><animate attributeName="cx" values="20;60;20" dur="1s" repeatCount="indefinite"/></circle></svg>`
	pic, ok := svgdraw.Draw([]byte(animSVG))
	if !ok || pic.Doc == nil {
		t.Fatalf("expected animated svgx.Document, ok=%v doc=%v", ok, pic.Doc)
	}
	sv := ImageOf(nil, &pic)
	if !sv.Ready() || sv.SVG == nil || sv.Img != nil || sv.Size != ggui.Sz(80, 40) || sv.ByteSize() <= 0 {
		t.Fatalf("unexpected animated SVG Image: %+v", sv)
	}

	// 2. Animated raster frames via ImageOfAnim (streaming widget.Animation).
	pal := color.Palette{color.RGBA{255, 0, 0, 255}, color.RGBA{0, 255, 0, 255}}
	f0 := image.NewPaletted(image.Rect(0, 0, 32, 32), pal)
	f1 := image.NewPaletted(image.Rect(0, 0, 32, 32), pal)
	for i := range f1.Pix {
		f1.Pix[i] = 1
	}
	var gbuf bytes.Buffer
	if err := gif.EncodeAll(&gbuf, &gif.GIF{
		Image: []*image.Paletted{f0, f1},
		Delay: []int{5, 5},
	}); err != nil {
		t.Fatal(err)
	}
	decoded, err := widget.DecodeFrames(gbuf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	anim, ok := decoded.(*widget.Animation)
	if !ok {
		t.Fatalf("DecodeFrames returned %T, want *widget.Animation", decoded)
	}
	av := ImageOfAnim(anim)
	if !av.Ready() || av.Anim != anim || av.Size != ggui.Sz(32, 32) || av.ByteSize() <= 0 {
		t.Fatalf("unexpected animated raster Image: %+v (bytes=%d)", av, av.ByteSize())
	}

	// 3. Render both via ggui.ProbeBuilder and advance frames without panics.
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return RenderMedia(av, "spin.webp", 32, 32)
	}, ggui.Sz(200, 120))
	defer p.Close()
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleImage, "spin.webp"); !ok {
		t.Fatal("animated image missing RoleImage semantics")
	}
	p.Advance(60 * time.Millisecond)
	p.Frame()
	p.SetReducedMotion(true)
	p.Frame()

	pSVG := ggui.ProbeBuilder(func() ggui.Widget {
		return RenderMedia(sv, "anim.svg", 80, 40)
	}, ggui.Sz(200, 120))
	defer pSVG.Close()
	pSVG.Frame()
	pSVG.Advance(100 * time.Millisecond)
	pSVG.Frame()
}

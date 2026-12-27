package gui

import (
	"context"
	"image"
	"image/color"
	"iter"
	"math"
	"slices"
	"strings"
	"sync"
	"weak"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/pkg/fsutil"
)

// A backdrop places an image behind the UI by default. With Overlay
// enabled, Opacity controls the image composited over the finished UI.
//
// It is placed as a CSS background is: in the room the margins leave, at
// the size Width and Height fix, or, at 0, the size Fit gives it, at the
// edge or corner Position names, and for repeat tiled across the room.
// Sizes and margins are in logical pixels; one of Width and Height alone
// keeps the image's shape.
type backdrop struct {
	Overlay  backdropOverlay `json:"overlay"`
	Image    string          `json:"image,omitempty"`
	Opacity  float64         `json:"opacity"`
	Fit      string          `json:"fit,omitempty"`      // one of backdropFits
	Position string          `json:"position,omitempty"` // one of backdropPositions
	Width    float64         `json:"width,omitempty"`
	Height   float64         `json:"height,omitempty"`
	MarginX  float64         `json:"margin_x,omitempty"`
	MarginY  float64         `json:"margin_y,omitempty"`
}

// The ways an image fills its room, and the places it can sit in it, in
// the order the settings offer them: the positions row by row, as their
// picker lays them out.
var (
	backdropFits      = []string{"cover", "contain", "fill", "repeat"}
	backdropPositions = []string{
		"top-left", "top", "top-right",
		"left", "center", "right",
		"bottom-left", "bottom", "bottom-right",
	}
)

// maxBackdropLength bounds a size or margin the settings take.
const maxBackdropLength = 4000

// normalized is b with a fit and position it knows, and lengths in bounds.
func (b backdrop) normalized() backdrop {
	if !slices.Contains(backdropModes, b.Overlay.Mode) {
		b.Overlay.Mode = "normal"
	}
	b.Opacity = min(max(b.Opacity, 0), 1)
	if !slices.Contains(backdropFits, b.Fit) {
		b.Fit = "cover"
	}
	if !slices.Contains(backdropPositions, b.Position) {
		b.Position = "center"
	}
	for _, v := range []*float64{&b.Width, &b.Height, &b.MarginX, &b.MarginY} {
		*v = min(max(*v, 0), maxBackdropLength)
	}
	return b
}

// backdropSlot is one of the two images: under the window, or under each
// session.
type backdropSlot int

const (
	windowBackdrop backdropSlot = iota
	sessionBackdrop
)

// defaultBackdrop is a slot's settings before the user changes them.
func defaultBackdrop() backdrop {
	return backdrop{Opacity: defaultBackdropOpacity}.normalized()
}

func (s backdropSlot) of(p *prefs) *backdrop {
	if s == sessionBackdrop {
		return &p.SessionBackdrop
	}
	return &p.WindowBackdrop
}

// backdropMaxSize bounds the image's larger side: a background never needs
// more than a large screen's pixels.
const backdropMaxSize = 3840

// The child stays mounted when the image or its layer changes. Clear
// its surfaces only when the image is behind it. In front, blend against
// the same opaque surfaces, controls and text that the user would see.
func backdropped(m *model, slot backdropSlot, child ggui.Widget, soft ggui.Readable[bool]) ggui.Widget {
	return backdropSurface(m, slot, child, soft, 1, m.chrome.backdropSeenPtr(slot))
}

func backdropSurface(m *model, slot backdropSlot, child ggui.Widget, soft ggui.Readable[bool], scale float64, seen *ggui.Size) ggui.Widget {
	ready := &backdropReady{}
	return surface.Widget(&backdropView{
		settings: ggui.Map(m.Prefs, func(p prefs) backdrop { return *slot.of(&p) }),
		seen:     seen,
		layer:    backdropLayer(m, slot, scale, soft, ready),
		scrim:    backdropScrim(m, slot),
		child:    child,
		ready:    ready,
	})
}

// backdropScrim is the theme over the slot's image: its colour, at what of
// it the image leaves. The fill carries that alpha itself, where an
// Opacity would paint it into a layer the size of the window every frame.
func backdropScrim(m *model, slot backdropSlot) ggui.Widget {
	alpha := ggui.Map(m.Prefs, func(p prefs) float64 { return 1 - slot.of(&p).Opacity })
	return ggui.Reactive(func() ggui.Widget {
		return widget.EmptyBox().Fill(skin.SolidBg.Alpha(signal.Get(alpha)))
	})
}

type backdropTexKey struct {
	path string
	soft bool
	tile bool
}

type backdropTexResult struct {
	tex  *ggfx.Image
	size ggui.Size
	done bool
}

var backdropTextures struct {
	mu      sync.Mutex
	entries map[backdropTexKey]weak.Pointer[ggui.StateValue[backdropTexResult]]
}

// loadBackdropTexture decodes and uploads a backdrop image off the UI thread,
// sharing one GPU texture across all windows and previews that show the same
// (path, soft, tile) combination until none remain mounted.
func loadBackdropTexture(path string, soft, tile bool, post func(func())) *ggui.StateValue[backdropTexResult] {
	key := backdropTexKey{path: path, soft: soft, tile: tile}
	backdropTextures.mu.Lock()
	if wp, ok := backdropTextures.entries[key]; ok {
		if st := wp.Value(); st != nil {
			backdropTextures.mu.Unlock()
			return st
		}
		delete(backdropTextures.entries, key)
	}
	if backdropTextures.entries == nil {
		backdropTextures.entries = map[backdropTexKey]weak.Pointer[ggui.StateValue[backdropTexResult]]{}
	} else if len(backdropTextures.entries) >= 32 {
		for k, wp := range backdropTextures.entries {
			if wp.Value() == nil {
				delete(backdropTextures.entries, k)
			}
		}
	}
	st := ggui.State(backdropTexResult{})
	wst := weak.Make(st)
	backdropTextures.entries[key] = wst
	backdropTextures.mu.Unlock()

	deliver := post
	if deliver == nil {
		if host, ok := ggui.LookupHost(); ok && host != nil {
			deliver = host.Post
		}
	}
	go func() {
		res := backdropTexResult{done: true}
		if raw, err := widget.LoadImage(context.Background(), key.path); err == nil {
			var px *image.RGBA
			if key.soft {
				px = soften(raw, key.tile)
			} else {
				px = fitted(raw, backdropMaxSize)
			}
			b := px.Bounds()
			if b.Dx() > 0 && b.Dy() > 0 {
				if b.Dx() > 512 || b.Dy() > 512 {
					res.tex = ggfx.NewImageFromImageWithOptions(px, &ggfx.NewImageFromImageOptions{Unmanaged: true})
				} else {
					res.tex = ggfx.NewImageFromImage(px)
				}
				res.size = ggui.Sz(float64(b.Dx()), float64(b.Dy()))
			}
		}
		apply := func() {
			if live := wst.Value(); live != nil {
				signal.Set(live, res)
			}
		}
		if deliver != nil {
			deliver(apply)
		} else {
			apply()
		}
	}()
	return st
}

// backdropReady carries the latest resolved backdrop texture and placement
// from backdropImage.Layout to backdropView.Paint so image overlays can sample
// the backdrop texture directly without an intermediate full-screen layer.
type backdropReady struct {
	tex     *ggfx.Image
	b       backdrop
	natural ggui.Size
}

// backdropLayer is the slot's image, placed as its settings say, with its
// lengths scaled by scale: 1 under the window, less in the settings'
// preview of it. It is rebuilt when the placement changes or soft does,
// which finds the image, and the softened copy of it, already decoded.
func backdropLayer(m *model, slot backdropSlot, scale float64, soft ggui.Readable[bool], ready *backdropReady) ggui.Widget {
	placement := ggui.Map(m.Prefs, func(p prefs) backdrop {
		b := *slot.of(&p)
		b.Opacity = 0                 // handled at composition time
		b.Overlay = backdropOverlay{} // composited at paint time
		return b
	})
	return ggui.Reactive(func() ggui.Widget {
		b := signal.Get(placement)
		if b.Image == "" {
			if ready != nil {
				*ready = backdropReady{}
			}
			return widget.EmptyBox()
		}
		path := fsutil.ExpandHome(b.Image)
		tex := loadBackdropTexture(path, signal.Get(soft), b.Fit == "repeat", m.post)
		return surface.Widget(&backdropImage{tex: tex, b: b.scaled(scale), scale: scale, ready: ready})
	})
}

type backdropView struct {
	settings     ggui.Readable[backdrop]
	current      backdrop
	seen         *ggui.Size // where the size it was last laid out at is kept, for the preview
	layer, scrim ggui.Widget
	child        ggui.Widget
	ready        *backdropReady

	from, cleared *uitheme.Theme // the theme last cleared, and what clearing made of it
}

func (b *backdropView) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	b.current = signal.Get(b.settings)
	if b.current.Image == "" {
		return ggui.MeasureWidget(b.child, c, env)
	}
	if !b.current.Overlay.Enabled {
		env = b.clearSurfaces(env)
	}
	size := ggui.MeasureWidget(b.child, c, env)
	if b.seen != nil {
		*b.seen = size
	}
	ggui.MeasureWidget(b.layer, ggui.Tight(size), env)
	if !b.current.Overlay.Enabled {
		ggui.MeasureWidget(b.scrim, ggui.Tight(size), env)
	}
	return size
}

func (b *backdropView) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if b.current.Image != "" && b.current.Overlay.Enabled {
		paintImageOverlay(dst, r, b.child, b.layer, b.ready, b.current.Overlay.Mode, b.current.Opacity)
		return
	}
	if b.current.Image != "" {
		dst.Paint(b.layer, r)
		dst.Paint(b.scrim, r)
	}
	dst.Paint(b.child, r)
}

// backdropImage paints an image as b places it, once loaded.
type backdropImage struct {
	img     *widget.AsyncImageWidget
	tex     *ggui.StateValue[backdropTexResult]
	loaded  *ggfx.Image
	ready   *backdropReady
	b       backdrop // its lengths scaled
	scale   float64
	natural ggui.Size // the image's, scaled; zero until it loads
}

func (a *backdropImage) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	if a.tex != nil {
		res := signal.Get(a.tex)
		a.loaded = res.tex
		a.natural = ggui.Size{}
		if res.tex != nil {
			a.natural = ggui.Sz(res.size.W*a.scale, res.size.H*a.scale)
		}
		if a.ready != nil {
			*a.ready = backdropReady{tex: a.loaded, b: a.b, natural: a.natural}
		}
		return c.Max()
	}
	// Under no bounds of its own the image asks for its natural size,
	// which MaxSize already holds within these.
	n := a.img.Layout(ggui.Loose(ggui.Sz(backdropMaxSize, backdropMaxSize)), env)
	a.natural = ggui.Size{}
	if a.img.Status() == ggui.Ready {
		a.natural = ggui.Sz(n.W*a.scale, n.H*a.scale)
	}
	return c.Max()
}

func (a *backdropImage) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if a.natural.W <= 0 || a.natural.H <= 0 {
		return
	}
	if a.loaded != nil {
		paintBackdropDirect(dst, r, a.loaded, a.b, a.natural, 1)
		return
	}
	room := a.b.room(r)
	if room.Empty() {
		return
	}
	at := a.b.place(a.natural, room)
	dst = dst.Clip(room)
	if a.b.Fit != "repeat" {
		dst.Paint(a.img, at)
		return
	}
	for tile := range tiles(at, room) {
		dst.Paint(a.img, tile)
	}
}

func paintBackdropDirect(dst *ggui.Canvas, r ggui.Rect, tex *ggfx.Image, b backdrop, natural ggui.Size, opacity float64) {
	if tex == nil || natural.W <= 0 || natural.H <= 0 || opacity <= 0 {
		return
	}
	room := b.room(r)
	if room.Empty() {
		return
	}
	at := b.place(natural, room)
	dst = dst.Clip(room)
	opts := ggui.ImageOptions{Fit: ggui.FitFill, Fade: 1 - opacity}
	if b.Fit != "repeat" {
		dst.DrawImage(tex, at, opts)
		return
	}
	for tile := range tiles(at, room) {
		dst.DrawImage(tex, tile, opts)
	}
}

// scaled is b with its lengths scaled by k.
func (b backdrop) scaled(k float64) backdrop {
	b.Width, b.Height, b.MarginX, b.MarginY = b.Width*k, b.Height*k, b.MarginX*k, b.MarginY*k
	return b
}

// room is r less b's margins.
func (b backdrop) room(r ggui.Rect) ggui.Rect {
	return ggui.Rct(ggui.Pt(r.Origin.X+b.MarginX, r.Origin.Y+b.MarginY),
		ggui.Sz(max(r.Size.W-2*b.MarginX, 0), max(r.Size.H-2*b.MarginY, 0)))
}

// place is where an image of natural size n is drawn in room: at the size
// b fixes or its fit gives it, at b's position. For repeat it is the tile
// the others are laid from.
func (b backdrop) place(n ggui.Size, room ggui.Rect) ggui.Rect {
	s := n
	switch {
	case b.Width > 0 && b.Height > 0:
		s = ggui.Sz(b.Width, b.Height)
	case b.Width > 0:
		s = ggui.Sz(b.Width, b.Width*n.H/n.W)
	case b.Height > 0:
		s = ggui.Sz(b.Height*n.W/n.H, b.Height)
	case b.Fit == "fill":
		s = room.Size
	case b.Fit == "contain":
		s = ggui.FitContain.Place(n, room).Size
	case b.Fit != "repeat": // cover
		s = ggui.FitCover.Place(n, room).Size
	}
	x, y := anchor(b.Position)
	return ggui.Rct(ggui.Pt(room.Origin.X+(room.Size.W-s.W)*x, room.Origin.Y+(room.Size.H-s.H)*y), s)
}

// anchor is where position puts the image along each axis, from 0 at the
// left or top to 1 at the right or bottom.
func anchor(position string) (x, y float64) {
	x, y = 0.5, 0.5
	if strings.Contains(position, "left") {
		x = 0
	} else if strings.Contains(position, "right") {
		x = 1
	}
	if strings.HasPrefix(position, "top") {
		y = 0
	} else if strings.HasPrefix(position, "bottom") {
		y = 1
	}
	return x, y
}

// maxTiles bounds the tiles a repeat paints: a tiny image over a large
// room is drawn at a size that keeps to it.
const maxTiles = 1024

// tileSize is at's tile size clamped so a tiny tile over a large room never
// exceeds maxTiles copies.
func tileSize(at, room ggui.Rect) ggui.Size {
	s := at.Size
	if s.W <= 0 || s.H <= 0 {
		return ggui.Size{}
	}
	if n := math.Ceil(room.Size.W/s.W+1) * math.Ceil(room.Size.H/s.H+1); n > maxTiles {
		k := math.Sqrt(n / maxTiles)
		s = ggui.Sz(s.W*k, s.H*k)
	}
	return s
}

// tiles are the copies of the tile at that cover room, on its grid.
func tiles(at, room ggui.Rect) iter.Seq[ggui.Rect] {
	return func(yield func(ggui.Rect) bool) {
		s := tileSize(at, room)
		if s.W <= 0 || s.H <= 0 {
			return
		}
		x0 := at.Origin.X - math.Ceil((at.Origin.X-room.Origin.X)/s.W)*s.W
		y0 := at.Origin.Y - math.Ceil((at.Origin.Y-room.Origin.Y)/s.H)*s.H
		for y := y0; y < room.Origin.Y+room.Size.H; y += s.H {
			for x := x0; x < room.Origin.X+room.Size.W; x += s.W {
				if !yield(ggui.Rct(ggui.Pt(x, y), s)) {
					return
				}
			}
		}
	}
}

// clearSurfaces is env with the workspace's and the sidebar's fills clear,
// the terminal's and the editor's too, which take theirs from surface-0.
// The cleared theme is kept while the theme it came from holds: a new one
// each layout would be a new environment, and every cache under the image
// would miss.
func (b *backdropView) clearSurfaces(env ggui.Env) ggui.Env {
	t := uitheme.From(env)
	if !t.Equal(b.from) {
		b.from, b.cleared = t, t.SetColor(skin.Surface0, color.RGBA{}).SetColor(skin.Sidebar, color.RGBA{})
	}
	return b.cleared.Apply(env)
}

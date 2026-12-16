package gui

import (
	"context"
	"encoding/json"
	"image"
	"math"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/mako/internal/app/gui/skin"
)

type backdropOverlay struct {
	Enabled  bool    `json:"enabled"`
	Color    string  `json:"color"`
	Strength float64 `json:"strength"`
	Mode     string  `json:"mode"`
}

var backdropModes = []string{"normal", "multiply", "screen", "overlay", "soft-light", "darken", "lighten", "difference"}

func (o backdropOverlay) normalized() backdropOverlay {
	if !slices.Contains(backdropModes, o.Mode) {
		o.Mode = "normal"
	}
	if c, ok := skin.ParseHex(o.Color); ok {
		o.Color = skin.HexString(c)
	} else {
		o.Color = "#24324a"
	}
	o.Strength = min(1, max(0, o.Strength))
	return o
}

// The loader runs off the UI thread. Put the effect in the source key so
// previews and sessions can share a texture without sharing different tints.
func backdropTexture(path string, soft, tile bool, overlay ggui.Readable[backdropOverlay]) *widget.AsyncImageWidget {
	base, side := path, backdropMaxSize
	if soft {
		base, side = "soft\x00"+path, softSide
		if tile {
			base, side = "soft tile\x00"+path, backdropMaxSize
		}
	}
	src := ggui.Map(overlay, func(o backdropOverlay) string {
		if !o.Enabled || o.Strength <= 0 {
			return base
		}
		data, _ := json.Marshal(o)
		return string(data) + "\x00" + base
	})
	return widget.AsyncImage(base).BindSrc(src).KeepPrevious().MaxSize(side).Loader(func(ctx context.Context, key string) (image.Image, error) {
		img, err := widget.LoadImage(ctx, path)
		if err != nil {
			return nil, err
		}
		if !soft && key == base {
			return img, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var px *image.RGBA
		if soft {
			px = soften(img, tile)
		} else {
			px = fitted(img, side)
		}
		if key != base {
			var o backdropOverlay
			data, _, _ := strings.Cut(key, "\x00")
			if err := json.Unmarshal([]byte(data), &o); err != nil {
				return nil, err
			}
			o.apply(px)
		}
		return px, nil
	})
}

// Blend a constant colour into the image before the theme scrim. The blend
// operates on straight sRGB channels and leaves the image's alpha intact.
func (o backdropOverlay) apply(px *image.RGBA) {
	c, ok := skin.ParseHex(o.Color)
	if !ok || !o.Enabled || o.Strength <= 0 {
		return
	}
	var table [3][256]uint8
	for ch, v := range []uint8{c.R, c.G, c.B} {
		for i := range table[ch] {
			b := float64(i) / 255
			mixed := blendChannel(o.Mode, b, float64(v)/255)
			table[ch][i] = uint8(math.Round(255 * (b + (mixed-b)*o.Strength)))
		}
	}
	for y := range px.Rect.Dy() {
		row := px.Pix[y*px.Stride:][:4*px.Rect.Dx()]
		for i := 0; i < len(row); i += 4 {
			switch a := int(row[i+3]); a {
			case 0:
				continue
			case 255:
				row[i], row[i+1], row[i+2] = table[0][row[i]], table[1][row[i+1]], table[2][row[i+2]]
			default:
				for ch := range table {
					straight := (int(row[i+ch])*255 + a/2) / a
					row[i+ch] = uint8((int(table[ch][straight])*a + 127) / 255)
				}
			}
		}
	}
}

func blendChannel(mode string, b, s float64) float64 {
	switch mode {
	case "multiply":
		return b * s
	case "screen":
		return b + s - b*s
	case "overlay":
		if b <= 0.5 {
			return 2 * b * s
		}
		return 1 - 2*(1-b)*(1-s)
	case "soft-light":
		if s <= 0.5 {
			return b - (1-2*s)*b*(1-b)
		}
		d := math.Sqrt(b)
		if b <= 0.25 {
			d = ((16*b-12)*b + 4) * b
		}
		return b + (2*s-1)*(d-b)
	case "darken":
		return min(b, s)
	case "lighten":
		return max(b, s)
	case "difference":
		return math.Abs(b - s)
	default:
		return s
	}
}

package gui

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"math"
	"sync"

	"github.com/ironpark/ggfx"
	xdraw "golang.org/x/image/draw"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/svgdraw"
)

// Avatar pictures ------------------------------------------------------------
//
// A picture picked for an agent or a profile is kept in config.json beside its
// other settings, so it is cut to a small square first, and one read back,
// which another device may have sent, is decoded only while it is small.

// avatarPictureSides are the sides a kept picture is tried at, in pixels: the
// largest whose encoding agentspec.MaxAvatarPicture admits is kept.
var avatarPictureSides = []int{256, 192, 128, 96}

// maxAvatarPixels bounds a kept picture as it is decoded.
const maxAvatarPixels = 512 * 512

// encodeAvatarPicture cuts the picture in data, upright, to the square in its
// middle, and returns it as an agentspec.Avatar keeps it.
func encodeAvatarPicture(data []byte) (string, error) {
	src, err := svgdraw.DecodeImage(data, svgdraw.ImagePixels)
	if err != nil {
		return "", err
	}
	b := src.Bounds()
	side := min(b.Dx(), b.Dy())
	x, y := b.Min.X+(b.Dx()-side)/2, b.Min.Y+(b.Dy()-side)/2
	square := image.Rect(x, y, x+side, y+side)
	turn := jpegOrientation(data)
	for _, px := range avatarPictureSides {
		// A picture smaller than the square is not blown up to it.
		if px = min(px, side); px == 0 {
			break
		}
		dst := image.NewRGBA(image.Rect(0, 0, px, px))
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, square, xdraw.Src, nil)
		dst = upright(dst, turn)
		var out bytes.Buffer
		if dst.Opaque() {
			err = jpeg.Encode(&out, dst, &jpeg.Options{Quality: 88})
		} else {
			err = png.Encode(&out, dst)
		}
		if err != nil {
			return "", err
		}
		if pic := base64.StdEncoding.EncodeToString(out.Bytes()); len(pic) <= agentspec.MaxAvatarPicture {
			return pic, nil
		}
	}
	return "", errors.New("the picture is too large")
}

// jpegOrientation is the way a JPEG's camera was held, as its EXIF header has
// it: 1 for upright, which is also what any other picture is.
func jpegOrientation(data []byte) int {
	const upright = 1
	if len(data) < 4 || data[0] != 0xff || data[1] != 0xd8 {
		return upright
	}
	for data = data[2:]; len(data) >= 4 && data[0] == 0xff; {
		marker, size := data[1], int(binary.BigEndian.Uint16(data[2:]))
		if marker == 0xda || size < 2 || size+2 > len(data) {
			break
		}
		if body, ok := bytes.CutPrefix(data[4:size+2], []byte("Exif\x00\x00")); marker == 0xe1 && ok {
			return tiffOrientation(body)
		}
		data = data[size+2:]
	}
	return upright
}

// tiffOrientation reads the orientation tag of the TIFF header an EXIF block
// is, 1 when it has none.
func tiffOrientation(b []byte) int {
	var order binary.ByteOrder
	switch {
	case bytes.HasPrefix(b, []byte("II*\x00")):
		order = binary.LittleEndian
	case bytes.HasPrefix(b, []byte("MM\x00*")):
		order = binary.BigEndian
	}
	if order == nil || len(b) < 8 {
		return 1
	}
	at := uint64(order.Uint32(b[4:]))
	if at+2 > uint64(len(b)) {
		return 1
	}
	entries := b[at+2:]
	for range order.Uint16(b[at:]) {
		if len(entries) < 12 {
			break
		}
		if order.Uint16(entries) == 0x0112 {
			if o := int(order.Uint16(entries[8:])); o >= 1 && o <= 8 {
				return o
			}
			break
		}
		entries = entries[12:]
	}
	return 1
}

// upright turns the square img, taken with orientation o, the right way up.
func upright(img *image.RGBA, o int) *image.RGBA {
	if o <= 1 || o > 8 {
		return img
	}
	last := img.Bounds().Dx() - 1
	out := image.NewRGBA(img.Bounds())
	for y := range last + 1 {
		for x := range last + 1 {
			// Where the pixel shown at x, y is in what the camera kept.
			sx, sy := x, y
			if o >= 5 {
				sx, sy = y, x
			}
			switch o {
			case 2, 8:
				sx = last - sx
			case 3, 7:
				sx, sy = last-sx, last-sy
			case 4, 6:
				sy = last - sy
			}
			out.SetRGBA(x, y, img.RGBAAt(sx, sy))
		}
	}
	return out
}

// avatarImageKey is a kept picture at the side, in pixels, it is drawn at.
type avatarImageKey struct {
	picture string
	side    int
}

// avatarImages holds the pictures drawn, nil for one that does not decode: a
// session's row is rebuilt far more often than its picture changes.
var avatarImages struct {
	sync.Mutex
	at map[avatarImageKey]*ggfx.Image
}

// maxAvatarImages bounds avatarImages, which starts over past it.
const maxAvatarImages = 256

// avatarImage is picture as it is drawn size points wide, scaled down here as
// the renderer would skip pixels doing it, or nil when it cannot be shown.
func avatarImage(picture string, size float64) *ggfx.Image {
	key := avatarImageKey{picture, min(int(math.Ceil(size*2)), avatarPictureSides[0])}
	avatarImages.Lock()
	defer avatarImages.Unlock()
	if img, ok := avatarImages.at[key]; ok {
		return img
	}
	if avatarImages.at == nil || len(avatarImages.at) >= maxAvatarImages {
		avatarImages.at = map[avatarImageKey]*ggfx.Image{}
	}
	var img *ggfx.Image
	if data, err := base64.StdEncoding.DecodeString(picture); err == nil {
		if src, err := svgdraw.DecodeImage(data, maxAvatarPixels); err == nil {
			dst := image.NewRGBA(image.Rect(0, 0, key.side, key.side))
			xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Src, nil)
			img = ggfx.NewImageFromImage(dst)
		}
	}
	avatarImages.at[key] = img
	return img
}

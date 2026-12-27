// Package imganim decodes static and animated raster images (GIF, WebP via
// github.com/kolesa-team/go-webp/v2, plus standard image formats) into
// premultiplied RGBA frames bounded by pixel and frame budgets.
package imganim

import (
	"bytes"
	"errors"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"sort"
	"time"

	_ "github.com/kolesa-team/go-webp/v2/webp"
	_ "golang.org/x/image/bmp"
	xdraw "golang.org/x/image/draw"
)

const (
	// MaxFramePixels bounds a single frame's width*height before pixels are
	// allocated (32M pixels, 128 MiB as RGBA).
	MaxFramePixels = 1 << 25
	// MaxAnimFrames bounds the number of retained frames in an Animation.
	// Longer animations are uniformly subsampled while accumulating skipped
	// frame delays so playback duration stays faithful.
	MaxAnimFrames = 512
	// MaxAnimTotalPixels bounds total width*height*len(Frames) across all
	// retained frames of an Animation (~128 MiB as RGBA).
	MaxAnimTotalPixels = 32 << 20
	// MaxAnimDecodePixels bounds the pixels gone through to decode an
	// animation: those of all its frames, and of the canvas for each frame
	// retained. It allows 500 full frames of 1920x1080. Compressed, a few
	// bytes can say a frame is as large as the canvas, so it is checked by
	// the frames' headers, and one over it is shown by its first frame.
	MaxAnimDecodePixels = 2 << 30
	// frameOverheadPixels is what decoding a frame costs, however small.
	frameOverheadPixels = 4 << 10

	defaultFrameDelay = 100 * time.Millisecond
)

// Animation holds a decoded, composited raster animation ready for GPU upload.
// Every frame is stored as premultiplied *image.RGBA of identical bounds.
type Animation struct {
	Frames  []*image.RGBA
	Delays  []time.Duration
	ends    []time.Duration // cumulative prefix sums of Delays
	Total   time.Duration
	Passes  int         // 0 = infinite; >= 1 = exact number of play passes
	Natural image.Point // unscaled natural canvas dimensions
}

// NewAnimation builds an Animation from composited RGBA frames and delays.
// Non-positive delays are normalized to defaultFrameDelay.
func NewAnimation(frames []*image.RGBA, delays []time.Duration, passes int, natural image.Point) *Animation {
	if len(frames) == 0 {
		return nil
	}
	if passes < 0 {
		passes = 0
	}
	normDelays := make([]time.Duration, len(frames))
	ends := make([]time.Duration, len(frames))
	var total time.Duration
	for i := range frames {
		var d time.Duration
		if i < len(delays) {
			d = delays[i]
		}
		if d <= 0 {
			d = defaultFrameDelay
		}
		normDelays[i] = d
		total += d
		ends[i] = total
	}
	if natural.X <= 0 || natural.Y <= 0 {
		b := frames[0].Bounds()
		natural = image.Pt(b.Dx(), b.Dy())
	}
	return &Animation{
		Frames:  frames,
		Delays:  normDelays,
		ends:    ends,
		Total:   total,
		Passes:  passes,
		Natural: natural,
	}
}

// ByteSize returns the approximate RGBA pixel memory held by all frames.
func (a *Animation) ByteSize() int {
	if a == nil {
		return 0
	}
	total := 0
	for _, f := range a.Frames {
		if f != nil {
			total += len(f.Pix)
		}
	}
	return total
}

// FrameAt returns the frame index to display at elapsed time, the remaining
// duration until the next frame transition, and whether a finite animation has
// finished on its last frame.
func (a *Animation) FrameAt(elapsed time.Duration) (idx int, remaining time.Duration, finished bool) {
	if a == nil || len(a.Frames) == 0 {
		return 0, 0, true
	}
	if len(a.Frames) == 1 || a.Total <= 0 {
		return 0, 0, true
	}
	if elapsed < 0 {
		elapsed = 0
	}
	if a.Passes > 0 {
		if int64(elapsed)/int64(a.Total) >= int64(a.Passes) {
			return len(a.Frames) - 1, 0, true
		}
	}
	pos := elapsed % a.Total
	idx = sort.Search(len(a.ends), func(i int) bool { return a.ends[i] > pos })
	if idx >= len(a.Frames) {
		idx = len(a.Frames) - 1
	}
	remaining = a.ends[idx] - pos
	if remaining <= 0 {
		remaining = time.Millisecond
	}
	return idx, remaining, false
}

// Decode decodes data as either a static image (still != nil, anim == nil) or
// a multi-frame animation (still == nil, anim != nil). GIF and WebP files of
// a single frame, or of more than MaxAnimDecodePixels, return their first
// frame as still. When boxW > 0 and boxH > 0,
// animated frames are scaled down to fit within boxW x boxH (and within
// MaxAnimTotalPixels) while preserving Animation.Natural.
func Decode(data []byte, maxFramePixels, boxW, boxH int) (still image.Image, anim *Animation, err error) {
	if maxFramePixels <= 0 {
		maxFramePixels = MaxFramePixels
	}
	switch {
	case isGIF(data):
		return decodeGIF(data, maxFramePixels, boxW, boxH)
	case isWebP(data):
		return decodeWebP(data, maxFramePixels, boxW, boxH)
	default:
		img, err := decodeStill(data, maxFramePixels)
		return img, nil, err
	}
}

// DecodeFirstFrame decodes only the first frame of data (including animated
// GIF and animated WebP) without allocating full animation frames.
func DecodeFirstFrame(data []byte, maxFramePixels int) (image.Image, error) {
	if maxFramePixels <= 0 {
		maxFramePixels = MaxFramePixels
	}
	switch {
	case isGIF(data):
		return decodeGIFFirstFrame(data, maxFramePixels)
	case isWebP(data):
		return decodeWebPFirstFrame(data, maxFramePixels)
	default:
		return decodeStill(data, maxFramePixels)
	}
}

func isGIF(data []byte) bool {
	return len(data) >= 6 && (bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")))
}

func isWebP(data []byte) bool {
	return len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP"
}

func checkDims(w, h, maxPixels int) error {
	if w <= 0 || h <= 0 || w > maxPixels/h {
		return errors.New("image too large")
	}
	return nil
}

func decodeStill(data []byte, maxFramePixels int) (image.Image, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if err := checkDims(cfg.Width, cfg.Height, maxFramePixels); err != nil {
		return nil, err
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	return img, err
}

// computeAnimScale returns the target frame dimensions for an animation with
// keptFrames frames so each frame fits inside boxW x boxH (when positive) and
// the full animation stays within MaxAnimTotalPixels.
func computeAnimScale(w, h, keptFrames, boxW, boxH int) (dstW, dstH int) {
	scale := 1.0
	if boxW > 0 && boxH > 0 {
		scale = min(scale, float64(boxW)/float64(w), float64(boxH)/float64(h))
	}
	if keptFrames < 1 {
		keptFrames = 1
	}
	total := float64(w) * float64(h) * float64(keptFrames) * scale * scale
	if total > float64(MaxAnimTotalPixels) {
		scale *= math.Sqrt(float64(MaxAnimTotalPixels) / total)
	}
	dstW = max(1, min(w, int(math.Round(float64(w)*scale))))
	dstH = max(1, min(h, int(math.Round(float64(h)*scale))))
	return dstW, dstH
}

// animBuilder gathers an animation's frames as they are composited, keeping
// every stride-th, scaled.
type animBuilder struct {
	stride, seen int
	size         image.Point
	scaler       xdraw.Scaler // nil when the frames keep the canvas's size
	frames       []*image.RGBA
	delays       []time.Duration
}

// newAnimBuilder returns a builder for an animation of n frames on a w x h
// canvas, whose frames have pixels pixels together. It is nil for one to be
// shown by its first frame alone: a single frame, or more than
// MaxAnimDecodePixels to decode.
func newAnimBuilder(w, h, n int, pixels int64, boxW, boxH int) *animBuilder {
	stride := (n + MaxAnimFrames - 1) / MaxAnimFrames
	kept := (n + stride - 1) / stride
	work := pixels + int64(n)*frameOverheadPixels + int64(kept)*int64(w)*int64(h)
	if n == 1 || work > MaxAnimDecodePixels {
		return nil
	}
	b := &animBuilder{
		stride: stride,
		frames: make([]*image.RGBA, 0, kept),
		delays: make([]time.Duration, 0, kept),
	}
	b.size.X, b.size.Y = computeAnimScale(w, h, kept, boxW, boxH)
	if b.size != image.Pt(w, h) {
		// One scaler for all of them, as its buffer is large.
		b.scaler = xdraw.BiLinear.NewScaler(b.size.X, b.size.Y, w, h)
	}
	return b
}

// add adds the next frame, as the canvas shows it.
func (b *animBuilder) add(canvas *image.RGBA, delay time.Duration) {
	b.seen++
	if (b.seen-1)%b.stride != 0 {
		b.delays[len(b.delays)-1] += delay
		return
	}
	frame := image.NewRGBA(image.Rectangle{Max: b.size})
	if b.scaler == nil {
		copy(frame.Pix, canvas.Pix)
	} else {
		b.scaler.Scale(frame, frame.Rect, canvas, canvas.Rect, xdraw.Src, nil)
	}
	b.frames = append(b.frames, frame)
	b.delays = append(b.delays, delay)
}

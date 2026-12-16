package imganim

import (
	"bytes"
	"errors"
	"image"
	"image/draw"
	"image/gif"
	"time"
)

func decodeGIFFirstFrame(data []byte, maxFramePixels int) (image.Image, error) {
	cfg, err := gif.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if err := checkDims(cfg.Width, cfg.Height, maxFramePixels); err != nil {
		return nil, err
	}
	return gif.Decode(bytes.NewReader(data))
}

func decodeGIF(data []byte, maxFramePixels, boxW, boxH int) (image.Image, *Animation, error) {
	cfg, err := gif.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, nil, err
	}
	if err := checkDims(cfg.Width, cfg.Height, maxFramePixels); err != nil {
		return nil, nil, err
	}
	g, err := gif.DecodeAll(bytes.NewReader(data))
	if err != nil {
		return nil, nil, err
	}
	if len(g.Image) == 0 {
		return nil, nil, errors.New("gif: no frames")
	}

	w, h := g.Config.Width, g.Config.Height
	if w <= 0 || h <= 0 {
		b := g.Image[0].Bounds()
		w, h = b.Dx(), b.Dy()
	}
	if err := checkDims(w, h, maxFramePixels); err != nil {
		return nil, nil, err
	}

	canvasRect := image.Rect(0, 0, w, h)
	canvas := image.NewRGBA(canvasRect)
	if len(g.Image) == 1 {
		src := g.Image[0]
		r := src.Bounds().Intersect(canvasRect)
		if !r.Empty() {
			draw.Draw(canvas, r, src, r.Min, draw.Over)
		}
		return canvas, nil, nil
	}

	n := len(g.Image)
	stride := 1
	if n > MaxAnimFrames {
		stride = (n + MaxAnimFrames - 1) / MaxAnimFrames
	}
	keptCount := (n + stride - 1) / stride
	dstW, dstH := computeAnimScale(w, h, keptCount, boxW, boxH)

	frames := make([]*image.RGBA, 0, keptCount)
	delays := make([]time.Duration, 0, keptCount)
	var prevPix []byte

	for i, src := range g.Image {
		var disp byte
		if i < len(g.Disposal) {
			disp = g.Disposal[i]
		}
		if disp == gif.DisposalPrevious {
			if len(prevPix) != len(canvas.Pix) {
				prevPix = make([]byte, len(canvas.Pix))
			}
			copy(prevPix, canvas.Pix)
		}

		r := src.Bounds().Intersect(canvasRect)
		if !r.Empty() {
			draw.Draw(canvas, r, src, r.Min, draw.Over)
		}

		d := defaultFrameDelay
		if i < len(g.Delay) && g.Delay[i] > 1 {
			d = time.Duration(g.Delay[i]) * 10 * time.Millisecond
		}
		if i%stride == 0 {
			frames = append(frames, snapshotFrame(canvas, dstW, dstH))
			delays = append(delays, d)
		} else {
			delays[len(delays)-1] += d
		}

		switch disp {
		case gif.DisposalBackground:
			if !r.Empty() {
				draw.Draw(canvas, r, image.Transparent, image.Point{}, draw.Src)
			}
		case gif.DisposalPrevious:
			copy(canvas.Pix, prevPix)
		}
	}

	passes := 0
	switch {
	case g.LoopCount < 0:
		passes = 1
	case g.LoopCount > 0:
		passes = g.LoopCount + 1
	}
	return nil, NewAnimation(frames, delays, passes, image.Pt(w, h)), nil
}

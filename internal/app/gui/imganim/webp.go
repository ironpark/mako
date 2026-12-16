package imganim

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/draw"
	"time"

	"github.com/kolesa-team/go-webp/v2/decoder"
	"github.com/kolesa-team/go-webp/v2/webp"
)

type webpFrameChunk struct {
	x, y      int
	w, h      int
	delay     time.Duration
	noBlend   bool
	disposeBg bool
	bitstream []byte // raw [ALPH] + VP8/VP8L sub-chunks for go-webp/v2 decoder
}

type parsedWebPAnim struct {
	canvasW   int
	canvasH   int
	loopCount int
	frames    []webpFrameChunk
}

func le24(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16
}

func decodeStillWebP(data []byte, maxFramePixels int) (image.Image, error) {
	f, err := webp.GetFeatures(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if err := checkDims(f.Width, f.Height, maxFramePixels); err != nil {
		return nil, err
	}
	dec, err := decoder.NewDecoderBytes(data, nil)
	if err != nil {
		return nil, err
	}
	return dec.Decode()
}

// parseWebPAnim inspects a RIFF/WEBP container. If it is not an animated VP8X
// file, animated is false and err is nil.
func parseWebPAnim(data []byte, maxFramePixels int, firstOnly bool) (parsed parsedWebPAnim, animated bool, err error) {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return parsedWebPAnim{}, false, errors.New("webp: invalid RIFF header")
	}
	riffSize := uint64(binary.LittleEndian.Uint32(data[4:8]))
	if riffSize < 4 {
		return parsedWebPAnim{}, false, errors.New("webp: truncated RIFF size")
	}
	end := len(data)
	if limit := uint64(8) + riffSize; limit < uint64(end) {
		end = int(limit)
	}
	pos := 12
	if pos+8 > end {
		return parsedWebPAnim{}, false, nil
	}
	tag := string(data[pos : pos+4])
	if tag != "VP8X" {
		return parsedWebPAnim{}, false, nil
	}
	vp8xSize := uint64(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
	if vp8xSize < 10 || uint64(pos)+8+vp8xSize > uint64(end) {
		return parsedWebPAnim{}, false, errors.New("webp: invalid VP8X chunk")
	}
	vp8x := data[pos+8 : pos+8+int(vp8xSize)]
	flags := vp8x[0]
	if flags&0x02 == 0 {
		return parsedWebPAnim{}, false, nil
	}
	canvasW := int(le24(vp8x[4:7])) + 1
	canvasH := int(le24(vp8x[7:10])) + 1
	if err := checkDims(canvasW, canvasH, maxFramePixels); err != nil {
		return parsedWebPAnim{}, true, err
	}
	pos += 8 + int((vp8xSize+1)&^1)

	parsed.canvasW = canvasW
	parsed.canvasH = canvasH
	hasANIM := false

	for pos+8 <= end {
		fourCC := string(data[pos : pos+4])
		chunkSize := uint64(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		payloadStart := uint64(pos) + 8
		payloadEnd := payloadStart + chunkSize
		if payloadEnd > uint64(end) || payloadEnd < payloadStart {
			return parsedWebPAnim{}, true, errors.New("webp: truncated chunk")
		}
		payload := data[payloadStart:payloadEnd]
		padded := (chunkSize + 1) &^ 1
		nextPos := payloadStart + padded
		if nextPos < payloadStart || nextPos > uint64(end) {
			pos = end
		} else {
			pos = int(nextPos)
		}

		switch fourCC {
		case "ANIM":
			if !hasANIM {
				if len(payload) < 6 {
					return parsedWebPAnim{}, true, errors.New("webp: truncated ANIM chunk")
				}
				parsed.loopCount = int(binary.LittleEndian.Uint16(payload[4:6]))
				hasANIM = true
			}
		case "ANMF":
			if len(payload) < 16 {
				return parsedWebPAnim{}, true, errors.New("webp: truncated ANMF chunk")
			}
			fx := int(le24(payload[0:3])) * 2
			fy := int(le24(payload[3:6])) * 2
			fw := int(le24(payload[6:9])) + 1
			fh := int(le24(payload[9:12])) + 1
			if fx < 0 || fy < 0 || fw <= 0 || fh <= 0 || fx+fw > canvasW || fy+fh > canvasH {
				return parsedWebPAnim{}, true, errors.New("webp: ANMF frame outside canvas")
			}
			durMs := int(le24(payload[12:15]))
			delay := defaultFrameDelay
			if durMs > 10 {
				delay = time.Duration(durMs) * time.Millisecond
			}
			fflags := payload[15]
			bs, err := extractANMFBitstream(payload[16:])
			if err != nil {
				return parsedWebPAnim{}, true, err
			}
			parsed.frames = append(parsed.frames, webpFrameChunk{
				x:         fx,
				y:         fy,
				w:         fw,
				h:         fh,
				delay:     delay,
				noBlend:   fflags&0x02 != 0,
				disposeBg: fflags&0x01 != 0,
				bitstream: bs,
			})
			if firstOnly {
				return parsed, true, nil
			}
		}
	}
	if len(parsed.frames) == 0 {
		return parsedWebPAnim{}, true, errors.New("webp: animated container has no ANMF frames")
	}
	return parsed, true, nil
}

// extractANMFBitstream locates the [ALPH] + VP8/VP8L sub-chunks inside an ANMF
// payload. In the common case where no unknown sub-chunks precede ALPH/VP8/VP8L
// it returns a zero-copy slice suitable for go-webp/v2's decoder.NewDecoderBytes.
func extractANMFBitstream(sub []byte) ([]byte, error) {
	pos := 0
	var alphChunk, imgChunk []byte
	alphStart, imgStart := -1, -1
	alphEnd := -1

	for pos+8 <= len(sub) {
		tag := string(sub[pos : pos+4])
		size := uint64(binary.LittleEndian.Uint32(sub[pos+4 : pos+8]))
		pEnd := uint64(pos) + 8 + size
		if pEnd > uint64(len(sub)) || pEnd < uint64(pos)+8 {
			return nil, errors.New("webp: truncated ANMF sub-chunk")
		}
		chunkEnd := int((pEnd + 1) &^ 1)
		if chunkEnd > len(sub) {
			chunkEnd = int(pEnd)
		}
		switch tag {
		case "ALPH":
			if alphChunk == nil {
				alphStart = pos
				alphEnd = chunkEnd
				alphChunk = sub[pos:chunkEnd]
			}
		case "VP8 ", "VP8L":
			imgStart = pos
			imgChunk = sub[pos:pEnd]
		}
		if imgChunk != nil {
			break
		}
		pos = chunkEnd
	}
	if imgChunk == nil {
		return nil, errors.New("webp: ANMF missing VP8/VP8L chunk")
	}
	if alphChunk == nil || string(imgChunk[0:4]) == "VP8L" {
		return imgChunk, nil
	}
	if alphEnd == imgStart {
		return sub[alphStart : imgStart+len(imgChunk)], nil
	}
	// Unknown sub-chunk between ALPH and VP8: compact into a contiguous slice.
	buf := make([]byte, 0, len(alphChunk)+len(imgChunk))
	buf = append(buf, alphChunk...)
	buf = append(buf, imgChunk...)
	return buf, nil
}

func decodeWebPFrame(fc webpFrameChunk, reuse *image.NRGBA) (*image.NRGBA, error) {
	dec, err := decoder.NewDecoderBytes(fc.bitstream, nil)
	if err != nil {
		return nil, err
	}
	f := dec.GetFeatures()
	if f.Width != fc.w || f.Height != fc.h {
		return nil, errors.New("webp: ANMF frame dimension mismatch")
	}
	return dec.DecodeInto(reuse)
}

func decodeWebPFirstFrame(data []byte, maxFramePixels int) (image.Image, error) {
	parsed, animated, err := parseWebPAnim(data, maxFramePixels, true)
	if err != nil {
		return nil, err
	}
	if !animated {
		return decodeStillWebP(data, maxFramePixels)
	}
	fc := parsed.frames[0]
	img, err := decodeWebPFrame(fc, nil)
	if err != nil {
		return nil, err
	}
	canvas := image.NewRGBA(image.Rect(0, 0, parsed.canvasW, parsed.canvasH))
	draw.Draw(canvas, image.Rect(fc.x, fc.y, fc.x+fc.w, fc.y+fc.h), img, image.Point{}, draw.Src)
	return canvas, nil
}

func decodeWebP(data []byte, maxFramePixels, boxW, boxH int) (image.Image, *Animation, error) {
	parsed, animated, err := parseWebPAnim(data, maxFramePixels, false)
	if err != nil {
		return nil, nil, err
	}
	if !animated {
		img, err := decodeStillWebP(data, maxFramePixels)
		return img, nil, err
	}

	canvasRect := image.Rect(0, 0, parsed.canvasW, parsed.canvasH)
	canvas := image.NewRGBA(canvasRect)
	var frameBuf *image.NRGBA

	if len(parsed.frames) == 1 {
		fc := parsed.frames[0]
		frameBuf, err = decodeWebPFrame(fc, frameBuf)
		if err != nil {
			return nil, nil, err
		}
		draw.Draw(canvas, image.Rect(fc.x, fc.y, fc.x+fc.w, fc.y+fc.h), frameBuf, image.Point{}, draw.Src)
		return canvas, nil, nil
	}

	n := len(parsed.frames)
	stride := 1
	if n > MaxAnimFrames {
		stride = (n + MaxAnimFrames - 1) / MaxAnimFrames
	}
	keptCount := (n + stride - 1) / stride
	dstW, dstH := computeAnimScale(parsed.canvasW, parsed.canvasH, keptCount, boxW, boxH)

	frames := make([]*image.RGBA, 0, keptCount)
	delays := make([]time.Duration, 0, keptCount)

	for i, fc := range parsed.frames {
		frameBuf, err = decodeWebPFrame(fc, frameBuf)
		if err != nil {
			return nil, nil, err
		}
		dstRect := image.Rect(fc.x, fc.y, fc.x+fc.w, fc.y+fc.h)
		op := draw.Over
		if fc.noBlend {
			op = draw.Src
		}
		draw.Draw(canvas, dstRect, frameBuf, image.Point{}, op)

		if i%stride == 0 {
			frames = append(frames, snapshotFrame(canvas, dstW, dstH))
			delays = append(delays, fc.delay)
		} else {
			delays[len(delays)-1] += fc.delay
		}

		if fc.disposeBg {
			draw.Draw(canvas, dstRect, image.Transparent, image.Point{}, draw.Src)
		}
	}

	return nil, NewAnimation(frames, delays, parsed.loopCount, image.Pt(parsed.canvasW, parsed.canvasH)), nil
}

package imganim

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/gif"
	"io"
	"time"
)

var errTruncatedGIF = fmt.Errorf("gif: %w", io.ErrUnexpectedEOF)

// gifReader walks the blocks of a GIF one frame at a time without decoding
// any pixels, as image/gif only decodes the first frame or keeps them all.
type gifReader struct {
	head      []byte // header, screen descriptor and global color table
	rest      []byte // blocks not walked yet
	w, h      int
	loopCount int  // as gif.GIF's, of the blocks walked so far
	disposal  byte // of the last graphic control
}

// gifFrame is a frame still encoded.
type gifFrame struct {
	head, blocks []byte // blocks are its extensions and its image
	bounds       image.Rectangle
	delay        time.Duration
	disposal     byte
}

func newGIFReader(data []byte) (gifReader, error) {
	r := gifReader{rest: data, loopCount: -1}
	head, err := r.take(13)
	if err != nil {
		return gifReader{}, err
	}
	table, err := r.take(colorTableSize(head[10]))
	if err != nil {
		return gifReader{}, err
	}
	r.head = data[:len(head)+len(table)]
	r.w, r.h = le16(head[6:]), le16(head[8:])
	return r, nil
}

// next returns the next frame, or io.EOF at the end of the GIF.
func (r *gifReader) next() (gifFrame, error) {
	start := r.rest
	var delay int
	for {
		kind, err := r.take(1)
		if err != nil {
			return gifFrame{}, err
		}
		switch kind[0] {
		case 0x21: // extension
			if err := r.extension(&delay); err != nil {
				return gifFrame{}, err
			}
		case 0x2C: // image
			bounds, err := r.image()
			if err != nil {
				return gifFrame{}, err
			}
			f := gifFrame{
				head: r.head, blocks: start[:len(start)-len(r.rest)],
				bounds: bounds, delay: defaultFrameDelay, disposal: r.disposal,
			}
			if delay > 1 {
				f.delay = time.Duration(delay) * 10 * time.Millisecond
			}
			return f, nil
		case 0x3B: // trailer
			return gifFrame{}, io.EOF
		default:
			return gifFrame{}, fmt.Errorf("gif: unknown block type: 0x%.2x", kind[0])
		}
	}
}

// extension walks an extension, noting the delay, the disposal and the loop
// count it sets.
func (r *gifReader) extension(delay *int) error {
	label, err := r.take(1)
	if err != nil {
		return err
	}
	switch label[0] {
	case 0xF9: // graphic control
		b, err := r.take(6)
		if err != nil {
			return err
		}
		if b[0] != 4 || b[5] != 0 {
			return errors.New("gif: invalid graphic control extension")
		}
		r.disposal = b[1] >> 2 & 7
		*delay = le16(b[2:])
		return nil
	case 0x01: // plain text
		if _, err := r.take(13); err != nil {
			return err
		}
	case 0xFE: // comment
	case 0xFF: // application
		size, err := r.take(1)
		if err != nil {
			return err
		}
		app, err := r.take(int(size[0]))
		if err != nil {
			return err
		}
		if string(app) == "NETSCAPE2.0" {
			b, err := r.subBlock()
			if err != nil || len(b) == 0 {
				return err
			}
			if len(b) == 3 && b[0] == 1 {
				r.loopCount = le16(b[1:])
			}
		}
	default:
		return fmt.Errorf("gif: unknown extension 0x%.2x", label[0])
	}
	return r.skipSubBlocks()
}

// image walks an image, returning where it goes on the canvas.
func (r *gifReader) image() (image.Rectangle, error) {
	desc, err := r.take(9)
	if err != nil {
		return image.Rectangle{}, err
	}
	x, y := le16(desc), le16(desc[2:])
	bounds := image.Rect(x, y, x+le16(desc[4:]), y+le16(desc[6:]))
	if bounds.Max.X > r.w || bounds.Max.Y > r.h {
		return image.Rectangle{}, errors.New("gif: frame bounds larger than image bounds")
	}
	// The color table, and the byte of the code size.
	if _, err := r.take(colorTableSize(desc[8]) + 1); err != nil {
		return image.Rectangle{}, err
	}
	return bounds, r.skipSubBlocks()
}

func (r *gifReader) skipSubBlocks() error {
	for {
		if b, err := r.subBlock(); err != nil || len(b) == 0 {
			return err
		}
	}
}

// subBlock takes a data sub-block, empty for the one that ends them.
func (r *gifReader) subBlock() ([]byte, error) {
	size, err := r.take(1)
	if err != nil {
		return nil, err
	}
	return r.take(int(size[0]))
}

func (r *gifReader) take(n int) ([]byte, error) {
	if n > len(r.rest) {
		return nil, errTruncatedGIF
	}
	b := r.rest[:n]
	r.rest = r.rest[n:]
	return b, nil
}

func le16(b []byte) int { return int(b[0]) | int(b[1])<<8 }

// colorTableSize is the bytes of the color table a descriptor's flags tell of.
func colorTableSize(flags byte) int {
	if flags&0x80 == 0 {
		return 0
	}
	return 3 << (1 + flags&7)
}

// decode decodes the frame's own pixels, as those of a GIF of it alone.
func (f gifFrame) decode() (image.Image, error) {
	return gif.Decode(io.MultiReader(bytes.NewReader(f.head), bytes.NewReader(f.blocks)))
}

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
	r, err := newGIFReader(data)
	if err != nil {
		return nil, nil, err
	}
	if err := checkDims(r.w, r.h, maxFramePixels); err != nil {
		return nil, nil, err
	}
	n, pixels := 0, int64(0)
	all := r
	for {
		f, err := all.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		n++
		pixels += int64(f.bounds.Dx()) * int64(f.bounds.Dy())
	}
	if n == 0 {
		return nil, nil, errors.New("gif: missing image data")
	}

	anim := newAnimBuilder(r.w, r.h, n, pixels, boxW, boxH)
	canvas := image.NewRGBA(image.Rect(0, 0, r.w, r.h))
	var prev *image.RGBA // what a frame to be undone was drawn over
	for range n {
		f, err := r.next()
		if err != nil {
			return nil, nil, err
		}
		src, err := f.decode()
		if err != nil {
			return nil, nil, err
		}
		if anim != nil && f.disposal == gif.DisposalPrevious {
			if prev == nil {
				prev = image.NewRGBA(canvas.Rect)
			}
			draw.Draw(prev, f.bounds, canvas, f.bounds.Min, draw.Src)
		}
		draw.Draw(canvas, f.bounds, src, f.bounds.Min, draw.Over)
		if anim == nil {
			return canvas, nil, nil
		}
		anim.add(canvas, f.delay)

		switch f.disposal {
		case gif.DisposalBackground:
			draw.Draw(canvas, f.bounds, image.Transparent, image.Point{}, draw.Src)
		case gif.DisposalPrevious:
			draw.Draw(canvas, f.bounds, prev, f.bounds.Min, draw.Src)
		}
	}

	passes := 0
	switch {
	case all.loopCount < 0:
		passes = 1
	case all.loopCount > 0:
		passes = all.loopCount + 1
	}
	return nil, NewAnimation(anim.frames, anim.delays, passes, image.Pt(r.w, r.h)), nil
}

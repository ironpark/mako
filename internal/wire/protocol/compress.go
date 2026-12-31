package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"sync"

	"github.com/klauspost/compress/zstd"
	"google.golang.org/protobuf/proto"
)

// A frame between daemons is compressed with zstd when that makes it
// smaller by enough: a file, a diff, a conversation, a screen. Its length
// then has packedBit set, and is the compressed length. A reader takes
// either. See docs/protocol.md.
const (
	packedBit = 1 << 31
	// packMin is the smallest envelope worth compressing: below it, the
	// work outweighs what it saves.
	packMin = 1 << 10
	// packWindow is how far back a packed frame may refer. An encoder
	// keeps a history its size once it packs a frame of more than a block,
	// and there is one encoder for each of a few frames packed at once:
	// at zstd's 8 MiB that kept 8 MiB each, 54 MB in a window that had
	// read some conversations, and at 1 MiB still 5 MB. A conversation's
	// or a file's repeats lie close together: 256 KiB finds most of them.
	packWindow = 256 << 10
	// baseID is the ID zstd has a frame name its dictionary by. A base is
	// told apart by those who agree on it, so all have one.
	baseID = 1
	// packers is how many frames are packed at once; more wait.
	packers = 4
)

var (
	encoder = sync.OnceValue(func() *zstd.Encoder {
		e, _ := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderCRC(false), zstd.WithLowerEncoderMem(true),
			zstd.WithWindowSize(packWindow), zstd.WithEncoderConcurrency(packers))
		return e
	})
	decoder = sync.OnceValue(func() *zstd.Decoder {
		d, _ := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(MaxFrameSize))
		return d
	})
)

// Compress is b compressed with zstd.
func Compress(b []byte) []byte {
	return encoder().EncodeAll(b, make([]byte, 0, len(b)/2))
}

// Decompress is what Compress compressed, refused past MaxFrameSize.
func Decompress(b []byte) ([]byte, error) {
	return decoder().DecodeAll(b, nil)
}

// CompressFrom is b compressed as what it adds to base, which its reader has
// too: a state sent again with little of it changed costs that little. It is
// checked as it is read, so one read from another base is refused.
func CompressFrom(base, b []byte) ([]byte, error) {
	// The window takes in all of base wherever in b it is referred to from.
	window := zstd.MinWindowSize
	for window < len(base)+len(b) && window < MaxFrameSize {
		window <<= 1
	}
	e, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderCRC(true), zstd.WithLowerEncoderMem(true),
		zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(window), zstd.WithEncoderDictRaw(baseID, base))
	if err != nil {
		return nil, err
	}
	defer e.Close()
	return e.EncodeAll(b, nil), nil
}

// DecompressFrom is what CompressFrom compressed from the same base, refused
// past MaxFrameSize.
func DecompressFrom(base, b []byte) ([]byte, error) {
	d, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxMemory(MaxFrameSize),
		zstd.WithDecoderDictRaw(baseID, base))
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.DecodeAll(b, nil)
}

func decompressTo(dst, b []byte) ([]byte, error) {
	return decoder().DecodeAll(b, dst)
}

// AskPackedStream has req ask for its stream's frames packed as one, when
// it is of a stream whose frames repeat what came before. Only a relay that
// unpacks them for its front-end asks. A daemon that does not know a
// request's pack_stream sends its frames as before.
func AskPackedStream(req proto.Message) {
	switch r := req.(type) {
	case *Attach:
		r.PackStream = true
	case *WatchChat:
		r.PackStream = true
	case *SubscribeSession:
		r.PackStream = true
	}
}

// packed is b compressed, or false when that does not save an eighth of it.
func packed(b []byte) ([]byte, bool) {
	if len(b) < packMin {
		return nil, false
	}
	out := Compress(b)
	if len(out) > len(b)-len(b)/8 {
		return nil, false
	}
	return out, true
}

// An attached session's output repeats itself: a spinner redrawn, a status
// line, the same colours and cursor moves. So does a conversation followed:
// a reply being written is told whole, ten times a second. Each of those
// frames is too small to pack alone, or tells again what the last did, but
// packed as pieces of one zstd stream, each costs only what is new since
// the frames before it. A frame so packed
// has streamedBit set in its length, and starts with its envelope's size
// as a uvarint; the rest is the stream's next piece, flushed so it can be
// read as it comes. Only a reader that asked for it gets one: see
// AskPackedStream.
const (
	streamedBit = 1 << 30
	// streamWindow is how far back a streamed frame may refer: a few
	// screens of a large terminal, redrawn whole. Its reader keeps a
	// history as long as the window the writer used, for as long as the
	// stream is attached, so each attached session cost 1 MiB at both
	// ends when it was that.
	streamWindow = 256 << 10
	// streamReadWindow is the longest window a reader takes: a writer
	// before streamWindow shrank used 1 MiB.
	streamReadWindow = 1 << 20
)

var (
	errPackerClosed   = errors.New("protocol: packer closed")
	errUnpackerClosed = errors.New("protocol: unpacker closed")
)

// A Packer packs the frames of one stream as one zstd stream. Its frames
// are written one at a time, as a stream's are.
type Packer struct {
	mu     sync.Mutex
	closed bool
	out    bytes.Buffer
	enc    *zstd.Encoder
}

// NewPacker starts a stream of packed frames.
func NewPacker() *Packer {
	p := &Packer{}
	p.enc, _ = zstd.NewWriter(&p.out, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderCRC(false),
		zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(streamWindow), zstd.WithLowerEncoderMem(true))
	return p
}

// Close releases the encoder and its internal buffer. Safe to call repeatedly.
func (p *Packer) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	var err error
	if p.enc != nil {
		err = p.enc.Close()
		p.enc = nil
	}
	p.out = bytes.Buffer{}
	return err
}

// pack appends b, packed as the stream's next piece, to dst.
func (p *Packer) pack(dst, b []byte) ([]byte, error) {
	if p == nil {
		return nil, errPackerClosed
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.enc == nil {
		return nil, errPackerClosed
	}
	p.out.Reset()
	if _, err := p.enc.Write(b); err != nil {
		return nil, err
	}
	if err := p.enc.Flush(); err != nil {
		return nil, err
	}
	dst = binary.AppendUvarint(dst, uint64(len(b)))
	return append(dst, p.out.Bytes()...), nil
}

// An Unpacker reads the frames a Packer packed, in the order it packed
// them.
type Unpacker struct {
	mu     sync.Mutex
	closed bool
	in     bytes.Reader
	dec    *zstd.Decoder
}

// Close releases the decoder and its reader state. Safe to call repeatedly.
func (u *Unpacker) Close() error {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return nil
	}
	u.closed = true
	if u.dec != nil {
		u.dec.Close()
		u.dec = nil
	}
	u.in.Reset(nil)
	return nil
}

// unpack is the envelope a streamed frame's body b carries.
func (u *Unpacker) unpack(b []byte) ([]byte, error) {
	return u.unpackTo(nil, b)
}

func (u *Unpacker) unpackTo(dst, b []byte) ([]byte, error) {
	if u == nil {
		return nil, errUnpackerClosed
	}
	n, k := binary.Uvarint(b)
	if k <= 0 || n > MaxFrameSize {
		return nil, errors.New("a streamed frame's size is out of range")
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return nil, errUnpackerClosed
	}
	if u.dec == nil {
		var err error
		u.dec, err = zstd.NewReader(&u.in, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(streamReadWindow),
			zstd.WithDecoderMaxMemory(MaxFrameSize), zstd.WithDecoderLowmem(true))
		if err != nil {
			return nil, err
		}
	}
	// The piece decodes to exactly the envelope, so reading that much
	// takes all of it and reads no further: the next piece is in the next
	// frame.
	u.in.Reset(b[k:])
	base := len(dst)
	out := slices.Grow(dst, int(n))[:base+int(n)]
	if _, err := io.ReadFull(u.dec, out[base:]); err != nil {
		return nil, err
	}
	if u.in.Len() != 0 {
		return nil, errors.New("a streamed frame holds more than its envelope")
	}
	return out, nil
}

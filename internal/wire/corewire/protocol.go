package corewire

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	// FrameHeaderSize is the fixed 8-byte binary frame prefix:
	// [u32be payload_len][u8 frame_type][u8 flags][u16be reserved].
	FrameHeaderSize = 8

	// MaxFramePayload caps individual frame payloads at 4 MiB.
	MaxFramePayload = 4 << 20

	// MaxMessage caps a message sent in several frames (WriteMessage). An
	// ACP prompt is the longest: its attachments, in base64.
	MaxMessage = 32 << 20

	// MaxCheckpointVTBytes caps terminal checkpoint payloads at 512 KiB.
	MaxCheckpointVTBytes = 512 << 10
)

// FrameType identifies a core binary protocol message.
type FrameType uint8

const (
	FrameAuth              FrameType = 0x01
	FrameHello             FrameType = 0x02
	FrameAttach            FrameType = 0x03
	FrameReplayDone        FrameType = 0x04
	FrameSignal            FrameType = 0x05
	FrameClose             FrameType = 0x06
	FrameReap              FrameType = 0x07
	FrameUpdateMeta        FrameType = 0x08
	FrameExited            FrameType = 0x09
	FrameWrite             FrameType = 0x10
	FrameOutput            FrameType = 0x11
	FrameResize            FrameType = 0x12
	FrameCheckpoint        FrameType = 0x13
	FrameCheckpointData    FrameType = 0x14
	FrameIdleChanged       FrameType = 0x15
	FrameWriteAck          FrameType = 0x16
	FrameRPCSend           FrameType = 0x20
	FrameRPCRecv           FrameType = 0x21
	FrameAckRecv           FrameType = 0x22
	FrameACPCheckpoint     FrameType = 0x23
	FrameACPCheckpointData FrameType = 0x24
	FrameOrphanRPCResult   FrameType = 0x25
)

// FrameWrite flags.
const (
	// FlagWriteAck asks coreHost to reply with FrameWriteAck after writing the
	// chunk to the child PTY (or failing). Payload is [u64be write_id][raw_bytes].
	FlagWriteAck uint8 = 0x01
)

// FlagMore marks a frame whose payload goes on in the next frame, of the same
// type. Only a peer that said LongMessages in its AuthPayload or HelloPayload
// takes one: a core outlives the daemon that started it, so either side can be
// the older.
const FlagMore uint8 = 0x80

// Frame holds a decoded binary frame, or a message put together from several.
type Frame struct {
	Type    FrameType
	Flags   uint8
	Payload []byte
}

// WriteFrame writes one 8-byte-framed message to w.
func WriteFrame(w io.Writer, typ FrameType, flags uint8, payload []byte) error {
	if len(payload) > MaxFramePayload {
		return fmt.Errorf("corewire: frame 0x%02x payload %d exceeds %d bytes", uint8(typ), len(payload), MaxFramePayload)
	}
	var hdr [FrameHeaderSize]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(len(payload)))
	hdr[4] = uint8(typ)
	hdr[5] = flags
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

// WriteJSONFrame marshals v as JSON and writes it as a frame.
func WriteJSONFrame(w io.Writer, typ FrameType, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFrame(w, typ, 0, b)
}

// WriteMessage writes payload in as many frames as it takes. Nothing else may
// be written to w until it returns.
func WriteMessage(w io.Writer, typ FrameType, payload []byte) error {
	if len(payload) > MaxMessage {
		return fmt.Errorf("corewire: message 0x%02x of %d bytes exceeds %d", uint8(typ), len(payload), MaxMessage)
	}
	for len(payload) > MaxFramePayload {
		if err := WriteFrame(w, typ, FlagMore, payload[:MaxFramePayload]); err != nil {
			return err
		}
		payload = payload[MaxFramePayload:]
	}
	return WriteFrame(w, typ, 0, payload)
}

// ReadFrame reads a frame from r, and the rest of its message when it goes on
// in others.
func ReadFrame(r io.Reader) (Frame, error) {
	f, err := readFrame(r)
	for err == nil && f.Flags&FlagMore != 0 {
		var next Frame
		if next, err = readFrame(r); err != nil {
			break
		}
		if next.Type != f.Type {
			return Frame{}, fmt.Errorf("corewire: frame 0x%02x inside message 0x%02x", uint8(next.Type), uint8(f.Type))
		}
		if len(f.Payload)+len(next.Payload) > MaxMessage {
			return Frame{}, fmt.Errorf("corewire: incoming message 0x%02x exceeds %d bytes", uint8(f.Type), MaxMessage)
		}
		f.Payload = append(f.Payload, next.Payload...)
		f.Flags = f.Flags&^FlagMore | next.Flags&FlagMore
	}
	if errors.Is(err, io.EOF) && f.Flags&FlagMore != 0 {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		return Frame{}, err
	}
	return f, nil
}

func readFrame(r io.Reader) (Frame, error) {
	var hdr [FrameHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return Frame{}, err
	}
	n := binary.BigEndian.Uint32(hdr[0:4])
	if n > MaxFramePayload {
		return Frame{}, fmt.Errorf("corewire: incoming frame 0x%02x payload %d exceeds %d bytes", hdr[4], n, MaxFramePayload)
	}
	payload := make([]byte, n)
	if n > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return Frame{}, err
		}
	}
	return Frame{
		Type:    FrameType(hdr[4]),
		Flags:   hdr[5],
		Payload: payload,
	}, nil
}

// TrackedModes holds minimal DEC/Kitty terminal mode state tracked inside the
// core ring writer for Case 3 fallback recovery.
type TrackedModes struct {
	AltScreen      bool `json:"alt_screen"`
	BracketedPaste bool `json:"bracketed_paste"`
	KittyKbdDepth  int  `json:"kitty_kbd_depth"`
}

// AuthPayload is sent on FrameAuth (makod -> core).
type AuthPayload struct {
	ProtoVersion int    `json:"proto_version"`
	Token        string `json:"token"`
	SessionID    string `json:"session_id"`
	RunID        string `json:"run_id"`
	DaemonPID    int    `json:"daemon_pid"`
	LongMessages bool   `json:"long_messages,omitempty"` // takes FlagMore
}

// HelloPayload is sent on FrameHello (core -> makod).
type HelloPayload struct {
	ProtoVersion    int          `json:"proto_version"`
	ControlGen      uint64       `json:"control_gen"`
	Mode            Mode         `json:"mode"`
	AgentPID        int          `json:"agent_pid"`
	Cols            uint16       `json:"cols"`
	Rows            uint16       `json:"rows"`
	CellW           uint16       `json:"cell_w"`
	CellH           uint16       `json:"cell_h"`
	Idle            bool         `json:"idle"`
	Exited          bool         `json:"exited"`
	ExitCode        int64        `json:"exit_code"`
	RingStartSeq    uint64       `json:"ring_start_seq"`
	HeadSeq         uint64       `json:"head_seq"`
	HasCheckpoint   bool         `json:"has_checkpoint"`
	CheckpointSeq   uint64       `json:"checkpoint_seq,omitempty"`
	CheckpointCols  uint16       `json:"checkpoint_cols,omitempty"`
	CheckpointRows  uint16       `json:"checkpoint_rows,omitempty"`
	CheckpointTitle string       `json:"checkpoint_title,omitempty"`
	TrackedModes    TrackedModes `json:"tracked_modes"`
	WriteAck        bool         `json:"write_ack,omitempty"`
	LongMessages    bool         `json:"long_messages,omitempty"` // takes FlagMore
}

// AttachPayload is sent on FrameAttach (makod -> core).
type AttachPayload struct {
	FromSeq           uint64 `json:"from_seq"`
	IncludeCheckpoint bool   `json:"include_checkpoint"`
}

// ReplayDonePayload is sent on FrameReplayDone (core -> makod).
type ReplayDonePayload struct {
	HeadSeq uint64 `json:"head_seq"`
}

// SignalPayload is sent on FrameSignal (makod -> core).
type SignalPayload struct {
	Sig int `json:"sig"`
}

// ClosePayload is sent on FrameClose (makod -> core).
type ClosePayload struct {
	GraceMS int64 `json:"grace_ms"`
}

// UpdateMetaPayload is sent on FrameUpdateMeta (makod -> core).
type UpdateMetaPayload struct {
	Codex        *CodexMeta `json:"codex,omitempty"`
	ACP          *ACPMeta   `json:"acp,omitempty"`
	CleanupPaths []string   `json:"cleanup_paths,omitempty"`
}

// ExitedPayload is sent on FrameExited (core -> makod).
type ExitedPayload struct {
	ExitCode int64     `json:"exit_code"`
	ExitedAt time.Time `json:"exited_at"`
}

// ResizePayload is sent on FrameResize (makod -> core).
type ResizePayload struct {
	Cols  uint16 `json:"cols"`
	Rows  uint16 `json:"rows"`
	CellW uint16 `json:"cell_w"`
	CellH uint16 `json:"cell_h"`
}

// IdleChangedPayload is sent on FrameIdleChanged (core -> makod).
type IdleChangedPayload struct {
	Idle bool `json:"idle"`
}

// WriteAckPayload is sent on FrameWriteAck (core -> makod) in response to a
// FrameWrite with FlagWriteAck set, after the child PTY write finishes or fails.
type WriteAckPayload struct {
	ID      uint64 `json:"id"`
	Written int    `json:"written"`
	Err     string `json:"err,omitempty"`
}

// CheckpointHeader describes a FrameCheckpoint / FrameCheckpointData payload.
type CheckpointHeader struct {
	Seq   uint64 `json:"seq"`
	Cols  uint16 `json:"cols"`
	Rows  uint16 `json:"rows"`
	CellW uint16 `json:"cell_w"`
	CellH uint16 `json:"cell_h"`
	Title string `json:"title,omitempty"`
}

// EncodeCheckpointPayload packs [u32be json_len][json_header][vt_bytes].
func EncodeCheckpointPayload(hdr CheckpointHeader, vt []byte) ([]byte, error) {
	if len(vt) > MaxCheckpointVTBytes {
		return nil, fmt.Errorf("corewire: checkpoint vt_bytes %d exceeds %d", len(vt), MaxCheckpointVTBytes)
	}
	jb, err := json.Marshal(hdr)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 4+len(jb)+len(vt))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(jb)))
	copy(out[4:4+len(jb)], jb)
	copy(out[4+len(jb):], vt)
	return out, nil
}

// DecodeCheckpointPayload unpacks [u32be json_len][json_header][vt_bytes].
func DecodeCheckpointPayload(payload []byte) (CheckpointHeader, []byte, error) {
	if len(payload) < 4 {
		return CheckpointHeader{}, nil, errors.New("corewire: truncated checkpoint payload")
	}
	jlen := int(binary.BigEndian.Uint32(payload[0:4]))
	if jlen < 0 || 4+jlen > len(payload) {
		return CheckpointHeader{}, nil, errors.New("corewire: invalid checkpoint header length")
	}
	var hdr CheckpointHeader
	if err := json.Unmarshal(payload[4:4+jlen], &hdr); err != nil {
		return CheckpointHeader{}, nil, err
	}
	return hdr, payload[4+jlen:], nil
}

// EncodeSeqDataPayload packs [u64be seq][raw_bytes] for FrameOutput / FrameRPCRecv.
func EncodeSeqDataPayload(seq uint64, data []byte) []byte {
	out := make([]byte, 8+len(data))
	binary.BigEndian.PutUint64(out[0:8], seq)
	copy(out[8:], data)
	return out
}

// DecodeSeqDataPayload unpacks [u64be seq][raw_bytes].
func DecodeSeqDataPayload(payload []byte) (uint64, []byte, error) {
	if len(payload) < 8 {
		return 0, nil, errors.New("corewire: truncated seq payload")
	}
	return binary.BigEndian.Uint64(payload[0:8]), payload[8:], nil
}

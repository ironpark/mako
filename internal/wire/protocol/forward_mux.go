package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// MaxSSHAgentFrameSize bounds individual SSH-agent protocol frames (256 KiB).
const MaxSSHAgentFrameSize = 256 << 10

// Standard SSH-agent message type bytes (draft-miller-ssh-agent).
const (
	SSHAgentMsgFailure           byte = 5
	SSHAgentMsgRequestIdentities byte = 11
	SSHAgentMsgIdentitiesAnswer  byte = 12
)

// ErrSSHAgentFrameSize indicates an empty or oversized SSH-agent frame.
var ErrSSHAgentFrameSize = errors.New("ssh-agent: invalid or oversized frame")

// ReadSSHAgentFrame reads one standard SSH-agent wire message
// ([len uint32][payload]) bounded by maxSize (defaulting to
// MaxSSHAgentFrameSize when 0).
func ReadSSHAgentFrame(r io.Reader, maxSize uint32) ([]byte, error) {
	if maxSize == 0 {
		maxSize = MaxSSHAgentFrameSize
	}
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > maxSize {
		return nil, fmt.Errorf("%w: %d bytes", ErrSSHAgentFrameSize, n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return buf, nil
}

// WriteSSHAgentFrame writes one standard SSH-agent wire message
// ([len uint32][payload]) bounded by maxSize.
func WriteSSHAgentFrame(w io.Writer, payload []byte, maxSize uint32) error {
	if maxSize == 0 {
		maxSize = MaxSSHAgentFrameSize
	}
	if len(payload) == 0 || uint64(len(payload)) > uint64(maxSize) {
		return fmt.Errorf("%w: %d bytes", ErrSSHAgentFrameSize, len(payload))
	}
	buf := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(buf[:4], uint32(len(payload)))
	copy(buf[4:], payload)
	_, err := w.Write(buf)
	return err
}

// ReadSSHAgentMuxFrame reads one multiplexed SSH-agent packet
// ([reqID uint32][len uint32][payload]) from r. A zero reqID with zero length
// is permitted as a keepalive frame.
func ReadSSHAgentMuxFrame(r io.Reader, maxSize uint32) (uint32, []byte, error) {
	if maxSize == 0 {
		maxSize = MaxSSHAgentFrameSize
	}
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	reqID := binary.BigEndian.Uint32(hdr[:4])
	n := binary.BigEndian.Uint32(hdr[4:8])
	if reqID == 0 && n == 0 {
		return 0, nil, nil
	}
	if reqID == 0 || n == 0 || n > maxSize {
		return 0, nil, fmt.Errorf("%w: req=%d len=%d", ErrSSHAgentFrameSize, reqID, n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		if errors.Is(err, io.EOF) {
			return 0, nil, io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return reqID, buf, nil
}

// WriteSSHAgentMuxFrame writes one multiplexed SSH-agent packet
// ([reqID uint32][len uint32][payload]) to w.
func WriteSSHAgentMuxFrame(w io.Writer, reqID uint32, payload []byte, maxSize uint32) error {
	if maxSize == 0 {
		maxSize = MaxSSHAgentFrameSize
	}
	if reqID == 0 && len(payload) == 0 {
		var hdr [8]byte
		_, err := w.Write(hdr[:])
		return err
	}
	if reqID == 0 || len(payload) == 0 || uint64(len(payload)) > uint64(maxSize) {
		return fmt.Errorf("%w: req=%d len=%d", ErrSSHAgentFrameSize, reqID, len(payload))
	}
	buf := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(buf[:4], reqID)
	binary.BigEndian.PutUint32(buf[4:8], uint32(len(payload)))
	copy(buf[8:], payload)
	_, err := w.Write(buf)
	return err
}

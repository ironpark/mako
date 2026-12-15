package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// MaxSSHAgentFrameSize bounds individual SSH-agent protocol frames (256 KiB).
const MaxSSHAgentFrameSize = 256 << 10

// Standard SSH-agent message type bytes (draft-miller-ssh-agent / OpenSSH PROTOCOL.agent).
const (
	SSHAgentMsgFailure           byte = 5
	SSHAgentMsgSuccess           byte = 6
	SSHAgentMsgRequestIdentities byte = 11
	SSHAgentMsgIdentitiesAnswer  byte = 12
	SSHAgentMsgSignRequest       byte = 13
	SSHAgentMsgSignResponse      byte = 14
	SSHAgentMsgExtension         byte = 27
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
// ([sessionID uint32][len uint32][payload]) from r.
//   - sessionID == 0, len == 0: keepalive frame (returns 0, nil, nil).
//   - sessionID != 0, len == 0: client session close frame (returns sessionID, nil, nil).
//   - sessionID != 0, 1 <= len <= maxSize: agent message frame on sessionID.
func ReadSSHAgentMuxFrame(r io.Reader, maxSize uint32) (uint32, []byte, error) {
	if maxSize == 0 {
		maxSize = MaxSSHAgentFrameSize
	}
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	id := binary.BigEndian.Uint32(hdr[:4])
	n := binary.BigEndian.Uint32(hdr[4:8])
	if n == 0 {
		return id, nil, nil
	}
	if id == 0 || n > maxSize {
		return 0, nil, fmt.Errorf("%w: id=%d len=%d", ErrSSHAgentFrameSize, id, n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		if errors.Is(err, io.EOF) {
			return 0, nil, io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return id, buf, nil
}

// WriteSSHAgentMuxFrame writes one multiplexed SSH-agent packet
// ([sessionID uint32][len uint32][payload]) to w. An empty payload encodes a
// keepalive frame (sessionID == 0) or a client session close notification
// (sessionID != 0).
func WriteSSHAgentMuxFrame(w io.Writer, id uint32, payload []byte, maxSize uint32) error {
	if maxSize == 0 {
		maxSize = MaxSSHAgentFrameSize
	}
	if len(payload) == 0 {
		var hdr [8]byte
		binary.BigEndian.PutUint32(hdr[:4], id)
		_, err := w.Write(hdr[:])
		return err
	}
	if id == 0 || uint64(len(payload)) > uint64(maxSize) {
		return fmt.Errorf("%w: id=%d len=%d", ErrSSHAgentFrameSize, id, len(payload))
	}
	buf := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(buf[:4], id)
	binary.BigEndian.PutUint32(buf[4:8], uint32(len(payload)))
	copy(buf[8:], payload)
	_, err := w.Write(buf)
	return err
}

// IsSSHSessionBindExtensionFrame reports whether payload is a well-formed
// OpenSSH "session-bind@openssh.com" SSH_AGENTC_EXTENSION (27) request frame.
func IsSSHSessionBindExtensionFrame(payload []byte) bool {
	const extName = "session-bind@openssh.com"
	return len(payload) >= 1+4+len(extName) &&
		payload[0] == SSHAgentMsgExtension &&
		binary.BigEndian.Uint32(payload[1:5]) == uint32(len(extName)) &&
		string(payload[5:5+len(extName)]) == extName
}

// IsAllowedSSHAgentRequest reports whether a raw SSH-agent request payload is
// permitted through Mako's dynamic and forwarded SSH-agent proxies:
//   - SSH_AGENTC_REQUEST_IDENTITIES (11): read-only public key listing
//   - SSH_AGENTC_SIGN_REQUEST (13): strictly allowlisted SSH userauth / SSHSIG
//     payloads (blocking Mako node-certificate forgery and arbitrary signing)
//   - SSH_AGENTC_EXTENSION (27): only "session-bind@openssh.com" and "query"
//
// All key-mutation and lock/unlock operations (ssh-add, ssh-add -d/-D/-x/-X,
// PKCS#11 smartcard load/unload, and unknown extensions) are denied.
func IsAllowedSSHAgentRequest(payload []byte) bool {
	if len(payload) == 0 {
		return false
	}
	switch payload[0] {
	case SSHAgentMsgRequestIdentities:
		return len(payload) == 1
	case SSHAgentMsgSignRequest:
		keyBlob, rest, ok := readSSHWireString(payload[1:])
		if !ok || len(keyBlob) == 0 {
			return false
		}
		data, rest, ok := readSSHWireString(rest)
		if !ok || len(rest) != 4 {
			return false
		}
		return IsAllowedSSHSignData(data)
	case SSHAgentMsgExtension:
		extName, _, ok := readSSHWireString(payload[1:])
		if !ok {
			return false
		}
		switch string(extName) {
		case "session-bind@openssh.com", "query":
			return true
		default:
			return false
		}
	default:
		return false
	}
}

// IsAllowedSSHSignData enforces an explicit denylist for Mako domain-separated
// payloads (such as "mako-node-cert/1\x00...") and a positive structural
// allowlist accepting ONLY:
//  1. RFC 4252 §7 SSH_MSG_USERAUTH_REQUEST publickey signing payloads (including
//     OpenSSH publickey-hostbound-v00@openssh.com), or
//  2. OpenSSH SSHSIG payloads (used by git commit -S / ssh-keygen -Y sign).
func IsAllowedSSHSignData(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	if bytes.HasPrefix(data, []byte("mako-")) {
		return false
	}
	if isOpenSSHSSHSIGSignData(data) {
		return true
	}
	return isRFC4252UserauthSignData(data)
}

func isOpenSSHSSHSIGSignData(data []byte) bool {
	rest, ok := bytes.CutPrefix(data, []byte("SSHSIG"))
	if !ok {
		return false
	}
	namespace, rest, ok := readSSHWireString(rest)
	if !ok || len(namespace) == 0 {
		return false
	}
	reserved, rest, ok := readSSHWireString(rest)
	if !ok || len(reserved) != 0 {
		return false
	}
	hashAlgo, rest, ok := readSSHWireString(rest)
	if !ok {
		return false
	}
	switch string(hashAlgo) {
	case "sha256", "sha512":
	default:
		return false
	}
	hash, rest, ok := readSSHWireString(rest)
	if !ok || len(hash) == 0 {
		return false
	}
	return len(rest) == 0
}

func isRFC4252UserauthSignData(data []byte) bool {
	sessionID, rest, ok := readSSHWireString(data)
	if !ok || len(sessionID) < 1 || len(sessionID) > 256 || len(rest) == 0 {
		return false
	}
	// RFC 4252 §7: SSH_MSG_USERAUTH_REQUEST == 50.
	if rest[0] != 50 {
		return false
	}
	rest = rest[1:]

	username, rest, ok := readSSHWireString(rest)
	if !ok || len(username) == 0 {
		return false
	}
	service, rest, ok := readSSHWireString(rest)
	if !ok {
		return false
	}
	switch string(service) {
	case "ssh-connection", "ssh-userauth":
	default:
		return false
	}
	method, rest, ok := readSSHWireString(rest)
	if !ok {
		return false
	}
	hostBound := false
	switch string(method) {
	case "publickey":
	case "publickey-hostbound-v00@openssh.com":
		hostBound = true
	default:
		return false
	}
	// boolean TRUE (1)
	if len(rest) == 0 || rest[0] != 1 {
		return false
	}
	rest = rest[1:]

	algo, rest, ok := readSSHWireString(rest)
	if !ok || len(algo) == 0 {
		return false
	}
	pubKeyBlob, rest, ok := readSSHWireString(rest)
	if !ok || len(pubKeyBlob) == 0 {
		return false
	}
	if hostBound {
		hostKeyBlob, rest2, ok := readSSHWireString(rest)
		if !ok || len(hostKeyBlob) == 0 {
			return false
		}
		rest = rest2
	}
	return len(rest) == 0
}

func readSSHWireString(b []byte) (val, rest []byte, ok bool) {
	if len(b) < 4 {
		return nil, nil, false
	}
	n := binary.BigEndian.Uint32(b[:4])
	if uint64(n) > uint64(len(b)-4) {
		return nil, nil, false
	}
	return b[4 : 4+n], b[4+n:], true
}

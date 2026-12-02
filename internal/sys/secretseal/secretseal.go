// Package secretseal seals a secret the user types in a front-end to the
// daemon of the session whose agent asked for it, so that no node that
// relays the answer, nor a log of it, reads the secret
// (docs/protocol.md#secrets).
//
// The daemon makes a one-time P-256 key for each request and shows its
// public key as Approval.secret_pub. The front-end answers with
// AnswerApproval.secret:
//
//	client_pub (65 bytes, uncompressed P-256) || nonce (12) || AES-256-GCM ciphertext and tag
//
// whose key is HKDF-SHA256 of the ECDH shared secret (the 32-byte X
// coordinate), with no salt and info "mako secret v1" || client_pub ||
// daemon_pub, and whose additional data is session_id || 0x00 ||
// approval_id. Only the Go and Java standard libraries are needed.
package secretseal

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"strings"
)

const (
	// PubLen is the length of an uncompressed P-256 public key.
	PubLen = 65
	// NonceLen is the length of the AES-GCM nonce.
	NonceLen = 12
	// Overhead is what sealing adds to the secret.
	Overhead = PubLen + NonceLen + 16
	// MaxSecret is the longest secret, in bytes, a daemon takes.
	MaxSecret = 8 << 10
	// kdfInfo begins the HKDF info.
	kdfInfo = "mako secret v1"
)

// ErrOpen says a sealed secret does not open: sealed to another key or
// request, or altered.
var ErrOpen = errors.New("the secret does not open")

// NewKey makes a request's one-time key.
func NewKey() (*ecdh.PrivateKey, error) {
	return ecdh.P256().GenerateKey(rand.Reader)
}

// Seal seals secret to daemonPub, the request's Approval.secret_pub, for
// the approval approvalID of session sessionID: what a front-end answers
// with.
func Seal(daemonPub []byte, sessionID, approvalID string, secret []byte) ([]byte, error) {
	if strings.ContainsRune(sessionID, 0) || strings.ContainsRune(approvalID, 0) {
		return nil, errors.New("secretseal: session and approval IDs cannot contain NUL")
	}
	pub, err := ecdh.P256().NewPublicKey(daemonPub)
	if err != nil {
		return nil, err
	}
	eph, err := NewKey()
	if err != nil {
		return nil, err
	}
	shared, err := eph.ECDH(pub)
	if err != nil {
		return nil, err
	}
	clientPub := eph.PublicKey().Bytes()
	aead, err := newAEAD(shared, clientPub, daemonPub)
	clear(shared)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, Overhead+len(secret))
	out = append(out, clientPub...)
	nonce := make([]byte, NonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out = append(out, nonce...)
	return aead.Seal(out, nonce, secret, aad(sessionID, approvalID)), nil
}

// Open opens what Seal sealed to key's public key for the approval
// approvalID of session sessionID. The caller clears the secret once done
// with it.
func Open(key *ecdh.PrivateKey, sessionID, approvalID string, sealed []byte) ([]byte, error) {
	if key == nil || len(sealed) < Overhead || strings.ContainsRune(sessionID, 0) || strings.ContainsRune(approvalID, 0) {
		return nil, ErrOpen
	}
	clientPub, nonce, ct := sealed[:PubLen], sealed[PubLen:PubLen+NonceLen], sealed[PubLen+NonceLen:]
	pub, err := ecdh.P256().NewPublicKey(clientPub)
	if err != nil {
		return nil, ErrOpen
	}
	shared, err := key.ECDH(pub)
	if err != nil {
		return nil, ErrOpen
	}
	aead, err := newAEAD(shared, clientPub, key.PublicKey().Bytes())
	clear(shared)
	if err != nil {
		return nil, ErrOpen
	}
	plain, err := aead.Open(nil, nonce, ct, aad(sessionID, approvalID))
	if err != nil {
		return nil, ErrOpen
	}
	return plain, nil
}

func newAEAD(shared, clientPub, daemonPub []byte) (cipher.AEAD, error) {
	info := make([]byte, 0, len(kdfInfo)+2*PubLen)
	info = append(info, kdfInfo...)
	info = append(info, clientPub...)
	info = append(info, daemonPub...)
	key, err := hkdf.Key(sha256.New, shared, nil, string(info), 32)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func aad(sessionID, approvalID string) []byte {
	return []byte(sessionID + "\x00" + approvalID)
}

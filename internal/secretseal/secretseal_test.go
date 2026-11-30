package secretseal

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"testing"
)

// A secret sealed to a request's key opens with that key, for that
// session and approval alone; altered, or sealed to another key, it does
// not.
func TestSealOpens(t *testing.T) {
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	pub := key.PublicKey().Bytes()
	if len(pub) != PubLen || pub[0] != 4 {
		t.Fatalf("public key %d bytes, %x first", len(pub), pub[0])
	}
	secret := []byte("hunter2 $HOME\n")
	sealed, err := Seal(pub, "s1", "a1", secret)
	if err != nil {
		t.Fatal(err)
	}
	if len(sealed) != Overhead+len(secret) || bytes.Contains(sealed, secret) {
		t.Fatalf("sealed %d bytes: %x", len(sealed), sealed)
	}
	got, err := Open(key, "s1", "a1", sealed)
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("opened %q, %v", got, err)
	}

	other, _ := NewKey()
	flipped := bytes.Clone(sealed)
	flipped[len(flipped)-1] ^= 1
	for name, try := range map[string]func() ([]byte, error){
		"another session":  func() ([]byte, error) { return Open(key, "s2", "a1", sealed) },
		"another approval": func() ([]byte, error) { return Open(key, "s1", "a2", sealed) },
		"split ids":        func() ([]byte, error) { return Open(key, "s1\x00a", "1", sealed) },
		"another key":      func() ([]byte, error) { return Open(other, "s1", "a1", sealed) },
		"altered":          func() ([]byte, error) { return Open(key, "s1", "a1", flipped) },
		"short":            func() ([]byte, error) { return Open(key, "s1", "a1", sealed[:Overhead-1]) },
		"empty":            func() ([]byte, error) { return Open(key, "s1", "a1", nil) },
		"not a point":      func() ([]byte, error) { return Open(key, "s1", "a1", append(make([]byte, PubLen), sealed[PubLen:]...)) },
	} {
		if got, err := try(); !errors.Is(err, ErrOpen) || got != nil {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	if _, err := Seal([]byte("short"), "s1", "a1", secret); err == nil {
		t.Fatal("sealed to no key")
	}
	if _, err := Seal(key.PublicKey().Bytes(), "s1\x00a", "1", secret); err == nil {
		t.Fatal("sealed with NUL in sessionID")
	}
	if _, err := Seal(key.PublicKey().Bytes(), "s1", "a\x001", secret); err == nil {
		t.Fatal("sealed with NUL in approvalID")
	}
}

// What a front-end of another language does, step by step as the package
// documents it, opens: the format is the one documented.
func TestSealFormatAsDocumented(t *testing.T) {
	key, _ := NewKey()
	daemonPub := key.PublicKey().Bytes()
	eph, _ := ecdh.P256().GenerateKey(rand.Reader)
	shared, _ := eph.ECDH(key.PublicKey())
	clientPub := eph.PublicKey().Bytes()
	info := append(append([]byte("mako secret v1"), clientPub...), daemonPub...)
	k, err := hkdf.Key(sha256.New, shared, nil, string(info), 32)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := aes.NewCipher(k)
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, 12)
	_, _ = rand.Read(nonce)
	sealed := append(append(bytes.Clone(clientPub), nonce...), gcm.Seal(nil, nonce, []byte("pairing 1234"), []byte("sess\x00appr"))...)
	got, err := Open(key, "sess", "appr", sealed)
	if err != nil || string(got) != "pairing 1234" {
		t.Fatalf("opened %q, %v", got, err)
	}
}

package secretseal_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/mako/internal/sys/secretseal"
)

func TestSecretSealPropertiesHomun(t *testing.T) {
	// Generate two keys once outside the loop so 200 checks run in milliseconds.
	k1, err := secretseal.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	k2, err := secretseal.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	pub1 := k1.PublicKey().Bytes()

	homun.Check(t, func(t *homun.T) {
		sessID := t.Draw("session_id", gen.StringUTF8(0, 32))
		apprID := t.Draw("approval_id", gen.StringUTF8(0, 32))
		plaintext := t.Draw("secret", gen.Bytes(0, 1024))

		// 0. NUL bytes in sessionID or approvalID MUST be rejected (prevents AAD delimiter confusion).
		if strings.ContainsRune(sessID, 0) || strings.ContainsRune(apprID, 0) {
			if _, err := secretseal.Seal(pub1, sessID, apprID, plaintext); err == nil {
				t.Fatalf("Seal unexpectedly accepted NUL byte in (%q, %q)", sessID, apprID)
			}
			return
		}

		// 1. Round-trip Seal -> Open.
		sealed1, err := secretseal.Seal(pub1, sessID, apprID, plaintext)
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		opened, err := secretseal.Open(k1, sessID, apprID, sealed1)
		if err != nil {
			t.Fatalf("Open valid sealed: %v", err)
		}
		if !bytes.Equal(opened, plaintext) {
			t.Fatalf("round-trip mismatch: got len=%d want len=%d", len(opened), len(plaintext))
		}

		// 2. IND-CPA randomness: sealing identical inputs twice produces distinct ciphertexts.
		sealed2, err := secretseal.Seal(pub1, sessID, apprID, plaintext)
		if err != nil {
			t.Fatalf("Seal #2: %v", err)
		}
		if bytes.Equal(sealed1, sealed2) {
			t.Fatalf("two Seal calls produced identical ciphertext")
		}

		// 3. Wrong private key MUST fail Open.
		if _, err := secretseal.Open(k2, sessID, apprID, sealed1); err == nil {
			t.Fatalf("Open succeeded with wrong private key")
		}

		// 4. Context binding & AAD boundary immunity (splitting sessID+apprID differently must fail).
		if _, err := secretseal.Open(k1, sessID+"x", apprID, sealed1); err == nil {
			t.Fatalf("Open succeeded with modified sessionID")
		}
		if _, err := secretseal.Open(k1, sessID, apprID+"x", sealed1); err == nil {
			t.Fatalf("Open succeeded with modified approvalID")
		}
		if len(sessID) > 0 {
			// Move last byte of sessID to front of apprID: AAD must be length/delimiter-separated.
			altSess := sessID[:len(sessID)-1]
			altAppr := sessID[len(sessID)-1:] + apprID
			if altSess != sessID || altAppr != apprID {
				if _, err := secretseal.Open(k1, altSess, altAppr, sealed1); err == nil {
					t.Fatalf("AAD boundary collision between (%q,%q) and (%q,%q)", sessID, apprID, altSess, altAppr)
				}
			}
		}

		// 5. Bit-flip tamper detection at any byte offset in sealed ciphertext.
		tampered := bytes.Clone(sealed1)
		flipIdx := t.Draw("flip_idx", gen.IntRange(0, len(tampered)-1))
		flipBit := byte(1 << uint(t.Draw("flip_bit", gen.IntRange(0, 7))))
		tampered[flipIdx] ^= flipBit
		if _, err := secretseal.Open(k1, sessID, apprID, tampered); err == nil {
			t.Fatalf("Open accepted bit-flipped ciphertext at byte %d", flipIdx)
		}

		// 6. Truncation and trailing-byte tampering must fail.
		truncLen := t.Draw("trunc_len", gen.IntRange(0, len(sealed1)-1))
		if _, err := secretseal.Open(k1, sessID, apprID, sealed1[:truncLen]); err == nil {
			t.Fatalf("Open accepted truncated ciphertext len=%d (full=%d)", truncLen, len(sealed1))
		}
		extended := append(bytes.Clone(sealed1), 0x00)
		if _, err := secretseal.Open(k1, sessID, apprID, extended); err == nil {
			t.Fatalf("Open accepted extended ciphertext")
		}
	}, homun.WithChecks(200), homun.WithPropID("secretseal_properties"))
}

package helper

import (
	"bytes"
	"strings"
	"testing"
)

// An askpass's prompt for a user name is told from one for a password:
// git's "Username for ..." and prompts that name a user name before, or
// without, a password are for a user name; a password's, even of a user
// named in it, a passphrase's or one of no kind the askpass knows are for
// the secret; ssh's yes/no questions are neither.
func TestAskpassPromptKind(t *testing.T) {
	t.Parallel()
	for prompt, want := range map[string]int{
		"Username for 'https://github.com': ":         askpassForUser,
		"Username for 'https://secret.example.com': ": askpassForUser,
		"username: ":                     askpassForUser,
		"Enter your User Name:":          askpassForUser,
		"user_name?":                     askpassForUser,
		"User: ":                         askpassForUser,
		"login:":                         askpassForUser,
		"Username (not your password): ": askpassForUser,
		"Benutzername für 'https://github.com': ": askpassForUser,
		"사용자명 'https://github.com': ":             askpassForUser,
		"Nom d'utilisateur pour 'https://x.io': ": askpassForUser,

		"Password for 'https://alice@github.com': ":            askpassForSecret,
		"Password for 'https://username@github.com': ":         askpassForSecret,
		"[sudo] password for ironpark: ":                       askpassForSecret,
		"Password:":                                            askpassForSecret,
		"Enter passphrase for key '/home/u/.ssh/id_ed25519': ": askpassForSecret,
		"alice@host's password: ":                              askpassForSecret,
		"Enter PIN for user name alice: ":                      askpassForSecret,
		"Login password:":                                      askpassForSecret,
		"Verification code: ":                                  askpassForSecret,
		"":                                                     askpassForSecret,

		"The authenticity of host 'h (1.2.3.4)' can't be established.\nAre you sure you want to continue connecting (yes/no/[fingerprint])? ": askpassForConfirm,
	} {
		if got := askpassPromptKind(prompt); got != want {
			t.Errorf("%q: %d, want %d", prompt, got, want)
		}
	}
}

// --askpass-user is one line of a user name.
func TestCheckAskpassUser(t *testing.T) {
	t.Parallel()
	for name, ok := range map[string]bool{
		"alice":                  true,
		"x-access-token":         true,
		"a.b@example.com":        true,
		"alice\nhunter2":         false,
		"alice\r":                false,
		"a\x00":                  false,
		strings.Repeat("u", 256): true,
		strings.Repeat("u", 257): false,
	} {
		if err := checkAskpassUser(name); (err == nil) != ok {
			t.Errorf("%q: %v", name, err)
		}
	}
}

// TestScrubChunkBoundaryAndOverlapping verifies that streaming scrubbing never
// leaks secret tails across chunk splits, overlapping patterns, or base64
// padding splits.
func TestScrubChunkBoundaryAndOverlapping(t *testing.T) {
	t.Parallel()
	run := func(secrets []string, chunks []string) string {
		var raw [][]byte
		for _, s := range secrets {
			raw = append(raw, []byte(s))
		}
		var out bytes.Buffer
		w := newScrubWriter(&out, raw)
		for _, c := range chunks {
			if _, err := w.Write([]byte(c)); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		w.wipe()
		return out.String()
	}

	// Prefix secret split across chunks must not leak the longer secret's tail.
	if got := run([]string{"prod", "prod_api_key_9f8e7d"}, []string{"x prod", "_api_key_9f8e7d y"}); got != "x [REDACTED] y" {
		t.Fatalf("prefix split: got %q", got)
	}
	// Same-chunk overlapping patterns must both be masked.
	if got := run([]string{"abcd", "cdefghijkl"}, []string{"00abcdefghijkl99"}); got != "00[REDACTED]99" {
		t.Fatalf("same-chunk overlap: got %q", got)
	}
	// Cross-chunk overlapping patterns must mask both without leaking or duplicating.
	if got := run([]string{"abcdef", "defghi"}, []string{"xxabcdef", "ghi!!"}); got != "xx[REDACTED]!!" {
		t.Fatalf("cross-chunk overlap match: got %q", got)
	}
	// Cross-chunk overlap where the second pattern does NOT complete must still
	// not leak the already-redacted tail of the first pattern.
	if got := run([]string{"abcdef", "defghi"}, []string{"xxabcdef", "zzz"}); got != "xx[REDACTED]zzz" {
		t.Fatalf("cross-chunk overlap non-match: got %q", got)
	}
	// Base64 padded vs raw split must not leak "==".
	if got := run([]string{"aaaa"}, []string{"YWFhYQ", "=="}); got != "[REDACTED]" {
		t.Fatalf("base64 padding split: got %q", got)
	}
}

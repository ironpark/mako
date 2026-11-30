package daemon

import (
	"strings"
	"testing"
)

// An askpass's prompt for a user name is told from one for a password:
// git's "Username for ..." and prompts that name a user name before, or
// without, a password are for a user name; a password's, even of a user
// named in it, a passphrase's or one of no kind the askpass knows are for
// the secret; ssh's yes/no questions are neither.
func TestAskpassPromptKind(t *testing.T) {
	for prompt, want := range map[string]int{
		"Username for 'https://github.com': ":         askpassForUser,
		"Username for 'https://secret.example.com': ": askpassForUser,
		"username: ":                     askpassForUser,
		"Enter your User Name:":          askpassForUser,
		"user_name?":                     askpassForUser,
		"User: ":                         askpassForUser,
		"login:":                         askpassForUser,
		"Username (not your password): ": askpassForUser,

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

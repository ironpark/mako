//go:build darwin

package usage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/sys/keychain"
)

// fakeSecurity stands in for /usr/bin/security: it logs its arguments and
// behaves as script says.
func fakeSecurity(t *testing.T, script string) (logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "args")
	tool := filepath.Join(dir, "security")
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> '" + logPath + "'\n" + script + "\n"
	if err := os.WriteFile(tool, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	prev := securityTool
	securityTool = tool
	t.Cleanup(func() { securityTool = prev })
	return logPath
}

func TestReadClaudeKeychainPlatform(t *testing.T) {
	t.Setenv(keychain.EnvVar, "")
	const service, account = "Claude Code-credentials", "someone"

	t.Run("reads exactly the service and account", func(t *testing.T) {
		log := fakeSecurity(t, `echo '{"claudeAiOauth":{}}'`)
		got, err := readClaudeKeychainPlatform(t.Context(), service, account)
		if err != nil || got != `{"claudeAiOauth":{}}` {
			t.Fatalf("read = %q, %v", got, err)
		}
		args, _ := os.ReadFile(log)
		want := "find-generic-password\n-a\nsomeone\n-s\nClaude Code-credentials\n-w\n"
		if string(args) != want {
			t.Fatalf("security ran with\n%s\nwant\n%s", args, want)
		}
	})

	t.Run("no item is no credentials, and no other item is tried", func(t *testing.T) {
		log := fakeSecurity(t, "exit 44")
		got, err := readClaudeKeychainPlatform(t.Context(), service, account)
		if err != nil || got != "" {
			t.Fatalf("read = %q, %v; want nothing", got, err)
		}
		if args, _ := os.ReadFile(log); strings.Count(string(args), "find-generic-password") != 1 {
			t.Fatalf("security ran more than once, falling back to another item:\n%s", args)
		}
	})

	t.Run("a stalled keychain is given up on", func(t *testing.T) {
		fakeSecurity(t, "exec sleep 30")
		prev := claudeKeychainTimeout
		claudeKeychainTimeout = 200 * time.Millisecond
		t.Cleanup(func() { claudeKeychainTimeout = prev })
		start := time.Now()
		if _, err := readClaudeKeychainPlatform(t.Context(), service, account); err == nil {
			t.Fatal("a killed read reported no error")
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("read took %v", d)
		}
	})

	t.Run("MAKO_KEYCHAIN=file keeps off the system keychain", func(t *testing.T) {
		t.Setenv(keychain.EnvVar, "file")
		log := fakeSecurity(t, `echo secret`)
		if got, err := readClaudeKeychainPlatform(t.Context(), service, account); got != "" || err != nil {
			t.Fatalf("read = %q, %v; want nothing", got, err)
		}
		if _, err := os.Stat(log); !os.IsNotExist(err) {
			t.Fatal("security ran under MAKO_KEYCHAIN=file")
		}
	})
}

//go:build darwin

package browserprofile

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"
	"sync"
)

const darwinPBKDF2Iterations = 1003

var (
	darwinKeyMu    sync.Mutex
	darwinKeyCache = map[string][]byte{}
)

func newPlatformChromiumDecryptor(spec BrowserSpec) (chromiumDecryptor, error) {
	if spec.KeychainService == "" {
		return nil, fmt.Errorf("%w: no macOS Keychain service configured for %s", ErrDecryptionUnsupported, spec.Name)
	}
	key, err := darwinChromiumKey(spec.KeychainService)
	if err != nil {
		return nil, err
	}
	return func(prefix, hostKey string, ciphertext []byte, dbVersion int) (string, error) {
		if prefix != "v10" {
			return "", fmt.Errorf("unsupported chromium cookie version %q", prefix)
		}
		return decryptChromiumAES128CBC(key, hostKey, ciphertext, dbVersion)
	}, nil
}

func darwinChromiumKey(service string) ([]byte, error) {
	darwinKeyMu.Lock()
	if cached, ok := darwinKeyCache[service]; ok {
		darwinKeyMu.Unlock()
		return cached, nil
	}
	darwinKeyMu.Unlock()

	cmd := exec.Command("security", "find-generic-password", "-w", "-s", service)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("macOS Keychain access denied or unavailable for %s: %s", service, msg)
		}
		return nil, fmt.Errorf("macOS Keychain access denied or unavailable for %s: %w", service, err)
	}
	pass := strings.TrimRight(stdout.String(), "\r\n")
	if pass == "" {
		return nil, fmt.Errorf("macOS Keychain returned an empty secret for %s", service)
	}
	key, err := deriveChromiumAESKey(pass, darwinPBKDF2Iterations)
	if err != nil {
		return nil, err
	}

	darwinKeyMu.Lock()
	darwinKeyCache[service] = key
	darwinKeyMu.Unlock()
	return key, nil
}

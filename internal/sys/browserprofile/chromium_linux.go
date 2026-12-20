//go:build linux

package browserprofile

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"
	"sync"
)

const (
	linuxPBKDF2Iterations = 1
	linuxV10Password      = "peanuts"
)

var (
	linuxKeyMu    sync.Mutex
	linuxKeyCache = map[string][]byte{}
)

func newPlatformChromiumDecryptor(spec BrowserSpec) (chromiumDecryptor, error) {
	v10Key, err := deriveChromiumAESKey(linuxV10Password, linuxPBKDF2Iterations)
	if err != nil {
		return nil, err
	}
	var (
		v11Once sync.Once
		v11Key  []byte
		v11Err  error
	)
	return func(prefix, hostKey string, ciphertext []byte, dbVersion int) (string, error) {
		switch prefix {
		case "v10":
			return decryptChromiumAES128CBC(v10Key, hostKey, ciphertext, dbVersion)
		case "v11":
			v11Once.Do(func() {
				v11Key, v11Err = linuxV11ChromiumKey(spec.LinuxAppName)
			})
			if v11Err != nil {
				return "", v11Err
			}
			return decryptChromiumAES128CBC(v11Key, hostKey, ciphertext, dbVersion)
		default:
			return "", fmt.Errorf("unsupported chromium cookie version %q", prefix)
		}
	}, nil
}

func linuxV11ChromiumKey(appName string) ([]byte, error) {
	if appName == "" {
		return deriveChromiumAESKey(linuxV10Password, linuxPBKDF2Iterations)
	}
	linuxKeyMu.Lock()
	if cached, ok := linuxKeyCache[appName]; ok {
		linuxKeyMu.Unlock()
		return cached, nil
	}
	linuxKeyMu.Unlock()

	var pass string
	if path, err := exec.LookPath("secret-tool"); err == nil {
		cmd := exec.Command(path, "lookup", "application", appName)
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		if cmd.Run() == nil {
			pass = strings.TrimRight(stdout.String(), "\r\n")
		}
	}
	if pass == "" {
		pass = linuxV10Password
	}
	key, err := deriveChromiumAESKey(pass, linuxPBKDF2Iterations)
	if err != nil {
		return nil, err
	}

	linuxKeyMu.Lock()
	linuxKeyCache[appName] = key
	linuxKeyMu.Unlock()
	return key, nil
}

//go:build windows

package procscope

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/windows"
)

// FormatWindowsCommandLine formats argv as a Windows command line string.
// Batch scripts (.cmd, .bat) are wrapped in ComSpec with /d /s /c because they
// cannot be executed directly via CreateProcess and cmd takes the remainder of
// the line after /c whole.
func FormatWindowsCommandLine(argv []string, comspec string) string {
	if len(argv) == 0 {
		return ""
	}
	line := windows.ComposeCommandLine(argv)
	switch strings.ToLower(filepath.Ext(argv[0])) {
	case ".cmd", ".bat":
		return windows.EscapeArg(cmp.Or(comspec, "cmd.exe")) + ` /d /s /c "` + line + `"`
	}
	return line
}

// BuildWindowsEnvBlock formats env as a sorted, double-NUL-terminated UTF-16
// environment block suitable for CreateProcess with CREATE_UNICODE_ENVIRONMENT.
func BuildWindowsEnvBlock(env []string) (*uint16, error) {
	env = slices.Clone(env)
	slices.SortStableFunc(env, func(a, b string) int {
		return strings.Compare(strings.ToUpper(envName(a)), strings.ToUpper(envName(b)))
	})
	var block []uint16
	for _, kv := range env {
		if strings.ContainsRune(kv, 0) {
			return nil, windows.ERROR_BAD_ENVIRONMENT
		}
		block = append(block, windows.StringToUTF16(kv)...)
	}
	if len(block) == 0 {
		block = append(block, 0)
	}
	block = append(block, 0)
	return &block[0], nil
}

// envName returns a variable's name, preserving "=C:" for cmd drive variables.
func envName(kv string) string {
	if i := strings.IndexByte(kv[min(1, len(kv)):], '='); i >= 0 {
		return kv[:i+1]
	}
	return kv
}

package fsutil

import (
	"os"
	"path/filepath"
	"strings"
)

// ExpandHome is p with a leading ~ in the home directory.
func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			rest := p[2:]
			if strings.HasPrefix(p, `~\`) {
				rest = filepath.FromSlash(strings.ReplaceAll(rest, `\`, "/"))
			}
			return filepath.Join(home, rest)
		}
	}
	return p
}

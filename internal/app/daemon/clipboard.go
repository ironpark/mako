package daemon

import (
	"os"
	"path/filepath"
	"runtime"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

// clipArg, as a program's first argument, runs it as one of the clipboard tools.
const clipArg = protocol.ArgClip

// clipTools are the clipboard tools stood in for. Windows's clip.exe is
// not: a PATH of its own does not come before System32 there.
var clipTools = []string{"pbcopy", "xclip", "xsel", "wl-copy"}

// writeClipTools writes, in dir's "clip" folder, a script for each of
// clipTools that runs program as it with the hook socket; it returns the
// folder, "" where there are none.
func writeClipTools(dir, program, socket string) (string, error) {
	if runtime.GOOS == "windows" {
		return "", nil
	}
	folder := filepath.Join(dir, "clip")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return "", err
	}
	script := "#!/bin/sh\nexec " + agentspec.JoinArgs([]string{program, clipArg, socket}) + " \"$0\" \"$@\"\n"
	for _, tool := range clipTools {
		if err := fsutil.WriteMode(filepath.Join(folder, tool), []byte(script), 0o700); err != nil {
			return "", err
		}
	}
	openScript := "#!/bin/sh\nexec " + agentspec.JoinArgs([]string{program, protocol.ArgAgentOpen, socket}) + " \"$@\"\n"
	if err := fsutil.WriteMode(filepath.Join(folder, "mako-open"), []byte(openScript), 0o700); err != nil {
		return "", err
	}
	return folder, nil
}

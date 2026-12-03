//go:build windows

package safeexec

import (
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

// Property under attack: HideConsole sets CREATE_NO_WINDOW on console-eligible
// commands while preserving existing SysProcAttr fields, never setting
// HideWindow (which would hide GUI-subsystem apps like editors), and never
// combining CREATE_NO_WINDOW with mutually exclusive DETACHED_PROCESS or
// CREATE_NEW_CONSOLE flags.
// Scope and seam: safeexec.HideConsole public API on Windows.
// Independent oracle: Win32 CreateProcess creation-flag rules (MSDN).
// Distinct fault: missing CREATE_NO_WINDOW causing blank console popups, or
// invalid DETACHED_PROCESS|CREATE_NO_WINDOW combination failing CreateProcess.
func TestHideConsoleWindowsFlags(t *testing.T) {
	HideConsole(nil) // must not panic

	cmd := exec.Command("ssh", "-V")
	HideConsole(cmd)
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr is nil after HideConsole")
	}
	if cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
		t.Fatalf("CreationFlags = 0x%x, want CREATE_NO_WINDOW set", cmd.SysProcAttr.CreationFlags)
	}
	if cmd.SysProcAttr.HideWindow {
		t.Fatal("HideWindow = true; must remain false so GUI-subsystem apps are not hidden")
	}

	// Preserve pre-existing SysProcAttr fields such as CmdLine and process-group flags.
	withCmdLine := exec.Command("cmd.exe")
	withCmdLine.SysProcAttr = &syscall.SysProcAttr{
		CmdLine:       `cmd.exe /d /s /c "echo hi"`,
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
	}
	HideConsole(withCmdLine)
	if withCmdLine.SysProcAttr.CmdLine != `cmd.exe /d /s /c "echo hi"` {
		t.Fatalf("CmdLine clobbered: %q", withCmdLine.SysProcAttr.CmdLine)
	}
	want := uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW)
	if withCmdLine.SysProcAttr.CreationFlags != want {
		t.Fatalf("CreationFlags = 0x%x, want 0x%x", withCmdLine.SysProcAttr.CreationFlags, want)
	}

	// Mutually exclusive flags must not be combined with CREATE_NO_WINDOW.
	for _, tc := range []struct {
		name  string
		flags uint32
	}{
		{"DETACHED_PROCESS", windows.DETACHED_PROCESS},
		{"CREATE_NEW_CONSOLE", windows.CREATE_NEW_CONSOLE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := exec.Command("ssh", "-V")
			c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: tc.flags}
			HideConsole(c)
			if c.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW != 0 {
				t.Fatalf("CreationFlags = 0x%x combined CREATE_NO_WINDOW with %s", c.SysProcAttr.CreationFlags, tc.name)
			}
			if c.SysProcAttr.CreationFlags != tc.flags {
				t.Fatalf("CreationFlags = 0x%x, want unchanged 0x%x", c.SysProcAttr.CreationFlags, tc.flags)
			}
		})
	}
}

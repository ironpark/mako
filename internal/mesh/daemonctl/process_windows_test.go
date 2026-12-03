//go:build windows

package daemonctl

import (
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

// Property under attack: detached makod on Windows must run with an invisible
// console (CREATE_NEW_PROCESS_GROUP|CREATE_NO_WINDOW) rather than
// DETACHED_PROCESS, so neither makod nor its child/grandchild console tools
// allocate visible blank console windows.
// Scope and seam: daemonctl detachProcess on Windows.
// Independent oracle: Win32 CreateProcess console inheritance semantics.
// Distinct fault: DETACHED_PROCESS leaves makod without a console, causing
// every child CUI process to open a blank console window.
func TestDetachProcessUsesNoWindowConsole(t *testing.T) {
	cmd := exec.Command("makod.exe")
	detachProcess(cmd)
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr is nil")
	}
	flags := cmd.SysProcAttr.CreationFlags
	if flags&windows.CREATE_NEW_PROCESS_GROUP == 0 {
		t.Fatalf("CreationFlags = 0x%x, missing CREATE_NEW_PROCESS_GROUP", flags)
	}
	if flags&windows.CREATE_NO_WINDOW == 0 {
		t.Fatalf("CreationFlags = 0x%x, missing CREATE_NO_WINDOW", flags)
	}
	if flags&windows.DETACHED_PROCESS != 0 {
		t.Fatalf("CreationFlags = 0x%x, must not set DETACHED_PROCESS (mutually exclusive with CREATE_NO_WINDOW and drops child console inheritance)", flags)
	}
}

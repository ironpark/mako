//go:build windows

package bridgehost

import (
	"testing"

	"golang.org/x/sys/windows"
)

func processAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var code uint32
	return windows.GetExitCodeProcess(h, &code) == nil && code == uint32(windows.STATUS_PENDING)
}

// TestTreeCloseEndsOrphans checks that what a command leaves running after it
// exits still ends with its job, and that a grandchild spawned at once did
// not escape before the job was in place.
func TestTreeCloseEndsOrphans(t *testing.T) {
	tree, cmd, grandchild := startHelperTree(t, true)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("parent: %v", err)
	}
	if !processAlive(grandchild) {
		t.Fatal("grandchild ended with its parent; the test proves nothing")
	}
	tree.Close()
	waitGone(t, grandchild)
}

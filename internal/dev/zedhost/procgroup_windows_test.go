//go:build windows

package zedhost

func testProcessStatus(pid int) (alive bool, esrch bool) { return false, true }
func killTestPID(pid int)                                {}

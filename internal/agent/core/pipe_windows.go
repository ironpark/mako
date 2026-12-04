//go:build windows

package core

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"golang.org/x/sys/windows"
)

func openInheritedPipe(envKey string, _ uintptr, name string) (*os.File, error) {
	raw := os.Getenv(envKey)
	if raw == "" {
		return nil, fmt.Errorf("core: missing %s handle env", envKey)
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("core: invalid %s=%q: %w", envKey, raw, err)
	}
	return os.NewFile(uintptr(v), name), nil
}

func createInheritablePipe(readInheritable, writeInheritable bool) (*os.File, *os.File, error) {
	var rh, wh windows.Handle
	if err := windows.CreatePipe(&rh, &wh, nil, 0); err != nil {
		return nil, nil, err
	}
	if readInheritable {
		if err := windows.SetHandleInformation(rh, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			_ = windows.CloseHandle(rh)
			_ = windows.CloseHandle(wh)
			return nil, nil, err
		}
	}
	if writeInheritable {
		if err := windows.SetHandleInformation(wh, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			_ = windows.CloseHandle(rh)
			_ = windows.CloseHandle(wh)
			return nil, nil, err
		}
	}
	return os.NewFile(uintptr(rh), "core-pipe-r"), os.NewFile(uintptr(wh), "core-pipe-w"), nil
}

func startDetachedCore(binPath string, args []string, cfgR, readyW *os.File) (*exec.Cmd, error) {
	handles := []syscall.Handle{syscall.Handle(cfgR.Fd()), syscall.Handle(readyW.Fd())}
	env := withCorePipeEnv(
		os.Environ(),
		strconv.FormatUint(uint64(cfgR.Fd()), 10),
		strconv.FormatUint(uint64(readyW.Fd()), 10),
	)

	baseFlags := uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW)
	cmd := exec.Command(binPath, args...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:                 true,
		CreationFlags:              baseFlags | windows.CREATE_BREAKAWAY_FROM_JOB,
		AdditionalInheritedHandles: handles,
	}
	if err := cmd.Start(); err == nil {
		return cmd, nil
	}

	// Retry without CREATE_BREAKAWAY_FROM_JOB if the parent job disallows breakaway.
	cmdFallback := exec.Command(binPath, args...)
	cmdFallback.Env = env
	cmdFallback.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:                 true,
		CreationFlags:              baseFlags,
		AdditionalInheritedHandles: handles,
	}
	if err := cmdFallback.Start(); err != nil {
		return nil, err
	}
	return cmdFallback, nil
}

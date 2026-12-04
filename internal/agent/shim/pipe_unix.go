//go:build unix

package shim

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

func openInheritedPipe(envKey string, defaultFD uintptr, name string) (*os.File, error) {
	fd := defaultFD
	if raw := os.Getenv(envKey); raw != "" {
		v, err := strconv.ParseUint(raw, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("shim: invalid %s=%q: %w", envKey, raw, err)
		}
		fd = uintptr(v)
	}
	unix.CloseOnExec(int(fd))
	return os.NewFile(fd, name), nil
}

func createInheritablePipe(_, _ bool) (*os.File, *os.File, error) {
	return os.Pipe()
}

func startDetachedShim(binPath string, args []string, cfgR, readyW *os.File) (*exec.Cmd, error) {
	cmd := exec.Command(binPath, args...)
	cmd.ExtraFiles = []*os.File{cfgR, readyW}
	cmd.Env = withShimPipeEnv(os.Environ(), "3", "4")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}

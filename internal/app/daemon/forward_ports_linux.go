//go:build linux

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func discoverPIDListeningPorts(ctx context.Context, pids []int) []rawListeningPort {
	if len(pids) == 0 {
		return nil
	}
	inodeToPID := make(map[string]int)
	procNames := make(map[int]string, len(pids))
	for _, pid := range pids {
		if ctx.Err() != nil {
			return nil
		}
		if pid <= 0 {
			continue
		}
		pidDir := "/proc/" + strconv.Itoa(pid)
		if comm, err := os.ReadFile(filepath.Join(pidDir, "comm")); err == nil {
			procNames[pid] = strings.TrimSpace(string(comm))
		}
		entries, err := os.ReadDir(filepath.Join(pidDir, "fd"))
		if err != nil {
			continue
		}
		for _, e := range entries {
			target, err := os.Readlink(filepath.Join(pidDir, "fd", e.Name()))
			if err != nil {
				continue
			}
			if inode, ok := strings.CutPrefix(target, "socket:["); ok {
				if inode, ok = strings.CutSuffix(inode, "]"); ok && inode != "" {
					if _, exists := inodeToPID[inode]; !exists {
						inodeToPID[inode] = pid
					}
				}
			}
		}
	}
	if len(inodeToPID) == 0 {
		return nil
	}

	netFiles := []string{"/proc/net/tcp", "/proc/net/tcp6"}
	if pids[0] > 0 {
		p0 := "/proc/" + strconv.Itoa(pids[0]) + "/net"
		netFiles = []string{filepath.Join(p0, "tcp"), filepath.Join(p0, "tcp6"), "/proc/net/tcp", "/proc/net/tcp6"}
	}
	var out []rawListeningPort
	seen := make(map[int]bool)
	for _, path := range netFiles {
		if ctx.Err() != nil {
			break
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, item := range parseProcNetTCP(string(data), inodeToPID) {
			if seen[item.port] {
				continue
			}
			seen[item.port] = true
			if item.process == "" {
				item.process = procNames[item.pid]
			}
			out = append(out, item)
		}
	}
	return out
}

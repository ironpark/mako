package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"time"

	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func (d *Daemon) coreRunDirs() []string {
	if d.dir == "" {
		return nil
	}
	run, err := makoenv.RunDir(d.dir)
	if err != nil {
		return nil
	}
	dirs := []string{run}
	if cand := makoenv.LegacyRunDir(d.dir); cand != "" && cand != run && makoenv.IsSecureExistingDir(cand) {
		dirs = append(dirs, cand)
	}
	return dirs
}

func (d *Daemon) scanCoreMetas() []struct {
	runDir string
	meta   corewire.Metadata
} {
	var out []struct {
		runDir string
		meta   corewire.Metadata
	}
	seen := map[string]bool{}
	for _, runDir := range d.coreRunDirs() {
		coresDir := filepath.Join(runDir, "cores")
		entries, err := os.ReadDir(coresDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() || filepath.Ext(entry.Name()) != ".json" {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(coresDir, entry.Name()))
			if err != nil {
				continue
			}
			var meta corewire.Metadata
			if json.Unmarshal(raw, &meta) != nil {
				continue
			}
			key, err := corewire.FileKey(meta.SessionID, meta.RunID)
			if err != nil || key+".json" != entry.Name() {
				continue
			}
			mk := meta.SessionID + "\x00" + meta.RunID
			if seen[mk] {
				continue
			}
			seen[mk] = true
			out = append(out, struct {
				runDir string
				meta   corewire.Metadata
			}{runDir: runDir, meta: meta})
		}
	}
	return out
}

func coreProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	err = proc.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (d *Daemon) handleListCoreProcesses(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeCoreProcesses, func(_ *protocol.ListCoreProcesses) (*protocol.CoreProcesses, error) {
		sessionsByID := map[string]*protocol.SessionInfo{}
		for _, info := range d.sessions.list() {
			sessionsByID[info.GetId()] = info
		}

		items := make([]*protocol.CoreProcessInfo, 0)
		for _, rec := range d.scanCoreMetas() {
			m := rec.meta
			if m.Exited || !coreProcessAlive(m.CorePID) {
				continue
			}
			info := sessionsByID[m.SessionID]
			var startedAt int64
			if m.CoreStartedNS > 0 {
				startedAt = m.CoreStartedNS / int64(time.Second)
			}
			items = append(items, &protocol.CoreProcessInfo{
				Pid:         int32(m.CorePID),
				AgentPid:    int32(m.AgentPID),
				Version:     m.CoreVersion,
				Build:       m.CoreBuild,
				Role:        m.Role,
				Mode:        string(m.Mode),
				SessionId:   m.SessionID,
				SessionName: info.GetName(),
				Agent:       info.GetAgent(),
				Project:     info.GetProject(),
				RunId:       m.RunID,
				Exited:      m.Exited,
				StartedAt:   startedAt,
			})
		}

		slices.SortFunc(items, func(a, b *protocol.CoreProcessInfo) int {
			if a.GetStartedAt() != b.GetStartedAt() {
				return cmp.Compare(b.GetStartedAt(), a.GetStartedAt())
			}
			return cmp.Compare(a.GetPid(), b.GetPid())
		})
		return &protocol.CoreProcesses{Processes: items}, nil
	})
}

func (d *Daemon) handleKillCoreProcess(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeKillCoreProcessResult, func(r *protocol.KillCoreProcess) (*protocol.KillCoreProcessResult, error) {
		var matchedRunDir string
		var matched *corewire.Metadata
		for _, rec := range d.scanCoreMetas() {
			if r.GetSessionId() != "" && rec.meta.SessionID != r.GetSessionId() {
				continue
			}
			if r.GetRunId() != "" && rec.meta.RunID != r.GetRunId() {
				continue
			}
			if r.GetPid() > 0 && rec.meta.CorePID != int(r.GetPid()) {
				continue
			}
			m := rec.meta
			matchedRunDir = rec.runDir
			matched = &m
			break
		}
		if matched == nil {
			return &protocol.KillCoreProcessResult{Killed: false}, nil
		}

		closed, err := corewire.CloseOneCore(ctx, matchedRunDir, *matched, 2*time.Second)
		if closed {
			return &protocol.KillCoreProcessResult{Killed: true}, nil
		}
		if matched.CorePID > 0 && coreProcessAlive(matched.CorePID) {
			if proc, ferr := os.FindProcess(matched.CorePID); ferr == nil {
				if kerr := proc.Kill(); kerr == nil {
					return &protocol.KillCoreProcessResult{Killed: true}, nil
				} else if err == nil {
					err = kerr
				}
			}
		}
		if err != nil {
			return nil, err
		}
		return &protocol.KillCoreProcessResult{Killed: false}, nil
	})
}

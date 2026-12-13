package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent/procscope"
	"github.com/ironpark/mako/internal/sys/procstat"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// commandLimit is how much of a process's command line a listing carries.
const commandLimit = 512

// killGrace is how long a process sent SIGTERM has before SIGKILL.
const killGrace = 3 * time.Second

// handleListSessionProcesses answers what sessions of this node run: each
// one's agent and every process it started, with what each spends.
func (d *Daemon) handleListSessionProcesses(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeSessionProcesses, func(req *protocol.ListSessionProcesses) (*protocol.SessionProcesses, error) {
		return d.sessionProcesses(isFromPeer(ctx), req.GetSessionIds(), time.Now()), nil
	})
}

// sessionProcesses lists what sessions ids run, every session's a front-end
// sees for none; a peer's front-end, only those the peer sees. A session
// over SSH runs its agent on another machine, which this one cannot read.
func (d *Daemon) sessionProcesses(fromPeer bool, ids []string, now time.Time) *protocol.SessionProcesses {
	if len(ids) == 0 {
		for _, info := range d.sessions.list() {
			ids = append(ids, info.GetId())
		}
	}
	type entry struct {
		id     string
		leader int
	}
	var entries []entry
	var scopes []procscope.Scope
	for _, id := range ids {
		s, ok := d.sessions.get(id)
		if !ok || d.isLocalSSHSession(id) || fromPeer && !d.peerVisibleLocalSession(id) {
			continue
		}
		scope, leader := s.ProcessScope()
		entries = append(entries, entry{id, leader})
		scopes = append(scopes, procscope.Scope{Env: scope, Leader: leader})
	}
	members := procscope.Members(scopes)
	out := &protocol.SessionProcesses{Supported: procstat.Supported}
	for i, e := range entries {
		pids := members[i]
		if e.leader > 0 {
			pids = append([]int{e.leader}, pids...)
		}
		list := &protocol.SessionProcessList{SessionId: e.id}
		for _, pid := range pids {
			p, ok := procstat.Read(pid)
			if !ok {
				continue
			}
			list.Processes = append(list.Processes, &protocol.SessionProcess{
				Pid:       int32(p.PID),
				Ppid:      int32(p.PPID),
				Name:      p.Base(),
				Command:   p.Command(commandLimit),
				Cpu:       d.cpuMeter.percent(p, now),
				Rss:       p.RSS,
				StartedAt: p.Started.Unix(),
				Leader:    pid == e.leader,
			})
		}
		out.Sessions = append(out.Sessions, list)
	}
	d.cpuMeter.forget(now)
	return out
}

// cpuMeter remembers the processor time each process listed had used, to
// say how much of a core it has used since.
type cpuMeter struct {
	mu   sync.Mutex
	last map[int]cpuSample
}

type cpuSample struct {
	cpu     time.Duration
	started time.Time // of the process, which tells a pid reused from it
	at      time.Time
}

// cpuMemory is how long a sample stands for a listing to measure from.
const cpuMemory = time.Minute

// percent is the processor time p used, in percent of one core: since it
// was last listed, else since it started.
func (m *cpuMeter) percent(p procstat.Process, now time.Time) float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last == nil {
		m.last = map[int]cpuSample{}
	}
	from, ok := m.last[p.PID]
	if !ok || !from.started.Equal(p.Started) || !now.After(from.at) {
		from = cpuSample{started: p.Started, at: p.Started}
	}
	m.last[p.PID] = cpuSample{cpu: p.CPU, started: p.Started, at: now}
	wall := now.Sub(from.at)
	if wall <= 0 || p.CPU < from.cpu {
		return 0
	}
	return float64(p.CPU-from.cpu) / float64(wall) * 100
}

// forget drops the samples of processes no listing has seen a while.
func (m *cpuMeter) forget(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for pid, s := range m.last {
		if now.Sub(s.at) > cpuMemory {
			delete(m.last, pid)
		}
	}
}

// handleKillSessionProcess ends a process a session of this node runs, and
// those under it.
func (d *Daemon) handleKillSessionProcess(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeKillSessionProcessResult, func(req *protocol.KillSessionProcess) (*protocol.KillSessionProcessResult, error) {
		pids, err := d.killSessionProcess(isFromPeer(ctx), req.GetSessionId(), int(req.GetPid()))
		if err != nil {
			return nil, err
		}
		out := &protocol.KillSessionProcessResult{}
		for _, pid := range pids {
			out.Pids = append(out.Pids, int32(pid))
		}
		return out, nil
	})
}

// killSessionProcess sends SIGTERM to pid and the processes under it, those
// of session id's, and SIGKILL to those left killGrace on. The session's
// processes are looked for again first: a pid that is not one of them is
// refused, as is the agent's, which closing the session ends.
func (d *Daemon) killSessionProcess(fromPeer bool, id string, pid int) ([]int, error) {
	if !procstat.Supported {
		return nil, errors.New("this node cannot end a session's processes")
	}
	s, ok := d.sessions.get(id)
	if !ok || d.isLocalSSHSession(id) || fromPeer && !d.peerVisibleLocalSession(id) {
		return nil, fmt.Errorf("no session %q runs on this node", id)
	}
	scope, leader := s.ProcessScope()
	if pid <= 1 || pid == leader {
		return nil, errors.New("that is the session's agent: close the session to end it")
	}
	members := procscope.Swept(scope, leader)
	if !slices.Contains(members, pid) {
		return nil, fmt.Errorf("process %d is not one this session runs", pid)
	}
	tree := subtree(pid, members)
	signalTree(tree, false)
	go func() {
		time.Sleep(killGrace)
		// Only what is still the session's, and still the process signalled.
		left := procscope.Swept(scope, leader)
		var still []process
		for _, p := range tree {
			if now, ok := procstat.Read(p.pid); ok && now.Started.Equal(p.started) && slices.Contains(left, p.pid) {
				still = append(still, p)
			}
		}
		signalTree(still, true)
	}()
	pids := make([]int, len(tree))
	for i, p := range tree {
		pids[i] = p.pid
	}
	return pids, nil
}

// process is a pid, and when the process it names started, which tells it
// from a later one given the same pid.
type process struct {
	pid     int
	started time.Time
}

// subtree is root and the processes under it among members: those whose
// parent is root, or one of those, and so on.
func subtree(root int, members []int) []process {
	parent := map[int]int{}
	started := map[int]time.Time{}
	for _, pid := range members {
		if p, ok := procstat.Read(pid); ok {
			parent[pid], started[pid] = p.PPID, p.Started
		}
	}
	tree := []process{{root, started[root]}}
	in := map[int]bool{root: true}
	for grew := true; grew; {
		grew = false
		for _, pid := range members {
			if !in[pid] && in[parent[pid]] {
				in[pid], grew = true, true
				tree = append(tree, process{pid, started[pid]})
			}
		}
	}
	return tree
}

package daemon

import (
	"maps"
	"sync"

	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
)

// sessionRequestEnvs holds each session's ephemeral OpenSession.Env in memory
// for the lifetime of the current daemon process. Values are NEVER persisted
// to sessions.v2.json or any other file in the daemon state directory. A
// session closed as reopenable leaves its env in closedSessions, until it is
// reopened or maxClosedSessions others have closed since.
type sessionRequestEnvs struct {
	mu   sync.RWMutex
	envs map[string]map[string]string
}

func (d *Daemon) setSessionRequestEnv(id string, env map[string]string) {
	if id == "" {
		return
	}
	d.reqEnv.mu.Lock()
	defer d.reqEnv.mu.Unlock()
	if len(env) == 0 {
		delete(d.reqEnv.envs, id)
		return
	}
	if d.reqEnv.envs == nil {
		d.reqEnv.envs = make(map[string]map[string]string)
	}
	d.reqEnv.envs[id] = maps.Clone(env)
}

func (d *Daemon) sessionRequestEnv(id string) map[string]string {
	if id == "" {
		return nil
	}
	d.reqEnv.mu.RLock()
	defer d.reqEnv.mu.RUnlock()
	env := d.reqEnv.envs[id]
	if len(env) == 0 {
		return nil
	}
	return maps.Clone(env)
}

func (d *Daemon) requestEnvFor(id string, req *protocol.OpenSession) map[string]string {
	if env := req.GetEnv(); len(env) > 0 {
		return maps.Clone(env)
	}
	return d.sessionRequestEnv(id)
}

func (d *Daemon) withSessionRequestEnv(id string, req *protocol.OpenSession) *protocol.OpenSession {
	if req == nil {
		return nil
	}
	cp := proto.CloneOf(req)
	if len(cp.GetEnv()) == 0 {
		if env := d.sessionRequestEnv(id); len(env) > 0 {
			cp.Env = env
		}
	}
	return cp
}

func (d *Daemon) copySessionRequestEnv(fromID, toID string) {
	if fromID == "" || toID == "" || fromID == toID {
		return
	}
	d.reqEnv.mu.Lock()
	defer d.reqEnv.mu.Unlock()
	env := d.reqEnv.envs[fromID]
	if len(env) == 0 {
		delete(d.reqEnv.envs, toID)
		return
	}
	if d.reqEnv.envs == nil {
		d.reqEnv.envs = make(map[string]map[string]string)
	}
	d.reqEnv.envs[toID] = maps.Clone(env)
}

func (d *Daemon) deleteSessionRequestEnv(id string) {
	if id == "" {
		return
	}
	d.reqEnv.mu.Lock()
	delete(d.reqEnv.envs, id)
	d.reqEnv.mu.Unlock()
}

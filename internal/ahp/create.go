package ahp

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"time"

	"github.com/gosuda/go-ahp/host"

	"github.com/ironpark/mako/internal/protocol"
)

// openWithin bounds the start of a session an AHP client asked for.
const openWithin = 60 * time.Second

// createdTurnWait is clientTurnWait for a session an AHP client started:
// its first message waits in the session's queue until the agent is at its
// prompt, which takes longer than a turn of a running agent.
const createdTurnWait = 90 * time.Second

// create starts a Mako session for an AHP client's createSession, of the
// agent the client names and in its first working directory, on the node
// the bridge is scoped to, and mirrors it as the AHP session the client
// named. The host has made that session, and makes it ready when create
// returns nil.
func (b *Bridge) create(ctx context.Context, s host.SessionInfo) error {
	if s.Provider == "" || s.Provider == "shell" {
		return fmt.Errorf("ahp: no agent %q to start", s.Provider)
	}
	dir := ""
	if len(s.WorkingDirectories) > 0 {
		p, err := filePath(s.WorkingDirectories[0])
		if err != nil {
			return err
		}
		dir = p
	}
	st, ok := b.host.SessionState(s.Session)
	if !ok || st.DefaultChat == nil {
		return fmt.Errorf("ahp: no session %s", s.Session)
	}
	chat := *st.DefaultChat

	c, err := b.client(ctx)
	if err != nil {
		return err
	}
	octx, cancel := context.WithTimeout(ctx, openWithin)
	info, err := c.Open(octx, &protocol.OpenSession{NodeId: b.o.NodeID, Agent: s.Provider, Project: dir})
	cancel()
	if err != nil {
		return fmt.Errorf("ahp: %s not started: %w", s.Provider, err)
	}

	key := sessionKey{node: info.GetNodeId(), id: info.GetId()}
	m := newMirror(b, info, key, s.Session, chat, b.ctx)
	// The client's session has no title yet: the first update sends it.
	m.title = ""
	m.queueFirst = true
	m.pendingWait = createdTurnWait
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		m.stop()
		return host.ErrClosed
	}
	// The session list can show the new session before Open answers: one
	// mirrored meanwhile gives way to the session the client named.
	old := b.sessions[key]
	if old != nil {
		delete(b.byURI, old.uri)
		delete(b.byChat, old.chat)
	}
	b.sessions[key] = m
	b.byURI[m.uri] = m
	b.byChat[m.chat] = m
	b.wg.Add(1)
	b.mu.Unlock()
	if old != nil {
		old.stop()
		_ = b.host.RemoveSession(old.uri)
	}
	b.log.Info("ahp: session started for a client", "session", info.GetId(), "agent", s.Provider, "project", dir, "client", s.ClientID)
	go func() {
		defer b.wg.Done()
		m.run()
	}()
	return nil
}

// filePath is the local path of a file URI, as a working directory comes.
func filePath(uri string) (string, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", fmt.Errorf("ahp: working directory %q: %w", uri, err)
	}
	if u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") {
		return "", fmt.Errorf("ahp: working directory %q is not a file URI of this machine", uri)
	}
	p := u.Path
	// A Windows path comes as /C:/dir.
	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' && isASCIIAlpha(p[1]) {
		p = p[1:]
	}
	p = filepath.FromSlash(p)
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("ahp: working directory %q is not absolute", uri)
	}
	return filepath.Clean(p), nil
}

// launchable is what the node the bridge is scoped to can start, the
// shell aside: the node itself when the bridge is not scoped.
func launchable(nodes []*protocol.Node, nodeID string) []string {
	var names []string
	for _, n := range nodes {
		if nodeID != "" && n.GetId() != nodeID || nodeID == "" && n.GetSource() != "self" {
			continue
		}
		for _, a := range n.GetAgents() {
			if name := a.GetName(); name != "" && name != "shell" {
				names = append(names, name)
			}
		}
	}
	return names
}

// advertiseLaunchable lists the agents the node can start, so that a
// client can start a session of one that has none running.
func (b *Bridge) advertiseLaunchable(ctx context.Context) error {
	c, err := b.client(ctx)
	if err != nil {
		return err
	}
	lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	nodes, err := c.Nodes(lctx)
	cancel()
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range launchable(nodes, b.o.NodeID) {
		errs = append(errs, b.advertise(name))
	}
	return errors.Join(errs...)
}

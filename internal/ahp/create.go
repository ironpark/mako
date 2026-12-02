package ahp

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/gosuda/go-ahp/host"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// openWithin bounds the start of a session an AHP client asked for.
const openWithin = 60 * time.Second

// createdTurnWait is clientTurnWait for a session an AHP client started:
// its first message waits in the session's queue until the agent is at its
// prompt, which takes longer than a turn of a running agent.
const createdTurnWait = 90 * time.Second

// maxCreating is how many sessions clients can start at once.
const maxCreating = 2

// failedSessionLinger is Bridge.failedLinger by default.
const failedSessionLinger = 30 * time.Second

// create starts a Mako session for an AHP client's createSession, of the
// agent the client names and in its first working directory, on the node
// the bridge is scoped to, and mirrors it as the AHP session the client
// named. The host has made that session, and makes it ready when create
// returns nil.
func (b *Bridge) create(ctx context.Context, s host.SessionInfo) error {
	if !b.o.AllowCreate {
		return errors.New("ahp: this host does not start sessions for clients")
	}
	if len(s.WorkingDirectories) == 0 {
		return errors.New("ahp: give the folder to start the session in as a working directory")
	}
	dir, err := filePath(s.WorkingDirectories[0])
	if err != nil {
		return err
	}
	select {
	case b.creating <- struct{}{}:
		defer func() { <-b.creating }()
	default:
		return fmt.Errorf("ahp: %d sessions are starting; try again when they have started", cap(b.creating))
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
	launch, err := b.nodeAgents(ctx)
	if err != nil {
		return err
	}
	if err := checkProvider(s.Provider, launch); err != nil {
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
	b.gen++
	m.gen = b.gen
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

// checkProvider returns why a client cannot start a session of provider,
// nil when it can: when it is one of launch, the agents the node can start.
func checkProvider(provider string, launch []string) error {
	switch {
	case provider == "" || provider == placeholderAgent:
		return fmt.Errorf("ahp: name the agent to start, one of: %s", strings.Join(launch, ", "))
	case provider == "shell":
		return errors.New("ahp: a client cannot start a shell session")
	case !slices.Contains(launch, provider):
		return fmt.Errorf("ahp: this node cannot start %q", provider)
	}
	return nil
}

// dropFailed removes the session uri after failedLinger, when its
// creation failed and no session is mirrored to it: a client that reads
// why can create it again.
func (b *Bridge) dropFailed(uri string) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.wg.Add(1)
	b.mu.Unlock()
	go func() {
		defer b.wg.Done()
		t := time.NewTimer(b.failedLinger)
		defer t.Stop()
		select {
		case <-b.ctx.Done():
			return
		case <-t.C:
		}
		st, ok := b.host.SessionState(uri)
		if !ok || st.Lifecycle != ahptypes.SessionLifecycleFailed || b.mirrorOf(uri) != nil {
			return
		}
		if err := b.host.RemoveSession(uri); err != nil {
			b.log.Debug("ahp: failed session not removed", "session", uri, "err", err)
		}
	}()
}

// filePath is the local path of a file URI, as a working directory comes.
func filePath(uri string) (string, error) {
	return filePathOn(runtime.GOOS, uri)
}

// filePathOn is filePath on the operating system goos. On Windows the
// path is on a drive, as C:\dir: a UNC path (\\server\share) is not of
// this machine.
func filePathOn(goos, uri string) (string, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", fmt.Errorf("ahp: working directory %q: %w", uri, err)
	}
	if u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") {
		return "", fmt.Errorf("ahp: working directory %q is not a file URI of this machine", uri)
	}
	p := u.Path
	if goos != "windows" {
		if !path.IsAbs(p) {
			return "", fmt.Errorf("ahp: working directory %q is not absolute", uri)
		}
		return path.Clean(p), nil
	}
	// A Windows path comes as /C:/dir.
	if len(p) < 4 || p[0] != '/' || !isASCIIAlpha(p[1]) || p[2] != ':' || p[3] != '/' {
		return "", fmt.Errorf("ahp: working directory %q is not a folder on a drive of this machine", uri)
	}
	if strings.Contains(p, `\`) {
		return "", fmt.Errorf("ahp: working directory %q has a backslash", uri)
	}
	return p[1:3] + strings.ReplaceAll(path.Clean(p[3:]), "/", `\`), nil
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
			if name := a.GetName(); name != "" && name != "shell" && name != placeholderAgent {
				names = append(names, name)
			}
		}
	}
	return names
}

// nodeAgents lists the agents the node can start (launchable).
func (b *Bridge) nodeAgents(ctx context.Context) ([]string, error) {
	c, err := b.client(ctx)
	if err != nil {
		return nil, err
	}
	lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	nodes, err := c.Nodes(lctx)
	cancel()
	if err != nil {
		return nil, err
	}
	return launchable(nodes, b.o.NodeID), nil
}

// refreshAgents lists as the root state's providers the agents of the
// mirrored sessions and, when clients can start sessions, the agents the
// node can start. An agent that is neither leaves the list.
func (b *Bridge) refreshAgents(ctx context.Context) error {
	var names []string
	if b.o.AllowCreate {
		launch, err := b.nodeAgents(ctx)
		if err != nil {
			return err
		}
		names = launch
	}
	b.mu.Lock()
	for _, m := range b.sessions {
		names = append(names, m.agent)
	}
	b.mu.Unlock()
	return b.setAgents(names)
}

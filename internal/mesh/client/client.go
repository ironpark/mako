// Package client talks to a mako daemon from a front-end.
package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"golang.org/x/term"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// Client is a front-end's link to the daemon of its machine, which relays
// to the rest of the mesh on its behalf. Each request is a connection of
// its own to the daemon's socket, which Close hangs up.
type Client struct {
	path   string
	dial   func(context.Context) (net.Conn, error)
	ctx    context.Context // done once the client is closed
	cancel context.CancelFunc

	mu     sync.Mutex
	node   *protocol.Node
	closed bool
	open   map[*transport.Stream]struct{}
}

// Dial reaches the daemon on the socket at path; empty path is the socket
// of this machine's configuration (config.SocketPath).
func Dial(ctx context.Context, path string) (*Client, error) {
	if path == "" {
		var err error
		if path, err = config.SocketPath(""); err != nil {
			return nil, err
		}
	}
	return dialClient(ctx, &Client{path: path})
}

// DialFunc reaches a daemon using dial to open each greeted stream.
func DialFunc(ctx context.Context, dial func(context.Context) (net.Conn, error)) (*Client, error) {
	if dial == nil {
		return nil, fmt.Errorf("client: nil dialer")
	}
	return dialClient(ctx, &Client{dial: dial})
}

func dialClient(ctx context.Context, c *Client) (*Client, error) {
	c.ctx, c.cancel = context.WithCancel(context.Background())
	s, err := c.stream(ctx)
	if err != nil {
		c.cancel()
		return nil, err
	}
	s.Close()
	return c, nil
}

// Node reports the daemon this client is attached to, a copy of its own.
func (c *Client) Node() *protocol.Node {
	c.mu.Lock()
	defer c.mu.Unlock()
	return proto.CloneOf(c.node)
}

// UnreachableError is a request's failure to reach the daemon at all: its
// socket refused the connection, or dropped it before the daemon greeted
// it. A request that fails otherwise, past its deadline on a busy daemon,
// refused by it, or cut off after the greeting, says nothing of the
// connections other requests hold: each is a connection of its own.
type UnreachableError struct{ Err error }

func (e *UnreachableError) Error() string { return e.Err.Error() }
func (e *UnreachableError) Unwrap() error { return e.Err }

// Unreachable reports whether err says the daemon could not be reached.
func Unreachable(err error) bool {
	_, ok := errors.AsType[*UnreachableError](err)
	return ok
}

// Close hangs up every connection the client has open.
func (c *Client) Close() error {
	c.cancel()
	c.mu.Lock()
	c.closed = true
	open := make([]*transport.Stream, 0, len(c.open))
	for s := range c.open {
		open = append(open, s)
	}
	clear(c.open)
	c.mu.Unlock()
	for _, s := range open {
		_ = s.Hangup()
	}
	return nil
}

// unreached is err, a stream's failure to open, as the error stream
// returns: net.ErrClosed once the client closed; err as it is when ctx
// ended, the connection's deadline passed, or the daemon answered it; an
// UnreachableError otherwise. The connection's deadline is ctx's, and
// may pass before ctx says it ended: a daemon too slow to greet is busy.
func (c *Client) unreached(ctx context.Context, err error) error {
	if c.ctx.Err() != nil {
		return net.ErrClosed
	}
	if ctx.Err() != nil || errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if _, ok := errors.AsType[*protocol.CodedError](err); ok {
		return err
	}
	return &UnreachableError{Err: err}
}

// stream opens a greeted request stream: a connection of its own, hung up
// when the client closes.
func (c *Client) stream(ctx context.Context) (*transport.Stream, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, net.ErrClosed
	}
	hello := &protocol.Hello{Name: "mako-cli", Version: config.Version}
	dialCtx, cancelDial := context.WithCancel(ctx)
	stopClientWatch := context.AfterFunc(c.ctx, cancelDial)
	defer func() {
		stopClientWatch()
		cancelDial()
	}()
	var (
		s    *transport.Stream
		node *protocol.Node
		err  error
	)
	if c.dial != nil {
		conn, derr := c.dial(dialCtx)
		if derr != nil {
			return nil, c.unreached(ctx, derr)
		}
		s = transport.NewStream(conn)
		if deadline, ok := dialCtx.Deadline(); ok {
			_ = conn.SetDeadline(deadline)
		}
		stopGreet := context.AfterFunc(dialCtx, func() { _ = conn.Close() })
		node, err = transport.Greet(s, hello)
		greetStopped := stopGreet()
		if !greetStopped {
			conn.Close()
			if c.ctx.Err() != nil {
				return nil, net.ErrClosed
			}
			return nil, ctx.Err()
		}
		_ = conn.SetDeadline(time.Time{})
		if err != nil {
			conn.Close()
			return nil, c.unreached(ctx, err)
		}
	} else {
		s, node, err = transport.Dial(dialCtx, c.path, hello)
		if err != nil {
			return nil, c.unreached(ctx, err)
		}
	}
	transport.OnClose(s, func() {
		c.mu.Lock()
		delete(c.open, s)
		c.mu.Unlock()
	})
	c.mu.Lock()
	c.node = node
	if c.closed {
		c.mu.Unlock()
		_ = s.Hangup()
		return nil, net.ErrClosed
	}
	if c.open == nil {
		c.open = make(map[*transport.Stream]struct{})
	}
	c.open[s] = struct{}{}
	c.mu.Unlock()
	return s, nil
}

// ShutdownDaemon requests a local daemon shutdown and returns the number of
// sessions it closed. By default, running sessions detach and stay alive.
func (c *Client) ShutdownDaemon(ctx context.Context, killSessions bool) (uint32, error) {
	reply, err := c.ShutdownDaemonWithOptions(ctx, &protocol.ShutdownDaemon{KillSessions: killSessions})
	return reply.GetClosedSessions(), err
}

// ShutdownDaemonWithOptions sends a local ShutdownDaemon request and returns
// the full ShutdownDaemonResult (including idle-check busy counts).
func (c *Client) ShutdownDaemonWithOptions(ctx context.Context, req *protocol.ShutdownDaemon) (*protocol.ShutdownDaemonResult, error) {
	if req == nil {
		req = &protocol.ShutdownDaemon{}
	}
	return request[*protocol.ShutdownDaemonResult](ctx, c, protocol.TypeShutdownDaemon, req)
}

// Nodes lists the daemons the mesh knows about.
func (c *Client) Nodes(ctx context.Context) ([]*protocol.Node, error) {
	reply, err := request[*protocol.Nodes](ctx, c, protocol.TypeListNodes, nil)
	if err != nil {
		return nil, err
	}
	return reply.GetNodes(), nil
}

// Access lists or changes who the daemon lets in; see protocol.Access.
func (c *Client) Access(ctx context.Context, req *protocol.Access) (*protocol.AccessInfo, error) {
	return request[*protocol.AccessInfo](ctx, c, protocol.TypeAccess, req)
}

// RepoTrust shows, trusts, forgets or lists the command files of
// repositories the user of a node trusts; see protocol.RepoTrust.
func (c *Client) RepoTrust(ctx context.Context, req *protocol.RepoTrust) (*protocol.RepoTrustInfo, error) {
	return request[*protocol.RepoTrustInfo](ctx, c, protocol.TypeRepoTrust, req)
}

// Workspace is the workspace the daemon holds, empty for none.
func (c *Client) Workspace(ctx context.Context) (*protocol.Workspace, error) {
	return request[*protocol.Workspace](ctx, c, protocol.TypeGetWorkspace, &protocol.GetWorkspace{})
}

// WorkspaceOf is the workspace the node holds, empty for none.
func (c *Client) WorkspaceOf(ctx context.Context, node string) (*protocol.Workspace, error) {
	return request[*protocol.Workspace](ctx, c, protocol.TypeGetWorkspace, &protocol.GetWorkspace{NodeId: node})
}

// SetWorkspace gives the daemon a window's workspace, and returns the one
// it holds after: ws, or a newer one.
func (c *Client) SetWorkspace(ctx context.Context, ws *protocol.Workspace) (*protocol.Workspace, error) {
	return request[*protocol.Workspace](ctx, c, protocol.TypeWorkspace, ws)
}

// SetProjects gives a node's daemon the projects the user put together,
// and returns those it keeps.
func (c *Client) SetProjects(ctx context.Context, req *protocol.SetProjects) (*protocol.Projects, error) {
	return request[*protocol.Projects](ctx, c, protocol.TypeSetProjects, req)
}

// Sessions lists agent sessions across the mesh.
func (c *Client) Sessions(ctx context.Context) ([]*protocol.SessionInfo, error) {
	return c.ListSessions(ctx, &protocol.ListSessions{})
}

// ListSessions lists agent sessions across the mesh, saying what the
// asker shows of them.
func (c *Client) ListSessions(ctx context.Context, req *protocol.ListSessions) ([]*protocol.SessionInfo, error) {
	reply, err := request[*protocol.Sessions](ctx, c, protocol.TypeListSess, req)
	if err != nil {
		return nil, err
	}
	return reply.GetSessions(), nil
}

// ProjectAgents reads a project's agent activity without consuming messages.
func (c *Client) ProjectAgents(ctx context.Context, req *protocol.ReadProjectAgents) (*protocol.ProjectAgents, error) {
	return request[*protocol.ProjectAgents](ctx, c, protocol.TypeReadProjectAgents, req)
}

// Search lists a project's files on a node, or finds a text in them.
func (c *Client) Search(ctx context.Context, req *protocol.Search) (*protocol.SearchResult, error) {
	return request[*protocol.SearchResult](ctx, c, protocol.TypeSearch, req)
}

// AnswerApproval answers an approval a session's agent waits for.
func (c *Client) AnswerApproval(ctx context.Context, req *protocol.AnswerApproval) (*protocol.SessionInfo, error) {
	return request[*protocol.SessionInfo](ctx, c, protocol.TypeAnswerApproval, req)
}

// Open starts an agent session, on this daemon or on a peer.
func (c *Client) Open(ctx context.Context, req *protocol.OpenSession) (*protocol.SessionInfo, error) {
	return request[*protocol.SessionInfo](ctx, c, protocol.TypeOpenSession, req)
}

// request makes one request on a stream of its own, and returns the reply
// as R.
//
// Dial keeps to ctx only until the daemon greets, so the request keeps to
// it after (transport.Ask), and the daemon is told how long it is waited
// for. The stream is the request's alone, so a request given up leaves the
// client as it was for the next.
func request[R proto.Message](ctx context.Context, c *Client, typ protocol.Type, req proto.Message) (R, error) {
	s, err := c.stream(ctx)
	if err != nil {
		var zero R
		return zero, err
	}
	defer s.Close()
	return transport.Ask[R](ctx, s, typ, req)
}

// ListDir lists a directory on a node.
func (c *Client) ListDir(ctx context.Context, req *protocol.ListDir) (*protocol.Dir, error) {
	return request[*protocol.Dir](ctx, c, protocol.TypeListDir, req)
}

// ReadFile reads the start of a file on a node.
func (c *Client) ReadFile(ctx context.Context, req *protocol.ReadFile) (*protocol.File, error) {
	return request[*protocol.File](ctx, c, protocol.TypeReadFile, req)
}

// WriteFile replaces a file's contents on a node.
func (c *Client) WriteFile(ctx context.Context, req *protocol.WriteFile) (*protocol.File, error) {
	return request[*protocol.File](ctx, c, protocol.TypeWriteFile, req)
}

// StageFile puts a piece of a file on a node, for a session there to read;
// see protocol.StageFile.
func (c *Client) StageFile(ctx context.Context, req *protocol.StageFile) (*protocol.Staged, error) {
	return request[*protocol.Staged](ctx, c, protocol.TypeStageFile, req)
}

// GitStatus reports the changes of the work tree a directory on a node is in.
func (c *Client) GitStatus(ctx context.Context, req *protocol.GitStatus) (*protocol.GitChanges, error) {
	return request[*protocol.GitChanges](ctx, c, protocol.TypeGitStatus, req)
}

// GitDiff reads one changed file's hunks on a node.
func (c *Client) GitDiff(ctx context.Context, req *protocol.GitDiff) (*protocol.Diff, error) {
	return request[*protocol.Diff](ctx, c, protocol.TypeGitDiff, req)
}

// FileOp makes, renames or deletes a file or folder on a node.
func (c *Client) FileOp(ctx context.Context, req *protocol.FileOp) (*protocol.File, error) {
	return request[*protocol.File](ctx, c, protocol.TypeFileOp, req)
}

// GitLog lists a repository's recent commits on a node.
func (c *Client) GitLog(ctx context.Context, req *protocol.GitLog) (*protocol.GitHistory, error) {
	return request[*protocol.GitHistory](ctx, c, protocol.TypeGitLog, req)
}

// GitShow reads what one commit changed on a node.
func (c *Client) GitShow(ctx context.Context, req *protocol.GitShow) (*protocol.GitCommitInfo, error) {
	return request[*protocol.GitCommitInfo](ctx, c, protocol.TypeGitShow, req)
}

// ForgeList lists a repository's pull requests, issues or Actions runs,
// through the forge's API, with the login of the node it is on.
func (c *Client) ForgeList(ctx context.Context, req *protocol.ForgeList) (*protocol.ForgeItems, error) {
	return request[*protocol.ForgeItems](ctx, c, protocol.TypeForgeList, req)
}

// ForgeView reads one pull request, issue or run in full.
func (c *Client) ForgeView(ctx context.Context, req *protocol.ForgeView) (*protocol.ForgeDetail, error) {
	return request[*protocol.ForgeDetail](ctx, c, protocol.TypeForgeView, req)
}

// ForgeRun acts on a repository's GitHub: opens a pull request, comments,
// reviews, runs a workflow again and the like.
func (c *Client) ForgeRun(ctx context.Context, req *protocol.ForgeRun) (*protocol.GitResult, error) {
	return request[*protocol.GitResult](ctx, c, protocol.TypeForgeRun, req)
}

// GitRun runs a git operation, a commit or a push and the like, on a node.
func (c *Client) GitRun(ctx context.Context, req *protocol.GitRun) (*protocol.GitResult, error) {
	return request[*protocol.GitResult](ctx, c, protocol.TypeGitRun, req)
}

// GitScopedChanges reads the changed files of a repository in a read-only diff
// scope ("latest_turn" or "branch").
func (c *Client) GitScopedChanges(ctx context.Context, req *protocol.GitScopedChanges) (*protocol.GitScopedChangesResult, error) {
	return request[*protocol.GitScopedChangesResult](ctx, c, protocol.TypeGitScopedChanges, req)
}

// GitDiffSearch searches across all changed files in a diff scope on a node.
func (c *Client) GitDiffSearch(ctx context.Context, req *protocol.GitDiffSearch) (*protocol.GitDiffSearchResult, error) {
	return request[*protocol.GitDiffSearchResult](ctx, c, protocol.TypeGitDiffSearch, req)
}

// Rename names a session, "" for none, and returns it as it is now.
func (c *Client) Rename(ctx context.Context, req *protocol.RenameSession) (*protocol.SessionInfo, error) {
	return request[*protocol.SessionInfo](ctx, c, protocol.TypeRenameSess, req)
}

// Commands lists the slash commands a session's agent takes.
func (c *Client) Commands(ctx context.Context, req *protocol.ListCommands) (*protocol.Commands, error) {
	return request[*protocol.Commands](ctx, c, protocol.TypeListCommands, req)
}

// Send gives a session text pasted, then keys typed after it (or submits with
// an explicit SubmitMode or runs a canonical TUIAction), and returns the
// session as it is now.
func (c *Client) Send(ctx context.Context, req *protocol.Send) (*protocol.SessionInfo, error) {
	return request[*protocol.SessionInfo](ctx, c, protocol.TypeSend, req)
}

// RunTUIAction invokes a canonical agent-agnostic TUI action (such as
// "toggle_transcript", "background_tasks", "artifact_review", or "rewind") on
// a live PTY session via its resolved keybinding or slash-command fallback.
func (c *Client) RunTUIAction(ctx context.Context, nodeID, sessionID, action string) (*protocol.SessionInfo, error) {
	return c.Send(ctx, &protocol.Send{
		NodeId:    nodeID,
		SessionId: sessionID,
		TuiAction: action,
	})
}

// Capture dumps a session's terminal screen and scrollback in text, html, or vt format.
func (c *Client) Capture(ctx context.Context, req *protocol.CaptureSession) (*protocol.CapturedScreen, error) {
	return request[*protocol.CapturedScreen](ctx, c, protocol.TypeCaptureSession, req)
}

// WaitSession blocks until the target session exits and returns its Exited
// status. It opens a dedicated stream without a wire timeout so long waits are
// bounded only by ctx.
func (c *Client) WaitSession(ctx context.Context, req *protocol.WaitSession) (*protocol.Exited, error) {
	s, err := c.stream(ctx)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	stop := context.AfterFunc(ctx, func() { _ = s.Hangup() })
	defer stop()
	if err := s.Send(protocol.TypeWaitSession, "", req); err != nil {
		if !stop() {
			return nil, ctx.Err()
		}
		return nil, err
	}
	env, err := s.Recv()
	if err != nil {
		if !stop() {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return transport.Reply[*protocol.Exited](env)
}

// ListAgentModels returns the dynamic model and effort catalog an agent supports on a node.
func (c *Client) ListAgentModels(ctx context.Context, req *protocol.ListAgentModels) (*protocol.AgentModels, error) {
	return request[*protocol.AgentModels](ctx, c, protocol.TypeListAgentModels, req)
}

// ReadAccountUsage returns session-independent account quota snapshots across agents on a node.
func (c *Client) ReadAccountUsage(ctx context.Context, req *protocol.ReadAccountUsage) (*protocol.AccountUsage, error) {
	return request[*protocol.AccountUsage](ctx, c, protocol.TypeReadAccountUsage, req)
}

// ReadUsageAnalytics returns time-bucketed token usage and estimated API cost by provider/model.
func (c *Client) ReadUsageAnalytics(ctx context.Context, req *protocol.ReadUsageAnalytics) (*protocol.UsageAnalytics, error) {
	return request[*protocol.UsageAnalytics](ctx, c, protocol.TypeReadUsageAnalytics, req)
}

// ListCoreProcesses returns live mako-core host processes on a node.
func (c *Client) ListCoreProcesses(ctx context.Context, req *protocol.ListCoreProcesses) (*protocol.CoreProcesses, error) {
	return request[*protocol.CoreProcesses](ctx, c, protocol.TypeListCoreProcesses, req)
}

// KillCoreProcess terminates a mako-core host process on a node.
func (c *Client) KillCoreProcess(ctx context.Context, req *protocol.KillCoreProcess) (*protocol.KillCoreProcessResult, error) {
	return request[*protocol.KillCoreProcessResult](ctx, c, protocol.TypeKillCoreProcess, req)
}

// RunDoctor asks the local daemon to execute health checks and list recent crash dumps.
func (c *Client) RunDoctor(ctx context.Context, req *protocol.RunDoctor) (*protocol.DoctorReport, error) {
	return request[*protocol.DoctorReport](ctx, c, protocol.TypeRunDoctor, req)
}

// ExportDiagnosticBundle asks the local daemon to build a secret-redacted diagnostic .zip bundle.
func (c *Client) ExportDiagnosticBundle(ctx context.Context, req *protocol.ExportDiagnosticBundle) (*protocol.DiagnosticBundleResult, error) {
	return request[*protocol.DiagnosticBundleResult](ctx, c, protocol.TypeExportDiagnosticBundle, req)
}

// RewindSession non-destructively forks an agent's conversation just before a
// chosen user turn and starts a new session resumed at that fork point.
func (c *Client) RewindSession(ctx context.Context, req *protocol.RewindSession) (*protocol.SessionInfo, error) {
	return request[*protocol.SessionInfo](ctx, c, protocol.TypeRewindSession, req)
}

// InspectAgentHome inspects what migrating an agent's data directory involves.
func (c *Client) InspectAgentHome(ctx context.Context, req *protocol.InspectAgentHome) (*protocol.AgentHomeInfo, error) {
	return request[*protocol.AgentHomeInfo](ctx, c, protocol.TypeInspectAgentHome, req)
}

// MigrateAgentHome copies config and/or moves Mako-tracked sessions for an agent's home setting.
func (c *Client) MigrateAgentHome(ctx context.Context, req *protocol.MigrateAgentHome) (*protocol.AgentHomeMigrated, error) {
	return request[*protocol.AgentHomeMigrated](ctx, c, protocol.TypeMigrateAgentHome, req)
}

// Kill terminates a session.
func (c *Client) Kill(ctx context.Context, req *protocol.CloseSession) error {
	_, err := request[*protocol.Exited](ctx, c, protocol.TypeCloseSess, req)
	return err
}

// Attach connects the local terminal to a session until it ends or the user
// detaches. The terminal is put in raw mode for the duration.
func (c *Client) Attach(ctx context.Context, req *protocol.Attach) error {
	a, err := c.AttachStream(ctx, req)
	if err != nil {
		return err
	}
	defer a.Close()

	restore, err := makeRaw(os.Stdin)
	if err != nil {
		return err
	}
	defer restore()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopAttach := context.AfterFunc(ctx, func() { _ = a.Close() })
	defer stopAttach()

	go c.forwardWinch(ctx, a)
	go c.forwardInput(ctx, a, cancel)

	for {
		ev, err := a.Recv()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		switch ev.Kind {
		case protocol.EventSnapshot:
			fmt.Fprint(os.Stdout, "\x1b[2J\x1b[H")
		case protocol.EventOutput:
			if _, err := os.Stdout.Write(ev.Data); err != nil {
				return err
			}
		case protocol.EventExited:
			fmt.Fprintf(os.Stderr, "\r\n[mako] session %s exited (%d)\r\n", req.GetSessionId(), ev.ExitCode)
			return nil
		case protocol.EventError:
			return errors.New(protocol.RemoteMessage(ev.Err))
		}
	}
}

func (c *Client) forwardInput(ctx context.Context, a *Attachment, cancel func()) {
	defer cancel()
	buf := make([]byte, 4096)
	for {
		n, err := os.Stdin.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			if err := a.Input(chunk); err != nil {
				return
			}
		}
		if err != nil || ctx.Err() != nil {
			return
		}
	}
}

// forwardWinch keeps the remote PTY the same size as the local window.
func (c *Client) forwardWinch(ctx context.Context, a *Attachment) {
	send := func() {
		if cols, rows, ok := localSize(); ok {
			_ = a.Resize(cols, rows, 0, 0)
		}
	}
	send()
	resized := watchResize(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-resized:
			send()
		}
	}
}

// localSize is the local terminal's size, if stdin is one.
func localSize() (cols, rows uint16, ok bool) {
	w, h, err := term.GetSize(int(os.Stdin.Fd()))
	if err != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return uint16(w), uint16(h), true
}

// WindowSize reports the local terminal size, falling back to 80x24.
func WindowSize() (cols, rows uint16) {
	if cols, rows, ok := localSize(); ok {
		return cols, rows
	}
	return 80, 24
}

// Watch follows the mesh's changes: fn is called with each Changed the
// daemon sends, the first at once, until ctx ends or the stream breaks,
// whose error Watch returns. A daemon too old to watch fails at once.
func (c *Client) Watch(ctx context.Context, fn func(*protocol.Changed)) error {
	return c.WatchAs(ctx, &protocol.Watch{}, fn)
}

// WatchAs is Watch, saying what of the daemon's the front-end shows.
func (c *Client) WatchAs(ctx context.Context, req *protocol.Watch, fn func(*protocol.Changed)) error {
	return follow(ctx, c, protocol.TypeWatch, req, fn)
}

// DecideLayout keeps or reverts a window layout change staged on the
// daemon, or forgets what the user allowed, and returns the workspace
// after.
func (c *Client) DecideLayout(ctx context.Context, req *protocol.LayoutDecision) (*protocol.Workspace, error) {
	return request[*protocol.Workspace](ctx, c, protocol.TypeLayoutDecision, req)
}

// WatchChat follows a session's conversation, calling fn with each
// ChatLive until ctx ends or the stream does; see protocol.WatchChat.
func (c *Client) WatchChat(ctx context.Context, req *protocol.WatchChat, fn func(*protocol.ChatLive)) error {
	return follow(ctx, c, protocol.TypeWatchChat, req, fn)
}

// follow sends req, as typ, over a stream of its own, and calls fn with
// each reply until ctx ends or the stream does.
func follow[R proto.Message](ctx context.Context, c *Client, typ protocol.Type, req proto.Message, fn func(R)) error {
	return followSending(ctx, c, typ, req, (<-chan proto.Message)(nil), fn)
}

// followSending is follow, sending on the stream, as typ too, each request
// more gives meanwhile.
func followSending[M, R proto.Message](ctx context.Context, c *Client, typ protocol.Type, req proto.Message, more <-chan M, fn func(R)) error {
	s, err := c.stream(ctx)
	if err != nil {
		return err
	}
	defer s.Hangup()
	stop := context.AfterFunc(ctx, func() { _ = s.Hangup() })
	defer stop()
	if err := s.Send(typ, "", req); err != nil {
		return err
	}
	if more != nil {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			for {
				select {
				case m, ok := <-more:
					if !ok {
						return
					}
					if s.Send(typ, "", m) != nil {
						return // the stream's end says why
					}
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	for {
		env, err := s.Recv()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		reply, err := transport.Reply[R](env)
		if err != nil {
			return err
		}
		fn(reply)
	}
}

// Tunnel connects to a TCP port on a node's loopback; see
// protocol.Tunnel. What it returns carries the connection's bytes.
func (c *Client) Tunnel(ctx context.Context, req *protocol.Tunnel) (io.ReadWriteCloser, error) {
	s, err := c.stream(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := transport.CallContext[*protocol.Tunneled](ctx, s, protocol.TypeTunnel, req); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Devices lists the devices attached to a node, or with Mesh to every
// node the daemon reaches.
func (c *Client) Devices(ctx context.Context, req *protocol.ListDevices) (*protocol.Devices, error) {
	return request[*protocol.Devices](ctx, c, protocol.TypeListDevices, req)
}

// Borrow has a node borrow a device, for its programs.
func (c *Client) Borrow(ctx context.Context, req *protocol.Borrow) (*protocol.Lease, error) {
	return request[*protocol.Lease](ctx, c, protocol.TypeBorrow, req)
}

// GiveBack ends a node's lease of a device.
func (c *Client) GiveBack(ctx context.Context, req *protocol.GiveBack) (*protocol.Lease, error) {
	return request[*protocol.Lease](ctx, c, protocol.TypeGiveBack, req)
}

// Leases lists the devices a node borrows.
func (c *Client) Leases(ctx context.Context, req *protocol.ListLeases) (*protocol.Leases, error) {
	return request[*protocol.Leases](ctx, c, protocol.TypeListLeases, req)
}

// ConfigureAgent sets a session's agent's mode, model or effort.
func (c *Client) ConfigureAgent(ctx context.Context, req *protocol.ConfigureAgent) (*protocol.SessionInfo, error) {
	return request[*protocol.SessionInfo](ctx, c, protocol.TypeConfigureAgent, req)
}

// GoalAction sets, edits, or clears a session's tracked agent goal.
func (c *Client) GoalAction(ctx context.Context, req *protocol.GoalAction) (*protocol.SessionInfo, error) {
	return request[*protocol.SessionInfo](ctx, c, protocol.TypeGoalAction, req)
}

// AskSideQuestion asks a quick side question (/btw or /side) about a session
// without interrupting an active turn or adding the exchange to its history.
func (c *Client) AskSideQuestion(ctx context.Context, req *protocol.AskSideQuestion) (*protocol.SideQuestionAnswer, error) {
	return request[*protocol.SideQuestionAnswer](ctx, c, protocol.TypeAskSideQuestion, req)
}

// OMPAction runs a desktop operation on a live OMP RPC session.
func (c *Client) OMPAction(ctx context.Context, req *protocol.OMPAction) (*protocol.OMPActionResult, error) {
	return request[*protocol.OMPActionResult](ctx, c, protocol.TypeOMPAction, req)
}

// SetSessionParent puts a session's agent in the team of another on its
// node, or with no parent takes it out of the one it is in (revision 110).
func (c *Client) SetSessionParent(ctx context.Context, req *protocol.SetSessionParent) (*protocol.SessionInfo, error) {
	return request[*protocol.SessionInfo](ctx, c, protocol.TypeSetSessionParent, req)
}

// SwitchSessionAgent switches an existing session in place to a different
// agent, profile, or model, handing off a budgeted context slice from its
// prior conversation while leaving pointers for on-demand MCP turn lookup.
func (c *Client) SwitchSessionAgent(ctx context.Context, req *protocol.SwitchSessionAgent) (*protocol.SwitchSessionAgentResult, error) {
	return request[*protocol.SwitchSessionAgentResult](ctx, c, protocol.TypeSwitchSessionAgent, req)
}

// BranchSessionFromTurn creates a new session branched from strictly before a
// verified user turn in an existing session without stopping or mutating the
// source session (revision 78).
func (c *Client) BranchSessionFromTurn(ctx context.Context, req *protocol.BranchSessionFromTurn) (*protocol.BranchSessionResult, error) {
	return request[*protocol.BranchSessionResult](ctx, c, protocol.TypeBranchSessionFromTurn, req)
}

// PromoteToWorktree moves an existing session from a repository's main
// checkout into a freshly created git worktree in place, keeping its ID.
func (c *Client) PromoteToWorktree(ctx context.Context, req *protocol.PromoteToWorktree) (*protocol.PromoteToWorktreeResult, error) {
	return request[*protocol.PromoteToWorktreeResult](ctx, c, protocol.TypePromoteToWorktree, req)
}

// ListWorktreeLeftovers returns orphaned or interrupted promotion worktrees
// recorded in the target node's promotion ledger.
func (c *Client) ListWorktreeLeftovers(ctx context.Context, req *protocol.ListWorktreeLeftovers) (*protocol.WorktreeLeftovers, error) {
	return request[*protocol.WorktreeLeftovers](ctx, c, protocol.TypeListWorktreeLeftovers, req)
}

// ResolveWorktreeLeftover resolves a leftover promotion worktree by token
// ("resume_move", "keep", or "retire").
func (c *Client) ResolveWorktreeLeftover(ctx context.Context, req *protocol.ResolveWorktreeLeftover) (*protocol.ResolveWorktreeLeftoverResult, error) {
	return request[*protocol.ResolveWorktreeLeftoverResult](ctx, c, protocol.TypeResolveWorktreeLeftover, req)
}

// Sleep stops the program of a session whose agent rests, to resume it
// when it is next attached, and returns the session as it is now.
func (c *Client) Sleep(ctx context.Context, req *protocol.SleepSession) (*protocol.SessionInfo, error) {
	return request[*protocol.SessionInfo](ctx, c, protocol.TypeSleepSession, req)
}

// Resume restarts an exited or stopped session in place, keeping its ID and
// native conversation when available, and returns the session as it is now.
func (c *Client) Resume(ctx context.Context, req *protocol.ResumeSession) (*protocol.SessionInfo, error) {
	return request[*protocol.SessionInfo](ctx, c, protocol.TypeResumeSession, req)
}

// WatchFiles follows the files and folders req names on its node, calling
// fn with each FilesChanged until ctx ends or the stream does, the first
// once the node watches; each WatchFiles from more takes req's place.
func (c *Client) WatchFiles(ctx context.Context, req *protocol.WatchFiles, more <-chan *protocol.WatchFiles, fn func(*protocol.FilesChanged)) error {
	return followSending(ctx, c, protocol.TypeWatchFiles, req, more, fn)
}

// SeeSession says the user has looked at a session's attention up to
// req.Seq; see protocol.SeeSession.
func (c *Client) SeeSession(ctx context.Context, req *protocol.SeeSession) (*protocol.SessionInfo, error) {
	return request[*protocol.SessionInfo](ctx, c, protocol.TypeSeeSession, req)
}

// AnswerDialog picks an option of the dialog a session's agent shows in
// its terminal.
func (c *Client) AnswerDialog(ctx context.Context, req *protocol.AnswerDialog) (*protocol.SessionInfo, error) {
	return request[*protocol.SessionInfo](ctx, c, protocol.TypeAnswerDialog, req)
}

// AnswerQuestion answers the questions a session's agent shows in its
// terminal, typing the answers there.
func (c *Client) AnswerQuestion(ctx context.Context, req *protocol.AnswerQuestion) (*protocol.SessionInfo, error) {
	return request[*protocol.SessionInfo](ctx, c, protocol.TypeAnswerQuestion, req)
}

// RunAgentPrompt executes a single non-interactive prompt on a node's agent.
func (c *Client) RunAgentPrompt(ctx context.Context, req *protocol.RunAgentPrompt) (*protocol.AgentPromptResult, error) {
	return request[*protocol.AgentPromptResult](ctx, c, protocol.TypeRunAgentPrompt, req)
}

// ListProviders returns which decision model provider API keys are configured on this daemon.
func (c *Client) ListProviders(ctx context.Context) (*protocol.Providers, error) {
	return request[*protocol.Providers](ctx, c, protocol.TypeListProviders, &protocol.ListProviders{})
}

// Routines lists a node's routines and their latest runs.
func (c *Client) Routines(ctx context.Context, req *protocol.ListRoutines) (*protocol.Routines, error) {
	return request[*protocol.Routines](ctx, c, protocol.TypeListRoutines, req)
}

// ActRoutine adds, changes, removes or runs one of a node's routines, and
// returns the node's routines after.
func (c *Client) ActRoutine(ctx context.Context, req *protocol.RoutineAction) (*protocol.Routines, error) {
	return request[*protocol.Routines](ctx, c, protocol.TypeRoutineAction, req)
}

// ActProvider sets or clears a provider API key or updates decision model defaults.
func (c *Client) ActProvider(ctx context.Context, req *protocol.ProviderAction) (*protocol.Providers, error) {
	return request[*protocol.Providers](ctx, c, protocol.TypeProviderAction, req)
}

// Policies returns the daemon's cross-agent permission policy rules and
// the approvals they decided.
func (c *Client) Policies(ctx context.Context) (*protocol.Policies, error) {
	return request[*protocol.Policies](ctx, c, protocol.TypeListPolicies, &protocol.ListPolicies{})
}

// SetPolicies replaces the daemon's cross-agent permission policy rules.
func (c *Client) SetPolicies(ctx context.Context, req *protocol.SetPolicies) (*protocol.Policies, error) {
	return request[*protocol.Policies](ctx, c, protocol.TypeSetPolicies, req)
}

// RunDecision evaluates structured decision questions via the daemon's configured decision provider.
func (c *Client) RunDecision(ctx context.Context, req *protocol.RunDecision) (*protocol.DecisionResult, error) {
	return request[*protocol.DecisionResult](ctx, c, protocol.TypeRunDecision, req)
}

// GetTextModel returns this daemon's lightweight text-generation model status.
func (c *Client) GetTextModel(ctx context.Context) (*protocol.TextModelStatus, error) {
	return request[*protocol.TextModelStatus](ctx, c, protocol.TypeGetTextModel, &protocol.GetTextModel{})
}

// SetTextModel updates this daemon's lightweight text-generation model config
// and optional vault API key.
func (c *Client) SetTextModel(ctx context.Context, req *protocol.SetTextModel) (*protocol.TextModelStatus, error) {
	return request[*protocol.TextModelStatus](ctx, c, protocol.TypeSetTextModel, req)
}

// TestTextModel tests the lightweight text-generation model with the real
// session-title prompt and token cap.
func (c *Client) TestTextModel(ctx context.Context, req *protocol.TestTextModel) (*protocol.TextModelTestResult, error) {
	return request[*protocol.TextModelTestResult](ctx, c, protocol.TypeTestTextModel, req)
}

// ListMCPExtensionConfigs asks the local daemon for the setup schemas of MCP
// servers provided by installed Zed extensions.
func (c *Client) ListMCPExtensionConfigs(ctx context.Context) (*protocol.MCPExtensionConfigs, error) {
	return request[*protocol.MCPExtensionConfigs](ctx, c, protocol.TypeListMCPExtensionConfigs, &protocol.ListMCPExtensionConfigs{})
}

// ListMetaPrompts lists resolved meta prompts across project, user, and builtin
// scopes on a node.
func (c *Client) ListMetaPrompts(ctx context.Context, req *protocol.ListMetaPrompts) (*protocol.MetaPrompts, error) {
	return request[*protocol.MetaPrompts](ctx, c, protocol.TypeListMetaPrompts, req)
}

// SaveMetaPrompt validates and writes (or check-only validates) a meta prompt
// on a node.
func (c *Client) SaveMetaPrompt(ctx context.Context, req *protocol.SaveMetaPrompt) (*protocol.MetaPromptSaved, error) {
	return request[*protocol.MetaPromptSaved](ctx, c, protocol.TypeSaveMetaPrompt, req)
}

// DeleteMetaPrompt deletes a user or project meta prompt on a node.
func (c *Client) DeleteMetaPrompt(ctx context.Context, req *protocol.DeleteMetaPrompt) (*protocol.MetaPromptDeleted, error) {
	return request[*protocol.MetaPromptDeleted](ctx, c, protocol.TypeDeleteMetaPrompt, req)
}

// ListInstructions lists built-in and user agent instruction files on a node.
func (c *Client) ListInstructions(ctx context.Context, req *protocol.ListInstructions) (*protocol.Instructions, error) {
	return request[*protocol.Instructions](ctx, c, protocol.TypeListInstructions, req)
}

// SaveInstruction validates and atomically writes (or check-only validates) a
// user agent instruction file on a node.
func (c *Client) SaveInstruction(ctx context.Context, req *protocol.SaveInstruction) (*protocol.InstructionSaved, error) {
	return request[*protocol.InstructionSaved](ctx, c, protocol.TypeSaveInstruction, req)
}

// DeleteInstruction removes a user agent instruction file (or restores a
// built-in default when deleting an override) on a node.
func (c *Client) DeleteInstruction(ctx context.Context, req *protocol.DeleteInstruction) (*protocol.InstructionDeleted, error) {
	return request[*protocol.InstructionDeleted](ctx, c, protocol.TypeDeleteInstruction, req)
}

// PreviewInstructions renders and assembles the effective instructions for an
// agent/profile target, optionally overlaying an unsaved draft file.
func (c *Client) PreviewInstructions(ctx context.Context, req *protocol.PreviewInstructions) (*protocol.InstructionPreview, error) {
	return request[*protocol.InstructionPreview](ctx, c, protocol.TypePreviewInstructions, req)
}

// RunMetaPrompt executes a meta prompt (including sandboxed JS scripts and
// mako.* host calls) on a node, calling onEvent for each progress frame
// (!ev.GetDone()) until the final frame (ev.GetDone()) arrives or ctx ends.
func (c *Client) RunMetaPrompt(ctx context.Context, req *protocol.RunMetaPrompt, onEvent func(*protocol.MetaPromptEvent)) (*protocol.MetaPromptEvent, error) {
	s, err := c.stream(ctx)
	if err != nil {
		return nil, err
	}
	defer s.Hangup()
	stop := context.AfterFunc(ctx, func() { _ = s.Hangup() })
	defer stop()
	if err := s.Send(protocol.TypeRunMetaPrompt, "", req); err != nil {
		if !stop() {
			return nil, ctx.Err()
		}
		return nil, err
	}
	for {
		env, err := s.Recv()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		ev, err := transport.Reply[*protocol.MetaPromptEvent](env)
		if err != nil {
			return nil, err
		}
		if ev.GetDone() {
			return ev, nil
		}
		if onEvent != nil {
			onEvent(ev)
		}
	}
}

// TestSSHHost probes an SSH host from the daemon without leaving a persistent
// ControlMaster behind.
func (c *Client) TestSSHHost(ctx context.Context, req *protocol.TestSSHHost) (*protocol.SSHHostTestResult, error) {
	return request[*protocol.SSHHostTestResult](ctx, c, protocol.TypeTestSSHHost, req)
}

// InstallSSHHost installs or updates makod on an SSH host from the daemon,
// calling onStep with progress messages until completion.
func (c *Client) InstallSSHHost(ctx context.Context, req *protocol.InstallSSHHost, onStep func(step string)) (*protocol.SSHHostInstallEvent, error) {
	s, err := c.stream(ctx)
	if err != nil {
		return nil, err
	}
	defer s.Hangup()
	stop := context.AfterFunc(ctx, func() { _ = s.Hangup() })
	defer stop()
	if err := s.Send(protocol.TypeInstallSSHHost, "", req); err != nil {
		return nil, err
	}
	for {
		env, err := s.Recv()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		ev, err := transport.Reply[*protocol.SSHHostInstallEvent](env)
		if err != nil {
			return nil, err
		}
		if ev.GetDone() {
			return ev, nil
		}
		if onStep != nil && ev.GetStep() != "" {
			onStep(ev.GetStep())
		}
	}
}

// WatchMessages follows a session's messages, calling fn with each
// SessionMessages until ctx ends or the stream does; see
// protocol.WatchMessages.
func (c *Client) WatchMessages(ctx context.Context, req *protocol.WatchMessages, fn func(*protocol.SessionMessages)) error {
	return follow(ctx, c, protocol.TypeWatchMessages, req, fn)
}

// ListSessionProcesses lists what sessions of a node run; see
// protocol.ListSessionProcesses.
func (c *Client) ListSessionProcesses(ctx context.Context, req *protocol.ListSessionProcesses) (*protocol.SessionProcesses, error) {
	return request[*protocol.SessionProcesses](ctx, c, protocol.TypeListSessionProcesses, req)
}

// KillSessionProcess ends a process a session runs and those under it.
func (c *Client) KillSessionProcess(ctx context.Context, req *protocol.KillSessionProcess) (*protocol.KillSessionProcessResult, error) {
	return request[*protocol.KillSessionProcessResult](ctx, c, protocol.TypeKillSessionProcess, req)
}

// SendAgentMessage leaves the user's text in the inbox of a session's agent.
func (c *Client) SendAgentMessage(ctx context.Context, req *protocol.SendAgentMessage) (*protocol.AgentMessage, error) {
	return request[*protocol.AgentMessage](ctx, c, protocol.TypeSendAgentMessage, req)
}

// ListExternalACPSessions queries a configured ACP agent via session/list.
func (c *Client) ListExternalACPSessions(ctx context.Context, req *protocol.ListExternalACPSessions) (*protocol.ExternalACPSessions, error) {
	return request[*protocol.ExternalACPSessions](ctx, c, protocol.TypeListExternalACPSessions, req)
}

// ImportExternalACPSession imports an external ACP session into Mako's saved
// session store.
func (c *Client) ImportExternalACPSession(ctx context.Context, req *protocol.ImportExternalACPSession) (*protocol.ImportedExternalACPSession, error) {
	return request[*protocol.ImportedExternalACPSession](ctx, c, protocol.TypeImportExternalACPSession, req)
}

// OpenStream opens a dedicated greeted protocol stream to the connected daemon.
// Callers are responsible for closing the returned stream when done.
func (c *Client) OpenStream(ctx context.Context) (*transport.Stream, error) {
	return c.stream(ctx)
}

// ListConnectedClients lists UI clients registered with the connected daemon
// (or on req.NodeId across the mesh).
func (c *Client) ListConnectedClients(ctx context.Context, req *protocol.ListConnectedClients) (*protocol.ConnectedClients, error) {
	if req == nil {
		req = &protocol.ListConnectedClients{}
	}
	return request[*protocol.ConnectedClients](ctx, c, protocol.TypeListConnectedClients, req)
}

// TriggerClientAction triggers an app-level UI action on an opt-in connected
// UI client.
func (c *Client) TriggerClientAction(ctx context.Context, req *protocol.TriggerClientAction) (*protocol.TriggerClientActionResult, error) {
	return request[*protocol.TriggerClientActionResult](ctx, c, protocol.TypeTriggerClientAction, req)
}

// WatchClientActions registers a UI client with its local daemon, forwards live
// state updates from updates, and invokes onAction for each incoming
// ClientActionRequest until ctx ends or the stream closes.
func (c *Client) WatchClientActions(
	ctx context.Context,
	initial *protocol.ConnectedClientInfo,
	updates <-chan *protocol.ConnectedClientInfo,
	onAction func(context.Context, *protocol.ClientActionRequest) *protocol.ClientActionReply,
) error {
	s, err := c.stream(ctx)
	if err != nil {
		return err
	}
	defer s.Hangup()
	stop := context.AfterFunc(ctx, func() { _ = s.Hangup() })
	defer stop()

	if _, err := transport.CallContext[*protocol.ClientActionRegistered](ctx, s, protocol.TypeWatchClientActions, &protocol.WatchClientActions{Client: initial}); err != nil {
		return err
	}

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if updates != nil {
		go func() {
			for {
				select {
				case info, ok := <-updates:
					if !ok {
						return
					}
					if s.Send(protocol.TypeWatchClientActions, "", &protocol.WatchClientActions{Client: info}) != nil {
						return
					}
				case <-streamCtx.Done():
					return
				}
			}
		}()
	}

	for {
		env, err := s.Recv()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if e := env.GetError(); e != nil {
			return &protocol.CodedError{Code: e.GetCode(), Message: protocol.RemoteMessage(e.GetMessage()), Args: e.GetArgs()}
		}
		if env.Type() != protocol.TypeClientActionRequest {
			continue
		}
		req, err := protocol.Body[*protocol.ClientActionRequest](env)
		if err != nil {
			continue
		}
		actCtx, actCancel := clientActionContext(streamCtx, env, req)
		var rep *protocol.ClientActionReply
		if onAction != nil {
			rep = onAction(actCtx, req)
		}
		actCancel()
		if rep == nil {
			rep = &protocol.ClientActionReply{
				Ok:        false,
				ErrorCode: protocol.CodeRemoteControlDisabled,
				Message:   "remote control handler unavailable",
			}
		}
		rep.RequestId = req.GetRequestId()
		if err := s.Send(protocol.TypeClientActionReply, env.GetId(), rep); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
	}
}

func clientActionContext(parent context.Context, env *protocol.Envelope, req *protocol.ClientActionRequest) (context.Context, context.CancelFunc) {
	var stops []context.CancelFunc
	ctx := parent
	if within := transport.Within(env); within > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, within)
		stops = append(stops, cancel)
	}
	if exp := protocol.TimeOf(req.GetExpiresAt()); !exp.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, exp)
		stops = append(stops, cancel)
	}
	return ctx, func() {
		for i := len(stops) - 1; i >= 0; i-- {
			stops[i]()
		}
	}
}

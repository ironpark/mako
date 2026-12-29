package daemon

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/helper"
	"github.com/ironpark/mako/internal/agent/policy"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/zedhost"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/sys/accept"
	"github.com/ironpark/mako/internal/wire/agentcli"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// hookArg, as a program's first argument, runs it as an agent's hook.
const hookArg = protocol.ArgHook

// statusArg, as a program's first argument, runs it as an agent's status
// line.
const statusArg = protocol.ArgStatusLine

// HelperArgs are the first arguments with which HookMain runs the program as
// one of the helpers the daemon hands its agents (hooks, status lines, MCP
// servers, CLIs). Agents started by an older daemon may still run them on
// another program of the app, which must forward them here.
func HelperArgs() []string {
	return protocol.HelperArgs()
}

// hookProgram is this program, once HookMain has said it can be a hook.
var hookProgram string

// HookMain runs this program as an agent's hook when it was started as one,
// reporting true: main then returns. Called first in main, it also says the
// program can be one, so the daemons it runs give their agents a hook;
// without it they only watch the agents' open files.
func HookMain() bool {
	if zedhost.MaybeRunWorker() {
		return true
	}
	if len(os.Args) > 1 && os.Args[1] == protocol.ArgSSHBridgeCheck {
		return true
	}
	if len(os.Args) > 1 && os.Args[1] == protocol.ArgSSHBridge {
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "mako ssh-bridge: missing socket path")
			os.Exit(1)
		}
		if err := sshremote.ServeSocketMux(os.Stdin, os.Stdout, os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, "mako ssh-bridge:", err)
			os.Exit(1)
		}
		return true
	}
	if helper.Dispatch(os.Args[1:]) {
		return true
	}
	if exe, err := os.Executable(); err == nil {
		hookProgram = exe
	}
	return false
}

// hookLimit bounds what one hook may send.
const hookLimit = 1 << 20

// readHookMessage reads the one newline-terminated JSON message a hook client
// sends, newline included. A json.Decoder stops at the closing brace: a
// newline left unread is taken for the client's hang-up by the approval's
// disconnect watch, or is cut off by closing the connection while the client
// is still writing it.
func readHookMessage(r io.Reader) (hookMessage, error) {
	var msg hookMessage
	line, err := bufio.NewReader(io.LimitReader(r, hookLimit+4096)).ReadBytes('\n')
	if err != nil && (!errors.Is(err, io.EOF) || len(line) == 0) {
		return msg, err
	}
	return msg, json.Unmarshal(line, &msg)
}

// hookTokenDir is the folder, beside the hook socket, of the files that
// give each session its hook token, which the hooks, status lines and
// clipboard tools its programs run carry to the socket to be taken as its
// own. A file, only the user's to read, and not the session's environment:
// a process of the same user reads another's environment on macOS even in
// a sandbox, but a sandbox can hide the run directory but for the
// session's own file.
const hookTokenDir = "hook-tokens"

// tokenFileKey returns the fixed-length filename key for session's token file.
func tokenFileKey(session string) string {
	sum := sha256.Sum256([]byte(session))
	return hex.EncodeToString(sum[:16])
}

func ensureTokenDir(dir, subdir string) error {
	tokens := filepath.Join(dir, subdir)
	if err := os.MkdirAll(tokens, 0o700); err != nil {
		return err
	}
	return os.Chmod(tokens, 0o700)
}

// gcTokenDir removes token files in dir/subdir not belonging to keepSessionIDs.
// Passing nil removes all entries while keeping the directory intact.
func gcTokenDir(dir, subdir string, keepSessionIDs map[string]bool) error {
	if dir == "" {
		return nil
	}
	tokens := filepath.Join(dir, subdir)
	entries, err := os.ReadDir(tokens)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	keepKeys := make(map[string]bool, len(keepSessionIDs))
	for id, keep := range keepSessionIDs {
		if keep && id != "" {
			keepKeys[tokenFileKey(id)] = true
		}
	}
	for _, e := range entries {
		if !keepKeys[e.Name()] {
			_ = os.RemoveAll(filepath.Join(tokens, e.Name()))
		}
	}
	return nil
}

type sessionTokenEntry struct {
	token string
	ref   sessionstore.ExecRef
}

// sessionTokens stores per-session 256-bit random hex tokens in memory,
// optionally bound to a process-generation ExecRef so retired generations
// cannot authenticate.
type sessionTokens struct {
	mu     sync.Mutex
	tokens map[string]sessionTokenEntry
}

func newRandomToken() string {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf[:])
}

func (t *sessionTokens) getOrCreate(session string) string {
	if session == "" {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if entry, ok := t.tokens[session]; ok && entry.token != "" {
		return entry.token
	}
	tok := newRandomToken()
	if t.tokens == nil {
		t.tokens = map[string]sessionTokenEntry{}
	}
	t.tokens[session] = sessionTokenEntry{token: tok}
	return tok
}

func (t *sessionTokens) bindExec(session string, ref sessionstore.ExecRef) {
	if session == "" || ref.IsZero() {
		return
	}
	t.mu.Lock()
	if entry, ok := t.tokens[session]; ok && entry.token != "" {
		entry.ref = ref
		t.tokens[session] = entry
	}
	t.mu.Unlock()
}

// rotateForExec replaces an existing session's token with a fresh 256-bit
// secret bound to ref and returns the new token (or "" if the session has no
// issued token).
func (t *sessionTokens) rotateForExec(session string, ref sessionstore.ExecRef) string {
	if session == "" || ref.IsZero() {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	entry, ok := t.tokens[session]
	if !ok || entry.token == "" {
		return ""
	}
	entry.token = newRandomToken()
	entry.ref = ref
	t.tokens[session] = entry
	return entry.token
}

func (t *sessionTokens) match(session, token string) bool {
	if session == "" || token == "" {
		return false
	}
	t.mu.Lock()
	entry := t.tokens[session]
	t.mu.Unlock()
	if entry.token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(entry.token)) != 1 {
		return false
	}
	if !entry.ref.IsZero() && entry.ref.Check(sessionstore.ScopeBootstrap) != nil {
		return false
	}
	return true
}

func (t *sessionTokens) has(session string) bool {
	if session == "" {
		return false
	}
	t.mu.Lock()
	entry := t.tokens[session]
	t.mu.Unlock()
	return entry.token != ""
}

func (t *sessionTokens) delete(session string) {
	if session == "" {
		return
	}
	t.mu.Lock()
	delete(t.tokens, session)
	t.mu.Unlock()
}

// bindSessionTokensToExec binds a session's hook, live, and agent-MCP/CLI
// tokens to ref without changing the token strings already issued to the
// starting or reattached process.
func (d *Daemon) bindSessionTokensToExec(id string, ref sessionstore.ExecRef) {
	if id == "" || ref.IsZero() {
		return
	}
	d.hookTokens.bindExec(id, ref)
	d.liveTokens.bindExec(id, ref)
	d.projectAgents.bindExec(id, ref, false)
}

// rotateSessionTokensForExec rotates a session's hook, live, and agent-MCP/CLI
// tokens on disk and in memory when a replacement process starts (e.g.
// Session.Restart), preventing lingering processes from the previous generation
// from authenticating under the new generation.
func (d *Daemon) rotateSessionTokensForExec(id string, ref sessionstore.ExecRef) {
	if id == "" || ref.IsZero() {
		return
	}
	if tok := d.hookTokens.rotateForExec(id, ref); tok != "" && d.hookRun != "" {
		_ = writeTokenFile(hookTokenFile(d.hookRun, id), tok)
	}
	if tok := d.liveTokens.rotateForExec(id, ref); tok != "" && d.liveRun != "" {
		_ = writeTokenFile(liveTokenFile(d.liveRun, id), tok)
	}
	d.projectAgents.bindExec(id, ref, true)
}

// hookTokenFile is the file of session's hook token, for the hook socket
// in the folder run: named for the session, whatever its ID holds.
func hookTokenFile(run, session string) string {
	return filepath.Join(run, hookTokenDir, tokenFileKey(session))
}

// hookMessage is what a hook passes on: the session it runs in, its proof
// that it runs there, when it ran, and the agent's own input to it. Kind
// is statusArg for a status line's input, and "" for a hook's.
type hookMessage = agentcli.HookMessage

// hookToken returns session's 256-bit random hook token, generating and
// storing one if not yet issued.
func (d *Daemon) hookToken(session string) string {
	return d.hookTokens.getOrCreate(session)
}

// giveHookToken writes session's hook token to its file, for the hook
// socket in d.hookRun, before the session starts. The token stays the same
// until removed on close, so a session started again finds it.
func (d *Daemon) giveHookToken(session string) error {
	if d.hookRun == "" || session == "" {
		return nil
	}
	return writeTokenFile(hookTokenFile(d.hookRun, session), d.hookToken(session))
}

type oneShotHookScope struct {
	agent   string
	project string
}

func (d *Daemon) registerOneShotHook(runID, agentName, project string) {
	if runID == "" {
		return
	}
	d.oneShotHooksMu.Lock()
	if d.oneShotHooks == nil {
		d.oneShotHooks = map[string]oneShotHookScope{}
	}
	d.oneShotHooks[runID] = oneShotHookScope{agent: agentName, project: project}
	d.oneShotHooksMu.Unlock()
}

func (d *Daemon) unregisterOneShotHook(runID string) {
	if runID == "" {
		return
	}
	d.oneShotHooksMu.Lock()
	delete(d.oneShotHooks, runID)
	d.oneShotHooksMu.Unlock()
	d.removeHookToken(runID)
}

func (d *Daemon) lookupOneShotHook(runID string) (oneShotHookScope, bool) {
	if runID == "" {
		return oneShotHookScope{}, false
	}
	d.oneShotHooksMu.Lock()
	scope, ok := d.oneShotHooks[runID]
	d.oneShotHooksMu.Unlock()
	return scope, ok
}

// removeHookToken removes session's hook token from memory and disk, if present,
// and flushes any pending coalesced PreTool ActionAllow audit summaries.
func (d *Daemon) removeHookToken(session string) {
	d.hookTokens.delete(session)
	if d.preToolAudit != nil {
		for _, sum := range d.preToolAudit.DropSession(session) {
			detail := fmt.Sprintf("+%d coalesced on session close", sum.Suppressed)
			if sum.Detail != "" {
				detail = fmt.Sprintf("%s (+%d coalesced on session close)", sum.Detail, sum.Suppressed)
			}
			if err := policy.AppendAudit(d.dir, policy.AuditEntry{
				Session: sum.Session,
				Agent:   sum.Agent,
				Tool:    sum.Tool,
				Detail:  detail,
				Action:  policy.ActionAllow,
				RuleID:  sum.RuleID,
				Rule:    sum.RuleName,
			}); err != nil {
				d.log.Warn("policy: pre-tool allow summary not logged", "session", session, "err", err)
			}
		}
	}
	if d.hookRun != "" && session != "" {
		_ = os.Remove(hookTokenFile(d.hookRun, session))
	}
}

// hookProven reports whether msg carries its session's own token.
func (d *Daemon) hookProven(msg hookMessage) bool {
	return d.hookTokens.match(msg.Session, msg.Token)
}

// hookRefusalEvery is how often a refused hook connection is logged at
// most, so a process that keeps trying does not fill the log.
const hookRefusalEvery = time.Minute

// hookRefusals logs the hook connections refused, at most once every
// hookRefusalEvery, with how many went unlogged since the last.
type hookRefusals struct {
	mu       sync.Mutex
	last     time.Time
	unlogged int
}

func (r *hookRefusals) note(log *slog.Logger, msg hookMessage) {
	r.mu.Lock()
	now := time.Now()
	if !r.last.IsZero() && now.Sub(r.last) < hookRefusalEvery {
		r.unlogged++
		r.mu.Unlock()
		return
	}
	unlogged := r.unlogged
	r.last, r.unlogged = now, 0
	r.mu.Unlock()
	why := "wrong token"
	if msg.Token == "" {
		why = "no token"
	}
	// What the sender chose goes to the log only in part.
	log.Warn("hooks: refused a connection without its session's token",
		"session", clipped(msg.Session), "kind", clipped(msg.Kind), "why", why, "unlogged", unlogged)
}

// clipped is s, cut short when it is long.
func clipped(s string) string {
	const most = 64
	if len(s) <= most {
		return s
	}
	return strings.ToValidUTF8(s[:most], "") + "..."
}

// hookReply answers a hook that asks for an approval: allow or deny, or ""
// to leave the question to the agent's own prompt.
type hookReply = agentcli.HookReply

func (d *Daemon) bindHookTokenDir(dir string) error {
	if err := ensureTokenDir(dir, hookTokenDir); err != nil {
		return err
	}
	d.hookRun = dir
	return nil
}

// listenHooks serves the hook socket in dir until ctx ends, setting
// hookCommand once it listens; Run calls it before it serves any session.
// The socket sits in the private run directory, so only this user's
// processes reach it; of those, serveHook takes a connection only as the
// session whose token it carries.
func (d *Daemon) listenHooks(ctx context.Context, dir string) {
	if d.hookBinary == "" {
		return
	}
	ln, path, err := listenUnix(dir, "hooks.sock")
	if err != nil {
		d.log.Warn("hooks: not listening", "err", err)
		return
	}
	context.AfterFunc(ctx, func() { _ = ln.Close() })
	if err := d.bindHookTokenDir(dir); err != nil {
		d.log.Warn("hooks: no folder for the sessions' tokens", "err", err)
		_ = ln.Close()
		return
	}
	d.hookCommand = agentspec.CommandLine([]string{d.hookBinary, hookArg, path})
	d.statusCommand = agentspec.CommandLine([]string{d.hookBinary, statusArg, path})
	if d.clipTools, err = writeClipTools(dir, d.hookBinary, path); err != nil {
		d.log.Warn("hooks: no clipboard tools", "err", err)
	}
	if err := writeCloudTool(d.dir, d.hookBinary); err != nil {
		d.log.Warn("hooks: no program for cloud sessions", "err", err)
	}
	go accept.Loop(ctx, ln, d.log, func(conn net.Conn) { go d.serveHook(ctx, conn) })
}

// listenUnix listens on the socket name in dir, the private run
// directory, made if it is not there, in place of one a daemon that did
// not stop cleanly left.
func listenUnix(dir, name string) (net.Listener, string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", err
	}
	path := filepath.Join(dir, name)
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, path, err
	}
	return transport.OwnListener(ln, path), path, nil
}

func (d *Daemon) serveHook(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	served := time.Now()
	_ = conn.SetDeadline(served.Add(2 * time.Second))
	msg, err := readHookMessage(conn)
	if err != nil {
		return
	}
	writePreToolReply := func(reply hookReply) {
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_ = json.NewEncoder(conn).Encode(reply)
	}
	var asked *agent.Event // the question the call asks the user, if it does
	handlePreToolDriver := func(sessionID string, knownSession bool, agentName, project string, hooks agent.Hooks, preTool agent.PreToolHooks) bool {
		ev, ok := hooks.Event(msg.Input)
		if !ok {
			if isPreToolPayload(msg.Input) {
				reason := "Blocked by Mako fail-closed policy: malformed tool payload"
				writePreToolReply(hookReply{
					Decision: protocol.DecisionDeny,
					Message:  reason,
					Output:   preTool.PreToolFallbackReply(reason),
				})
			} else {
				writePreToolReply(hookReply{Output: preTool.PreToolPassReply()})
			}
			return true
		}
		if ev.Kind == agent.PreTool {
			if kind := d.servePreToolHook(conn, sessionID, knownSession, agentName, project, preTool, ev); kind == protocol.ToolQuestion {
				asked = &ev
			}
			return true
		}
		return false
	}

	s, hasSess := d.sessions.get(msg.Session)
	osScope, hasOneShot := d.lookupOneShotHook(msg.Session)
	knownSession := hasSess || hasOneShot || d.hookTokens.has(msg.Session)

	// Any process of the user's reaches the socket: only one of the
	// session's own, given its token, speaks for it.
	if !d.hookProven(msg) {
		// If msg.Session is unknown/closed on a live daemon (e.g. a stale
		// MAKO_SESSION env var from a long-closed session), evaluate global
		// rules for msg.Agent with empty project and write an explicit
		// HookReply rather than closing with silent EOF.
		if !knownSession && msg.Session != "" && msg.Kind == "" {
			if agentName, hooks, preTool := preToolDriverFor(msg.Agent, msg.Input); preTool != nil {
				if !handlePreToolDriver(msg.Session, false, agentName, "", hooks, preTool) {
					writePreToolReply(hookReply{Output: preTool.PreToolPassReply()})
				}
				return
			}
		}
		d.hookRefusals.note(d.log, msg)
		return
	}
	if !hasSess {
		if hasOneShot && msg.Kind == "" {
			agentName := cmp.Or(msg.Agent, osScope.agent)
			if hooks, ok := agentreg.As[agent.Hooks](agentName); ok {
				if preTool, hasPreTool := hooks.(agent.PreToolHooks); hasPreTool {
					if !handlePreToolDriver(msg.Session, true, agentName, osScope.project, hooks, preTool) {
						writePreToolReply(hookReply{Output: preTool.PreToolPassReply()})
					}
					return
				}
			}
		}
		if msg.Kind == "" {
			if agentName, hooks, preTool := preToolDriverFor(msg.Agent, msg.Input); preTool != nil {
				if !handlePreToolDriver(msg.Session, true, agentName, "", hooks, preTool) {
					writePreToolReply(hookReply{Output: preTool.PreToolPassReply()})
				}
			}
		}
		return
	}
	if msg.Kind == clipArg {
		var text string
		if json.Unmarshal(msg.Input, &text) == nil && text != "" {
			s.Copy(text)
		}
		return
	}
	if msg.Kind == protocol.ArgAgentOpen {
		d.serveHookOpen(ctx, conn, s, msg.Input)
		return
	}
	name := s.Agent()
	if msg.Kind == statusArg {
		var statusEv agent.Event
		var hasStatusEv bool
		var u *protocol.Usage
		var hasUsage bool
		if line, ok := agentreg.As[agent.StatusLine](name); ok {
			if line.IsSubAgentStatus(msg.Input) {
				return
			}
			statusEv, hasStatusEv = line.StatusHookEvent(msg.Input)
			u = line.Status(msg.Input)
			hasUsage = true
			// Some agents' statusLine reports cycle_mode ("auto", "accept-edits", "plan")
			// even when a YOLO CLI flag is active for the session.
			// Surface "bypassPermissions" unless the session is explicitly in plan mode.
			if detector, ok := agentreg.As[agent.YoloArgsDetector](name); ok && detector.HasYoloFlag(s.Command()) {
				mode := u.GetPermissionMode()
				if mode != "plan" && (mode != "" || s.Reported().GetPermissionMode() != "plan") {
					if u == nil {
						u = &protocol.Usage{}
					}
					u.PermissionMode = "bypassPermissions"
				}
			}
		}
		var validPath string
		if hasStatusEv && statusEv.SessionID != "" {
			var valid bool
			validPath, valid = d.validatedConvLog(s, statusEv.SessionID, statusEv.Transcript)
			if !valid {
				d.log.Warn("statusline: conversation report dropped", "session", msg.Session,
					"err", fmt.Sprintf("%s is not where %s keeps conversation %q", statusEv.Transcript, name, statusEv.SessionID))
				return
			}
			statusEv.Transcript = validPath
		}

		var pendingToCheckpoint *pendingSwitch
		d.conversations.binding.Lock()
		statusID, statusSeq, convSeq, tracked := d.conversations.statusWatermark(s)
		if tracked && msg.Seq > 0 && msg.Seq <= statusSeq {
			d.conversations.binding.Unlock()
			return
		}
		if hasStatusEv && statusEv.SessionID != "" {
			curID := s.Info().GetConversationId()
			if tracked && statusEv.SessionID != curID && msg.Seq > 0 && msg.Seq <= convSeq {
				d.conversations.binding.Unlock()
				return
			}
			if _, hasSubFilter := agentreg.As[agent.SubAgentHooks](name); hasSubFilter {
				switch d.classifyConversation(s, statusEv.SessionID, validPath) {
				case agent.ConversationSubAgent:
					d.conversations.binding.Unlock()
					return
				case agent.ConversationUnknown:
					d.conversations.deferCandidate(s, msg.Seq, statusEv.SessionID, validPath, statusEv, true, u)
					d.conversations.binding.Unlock()
					return
				}
			}
			pendingToCheckpoint = d.conversations.peekPending(s, statusEv.SessionID)
			if statusEv.SessionID != curID || s.TranscriptPath() == "" {
				candInfo := s.Info()
				candInfo.ConversationId = statusEv.SessionID
				written := transcript.Verify(candInfo, validPath) == nil
				if bind, ok := d.conversations.report(s, msg.Seq, validPath, written); ok {
					if err := d.bindConversation(s, statusEv.SessionID, bind); err != nil {
						d.log.Warn("statusline: conversation report dropped", "session", msg.Session, "err", err)
						d.conversations.binding.Unlock()
						return
					}
				}
			}
			if pendingToCheckpoint != nil {
				d.conversations.deletePending(s, statusEv.SessionID, pendingToCheckpoint.seq)
			}
			d.conversations.commitStatusPin(s, statusEv.SessionID, msg.Seq)
			if hasUsage {
				s.Report(u)
			}
			if pendingToCheckpoint != nil {
				d.applyPendingLifecycleLocked(s, curID, pendingToCheckpoint)
			}
			d.applyStatusEventLocked(s, statusEv.Kind, statusEv.Background, msg.Seq)
			d.conversations.binding.Unlock()
			if pendingToCheckpoint != nil && pendingToCheckpoint.promptedSeq > 0 && !(statusEv.Kind == agent.Idle && msg.Seq > pendingToCheckpoint.promptedSeq) {
				d.checkpointTurn(ctx, s, pendingToCheckpoint.promptedSeq, pendingToCheckpoint.promptedEv)
			}
			return
		}
		if tracked {
			d.conversations.commitStatusPin(s, statusID, msg.Seq)
		}
		if hasUsage {
			s.Report(u)
		}
		if hasStatusEv {
			d.applyStatusEventLocked(s, statusEv.Kind, statusEv.Background, msg.Seq)
		}
		d.conversations.binding.Unlock()
		return
	}
	// Resolve PreToolHooks using cmp.Or(msg.Agent, s.Agent()) so an agent
	// running manually inside a Mako shell/claude/codex session still gets
	// evaluated cleanly against s.Info().GetProject() without mutating s's UI.
	hookAgent := cmp.Or(msg.Agent, name)
	if hookHooks, ok := agentreg.As[agent.Hooks](hookAgent); ok {
		if preTool, hasPreTool := hookHooks.(agent.PreToolHooks); hasPreTool {
			if handlePreToolDriver(s.ID(), true, hookAgent, s.Info().GetProject(), hookHooks, preTool) {
				if asked != nil && hookAgent == name && d.ofForeground(s, *asked) {
					s.ReportQuestion(asked.CallID, msg.Seq)
				}
				return
			}
			if msg.Agent != "" && msg.Agent != name {
				writePreToolReply(hookReply{Output: preTool.PreToolPassReply()})
				return
			}
		}
	}
	if msg.External {
		if name == agentspec.ShellName && msg.Agent != "" {
			d.serveExternalShellHook(ctx, s, msg)
		}
		return
	}
	if msg.Agent != "" && msg.Agent != name {
		return
	}
	if msg.Agent == "" && isExplicitPreToolEvent(msg.Input) {
		if agentName, hookHooks, preTool := preToolDriverFor("", msg.Input); preTool != nil {
			if !handlePreToolDriver(s.ID(), true, agentName, s.Info().GetProject(), hookHooks, preTool) {
				writePreToolReply(hookReply{Output: preTool.PreToolPassReply()})
			}
			return
		}
	}
	hooks, ok := agentreg.As[agent.Hooks](name)
	if !ok {
		return
	}
	ev, ok := hooks.Event(msg.Input)
	if !ok {
		return
	}
	if _, hasSubFilter := agentreg.As[agent.SubAgentHooks](name); hasSubFilter && ev.SessionID != "" {
		validPath, validLog := d.validatedConvLog(s, ev.SessionID, ev.Transcript)
		if ev.Transcript != "" && !validLog {
			d.log.Warn("hooks: report dropped", "session", msg.Session,
				"err", fmt.Sprintf("%s is not where %s keeps conversation %q", ev.Transcript, name, ev.SessionID))
			return
		}
		if validLog {
			ev.Transcript = validPath
		}
		var confirmedPending *pendingSwitch
		d.conversations.binding.Lock()
		role := d.classifyConversation(s, ev.SessionID, validPath)
		if role == agent.ConversationSubAgent {
			curParent := s.Info().GetConversationId()
			d.conversations.binding.Unlock()
			if ev.Kind == agent.Started || (ev.Kind == agent.Stopped && !ev.Background) {
				s.ReportSubagent(curParent, ev.SessionID, ev.Kind == agent.Started, msg.Seq)
			}
			return
		}
		statusID, statusSeq := d.conversations.statusPin(s)
		pinnedElsewhere := statusID != "" && ev.SessionID != statusID
		if role == agent.ConversationUnknown || pinnedElsewhere {
			if validLog && (ev.Kind == agent.Started || ev.Kind == agent.Prompted) {
				if !pinnedElsewhere || msg.Seq > statusSeq {
					d.conversations.deferCandidate(s, msg.Seq, ev.SessionID, validPath, ev, false, nil)
				}
			}
			d.conversations.binding.Unlock()
			if ev.Kind == agent.Started && msg.Inject && (!pinnedElsewhere || msg.Seq > statusSeq) {
				d.replySessionStartInstructions(ctx, conn, s, name, msg)
			}
			// Turn-1 Stop(ERROR) may arrive before the agent creates or flushes
			// its transcript file; surface the Idle status and AuthError rather
			// than dropping it silently.
			if role == agent.ConversationUnknown && !pinnedElsewhere && ev.Kind == agent.Idle && ev.AuthError != nil {
				d.turns.end(s.ID(), msg.Seq)
				d.live.clearSuggestion(msg.Session)
				s.ReportStatus(protocol.AgentIdle, msg.Seq)
				s.ReportAuthError(enrichAuthError(name, d.sessionAuthEnv(s), ev.AuthError), msg.Seq)
			}
			return
		}
		if p := d.conversations.takePending(s, ev.SessionID); p != nil {
			prevConvID := s.Info().GetConversationId()
			if prevConvID != ev.SessionID || s.TranscriptPath() == "" {
				if bind, ok := d.conversations.report(s, p.seq, p.path, true); ok {
					if err := d.bindConversation(s, ev.SessionID, bind); err != nil {
						d.log.Warn("save conversation", "session", s.ID(), "err", err)
					}
				}
			}
			d.applyPendingLifecycleLocked(s, prevConvID, p)
			confirmedPending = p
		}
		d.conversations.binding.Unlock()
		if confirmedPending != nil && confirmedPending.promptedSeq > 0 && !(ev.Kind == agent.Stopped || ev.Kind == agent.Ended || ev.Kind == agent.Idle) {
			d.checkpointTurn(ctx, s, confirmedPending.promptedSeq, confirmedPending.promptedEv)
		}
	} else if statusID, _ := d.conversations.statusPin(s); statusID != "" && ev.SessionID != "" && ev.SessionID != statusID {
		return
	}
	if ev.Kind == agent.Interrupted && d.mods.tookOver(s.ID(), msg.Seq) {
		return // a prompt that waited runs already
	}
	switch ev.Kind {
	case agent.Started, agent.Ended, agent.Idle, agent.Interrupted:
		d.turns.end(s.ID(), msg.Seq)
	}
	switch ev.Kind {
	case agent.Started:
		if !s.ReportConversationStart(msg.Seq) {
			return
		}
		if msg.Inject {
			d.replySessionStartInstructions(ctx, conn, s, name, msg)
		}
		s.ClearAuthError(msg.Seq)
		if err := d.reportConversation(s, msg.Seq, ev); err != nil {
			d.log.Warn("hooks: report dropped", "session", msg.Session, "err", err)
		}
	case agent.ToolDone:
		if ev.CallID != "" {
			s.ReportAnswered(ev.CallID)
		}
		s.ReportToolDone(msg.Seq)
	case agent.Prompted:
		// Last, once the turn has its checkpoint.
		defer d.offerMessages(conn, s, msg, ev, served)
		if d.turns.resumes(s.ID(), ev.Prompt) {
			ev.Prompt = ""
		}
		d.maybeAutoNameSessionFromPrompt(ctx, s, ev.Prompt)
		s.ReportTold(ev.Prompt, time.Unix(0, msg.Seq))
		if !s.ReportPrompt(d.unaskedMessages(s.ID(), ev.Prompt), msg.Seq) {
			// Codex app-server turn/started or agy statusLine heartbeats can
			// advance statusSeq in-process before the external prompt hook
			// connects. Still capture the turn checkpoint if the session is
			// actively working rather than exited or from a stale ended turn.
			if info := s.Info(); info.GetState() != protocol.StateExited && info.GetStatus() == protocol.AgentWorking {
				d.checkpointTurn(ctx, s, msg.Seq, ev)
			}
			return
		}
		// Only a prompt of this turn makes the suggestion stale, not a
		// late hook of an earlier one.
		d.live.clearSuggestion(msg.Session)
		// A conversation whose start went unheard, as a resumed one's may,
		// is told by its prompts.
		if ev.SessionID != "" && ev.SessionID != s.Info().GetConversationId() {
			if err := d.reportConversation(s, msg.Seq, ev); err != nil {
				d.log.Warn("hooks: report dropped", "session", msg.Session, "err", err)
			}
			s.ReportTold(ev.Prompt, time.Unix(0, msg.Seq)) // which the one before took along
		}
		// Last, as the hook waits for it: the turn waits on the hook.
		d.checkpointTurn(ctx, s, msg.Seq, ev)
	case agent.Compacting:
		s.ReportToolStatus(protocol.AgentCompacting, msg.Seq)
	case agent.Waiting:
		// Claude says it waits a few seconds into the approval its hook
		// still holds, its own dialog shown beside it: the approval, which
		// waits already, stands.
		s.ReportToolStatus(protocol.AgentWaiting, msg.Seq)
	case agent.Stopped:
		// Messages waiting have the turn go on, if the agent takes them.
		offered := d.offerMessages(conn, s, msg, ev, served)
		d.turnEnded(s, msg.Seq, ev.Background || offered)
	case agent.Interrupted:
		s.ReportStatus(protocol.AgentIdle, msg.Seq)
	case agent.Ended, agent.Idle:
		if ev.Kind == agent.Ended || ev.AuthError != nil {
			d.live.clearSuggestion(msg.Session)
		}
		ended := false
		if ev.Kind == agent.Ended {
			ended = s.ReportSessionEnd(msg.Seq)
		} else {
			s.ReportStatus(protocol.AgentIdle, msg.Seq)
		}
		if ev.AuthError != nil {
			s.ReportAuthError(enrichAuthError(name, d.sessionAuthEnv(s), ev.AuthError), msg.Seq)
		}
		if ended {
			d.sessionEndHooks(s)
		}
	case agent.ChildStarted, agent.ChildStopped:
		s.ReportSubagent(ev.SessionID, ev.AgentID, ev.Kind == agent.ChildStarted, msg.Seq)
	case agent.Approval:
		// Evaluate cross-agent Mako permission policy rules before holding the
		// approval for user interaction.
		// The call reads as its kind does, as approvals.ask reads it: a
		// call with no arguments still has the kind its name gives, so a
		// question or a plan is never decided for the user.
		kind, canon := "", agent.Fields(ev.Input)
		if tools, ok := agentreg.As[agent.Tools](name); ok {
			var read map[string]any
			if kind, read = tools.Tool(ev.Tool, ev.Input); read != nil {
				canon = read
			}
		}
		// Rules read the whole call; the detail, cut to a line, is only
		// what the audit log shows of it.
		call := policy.Call{Agent: name, Tool: ev.Tool, Kind: kind, Input: canon, Dir: s.Info().GetProject()}
		dec, err := policy.Evaluate(d.dir, s.Info().GetProject(), call)
		if err != nil {
			// Rules that cannot be read allow nothing: the user is asked.
			d.log.Warn("policy: rules unreadable, so none allows a call", "session", msg.Session, "err", err)
		}
		if dec.Matched {
			reply := hookReply{Decision: string(dec.Action), Message: dec.Reason}
			if len(reply.Output) == 0 {
				reply.Output = hooks.Reply(reply.Decision, reply.Message)
			}
			if err := policy.AppendAudit(d.dir, policy.AuditEntry{
				Session: msg.Session,
				Agent:   name,
				Tool:    ev.Tool,
				Detail:  agent.Detail(kind, canon),
				Action:  dec.Action,
				RuleID:  dec.Rule.ID,
				Rule:    dec.Rule.Name,
			}); err != nil {
				d.log.Warn("policy: decision not logged", "session", msg.Session, "err", err)
			}
			// Decided, the call runs or is refused and the agent works on,
			// as after an answer in the window. A request the window holds
			// for another call stands.
			s.ReportToolStatus(protocol.AgentWorking, msg.Seq)
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			_ = json.NewEncoder(conn).Encode(reply)
			return
		}
		if !s.ReportStatus(protocol.AgentWaiting, msg.Seq) {
			return
		}
		_ = conn.SetDeadline(time.Time{})
		// The agent gives up on its hook when the approval is answered in
		// its terminal, it is interrupted or the hook times out: the hook
		// exits, its end of the connection closes, and the approval is
		// withdrawn from the window with it.
		asking, withdraw := context.WithCancel(ctx)
		defer withdraw()
		go func() {
			_, _ = conn.Read(make([]byte, 1))
			withdraw()
		}()
		reply := d.approvals.ask(asking, s, name, ev, msg.Seq)
		if reply.Decision != "" && len(reply.Output) == 0 {
			reply.Output = hooks.Reply(reply.Decision, reply.Message)
		}
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_ = json.NewEncoder(conn).Encode(reply)
	}
}

// hookBinarySupportsPreTool probes d.hookBinary once (cached by resolved
// binary path, mtime, size, and content digest via ProbeCache) to verify it
// supports PreTool --reply / --fallback-b64 / --agent flags.
func (d *Daemon) hookBinarySupportsPreTool(ctx context.Context) agent.ProbeResult {
	bin := strings.TrimSpace(d.hookBinary)
	if bin == "" {
		return agent.ProbeResult{
			ID:     "hook_binary_pretool",
			Status: agent.SupportedFalse,
			Detail: "hook binary is not configured",
		}
	}
	return d.probes.ProbeCommand(ctx, "hook_binary_pretool", agent.ProbeRequest{Program: bin}, []string{hookArg, helper.PreToolProbeFlag}, 2*time.Second, func(out agent.ProbeOutput) agent.ProbeResult {
		if out.StartOrTimeout() {
			return agent.ProbeResult{Status: agent.SupportedUnknown, Detail: out.Err.Error()}
		}
		if out.Err != nil {
			if agent.IndicatesUnsupportedCLI(out.Combined()) {
				return agent.ProbeResult{
					Status: agent.SupportedFalse,
					Detail: fmt.Sprintf("hook helper rejected %s (%v)", helper.PreToolProbeFlag, out.Err),
				}
			}
			return agent.ProbeResult{
				Status: agent.SupportedUnknown,
				Detail: fmt.Sprintf("hook helper probe failed unexpectedly (%v)", out.Err),
			}
		}
		got := strings.TrimSpace(out.Stdout)
		if got == helper.PreToolProbeReply {
			return agent.ProbeResult{Status: agent.SupportedTrue}
		}
		if got == "" {
			return agent.ProbeResult{
				Status: agent.SupportedFalse,
				Detail: fmt.Sprintf("hook helper lacks PreTool support (expected %q, got empty output)", helper.PreToolProbeReply),
			}
		}
		return agent.ProbeResult{
			Status: agent.SupportedFalse,
			Detail: fmt.Sprintf("hook helper lacks PreTool support (expected %q, got %q)", helper.PreToolProbeReply, clipped(got)),
		}
	})
}

func probeFailureReason(subject string, res agent.ProbeResult) string {
	detail := strings.TrimSpace(res.Detail)
	switch res.Status {
	case agent.SupportedUnknown:
		if detail != "" {
			return fmt.Sprintf("%s probe inconclusive/timed out (%s)", subject, detail)
		}
		return fmt.Sprintf("%s probe inconclusive/timed out", subject)
	default:
		if detail != "" {
			return fmt.Sprintf("%s unsupported (%s)", subject, detail)
		}
		return fmt.Sprintf("%s unsupported", subject)
	}
}

// attachHooksWithPreToolGate attaches hooks for driver and evaluates one
// unified fail-closed gate for every PreToolHooks driver across missing hook
// listeners, unsupported or inconclusive agent/helper probes, and WithHooks
// write failures. It reports whether hooks were actually attached.
func (d *Daemon) attachHooksWithPreToolGate(ctx context.Context, agentName, project string, launch *agent.Launch, driver agent.Driver, includeStatus bool) (bool, error) {
	hooks, ok := driver.(agent.Hooks)
	if !ok {
		return false, nil
	}
	_, isPreTool := hooks.(agent.PreToolHooks)
	hooksAttached := false
	var reason string

	if d.hookCommand == "" || d.hookRun == "" {
		reason = "hook listener is not active"
	} else {
		hookRes := d.probeHookSupport(ctx, launch.Command, launch.Env, driver)
		if !hookRes.Status.Supported() {
			d.log.Warn("hooks: agent hook support probe did not pass",
				"agent", agentName,
				"probe", hookRes.ID,
				"status", hookRes.Status.String(),
				"detail", hookRes.Detail,
			)
			reason = probeFailureReason("agent hooks", hookRes)
		} else if isPreTool {
			if binRes := d.hookBinarySupportsPreTool(ctx); !binRes.Status.Supported() {
				d.log.Warn("hooks: hook helper PreTool probe did not pass",
					"agent", agentName,
					"probe", binRes.ID,
					"status", binRes.Status.String(),
					"detail", binRes.Detail,
				)
				reason = probeFailureReason("hook helper PreTool support", binRes)
			}
		}
	}
	if reason == "" {
		status := ""
		if includeStatus {
			if _, ok := driver.(agent.StatusLine); ok && d.statusCommand != "" {
				status = d.statusCommand + " " + agentspec.CommandLine([]string{agentName})
			}
		}
		run, err := d.runDir()
		if err != nil {
			d.log.Warn("hooks: no directory for the agent's files", "err", err)
		}
		if hooks.WithHooks(launch, d.hookCommand, status, run) {
			hooksAttached = true
			d.attachInterruptHook(ctx, agentName, launch, driver)
		} else {
			reason = "failed to install hooks"
			d.log.Warn("hooks: could not attach agent hooks; check config file permissions", "agent", agentName)
		}
	}

	if isPreTool && !hooksAttached {
		return false, d.checkPreToolGateFailure(agentName, project, reason)
	}
	return hooksAttached, nil
}

// attachInterruptHook has launch's agent say when a turn is cut short, where
// its version is known to take the hook: the screen tells of it otherwise,
// once it has stood still a while.
func (d *Daemon) attachInterruptHook(ctx context.Context, agentName string, launch *agent.Launch, driver agent.Driver) {
	hooks, ok := driver.(agent.InterruptHooks)
	if !ok || len(launch.Command) == 0 {
		return
	}
	res := d.probes.ProbeDriver(ctx, driver, agent.ProbeInterruptHook, agent.ProbeRequest{
		Program: launch.Command[0],
		Env:     agent.SanitizeEnvMap(launch.Env),
	})
	if res.Status.Supported() && !hooks.WithInterruptHook(launch, d.hookCommand) {
		d.log.Warn("hooks: could not attach the interrupt hook", "agent", agentName)
	}
}

func (d *Daemon) checkPreToolGateFailure(agentName, project, why string) error {
	if why == "" {
		why = "failed to install hooks"
	}
	hasDeny, err := policy.HasActiveDenyRules(d.dir, project, agentName)
	if err != nil {
		return fmt.Errorf("cannot start %s: %s while policy rules could not be read (%v)", agentName, why, err)
	}
	if hasDeny {
		return fmt.Errorf("cannot start %s: %s required by active deny policy", agentName, why)
	}
	return nil
}

// checkHookInstallFailure enforces Fail-Closed session launch for PreToolHooks
// drivers (such as agy) when active ActionDeny policy rules apply to the
// session or policy files cannot be read, and WithHooks failed to install hooks.
func (d *Daemon) checkHookInstallFailure(agentName, project string, hooks agent.Hooks) error {
	if _, ok := hooks.(agent.PreToolHooks); !ok {
		return nil
	}
	return d.checkPreToolGateFailure(agentName, project, "failed to install hooks")
}

func preToolDriverFor(agentName string, input json.RawMessage) (string, agent.Hooks, agent.PreToolHooks) {
	if agentName != "" {
		if hooks, ok := agentreg.As[agent.Hooks](agentName); ok {
			if preTool, ok := hooks.(agent.PreToolHooks); ok {
				return agentName, hooks, preTool
			}
		}
		return "", nil, nil
	}
	if !isExplicitPreToolEvent(input) {
		return "", nil, nil
	}
	for _, drv := range agentreg.All() {
		hooks, ok := drv.(agent.Hooks)
		if !ok {
			continue
		}
		preTool, ok := hooks.(agent.PreToolHooks)
		if !ok {
			continue
		}
		if ev, ok := hooks.Event(input); ok && ev.Kind == agent.PreTool {
			return drv.Info().Name, hooks, preTool
		}
	}
	return "", nil, nil
}

func isExplicitPreToolEvent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return false
	}
	var h struct {
		Event      string `json:"hook_event_name"`
		CamelEvent string `json:"hookEventName"`
	}
	if json.Unmarshal(trimmed, &h) != nil {
		return false
	}
	return h.Event == "PreToolUse" || h.CamelEvent == "PreToolUse"
}

func isPreToolPayload(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return true
	}
	var h struct {
		Event      string `json:"hook_event_name"`
		CamelEvent string `json:"hookEventName"`
	}
	if json.Unmarshal(trimmed, &h) != nil {
		return true
	}
	return h.Event == "PreToolUse" || h.CamelEvent == "PreToolUse"
}

// servePreToolHook synchronously evaluates Mako policy rules for a PreTool
// hook call and ALWAYS writes an explicit HookReply on conn (never silent EOF)
// without modifying parent UI state or conversation binding. Policy file
// discovery is strictly pinned to the trusted project root, while ev.Cwd is
// passed only via Call.WorkDir for relative-path resolution and project-bounds
// checks. It returns the kind of a call it leaves to the agent, "" for one it
// decides or the agent's tools give none.
func (d *Daemon) servePreToolHook(conn net.Conn, sessionID string, knownSession bool, name, project string, preTool agent.PreToolHooks, ev agent.Event) (passed string) {
	writeReply := func(reply hookReply) {
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_ = json.NewEncoder(conn).Encode(reply)
	}
	if preTool == nil {
		writeReply(hookReply{})
		return ""
	}
	trimmedArgs := bytes.TrimSpace(ev.Input)
	argsInvalid := len(trimmedArgs) > 0 && !bytes.Equal(trimmedArgs, []byte("null")) && agent.Fields(trimmedArgs) == nil
	if strings.TrimSpace(ev.Tool) == "" || argsInvalid {
		reason := "Blocked by Mako fail-closed policy: malformed tool payload"
		writeReply(hookReply{
			Decision: protocol.DecisionDeny,
			Message:  reason,
			Output:   preTool.PreToolFallbackReply(reason),
		})
		return ""
	}
	if invalidReason := strings.TrimSpace(preTool.ValidatePreTool(ev.Tool, ev.Input)); invalidReason != "" {
		reason := "Blocked by Mako fail-closed policy: " + invalidReason
		writeReply(hookReply{
			Decision: protocol.DecisionDeny,
			Message:  reason,
			Output:   preTool.PreToolFallbackReply(reason),
		})
		return ""
	}

	kind, canon := "", agent.Fields(ev.Input)
	if tools, ok := agentreg.As[agent.Tools](name); ok {
		var read map[string]any
		if kind, read = tools.Tool(ev.Tool, ev.Input); read != nil {
			canon = read
		}
	}

	call := policy.Call{
		Agent:   name,
		Tool:    ev.Tool,
		Kind:    kind,
		Input:   canon,
		Dir:     project,
		WorkDir: ev.Cwd,
	}
	dec, evalErr := policy.Evaluate(d.dir, project, call)
	verdict := policy.DecidePreTool(dec, evalErr, policy.IsInteractive(kind))
	if verdict == policy.VerdictAllow && preTool.LeavesSandbox(ev.Tool, ev.Input) {
		verdict = policy.VerdictPass
	}

	switch verdict {
	case policy.VerdictDeny:
		if err := policy.AppendAudit(d.dir, policy.AuditEntry{
			Session: sessionID,
			Agent:   name,
			Tool:    ev.Tool,
			Detail:  agent.Detail(kind, canon),
			Action:  policy.ActionDeny,
			RuleID:  dec.Rule.ID,
			Rule:    dec.Rule.Name,
		}); err != nil {
			d.log.Warn("policy: pre-tool deny decision not logged", "session", sessionID, "err", err)
		}
		writeReply(hookReply{
			Decision: protocol.DecisionDeny,
			Message:  dec.Reason,
			Output:   preTool.PreToolReply(protocol.DecisionDeny, dec.Reason),
		})
	case policy.VerdictAllow:
		detail := agent.Detail(kind, canon)
		// Unknown/closed sessions never trigger removeHookToken -> DropSession,
		// so coalesce them under a fixed empty session key rather than keying
		// d.preToolAudit.entries on arbitrary caller-supplied msg.Session IDs.
		coalesceSession := sessionID
		if !knownSession {
			coalesceSession = ""
		}
		if logNow, suppressed := d.preToolAudit.RecordMeta(coalesceSession, dec.Rule.ID, dec.Rule.Name, name, ev.Tool, detail, time.Now()); logNow {
			if suppressed > 0 {
				if detail != "" {
					detail = fmt.Sprintf("%s (+%d coalesced)", detail, suppressed)
				} else {
					detail = fmt.Sprintf("+%d coalesced", suppressed)
				}
			}
			if err := policy.AppendAudit(d.dir, policy.AuditEntry{
				Session: sessionID,
				Agent:   name,
				Tool:    ev.Tool,
				Detail:  detail,
				Action:  policy.ActionAllow,
				RuleID:  dec.Rule.ID,
				Rule:    dec.Rule.Name,
			}); err != nil {
				d.log.Warn("policy: pre-tool allow decision not logged", "session", sessionID, "err", err)
			}
		}
		writeReply(hookReply{
			Decision: protocol.DecisionAllow,
			Output:   preTool.PreToolReply(protocol.DecisionAllow, ""),
		})
	case policy.VerdictFallback:
		d.log.Warn("policy: pre-tool rules unreadable, failing closed", "session", sessionID, "tool", ev.Tool, "err", evalErr)
		reason := "Blocked by Mako fail-closed policy: rules could not be evaluated"
		writeReply(hookReply{
			Decision: protocol.DecisionDeny,
			Message:  reason,
			Output:   preTool.PreToolFallbackReply(reason),
		})
	default:
		writeReply(hookReply{Output: preTool.PreToolPassReply()})
		return kind
	}
	return ""
}

// ofForeground reports whether ev is of the conversation the user sees in s,
// not of a subagent's, whose hooks run with the same environment.
func (d *Daemon) ofForeground(s *session.Session, ev agent.Event) bool {
	path, ok := d.validatedConvLog(s, ev.SessionID, ev.Transcript)
	if !ok {
		return false
	}
	d.conversations.binding.Lock()
	defer d.conversations.binding.Unlock()
	pinned, _ := d.conversations.statusPin(s)
	return (pinned == "" || pinned == ev.SessionID) && d.classifyConversation(s, ev.SessionID, path) == agent.ConversationForeground
}

// serveExternalShellHook handles lifecycle and prompt events reported by a
// `mako skill setup` external agent hook running inside a plain Mako shell
// session, updating status and opt-in automatic session naming without
// mutating native agent conversation bindings.
func (d *Daemon) serveExternalShellHook(ctx context.Context, s *session.Session, msg hookMessage) {
	hooks, ok := agentreg.As[agent.Hooks](msg.Agent)
	if !ok {
		return
	}
	ev, ok := hooks.Event(msg.Input)
	if !ok {
		return
	}
	switch ev.Kind {
	case agent.Started:
		if s.ReportConversationStart(msg.Seq) {
			s.ClearAuthError(msg.Seq)
		}
	case agent.Prompted:
		d.maybeAutoNameSessionFromPrompt(ctx, s, ev.Prompt)
		s.ReportStatus(protocol.AgentWorking, msg.Seq)
	case agent.ToolDone:
		s.ReportToolDone(msg.Seq)
	case agent.Compacting:
		s.ReportToolStatus(protocol.AgentCompacting, msg.Seq)
	case agent.Waiting:
		s.ReportToolStatus(protocol.AgentWaiting, msg.Seq)
	case agent.Stopped:
		if ev.Background {
			d.holdTurn(s, msg.Seq, func() {})
			return
		}
		s.ReportTurnEnd(msg.Seq)
	case agent.Ended:
		s.ReportSessionEnd(msg.Seq)
	case agent.Idle:
		s.ReportStatus(protocol.AgentIdle, msg.Seq)
		if ev.AuthError != nil {
			s.ReportAuthError(enrichAuthError(msg.Agent, d.sessionAuthEnv(s), ev.AuthError), msg.Seq)
		}
	}
}

func (d *Daemon) applyStatusEventLocked(s *session.Session, kind agent.EventKind, background bool, seq int64) {
	switch kind {
	case agent.Waiting:
		s.ReportToolStatus(protocol.AgentWaiting, seq)
	case agent.Prompted:
		// Periodic statusLine heartbeats while a tool runs must not
		// clear an active in-app approval (e.g. save_meta_prompt, layout).
		s.ReportToolStatus(protocol.AgentWorking, seq)
	case agent.Idle:
		d.turns.idle(s.ID(), seq)
		s.ReportBackground(background, seq)
		// Clear waiting state once a terminal confirmation finishes,
		// without clobbering an active in-app approval or AgentDone.
		if s.Info().GetStatus() == protocol.AgentWaiting {
			s.ReportToolStatus(protocol.AgentIdle, seq)
		}
	}
}

func (d *Daemon) applyPendingLifecycleLocked(s *session.Session, prevConvID string, p *pendingSwitch) {
	if p == nil {
		return
	}
	if p.startedSeq > 0 {
		d.turns.end(s.ID(), p.startedSeq)
		if s.ReportConversationStart(p.startedSeq) {
			s.ClearAuthError(p.startedSeq)
		}
	} else if p.promptedSeq > 0 && prevConvID != "" && prevConvID != p.id {
		d.turns.end(s.ID(), p.promptedSeq-1)
	}
	if p.promptedSeq > 0 {
		if s.ReportStatus(protocol.AgentWorking, p.promptedSeq) {
			d.live.clearSuggestion(s.ID())
		}
	}
	if p.fromStatus && p.statusSeq > 0 {
		d.applyStatusEventLocked(s, p.statusKind, p.background, p.statusSeq)
	}
}

// validatedConvLog resolves and validates the canonical conversation log path
// for id under s's transcript environment before any disk read.
func (d *Daemon) validatedConvLog(s *session.Session, id, rawPath string) (string, bool) {
	if id == "" || !agent.ValidID.MatchString(id) {
		return "", false
	}
	name := s.Info().GetAgent()
	env := s.TranscriptEnv()
	path := rawPath
	if path == "" {
		path = transcript.ExpectedLogPath(name, env, id)
	}
	if path == "" || !transcript.LogOf(name, env, id, path) {
		return "", false
	}
	return path, true
}

// classifyConversation classifies convID (at validated path convLog) against
// s's currently bound parent conversation.
func (d *Daemon) classifyConversation(s *session.Session, convID, convLog string) agent.ConversationRole {
	if convID == "" {
		return agent.ConversationUnknown
	}
	info := s.Info()
	filter, ok := agentreg.As[agent.SubAgentHooks](info.GetAgent())
	if !ok {
		return agent.ConversationForeground
	}
	parentID := info.GetConversationId()
	if parentID != "" && convID == parentID {
		return agent.ConversationForeground
	}
	parentLog := s.TranscriptPath()
	if parentLog == "" {
		_, parentLog = d.conversations.claim(s)
	}
	if parentLog == "" && parentID != "" {
		parentLog = transcript.ExpectedLogPath(info.GetAgent(), s.TranscriptEnv(), parentID)
	}
	return filter.ClassifyConversation(parentID, parentLog, convID, convLog)
}

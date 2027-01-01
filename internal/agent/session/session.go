// Package session runs a terminal agent on a PTY and keeps its screen state.
//
// Every session owns a gostty terminal that consumes the same bytes the PTY
// produces, so a front-end attaching late can be handed the current screen
// instead of an empty window.
package session

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/gostty"
	"github.com/ironpark/gostty/input"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/activity"
	"github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/agent/detect"
	"github.com/ironpark/mako/internal/agent/osc7501"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type LifecycleEventKind string

const (
	LifecycleStatus            LifecycleEventKind = "status"
	LifecycleTurnCompleted     LifecycleEventKind = "turn_completed"
	LifecycleApprovalRequested LifecycleEventKind = "approval_requested"
)

// DynamicSessionCapMask is the bitmask of per-session dynamic capability bits
// owned exclusively by Session.SetDynamicCaps (bits 8..11 rev 77, bit 17 rev 78,
// bit 18 rev 88).
// Static driver caps (registry.Caps) and Spec.Caps must never set these bits.
const DynamicSessionCapMask = protocol.CapRewind |
	protocol.CapRewindByMessageID |
	protocol.CapRewindFresh |
	protocol.CapForkTip |
	protocol.CapGoal |
	protocol.CapQueueSteer

// LifecycleEvent describes an accepted report with the session as it stood
// at that transition. Turn and approval IDs are scoped to the session.
type LifecycleEvent struct {
	Kind           LifecycleEventKind
	Session        *protocol.SessionInfo
	PreviousStatus string
	TurnID         string
	ApprovalID     string
	ApprovalTool   string
}

// Spec describes a session to start.
type Spec struct {
	ID      string
	NodeID  string
	Agent   string
	Profile string
	Project string
	// WorkDir overrides Project as the initial working directory for the
	// launched process when non-empty (e.g. a resumed program's reported cwd).
	WorkDir string
	Command []string
	// Shown is Command as Info reports it, nil for Command itself.
	Shown []string
	Env   map[string]string
	Cols  uint16
	Rows  uint16
	// CellWidth and CellHeight are a cell's size in pixels, as the
	// front-end last said, zero until one does.
	CellWidth, CellHeight uint16
	// Worktree is the git worktree made for the session, which Project is.
	Worktree *protocol.Worktree
	// Remote marks a session whose command runs remotely (such as direct SSH),
	// so Project is a remote path and must not be used as the local process cwd.
	Remote bool
	// OnChange, if set, is called as Changed's channel closes. It is
	// called with the session locked, so it must not block or call back.
	OnChange func()
	// Headless starts the session without a PTY child process (used for
	// structured protocol bridges such as ACP).
	Headless bool
	// AgentProtocol identifies the structured protocol when clients need to
	// distinguish it from legacy headless sessions.
	AgentProtocol string
	// Caps adds explicit protocol.Cap* capability bits on top of any static
	// driver capabilities looked up by Agent name.
	Caps uint32
	// OnClose, if set on a Headless session, is called once when Close begins
	// to tear down the protocol bridge before the session exits.
	OnClose func() error
	// OnResumeHint, if set, is invoked outside s.mu whenever OSC 7577 updates
	// or clears the session's program resume hint.
	OnResumeHint func(*resume.Hint)
	// OnUsageReport, if set, is invoked outside s.mu whenever Report records
	// one or more account rate-limit windows for this session.
	OnUsageReport func(*protocol.Usage)
	// OnReportedChanged, if set, is invoked outside s.mu whenever Report
	// changes an observable usage/control field (model, effort, permission
	// mode, fast mode, window, cost, or limits). controlsChanged is true when
	// model or effort changed.
	OnReportedChanged func(controlsChanged bool)
	// UsageAccount is the account OnUsageReport reports to, in a form that
	// holds no secret (usage.Account.Encode). It is kept with the session's
	// core, so a daemon that reattaches the session after a restart reports
	// to the account it was launched with, not one its own environment says.
	UsageAccount     string
	SSHAgentSock     string
	SSHAgentFallback string
	// OnLifecycleEvent runs outside the session lock. LifecycleEventWanted is
	// an optional filter checked after acceptance, before taking a snapshot.
	// The filter runs under the session lock and must not call back into it.
	OnLifecycleEvent     func(LifecycleEvent)
	LifecycleEventWanted func(LifecycleEventKind) bool
	// OnWork, if set, is told outside the session lock of each WorkEvent, in
	// the order they came, that of ReportJobProgress included.
	OnWork func(WorkEvent)
	// InitialResumeHint seeds the session's OSC 7577 parser/state when a
	// restored or reattached session already has a persisted hint, so a
	// subsequent clear sequence propagates cleanly.
	InitialResumeHint *resume.Hint
	// Restored marks a shell session whose root PTY process was replaced by a
	// resumed program via restore policy (so pgrp == root pid means the resumed
	// program itself is running, not an idle shell prompt).
	Restored bool
	// OnDetach, if set on a Headless session, is called once when Detach begins
	// instead of OnClose so the protocol bridge can detach non-destructively.
	OnDetach func() error
	// OnProcessDown, if set, is called synchronously outside s.mu whenever the
	// underlying process exits or begins teardown in Restart/Close/ExitHeadless
	// (before prepareRestart runs, before output drain completes, and before
	// lifecycle listeners observe exit). Must be safe to invoke idempotently.
	OnProcessDown func()
	// OnProcessUp, if set, is called synchronously outside s.mu when a newly
	// started or restarted PTY process is ready with its OS PID (before s.proc
	// exposes the replacement PID).
	OnProcessUp func(pid int)
	// Spawner, if set, launches the PTY process (for example via mako-core)
	// instead of spawning a direct child process.
	Spawner Spawner
	// RunID identifies this launch instance (16-hex) when Spawner is used.
	RunID string
	// MaxDetachedLogBytes caps detached output ring and terminal scrollback
	// retention in bytes when positive.
	MaxDetachedLogBytes int64
}

type restartRequest struct {
	prepare func(ctx context.Context) (argv []string, envOverrides map[string]string, err error)
	done    chan error
}

// Session is a running agent process with its terminal state.
type Session struct {
	spec Spec

	proc           proc      // the agent's process, on its terminal; guarded by mu
	headless       bool      // true when started via StartHeadless (no PTY process)
	exitOnce       sync.Once // ensures ExitHeadless finishes once
	closeHookOnce  sync.Once // ensures Spec.OnClose runs at most once
	detachHookOnce sync.Once // ensures Spec.OnDetach runs at most once
	// detached is true once Detach begins teardown
	detached              atomic.Bool
	transportLost         atomic.Bool     // true when core socket dropped without confirming child exit
	appliedSeq            uint64          // highest core output seq applied to s.term; guarded by mu
	env                   []string        // the process's environment; guarded by mu
	scope                 string          // scopeEnv's value, which every process it starts inherits; guarded by mu
	closing               bool            // Close or Detach was called; guarded by mu
	closeCh               chan struct{}   // closed once when Close or Detach begins
	checkpointMu          sync.Mutex      // serializes checkpoint capture+send outside mu
	checkpointCh          chan struct{}   // wakes watchCheckpoint when 512 KiB of output accumulates
	checkpointBytes       atomic.Uint64   // output bytes accumulated since last checkpoint
	pendingRestart        *restartRequest // in-place PTY replacement handed to pump; guarded by mu
	restarting            bool            // true while pump is executing runRestart; guarded by mu
	reattachedNoColorSync bool            // suppresses Mode 2031 reply on first SetColors after AttachCore; guarded by mu

	writeMu  sync.Mutex    // serializes all PTY writes; lock order: ALWAYS writeMu -> mu
	writeGen atomic.Uint64 // incremented on all PTY writes (incl. structured dialogs) and Restart; excludes writeReplies
	userGen  atomic.Uint64 // incremented on user/prompt writes and Restart; excludes writeReplies and structured dialogs

	mu       sync.Mutex
	term     *gostty.Session
	state    protocol.SessionState
	exitCode *int64
	subs     map[int]*Subscription
	nextSub  int
	// final is the screen as the agent left it, plain and styled, kept
	// when the terminal is released so an exited session can still be
	// attached to and read. finalCaptureVT holds a single unwrapped VT dump
	// replayed lazily by Capture and PlainTextUnwrapped on exited sessions.
	finalPlain, finalStyled *protocol.Snapshot
	finalCaptureVT          string

	conversationID        string                   // guarded by mu
	transcriptPath        string                   // guarded by mu
	ompQueueCount         uint32                   // guarded by mu
	ompQueueRevision      uint64                   // guarded by mu
	name                  string                   // guarded by mu
	nameRev               uint64                   // highest persisted Meta.Rev applied to name; guarded by mu
	userNamed             bool                     // true once an explicit user rename/clear applied; guarded by mu
	autoTitle             string                   // guarded by mu
	title                 string                   // latest terminal title, guarded by mu
	notice                *protocol.Notice         // the program's last notification, guarded by mu
	noticeSeq             uint64                   // monotonic notice sequence, survives notice clearing; guarded by mu
	scheme                *gostty.ColorScheme      // the front-end's, once one said; guarded by mu
	colors                *protocol.TerminalColors // latest SetColors palette/defaults, guarded by mu
	bells                 uint64                   // bells the program rang, guarded by mu
	started               time.Time
	done                  chan struct{}
	progress              activity.Progress       // guarded by mu
	resumeParser          resume.Parser           // guarded by mu
	resumeHint            *resume.Hint            // latest OSC 7577 hint, guarded by mu
	progScanner           osc7501.Scanner         // guarded by mu
	progTracker           osc7501.Tracker         // guarded by mu
	progStatus            *protocol.ProgramStatus // effective OSC 7501 status, guarded by mu
	jobProgress           *protocol.JobProgress   // how far the agent says its job is, guarded by mu
	jobOfProgram          bool                    // jobProgress is of an OSC 7501 report, guarded by mu
	jobStart              time.Duration           // workedLocked when it began that job, guarded by mu
	jobStartShare         float64                 // how much of it was done then, guarded by mu
	jobTold               time.Duration           // workedLocked when it last told of it, guarded by mu
	worked                time.Duration           // how long it was at work, up to workSince, guarded by mu
	workSince             time.Time               // since when it is at work, zero when not, guarded by mu
	progStatusSeq         uint64                  // monotonic sequence for progStatus changes, guarded by mu
	progScanNow           time.Time               // timestamp for active scanProgramStatusLocked, guarded by mu
	progQueryEnds         []int                   // query end offsets collected during current chunk, guarded by mu
	progSuppressAttention bool                    // suppresses attention bumps during silent core replay, guarded by mu
	progLastAttentionAt   time.Time               // rate-limits repeated same-state program attention notices, guarded by mu
	outputs               atomic.Uint64
	outputBytes           atomic.Uint64
	lastOutput            atomic.Int64 // unix nanoseconds
	lastInput             atomic.Int64 // unix nanoseconds
	// replies are the terminal's answers to the program's queries, on
	// their way to writeReplies, which types them without mu held: a
	// program that stops reading its input fills the PTY, and a write
	// blocked on it must not hold the session, and every caller of Info
	// with it, until it reads again.
	replies chan []byte

	// What the agent's hooks last reported, and the approval it waits
	// for; guarded by mu.
	status          protocol.AgentStatus
	statusAt        time.Time
	changed         chan struct{}
	statusSeq       int64
	workEndedAt     int64 // explicit terminal inactivity, for late work hooks
	agentsWorking   bool
	childHooks      map[string]childStatus
	childLogs       []*protocol.SubAgent
	tasks           []*protocol.BackgroundTask // its agent's in the background, as its log or bridge says
	taskSource      taskSource                 // authoritative owner for tasks; guarded by mu
	taskBridgeEpoch uint64                     // monotonic epoch for bridge task ownership; guarded by mu
	goal            *protocol.GoalStatus       // its agent's tracked goal, guarded by mu
	approval        *protocol.Approval         // what the agent waits on the user for
	approvalDone    chan struct{}
	detachedAsks    []*detachedAsk // those the agent works on beside, shown in turn while approval is nil
	approvalNumber  uint64
	convTurns       uint64              // the turns ended before the conversation began
	lastMessage     time.Time           // when the conversation last said something, as its log has it
	given           []*given            // what the agent was told and its log lacks; see told.go
	settled         []transcript.Prompt // those of its log that were in given
	turn            uint64              // the turn the agent itself is on, as turnLocked names it
	queuedAt        time.Time           // when the last of what its log says was queued was
	// turnAt is the seq of the report that last put the agent at work,
	// and turnTold says the end of that turn was told; convAt is the seq
	// of the agent's last start of a conversation, and endTold says the
	// end of its session was told since. ReportTurnEnd, ReportSessionEnd
	// and EndUntold tell each once, however many report it.
	turnAt, convAt, lastTurnEnd int64
	held                        heldTurn
	question                    openQuestion
	turnTold, endTold           bool
	// restAt is the seq of the last report that the agent's work was over.
	restAt int64
	// quietTurn says the turn at hand, of the reports after quietAfter, is
	// not the user's to look at once done, as ReportPrompt has it; loudAt is
	// the seq of the latest report that one is: a prompt that is not quiet,
	// a tool's end, or waiting on the user. owed says a non-quiet turn ended
	// while the session stayed at work (held or waiting on subagents), so its
	// end is still to be shown. hushed are recent turns that ended quiet.
	quietTurn, owed    bool
	quietAfter, loudAt int64
	hushed             []hushedTurn
	// screen is what the agent's screen shows, read by its driver's
	// rules; nil for an agent whose screen is not read.
	screen *screenWatch
	// pub is what recomputeLocked last made of all the above, the status
	// the session's readers see; guarded by mu.
	pub              published
	pendingLifecycle []LifecycleEvent // captured under mu, dispatched by unlockLifecycle
	// workMu is held, without mu, to run what is due of the agent's work, so
	// that it is run in the order it came; pendingWork is guarded by mu.
	workMu      sync.Mutex
	pendingWork []func()
	workBegun   bool // WorkBegan was told, and WorkEnded not since; guarded by mu
	// reported is what the agent's status line, bridge, screen, or Configure
	// last said of its live state (model, effort, permission mode, fast mode,
	// window, cost, limits); guarded by mu.
	reported             *protocol.Usage
	toldMode             string // the permission mode the agent itself tells (ReportMode), "" for none
	toldModeSeq          int64
	transcriptUsageInit  bool
	lastTranscriptModel  string
	lastTranscriptEffort string
	lastTranscriptMode   string
	lastTranscriptFast   *bool
	// authError is the active provider authentication failure on this
	// session's host, ordered by authErrorSeq so stale hooks or log scans
	// cannot resurrect a cleared failure; guarded by mu.
	authError    *protocol.AuthError
	authErrorSeq int64
	// fastModeSupported and fastMode track native bridge fast-mode capability
	// and live state (e.g. Codex app-server priority service tier); guarded by mu.
	fastModeSupported bool
	fastMode          bool
	// dynCaps holds dynamic per-session capability bits (DynamicSessionCapMask),
	// guarded by mu.
	dynCaps uint32
	// Runtime-discovered controls for agents whose static lists are empty,
	// guarded by mu.
	dynamicModels         []string
	dynamicModelCatalog   []*protocol.AgentModel
	dynamicModelVariants  map[string]bool
	dynamicModes          []string
	dynamicEfforts        []string
	tuiActions            []string
	lastTUIActionsRefresh atomic.Int64
}

// staleWork is how long an agent said to be working may print nothing
// before it is taken to have stopped: one at work redraws its spinner, and
// an interrupted turn reports no end.
const staleWork = time.Minute

type taskSource uint8

const (
	taskSourceLog taskSource = iota
	taskSourceBridge
)

type childStatus struct {
	running bool
	seq     int64
}

// live is a child its hooks say runs, unless they fell silent too long ago.
func (c childStatus) live(now time.Time) bool {
	return c.running && now.Sub(time.Unix(0, c.seq)) < agent.StaleAgent
}

// Start launches the agent on a PTY.
func Start(spec Spec) (*Session, error) {
	if len(spec.Command) == 0 {
		return nil, errors.New("session: empty command")
	}
	if spec.Cols == 0 {
		spec.Cols = 80
	}
	if spec.Rows == 0 {
		spec.Rows = 24
	}

	term, err := newSessionTerminal(spec.Cols, spec.Rows, spec.MaxDetachedLogBytes)
	if err != nil {
		return nil, fmt.Errorf("session: terminal: %w", err)
	}

	var token [16]byte
	_, _ = rand.Read(token[:])
	scope := hex.EncodeToString(token[:])
	env := sessionEnv(os.Environ(), spec.ID, scope, spec.Env)

	workDir := spec.WorkDir
	if workDir == "" {
		workDir = spec.Project
	}
	if spec.Remote {
		workDir = ""
	}
	var p proc
	if spec.Spawner != nil {
		p, err = spec.Spawner.Spawn(context.Background(), SpawnRequest{
			SessionID:           spec.ID,
			RunID:               spec.RunID,
			Command:             slices.Clone(spec.Command),
			Dir:                 workDir,
			Env:                 slices.Clone(env),
			Scope:               scope,
			Cols:                spec.Cols,
			Rows:                spec.Rows,
			CellWidth:           spec.CellWidth,
			CellHeight:          spec.CellHeight,
			UsageAccount:        spec.UsageAccount,
			SSHAgentSock:        spec.SSHAgentSock,
			SSHAgentFallback:    spec.SSHAgentFallback,
			MaxDetachedLogBytes: spec.MaxDetachedLogBytes,
		})
	} else {
		p, err = startProc(spec.Command, workDir, env, spec.Cols, spec.Rows)
	}
	if err != nil {
		term.Close()
		return nil, fmt.Errorf("session: start %s: %w", spec.Command[0], err)
	}

	s := &Session{
		spec:         spec,
		proc:         p,
		env:          env,
		scope:        scope,
		closeCh:      make(chan struct{}),
		checkpointCh: make(chan struct{}, 1),
		term:         term,
		state:        protocol.StateRunning,
		subs:         map[int]*Subscription{},
		started:      time.Now(),
		done:         make(chan struct{}),
		replies:      make(chan []byte, replyQueue),
	}
	s.initProgramScanner()
	if spec.InitialResumeHint != nil {
		s.resumeHint = spec.InitialResumeHint.Clone()
		s.resumeParser.Seed(spec.InitialResumeHint)
	}
	s.refreshTUIActions(false)
	if d, ok := registry.As[agent.Screen](spec.Agent); ok {
		s.screen = &screenWatch{rules: d.ScreenRules()}
		go s.watchScreen()
	}
	if spec.OnProcessUp != nil {
		spec.OnProcessUp(p.pid())
	}
	go s.pump()
	go s.writeReplies()
	if wantsCheckpoint(p) {
		go s.watchCheckpoint()
	}
	if s.screen == nil {
		go s.watchTime()
	}
	return s, nil
}

// StartHeadless creates a running Session without launching a PTY process,
// used for structured protocol-driven agents (such as ACP) whose lifecycle,
// turns, streaming output, and approvals are managed by a daemon bridge.
// A lightweight virtual terminal is still maintained so Attach, Snapshot, and
// Resize work cleanly across desktop, CLI, and mobile clients.
func StartHeadless(spec Spec) (*Session, error) {
	spec.Headless = true
	if spec.Cols == 0 {
		spec.Cols = 80
	}
	if spec.Rows == 0 {
		spec.Rows = 24
	}
	term, err := newSessionTerminal(spec.Cols, spec.Rows, spec.MaxDetachedLogBytes)
	if err != nil {
		return nil, fmt.Errorf("session: terminal: %w", err)
	}
	var token [16]byte
	_, _ = rand.Read(token[:])
	scope := hex.EncodeToString(token[:])
	env := sessionEnv(os.Environ(), spec.ID, scope, spec.Env)
	now := time.Now()
	s := &Session{
		spec:     spec,
		headless: true,
		env:      env,
		scope:    scope,
		closeCh:  make(chan struct{}),
		term:     term,
		state:    protocol.StateRunning,
		status:   protocol.AgentIdle,
		statusAt: now,
		subs:     map[int]*Subscription{},
		started:  now,
		done:     make(chan struct{}),
	}
	s.updatePublishedLocked(now) // initial state precedes registration
	return s, nil
}

// IsHeadless reports whether the session runs without a PTY child process.
func (s *Session) IsHeadless() bool { return s.headless }

// FeedVirtual writes diagnostic or mirrored output bytes into a headless
// session's virtual terminal and attached subscribers. No-op once exited.
func (s *Session) FeedVirtual(chunk []byte) {
	if !s.headless || len(chunk) == 0 {
		return
	}
	s.mu.Lock()
	if s.state == protocol.StateExited {
		s.mu.Unlock()
		return
	}
	s.outputs.Add(1)
	s.lastOutput.Store(time.Now().UnixNano())
	if _, err := s.term.Write(chunk); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		_ = err
	}
	s.pushLocked(chunk)
	s.mu.Unlock()
}

// ExitHeadless transitions a headless session cleanly to StateExited with the
// given exit code and closes Done(). Safe to call multiple times.
func (s *Session) ExitHeadless(code int64) {
	if !s.headless {
		return
	}
	s.exitOnce.Do(func() {
		defer close(s.done)
		if !s.detached.Load() && s.spec.OnProcessDown != nil {
			s.spec.OnProcessDown()
		}
		s.mu.Lock()
		s.state = protocol.StateExited
		s.clearApprovalsLocked()
		s.goal = nil
		s.jobProgress = nil
		s.fastModeSupported = false
		s.fastMode = false
		s.dynamicModels = nil
		s.dynamicModelCatalog = nil
		s.dynamicModelVariants = nil
		s.dynamicModes = nil
		s.dynamicEfforts = nil
		s.tuiActions = nil
		exitCode := code
		s.exitCode = &exitCode
		s.progress = activity.Progress{}
		s.resetProgramStatusLocked()
		for id, sub := range s.subs {
			delete(s.subs, id)
			sub.closeLocked()
		}
		s.releaseTermLocked()

		s.recomputeLocked(time.Now())
		s.changedLocked()
		s.unlockLifecycle(nil)
	})
}

// ID reports the session identifier.
func (s *Session) ID() string { return s.spec.ID }

// Agent is the agent the session runs, as its launch named it.
func (s *Session) Agent() string { return s.spec.Agent }

// ChildEnv returns the prepared process environment for a headless bridge.
func (s *Session) ChildEnv() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.env)
}

// Command is a copy of the resolved launch command the session started with.
func (s *Session) Command() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.spec.Command...)
}

func (s *Session) currentProc() proc {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.proc
}

func (s *Session) currentScope() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scope
}

// Info snapshots the session metadata.
func (s *Session) Info() *protocol.SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.infoLocked()
}

func (s *Session) infoLocked() *protocol.SessionInfo {
	status, statusAt := s.pub.status, s.pub.at
	idle := s.state == protocol.StateRunning && s.proc != nil && s.proc.idle()
	if s.headless {
		idle = s.state == protocol.StateRunning && (status == protocol.AgentIdle || status == protocol.AgentDone)
	}
	caps := (s.spec.Caps | registry.Caps(s.spec.Agent)) &^ DynamicSessionCapMask
	caps |= s.dynCaps & DynamicSessionCapMask
	if s.spec.Remote {
		caps = (caps &^ (protocol.CapChat | protocol.CapHooks | protocol.CapSubAgents | DynamicSessionCapMask)) | protocol.CapDirectSSH
	}
	unlogged, _ := s.unloggedLocked()
	return &protocol.SessionInfo{
		Id:               s.spec.ID,
		NodeId:           s.spec.NodeID,
		Agent:            s.spec.Agent,
		AgentProtocol:    s.spec.AgentProtocol,
		OmpQueueCount:    s.ompQueueCount,
		OmpQueueRevision: s.ompQueueRevision,
		Headless:         s.headless,
		Caps:             caps,
		Profile:          s.spec.Profile,
		Name:             s.name,
		AutoTitle:        s.autoTitle,
		ConversationId:   s.conversationID,
		Title:            s.title,
		Project:          s.spec.Project,
		Command:          s.shown(),
		State:            s.state,
		Cols:             uint32(s.spec.Cols),
		Rows:             uint32(s.spec.Rows),
		StartedAt:        protocol.Time(s.started),
		ExitCode:         s.exitCode,
		Busy:             s.state != protocol.StateExited && (s.progress.Busy(time.Now()) || (!s.hasAgentDriverLocked() && s.pub.programStatus.GetState() == osc7501.StateWorking)),
		Idle:             idle,
		Status:           status,
		StatusAt:         protocol.Time(statusAt),
		LastOutput:       protocol.Time(s.LastOutput()),
		LastMessage:      protocol.Time(s.lastMessage),
		Unlogged:         unlogged,
		Turn:             s.turn,
		Approval:         s.shownApprovalLocked(s.pub.status),
		Worktree:         s.spec.Worktree,
		Tasks:            s.tasksLocked(),
		Turns:            s.pub.turns,
		StateSeq:         s.pub.seq,
		AttentionSeq:     s.pub.attention,
		SeenSeq:          s.pub.seen,
		Notice:           proto.CloneOf(s.notice),
		Bells:            s.bells,
		Dialog:           s.dialogLocked(),
		Controls:         s.controlsLocked(),
		AuthError:        proto.CloneOf(s.pub.authError),
		Goal:             s.goalLocked(),
		FastMode:         s.state != protocol.StateExited && s.fastMode,
		ProgramStatus:    proto.CloneOf(s.pub.programStatus),
		JobProgress:      s.jobProgressLocked(time.Now()),
	}
}

// SetDynamicCaps atomically replaces the session's dynamic capability bits
// (DynamicSessionCapMask: bits 8..11 rev 77, bit 17 rev 78). When the effective
// bitmask changes, it calls changedLocked() under s.mu so both Session.Changed()
// (SubscribeSession) and Spec.OnChange (mesh state) wake immediately. Remote
// (direct-SSH) sessions always mask dynamic session capabilities to zero.
func (s *Session) SetDynamicCaps(next uint32) {
	s.SetDynamicCapsAndFastMode(next, nil)
}

// Changed is a channel closed the next time the agent's status, approval
// or state changes, or a turn ends. Take it before reading what changes:
// a change after Info closes the channel taken before it. Status worked
// out as it is read, as work gone stale, changes unannounced.
func (s *Session) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

func (s *Session) changedLocked() {
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
	if s.spec.OnChange != nil {
		s.spec.OnChange()
	}
}

// BindTaskBridge transfers background-task authority on s to a native control
// bridge under a newly allocated monotonic epoch, clearing any stale tasks
// from a previous log scan or bridge generation and waking listeners if tasks
// changed.
func (s *Session) BindTaskBridge() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.taskBridgeEpoch++
	epoch := s.taskBridgeEpoch
	s.taskSource = taskSourceBridge
	if len(s.tasks) > 0 {
		s.tasks = nil
		if s.state != protocol.StateExited {
			s.changedLocked()
		}
	}
	return epoch
}

// ReleaseTaskBridge returns background-task authority on s to log polling when
// epoch is still the active bridge generation, clearing stale bridge tasks and
// waking listeners if tasks changed.
func (s *Session) ReleaseTaskBridge(epoch uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taskSource != taskSourceBridge || s.taskBridgeEpoch != epoch {
		return
	}
	s.taskSource = taskSourceLog
	if len(s.tasks) > 0 {
		s.tasks = nil
		if s.state != protocol.StateExited {
			s.changedLocked()
		}
	}
}

// ReportTasks keeps the commands the agent of conversation id runs in the
// background, as its log says. One started before this process was is
// not running, whatever the log says: it was the last process's. Reports are
// ignored while a native control bridge owns task authority.
func (s *Session) ReportTasks(id string, tasks []*protocol.BackgroundTask) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited || s.taskSource != taskSourceLog || s.conversationID != id {
		return
	}
	for _, t := range tasks {
		if t.GetRunning() && t.GetStarted() < s.started.Unix() {
			t.Running, t.Status = false, protocol.TaskStopped
		}
	}
	if protocol.Equal(s.tasks, tasks) {
		return
	}
	s.tasks = tasks
	s.changedLocked()
}

// ReportBridgeTasks replaces a live session's background tasks from a native
// control bridge (such as Codex app-server's thread/backgroundTerminals/list)
// when epoch matches the active bound bridge generation and (when convID is
// non-empty) convID matches the session's bound conversation ID, waking both
// Session.Changed() and OnChange when the task set changes.
func (s *Session) ReportBridgeTasks(convID string, epoch uint64, tasks []*protocol.BackgroundTask) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited || s.taskSource != taskSourceBridge || s.taskBridgeEpoch != epoch {
		return
	}
	if convID != "" && s.conversationID != convID {
		return
	}
	if protocol.Equal(s.tasks, tasks) {
		return
	}
	s.tasks = tasks
	s.changedLocked()
}

// tasksLocked is the tasks Info reports: none once the session has ended.
func (s *Session) tasksLocked() []*protocol.BackgroundTask {
	if s.state == protocol.StateExited {
		return nil
	}
	return s.tasks
}

// ReportGoal records the goal state observed from conversation id's log,
// notifying listeners when the goal changes. Reports for another conversation
// or after exit are ignored.
func (s *Session) ReportGoal(id string, goal *protocol.GoalStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited || (id != "" && s.conversationID != id) {
		return
	}
	if protocol.SameGoal(s.goal, goal) {
		return
	}
	s.goal = proto.CloneOf(goal)
	s.changedLocked()
}

// ReportBridgeGoal records the goal state observed from a live agent bridge
// (such as Codex app-server) and notifies listeners when it changes.
func (s *Session) ReportBridgeGoal(goal *protocol.GoalStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited {
		return
	}
	if protocol.SameGoal(s.goal, goal) {
		return
	}
	s.goal = proto.CloneOf(goal)
	s.changedLocked()
}

// ClearGoal drops the session's tracked goal (for example when switching to a
// fresh conversation/thread) and notifies listeners if one was set.
func (s *Session) ClearGoal() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.goal == nil {
		return
	}
	s.goal = nil
	s.changedLocked()
}

// maxJobLeft is the longest a job is expected to take by its pace.
const maxJobLeft = 7 * 24 * time.Hour

// ReportJobProgress records that the agent finished done of its job's total
// steps, as of at, and notifies listeners. left is how long the agent expects
// the rest to take, 0 when it does not say: then its pace so far tells. A
// report of nothing done begins a job, as a new request does.
//
// keep, if not nil, keeps the rest of the report. It runs before this returns,
// outside the session lock and in order with Spec.OnWork, and is given the
// conversation the session was at as it took the report.
func (s *Session) ReportJobProgress(done, total uint32, left time.Duration, at time.Time, keep func(conversation string)) {
	s.mu.Lock()
	s.reportJobProgressLocked(done, total, left, at)
	s.jobOfProgram = false
	if keep != nil {
		conversation := s.conversationID
		s.pendingWork = append(s.pendingWork, func() { keep(conversation) })
	}
	s.mu.Unlock()
	s.runWork()
}

func (s *Session) reportJobProgressLocked(done, total uint32, left time.Duration, at time.Time) {
	if s.state == protocol.StateExited {
		return
	}
	prev, share := s.jobProgress, float64(done)/float64(total)
	s.jobTold = s.workedLocked(at)
	if prev == nil || done == 0 || done < prev.GetDone() || prev.GetDone() >= prev.GetTotal() {
		s.jobStart, s.jobStartShare = s.jobTold, share // another job
	}
	p := &protocol.JobProgress{Done: done, Total: total, At: protocol.Time(at)}
	if done < total {
		if left <= 0 {
			left = s.jobPaceLocked(share)
		}
		p.LeftMs = left.Milliseconds()
	}
	s.jobProgress = p
	s.changedLocked()
}

// jobProgressLocked is the progress Info reports, with the work since as of now.
func (s *Session) jobProgressLocked(now time.Time) *protocol.JobProgress {
	p := proto.CloneOf(s.jobProgress)
	if p.GetLeftMs() > 0 {
		p.WorkedMs = (s.workedLocked(now) - s.jobTold).Truncate(time.Minute).Milliseconds()
	}
	return p
}

// workedLocked is how long the agent has been at work in all as of now,
// leaving out when it waited on the user or was idle.
func (s *Session) workedLocked(now time.Time) time.Duration {
	if s.workSince.IsZero() {
		return s.worked
	}
	return s.worked + max(now.Sub(s.workSince), 0)
}

// jobPaceLocked is how much more work the rest of the job takes at the pace
// it went from its first report to its last, at share of it done, 0 when
// that tells nothing.
func (s *Session) jobPaceLocked(share float64) time.Duration {
	went, took := share-s.jobStartShare, s.jobTold-s.jobStart
	if went <= 0 || took <= 0 {
		return 0
	}
	return min(time.Duration(float64(took)/went*(1-share)), maxJobLeft)
}

// goalLocked is the goal Info reports: none once the session has ended.
func (s *Session) goalLocked() *protocol.GoalStatus {
	if s.state == protocol.StateExited || s.goal == nil {
		return nil
	}
	return proto.CloneOf(s.goal)
}

// shown is the command as Info reports it.
func (s *Session) shown() []string {
	if s.spec.Shown != nil {
		return slices.Clone(s.spec.Shown)
	}
	return slices.Clone(s.spec.Command)
}

// WorkEvent is a change of what the agent works on: what was told of finished
// work before says nothing of what comes.
type WorkEvent int

const (
	WorkBegan WorkEvent = iota // a turn began
	WorkEnded                  // a turn came to its end, rather than was cut short
	WorkMoved                  // to another conversation
)

func (s *Session) workLocked(ev WorkEvent) {
	s.workBegun = ev == WorkBegan
	if s.spec.OnWork != nil {
		s.pendingWork = append(s.pendingWork, func() { s.spec.OnWork(ev) })
	}
}

// runWork runs what is due of the agent's work. Once it returns, all that was
// due before has run, whoever ran it.
func (s *Session) runWork() {
	s.workMu.Lock()
	defer s.workMu.Unlock()
	s.mu.Lock()
	due := s.pendingWork
	s.pendingWork = nil
	s.mu.Unlock()
	for _, run := range due {
		run()
	}
}

func (s *Session) lifecycleWantedLocked(kind LifecycleEventKind) bool {
	return s.spec.OnLifecycleEvent != nil && (s.spec.LifecycleEventWanted == nil || s.spec.LifecycleEventWanted(kind))
}

// A terminal read may contain several status reports. Publish their snapshots
// in order after releasing the session lock, then the turn or approval report.
func (s *Session) unlockLifecycle(event *LifecycleEvent) {
	events, workDue := s.pendingLifecycle, len(s.pendingWork) > 0
	s.pendingLifecycle = nil
	if event != nil && event.Kind != "" && s.lifecycleWantedLocked(event.Kind) {
		event.Session = s.infoLocked()
		events = append(events, *event)
	}
	onEvent := s.spec.OnLifecycleEvent
	s.mu.Unlock()
	if workDue {
		s.runWork()
	}
	for _, ev := range events {
		onEvent(ev)
	}
}

// SetStatus records what the agent's hooks report it is doing.
func (s *Session) SetStatus(status protocol.AgentStatus) {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	// The wall clock reads in microseconds on macOS: two statuses set in a
	// row can read the same, and the second would be taken as no newer
	// than the first. A status set here is the newest there is.
	seq := max(time.Now().UnixNano(), s.statusSeq+1, s.workEndedAt+1)
	s.reportBoundaryLocked(status, seq)
}

// StatusWatermark returns the highest status/work-end sequence number recorded
// on s so native bridges can anchor subsequent event sequences past it.
func (s *Session) StatusWatermark() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return max(s.statusSeq, s.workEndedAt)
}

// ReportStatus orders hooks by when they ran, rather than when their
// connections happened to be served. Repeated reports renew the evidence.
func (s *Session) ReportStatus(status protocol.AgentStatus, seq int64) bool {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	return s.reportBoundaryLocked(status, seq)
}

// reportBoundaryLocked is reportStatusLocked of a report that is not of
// within a turn. An agent gone idle, its turn canceled or its conversation
// over, takes no further turn for the work it left.
func (s *Session) reportBoundaryLocked(status protocol.AgentStatus, seq int64) bool {
	if status == protocol.AgentIdle && seq > s.held.seq {
		s.held = heldTurn{}
	}
	return s.reportStatusLocked(status, seq)
}

// ReportTurnEnd is ReportStatus of AgentDone from a report that the agent
// ended its turn, and says whether that end is news: true once for each
// turn, for the first report of its end newer than its start. The Stop
// hook, Codex's app server and the agent's log may each report one end,
// in any order, and a stale or repeated report is no new end.
func (s *Session) ReportTurnEnd(seq int64) bool {
	s.mu.Lock()
	var event LifecycleEvent
	defer s.unlockLifecycle(&event)
	// Ordered against the turn's start, not the newest status: another
	// reporter of this very end may have come first.
	held := s.held.seq != 0
	if seq >= s.held.seq {
		s.held = heldTurn{}
	}
	if !s.reportStatusLocked(protocol.AgentDone, seq) && held {
		s.recomputeLocked(time.Now())
	}
	if !s.quietTurn && protocol.AtWork(s.pub.status) {
		s.owed = true
	}
	if s.state == protocol.StateExited || (s.turnAt != 0 && s.turnTold) || seq <= max(s.turnAt, s.lastTurnEnd) {
		return false
	}
	s.turnTold, s.lastTurnEnd = true, seq
	event.Kind = LifecycleTurnCompleted
	// Multiple reporters may stamp the same end differently. Use the
	// accepted work watermark when known, or the seq of an end-only report.
	turn := s.turnAt
	if turn == 0 {
		turn = seq
	}
	event.TurnID = strconv.FormatInt(turn, 10)
	return true
}

// ReportPrompt is ReportStatus of AgentWorking from a prompt given to the
// agent. A quiet one is another agent's word, which the user is not waiting
// on: the end of the turn it starts does not ask for the user, unless the
// agent ran a tool in it or waited on the user.
func (s *Session) ReportPrompt(quiet bool, seq int64) bool {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	after := s.restedAtLocked()
	if !quiet {
		s.loudTurnLocked(seq)
	}
	quiet = quiet && seq > max(after, s.loudAt) && !s.owesEndLocked()
	ok := s.reportBoundaryLocked(protocol.AgentWorking, seq)
	// Another report of the turn's start may have come in first, and this
	// one be no news: it is the turn's prompt all the same.
	if quiet && protocol.AtWork(s.status) && !s.quietTurn {
		s.quietTurn, s.quietAfter = true, after
	}
	return ok
}

// restedAtLocked is the seq of the latest report that the agent's work was
// over: what ran before it is of an earlier turn than the one at hand.
func (s *Session) restedAtLocked() int64 {
	return max(s.lastTurnEnd, s.restAt, s.workEndedAt)
}

// loudTurnLocked has the turn that what ran at seq is of ask for the user at
// its end, or now if it ended without: hooks are served in any order.
func (s *Session) loudTurnLocked(seq int64) {
	switch {
	case slices.ContainsFunc(s.hushed, func(h hushedTurn) bool { return h.after < seq && seq < h.end }):
		s.hushed = nil
		if s.state != protocol.StateExited && !s.progSuppressAttention {
			s.markAttentionLocked()
		}
	case s.quietTurn && seq > s.quietAfter, seq > s.restedAtLocked():
		s.quietTurn, s.loudAt = false, max(s.loudAt, seq)
	}
}

// owesEndLocked reports whether the end of a turn that is not quiet is yet
// to be shown: the turn goes on, or it ended and is held, or waits for its
// subagents. A prompt taken meanwhile ends together with it.
func (s *Session) owesEndLocked() bool {
	return !s.quietTurn && protocol.AtWork(s.pub.status) &&
		(s.owed || !protocol.AtWork(s.status) || s.loudAt > s.restedAtLocked())
}

// ReportConversationStart is ReportStatus of AgentIdle from a report that
// the agent began a conversation, or switched to one: the end of its
// session is news again from then on.
func (s *Session) ReportConversationStart(seq int64) bool {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	ok := s.reportBoundaryLocked(protocol.AgentIdle, seq)
	if s.state != protocol.StateExited && seq > s.convAt {
		s.convAt, s.endTold = seq, false
	}
	return ok
}

// ReportSessionEnd is ReportStatus of AgentIdle from a report that the
// agent's session ended, and says whether that end is news: true once for
// each conversation the agent starts, for the first report of its end
// newer than its start; never once the program exited.
func (s *Session) ReportSessionEnd(seq int64) bool {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	s.reportBoundaryLocked(protocol.AgentIdle, seq)
	if s.state == protocol.StateExited || s.endTold || seq <= s.convAt {
		return false
	}
	s.endTold = true
	return true
}

// EndUntold says, of a session whose program exited, whether the end of
// its agent's session is yet to be told: the program exited on its own,
// not ended by Close, and its agent reported no end since it last started
// a conversation. It tells it: a second call says false.
func (s *Session) EndUntold() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.endTold {
		return false
	}
	s.endTold = true
	return true
}

// ReportToolDone is a tool's end, which says the agent works on: renewing
// a turn at work, or resuming one from a request the user answered in its
// terminal. It never starts a turn: a tool an interruption left running
// ends after the turn did, and its hook, run then, is newer than the end.
// A turn whose prompt no hook told of is the screen's to see.
func (s *Session) ReportToolDone(seq int64) bool {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	s.loudTurnLocked(seq)
	if s.status == protocol.AgentIdle || s.status == protocol.AgentDone {
		return false
	}
	return s.reportToolLocked(protocol.AgentWorking, seq)
}

// ReportToolStatus is what the agent says within a turn, compacting or
// waiting on the user, which cannot withdraw a request it holds: turn
// boundaries supersede requests, through ReportStatus.
func (s *Session) ReportToolStatus(status protocol.AgentStatus, seq int64) bool {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	return s.reportToolLocked(status, seq)
}

func (s *Session) reportToolLocked(status protocol.AgentStatus, seq int64) bool {
	if s.approval != nil || (s.question.open && protocol.AtWork(status)) {
		return false
	}
	return s.reportStatusLocked(status, seq)
}

func (s *Session) reportStatusLocked(status protocol.AgentStatus, seq int64) bool {
	if s.state == protocol.StateExited || seq <= s.statusSeq || (protocol.AtWork(status) && seq <= s.workEndedAt) {
		return false
	}
	s.clearApprovalLocked()
	// The log and Stop hook can report the same completion. Renew work
	// evidence, but keep one completion timestamp for attention and alerts.
	if s.status != status || status != protocol.AgentDone {
		s.statusAt = time.Now()
	}
	// Work that a turn left running shows as that turn at work still, though
	// the agent is at another now.
	if protocol.AtWork(status) && s.pub.inTurn && (s.status == protocol.AgentDone || s.status == protocol.AgentIdle) {
		s.workLocked(WorkBegan)
	}
	s.status = status
	s.statusSeq = seq
	if !protocol.AtWork(status) && status != protocol.AgentWaiting {
		s.restAt = seq
	}
	if status == protocol.AgentWaiting {
		s.loudTurnLocked(seq)
	}
	if status != protocol.AgentWaiting {
		s.question = openQuestion{}
	}
	if protocol.AtWork(status) {
		s.turnAt, s.turnTold = seq, false
		s.held.since, s.held.quiet = s.statusAt, time.Time{}
	}
	if (status == protocol.AgentWorking || status == protocol.AgentDone) && seq > s.authErrorSeq {
		s.authErrorSeq = seq
		s.authError = nil
	}
	s.recomputeLocked(time.Now())
	return true
}

// ReportAuthError records a provider authentication failure on this session's
// host, ordered by seq so stale hooks or log scans cannot overwrite a newer
// recovery.
func (s *Session) ReportAuthError(err *protocol.AuthError, seq int64) bool {
	if err == nil || err.GetKind() == "" {
		return false
	}
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	if s.state == protocol.StateExited || seq <= s.authErrorSeq {
		return false
	}
	e := proto.CloneOf(err)
	if e.DetectedAt == nil {
		e.DetectedAt = protocol.Time(time.Now())
	}
	s.authError = e
	s.authErrorSeq = seq
	s.recomputeLocked(time.Now())
	return true
}

// ClearAuthError clears an active provider authentication failure when a newer
// turn starts or succeeds, and advances authErrorSeq so older log records
// cannot resurrect the cleared failure.
func (s *Session) ClearAuthError(seq int64) bool {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	if seq <= s.authErrorSeq {
		return false
	}
	s.authErrorSeq = seq
	if s.authError == nil {
		return false
	}
	s.authError = nil
	s.recomputeLocked(time.Now())
	return true
}

// ClearAuthErrorNow clears an active provider authentication failure
// immediately (for example, when the user submits a retry prompt). It is a
// no-op when no auth error is active so it does not race with log timestamps
// of an in-flight failure.
func (s *Session) ClearAuthErrorNow() bool {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	if s.authError == nil {
		return false
	}
	s.authError = nil
	s.authErrorSeq = max(time.Now().UnixNano(), s.authErrorSeq+1)
	s.recomputeLocked(time.Now())
	return true
}

// ReportLogAuthError reconciles provider authentication failures and
// recoveries found in the bound conversation log. Historical errors written
// before this session process started are ignored.
func (s *Session) ReportLogAuthError(id string, err *protocol.AuthError, errAt, clearedAt time.Time) {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	if s.state == protocol.StateExited || s.conversationID != id {
		return
	}
	if err != nil && err.GetKind() != "" && !errAt.IsZero() && !errAt.Before(s.started) {
		seq := errAt.UnixNano()
		if seq > s.authErrorSeq {
			e := proto.CloneOf(err)
			if e.DetectedAt == nil {
				e.DetectedAt = protocol.Time(errAt)
			}
			s.authError = e
			s.authErrorSeq = seq
			s.recomputeLocked(time.Now())
		}
		return
	}
	if !clearedAt.IsZero() && !clearedAt.Before(s.started) {
		seq := clearedAt.UnixNano()
		if seq > s.authErrorSeq {
			s.authErrorSeq = seq
			if s.authError != nil {
				s.authError = nil
				s.recomputeLocked(time.Now())
			}
		}
	}
}

// Report records live usage and control state reported by the agent's status
// line, native bridge, screen watcher, or ConfigureAgent. Fields the newer
// report leaves out stay as previously reported; fields it names replace prior
// values.
func (s *Session) Report(u *protocol.Usage) {
	s.mu.Lock()
	if s.reported == nil {
		s.reported = &protocol.Usage{}
	}
	prevModel := s.reported.GetModel()
	prevEffort := s.reported.GetEffort()
	prevOrchPlanner := s.reported.GetOrchestratorPlanner()
	prevOrchExecutor := s.reported.GetOrchestratorExecutor()
	prevMode := s.reported.GetPermissionMode()
	prevHasFast := s.reported.FastMode != nil
	prevFast := s.reported.GetFastMode()
	prevWindow := s.reported.GetWindow()
	prevCost := s.reported.GetCostUsd()
	prevLimits := slices.Clone(s.reported.GetLimits())

	s.reported.Apply(u)
	if s.toldMode != "" {
		s.reported.PermissionMode = s.toldMode
	}
	if u != nil && u.FastMode != nil && s.state != protocol.StateExited && s.fastMode != *u.FastMode {
		s.fastMode = *u.FastMode
		s.changedLocked()
	}

	modelOrEffortChanged := s.reported.GetModel() != prevModel ||
		s.reported.GetEffort() != prevEffort ||
		s.reported.GetOrchestratorPlanner() != prevOrchPlanner ||
		s.reported.GetOrchestratorExecutor() != prevOrchExecutor
	changed := modelOrEffortChanged ||
		s.reported.GetPermissionMode() != prevMode ||
		(s.reported.FastMode != nil) != prevHasFast ||
		s.reported.GetFastMode() != prevFast ||
		s.reported.GetWindow() != prevWindow ||
		s.reported.GetCostUsd() != prevCost ||
		!slices.EqualFunc(s.reported.GetLimits(), prevLimits, func(a, b *protocol.RateLimit) bool { return proto.Equal(a, b) })

	onUsage := s.spec.OnUsageReport
	onReported := s.spec.OnReportedChanged
	s.mu.Unlock()
	if onUsage != nil && u != nil && len(u.GetLimits()) > 0 {
		onUsage(proto.CloneOf(u))
	}
	if changed && onReported != nil {
		onReported(modelOrEffortChanged)
	}
}

// SyncTranscriptUsage reconciles live reported control fields with a freshly
// read transcript usage snapshot. On the first observation it only records a
// baseline (never clobbering launch or ConfigureAgent state); on later reads,
// if a control field actually changed in the transcript (a genuinely new turn
// written with a different model/effort/mode/fast_mode), it advances s.reported
// so terminal changes without a live status hook still take effect.
func (s *Session) SyncTranscriptUsage(u *protocol.Usage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.transcriptUsageInit {
		s.transcriptUsageInit = true
		if u != nil {
			s.lastTranscriptModel = u.GetModel()
			s.lastTranscriptEffort = u.GetEffort()
			s.lastTranscriptMode = u.GetPermissionMode()
			if u.FastMode != nil {
				s.lastTranscriptFast = new(*u.FastMode)
			}
		}
		return
	}
	if u == nil {
		return
	}
	ensureReported := func() {
		if s.reported == nil {
			s.reported = &protocol.Usage{}
		}
	}
	if m := u.GetModel(); m != "" && m != s.lastTranscriptModel {
		s.lastTranscriptModel = m
		ensureReported()
		s.reported.Model = m
	}
	if e := u.GetEffort(); e != "" && e != s.lastTranscriptEffort {
		s.lastTranscriptEffort = e
		ensureReported()
		s.reported.Effort = e
	}
	if pm := u.GetPermissionMode(); pm != "" && pm != s.lastTranscriptMode {
		s.lastTranscriptMode = pm
		if s.toldMode == "" {
			ensureReported()
			s.reported.PermissionMode = pm
		}
	}
	if u.FastMode != nil && (s.lastTranscriptFast == nil || *s.lastTranscriptFast != *u.FastMode) {
		s.lastTranscriptFast = new(*u.FastMode)
		ensureReported()
		s.reported.FastMode = new(*u.FastMode)
	}
}

// Reported is a copy of what the agent's status line has said of its
// tokens, nil for nothing.
func (s *Session) Reported() *protocol.Usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return proto.CloneOf(s.reported)
}

// BeginApproval holds a request only while its hook is still current.
// The returned channel closes when another event supersedes it.
func (s *Session) BeginApproval(seq int64, a *protocol.Approval) (<-chan struct{}, bool) {
	s.mu.Lock()
	var event LifecycleEvent
	defer s.unlockLifecycle(&event)
	if s.state == protocol.StateExited || s.statusSeq != seq {
		return nil, false
	}
	s.clearApprovalLocked()
	event = s.setApprovalLocked(a)
	return s.approvalDone, true
}

// HoldApproval shows a, an approval the daemon asks of the user on the
// agent's behalf rather than its hook, as a newer status of its own: the
// agent waits on the user until FinishApproval with the seq it returns,
// or a newer status, which closes done.
func (s *Session) HoldApproval(a *protocol.Approval) (seq int64, done <-chan struct{}, ok bool) {
	s.mu.Lock()
	var event LifecycleEvent
	defer s.unlockLifecycle(&event)
	return s.holdApprovalLocked(a, &event)
}

// HoldFreeApproval is HoldApproval for an approval that waits its turn
// rather than replace another: while the agent waits on one it holds nothing
// and reports busy, for the caller to wait on Changed and try again.
func (s *Session) HoldFreeApproval(a *protocol.Approval) (seq int64, done <-chan struct{}, ok, busy bool) {
	s.mu.Lock()
	var event LifecycleEvent
	defer s.unlockLifecycle(&event)
	if s.approval != nil && s.state != protocol.StateExited {
		return 0, nil, false, true
	}
	seq, done, ok = s.holdApprovalLocked(a, &event)
	return seq, done, ok, false
}

// maxDetachedAsks bounds the detached approvals of a session, the one shown and
// those that wait their turn.
const maxDetachedAsks = 32

// ErrExited refuses what only a running session does.
var ErrExited = errors.New("the session has ended")

// ErrDetachedAsksFull refuses a detached approval past maxDetachedAsks.
var ErrDetachedAsksFull = fmt.Errorf("the user has yet to answer %d other requests of this session", maxDetachedAsks)

// detachedAsk is an approval the agent does not wait for.
type detachedAsk struct {
	approval    *protocol.Approval
	shown, done chan struct{}
	announced   bool // shown is closed
}

// DetachedApproval tells what becomes of a detached approval: Shown is closed
// once its turn comes and the user is asked it, and Done once it is withdrawn.
type DetachedApproval struct {
	Shown, Done <-chan struct{}
}

// HoldDetachedApproval asks the user a, such as save_meta_prompt or a layout
// change, while the agent goes on: its status and its turns leave a alone. What
// the agent waits on is shown before it, and several are shown in the order
// they came, each until ClearDetachedApproval or the session's exit.
func (s *Session) HoldDetachedApproval(a *protocol.Approval) (DetachedApproval, error) {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	switch {
	case s.state == protocol.StateExited:
		return DetachedApproval{}, ErrExited
	case len(s.detachedAsks) >= maxDetachedAsks:
		return DetachedApproval{}, ErrDetachedAsksFull
	}
	ask := &detachedAsk{approval: a, shown: make(chan struct{}), done: make(chan struct{})}
	s.detachedAsks = append(s.detachedAsks, ask)
	s.recomputeLocked(time.Now())
	return DetachedApproval{Shown: ask.shown, Done: ask.done}, nil
}

// ReplaceDetachedApproval has a stand in the place of the detached approval
// called id, which says something else by now, and reports whether it did. An
// answer to the one replaced finds none by its ID, so that the user never
// answers what they did not see.
func (s *Session) ReplaceDetachedApproval(id string, a *protocol.Approval) bool {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	i := slices.IndexFunc(s.detachedAsks, func(ask *detachedAsk) bool { return ask.approval.GetId() == id })
	if i < 0 || a == nil {
		return false
	}
	s.detachedAsks[i].approval = a
	s.recomputeLocked(time.Now())
	return true
}

// ClearDetachedApproval withdraws the detached approval of the ID, shown or
// waiting its turn, without altering the session's current agent status.
func (s *Session) ClearDetachedApproval(id string) {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	i := slices.IndexFunc(s.detachedAsks, func(ask *detachedAsk) bool { return ask.approval.GetId() == id })
	if i < 0 {
		return
	}
	close(s.detachedAsks[i].done)
	s.detachedAsks = slices.Delete(s.detachedAsks, i, i+1)
	s.recomputeLocked(time.Now())
}

// shownApprovalLocked is the approval the user is asked now, with the agent of
// the status: the one it waits on, else the detached one whose turn it is.
func (s *Session) shownApprovalLocked(status protocol.AgentStatus) *protocol.Approval {
	if ask := s.shownDetachedLocked(status); ask != nil {
		return ask.approval
	}
	return s.approval
}

// shownDetachedLocked is the first detached approval, unless the agent itself
// waits on the user, in an approval or in its terminal: front-ends show an
// approval in place of a question there, and take the agent to be at work
// beside one.
func (s *Session) shownDetachedLocked(status protocol.AgentStatus) *detachedAsk {
	if len(s.detachedAsks) == 0 || s.approval != nil || s.question.open || status == protocol.AgentWaiting || s.dialogLocked() != nil {
		return nil
	}
	return s.detachedAsks[0]
}

// announceDetachedLocked tells of the detached approval the user is asked now,
// the first time its turn comes.
func (s *Session) announceDetachedLocked() {
	ask := s.shownDetachedLocked(s.pub.status)
	if ask == nil || ask.announced {
		return
	}
	ask.announced = true
	close(ask.shown)
	if event := s.approvalRequestedLocked(ask.approval); s.lifecycleWantedLocked(event.Kind) {
		event.Session = s.infoLocked()
		s.pendingLifecycle = append(s.pendingLifecycle, event)
	}
}

func (s *Session) setApprovalLocked(a *protocol.Approval) LifecycleEvent {
	s.approval = a
	s.approvalDone = make(chan struct{})
	s.recomputeLocked(time.Now())
	if a == nil {
		return LifecycleEvent{}
	}
	return s.approvalRequestedLocked(a)
}

func (s *Session) approvalRequestedLocked(a *protocol.Approval) LifecycleEvent {
	id := a.GetId()
	if id == "" {
		s.approvalNumber++
		id = "request-" + strconv.FormatUint(s.approvalNumber, 10)
	}
	return LifecycleEvent{Kind: LifecycleApprovalRequested, ApprovalID: id, ApprovalTool: a.GetTool()}
}

func (s *Session) holdApprovalLocked(a *protocol.Approval, event *LifecycleEvent) (seq int64, done <-chan struct{}, ok bool) {
	seq = max(time.Now().UnixNano(), s.statusSeq+1, s.workEndedAt+1)
	if !s.reportStatusLocked(protocol.AgentWaiting, seq) {
		return 0, nil, false
	}
	*event = s.setApprovalLocked(a)
	return seq, s.approvalDone, true
}

// FinishApproval cannot clear a newer request or overwrite a newer turn.
func (s *Session) FinishApproval(seq int64, id string, status protocol.AgentStatus) {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	if s.state != protocol.StateExited && s.approval != nil && s.statusSeq == seq && s.approval.GetId() == id {
		s.clearApprovalLocked()
		s.status, s.statusAt = status, time.Now()
		s.recomputeLocked(s.statusAt)
	}
}

// endWorkLocked records that the turn ended at, and refuses work reported
// from before it. The caller recomputes.
func (s *Session) endWorkLocked(at time.Time) {
	s.workEndedAt = max(s.workEndedAt, at.UnixNano())
	if protocol.AtWork(s.status) {
		s.status, s.statusAt = protocol.AgentIdle, at
	}
}

// Prompted reports whether the agent has ended a turn in its conversation, or
// is on one: it was told something then.
func (s *Session) Prompted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pub.turns > s.convTurns || s.pub.inTurn
}

// Turn names the turn the agent itself is on, its subagents aside: 0 for none.
func (s *Session) Turn() uint64 {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	s.recomputeLocked(time.Now())
	return s.turn
}

// Turns is how many turns the agent has ended.
func (s *Session) Turns() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pub.turns
}

// clearApprovalsLocked withdraws every approval, as the session exits.
func (s *Session) clearApprovalsLocked() {
	s.clearApprovalLocked()
	for _, ask := range s.detachedAsks {
		close(ask.done)
	}
	s.detachedAsks = nil
}

// clearApprovalLocked withdraws the approval the agent waits on; the caller
// recomputes, which announces it.
func (s *Session) clearApprovalLocked() {
	s.approval = nil
	if s.approvalDone != nil {
		close(s.approvalDone)
		s.approvalDone = nil
	}
}

// ReportActivity reconciles the bound log and its children, as a has them,
// independently of whether a client is reading chat. Historical turns never
// restart work.
func (s *Session) ReportActivity(id string, a transcript.ActivityState) {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	if s.state == protocol.StateExited || s.conversationID != id {
		return
	}
	if a.Status != "" && !a.At.Before(s.started) {
		s.reportStatusLocked(a.Status, a.At.UnixNano())
	}
	s.lastMessage = a.Said
	s.queueLocked(a.Queued)
	s.settleToldLocked(a.Heard, a.Acted)
	s.childLogs = a.Agents
	s.recomputeLocked(time.Now())
}

// ReportSubagent is a child's own lifecycle, ordered independently of its
// siblings and parent. A child's Stop never ends the parent's turn.
func (s *Session) ReportSubagent(conversation, id string, running bool, seq int64) {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	if s.state == protocol.StateExited || (conversation != "" && s.conversationID != "" && s.conversationID != conversation) || seq <= s.childHooks[id].seq {
		return
	}
	if s.childHooks == nil {
		s.childHooks = map[string]childStatus{}
	}
	s.childHooks[id] = childStatus{running, seq}
	s.recomputeLocked(time.Now())
}

func (s *Session) updateChildrenLocked(now time.Time) {
	running := false
	for _, child := range s.childHooks {
		running = running || child.live(now)
	}
	for _, child := range s.childLogs {
		if hook, hooked := s.childHooks[child.GetId()]; !hooked || (hook.running && !hook.live(now)) {
			running = running || child.GetRunning()
		}
	}
	if s.agentsWorking && !running && s.status == protocol.AgentDone {
		s.statusAt = now
	}
	s.agentsWorking = running
}

// LastOutput is when the program last printed; zero before it has.
func (s *Session) LastOutput() time.Time {
	if ns := s.lastOutput.Load(); ns != 0 {
		return time.Unix(0, ns)
	}
	return time.Time{}
}

// SetName names the session, "" for none.
func (s *Session) SetName(name string) {
	s.mu.Lock()
	changed := s.name != name
	s.name = name
	if changed {
		s.changedLocked()
	}
	s.mu.Unlock()
}

// SetNameRev updates the session's live name ordered by persisted Meta.Rev.
// Once userNamed is set, subsequent non-user (auto/MCP) updates are rejected,
// and lower-Rev updates never overwrite higher-Rev updates in memory.
func (s *Session) SetNameRev(name string, rev uint64, userNamed bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !userNamed && s.userNamed {
		return false
	}
	if rev > 0 {
		if rev < s.nameRev {
			return false
		}
		s.nameRev = rev
	}
	if userNamed {
		s.userNamed = true
	}
	if s.name != name {
		s.name = name
		s.changedLocked()
	}
	return true
}

// TrySetAutoNameNoRecord atomically applies an auto/agent-assigned name on a
// live session that has no persisted sessionstore Record.
func (s *Session) TrySetAutoNameNoRecord(name, expectedPrevAuto string, allowOverwriteAnyAuto bool) (curName string, applied bool, blockedByUser bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.userNamed {
		return s.name, false, true
	}
	if !allowOverwriteAnyAuto {
		if expectedPrevAuto == "" {
			if s.name != "" {
				return s.name, false, false
			}
		} else if s.name != "" && s.name != expectedPrevAuto {
			return s.name, false, false
		}
	}
	if s.name == name {
		return s.name, false, false
	}
	s.name = name
	s.changedLocked()
	return s.name, true, false
}

// SetTitle gives the session the title its program set before it started
// again, until it sets one of its own.
func (s *Session) SetTitle(title string) {
	s.mu.Lock()
	s.title = title
	s.mu.Unlock()
}

// AutoTitle returns the session's auto-generated or agent-reported title.
func (s *Session) AutoTitle() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.autoTitle
}

// SetAutoTitle sets the session's auto_title unconditionally (e.g. from an ACP
// SessionInfoUpdate or restored saved metadata).
func (s *Session) SetAutoTitle(title string) {
	s.mu.Lock()
	changed := s.autoTitle != title
	s.autoTitle = title
	if changed {
		s.changedLocked()
	}
	s.mu.Unlock()
}

// SetAutoTitleIfEmpty atomically sets auto_title only when both name and
// auto_title are currently empty.
func (s *Session) SetAutoTitleIfEmpty(title string) bool {
	if title == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.name != "" || s.autoTitle != "" {
		return false
	}
	s.autoTitle = title
	s.changedLocked()
	return true
}

// PostNotice records a daemon-generated notice on the session and notifies
// watching front-ends.
func (s *Session) PostNotice(title, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited {
		return
	}
	s.noticeSeq++
	s.notice = &protocol.Notice{Title: title, Body: body, Seq: s.noticeSeq}
	s.changedLocked()
}

// Write sends input to the agent.
func (s *Session) Write(p []byte) (int, error) {
	return s.write(p, true)
}

// LastInput is when anything was last written to the agent; zero before.
func (s *Session) LastInput() time.Time {
	if ns := s.lastInput.Load(); ns != 0 {
		return time.Unix(0, ns)
	}
	return time.Time{}
}

// AtPrompt reports whether the agent waits at its prompt, as its own hooks
// last said, and since when: its turn done or not yet begun, nothing asked
// of the user. Subagents it left working do not keep it from a prompt.
func (s *Session) AtPrompt() (bool, time.Time) {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	now := time.Now()
	s.recomputeLocked(now)
	if s.state != protocol.StateRunning {
		return false, time.Time{}
	}
	// As the status is made, but for its subagents: a dialog the screen
	// shows is not a prompt, which typing would answer.
	status, at := s.deriveLocked(now, false)
	return status == protocol.AgentIdle || status == protocol.AgentDone, at
}

// BracketedPaste reports whether the program currently asks for bracketed paste.
func (s *Session) BracketedPaste() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state == protocol.StateRunning && s.term.Terminal().ModeEnabled(gostty.ModeBracketedPaste)
}

// Prompt gives the agent text as the composer does: pasted, then Enter.
// Text of several lines needs a program that takes bracketed pastes, which
// would otherwise run each line as a prompt of its own.
func (s *Session) Prompt(text string) error {
	s.mu.Lock()
	if s.state == protocol.StateExited {
		s.mu.Unlock()
		return errors.New("session: exited")
	}
	bracketed := s.term.Terminal().ModeEnabled(gostty.ModeBracketedPaste)
	s.mu.Unlock()
	if !bracketed && strings.ContainsAny(text, "\r\n") {
		return errors.New("session: the program takes no bracketed paste for lines")
	}
	return s.Send(text, []byte{'\r'})
}

// pasteGap is how long a paste of n bytes stands before the keys sent
// after it, as Enter: a program that takes a burst of input as a paste
// would take them as part of it, and not submit. A Windows console hands
// a program a paste as a key event a character, which it may still be
// reading when the gap, counted from the write, has passed: Codex there
// tells a paste by its burst alone, and its Enter would be a new line. The
// gap there is longer, and grows with the paste.
func pasteGap(n int) time.Duration {
	if goruntime.GOOS != "windows" {
		// Short messages settle in 200ms; scale gently for multi-KB pastes so
		// TUI frameworks finish ingesting the bracketed paste before Enter.
		return min(200*time.Millisecond+time.Duration(n/4096)*50*time.Millisecond, time.Second)
	}
	return min(500*time.Millisecond+time.Duration(n)*time.Millisecond/4, 2*time.Second)
}

// EncodeEnter returns the Enter key sequence matching this session's live
// terminal modes (including Kitty keyboard flags), falling back to "\r".
func (s *Session) EncodeEnter() []byte {
	if s.headless {
		return []byte{'\r'}
	}
	keys, err := s.encodeKeys([]input.Key{input.KeyEnter})
	if err != nil || len(keys) == 0 {
		return []byte{'\r'}
	}
	return keys
}

// Send pastes text, if any, then types keys, if any, pasteGap after it.
// Text goes to the agent's own prompt, as a message: from a view over it,
// as a subagent's, the agent is first taken back there.
func (s *Session) Send(text string, keys []byte) error {
	if text != "" {
		s.recall()
	}
	unsent := s.tell(text, bytes.Equal(keys, []byte{'\r'}) || bytes.Equal(keys, s.EncodeEnter()))
	if err := s.send(text, keys); err != nil {
		unsent()
		return err
	}
	return nil
}

// isTurnActiveForSubmitMode reports whether the session's main agent is
// actively mid-turn (protocol.AtWork or terminal busy indicator) right now.
// When idle, SubmitWithMode falls back to normal Enter submission instead of
// mid-turn Queue/Steer keys (such as Tab on Codex or Ctrl+X Enter on Claude).
func (s *Session) isTurnActiveForSubmitMode() bool {
	s.mu.Lock()
	defer s.unlockLifecycle(nil)
	if s.state != protocol.StateRunning {
		return false
	}
	now := time.Now()
	s.recomputeLocked(now)
	mainStatus, _ := s.deriveLocked(now, false)
	if protocol.AtWork(mainStatus) {
		return true
	}
	if s.progress.Busy(now) {
		return true
	}
	if mainStatus == "" && s.screen != nil && s.term != nil {
		if text, err := s.plainTextLocked(); err == nil {
			if r := s.screen.rules.Detect(detect.Input{Screen: text, Title: s.title}); r.State == detect.Working {
				return true
			}
		}
	}
	return false
}

// SubmitWithMode submits text using the driver's resolved keymap sequence for
// mode (SubmitDefault, SubmitSteer, or SubmitQueue). If the PTY agent is idle
// at submission time, it falls back cleanly to normal Enter submission so
// mid-turn queue keys (e.g. Tab on Codex) never strand text in an idle prompt.
func (s *Session) SubmitWithMode(text string, mode agent.SubmitMode) (err error) {
	if mode == agent.SubmitDefault {
		return s.Send(text, s.EncodeEnter())
	}
	if s.headless {
		return errors.New("session: headless session does not accept PTY key submission")
	}
	qs, ok := registry.As[agent.QueueSteer](s.spec.Agent)
	if !ok {
		return fmt.Errorf("agent %q does not support mid-turn queue/steer submission", s.spec.Agent)
	}
	if text != "" {
		s.recall()
	}
	unsent := s.tell(text, true)
	defer func() {
		if err != nil {
			unsent()
		}
	}()
	if !s.isTurnActiveForSubmitMode() {
		return s.send(text, s.EncodeEnter())
	}
	kc := s.KeymapContext()
	steps, err := qs.SubmitSteps(mode, kc)
	if err != nil {
		return err
	}
	if text != "" {
		if _, _, err := s.paste(text, true); err != nil {
			return err
		}
		if len(steps) > 0 {
			time.Sleep(pasteGap(len(text)))
		}
	}
	return s.writeChordSteps(steps, true)
}

// InterruptSteps returns per-step encoded chord slices that interrupt an active
// turn on this session, honoring the user's configured TUI keybindings and live
// terminal keyboard protocol flags.
func (s *Session) InterruptSteps() [][]byte {
	km := s.KeymapContext()
	if e, ok := registry.Lookup(s.spec.Agent); ok {
		return agent.InterruptStepsFor(e.Driver, km)
	}
	if keys, err := s.EncodeNamedKeys([]string{"Escape"}); err == nil && len(keys) > 0 {
		return [][]byte{keys}
	}
	return [][]byte{{0x1b}}
}

// InterruptBytes returns the key sequence that interrupts an active turn on
// this session, honoring the user's configured TUI keybindings and live
// terminal keyboard protocol flags.
func (s *Session) InterruptBytes() []byte {
	return agent.JoinChordSteps(s.InterruptSteps())
}

// SendInterrupt writes the session's resolved turn-interrupt chord steps to the
// PTY (honoring chordEscapeGap for multi-step Escape-prefixed bindings), or
// returns an error when the interrupt shortcut is explicitly unbound.
func (s *Session) SendInterrupt() error {
	steps := s.InterruptSteps()
	if len(steps) == 0 {
		return errors.New("interrupt shortcut is unbound in the agent's keybindings")
	}
	return s.writeChordSteps(steps, true)
}

// PasteGap is how long a paste of n bytes should settle before trailing keys
// (such as Enter) are written to the terminal.
func (*Session) PasteGap(n int) time.Duration { return pasteGap(n) }

// send is Send as typed, wherever the screen is.
func (s *Session) send(text string, keys []byte) error {
	return s.sendWithGen(text, keys, true)
}

func (s *Session) sendWithGen(text string, keys []byte, bumpUser bool) error {
	if text != "" {
		if _, _, err := s.paste(text, bumpUser); err != nil {
			return err
		}
	}
	if len(keys) == 0 {
		return nil
	}
	if text != "" {
		time.Sleep(pasteGap(len(text)))
	}
	_, err := s.write(keys, bumpUser)
	return err
}

// Paste sends text to the agent as a paste: bracketed when its program
// enabled bracketed paste, plain otherwise, its line breaks meant. A
// paste's own end marker, which would let the rest run as if typed, is
// refused.
func (s *Session) Paste(text string) error {
	_, _, err := s.paste(text, true)
	return err
}

// Resize changes the PTY and terminal dimensions together.
func (s *Session) Resize(cols, rows uint16) error { return s.ResizeCells(cols, rows, 0, 0) }

// ResizeCells changes the PTY and terminal dimensions together, with a
// cell's size in pixels, which zero keeps as it was: the PTY says the
// window's size in pixels from it, as programs that draw images ask, and
// the terminal sizes images placed in cells by it.
func (s *Session) ResizeCells(cols, rows, cellW, cellH uint16) error {
	if cols == 0 || rows == 0 {
		return errors.New("session: zero window size")
	}
	s.mu.Lock()
	if cellW == 0 || cellH == 0 {
		cellW, cellH = s.spec.CellWidth, s.spec.CellHeight
	}
	if s.proc != nil {
		if err := s.proc.resize(cols, rows, cellW, cellH); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	if s.state == protocol.StateExited {
		s.mu.Unlock()
		return nil // its screen is kept as it was left
	}
	if cols == s.spec.Cols && rows == s.spec.Rows && cellW == s.spec.CellWidth && cellH == s.spec.CellHeight {
		s.mu.Unlock()
		return nil // a size report for no change would be a lie
	}
	s.spec.Cols, s.spec.Rows = cols, rows
	s.spec.CellWidth, s.spec.CellHeight = cellW, cellH
	// Through the stream, not the terminal: a program that asked for
	// in-band size reports (mode 2048) is owed one, which only the stream
	// queues.
	stream := s.term.Stream()
	if err := stream.ResizeCells(cols, rows, uint32(cellW), uint32(cellH)); err != nil {
		s.mu.Unlock()
		return err
	}
	s.queueRepliesLocked(stream)
	needCheckpoint := wantsCheckpoint(s.proc)
	s.mu.Unlock()
	if needCheckpoint {
		s.sendCheckpoint()
	}
	return nil
}

// SetColors makes c the colours the session's terminal answers a program
// asking for them: its default foreground, background and ANSI palette,
// and whether it is dark, which a program that subscribed (mode 2031) is
// told when it changes.
func (s *Session) SetColors(c *protocol.TerminalColors) {
	if c == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited {
		return
	}
	s.colors = proto.CloneOf(c)
	term := s.term.Terminal()
	applyTerminalColors(term, c)
	scheme := gostty.ColorSchemeLight
	if c.GetDark() {
		scheme = gostty.ColorSchemeDark
	}
	if s.reattachedNoColorSync {
		s.reattachedNoColorSync = false
		s.scheme = &scheme
		return
	}
	if s.scheme == nil || *s.scheme != scheme {
		s.scheme = &scheme
		stream := s.term.Stream()
		stream.ColorSchemeChanged(scheme)
		s.queueRepliesLocked(stream)
	}
}

// Snapshot renders the current screen. Styled output replays colors and
// styles; plain output is the text only.
func (s *Session) Snapshot(styled bool) (*protocol.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked(styled)
}

// snapshotLocked is the screen as Snapshot gives it: as the program left
// it, once it exited.
func (s *Session) snapshotLocked(styled bool) (*protocol.Snapshot, error) {
	switch {
	case s.state != protocol.StateExited:
		return s.renderLocked(styled)
	case styled:
		return s.finalStyled, nil
	default:
		return s.finalPlain, nil
	}
}

// renderLocked renders the active screen with its scrollback, as a
// client attaching replays it.
func (s *Session) renderLocked(styled bool) (*protocol.Snapshot, error) {
	var text string
	var err error
	if styled {
		if text, err = s.term.FormatString(gostty.FormatOptions{Format: gostty.FormatterFormatVt, Cursor: true}); err == nil {
			text = modesAround(s.term.Terminal(), text)
		}
	} else {
		text, err = s.term.FormatString(gostty.FormatOptions{Format: gostty.FormatterFormatPlain})
	}
	if err != nil {
		return nil, err
	}
	return &protocol.Snapshot{
		SessionId:     s.spec.ID,
		Cols:          uint32(s.spec.Cols),
		Rows:          uint32(s.spec.Rows),
		Text:          text,
		Styled:        styled,
		Title:         s.title,
		Progress:      s.progress.Snapshot(time.Now()),
		ProgramStatus: proto.CloneOf(s.progStatus),
	}, nil
}

// releaseTermLocked keeps the screen as the agent left it, for an exited
// session to be attached to and read, and releases the terminal.
func (s *Session) releaseTermLocked() {
	s.finalPlain, _ = s.renderLocked(false)
	s.finalStyled, _ = s.renderLocked(true)
	s.finalCaptureVT, _ = captureFinalVTLocked(s.term)
	_ = s.term.Close()
}

// plainTextLocked is the text the screen shows, without its styles: the
// rows on screen and none of the scrollback above them. What the agent
// shows now is read from it; a dialog it answered, scrolled up, is not
// shown. It costs the screen's size, not the scrollback's, as it is read
// on every tick of the screen's watch.
func (s *Session) plainTextLocked() (string, error) {
	return formatTerminal(s.term, gostty.FormatterFormatPlain, true, false)
}

// ScreenState returns the active plain-text terminal screen and title while
// the session is running.
func (s *Session) ScreenState() (screen, title string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != protocol.StateRunning {
		return "", "", false
	}
	text, err := s.plainTextLocked()
	if err != nil {
		return "", "", false
	}
	return text, s.title, true
}

// PlainTextUnwrapped renders the active screen and scrollback as plain text
// with soft-wrapped terminal rows joined back into logical lines.
func (s *Session) PlainTextUnwrapped() (string, error) {
	s.mu.Lock()
	if s.state == protocol.StateExited {
		vt, cols, rows, colors := s.finalCaptureVT, s.spec.Cols, s.spec.Rows, s.colors
		s.mu.Unlock()
		return replayCaptureVT(vt, cols, rows, colors, gostty.FormatterFormatPlain, false, true)
	}
	defer s.mu.Unlock()
	return formatTerminal(s.term, gostty.FormatterFormatPlain, false, true)
}

// StyledScreen renders the rows the active screen shows, without the
// scrollback, with their SGR styles and soft-wrapped rows joined back into
// logical lines. It costs the screen's size, not the scrollback's, so it
// can run on every tick of a poller.
func (s *Session) StyledScreen() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited {
		return s.finalStyled.GetText(), nil
	}
	return formatTerminal(s.term, gostty.FormatterFormatVt, true, true)
}

// replayedModes are the DEC private modes a program sets that a terminal
// fed its screen must have too: how its keys and the mouse are encoded,
// and what it is told of. A TUI that asked for the mouse otherwise gets
// none, and its wheel scrolls the attaching terminal's scrollback instead.
// Each is true where a new terminal has it on.
var replayedModes = []struct {
	mode gostty.Mode
	on   bool
}{
	{gostty.ModeCursorKeys, false},
	{gostty.ModeCursorVisible, true},
	{gostty.ModeMouseEventX10, false},
	{gostty.ModeMouseEventNormal, false},
	{gostty.ModeMouseEventButton, false},
	{gostty.ModeMouseEventAny, false},
	{gostty.ModeMouseFormatUTF8, false},
	{gostty.ModeMouseFormatSgr, false},
	{gostty.ModeMouseFormatUrxvt, false},
	{gostty.ModeMouseFormatSgrPixels, false},
	{gostty.ModeMouseAlternateScroll, true},
	{gostty.ModeFocusEvent, false},
	{gostty.ModeBracketedPaste, false},
	{gostty.ModeReportColorScheme, false},
	{gostty.ModeInBandSizeReports, false},
}

// modesAround is a screen's text as a terminal must be fed it to be in the
// program's modes: on the alternate screen, where the program is on it,
// and after it the images the program placed on it, the Kitty keyboard
// flags it pushed and each mode it changed, set as it left them.
func modesAround(term *gostty.Terminal, text string) string {
	out, _ := modesAroundBudget(term, text, -1)
	return out
}

// Subscribe returns a view of the session's live PTY output. Subscribing to
// an exited session yields a subscription that is already closed.
func (s *Session) Subscribe() *Subscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.subscribeLocked()
}

// SubscribeSnapshot is Subscribe and Snapshot at one point of the output:
// what the subscription gives comes right after what the snapshot shows,
// nothing twice and nothing missed.
func (s *Session) SubscribeSnapshot(styled bool) (*Subscription, *protocol.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap, err := s.snapshotLocked(styled)
	if err != nil {
		return nil, nil, err
	}
	return s.subscribeLocked(), snap, nil
}

func (s *Session) subscribeLocked() *Subscription {
	sub := &Subscription{s: s, signal: make(chan struct{}, 1)}
	if s.state == protocol.StateExited {
		sub.closed = true
		return sub
	}
	sub.id = s.nextSub
	s.nextSub++
	s.subs[sub.id] = sub
	return sub
}

// Watched reports whether anything follows what the session prints: a
// front-end attached to its terminal, or an agent waiting on its output.
func (s *Session) Watched() bool {
	return s.SubscriberCount() > 0
}

// SubscriberCount returns the number of active live output subscribers on s.
func (s *Session) SubscriberCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.subs)
}

func newSessionTerminal(cols, rows uint16, maxDetachedLogBytes int64) (*gostty.Session, error) {
	if maxDetachedLogBytes <= 0 {
		return gostty.New(cols, rows)
	}
	const maxCap = 1 << 30
	clamped := min(maxDetachedLogBytes, maxCap)
	term, err := gostty.New(cols, rows, gostty.WithTerminalOptions(gostty.WithScrollbackMaxBytes(uint(clamped))))
	if err != nil {
		if errors.Is(err, gostty.ErrInvalidScrollbackLimit) || errors.Is(err, gostty.ErrScrollbackLimitOverflow) {
			if fallback, ferr := gostty.New(cols, rows, gostty.WithTerminalOptions(gostty.WithScrollbackMaxLines(0))); ferr == nil {
				return fallback, nil
			}
			return gostty.New(cols, rows)
		}
		return nil, err
	}
	return term, nil
}

// SubagentsWorking reports whether subagents the agent started are at
// work, as its hooks and its log say.
func (s *Session) SubagentsWorking() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agentsWorking
}

// Done is closed once the agent process has exited.
func (s *Session) Done() <-chan struct{} { return s.done }

// scopeEnv names a variable of a session's own in its program's
// environment, which every process it starts inherits, so that what it
// left running is found when the session is closed.
const scopeEnv = "MAKO_SCOPE"

// terminalResetSeq restores normal screen, clears mouse/paste/focus/kitty
// modes and screen contents before a restarted PTY TUI draws its first frame.
var terminalResetSeq = []byte("\x1b[?1003l\x1b[?1002l\x1b[?1000l\x1b[?1006l\x1b[?1007l\x1b[?1049l\x1b[<u\x1b[?2004l\x1b[?1004l\x1b[0 q\x1b[?25h\x1b[2J\x1b[H")

// Restart replaces the session's PTY process in place without ending the
// session or disconnecting attached subscribers. It stops the current PTY
// process (and sweeps its descendants), runs prepare while the session stays
// alive, and launches the returned command on a fresh PTY sized to the
// session's current dimensions. If prepare fails or the replacement fails to
// start, the session transitions cleanly to exited.
func (s *Session) Restart(prepare func(ctx context.Context) (argv []string, envOverrides map[string]string, err error)) error {
	if s.headless {
		return errors.New("session: headless session cannot restart PTY")
	}
	if prepare == nil {
		return errors.New("session: nil restart prepare function")
	}
	req := &restartRequest{
		prepare: prepare,
		done:    make(chan error, 1),
	}
	s.mu.Lock()
	if s.state != protocol.StateRunning || s.closing {
		s.mu.Unlock()
		return errors.New("session: not running")
	}
	if s.pendingRestart != nil || s.restarting {
		s.mu.Unlock()
		return errors.New("session: restart already in progress")
	}
	s.pendingRestart = req
	s.writeGen.Add(1)
	s.userGen.Add(1)
	p := s.proc
	onDown := s.spec.OnProcessDown
	s.mu.Unlock()

	if onDown != nil {
		onDown()
	}
	if p != nil {
		p.kill()
	}
	return <-req.done
}

// CloseRequested reports whether Mako initiated Close or Detach on this run.
func (s *Session) CloseRequested() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closing
}

// Detached reports whether the session was torn down via Detach rather than Close.
func (s *Session) Detached() bool { return s.detached.Load() }

// TransportLost reports whether a core controller connection dropped without
// confirming child exit while the underlying core still appears alive.
func (s *Session) TransportLost() bool { return s.transportLost.Load() }

// CanDetach reports whether the session is backed by a detached core or
// headless bridge that can survive daemon shutdown. Direct OS PTY sessions
// return false so daemon shutdown closes and sweeps them cleanly.
func (s *Session) CanDetach() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.headless {
		return s.spec.AgentProtocol != spec.ProtocolOMPRPC
	}
	return s.proc != nil && s.proc.sweepsInternally()
}

// Detach disconnects from the session non-destructively without killing the
// agent process or sweeping its descendants. On a Headless session, OnDetach is
// invoked once instead of OnClose. No-op if Close or Detach has already begun
// or the session has exited.
func (s *Session) Detach() error {
	if s.spec.AgentProtocol == spec.ProtocolOMPRPC {
		return s.Close()
	}
	s.checkpointMu.Lock()
	s.mu.Lock()
	if s.closing || s.state == protocol.StateExited {
		s.mu.Unlock()
		s.checkpointMu.Unlock()
		return nil
	}
	snap, hasCP := s.captureCheckpointLocked()
	s.detached.Store(true)
	s.closing = true
	if s.closeCh != nil {
		close(s.closeCh)
	}
	p := s.proc
	s.mu.Unlock()

	if s.headless {
		s.checkpointMu.Unlock()
		var err error
		s.detachHookOnce.Do(func() {
			if s.spec.OnDetach != nil {
				err = s.spec.OnDetach()
			}
		})
		s.ExitHeadless(0)
		<-s.done
		return err
	}

	if hasCP {
		s.checkpointBytes.Store(0)
		_ = snap.proc.sendCheckpoint(snap.seq, snap.cols, snap.rows, snap.cellW, snap.cellH, snap.title, snap.vt)
	}
	s.checkpointMu.Unlock()

	var err error
	if p != nil {
		if err = p.detach(); errors.Is(err, os.ErrClosed) {
			err = nil
		}
	}
	<-s.done
	return err
}

// Close terminates the agent, and every process it started that runs
// still, and releases the terminal.
func (s *Session) Close() error {
	s.mu.Lock()
	if s.detached.Load() {
		s.mu.Unlock()
		<-s.done
		return nil
	}
	if !s.closing {
		s.closing = true
		if s.closeCh != nil {
			close(s.closeCh)
		}
	}
	p := s.proc
	onDown := s.spec.OnProcessDown
	s.mu.Unlock()
	if !s.detached.Load() && onDown != nil {
		onDown()
	}
	if s.headless {
		var err error
		s.closeHookOnce.Do(func() {
			if s.spec.OnClose != nil {
				err = s.spec.OnClose()
			}
		})
		s.ExitHeadless(0)
		<-s.done
		return err
	}
	var err error
	if p != nil {
		p.kill()
		// The pump closes the terminal as the program exits, which may be
		// before this Close takes it out of s.proc: a terminal already closed
		// is that, not a failure.
		if err = p.Close(); errors.Is(err, os.ErrClosed) {
			err = nil
		}
	}
	<-s.done
	return err
}

// outputGrace is how long the terminal's output is read once the agent has
// exited: long enough for what it printed last, and no longer, as a
// process it left holding the terminal would otherwise keep the session
// from ever ending.
const outputGrace = time.Second

// pump copies PTY output into the terminal state and out to subscribers.
func (s *Session) pump() {
	defer close(s.done)

	var exitCode int64
	for {
		p := s.currentProc()
		scope := s.currentScope()

		// The agent is waited for as it exits, not once its terminal's output
		// ends, which a process it left in the background may hold off
		// forever. What it started is swept then, while its leader's id still
		// names its terminal's session: by the time the session is closed, that
		// id may be another process's, and its session another's too.
		exited := make(chan int64, 1)
		go func(p proc, scope string) {
			code := p.wait()
			if !s.Detached() && s.spec.OnProcessDown != nil {
				s.spec.OnProcessDown()
			}
			if !p.sweepsInternally() && !s.Detached() {
				sweep(scope, p.pid())
			}
			p.endOutput(outputGrace)
			exited <- code
		}(p, scope)

		buf := make([]byte, 32*1024)
		for {
			n, err := p.Read(buf)
			if n > 0 {
				var seq uint64
				if sp, ok := p.(seqProc); ok {
					seq = sp.readSeq()
				}
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				s.feedAndCommitSeq(chunk, seq)
				if wantsCheckpoint(p) && s.checkpointBytes.Add(uint64(n)) >= checkpointByteThreshold {
					s.triggerCheckpoint()
				}
			}
			if err != nil {
				break
			}
		}

		exitCode = <-exited
		if sp, ok := p.(seqProc); ok && sp.transportLost() {
			s.transportLost.Store(true)
			_ = p.detach()
		} else if s.Detached() {
			_ = p.detach()
		} else {
			_ = p.Close()
		}

		// Atomically check under s.mu whether an in-place Restart was requested
		// or the session is exiting for good.
		s.mu.Lock()
		s.proc = nil
		req := s.pendingRestart
		s.pendingRestart = nil
		closing := s.closing
		if req == nil || closing {
			s.state = protocol.StateExited
			s.clearApprovalsLocked()
			s.goal = nil
			s.jobProgress = nil
			s.fastModeSupported = false
			s.fastMode = false
			s.dynamicModels = nil
			s.dynamicModelVariants = nil
			s.tuiActions = nil
			s.exitCode = &exitCode
			s.progress = activity.Progress{}
			s.resetProgramStatusLocked()
			for id, sub := range s.subs {
				delete(s.subs, id)
				sub.closeLocked()
			}
			s.releaseTermLocked()

			s.recomputeLocked(time.Now())
			s.changedLocked()
			s.unlockLifecycle(nil)
			if req != nil {
				req.done <- errors.New("session: closed")
			}
			return
		}
		s.restarting = true
		s.mu.Unlock()

		if err := s.runRestart(req); err != nil {
			exitCode = 1
			s.mu.Lock()
			s.restarting = false
			s.state = protocol.StateExited
			s.clearApprovalsLocked()
			s.goal = nil
			s.jobProgress = nil
			s.fastModeSupported = false
			s.fastMode = false
			s.dynamicModels = nil
			s.dynamicModelVariants = nil
			s.tuiActions = nil
			s.exitCode = &exitCode
			s.progress = activity.Progress{}
			s.resetProgramStatusLocked()
			for id, sub := range s.subs {
				delete(s.subs, id)
				sub.closeLocked()
			}
			s.releaseTermLocked()

			s.recomputeLocked(time.Now())
			s.changedLocked()
			s.unlockLifecycle(nil)
			req.done <- err
			return
		}
		req.done <- nil
	}
}

func (s *Session) runRestart(req *restartRequest) error {
	rctx, cancel := context.WithCancel(context.Background())
	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-s.closeCh:
			cancel()
		case <-stopWatch:
		}
	}()
	argv, envOverrides, err := req.prepare(rctx)
	close(stopWatch)
	cancel()
	if err != nil {
		return err
	}
	if len(argv) == 0 {
		return errors.New("session: empty restart command")
	}

	var token [16]byte
	_, _ = rand.Read(token[:])
	newScope := hex.EncodeToString(token[:])

	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return errors.New("session: closed")
	}
	overrides := make(map[string]string, len(envOverrides)+1)
	maps.Copy(overrides, envOverrides)
	overrides[scopeEnv] = newScope
	newEnv := mergeEnv(s.env, overrides)
	cols, rows, cellW, cellH := s.spec.Cols, s.spec.Rows, s.spec.CellWidth, s.spec.CellHeight
	sessionID := s.spec.ID
	spawner := s.spec.Spawner
	usageAccount := s.spec.UsageAccount
	sshAgentSock := s.spec.SSHAgentSock
	sshAgentFallback := s.spec.SSHAgentFallback
	maxDetachedLogBytes := s.spec.MaxDetachedLogBytes
	workDir := s.spec.Project
	if s.spec.Remote {
		workDir = ""
	}
	s.mu.Unlock()

	var newRunID string
	var newProc proc
	if spawner != nil {
		var rtok [8]byte
		_, _ = rand.Read(rtok[:])
		newRunID = hex.EncodeToString(rtok[:])
		sctx, scancel := context.WithCancel(context.Background())
		stopSpawnWatch := make(chan struct{})
		go func() {
			select {
			case <-s.closeCh:
				scancel()
			case <-stopSpawnWatch:
			}
		}()
		newProc, err = spawner.Spawn(sctx, SpawnRequest{
			SessionID:           sessionID,
			RunID:               newRunID,
			Command:             slices.Clone(argv),
			Dir:                 workDir,
			Env:                 slices.Clone(newEnv),
			Scope:               newScope,
			Cols:                cols,
			Rows:                rows,
			CellWidth:           cellW,
			CellHeight:          cellH,
			UsageAccount:        usageAccount,
			SSHAgentSock:        sshAgentSock,
			SSHAgentFallback:    sshAgentFallback,
			MaxDetachedLogBytes: maxDetachedLogBytes,
		})
		close(stopSpawnWatch)
		scancel()
	} else {
		newProc, err = startProc(argv, workDir, newEnv, cols, rows)
	}
	if err != nil {
		return fmt.Errorf("session: restart %s: %w", argv[0], err)
	}

	s.mu.Lock()
	closing := s.closing
	onUp := s.spec.OnProcessUp
	onDown := s.spec.OnProcessDown
	s.mu.Unlock()
	if closing {
		if s.Detached() {
			_ = newProc.detach()
		} else {
			newProc.kill()
			_ = newProc.Close()
		}
		return errors.New("session: closed")
	}
	if onUp != nil {
		onUp(newProc.pid())
	}

	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		if onDown != nil {
			onDown()
		}
		if s.Detached() {
			_ = newProc.detach()
		} else {
			newProc.kill()
			_ = newProc.Close()
		}
		return errors.New("session: closed")
	}
	s.proc = newProc
	s.writeGen.Add(1)
	s.userGen.Add(1)
	s.appliedSeq = 0
	if newRunID != "" {
		s.spec.RunID = newRunID
	}
	s.restarting = false
	s.scope = newScope
	s.env = newEnv
	s.spec.Command = slices.Clone(argv)
	s.progress = activity.Progress{}
	hadHint := s.resumeHint != nil || s.spec.Restored
	s.resumeParser.Reset()
	s.resumeHint = nil
	s.spec.Restored = false
	onResumeHint := s.spec.OnResumeHint
	s.resetProgramStatusLocked()
	if s.screen != nil {
		s.screen.state = detect.Unknown
		s.screen.visible = false
		s.screen.pendingAt = time.Time{}
		s.screen.confirms = 0
		s.screen.dialog = nil
	}
	now := time.Now()

	s.endWorkLocked(now)
	s.recomputeLocked(now)
	s.unlockLifecycle(nil)
	if hadHint && onResumeHint != nil {
		onResumeHint(nil)
	}

	// Reset terminal modes on both daemon terminal and attached subscribers
	// before the restarted PTY process draws its initial screen.
	s.feed(terminalResetSeq)
	s.refreshTUIActions(true)
	return nil
}

func mergeEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		replaced := false
		if goruntime.GOOS == "windows" {
			for ok := range overrides {
				if strings.EqualFold(k, ok) {
					replaced = true
					break
				}
			}
		} else {
			_, replaced = overrides[k]
		}
		if replaced {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

func (s *Session) feed(chunk []byte) {
	s.feedAndCommitSeq(chunk, 0)
}

func (s *Session) feedAndCommitSeq(chunk []byte, seq uint64) {
	s.outputs.Add(1)
	s.outputBytes.Add(uint64(len(chunk)))
	now := time.Now()
	s.lastOutput.Store(now.UnixNano())
	s.mu.Lock()

	// Scan OSC 7501 first to collect any query end-offsets in chunk. In the
	// common case (no query) we write chunk once with zero slicing; when one or
	// more 7501 queries appear in the same chunk as other terminal queries (e.g.
	// DA1 sentinels), slicing at each query boundary preserves exact stream order
	// for replies.
	s.scanProgramStatusLocked(chunk, now, false)
	stream := s.term.Stream()
	if len(s.progQueryEnds) == 0 {
		if _, err := s.term.Write(chunk); err != nil && !errors.Is(err, io.ErrClosedPipe) {
			// A parse failure must not kill the session; the raw bytes still reach
			// attached front-ends, only the server-side screen falls behind.
			_ = err
		}
		s.queueRepliesLocked(stream)
	} else {
		pos := 0
		for _, qEnd := range s.progQueryEnds {
			if qEnd > pos {
				if _, err := s.term.Write(chunk[pos:qEnd]); err != nil && !errors.Is(err, io.ErrClosedPipe) {
					_ = err
				}
				s.queueRepliesLocked(stream)
			}
			s.queueProgramQueryReplyLocked()
			pos = qEnd
		}
		if pos < len(chunk) {
			if _, err := s.term.Write(chunk[pos:]); err != nil && !errors.Is(err, io.ErrClosedPipe) {
				_ = err
			}
			s.queueRepliesLocked(stream)
		}
	}
	if seq > s.appliedSeq {
		s.appliedSeq = seq
	}
	// The daemon's terminal is the one that answers the program's queries
	// (device attributes, cursor position, size reports): it sees every byte
	// and exists whether or not anyone is attached, so each query is answered
	// exactly once. Keep titles and progress for metadata and replay;
	// draining the rest keeps the queue from growing.
	for ev, err := range stream.EventValues() {
		if err != nil {
			break
		}
		switch ev.Kind {
		case gostty.StreamEventTitleChanged:
			s.title = ev.Title
		case gostty.StreamEventBell:
			s.bells++
			s.changedLocked()
		case gostty.StreamEventDesktopNotification:
			s.noticeSeq++
			s.notice = &protocol.Notice{Title: ev.Title, Body: ev.Body, Seq: s.noticeSeq}
			s.changedLocked()
		}
		s.progress.Report(ev, now)
		// Interruptions need not run a Stop hook. An explicit removal is
		// evidence that the terminal's turn ended; silence alone is not.
		if ev.Kind == gostty.StreamEventProgressReport && ev.ProgressState == gostty.ProgressStateRemove {
			s.endWorkLocked(now)
			s.recomputeLocked(now)
		}
	}
	var (
		resumeChanged bool
		resumeHint    *resume.Hint
		onResumeHint  func(*resume.Hint)
	)
	if changed, hint := s.resumeParser.Feed(chunk, now); changed {
		s.resumeHint = hint.Clone()
		resumeChanged = true
		resumeHint = hint
		onResumeHint = s.spec.OnResumeHint
	}
	s.pushLocked(chunk)
	s.unlockLifecycle(nil)
	if resumeChanged && onResumeHint != nil {
		onResumeHint(resumeHint)
	}
}

// ResumeHint returns a copy of the latest OSC 7577 resume hint reported by
// this session's terminal output, or nil when none is active.
func (s *Session) ResumeHint() *resume.Hint {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resumeHint.Clone()
}

// ForegroundHint inspects the session's PTY foreground process group and
// returns a resume hint with SourceForeground when a child program is actively
// running in the foreground. Returns nil for headless, exited, or idle sessions.
func (s *Session) ForegroundHint() *resume.Hint {
	s.mu.Lock()
	if s.headless || s.state != protocol.StateRunning || s.proc == nil {
		s.mu.Unlock()
		return nil
	}
	p := s.proc
	s.mu.Unlock()

	argv, cwd, ok := foregroundProcessOf(p)
	if !ok || len(argv) == 0 {
		return nil
	}
	return &resume.Hint{
		Argv:      argv,
		CWD:       cwd,
		Source:    resume.SourceForeground,
		UpdatedAt: time.Now(),
	}
}

// Restored reports whether this session was started by replacing a shell with
// a trusted resumed program.
func (s *Session) Restored() bool {
	return s.spec.Restored
}

// EffectiveResumeHint returns the session's active OSC 7577 hint if present,
// falling back to foreground process inspection otherwise. For non-restored
// shell sessions currently at an idle shell prompt (p.idle() == true), any
// stale OSC 7577 hint is cleared and nil is returned.
func (s *Session) EffectiveResumeHint() *resume.Hint {
	s.mu.Lock()
	isShell := s.spec.Agent == "" || s.spec.Agent == "shell"
	restored := s.spec.Restored
	p := s.proc
	headless := s.headless
	running := s.state == protocol.StateRunning
	s.mu.Unlock()

	if isShell && !restored && !headless && running && p != nil && p.idle() {
		s.mu.Lock()
		var onResumeHint func(*resume.Hint)
		cleared := false
		if s.resumeHint != nil {
			s.resumeHint = nil
			s.resumeParser.Reset()
			cleared = true
			onResumeHint = s.spec.OnResumeHint
		}
		s.mu.Unlock()
		if cleared && onResumeHint != nil {
			onResumeHint(nil)
		}
		return nil
	}

	if hint := s.ResumeHint(); hint != nil {
		return hint
	}
	return s.ForegroundHint()
}

func (s *Session) initProgramScanner() {
	s.progScanner.OnQueryAt = func(endOffset int) {
		if s.headless || s.replies == nil || s.progSuppressAttention {
			return
		}
		s.progQueryEnds = append(s.progQueryEnds, endOffset)
	}
	s.progScanner.OnReport = func(rep osc7501.Report) {
		s.applyProgramStatusLocked(rep, s.progScanNow)
	}
}

func (s *Session) queueProgramQueryReplyLocked() {
	if s.headless || s.replies == nil {
		return
	}
	select {
	case s.replies <- []byte(osc7501.QueryReply):
	default:
	}
}

func (s *Session) scanProgramStatusLocked(chunk []byte, now time.Time, replay bool) {
	if s.progScanner.OnQueryAt == nil {
		s.initProgramScanner()
	}
	s.progQueryEnds = s.progQueryEnds[:0]
	s.progScanNow = now
	prevSuppress := s.progSuppressAttention
	s.progSuppressAttention = replay
	s.progScanner.Feed(chunk)
	s.progSuppressAttention = prevSuppress
}

func (s *Session) resetProgramStatusLocked() {
	s.progScanner.Reset()
	s.progTracker.Reset()
	s.progStatus = nil
}

func (s *Session) applyProgramStatusLocked(rep osc7501.Report, now time.Time) {
	if s.state == protocol.StateExited {
		return
	}
	s.progTracker.Apply(rep, now)
	eff, ok := s.progTracker.Effective()
	var next *protocol.ProgramStatus
	if ok {
		next = &protocol.ProgramStatus{
			State:     eff.State,
			Id:        eff.ID,
			Kind:      eff.Kind,
			App:       eff.App,
			Title:     eff.Title,
			Message:   eff.Message,
			Progress:  int32(eff.Progress),
			UpdatedAt: protocol.Time(eff.UpdatedAt),
		}
	}
	if !programStatusEqual(next, s.progStatus) {
		if next != nil {
			s.progStatusSeq++
			next.Seq = s.progStatusSeq
		}
		s.progStatus = next
		s.recomputeLocked(now)
	}
	// Enter the turn before recording its job: a new turn clears completed work.
	if s.progSuppressAttention || s.hasAgentDriverLocked() {
		return
	}
	switch j := rep.Job; {
	case j.Total > 0:
		s.reportJobProgressLocked(uint32(j.Done), uint32(j.Total), time.Duration(j.Minutes)*time.Minute, now)
		s.jobOfProgram = true
	case rep.State == osc7501.StateClear && rep.ID == "" && s.jobOfProgram && s.jobProgress != nil:
		s.jobProgress = nil
		s.changedLocked()
	}
}

// hasAgentDriverLocked reports whether this session is driven by a dedicated
// coding agent driver (hooks or screen rules), as opposed to a plain shell or
// general terminal session.
func (s *Session) hasAgentDriverLocked() bool {
	if s.screen != nil {
		return true
	}
	caps := s.spec.Caps | registry.Caps(s.spec.Agent)
	if s.spec.Remote {
		caps &^= protocol.CapChat | protocol.CapHooks | protocol.CapSubAgents
	}
	return caps&protocol.CapHooks != 0
}

// replyQueue is how many batches of replies may wait for a program that
// reads none of its input; those after it are dropped, as a program that
// reads nothing would not have seen them anyway.
const replyQueue = 64

// queueRepliesLocked takes what the terminal has answered and queues it
// for writeReplies.
func (s *Session) queueRepliesLocked(stream *gostty.Stream) {
	if s.headless || !stream.HasReplies() {
		return
	}
	var b bytes.Buffer
	if stream.WriteReplies(&b) != nil || b.Len() == 0 {
		return
	}
	select {
	case s.replies <- b.Bytes():
	default:
	}
}

// writeReplies types the terminal's replies to the program, in the order
// they were made, until the program exits.
func (s *Session) writeReplies() {
	for {
		select {
		case b := <-s.replies:
			_, _ = s.writeRawNoGen(b)
		case <-s.done:
			return
		}
	}
}

// pushLocked sends chunk to every front-end attached.
func (s *Session) pushLocked(chunk []byte) {
	for id, sub := range s.subs {
		if !sub.push(chunk) {
			// Dropped for falling too far behind; the front-end resyncs
			// from a snapshot rather than stalling the PTY for everyone.
			delete(s.subs, id)
		}
	}
}

// sessionEnv builds a child session's environment from the daemon's ambient
// environment with terminal identity reset, inherited session-scoped variables
// stripped, and this session's identity and explicit overrides applied.
func sessionEnv(ambient []string, sessionID, scope string, overrides map[string]string) []string {
	merged := make(map[string]string, len(overrides)+2)
	merged["MAKO_SESSION"] = sessionID
	merged[scopeEnv] = scope
	maps.Copy(merged, overrides)
	return agent.BuildChildEnv(terminalEnv(ambient), merged)
}

// terminalEnv is the daemon's environment as a session's program sees it:
// with the terminal described as the one it runs in, not whichever one the
// daemon was started from. That terminal is gostty, Ghostty's core, so it
// is named Ghostty, as of the release whose features it has; programs that
// look for a terminal by name, as claude does before it reports progress,
// then find what it supports.
func terminalEnv(environ []string) []string {
	out := make([]string, 0, len(environ)+4)
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "TERM", "TERM_PROGRAM", "TERM_PROGRAM_VERSION", "TERM_SESSION_ID", "COLORTERM",
			"LC_TERMINAL", "LC_TERMINAL_VERSION", "ITERM_SESSION_ID", "ITERM_PROFILE",
			"GHOSTTY_RESOURCES_DIR", "GHOSTTY_BIN_DIR", "GHOSTTY_SHELL_FEATURES",
			"KITTY_WINDOW_ID", "WT_SESSION", "VSCODE_INJECTION":
			continue
		}
		out = append(out, kv)
	}
	return append(out, "TERM=xterm-256color", "COLORTERM=truecolor",
		"TERM_PROGRAM=ghostty", "TERM_PROGRAM_VERSION="+ghosttyVersion)
}

// ghosttyVersion is the Ghostty release gostty's core is at least.
const ghosttyVersion = "1.2.0"

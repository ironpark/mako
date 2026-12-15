// Package sidequestion runs native PTY side-question commands (/btw or /side)
// against a live session.Session, verifies submission safety against the active
// viewport, and manages bounded per-session cleanup of aborted pastes.
//
// It depends exclusively on agent/session/protocol packages with zero daemon or
// sessionstore dependencies.
package sidequestion

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	// DefaultPoll is how often the PTY overlay is polled while waiting for a
	// native side-question answer.
	DefaultPoll = 80 * time.Millisecond
	// DefaultSettle is how long a completed native answer must stay stable
	// before it is accepted or paged further.
	DefaultSettle = 250 * time.Millisecond
	// DefaultExpandGap is how long keys that unfold a truncated overlay answer
	// are given to take effect before being sent again.
	DefaultExpandGap = time.Second
	// DefaultMaxPages bounds the pagination keys sent to read long native
	// overlay answers (such as Claude Code's Down arrow).
	DefaultMaxPages = 60
	// DefaultCleanupTimeout bounds background cleanup of an aborted paste.
	DefaultCleanupTimeout = 20 * time.Second
	// DefaultCleanupSettle is the initial settle window so an unpainted echo is
	// not mistaken for an already-empty or user-edited composer.
	DefaultCleanupSettle = 750 * time.Millisecond
	// DefaultCleanupPoll is how often background abort cleanup inspects the
	// active viewport.
	DefaultCleanupPoll = 80 * time.Millisecond
	// DefaultCleanupVerify is how long background cleanup waits after its
	// single clear attempt for the composer to redraw empty.
	DefaultCleanupVerify = 500 * time.Millisecond
)

// Timings configures polling, settling, pagination, and abort-cleanup windows
// for Runner. Zero or negative fields fall back to package defaults.
type Timings struct {
	Poll           time.Duration
	Settle         time.Duration
	DisableSettle  bool // when true, Settle == 0 is honored as zero instead of DefaultSettle
	ExpandGap      time.Duration
	MaxPages       int
	CleanupTimeout time.Duration
	CleanupSettle  time.Duration
	CleanupPoll    time.Duration
	CleanupVerify  time.Duration
}

// DefaultTimings returns a Timings populated with the package default windows.
func DefaultTimings() Timings {
	return Timings{
		Poll:           DefaultPoll,
		Settle:         DefaultSettle,
		ExpandGap:      DefaultExpandGap,
		MaxPages:       DefaultMaxPages,
		CleanupTimeout: DefaultCleanupTimeout,
		CleanupSettle:  DefaultCleanupSettle,
		CleanupPoll:    DefaultCleanupPoll,
		CleanupVerify:  DefaultCleanupVerify,
	}
}

func (t Timings) resolved() Timings {
	out := t
	if out.Poll <= 0 {
		out.Poll = DefaultPoll
	}
	if !out.DisableSettle && out.Settle <= 0 {
		out.Settle = DefaultSettle
	}
	if out.ExpandGap <= 0 {
		out.ExpandGap = DefaultExpandGap
	}
	if out.MaxPages <= 0 {
		out.MaxPages = DefaultMaxPages
	}
	if out.CleanupTimeout <= 0 {
		out.CleanupTimeout = DefaultCleanupTimeout
	}
	if out.CleanupSettle <= 0 {
		out.CleanupSettle = DefaultCleanupSettle
	}
	if out.CleanupPoll <= 0 {
		out.CleanupPoll = DefaultCleanupPoll
	}
	if out.CleanupVerify <= 0 {
		out.CleanupVerify = DefaultCleanupVerify
	}
	return out
}

// Runner executes native PTY side-question commands against running sessions
// and tracks per-session background abort-cleanup guards separately from
// request-level serialization so non-PTY side-question paths are never blocked.
//
// The zero value of Runner is ready to use.
type Runner struct {
	mu      sync.Mutex
	cleanup map[string]chan struct{}
}

// CleanupActive reports whether a background aborted-paste cleanup is currently
// active for sessionID.
func (r *Runner) CleanupActive(sessionID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, busy := r.cleanup[sessionID]
	return busy
}

func (r *Runner) acquireCleanup(sessionID string) (func(), bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cleanup == nil {
		r.cleanup = map[string]chan struct{}{}
	}
	if _, busy := r.cleanup[sessionID]; busy {
		return nil, false
	}
	done := make(chan struct{})
	r.cleanup[sessionID] = done
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			if r.cleanup[sessionID] == done {
				delete(r.cleanup, sessionID)
			}
			r.mu.Unlock()
			close(done)
		})
	}, true
}

// Ask runs a native PTY side-question command using DefaultTimings.
func (r *Runner) Ask(ctx, cleanupCtx context.Context, s *session.Session, sq agent.SideQuestion, question string) (string, error) {
	return r.AskWithTimings(ctx, cleanupCtx, s, sq, question, DefaultTimings())
}

// AskWithTimings runs a native side-question slash command in s's PTY only when
// the screen and session state allow it, reads (and expands/pages) the answer
// from the overlay, and closes the overlay cleanly.
//
// If aborted after PasteTracked with s.UserGen() unchanged, AskWithTimings
// synchronously installs the per-session cleanup guard BEFORE returning (so
// callers holding an outer request guard get a gap-free atomic handoff) and
// launches a bounded cleanup goroutine scoped to cleanupCtx.
func (r *Runner) AskWithTimings(ctx, cleanupCtx context.Context, s *session.Session, sq agent.SideQuestion, question string, timings Timings) (string, error) {
	t := timings.resolved()
	if r.CleanupActive(s.ID()) {
		return "", errors.New("previous side question paste cleanup is still in progress")
	}
	info := s.Info()
	if info.GetState() != protocol.StateRunning {
		return "", errors.New("session is not running")
	}
	if info.GetApproval() != nil {
		return "", errors.New("cannot ask a side question while an approval is pending")
	}
	if info.GetDialog() != nil {
		return "", errors.New("cannot ask a side question while a dialog is open")
	}
	if info.GetStatus() == protocol.AgentWaiting {
		return "", errors.New("cannot ask a side question while the agent is waiting for input")
	}
	if info.GetStatus() == protocol.AgentCompacting {
		return "", errors.New("cannot ask a side question while the agent is compacting the conversation")
	}

	screen, title, ok := s.ScreenState()
	if !ok {
		return "", errors.New("session is not running")
	}
	if canAsk, reason := sq.SideQuestionCanAsk(screen, title); !canAsk {
		if reason == "" {
			reason = "the agent cannot accept a side question right now"
		}
		return "", errors.New(reason)
	}

	cmd := sq.SideQuestionCommand(question)
	if cmd == "" {
		return "", errors.New("side question cannot be empty")
	}

	pasteWriteGen, pasteUserGen, err := s.PasteTracked(cmd)
	if err != nil {
		return "", err
	}
	gapTimer := time.NewTimer(s.PasteGap(len(cmd)))
	select {
	case <-gapTimer.C:
	case <-ctx.Done():
		gapTimer.Stop()
		r.handoffAbortedCleanup(cleanupCtx, s, sq, cmd, pasteUserGen, t)
		return "", ctx.Err()
	case <-s.Done():
		gapTimer.Stop()
		return "", errors.New("session exited before answering the side question")
	}
	// Atomically verify under Session.writeMu that no intervening PTY write,
	// approval, dialog, form, overlay, or compaction occurred during pasteGap
	// before encoding and sending Enter.
	var verifyErr error
	wrote, err := s.WriteIfGen(session.FenceWriteGen(pasteWriteGen), func(snap session.ViewportSnapshot) ([]byte, bool) {
		if err := VerifySubmitSnapshot(snap, sq, cmd); err != nil {
			verifyErr = err
			return nil, false
		}
		return snap.EncodeEnter(), true
	})
	if err != nil {
		return "", err
	}
	if !wrote {
		if s.UserGen() == pasteUserGen {
			r.handoffAbortedCleanup(cleanupCtx, s, sq, cmd, pasteUserGen, t)
		}
		if verifyErr != nil {
			return "", verifyErr
		}
		return "", errors.New("cannot submit side question: terminal input occurred before submission")
	}

	var seenOverlay bool
	dismissSteps := func(scr string) [][]byte {
		if kssq, ok := sq.(agent.KeymapStepSideQuestion); ok {
			return kssq.SideQuestionDismissStepsFor(scr, s.KeymapContext())
		}
		if ksq, ok := sq.(agent.KeymapSideQuestion); ok {
			if keys := ksq.SideQuestionDismissFor(scr, s.KeymapContext()); len(keys) > 0 {
				return [][]byte{keys}
			}
			return nil
		}
		if keys := sq.SideQuestionDismiss(scr); len(keys) > 0 {
			return [][]byte{keys}
		}
		return nil
	}
	dismissIfOpen := func() {
		if !seenOverlay {
			return
		}
		curInfo := s.Info()
		if curInfo.GetApproval() != nil || curInfo.GetDialog() != nil || curInfo.GetStatus() == protocol.AgentWaiting {
			return
		}
		cur, _, ok := s.ScreenState()
		if !ok {
			return
		}
		if steps := dismissSteps(cur); len(steps) > 0 {
			_ = s.WriteChordSteps(steps)
		}
	}

	tick := time.NewTicker(t.Poll)
	defer tick.Stop()

	// A pager's overlay can hold more of a done answer than it shows: each
	// read is joined to the answer so far, until a key shows nothing new.
	pager, _ := sq.(agent.SideQuestionPager)
	var (
		lastDoneAnswer string
		doneSince      time.Time
		lastExpand     time.Time
		merged         string
		pagedFrom      string // the answer on screen when more keys were sent
		pages          int
	)

	for {
		select {
		case <-ctx.Done():
			dismissIfOpen()
			if merged != "" {
				return merged, nil
			}
			return "", ctx.Err()
		case <-s.Done():
			return "", errors.New("session exited before answering the side question")
		case <-tick.C:
		}

		curScreen, _, ok := s.ScreenState()
		if !ok {
			return "", errors.New("session exited before answering the side question")
		}

		ans, state := sq.SideQuestionParse(curScreen)
		if state != agent.SideQuestionNone {
			seenOverlay = true
		}

		// An answer the overlay cut short is unfolded, and read once it is.
		if exp, ok := sq.(agent.SideQuestionExpander); ok && state != agent.SideQuestionNone && time.Since(lastExpand) >= t.ExpandGap {
			if keys := exp.SideQuestionExpand(curScreen); len(keys) > 0 {
				_, _ = s.Write(keys)
				lastExpand = time.Now()
				continue
			}
		}

		if state == agent.SideQuestionDone && strings.TrimSpace(ans) != "" {
			trimmed := strings.TrimSpace(ans)
			now := time.Now()
			if trimmed != lastDoneAnswer {
				lastDoneAnswer = trimmed
				doneSince = now
			}
			if t.Settle <= 0 || now.Sub(doneSince) >= t.Settle {
				merged = agent.MergeSideAnswer(merged, trimmed)
				if pager != nil && pages < t.MaxPages && (pages == 0 || trimmed != pagedFrom) {
					if keys := pager.SideQuestionMore(curScreen); len(keys) > 0 {
						if _, err := s.Write(keys); err != nil {
							return "", err
						}
						pagedFrom = trimmed
						pages++
						lastDoneAnswer, doneSince = "", time.Time{}
						continue
					}
				}
				if steps := dismissSteps(curScreen); len(steps) > 0 {
					_ = s.WriteChordSteps(steps)
				}
				return merged, nil
			}
			continue
		}

		lastDoneAnswer = ""
		doneSince = time.Time{}

		// If an approval or dialog popped up before the overlay ever appeared,
		// abort without sending Escape (which would affect the dialog/turn).
		if !seenOverlay {
			cur := s.Info()
			if cur.GetApproval() != nil || cur.GetDialog() != nil || cur.GetStatus() == protocol.AgentWaiting {
				return "", errors.New("side question cancelled because the agent is waiting for input")
			}
		}
	}
}

// handoffAbortedCleanup synchronously installs the per-session PTY cleanup
// guard before Ask returns, then runs a bounded goroutine that clears the
// aborted paste only when the driver proves exact, unambiguous composer
// ownership and userGen is unchanged.
func (r *Runner) handoffAbortedCleanup(baseCtx context.Context, s *session.Session, sq agent.SideQuestion, cmd string, pasteUserGen uint64, t Timings) {
	composer, ok := sq.(agent.SideQuestionComposer)
	if !ok || cmd == "" || s.UserGen() != pasteUserGen {
		return
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if baseCtx.Err() != nil {
		return
	}
	select {
	case <-s.Done():
		return
	default:
	}
	releaseCleanup, acquired := r.acquireCleanup(s.ID())
	if !acquired {
		return
	}
	go func() {
		defer releaseCleanup()
		r.runAbortedCleanup(baseCtx, s, composer, cmd, pasteUserGen, t)
	}()
}

func (r *Runner) runAbortedCleanup(baseCtx context.Context, s *session.Session, composer agent.SideQuestionComposer, cmd string, pasteUserGen uint64, t Timings) {
	ctx, cancel := context.WithTimeout(baseCtx, t.CleanupTimeout)
	defer cancel()

	poll := t.CleanupPoll
	if poll <= 0 {
		poll = 20 * time.Millisecond
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()

	var (
		emptySince       time.Time
		pendingSince     time.Time
		cleared          bool
		clearedAt        time.Time
		postClearUserGen uint64
	)

	step := func() (done bool) {
		if !cleared && s.UserGen() != pasteUserGen {
			return true
		}
		if cleared && s.UserGen() != postClearUserGen {
			return true
		}

		snap, ok := s.ViewportSnapshot()
		if !ok || snap.Info.GetState() != protocol.StateRunning {
			return true
		}
		if snap.Info.GetApproval() != nil ||
			snap.Info.GetDialog() != nil ||
			snap.Info.GetStatus() == protocol.AgentWaiting ||
			snap.Info.GetStatus() == protocol.AgentCompacting {
			emptySince = time.Time{}
			pendingSince = time.Time{}
			return cleared && time.Since(clearedAt) >= t.CleanupVerify
		}

		state := composer.InspectComposer(snap.Screen, snap.Title, snap.CursorX, snap.CursorY, snap.Cols, snap.Rows)
		now := time.Now()
		if !state.Active {
			emptySince = time.Time{}
			pendingSince = time.Time{}
			return cleared && now.Sub(clearedAt) >= t.CleanupVerify
		}

		if state.Text == "" {
			pendingSince = time.Time{}
			if cleared {
				return true
			}
			if emptySince.IsZero() {
				emptySince = now
			}
			return now.Sub(emptySince) >= t.CleanupSettle
		}

		emptySince = time.Time{}
		if cleared {
			// Strictly at most one clear attempt; wait briefly for redraw.
			return now.Sub(clearedAt) >= t.CleanupVerify
		}

		if state.Text != cmd {
			// Allow partial echo paint while the TUI ingests the paste, bounded
			// by CleanupSettle; abstain immediately on any other text.
			if strings.HasPrefix(cmd, state.Text) {
				if pendingSince.IsZero() {
					pendingSince = now
				}
				return now.Sub(pendingSince) >= t.CleanupSettle
			}
			return true
		}

		if !state.CursorAtEnd {
			// Cursor is not immediately after cmd (e.g. Vim Normal mode or user
			// cursor move); allow brief mid-redraw frames up to settle, then abstain.
			if pendingSince.IsZero() {
				pendingSince = now
			}
			return now.Sub(pendingSince) >= t.CleanupSettle
		}

		wrote, err := s.WriteIfGen(session.FenceUserGen(pasteUserGen), func(live session.ViewportSnapshot) ([]byte, bool) {
			if live.Info.GetState() != protocol.StateRunning ||
				live.Info.GetApproval() != nil ||
				live.Info.GetDialog() != nil ||
				live.Info.GetStatus() == protocol.AgentWaiting ||
				live.Info.GetStatus() == protocol.AgentCompacting {
				return nil, false
			}
			st := composer.InspectComposer(live.Screen, live.Title, live.CursorX, live.CursorY, live.Cols, live.Rows)
			if !st.Active || !st.CursorAtEnd || st.Text != cmd {
				return nil, false
			}
			keys := composer.ClearComposerKeys(cmd, func(names []string) []byte {
				b, encErr := live.EncodeNamedKeys(names)
				if encErr != nil {
					return nil
				}
				return b
			})
			if len(keys) == 0 || agent.ContainsForbiddenClearKey(keys) {
				return nil, false
			}
			return keys, true
		})
		if err != nil {
			return true
		}
		if !wrote {
			return s.UserGen() != pasteUserGen
		}
		cleared = true
		clearedAt = time.Now()
		postClearUserGen = s.UserGen()
		return false
	}

	if step() {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.Done():
			return
		case <-tick.C:
			if step() {
				return
			}
		}
	}
}

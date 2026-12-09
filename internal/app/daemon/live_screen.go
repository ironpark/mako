package daemon

import (
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/detect"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// screenLiveTailWindow bounds how much of the tail of a transcript file is
// inspected to find the latest logged assistant message for deduplication.
const screenLiveTailWindow = 256 << 10

// screenLivePoller feeds liveHub from a session's PTY screen buffer for agents
// that implement agent.ScreenLive (such as agy). It runs exclusively inside
// liveHub's single lookOut goroutine while at least one WatchChat follower is
// active, and performs screen extraction only when the session is actively
// working and its PTY output or transcript size changed.
type screenLivePoller struct {
	hub       *liveHub
	s         *session.Session
	driver    agent.ScreenLive
	baseline  agent.ScreenLiveBaseline
	turn      agent.ScreenLiveTurn
	status    agent.ScreenLiveStatus
	activity  agent.ScreenLiveActivity
	ghost     agent.ScreenGhost
	logs      agent.Logs
	turnState agent.TurnStateDecoder
	rules     *detect.Rules // the agent's screen rules, nil for none
	gen       uint64

	lastOutputs   uint64
	lastLogPath   string
	lastLogSize   int64
	hadLog        bool
	lastLogged    string
	lastUser      string
	lastUserAt    int64 // where lastUser's record starts in lastLogPath, -1 for none
	awaitingReply bool
	turnComplete  bool
	idleLogPath   string
	idleLogSize   int64
	// answeredPath and answeredAt are the transcript and record of the
	// prompt answered when the session was last seen idle (answeredAt -1
	// for none): while it is still the latest logged, the turn on screen
	// is a newer prompt's, not logged yet.
	answeredPath string
	answeredAt   int64
	// turnBegun is whether a prompt newer than the one answered at the
	// last idle read is logged, unanswered, while the session still reads
	// idle: an agent logs a prompt as it is sent, and its status reads
	// working only once its hooks or screen tell, so the screen is the
	// next turn's by then, of which no idle baseline may be taken.
	turnBegun       bool
	lastEmitted     string
	lastStatus      string
	lastGhost       string
	ghostOutputs    uint64
	hasGhostScan    bool
	wasWorking      bool
	idleOutputs     uint64
	hasIdleBaseline bool
	idleText        string
	idleTurns       int
	idlePrompt      string
	stepSeq         uint64
	step            string
}

// screenPollerFactory makes the per-tick screen poller of session s: one
// that reads an agent's in-flight reply off the screen (agent.ScreenLive),
// its ghost text suggestion (agent.ScreenGhost), or both. It returns nil
// when the agent does neither, and reports whether the poller reads the
// reply, which makes the look-out a screen-live one.
func screenPollerFactory(hub *liveHub, s *session.Session) (func(gen uint64) func(size func() int64) (bool, int64), bool) {
	driver, hasLive := agentreg.As[agent.ScreenLive](s.Agent())
	ghost, hasGhost := agentreg.As[agent.ScreenGhost](s.Agent())
	if !hasLive && !hasGhost {
		return nil, false
	}
	var baseline agent.ScreenLiveBaseline
	var turn agent.ScreenLiveTurn
	var status agent.ScreenLiveStatus
	var activity agent.ScreenLiveActivity
	if hasLive {
		baseline, _ = driver.(agent.ScreenLiveBaseline)
		turn, _ = driver.(agent.ScreenLiveTurn)
		status, _ = driver.(agent.ScreenLiveStatus)
		activity, _ = driver.(agent.ScreenLiveActivity)
	}
	logs, _ := agentreg.As[agent.Logs](s.Agent())
	turnState, _ := logs.(agent.TurnStateDecoder)
	var rules *detect.Rules
	if scr, ok := agentreg.As[agent.Screen](s.Agent()); ok {
		rules = scr.ScreenRules()
	}
	return func(gen uint64) func(size func() int64) (bool, int64) {
		p := &screenLivePoller{
			hub:       hub,
			s:         s,
			driver:    driver,
			baseline:  baseline,
			turn:      turn,
			status:    status,
			activity:  activity,
			ghost:     ghost,
			logs:      logs,
			turnState: turnState,
			rules:     rules,
			gen:       gen,

			lastUserAt: -1,
			answeredAt: -1,
		}
		return p.tick
	}, hasLive
}

// tick inspects the session once per liveTick. When working, it checks the log
// size and (when PTY outputs or the log changed) extracts the in-flight reply
// and activity status from the unwrapped terminal screen and updates liveHub.
// When running but not foreground-working, it clears any foreground preview,
// snapshots the idle screen baseline so the next turn cannot briefly flash the
// previous turn's response, and surfaces any active background Swarm/Agent
// activity rows via ScreenLiveActivity. All mutations are fenced by p.gen so a
// cancelled look-out can never clobber a newer one.
func (p *screenLivePoller) tick(size func() int64) (checked bool, logSize int64) {
	info := p.s.Info()
	running := info.GetState() == protocol.StateRunning
	working := running && info.GetStatus() == protocol.AgentWorking
	if !working {
		if !running {
			if p.lastEmitted != "" || p.lastStatus != "" {
				p.clear()
			}
			p.clearGhost()
			p.wasWorking = false
			p.lastOutputs = 0
			p.hadLog = false
			return false, 0
		}
		outputs := p.s.Outputs()
		wasWorking := p.wasWorking
		p.wasWorking = false
		if wasWorking {
			p.turnBegun = false
		}
		p.lastOutputs = 0
		p.hadLog = false
		// A suggestion is read only while the agent rests at its prompt:
		// not while it compacts, nor while it asks the user something.
		if status := info.GetStatus(); p.ghost != nil && (protocol.AtWork(status) || status == protocol.AgentWaiting) {
			p.clearGhost()
		} else if p.ghost != nil && !p.hub.hasNativeSuggestion(p.s.ID()) {
			if !p.hasGhostScan || outputs != p.ghostOutputs || wasWorking {
				p.ghostOutputs = outputs
				p.hasGhostScan = true
				if styled, err := p.s.StyledScreen(); err == nil {
					got := p.ghost.ExtractGhost(styled)
					if got != p.lastGhost {
						p.lastGhost = got
						p.hub.setSuggestionForGen(p.gen, p.s.ID(), got)
					}
				}
			}
		}
		if p.driver == nil {
			return false, 0
		}
		logRead := p.readIdleLog(size)
		needScan := !p.hasIdleBaseline || outputs != p.idleOutputs || p.lastEmitted != "" || wasWorking || logRead
		if !needScan {
			return false, 0
		}
		screen, err := p.s.PlainTextUnwrapped()
		if err != nil {
			if p.lastEmitted != "" || p.lastStatus != "" {
				p.clear()
			}
			return false, 0
		}
		// The baseline is of the answered turn at rest: the one taken stands
		// once the next has begun, as the log or the screen tells before
		// the status does.
		if !p.turnBegun && !p.screenAtWork(screen) {
			_, baseline, turn := p.extractors()
			if baseline != nil {
				p.idleText = baseline.ExtractBaseline(screen)
			}
			if turn != nil {
				p.idleTurns, p.idlePrompt = turn.ExtractTurn(screen)
			}
		}
		p.idleOutputs = outputs
		p.hasIdleBaseline = true

		var activity string
		if p.activity != nil {
			activity = p.activity.ExtractActivity(screen)
		}
		switch {
		case activity == "":
			if p.lastEmitted != "" || p.lastStatus != "" {
				p.clear()
			}
		case p.lastEmitted == "" && activity == p.lastStatus:
			// Unchanged background activity; nothing to post.
		case p.lastEmitted == "" && p.lastStatus != "":
			if p.hub.takeForGen(p.gen, livePost{
				Session: p.s.ID(),
				Step:    p.step,
				Pieces:  []livePiece{{Kind: "thinking", Index: 0, Text: activity}},
			}) {
				p.lastStatus = activity
			}
		default:
			p.stepSeq++
			p.step = fmt.Sprintf("screen:%d", p.stepSeq)
			if p.hub.takeForGen(p.gen, livePost{
				Session: p.s.ID(),
				Step:    p.step,
				Pieces:  []livePiece{{Kind: "thinking", Index: 0, Text: activity}},
			}) {
				p.lastEmitted = ""
				p.lastStatus = activity
			}
		}
		return false, 0
	}
	p.wasWorking = true
	p.clearGhost()
	if p.driver == nil {
		return false, 0
	}

	outputs := p.s.Outputs()
	logPath := p.s.TranscriptPath()
	logSize = size()

	logChanged := !p.hadLog || logPath != p.lastLogPath || logSize != p.lastLogSize
	if logChanged {
		p.lastLogPath = logPath
		p.lastLogSize = logSize
		p.hadLog = true
		p.readLog(logPath, logSize)
	}

	if outputs == p.lastOutputs && !logChanged {
		return true, logSize
	}

	screen, err := p.s.PlainTextUnwrapped()
	if err != nil {
		return true, logSize
	}
	p.lastOutputs = outputs

	driver, _, turn := p.extractors()
	var curTurns int
	var curPrompt string
	hasTurn := turn != nil
	if hasTurn {
		curTurns, curPrompt = turn.ExtractTurn(screen)
	}

	extracted := driver.ExtractLive(screen, p.lastLogged)

	_, promptAnchored := p.driver.(agent.ScreenLivePrompt)

	// Gate A: When a new user prompt has already been logged in the transcript
	// (awaitingReply == true) but the TUI has not yet painted that new prompt
	// into the conversation body, everything currently visible above the
	// composer still belongs to the previous turn and must be suppressed.
	// Drivers implementing agent.ScreenLivePrompt already anchor the latest
	// echo against p.lastUser (including collapsed paste placeholders) and fail
	// closed on mismatch, so the heuristic screenPromptMatches fallback applies
	// only to non-anchored drivers.
	if extracted != "" && hasTurn && p.awaitingReply && p.lastUser != "" {
		if p.hasIdleBaseline {
			if curTurns <= p.idleTurns {
				extracted = ""
			}
		} else if !promptAnchored && curPrompt != "" && !strings.HasPrefix(curPrompt, "/") && !screenPromptMatches(curPrompt, p.lastUser) {
			extracted = ""
		}
	}

	// Gate B: Suppress pre-turn idle baseline text (including viewport-shifted
	// subsets/supersets/overlaps when the spinner or composer box resizes) until
	// the TUI paints the new prompt or genuine new reply text appears.
	if p.idleText != "" {
		samePromptTurn := hasTurn && curTurns <= p.idleTurns && curPrompt == p.idlePrompt
		switch {
		case extracted == "":
			// Only retire idleText once a new prompt turn actually appeared or
			// no stale prompt remains; if we suppressed above while still on
			// the old prompt turn, keep idleText armed.
			if !samePromptTurn {
				p.idleText = ""
			}
		case extracted == p.idleText ||
			driver.ExtractLive(screen, p.idleText) == "" ||
			isStaleOverlap(extracted, p.idleText, samePromptTurn):
			extracted = ""
		default:
			// Genuine new reply text appeared; retire the pre-turn baseline.
			p.idleText = ""
		}
	}
	var status string
	if p.status != nil {
		status = p.status.ExtractStatus(screen)
	}

	switch {
	case extracted == "" && status == "":
		if p.lastEmitted != "" || p.lastStatus != "" {
			p.clear()
		}
	case extracted == p.lastEmitted && status == p.lastStatus:
		// Unchanged; nothing to post.
	case extracted == "" && p.lastEmitted == "" && status != "" && p.lastStatus != "":
		// Activity status updated in place without a text block.
		if p.hub.takeForGen(p.gen, livePost{
			Session: p.s.ID(),
			Step:    p.step,
			Pieces:  []livePiece{{Kind: "thinking", Index: 0, Text: status}},
		}) {
			p.lastStatus = status
		}
	case extracted != "" && p.lastEmitted != "" && strings.HasPrefix(extracted, p.lastEmitted) && (status != "") == (p.lastStatus != ""):
		var pieces []livePiece
		if len(extracted) > len(p.lastEmitted) {
			pieces = append(pieces, livePiece{Kind: "text", Index: 0, Text: extracted[len(p.lastEmitted):]})
		}
		if status != p.lastStatus && status != "" {
			pieces = append(pieces, livePiece{Kind: "thinking", Index: 1, Text: status})
		}
		if p.hub.takeForGen(p.gen, livePost{
			Session: p.s.ID(),
			Step:    p.step,
			Pieces:  pieces,
		}) {
			p.lastEmitted = extracted
			p.lastStatus = status
		}
	default:
		p.stepSeq++
		p.step = fmt.Sprintf("screen:%d", p.stepSeq)
		var pieces []livePiece
		nextIdx := int32(0)
		if extracted != "" {
			pieces = append(pieces, livePiece{Kind: "text", Index: nextIdx, Text: extracted})
			nextIdx++
		}
		if status != "" {
			pieces = append(pieces, livePiece{Kind: "thinking", Index: nextIdx, Text: status})
		}
		if p.hub.takeForGen(p.gen, livePost{
			Session: p.s.ID(),
			Step:    p.step,
			Pieces:  pieces,
		}) {
			p.lastEmitted = extracted
			p.lastStatus = status
		}
	}
	return true, logSize
}

func (p *screenLivePoller) clear() {
	p.stepSeq++
	p.step = fmt.Sprintf("screen:%d", p.stepSeq)
	_ = p.hub.takeForGen(p.gen, livePost{Session: p.s.ID(), Step: p.step})
	p.lastEmitted = ""
	p.lastStatus = ""
}

func (p *screenLivePoller) clearGhost() {
	p.hasGhostScan = false
	if p.lastGhost != "" {
		p.lastGhost = ""
		p.hub.setSuggestionForGen(p.gen, p.s.ID(), "")
	}
}

// lastLoggedAssistantText returns the latest logged assistant message text from
// path across turns, or "" if none.
func lastLoggedAssistantText(path string, logs agent.Logs) string {
	return lastLoggedTurn(path, logs).LastAssistant
}

// readLog reads the latest logged turn of the transcript at path, of size
// bytes.
func (p *screenLivePoller) readLog(path string, size int64) {
	if path != "" && size > 0 {
		st := lastLoggedTurn(path, p.logs)
		p.lastLogged = st.LastAssistant
		p.lastUser = st.LastUser
		p.lastUserAt = st.LastUserAt
		p.awaitingReply = st.AwaitingReply
		p.turnComplete = st.Complete
	} else {
		p.lastLogged, p.lastUser, p.lastUserAt, p.awaitingReply, p.turnComplete = "", "", -1, false, false
	}
}

// readIdleLog reads the transcript, when it changed, while the session is
// idle, so the idle screen is read against the user's latest prompt as a
// working one is, and notes the prompt answered by then: one the next
// turn's screen may not be read against until its own prompt is logged.
// A newer prompt logged since the one answered, before the session reads
// working, begins its turn (turnBegun) until it is answered or the session
// works. It reports whether it read the transcript.
func (p *screenLivePoller) readIdleLog(size func() int64) bool {
	path := p.s.TranscriptPath()
	var n int64
	if path != "" {
		n = size()
	}
	if p.hasIdleBaseline && path == p.idleLogPath && n == p.idleLogSize {
		return false
	}
	p.idleLogPath, p.idleLogSize = path, n
	answeredPath, answeredAt := p.answeredPath, p.answeredAt
	p.readLog(path, n)
	p.turnBegun = p.awaitingReply && (p.turnBegun ||
		answeredAt >= 0 && path == answeredPath && p.lastUserAt != answeredAt)
	p.answeredPath, p.answeredAt = path, -1
	if p.lastUser != "" && (p.turnComplete || !p.awaitingReply) {
		p.answeredAt = p.lastUserAt
	}
	return true
}

// screenAtWork reports whether screen shows the agent at work, by its
// screen rules.
func (p *screenLivePoller) screenAtWork(screen string) bool {
	return p.rules != nil && p.rules.Detect(detect.Input{Screen: screen}).State == detect.Working
}

// extractors are the poller's reply, baseline and turn extractors for the
// user's latest logged prompt: anchored to it when the agent can be
// (agent.ScreenLivePrompt), its plain ones otherwise or with none logged.
// answered is enabled only on working ticks (p.wasWorking == true) so idle
// ExtractBaseline capture and Gate B remain intact. For drivers that implement
// agent.TurnStateDecoder, answered reflects raw-record turn completion
// (keeping reactive wakeup turns open); otherwise it falls back to the prompt
// last seen answered while idle.
func (p *screenLivePoller) extractors() (agent.ScreenLive, agent.ScreenLiveBaseline, agent.ScreenLiveTurn) {
	driver, baseline, turn := p.driver, p.baseline, p.turn
	pp, ok := driver.(agent.ScreenLivePrompt)
	if !ok || p.lastUser == "" {
		return driver, baseline, turn
	}
	var answered bool
	if p.wasWorking {
		if p.turnState != nil {
			answered = p.turnComplete
		} else {
			answered = p.answeredAt >= 0 && p.lastUserAt == p.answeredAt && p.lastLogPath == p.answeredPath
		}
	}
	driver = pp.ForPrompt(p.lastUser, answered)
	if b, ok := driver.(agent.ScreenLiveBaseline); ok && baseline != nil {
		baseline = b
	}
	if t, ok := driver.(agent.ScreenLiveTurn); ok && turn != nil {
		turn = t
	}
	return driver, baseline, turn
}

// lastLoggedTurn reads the tail of path and returns the latest logged turn
// state: the latest assistant message text across turns, the latest user
// prompt text and record offset (-1 for none), whether the conversation is
// awaiting the first assistant reply to that prompt, and (when logs implements
// agent.TurnStateDecoder) whether the latest user turn is definitively
// complete at the raw-record level.
func lastLoggedTurn(path string, logs agent.Logs) agent.TurnState {
	empty := agent.TurnState{LastUserAt: -1}
	if path == "" || logs == nil {
		return empty
	}
	f, err := os.Open(path)
	if err != nil {
		return empty
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return empty
	}
	var offset int64
	if fi.Size() > screenLiveTailWindow {
		offset = fi.Size() - screenLiveTailWindow
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return empty
		}
	}

	reader := agent.BorrowReader(f)
	var long []byte
	defer func() { agent.GiveBack(reader, long) }()

	pos := offset
	if offset > 0 {
		// Discard the leading partial line after seeking into the middle.
		n, err := agent.SkipRecord(reader)
		if err != nil {
			return empty
		}
		pos += n
	}

	if tsd, ok := logs.(agent.TurnStateDecoder); ok {
		scan := tsd.NewTurnStateScanner()
		for {
			at := pos
			line, err := agent.ReadRecord(reader, &long)
			if size, ok := agent.SkippedRecord(err); ok {
				pos += size
				continue
			}
			pos += int64(len(line))
			if len(line) > 0 {
				scan.Line(line, at)
			}
			if err != nil {
				break
			}
		}
		return scan.State()
	}

	st := empty
	dec := logs.NewDecoder()
	for {
		at := pos
		line, err := agent.ReadRecord(reader, &long)
		if size, ok := agent.SkippedRecord(err); ok {
			pos += size
			continue
		}
		pos += int64(len(line))
		if len(line) > 0 {
			for _, msg := range dec.Line(line) {
				switch msg.GetRole() {
				case "assistant":
					if t := strings.TrimSpace(msg.GetText()); t != "" {
						st.LastAssistant = t
						st.AwaitingReply = false
					}
				case "user":
					if t := strings.TrimSpace(msg.GetText()); t != "" {
						st.LastUser, st.LastUserAt = t, at
						st.AwaitingReply = true
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	return st
}

// screenPromptMatches reports whether the latest user prompt echoed on screen
// corresponds to the latest logged user prompt (tolerating whitespace
// normalization and multi-line/truncated terminal echoes).
func screenPromptMatches(screenPrompt, loggedUser string) bool {
	ns := normalizeCompactText(screenPrompt)
	nu := normalizeCompactText(loggedUser)
	if ns == "" || nu == "" {
		return false
	}
	if ns == nu {
		return true
	}
	// Multi-line or long user prompts may be partially echoed or wrapped on screen.
	if strings.HasPrefix(nu, ns) || strings.HasPrefix(ns, nu) {
		return utf8.RuneCountInString(ns) >= 4 || ns == nu
	}
	return false
}

// isStaleOverlap detects when extracted text still belongs to the pre-turn
// idleText even after the viewport shifted by a few lines (e.g. when a spinner
// appeared or a multi-line draft shrank on submit).
func isStaleOverlap(extracted, idleText string, samePromptTurn bool) bool {
	na := normalizeCompactText(extracted)
	nb := normalizeCompactText(idleText)
	if na == "" || nb == "" {
		return false
	}
	if na == nb {
		return true
	}
	// Bidirectional containment covers both a scrolled-off tail and a newly
	// uncovered superset when the composer box shrinks on submit.
	minLen := min(utf8.RuneCountInString(na), utf8.RuneCountInString(nb))
	if minLen >= 12 && (strings.Contains(nb, na) || strings.Contains(na, nb)) {
		return true
	}
	if !samePromptTurn {
		return false
	}
	// On the exact same prompt turn, check whether a substantial prefix or
	// suffix overlaps (covers top+bottom 1-line shift simultaneously).
	ra := []rune(na)
	rb := []rune(nb)
	const probe = 24
	if len(ra) >= probe && len(rb) >= probe {
		if strings.Contains(nb, string(ra[:probe])) || strings.Contains(nb, string(ra[len(ra)-probe:])) {
			return true
		}
	}
	return false
}

func normalizeCompactText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSpace := true
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		b.WriteRune(r)
		inSpace = false
	}
	return strings.TrimSpace(b.String())
}

package transcript

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	// DefaultHandoffBudgetTokens is the default token budget for a mid-session
	// agent handoff context slice.
	DefaultHandoffBudgetTokens = 16000
	// MinHandoffBudgetTokens prevents degenerate handoff slices that cannot
	// even carry the original request and latest turn.
	MinHandoffBudgetTokens = 1000
	// MaxHandoffBudgetTokens bounds handoff slice size to avoid overwhelming
	// target agent context windows or PTY paste buffers.
	MaxHandoffBudgetTokens = 128000

	// maxHandoffLogRead bounds sequential full-log reads for handoff and MCP
	// turn inspection so unusually large logs cannot exhaust daemon memory.
	maxHandoffLogRead  = 16 << 20
	maxHandoffHeadRead = 128 << 10
	maxHandoffMessages = 4000

	// MaxBranchDraftBytes caps raw un-truncated user turn prompt text preserved
	// during sequential branch scans so prompts > maxText (32 KiB) up to
	// hostDraftMax (64 KiB) hash and seed without "\n…" truncation.
	MaxBranchDraftBytes = 64 << 10

	// maxBranchStreamMessages and maxBranchStreamBytes bound in-memory message
	// retention during sequential branch streaming while still counting exact
	// 0-based user turn ordinals from byte 0.
	maxBranchStreamMessages = maxHandoffMessages * 2
	maxBranchStreamBytes    = maxHandoffLogRead
)

// NormalizeHandoffBudget clamps a requested token budget into the supported
// range, returning DefaultHandoffBudgetTokens when tokens <= 0.
func NormalizeHandoffBudget(tokens int) int {
	if tokens <= 0 {
		return DefaultHandoffBudgetTokens
	}
	return min(max(tokens, MinHandoffBudgetTokens), MaxHandoffBudgetTokens)
}

// EstimateTokens estimates token count for text using a fast, deterministic
// heuristic: ~4 ASCII bytes per token and ~1 token per multi-byte rune
// (rune >= 0x80) so Korean/CJK and other non-ASCII scripts are not
// underestimated.
func EstimateTokens(s string) int {
	if s == "" {
		return 0
	}
	asciiBytes := 0
	nonASCII := 0
	for _, r := range s {
		if r < utf8.RuneSelf {
			asciiBytes++
		} else {
			nonASCII++
		}
	}
	return (asciiBytes+3)/4 + nonASCII
}

// TurnMeta identifies which agent segment produced a sequence of turns.
type TurnMeta struct {
	Segment int
	Agent   string
	Profile string
	Model   string
}

// TurnPart is one chronological assistant text or tool call entry inside a Turn.
type TurnPart struct {
	Kind string // "text" or "tool"
	Text string
	Tool TurnTool
}

// Turn is one user-initiated conversation turn grouped from native messages.
type Turn struct {
	Index     int // 1-based turn index across the full session
	Segment   int // 0-based handoff segment index
	Agent     string
	Profile   string
	Model     string
	User      string
	Assistant []string
	Tools     []TurnTool
	Parts     []TurnPart
}

// TurnTool is one tool call (with merged output, if completed) inside a Turn.
type TurnTool struct {
	Tool     string
	Kind     string
	Detail   string
	Result   string
	Error    bool
	ExitCode *int32
	Pending  bool
}

// ReadAllBound reads up to maxHandoffLogRead / maxHandoffMessages from the
// verified conversation log at path (preserving Turn 1 from a bounded head
// slice plus the tail window when the file exceeds maxHandoffLogRead), merging
// tool outputs onto their calls. Unlike ReadBound, it preserves earlier turns
// beyond the 200-message UI window so handoff slices and MCP turn lookups can
// reach Turn 1 and intermediate turns.
func ReadAllBound(info *protocol.SessionInfo, path string) (msgs []*protocol.ChatMessage, truncated bool, err error) {
	a, ok := logsFor(info.GetAgent(), path)
	if err := verify(a, ok, info, path); err != nil {
		return nil, false, err
	}
	return readAllLog(path, a)
}

// BranchAnchor identifies the target user turn to branch from inside one
// conversation segment. At least one of MessageID or PromptSHA256 must be set.
type BranchAnchor struct {
	HasUserTurn  bool   // true when UserTurn is an exact 0-based user turn ordinal
	UserTurn     int    // 0-based user turn ordinal in the target segment
	MessageID    string // optional expected ChatMessage.Id
	PromptSHA256 string // optional expected protocol.PromptSHA256 hex digest (lowercase)
}

var (
	// ErrBranchAnchorNotFound indicates the requested user turn index or anchor
	// was not found in the transcript segment.
	ErrBranchAnchorNotFound = errors.New("target turn anchor not found in transcript")
	// ErrBranchAnchorMismatch indicates the user turn at UserTurn did not match
	// MessageID or PromptSHA256.
	ErrBranchAnchorMismatch = errors.New("target turn anchor does not match current transcript")
	// ErrBranchAnchorAmbiguous indicates more than one user turn matched when
	// HasUserTurn is false.
	ErrBranchAnchorAmbiguous = errors.New("target turn anchor is ambiguous")
)

// GoalAtCutoff captures the folded goal state strictly before a user turn or
// at the end of a segment. HasEvent is true once at least one goal event has
// been observed in the segment (distinguishing "no goal events seen" from
// "a goal was observed and later completed/cleared").
type GoalAtCutoff struct {
	HasEvent   bool
	ActiveText string
}

// SequentialSegment holds the sequentially-scanned message sequence of one
// verified conversation log. When scanned with a non-nil BranchAnchor,
// Messages, FinalGoal, and PriorModel contain ONLY records strictly BEFORE
// the selected user turn T's record (zero post-T messages, tool results,
// goals, or model changes).
type SequentialSegment struct {
	Messages       []*protocol.ChatMessage
	FinalGoal      GoalAtCutoff // folded goal state at EOF (anchor == nil) or strictly before turn T (anchor != nil)
	PriorModel     string       // last observed model strictly before cutoff (or EOF when anchor == nil)
	ResolvedTurn   int          // 0-based user turn ordinal T (when anchor != nil)
	DraftPrompt    string       // raw un-truncated user prompt text for turn T, capped at MaxBranchDraftBytes
	TotalUserTurns int          // exact sequential count of user turns strictly before cutoff (or total when anchor == nil)
	Truncated      bool         // true if in-memory pre-cutoff messages were compacted to stay bounded
}

func clipDisplayText(s string) string {
	if len(s) > maxText {
		return trimUTF8(s, maxText) + "\n…"
	}
	return s
}

func clipRawDraft(s string) string {
	if len(s) > MaxBranchDraftBytes {
		return trimUTF8(s, MaxBranchDraftBytes)
	}
	return s
}

func promptMatchesSHA(rawFull, displayText, wantSHA string) bool {
	if protocol.PromptSHA256(rawFull) == wantSHA {
		return true
	}
	if displayText != rawFull && protocol.PromptSHA256(displayText) == wantSHA {
		return true
	}
	return false
}

func anchorMatches(anchor *BranchAnchor, msgID, rawFull, displayText string) bool {
	if anchor == nil || (anchor.MessageID == "" && anchor.PromptSHA256 == "") {
		return false
	}
	if anchor.MessageID != "" && msgID != anchor.MessageID {
		return false
	}
	if anchor.PromptSHA256 != "" && !promptMatchesSHA(rawFull, displayText, anchor.PromptSHA256) {
		return false
	}
	return true
}

func approxMsgBytes(m *protocol.ChatMessage) int {
	if m == nil {
		return 0
	}
	return len(m.GetText()) + len(m.GetResult()) + len(m.GetDetail()) + len(m.GetTool()) + len(m.GetId()) + 64
}

// branchFold streams decoded transcript records sequentially, resolving an
// optional BranchAnchor while guaranteeing that ZERO messages, tool results,
// goal events, or model updates at or after user turn T's record can ever be
// folded into pre-cutoff state.
type branchFold struct {
	tools  agent.Tools
	goals  agent.LogGoals
	usage  agent.Usage
	convID string
	anchor *BranchAnchor

	messages      []*protocol.ChatMessage
	retainedBytes int
	truncated     bool
	calls         map[string]*protocol.ChatMessage
	tracker       goalTracker
	sawGoalEvent  bool
	usageTotals   protocol.Usage
	userTurns     int

	matched      bool
	matchCount   int
	resolvedTurn int
	draftPrompt  string
	frozenGoal   GoalAtCutoff
	frozenModel  string
	frozenTurns  int
	stop         bool
	err          error
}

func newBranchFold(a agent.Logs, convID string, anchor *BranchAnchor) *branchFold {
	var norm *BranchAnchor
	if anchor != nil {
		cp := *anchor
		cp.MessageID = strings.TrimSpace(cp.MessageID)
		cp.PromptSHA256 = strings.ToLower(strings.TrimSpace(cp.PromptSHA256))
		norm = &cp
	}
	f := &branchFold{
		convID: convID,
		anchor: norm,
		calls:  map[string]*protocol.ChatMessage{},
	}
	if a != nil {
		f.tools, _ = a.(agent.Tools)
		f.goals, _ = a.(agent.LogGoals)
		f.usage = a.NewUsage()
	}
	if norm != nil {
		if norm.MessageID == "" && norm.PromptSHA256 == "" {
			f.stop = true
			f.err = ErrBranchAnchorNotFound
		} else if norm.HasUserTurn && norm.UserTurn < 0 {
			f.stop = true
			f.err = ErrBranchAnchorNotFound
		}
	}
	return f
}

func (f *branchFold) snapshotGoal() GoalAtCutoff {
	if !f.sawGoalEvent {
		return GoalAtCutoff{}
	}
	if g := f.tracker.snapshot(); g.Active() {
		return GoalAtCutoff{HasEvent: true, ActiveText: g.GetText()}
	}
	return GoalAtCutoff{HasEvent: true}
}

func (f *branchFold) freezeCutoff(turnIdx int, rawFull string) {
	f.matched = true
	f.matchCount = 1
	f.resolvedTurn = turnIdx
	f.draftPrompt = clipRawDraft(rawFull)
	f.frozenGoal = f.snapshotGoal()
	f.frozenModel = f.usageTotals.GetModel()
	f.frozenTurns = f.userTurns
	f.calls = nil
}

func (f *branchFold) compact() {
	if len(f.messages) > maxBranchStreamMessages {
		f.messages, _ = trimHandoffMessages(f.messages, maxHandoffMessages)
		f.truncated = true
	}
	f.retainedBytes = 0
	for _, m := range f.messages {
		f.retainedBytes += approxMsgBytes(m)
	}
	targetBytes := maxBranchStreamBytes / 2
	for f.retainedBytes > maxBranchStreamBytes && len(f.messages) > 2 {
		nextCap := max(len(f.messages)/2, 2)
		f.messages, _ = trimHandoffMessages(f.messages, nextCap)
		f.truncated = true
		f.retainedBytes = 0
		for _, m := range f.messages {
			f.retainedBytes += approxMsgBytes(m)
		}
		if f.retainedBytes <= targetBytes {
			break
		}
	}
	f.calls = map[string]*protocol.ChatMessage{}
	for _, m := range f.messages {
		if m != nil && m.GetRole() == "tool" && !m.GetOutput() && m.GetId() != "" {
			f.calls[m.GetId()] = m
		}
	}
}

func (f *branchFold) takeRecord(line []byte, decoded []*protocol.ChatMessage) {
	if f.stop {
		return
	}
	if f.anchor != nil && f.matched {
		// Pre-cutoff state is frozen; scan subsequent user turns ONLY for
		// ambiguity detection when HasUserTurn is false.
		for _, m := range decoded {
			if m == nil || m.GetRole() != "user" {
				continue
			}
			rawFull := m.GetText()
			if anchorMatches(f.anchor, m.GetId(), rawFull, clipDisplayText(rawFull)) {
				f.matchCount++
				f.stop = true
				f.err = fmt.Errorf("%w (%d matching turns); load full history to disambiguate", ErrBranchAnchorAmbiguous, f.matchCount)
				return
			}
		}
		return
	}
	if f.anchor != nil {
		// Check whether this record contains the target user turn BEFORE folding
		// any message, tool result, goal, or usage from this record so nothing at
		// or after turn T's record position can leak into turns < T.
		u := f.userTurns
		for i, m := range decoded {
			if m == nil || m.GetRole() != "user" {
				continue
			}
			rawFull := m.GetText()
			displayText := clipDisplayText(rawFull)
			if f.anchor.HasUserTurn {
				if u == f.anchor.UserTurn {
					if !anchorMatches(f.anchor, m.GetId(), rawFull, displayText) {
						f.stop = true
						f.err = ErrBranchAnchorMismatch
						return
					}
					f.freezeCutoff(u, rawFull)
					f.stop = true
					return
				}
			} else if anchorMatches(f.anchor, m.GetId(), rawFull, displayText) {
				f.freezeCutoff(u, rawFull)
				for _, rem := range decoded[i+1:] {
					if rem == nil || rem.GetRole() != "user" {
						continue
					}
					rFull := rem.GetText()
					if anchorMatches(f.anchor, rem.GetId(), rFull, clipDisplayText(rFull)) {
						f.matchCount++
						f.stop = true
						f.err = fmt.Errorf("%w (%d matching turns); load full history to disambiguate", ErrBranchAnchorAmbiguous, f.matchCount)
						return
					}
				}
				return
			}
			u++
		}
	}

	for _, m := range decoded {
		if m == nil {
			continue
		}
		if m.GetRole() == "user" {
			f.userTurns++
		}
		m.Text = clipDisplayText(m.Text)
		m.Result = clipDisplayText(m.Result)
		if m.GetRole() == "tool" && m.GetOutput() && m.GetId() != "" {
			if call, ok := f.calls[m.GetId()]; ok {
				oldBytes := approxMsgBytes(call)
				call.Result, call.Error, call.ExitCode, call.Pending = m.GetText(), m.GetError(), m.ExitCode, false
				call.Detail = cmp.Or(call.GetDetail(), m.GetDetail())
				call.Images = append(call.Images, m.GetImages()...)
				if f.tools != nil {
					res, exit := f.tools.Output(call.GetKind(), call.GetResult())
					call.Result = clipDisplayText(res)
					if exit >= 0 {
						ec := int32(exit)
						call.ExitCode = &ec
					}
				}
				f.retainedBytes += approxMsgBytes(call) - oldBytes
				if f.retainedBytes > maxBranchStreamBytes {
					f.compact()
				}
				continue
			}
		}
		if m.GetRole() == "tool" && !m.GetOutput() && m.GetId() != "" {
			f.calls[m.GetId()] = m
			m.Pending = m.GetResult() == ""
		}
		f.messages = append(f.messages, m)
		f.retainedBytes += approxMsgBytes(m)
		if len(f.messages) > maxBranchStreamMessages || f.retainedBytes > maxBranchStreamBytes {
			f.compact()
		}
	}

	if f.goals != nil && len(line) > 0 {
		if ev, ok := f.goals.GoalEvent(line); ok {
			if ev.SessionID == "" {
				ev.SessionID = f.convID
			}
			f.tracker.take(ev, f.convID)
			if f.tracker.snapshot() != nil {
				f.sawGoalEvent = true
			}
		}
	}
	if f.usage != nil && len(line) > 0 {
		f.usage.Count(line, &f.usageTotals)
	}
}

func (f *branchFold) finish() (SequentialSegment, error) {
	if f.err != nil {
		return SequentialSegment{}, f.err
	}
	if f.anchor != nil {
		if !f.matched {
			return SequentialSegment{}, ErrBranchAnchorNotFound
		}
		return SequentialSegment{
			Messages:       f.messages,
			FinalGoal:      f.frozenGoal,
			PriorModel:     f.frozenModel,
			ResolvedTurn:   f.resolvedTurn,
			DraftPrompt:    f.draftPrompt,
			TotalUserTurns: f.frozenTurns,
			Truncated:      f.truncated,
		}, nil
	}
	return SequentialSegment{
		Messages:       f.messages,
		FinalGoal:      f.snapshotGoal(),
		PriorModel:     f.usageTotals.GetModel(),
		TotalUserTurns: f.userTurns,
		Truncated:      f.truncated,
	}, nil
}

// ReadFullSequential streams the verified conversation log at path sequentially
// from byte 0 without head+tail byte eliding, honoring ctx cancellation. When
// anchor is non-nil, folding of messages, tool results, goals, and model usage
// stops strictly BEFORE the selected user turn T's record so zero post-cutoff
// state can leak into turns < T, while preserving raw un-truncated user turn
// text (up to MaxBranchDraftBytes) for anchor hashing and draft seeding.
func ReadFullSequential(ctx context.Context, info *protocol.SessionInfo, path string, anchor *BranchAnchor) (SequentialSegment, error) {
	if ctx != nil && ctx.Err() != nil {
		return SequentialSegment{}, ctx.Err()
	}
	a, ok := logsFor(info.GetAgent(), path)
	if err := verify(a, ok, info, path); err != nil {
		return SequentialSegment{}, err
	}
	if err := homefs.CheckConfined(path); err != nil {
		return SequentialSegment{}, err
	}
	f, err := homefs.Open(path)
	if err != nil {
		return SequentialSegment{}, err
	}
	defer f.Close()

	dec := a.NewDecoder()
	fold := newBranchFold(a, info.GetConversationId(), anchor)
	if fold.stop {
		return fold.finish()
	}

	reader := agent.BorrowReader(f)
	var long []byte
	defer func() { agent.GiveBack(reader, long) }()

	for {
		if ctx != nil && ctx.Err() != nil {
			return SequentialSegment{}, ctx.Err()
		}
		line, err := agent.ReadRecord(reader, &long)
		if _, ok := agent.SkippedRecord(err); ok {
			continue
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return SequentialSegment{}, err
		}
		fold.takeRecord(line, dec.Line(line))
		if fold.stop {
			break
		}
	}
	return fold.finish()
}

func readAllLog(path string, a agent.Logs) ([]*protocol.ChatMessage, bool, error) {
	return readAllLogWithLimits(path, a, maxHandoffLogRead, maxHandoffHeadRead, maxHandoffMessages)
}

func readAllLogWithLimits(path string, a agent.Logs, maxRead, maxHeadRead int64, maxMessages int) ([]*protocol.ChatMessage, bool, error) {
	if err := homefs.CheckConfined(path); err != nil {
		return nil, false, err
	}
	f, err := homefs.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	end := stat.Size()
	if end <= 0 {
		return nil, false, nil
	}

	var messages []*protocol.ChatMessage
	var truncated bool

	if end <= maxRead {
		messages, truncated, _, _, err = readLogRange(f, a, 0, end, false, false)
		if err != nil {
			return nil, truncated, err
		}
	} else {
		truncated = true
		headLimit := min(maxHeadRead, end)
		headMsgs, headTrunc, headStopPos, headSawSecondUser, err := readLogRange(f, a, 0, headLimit, false, true)
		if err != nil {
			return nil, true, err
		}
		begin := end - maxRead
		var tailStart int64
		var skipFirst bool
		if begin <= headStopPos {
			tailStart = headStopPos
			skipFirst = false
		} else {
			tailStart = begin - 1
			skipFirst = true
		}
		tailMsgs, tailTrunc, _, _, err := readLogRange(f, a, tailStart, end, skipFirst, false)
		if err != nil {
			return nil, true, err
		}
		truncated = truncated || headTrunc || tailTrunc

		firstTailUser := -1
		for i, m := range tailMsgs {
			if m.GetRole() == "user" {
				firstTailUser = i
				break
			}
		}
		switch {
		case firstTailUser >= 0:
			messages = append(headMsgs, tailMsgs[firstTailUser:]...)
		case len(headMsgs) == 0:
			messages = tailMsgs
		case !headSawSecondUser:
			// Single-turn huge log (no second user seen in head or tail): keep
			// Turn 1's head plus the newest tail messages of that same turn.
			messages = append(headMsgs, tailMsgs...)
		default:
			// Head saw Turn 2 and tail contains no user boundary; never merge
			// orphaned assistant/tool messages from a later turn into Turn 1.
			messages = headMsgs
		}
	}

	if len(messages) > maxMessages {
		var trimmed bool
		messages, trimmed = trimHandoffMessages(messages, maxMessages)
		if trimmed {
			truncated = true
		}
	}
	return messages, truncated, nil
}

func readLogRange(r io.ReadSeeker, a agent.Logs, start, end int64, skipFirst, stopAtSecondUser bool) (messages []*protocol.ChatMessage, truncated bool, stopPos int64, sawSecondUser bool, err error) {
	if end <= start {
		return nil, false, start, false, nil
	}
	if _, err := r.Seek(start, io.SeekStart); err != nil {
		return nil, false, start, false, err
	}
	dec := a.NewDecoder()
	tools, _ := a.(agent.Tools)
	reader := agent.BorrowReader(io.LimitReader(r, end-start))
	var long []byte
	defer func() { agent.GiveBack(reader, long) }()

	pos := start
	if skipFirst {
		skipped, err := agent.SkipRecord(reader)
		if err == io.EOF {
			return nil, false, pos, false, nil
		}
		if err != nil {
			return nil, false, pos, false, err
		}
		pos += skipped
	}

	calls := map[string]int{}
	seenUsers := 0
	for {
		line, err := agent.ReadRecord(reader, &long)
		if n, ok := agent.SkippedRecord(err); ok {
			pos += n
			truncated = true
			continue
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, truncated, pos, false, err
		}
		recordStart := pos
		pos += int64(len(line))
		for _, m := range dec.Line(line) {
			if stopAtSecondUser && m.GetRole() == "user" {
				seenUsers++
				if seenUsers == 2 {
					return messages, truncated, recordStart, true, nil
				}
			}
			for _, s := range []*string{&m.Text, &m.Result} {
				if len(*s) > maxText {
					*s = trimUTF8(*s, maxText) + "\n…"
					truncated = true
				}
			}
			if m.GetRole() == "tool" && m.GetOutput() && m.GetId() != "" {
				if i, ok := calls[m.GetId()]; ok && i < len(messages) {
					call := messages[i]
					call.Result, call.Error, call.ExitCode, call.Pending = m.GetText(), m.GetError(), m.ExitCode, false
					call.Detail = cmp.Or(call.GetDetail(), m.GetDetail())
					call.Images = append(call.Images, m.GetImages()...)
					if tools != nil {
						res, exit := tools.Output(call.GetKind(), call.GetResult())
						call.Result = res
						if exit >= 0 {
							ec := int32(exit)
							call.ExitCode = &ec
						}
					}
					continue
				}
			}
			if m.GetRole() == "tool" && !m.GetOutput() && m.GetId() != "" {
				calls[m.GetId()] = len(messages)
				m.Pending = m.GetResult() == ""
			}
			messages = append(messages, m)
		}
	}
	return messages, truncated, pos, false, nil
}

func trimHandoffMessages(messages []*protocol.ChatMessage, maxMessages int) ([]*protocol.ChatMessage, bool) {
	if maxMessages <= 0 || len(messages) <= maxMessages {
		return messages, false
	}
	firstUser := -1
	secondUser := -1
	for i, m := range messages {
		if m.GetRole() == "user" {
			if firstUser < 0 {
				firstUser = i
			} else {
				secondUser = i
				break
			}
		}
	}
	if secondUser < 0 {
		// Single-turn (or zero-user) log: preserve the initial user message so
		// Turn 1's request is never dropped, plus the newest tail messages.
		if firstUser < 0 {
			return slices.Clone(messages[len(messages)-maxMessages:]), true
		}
		if maxMessages == 1 {
			return []*protocol.ChatMessage{messages[firstUser]}, true
		}
		keepTail := maxMessages - 1
		tailStart := max(len(messages)-keepTail, firstUser+1)
		out := make([]*protocol.ChatMessage, 0, 1+(len(messages)-tailStart))
		out = append(out, messages[firstUser])
		out = append(out, messages[tailStart:]...)
		return out, true
	}

	// Multi-turn log: preserve Turn 1 (up to 20 messages) and align the tail
	// slice to a user-turn boundary so orphaned assistant/tool messages from an
	// omitted turn never merge into Turn 1.
	headCap := min(20, max(maxMessages/2, 1))
	headEnd := min(secondUser, firstUser+headCap)
	headSlice := messages[firstUser:headEnd]
	keepTail := maxMessages - len(headSlice)
	if keepTail <= 0 {
		return slices.Clone(headSlice), true
	}
	tailStart := max(len(messages)-keepTail, secondUser)
	aligned := -1
	for i := tailStart; i < len(messages); i++ {
		if messages[i].GetRole() == "user" {
			aligned = i
			break
		}
	}
	if aligned >= 0 {
		out := make([]*protocol.ChatMessage, 0, len(headSlice)+(len(messages)-aligned))
		out = append(out, headSlice...)
		out = append(out, messages[aligned:]...)
		return out, true
	}

	// The final turn alone exceeds keepTail: preserve the final turn's user
	// message plus its newest messages without merging orphans into Turn 1.
	lastUser := secondUser
	for i := tailStart - 1; i >= secondUser; i-- {
		if messages[i].GetRole() == "user" {
			lastUser = i
			break
		}
	}
	if keepTail == 1 {
		out := make([]*protocol.ChatMessage, 0, len(headSlice)+1)
		out = append(out, headSlice...)
		out = append(out, messages[lastUser])
		return out, true
	}
	remTail := keepTail - 1
	afterStart := max(len(messages)-remTail, lastUser+1)
	out := make([]*protocol.ChatMessage, 0, len(headSlice)+1+(len(messages)-afterStart))
	out = append(out, headSlice...)
	out = append(out, messages[lastUser])
	out = append(out, messages[afterStart:]...)
	return out, true
}

// GroupTurns groups flat ChatMessages into 1-based conversation turns starting
// at startIndex (pass 1 for the beginning of a session).
func GroupTurns(msgs []*protocol.ChatMessage, meta TurnMeta, startIndex int) []Turn {
	if startIndex < 1 {
		startIndex = 1
	}
	var turns []Turn
	nextIdx := startIndex
	for _, m := range msgs {
		if m == nil {
			continue
		}
		switch m.GetRole() {
		case "user":
			turns = append(turns, Turn{
				Index:   nextIdx,
				Segment: meta.Segment,
				Agent:   meta.Agent,
				Profile: meta.Profile,
				Model:   meta.Model,
				User:    strings.TrimSpace(m.GetText()),
			})
			nextIdx++
		case "assistant":
			text := strings.TrimSpace(m.GetText())
			if text == "" {
				continue
			}
			if len(turns) == 0 {
				turns = append(turns, Turn{
					Index:   nextIdx,
					Segment: meta.Segment,
					Agent:   meta.Agent,
					Profile: meta.Profile,
					Model:   meta.Model,
				})
				nextIdx++
			}
			t := &turns[len(turns)-1]
			t.Assistant = append(t.Assistant, text)
			t.Parts = append(t.Parts, TurnPart{Kind: "text", Text: text})
		case "tool":
			if len(turns) == 0 {
				turns = append(turns, Turn{
					Index:   nextIdx,
					Segment: meta.Segment,
					Agent:   meta.Agent,
					Profile: meta.Profile,
					Model:   meta.Model,
				})
				nextIdx++
			}
			t := &turns[len(turns)-1]
			var ec *int32
			if m.ExitCode != nil {
				v := *m.ExitCode
				ec = &v
			}
			tool := TurnTool{
				Tool:     m.GetTool(),
				Kind:     m.GetKind(),
				Detail:   cmp.Or(m.GetDetail(), m.GetText()),
				Result:   m.GetResult(),
				Error:    m.GetError(),
				ExitCode: ec,
				Pending:  m.GetPending(),
			}
			t.Tools = append(t.Tools, tool)
			t.Parts = append(t.Parts, TurnPart{Kind: "tool", Tool: tool})
		}
	}
	return turns
}

// HandoffRequest describes the session state to slice for an agent handoff.
type HandoffRequest struct {
	SessionID    string
	Project      string
	FromAgent    string
	FromProfile  string
	FromModel    string
	ToAgent      string
	ToProfile    string
	ToModel      string
	Goal         string
	Turns        []Turn
	BudgetTokens int
	HasMakoMCP   bool
	ExtraNote    string
}

// HandoffSlice is the budgeted context handoff prompt and its accounting.
type HandoffSlice struct {
	Prompt          string
	TotalTurns      int
	IncludedTurns   []int
	OmittedFrom     int
	OmittedTo       int
	KeyOutputsCount int
	EstimatedTokens int
	BudgetTokens    int
}

// BuildHandoff builds a deterministic, token-budgeted handoff context slice
// directly from session turns (without invoking the previous agent to
// summarize). It preserves:
//   - the original request (Turn 1),
//   - recent turns (working backward from the latest turn),
//   - key command outputs from omitted intermediate turns, and
//   - explicit turn-range pointers so the new agent can fetch older turns on
//     demand via the built-in mako MCP server.
func BuildHandoff(req HandoffRequest) HandoffSlice {
	budget := NormalizeHandoffBudget(req.BudgetTokens)
	out := HandoffSlice{
		TotalTurns:   len(req.Turns),
		BudgetTokens: budget,
	}
	note := strings.TrimSpace(sanitizeTerminalText(req.ExtraNote))
	if len(req.Turns) == 0 && note == "" {
		return out
	}

	header := sanitizeTerminalText(buildHandoffHeader(req, budget))
	footer := sanitizeTerminalText(buildHandoffFooter(note))
	headerTok := EstimateTokens(header)

	if len(req.Turns) == 0 {
		if note != "" && EstimateTokens(joinNonEmpty(header, footer)) > budget {
			const footerPrefix = "## Handoff Instruction\n\n"
			noteBudget := max(budget-headerTok-EstimateTokens(footerPrefix)-4, 24)
			footer = footerPrefix + clipToTokens(note, noteBudget)
		}
		out.Prompt = sanitizeTerminalText(joinNonEmpty(header, footer))
		out.EstimatedTokens = EstimateTokens(out.Prompt)
		return out
	}

	// Account for header + footer FIRST while reserving guaranteed room for at
	// least the latest turn. Never tail-clip the final prompt.
	minLatestTurn := min(220, max((budget-headerTok)/3, 80))
	maxFooterTok := max(budget-headerTok-minLatestTurn-16, 48)
	if note != "" && EstimateTokens(footer) > maxFooterTok {
		const footerPrefix = "## Handoff Instruction\n\n"
		noteBudget := max(maxFooterTok-EstimateTokens(footerPrefix)-2, 24)
		footer = footerPrefix + clipToTokens(note, noteBudget)
	}

	fixedTokens := EstimateTokens(header) + EstimateTokens(footer) + 8
	bodyBudget := max(budget-fixedTokens, 64)

	// 1. Try to fit ALL turns (Turn 1..N) without needing omission at all.
	const allTurnsHeader = "## Conversation History (All Turns)\n\n"
	allBudget := bodyBudget - EstimateTokens(allTurnsHeader) - 4
	usedAll := 0
	allFit := allBudget > 0
	allBlocks := make([]string, len(req.Turns))
	if allFit {
		for i := len(req.Turns) - 1; i >= 0; i-- {
			blk := formatHandoffTurn(req.Turns[i], maxTurnCharsForBudget(bodyBudget, len(req.Turns)))
			tok := EstimateTokens(blk) + 4
			if usedAll+tok > allBudget {
				allFit = false
				break
			}
			allBlocks[i] = blk
			usedAll += tok
		}
	}

	if allFit {
		allSection := allTurnsHeader + strings.Join(allBlocks, "\n\n")
		allPrompt := sanitizeTerminalText(joinNonEmpty(header, allSection, footer))
		if EstimateTokens(allPrompt) <= budget {
			for _, tr := range req.Turns {
				out.IncludedTurns = append(out.IncludedTurns, tr.Index)
			}
			out.Prompt = allPrompt
			out.EstimatedTokens = EstimateTokens(allPrompt)
			return out
		}
	}

	// 2. Not all turns fit: guarantee room for header + latest turn + footer
	// first, then allocate remaining budget to Original Request, Key Outputs,
	// and Omitted Turn Pointers.
	includeOrigSeparately := len(req.Turns) > 1
	origTarget := 0
	pointerTarget := 0
	keyTarget := 0
	if includeOrigSeparately {
		origTarget = min(bodyBudget/5, 3200)
	}
	if len(req.Turns) > 2 {
		pointerTarget = min(bodyBudget/10, 1200)
		keyTarget = min(bodyBudget/5, 3200)
	}
	recentTarget := max(bodyBudget-origTarget-pointerTarget-keyTarget, 64)

	const recentTurnsHeader = "## Recent Turns\n\n"
	availRecent := max(recentTarget-EstimateTokens(recentTurnsHeader)-2, 40)

	minTurnIdx := 0
	if includeOrigSeparately {
		minTurnIdx = 1 // index 0 is Turn 1, handled separately
	}
	recentStart := len(req.Turns)
	recentBlocks := make([]string, 0, len(req.Turns))
	usedRecent := 0
	for i := len(req.Turns) - 1; i >= minTurnIdx; i-- {
		perTurnChars := maxTurnCharsForBudget(availRecent, max(len(req.Turns)-i, 1))
		blk := formatHandoffTurn(req.Turns[i], perTurnChars)
		tok := EstimateTokens(blk) + 4
		if len(recentBlocks) == 0 && tok > availRecent {
			blk = clipToTokens(formatHandoffTurn(req.Turns[i], max(availRecent*4, 600)), availRecent)
			tok = EstimateTokens(blk) + 4
		} else if usedRecent+tok > availRecent {
			break
		}
		recentBlocks = append(recentBlocks, blk)
		usedRecent += tok
		recentStart = i
	}
	slices.Reverse(recentBlocks)

	buildRecent := func() string {
		if len(recentBlocks) == 0 {
			return ""
		}
		return recentTurnsHeader + strings.Join(recentBlocks, "\n\n")
	}

	// Ensure header + recent turns + footer fits within budget before adding
	// optional sections.
	for len(recentBlocks) > 1 && EstimateTokens(joinNonEmpty(header, buildRecent(), footer)) > budget {
		recentBlocks = recentBlocks[1:]
		recentStart++
	}
	if len(recentBlocks) == 1 && EstimateTokens(joinNonEmpty(header, buildRecent(), footer)) > budget {
		latestMax := max(budget-EstimateTokens(joinNonEmpty(header, recentTurnsHeader, footer))-4, 16)
		recentBlocks[0] = clipToTokens(recentBlocks[0], latestMax)
	}
	recentSection := buildRecent()

	// Exact remaining budget for optional sections (original request, pointers,
	// key command outputs).
	rem := budget - EstimateTokens(joinNonEmpty(header, recentSection, footer)) - 8

	var omitted []Turn
	if includeOrigSeparately && recentStart > 1 {
		omitted = req.Turns[1:recentStart]
	}

	var origSection string
	if includeOrigSeparately && recentStart > 0 && rem >= 48 {
		var origBudget int
		if len(omitted) == 0 {
			origBudget = min(rem, 3200)
		} else {
			origBudget = min(max(rem*4/10, min(rem, 120)), 3200)
		}
		origSection = formatOriginalRequest(req.Turns[0], origBudget)
		rem = budget - EstimateTokens(joinNonEmpty(header, origSection, recentSection, footer)) - 8
	}

	var keySection string
	var pointerSection string
	keyCount := 0
	if len(omitted) > 0 && rem >= 32 {
		pointerBudget := 0
		if rem >= 48 {
			pointerBudget = min(max(rem/3, min(rem, 90)), 1200)
		}
		keyBudget := min(max(rem-pointerBudget, 0), 3200)
		if keyBudget >= 80 {
			keySection, keyCount = formatKeyCommandOutputs(omitted, keyBudget)
			remAfterKey := budget - EstimateTokens(joinNonEmpty(header, origSection, keySection, recentSection, footer)) - 8
			pointerBudget = min(max(remAfterKey, 0), 1200)
		}
		if pointerBudget >= 32 {
			pointerSection = formatOmittedPointers(req.SessionID, omitted, req.HasMakoMCP, budget, pointerBudget)
		}
	}

	assemble := func() string {
		return sanitizeTerminalText(joinNonEmpty(header, origSection, pointerSection, keySection, recentSection, footer))
	}

	// Enforce budget by shrinking/dropping optional sections first, then older
	// recent turns — NEVER tail-clipping the latest turn or footer/ExtraNote.
	prompt := assemble()
	if EstimateTokens(prompt) > budget && keySection != "" {
		over := EstimateTokens(prompt) - budget
		if newKeyBudget := EstimateTokens(keySection) - over - 8; newKeyBudget >= 80 {
			keySection, keyCount = formatKeyCommandOutputs(omitted, newKeyBudget)
		} else {
			keySection, keyCount = "", 0
		}
		prompt = assemble()
		if EstimateTokens(prompt) > budget && keySection != "" {
			keySection, keyCount = "", 0
			prompt = assemble()
		}
	}
	if EstimateTokens(prompt) > budget && pointerSection != "" {
		over := EstimateTokens(prompt) - budget
		if newPtrBudget := EstimateTokens(pointerSection) - over - 8; newPtrBudget >= 32 {
			pointerSection = formatOmittedPointers(req.SessionID, omitted, req.HasMakoMCP, budget, newPtrBudget)
		} else {
			pointerSection = ""
		}
		prompt = assemble()
		if EstimateTokens(prompt) > budget && pointerSection != "" {
			pointerSection = ""
			prompt = assemble()
		}
	}
	if EstimateTokens(prompt) > budget && origSection != "" {
		over := EstimateTokens(prompt) - budget
		if newOrigBudget := EstimateTokens(origSection) - over - 8; newOrigBudget >= 48 {
			origSection = formatOriginalRequest(req.Turns[0], newOrigBudget)
		} else {
			origSection = ""
		}
		prompt = assemble()
		if EstimateTokens(prompt) > budget && origSection != "" {
			origSection = ""
			prompt = assemble()
		}
	}
	for EstimateTokens(prompt) > budget && len(recentBlocks) > 1 {
		recentBlocks = recentBlocks[1:]
		recentStart++
		recentSection = buildRecent()
		prompt = assemble()
	}
	if EstimateTokens(prompt) > budget && len(recentBlocks) == 1 {
		over := EstimateTokens(prompt) - budget
		recentBlocks[0] = clipToTokens(recentBlocks[0], max(EstimateTokens(recentBlocks[0])-over-4, 16))
		recentSection = buildRecent()
		prompt = assemble()
	}

	// Record accounting strictly from the sections that survived into prompt.
	out.KeyOutputsCount = keyCount
	if origSection != "" {
		out.IncludedTurns = append(out.IncludedTurns, req.Turns[0].Index)
	}
	for i := recentStart; i < len(req.Turns); i++ {
		out.IncludedTurns = append(out.IncludedTurns, req.Turns[i].Index)
	}
	omitStart := 0
	if origSection != "" {
		omitStart = 1
	}
	if recentStart > omitStart {
		out.OmittedFrom = req.Turns[omitStart].Index
		out.OmittedTo = req.Turns[recentStart-1].Index
	}
	out.Prompt = prompt
	out.EstimatedTokens = EstimateTokens(prompt)
	return out
}

func joinNonEmpty(parts ...string) string {
	nonEmpty := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	return strings.Join(nonEmpty, "\n\n")
}

func buildHandoffHeader(req HandoffRequest, budget int) string {
	var b strings.Builder
	fromLabel := formatAgentIdentity(sanitizeTerminalText(req.FromAgent), sanitizeTerminalText(req.FromProfile), sanitizeTerminalText(req.FromModel))
	toLabel := formatAgentIdentity(sanitizeTerminalText(req.ToAgent), sanitizeTerminalText(req.ToProfile), sanitizeTerminalText(req.ToModel))
	sessionID := sanitizeTerminalText(req.SessionID)
	project := sanitizeTerminalText(req.Project)
	fmt.Fprintf(&b, "[Mako Agent Handoff: %s -> %s]\n", fromLabel, toLabel)
	fmt.Fprintf(&b, "Session: %s | Project: %s | Prior turns: %d | Inline context budget: ~%d tokens\n",
		cmp.Or(sessionID, "unknown"), cmp.Or(project, "."), len(req.Turns), budget)
	if goal := strings.TrimSpace(sanitizeTerminalText(req.Goal)); goal != "" {
		fmt.Fprintf(&b, "Active goal: %s\n", agent.OneLine(goal, 300))
	}
	b.WriteString("You are taking over this existing Mako session mid-thread. The budgeted context slice below was built directly from the session transcript (original request, recent turns, and key command outputs).")
	if req.HasMakoMCP {
		fmt.Fprintf(&b, " To inspect any omitted earlier turns in full detail, call the built-in mako MCP tool `read_agent(session_id=%q, from_turn=<N>, to_turn=<M>)` (1-based turn numbers).", sessionID)
	}
	return b.String()
}

func buildHandoffFooter(note string) string {
	if note != "" {
		return "## Handoff Instruction\n\n" + note
	}
	return "Acknowledge the handoff briefly (1-2 sentences confirming your understanding of the current state) and wait for the user's next instruction."
}

func formatAgentIdentity(name, profile, model string) string {
	base := cmp.Or(name, "agent")
	if profile != "" {
		base += ":" + profile
	}
	if model != "" {
		base += " (" + model + ")"
	}
	return base
}

func formatOriginalRequest(t Turn, budgetTokens int) string {
	if budgetTokens < 24 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## Original Request (Turn %d", t.Index)
	if a := sanitizeTerminalText(t.Agent); a != "" {
		fmt.Fprintf(&b, " · %s", a)
	}
	b.WriteString(")\n\n")
	headTok := EstimateTokens(b.String())
	if headTok >= budgetTokens {
		return ""
	}
	user := sanitizeTerminalText(t.User)
	if user != "" {
		b.WriteString("User:\n")
		rem := budgetTokens - EstimateTokens(b.String())
		if rem <= 4 {
			return ""
		}
		userBudget := rem
		if len(t.Assistant) > 0 {
			userBudget = min(max(rem*3/4, min(rem, 48)), rem)
		}
		b.WriteString(clipToTokens(user, userBudget))
	}
	if len(t.Assistant) > 0 {
		reply := sanitizeTerminalText(strings.Join(t.Assistant, "\n"))
		rem := budgetTokens - EstimateTokens(b.String())
		if reply != "" && rem > 40 {
			b.WriteString("\n\nInitial response summary:\n")
			b.WriteString(clipToTokens(reply, rem-12))
		}
	}
	res := b.String()
	if EstimateTokens(res) > budgetTokens {
		res = clipToTokens(res, budgetTokens)
	}
	return res
}

type scoredTool struct {
	turnIndex int
	tool      TurnTool
	score     int
	order     int
}

func formatKeyCommandOutputs(omitted []Turn, budgetTokens int) (string, int) {
	if budgetTokens < 80 || len(omitted) == 0 {
		return "", 0
	}
	var candidates []scoredTool
	seq := 0
	for _, t := range omitted {
		for _, tool := range t.Tools {
			sc := scoreToolForHandoff(tool)
			if sc <= 0 {
				continue
			}
			candidates = append(candidates, scoredTool{
				turnIndex: t.Index,
				tool:      tool,
				score:     sc,
				order:     seq,
			})
			seq++
		}
	}
	if len(candidates) == 0 {
		return "", 0
	}
	// Highest priority first; break ties by recency (newest first).
	slices.SortStableFunc(candidates, func(a, b scoredTool) int {
		if a.score != b.score {
			return cmp.Compare(b.score, a.score)
		}
		return cmp.Compare(b.order, a.order)
	})

	const maxKeyOutputs = 16
	const heading = "## Key Command & Edit Outputs (from Earlier Turns)\n\n"
	used := EstimateTokens(heading) + 4
	var picked []scoredTool
	for _, c := range candidates {
		if len(picked) >= maxKeyOutputs {
			break
		}
		entry := formatKeyToolEntry(c.turnIndex, c.tool)
		tok := EstimateTokens(entry) + 4
		if used+tok > budgetTokens {
			continue
		}
		picked = append(picked, c)
		used += tok
	}
	if len(picked) == 0 {
		return "", 0
	}
	// Present chosen outputs in chronological order.
	slices.SortFunc(picked, func(a, b scoredTool) int {
		return cmp.Compare(a.order, b.order)
	})

	var b strings.Builder
	b.WriteString(heading)
	for i, c := range picked {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(formatKeyToolEntry(c.turnIndex, c.tool))
	}
	return b.String(), len(picked)
}

func scoreToolForHandoff(tool TurnTool) int {
	kind := strings.ToLower(tool.Kind)
	name := strings.ToLower(tool.Tool)
	failed := tool.Error || (tool.ExitCode != nil && *tool.ExitCode != 0)
	switch {
	case failed:
		return 100
	case kind == protocol.ToolShell || strings.Contains(name, "bash") || strings.Contains(name, "shell") || strings.Contains(name, "exec") || strings.Contains(name, "command"):
		if strings.TrimSpace(tool.Result) != "" {
			return 80
		}
		return 55
	case kind == protocol.ToolEdit || kind == protocol.ToolMultiEdit || kind == protocol.ToolWrite || kind == protocol.ToolPatch ||
		strings.Contains(name, "edit") || strings.Contains(name, "write") || strings.Contains(name, "patch"):
		return 70
	default:
		return 0
	}
}

func formatKeyToolEntry(turnIndex int, tool TurnTool) string {
	label := cmp.Or(sanitizeTerminalText(tool.Tool), sanitizeTerminalText(tool.Kind), "tool")
	detail := agent.OneLine(sanitizeTerminalText(tool.Detail), 140)
	var b strings.Builder
	fmt.Fprintf(&b, "- [Turn %d] %s", turnIndex, label)
	if detail != "" {
		b.WriteString(": ")
		b.WriteString(detail)
	}
	if tool.ExitCode != nil {
		fmt.Fprintf(&b, " (exit %d)", *tool.ExitCode)
	} else if tool.Error {
		b.WriteString(" (error)")
	}
	if res := strings.TrimSpace(sanitizeTerminalText(tool.Result)); res != "" {
		b.WriteString("\n  Output: ")
		b.WriteString(agent.Clip(res, 420))
	}
	return b.String()
}

func formatOmittedPointers(sessionID string, omitted []Turn, hasMCP bool, budgetTokens, reserveTokens int) string {
	if reserveTokens < 24 || len(omitted) == 0 {
		return ""
	}
	sessionID = sanitizeTerminalText(sessionID)
	first, last := omitted[0].Index, omitted[len(omitted)-1].Index
	var b strings.Builder
	fmt.Fprintf(&b, "## Earlier Turns Omitted (Turns %d–%d)\n\n", first, last)
	fmt.Fprintf(&b, "%d earlier turn(s) were omitted to stay within the ~%d-token handoff budget.", len(omitted), budgetTokens)
	if hasMCP {
		fmt.Fprintf(&b, " Fetch any range on demand via the built-in `mako` MCP server:\n`read_agent(session_id=%q, from_turn=%d, to_turn=%d)`",
			sessionID, first, min(last, first+9))
	}
	if EstimateTokens(b.String()) > reserveTokens {
		b.Reset()
		fmt.Fprintf(&b, "## Earlier Turns Omitted (Turns %d–%d)\n\n", first, last)
		if hasMCP {
			fmt.Fprintf(&b, "Use `read_agent(session_id=%q, from_turn=%d, to_turn=%d)` to inspect.",
				sessionID, first, min(last, first+9))
		} else {
			fmt.Fprintf(&b, "%d earlier turn(s) omitted.", len(omitted))
		}
		if EstimateTokens(b.String()) > reserveTokens {
			return ""
		}
		return b.String()
	}
	b.WriteString("\n")
	used := EstimateTokens(b.String())
	for i, t := range omitted {
		line := formatTurnIndexLine(t)
		tok := EstimateTokens(line) + 2
		tailReserve := 0
		if i+1 < len(omitted) {
			tailReserve = 16
		}
		if used+tok+tailReserve > reserveTokens {
			rem := len(omitted) - i
			more := fmt.Sprintf("\n- … (%d more omitted turns through Turn %d)", rem, last)
			if used+EstimateTokens(more) <= reserveTokens {
				b.WriteString(more)
			}
			break
		}
		b.WriteString("\n")
		b.WriteString(line)
		used += tok
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatTurnIndexLine(t Turn) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- Turn %d", t.Index)
	if a := sanitizeTerminalText(t.Agent); a != "" {
		fmt.Fprintf(&b, " [%s]", a)
	}
	if u := agent.OneLine(sanitizeTerminalText(t.User), 100); u != "" {
		b.WriteString(": ")
		b.WriteString(u)
	}
	if len(t.Tools) > 0 {
		fmt.Fprintf(&b, " (%d tool call", len(t.Tools))
		if len(t.Tools) != 1 {
			b.WriteByte('s')
		}
		b.WriteByte(')')
	}
	return b.String()
}

func formatHandoffTurn(t Turn, maxChars int) string {
	if maxChars < 400 {
		maxChars = 400
	}
	var b strings.Builder
	fmt.Fprintf(&b, "### Turn %d", t.Index)
	if a := sanitizeTerminalText(t.Agent); a != "" {
		fmt.Fprintf(&b, " (%s", a)
		if m := sanitizeTerminalText(t.Model); m != "" {
			fmt.Fprintf(&b, " / %s", m)
		}
		b.WriteByte(')')
	}
	b.WriteByte('\n')
	if u := sanitizeTerminalText(t.User); u != "" {
		b.WriteString("User: ")
		b.WriteString(agent.Clip(u, max(maxChars/3, 400)))
		b.WriteByte('\n')
	}
	if len(t.Tools) > 0 {
		maxTools := 12
		start := 0
		if len(t.Tools) > maxTools {
			start = len(t.Tools) - maxTools
			fmt.Fprintf(&b, "(%d earlier tool calls in Turn %d omitted)\n", start, t.Index)
		}
		for _, tool := range t.Tools[start:] {
			label := cmp.Or(sanitizeTerminalText(tool.Tool), sanitizeTerminalText(tool.Kind), "tool")
			detail := agent.OneLine(sanitizeTerminalText(tool.Detail), 160)
			fmt.Fprintf(&b, "Tool [%s]", label)
			if detail != "" {
				b.WriteString(" ")
				b.WriteString(detail)
			}
			if tool.ExitCode != nil {
				fmt.Fprintf(&b, " (exit %s)", strconv.Itoa(int(*tool.ExitCode)))
			} else if tool.Error {
				b.WriteString(" (error)")
			}
			if res := strings.TrimSpace(sanitizeTerminalText(tool.Result)); res != "" {
				limit := 360
				if tool.Error || (tool.ExitCode != nil && *tool.ExitCode != 0) || tool.Kind == protocol.ToolShell {
					limit = 700
				}
				b.WriteString("\n  Output: ")
				b.WriteString(agent.Clip(res, limit))
			}
			b.WriteByte('\n')
		}
	}
	if len(t.Assistant) > 0 {
		reply := sanitizeTerminalText(strings.Join(t.Assistant, "\n\n"))
		if reply != "" {
			b.WriteString("Assistant: ")
			b.WriteString(agent.Clip(reply, max(maxChars/2, 600)))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func maxTurnCharsForBudget(budgetTokens, turns int) int {
	if turns <= 0 {
		turns = 1
	}
	// Give recent turns generous room while preventing a single noisy turn
	// from consuming the whole handoff budget unnecessarily.
	perTurn := (budgetTokens * 4) / max(min(turns, 6), 1)
	return min(max(perTurn, 1200), 12000)
}

func clipToTokens(s string, maxTokens int) string {
	if maxTokens <= 0 || s == "" {
		return ""
	}
	if EstimateTokens(s) <= maxTokens {
		return s
	}
	if maxTokens == 1 {
		return "…"
	}
	target := maxTokens - 1 // leave 1 token for trailing "…"
	asciiBytes := 0
	nonASCII := 0
	cut := 0
	for i, r := range s {
		nextASCII := asciiBytes
		nextNonASCII := nonASCII
		if r < utf8.RuneSelf {
			nextASCII++
		} else {
			nextNonASCII++
		}
		if (nextASCII+3)/4+nextNonASCII > target {
			break
		}
		asciiBytes, nonASCII = nextASCII, nextNonASCII
		cut = i + utf8.RuneLen(r)
	}
	if cut == 0 {
		return "…"
	}
	return strings.TrimRight(s[:cut], " \t\n") + "…"
}

// sanitizeTerminalText strips terminal escape sequences (CSI including
// bracketed-paste markers like \x1b[201~, OSC, DCS/SOS/PM/APC, 2-byte ESC
// sequences, and 8-bit C1 controls) as well as raw control characters other
// than '\n' and '\t', so handoff prompts are safe to send through PTY Paste.
func sanitizeTerminalText(s string) string {
	if s == "" {
		return ""
	}
	needsClean := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 0x20 && c != '\n' && c != '\t') || c == 0x7f || (c == 0xc2 && i+1 < len(s) && s[i+1] >= 0x80 && s[i+1] <= 0x9f) {
			needsClean = true
			break
		}
	}
	if !needsClean {
		return s
	}

	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == 0x1b:
			if i+1 >= len(s) {
				i++
				continue
			}
			next := s[i+1]
			switch next {
			case '[': // CSI (e.g. \x1b[201~, \x1b[31m)
				i = skipCSIBody(s, i+2)
			case ']': // OSC (terminated by BEL or ST)
				i = skipOSCBody(s, i+2)
			case 'P', 'X', '^', '_': // DCS, SOS, PM, APC (terminated by ST)
				i = skipStringEscapeBody(s, i+2)
			default:
				// Other ESC sequences: optional intermediates (0x20..0x2f) + final (0x30..0x7e).
				j := i + 1
				for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
					j++
				}
				if j < len(s) && s[j] >= 0x30 && s[j] <= 0x7e {
					j++
				}
				i = j
			}
		case c == 0xc2 && i+1 < len(s) && s[i+1] >= 0x80 && s[i+1] <= 0x9f:
			// 8-bit C1 control characters (U+0080..U+009F).
			switch s[i+1] {
			case 0x9b: // 8-bit CSI
				i = skipCSIBody(s, i+2)
			case 0x9d: // 8-bit OSC
				i = skipOSCBody(s, i+2)
			case 0x90, 0x98, 0x9e, 0x9f: // 8-bit DCS/SOS/PM/APC
				i = skipStringEscapeBody(s, i+2)
			default:
				i += 2
			}
		case c == '\n' || c == '\t':
			b.WriteByte(c)
			i++
		case c < 0x20 || c == 0x7f:
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

func skipCSIBody(s string, j int) int {
	for j < len(s) && s[j] >= 0x30 && s[j] <= 0x3f {
		j++
	}
	for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
		j++
	}
	if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
		j++
	}
	return j
}

func skipOSCBody(s string, start int) int {
	for j := start; j < len(s); j++ {
		switch s[j] {
		case 0x07: // BEL
			return j + 1
		case 0x1b:
			if j+1 < len(s) && s[j+1] == '\\' {
				return j + 2 // ST
			}
			return start // unterminated before another ESC
		case 0xc2:
			if j+1 < len(s) && s[j+1] == 0x9c {
				return j + 2 // 8-bit ST
			}
		case '\n', '\r':
			return start // unterminated before newline; don't swallow text
		}
	}
	return start
}

func skipStringEscapeBody(s string, start int) int {
	for j := start; j < len(s); j++ {
		if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
			return j + 2 // ST
		}
		if s[j] == 0xc2 && j+1 < len(s) && s[j+1] == 0x9c {
			return j + 2 // 8-bit ST
		}
	}
	return start
}

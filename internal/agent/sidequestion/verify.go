package sidequestion

import (
	"errors"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/detect"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// VerifySubmitSafe re-checks that no approval, dialog, form, modal overlay, or
// compaction appeared between pasting the `/btw` (or `/side`) command and
// sending Enter. Unlike SideQuestionCanAsk, it does not require the prompt line
// to be empty because the pasted command now occupies the prompt; submittedCmd
// is excluded from the bottom-line permission-cue substring scan so questions
// that mention cue text do not abort themselves.
func VerifySubmitSafe(s *session.Session, sq agent.SideQuestion, submittedCmd string) error {
	snap, ok := s.ViewportSnapshot()
	if !ok {
		return errors.New("session is not running")
	}
	return VerifySubmitSnapshot(snap, sq, submittedCmd)
}

// VerifySubmitSnapshot checks an already-captured ViewportSnapshot for submit
// safety so callers inside Session.WriteIfGen can verify atomically without
// taking a second snapshot.
func VerifySubmitSnapshot(snap session.ViewportSnapshot, sq agent.SideQuestion, submittedCmd string) error {
	info := snap.Info
	if info.GetState() != protocol.StateRunning {
		return errors.New("session is not running")
	}
	if info.GetApproval() != nil {
		return errors.New("cannot submit side question while an approval is pending")
	}
	if info.GetDialog() != nil {
		return errors.New("cannot submit side question while a dialog is open")
	}
	if info.GetStatus() == protocol.AgentWaiting {
		return errors.New("cannot submit side question while the agent is waiting for input")
	}
	if info.GetStatus() == protocol.AgentCompacting {
		return errors.New("cannot submit side question while the agent is compacting the conversation")
	}
	trimmed := strings.TrimRight(snap.Screen, " \t\r\n")
	if trimmed == "" {
		return errors.New("the agent screen is not ready")
	}
	title := snap.Title
	if _, st := sq.SideQuestionParse(trimmed); st != agent.SideQuestionNone {
		return errors.New("a side question overlay is already open")
	}
	maskedLower := MaskVerifiedComposerEchoLower(trimmed, submittedCmd)
	if agent.ScreenShowsCompacting(maskedLower) {
		return errors.New("the agent is compacting the conversation")
	}
	agentName := info.GetAgent()
	if scr, ok := agentreg.As[agent.Screen](agentName); ok {
		for _, in := range []detect.Input{
			{Screen: trimmed},
			{Screen: trimmed, Title: title},
		} {
			r := scr.ScreenRules().Detect(in)
			if r.State == detect.Blocked {
				return errors.New("cannot submit side question: an approval, dialog, or form appeared")
			}
			if r.Hold || r.ID == "btw_overlay" || r.ID == "side_overlay" || r.ID == "slash_menu" {
				return errors.New("cannot submit side question: a modal overlay appeared")
			}
		}
	}
	if od, ok := agentreg.As[agent.OverlayDetector](agentName); ok {
		if od.HasOverlayView(trimmed) {
			return errors.New("cannot submit side question: another view is open over the main prompt")
		}
	} else if rc, ok := agentreg.As[agent.Recaller](agentName); ok && rc.Recall(trimmed) != nil {
		return errors.New("cannot submit side question: another view is open over the main prompt")
	}
	maskedLines := strings.Split(maskedLower, "\n")
	tail := strings.Join(maskedLines[max(len(maskedLines)-12, 0):], "\n")
	for _, blocked := range []string{
		"do you want to proceed?",
		"do you want to allow this connection?",
		"waiting for permission",
		"allow command?",
		"enter to confirm",
		"enter to select",
		"enter to submit",
		"tab amend",
		"tab to amend",
		"ctrl+e to explain",
		"esc skip",
		"do you trust the contents",
		"keyboard:",
	} {
		if strings.Contains(tail, blocked) {
			return errors.New("cannot submit side question: an approval, dialog, or form appeared")
		}
	}
	return nil
}

// isComposerBorderLine reports whether line is a horizontal rule or box border
// that bounds the agent's composer box (e.g. "────────", "╭───╮", "╰───╯").
func isComposerBorderLine(line string) bool {
	s := strings.TrimSpace(line)
	if s == "" {
		return false
	}
	borderCount := 0
	for _, r := range s {
		switch r {
		case '─', '━', '═', '-', '╭', '╮', '╰', '╯', '┌', '┐', '└', '┘', '├', '┤', '┬', '┴', '┼', ' ':
			if r != ' ' {
				borderCount++
			}
		default:
			return false
		}
	}
	return borderCount >= 3
}

func skipComposerSpace(line string, i int) int {
	for i < len(line) {
		switch {
		case line[i] == ' ' || line[i] == '\t':
			i++
		case strings.HasPrefix(line[i:], "\u00a0"):
			i += len("\u00a0")
		default:
			return i
		}
	}
	return i
}

func trimRightComposerSpace(line string, end int) int {
	for end > 0 {
		switch {
		case line[end-1] == ' ' || line[end-1] == '\t':
			end--
		case strings.HasSuffix(line[:end], "\u00a0"):
			end -= len("\u00a0")
		default:
			return end
		}
	}
	return end
}

func startsWithComposerSpace(s string) bool {
	if s == "" {
		return false
	}
	return s[0] == ' ' || s[0] == '\t' || strings.HasPrefix(s, "\u00a0")
}

// composerPromptInner locates a composer prompt glyph (❯, ›, or >) near the
// start of line (after optional spaces, NBSP, and box-border characters) and
// returns the byte span [start, end) of the editable text inside the composer
// on that line. ok is false if line is not a composer prompt line.
func composerPromptInner(line string) (start, end int, ok bool) {
	i := 0
	for i < len(line) {
		switch {
		case line[i] == ' ' || line[i] == '\t':
			i++
		case strings.HasPrefix(line[i:], "\u00a0"):
			i += len("\u00a0")
		case strings.HasPrefix(line[i:], "│"):
			i += len("│")
		case strings.HasPrefix(line[i:], "┃"):
			i += len("┃")
		default:
			goto checkPrompt
		}
	}
checkPrompt:
	switch {
	case strings.HasPrefix(line[i:], "❯"):
		i += len("❯")
	case strings.HasPrefix(line[i:], "›"):
		i += len("›")
	case strings.HasPrefix(line[i:], ">"):
		i += len(">")
	default:
		return 0, 0, false
	}
	i = skipComposerSpace(line, i)
	end = composerLineEnd(line)
	if i > end {
		return 0, 0, false
	}
	return i, end, true
}

// composerContinuationInner returns the byte span [start, end) of wrapped
// composer content on a continuation line (after optional spaces, NBSP, and
// box-border characters).
func composerContinuationInner(line string) (start, end int) {
	i := 0
	for i < len(line) {
		switch {
		case line[i] == ' ' || line[i] == '\t':
			i++
		case strings.HasPrefix(line[i:], "\u00a0"):
			i += len("\u00a0")
		case strings.HasPrefix(line[i:], "│"):
			i += len("│")
		case strings.HasPrefix(line[i:], "┃"):
			i += len("┃")
		default:
			goto done
		}
	}
done:
	end = composerLineEnd(line)
	if i > end {
		return end, end
	}
	return i, end
}

// composerLineEnd trims trailing whitespace (including NBSP) and a right-hand
// box border character (│/┃) from line and returns the resulting end byte offset.
func composerLineEnd(line string) int {
	end := trimRightComposerSpace(line, len(line))
	if strings.HasSuffix(line[:end], "│") {
		end -= len("│")
	} else if strings.HasSuffix(line[:end], "┃") {
		end -= len("┃")
	}
	return trimRightComposerSpace(line, end)
}

// MaskVerifiedComposerEchoLower returns screen in lowercase with ONLY the
// verified, complete, composer-bounded echo of submittedCmd replaced by spaces.
// If the complete command cannot be verified contiguously starting at an agent
// prompt glyph (❯/›/>) inside the bottom composer region (without crossing any
// border, blank line, or new prompt), it fails closed and masks nothing.
func MaskVerifiedComposerEchoLower(screen, submittedCmd string) string {
	lowerScreen := strings.ToLower(screen)
	target := strings.ToLower(strings.TrimSpace(submittedCmd))
	if target == "" {
		return lowerScreen
	}
	lines := strings.Split(lowerScreen, "\n")
	regionStart := max(len(lines)-12, 0)

	type span struct {
		lineIdx int
		start   int
		end     int
	}

	// Search bottom-up in the bottom composer region for the active prompt line
	// whose contiguous composer lines contain the complete submitted command.
	for i := len(lines) - 1; i >= regionStart; i-- {
		colStart, colEnd, ok := composerPromptInner(lines[i])
		if !ok {
			continue
		}
		seg := lines[i][colStart:colEnd]
		if seg == "" {
			continue
		}

		// Case 1: Complete command appears on the prompt line itself.
		if strings.HasPrefix(seg, target) {
			rest := seg[len(target):]
			if rest == "" || startsWithComposerSpace(rest) {
				lines[i] = lines[i][:colStart] + strings.Repeat(" ", len(target)) + lines[i][colStart+len(target):]
				return strings.Join(lines, "\n")
			}
			continue
		}

		// Case 2: Command wraps contiguously across subsequent composer lines.
		if !strings.HasPrefix(target, seg) {
			continue
		}
		spans := []span{{lineIdx: i, start: colStart, end: colStart + len(seg)}}
		pos := len(seg)
		matched := false
		for j := i + 1; j < len(lines); j++ {
			if isComposerBorderLine(lines[j]) {
				break
			}
			if _, _, isPrompt := composerPromptInner(lines[j]); isPrompt {
				break
			}
			cStart, cEnd := composerContinuationInner(lines[j])
			cont := lines[j][cStart:cEnd]
			if cont == "" {
				break
			}
			if pos < len(target) && target[pos] == ' ' {
				pos++
			}
			rem := target[pos:]
			if rem == "" {
				break
			}
			if strings.HasPrefix(cont, rem) {
				after := cont[len(rem):]
				if after == "" || startsWithComposerSpace(after) {
					spans = append(spans, span{lineIdx: j, start: cStart, end: cStart + len(rem)})
					matched = true
				}
				break
			}
			if strings.HasPrefix(rem, cont) {
				spans = append(spans, span{lineIdx: j, start: cStart, end: cStart + len(cont)})
				pos += len(cont)
				continue
			}
			break
		}
		if matched {
			for _, sp := range spans {
				lines[sp.lineIdx] = lines[sp.lineIdx][:sp.start] + strings.Repeat(" ", sp.end-sp.start) + lines[sp.lineIdx][sp.end:]
			}
			return strings.Join(lines, "\n")
		}
	}

	// Fail closed: complete composer-bounded echo was not verified; mask nothing.
	return lowerScreen
}

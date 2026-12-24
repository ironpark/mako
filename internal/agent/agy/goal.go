package agy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
)

const (
	agyGoalSlashMetaMark = "/goal is a [Slash Command]:"
	agyGoalCompleteMark  = "<!-- GOAL_COMPLETE -->"
	agyGoalCancelledMark = "<!-- GOAL_CANCELLED -->"
)

var (
	agyGoalMetaBytes     = []byte(agyGoalSlashMetaMark)
	agyGoalCompleteBytes = []byte("GOAL_COMPLETE")
	agyGoalCancelBytes   = []byte("GOAL_CANCELLED")
	makoMessagePrefixes  = []string{
		"[Mako message",
		"[Mako note",
		"[Mako window event",
	}
)

// GoalCommandName returns agy's goal slash command name without a leading `/`.
func (*Agent) GoalCommandName() string { return "goal" }

// GoalSetCommand builds the single-line `/goal <objective>` command for agy,
// returning "" when objective has no non-whitespace content. agy supports
// starting a goal via `/goal`, but does not support in-place edit or clear
// commands (so GoalEditCommand and GoalClearCommand return "").
func (*Agent) GoalSetCommand(objective string) string {
	clean := sanitizeGoalObjective(objective)
	if clean == "" {
		return ""
	}
	return "/goal " + clean
}

// GoalEditCommand returns "" because agy does not support editing active goals.
func (*Agent) GoalEditCommand(string) string { return "" }

// GoalClearCommand returns "" because agy does not support clearing active goals.
func (*Agent) GoalClearCommand() string { return "" }

// sanitizeGoalObjective folds line breaks and strips terminal control
// characters (including bracketed-paste end markers) so typing `/goal ...`
// into agy's PTY cannot inject extra prompts or escape sequences.
func sanitizeGoalObjective(objective string) string {
	objective = strings.ReplaceAll(objective, "\x1b[201~", " ")
	var b strings.Builder
	b.Grow(len(objective))
	for _, r := range objective {
		switch {
		case r == '\r' || r == '\n' || r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
			continue
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// GoalEvent parses a single agy JSONL transcript line for a `/goal` start or
// replacement (structured USER_INPUT) or a non-quoted completion/cancellation
// marker in a completed MODEL PLANNER_RESPONSE.
func (*Agent) GoalEvent(line []byte) (agent.GoalEvent, bool) {
	return ParseGoalEvent(line)
}

type agyGoalRecord struct {
	StepIndex *int64 `json:"step_index"`
	Source    string `json:"source"`
	Type      string `json:"type"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
	Content   string `json:"content"`
}

// ParseGoalEvent parses one line of an agy 1.5.25+ transcript_full.jsonl for
// goal start/replacement or terminal completion/cancellation events.
func ParseGoalEvent(line []byte) (agent.GoalEvent, bool) {
	hasMeta := bytes.Contains(line, agyGoalMetaBytes)
	hasTerminal := bytes.Contains(line, agyGoalCompleteBytes) || bytes.Contains(line, agyGoalCancelBytes)
	if !hasMeta && !hasTerminal {
		return agent.GoalEvent{}, false
	}
	var r agyGoalRecord
	if json.Unmarshal(line, &r) != nil {
		return agent.GoalEvent{}, false
	}

	ts := parseAgyTimestamp(r.CreatedAt)
	rev := agyGoalRevision(r.StepIndex, line)
	var ordinal int64
	var hasOrdinal bool
	if r.StepIndex != nil {
		ordinal = *r.StepIndex
		hasOrdinal = true
	}

	switch r.Type {
	case "USER_INPUT":
		if !hasMeta {
			return agent.GoalEvent{}, false
		}
		if r.Source != "" && r.Source != "USER_EXPLICIT" {
			return agent.GoalEvent{}, false
		}
		body, meta, ok := parseAgyUserInputEnvelope(r.Content)
		if !ok || !strings.Contains(meta, agyGoalSlashMetaMark) {
			return agent.GoalEvent{}, false
		}
		if body == "" || isMakoInjectedRequest(body) {
			return agent.GoalEvent{}, false
		}
		objective, ok := extractAgyGoalObjective(body)
		if !ok || objective == "" {
			return agent.GoalEvent{}, false
		}
		return agent.GoalEvent{
			Source:     "agy",
			Revision:   rev,
			Timestamp:  ts,
			Ordinal:    ordinal,
			HasOrdinal: hasOrdinal,
			Met:        false,
			Condition:  objective,
		}, true

	case "PLANNER_RESPONSE":
		if !hasTerminal || r.Source != "MODEL" || r.Status != "DONE" {
			return agent.GoalEvent{}, false
		}
		stripped := stripMarkdownCode(r.Content)
		idxComplete := strings.LastIndex(stripped, agyGoalCompleteMark)
		idxCancel := strings.LastIndex(stripped, agyGoalCancelledMark)
		if idxComplete < 0 && idxCancel < 0 {
			return agent.GoalEvent{}, false
		}
		cancelled := idxCancel > idxComplete
		return agent.GoalEvent{
			Source:     "agy",
			Revision:   rev,
			Timestamp:  ts,
			Ordinal:    ordinal,
			HasOrdinal: hasOrdinal,
			Met:        true,
			Sentinel:   cancelled,
		}, true
	}

	return agent.GoalEvent{}, false
}

// parseAgyUserInputEnvelope extracts the outer `<USER_REQUEST>...</USER_REQUEST>`
// body and trailing `<ADDITIONAL_METADATA>...</ADDITIONAL_METADATA>` section
// from an agy USER_INPUT record. Anchoring both ends (with an optional trailing
// `<USER_SETTINGS_CHANGE>...</USER_SETTINGS_CHANGE>` block emitted by agy)
// ensures user text quoting `<ADDITIONAL_METADATA>` or `</USER_REQUEST>` inside
// `<USER_REQUEST>` can never forge slash-command metadata.
func parseAgyUserInputEnvelope(content string) (body, meta string, ok bool) {
	const (
		reqOpen   = "<USER_REQUEST>"
		reqClose  = "</USER_REQUEST>"
		metaOpen  = "<ADDITIONAL_METADATA>"
		metaClose = "</ADDITIONAL_METADATA>"
		setOpen   = "<USER_SETTINGS_CHANGE>"
		setClose  = "</USER_SETTINGS_CHANGE>"
	)
	s := strings.TrimSpace(content)
	if !strings.HasPrefix(s, reqOpen) {
		return "", "", false
	}
	if strings.HasSuffix(s, setClose) {
		if idx := strings.LastIndex(s, setOpen); idx >= 0 {
			before := strings.TrimRight(s[:idx], " \t\r\n")
			if strings.HasSuffix(before, metaClose) {
				s = before
			}
		}
	}
	if !strings.HasSuffix(s, metaClose) {
		return "", "", false
	}
	mIdx := strings.LastIndex(s, metaOpen)
	if mIdx < 0 {
		return "", "", false
	}
	beforeMeta := strings.TrimRight(s[:mIdx], " \t\r\n")
	if len(beforeMeta) < len(reqOpen)+len(reqClose) || !strings.HasSuffix(beforeMeta, reqClose) {
		return "", "", false
	}
	body = strings.TrimSpace(beforeMeta[len(reqOpen) : len(beforeMeta)-len(reqClose)])
	meta = s[mIdx+len(metaOpen) : len(s)-len(metaClose)]
	return body, meta, true
}

func parseAgyTimestamp(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Time{}
}

func agyGoalRevision(stepIndex *int64, line []byte) string {
	trimmed := bytes.TrimRight(line, "\r\n")
	sum := sha256.Sum256(trimmed)
	short := hex.EncodeToString(sum[:8])
	if stepIndex != nil {
		return fmt.Sprintf("agy:%d:%s", *stepIndex, short)
	}
	return "agy:_:" + short
}

func isGoalSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func isMakoInjectedRequest(body string) bool {
	return isMakoMessage(body) || strings.HasPrefix(body, "[Mako project task")
}

// isMakoMessage reports whether body is messages mako gave the agent, as
// agentPrompt heads them, rather than the user's words or a task.
func isMakoMessage(body string) bool {
	return slices.ContainsFunc(makoMessagePrefixes, func(prefix string) bool { return strings.HasPrefix(body, prefix) })
}

// extractAgyGoalObjective verifies that body explicitly invokes the standalone
// `/goal` slash command token (bounded by string edges or ASCII whitespace)
// and returns the remaining human objective text with the `/goal` token removed.
func extractAgyGoalObjective(body string) (string, bool) {
	const tok = "/goal"
	start := 0
	for {
		rel := strings.Index(body[start:], tok)
		if rel < 0 {
			return "", false
		}
		idx := start + rel
		end := idx + len(tok)
		leftOK := idx == 0 || isGoalSpace(body[idx-1])
		rightOK := end == len(body) || isGoalSpace(body[end])
		if leftOK && rightOK {
			before := strings.TrimRight(body[:idx], " \t")
			after := strings.TrimLeft(body[end:], " \t")
			var joined string
			switch {
			case before == "":
				joined = strings.TrimSpace(after)
			case after == "":
				joined = strings.TrimSpace(before)
			case strings.HasSuffix(before, "\n") || strings.HasPrefix(after, "\n"):
				joined = strings.TrimSpace(before + after)
			default:
				joined = strings.TrimSpace(before + " " + after)
			}
			return joined, joined != ""
		}
		start = idx + 1
	}
}

// stripMarkdownCode removes fenced code blocks (``` / ~~~ at any leading
// space/tab indent) and inline code spans (`...`, including multiline spans
// within a paragraph) from s. Removed spans and blocks are replaced with a NUL
// byte ("\x00") so surrounding fragments can never splice into a marker token
// (for example, "<!--`x`GOAL_COMPLETE -->").
func stripMarkdownCode(s string) string {
	var (
		out       strings.Builder
		para      strings.Builder
		inFence   bool
		fenceChar byte
		fenceLen  int
	)
	out.Grow(len(s))

	flushPara := func() {
		if para.Len() == 0 {
			return
		}
		writeWithoutInlineCode(&out, para.String())
		para.Reset()
	}

	lines := strings.SplitSeq(s, "\n")
	for line := range lines {
		trimmedCR := strings.TrimSuffix(line, "\r")
		if inFence {
			if isClosingFence(trimmedCR, fenceChar, fenceLen) {
				inFence = false
			}
			continue
		}
		if ch, n, ok := openingFence(trimmedCR); ok {
			flushPara()
			out.WriteByte('\x00')
			inFence = true
			fenceChar = ch
			fenceLen = n
			continue
		}
		if strings.Trim(trimmedCR, " \t") == "" {
			flushPara()
			out.WriteByte('\n')
			continue
		}
		if para.Len() > 0 {
			para.WriteByte('\n')
		}
		para.WriteString(trimmedCR)
	}
	flushPara()
	return out.String()
}

func skipLeadingIndent(line string) int {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	return i
}

func openingFence(line string) (byte, int, bool) {
	i := skipLeadingIndent(line)
	if i >= len(line) {
		return 0, 0, false
	}
	ch := line[i]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	j := i
	for j < len(line) && line[j] == ch {
		j++
	}
	n := j - i
	if n < 3 {
		return 0, 0, false
	}
	// CommonMark: backtick fence info strings cannot contain backticks.
	if ch == '`' && strings.IndexByte(line[j:], '`') >= 0 {
		return 0, 0, false
	}
	return ch, n, true
}

func isClosingFence(line string, ch byte, minLen int) bool {
	i := skipLeadingIndent(line)
	if i >= len(line) || line[i] != ch {
		return false
	}
	j := i
	for j < len(line) && line[j] == ch {
		j++
	}
	if j-i < minLen {
		return false
	}
	for j < len(line) {
		if line[j] != ' ' && line[j] != '\t' {
			return false
		}
		j++
	}
	return true
}

func writeWithoutInlineCode(out *strings.Builder, block string) {
	if strings.IndexByte(block, '`') < 0 {
		out.WriteString(block)
		return
	}
	// Pre-index backtick runs by length in O(N) so matching is linear even on
	// adversarial inputs with many unmatched backticks.
	runsByLen := make(map[int][]int)
	for i := 0; i < len(block); {
		if block[i] != '`' {
			i++
			continue
		}
		k := 0
		for i+k < len(block) && block[i+k] == '`' {
			k++
		}
		runsByLen[k] = append(runsByLen[k], i)
		i += k
	}

	for i := 0; i < len(block); {
		if block[i] != '`' {
			out.WriteByte(block[i])
			i++
			continue
		}
		k := 0
		for i+k < len(block) && block[i+k] == '`' {
			k++
		}
		runs := runsByLen[k]
		for len(runs) > 0 && runs[0] <= i {
			runs = runs[1:]
		}
		if len(runs) > 0 {
			found := runs[0]
			runsByLen[k] = runs[1:]
			out.WriteByte('\x00')
			i = found + k
			continue
		}
		runsByLen[k] = nil
		out.WriteString(block[i : i+k])
		i += k
	}
}

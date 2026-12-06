package agy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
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
	agyAdditionalMetaRe  = regexp.MustCompile(`(?s)<ADDITIONAL_METADATA>\n?(.*?)\n?</ADDITIONAL_METADATA>`)
)

// GoalCommandName returns agy's `/goal` slash command name.
func (*Agent) GoalCommandName() string { return "/goal" }

// GoalSetCommand builds the single-line `/goal <objective>` command for agy,
// returning "" when objective has no non-whitespace content. agy supports
// starting a goal via `/goal`, but does not support in-place edit or clear
// commands (so Agent implements agent.GoalSetter only).
func (*Agent) GoalSetCommand(objective string) string {
	clean := sanitizeGoalObjective(objective)
	if clean == "" {
		return ""
	}
	return "/goal " + clean
}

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
	StepIndex *int   `json:"step_index"`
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

	switch r.Type {
	case "USER_INPUT":
		if !hasMeta {
			return agent.GoalEvent{}, false
		}
		if r.Source != "" && r.Source != "USER_EXPLICIT" {
			return agent.GoalEvent{}, false
		}
		metaMatch := agyAdditionalMetaRe.FindStringSubmatch(r.Content)
		if metaMatch == nil || !strings.Contains(metaMatch[1], agyGoalSlashMetaMark) {
			return agent.GoalEvent{}, false
		}
		reqMatch := request.FindStringSubmatch(r.Content)
		if reqMatch == nil {
			return agent.GoalEvent{}, false
		}
		body := strings.TrimSpace(reqMatch[1])
		if body == "" || isMakoInjectedRequest(body) {
			return agent.GoalEvent{}, false
		}
		objective, ok := extractAgyGoalObjective(body)
		if !ok || objective == "" {
			return agent.GoalEvent{}, false
		}
		return agent.GoalEvent{
			Source:    "agy",
			Revision:  rev,
			Timestamp: ts,
			Met:       false,
			Condition: objective,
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
			Source:    "agy",
			Revision:  rev,
			Timestamp: ts,
			Met:       true,
			Sentinel:  cancelled,
		}, true
	}

	return agent.GoalEvent{}, false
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

func agyGoalRevision(stepIndex *int, line []byte) string {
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
	for _, prefix := range []string{"[Mako message ", "[Mako message]", "[Mako note ", "[Mako note]"} {
		if strings.HasPrefix(body, prefix) {
			return true
		}
	}
	return false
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

// stripMarkdownCode removes CommonMark fenced code blocks (``` / ~~~) and
// inline code spans (`...`) from s, inserting separators where code is removed
// so adjacent fragments can never fuse into a marker token.
func stripMarkdownCode(s string) string {
	var out strings.Builder
	out.Grow(len(s))

	var (
		inFence   bool
		fenceChar byte
		fenceLen  int
	)
	lines := strings.Split(s, "\n")
	for li, line := range lines {
		if li > 0 {
			out.WriteByte('\n')
		}
		trimmedCR := strings.TrimSuffix(line, "\r")
		if inFence {
			if isClosingFence(trimmedCR, fenceChar, fenceLen) {
				inFence = false
			}
			continue
		}
		if ch, n, ok := openingFence(trimmedCR); ok {
			inFence = true
			fenceChar = ch
			fenceLen = n
			continue
		}
		writeWithoutInlineCode(&out, trimmedCR)
	}
	return out.String()
}

func leadingIndent(line string) (int, bool) {
	i := 0
	for i < len(line) && line[i] == ' ' {
		i++
		if i > 3 {
			return i, false
		}
	}
	return i, true
}

func openingFence(line string) (byte, int, bool) {
	i, ok := leadingIndent(line)
	if !ok || i >= len(line) {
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
	i, ok := leadingIndent(line)
	if !ok || i >= len(line) || line[i] != ch {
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

func writeWithoutInlineCode(out *strings.Builder, line string) {
	for i := 0; i < len(line); {
		if line[i] != '`' {
			out.WriteByte(line[i])
			i++
			continue
		}
		k := 0
		for i+k < len(line) && line[i+k] == '`' {
			k++
		}
		// Search for a matching closing run of exact length k.
		found := -1
		for j := i + k; j < len(line); {
			if line[j] != '`' {
				j++
				continue
			}
			m := 0
			for j+m < len(line) && line[j+m] == '`' {
				m++
			}
			if m == k {
				found = j
				break
			}
			j += m
		}
		if found >= 0 {
			out.WriteByte(' ')
			i = found + k
			continue
		}
		out.WriteString(line[i : i+k])
		i += k
	}
}

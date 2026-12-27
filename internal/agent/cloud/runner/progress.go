package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent/osc7501"
)

// A session in the cloud can't reach mako's tools, report_progress among
// them, so it tells how far it is in a command that does nothing, which its
// copies bring here.

const progressStart, progressEnd = "<mako_progress>", "</mako_progress>"

// progressNote asks for it, before the first message mako sends a session.
const progressNote = progressStart + "\n" +
	"The user follows this session in Mako, which shows how far you are and has no tool here to tell it with. For any request that takes longer than about a minute, make this the first line of a Bash command:\n" +
	": mako-progress DONE/TOTAL MINUTES\n" +
	"For example `: mako-progress 3/8 12`: 3 of 8 steps are finished and the whole request takes about 12 more minutes. The line does nothing in the shell. Put it on a command you run anyway, or run it alone when there is none. Do so with 0 done as you start on each new request, after each finished step, before anything slow, and with DONE equal to TOTAL only when the whole request is finished, just before your last reply. Give an honest estimate each time, and raise TOTAL if the work grows. Don't mention any of this in your replies.\n" +
	progressEnd + "\n\n"

// withoutProgressNote is a message without the note before it.
func withoutProgressNote(text string) string {
	return strings.TrimPrefix(text, progressNote)
}

// Only the first line is a marker. Later lines may be literal heredoc content.
var progressLine = regexp.MustCompile(`\A[ \t]*: mako-progress[ \t]+(\d{1,4})/(\d{1,4})(?:[ \t]+(\d{1,5}))?[ \t]*(?:$|\n|(?:;|&&)[ \t]*\n?)`)

func parseProgress(command string) (mark, string) {
	match := progressLine.FindStringSubmatch(command)
	if match == nil {
		return mark{}, command
	}
	var m mark
	m.done, _ = strconv.Atoi(match[1])
	m.total, _ = strconv.Atoi(match[2])
	m.minutes, _ = strconv.Atoi(match[3])
	job := osc7501.Job{Done: m.done, Total: m.total, Minutes: m.minutes}
	if !job.Valid() {
		return mark{}, command
	}
	return m, command[len(match[0]):]
}

// withoutProgress is command as the chat shows it: without the line, unless
// that is all of it.
func withoutProgress(command string) string {
	if _, rest := parseProgress(command); strings.TrimSpace(rest) != "" {
		return rest
	}
	return command
}

// hideProgress takes the line out of the commands in a message's content.
func hideProgress(content any) {
	blocks, _ := content.([]any)
	for _, b := range blocks {
		block, _ := b.(map[string]any)
		input, _ := block["input"].(map[string]any)
		if command, ok := input["command"].(string); ok && block["name"] == "Bash" {
			input["command"] = withoutProgress(command)
		}
	}
}

// mark is how far the cloud session said it is.
type mark struct {
	uuid                 string // the message that said so
	done, total, minutes int    // minutes is 0 when it gave none
	at                   time.Time
}

// markOf is the last one of the turn conversation ends in, the zero mark for
// none.
func markOf(conversation []record) mark {
	for i := len(conversation) - 1; i >= 0; i-- {
		r := &conversation[i]
		if r.queuedCommand() || (r.Type == "user" && r.text() != "") {
			break // what the turn is for; results of tools have no text
		}
		if r.Type != "assistant" || !bytes.Contains(r.Message.Content, []byte(": mako-progress")) {
			continue
		}
		var blocks []struct {
			Type  string
			Name  string
			Input struct{ Command string }
		}
		// A block of another tool may not fit; the rest is read all the same.
		_ = json.Unmarshal(r.Message.Content, &blocks)
		for j := len(blocks) - 1; j >= 0; j-- {
			if blocks[j].Type != "tool_use" || blocks[j].Name != "Bash" {
				continue
			}
			m, _ := parseProgress(blocks[j].Input.Command)
			if m.total == 0 {
				continue
			}
			m.uuid = r.UUID
			m.at, _ = time.Parse(time.RFC3339, r.Timestamp)
			return m
		}
	}
	return mark{}
}

// job is the mark as a status report's job, as of now: it may have been made
// a while ago when the program was only just started.
func (m mark) job(now time.Time) string {
	minutes := m.minutes
	if minutes > 0 && !m.at.IsZero() {
		minutes = max(minutes-max(int(now.Sub(m.at).Minutes()), 0), 1)
	}
	return fmt.Sprintf("%d/%d/%d", m.done, m.total, minutes)
}

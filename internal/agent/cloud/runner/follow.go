//go:build unix

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent/osc7501"
	"github.com/ironpark/mako/internal/sys/textutil"
)

const (
	copyTimeout = time.Minute

	// A copy is made this often while the cloud works, less often the
	// longer nothing new comes, and now and then while it doesn't, as the
	// user may go on with it on its page.
	workGap, workGapMax = 3 * time.Second, 30 * time.Second
	restGap, restGapMax = 30 * time.Second, 10 * time.Minute
	// lostAfter is how long a turn may bring nothing before the session is
	// taken to have stopped without a word.
	lostAfter = time.Hour
	// arriveWithin is how long a message sent may be in no copy before it
	// is no longer waited for.
	arriveWithin = 2 * time.Minute
	// failuresTold is how many copies in a row fail before the chat says so.
	failuresTold = 3
)

// errCopyCosts is a copy that had the model run: claude no longer knows the
// command that is to do nothing.
var errCopyCosts = errors.New("this version of Claude Code can't copy a cloud session without using the model")

// follower keeps the chat's log up with the cloud session.
type follower struct {
	log      *chatLog
	copies   chan copied
	timer    *time.Timer
	copying  bool
	off      bool // it can't be followed any more
	gap      time.Duration
	failures int
	sentAt   time.Time // the last message sent
	newsAt   time.Time // the last thing new
	at       turn
	asked    string // the question told of last
}

type copied struct {
	records []record
	err     error
}

// follow makes the next copy after gap.
func (r *runner) follow(gap time.Duration) {
	f := &r.f
	if f.off || !f.log.on() || r.st.ID == "" {
		return
	}
	f.gap = gap
	f.timer.Reset(gap)
}

// copy makes a copy on its own time; take gets it.
func (r *runner) copy() {
	if r.f.copying || r.f.off {
		return
	}
	r.f.copying = true
	id := r.st.ID
	go func() {
		recs, err := copySession(r.claude, r.configDir, r.dir, id)
		r.f.copies <- copied{recs, err}
	}()
}

// take writes down what a copy brought, and tells mako where the session is.
func (r *runner) take(c copied) {
	f := &r.f
	f.copying = false
	if c.err != nil {
		f.failures++
		f.off = errors.Is(c.err, errCopyCosts)
		if f.off || f.failures == failuresTold {
			r.tell("Can't get this session's replies: " + c.err.Error() + ". They are on [claude.ai](" + r.st.url() + ").")
			r.report(osc7501.StateIdle, "")
		}
		r.follow(min(max(f.gap, workGap)*2, restGapMax))
		return
	}
	f.failures = 0
	conversation := conversationOf(c.records)
	added, err := f.log.add(conversation)
	if err != nil {
		r.say("%sCould not keep the conversation: %v%s", red, err, reset)
	}
	now := time.Now()
	if added > 0 {
		f.newsAt = now
	}
	if len(f.log.waiting) > 0 && now.Sub(f.sentAt) > arriveWithin {
		for _, e := range f.log.waiting {
			_ = f.log.answered(e.uuid)
		}
	}
	at := turnOf(conversation)
	switch {
	case len(f.log.waiting) > 0:
		at = turnWorking // its last turn, before what was just sent
	case at == turnWorking && now.Sub(f.newsAt) > lostAfter:
		at = turnDone
	}
	changed := at != f.at
	f.at = at
	switch {
	case at == turnWorking:
		// Again each time, as mako takes a program long silent as at rest.
		r.report(osc7501.StateWorking, "")
	case changed && at == turnDone:
		r.report(osc7501.StateDone, "")
	case at == turnAsking:
		if last := conversation[len(conversation)-1].UUID; last != f.asked {
			f.asked = last
			r.tell("Claude is asking you something. Answer it on [claude.ai](" + r.st.url() + ").")
		}
		r.report(osc7501.StateBlocked, osc7501.KindQuestion)
	}
	first, most := workGap, workGapMax
	if at != turnWorking {
		first, most = restGap, restGapMax
	}
	if added > 0 || changed {
		r.follow(first)
	} else {
		r.follow(min(max(f.gap, first)*3/2, most))
	}
}

// expect follows a message just sent.
func (r *runner) expect() {
	f := &r.f
	f.sentAt = time.Now()
	f.newsAt, f.at = f.sentAt, turnWorking
	r.report(osc7501.StateWorking, "")
	r.follow(workGap)
}

// tell says text in the chat.
func (r *runner) tell(text string) {
	if err := r.f.log.say(text); err != nil {
		r.say("%sCould not keep the conversation: %v%s", red, err, reset)
	}
}

// copySession has claude copy cloud session id to this computer, and returns
// the copy's log. It opens the copy as `claude --teleport` does, for a
// command that asks nothing of the model, in dir, an empty folder: in the
// session's repository it would check out its branch.
func copySession(claude, configDir, dir, id string) ([]record, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), copyTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, claude, "-p", "--teleport="+id, "--output-format=json",
		"--strict-mcp-config", `--settings={"disableAllHooks":true}`, "/context")
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, errors.New("Claude Code did not answer in time")
	}
	var res struct {
		Session string  `json:"session_id"`
		Cost    float64 `json:"total_cost_usd"`
	}
	if json.Unmarshal(stdout.Bytes(), &res) != nil || !validSession.MatchString(res.Session) {
		if msg := strings.TrimSpace(textutil.StripANSI(stderr.String())); msg != "" {
			return nil, errors.New(strings.TrimPrefix(msg, "Error: "))
		}
		if err == nil {
			err = errors.New("Claude Code gave no copy of it")
		}
		return nil, err
	}
	logs, _ := filepath.Glob(filepath.Join(escapeGlob(configDir), "projects", "*", res.Session+".jsonl"))
	var log []byte
	for _, path := range logs {
		log, err = os.ReadFile(path)
		_ = os.Remove(path) // the copy is this program's, and each time another
	}
	switch {
	case res.Cost > 0:
		return nil, errCopyCosts
	case err != nil:
		return nil, err
	case len(logs) == 0:
		return nil, errors.New("Claude Code kept no copy of it")
	}
	return records(log), nil
}

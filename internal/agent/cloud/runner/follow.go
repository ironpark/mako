//go:build unix

package runner

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent/osc7501"
	"github.com/ironpark/mako/internal/sys/textutil"
)

const (
	// copyTimeout and failGapMax are each below the minute after which mako
	// takes a program that says it works, and then nothing, to have stopped.
	copyTimeout = 45 * time.Second
	failGapMax  = 30 * time.Second

	// A copy is made this often while the cloud works, less often the
	// longer nothing new comes, and now and then while it doesn't, as the
	// user may go on with it on its page.
	workGap, workGapMax = time.Second, 5 * time.Second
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
	repo     string    // the repository claude wants a checkout of, once it said so
	sentAt   time.Time // the last message sent
	newsAt   time.Time // the last thing new
	at       turn
	asked    string // the question told of last
}

type copied struct {
	records []record
	repo    string // the repository claude wants a checkout of, "" for none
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
	if r.f.at == turnWorking {
		r.report(osc7501.StateWorking, "")
	}
	id, repo := r.st.ID, r.f.repo
	go func() { r.f.copies <- r.copySession(id, repo) }()
}

// take writes down what a copy brought, and tells mako where the session is.
func (r *runner) take(c copied) {
	f := &r.f
	f.copying = false
	f.repo = c.repo
	if c.err != nil {
		r.unread(c.err)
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

// unread is a copy that failed. What the cloud does is then unknown, so it
// ends no turn: one at work stays so until nothing came for lostAfter.
func (r *runner) unread(err error) {
	f := &r.f
	f.failures++
	f.off = errors.Is(err, errCopyCosts)
	if f.off || f.failures == failuresTold {
		r.tell("Can't read this session's replies right now, and Claude may still be working: " +
			strings.TrimRight(err.Error(), ".") + ". Follow it on [claude.ai](" + r.st.url() + ").")
	}
	most := restGapMax
	switch {
	case f.off:
		r.report(osc7501.StateError, "")
	case f.at == turnWorking && time.Since(f.newsAt) > lostAfter:
		f.at = turnDone
		r.report(osc7501.StateError, "")
	case f.at == turnWorking:
		r.report(osc7501.StateWorking, "")
		most = failGapMax
	}
	r.follow(min(max(f.gap, workGap)*2, most))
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

// wantsCheckout is claude refusing to copy a session outside its repository,
// which it names.
var wantsCheckout = regexp.MustCompile(`from a checkout of ((?:[\w.-]+/)?[\w.-]+/[\w.-]*[\w-])`)

// copySession has claude copy cloud session id to this computer, and returns
// the copy's log. It does so in an empty folder, or, for a session claude
// copies only in a checkout of its repository, in a stand-in for one.
func (r *runner) copySession(id, repo string) copied {
	for {
		dir, env := r.dir, []string(nil)
		err := os.MkdirAll(dir, 0o700)
		if repo != "" {
			dir, err = standIn(filepath.Join(filepath.Dir(r.dir), "repositories"), repo)
			// claude would fetch the session's branch and check it out.
			env = append(os.Environ(), "GIT_ALLOW_PROTOCOL=none")
		}
		if err != nil {
			return copied{repo: repo, err: err}
		}
		recs, err := copyIn(r.claude, r.configDir, dir, id, env)
		if err != nil {
			if m := wantsCheckout.FindStringSubmatch(err.Error()); m != nil && m[1] != repo {
				if repo == "" {
					repo = m[1]
					continue
				}
				repo = "" // another than before: ask again next time
			}
		}
		return copied{recs, repo, err}
	}
}

// standIn returns a folder in dir that claude takes for a checkout of repo,
// owner/name or host/owner/name: a git repository with that origin and
// nothing in it. The user's own checkout is not used, as claude switches
// the branch of the one it runs in.
func standIn(dir, repo string) (string, error) {
	path := filepath.Join(dir, filepath.FromSlash(repo))
	if !filepath.IsLocal(filepath.FromSlash(repo)) {
		return "", errors.New("no repository: " + repo)
	}
	if _, err := os.Stat(filepath.Join(path, ".git")); err == nil {
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	// Made aside and moved in whole, as another session may make it too.
	made, err := os.MkdirTemp(dir, "new-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(made)
	url := repo
	if strings.Count(repo, "/") == 1 {
		url = "github.com/" + repo
	}
	for _, args := range [][]string{
		{"init", "--quiet", "--template="},
		{"remote", "add", "origin", "https://" + url + ".git"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", made}, args...)...).CombinedOutput(); err != nil {
			return "", errors.New("git " + args[0] + ": " + cmp.Or(strings.TrimSpace(string(out)), err.Error()))
		}
	}
	if err := os.Rename(made, path); err != nil {
		if _, serr := os.Stat(filepath.Join(path, ".git")); serr != nil {
			return "", err
		}
	}
	return path, nil
}

// copyIn makes the copy in dir, with env, nil for this program's own. It
// opens it as `claude --teleport` does, for a command that asks nothing of
// the model.
func copyIn(claude, configDir, dir, id string, env []string) ([]record, error) {
	ctx, cancel := context.WithTimeout(context.Background(), copyTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, claude, "-p", "--teleport="+id, "--output-format=json",
		"--strict-mcp-config", `--settings={"disableAllHooks":true}`, "/color")
	cmd.Dir, cmd.Env = dir, env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, errors.New("claude did not answer in time")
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
			err = errors.New("claude gave no copy of it")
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
		return nil, errors.New("claude kept no copy of it")
	}
	return records(log), nil
}

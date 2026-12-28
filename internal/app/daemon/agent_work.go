package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/forge"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	// pullRequestsEvery is how often the open pull requests of agents are
	// read. Closed ones, which may be opened again, are only in every
	// closedPullRequestRounds-th round. While GitHub refuses or is not
	// reached, the wait doubles up to pullRequestsMaxWait.
	pullRequestsEvery       = time.Minute
	closedPullRequestRounds = 10
	pullRequestsMaxWait     = 30 * time.Minute

	pullRequestTimeout  = 20 * time.Second
	maxAgentPullRequest = 16
)

// agentWork is what m tells of its agent's work, nil when it never told of any.
func agentWork(m sessionstore.Meta) *protocol.AgentWork {
	if m.Told == 0 && len(m.PullRequests) == 0 && !m.CanClose {
		return nil
	}
	w := &protocol.AgentWork{CanClose: m.CanClose, Unfinished: m.StepsLeft || m.InTurn}
	for _, pr := range m.PullRequests {
		w.PullRequests = append(w.PullRequests, &protocol.AgentPullRequest{Url: pr.URL, State: pr.ForgeState})
	}
	return w
}

// noteAgentWork keeps what a report tells of the work of session id's agent.
// What was settled before says nothing of the work since, so a report leaves
// only the settled pull requests it names. A report of nothing done begins
// another job, to which those still open belong only once named again. One of
// a conversation that the session is no longer at tells only what is open.
// Of one that names what mako cannot follow, only that something is left is
// kept, until the agent reports again.
func (d *Daemon) noteAgentWork(id, conversation string, in reportProgressArgs) error {
	told, refused := pullRequestURLs(in.PullRequests)
	dropped, err := pullRequestURLs(in.DropPullRequests)
	refused = cmp.Or(refused, err)
	if len(told) == 0 && !in.CanClose && !d.storeSessions().HasRecord(id) {
		return refused
	}
	var changed, unread bool // unread is whether one is to be read at once
	var due []session.WorkEvent
	err = d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		due = d.unkept.take(id)
		var left bool
		if rec, ok := tx.Record(id); ok {
			left = conversation != "" && rec.Conv.ConversationID != "" && rec.Conv.ConversationID != conversation
		}
		var err error
		_, changed, err = tx.UpdateMeta(id, func(m *sessionstore.Meta) bool {
			was := *m
			workAfter(&was, due)
			var next sessionstore.Meta
			next, unread = toldWork(was, told, dropped, in)
			if refused == nil && len(next.PullRequests) > maxAgentPullRequest {
				refused = errTooManyPullRequests
			}
			if refused != nil {
				next, unread = was, false
				next.CanClose, next.StepsLeft, next.Told = false, true, max(was.Told, 1)
			}
			if left {
				next.LeaveWork()
			}
			if next.SameWork(*m) {
				return false
			}
			*m = next
			return true
		})
		return err
	})
	if err != nil {
		changed = false
		d.unkept.add(id, due, nil)
	}
	if changed {
		d.changes.fire(false, true)
	}
	if changed && unread {
		select {
		case d.pullRequestsTold <- struct{}{}:
		default:
		}
	}
	return cmp.Or(refused, err)
}

// toldWork is what m has of the agent's work after a report that names the
// pull requests told and takes back those dropped, and whether one is unread.
func toldWork(m sessionstore.Meta, told, dropped []string, in reportProgressArgs) (_ sessionstore.Meta, unread bool) {
	if m.Told == 0 || len(told) > 0 {
		m.Told++
	}
	var prs []sessionstore.PullRequest
	for _, pr := range m.PullRequests {
		named := slices.Contains(told, pr.URL)
		if !named && (slices.Contains(dropped, pr.URL) || protocol.PullRequestSettled(pr.ForgeState)) {
			continue
		}
		if named && pr.ForgeState == protocol.PullRequestClosed {
			pr.ForgeState, unread = "", true // it may be open again
		}
		if named {
			pr.Named = m.Told
		}
		pr.Earlier = !named && (pr.Earlier || in.Done == 0)
		prs = append(prs, pr)
	}
	for _, url := range told {
		if !slices.ContainsFunc(prs, func(pr sessionstore.PullRequest) bool { return pr.URL == url }) {
			prs, unread = append(prs, sessionstore.PullRequest{URL: url, Named: m.Told}), true
		}
	}
	m.PullRequests, m.CanClose, m.StepsLeft, m.InTurn = prs, in.CanClose, in.Done < in.Total, false
	return m, unread
}

var errTooManyPullRequests = fmt.Errorf("a session has at most %d pull requests: take back those you do not work on with drop_pull_requests", maxAgentPullRequest)

// pullRequestURLs are the pull requests that addresses are of, each once and
// no more than a session has.
func pullRequestURLs(addresses []string) ([]string, error) {
	var urls []string
	for _, address := range addresses {
		url, err := forge.PullRequestURL(address)
		if err != nil {
			return nil, err
		}
		if slices.Contains(urls, url) {
			continue
		}
		if len(urls) == maxAgentPullRequest {
			return nil, errTooManyPullRequests
		}
		urls = append(urls, url)
	}
	return urls, nil
}

// agentWorkOn keeps of what was told of session id's work what still holds
// after ev.
func (d *Daemon) agentWorkOn(id string, ev session.WorkEvent) {
	d.unkept.add(id, nil, []session.WorkEvent{ev})
	d.keepWork(id)
}

// keepWork saves what became of session id's work since it was last saved.
// What cannot be saved holds all the same, and is tried again before anything
// else is kept of the work, and with each round of reading pull requests.
func (d *Daemon) keepWork(id string) {
	rec, ok := d.storeSessions().Get(id)
	if !ok || d.unkept.after(rec).SameWork(rec.Meta) {
		d.unkept.take(id)
		return
	}
	var due []session.WorkEvent
	_, _, err := d.storeSessions().CommitMeta(id, func(m *sessionstore.Meta) bool {
		was := *m
		due = d.unkept.take(id)
		workAfter(m, due)
		return !m.SameWork(was)
	})
	if err != nil {
		d.unkept.add(id, due, nil)
		d.log.Warn("could not keep what became of an agent's work", "session", id, "err", err)
	}
	d.changes.fire(false, true)
}

// workAfter makes of m what still holds of the agent's work after events.
func workAfter(m *sessionstore.Meta, events []session.WorkEvent) {
	for _, ev := range events {
		switch ev {
		case session.WorkBegan:
			m.BeginWork()
		case session.WorkEnded:
			m.EndWork()
		case session.WorkMoved:
			m.LeaveWork()
		}
	}
}

// unkeptWork has the events of agents' work that are not saved yet, by session.
type unkeptWork struct {
	mu sync.Mutex
	of map[string][]session.WorkEvent
}

// add puts events before and after those of session id. Only the last of each
// kind is kept, as it does all that those before it did.
func (u *unkeptWork) add(id string, before, after []session.WorkEvent) {
	u.mu.Lock()
	defer u.mu.Unlock()
	var events []session.WorkEvent
	for _, ev := range slices.Concat(before, u.of[id], after) {
		events = append(slices.DeleteFunc(events, func(was session.WorkEvent) bool { return was == ev }), ev)
	}
	if len(events) == 0 {
		return
	}
	if u.of == nil {
		u.of = map[string][]session.WorkEvent{}
	}
	u.of[id] = events
}

func (u *unkeptWork) take(id string) []session.WorkEvent {
	u.mu.Lock()
	defer u.mu.Unlock()
	events := u.of[id]
	delete(u.of, id)
	return events
}

func (u *unkeptWork) sessions() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Collect(maps.Keys(u.of))
}

// after is what rec has of its session with the events that are not saved.
func (u *unkeptWork) after(rec *sessionstore.Record) sessionstore.Meta {
	u.mu.Lock()
	defer u.mu.Unlock()
	m := rec.Meta
	workAfter(&m, u.of[rec.ID])
	return m
}

// pullRequestRound is which pull requests are read in a round.
type pullRequestRound int

const (
	toldPullRequests pullRequestRound = iota // those not asked for yet
	openPullRequests                         // and the open ones
	allPullRequests                          // and the closed ones, which may be open again
)

func (r pullRequestRound) reads(pr sessionstore.PullRequest) bool {
	switch pr.ForgeState {
	case "":
		return !pr.Missing || r >= openPullRequests
	case protocol.PullRequestMerged:
		return false
	case protocol.PullRequestClosed:
		return r == allPullRequests
	default:
		return r >= openPullRequests
	}
}

// watchPullRequests follows the agents' pull requests until each is merged.
// One just told of is read at once, and the others when their round is due.
func (d *Daemon) watchPullRequests(ctx context.Context, read func(ctx context.Context, url string) (string, error)) {
	wait, rounds, now := pullRequestsEvery, 0, allPullRequests
	due := time.NewTimer(wait)
	defer due.Stop()
	for {
		told := d.pullRequestsTold
		switch err := d.readPullRequests(ctx, now, read); {
		case err != nil:
			d.log.Debug("GitHub does not answer for the agents' pull requests", "err", err)
			wait, told = min(2*wait, pullRequestsMaxWait), nil
			due.Reset(wait)
		case now != toldPullRequests:
			rounds++
			wait = pullRequestsEvery
			due.Reset(wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-due.C:
			now = openPullRequests
			if rounds%closedPullRequestRounds == 0 {
				now = allPullRequests
			}
		case <-told:
			now = toldPullRequests
		}
	}
}

// readPullRequests reads each pull request of round, once however many
// sessions have it, and keeps what became of it. One
// whose number does not exist twice in a row is dropped, as nothing ever
// settles it. It stops at the first GitHub refuses, returning why. One that
// takes too long is left for the next round, and is an error only when none
// was answered.
func (d *Daemon) readPullRequests(ctx context.Context, round pullRequestRound, read func(ctx context.Context, url string) (string, error)) error {
	for _, id := range d.unkept.sessions() {
		d.keepWork(id)
	}
	records := d.storeSessions().AllRecords()
	// unseen are those that GitHub says nothing of, unknown among them.
	states, unknown, unseen := map[string]string{}, map[string]bool{}, map[string]bool{}
	refused := func() error {
		var late error
		answered := false
		for _, rec := range records {
			for _, pr := range rec.Meta.PullRequests {
				if _, done := states[pr.URL]; done || !round.reads(pr) {
					continue
				}
				asked, cancel := context.WithTimeout(ctx, pullRequestTimeout)
				state, err := read(asked, pr.URL)
				cancel()
				states[pr.URL] = state
				switch {
				case ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, forge.ErrTooSlow)):
					late = err
					continue
				case errors.Is(err, forge.ErrNoPullRequest):
					unknown[pr.URL], unseen[pr.URL] = true, true
				case errors.Is(err, forge.ErrPullRequestUnread):
					unseen[pr.URL] = true
					d.log.Debug("could not read an agent's pull request", "url", pr.URL, "err", err)
				case err != nil:
					return err
				}
				answered = true
			}
		}
		if answered {
			return nil
		}
		return late
	}()
	// became is what m has once the round is kept, asked being what it had as
	// the round began: what a report changed since is left for the next.
	became := func(m, asked sessionstore.Meta) []sessionstore.PullRequest {
		var next []sessionstore.PullRequest
		for _, pr := range m.PullRequests {
			if !slices.ContainsFunc(asked.PullRequests, func(was sessionstore.PullRequest) bool {
				return was.URL == pr.URL && was.ForgeState == pr.ForgeState && was.Named == pr.Named
			}) {
				next = append(next, pr)
				continue
			}
			pr.ForgeState = cmp.Or(states[pr.URL], pr.ForgeState)
			if pr.ForgeState == protocol.PullRequestClosed && unseen[pr.URL] {
				pr.ForgeState = "" // it may be open again
			}
			// One of an earlier job tells nothing of the last, unless that is
			// said to be done with too.
			if pr.Missing && unknown[pr.URL] || pr.Earlier && !m.CanClose && protocol.PullRequestSettled(pr.ForgeState) {
				continue
			}
			if _, asked := states[pr.URL]; asked {
				pr.Missing = unknown[pr.URL]
			}
			next = append(next, pr)
		}
		return next
	}
	changed := false
	for _, rec := range records {
		if slices.Equal(became(rec.Meta, rec.Meta), rec.Meta.PullRequests) {
			continue
		}
		_, kept, err := d.storeSessions().CommitMeta(rec.ID, func(m *sessionstore.Meta) bool {
			prs := became(*m, rec.Meta)
			if slices.Equal(prs, m.PullRequests) {
				return false
			}
			m.PullRequests = prs
			return true
		})
		if err != nil {
			d.log.Warn("could not keep the state of an agent's pull request", "session", rec.ID, "err", err)
		}
		changed = changed || kept
	}
	if changed {
		d.changes.fire(false, true)
	}
	return refused
}

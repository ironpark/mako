package daemon

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/forge"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	// pullRequestsEvery is how often the pull requests of agents are read.
	pullRequestsEvery   = time.Minute
	pullRequestTimeout  = 20 * time.Second
	maxAgentPullRequest = 16
)

// agentWork is what m tells of its agent's work, nil for nothing.
func agentWork(m sessionstore.Meta) *protocol.AgentWork {
	if len(m.PullRequests) == 0 && !m.CanClose {
		return nil
	}
	w := &protocol.AgentWork{CanClose: m.CanClose}
	for _, pr := range m.PullRequests {
		w.PullRequests = append(w.PullRequests, &protocol.AgentPullRequest{Url: pr.URL, State: pr.ForgeState})
	}
	return w
}

// noteAgentWork keeps what a report tells of the work of session id's agent.
// A report of nothing done begins another job: what was settled before says
// nothing of it.
func (d *Daemon) noteAgentWork(id string, in reportProgressArgs) error {
	var told []string
	for _, address := range in.PullRequests {
		url, err := forge.PullRequestURL(address)
		if err != nil {
			return err
		}
		told = append(told, url)
	}
	if len(told) == 0 && !in.CanClose && !d.storeSessions().HasRecord(id) {
		return nil
	}
	var tooMany bool
	_, changed, err := d.storeSessions().CommitMeta(id, func(m *sessionstore.Meta) bool {
		prs := slices.Clone(m.PullRequests)
		if in.Done == 0 {
			prs = slices.DeleteFunc(prs, func(pr sessionstore.PullRequest) bool { return protocol.PullRequestSettled(pr.ForgeState) })
		}
		for _, url := range told {
			i := slices.IndexFunc(prs, func(pr sessionstore.PullRequest) bool { return pr.URL == url })
			switch {
			case i < 0:
				prs = append(prs, sessionstore.PullRequest{URL: url})
			case prs[i].ForgeState == protocol.PullRequestClosed:
				prs[i].ForgeState = "" // it may be open again
			}
		}
		if tooMany = len(prs) > maxAgentPullRequest; tooMany {
			return false
		}
		if slices.Equal(prs, m.PullRequests) && m.CanClose == in.CanClose {
			return false
		}
		m.PullRequests, m.CanClose = prs, in.CanClose
		return true
	})
	switch {
	case err != nil:
		return err
	case tooMany:
		return fmt.Errorf("a session has at most %d pull requests", maxAgentPullRequest)
	case !changed:
		return nil
	}
	d.changes.fire(true, false)
	select {
	case d.pullRequestsTold <- struct{}{}:
	default:
	}
	return nil
}

// watchPullRequests follows the agents' pull requests until each is merged
// or closed.
func (d *Daemon) watchPullRequests(ctx context.Context) {
	tick := time.NewTicker(pullRequestsEvery)
	defer tick.Stop()
	for {
		d.readPullRequests(ctx, forge.PullRequestState)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-d.pullRequestsTold:
		}
	}
}

// readPullRequests reads each pull request not settled yet, once however many
// sessions have it, and keeps what became of it.
func (d *Daemon) readPullRequests(ctx context.Context, read func(ctx context.Context, url string) (string, error)) {
	states := map[string]string{}
	changed := false
	for _, rec := range d.storeSessions().AllRecords() {
		moved := false
		for _, pr := range rec.Meta.PullRequests {
			if protocol.PullRequestSettled(pr.ForgeState) {
				continue
			}
			state, done := states[pr.URL]
			if !done {
				if ctx.Err() != nil {
					return
				}
				asked, cancel := context.WithTimeout(ctx, pullRequestTimeout)
				var err error
				state, err = read(asked, pr.URL)
				cancel()
				if err != nil {
					d.log.Debug("could not read an agent's pull request", "url", pr.URL, "err", err)
				}
				states[pr.URL] = state
			}
			moved = moved || state != "" && state != pr.ForgeState
		}
		if !moved {
			continue
		}
		_, kept, err := d.storeSessions().CommitMeta(rec.ID, func(m *sessionstore.Meta) bool {
			prs := slices.Clone(m.PullRequests)
			for i, pr := range prs {
				if state := states[pr.URL]; state != "" {
					prs[i].ForgeState = state
				}
			}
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
		d.changes.fire(true, false)
	}
}

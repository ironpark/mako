package daemon

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// workRule is when a session can be deleted, by the events in the order its
// agent met them: only for what was said or merged in the conversation and
// job at hand, with nothing left and nothing begun since.
type workRule struct {
	state     map[string]string // of each pull request followed
	named     map[string]bool   // those of the job at hand
	stepsLeft bool
	canClose  bool
	inTurn    bool // one that has told of nothing yet
	told      bool // of anything, ever
}

func (r *workRule) forgetSettled(except []string) {
	for url, state := range r.state {
		if state == "merged" && !slices.Contains(except, url) {
			delete(r.state, url)
			delete(r.named, url)
		}
	}
}

func (r *workRule) report(in reportProgressArgs) {
	r.forgetSettled(in.PullRequests)
	if in.Done == 0 {
		clear(r.named)
	}
	for _, url := range in.PullRequests {
		if r.named[url] = true; r.state[url] == "" {
			r.state[url] = "unread"
		}
	}
	r.stepsLeft, r.canClose, r.inTurn, r.told = in.Done < in.Total, in.CanClose, false, true
}

func (r *workRule) begin() {
	r.forgetSettled(nil)
	r.canClose, r.inTurn = false, true
}

func (r *workRule) move() {
	r.begin()
	clear(r.named)
	r.stepsLeft, r.inTurn = false, false
}

func (r *workRule) read(states map[string]string) {
	for url := range r.state {
		if r.state[url] = states[url]; states[url] == "merged" && !r.named[url] && !r.canClose {
			delete(r.state, url) // of a job before, so it tells nothing
		}
	}
}

func (r *workRule) canDelete() bool {
	for _, state := range r.state {
		if state != "merged" {
			return false
		}
	}
	return !r.stepsLeft && !r.inTurn && (r.canClose || len(r.named) > 0)
}

// holdsBack is whether the session that started this one waits for it: for all
// it was told of but that it can be deleted.
func (r *workRule) holdsBack() bool { return r.told && !r.canDelete() }

// workSeedEnv gives TestWorkIsKeptInTheOrderItCame the seed of a run to repeat.
const workSeedEnv = "MAKO_TEST_WORK_SEED"

// Reports, turns and changes of conversation that come at once are kept in the
// order the session took them, so that none of them brings back what another
// has cleared: the session can be deleted, or go with the one that started it,
// when the rule says so, and never otherwise.
func TestWorkIsKeptInTheOrderItCame(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	if given := os.Getenv(workSeedEnv); given != "" {
		var err error
		if seed, err = strconv.ParseUint(given, 10, 64); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		if t.Failed() {
			t.Logf("to repeat: %s=%d go test -race -count=100 -run '^%s$' ./internal/app/daemon", workSeedEnv, seed, t.Name())
		}
	}()
	r := rand.New(rand.NewPCG(seed, 0))
	urls := []string{"https://github.com/o/r/pull/1", "https://github.com/o/r/pull/2", "https://github.com/o/r/pull/3"}
	var deletable, not, holds int
	var a workAgent
	var rule *workRule
	var log []string
	for step := range 400 {
		if step%20 == 0 {
			a, log = newWorkAgent(t), nil
			rule = &workRule{state: map[string]string{}, named: map[string]bool{}}
			// The record names no conversation, so only the session's order tells.
			a.d.storeSessions().Update(func(records map[string]*sessionstore.Record) bool {
				records[a.sess.ID()].Conv = sessionstore.Conversation{}
				return true
			})
		}
		// Each event starts once the session has taken the one before, and all
		// wait for the store: which is let in first is chance.
		var kept sync.WaitGroup
		if err := a.d.storeSessions().Commit(func(*sessionstore.Tx) error {
			for i, event := range r.Perm(4)[:1+r.IntN(4)] {
				var does func()
				var taken func(*protocol.SessionInfo) bool
				switch event {
				case 0:
					log = append(log, "turn")
					rule.begin()
					does = func() { a.sess.SetStatus(protocol.AgentWorking) }
					taken = func(s *protocol.SessionInfo) bool { return s.GetStatus() == protocol.AgentWorking }
				case 1:
					id := fmt.Sprintf("conversation %d", step)
					log = append(log, id)
					rule.move()
					does = func() { a.sess.SetConversation(id, "") }
					taken = func(s *protocol.SessionInfo) bool { return s.GetConversationId() == id }
				default:
					total := 10 + 10*step + i // tells the reports apart
					in := reportProgressArgs{Done: []int{0, 1, total, total, total}[r.IntN(5)], Total: total}
					for _, url := range urls {
						if r.IntN(3) == 0 {
							in.PullRequests = append(in.PullRequests, url)
						}
					}
					in.CanClose = in.Done == in.Total && r.IntN(2) == 0
					log = append(log, fmt.Sprintf("report %+v", in))
					rule.report(in)
					does = func() {
						a.sess.ReportJobProgress(uint32(in.Done), uint32(in.Total), 0, time.Now(), func(conversation string) {
							if err := a.d.noteAgentWork(a.sess.ID(), conversation, in); err != nil {
								t.Error(err)
							}
						})
					}
					taken = func(s *protocol.SessionInfo) bool { return s.GetJobProgress().GetTotal() == uint32(total) }
				}
				kept.Go(does)
				for deadline := time.Now().Add(5 * time.Second); !taken(a.sess.Info()); time.Sleep(20 * time.Microsecond) {
					if time.Now().After(deadline) {
						return fmt.Errorf("the session does not take %s", log[len(log)-1])
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		kept.Wait()
		if r.IntN(4) == 0 {
			log = append(log, "canceled")
			a.sess.SetStatus(protocol.AgentIdle)
		} else {
			log = append(log, "ended")
			rule.inTurn = false
			a.sess.SetStatus(protocol.AgentDone)
		}
		check := func() {
			got, want := protocol.WorkSettled(a.info()), rule.canDelete()
			if got != want {
				rec, _ := a.d.storeSessions().Get(a.sess.ID())
				t.Fatalf("seed %d, step %d: can be deleted: %v, want %v, after\n%q\nthe rule: %+v\nthe session: %v\nits record: %+v, at conversation %q",
					seed, step, got, want, log, *rule, a.info(), rec.Meta, rec.Conv.ConversationID)
			}
			if got {
				deletable++
			} else {
				not++
			}
			held := protocol.WorkOf(a.info()) == protocol.WorkLeft
			if held != rule.holdsBack() {
				t.Fatalf("seed %d, step %d: holds back the session that started it: %v, want %v, after\n%q\nthe rule: %+v\nthe session: %v",
					seed, step, held, rule.holdsBack(), log, *rule, a.info())
			}
			if held {
				holds++
			}
		}
		check()
		if r.IntN(2) == 0 {
			states := map[string]string{}
			for _, url := range urls {
				if states[url] = "merged"; rule.state[url] != "merged" && r.IntN(3) == 0 {
					states[url] = "open"
				}
			}
			log = append(log, fmt.Sprint(states))
			rule.read(states)
			if err := a.d.readPullRequests(t.Context(), allPullRequests, func(_ context.Context, url string) (string, error) { return states[url], nil }); err != nil {
				t.Fatal(err)
			}
			check()
		}
	}
	if deletable == 0 || not == 0 || holds == 0 {
		t.Errorf("could be deleted %d times and not %d times, and held another back %d times: the test tells nothing", deletable, not, holds)
	}
}

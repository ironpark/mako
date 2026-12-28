//go:build unix

package session

import (
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/osc7501"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func b64Enc(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}

func TestProgramStatusLifecycleOnPlainShell(t *testing.T) {
	t.Parallel()
	s, err := Start(Spec{
		ID:      "prog-shell",
		Agent:   "shell",
		Command: []string{"/bin/sh", "-c", "sleep 10"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	// 1. Working with progress (split across two chunks to test streaming framing).
	seqWork := "\x1b]7501;state=working:progress=40:app=terraform:msg=" + b64Enc("Refreshing state") + "\x1b\\"
	s.feed([]byte("plan output\r\n" + seqWork[:15]))
	s.feed([]byte(seqWork[15:]))

	info := s.Info()
	if info.GetStatus() != protocol.AgentWorking || !info.GetBusy() {
		t.Fatalf("after working: status=%q busy=%v", info.GetStatus(), info.GetBusy())
	}
	if info.GetAttentionSeq() != 0 {
		t.Fatalf("working bumped attention_seq=%d", info.GetAttentionSeq())
	}
	ps := info.GetProgramStatus()
	if ps == nil || ps.GetState() != osc7501.StateWorking || ps.GetProgress() != 40 || ps.GetApp() != "terraform" || ps.GetMessage() != "Refreshing state" {
		t.Fatalf("unexpected ProgramStatus: %+v", ps)
	}
	snap, err := s.Snapshot(false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(snap.GetText(), "plan output") || snap.GetProgramStatus().GetApp() != "terraform" {
		t.Fatalf("snapshot text=%q program_status=%+v", snap.GetText(), snap.GetProgramStatus())
	}

	// 2. Blocked transitions status to AgentWaiting and bumps AttentionSeq.
	seqBlocked := "\x1b]7501;state=blocked:kind=permission:app=terraform:msg=" + b64Enc("Apply 3 to add?") + "\x07"
	s.feed([]byte(seqBlocked))
	info = s.Info()
	if info.GetStatus() != protocol.AgentWaiting || info.GetAttentionSeq() == 0 {
		t.Fatalf("after blocked: status=%q att=%d", info.GetStatus(), info.GetAttentionSeq())
	}
	blockedSeq, blockedAtt := info.GetStateSeq(), info.GetAttentionSeq()

	// 3. Duplicate identical blocked report must not advance StateSeq or AttentionSeq.
	s.feed([]byte(seqBlocked))
	info = s.Info()
	if info.GetStateSeq() != blockedSeq || info.GetAttentionSeq() != blockedAtt {
		t.Fatalf("duplicate blocked bumped seqs: got (%d,%d), want (%d,%d)", info.GetStateSeq(), info.GetAttentionSeq(), blockedSeq, blockedAtt)
	}

	// 4. Done transitions to AgentDone, increments Turns, and bumps AttentionSeq.
	s.feed([]byte("\x1b]7501;state=done:app=terraform:msg=" + b64Enc("Apply complete!") + "\x1b\\"))
	info = s.Info()
	if info.GetStatus() != protocol.AgentDone || info.GetTurns() != 1 || info.GetAttentionSeq() <= blockedAtt {
		t.Fatalf("after done: status=%q turns=%d att=%d (prev=%d)", info.GetStatus(), info.GetTurns(), info.GetAttentionSeq(), blockedAtt)
	}
	doneAtt := info.GetAttentionSeq()

	// 5. Error transitions to AgentError and bumps AttentionSeq.
	s.feed([]byte("\x1b]7501;state=error:app=terraform:msg=" + b64Enc("Lock failed") + "\x1b\\"))
	info = s.Info()
	if info.GetStatus() != protocol.AgentError || info.GetAttentionSeq() <= doneAtt {
		t.Fatalf("after error: status=%q att=%d (prev=%d)", info.GetStatus(), info.GetAttentionSeq(), doneAtt)
	}
	errAtt := info.GetAttentionSeq()

	// 6. Clear removes ProgramStatus and clears Status without bumping AttentionSeq.
	s.feed([]byte("\x1b]7501;state=clear\x1b\\"))
	info = s.Info()
	if info.GetStatus() != "" || info.GetProgramStatus() != nil || info.GetAttentionSeq() != errAtt {
		t.Fatalf("after clear: status=%q ps=%v att=%d (prev=%d)", info.GetStatus(), info.GetProgramStatus(), info.GetAttentionSeq(), errAtt)
	}
}

func TestProgramStatusDoesNotInterfereWithAgentDriver(t *testing.T) {
	t.Parallel()
	s, err := Start(Spec{
		ID:      "agent-driver",
		Agent:   "claude",
		Caps:    protocol.CapHooks,
		Command: []string{"/bin/sh", "-c", "sleep 10"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	s.SetStatus(protocol.AgentWorking)
	s.ReportJobProgress(1, 5, 7*time.Minute, time.Now(), nil)
	before := s.Info()
	if before.GetStatus() != protocol.AgentWorking || before.GetAttentionSeq() != 0 {
		t.Fatalf("initial agent status=%q att=%d", before.GetStatus(), before.GetAttentionSeq())
	}

	// Emitting OSC 7501 blocked/error must surface ProgramStatus without overriding
	// the coding agent driver's status or bumping AttentionSeq.
	s.feed([]byte("\x1b]7501;state=blocked:job=3/4/1:kind=permission:app=claude-code:msg=" + b64Enc("Allow Bash?") + "\x1b\\"))
	after := s.Info()
	if p := after.GetJobProgress(); p.GetDone() != 1 || p.GetTotal() != 5 || p.GetLeftMs() != (7*time.Minute).Milliseconds() {
		t.Fatalf("OSC 7501 overwrote agent progress: %+v", p)
	}
	if after.GetStatus() != protocol.AgentWorking {
		t.Fatalf("OSC 7501 overrode agent driver status: got %q, want %q", after.GetStatus(), protocol.AgentWorking)
	}
	if after.GetAttentionSeq() != 0 {
		t.Fatalf("OSC 7501 bumped agent driver attention_seq=%d", after.GetAttentionSeq())
	}
	if after.GetProgramStatus().GetState() != osc7501.StateBlocked || after.GetProgramStatus().GetApp() != "claude-code" {
		t.Fatalf("ProgramStatus not surfaced on agent session: %+v", after.GetProgramStatus())
	}

	// When the coding agent is idle, OSC 7501 state=working must not mark Busy.
	s.SetStatus(protocol.AgentIdle)
	s.feed([]byte("\x1b]7501;state=working:app=cargo:progress=50\x1b\\"))
	idleInfo := s.Info()
	if idleInfo.GetBusy() {
		t.Fatalf("OSC 7501 state=working marked coding-agent session Busy")
	}
	if idleInfo.GetStatus() != protocol.AgentIdle {
		t.Fatalf("OSC 7501 state=working overrode agent status: got %q, want %q", idleInfo.GetStatus(), protocol.AgentIdle)
	}
}

func TestProgramStatusFeatureDetectionQueryReply(t *testing.T) {
	want := strings.ReplaceAll(osc7501.QueryReply, "\x1b", "E")
	for _, b := range procBackends() {
		t.Run(b.name, func(t *testing.T) {
			got := strings.ReplaceAll(replies(t, b, `printf '\033]7501;?\033\\'`, func(s *Session) {}), "\n", "")
			if !strings.Contains(got, want) {
				t.Fatalf("OSC 7501 query reply = %q, want %q", got, want)
			}
		})
	}
}

func TestProgramStatusClearedOnProcessExit(t *testing.T) {
	t.Parallel()
	s, err := Start(Spec{
		ID:      "prog-exit",
		Agent:   "shell",
		Command: []string{"/bin/sh", "-c", `printf '\033]7501;state=working:app=make\033\\'`},
		Cols:    40,
		Rows:    5,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for exit")
	}
	info := s.Info()
	if info.GetState() != protocol.StateExited || info.GetProgramStatus() != nil || info.GetStatus() != "" {
		t.Fatalf("exited session retained program status: state=%q status=%q ps=%+v", info.GetState(), info.GetStatus(), info.GetProgramStatus())
	}
	for _, styled := range []bool{false, true} {
		snap, err := s.Snapshot(styled)
		if err != nil {
			t.Fatalf("Snapshot(styled=%v) error = %v", styled, err)
		}
		if snap.GetProgramStatus() != nil {
			t.Fatalf("exited Snapshot(styled=%v) retained ProgramStatus: %+v", styled, snap.GetProgramStatus())
		}
	}
}

func TestProgramStatusConcurrentFeedInfoSnapshot(t *testing.T) {
	t.Parallel()
	s, err := Start(Spec{
		ID:      "prog-race",
		Agent:   "shell",
		Command: []string{"/bin/sh", "-c", "sleep 10"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := range 50 {
			if i%5 == 0 {
				s.feed([]byte("\x1b]7501;state=clear\x1b\\"))
			} else {
				s.feed([]byte("\x1b]7501;state=working:app=make:progress=50:msg=" + b64Enc("step") + "\x1b\\"))
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 50 {
			_ = s.Info()
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 50 {
			_, _ = s.Snapshot(i%2 == 0)
		}
	}()
	wg.Wait()
}

func TestProgramStatusQueryOrderedBeforeDA1InSameChunk(t *testing.T) {
	want := strings.ReplaceAll(osc7501.QueryReply, "\x1b", "E")
	for _, b := range procBackends() {
		t.Run(b.name, func(t *testing.T) {
			got := strings.ReplaceAll(replies(t, b, `printf '\033]7501;?\033\\\033[c'`, func(s *Session) {}), "\n", "")
			idx7501 := strings.Index(got, want)
			idxDA1 := strings.Index(got, "E[?")
			if idx7501 < 0 || idxDA1 < 0 {
				t.Fatalf("missing expected replies in %q (idx7501=%d idxDA1=%d)", got, idx7501, idxDA1)
			}
			if idx7501 >= idxDA1 {
				t.Fatalf("OSC 7501 reply arrived after DA1 sentinel: %q", got)
			}
		})
	}
}

func TestProgramStatusDuplicateConsistencyResetStaleThrottleAndReplay(t *testing.T) {
	t.Parallel()
	s, err := Start(Spec{
		ID:      "prog-state",
		Agent:   "shell",
		Command: []string{"/bin/sh", "-c", "sleep 10"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	// 1. Duplicate report keeps Info and Snapshot UpdatedAt consistent.
	s.feed([]byte("\x1b]7501;state=working:app=make\x1b\\"))
	info1 := s.Info()
	time.Sleep(5 * time.Millisecond)
	s.feed([]byte("\x1b]7501;state=working:app=make\x1b\\"))
	info2 := s.Info()
	snap2, err := s.Snapshot(false)
	if err != nil {
		t.Fatal(err)
	}
	if !info2.GetProgramStatus().GetUpdatedAt().AsTime().Equal(snap2.GetProgramStatus().GetUpdatedAt().AsTime()) {
		t.Fatalf("Info UpdatedAt=%v != Snapshot UpdatedAt=%v", info2.GetProgramStatus().GetUpdatedAt().AsTime(), snap2.GetProgramStatus().GetUpdatedAt().AsTime())
	}
	if info1.GetStateSeq() != info2.GetStateSeq() {
		t.Fatalf("duplicate report changed state_seq: %d -> %d", info1.GetStateSeq(), info2.GetStateSeq())
	}

	// 2. Stale working status expires after staleWork inactivity.
	s.mu.Lock()
	future := time.Now().Add(staleWork + time.Second)
	s.recomputeLocked(future)
	s.mu.Unlock()
	if got := s.Info().GetProgramStatus(); got != nil {
		t.Fatalf("stale working status not expired: %+v", got)
	}

	// 3. Burst of same-state error records does not flood AttentionSeq.
	for i := range 20 {
		msg := b64Enc(fmt.Sprintf("err-%d", i))
		s.feed([]byte(fmt.Sprintf("\x1b]7501;state=error:id=t/%d:msg=%s\x1b\\", i, msg)))
	}
	burstInfo := s.Info()
	if burstInfo.GetAttentionSeq() > burstInfo.GetStateSeq()-18 {
		t.Fatalf("attention flooded on error burst: state_seq=%d attention_seq=%d", burstInfo.GetStateSeq(), burstInfo.GetAttentionSeq())
	}

	// 4. resetProgramStatusLocked followed by recomputeLocked bumps StateSeq.
	beforeReset := s.Info().GetStateSeq()
	s.mu.Lock()
	s.resetProgramStatusLocked()
	s.recomputeLocked(time.Now())
	s.mu.Unlock()
	if afterReset := s.Info().GetStateSeq(); afterReset <= beforeReset {
		t.Fatalf("resetProgramStatusLocked did not bump state_seq: %d -> %d", beforeReset, afterReset)
	}

	// 5. feedReplay restores status silently without PTY replies or attention bumps.
	beforeReplayAttn := s.Info().GetAttentionSeq()
	s.feedReplay([]byte("\x1b]7501;?\x1b\\\x1b]7501;state=blocked:kind=permission:app=tf\x1b\\"))
	select {
	case r := <-s.replies:
		t.Fatalf("feedReplay unexpectedly queued reply %q", string(r))
	default:
	}
	replayed := s.Info()
	if replayed.GetProgramStatus().GetState() != osc7501.StateBlocked {
		t.Fatalf("feedReplay did not restore blocked ProgramStatus: %+v", replayed.GetProgramStatus())
	}
	if replayed.GetAttentionSeq() != beforeReplayAttn {
		t.Fatalf("feedReplay bumped attention_seq: %d -> %d", beforeReplayAttn, replayed.GetAttentionSeq())
	}
}

func TestProgramReportsInOneReadEmitEachStatus(t *testing.T) {
	t.Parallel()
	var statuses []string
	s, err := Start(Spec{ID: "osc", Agent: "shell", Command: []string{"cat"}, OnLifecycleEvent: func(ev LifecycleEvent) {
		if ev.Kind == LifecycleStatus {
			statuses = append(statuses, ev.Session.GetStatus())
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.feedAndCommitSeq([]byte("\x1b]7501;state=working\x07\x1b]7501;state=done\x07"), 10)
	if !slices.Equal(statuses, []string{protocol.AgentWorking, protocol.AgentDone}) {
		t.Fatalf("statuses in one read %v", statuses)
	}
}

func TestProgramTellsItsJob(t *testing.T) {
	t.Parallel()
	s, err := Start(Spec{ID: "prog-job", Agent: "shell", Command: []string{"/bin/sh", "-c", "sleep 10"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.feed([]byte("\x1b]7501;state=idle\x07"))
	s.feed([]byte("\x1b]7501;state=working:job=4/4/0\x07"))
	if p := s.Info().GetJobProgress(); p.GetDone() != 4 || p.GetTotal() != 4 {
		t.Fatalf("lost completion on entering turn: %+v", p)
	}
	s.feed([]byte("\x1b]7501;state=working:job=3/8/12\x1b\\"))
	s.feed([]byte("\x1b]7501;state=working\x1b\\")) // tells nothing new of it
	p := s.Info().GetJobProgress()
	if p.GetDone() != 3 || p.GetTotal() != 8 || p.GetLeftMs() != (12*time.Minute).Milliseconds() {
		t.Fatalf("job progress %+v", p)
	}
	// Parts of the program tell nothing of the whole, nor does their end.
	s.feed([]byte("\x1b]7501;state=done:id=part:job=1/1/0\x1b\\\x1b]7501;state=clear:id=part\x1b\\"))
	if p := s.Info().GetJobProgress(); p.GetDone() != 3 || p.GetTotal() != 8 {
		t.Fatalf("a part's report changed the job: %+v", p)
	}
	s.feed([]byte("\x1b]7501;state=clear\x1b\\"))
	if p := s.Info().GetJobProgress(); p != nil {
		t.Fatalf("the job outlived the program's report: %+v", p)
	}
	// What the agent told by its tool is not the program's to clear.
	s.ReportJobProgress(1, 5, 0, time.Now(), nil)
	s.feed([]byte("\x1b]7501;state=clear\x1b\\"))
	if p := s.Info().GetJobProgress(); p.GetDone() != 1 {
		t.Fatalf("a program cleared the agent's job: %+v", p)
	}
}

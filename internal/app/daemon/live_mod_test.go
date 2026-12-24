package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestModLinkAsk(t *testing.T) {
	type answer struct {
		reply modReply
		err   error
	}
	ask := func(ctx context.Context, l *modLinks) <-chan answer {
		out := make(chan answer, 1)
		go func() {
			reply, err := l.ask(ctx, "s", modRequest{Kind: modFork, Prompt: "q"})
			out <- answer{reply, err}
		}()
		synctest.Wait()
		return out
	}
	noneLeft := func(t *testing.T, l *modLinks) {
		t.Helper()
		if rest, _ := l.take("s", 0); len(rest) != 0 {
			t.Fatalf("settled requests are still handed out: %+v", rest)
		}
	}

	t.Run("replied", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var l modLinks
			defer l.poll("s", func() {})()
			got := ask(t.Context(), &l)
			reqs, _ := l.take("s", 0)
			if len(reqs) != 1 || reqs[0].Prompt != "q" {
				t.Fatalf("handed out %+v", reqs)
			}
			if again, _ := l.take("s", reqs[0].ID); len(again) != 0 {
				t.Fatalf("a request taken came again: %+v", again)
			}
			// A mod loaded again has no cursor.
			if again, _ := l.take("s", 0); len(again) != 1 {
				t.Fatalf("a request the last load took did not come to the next: %+v", again)
			}
			if l.reply("other", reqs[0].ID, modReply{Text: "stolen"}) {
				t.Fatal("another session's mod replied to the request")
			}
			// However long it takes, while the mod is there.
			time.Sleep(time.Minute)
			if !l.reply("s", reqs[0].ID, modReply{Text: "a"}) || l.reply("s", reqs[0].ID, modReply{Text: "b"}) {
				t.Fatal("not exactly the first reply was taken")
			}
			if a := <-got; a.err != nil || a.reply.Text != "a" {
				t.Fatalf("ask = %+v", a)
			}
			noneLeft(t, &l)
		})
	})
	t.Run("nobody takes it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var l modLinks
			started := time.Now()
			if a := <-ask(t.Context(), &l); !errors.Is(a.err, errModUnavailable) || time.Since(started) != modPickup {
				t.Fatalf("ask = %v after %v", a.err, time.Since(started))
			}
			noneLeft(t, &l)
		})
	})
	t.Run("the mod goes away with it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var l modLinks
			gone := 0
			end := l.poll("s", func() { gone++ })
			got := ask(t.Context(), &l)
			l.take("s", 0)
			end()
			// Its next poll, in time, keeps it there.
			time.Sleep(modLinkGrace - time.Millisecond)
			end = l.poll("s", func() { gone++ })
			time.Sleep(time.Minute)
			if len(got) != 0 || gone != 0 {
				t.Fatalf("given up on with the mod there: %d answers, gone %d times", len(got), gone)
			}
			end()
			if a := <-got; !errors.Is(a.err, errModGone) {
				t.Fatalf("ask = %v, want errModGone", a.err)
			}
			synctest.Wait()
			if gone != 1 || l.connected("s") {
				t.Fatalf("gone told %d times, connected %v", gone, l.connected("s"))
			}
			noneLeft(t, &l)
		})
	})
	t.Run("given up on", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var l modLinks
			ctx, cancel := context.WithCancel(t.Context())
			got := ask(ctx, &l)
			cancel()
			if a := <-got; !errors.Is(a.err, context.Canceled) {
				t.Fatalf("ask = %v", a.err)
			}
			noneLeft(t, &l)
		})
	})
}

// Whatever order asks, polls, replies, cancellations and reloads come in,
// a load of the mod is handed each request once, in order and only its own
// session's, and each asker hears its own reply.
func FuzzModLink(f *testing.F) {
	f.Add([]byte{0, 1, 2})
	f.Add([]byte{0, 0, 1, 3, 1, 2, 2})
	f.Add([]byte{0, 4, 1, 0, 1, 2, 5, 0, 1, 3, 2})
	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 200 {
			return
		}
		synctest.Test(t, func(t *testing.T) {
			var l modLinks
			sessions := []string{"a", "b"}
			for _, s := range sessions {
				defer l.poll(s, func() {})()
			}
			type asked struct {
				cancel context.CancelFunc
				got    chan string
			}
			open := map[string]*asked{} // by prompt
			cursor := map[string]uint64{}
			taken := map[string][]modRequest{}
			n := 0
			for _, op := range ops {
				s := sessions[int(op>>4)%2]
				switch op % 6 {
				case 0: // ask
					n++
					prompt := s + strings.Repeat("x", n)
					ctx, cancel := context.WithCancel(t.Context())
					a := &asked{cancel, make(chan string, 1)}
					open[prompt] = a
					go func() {
						reply, err := l.ask(ctx, s, modRequest{Kind: modFork, Prompt: prompt})
						if err != nil {
							reply.Text = "error"
						}
						a.got <- reply.Text
					}()
				case 1: // poll
					reqs, _ := l.take(s, cursor[s])
					for _, r := range reqs {
						if r.ID <= cursor[s] || !strings.HasPrefix(r.Prompt, s) || open[r.Prompt] == nil {
							t.Fatalf("session %s after %d was handed %+v", s, cursor[s], r)
						}
						cursor[s] = r.ID
					}
					taken[s] = append(taken[s], reqs...)
				case 2: // reply, perhaps twice
					if len(taken[s]) == 0 {
						continue
					}
					r := taken[s][0]
					taken[s] = taken[s][1:]
					want := open[r.Prompt] != nil
					if l.reply(s, r.ID, modReply{Text: r.Prompt}) != want {
						t.Fatalf("reply to %q taken: %v, want %v", r.Prompt, !want, want)
					}
					if want {
						if got := <-open[r.Prompt].got; got != r.Prompt {
							t.Fatalf("%q was answered %q", r.Prompt, got)
						}
						open[r.Prompt].cancel()
						delete(open, r.Prompt)
					}
				case 3: // the mod loads again: anew from no cursor
					cursor[s], taken[s] = 0, nil
				case 4: // give up
					for prompt, a := range open {
						a.cancel()
						<-a.got
						delete(open, prompt)
						break
					}
				case 5: // forged: the other session replies
					if len(taken[s]) > 0 && l.reply(sessions[1-int(op>>4)%2], taken[s][0].ID, modReply{}) {
						t.Fatal("another session's reply was taken")
					}
				}
				synctest.Wait()
			}
			for _, a := range open {
				a.cancel()
				<-a.got
			}
			for _, s := range sessions {
				if rest, _ := l.take(s, 0); len(rest) != 0 {
					t.Fatalf("left behind: %+v", rest)
				}
			}
		})
	})
}

func TestLiveModProvesItsSession(t *testing.T) {
	d, _ := startTestDaemonForGoal(t)
	mine := startSideForkSession(t, d, "claude-mine")
	other := startSideForkSession(t, d, "claude-other")
	ctx := t.Context()
	status := mine.Info().GetStatus()

	forged := liveAuth{mine.ID(), d.liveToken(other.ID())}
	aborted := modState{Mode: "plan", ModeAt: time.Now().UnixMicro(), Turn: turnAborted, TurnAt: time.Now().Add(time.Second).UnixMicro()}
	for what, w := range map[string]int{
		"poll":  livePostJSON(ctx, d.serveLivePoll, livePollReq{liveAuth: forged, modState: aborted, WaitSeconds: -1}).Code,
		"state": livePostJSON(ctx, d.serveLiveState, liveStateReq{liveAuth: forged, modState: aborted}).Code,
		"reply": livePostJSON(ctx, d.serveLiveReply, liveReplyReq{liveAuth: forged, ID: 1}).Code,
	} {
		if w != http.StatusForbidden {
			t.Errorf("%s with another session's token = %d, want 403", what, w)
		}
	}
	if d.mods.connected(mine.ID()) || mine.Info().GetStatus() != status || mine.Reported().GetPermissionMode() == "plan" {
		t.Fatal("a forged post was taken")
	}

	// A request goes to its own session's mod alone, and only it can reply.
	auth := func(s *session.Session) liveAuth { return liveAuth{s.ID(), d.liveToken(s.ID())} }
	poll := func(s *session.Session) livePollResp {
		t.Helper()
		w := livePostJSON(ctx, d.serveLivePoll, livePollReq{liveAuth: auth(s), WaitSeconds: -1})
		var resp livePollResp
		if err := json.Unmarshal(w.Body.Bytes(), &resp); w.Code != http.StatusOK || err != nil {
			t.Fatalf("poll = %d %v", w.Code, err)
		}
		return resp
	}
	poll(mine)
	got := make(chan modReply, 1)
	go func() {
		reply, _ := d.mods.ask(ctx, mine.ID(), modRequest{Kind: modSet, Setting: session.SettingModel, Value: "opus"})
		got <- reply
	}()
	var resp livePollResp
	waitFor(t, "the request never came", func() bool { resp = poll(mine); return len(resp.Requests) == 1 })
	if r := poll(other).Requests; len(r) != 0 {
		t.Fatalf("another session was handed %+v", r)
	}
	id := resp.Requests[0].ID
	if w := livePostJSON(ctx, d.serveLiveReply, liveReplyReq{liveAuth: auth(other), ID: id}); w.Code != http.StatusGone {
		t.Fatalf("another session's reply = %d, want 410", w.Code)
	}
	if w := livePostJSON(ctx, d.serveLiveReply, liveReplyReq{liveAuth: auth(mine), modReply: modReply{Text: "m"}, ID: id}); w.Code != http.StatusNoContent {
		t.Fatalf("its own reply = %d, want 204", w.Code)
	}
	if r := <-got; r.Text != "m" {
		t.Fatalf("the asker heard %+v", r)
	}
}

// How a turn ends that the Stop hook tells nothing of.
func TestTurnsCutShortSettleAtOnce(t *testing.T) {
	type step struct {
		at   int // ms
		hook string
		mod  modTurn
		want protocol.AgentStatus
	}
	const prompt, interrupt = `{"hook_event_name":"UserPromptSubmit","prompt":"hi"}`, `{"hook_event_name":"Interrupt","reason":"stop"}`
	for name, steps := range map[string][]step{
		"by the hook alone": {
			{at: 10, hook: prompt, want: protocol.AgentWorking},
			{at: 5000, hook: interrupt, want: protocol.AgentIdle},
			{at: 5010, hook: `{"hook_event_name":"PostToolUse","tool_name":"Bash"}`, want: protocol.AgentIdle},
		},
		"by the mod alone": {
			{at: 10, hook: prompt, want: protocol.AgentWorking},
			{at: 12, mod: turnRunning, want: protocol.AgentWorking},
			{at: 5000, mod: turnAborted, want: protocol.AgentIdle},
		},
		"a prompt that waited takes over": {
			{at: 10, hook: prompt, want: protocol.AgentWorking},
			{at: 12, mod: turnRunning, want: protocol.AgentWorking},
			{at: 3000, hook: prompt, want: protocol.AgentWorking},
			{at: 5000, mod: turnAborted, want: protocol.AgentIdle},
			{at: 5001, mod: turnRunning, want: protocol.AgentWorking},
			{at: 5025, hook: interrupt, want: protocol.AgentWorking},
			{at: 9000, mod: turnAborted, want: protocol.AgentIdle},
			{at: 9025, hook: interrupt, want: protocol.AgentIdle},
		},
		"the next prompt interrupted soon, the mod's word late": {
			{at: 10, hook: prompt, want: protocol.AgentWorking},
			{at: 12, mod: turnRunning, want: protocol.AgentWorking},
			{at: 5000, mod: turnAborted, want: protocol.AgentIdle},
			{at: 5600, hook: prompt, want: protocol.AgentWorking},
			{at: 5602, mod: turnRunning, want: protocol.AgentWorking},
			{at: 6500, hook: interrupt, want: protocol.AgentIdle},
			{at: 6475, mod: turnAborted, want: protocol.AgentIdle},
		},
		"at a permission dialog, which the mod calls an answer": {
			{at: 10, hook: prompt, want: protocol.AgentWorking},
			{at: 12, mod: turnRunning, want: protocol.AgentWorking},
			{at: 4000, hook: `{"hook_event_name":"Notification","notification_type":"permission_prompt"}`, want: protocol.AgentWaiting},
			{at: 5000, mod: turnEnded, want: protocol.AgentWaiting},
			{at: 5025, hook: interrupt, want: protocol.AgentIdle},
		},
		"compacted within the turn": {
			{at: 10, hook: prompt, want: protocol.AgentWorking},
			{at: 1000, hook: `{"hook_event_name":"PreCompact","trigger":"auto"}`, want: protocol.AgentCompacting},
			{at: 2000, hook: `{"hook_event_name":"SessionStart","source":"compact"}`, want: protocol.AgentCompacting},
			{at: 2010, hook: `{"hook_event_name":"PostCompact","trigger":"auto"}`, want: protocol.AgentWorking},
			{at: 3000, hook: `{"hook_event_name":"PostToolUseFailure","tool_name":"Bash"}`, want: protocol.AgentWorking},
			{at: 4000, hook: `{"hook_event_name":"Stop"}`, want: protocol.AgentDone},
		},
		"compacted by the user": {
			{at: 1000, hook: `{"hook_event_name":"PreCompact","trigger":"manual"}`, want: protocol.AgentCompacting},
			{at: 2000, hook: `{"hook_event_name":"SessionStart","source":"compact"}`, want: protocol.AgentCompacting},
			{at: 2010, hook: `{"hook_event_name":"PostCompact","trigger":"manual"}`, want: protocol.AgentIdle},
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, s, socket := hookedDaemon(t)
			// The mod is there throughout.
			defer d.mods.poll(s.ID(), func() {})()
			base := time.Now()
			for i, st := range steps {
				at := base.Add(time.Duration(st.at) * time.Millisecond)
				if st.mod != "" {
					d.noteModState(s, modState{Turn: st.mod, TurnAt: at.UnixMicro()})
				} else {
					conn, err := sendHook(socket, hookMessage{Session: s.ID(), Token: d.hookToken(s.ID()), Seq: at.UnixNano(), Input: json.RawMessage(st.hook)})
					if err != nil {
						t.Fatal(err)
					}
					_, _ = io.Copy(io.Discard, conn)
					conn.Close()
				}
				if got := s.Info().GetStatus(); got != st.want {
					t.Fatalf("step %d (%s%s): %s, want %s", i, st.hook, st.mod, got, st.want)
				}
			}
		})
	}
}

func TestModSetterLeavesToTypingOnlyWhatWasNotDone(t *testing.T) {
	d, _ := startTestDaemonForGoal(t)
	s := startSideForkSession(t, d, "claude-set")
	if d.modSetter(t.Context(), s) != nil {
		t.Fatal("a setter with no mod connected")
	}
	replies := map[string]modReply{
		"opus":   {Text: "claude-opus-5-6\n"},
		"sonnet": {Type: true},
		"haiku":  {Reason: "set by your organization"},
	}
	startMod(t, d, s.ID(), func(r modRequest) modReply { return replies[r.Value] })
	set := d.modSetter(t.Context(), s)
	if now, err := set(session.SettingModel, "opus"); err != nil || now != "claude-opus-5-6" {
		t.Fatalf("set = %q, %v", now, err)
	}
	if _, err := set(session.SettingModel, "sonnet"); !errors.Is(err, session.ErrTypeSetting) {
		t.Fatalf("left alone by the mod: %v, want it typed", err)
	}
	if _, err := set(session.SettingModel, "haiku"); err == nil || errors.Is(err, session.ErrTypeSetting) || !strings.Contains(err.Error(), "set by your organization") {
		t.Fatalf("refused: %v, want the reason and nothing typed", err)
	}
	// Taken and not answered: it may be set yet, so it is not typed too.
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	d2 := startSideForkSession(t, d, "claude-set-silent")
	stuck := make(chan struct{})
	defer close(stuck)
	startMod(t, d, d2.ID(), func(modRequest) modReply {
		select {
		case <-stuck:
		case <-time.After(2 * time.Second):
		}
		return modReply{}
	})
	if _, err := d.modSetter(ctx, d2)(session.SettingEffort, "high"); err == nil || errors.Is(err, session.ErrTypeSetting) {
		t.Fatalf("taken with no answer: %v, want an error and nothing typed", err)
	}
}

func TestLiveCommandsTakeTheModsListWithWhatIsKnown(t *testing.T) {
	d, _ := startTestDaemonForGoal(t)
	s := startSideForkSession(t, d, "claude-commands")
	known := []agent.Command{
		{Name: "model", Description: "old words", Args: "[model]"},
		{Name: "ship", Description: "Ship", Args: "<env>", Source: "project"},
		{Name: "gone", Source: "user"},
	}
	if _, ok := d.liveCommands(t.Context(), s, known); ok {
		t.Fatal("commands with no mod connected")
	}
	startMod(t, d, s.ID(), func(modRequest) modReply {
		return modReply{Commands: []modCommand{
			{Name: "model", Description: "Set the model", Source: "builtin"},
			{Name: "ship", Description: "Ship it", Source: "user"},
			{Name: "ops:deploy", Description: "Deploy", Source: "plugin", Plugin: "ops"},
			{Name: "docs", Source: "mcp"},
			{Name: "__internal", Source: "builtin"},
		}}
	})
	got, ok := d.liveCommands(t.Context(), s, known)
	want := []agent.Command{
		{Name: "model", Description: "Set the model", Args: "[model]"},
		{Name: "ship", Description: "Ship it", Args: "<env>", Source: "project"},
		{Name: "ops:deploy", Description: "Deploy", Source: "ops"},
		{Name: "docs", Source: "mcp"},
	}
	if !ok || len(got) != len(want) {
		t.Fatalf("commands = %+v, %v", got, ok)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("command %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

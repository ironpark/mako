package gui

import (
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type recordingHost struct {
	ggui.Host
	notices []ggui.Notification
}

func (h *recordingHost) Notify(n ggui.Notification) error {
	h.notices = append(h.notices, n)
	return nil
}

func TestProgramStatusRoutingToInboxAndDesktopNotifications(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.Prefs.Update(func(p prefs) prefs { p.Notify = true; return p })
	host := &recordingHost{}
	m.host = host

	started := timestamppb.Now()
	base := &protocol.SessionInfo{
		Id:        "shell-1",
		Agent:     "shell",
		Project:   "/work/infra",
		State:     protocol.StateRunning,
		StartedAt: started,
		Status:    protocol.AgentWorking,
		StatusAt:  timestamppb.Now(),
		StateSeq:  1,
		ProgramStatus: &protocol.ProgramStatus{
			State:    "working",
			App:      "terraform",
			Progress: 40,
			Seq:      1,
		},
	}
	m.Sessions.Set([]*protocol.SessionInfo{base})
	if m.dotOf(base) != dotWorking {
		t.Fatalf("dotOf(working) = %v, want dotWorking", m.dotOf(base))
	}

	// 1. Blocked -> unread, dotWaiting, Needs You inboxWaiting, desktop notification with message.
	blocked := proto.CloneOf(base)
	blocked.Status = protocol.AgentWaiting
	blocked.StatusAt = timestamppb.New(time.Now().Add(time.Second))
	blocked.StateSeq, blocked.AttentionSeq = 2, 2
	blocked.ProgramStatus = &protocol.ProgramStatus{
		State:    "blocked",
		Kind:     "permission",
		App:      "terraform",
		Message:  "Apply 3 to add?",
		Progress: -1,
		Seq:      2,
	}
	m.noteStatus([]*protocol.SessionInfo{blocked})
	m.Sessions.Set([]*protocol.SessionInfo{blocked})

	if m.dotOf(blocked) != dotWaiting {
		t.Fatalf("dotOf(blocked) = %v, want dotWaiting", m.dotOf(blocked))
	}
	if !ggui.Peek(m.Unread)["shell-1"] {
		t.Fatal("blocked shell session not marked unread")
	}
	if len(host.notices) != 1 || !strings.Contains(host.notices[0].Body, "terraform: Apply 3 to add?") {
		t.Fatalf("blocked notifications = %+v", host.notices)
	}
	items := collectInboxItems([]*protocol.SessionInfo{blocked}, ggui.Peek(m.Unread))
	if len(items) != 1 || items[0].Kind != inboxWaiting {
		t.Fatalf("blocked inbox items = %+v, want 1 inboxWaiting", items)
	}

	// Repeated identical poll must not emit another desktop notification.
	m.noteStatus([]*protocol.SessionInfo{proto.CloneOf(blocked)})
	if len(host.notices) != 1 {
		t.Fatalf("duplicate poll emitted extra notification: %+v", host.notices)
	}

	// 2. Error -> dotError, Needs You inboxProgramError, desktop notification, filterable under Waiting.
	errored := proto.CloneOf(blocked)
	errored.Status = protocol.AgentError
	errored.StatusAt = timestamppb.New(time.Now().Add(2 * time.Second))
	errored.StateSeq, errored.AttentionSeq = 3, 3
	errored.ProgramStatus = &protocol.ProgramStatus{
		State:    "error",
		App:      "terraform",
		Message:  "State lock failed",
		Progress: -1,
		Seq:      3,
	}
	m.noteStatus([]*protocol.SessionInfo{errored})
	m.Sessions.Set([]*protocol.SessionInfo{errored})

	if m.dotOf(errored) != dotError {
		t.Fatalf("dotOf(error) = %v, want dotError", m.dotOf(errored))
	}
	if len(host.notices) != 2 || !strings.Contains(host.notices[1].Body, "terraform: State lock failed") {
		t.Fatalf("error notifications = %+v", host.notices)
	}
	items = collectInboxItems([]*protocol.SessionInfo{errored}, ggui.Peek(m.Unread))
	if len(items) != 1 || items[0].Kind != inboxProgramError {
		t.Fatalf("error inbox items = %+v, want 1 inboxProgramError", items)
	}
	if len(filterInboxItems(items, inboxFilterWaiting)) != 1 {
		t.Fatal("inboxProgramError missing from inboxFilterWaiting")
	}

	// Seeing/dismissing the error clears it from Needs You inbox.
	seenErr := proto.CloneOf(errored)
	seenErr.SeenSeq = 3
	m.noteStatus([]*protocol.SessionInfo{seenErr})
	m.Sessions.Set([]*protocol.SessionInfo{seenErr})
	if items := collectInboxItems([]*protocol.SessionInfo{seenErr}, ggui.Peek(m.Unread)); len(items) != 0 {
		t.Fatalf("seen error still in inbox: %+v", items)
	}

	// 3. Done -> unread, dotDone, Needs You inboxUnread, desktop notification.
	done := proto.CloneOf(seenErr)
	done.Status = protocol.AgentDone
	done.StatusAt = timestamppb.New(time.Now().Add(3 * time.Second))
	done.StateSeq, done.AttentionSeq = 4, 4
	done.ProgramStatus = &protocol.ProgramStatus{
		State:    "done",
		App:      "cargo",
		Message:  "Build succeeded",
		Progress: -1,
		Seq:      4,
	}
	m.noteStatus([]*protocol.SessionInfo{done})
	m.Sessions.Set([]*protocol.SessionInfo{done})

	if m.dotOf(done) != dotDone {
		t.Fatalf("dotOf(done) = %v, want dotDone", m.dotOf(done))
	}
	if len(host.notices) != 3 || !strings.Contains(host.notices[2].Body, "cargo: Build succeeded") {
		t.Fatalf("done notifications = %+v", host.notices)
	}
	items = collectInboxItems([]*protocol.SessionInfo{done}, ggui.Peek(m.Unread))
	if len(items) != 1 || items[0].Kind != inboxUnread {
		t.Fatalf("done inbox items = %+v, want 1 inboxUnread", items)
	}
}

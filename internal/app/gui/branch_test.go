package gui

import (
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestCanBranchTurnAtRevisionAndCapGating(t *testing.T) {
	conn78 := connState{Self: &protocol.Node{Id: "self", Revision: protocol.RevisionBranchSession}}
	conn77 := connState{Self: &protocol.Node{Id: "self", Revision: protocol.RevisionBranchSession - 1}}
	nodes := []*protocol.Node{
		{Id: "self", Revision: protocol.RevisionBranchSession},
		{Id: "peer-78", Revision: protocol.RevisionBranchSession},
		{Id: "peer-77", Revision: protocol.RevisionBranchSession - 1},
	}
	userMsg := &protocol.ChatMessage{Role: "user", Text: "hello"}
	asstMsg := &protocol.ChatMessage{Role: "assistant", Text: "hi"}

	cases := []struct {
		name  string
		conn  connState
		info  *protocol.SessionInfo
		msg   *protocol.ChatMessage
		index int
		want  bool
	}{
		{
			name:  "local rev 78 with CapChat allowed",
			conn:  conn78,
			info:  &protocol.SessionInfo{NodeId: "self", Agent: "agy", Caps: protocol.CapChat},
			msg:   userMsg,
			index: 0,
			want:  true,
		},
		{
			name:  "remote peer rev 78 with CapChat allowed",
			conn:  conn78,
			info:  &protocol.SessionInfo{NodeId: "peer-78", Agent: "claude", Caps: protocol.CapChat},
			msg:   userMsg,
			index: 2,
			want:  true,
		},
		{
			name:  "remote peer rev 77 rejected even with CapChat",
			conn:  conn78,
			info:  &protocol.SessionInfo{NodeId: "peer-77", Agent: "claude", Caps: protocol.CapChat},
			msg:   userMsg,
			index: 0,
			want:  false,
		},
		{
			name:  "local daemon rev 77 rejected even for rev 78 peer",
			conn:  conn77,
			info:  &protocol.SessionInfo{NodeId: "peer-78", Agent: "claude", Caps: protocol.CapChat},
			msg:   userMsg,
			index: 0,
			want:  false,
		},
		{
			name:  "missing CapChat rejected on rev 78",
			conn:  conn78,
			info:  &protocol.SessionInfo{NodeId: "self", Agent: "claude", Caps: 0},
			msg:   userMsg,
			index: 0,
			want:  false,
		},
		{
			name:  "direct SSH rejected",
			conn:  conn78,
			info:  &protocol.SessionInfo{NodeId: "ssh:host", Agent: "claude", Caps: protocol.CapChat | protocol.CapDirectSSH},
			msg:   userMsg,
			index: 0,
			want:  false,
		},
		{
			name:  "shell session rejected",
			conn:  conn78,
			info:  &protocol.SessionInfo{NodeId: "self", Agent: "shell", Caps: protocol.CapChat},
			msg:   userMsg,
			index: 0,
			want:  false,
		},
		{
			name:  "assistant message rejected",
			conn:  conn78,
			info:  &protocol.SessionInfo{NodeId: "self", Agent: "agy", Caps: protocol.CapChat},
			msg:   asstMsg,
			index: 0,
			want:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := canBranchTurnAt(tc.conn, nodes, tc.info, tc.msg, tc.index); got != tc.want {
				t.Fatalf("canBranchTurnAt() = %v, want %v", got, tc.want)
			}
		})
	}
}

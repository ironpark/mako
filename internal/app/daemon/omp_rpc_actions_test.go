package daemon

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestOMPDesktopActionRejectsNonlocalAccountAndAudio(t *testing.T) {
	for _, tc := range []struct {
		name, command, node, want string
		fromPeer, ahp             bool
	}{
		{name: "mesh microphone", command: "media.live_start", fromPeer: true, want: "session node's Mako window"},
		{name: "mesh callback", command: "models.login_reply", fromPeer: true, want: "session node's Mako window"},
		{name: "local window targeting remote microphone", command: "media.dictation_start", node: "remote", want: "session node's Mako window"},
		{name: "external frontend", command: "models.logout", ahp: true, want: "require Mako"},
		{name: "local app may reach session lookup", command: "media.live_start", want: "unknown session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := New(nil, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if tc.ahp {
				ctx = withExternalFrontEnd(ctx, true)
			}
			front, back := net.Pipe()
			stream := transport.NewStream(front)
			defer stream.Close()
			go func() {
				server := transport.NewStream(back)
				defer server.Close()
				_ = d.serveStream(ctx, server, tc.fromPeer)
			}()
			if err := front.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := transport.Greet(stream, &protocol.Hello{}); err != nil {
				t.Fatal(err)
			}
			_, err := transport.CallContext[*protocol.OMPActionResult](ctx, stream, protocol.TypeOMPAction, &protocol.OMPAction{
				NodeId: tc.node, SessionId: "absent", Command: tc.command,
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v; wanted error containing %q", err, tc.want)
			}
		})
	}
}

//go:build unix

package daemon

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// lockedBuffer is a bytes.Buffer loggers on several goroutines write.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// The daemon logs no AnswerApproval, on its own or in a SessionAction,
// that carries a secret: Go's protobuf prints a field marked debug_redact
// as any other (a request formatted with %v, or prototext, tells the
// sealed secret), so no log may hold a request. Answers that are refused,
// on the way to another node or a session that is not there included,
// and one taken, at the most verbose level, log none of it.
func TestAnswerApprovalSecretNotLogged(t *testing.T) {
	logs := &lockedBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	prev := slog.Default()
	slog.SetDefault(log)
	t.Cleanup(func() { slog.SetDefault(prev) })
	d, s := projectMCPDaemonLog(t, log)
	l := &layoutDaemon{d: d, s: s, cs: projectMCPClient(t, d, s)}
	t.Cleanup(d.approvals.holdSessionSecrets(s.ID(), 0))

	done := l.callLater(t, toolRequestSecret, requestSecretArgs{Name: "token"})
	a := waitSecret(t, l)
	sealed := sealFor(t, l, a, secretValue)

	// A front-end's stream to the daemon, as on its socket.
	front, back := net.Pipe()
	t.Cleanup(func() { front.Close(); back.Close() })
	served := make(chan error, 1)
	go func() { served <- d.serveStream(t.Context(), transport.NewStream(back), false) }()
	stream := transport.NewStream(front)
	_ = front.SetDeadline(time.Now().Add(5 * time.Second))
	if err := stream.Hail(&protocol.Hello{}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Welcomed(); err != nil {
		t.Fatal(err)
	}
	send := func(typ protocol.Type, req proto.Message) *protocol.Envelope {
		t.Helper()
		_ = front.SetDeadline(time.Now().Add(5 * time.Second))
		if err := stream.Send(typ, "", req); err != nil {
			t.Fatal(err)
		}
		env, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	answer := func(node, session, approval string, secret []byte) *protocol.AnswerApproval {
		return &protocol.AnswerApproval{NodeId: node, SessionId: session, ApprovalId: approval, Decision: protocol.DecisionAllow, Secret: secret}
	}
	var seq uint64
	action := func(r *protocol.AnswerApproval) *protocol.SessionAction {
		seq++
		return &protocol.SessionAction{NodeId: r.GetNodeId(), SessionId: r.GetSessionId(), ClientId: "window", ClientSeq: seq, Action: &protocol.SessionAction_AnswerApproval{AnswerApproval: r}}
	}
	self := d.config().NodeID
	for name, r := range map[string]*protocol.AnswerApproval{
		"another approval": answer(self, s.ID(), "nope", sealed),
		"not sealed":       answer(self, s.ID(), a.GetId(), []byte(secretValue)),
		"another node":     answer("elsewhere", s.ID(), a.GetId(), sealed),
		"no session":       answer(self, "nope", a.GetId(), sealed),
	} {
		if env := send(protocol.TypeAnswerApproval, r); env.Type() != protocol.TypeError {
			t.Errorf("%s: answered %s", name, env.Type())
		}
		if env := send(protocol.TypeSessionAction, action(r)); env.Type() != protocol.TypeError {
			t.Errorf("%s, as an action: answered %s", name, env.Type())
		}
	}
	if env := send(protocol.TypeSessionAction, action(answer(self, s.ID(), a.GetId(), sealed))); env.Type() != protocol.TypeSessionActionResult {
		t.Fatalf("the answer: %s", env.Type())
	}
	if _, why := result(t, done); why != "" {
		t.Fatal(why)
	}
	front.Close()
	<-served

	out := logs.String()
	printed := fmt.Sprint(answer("", "", "", sealed))
	printed = printed[strings.Index(printed, `"`):]
	// A value a log quotes, as slog's text handler does, has its quotes
	// and backslashes escaped.
	quoted := func(s string) string { q := strconv.Quote(s); return q[1 : len(q)-1] }
	for what, form := range map[string]string{
		"the secret":                        secretValue,
		"the secret in base64":              base64.StdEncoding.EncodeToString([]byte(secretValue)),
		"the sealed secret":                 string(sealed),
		"the sealed secret in base64":       base64.StdEncoding.EncodeToString(sealed),
		"the sealed secret in hex":          hex.EncodeToString(sealed),
		"the sealed secret printed":         printed,
		"the sealed secret printed, quoted": quoted(printed),
		"a request's secret field":          `secret:"`,
		"a request's secret field, quoted":  quoted(`secret:"`),
	} {
		if strings.Contains(out, form) {
			t.Errorf("the log tells %s:\n%s", what, out)
		}
	}
}

package meshstate

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func decode(t *testing.T, data []byte) *protocol.NodeState {
	t.Helper()
	b, err := protocol.Decompress(data)
	if err != nil {
		t.Fatal(err)
	}
	st := &protocol.NodeState{}
	if err := proto.Unmarshal(b, st); err != nil {
		t.Fatal(err)
	}
	return st
}

// A session with text that is not UTF-8 is sent with that replaced, and the
// rest of the state as it is. It is logged once, by its ID, and again only
// if it comes back.
func TestTextThatIsNotUTF8IsReplacedWhereItIs(t *testing.T) {
	var logged bytes.Buffer
	e := NewEncoder(slog.New(slog.NewTextHandler(&logged, nil)))
	good := &protocol.SessionInfo{Id: "good", NodeId: "n", Title: "제목"}
	bad := &protocol.SessionInfo{Id: "bad", NodeId: "n", Title: "a\xffb"}
	st := &protocol.NodeState{
		Node:     &protocol.Node{Id: "n", Name: "n"},
		Sessions: []*protocol.SessionInfo{good, bad},
		Peers:    []*protocol.Node{{Id: "p", Name: "p", Features: []string{"x", "\xc3"}}},
	}
	for range 3 {
		got := decode(t, e.Encode(Full, st))
		if len(got.GetSessions()) != 2 || !proto.Equal(got.GetSessions()[0], good) {
			t.Fatalf("sessions sent: %v", got.GetSessions())
		}
		if s := got.GetSessions()[1]; s.GetId() != "bad" || s.GetTitle() != "a\uFFFDb" {
			t.Fatalf("the session mended: %v", s)
		}
		if f := got.GetPeers()[0].GetFeatures(); len(f) != 2 || f[1] != "\uFFFD" {
			t.Fatalf("the node mended: %q", f)
		}
	}
	if bad.GetTitle() != "a\xffb" {
		t.Fatal("the daemon's own session was changed")
	}
	if n := strings.Count(logged.String(), "session=bad"); n != 1 {
		t.Fatalf("logged %d times:\n%s", n, logged.String())
	}
}

// A state that cannot be encoded is not sent as an empty one: its peers get
// the last of its kind that could be.
func TestTheLastGoodStateIsKept(t *testing.T) {
	var logged bytes.Buffer
	e := NewEncoder(slog.New(slog.NewTextHandler(&logged, nil)))
	st := &protocol.NodeState{Node: &protocol.Node{Id: "n", Name: "before"}}
	good := e.Encode(Shared, st)
	e.marshal = func(proto.Message) ([]byte, error) { return nil, errors.New("no") }
	if got := e.Encode(Shared, st); !bytes.Equal(got, good) {
		t.Fatalf("sent %d bytes, want the last good state", len(got))
	}
	if got := e.Encode(Public, st); got != nil {
		t.Fatalf("sent %q as a kind never encoded", got)
	}
	if !strings.Contains(logged.String(), "level=ERROR") {
		t.Fatal("the failure was not logged")
	}
}

// Whatever bytes a session's text holds, the state encodes with them mended
// and every other session as it was.
func FuzzEncode(f *testing.F) {
	f.Add("title", "project")
	f.Add("\xff", "/a/\xed\xa0\x80")
	f.Add("\xf0\x9f\x98", "")
	f.Fuzz(func(t *testing.T, title, project string) {
		other := &protocol.SessionInfo{Id: "other", Title: "other"}
		st := &protocol.NodeState{Sessions: []*protocol.SessionInfo{{Id: "s", Title: title, Project: project}, other}}
		got := decode(t, NewEncoder(slog.New(slog.DiscardHandler)).Encode(Full, st)).GetSessions()
		if len(got) != 2 || !proto.Equal(got[1], other) {
			t.Fatalf("sessions sent: %v", got)
		}
		if utf8.ValidString(title) && got[0].GetTitle() != title {
			t.Fatalf("title %q sent as %q", title, got[0].GetTitle())
		}
	})
}

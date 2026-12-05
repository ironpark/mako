package daemon

import (
	"testing"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/wire/ompview"
)

func TestOMPLoginBrowserURL(t *testing.T) {
	for _, tt := range []struct {
		url string
		ok  bool
	}{
		{"https://accounts.example.test/authorize?state=opaque", true},
		{"http://127.0.0.1:49152/login", true},
		{"http://[::1]:49152/login", true},
		{"http://localhost.example.test/login", false},
		{"https://user:password@accounts.example.test/authorize", false},
		{"https:accounts.example.test", false},
		{"https://accounts.example.test\\@not-the-provider.test", false},
		{"https://accounts.example.test/authorize\n", false},
		{"//accounts.example.test/authorize", false},
		{"javascript:alert(1)", false},
		{"file:///tmp/authorize", false},
	} {
		if got := ompLoginBrowserURL(tt.url); (got == tt.url) != tt.ok {
			t.Errorf("browser URL allowed = %t for %q, want %t", got != "", tt.url, tt.ok)
		}
	}
}

func TestOMPLoginReplyCannotCrossFlowsOrChallenges(t *testing.T) {
	s := ompRPCModelsState{login: ompview.LoginStatus{
		FlowID: "current", Phase: ompview.LoginWaiting,
		Challenge: &ompview.LoginPrompt{ID: "callback", Kind: ompview.LoginCallback},
	}}
	reply := ompview.LoginReply{LoginFlow: ompview.LoginFlow{FlowID: "earlier"}, ChallengeID: "callback", Callback: "oauth-code"}
	if _, err := s.takeLoginReply(reply); err == nil {
		t.Fatal("accepted the previous flow's reply")
	}
	reply.FlowID, reply.ChallengeID = "current", "earlier"
	if _, err := s.takeLoginReply(reply); err == nil {
		t.Fatal("accepted the previous challenge's reply")
	}
	reply.ChallengeID = "callback"
	frame, err := s.takeLoginReply(reply)
	if err != nil {
		t.Fatal(err)
	}
	if want := (omprpc.ValueUiResponse{ID: "callback", Value: "oauth-code"}); frame != want {
		t.Fatalf("native reply = %#v, want %#v", frame, want)
	}
	if _, err := s.takeLoginReply(reply); err == nil {
		t.Fatal("accepted a replay of the completed challenge")
	}
}

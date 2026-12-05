package daemon

import (
	"testing"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"
)

func TestOMPMediaDictationKeepsFinalTextWithItsCapture(t *testing.T) {
	var b ompRPCBridge
	if _, err := b.media.begin("first", "dictation"); err != nil {
		t.Fatal(err)
	}
	b.ompMediaEvent(omprpc.RpcServerFrame{Value: omprpc.DictationEndEvent{CaptureID: "first", Text: "final draft"}})
	if _, err := b.media.begin("next", "dictation"); err != nil {
		t.Fatal(err)
	}
	b.ompMediaEvent(omprpc.RpcServerFrame{Value: omprpc.DictationTranscriptEvent{CaptureID: "first", Text: "stale preview"}})
	if next := b.media.status("next", "dictation", false); next.Phase != "starting" || next.Text != "" {
		t.Errorf("old capture changed the active one: %+v", next)
	}
	if first := b.media.status("first", "dictation", false); first.Phase != "ended" || first.Text != "final draft" {
		t.Errorf("terminal dictation result lost when the next capture began: %+v", first)
	}
}

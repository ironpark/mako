package claude

import (
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// Claude writes half of a surrogate pair when it cuts text in the middle of
// an emoji. The record reads all the same.
func TestRecordsWithACutEmojiAreRead(t *testing.T) {
	for _, tc := range []struct{ line, want string }{
		{`{"type":"assistant","uuid":"u1","message":{"role":"assistant","content":[{"type":"text","text":"cut \ud83d here"}]}}`, "cut \ufffd here"},
		{`{"type":"user","uuid":"u2","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"cut \ud83d"}]},"toolUseResult":{"stdout":"cut \ud83d"}}`, "cut \ufffd"},
		{`{"type":"user","uuid":"u3","message":{"role":"user","content":"whole \ud83d\ude00"}}`, "whole 😀"},
	} {
		msgs := New().NewDecoder().Line([]byte(tc.line))
		if len(msgs) != 1 || msgs[0].GetText() != tc.want {
			t.Errorf("%s: %v, want %q", tc.line, msgs, tc.want)
		}
	}
	ev := New().AuthErrorEvent([]byte(`{"type":"assistant","error":"authentication_failed","isApiErrorMessage":true,"message":{"model":"<synthetic>","content":[{"type":"text","text":"cut \ud83d"}]}}`))
	if ev.AuthError.GetKind() != protocol.AuthErrorProviderAuth {
		t.Errorf("auth error = %+v", ev)
	}
}

package agy

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func assertValidDenyJSON(t testing.TB, label string, raw []byte, requireReason bool) {
	t.Helper()
	if len(raw) == 0 {
		t.Fatalf("%s returned empty bytes", label)
	}
	var doc struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s returned invalid JSON %q: %v", label, raw, err)
	}
	if doc.Decision != protocol.DecisionDeny {
		t.Fatalf("%s decision = %q, want %q (raw=%q)", label, doc.Decision, protocol.DecisionDeny, raw)
	}
	if requireReason && strings.TrimSpace(doc.Reason) == "" {
		t.Fatalf("%s returned empty reason (raw=%q)", label, raw)
	}
}

func FuzzAgyHooksAndBoundedReader(f *testing.F) {
	f.Add(
		[]byte(`{"hook_event_name":"PreToolUse","conversationId":"11111111-1111-1111-1111-111111111111","cwd":"/repo","toolCall":{"name":"run_command","args":{"CommandLine":"rm -rf /"}}}`),
		"Blocked by Mako policy \"deny-rm\"",
		[]byte(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"hi"}`+"\n"),
		false,
	)
	f.Add(
		[]byte(`{"hookEventName":"Stop","terminationReason":"ERROR","error":"authentication expired; please sign in again"}`),
		"line1\nline2\t\"quoted\"\\\x00\xff",
		[]byte(`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"subagent"}`),
		true,
	)
	f.Add(
		[]byte(`{"hook_event_name":"PreToolUse","isSubagent":true,"agentId":"sub-1","toolCall":{"name":"edit_file","args":{"Path":".env"}}}`),
		"",
		[]byte(`{"source":{"type":"SYSTEM_MESSAGE"},"padding":"`),
		true,
	)
	f.Add(
		[]byte(`{"hook_event_name":"SubagentStart","parentConversationId":"p1","subagentId":"s1"}`),
		"   \t\n  ",
		[]byte(`{"meta":{"nested":[1,2,{"a":"b"}]},"type":"USER_INPUT","blob":"`),
		true,
	)
	f.Add(
		[]byte(`not json at all`),
		strings.Repeat("deny-reason-", 64),
		[]byte(`not json`),
		false,
	)
	f.Add(
		[]byte(`{"hook_event_name":"SessionStart","conversation_id":"c1","transcript_path":"/home/u/.gemini/antigravity-cli/brain/c1/.system_generated/logs/transcript.jsonl"}`),
		"unicode: 한국어 🚀 </script>",
		[]byte{},
		false,
	)

	drv := New()
	workDir := f.TempDir()
	recordPath := filepath.Join(workDir, "transcript_full.jsonl")
	// Reusable non-newline padding chunk so huge-file iterations (> maxClassifyRead)
	// stay fast with zero tempdir churn.
	bigPad := bytes.Repeat([]byte("a"), maxClassifyRead+4096)

	f.Fuzz(func(t *testing.T, hookPayload []byte, denyMsg string, recordBytes []byte, inflateHuge bool) {
		// 1. Agent.Event must never panic and any emitted AuthError must be well-formed.
		if ev, ok := drv.Event(hookPayload); ok {
			if ev.AuthError != nil {
				if ev.AuthError.GetProvider() != "agy" {
					t.Fatalf("Event AuthError.Provider = %q, want agy", ev.AuthError.GetProvider())
				}
				if ev.AuthError.GetKind() != protocol.AuthErrorOAuthExpired && ev.AuthError.GetKind() != protocol.AuthErrorProviderAuth {
					t.Fatalf("Event AuthError.Kind = %q, unexpected", ev.AuthError.GetKind())
				}
			}
		}

		// 2. Reply("deny", ...), PreToolReply("deny", ...), and PreToolFallbackReply(...)
		// MUST ALWAYS unmarshal as valid JSON with decision == "deny".
		assertValidDenyJSON(t, "Reply(deny)", drv.Reply(protocol.DecisionDeny, denyMsg), false)
		assertValidDenyJSON(t, "PreToolReply(deny)", drv.PreToolReply(protocol.DecisionDeny, denyMsg), false)
		assertValidDenyJSON(t, "PreToolFallbackReply", drv.PreToolFallbackReply(denyMsg), true)

		// PreToolReply("allow", ...) must always unmarshal as valid JSON with decision == "allow".
		allowRaw := drv.PreToolReply(protocol.DecisionAllow, denyMsg)
		var allowDoc struct {
			Decision string `json:"decision"`
		}
		if err := json.Unmarshal(allowRaw, &allowDoc); err != nil || allowDoc.Decision != protocol.DecisionAllow {
			t.Fatalf("PreToolReply(allow) = %q (err=%v), want valid allow JSON", allowRaw, err)
		}
		if pass := drv.PreToolPassReply(); pass != nil {
			t.Fatalf("PreToolPassReply() = %q, want nil", pass)
		}

		// 3. classifyFirstRecord & readBoundedRegularFile must strictly bound bytes read
		// (<= maxClassifyRead) and never panic, including on huge newline-free files.
		data := recordBytes
		if inflateHuge {
			// Strip newlines from prefix so the single first line exceeds maxClassifyRead.
			prefix := bytes.ReplaceAll(recordBytes, []byte{'\n'}, []byte{' '})
			if len(prefix) > 4096 {
				prefix = prefix[:4096]
			}
			buf := make([]byte, 0, len(prefix)+len(bigPad))
			buf = append(buf, prefix...)
			buf = append(buf, bigPad...)
			data = buf
		}
		if err := os.WriteFile(recordPath, data, 0o600); err != nil {
			t.Fatalf("write fuzz record: %v", err)
		}

		bounded, ok := readBoundedRegularFile(recordPath, maxClassifyRead)
		if !ok {
			t.Fatalf("readBoundedRegularFile(%q) returned ok=false for regular file", recordPath)
		}
		if len(bounded) > maxClassifyRead {
			t.Fatalf("readBoundedRegularFile read %d bytes, exceeds maxClassifyRead (%d)", len(bounded), maxClassifyRead)
		}
		wantLen := min(len(data), maxClassifyRead)
		if len(bounded) != wantLen {
			t.Fatalf("readBoundedRegularFile len = %d, want %d", len(bounded), wantLen)
		}

		role := classifyFirstRecord(recordPath)
		switch role {
		case agent.ConversationUnknown, agent.ConversationForeground, agent.ConversationSubAgent:
		default:
			t.Fatalf("classifyFirstRecord returned invalid ConversationRole %v", role)
		}
	})
}

func TestClassifyLongRecordPrefixDoesNotLeakNestedFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript_full.jsonl")

	// Huge single-line JSON (> maxClassifyRead) where "source" is a nested object
	// containing "type": "SYSTEM_MESSAGE" — must NOT be mistaken for a top-level
	// SYSTEM_MESSAGE record.
	huge := `{"source":{"type":"SYSTEM_MESSAGE"},"padding":"` + strings.Repeat("x", maxClassifyRead+1024) + `"}`
	if err := os.WriteFile(path, []byte(huge), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := classifyFirstRecord(path); got != agent.ConversationUnknown {
		t.Fatalf("nested source object classified as %v, want ConversationUnknown", got)
	}

	// Huge single-line JSON where a real top-level "type":"USER_INPUT" follows a nested object.
	hugeUser := `{"source":{"nested":1},"type":"USER_INPUT","padding":"` + strings.Repeat("x", maxClassifyRead+1024) + `"}`
	if err := os.WriteFile(path, []byte(hugeUser), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := classifyFirstRecord(path); got != agent.ConversationForeground {
		t.Fatalf("top-level USER_INPUT after nested source classified as %v, want ConversationForeground", got)
	}
}

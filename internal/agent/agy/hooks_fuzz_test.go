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

type roleCase struct {
	source string
	typ    string
	want   agent.ConversationRole
}

var differentialRoleCases = []roleCase{
	{"USER_EXPLICIT", "USER_INPUT", agent.ConversationForeground},
	{"", "USER_INPUT", agent.ConversationForeground},
	{"USER_EXPLICIT", "", agent.ConversationForeground},
	{"SYSTEM", "SYSTEM_MESSAGE", agent.ConversationSubAgent},
	{"SYSTEM", "", agent.ConversationSubAgent},
	{"", "SYSTEM_MESSAGE", agent.ConversationSubAgent},
	{"USER_EXPLICIT", "SYSTEM_MESSAGE", agent.ConversationSubAgent},
	{"SYSTEM", "USER_INPUT", agent.ConversationSubAgent},
	{"OTHER", "PLANNER_RESPONSE", agent.ConversationUnknown},
	{"", "", agent.ConversationUnknown},
}

// buildDifferentialRoleRecords constructs a pair of single-line JSON records
// with identical top-level role fields, nested decoy objects/arrays, and
// trailing decoys: uninflated fits in a few hundred bytes, while inflated
// exceeds maxClassifyRead via a huge non-newline padding string.
func buildDifferentialRoleRecords(rc roleCase, variant byte, fuzzStr string, bigPad []byte) (uninflated, inflated []byte) {
	if len(fuzzStr) > 96 {
		fuzzStr = fuzzStr[:96]
	}
	fuzzStr = strings.ToValidUTF8(fuzzStr, "?")
	fuzzStr = strings.ReplaceAll(fuzzStr, "\n", " ")
	fuzzStr = strings.ReplaceAll(fuzzStr, "\r", " ")
	encodedFuzz, _ := json.Marshal(fuzzStr)

	var prefix bytes.Buffer
	prefix.WriteByte('{')

	// Leading nested object/array decoys that must never leak as top-level fields.
	if variant&1 == 0 {
		prefix.WriteString(`"lead_obj":{"source":"SYSTEM","type":"SYSTEM_MESSAGE","nested":{"type":"USER_INPUT","note":`)
		prefix.Write(encodedFuzz)
		prefix.WriteString(`}},`)
	}
	if variant&2 == 0 {
		prefix.WriteString(`"lead_arr":[1,true,null,{"source":"USER_EXPLICIT","type":"USER_INPUT"},[`)
		prefix.Write(encodedFuzz)
		prefix.WriteString(`]],`)
	}

	// Emit top-level source/type in either order, optionally separated by nested decoys.
	emitSource := func() {
		if rc.source != "" {
			prefix.WriteString(`"source":`)
			b, _ := json.Marshal(rc.source)
			prefix.Write(b)
			prefix.WriteByte(',')
		}
	}
	emitType := func() {
		if rc.typ != "" {
			prefix.WriteString(`"type":`)
			b, _ := json.Marshal(rc.typ)
			prefix.Write(b)
			prefix.WriteByte(',')
		}
	}
	emitMidDecoy := func() {
		if variant&4 != 0 {
			prefix.WriteString(`"mid_decoy":[{"source":"SYSTEM"},{"type":"USER_INPUT"},`)
			prefix.Write(encodedFuzz)
			prefix.WriteString(`],`)
		}
	}

	if variant&8 == 0 {
		emitSource()
		emitMidDecoy()
		emitType()
	} else {
		emitType()
		emitMidDecoy()
		emitSource()
	}

	// Trailing nested decoys before the huge padding field.
	prefix.WriteString(`"meta":{"inner":{"source":"SYSTEM","type":"SYSTEM_MESSAGE"},"tags":[`)
	prefix.Write(encodedFuzz)
	prefix.WriteString(`]},"padding":"`)

	// Trailing nested decoy after the padding field so both complete and
	// inflated documents remain valid single-line JSON with identical semantics.
	const suffix = `","trailing_decoy":{"source":"SYSTEM","type":"SYSTEM_MESSAGE","arr":[{"type":"USER_INPUT"}]}}`

	prefixBytes := prefix.Bytes()
	uninflated = make([]byte, 0, len(prefixBytes)+1+len(suffix))
	uninflated = append(uninflated, prefixBytes...)
	uninflated = append(uninflated, 'x')
	uninflated = append(uninflated, suffix...)

	inflated = make([]byte, 0, len(prefixBytes)+len(bigPad)+len(suffix))
	inflated = append(inflated, prefixBytes...)
	inflated = append(inflated, bigPad...)
	inflated = append(inflated, suffix...)
	return uninflated, inflated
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

		// PreToolReply("allow", ...) must always unmarshal as valid JSON with decision == "auto_approve":
		// "allow" leaves agy to ask all the same.
		allowRaw := drv.PreToolReply(protocol.DecisionAllow, denyMsg)
		var allowDoc struct {
			Decision string `json:"decision"`
		}
		if err := json.Unmarshal(allowRaw, &allowDoc); err != nil || allowDoc.Decision != "auto_approve" {
			t.Fatalf("PreToolReply(allow) = %q (err=%v), want valid allow JSON", allowRaw, err)
		}
		if pass := drv.PreToolPassReply(); pass != nil {
			t.Fatalf("PreToolPassReply() = %q, want nil", pass)
		}

		// 3. classifyFirstRecord & readBoundedRegularFile must strictly bound bytes read
		// (exact byte-count <= maxClassifyRead and byte-for-byte prefix fidelity)
		// and never panic, including on huge newline-free files.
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
		if !bytes.Equal(bounded, data[:wantLen]) {
			t.Fatalf("readBoundedRegularFile prefix content mismatch (len=%d)", wantLen)
		}
		if len(data) > 64 {
			small, ok := readBoundedRegularFile(recordPath, 64)
			if !ok || len(small) != 64 || !bytes.Equal(small, data[:64]) {
				t.Fatalf("readBoundedRegularFile(limit=64) = (ok=%v len=%d), want exact 64-byte prefix", ok, len(small))
			}
		}

		role := classifyFirstRecord(recordPath)
		switch role {
		case agent.ConversationUnknown, agent.ConversationForeground, agent.ConversationSubAgent:
		default:
			t.Fatalf("classifyFirstRecord returned invalid ConversationRole %v", role)
		}
		// Verify classifyFirstRecord matches the exact bounded dispatch branch.
		var wantRole agent.ConversationRole
		switch {
		case len(bounded) == 0:
			wantRole = agent.ConversationUnknown
		case bytes.IndexByte(bounded, '\n') >= 0:
			wantRole = classifyCompleteRecord(bounded[:bytes.IndexByte(bounded, '\n')])
		case len(bounded) < maxClassifyRead:
			wantRole = classifyCompleteRecord(bounded)
		default:
			wantRole = classifyLongRecordPrefix(bounded)
		}
		if role != wantRole {
			t.Fatalf("classifyFirstRecord = %v, want %v (len=%d)", role, wantRole, len(bounded))
		}

		// 4. Differential test: compare classifyLongRecordPrefix on a role-labeled
		// JSON record inflated > maxClassifyRead (with nested decoy objects/arrays
		// and trailing decoys) against classifyCompleteRecord on the un-inflated
		// record so returning Unknown for everything fails immediately.
		selector := byte(len(hookPayload))
		variant := byte(len(denyMsg))
		if len(recordBytes) > 0 {
			selector ^= recordBytes[0]
			variant ^= recordBytes[len(recordBytes)-1]
		}
		rc := differentialRoleCases[int(selector)%len(differentialRoleCases)]
		uninflated, inflated := buildDifferentialRoleRecords(rc, variant, denyMsg, bigPad)

		wantDiff := classifyCompleteRecord(uninflated)
		if wantDiff != rc.want {
			t.Fatalf("classifyCompleteRecord(uninflated) = %v, want %v (source=%q type=%q)",
				wantDiff, rc.want, rc.source, rc.typ)
		}
		if gotPrefix := classifyLongRecordPrefix(inflated[:maxClassifyRead]); gotPrefix != wantDiff {
			t.Fatalf("classifyLongRecordPrefix(inflated[:%d]) = %v, want %v (source=%q type=%q variant=%d)",
				maxClassifyRead, gotPrefix, wantDiff, rc.source, rc.typ, variant)
		}
		if inflateHuge {
			if err := os.WriteFile(recordPath, inflated, 0o600); err != nil {
				t.Fatalf("write inflated differential record: %v", err)
			}
			diffBounded, ok := readBoundedRegularFile(recordPath, maxClassifyRead)
			if !ok || len(diffBounded) != maxClassifyRead || !bytes.Equal(diffBounded, inflated[:maxClassifyRead]) {
				t.Fatalf("readBoundedRegularFile on inflated record: ok=%v len=%d want=%d", ok, len(diffBounded), maxClassifyRead)
			}
			if gotFile := classifyFirstRecord(recordPath); gotFile != wantDiff {
				t.Fatalf("classifyFirstRecord(inflated) = %v, want %v (source=%q type=%q variant=%d)",
					gotFile, wantDiff, rc.source, rc.typ, variant)
			}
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

func TestClassifyLongRecordPrefixDifferentialAndExactBound(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript_full.jsonl")
	bigPad := bytes.Repeat([]byte("z"), maxClassifyRead+8192)

	// Non-regular file (directory) must be rejected without reading.
	if _, ok := readBoundedRegularFile(dir, maxClassifyRead); ok {
		t.Fatalf("readBoundedRegularFile accepted directory %q", dir)
	}

	for _, rc := range differentialRoleCases {
		for _, variant := range []byte{0, 4, 8, 12, 15} {
			uninflated, inflated := buildDifferentialRoleRecords(rc, variant, `nested "quoted" \ decoy`, bigPad)
			want := classifyCompleteRecord(uninflated)
			if want != rc.want {
				t.Fatalf("uninflated (%q,%q,v=%d): classifyCompleteRecord = %v, want %v", rc.source, rc.typ, variant, want, rc.want)
			}
			if err := os.WriteFile(path, inflated, 0o600); err != nil {
				t.Fatal(err)
			}
			bounded, ok := readBoundedRegularFile(path, maxClassifyRead)
			if !ok {
				t.Fatalf("readBoundedRegularFile failed for regular file")
			}
			if len(bounded) != maxClassifyRead {
				t.Fatalf("readBoundedRegularFile read %d bytes, want exact bound %d (file size=%d)", len(bounded), maxClassifyRead, len(inflated))
			}
			if !bytes.Equal(bounded, inflated[:maxClassifyRead]) {
				t.Fatalf("readBoundedRegularFile bytes diverged from file prefix")
			}
			if got := classifyLongRecordPrefix(bounded); got != want {
				t.Fatalf("classifyLongRecordPrefix(%q,%q,v=%d) = %v, want %v", rc.source, rc.typ, variant, got, want)
			}
			if got := classifyFirstRecord(path); got != want {
				t.Fatalf("classifyFirstRecord(%q,%q,v=%d) = %v, want %v", rc.source, rc.typ, variant, got, want)
			}
		}
	}
}

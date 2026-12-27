package osc7501

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func b64(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}

func b64Raw(s string) string {
	return base64.RawStdEncoding.EncodeToString([]byte(s))
}

func TestParseBasicStatesAndFields(t *testing.T) {
	msg := "Apply 3 to add, 1 to change, 0 to destroy?"
	title := "Terraform Apply"
	body := fmt.Sprintf("state=blocked:kind=permission:app=terraform:id=prod/us-east:progress=75:title=%s:msg=%s", b64Raw(title), b64(msg))
	rep, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if rep.State != StateBlocked || rep.Kind != KindPermission || rep.App != "terraform" || rep.ID != "prod/us-east" {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if !rep.HasProgress || rep.Progress != 75 {
		t.Fatalf("progress = (%d, %v), want (75, true)", rep.Progress, rep.HasProgress)
	}
	if rep.Title != title || rep.Message != msg {
		t.Fatalf("title/msg = (%q, %q), want (%q, %q)", rep.Title, rep.Message, title, msg)
	}

	// Non-working/blocked states drop progress and non-blocked states drop kind.
	doneRep, err := Parse([]byte("state=done:kind=permission:progress=100:msg=" + b64("빌드 완료 ✅")))
	if err != nil {
		t.Fatalf("Parse(done) error = %v", err)
	}
	if doneRep.Kind != "" || doneRep.HasProgress || doneRep.Progress != -1 {
		t.Fatalf("done report kept state-scoped fields: %+v", doneRep)
	}
	if doneRep.Message != "빌드 완료 ✅" {
		t.Fatalf("UTF-8 msg = %q", doneRep.Message)
	}

	// Clear strips non-ID fields.
	clr, err := Parse([]byte("state=clear:id=deploy/eu-west:app=deploy:msg=" + b64("ignored")))
	if err != nil {
		t.Fatalf("Parse(clear) error = %v", err)
	}
	if clr.State != StateClear || clr.ID != "deploy/eu-west" || clr.App != "" || clr.Message != "" {
		t.Fatalf("clear report = %+v", clr)
	}
}

func TestParseProgressBounds(t *testing.T) {
	tests := []struct {
		raw  string
		want int
		has  bool
	}{
		{"0", 0, true},
		{"42", 42, true},
		{"100", 100, true},
		{"101", -1, false},
		{"999", -1, false},
		{"-5", -1, false},
		{"abc", -1, false},
		{"", -1, false},
	}
	for _, tc := range tests {
		rep, err := Parse([]byte("state=working:progress=" + tc.raw))
		if err != nil {
			t.Fatalf("progress=%q returned unexpected error: %v", tc.raw, err)
		}
		if rep.Progress != tc.want || rep.HasProgress != tc.has {
			t.Errorf("progress=%q -> (%d, %v), want (%d, %v)", tc.raw, rep.Progress, rep.HasProgress, tc.want, tc.has)
		}
	}
}

func TestParseValidationAndLimits(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr error
	}{
		{"missing state", "app=cargo:progress=50", ErrNoState},
		{"unknown state", "state=exploding", ErrUnknownState},
		{"body over limit", "state=working:extra=" + strings.Repeat("a", MaxBodyBytes), ErrLimit},
		{"key over limit", "state=working:" + strings.Repeat("k", MaxKeyBytes+1) + "=1", ErrLimit},
		{"app over limit", "state=working:app=" + strings.Repeat("a", MaxAppBytes+1), ErrLimit},
		{"app invalid char", "state=working:app=bad/app", ErrInvalidApp},
		{"id over 128 bytes", "state=working:id=" + strings.Repeat("a", 30) + "/" + strings.Repeat("b", 30) + "/" + strings.Repeat("c", 30) + "/" + strings.Repeat("d", 30) + "/" + strings.Repeat("e", 10), ErrLimit},
		{"id over 8 levels", "state=working:id=a/b/c/d/e/f/g/h/i", ErrLimit},
		{"id segment over 32 bytes", "state=working:id=" + strings.Repeat("x", 33), ErrLimit},
		{"id empty segment", "state=working:id=a//b", ErrInvalidID},
		{"invalid base64 length", "state=working:msg=abcde", ErrInvalidText},
		{"invalid base64 padding", "state=working:msg=a=b=", ErrInvalidText},
		{"control char newline in msg", "state=working:msg=" + b64("line1\nline2"), ErrInvalidText},
		{"control char ESC in title", "state=working:title=" + b64("hi\x1b[31m"), ErrInvalidText},
		{"control char C1 in msg", "state=working:msg=" + b64("bad\u0085text"), ErrInvalidText},
		{"invalid utf8 in msg", "state=working:msg=" + base64.StdEncoding.EncodeToString([]byte{0xff, 0xfe}), ErrInvalidText},
		{"title over decoded limit", "state=working:title=" + b64(strings.Repeat("a", MaxTitleDecodedBytes+1)), ErrLimit},
		{"earlier limit violation with later valid duplicate", "state=working:app=" + strings.Repeat("a", MaxAppBytes+1) + ":app=ok", ErrLimit},
		{"clear with space in id must not become root clear", "state=clear:id=bad id", ErrInvalidID},
		{"id with raw newline", "state=working:id=bad\nid", ErrInvalidID},
		{"app with raw newline", "state=working:app=bad\napp", ErrInvalidApp},
		{"state with raw newline", "state=working\n", ErrUnknownState},
		{"msg with spaces and bang", "state=working:msg=bad msg!", ErrInvalidText},
		{"msg with raw newline", "state=working:msg=YQ\n==", ErrInvalidText},
		{"title with raw newline", "state=working:title=YQ==\n", ErrInvalidText},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.body))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Parse(%q) err = %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestParseSkipsUnknownAndMalformedPairsAndDuplicateLastWins(t *testing.T) {
	body := "malformed:state=working:unknownkey=123:BadKey=1:state=error:badval=a b:msg=" + b64("first") + ":msg=" + b64("second")
	rep, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse() err = %v", err)
	}
	if rep.State != StateError || rep.Message != "second" {
		t.Fatalf("got %+v, want state=error msg=second", rep)
	}
}

func TestScannerChunkedBELAndSTAndQuery(t *testing.T) {
	stream := "hello \x1b]0;Window Title\x07" +
		"\x1b]7501;state=working:progress=20:app=make\x07" +
		"building...\r\n" +
		Query +
		QueryReply + // echoed reply must NOT re-trigger OnQuery
		"\x1b]7501;state=blocked:kind=question:msg=" + b64Raw("Continue?") + "\x1b\\" +
		"\x1b]7501;state=working\x18aborted\x07" + // CAN aborts
		"\x1b]7501;state=done:msg=" + b64("All green") + "\x1b\\"

	for _, chunkSize := range []int{1, 2, 3, 7, 19, len(stream)} {
		var reports []Report
		queries := 0
		sc := &Scanner{
			OnReport: func(r Report) { reports = append(reports, r) },
			OnQuery:  func() { queries++ },
		}
		data := []byte(stream)
		for i := 0; i < len(data); i += chunkSize {
			end := min(i+chunkSize, len(data))
			sc.Feed(data[i:end])
		}
		if queries != 1 {
			t.Fatalf("chunkSize=%d: queries = %d, want 1", chunkSize, queries)
		}
		if len(reports) != 3 {
			t.Fatalf("chunkSize=%d: got %d reports (%+v), want 3", chunkSize, len(reports), reports)
		}
		if reports[0].State != StateWorking || reports[0].Progress != 20 || reports[0].App != "make" {
			t.Fatalf("chunkSize=%d: report[0] = %+v", chunkSize, reports[0])
		}
		if reports[1].State != StateBlocked || reports[1].Kind != KindQuestion || reports[1].Message != "Continue?" {
			t.Fatalf("chunkSize=%d: report[1] = %+v", chunkSize, reports[1])
		}
		if reports[2].State != StateDone || reports[2].Message != "All green" {
			t.Fatalf("chunkSize=%d: report[2] = %+v", chunkSize, reports[2])
		}
	}
}

func TestScannerOversizedDiscardAndRecovery(t *testing.T) {
	var reports []Report
	sc := &Scanner{OnReport: func(r Report) { reports = append(reports, r) }}
	oversized := "\x1b]7501;state=working:msg=" + strings.Repeat("A", MaxBodyBytes+500) + "\x1b\\"
	valid := "\x1b]7501;state=error:app=cargo\x07"
	sc.Feed([]byte(oversized + valid))
	if len(reports) != 1 || reports[0].State != StateError || reports[0].App != "cargo" {
		t.Fatalf("reports = %+v, want single error report after oversized discard", reports)
	}
}

func TestScannerNon7501OSCPassthroughAcrossChunks(t *testing.T) {
	stream := "\x1b]0;Window Title\x07" +
		"\x1b]2;Icon Name\x1b\\" +
		"\x1b]7;file://host/work/dir\x07" +
		"\x1b]8;;https://example.com\x1b\\link\x1b]8;;\x1b\\" +
		"\x1b]52;c;" + b64("clipboard") + "\x07" +
		"\x1b]7577;custom-osc-payload\x1b\\" +
		"\x1b]7501;state=working:app=make:progress=50\x07" +
		"\x1b]7577;state=error:app=fake\x07" +
		"\x1b]7501;state=done:app=make:msg=" + b64("ok") + "\x1b\\"

	for _, chunkSize := range []int{1, 2, 3, 7, 19, len(stream)} {
		var reports []Report
		queries := 0
		sc := &Scanner{
			OnReport: func(r Report) { reports = append(reports, r) },
			OnQuery:  func() { queries++ },
		}
		data := []byte(stream)
		for i := 0; i < len(data); i += chunkSize {
			end := min(i+chunkSize, len(data))
			sc.Feed(data[i:end])
		}
		if queries != 0 {
			t.Fatalf("chunkSize=%d: unexpected queries=%d", chunkSize, queries)
		}
		if len(reports) != 2 {
			t.Fatalf("chunkSize=%d: got %d reports (%+v), want 2", chunkSize, len(reports), reports)
		}
		if reports[0].State != StateWorking || reports[0].App != "make" || reports[0].Progress != 50 {
			t.Fatalf("chunkSize=%d: report[0] = %+v", chunkSize, reports[0])
		}
		if reports[1].State != StateDone || reports[1].App != "make" || reports[1].Message != "ok" {
			t.Fatalf("chunkSize=%d: report[1] = %+v", chunkSize, reports[1])
		}
	}
}

func TestTrackerHierarchyUrgencyInheritanceClearAndLRU(t *testing.T) {
	var tr Tracker
	t0 := time.Unix(1000, 0)

	// Root working with app=deploy.
	tr.Apply(Report{State: StateWorking, App: "deploy", Message: "deploying", Progress: -1}, t0)
	// Child us-east working at 40% (inherits app=deploy).
	tr.Apply(Report{State: StateWorking, ID: "us-east", Progress: 40, HasProgress: true}, t0.Add(time.Second))
	// Child eu-west blocked (higher urgency than working; inherits app=deploy).
	tr.Apply(Report{State: StateBlocked, ID: "eu-west", Kind: KindPermission, Message: "Approve prod?", Progress: -1}, t0.Add(2*time.Second))

	eff, ok := tr.Effective()
	if !ok || eff.ID != "eu-west" || eff.State != StateBlocked || eff.App != "deploy" {
		t.Fatalf("Effective = (%+v, %v), want eu-west blocked with inherited app=deploy", eff, ok)
	}

	// Clear eu-west -> falls back to most recently updated working record (us-east).
	tr.Apply(Report{State: StateClear, ID: "eu-west"}, t0.Add(3*time.Second))
	eff, ok = tr.Effective()
	if !ok || eff.ID != "us-east" || eff.Progress != 40 || eff.App != "deploy" {
		t.Fatalf("after clear eu-west: Effective = (%+v, %v), want us-east 40%%", eff, ok)
	}

	// Subtree clear removes children beneath prefix.
	tr.Apply(Report{State: StateError, ID: "us-east/db", Message: "migration failed", Progress: -1}, t0.Add(4*time.Second))
	eff, ok = tr.Effective()
	if !ok || eff.ID != "us-east/db" || eff.State != StateError {
		t.Fatalf("with error child: Effective = (%+v, %v)", eff, ok)
	}
	tr.Apply(Report{State: StateClear, ID: "us-east"}, t0.Add(5*time.Second))
	if tr.Len() != 1 {
		t.Fatalf("Len after subtree clear = %d, want 1 (root only)", tr.Len())
	}

	// Root clear removes all records.
	tr.Apply(Report{State: StateClear}, t0.Add(6*time.Second))
	if _, ok := tr.Effective(); ok || tr.Len() != 0 {
		t.Fatalf("expected empty tracker after root clear, len=%d", tr.Len())
	}

	// LRU eviction caps active records at MaxRecords.
	for i := range MaxRecords + 10 {
		tr.Apply(Report{State: StateWorking, ID: fmt.Sprintf("job-%d", i), Progress: -1}, t0.Add(time.Duration(i)*time.Millisecond))
	}
	if tr.Len() != MaxRecords {
		t.Fatalf("Len = %d, want %d", tr.Len(), MaxRecords)
	}
}

func TestScannerMaxSequenceLengthIncludesTerminator(t *testing.T) {
	// Header "\x1b]7501;" is 7 bytes. BEL is 1 byte (max body 4088); ST is 2 bytes (max body 4087).
	makeBody := func(n int) string {
		prefix := "state=working:x="
		return prefix + strings.Repeat("a", n-len(prefix))
	}

	var got []Report
	var sc Scanner
	sc.OnReport = func(r Report) { got = append(got, r) }

	// 4088-byte body + BEL = 4096 bytes -> accepted.
	sc.Feed([]byte("\x1b]7501;" + makeBody(4088) + "\x07"))
	if len(got) != 1 {
		t.Fatalf("BEL at 4096 bytes: got %d reports, want 1", len(got))
	}

	// 4088-byte body + ST = 4097 bytes -> rejected.
	got = nil
	sc.Feed([]byte("\x1b]7501;" + makeBody(4088) + "\x1b\\"))
	if len(got) != 0 {
		t.Fatalf("ST at 4097 bytes: got %d reports, want 0", len(got))
	}

	// 4087-byte body + ST = 4096 bytes -> accepted.
	got = nil
	sc.Feed([]byte("\x1b]7501;" + makeBody(4087) + "\x1b\\"))
	if len(got) != 1 {
		t.Fatalf("ST at 4096 bytes: got %d reports, want 1", len(got))
	}
}

func TestParseRejectsBidiOverrideCharacters(t *testing.T) {
	encoded := base64.RawStdEncoding.EncodeToString([]byte("safe\u202eevil"))
	if _, err := Parse([]byte("state=blocked:msg=" + encoded)); err == nil {
		t.Fatal("expected Parse to reject U+202E bidi override in msg")
	}
	if _, err := Parse([]byte("state=blocked:title=" + encoded)); err == nil {
		t.Fatal("expected Parse to reject U+202E bidi override in title")
	}
}

func TestParseJob(t *testing.T) {
	for val, want := range map[string]Job{
		"3/8/12": {Done: 3, Total: 8, Minutes: 12}, "8/8/0": {Done: 8, Total: 8},
		"9/8/0": {}, "0/0/0": {}, "1/2000/0": {}, "1/2/99999": {}, "1/2": {}, "a/2/0": {}, "-1/2/0": {}, "": {},
	} {
		rep, err := Parse([]byte("state=working:job=" + val))
		if err != nil || rep.Job != want {
			t.Errorf("job=%s: %+v, %v, want %+v", val, rep.Job, err, want)
		}
	}
}

func TestJobStates(t *testing.T) {
	for state, keep := range map[string]bool{
		StateWorking: true, StateBlocked: true, StateDone: true,
		StateClear: false, StateIdle: false, StateError: false,
	} {
		rep, err := Parse([]byte("job=1/2/3:state=" + state))
		if err != nil || (rep.Job != Job{}) != keep {
			t.Errorf("state=%s job=%+v err=%v", state, rep.Job, err)
		}
	}
	if rep, err := Parse([]byte("state=working:job=1/2/3:id=part")); err != nil || rep.Job != (Job{}) {
		t.Errorf("a part of the program told its job: %+v err=%v", rep.Job, err)
	}
}

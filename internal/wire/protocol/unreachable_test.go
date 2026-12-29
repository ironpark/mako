package protocol

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
)

// A dial that tries several networks at once joins what ended them all to
// what each said, as lines saying the same: said to a person once.
func TestBriefCauseSaysEachThingOnce(t *testing.T) {
	dial := &net.OpError{Op: "dial", Net: "ivnp", Err: errors.Join(context.DeadlineExceeded, context.DeadlineExceeded, context.DeadlineExceeded)}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{dial, "dial ivnp: context deadline exceeded"},
		{errors.Join(context.DeadlineExceeded, fmt.Errorf("dial x:4243: %w", context.DeadlineExceeded)), "dial x:4243: context deadline exceeded"},
		{errors.Join(errors.New("lan: refused"), errors.New("i2p: no tunnel")), "lan: refused; i2p: no tunnel"},
		{errors.New("  one line  "), "one line"},
		{errors.New("\n\n"), ""},
		{nil, ""},
	} {
		if got := BriefCause(tc.err); got != tc.want {
			t.Errorf("BriefCause(%q) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

// What a request passed on failed by is told by node and stage: time that
// ran out, whoever's, is not a cause to read, and another failure is.
func TestNodeUnreachableSaysNodeAndStage(t *testing.T) {
	timeout := fmt.Errorf("p2p: %w", os.ErrDeadlineExceeded)
	for _, tc := range []struct {
		stage string
		cause error
		want  string
		why   string
	}{
		{ReachLink, context.DeadlineExceeded, "could not reach Studio: linking to it timed out", ""},
		{ReachLink, errors.New("no route"), "could not reach Studio: no link to it: no route", "no route"},
		{ReachTrust, timeout, "could not reach Studio: it did not introduce itself in time", ""},
		{ReachTrust, io.EOF, "could not reach Studio: it did not introduce itself: EOF", "EOF"},
		{ReachStream, &net.OpError{Op: "dial", Err: errors.Join(context.DeadlineExceeded, context.DeadlineExceeded)}, "could not reach Studio: opening a stream to it timed out", ""},
		{ReachStream, errors.New("reset"), "could not reach Studio: no stream to it: reset", "reset"},
		{ReachReply, context.DeadlineExceeded, "Studio did not answer in time", ""},
		{ReachReply, io.ErrUnexpectedEOF, "no answer from Studio: unexpected EOF", "unexpected EOF"},
	} {
		err := NodeUnreachable("Studio", tc.stage, tc.cause)
		if err.Error() != tc.want {
			t.Errorf("%s by %v reads %q, want %q", tc.stage, tc.cause, err, tc.want)
		}
		node, stage, why, ok := NodeUnreachableOf(err)
		if !ok || node != "Studio" || stage != tc.stage || why != tc.why {
			t.Errorf("%s by %v is told as %q %q %q %v", tc.stage, tc.cause, node, stage, why, ok)
		}
		// It is what its asker is told, and not its cause: a node's stream
		// that closed is not the asker's own closing.
		if errors.Is(err, tc.cause) {
			t.Errorf("%s by %v is still its cause", tc.stage, tc.cause)
		}
	}
	if _, _, _, ok := NodeUnreachableOf(errors.New("could not reach Studio")); ok {
		t.Error("an error without the code is told as a node unreachable")
	}
	if _, _, _, ok := NodeUnreachableOf(&CodedError{Code: CodeNodeUnreachable, Message: "short", Args: []string{"Studio"}}); ok {
		t.Error("a node unreachable that names no stage is told as one")
	}
}

// The code and what it names cross a daemon as they were coded, the
// message marked as a daemon's answer once however many pass it on.
func TestNodeUnreachableCrossesDaemons(t *testing.T) {
	var err error = NodeUnreachable("Studio", ReachReply, context.DeadlineExceeded)
	for hop := range 3 {
		var wire bytes.Buffer
		if werr := WriteError(&wire, "1", err); werr != nil {
			t.Fatal(werr)
		}
		env, rerr := ReadFrame(&wire)
		if rerr != nil {
			t.Fatal(rerr)
		}
		e := env.GetError()
		err = &CodedError{Code: e.GetCode(), Message: RemoteMessage(e.GetMessage()), Args: e.GetArgs()}
		node, stage, why, ok := NodeUnreachableOf(err)
		if !ok || node != "Studio" || stage != ReachReply || why != "" {
			t.Fatalf("after %d daemons it is told as %q %q %q %v", hop+1, node, stage, why, ok)
		}
		if got, want := err.Error(), "remote: Studio did not answer in time"; got != want {
			t.Fatalf("after %d daemons it reads %q, want %q", hop+1, got, want)
		}
	}
}

func TestRemoteMessageMarksOnce(t *testing.T) {
	for in, want := range map[string]string{
		"unknown session":                 "remote: unknown session",
		"remote: unknown session":         "remote: unknown session",
		"remote: remote: unknown session": "remote: unknown session",
		"":                                "remote: ",
		"remote":                          "remote: remote",
		"a remote: b":                     "remote: a remote: b",
	} {
		if got := RemoteMessage(in); got != want {
			t.Errorf("RemoteMessage(%q) = %q, want %q", in, got, want)
		}
	}
}

// Whatever a failure says, in however many lines, its brief is one line
// that leaves none of them out, and is its own brief.
func FuzzBriefCause(f *testing.F) {
	for _, seed := range []string{
		"context deadline exceeded",
		"dial x:4243: context deadline exceeded\ncontext deadline exceeded\ncontext deadline exceeded",
		"context deadline exceeded\ndial x:4243: context deadline exceeded",
		"a\nb: a\nc: b: a\na",
		": a\na\n: : a",
		"\r\n \n\t",
		"a; b\nb",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, said string) {
		brief := BriefCause(errors.New(said))
		if strings.Contains(brief, "\n") {
			t.Fatalf("BriefCause(%q) = %q, more than one line", said, brief)
		}
		if again := BriefCause(errors.New(brief)); again != brief {
			t.Fatalf("BriefCause(%q) = %q, whose own brief is %q", said, brief, again)
		}
		for line := range strings.SplitSeq(said, "\n") {
			if line = strings.TrimSpace(line); !strings.Contains(brief, line) {
				t.Fatalf("BriefCause(%q) = %q, without %q", said, brief, line)
			}
		}
	})
}

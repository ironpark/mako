package core

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRingWraparoundAndSliceFrom(t *testing.T) {
	t.Parallel()

	r := NewRing(DefaultRingSize)
	chunk := bytes.Repeat([]byte("A"), 1<<20) // 1 MiB
	for range 6 {
		r.Append(chunk)
	}

	if r.HeadSeq() != 6<<20 {
		t.Fatalf("HeadSeq = %d, want %d", r.HeadSeq(), 6<<20)
	}
	if r.StartSeq() != 2<<20 {
		t.Fatalf("StartSeq = %d, want %d", r.StartSeq(), 2<<20)
	}

	// Requesting a stale sequence clamps to StartSeq.
	got, actual := r.SliceFrom(100)
	if actual != 2<<20 {
		t.Fatalf("actualStart = %d, want %d", actual, 2<<20)
	}
	if len(got) != 4<<20 {
		t.Fatalf("len(SliceFrom) = %d, want %d", len(got), 4<<20)
	}

	// Append partial mixed data across wrap boundary and verify exact bytes.
	tail := []byte("HELLO_WORLD_END")
	r.Append(tail)
	gotTail, actualTail := r.SliceFrom(r.HeadSeq() - uint64(len(tail)))
	if actualTail != r.HeadSeq()-uint64(len(tail)) || string(gotTail) != string(tail) {
		t.Fatalf("tail = %q (actual=%d), want %q", gotTail, actualTail, tail)
	}
}

func TestTrackedModesAndReset(t *testing.T) {
	t.Parallel()

	r := NewRing(4096)
	r.Append([]byte("hello \x1b[?1049h\x1b[?2004h\x1b[>1u\x1b[>2u"))
	modes := r.TrackedModes()
	if !modes.AltScreen || !modes.BracketedPaste || modes.KittyKbdDepth != 2 {
		t.Fatalf("unexpected modes after enable: %+v", modes)
	}

	r.Append([]byte("\x1b[<1u\x1b[?2004l"))
	modes = r.TrackedModes()
	if !modes.AltScreen || modes.BracketedPaste || modes.KittyKbdDepth != 1 {
		t.Fatalf("unexpected modes after partial disable: %+v", modes)
	}

	r.Append([]byte("\x1b[?1049l\x1b[<5u"))
	modes = r.TrackedModes()
	if modes.AltScreen || modes.BracketedPaste || modes.KittyKbdDepth != 0 {
		t.Fatalf("unexpected modes after disable: %+v", modes)
	}

	// Full reset (RIS: ESC c) clears all modes.
	r.Append([]byte("\x1b[?1049h\x1b[>1u\x1bc"))
	modes = r.TrackedModes()
	if modes.AltScreen || modes.BracketedPaste || modes.KittyKbdDepth != 0 {
		t.Fatalf("modes not cleared after RIS: %+v", modes)
	}
}

func TestSafeBoundaryGroundAndUTF8(t *testing.T) {
	t.Parallel()

	// Case A: LastChunkSafeOffset stops before trailing incomplete CSI and UTF-8.
	r := NewRing(4096)
	r.Append([]byte("abc\x1b[31"))
	if off := r.LastChunkSafeOffset(); off != 3 {
		t.Fatalf("LastChunkSafeOffset incomplete CSI = %d, want 3", off)
	}
	r.Append([]byte("m")) // completes CSI
	if off := r.LastChunkSafeOffset(); off != 1 {
		t.Fatalf("LastChunkSafeOffset after CSI complete = %d, want 1", off)
	}

	// Case B: Wraparound lands inside an escape sequence and a 4-byte UTF-8 rune.
	r2 := NewRing(64)
	// Fill 50 bytes, then a 10-byte CSI sequence, then a 4-byte emoji, then ASCII.
	prefix := strings.Repeat("p", 50)
	seq := "\x1b[38;2;1;m" // 10 bytes (seq 50..60)
	emoji := "🚀"           // 4 bytes (seq 60..64)
	suffix := strings.Repeat("Z", 16)
	r2.Append([]byte(prefix + seq + emoji + suffix))
	// headSeq = 50 + 10 + 4 + 16 = 80; startSeq = 80 - 64 = 16.
	// Now push enough to make startSeq land mid-CSI at seq 54!
	r2.Append([]byte(strings.Repeat("Q", 38)))
	// headSeq = 118, startSeq = 54 (inside "\x1b[38;2;1;m" which ends at 60).
	safe := r2.SafeBoundaryFrom(r2.StartSeq())
	if safe != 60 {
		t.Fatalf("SafeBoundaryFrom(%d) = %d, want 60 (end of CSI)", r2.StartSeq(), safe)
	}
	sliced, _ := r2.SliceFrom(safe)
	if !bytes.HasPrefix(sliced, []byte(emoji+suffix)) {
		t.Fatalf("sliced after CSI = %q, want prefix %q", sliced, emoji+suffix)
	}

	// Now push 8 more bytes so startSeq = 62 (mid-4-byte emoji "🚀" at 60..64).
	r2.Append([]byte("12345678"))
	safeUTF8 := r2.SafeBoundaryFrom(r2.StartSeq())
	if safeUTF8 != 64 {
		t.Fatalf("SafeBoundaryFrom(%d) = %d, want 64 (after 4-byte UTF-8 rune)", r2.StartSeq(), safeUTF8)
	}
	slicedUTF8, _ := r2.SliceFrom(safeUTF8)
	if !utf8.Valid(slicedUTF8) {
		t.Fatalf("sliced bytes from SafeBoundaryFrom not valid UTF-8: %x", slicedUTF8)
	}
	if !bytes.HasPrefix(slicedUTF8, []byte(suffix)) {
		t.Fatalf("sliced after UTF-8 = %q, want prefix %q", slicedUTF8, suffix)
	}
}

func TestEscTrackerStringAbortedByNonSTEscape(t *testing.T) {
	r := NewRing(1024)
	// Start an OSC string, then emit ESC followed by CSI (not ST "ESC \")
	// enabling AltScreen, then plain ASCII text. Tracker must not stay trapped.
	r.Append([]byte("\x1b]0;unterminated\x1b[?1049hhello"))
	if !r.TrackedModes().AltScreen {
		t.Fatal("expected AltScreen=true after ESC[?1049h aborted unterminated OSC")
	}
	if r.LastChunkSafeOffset() == 0 {
		t.Fatal("expected safe offset > 0 after exiting aborted OSC string")
	}
}

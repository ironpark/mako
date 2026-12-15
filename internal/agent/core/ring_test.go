package core

import (
	"bytes"
	"testing"
)

func TestRingSmallMaxCapClampsBufferAllocationAndWrapAround(t *testing.T) {
	const capBytes = 2048 // < initialRingAlloc (64 KiB)
	r := NewRing(capBytes)

	chunk1 := bytes.Repeat([]byte("A"), 1000)
	if head := r.Append(chunk1); head != 1000 {
		t.Fatalf("head after chunk1 = %d, want 1000", head)
	}
	if len(r.buf) > capBytes {
		t.Fatalf("len(r.buf) = %d after chunk1, exceeds maxCap %d", len(r.buf), capBytes)
	}
	got1, seq1 := r.SliceFrom(0)
	if seq1 != 0 || !bytes.Equal(got1, chunk1) {
		t.Fatalf("SliceFrom(0) after chunk1 = (seq=%d, len=%d), want (0, 1000)", seq1, len(got1))
	}

	// Second write crosses 2048-byte capacity (total 2500 bytes -> startSeq = 452).
	chunk2 := bytes.Repeat([]byte("B"), 1500)
	if head := r.Append(chunk2); head != 2500 {
		t.Fatalf("head after chunk2 = %d, want 2500", head)
	}
	if len(r.buf) != capBytes {
		t.Fatalf("len(r.buf) = %d after wrap, want %d", len(r.buf), capBytes)
	}
	if r.StartSeq() != 2500-capBytes {
		t.Fatalf("StartSeq = %d, want %d", r.StartSeq(), 2500-capBytes)
	}
	got2, seq2 := r.SliceFrom(0)
	want2 := append(bytes.Repeat([]byte("A"), capBytes-1500), chunk2...)
	if seq2 != 2500-capBytes || !bytes.Equal(got2, want2) {
		t.Fatalf("SliceFrom(0) after wrap: seq=%d len=%d match=%v", seq2, len(got2), bytes.Equal(got2, want2))
	}

	// Third write larger than capBytes replaces entire ring cleanly without growing buf.
	chunk3 := append(bytes.Repeat([]byte("C"), 1000), bytes.Repeat([]byte("D"), capBytes)...)
	r.Append(chunk3)
	if len(r.buf) != capBytes {
		t.Fatalf("len(r.buf) = %d after oversized write, want %d", len(r.buf), capBytes)
	}
	got3, _ := r.SliceFrom(0)
	if !bytes.Equal(got3, bytes.Repeat([]byte("D"), capBytes)) {
		t.Fatalf("SliceFrom(0) after oversized write mismatch (len=%d)", len(got3))
	}
}

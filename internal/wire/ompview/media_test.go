package ompview

import "testing"

func TestMediaCursorCountsUTF16Units(t *testing.T) {
	const text = "a💡한\n"
	if got := MediaCursor(text[:len("a💡한")]); got != 4 {
		t.Fatalf("cursor at end of first line = %d, want 4 UTF-16 units", got)
	}
	for _, cursor := range []int64{0, 1, 3, 4, 5} {
		if !ValidMediaCursor(text, cursor) {
			t.Errorf("valid UTF-16 cursor %d was rejected", cursor)
		}
	}
	for _, cursor := range []int64{-1, 2, 6} {
		if ValidMediaCursor(text, cursor) {
			t.Errorf("invalid UTF-16 cursor %d was accepted", cursor)
		}
	}
}

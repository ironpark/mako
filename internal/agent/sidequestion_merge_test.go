package agent

import "testing"

func TestMergeSideAnswer(t *testing.T) {
	for _, tc := range []struct {
		name, prev, next, want string
	}{
		{"first page", "", "1\n2", "1\n2"},
		{"scrolled by three", "1\n2\n3\n4\n5", "4\n5\n6\n7\n8", "1\n2\n3\n4\n5\n6\n7\n8"},
		{"expanded", "1\n2\n3", "1\n2\n3\n4\n5", "1\n2\n3\n4\n5"},
		{"no change at the end", "1\n2\n3\n4", "2\n3\n4", "1\n2\n3\n4"},
		{"same", "a\nb", "a\nb", "a\nb"},
		{"no overlap", "a\nb", "c\nd", "a\nb\nc\nd"},
		{"a line is not a part of a line", "10\n11", "1\n12", "10\n11\n1\n12"},
	} {
		if got := MergeSideAnswer(tc.prev, tc.next); got != tc.want {
			t.Errorf("%s: MergeSideAnswer(%q, %q) = %q, want %q", tc.name, tc.prev, tc.next, got, tc.want)
		}
	}
}

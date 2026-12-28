package main

import "testing"

func TestParseResumeArgs(t *testing.T) {
	t.Parallel()
	id, attach, err := parseResumeArgs([]string{"abc123"})
	if err != nil || id != "abc123" || attach {
		t.Fatalf("got (%q, %v, %v), want (abc123, false, nil)", id, attach, err)
	}
	id, attach, err = parseResumeArgs([]string{"abc123", "-attach"})
	if err != nil || id != "abc123" || !attach {
		t.Fatalf("got (%q, %v, %v), want (abc123, true, nil)", id, attach, err)
	}
	id, attach, err = parseResumeArgs([]string{"--attach", "abc123"})
	if err != nil || id != "abc123" || !attach {
		t.Fatalf("got (%q, %v, %v), want (abc123, true, nil)", id, attach, err)
	}
	for _, bad := range [][]string{nil, {"-attach"}, {"-bogus", "abc"}, {"a", "b"}} {
		if _, _, err := parseResumeArgs(bad); err == nil {
			t.Errorf("parseResumeArgs(%v) succeeded, want error", bad)
		}
	}
}

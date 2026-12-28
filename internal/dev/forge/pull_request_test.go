package forge

import "testing"

func TestPullRequestURL(t *testing.T) {
	const want = "https://github.com/ironpark/mako/pull/344"
	for _, address := range []string{want, want + "/", want + "/files", want + "?w=1#discussion_r1", " https://GitHub.com/ironpark/mako/pull/344 "} {
		if got, err := PullRequestURL(address); err != nil || got != want {
			t.Errorf("%q: %q, %v", address, got, err)
		}
	}
	for _, address := range []string{
		"", "344", "http://github.com/o/r/pull/1", "https://github.com.evil.dev/o/r/pull/1", "https://evil.dev/github.com/o/r/pull/1",
		"https://github.com/o/r/issues/1", "https://github.com/o/r/pull/0", "https://github.com/o/r/pull/-1", "https://github.com/o/r/pull/x", "https://github.com/o/r/pull", "https://github.com//r/pull/1",
	} {
		if got, err := PullRequestURL(address); err == nil {
			t.Errorf("%q was taken as %q", address, got)
		}
	}
}

package fsutil

import (
	"path/filepath"
	"testing"
)

func TestExpandHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"~", home},
		{"~/", home},
		{`~\`, home},
		{"~/projects/app", filepath.Join(home, "projects", "app")},
		{`~\projects\app`, filepath.Join(home, "projects", "app")},
		{"~other/app", "~other/app"},
		{"relative", "relative"},
		{"/abs/path", "/abs/path"},
	} {
		if got := ExpandHome(tc.in); got != tc.want {
			t.Errorf("ExpandHome(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

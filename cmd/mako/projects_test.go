package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
)

func TestExpandHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	cases := []struct {
		in, want string
	}{
		{"~", home},
		{"~/Projects/mako", filepath.Join(home, "Projects", "mako")},
		{`~\Projects\mako`, filepath.Join(home, "Projects", "mako")},
		{"~other/dir", "~other/dir"},
		{"/abs/path", "/abs/path"},
	}
	for _, tc := range cases {
		if got := expandHome(tc.in); got != tc.want {
			t.Errorf("expandHome(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCleanLocalPathResolvesSymlink(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if got, want := cleanLocalPath(linkDir), cleanLocalPath(realDir); got != want {
		t.Fatalf("cleanLocalPath(%q) = %q, want %q", linkDir, got, want)
	}
}

func TestProjectsDirsCLIManagement(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MAKO_HOME", dir)

	if err := projectsDirs([]string{"add", "~/Projects", "/tmp/work"}); err != nil {
		t.Fatalf("add failed: %v", err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"~/Projects", "/tmp/work"}; !slices.Equal(cfg.ProjectDirs, want) {
		t.Fatalf("after add: %v, want %v", cfg.ProjectDirs, want)
	}

	if err := projectsDirs([]string{"default", "/tmp/work"}); err != nil {
		t.Fatalf("default failed: %v", err)
	}
	cfg, _ = config.Load()
	if want := []string{"/tmp/work", "~/Projects"}; !slices.Equal(cfg.ProjectDirs, want) {
		t.Fatalf("after default: %v, want %v", cfg.ProjectDirs, want)
	}

	if err := projectsDirs([]string{"remove", "~/Projects"}); err != nil {
		t.Fatalf("remove failed: %v", err)
	}
	cfg, _ = config.Load()
	if want := []string{"/tmp/work"}; !slices.Equal(cfg.ProjectDirs, want) {
		t.Fatalf("after remove: %v, want %v", cfg.ProjectDirs, want)
	}
}

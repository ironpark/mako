package core

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func fakeCore(t *testing.T) (dir, bin string) {
	t.Helper()
	dir = t.TempDir()
	bin = filepath.Join(dir, "mako-core"+exeExt())
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, bin
}

func TestLocateBinary(t *testing.T) {
	_, named := fakeCore(t)
	beside, besideBin := fakeCore(t)
	installed, installedBin := fakeCore(t)
	none := t.TempDir()
	missing := filepath.Join(none, "mako-core"+exeExt())

	cases := []struct {
		name         string
		pathEnv      string
		envBin       string
		exeDir       string
		search       BinarySearch
		want         string
		wantNotFound bool
		wantOtherErr bool
	}{
		{
			name:    "the named one before the others",
			pathEnv: installed,
			envBin:  named,
			exeDir:  beside,
			search:  SearchInstalled,
			want:    named,
		},
		{
			name:    "the one beside before the one on PATH",
			pathEnv: installed,
			envBin:  "",
			exeDir:  beside,
			search:  SearchInstalled,
			want:    besideBin,
		},
		{
			name:    "the one on PATH when asked",
			pathEnv: installed,
			envBin:  "",
			exeDir:  none,
			search:  SearchInstalled,
			want:    installedBin,
		},
		{
			name:    "the one beside without PATH",
			pathEnv: installed,
			envBin:  "",
			exeDir:  beside,
			search:  SearchOwn,
			want:    besideBin,
		},
		{
			name:         "the installed one left alone, none beside",
			pathEnv:      installed,
			envBin:       "",
			exeDir:       none,
			search:       SearchOwn,
			wantNotFound: true,
		},
		{
			name:         "the installed one left alone, no executable path",
			pathEnv:      installed,
			envBin:       "",
			exeDir:       "",
			search:       SearchOwn,
			wantNotFound: true,
		},
		{
			name:         "a named one that is missing",
			pathEnv:      installed,
			envBin:       missing,
			exeDir:       beside,
			search:       SearchInstalled,
			wantOtherErr: true,
		},
		{
			name:         "a named one that is a folder",
			pathEnv:      installed,
			envBin:       beside,
			exeDir:       beside,
			search:       SearchInstalled,
			wantOtherErr: true,
		},
		{
			name:         "none installed",
			pathEnv:      none,
			envBin:       "",
			exeDir:       none,
			search:       SearchInstalled,
			wantNotFound: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", tc.pathEnv)
			got, err := locateBinary(tc.envBin, tc.exeDir, tc.search)
			switch {
			case tc.wantNotFound:
				if !errors.Is(err, exec.ErrNotFound) {
					t.Fatalf("locateBinary(%q, %q, %v) = (%q, %v), want exec.ErrNotFound", tc.envBin, tc.exeDir, tc.search, got, err)
				}
			case tc.wantOtherErr:
				if err == nil || errors.Is(err, exec.ErrNotFound) {
					t.Fatalf("locateBinary(%q, %q, %v) = (%q, %v), want error other than exec.ErrNotFound", tc.envBin, tc.exeDir, tc.search, got, err)
				}
			default:
				if err != nil {
					t.Fatalf("locateBinary(%q, %q, %v) error: %v", tc.envBin, tc.exeDir, tc.search, err)
				}
				if got != tc.want {
					t.Fatalf("locateBinary(%q, %q, %v) = %q, want %q", tc.envBin, tc.exeDir, tc.search, got, tc.want)
				}
			}
		})
	}
}

// An update stages a new build beside the old; the stable link follows it
// while the old build stays where running cores expect it.
func TestLinkStableFollowsTheCurrentBuild(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "cores", "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stage := func(hash, body string) string {
		p := filepath.Join(binDir, stagedPrefix+hash+exeExt())
		if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	oldBuild := stage("0123456789ab", "old")
	newBuild := stage("ba9876543210", "new")

	stable, err := LinkStable(oldBuild)
	if err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if stable != filepath.Join(binDir, StableName()) {
		t.Fatalf("stable = %q", stable)
	}
	for _, build := range []string{newBuild, newBuild} { // the second is a no-op
		got, err := LinkStable(build)
		if err != nil || got != stable {
			t.Fatalf("LinkStable(%q) = %q, %v", build, got, err)
		}
		if body, err := os.ReadFile(stable); err != nil || string(body) != "new" {
			t.Fatalf("stable reads %q, %v; want the new build", body, err)
		}
		if target, _ := os.Readlink(stable); target != filepath.Base(newBuild) {
			t.Fatalf("link target %q, want the relative %q", target, filepath.Base(newBuild))
		}
	}
	if body, err := os.ReadFile(oldBuild); err != nil || string(body) != "old" {
		t.Fatalf("old build disturbed: %q, %v", body, err)
	}
	entries, _ := os.ReadDir(binDir)
	if len(entries) != 3 {
		t.Fatalf("bin dir holds %d entries, want the two builds and the link (no temp left)", len(entries))
	}
}

func FuzzStagedBuildHash(f *testing.F) {
	for _, s := range []string{"mako-core-0123456789ab", "mako-core-0123456789ab.exe", "mako-core", "mako-core-ABCDEF012345", "/x/mako-core-0123456789abc", "mako-core-"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, path string) {
		h := StagedBuildHash(path)
		if h == "" {
			return
		}
		base := strings.TrimSuffix(filepath.Base(path), ".exe")
		if base != stagedPrefix+h || len(h) != 12 || strings.Trim(h, "0123456789abcdef") != "" {
			t.Fatalf("StagedBuildHash(%q) = %q", path, h)
		}
		if filepath.Base(path) == StableName() {
			t.Fatalf("the stable link %q read as a build", path)
		}
	})
}

func TestIsStaged(t *testing.T) {
	bin := filepath.Join("run", "cores", "bin")
	for path, want := range map[string]bool{
		filepath.Join(bin, StableName()):               true,
		filepath.Join(bin, "mako-core-0123456789ab"):   true,
		filepath.Join(bin, "mako-core-0123"):           false,
		filepath.Join(bin, "gh"):                       false,
		filepath.Join("usr", "bin", StableName()):      false,
		filepath.Join("bin", "mako-core-0123456789ab"): false,
	} {
		if got := IsStaged(path); got != want {
			t.Errorf("IsStaged(%q) = %v, want %v", path, got, want)
		}
	}
}

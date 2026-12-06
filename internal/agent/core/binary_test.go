package core

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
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

package main

import (
	"runtime/debug"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
)

func TestRevisionFallsBackToConfigVersion(t *testing.T) {
	orig := config.Version
	t.Cleanup(func() { config.Version = orig })

	config.Version = "v0.18.0"
	if got := revision(); got != "v0.18.0" {
		t.Fatalf("revision() without vcs.revision = %q, want %q", got, "v0.18.0")
	}

	config.Version = ""
	if got := revision(); got != "unknown" {
		t.Fatalf("revision() with empty config.Version = %q, want %q", got, "unknown")
	}
}

func TestRevisionFromBuildInfo(t *testing.T) {
	tests := []struct {
		name    string
		info    *debug.BuildInfo
		ok      bool
		version string
		want    string
	}{
		{
			name: "vcs revision clean",
			info: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "b84707ca12345678"},
					{Key: "vcs.modified", Value: "false"},
				},
			},
			ok:      true,
			version: "0.1.0-dev",
			want:    "b84707c",
		},
		{
			name: "vcs revision dirty",
			info: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "b84707ca12345678"},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			ok:      true,
			version: "v0.18.0",
			want:    "b84707c-dirty",
		},
		{
			name:    "buildvcs false falls back to config version",
			info:    &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "-compiler", Value: "gc"}}},
			ok:      true,
			version: "v0.18.0",
			want:    "v0.18.0",
		},
		{
			name:    "no build info falls back to config version",
			info:    nil,
			ok:      false,
			version: "v0.18.0",
			want:    "v0.18.0",
		},
		{
			name:    "no vcs and empty version returns unknown",
			info:    &debug.BuildInfo{},
			ok:      true,
			version: "   ",
			want:    "unknown",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := revisionFrom(tc.info, tc.ok, tc.version); got != tc.want {
				t.Fatalf("revisionFrom() = %q, want %q", got, tc.want)
			}
		})
	}
}

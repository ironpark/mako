package main

import (
	"runtime/debug"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
)

func TestRevisionOf(t *testing.T) {
	vcs := func(kv ...string) *debug.BuildInfo {
		info := &debug.BuildInfo{}
		for i := 0; i+1 < len(kv); i += 2 {
			info.Settings = append(info.Settings, debug.BuildSetting{Key: kv[i], Value: kv[i+1]})
		}
		return info
	}
	for _, c := range []struct {
		name    string
		info    *debug.BuildInfo
		version string
		want    string
	}{
		{"commit", vcs("vcs.revision", "0123456789abcdef", "vcs.modified", "false"), "0.18.0", "0123456"},
		{"dirty commit", vcs("vcs.revision", "0123456789abcdef", "vcs.modified", "true"), "0.18.0", "0123456-dirty"},
		{"release built without vcs", vcs("-buildmode", "exe"), "0.18.0", "0.18.0"},
		{"no build info", nil, "0.18.0", "0.18.0"},
		{"nothing at all", vcs(), "", "unknown"},
	} {
		if got := revisionOf(c.info, c.version); got != c.want {
			t.Errorf("%s: revisionOf = %q, want %q", c.name, got, c.want)
		}
	}
}

// A test binary records no vcs.revision, as a release built with
// -buildvcs=false does not: the stamped version stands for it.
func TestRevisionFallsBackToStampedVersion(t *testing.T) {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" {
				t.Skip("this test binary recorded a revision")
			}
		}
	}
	old := config.Version
	t.Cleanup(func() { config.Version = old })
	config.Version = "9.8.7"
	if got := revision(); got != "9.8.7" {
		t.Fatalf("revision() = %q, want the stamped version", got)
	}
}

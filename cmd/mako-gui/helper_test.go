package main

import (
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestHelperArgsMatchDaemon(t *testing.T) {
	got := slices.Sorted(slices.Values(protocol.HelperArgs()))
	want := slices.Sorted(slices.Values(daemon.HelperArgs()))
	if !slices.Equal(got, want) {
		t.Fatalf("protocol.HelperArgs() = %v, daemon.HelperArgs() = %v", got, want)
	}
}

func TestHelperMainIgnoresOtherArgs(t *testing.T) {
	for _, args := range [][]string{nil, {"-daemon", "x"}, {"render"}} {
		if helperMain(args) {
			t.Fatalf("helperMain(%q) = true", args)
		}
	}
}

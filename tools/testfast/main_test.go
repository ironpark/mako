package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseTestList(t *testing.T) {
	t.Parallel()

	raw := strings.Join([]string{
		"Testing helper started on port 1234",
		"TestAlpha",
		"  TestIndented  ",
		"FuzzParser",
		"ExampleUsage",
		"BenchmarkFast",
		"ok  \tgithub.com/ironpark/mako/pkg/foo\t0.01s",
		"",
	}, "\n")

	got := parseTestList(raw)
	want := []string{"TestAlpha", "TestIndented", "FuzzParser", "ExampleUsage"}
	if !slices.Equal(got, want) {
		t.Fatalf("parseTestList() = %v, want %v", got, want)
	}

	if empty := parseTestList("\n\n"); len(empty) != 0 {
		t.Fatalf("parseTestList(empty) = %v, want empty", empty)
	}
}

func TestParseEndedTimesLongLine(t *testing.T) {
	t.Parallel()

	// Exceed bufio.Scanner's default 64 KiB token limit to ensure timing lines
	// after huge logs are never dropped.
	hugeLog := strings.Repeat("x", 128*1024)
	out := strings.Join([]string{
		"=== RUN   TestOne",
		hugeLog,
		"    --- PASS: TestOne/sub (0.10s)",
		"--- PASS: TestOne (1.25s)",
		"--- FAIL: TestTwo (0.50s)",
	}, "\n")

	times := parseEndedTimes(out, 2*time.Second)
	if got := times["TestOne"]; got != 1250*time.Millisecond {
		t.Fatalf("TestOne = %v, want 1.25s", got)
	}
	if got := times["TestTwo"]; got != 500*time.Millisecond {
		t.Fatalf("TestTwo = %v, want 500ms", got)
	}
	if _, ok := times["TestOne/sub"]; ok {
		t.Fatalf("subtest should not be recorded as top-level timing: %v", times)
	}
	if got := times[setup]; got != 250*time.Millisecond {
		t.Fatalf("setup = %v, want 250ms", got)
	}
}

func TestSplitColdWarmAndRunArgLimit(t *testing.T) {
	t.Parallel()

	t.Run("zero_tests", func(t *testing.T) {
		p := &pkg{ImportPath: "example.com/empty"}
		if parts := p.split(nil, 8*time.Second, false); len(parts) != 0 {
			t.Fatalf("got %d parts for 0 tests, want 0", len(parts))
		}
	})

	t.Run("single_part_unfiltered_sets_allTests", func(t *testing.T) {
		p := &pkg{
			ImportPath: "example.com/small",
			tests:      []string{"TestA", "TestB", "TestC"},
		}
		parts := p.split(nil, 8*time.Second, false)
		if len(parts) != 1 {
			t.Fatalf("got %d parts, want 1", len(parts))
		}
		if !parts[0].allTests {
			t.Fatalf("expected allTests=true for single unfiltered part")
		}
	})

	t.Run("single_part_filtered_keeps_explicit_filter", func(t *testing.T) {
		p := &pkg{
			ImportPath: "example.com/small",
			tests:      []string{"TestA", "TestB"},
		}
		parts := p.split(nil, 8*time.Second, true)
		if len(parts) != 1 || parts[0].allTests {
			t.Fatalf("expected 1 part with allTests=false, got %+v", parts)
		}
	})

	t.Run("cold_cache_shards_large_package", func(t *testing.T) {
		tests := make([]string, 60)
		for i := range tests {
			tests[i] = fmt.Sprintf("TestCase%03d", i)
		}
		p := &pkg{ImportPath: "example.com/big", tests: tests}
		parts := p.split(nil, 6*time.Second, false)
		// 60 * 300ms = 18s -> 3 parts
		if len(parts) != 3 {
			t.Fatalf("got %d parts, want 3", len(parts))
		}
		var seen []string
		for _, pt := range parts {
			if pt.allTests {
				t.Fatalf("multi-part split must not set allTests")
			}
			seen = append(seen, pt.tests...)
		}
		slices.Sort(seen)
		if !slices.Equal(seen, tests) {
			t.Fatalf("split lost or duplicated tests")
		}
	})

	t.Run("caps_run_arg_bytes", func(t *testing.T) {
		// 2000 tests * ~40 bytes = ~80 KiB > maxRunArgBytes (32 KiB).
		tests := make([]string, 2000)
		for i := range tests {
			tests[i] = fmt.Sprintf("TestVeryLongDescriptiveNameForArgLimit_%04d", i)
		}
		p := &pkg{ImportPath: "example.com/huge", tests: tests}
		// Warm cache with tiny 1ms tests so duration alone would put everything in 1 part;
		// filtered=true forces -test.run so byte limit must split it.
		took := make(map[string]time.Duration, len(tests))
		for _, name := range tests {
			took[name] = time.Millisecond
		}
		parts := p.split(took, 10*time.Second, true)
		if len(parts) < 3 {
			t.Fatalf("expected >= 3 parts to satisfy maxRunArgBytes, got %d", len(parts))
		}
		var seen []string
		for i, pt := range parts {
			if n := len(pt.runRegexp()); n > maxRunArgBytes+8 {
				t.Fatalf("part %d runRegexp length %d exceeds cap %d", i, n, maxRunArgBytes)
			}
			seen = append(seen, pt.tests...)
		}
		slices.Sort(seen)
		slices.Sort(tests)
		if !slices.Equal(seen, tests) {
			t.Fatalf("byte-capped split lost or duplicated tests")
		}
	})
}

func TestWriteAndAppendSummary(t *testing.T) {
	t.Parallel()

	o := options{slowest: 2, title: "test-daemon"}
	stats := runStats{
		ok:         false,
		packages:   7,
		parts:      12,
		elapsed:    42500 * time.Millisecond,
		built:      5100 * time.Millisecond,
		failedPkgs: []string{"github.com/ironpark/mako/internal/app/daemon"},
		modPrefix:  "github.com/ironpark/mako",
		results: map[string]map[string]time.Duration{
			"github.com/ironpark/mako/internal/app/daemon": {
				setup:      200 * time.Millisecond,
				"TestSlow": 9500 * time.Millisecond,
				"TestFast": 100 * time.Millisecond,
				"TestMid":  3200 * time.Millisecond,
			},
		},
	}

	var buf bytes.Buffer
	if err := writeSummary(&buf, o, stats); err != nil {
		t.Fatalf("writeSummary: %v", err)
	}
	got := buf.String()
	for _, want := range []string{
		"### test-daemon",
		"`FAIL` — 7 packages in 12 parts, 42.5s (5.1s building)",
		"- `internal/app/daemon`",
		"| 9.50 | `internal/app/daemon` | `TestSlow` |",
		"| 3.20 | `internal/app/daemon` | `TestMid` |",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "TestFast") {
		t.Fatalf("summary exceeded slowest=2 limit:\n%s", got)
	}

	summaryPath := filepath.Join(t.TempDir(), "summary.md")
	if err := os.WriteFile(summaryPath, []byte("existing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := appendSummary(summaryPath, o, stats); err != nil {
		t.Fatalf("appendSummary: %v", err)
	}
	data, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), "existing\n### test-daemon") {
		t.Fatalf("appendSummary did not preserve existing content:\n%s", string(data))
	}
}

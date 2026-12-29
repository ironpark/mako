package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestApplyPackagePlan(t *testing.T) {
	t.Parallel()

	discovered := []string{"TestAlpha", "TestBeta", "TestGamma"}

	t.Run("nil_or_non_impact_runs_all", func(t *testing.T) {
		mode, sel, filtered, warn := applyPackagePlan(nil, "pkg/a", discovered)
		if mode != "all" || filtered || warn != "" || !slices.Equal(sel, discovered) {
			t.Fatalf("got (%q, %v, %v, %q)", mode, sel, filtered, warn)
		}
		shadow := &Plan{SchemaVersion: planSchemaVersion, Mode: "shadow"}
		mode, sel, filtered, warn = applyPackagePlan(shadow, "pkg/a", discovered)
		if mode != "all" || filtered || warn != "" || !slices.Equal(sel, discovered) {
			t.Fatalf("shadow got (%q, %v, %v, %q)", mode, sel, filtered, warn)
		}
	})

	t.Run("select_valid_sets_filtered_true", func(t *testing.T) {
		plan := &Plan{
			SchemaVersion: planSchemaVersion,
			Mode:          "impact",
			Packages: map[string]PackagePlan{
				"pkg/a": {Mode: "select", Tests: []string{"TestGamma", "TestAlpha"}},
			},
		}
		mode, sel, filtered, warn := applyPackagePlan(plan, "pkg/a", discovered)
		if mode != "select" || !filtered || warn != "" {
			t.Fatalf("got (%q, %v, %v, %q)", mode, sel, filtered, warn)
		}
		want := []string{"TestAlpha", "TestGamma"}
		if !slices.Equal(sel, want) {
			t.Fatalf("selected = %v, want %v", sel, want)
		}
		// Ensure split preserves explicit -test.run even for a single tiny part.
		p := &pkg{ImportPath: "pkg/a", tests: sel, filtered: filtered}
		parts := p.split(nil, 8*time.Second, p.filtered)
		if len(parts) != 1 || parts[0].allTests {
			t.Fatalf("expected 1 filtered part with allTests=false, got %+v", parts)
		}
		if got := parts[0].runRegexp(); got != "^(TestAlpha|TestGamma)$" {
			t.Fatalf("runRegexp() = %q", got)
		}
	})

	t.Run("build_only_runs_zero_tests", func(t *testing.T) {
		plan := &Plan{
			SchemaVersion: planSchemaVersion,
			Mode:          "impact",
			Packages: map[string]PackagePlan{
				"pkg/a": {Mode: "build_only"},
			},
		}
		mode, sel, filtered, warn := applyPackagePlan(plan, "pkg/a", discovered)
		if mode != "build_only" || len(sel) != 0 || filtered || warn != "" {
			t.Fatalf("got (%q, %v, %v, %q)", mode, sel, filtered, warn)
		}
	})

	wideningCases := []struct {
		name string
		pkgs map[string]PackagePlan
	}{
		{"missing_package", map[string]PackagePlan{"pkg/other": {Mode: "all"}}},
		{"unknown_mode", map[string]PackagePlan{"pkg/a": {Mode: "skip"}}},
		{"empty_select", map[string]PackagePlan{"pkg/a": {Mode: "select"}}},
		{"empty_name", map[string]PackagePlan{"pkg/a": {Mode: "select", Tests: []string{""}}}},
		{"duplicate_name", map[string]PackagePlan{"pkg/a": {Mode: "select", Tests: []string{"TestAlpha", "TestAlpha"}}}},
		{"unknown_test", map[string]PackagePlan{"pkg/a": {Mode: "select", Tests: []string{"TestAlpha", "TestMissing"}}}},
	}
	for _, tc := range wideningCases {
		t.Run("widen_"+tc.name, func(t *testing.T) {
			plan := &Plan{SchemaVersion: planSchemaVersion, Mode: "impact", Packages: tc.pkgs}
			mode, sel, filtered, warn := applyPackagePlan(plan, "pkg/a", discovered)
			if mode != "all" || filtered || warn == "" || !slices.Equal(sel, discovered) {
				t.Fatalf("%s: expected fail-open to all with warning, got (%q, %v, %v, %q)", tc.name, mode, sel, filtered, warn)
			}
		})
	}
}

func TestLoadPlanValidation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	valid := write("valid.json", `{"schema_version":2,"mode":"impact","packages":{"pkg/a":{"mode":"select","tests":["TestA"]}}}`)
	if _, err := loadPlan(valid); err != nil {
		t.Fatalf("loadPlan(valid) failed: %v", err)
	}
	for name, body := range map[string]string{
		"bad_json":    `{`,
		"bad_version": `{"schema_version":1,"mode":"full"}`,
		"bad_mode":    `{"schema_version":2,"mode":"bogus"}`,
		"empty_pkgs":  `{"schema_version":2,"mode":"impact","packages":{}}`,
	} {
		if _, err := loadPlan(write(name+".json", body)); err == nil {
			t.Fatalf("loadPlan(%s) unexpectedly succeeded", name)
		}
	}
}

func TestParseTestOutputEvents(t *testing.T) {
	t.Parallel()

	out := strings.Join([]string{
		"=== RUN   TestOne",
		"    --- SKIP: TestOne/sub_skip (0.01s)",
		"    --- FAIL: TestOne/sub_fail (0.05s)",
		"--- FAIL: TestOne (0.20s)",
		"--- SKIP: TestSkipped (0.00s)",
		"--- PASS: TestOk (0.30s)",
	}, "\n")

	times, events := parseTestOutput("example.com/pkg", out, time.Second, errors.New("exit status 1"))
	if times["TestOne"] != 200*time.Millisecond || times["TestOk"] != 300*time.Millisecond {
		t.Fatalf("unexpected times: %v", times)
	}
	if _, ok := times["TestSkipped"]; ok {
		t.Fatalf("skipped test should not pollute timing cache: %v", times)
	}
	if len(events) != 5 {
		t.Fatalf("got %d events, want 5: %+v", len(events), events)
	}
	if events[0].Parent != "TestOne" || events[0].Status != "skip" {
		t.Fatalf("unexpected subtest skip event: %+v", events[0])
	}
	if events[1].Parent != "TestOne" || events[1].Status != "fail" {
		t.Fatalf("unexpected subtest fail event: %+v", events[1])
	}
	if events[3].Test != "TestSkipped" || events[3].Status != "skip" {
		t.Fatalf("unexpected top-level skip event: %+v", events[3])
	}

	_, timeoutEvents := parseTestOutput("example.com/pkg", "panic: test timed out after 10m0s\n", time.Second, errors.New("exit status 2"))
	if len(timeoutEvents) != 1 || timeoutEvents[0].Status != "timeout" {
		t.Fatalf("expected timeout event, got %+v", timeoutEvents)
	}

	_, panicEvents := parseTestOutput("example.com/pkg", "panic: boom\n", time.Second, errors.New("exit status 2"))
	if len(panicEvents) != 1 || panicEvents[0].Status != "panic" {
		t.Fatalf("expected panic event, got %+v", panicEvents)
	}

	_, noEvents := parseTestOutput("example.com/pkg", "fatal startup failure\n", time.Second, errors.New("exit status 1"))
	if len(noEvents) != 1 || noEvents[0].Status != "no_event" {
		t.Fatalf("expected no_event, got %+v", noEvents)
	}
}

func FuzzParseTestOutput(f *testing.F) {
	f.Add("--- PASS: TestFoo (0.01s)\n    --- SKIP: TestFoo/bar (0.00s)\n")
	f.Add("panic: test timed out after 1s\n")
	f.Add("random noise\n--- FAIL: TestX (1.23s)\n")
	f.Add("--- SKIP: / (0.00s)\n")
	f.Fuzz(func(t *testing.T, out string) {
		times, events := parseTestOutput("example.com/fuzz", out, 500*time.Millisecond, nil)
		if times[setup] < 0 {
			t.Fatalf("negative setup duration: %v", times[setup])
		}
		for _, ev := range events {
			if ev.Package != "example.com/fuzz" || ev.Status == "" {
				t.Fatalf("invalid event: %+v", ev)
			}
			if ev.Test != "" && ev.Parent == "" {
				t.Fatalf("missing parent for test event: %+v", ev)
			}
		}
	})
}

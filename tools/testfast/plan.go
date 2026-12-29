package main

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const planSchemaVersion = 2

// Plan describes how testfast should run or compile each package.
type Plan struct {
	SchemaVersion  int                    `json:"schema_version"`
	Mode           string                 `json:"mode"` // "impact" | "full" | "shadow"
	FallbackReason string                 `json:"fallback_reason,omitempty"`
	Packages       map[string]PackagePlan `json:"packages"`
}

// PackagePlan controls execution of a single Go package.
type PackagePlan struct {
	Mode   string   `json:"mode"` // "all" | "select" | "build_only"
	Tests  []string `json:"tests,omitempty"`
	Reason string   `json:"reason,omitempty"`
}

// TestEvent is a structured per-test or package-level execution record written
// when -events is configured (used by shadow evaluation and miss detection).
type TestEvent struct {
	Package    string  `json:"package"`
	Test       string  `json:"test,omitempty"`
	Parent     string  `json:"parent,omitempty"`
	Status     string  `json:"status"` // pass | fail | skip | build_fail | panic | timeout | no_event
	DurationMs float64 `json:"duration_ms,omitempty"`
	Detail     string  `json:"detail,omitempty"`
}

func loadPlan(path string) (*Plan, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read plan: %w", err)
	}
	var p Plan
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("decode plan: %w", err)
	}
	if p.SchemaVersion != planSchemaVersion {
		return nil, fmt.Errorf("unsupported plan schema_version %d (want %d)", p.SchemaVersion, planSchemaVersion)
	}
	switch p.Mode {
	case "impact", "full", "shadow":
	default:
		return nil, fmt.Errorf("unknown plan mode %q", p.Mode)
	}
	if p.Mode == "impact" && len(p.Packages) == 0 {
		return nil, fmt.Errorf("impact plan has empty packages map")
	}
	return &p, nil
}

// applyPackagePlan validates a package's plan entry against the actual tests
// discovered in the compiled test binary. Any unknown test, duplicate test,
// malformed mode, missing package entry, or unexpected empty intersection
// widens safely back to running the full package.
func applyPackagePlan(plan *Plan, importPath string, discovered []string) (mode string, selected []string, filtered bool, warning string) {
	if plan == nil || plan.Mode != "impact" {
		return "all", discovered, false, ""
	}
	pp, ok := plan.Packages[importPath]
	if !ok {
		return "all", discovered, false, fmt.Sprintf("package %s missing from impact plan; widening to all", importPath)
	}
	switch pp.Mode {
	case "all":
		return "all", discovered, false, ""
	case "build_only":
		return "build_only", nil, false, ""
	case "select":
		if len(pp.Tests) == 0 {
			return "all", discovered, false, fmt.Sprintf("package %s select plan has no tests; widening to all", importPath)
		}
		available := make(map[string]struct{}, len(discovered))
		for _, t := range discovered {
			available[t] = struct{}{}
		}
		seen := make(map[string]struct{}, len(pp.Tests))
		out := make([]string, 0, len(pp.Tests))
		for _, name := range pp.Tests {
			if name == "" {
				return "all", discovered, false, fmt.Sprintf("package %s select plan contains empty test name; widening to all", importPath)
			}
			if _, dup := seen[name]; dup {
				return "all", discovered, false, fmt.Sprintf("package %s select plan has duplicate test %q; widening to all", importPath, name)
			}
			seen[name] = struct{}{}
			if _, ok := available[name]; !ok {
				return "all", discovered, false, fmt.Sprintf("package %s planned test %q not found in binary inventory; widening to all", importPath, name)
			}
			out = append(out, name)
		}
		if len(out) == 0 {
			return "all", discovered, false, fmt.Sprintf("package %s select intersection is empty; widening to all", importPath)
		}
		slices.Sort(out)
		return "select", out, true, ""
	default:
		return "all", discovered, false, fmt.Sprintf("package %s has unknown plan mode %q; widening to all", importPath, pp.Mode)
	}
}

var resultLine = regexp.MustCompile(`^(\s*)--- (PASS|FAIL|SKIP): ([^\s/]\S*) \((\d+\.\d+)s\)`)

func topLevelParent(name string) string {
	if i := strings.IndexByte(name, '/'); i > 0 {
		return name[:i]
	}
	return name
}

// parseTestOutput parses Go test -v output into top-level timings (for
// testfast's timing cache) and structured events covering pass, fail, skip,
// subtests (with parent normalization), panics, timeouts, and missing events.
func parseTestOutput(importPath, out string, wall time.Duration, execErr error) (map[string]time.Duration, []TestEvent) {
	times := map[string]time.Duration{}
	rest := wall
	var events []TestEvent
	hasPanic := false
	hasTimeout := false
	sawTopLevel := false

	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "panic:") || strings.Contains(line, "fatal error:") {
			hasPanic = true
		}
		if strings.HasPrefix(line, "panic: test timed out after ") {
			hasTimeout = true
		}
		m := resultLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		indent, verdict, name, secsStr := m[1], m[2], m[3], m[4]
		secs, _ := strconv.ParseFloat(secsStr, 64)
		d := time.Duration(secs * float64(time.Second))
		status := strings.ToLower(verdict)
		parent := topLevelParent(name)
		events = append(events, TestEvent{
			Package:    importPath,
			Test:       name,
			Parent:     parent,
			Status:     status,
			DurationMs: secs * 1000,
		})
		if indent == "" {
			sawTopLevel = true
			if status == "pass" || status == "fail" {
				times[name] = d
				rest -= d
			}
		}
	}
	times[setup] = max(rest, 0)

	if execErr != nil {
		switch {
		case hasTimeout:
			events = append(events, TestEvent{
				Package: importPath,
				Status:  "timeout",
				Detail:  execErr.Error(),
			})
		case hasPanic:
			events = append(events, TestEvent{
				Package: importPath,
				Status:  "panic",
				Detail:  execErr.Error(),
			})
		case !sawTopLevel:
			events = append(events, TestEvent{
				Package: importPath,
				Status:  "no_event",
				Detail:  execErr.Error(),
			})
		}
	}
	return times, events
}

func writeEventsJSONL(path string, events []TestEvent) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	for _, ev := range events {
		if err := enc.Encode(ev); err != nil {
			_ = f.Close()
			return err
		}
	}
	return f.Close()
}

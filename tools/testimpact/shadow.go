package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"slices"
)

// shadowEvent matches tools/testfast's -events JSONL schema.
type shadowEvent struct {
	Package    string  `json:"package"`
	Test       string  `json:"test,omitempty"`
	Parent     string  `json:"parent,omitempty"`
	Status     string  `json:"status"`
	DurationMs float64 `json:"duration_ms,omitempty"`
	Detail     string  `json:"detail,omitempty"`
}

// ShadowReport summarizes miss detection between actual full test results and a TIA plan.
type ShadowReport struct {
	TotalFailures  int           `json:"total_failures"`
	CaughtFailures int           `json:"caught_failures"`
	MissedFailures []shadowEvent `json:"missed_failures,omitempty"`
}

func runShadowCmd(args []string) error {
	fs := flag.NewFlagSet("shadow", flag.ContinueOnError)
	planPath := fs.String("plan", "", "path to plan.json")
	eventsPath := fs.String("events", "", "path to testfast -events JSONL")
	failOnMiss := fs.Bool("fail-on-miss", false, "exit non-zero if any failure was missed by the plan")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *planPath == "" || *eventsPath == "" {
		return fmt.Errorf("shadow requires -plan and -events")
	}

	plan, err := readPlanJSON(*planPath)
	if err != nil {
		return fmt.Errorf("read plan: %w", err)
	}
	events, err := readShadowEvents(*eventsPath)
	if err != nil {
		return fmt.Errorf("read events: %w", err)
	}
	rep := evaluateShadow(plan, events)
	out, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(out))
	if *failOnMiss && len(rep.MissedFailures) > 0 {
		return fmt.Errorf("shadow evaluation detected %d missed failure(s)", len(rep.MissedFailures))
	}
	return nil
}

func readShadowEvents(path string) ([]shadowEvent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var events []shadowEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var ev shadowEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			return nil, fmt.Errorf("decode event line: %w", err)
		}
		events = append(events, ev)
	}
	return events, sc.Err()
}

func evaluateShadow(plan *Plan, events []shadowEvent) ShadowReport {
	var rep ShadowReport
	for _, ev := range events {
		switch ev.Status {
		case "fail", "build_fail", "panic", "timeout", "no_event":
		default:
			continue
		}
		// Avoid double-counting subtest failures when top-level failure is also emitted.
		if ev.Status == "fail" && ev.Test != "" && ev.Parent != "" && ev.Test != ev.Parent {
			continue
		}
		rep.TotalFailures++
		if isFailureCoveredByPlan(plan, ev) {
			rep.CaughtFailures++
		} else {
			rep.MissedFailures = append(rep.MissedFailures, ev)
		}
	}
	return rep
}

func isFailureCoveredByPlan(plan *Plan, ev shadowEvent) bool {
	if plan == nil || plan.Mode == "full" {
		return true
	}
	pp, ok := plan.Packages[ev.Package]
	if !ok {
		// testfast widens missing packages to all.
		return true
	}
	switch pp.Mode {
	case "all":
		return true
	case "build_only":
		return ev.Status == "build_fail"
	case "select":
		if ev.Status == "build_fail" {
			return true
		}
		if ev.Parent != "" {
			return slices.Contains(pp.Tests, ev.Parent)
		}
		// Package-level panic/timeout/no_event without a specific test name is only
		// conservatively considered caught if the whole package ran (all).
		return false
	default:
		return true
	}
}

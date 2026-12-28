package detect

import (
	"fmt"
	"sync"
	"testing"
)

// Of the rules that match, the one of highest priority says; a gate
// holds when each of its parts does.
func TestTheRuleOfHighestPrioritySays(t *testing.T) {
	rules := MustCompile([]Rule{
		{ID: "prompt", State: Idle, Priority: 10, Region: Whole, Lines: []string{`^> `}},
		{ID: "dialog", State: Blocked, Priority: 20, Region: Whole,
			Contains: []string{"PROCEED?"},
			Any:      []Gate{{Contains: []string{"1. yes"}}, {Contains: []string{"y/n"}}},
			Not:      []Gate{{Contains: []string{"cancelled"}}}},
		{ID: "spinner", State: Working, Priority: 30, Region: Title, Regex: []string{`^⠋`}},
	})
	for _, c := range []struct {
		in   Input
		want string
	}{
		{Input{Screen: "hello\n> "}, "prompt"},
		{Input{Screen: "Proceed?\n 1. Yes\n 2. No\n> "}, "dialog"},
		{Input{Screen: "Proceed?\n> "}, "prompt"},               // no choice
		{Input{Screen: "Proceed? y/n cancelled\n> "}, "prompt"}, // ruled out
		{Input{Screen: "Proceed? y/n\n> ", Title: "⠋ claude"}, "spinner"},
		{Input{Screen: "nothing"}, ""},
	} {
		if got := rules.Detect(c.in); got.ID != c.want {
			t.Errorf("%q: rule %q, want %q", c.in.Screen, got.ID, c.want)
		}
	}
}

func TestRegions(t *testing.T) {
	screen := "reply\n\n────────\n❯ write\n────────\n  ? for shortcuts\n\n"
	in := Input{Screen: screen}
	for _, c := range []struct {
		name, got, want string
	}{
		{"bottom", Bottom(2)(Input{Screen: "a\nb\n\nc\n"}), "b\n\nc\n"},
		{"top", Top(2)(Input{Screen: "\na\n\nb\nc"}), "\na\n\nb"},
		{"after rule", AfterRule(in), "  ? for shortcuts\n\n"},
		{"prompt box", PromptBox(in), "❯ write"},
		{"above prompt box", LastAbovePromptBox(in), "reply"},
		{"no prompt box", PromptBox(Input{Screen: "a\n────\nb"}), ""},
		{"empty bottom", Bottom(2)(Input{Screen: ""}), ""},
		{"blank bottom", Bottom(2)(Input{Screen: " \n\t\n"}), ""},
		{"empty top", Top(2)(Input{Screen: ""}), ""},
		{"blank top", Top(2)(Input{Screen: " \n\t\n"}), ""},
		{"after rule at end", AfterRule(Input{Screen: "a\n────"}), ""},
		{"after rule trailing nl", AfterRule(Input{Screen: "a\n────\n"}), ""},
		{"adjacent prompt rules", PromptBox(Input{Screen: "────\n────"}), ""},
		{"blank prompt box", PromptBox(Input{Screen: "────\n\n────"}), ""},
		{"multiline prompt box", PromptBox(Input{Screen: "────\na\nb\n────"}), "a\nb"},
		{"above prompt box at start", LastAbovePromptBox(Input{Screen: "────\nhi\n────"}), ""},
		{"above prompt box no rules", LastAbovePromptBox(Input{Screen: "first\nsecond\n\n"}), "second"},
	} {
		if c.got != c.want {
			t.Errorf("%s: %q, want %q", c.name, c.got, c.want)
		}
	}
	if !horizontalRule("─── title ") || horizontalRule("── title") || horizontalRule("text ───") {
		t.Error("horizontal rules")
	}

	// Region extractors must slice in.Screen directly without allocating.
	bottom3 := Bottom(3)
	top3 := Top(3)
	for _, tc := range []struct {
		name string
		fn   Region
	}{
		{"Bottom", bottom3},
		{"Top", top3},
		{"AfterRule", AfterRule},
		{"PromptBox", PromptBox},
		{"LastAbovePromptBox", LastAbovePromptBox},
	} {
		if allocs := testing.AllocsPerRun(50, func() { _ = tc.fn(in) }); allocs != 0 {
			t.Errorf("%s allocated %v times, want 0", tc.name, allocs)
		}
	}
}

func TestARulesPatternMustCompile(t *testing.T) {
	if _, err := compile([]Rule{{ID: "bad", Region: Whole, Any: []Gate{{Regex: []string{`(?!x)`}}}}}); err == nil {
		t.Error("a pattern Go cannot read compiled")
	}
	if _, err := compile([]Rule{{ID: "nowhere"}}); err == nil {
		t.Error("a rule with no region compiled")
	}
}

func TestCompiledRegexAndCursorSharing(t *testing.T) {
	const (
		patLine = `(?i)^\s*❯?\s*1\.\s*yes\b`
		patSpin = `^[\x{2800}-\x{28FF}] `
	)
	r1 := MustCompile([]Rule{
		{ID: "a", State: Working, Priority: 20, Region: Title, Regex: []string{patSpin}},
		{ID: "b", State: Blocked, Priority: 10, Region: Whole, Any: []Gate{{Lines: []string{patLine}}}},
	})
	r2 := MustCompile([]Rule{
		{ID: "a2", State: Working, Priority: 20, Region: Title, Regex: []string{patSpin}},
		{ID: "b2", State: Blocked, Priority: 10, Region: Whole, Lines: []string{patLine}},
	})

	if r1.rules[0].gate.regex[0] != r2.rules[0].gate.regex[0] {
		t.Fatal("expected identical Regex pattern across Rules to share *regexp.Regexp")
	}
	if r1.rules[1].gate.any[0].lines[0] != r2.rules[1].gate.lines[0] {
		t.Fatal("expected identical Lines pattern across nested gates and Rules to share *regexp.Regexp")
	}

	// Single-pattern compileRes on a warm cache must not allocate.
	one := []string{patSpin}
	if allocs := testing.AllocsPerRun(100, func() {
		res, err := compileRes(one)
		if err != nil || len(res) != 1 {
			t.Fatalf("compileRes(%v) = (%v, %v)", one, res, err)
		}
	}); allocs != 0 {
		t.Errorf("compileRes(single cached pattern) allocated %v times, want 0", allocs)
	}

	// Invalid patterns must never be cached.
	for range 2 {
		if _, err := compileRegexp(`(?!invalid)`); err == nil {
			t.Fatal("expected invalid pattern to return error")
		}
	}

	// WithCursors shares compiled cursors and does not mutate the receiver.
	base := MustCompile([]Rule{{ID: "prompt", State: Idle, Region: Whole, Lines: []string{`^> `}}})
	c1 := base.WithCursors(">")
	c2 := base.WithCursors(">")
	if base.cursors != nil {
		t.Fatal("WithCursors mutated receiver cursors")
	}
	if c1.cursors == nil || c1.cursors != c2.cursors {
		t.Fatal("expected WithCursors with same glyphs to share *cursors")
	}
	if cDef := base.WithCursors(""); cDef.cursors != defaultCursors {
		t.Fatal("expected WithCursors(\"\") to reuse defaultCursors")
	}
	if cNil := (*Rules)(nil).WithCursors(">"); cNil.cursors != c1.cursors {
		t.Fatal("expected nil Rules WithCursors to return shared cursors")
	}
}

func TestDetectInputImmutabilityAndZeroAllocRegexRules(t *testing.T) {
	inputRules := []Rule{
		{
			ID: "prompt", State: Idle, Priority: 10, Region: Whole,
			Contains: []string{"READY"},
			Not:      []Gate{{Contains: []string{"BUSY"}}},
		},
		{
			ID: "spinner", State: Working, Priority: 20, Region: Bottom(2),
			Lines: []string{`^\s*⠋\s+\S`},
		},
	}
	compiled := MustCompile(inputRules)

	// Mutating the caller's slices after MustCompile must not affect compiled rules.
	inputRules[0].Contains[0] = "MUTATED"
	inputRules[0].Not[0].Contains[0] = "MUTATED"
	inputRules[1].Lines[0] = "MUTATED"
	inputRules[0], inputRules[1] = Rule{}, Rule{}

	if got := compiled.Detect(Input{Screen: "System Ready\n"}); got.ID != "prompt" {
		t.Fatalf("after input mutation: got %q, want prompt", got.ID)
	}
	if got := compiled.Detect(Input{Screen: "System Ready Busy\n"}); got.ID != "" {
		t.Fatalf("Not gate after input mutation: got %q, want none", got.ID)
	}
	if got := compiled.Detect(Input{Screen: "Header\n⠋ Working\n"}); got.ID != "spinner" {
		t.Fatalf("Lines gate after input mutation: got %q, want spinner", got.ID)
	}
	if got := (*Rules)(nil).Detect(Input{Screen: "anything"}); got.ID != "" {
		t.Fatalf("nil Rules.Detect = %q, want empty", got.ID)
	}

	// Regex/Lines-only rules must not allocate via unconditional strings.ToLower
	// even when every rule runs against mixed-case Title, Whole, and Bottom regions.
	regexOnly := MustCompile([]Rule{
		{ID: "title", State: Working, Priority: 30, Region: Title, Regex: []string{`^⠋ `}},
		{ID: "whole", State: Blocked, Priority: 20, Region: Whole, Regex: []string{`(?m)^CONFIRM NOW$`}},
		{ID: "bottom", State: Idle, Priority: 10, Region: Bottom(3), Lines: []string{`^\s*❯\s*$`}},
	})
	noMatch := Input{Screen: "UPPERCASE OUTPUT LINE 1\nUPPERCASE OUTPUT LINE 2\nWAITING", Title: "IDLE TITLE"}
	if got := regexOnly.Detect(noMatch); got.ID != "" {
		t.Fatalf("regexOnly.Detect(noMatch) = %q, want empty", got.ID)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if got := regexOnly.Detect(noMatch); got.ID != "" {
			t.Fatalf("regexOnly.Detect(noMatch) = %q, want empty", got.ID)
		}
	}); allocs != 0 {
		t.Errorf("regexOnly.Detect(noMatch) allocated %v times, want 0", allocs)
	}

	// Multiple Whole-screen Contains rules must reuse a single strings.ToLower.
	multiWhole := MustCompile([]Rule{
		{ID: "r1", State: Blocked, Priority: 30, Region: Whole, Contains: []string{"alpha"}},
		{ID: "r2", State: Blocked, Priority: 20, Region: Whole, Contains: []string{"beta"}},
		{ID: "r3", State: Blocked, Priority: 10, Region: Whole, Contains: []string{"gamma"}},
	})
	wholeIn := Input{Screen: "UPPERCASE SCREEN WITH GAMMA MATCH"}
	if got := multiWhole.Detect(wholeIn); got.ID != "r3" {
		t.Fatalf("multiWhole.Detect = %q, want r3", got.ID)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if got := multiWhole.Detect(wholeIn); got.ID != "r3" {
			t.Fatalf("multiWhole.Detect = %q, want r3", got.ID)
		}
	}); allocs != 1 {
		t.Errorf("multiWhole.Detect allocated %v times, want 1 (reused strings.ToLower)", allocs)
	}
}

func TestCompileAndDetectConcurrent(t *testing.T) {
	base := MustCompile([]Rule{
		{ID: "spinner", State: Working, Priority: 30, Region: Title, Regex: []string{`^⠋`}},
		{
			ID: "dialog", State: Blocked, Priority: 20, Region: Whole,
			Contains: []string{"PROCEED?"},
			Any:      []Gate{{Lines: []string{`(?i)^\s*❯?\s*1\.\s*yes\b`}}, {Contains: []string{"y/n"}}},
			Not:      []Gate{{Contains: []string{"cancelled"}}},
		},
		{ID: "prompt", State: Idle, Priority: 10, Region: Bottom(3), Lines: []string{`^\s*>\s*$`}},
	})

	const goroutines = 16
	const iters = 40
	var wg sync.WaitGroup
	errs := make(chan string, goroutines)

	for g := range goroutines {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uniquePat := fmt.Sprintf(`^worker-%d-\d+$`, id)
			for i := range iters {
				r := MustCompile([]Rule{
					{ID: "spinner", State: Working, Priority: 30, Region: Title, Regex: []string{`^⠋`}},
					{ID: "worker", State: Working, Priority: 25, Region: Whole, Lines: []string{uniquePat}},
					{ID: "prompt", State: Idle, Priority: 10, Region: Bottom(3), Lines: []string{`^\s*>\s*$`}},
				})
				derived := base.WithCursors(">")
				if got := r.Detect(Input{Screen: fmt.Sprintf("worker-%d-%d", id, i)}); got.ID != "worker" {
					errs <- fmt.Sprintf("worker %d iter %d: got %q, want worker", id, i, got.ID)
					return
				}
				if got := derived.Detect(Input{Screen: "Proceed?\n❯ 1. Yes\n  2. No\n"}); got.ID != "dialog" {
					errs <- fmt.Sprintf("derived dialog: got %q, want dialog", got.ID)
					return
				}
				choice, ok := derived.ParseChoice("Proceed?\n> 1. Yes\n  2. No\n", 80)
				if !ok || len(choice.Options) != 2 || choice.Selected != 0 {
					errs <- fmt.Sprintf("derived ParseChoice = (%+v, %v)", choice, ok)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
}

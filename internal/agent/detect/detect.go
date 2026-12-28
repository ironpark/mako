// Package detect reads what an agent is doing from its screen: the text
// its terminal shows and the title it set, matched against rules its
// driver gives. Hooks say what an agent did when it ran them; the screen
// says what it shows now, a dialog no hook told of among it.
//
// The rules' shape, a state each with a priority, a region of the screen
// and gates of text and patterns, follows herdr's agent detection
// (github.com/herdrdev/herdr, Apache-2.0).
package detect

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/ironpark/ggrep/regexp"
)

// State is what a screen shows an agent doing.
type State uint8

const (
	Unknown State = iota // no rule matched
	Idle                 // at its prompt
	Working              // on a turn
	Blocked              // asking: a dialog, an approval, a question
)

func (s State) String() string {
	switch s {
	case Idle:
		return "idle"
	case Working:
		return "working"
	case Blocked:
		return "blocked"
	}
	return "unknown"
}

// Gate is what a region's text must hold for a rule to match. Every part
// given must hold: each of Contains, ignoring case; each of Regex; each of
// Lines on some line of its own; each of All; one of Any, when there are
// any; none of Not.
type Gate struct {
	Contains []string
	Regex    []string
	Lines    []string
	All      []Gate
	Any      []Gate
	Not      []Gate
}

// Rule is a state a screen shows when its region passes its gate. Of the
// rules that match, the one of highest priority says.
type Rule struct {
	ID       string
	State    State
	Priority int
	Region   Region
	// Suggests is a state the screen only suggests, as words a dialog
	// often has, rather than shows outright, as a prompt waiting, a dialog
	// or a spinner: it does not outweigh the hooks, and a turn's end it
	// suggests waits to be sure.
	Suggests bool
	// Hold is a screen that says nothing of the agent's state, as a
	// transcript viewer over it: what was read before stands.
	Hold bool
	Gate
}

// Input is what a screen shows: its text, row by row, and its title.
type Input struct {
	Screen string
	Title  string
}

// Rules are an agent's rules, compiled, highest priority first.
type Rules struct {
	rules   []compiled
	cursors *cursors // the cursors its agent's dialogs draw
}

// WithCursors returns a copy of r whose dialogs are read with cursors of
// glyphs as well as those most agents draw, as agy's ">".
func (r *Rules) WithCursors(glyphs string) *Rules {
	cur := cachedCursors("❯›" + glyphs)
	if r == nil {
		return &Rules{cursors: cur}
	}
	cp := *r
	cp.cursors = cur
	return &cp
}

// ParseChoice is ParseChoice of the dialog the agent's screen shows, with
// the cursors its dialogs draw.
func (r *Rules) ParseChoice(screen string, cols int) (Choice, bool) {
	if r == nil || r.cursors == nil {
		return ParseChoice(screen, cols)
	}
	return r.cursors.parse(screen, cols)
}

type compiled struct {
	Rule
	gate gate
}

type gate struct {
	contains      []string
	regex, lines  []*regexp.Regexp
	all, any, not []gate
}

// MustCompile compiles rules written in the program, panicking on a
// pattern Go cannot read.
func MustCompile(rules []Rule) *Rules {
	r, err := compile(rules)
	if err != nil {
		panic(err)
	}
	return r
}

type cachedRegexp struct {
	re     *regexp.Regexp
	single [1]*regexp.Regexp
}

// regexCache deduplicates compiled regular expressions across all Rules
// instances and sessions. Compiled ggrep/regexp.Regexp values are safe for
// concurrent matching (detect never calls mutating methods like Longest).
var regexCache struct {
	mu sync.RWMutex
	m  map[string]*cachedRegexp
}

func compileRegexpEntry(pattern string) (*cachedRegexp, error) {
	regexCache.mu.RLock()
	entry := regexCache.m[pattern]
	regexCache.mu.RUnlock()
	if entry != nil {
		return entry, nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	created := &cachedRegexp{re: re, single: [1]*regexp.Regexp{re}}
	regexCache.mu.Lock()
	if existing := regexCache.m[pattern]; existing != nil {
		regexCache.mu.Unlock()
		return existing, nil
	}
	if regexCache.m == nil {
		regexCache.m = make(map[string]*cachedRegexp)
	}
	regexCache.m[pattern] = created
	regexCache.mu.Unlock()
	return created, nil
}

func compileRegexp(pattern string) (*regexp.Regexp, error) {
	entry, err := compileRegexpEntry(pattern)
	if err != nil {
		return nil, err
	}
	return entry.re, nil
}

func mustCompileRegexp(pattern string) *regexp.Regexp {
	re, err := compileRegexp(pattern)
	if err != nil {
		panic(err)
	}
	return re
}

func compile(rules []Rule) (*Rules, error) {
	if len(rules) == 0 {
		return &Rules{}, nil
	}
	out := &Rules{rules: make([]compiled, 0, len(rules))}
	for _, r := range rules {
		if r.Region == nil {
			return nil, fmt.Errorf("detect: rule %s has no region", r.ID)
		}
		g, err := compileGate(r.Gate)
		if err != nil {
			return nil, fmt.Errorf("detect: rule %s: %w", r.ID, err)
		}
		out.rules = append(out.rules, compiled{Rule: r, gate: g})
	}
	// Of rules at the same priority, the first written says.
	slices.SortStableFunc(out.rules, func(a, b compiled) int { return cmp.Compare(b.Priority, a.Priority) })
	return out, nil
}

func compileGate(g Gate) (out gate, err error) {
	if len(g.Contains) > 0 {
		out.contains = make([]string, len(g.Contains))
		for i, c := range g.Contains {
			out.contains[i] = strings.ToLower(c)
		}
	}
	if out.regex, err = compileRes(g.Regex); err != nil {
		return out, err
	}
	if out.lines, err = compileRes(g.Lines); err != nil {
		return out, err
	}
	if out.all, err = compileGates(g.All); err != nil {
		return out, err
	}
	if out.any, err = compileGates(g.Any); err != nil {
		return out, err
	}
	out.not, err = compileGates(g.Not)
	return out, err
}

func compileRes(patterns []string) ([]*regexp.Regexp, error) {
	switch len(patterns) {
	case 0:
		return nil, nil
	case 1:
		entry, err := compileRegexpEntry(patterns[0])
		if err != nil {
			return nil, err
		}
		return entry.single[:1:1], nil
	}
	out := make([]*regexp.Regexp, len(patterns))
	for i, p := range patterns {
		re, err := compileRegexp(p)
		if err != nil {
			return nil, err
		}
		out[i] = re
	}
	return out, nil
}

func compileGates(gates []Gate) ([]gate, error) {
	if len(gates) == 0 {
		return nil, nil
	}
	out := make([]gate, len(gates))
	for i, g := range gates {
		c, err := compileGate(g)
		if err != nil {
			return nil, err
		}
		out[i] = c
	}
	return out, nil
}

// matchCtx lazily lowercases region text only when a gate actually checks
// Contains, reusing the result across rules inspecting the same region.
type matchCtx struct {
	screen     string
	screenLow  string
	screenDone bool
	last       string
	lastLow    string
	lastValid  bool
}

func (m *matchCtx) lower(text string) string {
	if text == "" {
		return ""
	}
	if text == m.screen {
		if !m.screenDone {
			m.screenLow = strings.ToLower(m.screen)
			m.screenDone = true
		}
		return m.screenLow
	}
	if m.lastValid && text == m.last {
		return m.lastLow
	}
	low := strings.ToLower(text)
	m.last = text
	m.lastLow = low
	m.lastValid = true
	return low
}

// Detect is the rule of highest priority in's screen matches; the zero
// Rule, Unknown, for none.
func (rs *Rules) Detect(in Input) Rule {
	if rs == nil {
		return Rule{}
	}
	in.Screen = strings.TrimRight(in.Screen, "\n")
	ctx := matchCtx{screen: in.Screen}
	for i := range rs.rules {
		r := &rs.rules[i]
		if text := r.Region(in); r.gate.match(text, &ctx) {
			return r.Rule
		}
	}
	return Rule{}
}

func (g *gate) match(text string, ctx *matchCtx) bool {
	if len(g.contains) > 0 {
		lower := ctx.lower(text)
		for _, c := range g.contains {
			if !strings.Contains(lower, c) {
				return false
			}
		}
	}
	for _, re := range g.regex {
		if !re.MatchString(text) {
			return false
		}
	}
	for _, re := range g.lines {
		if !anyLine(text, re) {
			return false
		}
	}
	for i := range g.all {
		if !g.all[i].match(text, ctx) {
			return false
		}
	}
	if len(g.any) > 0 {
		matched := false
		for i := range g.any {
			if g.any[i].match(text, ctx) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for i := range g.not {
		if g.not[i].match(text, ctx) {
			return false
		}
	}
	return true
}

func anyLine(text string, re *regexp.Regexp) bool {
	for line := range strings.Lines(text) {
		if re.MatchString(strings.TrimRight(line, "\r\n")) {
			return true
		}
	}
	return false
}

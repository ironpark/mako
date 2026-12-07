package spec

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestTypesAndFrontMatterValidation(t *testing.T) {
	wantTypes := []Type{String, Text, Integer, Number, Boolean, Select, File, Files, Branch, Agent, List}
	if !slices.Equal(Types, wantTypes) {
		t.Fatalf("Types = %v, want %v", Types, wantTypes)
	}
	for _, typ := range Types {
		if got, want := typ.HasOptions(), typ == Select; got != want {
			t.Errorf("%q.HasOptions() = %v, want %v", typ, got, want)
		}
		if got, want := typ.IsMulti(), typ == Files || typ == List; got != want {
			t.Errorf("%q.IsMulti() = %v, want %v", typ, got, want)
		}
	}

	// All 11 types parse cleanly.
	src := `---
description: All types test
agents: [claude, codex:fast]
tags: [" Review ", "GO", "review", "ci_cd", "v2-test"]
mode: workflow
args:
  - name: s
    type: string
    default: hello
  - name: txt
    type: text
    default: "line1\nline2"
  - name: n
    type: integer
    default: 42
  - name: r
    type: number
    default: 3.14
  - name: b
    type: boolean
    default: yes
  - name: sel
    options: [fast, full]
    default: FAST
  - name: f
    type: file
    default: "  main.go  "
  - name: br
    type: branch
    default: " main "
  - name: ag
    type: agent
    default: " claude:fast "
  - name: items
    type: list
    default: '["a,b", "c"]'
  - name: fs
    type: files
    default: "a.go, b.go"
    rest: true
---
Review {{f}} and {{fs}} on {{br}} with {{ag}}.
`
	m, err := ParseStatic("all-types", []byte(src))
	if err != nil {
		t.Fatalf("ParseStatic: %v", err)
	}
	if m.Mode != ModeWorkflow {
		t.Fatalf("Mode = %q, want %q", m.Mode, ModeWorkflow)
	}
	wantTags := []string{"review", "go", "ci_cd", "v2-test"}
	if !slices.Equal(m.Tags, wantTags) {
		t.Fatalf("Tags = %v, want %v", m.Tags, wantTags)
	}
	if got := m.ArgByName("sel").Type; got != Select {
		t.Fatalf("implicit options type = %q, want %q", got, Select)
	}
	if got := *m.ArgByName("sel").Default; got != "fast" {
		t.Fatalf("sel default = %q, want %q", got, "fast")
	}
	if got := *m.ArgByName("f").Default; got != "main.go" {
		t.Fatalf("file default = %q, want %q", got, "main.go")
	}
	if got := *m.ArgByName("br").Default; got != "main" {
		t.Fatalf("branch default = %q, want %q", got, "main")
	}
	if got := *m.ArgByName("ag").Default; got != "claude:fast" {
		t.Fatalf("agent default = %q, want %q", got, "claude:fast")
	}

	// Format round-trips losslessly, including multi-value defaults with commas.
	formatted := Format(m)
	m2, err := ParseStatic("all-types", formatted)
	if err != nil {
		t.Fatalf("round-trip ParseStatic: %v\n%s", err, formatted)
	}
	if m2.Mode != ModeWorkflow || !slices.Equal(m2.Tags, wantTags) {
		t.Fatalf("round-trip metadata mismatch: mode=%q tags=%v", m2.Mode, m2.Tags)
	}
	bound, err := m2.BindArgs("")
	if err != nil {
		t.Fatalf("round-trip BindArgs: %v", err)
	}
	if !reflect.DeepEqual(bound["items"], []string{"a,b", "c"}) {
		t.Fatalf("round-trip items default = %#v, want [a,b c]", bound["items"])
	}
	if !reflect.DeepEqual(bound["fs"], []string{"a.go", "b.go"}) {
		t.Fatalf("round-trip fs default = %#v, want [a.go b.go]", bound["fs"])
	}
}

func TestChoiceRemovedExactError(t *testing.T) {
	src := "---\nargs:\n  - name: tone\n    type: choice\n    options: [kind, blunt]\n---\nHi {{tone}}\n"
	_, err := ParseMetadata("legacy", []byte(src))
	want := `arg "tone": type "choice" was removed in Meta Prompts v2; use "select"`
	if err == nil || err.Error() != want {
		t.Fatalf("got err %v, want %q", err, want)
	}
}

func TestModeAndTagRejection(t *testing.T) {
	// Default mode is ModePrompt and Format omits it.
	m, err := ParseMetadata("plain", []byte("Hello {{agent}}\n"))
	if err != nil {
		t.Fatalf("ParseMetadata: %v", err)
	}
	if m.Mode != ModePrompt {
		t.Fatalf("default mode = %q, want %q", m.Mode, ModePrompt)
	}
	if strings.Contains(string(Format(m)), "mode:") {
		t.Fatalf("Format should omit default prompt mode:\n%s", Format(m))
	}

	cases := []struct {
		name string
		src  string
		want string
	}{
		{"unknown-mode", "---\nmode: batch\n---\nHi\n", "unknown mode"},
		{"empty-tag", "---\ntags: [\"   \"]\n---\nHi\n", "tag"},
		{"invalid-tag", "---\ntags: [bad tag]\n---\nHi\n", "tag"},
		{"leading-hyphen-tag", "---\ntags: [-bad]\n---\nHi\n", "tag"},
		{"long-tag", "---\ntags: [aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa]\n---\nHi\n", "tag"},
		{"too-many-tags", "---\ntags: [t1,t2,t3,t4,t5,t6,t7,t8,t9,t10,t11,t12,t13,t14,t15,t16,t17]\n---\nHi\n", "at most 16"},
		{"rest-non-last", "---\nargs:\n  - name: a\n    rest: true\n  - name: b\n---\nHi\n", "only the last"},
		{"rest-integer", "---\nargs:\n  - name: n\n    type: integer\n    rest: true\n---\nHi\n", "only string, text, files, or list"},
		{"rest-file", "---\nargs:\n  - name: f\n    type: file\n    rest: true\n---\nHi\n", "only string, text, files, or list"},
		{"rest-branch", "---\nargs:\n  - name: b\n    type: branch\n    rest: true\n---\nHi\n", "only string, text, files, or list"},
		{"rest-agent", "---\nargs:\n  - name: a\n    type: agent\n    rest: true\n---\nHi\n", "only string, text, files, or list"},
		{"multiline-file-default", "---\nargs:\n  - name: f\n    type: file\n    default: \"a\\nb\"\n---\nHi\n", "default"},
		{"multiline-branch-default", "---\nargs:\n  - name: b\n    type: branch\n    default: \"a\\nb\"\n---\nHi\n", "default"},
		{"multiline-agent-default", "---\nargs:\n  - name: a\n    type: agent\n    default: \"a\\nb\"\n---\nHi\n", "default"},
		{"bad-files-default", "---\nargs:\n  - name: fs\n    type: files\n    default: \"[1, 2]\"\n---\nHi\n", "default"},
		{"unknown-front-field", "---\nextra: 1\n---\nHi\n", "front matter"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseMetadata(tc.name, []byte(tc.src)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestValidName(t *testing.T) {
	good := []string{"a", "meta", "review-go", "v2.0_beta", "A9._-", strings.Repeat("a", 64)}
	for _, n := range good {
		if !ValidName(n) {
			t.Errorf("ValidName(%q) = false, want true", n)
		}
	}
	bad := []string{"", ".hidden", "-dash", "_under", "a/b", "a b", "a:b", "a\\b", strings.Repeat("a", 65)}
	for _, n := range bad {
		if ValidName(n) {
			t.Errorf("ValidName(%q) = true, want false", n)
		}
	}
}

func TestParseMultiValueAndRest(t *testing.T) {
	mvCases := []struct {
		raw  string
		want []string
	}{
		{"", []string{}},
		{"   \t  ", []string{}},
		{"a.go", []string{"a.go"}},
		{"a.go,b.go", []string{"a.go", "b.go"}},
		{"a.go, b.go , c.go", []string{"a.go", "b.go", "c.go"}},
		{`"a,b.go", c.go`, []string{"a,b.go", "c.go"}},
		{`'a, b.go', "c \"d\".go"`, []string{"a, b.go", `c "d".go`}},
		{`["a.go", "b,c.go"]`, []string{"a.go", "b,c.go"}},
		{`[]`, []string{}},
	}
	for _, tc := range mvCases {
		got, err := ParseMultiValue(tc.raw)
		if err != nil {
			t.Errorf("ParseMultiValue(%q): unexpected error: %v", tc.raw, err)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ParseMultiValue(%q) = %#v, want %#v", tc.raw, got, tc.want)
		}
	}

	mvBad := []string{
		`[1, 2]`,
		`["a", null]`,
		`["unclosed`,
		`["a"] extra`,
		`"unclosed, b`,
		`'unclosed`,
	}
	for _, raw := range mvBad {
		if got, err := ParseMultiValue(raw); err == nil {
			t.Errorf("ParseMultiValue(%q) = %#v, want error", raw, got)
		}
	}

	restCases := []struct {
		raw  string
		want []string
	}{
		{"", []string{}},
		{"   ", []string{}},
		{"a.go b.go c.go", []string{"a.go", "b.go", "c.go"}},
		{"a.go, b.go, c.go", []string{"a.go", "b.go", "c.go"}},
		{`"my file.go" "a, b.go" 'c d.go'`, []string{"my file.go", "a, b.go", "c d.go"}},
		{`["a.go", "b c.go"]`, []string{"a.go", "b c.go"}},
		{`[]`, []string{}},
	}
	for _, tc := range restCases {
		got, err := ParseMultiRest(tc.raw)
		if err != nil {
			t.Errorf("ParseMultiRest(%q): unexpected error: %v", tc.raw, err)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ParseMultiRest(%q) = %#v, want %#v", tc.raw, got, tc.want)
		}
	}

	for _, raw := range []string{`[1]`, `"unclosed`, `'unclosed`} {
		if got, err := ParseMultiRest(raw); err == nil {
			t.Errorf("ParseMultiRest(%q) = %#v, want error", raw, got)
		}
	}
}

func TestBindArgsBindAndNormalizeValues(t *testing.T) {
	src := `---
args:
  - name: mode
    type: select
    options: [fast, full]
    default: fast
  - name: depth
    type: integer
  - name: strict
    type: boolean
  - name: ratio
    type: number
  - name: files
    type: files
  - name: tags
    type: list
    rest: true
---
{{mode}} {{files}} {{tags}}
`
	m, err := ParseStatic("review", []byte(src))
	if err != nil {
		t.Fatalf("ParseStatic: %v", err)
	}

	// Positional JSON array + rest list.
	bound, err := m.BindArgs(`full 3 yes 0.5 ["a.go", "b,c.go"] alpha "beta gamma" delta`)
	if err != nil {
		t.Fatalf("BindArgs: %v", err)
	}
	if bound["mode"] != "full" || bound["depth"] != "3" || bound["strict"] != "true" || bound["ratio"] != "0.5" {
		t.Fatalf("unexpected scalars: %#v", bound)
	}
	if !reflect.DeepEqual(bound["files"], []string{"a.go", "b,c.go"}) {
		t.Fatalf("files = %#v", bound["files"])
	}
	if !reflect.DeepEqual(bound["tags"], []string{"alpha", "beta gamma", "delta"}) {
		t.Fatalf("tags = %#v", bound["tags"])
	}

	// Bind joins multi-values with ", ".
	strBound, err := m.Bind(`full 3 yes 0.5 "a,b.go",c.go one, two`)
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if strBound["files"] != "a,b.go, c.go" || strBound["tags"] != "one, two" {
		t.Fatalf("Bind multi strings = %#v", strBound)
	}

	// NormalizeValues on BindArgs output with omitted optional scalars & multi.
	emptyBound, err := m.BindArgs("")
	if err != nil {
		t.Fatalf("BindArgs empty: %v", err)
	}
	raw, typed, err := m.NormalizeValues(emptyBound)
	if err != nil {
		t.Fatalf("NormalizeValues(emptyBound): %v", err)
	}
	if raw["mode"] != "fast" || typed["mode"] != "fast" {
		t.Fatalf("mode = %q / %#v", raw["mode"], typed["mode"])
	}
	if raw["depth"] != "" || typed["depth"] != "" || raw["strict"] != "" || typed["strict"] != "" {
		t.Fatalf("optional unset scalars = raw:%#v typed:%#v", raw, typed)
	}
	if !reflect.DeepEqual(typed["files"], []string{}) || raw["files"] != "" {
		t.Fatalf("optional unset files = raw:%q typed:%#v", raw["files"], typed["files"])
	}

	// NormalizeValues from Go/JS native types (e.g., mako.use).
	raw, typed, err = m.NormalizeValues(map[string]any{
		"mode":   "FULL",
		"depth":  float64(4),
		"strict": true,
		"ratio":  json.Number("1.25"),
		"files":  []any{"x.go", "y.go"},
		"tags":   "one, two",
	})
	if err != nil {
		t.Fatalf("NormalizeValues native: %v", err)
	}
	if raw["mode"] != "full" || typed["mode"] != "full" {
		t.Fatalf("mode = %q / %#v", raw["mode"], typed["mode"])
	}
	if raw["depth"] != "4" || typed["depth"] != float64(4) {
		t.Fatalf("depth = %q / %#v", raw["depth"], typed["depth"])
	}
	if raw["strict"] != "true" || typed["strict"] != true {
		t.Fatalf("strict = %q / %#v", raw["strict"], typed["strict"])
	}
	if raw["ratio"] != "1.25" || typed["ratio"] != float64(1.25) {
		t.Fatalf("ratio = %q / %#v", raw["ratio"], typed["ratio"])
	}
	if raw["files"] != "x.go, y.go" || !reflect.DeepEqual(typed["files"], []string{"x.go", "y.go"}) {
		t.Fatalf("files = %q / %#v", raw["files"], typed["files"])
	}
	if raw["tags"] != "one, two" || !reflect.DeepEqual(typed["tags"], []string{"one", "two"}) {
		t.Fatalf("tags = %q / %#v", raw["tags"], typed["tags"])
	}

	// Non-integer float rejected for integer arg.
	if _, _, err := m.NormalizeValues(map[string]any{"depth": 3.5}); err == nil {
		t.Fatal("expected BadValue for float 3.5 on integer arg")
	}

	// Named args with JSON array & quoted commas.
	noRest, err := ParseStatic("nr", []byte("---\nargs:\n  - name: files\n    type: files\n    required: true\n  - name: note\n    type: string\n---\n{{files}}: {{note}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := noRest.BindArgs(`note="check it" files=["a.go", "b.go"]`)
	if err != nil {
		t.Fatalf("named JSON array BindArgs: %v", err)
	}
	if !reflect.DeepEqual(b2["files"], []string{"a.go", "b.go"}) || b2["note"] != "check it" {
		t.Fatalf("b2 = %#v", b2)
	}
	// Missing required arg.
	var argErr *ArgError
	if _, err := noRest.BindArgs(`note="hi"`); !errors.As(err, &argErr) || argErr.Kind != Missing || argErr.Arg != "files" {
		t.Fatalf("expected Missing files error, got %v", err)
	}
}

func TestExpandPlainAndNeedsTrust(t *testing.T) {
	plainSrc := `---
args:
  - name: files
    type: files
    required: true
  - name: target
    type: branch
    default: main
---
Review {{files}} against {{target}} as {{agent}}.
`
	m, err := ParseStatic("plain", []byte(plainSrc))
	if err != nil {
		t.Fatalf("ParseStatic: %v", err)
	}
	if m.HasScripts() {
		t.Fatal("plain meta prompt reported HasScripts() == true")
	}
	if m.NeedsTrust() {
		t.Fatal("plain meta prompt reported NeedsTrust() == true")
	}
	got, err := m.ExpandPlain(`["a.go", "b.go"]`, map[string]string{"agent": "claude"})
	if err != nil {
		t.Fatalf("ExpandPlain: %v", err)
	}
	if want := "Review a.go, b.go against main as claude."; got != want {
		t.Fatalf("ExpandPlain = %q, want %q", got, want)
	}

	// Non-plain cases must all report NeedsTrust() == true.
	trustCases := map[string]string{
		"js-run":     "```js run\nconst x = 1;\n```\n{{x}}\n",
		"js-val":     "```js\n1 + 2\n```\n",
		"use-tag":    "{@use other}\n",
		"if-tag":     "{#if agent}hi{/if}\n",
		"expr-hole":  "{{agent.toUpperCase()}}\n",
		"bad-syntax": "{#if agent}unclosed\n",
	}
	for name, body := range trustCases {
		tm, err := ParseMetadata(name, []byte(body))
		if err != nil {
			t.Fatalf("%s ParseMetadata: %v", name, err)
		}
		if !tm.NeedsTrust() {
			t.Errorf("%s: NeedsTrust() = false, want true", name)
		}
	}
}

func TestLoadAndBuiltinOverrides(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "custom.md"), []byte("---\ndescription: Custom\n---\nHello {{agent}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	all, broken := LoadAllStatic(dir)
	if len(broken) != 0 {
		t.Fatalf("unexpected broken: %v", broken)
	}
	var names []string
	for _, m := range all {
		names = append(names, m.Name)
	}
	wantNames := []string{"custom", MetaName, MigrateName, PluginName}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("LoadAllStatic names = %v, want %v", names, wantNames)
	}

	// Broken user override of a built-in must NOT fall back to the built-in.
	if err := os.WriteFile(filepath.Join(dir, MetaName+".md"), []byte("Broken {{nope}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := FindStatic(dir, MetaName); err == nil {
		t.Fatal("broken override fell back to built-in")
	}
	all, broken = LoadAllStatic(dir)
	if len(broken) != 1 || broken[0].Name != MetaName {
		t.Fatalf("expected 1 broken override for %s, got %v", MetaName, broken)
	}
	for _, m := range all {
		if m.Name == MetaName {
			t.Fatalf("broken override should not also return built-in %s", MetaName)
		}
	}
}

func TestBindArgsScalarRegressionsAndWindowsPath(t *testing.T) {
	src := `---
args:
  - name: who
    type: string
    required: true
---
Hello {{who}}
`
	m, err := ParseStatic("greet", []byte(src))
	if err != nil {
		t.Fatal(err)
	}

	// `[a b]` and `who=[a b]` for a single scalar MUST fail with Extra ("b]"),
	// never group brackets or silently drop `b]`.
	for _, call := range []string{`[a b]`, `who=[a b]`} {
		_, err := m.BindArgs(call)
		var ae *ArgError
		if !errors.As(err, &ae) || ae.Kind != Extra || ae.Value != "b]" {
			t.Errorf("BindArgs(%q): got err %v, want Extra %q", call, err, "b]")
		}
	}

	// Quoted named arg `"who=Ada"` preserves v1 behavior (binds `who` to `Ada`).
	got, err := m.BindArgs(`"who=Ada"`)
	if err != nil || got["who"] != "Ada" {
		t.Fatalf(`BindArgs("\"who=Ada\"") = %#v, %v; want who="Ada"`, got, err)
	}

	// Quoted unknown-name `=` stays a positional value (v1 behavior).
	got, err = m.BindArgs(`"x=y.go"`)
	if err != nil || got["who"] != "x=y.go" {
		t.Fatalf(`BindArgs("\"x=y.go\"") = %#v, %v; want who="x=y.go"`, got, err)
	}

	// Windows backslash paths are preserved verbatim (ported v1 TestBindKeepsAWindowsPath).
	for _, call := range []string{`C:\Users\ada\file.go`, `who=C:\src\a.go`} {
		vals, err := m.BindArgs(call)
		want := strings.TrimPrefix(call, "who=")
		if err != nil || vals["who"] != want {
			t.Fatalf("BindArgs(%q) = %#v, %v; want %q", call, vals, err, want)
		}
	}
}

func TestBranchRejectsLeadingDash(t *testing.T) {
	src := "---\nargs:\n  - name: br\n    type: branch\n---\n{{br}}\n"
	m, err := ParseStatic("br", []byte(src))
	if err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"-foo", "--output=/tmp/x", "  --flag  ", "-"} {
		if _, err := m.BindArgs(bad); err == nil {
			t.Errorf("BindArgs(%q) accepted leading-dash branch", bad)
		}
		if _, _, err := m.NormalizeValues(map[string]any{"br": bad}); err == nil {
			t.Errorf("NormalizeValues(%q) accepted leading-dash branch", bad)
		}
	}
	if _, err := ParseMetadata("bad-br-default", []byte("---\nargs:\n  - name: br\n    type: branch\n    default: --output=/tmp/x\n---\n{{br}}\n")); err == nil {
		t.Fatal("ParseMetadata accepted leading-dash branch default")
	}

	// Valid branch names (including internal dashes and slashes) still work.
	for _, ok := range []string{"main", "feat/my-branch", "release-2.0"} {
		vals, err := m.BindArgs(ok)
		if err != nil || vals["br"] != ok {
			t.Errorf("BindArgs(%q) = %#v, %v; want %q", ok, vals, err, ok)
		}
	}
}

func TestNormalizeIntegerFloat2To63Boundary(t *testing.T) {
	src := "---\nargs:\n  - name: n\n    type: integer\n---\n{{n}}\n"
	m, err := ParseStatic("int-bound", []byte(src))
	if err != nil {
		t.Fatal(err)
	}

	// 2^63 (9223372036854775808.0) is exact in float64 but overflows int64; MUST reject.
	over := float64(1 << 63)
	if _, _, err := m.NormalizeValues(map[string]any{"n": over}); err == nil {
		t.Fatalf("NormalizeValues(float64(1<<63)) succeeded, want BadValue error")
	}
	// Strictly below math.MinInt64 MUST also reject.
	under := math.Nextafter(float64(math.MinInt64), math.Inf(-1))
	if _, _, err := m.NormalizeValues(map[string]any{"n": under}); err == nil {
		t.Fatalf("NormalizeValues(below MinInt64) succeeded, want BadValue error")
	}

	// Exact math.MinInt64 (-2^63) and largest float64 < 2^63 MUST succeed without overflow.
	rawMin, _, err := m.NormalizeValues(map[string]any{"n": float64(math.MinInt64)})
	if err != nil || rawMin["n"] != "-9223372036854775808" {
		t.Fatalf("NormalizeValues(MinInt64) = %#v, %v", rawMin, err)
	}
	maxValid := math.Nextafter(float64(1<<63), 0)
	rawMax, _, err := m.NormalizeValues(map[string]any{"n": maxValid})
	if err != nil || rawMax["n"] != "9223372036854774784" {
		t.Fatalf("NormalizeValues(nextafter(2^63, 0)) = %#v, %v", rawMax, err)
	}
}

func TestParsedNodesSnapshotFillPlainNodesAndLoadHelpers(t *testing.T) {
	src := "---\nargs:\n  - name: who\n    default: world\n---\nHello {{who}} on {{agent}}!\n"
	m, err := ParseStatic("snap", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if m.ParsedNodes() == nil {
		t.Fatal("ParseStatic did not capture ParsedNodes snapshot")
	}
	if m.HasScripts() || m.NeedsTrust() {
		t.Fatal("plain snapshot should have HasScripts=false NeedsTrust=false")
	}

	// Mutating m.Body after ParseStatic must NOT change snapshot-bound NeedsTrust/HasScripts/FillPlain.
	m.Body = "```js run\nconst x = 1;\n```\n"
	if m.HasScripts() || m.NeedsTrust() {
		t.Fatal("NeedsTrust/HasScripts did not bind to immutable ParsedNodes snapshot")
	}
	out := m.FillPlainNodes(m.ParsedNodes(), map[string]string{"who": "Ada"}, map[string]string{"agent": "claude"})
	if out != "Hello Ada on claude!" {
		t.Fatalf("FillPlainNodes = %q", out)
	}

	// SetParsedNodes replaces the snapshot.
	scriptNodes, err := ParseBody("```js\n1+1\n```\n")
	if err != nil {
		t.Fatal(err)
	}
	m.SetParsedNodes(scriptNodes)
	if !m.HasScripts() || !m.NeedsTrust() {
		t.Fatal("SetParsedNodes(scriptNodes) did not update HasScripts/NeedsTrust")
	}

	// LoadFile and LoadDir[T].
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "b.md"), []byte("B"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte("A {{agent}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.md"), []byte("{{nope}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	p, data, err := LoadFile(dir, "a")
	if err != nil || filepath.Base(p) != "a.md" || string(data) != "A {{agent}}" {
		t.Fatalf("LoadFile(a) = %q, %q, %v", p, data, err)
	}
	if _, _, err := LoadFile(dir, "../evil"); err == nil {
		t.Fatal("LoadFile accepted invalid name")
	}
	loaded, broken := LoadDir(dir, func(d, name string) (string, error) {
		mp, err := LoadStatic(d, name)
		if err != nil {
			return "", err
		}
		return mp.Name, nil
	})
	if !slices.Equal(loaded, []string{"a", "b"}) || len(broken) != 1 || broken[0].Name != "bad" {
		t.Fatalf("LoadDir = loaded:%v broken:%v", loaded, broken)
	}
}

func TestV1PortedUsageForCompleteClosingAndCalls(t *testing.T) {
	src := `---
description: Review a file
agents: [claude, codex:fast]
args:
  - name: file
    type: string
    required: true
  - name: depth
    type: integer
    default: 2
  - name: tone
    options: [kind, blunt]
    default: kind
  - name: strict
    type: boolean
    default: "no"
  - name: notes
    type: text
    rest: true
---
Review {{file}}
`
	m, err := ParseStatic("review", []byte(src))
	if err != nil {
		t.Fatal(err)
	}

	// Usage
	wantUsage := "<file:string> [depth:integer=2] [tone:kind|blunt=kind] [strict:boolean=false] [notes:text…]"
	if got := m.Usage(); got != wantUsage {
		t.Fatalf("Usage() = %q, want %q", got, wantUsage)
	}

	// For
	for _, tc := range []struct {
		agent, profile string
		want           bool
	}{
		{"claude", "", true},
		{"claude", "opus", true},
		{"codex", "fast", true},
		{"codex", "", false},
		{"shell", "", false},
	} {
		if got := m.For(tc.agent, tc.profile); got != tc.want {
			t.Errorf("For(%q, %q) = %v, want %v", tc.agent, tc.profile, got, tc.want)
		}
	}
	if !(&MetaPrompt{}).For("anything", "") {
		t.Error("empty Agents should match every agent")
	}

	// Closing & ClosingOne
	if Closing(" }} b") != 3 || Closing("}}") != 2 || Closing(" b}}") != 0 ||
		ClosingOne(" } b") != 2 || ClosingOne("b}") != 0 {
		t.Fatal("Closing / ClosingOne mismatch")
	}

	// Complete
	for _, tc := range []struct {
		text  string
		want  Completion
		found bool
	}{
		{"Review {{fi", Completion{Kind: CompleteName, Brace: 7, Start: 9, Typed: "fi"}, true},
		{"Review {{ \t", Completion{Kind: CompleteName, Brace: 7, Start: 11}, true},
		{"Review {{file}} ", Completion{}, false},
		{"{#match to", Completion{Kind: CompleteSubject, Start: 8, Typed: "to"}, true},
		{"a {#ma", Completion{Kind: CompleteTag, Brace: 2, Start: 3, Typed: "#ma"}, true},
		{"{#match tone}\n{:ki", Completion{Kind: CompleteArm, Brace: 14, Start: 16, Typed: "ki", Open: "match", Block: "tone"}, true},
		{"{#if x}a{:el", Completion{Kind: CompleteArm, Brace: 8, Start: 10, Typed: "el", Open: "if"}, true},
		{"{#each xs as x}{/", Completion{Kind: CompleteTag, Brace: 15, Start: 16, Typed: "/", Open: "each"}, true},
		{"a {:ki", Completion{}, false},
	} {
		got, ok := Complete(tc.text)
		if ok != tc.found || got != tc.want {
			t.Errorf("Complete(%q) = %+v, %v; want %+v, %v", tc.text, got, ok, tc.want, tc.found)
		}
	}

	// ParseCall & ParseDraft
	for draft, want := range map[string]Call{
		"//rev":            {Name: "rev"},
		"//rev a b":        {Name: "rev", Args: "a b"},
		"//rev\nmore text": {Name: "rev", Args: "more text"},
	} {
		got, ok := ParseCall(draft)
		if !ok || got != want {
			t.Errorf("ParseCall(%q) = %+v, %v", draft, got, ok)
		}
	}
	if _, ok := ParseCall("//"); ok {
		t.Error("ParseCall(\"//\") = true, want false")
	}
	if got, ok := ParseDraft("//"); !ok || got != (Call{}) {
		t.Errorf("ParseDraft(\"//\") = %+v, %v", got, ok)
	}
}

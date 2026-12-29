package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBuildStableCohorts(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "alpha_test.go"), `package p
import "testing"
func TestA1(t *testing.T) {}
func TestA2(t *testing.T) {}
func TestA3(t *testing.T) {}
`)
	writeFile(t, filepath.Join(dir, "beta_test.go"), `package p
import "testing"
func TestB1(t *testing.T) {}
`)

	discovered := []string{"TestA3", "TestB1", "TestA1", "TestA2", "TestGenerated"}
	cohorts, err := buildStableCohorts(dir, []string{"alpha_test.go", "beta_test.go"}, nil, discovered, 2)
	if err != nil {
		t.Fatalf("buildStableCohorts: %v", err)
	}
	if len(cohorts) != 4 {
		t.Fatalf("got %d cohorts, want 4: %+v", len(cohorts), cohorts)
	}
	if cohorts[0].Name != "_other" || !slices.Equal(cohorts[0].Tests, []string{"TestGenerated"}) {
		t.Fatalf("cohort[0] = %+v", cohorts[0])
	}
	if cohorts[1].Name != "alpha_test.go#1" || !slices.Equal(cohorts[1].Tests, []string{"TestA1", "TestA2"}) {
		t.Fatalf("cohort[1] = %+v", cohorts[1])
	}
	if cohorts[2].Name != "alpha_test.go#2" || !slices.Equal(cohorts[2].Tests, []string{"TestA3"}) {
		t.Fatalf("cohort[2] = %+v", cohorts[2])
	}
	if cohorts[3].Name != "beta_test.go" || !slices.Equal(cohorts[3].Tests, []string{"TestB1"}) {
		t.Fatalf("cohort[3] = %+v", cohorts[3])
	}
}

func TestParseTextfmtProfile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	rel := "pkg/sample/sample.go"
	src := `package sample

var topInit = func() int { return 1 }()

func init() {
	_ = topInit
}

func init() {
	_ = 2
}

type Box[T any] struct{}

func (b *Box[T]) Do() int {
	fn := func() int { return 42 }
	return fn()
}

func Uncovered() int { return 0 }
`
	writeFile(t, filepath.Join(root, rel), src)
	spans := newASTSpanIndex(root)

	profile := strings.Join([]string{
		"mode: count",
		"example.com/mod/pkg/sample/sample.go:3.26,3.37 1 1",   // var initializer closure -> __pkg_init__
		"example.com/mod/pkg/sample/sample.go:5.13,7.2 1 1",    // first init
		"example.com/mod/pkg/sample/sample.go:9.13,11.2 1 0",   // second init (count=0 -> ignored)
		"example.com/mod/pkg/sample/sample.go:16.20,16.31 1 5", // closure inside (*Box[T]).Do
		"example.com/mod/pkg/sample/sample.go:20.22,20.32 1 0", // Uncovered (count=0 -> ignored)
		"other.org/ext/foo.go:1.1,2.1 1 9",                     // external module -> ignored
	}, "\n")

	syms, uncertain, err := parseTextfmtProfile(strings.NewReader(profile), "example.com/mod", spans)
	if err != nil {
		t.Fatalf("parseTextfmtProfile: %v", err)
	}
	if len(uncertain) != 0 {
		t.Fatalf("unexpected uncertain reasons: %v", uncertain)
	}
	want := []string{
		"pkg/sample/sample.go::Box.Do@L15:C1",
		"pkg/sample/sample.go::__pkg_init__",
		"pkg/sample/sample.go::init@L5:C1",
	}
	if !slices.Equal(syms, want) {
		t.Fatalf("symbols = %v, want %v", syms, want)
	}

	// Verify //line directive triggers uncertainty.
	lineRel := "pkg/sample/gen.go"
	writeFile(t, filepath.Join(root, lineRel), "package sample\n//line foo.y:10\nfunc G() int { return 1 }\n")
	_, unc, err := parseTextfmtProfile(strings.NewReader("mode: count\nexample.com/mod/pkg/sample/gen.go:3.14,3.26 1 1\n"), "example.com/mod", spans)
	if err != nil || len(unc) == 0 {
		t.Fatalf("expected uncertain reason for //line directive, got unc=%v err=%v", unc, err)
	}
}

func TestClassifyGoFileChange(t *testing.T) {
	t.Parallel()

	base := `package p

import "strings"

const secret = 1

type s struct{ v int }

func (x *s) Foo(a string) string {
	return strings.TrimSpace(a)
}

func Bar() int {
	return secret
}
`

	t.Run("isolated_body_edit_with_line_shift_uses_base_symbol_key", func(t *testing.T) {
		head := `package p

import "strings"

const secret = 1

type s struct{ v int }

func (x *s) Foo(a string) string {
	// added comment and extra lines shifting Bar down
	v := strings.TrimSpace(a)
	return v
}

func Bar() int {
	return secret
}
`
		res := classifyGoFileChange([]byte(base), []byte(head), "pkg/p/p.go")
		if !res.Isolated {
			t.Fatalf("expected Isolated=true, got reason %q", res.Reason)
		}
		want := []string{"pkg/p/p.go::s.Foo@L9:C1"}
		if !slices.Equal(res.ChangedFuncs, want) {
			t.Fatalf("ChangedFuncs = %v, want %v", res.ChangedFuncs, want)
		}
	})

	nonIsolatedCases := []struct {
		name string
		head string
	}{
		{
			name: "private_const_changed",
			head: strings.Replace(base, "const secret = 1", "const secret = 2", 1),
		},
		{
			name: "private_struct_changed",
			head: strings.Replace(base, "type s struct{ v int }", "type s struct{ v int `json:\"v\"` }", 1),
		},
		{
			name: "import_changed",
			head: strings.Replace(base, `import "strings"`, `import str "strings"`, 1),
		},
		{
			name: "signature_changed",
			head: strings.Replace(base, "func Bar() int", "func Bar() int64", 1),
		},
		{
			name: "method_added",
			head: base + "\nfunc (x *s) MarshalJSON() ([]byte, error) { return nil, nil }\n",
		},
		{
			name: "build_tag_added",
			head: "//go:build linux\n\n" + base,
		},
		{
			name: "init_added",
			head: base + "\nfunc init() {}\n",
		},
	}

	for _, tc := range nonIsolatedCases {
		t.Run(tc.name, func(t *testing.T) {
			res := classifyGoFileChange([]byte(base), []byte(tc.head), "pkg/p/p.go")
			if res.Isolated {
				t.Fatalf("%s: expected Isolated=false, got Isolated=true (%v)", tc.name, res.ChangedFuncs)
			}
		})
	}

	t.Run("test_file_rules", func(t *testing.T) {
		baseTest := `package p
import "testing"
func helper(t *testing.T) {}
func TestA(t *testing.T) { helper(t) }
func TestB(t *testing.T) {}
`
		// Isolated TestA edit + new TestC added.
		headIsolated := `package p
import "testing"
func helper(t *testing.T) {}
func TestA(t *testing.T) { helper(t); _ = 1 }
func TestB(t *testing.T) {}
func TestC(t *testing.T) {}
`
		res := classifyGoFileChange([]byte(baseTest), []byte(headIsolated), "pkg/p/p_test.go")
		if !res.Isolated || !res.TestOnly {
			t.Fatalf("expected isolated test change, got %+v", res)
		}
		if !slices.Equal(res.ChangedFuncs, []string{"TestA"}) || !slices.Equal(res.AddedTests, []string{"TestC"}) {
			t.Fatalf("unexpected test diff: %+v", res)
		}

		// Shared helper edit must widen to full package.
		headHelper := strings.Replace(baseTest, "func helper(t *testing.T) {}", "func helper(t *testing.T) { t.Helper() }", 1)
		res = classifyGoFileChange([]byte(baseTest), []byte(headHelper), "pkg/p/p_test.go")
		if res.Isolated {
			t.Fatalf("helper edit must not be isolated: %+v", res)
		}

		// Test referenced by another test must be detected.
		sources := map[string][]byte{
			"p_test.go": []byte("package p\nimport \"testing\"\nfunc TestA(t *testing.T) {}\nfunc TestB(t *testing.T) { TestA(t) }\n"),
		}
		if !isTestSymbolReferencedElsewhere(sources, []string{"TestA"}) {
			t.Fatalf("expected TestA reference inside TestB to be detected")
		}
		if isTestSymbolReferencedElsewhere(sources, []string{"TestB"}) {
			t.Fatalf("did not expect TestB to be flagged as referenced elsewhere")
		}
	})
}

func TestMergeIndexes(t *testing.T) {
	t.Parallel()

	ident := BuildIdentity{GoVersion: "go1.27.5", GOOS: "linux", GOARCH: "amd64", CGOEnabled: "0", GoWork: "off"}
	s1 := &Index{
		SchemaVersion: SchemaVersion,
		BuildIdentity: ident,
		BaseCommit:    "abc123",
		Shards:        []string{"gui"},
		Packages:      []string{"mod/gui"},
		Cohorts: []Cohort{
			{ID: 0, PkgID: 0, Name: "a_test.go", Tests: []string{"TestGuiA"}},
		},
		Symbols:           map[string][]int{"shared/util.go::Fn@L1:C1": {0}},
		PkgAllTests:       map[string][]string{"0": {"TestGuiA"}},
		UnindexedPackages: []string{"mod/makoenv"},
	}
	s2 := &Index{
		SchemaVersion: SchemaVersion,
		BuildIdentity: ident,
		BaseCommit:    "abc123",
		Shards:        []string{"daemon"},
		Packages:      []string{"mod/daemon"},
		Cohorts: []Cohort{
			{ID: 0, PkgID: 0, Name: "b_test.go", Tests: []string{"TestDaemonB"}},
		},
		Symbols:     map[string][]int{"shared/util.go::Fn@L1:C1": {0}},
		PkgAllTests: map[string][]string{"0": {"TestDaemonB"}},
	}

	merged, err := mergeIndexes([]*Index{s1, s2})
	if err != nil {
		t.Fatalf("mergeIndexes: %v", err)
	}
	if len(merged.Packages) != 2 || len(merged.Cohorts) != 2 {
		t.Fatalf("unexpected merged counts: %+v", merged)
	}
	if got := merged.Symbols["shared/util.go::Fn@L1:C1"]; !slices.Equal(got, []int{0, 1}) {
		t.Fatalf("cross-shard symbol hits = %v, want [0 1]", got)
	}

	// Duplicate package across shards must error.
	if _, err := mergeIndexes([]*Index{s1, s1}); err == nil {
		t.Fatalf("expected error on duplicate package across shards")
	}

	// Commit mismatch must error.
	s3 := *s2
	s3.BaseCommit = "different"
	if _, err := mergeIndexes([]*Index{s1, &s3}); err == nil {
		t.Fatalf("expected error on mismatched base commit")
	}
}

func TestPkgGraphTransitiveReverseClosure(t *testing.T) {
	t.Parallel()

	headGraph := buildPkgGraph("mod", []pkgGraphNode{
		{ImportPath: "mod/a"},
		{ImportPath: "mod/mid", Imports: []string{"mod/a"}},
		{ImportPath: "mod/leaf", XTestImports: []string{"mod/mid"}},
	})
	baseGraph := buildPkgGraph("mod", []pkgGraphNode{
		{ImportPath: "mod/removed_consumer", TestImports: []string{"mod/a"}},
	})
	headGraph.union(baseGraph)

	got := headGraph.transitiveReverseClosure([]string{"mod/a"})
	want := []string{"mod/a", "mod/leaf", "mod/mid", "mod/removed_consumer"}
	if !slices.Equal(got, want) {
		t.Fatalf("transitiveReverseClosure = %v, want %v", got, want)
	}
}

func TestEvaluateShadow(t *testing.T) {
	t.Parallel()

	plan := &Plan{
		SchemaVersion: SchemaVersion,
		Mode:          "shadow",
		Packages: map[string]PackagePlan{
			"mod/a": {Mode: "select", Tests: []string{"TestHit"}},
			"mod/b": {Mode: "build_only"},
		},
	}
	events := []shadowEvent{
		{Package: "mod/a", Test: "TestHit/sub", Parent: "TestHit", Status: "fail"},
		{Package: "mod/a", Test: "TestHit", Parent: "TestHit", Status: "fail"},
		{Package: "mod/a", Test: "TestMiss", Parent: "TestMiss", Status: "fail"},
		{Package: "mod/b", Status: "build_fail"},
	}
	rep := evaluateShadow(plan, events)
	if rep.TotalFailures != 3 || rep.CaughtFailures != 2 || len(rep.MissedFailures) != 1 {
		t.Fatalf("unexpected shadow report: %+v", rep)
	}
	if rep.MissedFailures[0].Test != "TestMiss" {
		t.Fatalf("unexpected missed failure: %+v", rep.MissedFailures[0])
	}
}

func TestEndToEndIndexAndPlanMutations(t *testing.T) {
	repo := t.TempDir()
	runGit := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	writeFile(t, filepath.Join(repo, "go.mod"), "module example.com/tiademo\n\ngo 1.24\n")
	writeFile(t, filepath.Join(repo, "pkg/a/a.go"), `package a

const factor = 2

func Foo(x int) int {
	return x * factor
}

func Bar(x int) int {
	return x + 1
}
`)
	writeFile(t, filepath.Join(repo, "pkg/b/b.go"), `package b

import "example.com/tiademo/pkg/a"

func CallFoo(x int) int { return a.Foo(x) }
func CallBar(x int) int { return a.Bar(x) }
`)
	writeFile(t, filepath.Join(repo, "pkg/c/foo_test.go"), `package c

import (
	"testing"

	"example.com/tiademo/pkg/b"
)

func TestFooFlow(t *testing.T) {
	if b.CallFoo(3) != 6 {
		t.Fatal("bad foo")
	}
}
`)
	writeFile(t, filepath.Join(repo, "pkg/c/bar_test.go"), `package c

import (
	"testing"

	"example.com/tiademo/pkg/b"
)

func TestBarFlow(t *testing.T) {
	if b.CallBar(3) != 4 {
		t.Fatal("bad bar")
	}
}
`)
	writeFile(t, filepath.Join(repo, "pkg/c/skip_test.go"), `package c

import "testing"

func TestConditional(t *testing.T) {
	t.Skip("platform dependent")
}
`)

	runGit("init", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	// Build index directly on the temp repo.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	idxPath := filepath.Join(t.TempDir(), "index.json.gz")
	err = buildIndex(context.Background(), indexOptions{
		outPath:        idxPath,
		shard:          "all",
		jobs:           2,
		maxCohortTests: 10,
		timeout:        60_000_000_000,
		coverPkg:       "./...",
	}, []string{"./..."})
	if err != nil {
		t.Fatalf("buildIndex: %v", err)
	}

	idx, err := readIndexGzip(idxPath)
	if err != nil {
		t.Fatalf("readIndexGzip: %v", err)
	}
	if idx.BaseCommit != baseSHA {
		t.Fatalf("index base commit = %q, want %q", idx.BaseCommit, baseSHA)
	}
	if len(idx.Cohorts) != 3 {
		t.Fatalf("expected 3 cohorts (bar_test.go, foo_test.go, skip_test.go), got %d: %+v", len(idx.Cohorts), idx.Cohorts)
	}
	// Verify skip_test.go was marked uncertain.
	var skipUncertain bool
	for _, c := range idx.Cohorts {
		if c.Name == "skip_test.go" && c.Uncertain {
			skipUncertain = true
		}
	}
	if !skipUncertain {
		t.Fatalf("expected skip_test.go cohort to be marked uncertain: %+v", idx.Cohorts)
	}

	// Mutation 1: isolated body edit inside pkg/a.Foo -> selects ONLY TestFooFlow (+ uncertain TestConditional), NOT TestBarFlow!
	writeFile(t, filepath.Join(repo, "pkg/a/a.go"), `package a

const factor = 2

func Foo(x int) int {
	return x * factor + 0
}

func Bar(x int) int {
	return x + 1
}
`)
	runGit("add", "pkg/a/a.go")
	runGit("commit", "-m", "isolated edit in Foo")

	plan1Path := filepath.Join(t.TempDir(), "plan1.json")
	err = generatePlan(context.Background(), planOptions{
		indexPath: idxPath,
		baseRef:   baseSHA,
		headRef:   "HEAD",
		outPath:   plan1Path,
		mode:      "impact",
	}, []string{"./..."})
	if err != nil {
		t.Fatalf("generatePlan mutation 1: %v", err)
	}
	plan1, err := readPlanJSON(plan1Path)
	if err != nil {
		t.Fatal(err)
	}
	pp := plan1.Packages["example.com/tiademo/pkg/c"]
	if pp.Mode != "select" {
		t.Fatalf("mutation 1: expected select mode for pkg/c, got %+v", pp)
	}
	wantTests := []string{"TestConditional", "TestFooFlow"}
	if !slices.Equal(pp.Tests, wantTests) {
		t.Fatalf("mutation 1: selected tests = %v, want %v (TestBarFlow must NOT be selected)", pp.Tests, wantTests)
	}

	// Mutation 2: private const change in pkg/a -> MUST widen transitive reverse closure (pkg/c) to mode: "all".
	runGit("reset", "--hard", baseSHA)
	writeFile(t, filepath.Join(repo, "pkg/a/a.go"), `package a

const factor = 3

func Foo(x int) int {
	return x * factor
}

func Bar(x int) int {
	return x + 1
}
`)
	runGit("add", "pkg/a/a.go")
	runGit("commit", "-m", "private const change")

	plan2Path := filepath.Join(t.TempDir(), "plan2.json")
	err = generatePlan(context.Background(), planOptions{
		indexPath: idxPath,
		baseRef:   baseSHA,
		headRef:   "HEAD",
		outPath:   plan2Path,
		mode:      "impact",
	}, []string{"./..."})
	if err != nil {
		t.Fatalf("generatePlan mutation 2: %v", err)
	}
	plan2, err := readPlanJSON(plan2Path)
	if err != nil {
		t.Fatal(err)
	}
	if got := plan2.Packages["example.com/tiademo/pkg/c"].Mode; got != "all" {
		t.Fatalf("mutation 2 (private const): expected mode=all for pkg/c, got %q", got)
	}

	// Mutation 3: exact base commit mismatch -> MUST fall back to mode: "full".
	plan3Path := filepath.Join(t.TempDir(), "plan3.json")
	err = generatePlan(context.Background(), planOptions{
		indexPath: idxPath,
		baseRef:   "HEAD", // does not match baseSHA
		headRef:   "HEAD",
		outPath:   plan3Path,
		mode:      "impact",
	}, []string{"./..."})
	if err != nil {
		t.Fatalf("generatePlan mutation 3: %v", err)
	}
	plan3, err := readPlanJSON(plan3Path)
	if err != nil {
		t.Fatal(err)
	}
	if plan3.Mode != "full" || !strings.Contains(plan3.FallbackReason, "exact base commit mismatch") {
		t.Fatalf("mutation 3: expected fallback full on base mismatch, got %+v", plan3)
	}
}

func FuzzParseNameStatusZ(f *testing.F) {
	f.Add([]byte("M\x00pkg/a.go\x00A\x00pkg/b.go\x00"))
	f.Add([]byte("R100\x00old/a.go\x00new/b.go\x00"))
	f.Add([]byte("D\x00only_deleted.go\x00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		changes, err := parseNameStatusZ(data)
		if err != nil {
			return
		}
		for _, ch := range changes {
			if ch.Status == "" || ch.Path == "" {
				t.Fatalf("invalid parsed change: %+v", ch)
			}
		}
	})
}

func FuzzParseTextfmtProfile(f *testing.F) {
	f.Add("mode: count\nexample.com/m/a.go:1.1,2.2 1 1\n")
	f.Add("mode: set\nbad line\n")
	f.Add("")
	root := f.TempDir()
	writeFile(f, filepath.Join(root, "a.go"), "package m\nfunc A() int { return 1 }\n")
	spans := newASTSpanIndex(root)
	f.Fuzz(func(t *testing.T, data string) {
		_, _, _ = parseTextfmtProfile(strings.NewReader(data), "example.com/m", spans)
	})
}

func writeFile(t testing.TB, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

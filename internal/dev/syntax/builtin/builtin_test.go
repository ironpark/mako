package builtin

import (
	"context"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/dev/syntax"
)

// samples is a small, valid program per grammar, with one capture name
// its highlights must produce.
var samples = map[string]struct{ src, want string }{
	"dockerfile": {"FROM golang:1.22 AS build\n# c\nRUN go build -o /app .\nENV A=b\nCOPY --from=build /app /app\nCMD [\"/app\"]\n", "keyword"},
	"java":       {"package a;\n\nimport java.util.List;\n\npublic class A<T> {\n  @Override\n  public String toString() { return \"a\" + List.of(1).size(); }\n}\n", "type"},
	"ruby":       {"require 'set'\n\nclass A < B\n  def f(x, *rest)\n    @y = x.map { |v| v * 2 } # c\n    \"#{x}\"\n  end\nend\n", "function.method"},
	"php":        {"<?php\nnamespace A;\n\nclass B {\n  public function f(int $x): string { return \"v{$x}\"; }\n}\necho (new B)->f(1);\n", "function.method"},
}

func TestBuiltinLanguages(t *testing.T) {
	r, err := syntax.NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	if len(Languages()) != len(samples) {
		t.Errorf("%d languages, %d samples", len(Languages()), len(samples))
	}
	for _, bl := range Languages() {
		t.Run(bl.Grammar, func(t *testing.T) {
			wasm, err := bl.Wasm()
			if err != nil {
				t.Fatal(err)
			}
			if missing, err := r.MissingImports(wasm); err != nil || len(missing) > 0 {
				t.Fatalf("missing imports %v (%v)", missing, err)
			}
			l, err := r.LoadLanguage(bl.Grammar, wasm)
			if err != nil {
				t.Fatal(err)
			}
			if bl.Highlights == "" {
				t.Fatal("no highlights.scm")
			}
			hq, err := l.NewQuery(bl.Highlights)
			if err != nil {
				t.Fatal(err)
			}
			defer hq.Close()
			if bl.Injections != "" {
				iq, err := l.NewQuery(bl.Injections)
				if err != nil {
					t.Fatalf("injections: %v", err)
				}
				iq.Close()
			}

			s, ok := samples[bl.Grammar]
			if !ok {
				t.Fatal("no sample")
			}
			tree, err := l.Parse([]byte(s.src), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tree.Close()
			if sexpr := tree.RootSExpr(); strings.Contains(sexpr, "ERROR") || strings.Contains(sexpr, "MISSING") {
				t.Fatalf("parse error: %s", sexpr)
			}
			caps, err := hq.Captures(tree, []byte(s.src), 0, len(s.src))
			if err != nil {
				t.Fatal(err)
			}
			names := map[string]bool{}
			for _, c := range caps {
				names[hq.CaptureNames()[c.Index]] = true
			}
			if !names[s.want] {
				t.Errorf("no @%s capture; got %v", s.want, names)
			}
			if len(syntax.Spans(caps)) == 0 {
				t.Error("no spans")
			}
		})
	}
}

// A query of a part of a text colours that part as a query of all of it
// does, in a text with errors too: an editor asks for what shows.
func TestAPartIsColouredAsInTheWhole(t *testing.T) {
	r, err := syntax.NewRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	winners := func(caps []syntax.Capture, n int) []int {
		out := make([]int, n)
		for _, s := range syntax.Spans(caps) {
			for i := s.Start; i < s.End; i++ {
				out[i] = s.Index + 1
			}
		}
		return out
	}
	for _, bl := range Languages() {
		t.Run(bl.Grammar, func(t *testing.T) {
			wasm, err := bl.Wasm()
			if err != nil {
				t.Fatal(err)
			}
			l, err := r.LoadLanguage(bl.Grammar, wasm)
			if err != nil {
				t.Fatal(err)
			}
			q, err := l.NewQuery(bl.Highlights)
			if err != nil {
				t.Fatal(err)
			}
			rng := rand.New(rand.NewPCG(1, 2))
			src := strings.Repeat(samples[bl.Grammar].src, 4)
			for range 20 {
				at := rng.IntN(len(src))
				src = src[:at] + []string{"\"", "(", "}", "\n", "한", "/*", "`", ""}[rng.IntN(8)] + src[min(at+rng.IntN(4), len(src)):]
				tree, err := l.Parse([]byte(src), nil)
				if err != nil {
					t.Fatal(err)
				}
				all, err := q.Captures(tree, []byte(src), 0, len(src))
				if err != nil {
					t.Fatal(err)
				}
				want := winners(all, len(src))
				for range 10 {
					from := rng.IntN(len(src))
					to := min(from+rng.IntN(200), len(src))
					part, err := q.Captures(tree, []byte(src), from, to)
					if err != nil {
						t.Fatal(err)
					}
					if got := winners(part, len(src)); !slices.Equal(got[from:to], want[from:to]) {
						t.Fatalf("bytes %d..%d of %q: %v, want %v", from, to, src, got[from:to], want[from:to])
					}
				}
				tree.Close()
			}
		})
	}
}

func TestForPath(t *testing.T) {
	for p, want := range map[string]string{
		"Dockerfile":       "dockerfile",
		"x/Gemfile":        "ruby",
		"Main.java":        "java",
		"index.php":        "php",
		"build.dockerfile": "dockerfile",
	} {
		l, ok := ForPath(p)
		if !ok || l.Grammar != want {
			t.Errorf("%s: got %q %v, want %s", p, l.Grammar, ok, want)
		}
	}
	for _, p := range []string{"go", "notes.txt", "Makefile"} {
		if l, ok := ForPath(p); ok {
			t.Errorf("%s: got %s", p, l.Grammar)
		}
	}
	if l, ok := ByGrammar("ruby"); !ok || len(l.Suffixes) == 0 {
		t.Errorf("ruby: %+v %v", l, ok)
	}
}

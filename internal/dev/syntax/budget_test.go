package syntax

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// afterLoss checks that r is lost to every call, and that a new runtime
// takes its place.
func afterLoss(t *testing.T, r *Runtime, l *Language, tree *Tree) {
	t.Helper()
	if _, err := l.Parse([]byte("x"), nil); !errors.Is(err, ErrLost) || errors.Is(err, ErrTimeout) || errors.Is(err, ErrTrap) {
		t.Fatalf("a parse after it: %v", err)
	}
	if err := r.Err(); !errors.Is(err, ErrLost) {
		t.Fatalf("Err is %v", err)
	}
	if tree != nil {
		tree.Close()
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.Err(); !errors.Is(err, ErrLost) {
		t.Fatalf("closed, Err is %v", err)
	}
	fresh := newRuntime(t)
	if got := parse(t, load(t, fresh, "html"), htmlSrc).RootSExpr(); !strings.Contains(got, "(document") {
		t.Fatalf("the new runtime parses %q", got)
	}
}

// builtinJava is the Java grammar mako ships, with its highlights, which take
// time in the square of the length of a text that is all "(".
func builtinJava(t *testing.T, r *Runtime) (*Language, *Query) {
	t.Helper()
	dir := filepath.Join("builtin", "grammars", "java")
	f, err := os.Open(filepath.Join(dir, "java.wasm.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	wasm, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	l, err := r.LoadLanguage("java", wasm)
	if err != nil {
		t.Fatal(err)
	}
	scm, err := os.ReadFile(filepath.Join(dir, "highlights.scm"))
	if err != nil {
		t.Fatal(err)
	}
	q, err := l.NewQuery(string(scm))
	if err != nil {
		t.Fatal(err)
	}
	return l, q
}

func TestAQueryPastItsBudgetIsStopped(t *testing.T) {
	r := newRuntime(t)
	l, q := builtinJava(t, r)
	// A runtime beside it, whose ticks reach this one's calls.
	other := newRuntime(t)
	html := load(t, other, "html")

	src := []byte(strings.Repeat("(", 400<<10))
	tree, err := l.Parse(src, nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = q.Captures(tree, src, 0, len(src))
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("a query of %v ended with %v", time.Since(start), err)
	}
	if got := parse(t, html, htmlSrc).RootSExpr(); !strings.Contains(got, "(document") {
		t.Fatalf("beside it %q is parsed", got)
	}
	afterLoss(t, r, l, tree)
}

func TestAGrammarThatTrapsLosesTheRuntime(t *testing.T) {
	// The scanner calls a libc function the runtime does not have.
	wasm := bytes.Replace(readTestdata(t, "html", "html.wasm"), []byte("towupper"), []byte("towUPPER"), 1)
	r := newRuntime(t)
	if missing, err := r.MissingImports(wasm); err != nil || len(missing) != 1 {
		t.Fatalf("missing %v, %v", missing, err)
	}
	l, err := r.LoadLanguage("html", wasm)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Parse([]byte(htmlSrc), nil); !errors.Is(err, ErrTrap) || errors.Is(err, ErrLost) {
		t.Fatalf("parsed with %v", err)
	}
	afterLoss(t, r, l, nil)
}

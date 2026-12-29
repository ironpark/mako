// Command testfast runs the tests of the packages given, ./... for none, as
// go test does, but each package's in several processes at once: a test that
// changes its process's environment or folder keeps others from running beside
// it, though not those of another process. Each package's test binary is built
// once. Its tests are dealt out by how long each took the last time, which is
// kept in the user's cache folder, so that the parts end at about the same time.
//
// Unlike go test it runs every test each time, whether anything changed or not.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// newTest is how long a test that has not run yet is taken to run.
const newTest = 300 * time.Millisecond

// setup is the name among a package's tests of what each of its processes does
// before and after them, as a TestMain that builds a program.
const setup = "setup"

// maxRunArgBytes keeps each part's -test.run regular expression well below
// Linux's 128 KiB single-argument limit (MAX_ARG_STRLEN).
const maxRunArgBytes = 32 * 1024

type options struct {
	jobs       int
	part       time.Duration
	race       bool
	short      bool
	count      int
	tags       string
	run        string
	timeout    time.Duration
	slowest    int
	summary    string
	title      string
	planPath   string
	eventsPath string
	strictWait bool
}

func main() {
	var o options
	flag.IntVar(&o.jobs, "j", max(runtime.NumCPU()/2, 2), "processes to run at a time")
	flag.DurationVar(&o.part, "part", 8*time.Second, "how long each part of a package is to run")
	flag.BoolVar(&o.race, "race", false, "build with the race detector")
	flag.BoolVar(&o.short, "short", false, "pass -short to the tests")
	flag.IntVar(&o.count, "count", 1, "run each test this many times")
	flag.StringVar(&o.tags, "tags", "", "build tags")
	flag.StringVar(&o.run, "run", "", "run only the tests that match, as go test does")
	flag.DurationVar(&o.timeout, "timeout", 10*time.Minute, "limit of each process")
	flag.IntVar(&o.slowest, "slowest", 10, "how many of the slowest tests to list")
	flag.StringVar(&o.summary, "summary", "", "append a Markdown summary (e.g. $GITHUB_STEP_SUMMARY) to this file")
	flag.StringVar(&o.title, "title", "", "heading label used in the Markdown summary")
	flag.StringVar(&o.planPath, "plan", "", "path to a testimpact plan.json file")
	flag.StringVar(&o.eventsPath, "events", "", "write structured per-test execution events as JSONL")
	flag.BoolVar(&o.strictWait, "strict-wait", false, "fail when a test leaves subprocesses holding stdio open past WaitDelay")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ok, err := run(ctx, o, flag.Args())
	if err != nil {
		fmt.Fprintln(os.Stderr, "testfast:", err)
	}
	if err != nil || !ok {
		stop()
		os.Exit(1)
	}
}

// pkg is a package with tests, and its test binary.
type pkg struct {
	ImportPath, Dir string
	bin             string
	tests           []string
	planMode        string
	filtered        bool
}

// part is some of a package's tests, run in a process of their own.
type part struct {
	*pkg
	tests    []string
	cost     time.Duration
	allTests bool // true when this single part runs the entire package unfiltered
}

type runStats struct {
	ok         bool
	packages   int
	parts      int
	elapsed    time.Duration
	built      time.Duration
	failedPkgs []string
	results    map[string]map[string]time.Duration
	modPrefix  string
}

func (o *options) normalize() {
	o.jobs = max(o.jobs, 1)
	o.part = max(o.part, time.Millisecond)
	o.count = max(o.count, 1)
	o.slowest = max(o.slowest, 0)
}

func run(ctx context.Context, o options, patterns []string) (bool, error) {
	o.normalize()
	began := time.Now()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	pkgs, err := list(ctx, o, patterns)
	if err != nil {
		return false, err
	}
	modPrefix := modulePath(ctx)
	dir, err := os.MkdirTemp("", "testfast-")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	binExt := ".test"
	if runtime.GOOS == "windows" {
		binExt = ".test.exe"
	}
	for i, p := range pkgs {
		p.bin = filepath.Join(dir, fmt.Sprintf("%04d_%s%s", i, strings.ReplaceAll(p.ImportPath, "/", "_"), binExt))
	}

	var plan *Plan
	if o.planPath != "" {
		loaded, err := loadPlan(o.planPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "testfast: invalid plan %s (%v); failing open to full run\n", o.planPath, err)
		} else {
			plan = loaded
		}
	}

	ok := true
	failedSet := map[string]struct{}{}
	var allEvents []TestEvent
	var mu sync.Mutex
	// The go command itself builds with every processor there is.
	each(min(o.jobs, 4), pkgs, func(p *pkg) {
		buildOnly := plan != nil && plan.Mode == "impact" && plan.Packages[p.ImportPath].Mode == "build_only"
		if err := p.build(ctx, o, buildOnly); err != nil {
			mu.Lock()
			defer mu.Unlock()
			ok = false
			failedSet[p.ImportPath] = struct{}{}
			allEvents = append(allEvents, TestEvent{
				Package: p.ImportPath,
				Status:  "build_fail",
				Detail:  err.Error(),
			})
			fmt.Printf("FAIL\t%s [build failed]\n%v\n", p.ImportPath, err)
			return
		}
		mode, selected, filtered, warn := applyPackagePlan(plan, p.ImportPath, p.tests)
		p.planMode = mode
		p.tests = selected
		p.filtered = filtered
		if warn != "" {
			mu.Lock()
			fmt.Fprintf(os.Stderr, "testfast: %s\n", warn)
			mu.Unlock()
		}
	})
	built := time.Since(began)

	took := readTimes()
	var parts []part
	for _, p := range pkgs {
		if p.planMode == "build_only" {
			continue
		}
		parts = append(parts, p.split(took[p.key(o)], o.part, o.run != "" || p.filtered)...)
	}
	slices.SortFunc(parts, func(a, b part) int { return cmp.Compare(b.cost, a.cost) })
	results := map[string]map[string]time.Duration{}
	each(o.jobs, parts, func(p part) {
		times, events, out, err := p.exec(ctx, o)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			ok = false
			failedSet[p.ImportPath] = struct{}{}
			fmt.Printf("%s\nFAIL\t%s: %v\n", out, p.ImportPath, err)
		}
		allEvents = append(allEvents, events...)
		k := p.key(o)
		if results[k] == nil {
			results[k] = map[string]time.Duration{}
		}
		maps.Copy(results[k], times)
	})
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if o.eventsPath != "" {
		if err := writeEventsJSONL(o.eventsPath, allEvents); err != nil {
			fmt.Fprintln(os.Stderr, "testfast: writing events:", err)
		}
	}
	for k, times := range results {
		if took[k] == nil {
			took[k] = map[string]time.Duration{}
		}
		maps.Copy(took[k], times)
	}
	if err := writeTimes(took); err != nil {
		fmt.Fprintln(os.Stderr, "testfast: the times are not kept:", err)
	}

	failedPkgs := slices.Sorted(maps.Keys(failedSet))
	stats := runStats{
		ok:         ok,
		packages:   len(pkgs),
		parts:      len(parts),
		elapsed:    time.Since(began),
		built:      built,
		failedPkgs: failedPkgs,
		results:    results,
		modPrefix:  modPrefix,
	}
	report(o, results)
	verdict := "ok"
	if !ok {
		verdict = "FAIL"
	}
	fmt.Printf("%s\t%d packages in %d parts, %.1fs (%.1fs of it building)\n", verdict, stats.packages, stats.parts, stats.elapsed.Seconds(), stats.built.Seconds())
	if o.summary != "" {
		if err := appendSummary(o.summary, o, stats); err != nil {
			fmt.Fprintln(os.Stderr, "testfast: writing summary:", err)
		}
	}
	return ok, nil
}

// each runs do for every one of items, n at a time, in order.
func each[T any](n int, items []T, do func(T)) {
	if len(items) == 0 {
		return
	}
	next := make(chan T)
	var wg sync.WaitGroup
	for range min(max(n, 1), len(items)) {
		wg.Go(func() {
			for item := range next {
				do(item)
			}
		})
	}
	for _, item := range items {
		next <- item
	}
	close(next)
	wg.Wait()
}

func (o options) build() []string {
	var args []string
	if o.race {
		args = append(args, "-race")
	}
	if o.tags != "" {
		args = append(args, "-tags", o.tags)
	}
	return args
}

func modulePath(ctx context.Context) string {
	cmd := exec.CommandContext(ctx, "go", "list", "-m")
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// list is the packages that patterns name and that have tests.
func list(ctx context.Context, o options, patterns []string) ([]*pkg, error) {
	args := append([]string{"list", "-json=ImportPath,Dir,TestGoFiles,XTestGoFiles"}, o.build()...)
	cmd := exec.CommandContext(ctx, "go", append(args, patterns...)...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	var pkgs []*pkg
	for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
		var p struct {
			pkg
			TestGoFiles, XTestGoFiles []string
		}
		if err := dec.Decode(&p); err != nil {
			return nil, err
		}
		if len(p.TestGoFiles)+len(p.XTestGoFiles) > 0 {
			pkgs = append(pkgs, &p.pkg)
		}
	}
	return pkgs, nil
}

func parseTestList(out string) []string {
	var tests []string
	for line := range strings.SplitSeq(out, "\n") {
		name := strings.TrimSpace(line)
		if name == "" || strings.ContainsAny(name, " \t") {
			continue
		}
		if strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Fuzz") || strings.HasPrefix(name, "Example") {
			tests = append(tests, name)
		}
	}
	return tests
}

func (p *pkg) build(ctx context.Context, o options, buildOnly bool) error {
	args := append([]string{"test", "-c", "-o", p.bin}, o.build()...)
	if out, err := exec.CommandContext(ctx, "go", append(args, p.ImportPath)...).CombinedOutput(); err != nil {
		return errors.New(strings.TrimSpace(string(out)))
	}
	if buildOnly {
		return nil
	}
	cmd := exec.CommandContext(ctx, p.bin, "-test.list", cmp.Or(o.run, "."))
	cmd.Dir = p.Dir
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("listing the tests: %w", err)
	}
	p.tests = parseTestList(string(out))
	return nil
}

// key is what the times of p's tests are kept under: with the race detector
// they are others.
func (p *pkg) key(o options) string {
	if o.race {
		return p.ImportPath + " race"
	}
	return p.ImportPath
}

// split deals p's tests, that took as long as given, into parts of about the
// length want: the longest first, each to the part with the least so far.
// When filtered is false and the package fits in a single part, the returned
// part sets allTests so exec can omit -test.run entirely.
func (p *pkg) split(took map[string]time.Duration, want time.Duration, filtered bool) []part {
	if len(p.tests) == 0 {
		return nil
	}
	cost := func(test string) time.Duration {
		if d, ok := took[test]; ok {
			return d
		}
		return newTest
	}
	var total time.Duration
	var totalBytes int
	for _, test := range p.tests {
		total += cost(test)
		totalBytes += len(regexp.QuoteMeta(test)) + 1
	}
	// A process is worth starting for a good while more than it takes to.
	want = max(want, time.Millisecond, 2*took[setup])
	n := int((total + want - 1) / want)
	if n < 1 {
		n = 1
	}
	// If we will pass an explicit -test.run regex, keep every part's regex
	// comfortably below maxRunArgBytes.
	if n > 1 || filtered {
		minByBytes := (totalBytes + maxRunArgBytes - 1) / maxRunArgBytes
		n = max(n, minByBytes)
	}
	n = min(n, len(p.tests))
	parts := make([]part, n)
	if n == 1 && !filtered {
		parts[0] = part{
			pkg:      p,
			tests:    slices.Clone(p.tests),
			cost:     total,
			allTests: true,
		}
		return parts
	}
	partBytes := make([]int, n)
	for _, test := range slices.SortedStableFunc(slices.Values(p.tests), func(a, b string) int { return cmp.Compare(cost(b), cost(a)) }) {
		testLen := len(regexp.QuoteMeta(test)) + 1
		least := -1
		for i := range parts {
			if partBytes[i] > 0 && partBytes[i]+testLen > maxRunArgBytes {
				continue
			}
			if least == -1 || parts[i].cost < parts[least].cost {
				least = i
			}
		}
		if least == -1 {
			parts = append(parts, part{pkg: p})
			partBytes = append(partBytes, 0)
			least = len(parts) - 1
		}
		parts[least].tests = append(parts[least].tests, test)
		parts[least].cost += cost(test)
		partBytes[least] += testLen
	}
	for i := range parts {
		parts[i].pkg = p
	}
	return parts
}

func parseEndedTimes(out string, wall time.Duration) map[string]time.Duration {
	times, _ := parseTestOutput("", out, wall, nil)
	return times
}

func (p part) runRegexp() string {
	quoted := make([]string, len(p.tests))
	for i, name := range p.tests {
		quoted[i] = regexp.QuoteMeta(name)
	}
	return "^(" + strings.Join(quoted, "|") + ")$"
}

// exec runs the tests of p, and returns per-test timings, structured events,
// raw combined output, and any execution error.
func (p part) exec(ctx context.Context, o options) (map[string]time.Duration, []TestEvent, string, error) {
	args := []string{
		"-test.v",
		"-test.count", strconv.Itoa(o.count),
		"-test.timeout", o.timeout.String(),
		// The processes share the machine.
		"-test.parallel", strconv.Itoa(max(2*runtime.NumCPU()/o.jobs, 2)),
	}
	if !p.allTests {
		args = append(args, "-test.run", p.runRegexp())
	}
	if o.short {
		args = append(args, "-test.short")
	}
	cmd := exec.CommandContext(ctx, p.bin, args...)
	cmd.Dir = p.Dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 10 * time.Second // for what a test left running with its output
	began := time.Now()
	err := cmd.Run()
	wall := time.Since(began)
	if !o.strictWait && errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	outStr := out.String()
	times, events := parseTestOutput(p.ImportPath, outStr, wall, err)
	return times, events, outStr, err
}

type timingRow struct {
	pkg  string
	test string
	took time.Duration
}

func slowestRows(results map[string]map[string]time.Duration, limit int) []timingRow {
	if limit <= 0 {
		return nil
	}
	var all []timingRow
	for k, times := range results {
		pkgName := strings.TrimSuffix(k, " race")
		for test, d := range times {
			if test == setup {
				continue
			}
			all = append(all, timingRow{pkg: pkgName, test: test, took: d})
		}
	}
	slices.SortFunc(all, func(a, b timingRow) int {
		return cmp.Or(cmp.Compare(b.took, a.took), strings.Compare(a.pkg, b.pkg), strings.Compare(a.test, b.test))
	})
	return all[:min(limit, len(all))]
}

func report(o options, results map[string]map[string]time.Duration) {
	for _, r := range slowestRows(results, o.slowest) {
		fmt.Printf("%7.2fs %s %s\n", r.took.Seconds(), r.pkg, r.test)
	}
}

func writeSummary(w io.Writer, o options, s runStats) error {
	heading := cmp.Or(strings.TrimSpace(o.title), "Slowest tests")
	verdict := "ok"
	if !s.ok {
		verdict = "FAIL"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "### %s\n\n", heading)
	fmt.Fprintf(&b, "`%s` — %d packages in %d parts, %.1fs (%.1fs building)\n", verdict, s.packages, s.parts, s.elapsed.Seconds(), s.built.Seconds())
	if len(s.failedPkgs) > 0 {
		b.WriteString("\nFailed packages:\n")
		for _, fp := range s.failedPkgs {
			fmt.Fprintf(&b, "- `%s`\n", trimModPrefix(fp, s.modPrefix))
		}
	}
	rows := slowestRows(s.results, o.slowest)
	if len(rows) > 0 {
		b.WriteString("\n| Seconds | Package | Test |\n")
		b.WriteString("| ---: | --- | --- |\n")
		for _, r := range rows {
			fmt.Fprintf(&b, "| %.2f | `%s` | `%s` |\n", r.took.Seconds(), trimModPrefix(r.pkg, s.modPrefix), r.test)
		}
	}
	b.WriteString("\n")
	_, err := io.WriteString(w, b.String())
	return err
}

func trimModPrefix(importPath, modPrefix string) string {
	if modPrefix == "" {
		return importPath
	}
	return strings.TrimPrefix(importPath, modPrefix+"/")
}

func appendSummary(path string, o options, s runStats) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	return writeSummary(f, o, s)
}

func timesPath() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "mako-testfast", "times.json"), nil
}

// readTimes is how long each test took, by package, none where that is not known.
func readTimes() map[string]map[string]time.Duration {
	times := map[string]map[string]time.Duration{}
	if path, err := timesPath(); err == nil {
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &times) != nil {
			clear(times)
		}
	}
	return times
}

func writeTimes(times map[string]map[string]time.Duration) error {
	path, err := timesPath()
	if err != nil {
		return err
	}
	data, err := json.Marshal(times)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + "." + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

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
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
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

type options struct {
	jobs    int
	part    time.Duration
	race    bool
	short   bool
	count   int
	tags    string
	run     string
	timeout time.Duration
	slowest int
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
}

// part is some of a package's tests, run in a process of their own.
type part struct {
	*pkg
	tests []string
	cost  time.Duration
}

func run(ctx context.Context, o options, patterns []string) (bool, error) {
	began := time.Now()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	pkgs, err := list(ctx, o, patterns)
	if err != nil {
		return false, err
	}
	dir, err := os.MkdirTemp("", "testfast-")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	ok := true
	var mu sync.Mutex
	// The go command itself builds with every processor there is.
	each(min(o.jobs, 4), pkgs, func(p *pkg) {
		p.bin = filepath.Join(dir, strings.ReplaceAll(p.ImportPath, "/", "_")+".test")
		if err := p.build(ctx, o); err != nil {
			mu.Lock()
			defer mu.Unlock()
			ok = false
			fmt.Printf("FAIL\t%s [build failed]\n%v\n", p.ImportPath, err)
		}
	})
	built := time.Since(began)

	took := readTimes()
	var parts []part
	for _, p := range pkgs {
		parts = append(parts, p.split(took[p.key(o)], o.part)...)
	}
	slices.SortFunc(parts, func(a, b part) int { return cmp.Compare(b.cost, a.cost) })
	results := map[string]map[string]time.Duration{}
	each(o.jobs, parts, func(p part) {
		times, out, err := p.exec(ctx, o)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			ok = false
			fmt.Printf("%s\nFAIL\t%s: %v\n", out, p.ImportPath, err)
		}
		k := p.key(o)
		if results[k] == nil {
			results[k] = map[string]time.Duration{}
		}
		maps.Copy(results[k], times)
	})
	if ctx.Err() != nil {
		return false, ctx.Err()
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
	report(o, results)
	verdict := "ok"
	if !ok {
		verdict = "FAIL"
	}
	fmt.Printf("%s\t%d packages in %d parts, %.1fs (%.1fs of it building)\n", verdict, len(pkgs), len(parts), time.Since(began).Seconds(), built.Seconds())
	return ok, nil
}

// each runs do for every one of items, n at a time, in order.
func each[T any](n int, items []T, do func(T)) {
	next := make(chan T)
	var wg sync.WaitGroup
	for range min(n, len(items)) {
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

func (p *pkg) build(ctx context.Context, o options) error {
	args := append([]string{"test", "-c", "-o", p.bin}, o.build()...)
	if out, err := exec.CommandContext(ctx, "go", append(args, p.ImportPath)...).CombinedOutput(); err != nil {
		return errors.New(strings.TrimSpace(string(out)))
	}
	cmd := exec.CommandContext(ctx, p.bin, "-test.list", cmp.Or(o.run, "."))
	cmd.Dir = p.Dir
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("listing the tests: %w", err)
	}
	for name := range strings.FieldsSeq(string(out)) {
		if strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Fuzz") || strings.HasPrefix(name, "Example") {
			p.tests = append(p.tests, name)
		}
	}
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
func (p *pkg) split(took map[string]time.Duration, want time.Duration) []part {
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
	for _, test := range p.tests {
		total += cost(test)
	}
	// A process is worth starting for a good while more than it takes to.
	want = max(want, 2*took[setup])
	parts := make([]part, min(int((total+want-1)/want), len(p.tests)))
	if len(parts) == 0 {
		parts = make([]part, 1)
	}
	for _, test := range slices.SortedStableFunc(slices.Values(p.tests), func(a, b string) int { return cmp.Compare(cost(b), cost(a)) }) {
		least := 0
		for i := range parts {
			if parts[i].cost < parts[least].cost {
				least = i
			}
		}
		parts[least].tests = append(parts[least].tests, test)
		parts[least].cost += cost(test)
	}
	for i := range parts {
		parts[i].pkg = p
	}
	return parts
}

// ended is the line a test ends with, a subtest's being indented.
var ended = regexp.MustCompile(`^--- (?:PASS|FAIL): (\S+) \((\d+\.\d+)s\)`)

// exec runs the tests of p, and is how long each took and what they printed.
func (p part) exec(ctx context.Context, o options) (map[string]time.Duration, string, error) {
	args := []string{
		"-test.v", "-test.run", "^(" + strings.Join(p.tests, "|") + ")$",
		"-test.count", strconv.Itoa(o.count), "-test.timeout", o.timeout.String(),
		// The processes share the machine.
		"-test.parallel", strconv.Itoa(max(2*runtime.NumCPU()/o.jobs, 2)),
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
	rest := time.Since(began)
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	times := map[string]time.Duration{}
	for sc := bufio.NewScanner(bytes.NewReader(out.Bytes())); sc.Scan(); {
		if m := ended.FindStringSubmatch(sc.Text()); m != nil {
			s, _ := strconv.ParseFloat(m[2], 64)
			times[m[1]] = time.Duration(s * float64(time.Second))
			rest -= times[m[1]]
		}
	}
	times[setup] = max(rest, 0)
	return times, out.String(), err
}

func report(o options, results map[string]map[string]time.Duration) {
	type line struct {
		name string
		took time.Duration
	}
	var all []line
	for k, times := range results {
		for test, d := range times {
			if test == setup {
				continue
			}
			all = append(all, line{k + " " + test, d})
		}
	}
	slices.SortFunc(all, func(a, b line) int { return cmp.Or(cmp.Compare(b.took, a.took), strings.Compare(a.name, b.name)) })
	for _, l := range all[:min(o.slowest, len(all))] {
		fmt.Printf("%7.2fs %s\n", l.took.Seconds(), l.name)
	}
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

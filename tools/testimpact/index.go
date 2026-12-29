package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type indexOptions struct {
	outPath        string
	shard          string
	jobs           int
	maxCohortTests int
	tags           string
	timeout        time.Duration
	coverPkg       string
}

type listedPkg struct {
	ImportPath   string   `json:"ImportPath"`
	Dir          string   `json:"Dir"`
	TestGoFiles  []string `json:"TestGoFiles"`
	XTestGoFiles []string `json:"XTestGoFiles"`
}

type builtPkg struct {
	pkgID    int
	info     listedPkg
	bin      string
	allTests []string
	cohorts  []CohortSpec
}

type cohortJob struct {
	cohortID int
	pkg      *builtPkg
	spec     CohortSpec
}

type cohortResult struct {
	cohort  Cohort
	symbols []string
	runDur  time.Duration
	decDur  time.Duration
	err     error
}

func runIndexCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("index", flag.ContinueOnError)
	var o indexOptions
	fs.StringVar(&o.outPath, "out", "tia-index.json.gz", "output path for gzipped JSON index")
	fs.StringVar(&o.shard, "shard", "all", "shard label recorded in index metadata")
	fs.IntVar(&o.jobs, "j", max(runtime.NumCPU()/2, 2), "concurrent cohort processes")
	fs.IntVar(&o.maxCohortTests, "max-cohort-tests", defaultMaxCohortTests, "maximum tests per deterministic cohort")
	fs.StringVar(&o.tags, "tags", "", "build tags")
	fs.DurationVar(&o.timeout, "timeout", 10*time.Minute, "per-cohort test timeout")
	fs.StringVar(&o.coverPkg, "coverpkg", "./...", "packages to instrument with -coverpkg")
	if err := fs.Parse(args); err != nil {
		return err
	}
	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	return buildIndex(ctx, o, patterns)
}

func buildIndex(ctx context.Context, o indexOptions, patterns []string) error {
	began := time.Now()
	o.jobs = max(o.jobs, 1)

	repoRoot, err := gitOutput(ctx, "", "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("resolve repo root: %w", err)
	}
	baseCommit, err := gitOutput(ctx, repoRoot, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("resolve HEAD commit: %w", err)
	}
	modPath, err := modulePath(ctx, repoRoot)
	if err != nil {
		return err
	}
	ident, err := currentBuildIdentity(ctx, o.tags)
	if err != nil {
		return err
	}

	pkgs, err := listPackagesWithTests(ctx, repoRoot, o.tags, patterns)
	if err != nil {
		return err
	}
	slices.SortFunc(pkgs, func(a, b listedPkg) int { return strings.Compare(a.ImportPath, b.ImportPath) })

	workDir, err := os.MkdirTemp("", "testimpact-index-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	binExt := ".test"
	if runtime.GOOS == "windows" {
		binExt = ".test.exe"
	}

	var indexedPkgs []string
	var unindexedPkgs []string
	var toBuild []*builtPkg

	for _, lp := range pkgs {
		if isUnindexedPackage(lp.ImportPath, modPath) {
			unindexedPkgs = append(unindexedPkgs, lp.ImportPath)
			continue
		}
		pkgID := len(indexedPkgs)
		indexedPkgs = append(indexedPkgs, lp.ImportPath)
		binPath := filepath.Join(workDir, fmt.Sprintf("pkg_%04d%s", pkgID, binExt))
		toBuild = append(toBuild, &builtPkg{
			pkgID: pkgID,
			info:  lp,
			bin:   binPath,
		})
	}

	buildBegan := time.Now()
	var buildErr error
	var buildMu sync.Mutex
	runPool(min(o.jobs, 4), toBuild, func(bp *builtPkg) {
		if err := buildCoveredBinary(ctx, repoRoot, o, bp); err != nil {
			buildMu.Lock()
			if buildErr == nil {
				buildErr = err
			}
			buildMu.Unlock()
		}
	})
	if buildErr != nil {
		return buildErr
	}
	buildElapsed := time.Since(buildBegan)

	var jobs []cohortJob
	pkgAllTests := make(map[string][]string, len(toBuild))
	for _, bp := range toBuild {
		pkgAllTests[strconv.Itoa(bp.pkgID)] = bp.allTests
		for _, spec := range bp.cohorts {
			jobs = append(jobs, cohortJob{
				cohortID: len(jobs),
				pkg:      bp,
				spec:     spec,
			})
		}
	}

	covdataBin, err := resolveCovdataBin(ctx, repoRoot)
	if err != nil {
		return err
	}

	spans := newASTSpanIndex(repoRoot)
	results := make([]cohortResult, len(jobs))
	runBegan := time.Now()
	runPool(o.jobs, jobs, func(job cohortJob) {
		results[job.cohortID] = executeAndDecodeCohort(ctx, workDir, modPath, covdataBin, o, spans, job)
	})
	runWall := time.Since(runBegan)

	cohorts := make([]Cohort, len(jobs))
	symbolSets := make(map[string]map[int]struct{})
	var totalRunCPU, totalDecCPU time.Duration
	var uncertainCount int

	for i, res := range results {
		if res.err != nil {
			return fmt.Errorf("cohort %s (%s): %w", jobs[i].pkg.info.ImportPath, jobs[i].spec.Name, res.err)
		}
		cohorts[i] = res.cohort
		if res.cohort.Uncertain {
			uncertainCount++
		}
		totalRunCPU += res.runDur
		totalDecCPU += res.decDur
		for _, sym := range res.symbols {
			m := symbolSets[sym]
			if m == nil {
				m = make(map[int]struct{})
				symbolSets[sym] = m
			}
			m[res.cohort.ID] = struct{}{}
		}
	}

	symbols := make(map[string][]int, len(symbolSets))
	for sym, set := range symbolSets {
		ids := make([]int, 0, len(set))
		for id := range set {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		symbols[sym] = ids
	}

	idx := &Index{
		SchemaVersion:     SchemaVersion,
		BuildIdentity:     ident,
		BaseCommit:        baseCommit,
		GeneratedAt:       time.Now().UTC().Format(time.RFC3339),
		Shards:            []string{o.shard},
		Packages:          indexedPkgs,
		Cohorts:           cohorts,
		Symbols:           symbols,
		PkgAllTests:       pkgAllTests,
		UnindexedPackages: unindexedPkgs,
	}
	if err := writeIndexGzip(o.outPath, idx); err != nil {
		return fmt.Errorf("write index: %w", err)
	}
	fi, _ := os.Stat(o.outPath)
	var sizeBytes int64
	if fi != nil {
		sizeBytes = fi.Size()
	}

	fmt.Printf("testimpact index[%s]: %d pkgs (%d unindexed), %d cohorts (%d uncertain), %d symbols, %.1f KiB gzip | total %.1fs (build %.1fs, run+decode wall %.1fs, sum run %.1fs, sum decode %.1fs)\n",
		o.shard, len(indexedPkgs), len(unindexedPkgs), len(cohorts), uncertainCount, len(symbols),
		float64(sizeBytes)/1024.0, time.Since(began).Seconds(), buildElapsed.Seconds(),
		runWall.Seconds(), totalRunCPU.Seconds(), totalDecCPU.Seconds(),
	)
	return nil
}

func buildCoveredBinary(ctx context.Context, repoRoot string, o indexOptions, bp *builtPkg) error {
	args := []string{
		"test", "-c",
		"-cover",
		"-covermode=count",
		"-coverpkg=" + o.coverPkg,
		"-o", bp.bin,
	}
	if o.tags != "" {
		args = append(args, "-tags", o.tags)
	}
	args = append(args, bp.info.ImportPath)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build covered test binary %s: %w\n%s", bp.info.ImportPath, err, strings.TrimSpace(string(out)))
	}

	listCmd := exec.CommandContext(ctx, bp.bin, "-test.list", ".")
	listCmd.Dir = bp.info.Dir
	listOut, err := listCmd.Output()
	if err != nil {
		return fmt.Errorf("list tests in %s: %w", bp.info.ImportPath, err)
	}
	bp.allTests = parseTestList(string(listOut))
	cohorts, err := buildStableCohorts(bp.info.Dir, bp.info.TestGoFiles, bp.info.XTestGoFiles, bp.allTests, o.maxCohortTests)
	if err != nil {
		return err
	}
	bp.cohorts = cohorts
	return nil
}

var cohortResultLine = regexp.MustCompile(`^(\s*)--- (PASS|FAIL|SKIP): (\S+) \((\d+\.\d+)s\)`)

func executeAndDecodeCohort(ctx context.Context, workDir, modPath, covdataBin string, o indexOptions, spans *astSpanIndex, job cohortJob) cohortResult {
	covDir := filepath.Join(workDir, fmt.Sprintf("cov_%05d", job.cohortID))
	if err := os.MkdirAll(covDir, 0o755); err != nil {
		return cohortResult{err: err}
	}
	defer func() { _ = os.RemoveAll(covDir) }()

	// Give self-reexec child processes a separate scratch GOCOVERDIR so Go's
	// coverage exit hook neither prints "warning: GOCOVERDIR not set" to stderr
	// (breaking tests asserting empty stderr) nor mixes child profiles with the
	// parent's -test.gocoverdir.
	childCovDir := filepath.Join(workDir, fmt.Sprintf("child_%05d", job.cohortID))
	if err := os.MkdirAll(childCovDir, 0o755); err != nil {
		return cohortResult{err: err}
	}
	defer func() { _ = os.RemoveAll(childCovDir) }()

	args := []string{
		"-test.v",
		"-test.count=1",
		"-test.timeout", o.timeout.String(),
		"-test.run", anchoredRunRegexp(job.spec.Tests),
		"-test.gocoverdir", covDir,
	}
	cmd := exec.CommandContext(ctx, job.pkg.bin, args...)
	cmd.Dir = job.pkg.info.Dir
	cmd.Env = setEnvVar(os.Environ(), "GOCOVERDIR", childCovDir)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 10 * time.Second

	runStart := time.Now()
	err := cmd.Run()
	runDur := time.Since(runStart)
	if err != nil {
		if errors.Is(err, exec.ErrWaitDelay) {
			return cohortResult{err: fmt.Errorf("test left stdio open past WaitDelay (strict collection failure): %w", err)}
		}
		return cohortResult{err: fmt.Errorf("cohort test failed: %w\n%s", err, tailString(out.String(), 4000))}
	}

	// Verify observed top-level test outcomes and detect skipped tests/subtests.
	observed := make(map[string]string, len(job.spec.Tests))
	hasSkip := false
	for line := range strings.SplitSeq(out.String(), "\n") {
		line = strings.TrimRight(line, "\r")
		m := cohortResultLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		indent, verdict, name := m[1], m[2], m[3]
		if verdict == "SKIP" {
			hasSkip = true
		}
		if indent == "" {
			observed[name] = verdict
		}
	}
	for _, planned := range job.spec.Tests {
		if _, ok := observed[planned]; !ok {
			return cohortResult{err: fmt.Errorf("planned test %q produced no top-level result event", planned)}
		}
	}

	// Verify both metadata and counter files were emitted into -test.gocoverdir.
	if err := verifyCoverDir(covDir); err != nil {
		return cohortResult{err: err}
	}

	decStart := time.Now()
	profPath := filepath.Join(covDir, "profile.txt")
	decCmd := exec.CommandContext(ctx, covdataBin, "textfmt", "-i="+covDir, "-o="+profPath)
	var decStderr bytes.Buffer
	decCmd.Stderr = &decStderr
	if err := decCmd.Run(); err != nil {
		return cohortResult{err: fmt.Errorf("covdata textfmt: %w (%s)", err, strings.TrimSpace(decStderr.String()))}
	}

	pf, err := os.Open(profPath)
	if err != nil {
		return cohortResult{err: fmt.Errorf("open profile: %w", err)}
	}
	syms, uncertainReasons, parseErr := parseTextfmtProfile(pf, modPath, spans)
	_ = pf.Close()
	decDur := time.Since(decStart)
	if parseErr != nil {
		return cohortResult{err: fmt.Errorf("parse textfmt profile: %w", parseErr)}
	}

	if warn := strings.TrimSpace(decStderr.String()); warn != "" {
		uncertainReasons = append(uncertainReasons, "covdata warning: "+warn)
	}
	if hasSkip {
		uncertainReasons = append(uncertainReasons, "contains skipped test or subtest")
	}
	for _, tname := range job.spec.Tests {
		if strings.HasPrefix(tname, "Fuzz") || strings.Contains(tname, "Homun") {
			uncertainReasons = append(uncertainReasons, "contains fuzz or randomized property test")
			break
		}
	}

	cohort := Cohort{
		ID:    job.cohortID,
		PkgID: job.pkg.pkgID,
		Name:  job.spec.Name,
		Tests: job.spec.Tests,
	}
	if len(uncertainReasons) > 0 {
		cohort.Uncertain = true
		cohort.UncertainReason = strings.Join(uncertainReasons, "; ")
	}
	return cohortResult{
		cohort:  cohort,
		symbols: syms,
		runDur:  runDur,
		decDur:  decDur,
	}
}

func setEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, prefix+value)
}

func resolveCovdataBin(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", "tool", "-n", "covdata")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("resolve go tool covdata: %w", err)
	}
	bin := strings.TrimSpace(string(out))
	if bin == "" {
		return "", fmt.Errorf("go tool -n covdata returned empty path")
	}
	return bin, nil
}

func verifyCoverDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read cover dir: %w", err)
	}
	var hasMeta, hasCounters bool
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "covmeta.") {
			hasMeta = true
		}
		if strings.HasPrefix(name, "covcounters.") {
			hasCounters = true
		}
	}
	if !hasMeta || !hasCounters {
		return fmt.Errorf("incomplete coverage output in %s (meta=%v, counters=%v)", dir, hasMeta, hasCounters)
	}
	return nil
}

func listPackagesWithTests(ctx context.Context, repoRoot, tags string, patterns []string) ([]listedPkg, error) {
	args := []string{"list", "-json=ImportPath,Dir,TestGoFiles,XTestGoFiles"}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	args = append(args, patterns...)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = repoRoot
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	var pkgs []listedPkg
	for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
		var lp listedPkg
		if err := dec.Decode(&lp); err != nil {
			return nil, err
		}
		if len(lp.TestGoFiles)+len(lp.XTestGoFiles) > 0 {
			pkgs = append(pkgs, lp)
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
		if isRunnableTestName(name) {
			tests = append(tests, name)
		}
	}
	return tests
}

func modulePath(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", "list", "-m")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("go list -m: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

func runPool[T any](workers int, items []T, fn func(T)) {
	if len(items) == 0 {
		return
	}
	ch := make(chan T)
	var wg sync.WaitGroup
	for range min(max(workers, 1), len(items)) {
		wg.Go(func() {
			for item := range ch {
				fn(item)
			}
		})
	}
	for _, item := range items {
		ch <- item
	}
	close(ch)
	wg.Wait()
}

func tailString(s string, maxChars int) string {
	if len(s) <= maxChars {
		return s
	}
	return s[len(s)-maxChars:]
}

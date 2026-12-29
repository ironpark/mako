package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

type planOptions struct {
	indexPath   string
	baseRef     string
	headRef     string
	outPath     string
	summaryPath string
	mode        string // "impact" | "shadow"
	tags        string
	baseDir     string // optional checkout of baseRef for unioning base package graph
}

func runPlanCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	var o planOptions
	fs.StringVar(&o.indexPath, "index", "", "path to gzipped tia-index.json.gz")
	fs.StringVar(&o.baseRef, "base", "HEAD^1", "base git ref (exact match against index.base_commit)")
	fs.StringVar(&o.headRef, "head", "HEAD", "head git ref")
	fs.StringVar(&o.outPath, "out", "plan.json", "output plan JSON path")
	fs.StringVar(&o.summaryPath, "summary", "", "optional Markdown summary path (e.g. $GITHUB_STEP_SUMMARY)")
	fs.StringVar(&o.mode, "mode", "impact", "plan mode: impact or shadow")
	fs.StringVar(&o.tags, "tags", "", "build tags")
	fs.StringVar(&o.baseDir, "base-dir", "", "optional checkout directory of base ref to union base package graph")
	if err := fs.Parse(args); err != nil {
		return err
	}
	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	return generatePlan(ctx, o, patterns)
}

func generatePlan(ctx context.Context, o planOptions, patterns []string) error {
	repoRoot, err := gitOutput(ctx, "", "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("resolve repo root: %w", err)
	}
	modPath, err := modulePath(ctx, repoRoot)
	if err != nil {
		return err
	}
	targetPkgs, err := listPackagesWithTests(ctx, repoRoot, o.tags, patterns)
	if err != nil {
		return err
	}
	targetSet := make(map[string]listedPkg, len(targetPkgs))
	targetOrder := make([]string, 0, len(targetPkgs))
	for _, lp := range targetPkgs {
		targetSet[lp.ImportPath] = lp
		targetOrder = append(targetOrder, lp.ImportPath)
	}
	slices.Sort(targetOrder)

	writeFallback := func(baseSHA, headSHA, reason string) error {
		p := &Plan{
			SchemaVersion:  SchemaVersion,
			Mode:           "full",
			BaseCommit:     baseSHA,
			HeadCommit:     headSHA,
			FallbackReason: reason,
			Packages:       make(map[string]PackagePlan, len(targetOrder)),
		}
		for _, pkg := range targetOrder {
			p.Packages[pkg] = PackagePlan{Mode: "all", Reason: reason}
		}
		if err := writePlanJSON(o.outPath, p); err != nil {
			return err
		}
		if o.summaryPath != "" {
			_ = appendPlanSummary(o.summaryPath, p)
		}
		fmt.Printf("testimpact plan: FALLBACK to full (%s)\n", reason)
		return nil
	}

	if o.mode != "impact" && o.mode != "shadow" {
		return writeFallback("", "", fmt.Sprintf("unknown plan mode %q", o.mode))
	}

	baseSHA, err := gitOutput(ctx, repoRoot, "rev-parse", "--verify", o.baseRef+"^{commit}")
	if err != nil {
		return writeFallback("", "", fmt.Sprintf("cannot resolve base ref %q: %v", o.baseRef, err))
	}
	headSHA, err := gitOutput(ctx, repoRoot, "rev-parse", "--verify", o.headRef+"^{commit}")
	if err != nil {
		return writeFallback(baseSHA, "", fmt.Sprintf("cannot resolve head ref %q: %v", o.headRef, err))
	}

	if o.indexPath == "" {
		return writeFallback(baseSHA, headSHA, "no index path supplied")
	}
	idx, err := readIndexGzip(o.indexPath)
	if err != nil {
		return writeFallback(baseSHA, headSHA, fmt.Sprintf("failed to load index: %v", err))
	}

	ident, err := currentBuildIdentity(ctx, o.tags)
	if err != nil {
		return writeFallback(baseSHA, headSHA, fmt.Sprintf("failed to determine build identity: %v", err))
	}
	if idx.BuildIdentity != ident {
		return writeFallback(baseSHA, headSHA, fmt.Sprintf("build identity mismatch (index=%+v current=%+v)", idx.BuildIdentity, ident))
	}
	if idx.BaseCommit != baseSHA {
		return writeFallback(baseSHA, headSHA, fmt.Sprintf("exact base commit mismatch (index=%s base=%s)", shortSHA(idx.BaseCommit), shortSHA(baseSHA)))
	}

	// Compute diff strictly via NUL-delimited --no-renames.
	diffCmd := exec.CommandContext(ctx, "git", "diff", "-z", "--name-status", "--no-renames", baseSHA, headSHA)
	diffCmd.Dir = repoRoot
	diffBytes, err := diffCmd.Output()
	if err != nil {
		return writeFallback(baseSHA, headSHA, fmt.Sprintf("git diff failed: %v", err))
	}
	changes, err := parseNameStatusZ(diffBytes)
	if err != nil {
		return writeFallback(baseSHA, headSHA, fmt.Sprintf("parse git diff: %v", err))
	}

	// Load HEAD package graph and union with BASE package graph so deleted files,
	// removed imports, and removed embed globs are represented in both trees.
	graph, err := loadPkgGraph(ctx, repoRoot, modPath, o.tags)
	if err != nil {
		return writeFallback(baseSHA, headSHA, fmt.Sprintf("load HEAD package graph: %v", err))
	}
	if o.baseDir != "" {
		baseGraph, err := loadPkgGraph(ctx, o.baseDir, modPath, o.tags)
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("load BASE package graph: %v", err))
		}
		graph.union(baseGraph)
	} else if baseSHA != headSHA {
		baseGraph, err := loadBasePkgGraphViaWorktree(ctx, repoRoot, baseSHA, modPath, o.tags)
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("load BASE package graph: %v", err))
		}
		graph.union(baseGraph)
	}

	// Build lookup maps from the index.
	pkgToCohorts := make(map[string][]Cohort, len(idx.Packages))
	for _, c := range idx.Cohorts {
		if c.PkgID < 0 || c.PkgID >= len(idx.Packages) {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("corrupt index: cohort %d has invalid pkg_id %d", c.ID, c.PkgID))
		}
		pkg := idx.Packages[c.PkgID]
		pkgToCohorts[pkg] = append(pkgToCohorts[pkg], c)
	}
	unindexedSet := make(map[string]struct{}, len(idx.UnindexedPackages))
	for _, up := range idx.UnindexedPackages {
		unindexedSet[up] = struct{}{}
	}

	// Track per-package decisions.
	allReasons := make(map[string]string)
	selectedTests := make(map[string]map[string]struct{})
	selectReasons := make(map[string]string)

	markAll := func(pkg, reason string) {
		if _, exists := allReasons[pkg]; !exists {
			allReasons[pkg] = reason
		}
	}
	addTests := func(pkg string, tests []string, reason string) {
		m := selectedTests[pkg]
		if m == nil {
			m = make(map[string]struct{})
			selectedTests[pkg] = m
		}
		for _, t := range tests {
			m[t] = struct{}{}
		}
		if _, exists := selectReasons[pkg]; !exists {
			selectReasons[pkg] = reason
		}
	}

	var wideClosureSeeds []string
	var touchedPkgs []string

	for _, ch := range changes {
		rel := filepath.ToSlash(ch.Path)
		if isGlobalInvalidationFile(rel) {
			return writeFallback(baseSHA, headSHA, "global invalidation file changed: "+rel)
		}

		// Non-import explicit asset rules.
		matchedAsset := false
		for _, rule := range defaultNonImportAssetRules {
			if (rule.Exact != "" && rel == rule.Exact) || (rule.Prefix != "" && strings.HasPrefix(rel, rule.Prefix)) {
				matchedAsset = true
				for _, suffix := range rule.ConsumerPkgSuffix {
					wideClosureSeeds = append(wideClosureSeeds, modPath+"/"+suffix)
				}
			}
		}

		// Embed file ownership (EmbedFiles ∪ TestEmbedFiles ∪ XTestEmbedFiles).
		if owners := graph.embedOwner[rel]; len(owners) > 0 {
			matchedAsset = true
			for owner := range owners {
				wideClosureSeeds = append(wideClosureSeeds, owner)
			}
		}

		pkgPath := importPathForFile(modPath, rel)
		if pkgPath != "" {
			touchedPkgs = append(touchedPkgs, pkgPath)
		}

		// Non-Go files.
		if !strings.HasSuffix(rel, ".go") {
			if matchedAsset {
				continue
			}
			// Files inside testdata/ belong to the enclosing Go package (and external binary consumers).
			if ownerPkg := enclosingTestdataPkg(modPath, rel, graph); ownerPkg != "" {
				markAll(ownerPkg, "testdata changed: "+rel)
				continue
			}
			// Non-Go files outside known non-code docs/android paths conservatively fall back.
			if isDocOnlyPath(rel) {
				continue
			}
			return writeFallback(baseSHA, headSHA, "unclassified non-Go file changed: "+rel)
		}

		// Generated protobuf files always widen via transitive reverse closure.
		if strings.HasSuffix(rel, ".pb.go") {
			wideClosureSeeds = append(wideClosureSeeds, pkgPath)
			continue
		}

		// Added, deleted, or type-changed Go files always widen.
		if ch.Status != "M" {
			if strings.HasSuffix(rel, "_test.go") {
				markAll(pkgPath, fmt.Sprintf("test file %s (%s)", ch.Status, rel))
			} else {
				wideClosureSeeds = append(wideClosureSeeds, pkgPath)
			}
			continue
		}

		baseSrc, err := gitShowFile(ctx, repoRoot, baseSHA, rel)
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("git show %s:%s failed: %v", shortSHA(baseSHA), rel, err))
		}
		headSrc, err := gitShowFile(ctx, repoRoot, headSHA, rel)
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("git show %s:%s failed: %v", shortSHA(headSHA), rel, err))
		}

		diffRes := classifyGoFileChange(baseSrc, headSrc, rel)
		if !diffRes.Isolated {
			if diffRes.TestOnly {
				markAll(pkgPath, fmt.Sprintf("%s: %s", rel, diffRes.Reason))
			} else {
				wideClosureSeeds = append(wideClosureSeeds, pkgPath)
			}
			continue
		}

		if diffRes.TestOnly {
			// Guard against edited TestXxx being called as a helper by another test.
			if lp, ok := targetSet[pkgPath]; ok && len(diffRes.ChangedFuncs) > 0 {
				sources := loadHeadTestSources(ctx, repoRoot, headSHA, lp, modPath)
				if isTestSymbolReferencedElsewhere(sources, diffRes.ChangedFuncs) {
					markAll(pkgPath, fmt.Sprintf("%s: edited test referenced by another test", rel))
					continue
				}
			}
			// Include the complete cohort(s) containing each modified test, plus any newly added tests.
			for _, tname := range diffRes.ChangedFuncs {
				foundCohort := false
				for _, c := range pkgToCohorts[pkgPath] {
					if slices.Contains(c.Tests, tname) {
						addTests(pkgPath, c.Tests, "modified test in "+rel)
						foundCohort = true
					}
				}
				if !foundCohort {
					markAll(pkgPath, fmt.Sprintf("modified test %s not found in index", tname))
				}
			}
			if len(diffRes.AddedTests) > 0 {
				addTests(pkgPath, diffRes.AddedTests, "added test in "+rel)
			}
			continue
		}

		// Isolated production function/method body edit: consult inverted index.
		for _, symKey := range diffRes.ChangedFuncs {
			cohortIDs, ok := idx.Symbols[symKey]
			if !ok || len(cohortIDs) == 0 {
				// Unindexed symbol -> conservative transitive reverse closure.
				wideClosureSeeds = append(wideClosureSeeds, pkgPath)
				continue
			}
			for _, cid := range cohortIDs {
				if cid < 0 || cid >= len(idx.Cohorts) {
					return writeFallback(baseSHA, headSHA, fmt.Sprintf("corrupt index: symbol %s references cohort %d", symKey, cid))
				}
				c := idx.Cohorts[cid]
				cPkg := idx.Packages[c.PkgID]
				addTests(cPkg, c.Tests, "dynamic hit: "+symKey)
			}
		}
		// Include any uncertain cohorts belonging to the edited package.
		for _, c := range pkgToCohorts[pkgPath] {
			if c.Uncertain {
				addTests(pkgPath, c.Tests, "uncertain cohort: "+c.UncertainReason)
			}
		}
	}

	// Check Executable -> Consumer rules (external `go build` binaries inside tests).
	touchedSet := make(map[string]struct{}, len(touchedPkgs)+len(wideClosureSeeds))
	for _, p := range touchedPkgs {
		touchedSet[p] = struct{}{}
	}
	for _, p := range wideClosureSeeds {
		touchedSet[p] = struct{}{}
	}
	for _, ec := range defaultExecutableConsumers {
		binPkg := modPath + "/" + ec.BinaryPkgSuffix
		deps := graph.transitiveForwardDeps(binPkg)
		triggered := false
		for dep := range deps {
			if _, hit := touchedSet[dep]; hit {
				triggered = true
				break
			}
		}
		if triggered {
			for _, consumerSuffix := range ec.ConsumerPkgSuffix {
				markAll(modPath+"/"+consumerSuffix, "external test binary input changed: "+ec.BinaryPkgSuffix)
			}
		}
	}

	// Expand transitive reverse closure for all structural / non-isolated changes.
	for _, pkg := range graph.transitiveReverseClosure(wideClosureSeeds) {
		markAll(pkg, "transitive reverse closure of structural/unindexed change")
	}

	// Ensure uncertain cohorts in any selected package are always included.
	for pkg := range selectedTests {
		for _, c := range pkgToCohorts[pkg] {
			if c.Uncertain {
				addTests(pkg, c.Tests, "uncertain cohort in affected package")
			}
		}
	}

	// Materialize final plan over the requested target packages.
	plan := &Plan{
		SchemaVersion: SchemaVersion,
		Mode:          o.mode,
		BaseCommit:    baseSHA,
		HeadCommit:    headSHA,
		Packages:      make(map[string]PackagePlan, len(targetOrder)),
	}

	var allCount, selectCount, buildOnlyCount int
	var selectedTotalTests, indexedTotalTests int

	for _, pkg := range targetOrder {
		if _, isUnindexed := unindexedSet[pkg]; isUnindexed || isUnindexedPackage(pkg, modPath) {
			plan.Packages[pkg] = PackagePlan{Mode: "all", Reason: "unindexed global invariant package"}
			allCount++
			continue
		}
		if reason, isAll := allReasons[pkg]; isAll {
			plan.Packages[pkg] = PackagePlan{Mode: "all", Reason: reason}
			allCount++
			continue
		}
		if testsSet := selectedTests[pkg]; len(testsSet) > 0 {
			tests := make([]string, 0, len(testsSet))
			for t := range testsSet {
				tests = append(tests, t)
			}
			slices.Sort(tests)
			plan.Packages[pkg] = PackagePlan{
				Mode:   "select",
				Tests:  tests,
				Reason: selectReasons[pkg],
			}
			selectCount++
			selectedTotalTests += len(tests)
			continue
		}
		// Package has no selected tests -> retain compile/link barrier.
		plan.Packages[pkg] = PackagePlan{Mode: "build_only", Reason: "no impacted tests (compile/link barrier kept)"}
		buildOnlyCount++
	}
	for _, ts := range idx.PkgAllTests {
		indexedTotalTests += len(ts)
	}

	if err := writePlanJSON(o.outPath, plan); err != nil {
		return err
	}
	if o.summaryPath != "" {
		if err := appendPlanSummary(o.summaryPath, plan); err != nil {
			fmt.Fprintln(os.Stderr, "testimpact plan: write summary:", err)
		}
	}
	fmt.Printf("testimpact plan[%s]: %d target pkgs -> %d all, %d select (%d tests), %d build_only (indexed total %d tests)\n",
		plan.Mode, len(targetOrder), allCount, selectCount, selectedTotalTests, buildOnlyCount, indexedTotalTests)
	return nil
}

func gitShowFile(ctx context.Context, repoRoot, commit, relPath string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", "show", commit+":"+relPath)
	cmd.Dir = repoRoot
	return cmd.Output()
}

func loadBasePkgGraphViaWorktree(ctx context.Context, repoRoot, baseSHA, modPath, tags string) (*pkgGraph, error) {
	tmpDir, err := os.MkdirTemp("", "testimpact-base-")
	if err != nil {
		return nil, err
	}
	defer func() {
		rm := exec.Command("git", "worktree", "remove", "--force", tmpDir)
		rm.Dir = repoRoot
		_ = rm.Run()
		_ = os.RemoveAll(tmpDir)
	}()
	add := exec.CommandContext(ctx, "git", "worktree", "add", "--detach", "--quiet", tmpDir, baseSHA)
	add.Dir = repoRoot
	if out, err := add.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("git worktree add %s: %w (%s)", shortSHA(baseSHA), err, strings.TrimSpace(string(out)))
	}
	return loadPkgGraph(ctx, tmpDir, modPath, tags)
}

func loadHeadTestSources(ctx context.Context, repoRoot, headSHA string, lp listedPkg, modPath string) map[string][]byte {
	pkgRel := strings.TrimPrefix(lp.ImportPath, modPath)
	pkgRel = strings.TrimPrefix(pkgRel, "/")
	out := make(map[string][]byte, len(lp.TestGoFiles)+len(lp.XTestGoFiles))
	for _, name := range append(slices.Clone(lp.TestGoFiles), lp.XTestGoFiles...) {
		rel := path.Join(pkgRel, name)
		src, err := gitShowFile(ctx, repoRoot, headSHA, rel)
		if err == nil {
			out[rel] = src
		}
	}
	return out
}

func importPathForFile(modPath, relPath string) string {
	dir := path.Dir(relPath)
	if dir == "." || dir == "" {
		return modPath
	}
	return modPath + "/" + dir
}

func enclosingTestdataPkg(modPath, relPath string, g *pkgGraph) string {
	idx := strings.Index(relPath, "/testdata/")
	if idx < 0 {
		if strings.HasPrefix(relPath, "testdata/") {
			return modPath
		}
		return ""
	}
	candidate := modPath + "/" + relPath[:idx]
	if g != nil && g.nodes[candidate] != nil {
		return candidate
	}
	return candidate
}

func isDocOnlyPath(relPath string) bool {
	switch relPath {
	case "README.md", "README.ko.md", "CHANGELOG.md", "DEVELOP.md", "SECURITY.md", "AGENTS.md", "app/README.md":
		return true
	}
	if strings.HasPrefix(relPath, "docs/") && relPath != "docs/plugins.md" {
		return true
	}
	return false
}

func shortSHA(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

func appendPlanSummary(summaryPath string, p *Plan) error {
	f, err := os.OpenFile(summaryPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	var b strings.Builder
	fmt.Fprintf(&b, "### Test Impact Plan (`%s`)\n\n", p.Mode)
	if p.FallbackReason != "" {
		fmt.Fprintf(&b, "- **Fallback**: `%s`\n\n", p.FallbackReason)
		_, err = f.WriteString(b.String())
		return err
	}
	var nAll, nSel, nBuild, nTests int
	for _, pp := range p.Packages {
		switch pp.Mode {
		case "all":
			nAll++
		case "select":
			nSel++
			nTests += len(pp.Tests)
		case "build_only":
			nBuild++
		}
	}
	fmt.Fprintf(&b, "- Base `%s` → Head `%s`: **%d all**, **%d select** (%d tests), **%d build_only**\n\n",
		shortSHA(p.BaseCommit), shortSHA(p.HeadCommit), nAll, nSel, nTests, nBuild)
	_, err = f.WriteString(b.String())
	return err
}

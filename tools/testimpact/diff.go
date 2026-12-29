package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os/exec"
	"path"
	"slices"
	"strings"
)

// FileChange represents one entry from `git diff -z --name-status --no-renames`.
type FileChange struct {
	Status string // A, M, D, T, etc.
	Path   string
}

// parseNameStatusZ parses NUL-delimited `git diff -z --name-status --no-renames` output.
func parseNameStatusZ(data []byte) ([]FileChange, error) {
	if len(data) == 0 {
		return nil, nil
	}
	parts := bytes.Split(data, []byte{0})
	// Trailing NUL produces a final empty element.
	if len(parts) > 0 && len(parts[len(parts)-1]) == 0 {
		parts = parts[:len(parts)-1]
	}
	var out []FileChange
	for i := 0; i < len(parts); {
		status := string(parts[i])
		if status == "" {
			return nil, fmt.Errorf("empty git status token at index %d", i)
		}
		i++
		// Rename/copy statuses (if ever produced) carry two paths; handle both sides.
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			if i+1 >= len(parts) {
				return nil, fmt.Errorf("truncated rename/copy record for status %q", status)
			}
			p1, p2 := string(parts[i]), string(parts[i+1])
			if p1 == "" || p2 == "" {
				return nil, fmt.Errorf("empty path in rename/copy record for status %q", status)
			}
			out = append(out, FileChange{Status: "D", Path: p1}, FileChange{Status: "A", Path: p2})
			i += 2
			continue
		}
		if i >= len(parts) {
			return nil, fmt.Errorf("missing path after status %q", status)
		}
		p := string(parts[i])
		if p == "" {
			return nil, fmt.Errorf("empty path after status %q", status)
		}
		out = append(out, FileChange{Status: status, Path: p})
		i++
	}
	return out, nil
}

// GoDiffResult classifies the difference between base and head versions of a Go file.
type GoDiffResult struct {
	Isolated     bool     // true only when strictly proven to be isolated function/method body edits (or test additions)
	Reason       string   // non-empty explanation when Isolated is false
	ChangedFuncs []string // BASE symbol keys (for non-test files) or Test/Fuzz/Example names (for *_test.go)
	AddedTests   []string // newly added Test/Fuzz/Example names (for *_test.go only)
	TestOnly     bool
}

// classifyGoFileChange compares baseSrc and headSrc of relPath using Go ASTs.
// It proves whether the edit is strictly an isolated function/method body edit
// (or for *_test.go, isolated Test/Fuzz/Example body edits/additions). Any
// structural, declaration, import, directive, build-tag, embed, init, or
// signature change returns Isolated=false.
func classifyGoFileChange(baseSrc, headSrc []byte, relPath string) GoDiffResult {
	isTest := strings.HasSuffix(relPath, "_test.go")

	baseFset := token.NewFileSet()
	baseFile, err := parser.ParseFile(baseFset, relPath, baseSrc, parser.ParseComments)
	if err != nil {
		return GoDiffResult{Isolated: false, Reason: fmt.Sprintf("parse base %s: %v", relPath, err), TestOnly: isTest}
	}
	headFset := token.NewFileSet()
	headFile, err := parser.ParseFile(headFset, relPath, headSrc, parser.ParseComments)
	if err != nil {
		return GoDiffResult{Isolated: false, Reason: fmt.Sprintf("parse head %s: %v", relPath, err), TestOnly: isTest}
	}

	if baseFile.Name.Name != headFile.Name.Name {
		return GoDiffResult{Isolated: false, Reason: "package name changed", TestOnly: isTest}
	}

	if !slices.Equal(extractSemanticComments(baseFile, isTest), extractSemanticComments(headFile, isTest)) {
		return GoDiffResult{Isolated: false, Reason: "semantic directive/build/embed/output comment changed", TestOnly: isTest}
	}

	if !slices.Equal(canonicalImports(baseFile), canonicalImports(headFile)) {
		return GoDiffResult{Isolated: false, Reason: "imports changed", TestOnly: isTest}
	}

	if !slices.Equal(canonicalNonFuncDecls(baseFset, baseFile), canonicalNonFuncDecls(headFset, headFile)) {
		return GoDiffResult{Isolated: false, Reason: "type/const/var declaration changed", TestOnly: isTest}
	}

	baseFuncs := extractFuncEntries(baseFset, baseFile, relPath)
	headFuncs := extractFuncEntries(headFset, headFile, relPath)

	if isTest {
		return classifyTestFuncs(baseFuncs, headFuncs)
	}
	return classifyProdFuncs(baseFuncs, headFuncs)
}

type funcEntry struct {
	name      string
	sig       string
	body      string
	symbolKey string
	isInit    bool
	isBlank   bool
}

func classifyProdFuncs(baseFuncs, headFuncs []funcEntry) GoDiffResult {
	if len(baseFuncs) != len(headFuncs) {
		return GoDiffResult{Isolated: false, Reason: "function added or removed"}
	}
	baseBySig := make(map[string]funcEntry, len(baseFuncs))
	for _, bf := range baseFuncs {
		if bf.isBlank {
			return GoDiffResult{Isolated: false, Reason: "blank function present"}
		}
		if _, dup := baseBySig[bf.sig]; dup && !bf.isInit {
			return GoDiffResult{Isolated: false, Reason: "duplicate function signature"}
		}
		if !bf.isInit {
			baseBySig[bf.sig] = bf
		}
	}

	// Compare init() functions strictly in declaration order.
	var baseInits, headInits []funcEntry
	for _, bf := range baseFuncs {
		if bf.isInit {
			baseInits = append(baseInits, bf)
		}
	}
	for _, hf := range headFuncs {
		if hf.isInit {
			headInits = append(headInits, hf)
		}
	}
	if len(baseInits) != len(headInits) {
		return GoDiffResult{Isolated: false, Reason: "init() added or removed"}
	}
	for i := range baseInits {
		if baseInits[i].body != headInits[i].body {
			return GoDiffResult{Isolated: false, Reason: "init() body changed"}
		}
	}

	var changed []string
	seen := make(map[string]struct{}, len(headFuncs))
	for _, hf := range headFuncs {
		if hf.isInit {
			continue
		}
		if hf.isBlank {
			return GoDiffResult{Isolated: false, Reason: "blank function present"}
		}
		bf, ok := baseBySig[hf.sig]
		if !ok {
			return GoDiffResult{Isolated: false, Reason: "function signature changed or renamed: " + hf.name}
		}
		if _, dup := seen[hf.sig]; dup {
			return GoDiffResult{Isolated: false, Reason: "duplicate function signature in head"}
		}
		seen[hf.sig] = struct{}{}
		if bf.body != hf.body {
			changed = append(changed, bf.symbolKey)
		}
	}
	if len(seen) != len(baseBySig) {
		return GoDiffResult{Isolated: false, Reason: "function removed"}
	}
	slices.Sort(changed)
	return GoDiffResult{
		Isolated:     true,
		ChangedFuncs: changed,
	}
}

func classifyTestFuncs(baseFuncs, headFuncs []funcEntry) GoDiffResult {
	baseBySig := make(map[string]funcEntry, len(baseFuncs))
	var baseInits, headInits []funcEntry
	for _, bf := range baseFuncs {
		if bf.isInit {
			baseInits = append(baseInits, bf)
			continue
		}
		if bf.isBlank {
			return GoDiffResult{Isolated: false, Reason: "blank function in test file", TestOnly: true}
		}
		if _, dup := baseBySig[bf.sig]; dup {
			return GoDiffResult{Isolated: false, Reason: "duplicate function signature in test file", TestOnly: true}
		}
		baseBySig[bf.sig] = bf
	}
	for _, hf := range headFuncs {
		if hf.isInit {
			headInits = append(headInits, hf)
		}
	}
	if len(baseInits) != len(headInits) {
		return GoDiffResult{Isolated: false, Reason: "init() changed in test file", TestOnly: true}
	}
	for i := range baseInits {
		if baseInits[i].body != headInits[i].body {
			return GoDiffResult{Isolated: false, Reason: "init() body changed in test file", TestOnly: true}
		}
	}

	seen := make(map[string]struct{}, len(baseBySig))
	var changedTests []string
	var addedTests []string

	for _, hf := range headFuncs {
		if hf.isInit {
			continue
		}
		if hf.isBlank {
			return GoDiffResult{Isolated: false, Reason: "blank function in test file", TestOnly: true}
		}
		bf, existed := baseBySig[hf.sig]
		if !existed {
			if isStandaloneTestEntry(hf.name, hf.sig) {
				addedTests = append(addedTests, hf.name)
				continue
			}
			return GoDiffResult{Isolated: false, Reason: "test helper or TestMain added/changed: " + hf.name, TestOnly: true}
		}
		seen[hf.sig] = struct{}{}
		if bf.body != hf.body {
			if !isStandaloneTestEntry(hf.name, hf.sig) {
				return GoDiffResult{Isolated: false, Reason: "shared test helper or TestMain body changed: " + hf.name, TestOnly: true}
			}
			changedTests = append(changedTests, hf.name)
		}
	}
	// Any removed function (including removed tests or helpers) widens to package all.
	if len(seen) != len(baseBySig) {
		return GoDiffResult{Isolated: false, Reason: "function or test removed from test file", TestOnly: true}
	}

	slices.Sort(changedTests)
	slices.Sort(addedTests)
	return GoDiffResult{
		Isolated:     true,
		ChangedFuncs: changedTests,
		AddedTests:   addedTests,
		TestOnly:     true,
	}
}

func isStandaloneTestEntry(name, sig string) bool {
	if name == "TestMain" {
		return false
	}
	if !isRunnableTestName(name) {
		return false
	}
	// Methods on test structs are helpers, not runnable top-level tests.
	return strings.HasPrefix(sig, "func "+name+"(")
}

func extractSemanticComments(file *ast.File, isTest bool) []string {
	var out []string
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			t := strings.TrimSpace(c.Text)
			switch {
			case strings.HasPrefix(t, "//go:"),
				strings.HasPrefix(t, "// +build"),
				strings.HasPrefix(t, "//+build"),
				strings.HasPrefix(t, "//line "),
				strings.HasPrefix(t, "/*line "),
				strings.HasPrefix(t, "//export "),
				strings.Contains(t, "#cgo"):
				out = append(out, t)
			case isTest && (strings.HasPrefix(t, "// Output:") || strings.HasPrefix(t, "// Unordered output:")):
				out = append(out, t)
			}
		}
	}
	return out
}

func canonicalImports(file *ast.File) []string {
	var out []string
	for _, imp := range file.Imports {
		alias := ""
		if imp.Name != nil {
			alias = imp.Name.Name
		}
		out = append(out, alias+" "+imp.Path.Value)
	}
	slices.Sort(out)
	return out
}

func canonicalNonFuncDecls(fset *token.FileSet, file *ast.File) []string {
	var out []string
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok == token.IMPORT {
			continue
		}
		for _, spec := range gd.Specs {
			// Strip comments by formatting each spec individually with a clean AST clone.
			out = append(out, formatNodeNoComments(fset, &ast.GenDecl{Tok: gd.Tok, Specs: []ast.Spec{spec}}))
		}
	}
	slices.Sort(out)
	return out
}

func extractFuncEntries(fset *token.FileSet, file *ast.File, relPath string) []funcEntry {
	var out []funcEntry
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		sigDecl := &ast.FuncDecl{
			Recv: fn.Recv,
			Name: fn.Name,
			Type: fn.Type,
		}
		sig := formatNodeNoComments(fset, sigDecl)
		body := ""
		if fn.Body != nil {
			body = formatNodeNoComments(fset, fn.Body)
		}
		pos := fset.PositionFor(fn.Pos(), false)
		out = append(out, funcEntry{
			name:      fn.Name.Name,
			sig:       sig,
			body:      body,
			symbolKey: funcSymbolKey(relPath, fn, pos),
			isInit:    fn.Recv == nil && fn.Name.Name == "init",
			isBlank:   fn.Recv == nil && fn.Name.Name == "_",
		})
	}
	return out
}

func formatNodeNoComments(fset *token.FileSet, node any) string {
	var buf bytes.Buffer
	// printer.Fprint without CommentedNode strips all non-semantic comments.
	_ = printer.Fprint(&buf, fset, node)
	return buf.String()
}

// isTestSymbolReferencedElsewhere returns true if any edited TestXxx name is
// referenced as an identifier inside another FuncDecl of the package's test files.
func isTestSymbolReferencedElsewhere(testFileSources map[string][]byte, editedTests []string) bool {
	if len(editedTests) == 0 {
		return false
	}
	targets := make(map[string]struct{}, len(editedTests))
	for _, t := range editedTests {
		targets[t] = struct{}{}
	}
	fset := token.NewFileSet()
	for name, src := range testFileSources {
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			return true // fail closed (widen)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			enclosing := fn.Name.Name
			referenced := false
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				if _, match := targets[id.Name]; match && id.Name != enclosing {
					referenced = true
					return false
				}
				return true
			})
			if referenced {
				return true
			}
		}
	}
	return false
}

// pkgGraphNode holds one package's dependency and embed metadata from `go list`.
type pkgGraphNode struct {
	ImportPath      string   `json:"ImportPath"`
	Dir             string   `json:"Dir"`
	Imports         []string `json:"Imports"`
	TestImports     []string `json:"TestImports"`
	XTestImports    []string `json:"XTestImports"`
	EmbedFiles      []string `json:"EmbedFiles"`
	TestEmbedFiles  []string `json:"TestEmbedFiles"`
	XTestEmbedFiles []string `json:"XTestEmbedFiles"`
}

// pkgGraph represents the package dependency graph (possibly unioned across
// BASE and HEAD revisions).
type pkgGraph struct {
	modPath    string
	nodes      map[string]*pkgGraphNode
	revDeps    map[string]map[string]struct{} // dep -> direct importers (Imports ∪ TestImports ∪ XTestImports)
	embedOwner map[string]map[string]struct{} // repo-relative embed path -> owning packages
}

func loadPkgGraph(ctx context.Context, dir, modPath, tags string) (*pkgGraph, error) {
	args := []string{
		"list",
		"-json=ImportPath,Dir,Imports,TestImports,XTestImports,EmbedFiles,TestEmbedFiles,XTestEmbedFiles",
	}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	args = append(args, "./...")
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list package graph: %w", err)
	}
	var nodes []pkgGraphNode
	for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
		var n pkgGraphNode
		if err := dec.Decode(&n); err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	g := buildPkgGraph(modPath, nodes)

	// Explicitly include external test binaries under testdata/ (which `./...`
	// skips by Go convention) so their transitive imports are visible in the graph.
	for _, ec := range defaultExecutableConsumers {
		binPkg := modPath + "/" + ec.BinaryPkgSuffix
		if g.nodes[binPkg] != nil {
			continue
		}
		extraArgs := []string{
			"list",
			"-json=ImportPath,Dir,Imports,TestImports,XTestImports,EmbedFiles,TestEmbedFiles,XTestEmbedFiles",
		}
		if tags != "" {
			extraArgs = append(extraArgs, "-tags", tags)
		}
		extraArgs = append(extraArgs, "./"+ec.BinaryPkgSuffix)
		extraCmd := exec.CommandContext(ctx, "go", extraArgs...)
		extraCmd.Dir = dir
		if extraOut, err := extraCmd.Output(); err == nil {
			var extraNodes []pkgGraphNode
			for dec := json.NewDecoder(bytes.NewReader(extraOut)); dec.More(); {
				var n pkgGraphNode
				if err := dec.Decode(&n); err == nil {
					extraNodes = append(extraNodes, n)
				}
			}
			g.mergeNodes(extraNodes)
		}
	}
	return g, nil
}

func buildPkgGraph(modPath string, nodes []pkgGraphNode) *pkgGraph {
	g := &pkgGraph{
		modPath:    modPath,
		nodes:      make(map[string]*pkgGraphNode, len(nodes)),
		revDeps:    make(map[string]map[string]struct{}, len(nodes)),
		embedOwner: make(map[string]map[string]struct{}),
	}
	g.mergeNodes(nodes)
	return g
}

func (g *pkgGraph) mergeNodes(nodes []pkgGraphNode) {
	for i := range nodes {
		n := nodes[i]
		g.nodes[n.ImportPath] = &n
		addEdges := func(deps []string) {
			for _, dep := range deps {
				if dep == n.ImportPath {
					continue
				}
				m := g.revDeps[dep]
				if m == nil {
					m = make(map[string]struct{})
					g.revDeps[dep] = m
				}
				m[n.ImportPath] = struct{}{}
			}
		}
		addEdges(n.Imports)
		addEdges(n.TestImports)
		addEdges(n.XTestImports)

		pkgRel := strings.TrimPrefix(n.ImportPath, g.modPath)
		pkgRel = strings.TrimPrefix(pkgRel, "/")
		addEmbeds := func(files []string) {
			for _, ef := range files {
				rel := path.Clean(path.Join(pkgRel, ef))
				m := g.embedOwner[rel]
				if m == nil {
					m = make(map[string]struct{})
					g.embedOwner[rel] = m
				}
				m[n.ImportPath] = struct{}{}
			}
		}
		addEmbeds(n.EmbedFiles)
		addEmbeds(n.TestEmbedFiles)
		addEmbeds(n.XTestEmbedFiles)
	}
}

func (g *pkgGraph) union(other *pkgGraph) {
	if other == nil {
		return
	}
	for k, n := range other.nodes {
		if _, exists := g.nodes[k]; !exists {
			g.nodes[k] = n
		}
	}
	for dep, importers := range other.revDeps {
		m := g.revDeps[dep]
		if m == nil {
			m = make(map[string]struct{})
			g.revDeps[dep] = m
		}
		for imp := range importers {
			m[imp] = struct{}{}
		}
	}
	for ef, owners := range other.embedOwner {
		m := g.embedOwner[ef]
		if m == nil {
			m = make(map[string]struct{})
			g.embedOwner[ef] = m
		}
		for owner := range owners {
			m[owner] = struct{}{}
		}
	}
}

// transitiveReverseClosure returns all packages that transitively depend on any
// seed package (including the seeds themselves and traversing intermediate
// packages even if they have no tests).
func (g *pkgGraph) transitiveReverseClosure(seeds []string) []string {
	visited := make(map[string]struct{}, len(seeds))
	queue := make([]string, 0, len(seeds))
	for _, s := range seeds {
		if s == "" {
			continue
		}
		if _, ok := visited[s]; !ok {
			visited[s] = struct{}{}
			queue = append(queue, s)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for importer := range g.revDeps[cur] {
			if _, ok := visited[importer]; !ok {
				visited[importer] = struct{}{}
				queue = append(queue, importer)
			}
		}
	}
	out := make([]string, 0, len(visited))
	for p := range visited {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

// transitiveForwardDeps returns all transitive package dependencies of rootPkg
// (including rootPkg itself) inside the module.
func (g *pkgGraph) transitiveForwardDeps(rootPkg string) map[string]struct{} {
	visited := make(map[string]struct{})
	queue := []string{rootPkg}
	visited[rootPkg] = struct{}{}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		n := g.nodes[cur]
		if n == nil {
			continue
		}
		for _, dep := range n.Imports {
			if _, ok := visited[dep]; !ok {
				visited[dep] = struct{}{}
				queue = append(queue, dep)
			}
		}
	}
	return visited
}

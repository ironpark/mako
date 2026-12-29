package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const defaultMaxCohortTests = 24

// CohortSpec describes one deterministic process-level cohort within a package.
type CohortSpec struct {
	Name  string
	Tests []string
}

// buildStableCohorts partitions discovered test names (from `-test.list .`)
// deterministically by their declaring `*_test.go` source file, sub-splitting
// large files by maxTests and maxRunArgBytes. Unlike timing-based partitioning,
// cohort membership depends solely on the source files.
func buildStableCohorts(pkgDir string, testFiles, xtestFiles, discovered []string, maxTests int) ([]CohortSpec, error) {
	if len(discovered) == 0 {
		return nil, nil
	}
	if maxTests <= 0 {
		maxTests = defaultMaxCohortTests
	}

	testToFile := make(map[string]string, len(discovered))
	fset := token.NewFileSet()
	allFiles := make([]string, 0, len(testFiles)+len(xtestFiles))
	allFiles = append(allFiles, testFiles...)
	allFiles = append(allFiles, xtestFiles...)
	slices.Sort(allFiles)

	for _, name := range allFiles {
		path := filepath.Join(pkgDir, name)
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil {
				continue
			}
			fnName := fn.Name.Name
			if isRunnableTestName(fnName) {
				testToFile[fnName] = name
			}
		}
	}

	byFile := make(map[string][]string)
	for _, tname := range discovered {
		fileName := testToFile[tname]
		if fileName == "" {
			fileName = "_other"
		}
		byFile[fileName] = append(byFile[fileName], tname)
	}

	fileNames := make([]string, 0, len(byFile))
	for k := range byFile {
		fileNames = append(fileNames, k)
	}
	slices.Sort(fileNames)

	var cohorts []CohortSpec
	for _, fname := range fileNames {
		tests := byFile[fname]
		slices.Sort(tests)
		chunks := splitCohortChunk(tests, maxTests, maxRunArgBytes)
		for i, chunk := range chunks {
			cname := fname
			if len(chunks) > 1 {
				cname = fmt.Sprintf("%s#%d", fname, i+1)
			}
			cohorts = append(cohorts, CohortSpec{
				Name:  cname,
				Tests: chunk,
			})
		}
	}
	return cohorts, nil
}

func splitCohortChunk(tests []string, maxTests, maxBytes int) [][]string {
	var chunks [][]string
	var cur []string
	curBytes := 4 // "^(" + ")$"
	for _, name := range tests {
		add := len(regexp.QuoteMeta(name)) + 1
		if len(cur) > 0 && (len(cur) >= maxTests || curBytes+add > maxBytes) {
			chunks = append(chunks, cur)
			cur = nil
			curBytes = 4
		}
		cur = append(cur, name)
		curBytes += add
	}
	if len(cur) > 0 {
		chunks = append(chunks, cur)
	}
	return chunks
}

func isRunnableTestName(name string) bool {
	return strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Fuzz") || strings.HasPrefix(name, "Example")
}

func anchoredRunRegexp(tests []string) string {
	quoted := make([]string, len(tests))
	for i, name := range tests {
		quoted[i] = regexp.QuoteMeta(name)
	}
	return "^(" + strings.Join(quoted, "|") + ")$"
}

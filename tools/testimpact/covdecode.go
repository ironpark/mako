package main

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

type funcSpan struct {
	key       string
	startLine int
	startCol  int
	endLine   int
	endCol    int
}

type fileSpans struct {
	relPath          string
	hasLineDirective bool
	funcs            []funcSpan
}

// astSpanIndex caches parsed top-level FuncDecl spans for repository Go files.
type astSpanIndex struct {
	repoRoot string
	mu       sync.Mutex
	files    map[string]*fileSpans
}

func newASTSpanIndex(repoRoot string) *astSpanIndex {
	return &astSpanIndex{
		repoRoot: repoRoot,
		files:    make(map[string]*fileSpans),
	}
}

func (idx *astSpanIndex) load(relPath string) (*fileSpans, error) {
	idx.mu.Lock()
	if fs, ok := idx.files[relPath]; ok {
		idx.mu.Unlock()
		return fs, nil
	}
	idx.mu.Unlock()

	abs := filepath.Join(idx.repoRoot, filepath.FromSlash(relPath))
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, abs, nil, parser.ParseComments)
	if err != nil {
		return nil, err
	}

	fs := &fileSpans{relPath: relPath}
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//line ") || strings.HasPrefix(c.Text, "/*line ") {
				fs.hasLineDirective = true
			}
		}
	}

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		startPos := fset.PositionFor(fn.Pos(), false)
		endPos := fset.PositionFor(fn.End(), false)
		fs.funcs = append(fs.funcs, funcSpan{
			key:       funcSymbolKey(relPath, fn, startPos),
			startLine: startPos.Line,
			startCol:  startPos.Column,
			endLine:   endPos.Line,
			endCol:    endPos.Column,
		})
	}

	idx.mu.Lock()
	idx.files[relPath] = fs
	idx.mu.Unlock()
	return fs, nil
}

// funcSymbolKey creates a canonical symbol key for a top-level FuncDecl.
// Pointer/value and generic receiver forms normalize to their base type name,
// and source line/col disambiguate same-line methods and multiple init() decls.
func funcSymbolKey(relPath string, fn *ast.FuncDecl, pos token.Position) string {
	var name string
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		recv := receiverBaseName(fn.Recv.List[0].Type)
		name = recv + "." + fn.Name.Name
	} else {
		name = fn.Name.Name
	}
	return fmt.Sprintf("%s::%s@L%d:C%d", relPath, name, pos.Line, pos.Column)
}

func receiverBaseName(expr ast.Expr) string {
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.Ident:
			return e.Name
		default:
			return "_"
		}
	}
}

func posLessOrEqual(l1, c1, l2, c2 int) bool {
	if l1 != l2 {
		return l1 < l2
	}
	return c1 <= c2
}

func spansOverlap(s1L, s1C, e1L, e1C, s2L, s2C, e2L, e2C int) bool {
	return posLessOrEqual(s1L, s1C, e2L, e2C) && posLessOrEqual(s2L, s2C, e1L, e1C)
}

// parseTextfmtProfile decodes `go tool covdata textfmt` output into canonical
// enclosing declaration keys. Only blocks with count > 0 are included. Any
// malformed record, unmapped module file, or `//line` directive is surfaced in
// uncertainReasons rather than silently dropped.
func parseTextfmtProfile(r io.Reader, modPath string, spans *astSpanIndex) ([]string, []string, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("empty coverage profile")
	}
	header := strings.TrimSpace(sc.Text())
	if !strings.HasPrefix(header, "mode: ") {
		return nil, nil, fmt.Errorf("invalid coverage header %q", header)
	}

	modPrefix := modPath + "/"
	hitSet := make(map[string]struct{})
	uncertainSet := make(map[string]struct{})

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		// Format: <file>:<startLine>.<startCol>,<endLine>.<endCol> <numStmt> <count>
		fields := strings.Fields(line)
		if len(fields) != 3 {
			uncertainSet["malformed covdata textfmt line"] = struct{}{}
			continue
		}
		count, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil {
			uncertainSet["unparseable coverage count"] = struct{}{}
			continue
		}
		if count <= 0 {
			continue
		}

		loc := fields[0]
		colon := strings.LastIndexByte(loc, ':')
		if colon <= 0 {
			uncertainSet["malformed coverage location"] = struct{}{}
			continue
		}
		fileRef := loc[:colon]
		spanPart := loc[colon+1:]

		// Ignore stdlib or external module files not in this repository.
		if !strings.HasPrefix(fileRef, modPrefix) {
			continue
		}
		relPath := strings.TrimPrefix(fileRef, modPrefix)

		sL, sC, eL, eC, ok := parseBlockSpan(spanPart)
		if !ok {
			uncertainSet["malformed coverage span in "+relPath] = struct{}{}
			continue
		}

		fs, err := spans.load(relPath)
		if err != nil {
			uncertainSet["failed to parse "+relPath] = struct{}{}
			continue
		}
		if fs.hasLineDirective {
			uncertainSet["line directive in "+relPath] = struct{}{}
		}

		matched := false
		for _, fn := range fs.funcs {
			if spansOverlap(fn.startLine, fn.startCol, fn.endLine, fn.endCol, sL, sC, eL, eC) {
				hitSet[fn.key] = struct{}{}
				matched = true
			}
		}
		if !matched {
			// Executed code outside any top-level FuncDecl (e.g., var x = func() {...}()).
			hitSet[relPath+"::__pkg_init__"] = struct{}{}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}

	symbols := make([]string, 0, len(hitSet))
	for k := range hitSet {
		symbols = append(symbols, k)
	}
	slices.Sort(symbols)

	uncertain := make([]string, 0, len(uncertainSet))
	for k := range uncertainSet {
		uncertain = append(uncertain, k)
	}
	slices.Sort(uncertain)
	return symbols, uncertain, nil
}

func parseBlockSpan(span string) (sL, sC, eL, eC int, ok bool) {
	startStr, endStr, found := strings.Cut(span, ",")
	if !found {
		return 0, 0, 0, 0, false
	}
	var ok1, ok2 bool
	sL, sC, ok1 = parseLineCol(startStr)
	eL, eC, ok2 = parseLineCol(endStr)
	return sL, sC, eL, eC, ok1 && ok2
}

func parseLineCol(s string) (int, int, bool) {
	lStr, cStr, found := strings.Cut(s, ".")
	if !found {
		return 0, 0, false
	}
	l, err1 := strconv.Atoi(lStr)
	c, err2 := strconv.Atoi(cStr)
	if err1 != nil || err2 != nil || l <= 0 || c <= 0 {
		return 0, 0, false
	}
	return l, c, true
}

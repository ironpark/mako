package gui

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/app/gui/iconset"
)

// TestBundledIconsPresent walks all non-test Go sources under internal/app/gui
// and verifies that every icon name passed directly or through local variables
// to icon/iconButton/iconColored/iconset.Icon/iconset.Load is bundled in iconset
// and parses cleanly. This prevents runtime panics from unbundled icon names.
func TestBundledIconsPresent(t *testing.T) {
	fset := token.NewFileSet()
	checked := map[string]bool{}
	checkName := func(pos token.Pos, name string) {
		if name == "" {
			return
		}
		if !iconset.Has(name) {
			t.Errorf("%s: icon %q is not bundled in internal/app/gui/iconset/icons", fset.Position(pos), name)
			return
		}
		if !checked[name] {
			checked[name] = true
			if _, err := iconset.Load(name); err != nil {
				t.Errorf("%s: icon %q failed to load: %v", fset.Position(pos), name, err)
			}
		}
	}

	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			// Collect string literals assigned to local variables inside this function
			// (including nested closures) so patterns like:
			//   glyph := "panel-top-open"
			//   if open { glyph = "panel-top-close" }
			//   iconButton(glyph, ...)
			// are validated statically.
			varValues := map[string][]ast.Expr{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch s := n.(type) {
				case *ast.AssignStmt:
					for i, lhs := range s.Lhs {
						if id, ok := lhs.(*ast.Ident); ok && i < len(s.Rhs) {
							varValues[id.Name] = append(varValues[id.Name], s.Rhs[i])
						}
					}
				case *ast.ValueSpec:
					for i, name := range s.Names {
						if i < len(s.Values) {
							varValues[name.Name] = append(varValues[name.Name], s.Values[i])
						}
					}
				}
				return true
			})

			var inspectExpr func(e ast.Expr, seen map[string]bool)
			inspectExpr = func(e ast.Expr, seen map[string]bool) {
				switch x := e.(type) {
				case *ast.BasicLit:
					if x.Kind == token.STRING {
						if s, err := strconv.Unquote(x.Value); err == nil {
							checkName(x.Pos(), s)
						}
					}
				case *ast.Ident:
					if seen[x.Name] {
						return
					}
					seen[x.Name] = true
					for _, rhs := range varValues[x.Name] {
						inspectExpr(rhs, seen)
					}
				case *ast.CallExpr:
					if isPickCall(x) && len(x.Args) == 3 {
						inspectExpr(x.Args[1], seen)
						inspectExpr(x.Args[2], seen)
					}
				}
			}

			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 || !isIconLookupCall(call) {
					return true
				}
				inspectExpr(call.Args[0], map[string]bool{})
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(checked) == 0 {
		t.Fatal("expected to verify bundled icons, found none")
	}
}

func isIconLookupCall(call *ast.CallExpr) bool {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		switch fn.Name {
		case "icon", "iconButton", "iconColored", "pluginIcon":
			return true
		}
	case *ast.SelectorExpr:
		if pkg, ok := fn.X.(*ast.Ident); ok && pkg.Name == "iconset" {
			switch fn.Sel.Name {
			case "Icon", "Load":
				return true
			}
		}
	}
	return false
}

func isPickCall(call *ast.CallExpr) bool {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name == "pick"
	case *ast.IndexExpr:
		if id, ok := fn.X.(*ast.Ident); ok {
			return id.Name == "pick"
		}
	}
	return false
}

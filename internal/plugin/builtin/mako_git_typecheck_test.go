package builtin_test

import (
	"context"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/exits"
	"github.com/ironpark/exits/ts/core"

	"github.com/ironpark/mako/internal/plugin/builtin"
	"github.com/ironpark/mako/internal/plugin/hostapi"
)

// TestMakoGitTypeScript type-checks all bundled mako-git TypeScript modules
// against the generated Host API declarations (hostapi.DTS) using ExiTS
// (pure-Go TypeScript 7 compiler), requiring no external Node/tsc toolchain.
func TestMakoGitTypeScript(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"node_modules/@mako/plugin/index.d.ts": hostapi.DTS,
	}
	var tsRoots []string
	var jsFiles []string

	err := fs.WalkDir(builtin.FS, "mako-git", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		ext := filepath.Ext(p)
		if ext != ".ts" && ext != ".js" {
			return nil
		}
		data, err := fs.ReadFile(builtin.FS, p)
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(p, "mako-git/")
		files[rel] = string(data)
		if ext == ".ts" {
			tsRoots = append(tsRoots, rel)
		} else {
			jsFiles = append(jsFiles, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk mako-git: %v", err)
	}
	if len(tsRoots) == 0 {
		t.Fatal("expected TypeScript files under mako-git")
	}
	if len(jsFiles) > 0 {
		t.Fatalf("expected all mako-git modules to be TypeScript, found .js files: %v", jsFiles)
	}

	opts := exits.DefaultVirtualCompilerOptions()
	opts.AllowJs = core.TSFalse
	opts.IsolatedModules = core.TSTrue
	// Enable strict mode checking across all mako-git TypeScript files.
	opts.Strict = core.TSTrue
	opts.SkipLibCheck = core.TSTrue

	ctx := context.Background()
	proj, err := exits.NewVirtual(
		ctx,
		files,
		exits.WithCompilerOptions(opts),
		exits.WithRootFiles(tsRoots...),
	)
	if err != nil {
		t.Fatalf("exits.NewVirtual: %v", err)
	}

	diags := proj.Diagnostics(ctx)
	if len(diags) > 0 {
		var b strings.Builder
		for _, d := range diags {
			b.WriteString(d.String())
			b.WriteByte('\n')
		}
		t.Fatalf("mako-git TypeScript typecheck failed (%d diagnostics):\n%s", len(diags), b.String())
	}
}

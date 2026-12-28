package sandbox_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/mako/internal/sys/sandbox"
)

func varyCase(s string, upper bool) string {
	if upper {
		return strings.ToUpper(s)
	}
	return s
}

func TestProtectedRelPathAndConfinedWriteHomun(t *testing.T) {
	t.Parallel()
	homun.Check(t, func(t *homun.T) {
		prefixSegs := t.Draw("prefix_segs", gen.SliceOf(gen.StringAlphaNum(1, 6), 0, 3))
		leaf := t.Draw("leaf", gen.StringAlphaNum(1, 8)) + ".txt"
		upper := t.Draw("upper", gen.Bool())
		backslash := t.Draw("backslash", gen.Bool())
		dotPrefix := t.Draw("dot_prefix", gen.Bool())

		sep := "/"
		if backslash {
			sep = `\`
		}
		buildRel := func(parts ...string) string {
			p := strings.Join(parts, sep)
			if dotPrefix {
				p = "." + sep + p
			}
			return p
		}

		// 1. Every ProtectedDir at any depth (and case / separator) must be blocked by IsProtectedRelPath.
		pdir := varyCase(t.Draw("pdir", gen.OneOf(sandbox.ProtectedDirs...)), upper)
		parts := append(append([]string(nil), prefixSegs...), pdir, leaf)
		protDirRel := buildRel(parts...)
		if _, blocked := sandbox.IsProtectedRelPath(protDirRel); !blocked {
			t.Fatalf("IsProtectedRelPath failed to block protected dir path %q", protDirRel)
		}
		if err := sandbox.CheckProtectedRelPath(protDirRel); err == nil {
			t.Fatalf("CheckProtectedRelPath failed to reject %q", protDirRel)
		}

		// 2. Every ProtectedFile at any depth (and case / separator) must be blocked.
		pfile := varyCase(t.Draw("pfile", gen.OneOf(sandbox.ProtectedFiles...)), upper)
		if backslash {
			pfile = strings.ReplaceAll(pfile, "/", `\`)
		}
		fparts := append(append([]string(nil), prefixSegs...), pfile)
		protFileRel := buildRel(fparts...)
		if _, blocked := sandbox.IsProtectedRelPath(protFileRel); !blocked {
			t.Fatalf("IsProtectedRelPath failed to block protected file path %q", protFileRel)
		}

		// 3. Regular alphanumeric non-protected paths must NOT be falsely blocked.
		safeParts := append([]string{"src"}, append(append([]string(nil), prefixSegs...), "file_"+leaf)...)
		safeRel := strings.Join(safeParts, "/")
		if reason, blocked := sandbox.IsProtectedRelPath(safeRel); blocked {
			t.Fatalf("IsProtectedRelPath falsely blocked safe path %q: %s", safeRel, reason)
		}

		// 4. WriteConfinedFile inside an os.Root:
		//    - Refuses protected paths and `..` traversal
		//    - Refuses writing through a symlink escaping outside root
		//    - Succeeds on safeRel and preserves exact bytes
		rootDir := t.TempDir()
		outsideDir := t.TempDir()
		if err := os.Symlink(outsideDir, filepath.Join(rootDir, "escape_link")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		root, err := os.OpenRoot(rootDir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer root.Close()

		payload := t.Draw("payload", gen.Bytes(0, 128))
		opts := sandbox.ConfinedWriteOptions{CreateDirs: true, DenyProtected: true, FilePerm: 0o600, DirPerm: 0o755}

		// Must reject protected dir path.
		protUnix := strings.ReplaceAll(protDirRel, `\`, "/")
		if err := sandbox.WriteConfinedFile(root, protUnix, payload, opts); err == nil {
			t.Fatalf("WriteConfinedFile allowed protected path %q", protUnix)
		}
		// Must reject parent traversal.
		if err := sandbox.WriteConfinedFile(root, "../outside.txt", payload, opts); err == nil {
			t.Fatalf("WriteConfinedFile allowed traversal ../outside.txt")
		}
		// Must reject symlink escaping root.
		if err := sandbox.WriteConfinedFile(root, "escape_link/pwn.txt", payload, opts); err == nil {
			t.Fatalf("WriteConfinedFile allowed symlink escape")
		}
		// Must succeed on safeRel with exact payload.
		if err := sandbox.WriteConfinedFile(root, safeRel, payload, opts); err != nil {
			t.Fatalf("WriteConfinedFile(%q): %v", safeRel, err)
		}
		got, err := os.ReadFile(filepath.Join(rootDir, filepath.FromSlash(safeRel)))
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("safe confined write mismatch: err=%v gotLen=%d wantLen=%d", err, len(got), len(payload))
		}

		t.Cover("sandbox:upper_case", 35, upper)
		t.Cover("sandbox:backslash", 35, backslash)
	}, homun.WithChecks(100), homun.WithPropID("sandbox_protected_confined"))
}

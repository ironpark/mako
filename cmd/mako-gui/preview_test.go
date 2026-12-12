//go:build e2e

package main

import (
	"context"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Run the hidden window on the application's main thread. The rail preview
// exercises the real offscreen draw and readback without starting a daemon.
func TestPreviewPixels(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "mako-gui.exe")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build preview: %v\n%s", err, out)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-render-dir", dir)
	env := slices.DeleteFunc(os.Environ(), func(s string) bool {
		return strings.HasPrefix(s, "MAKO_PREVIEW_")
	})
	cmd.Env = append(env, "MAKO_HOME="+t.TempDir(), "MAKO_PREVIEW_RAIL=1", "MAKO_PREVIEW_SIZE=800x600")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("render preview: %v\n%s", err, out)
	}
	f, err := os.Open(filepath.Join(dir, "rail.png"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	if got := img.Bounds(); got != image.Rect(0, 0, 800, 600) {
		t.Fatalf("unexpected preview bounds %v", got)
	}
	// A blank or solid background can still produce a valid PNG.
	colors := make(map[[3]uint32]bool)
	for y := range img.Bounds().Dy() {
		for x := range img.Bounds().Dx() {
			r, g, b, a := img.At(x, y).RGBA()
			if a == 0xffff {
				colors[[3]uint32{r, g, b}] = true
				if len(colors) >= 16 {
					return
				}
			}
		}
	}
	t.Fatalf("expected rendered rail content, found only %d opaque colors", len(colors))
}

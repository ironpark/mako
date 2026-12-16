//go:build ignore

// Stage the target's native libraries from the same modules as the Go build.
// The release host can be Linux, so the host's embedded copies won't do.
package main

import (
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
)

func main() {
	if len(os.Args) != 3 {
		log.Fatal("usage: macos-libs ARCH OUTDIR")
	}
	arch, out := os.Args[1], os.Args[2]
	if arch != "arm64" && arch != "amd64" {
		log.Fatalf("unsupported macOS architecture %q", arch)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		log.Fatal(err)
	}
	stage("github.com/ironpark/gostty", "libs", "darwin_"+arch, "libgostty_zigo.dylib", out)
	stage("github.com/ironpark/wasmtime-pure-go", "embedded", "darwin_"+arch, "libwasmtime.dylib.zst", out)
}

func stage(pkg, subdir, platform, name, out string) {
	cmd := exec.Command("go", "list", "-mod=readonly", "-f", "{{.Dir}}", pkg)
	cmd.Stderr = os.Stderr
	dir, err := cmd.Output()
	if err != nil {
		log.Fatal(err)
	}
	src := filepath.Join(strings.TrimSpace(string(dir)), subdir, platform, name)
	data, err := os.ReadFile(src)
	if err != nil {
		log.Fatal(err)
	}
	if strings.HasSuffix(name, ".zst") {
		dec, err := zstd.NewReader(nil)
		if err != nil {
			log.Fatal(err)
		}
		defer dec.Close()
		data, err = dec.DecodeAll(data, nil)
		if err != nil {
			log.Fatalf("decompressing %s: %v", src, err)
		}
		name = strings.TrimSuffix(name, ".zst")
	}
	if err := os.WriteFile(filepath.Join(out, name), data, 0o755); err != nil {
		log.Fatal(err)
	}
}

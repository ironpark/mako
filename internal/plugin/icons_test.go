package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

const ringSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/></svg>`

func TestPluginShipsItsBlocksIcons(t *testing.T) {
	r := startRig(t, Config{Limits: testLimits})
	files := map[string]string{
		"plugin.toml": strings.Replace(manifest("ringer", nil, `
[[contributes.block]]
id = "more"
title = "More"
icon = "globe"
`), `title = "Test"`, "title = \"Test\"\nicon = \"ring\"", 1),
		"main.js":          `export default { activate(ctx) {} }`,
		"icons/ring.svg":   ringSVG,
		"icons/unused.svg": ringSVG,
	}
	r.write("ringer", files)
	info := r.info("ringer", func(p *protocol.PluginInfo) bool { return p.GetIcons()["ring"] == ringSVG })
	if len(info.GetIcons()) != 1 {
		t.Errorf("sent the icons %v, want only ring: globe has no file, and no block names unused", info.GetIcons())
	}

	// Changed alone, with the code as it was, it is still sent anew.
	next := strings.Replace(ringSVG, `r="9"`, `r="5"`, 1)
	r.write("ringer", map[string]string{"icons/ring.svg": next})
	r.info("ringer", func(p *protocol.PluginInfo) bool { return p.GetIcons()["ring"] == next })
}

func TestReadVersionRefusesAnIconOutOfBounds(t *testing.T) {
	man := strings.Replace(manifest("ringer", nil, ""), `title = "Test"`, "title = \"Test\"\nicon = \"ring\"", 1)
	for name, tc := range map[string]struct{ icon, want string }{
		"too big":   {strings.Repeat("x", maxIconBytes+1), "icons/ring.svg"},
		"not UTF-8": {"<svg>\xff</svg>", "not UTF-8"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, filepath.Join(dir, "ringer"), map[string]string{"plugin.toml": man, "main.js": "export default {}", "icons/ring.svg": tc.icon})
			if _, err := readVersion(dir, "ringer"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error with %q", err, tc.want)
			}
		})
	}
	t.Run("a link", func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, filepath.Join(dir, "ringer"), map[string]string{"plugin.toml": man, "main.js": "export default {}", "icons/keep.svg": ringSVG})
		if err := os.Symlink("keep.svg", filepath.Join(dir, "ringer", "icons", "ring.svg")); err != nil {
			t.Skip(err)
		}
		if _, err := readVersion(dir, "ringer"); err == nil || !strings.Contains(err.Error(), "ring.svg") {
			t.Fatalf("got %v, want the link refused", err)
		}
	})
}

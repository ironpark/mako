package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/plugin/icon"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const ringSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/></svg>`

func ringManifest(perms []string) string {
	return strings.Replace(manifest("ringer", perms, ""), `title = "Test"`, "title = \"Test\"\nicon = \"ring\"", 1)
}

func TestPluginShipsItsIcons(t *testing.T) {
	t.Parallel()
	r := startRig(t, Config{Limits: testLimits})
	r.write("ringer", map[string]string{
		"plugin.toml":      ringManifest(nil),
		"main.js":          `export default { activate(ctx) {} }`,
		"icons/ring.svg":   ringSVG,
		"icons/opened.svg": ringSVG, // for window.openTab, which names it as it runs
	})
	info := r.info("ringer", func(p *protocol.PluginInfo) bool { return p.GetIcons()["ring"] == ringSVG })
	if len(info.GetIcons()) != 2 || info.GetIcons()["opened"] != ringSVG {
		t.Errorf("sent the icons %v, want ring and opened", info.GetIcons())
	}

	// Changed alone, with the code as it was, it is still sent anew.
	next := strings.Replace(ringSVG, `r="9"`, `r="5"`, 1)
	r.write("ringer", map[string]string{"icons/ring.svg": next})
	r.info("ringer", func(p *protocol.PluginInfo) bool { return p.GetIcons()["ring"] == next })
}

// An icon that breaks a rule, whichever, costs the plugin the icon only, and
// its log says so.
func TestPluginRunsWithoutABadIcon(t *testing.T) {
	t.Parallel()
	r := startRig(t, Config{Limits: testLimits})
	r.write("ringer", map[string]string{
		"plugin.toml":    ringManifest(nil),
		"main.js":        `export default { activate(ctx) {} }`,
		"icons/good.svg": ringSVG,
	})
	r.state("ringer", protocol.PluginReady)
	for _, tc := range []struct{ icon, want string }{
		{"<svg", "XML"},
		{strings.Repeat("x", icon.MaxBytes+1), "16 KiB"},
		{"<svg>\xff</svg>", "UTF-8"},
		{strings.Replace(ringSVG, "<circle", `<use href="#a"/><circle`, 1), "<use>"},
	} {
		r.write("ringer", map[string]string{"icons/ring.svg": tc.icon})
		info := r.info("ringer", func(p *protocol.PluginInfo) bool {
			logs := p.GetLogs()
			return len(logs) > 0 && strings.Contains(logs[len(logs)-1].GetMessage(), tc.want)
		})
		if info.GetState() != protocol.PluginReady || len(info.GetBlocks()) != 1 || info.GetIcons()["good"] == "" || info.GetIcons()["ring"] != "" {
			t.Errorf("with an icon refused for %q the plugin stands %s, with %d blocks and the icons %v", tc.want, info.GetState(), len(info.GetBlocks()), info.GetIcons())
		}
	}
}

// Nor does an icons that is not the folder of icons fail the plugin, on a
// disk that tells upper case from lower and on one that does not.
func TestReadVersionWithoutAFolderOfIcons(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ file, want string }{
		"a file":          {"icons", "icons is not a folder"},
		"in another case": {"Icons/ring.svg", "the folder Icons is not read"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, filepath.Join(dir, "ringer"), map[string]string{"plugin.toml": ringManifest(nil), "main.js": "export default {}", tc.file: ringSVG})
			v, err := readVersion(dir, "ringer")
			if err != nil {
				t.Fatal(err)
			}
			if len(v.icons) != 0 || len(v.iconProblems) != 1 || !strings.Contains(v.iconProblems[0].Error(), tc.want) {
				t.Errorf("took %d icons, with %v, want none and %q", len(v.icons), v.iconProblems, tc.want)
			}
		})
	}
}

func TestIconsAreSentOnlyOnceAllowed(t *testing.T) {
	t.Parallel()
	r := startRig(t, Config{Limits: testLimits})
	r.write("ringer", map[string]string{
		"plugin.toml":    ringManifest([]string{"storage"}),
		"main.js":        `export default { activate(ctx) {} }`,
		"icons/ring.svg": ringSVG,
	})
	sent := func(state string, want bool) {
		t.Helper()
		if got := r.state("ringer", state).GetIcons()["ring"] != ""; got != want {
			t.Errorf("%s: icon sent is %v, want %v", state, got, want)
		}
	}
	sent(protocol.PluginWaiting, false)
	r.grant("ringer")
	sent(protocol.PluginReady, true)
	if _, err := r.act(&protocol.PluginAction{PluginId: "ringer", Op: protocol.PluginDisable}); err != nil {
		t.Fatal(err)
	}
	sent(protocol.PluginDisabled, false)
}

func TestReadVersionRefusesALinkedIcon(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFiles(t, filepath.Join(dir, "ringer"), map[string]string{"plugin.toml": ringManifest(nil), "main.js": "export default {}", "icons/keep.svg": ringSVG})
	if err := os.Symlink("keep.svg", filepath.Join(dir, "ringer", "icons", "ring.svg")); err != nil {
		t.Skip(err)
	}
	if _, err := readVersion(dir, "ringer"); err == nil || !strings.Contains(err.Error(), "ring.svg") {
		t.Fatalf("got %v, want the link refused", err)
	}
}

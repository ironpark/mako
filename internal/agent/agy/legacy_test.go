package agy

import (
	"os"
	"path/filepath"
	"testing"
)

const makoSidecar = `{"display_name":"Mako Agent Bridge","command":"/old/makod","args":["agy-sidecar","/run/agent-cli.sock"],"restart_policy":"always"}`

func TestCleanLegacyRemovesOnlyMakosSidecar(t *testing.T) {
	const theirs = `{"display_name":"My bridge","command":"/bin/mine","args":[]}`
	for name, c := range map[string]struct {
		manifest, extra, config string // "" for no such file
		keepsManifest, keepsDir bool
		wantConfig              string
	}{
		"as installed": {
			manifest: makoSidecar, config: `{"sidecars":{"mako-bridge":{"enabled":true}}}`,
			wantConfig: "{}\n",
		},
		"beside the user's own, a big number and markup kept": {
			manifest:   "\xef\xbb\xbf" + makoSidecar,
			config:     "\xef\xbb\xbf" + `{"n":12345678901234567890,"sidecars":{"mako-bridge":{"enabled":false},"mine":{"enabled":true}},"t":"a<b"}`,
			wantConfig: "{\n  \"n\": 12345678901234567890,\n  \"sidecars\": {\n    \"mine\": {\n      \"enabled\": true\n    }\n  },\n  \"t\": \"a<b\"\n}\n",
		},
		"an entry whose manifest is gone": {
			config: `{"sidecars":{"mako-bridge":{"enabled":true}},"a":1}`, wantConfig: "{\n  \"a\": 1\n}\n",
		},
		"a file of the user's in the folder": {
			manifest: makoSidecar, extra: "notes", keepsDir: true,
		},
		"the user's sidecar of the same ID": {
			manifest: theirs, config: `{"sidecars":{"mako-bridge":{"enabled":true}}}`,
			keepsManifest: true, keepsDir: true, wantConfig: `{"sidecars":{"mako-bridge":{"enabled":true}}}`,
		},
		"a malformed manifest": {
			manifest: `{"display_name":"Mako Agent Bridge",`, config: `{"sidecars":{"mako-bridge":{}}}`,
			keepsManifest: true, keepsDir: true, wantConfig: `{"sidecars":{"mako-bridge":{}}}`,
		},
		"a malformed config": {
			manifest: makoSidecar, config: `{"sidecars":{"mako-bridge":`, wantConfig: `{"sidecars":{"mako-bridge":`,
		},
		"sidecars of another shape": {
			manifest: makoSidecar, config: `{"sidecars":["mako-bridge"]}`, wantConfig: `{"sidecars":["mako-bridge"]}`,
		},
		"nothing there": {},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, ".gemini", "config")
			folder := filepath.Join(dir, "sidecars", "mako-bridge")
			files := map[string]string{
				filepath.Join(folder, "sidecar.json"): c.manifest,
				filepath.Join(folder, "notes.txt"):    c.extra,
				filepath.Join(dir, "config.json"):     c.config,
			}
			for path, body := range files {
				if body == "" {
					continue
				}
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 { // a second start finds nothing more to do
				if err := New().CleanLegacy(home); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := os.Stat(filepath.Join(folder, "sidecar.json")); (err == nil) != c.keepsManifest {
				t.Errorf("the manifest: %v, kept should be %v", err, c.keepsManifest)
			}
			if _, err := os.Stat(folder); (err == nil) != c.keepsDir {
				t.Errorf("the folder: %v, kept should be %v", err, c.keepsDir)
			}
			got, _ := os.ReadFile(filepath.Join(dir, "config.json"))
			if string(got) != c.wantConfig {
				t.Errorf("config.json = %q, want %q", got, c.wantConfig)
			}
		})
	}
}

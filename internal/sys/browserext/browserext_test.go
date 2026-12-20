package browserext

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/mako/internal/sys/browserprofile"
)

func buildTestZipBytes(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestManifestLocaleSubstitutionAndDiscovery(t *testing.T) {
	tmp := t.TempDir()

	// 1. Chromium profile with two versions of an extension using __MSG_extName__.
	chromeProf := filepath.Join(tmp, "Chrome", "Default")
	v1Dir := filepath.Join(chromeProf, "Extensions", "abcdefghijklmnopabcdefghijklmnop", "1.2.0_0")
	v2Dir := filepath.Join(chromeProf, "Extensions", "abcdefghijklmnopabcdefghijklmnop", "1.10.0_0")
	for _, dir := range []string{v1Dir, v2Dir} {
		if err := os.MkdirAll(filepath.Join(dir, "_locales", "en"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "_locales", "en", "messages.json"), []byte(`{
			"extName": {"message": "React DevTools"},
			"extDesc": {"message": "Inspect React trees"}
		}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(v1Dir, "manifest.json"), []byte(`{"manifest_version":3,"name":"__MSG_extName__","version":"1.2.0","default_locale":"en"}`), 0o600)
	_ = os.WriteFile(filepath.Join(v2Dir, "manifest.json"), []byte(`{
		"manifest_version": 3,
		"name": "__MSG_extName__",
		"description": "__MSG_extDesc__",
		"version": "1.10.0",
		"default_locale": "en",
		"permissions": ["storage", "tabs"],
		"host_permissions": ["<all_urls>"],
		"action": {"default_popup": "popup.html"},
		"options_ui": {"page": "options.html"}
	}`), 0o600)

	// 2. Gecko (Zen) profile with a .xpi archive.
	zenProf := filepath.Join(tmp, "Zen", "Profiles", "work")
	if err := os.MkdirAll(filepath.Join(zenProf, "extensions"), 0o755); err != nil {
		t.Fatal(err)
	}
	xpiBytes := buildTestZipBytes(t, map[string]string{
		"manifest.json": `{"manifest_version":2,"name":"uBlock Origin","version":"1.60.0","browser_action":{"default_popup":"popup.html"}}`,
	})
	if err := os.WriteFile(filepath.Join(zenProf, "extensions", "uBlock0@raymondhill.net.xpi"), xpiBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	discovered := DiscoverInProfiles([]browserprofile.Profile{
		{Browser: browserprofile.BrowserChrome, ID: "Default", Name: "Default", Dir: chromeProf},
		{Browser: browserprofile.BrowserZen, ID: "Profiles/work", Name: "Work", Dir: zenProf},
	})
	if len(discovered) != 2 {
		t.Fatalf("discovered %d extensions, want 2: %+v", len(discovered), discovered)
	}
	if discovered[0].Manifest.Name != "React DevTools" || discovered[0].Manifest.Version != "1.10.0" || !discovered[0].Manifest.HasPopup || !discovered[0].Manifest.HasOptions {
		t.Fatalf("discovered[0] = %+v, want React DevTools 1.10.0", discovered[0])
	}
	if discovered[1].Manifest.Name != "uBlock Origin" || discovered[1].SourceID != "uBlock0@raymondhill.net" {
		t.Fatalf("discovered[1] = %+v, want uBlock Origin", discovered[1])
	}
}

func TestInstallCRXWrapperAndZipSlipRejected(t *testing.T) {
	tmp := t.TempDir()
	storeDir := filepath.Join(tmp, "store")

	// Simulate CRX3 header preamble before PK\x03\x04 ZIP with a single wrapper folder.
	zipBytes := buildTestZipBytes(t, map[string]string{
		"my-ext/manifest.json": `{"manifest_version":3,"name":"Wrapped Ext","version":"0.5.0"}`,
		"my-ext/bg.js":         `console.log("ok");`,
	})
	crxBytes := append([]byte("Cr24\x03\x00\x00\x00\x04\x00\x00\x00HDR!"), zipBytes...)
	crxPath := filepath.Join(tmp, "wrapped.crx")
	if err := os.WriteFile(crxPath, crxBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	inst, err := InstallFromPath(storeDir, crxPath, true, "")
	if err != nil {
		t.Fatalf("InstallFromPath(crx) failed: %v", err)
	}
	if !inst.Managed || inst.Manifest.Name != "Wrapped Ext" {
		t.Fatalf("unexpected InstalledExtension: %+v", inst)
	}
	if _, err := os.Stat(filepath.Join(inst.Path, "manifest.json")); err != nil {
		t.Fatalf("expected wrapper directory stripped so manifest.json is at root: %v", err)
	}

	// RemoveManaged removes managed installs but refuses paths outside storeDir.
	outside := filepath.Join(tmp, "keep-me")
	_ = os.MkdirAll(outside, 0o755)
	_ = RemoveManaged(storeDir, outside)
	if _, err := os.Stat(outside); err != nil {
		t.Fatal("RemoveManaged deleted a directory outside storeDir!")
	}
	if err := RemoveManaged(storeDir, inst.Path); err != nil {
		t.Fatalf("RemoveManaged failed: %v", err)
	}
	if _, err := os.Stat(inst.Path); !os.IsNotExist(err) {
		t.Fatal("RemoveManaged did not remove managed directory")
	}

	// Zip-slip path traversal MUST be rejected.
	evilZip := buildTestZipBytes(t, map[string]string{
		"manifest.json":  `{"manifest_version":3,"name":"Evil","version":"1.0"}`,
		"../../evil.txt": "pwned",
	})
	evilPath := filepath.Join(tmp, "evil.zip")
	if err := os.WriteFile(evilPath, evilZip, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallFromPath(storeDir, evilPath, true, "evil"); err == nil {
		t.Fatal("expected zip-slip archive to be rejected")
	}
}

func FuzzParseManifestBytes(f *testing.F) {
	f.Add([]byte(`{"manifest_version":3,"name":"Demo","version":"1.0"}`))
	f.Add([]byte("\xef\xbb\xbf{\"manifest_version\":2,\"name\":\"__MSG_app__\",\"default_locale\":\"en\"}"))
	f.Add([]byte(`{not json`))

	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = parseManifestBytes(data, nil)
	})
}

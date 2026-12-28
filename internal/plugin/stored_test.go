package plugin

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/sys/keychain"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// secretFiles are the vault and the settings of one plugin's data folder,
// opened anew by each call as a daemon started again opens them.
type secretFiles struct {
	dir string
	kc  keychain.Keychain
}

func (f secretFiles) path(name string) string { return filepath.Join(f.dir, name) }

func (f secretFiles) vault() *vault {
	return &vault{kc: f.kc, service: "test", index: f.path("secrets-index.json"), file: f.path("secrets.json")}
}

func (f secretFiles) settings() *settingsStore {
	return newSettingsStore(f.path("settings.json"), f.vault())
}

func (f secretFiles) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(f.path(name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

var (
	labelSetting = SettingDecl{Key: "label", Type: SettingString}
	tokenSetting = SettingDecl{Key: "token", Type: SettingSecret}
)

// What a plugin's files hold is not lost to a save made while they do not
// read: the save is refused, the reads say why, and once the file reads
// again everything is as it was.
func TestSavesDoNotReplaceFilesThatDoNotRead(t *testing.T) {
	t.Parallel()
	saves := map[string]struct {
		file string
		kc   bool
		save func(secretFiles) error
		read func(secretFiles) (string, error)
	}{
		"secrets.json": {"secrets.json", false,
			func(f secretFiles) error { return f.vault().set("secret:new", "n") },
			func(f secretFiles) (string, error) { v, _, err := f.vault().get("secret:old"); return v, err }},
		"secrets.json to migrate": {"secrets.json", true,
			func(f secretFiles) error { return f.vault().set("secret:old", "n") },
			func(f secretFiles) (string, error) { v, _, err := f.vault().get("secret:old"); return v, err }},
		"secrets-index.json": {"secrets-index.json", true,
			func(f secretFiles) error { return f.vault().set("secret:new", "n") },
			func(f secretFiles) (string, error) { v, _, err := f.vault().get("secret:old"); return v, err }},
		"settings.json": {"settings.json", false,
			func(f secretFiles) error { return f.settings().setScoped(labelSetting, "", "n") },
			func(f secretFiles) (string, error) {
				v, err := f.settings().forHostScoped(labelSetting, "")
				return v.GetText(), err
			}},
		"settings.json of a secret": {"settings.json", false,
			func(f secretFiles) error { return f.settings().setScoped(tokenSetting, "", "n") },
			func(f secretFiles) (string, error) {
				v, err := f.settings().forHostScoped(tokenSetting, "")
				return v.GetText(), err
			}},
	}
	content := map[string]string{
		"secrets.json":       `{"secret:old":"kept","secret:other":"too"}`,
		"secrets-index.json": `["secret:old","secret:other"]`,
		"settings.json":      `{"label":"kept","token":"kept"}`,
	}
	breaks := map[string]func(t *testing.T, path, content string) (mend func()){
		"no permission": func(t *testing.T, path, _ string) func() {
			if os.Geteuid() == 0 {
				t.Skip("root reads every file")
			}
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			if _, err := os.ReadFile(path); err == nil {
				t.Skip("this system's modes keep no one from a file")
			}
			return func() { _ = os.Chmod(path, 0o600) }
		},
		"cut short": func(t *testing.T, path, content string) func() {
			if err := os.WriteFile(path, []byte(content[:len(content)-1]), 0o600); err != nil {
				t.Fatal(err)
			}
			return func() { _ = os.WriteFile(path, []byte(content), 0o600) }
		},
	}
	for name, c := range saves {
		for how, brk := range breaks {
			t.Run(name+" "+how, func(t *testing.T) {
				f := secretFiles{dir: t.TempDir()}
				if c.kc {
					kc := &keychain.Fake{}
					_ = kc.Set("test", "secret:old", "kept")
					_ = kc.Set("test", "secret:other", "too")
					f.kc = kc
				}
				f.write(t, c.file, content[c.file])
				mend := brk(t, f.path(c.file), content[c.file])
				broken, _ := os.ReadFile(f.path(c.file))
				if err := c.save(f); err == nil {
					t.Error("the save went through")
				} else if !strings.Contains(err.Error(), c.file) {
					t.Errorf("the save's error names no file: %v", err)
				}
				if v, err := c.read(f); err == nil {
					t.Errorf("read as %q, with no error", v)
				}
				if now, _ := os.ReadFile(f.path(c.file)); string(now) != string(broken) {
					t.Fatalf("%s was written: %s", c.file, now)
				}
				mend()
				if v, err := c.read(f); err != nil || v != "kept" {
					t.Fatalf("once the file reads: %q, %v", v, err)
				}
				if err := c.save(f); err != nil {
					t.Fatalf("a save once the file reads: %v", err)
				}
			})
		}
	}
}

// A store that failed to read reads again on the next call, without the
// daemon starting anew.
func TestAStoreThatDidNotReadTriesAgain(t *testing.T) {
	t.Parallel()
	f := secretFiles{dir: t.TempDir()}
	f.write(t, "secrets.json", `{"secret:a":`)
	f.write(t, "settings.json", `{"label":`)
	v, s := f.vault(), f.settings()
	if _, err := v.list(vaultSecret); err == nil {
		t.Fatal("a garbled vault was listed")
	}
	if _, err := s.forFront(labelSetting); err == nil {
		t.Fatal("garbled settings were listed")
	}
	f.write(t, "secrets.json", `{"secret:a":"1"}`)
	f.write(t, "settings.json", `{"label":"x","@scoped":{"space:s":{"label":"y"}}}`)
	if names, err := v.list(vaultSecret); err != nil || len(names) != 1 {
		t.Fatalf("list = %v, %v", names, err)
	}
	if set, err := s.forFront(labelSetting); err != nil || set.GetValue() != "x" || set.GetScopedValues()["space:s"] != "y" {
		t.Fatalf("forFront = %v, %v", set, err)
	}
}

// A keychain that is locked while a file's secrets are to move into it
// loses none of them, and a value set since is not undone by the older one
// the next time they move.
func TestSecretsThatDidNotMoveAreReadAndNotPutBack(t *testing.T) {
	t.Parallel()
	kc := &keychain.Fake{Fail: errors.New("the keychain is locked")}
	f := secretFiles{t.TempDir(), kc}
	f.write(t, "secrets.json", `{"secret:a":"old","secret:b":"b"}`)
	f.write(t, "settings.json", `{"token":"old"}`)
	man := &Manifest{Settings: []SettingDecl{tokenSetting}}

	s := f.settings()
	if err := s.migrateAll(man); err == nil {
		t.Fatal("secrets moved into a locked keychain")
	}
	if v, ok, err := s.vault.get("secret:a"); v != "old" || !ok || err != nil {
		t.Fatalf("a secret still in the file reads %q, %v, %v", v, ok, err)
	}
	if v, ok, err := s.valueScoped(tokenSetting, ""); err == nil {
		t.Fatalf("a setting that did not move reads %v, %v, with no error", v, ok)
	}
	if set, err := s.forFront(tokenSetting); err != nil || !set.GetSet() {
		t.Fatalf("a setting that did not move is listed as %v, %v", set, err)
	}

	kc.Fail = nil
	if err := s.vault.set("secret:a", "new"); err != nil {
		t.Fatal(err)
	}
	if err := s.setScoped(tokenSetting, "", "new"); err != nil {
		t.Fatal(err)
	}
	s = f.settings() // started again
	if err := s.migrateAll(man); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"secret:a": "new", "secret:b": "b", "setting:token": "new"} {
		if v, _, err := s.vault.get(name); v != want || err != nil {
			t.Errorf("%s = %q, %v; want %q", name, v, err, want)
		}
		if v, err := kc.Get("test", name); v != want || err != nil {
			t.Errorf("the keychain's %s = %q, %v; want %q", name, v, err, want)
		}
	}
	if _, err := os.Stat(f.path("secrets.json")); !os.IsNotExist(err) {
		t.Errorf("secrets.json is still there: %v", err)
	}
	if b, _ := os.ReadFile(f.path("settings.json")); strings.Contains(string(b), "token") {
		t.Errorf("settings.json still holds the secret: %s", b)
	}
}

// Without its index a plugin's removal cannot know what the keychain holds
// of it: it is refused, rather than leaving the secrets there for good.
func TestPurgeNeedsTheIndex(t *testing.T) {
	t.Parallel()
	kc := &keychain.Fake{}
	f := secretFiles{t.TempDir(), kc}
	if err := f.vault().set("secret:a", "1"); err != nil {
		t.Fatal(err)
	}
	index, _ := os.ReadFile(f.path("secrets-index.json"))
	f.write(t, "secrets-index.json", "[")
	if err := f.vault().purge(); err == nil {
		t.Fatal("purged by an index that does not read")
	}
	f.write(t, "secrets-index.json", string(index))
	if err := f.vault().purge(); err != nil || len(kc.Entries()) != 0 {
		t.Fatalf("purge = %v, leaving %v", err, kc.Entries())
	}
}

// Settings a peer sends do not replace a file that does not read, and the
// front-ends are told why the plugin's settings show as unset.
func TestSyncedSettingsWaitForAFileThatReads(t *testing.T) {
	t.Parallel()
	r := newRig(t, testLimits, nil)
	files := secretSetting("sec")
	path := filepath.Join(r.data, "sec", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	const broken = `{"label":"mine"`
	if err := os.WriteFile(path, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	r.write("sec", files)
	if info := r.state("sec", protocol.PluginReady); !strings.Contains(info.GetError(), "settings.json") {
		t.Errorf("the listing's error is %q", info.GetError())
	}
	theirs, _ := json.Marshal("theirs")
	if changed, err := r.m.ApplySyncedSettings("sec", []SyncedSettingUpdate{{Key: "label", Value: theirs}}); changed || err == nil {
		t.Errorf("applied to settings that were not read: %v, %v", changed, err)
	}
	if got := readFile(t, path); got != broken {
		t.Fatalf("settings.json was written: %s", got)
	}
	if snap := r.m.NonSecretSettingsSnapshot(); len(snap) != 0 {
		t.Errorf("a snapshot of settings not read: %v", snap)
	}
}

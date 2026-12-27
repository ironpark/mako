package plugin

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

// A plugin's settings are what its manifest declares, set by the user in
// Settings ▸ Add-ons and read by the plugin alone. They are kept in its
// data folder on this node (mode 0600), but for a secret's value, which
// is kept in its vault (secrets.go): the system's keychain, or a file of
// its own without one. A secret is never sent to a front-end, which is
// told only whether one is set.

const (
	maxSettingText    = 1000
	settingsScopedKey = "@scoped"
)

type settingsStore struct {
	// secrets is held by one move or change of a secret between the file
	// and the vault at a time. Those wait for the keychain, which mu, taken
	// after it, is never held for.
	secrets sync.Mutex

	mu     sync.Mutex
	path   string
	vault  *vault
	values map[string]any            // global: string, bool or float64
	scoped map[string]map[string]any // scopeKey -> key -> string, bool or float64
	loaded bool
}

func newSettingsStore(path string, v *vault) *settingsStore {
	return &settingsStore{path: path, vault: v}
}

// reset forgets what was read, for settings whose file was removed.
func (s *settingsStore) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values, s.scoped, s.loaded = nil, nil, false
}

// loadLocked reads the file, once it can be read: like a vault's, one that
// cannot is an error, never settings of which none is set.
func (s *settingsStore) loadLocked() error {
	if s.loaded {
		return nil
	}
	values := map[string]any{}
	if err := readStored(s.path, &values); err != nil {
		return err
	}
	if values == nil {
		values = map[string]any{}
	}
	scoped := map[string]map[string]any{}
	if raw, has := values[settingsScopedKey]; has {
		scopes, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("read %s: %s is not an object", filepath.Base(s.path), settingsScopedKey)
		}
		for scopeKey, entries := range scopes {
			m, ok := entries.(map[string]any)
			if _, _, err := parseScopeKey(scopeKey); err != nil || scopeKey == "" || !ok {
				return fmt.Errorf("read %s: %q is not a scope's settings", filepath.Base(s.path), scopeKey)
			}
			scoped[scopeKey] = m
		}
		delete(values, settingsScopedKey)
	}
	s.values, s.scoped, s.loaded = values, scoped, true
	return nil
}

// editLocked is a copy of the settings, to change and to save.
func (s *settingsStore) editLocked() (values map[string]any, scoped map[string]map[string]any) {
	scoped = make(map[string]map[string]any, len(s.scoped))
	for scopeKey, m := range s.scoped {
		scoped[scopeKey] = maps.Clone(m)
	}
	return maps.Clone(s.values), scoped
}

// valueScoped returns the setting's effective value in scopeKey: scoped override
// if set, otherwise global value, otherwise manifest default, otherwise zero.
func (s *settingsStore) valueScoped(d SettingDecl, scopeKey string) (any, bool, error) {
	if _, _, err := parseScopeKey(scopeKey); err != nil {
		return nil, false, err
	}
	if d.Type == SettingSecret {
		if scopeKey != "" {
			v, ok, err := s.vault.get(vaultSetting + d.Key + "@" + scopeKey)
			if err != nil {
				return "", false, err
			}
			if ok {
				return v, true, nil
			}
		}
		if err := s.migrate(d); err != nil {
			return "", false, err
		}
		v, ok, err := s.vault.get(vaultSetting + d.Key)
		return v, ok, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, false, err
	}
	if scopeKey != "" {
		if m := s.scoped[scopeKey]; m != nil {
			if v, ok := m[d.Key]; ok && fits(d, v) {
				return v, true, nil
			}
		}
	}
	if v, ok := s.values[d.Key]; ok && fits(d, v) {
		return v, true, nil
	}
	if d.Default != nil {
		return d.Default, false, nil
	}
	switch d.Type {
	case SettingBoolean:
		return false, false, nil
	case SettingNumber:
		return 0.0, false, nil
	}
	return "", false, nil
}

// migrate moves a secret setting an older mako kept in settings.json into
// the vault, once. One that does not move stays where it was, and is
// tried again on the next read.
func (s *settingsStore) migrate(d SettingDecl) error {
	if _, ok, err := s.legacy(d.Key); !ok || err != nil {
		return err
	}
	s.secrets.Lock()
	defer s.secrets.Unlock()
	v, ok, err := s.legacy(d.Key) // unless it moved while this waited
	if !ok || err != nil {
		return err
	}
	if err := checkSecret(d.Key, v); err != nil {
		return err
	}
	if err := s.vault.set(vaultSetting+d.Key, v); err != nil {
		return err
	}
	return s.drop(d.Key)
}

// setSecret writes d's global value in the vault, "" unsetting it, and
// drops the one an older mako kept in settings.json, which would be moved
// over it.
func (s *settingsStore) setSecret(d SettingDecl, text string) error {
	s.secrets.Lock()
	defer s.secrets.Unlock()
	if _, _, err := s.legacy(d.Key); err != nil {
		return err
	}
	if err := s.vault.put(vaultSetting+d.Key, text); err != nil {
		return err
	}
	return s.drop(d.Key)
}

// drop unsets key's global value in settings.json, if it has one.
func (s *settingsStore) drop(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	if _, ok := s.values[key]; !ok {
		return nil
	}
	values, scoped := s.editLocked()
	delete(values, key)
	return s.saveLocked(values, scoped)
}

// migrateAll moves the vault's own file into the keychain, and every
// secret setting of m's out of settings.json. It returns the first error,
// having tried them all.
func (s *settingsStore) migrateAll(m *Manifest) error {
	first := s.vault.migrate()
	for _, d := range m.Settings {
		if d.Type != SettingSecret {
			continue
		}
		if err := s.migrate(d); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// legacy is the value of key's settings.json still holds, as an older mako
// kept a secret.
func (s *settingsStore) legacy(key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return "", false, err
	}
	v, ok := s.values[key].(string)
	return v, ok, nil
}

// fits says v, as read from the file, is a value of d's type, and of its
// options for a select.
func fits(d SettingDecl, v any) bool {
	switch v := v.(type) {
	case string:
		return d.Type == SettingString || d.Type == SettingSecret || d.Type == SettingSelect && slices.Contains(d.Options, v)
	case bool:
		return d.Type == SettingBoolean
	case float64:
		return d.Type == SettingNumber
	}
	return false
}

// setScoped writes a global (scopeKey == "") or scoped override for d; ""
// unsets the value (or deletes the scoped override so it falls back to global).
func (s *settingsStore) setScoped(d SettingDecl, scopeKey, text string) error {
	if _, _, err := parseScopeKey(scopeKey); err != nil {
		return err
	}
	var v any
	switch {
	case text == "":
	case d.Type == SettingBoolean:
		b, err := strconv.ParseBool(text)
		if err != nil {
			return fmt.Errorf("%s is true or false", d.Key)
		}
		v = b
	case d.Type == SettingNumber:
		n, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsInf(n, 0) || math.IsNaN(n) {
			return fmt.Errorf("%s is a number", d.Key)
		}
		v = n
	case d.Type == SettingSelect:
		if !slices.Contains(d.Options, text) {
			return fmt.Errorf("%s is one of its options", d.Key)
		}
		v = text
	case d.Type == SettingSecret:
		if err := checkSecret(d.Key, text); err != nil {
			return err
		}
		v = text
	default:
		if len(text) > maxSettingText || !utf8.ValidString(text) {
			return fmt.Errorf("%s is text of at most %d bytes", d.Key, maxSettingText)
		}
		v = text
	}
	if d.Type == SettingSecret {
		if scopeKey == "" {
			return s.setSecret(d, text)
		}
		return s.vault.put(vaultSetting+d.Key+"@"+scopeKey, text)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	values, scoped := s.editLocked()
	switch {
	case scopeKey == "" && v == nil:
		delete(values, d.Key)
	case scopeKey == "":
		values[d.Key] = v
	case v == nil:
		delete(scoped[scopeKey], d.Key)
		if len(scoped[scopeKey]) == 0 {
			delete(scoped, scopeKey)
		}
	default:
		if scoped[scopeKey] == nil {
			scoped[scopeKey] = map[string]any{}
		}
		scoped[scopeKey][d.Key] = v
	}
	return s.saveLocked(values, scoped)
}

// saveLocked writes the settings, and takes values and scoped for them
// once written.
func (s *settingsStore) saveLocked(values map[string]any, scoped map[string]map[string]any) error {
	out := make(map[string]any, len(values)+1)
	maps.Copy(out, values)
	if len(scoped) > 0 {
		out[settingsScopedKey] = scoped
	}
	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	if err := fsutil.Write(s.path, b); err != nil {
		return err
	}
	s.values, s.scoped = values, scoped
	return nil
}

// forHostScoped is a setting as the plugin reads it in scopeKey.
func (s *settingsStore) forHostScoped(d SettingDecl, scopeKey string) (*hostapi.Setting, error) {
	v, set, err := s.valueScoped(d, scopeKey)
	if err != nil {
		return nil, fmt.Errorf("setting %s: %w", d.Key, err)
	}
	out := &hostapi.Setting{Key: d.Key, Type: hostapi.SettingType(hostapi.SettingType_value["SETTING_TYPE_"+strings.ToUpper(d.Type)]), Set: set}
	switch v := v.(type) {
	case string:
		out.Text = v
	case bool:
		out.Flag = v
	case float64:
		out.Number = v
	}
	return out, nil
}

func formatSettingValue(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

// forFront is a setting as a front-end shows it: a secret's value never,
// nor is it read for this, only whether the vault holds one. With an error
// it is the setting as declared, of which nothing is known to be set.
func (s *settingsStore) forFront(d SettingDecl) (*protocol.PluginSetting, error) {
	out := &protocol.PluginSetting{
		Key: d.Key, Type: d.Type, Label: d.Label, Description: d.Description,
		Options: d.Options, Scope: d.Scope,
	}
	if d.Type == SettingSecret {
		set, err := s.vault.has(vaultSetting + d.Key)
		if err == nil && !set {
			_, set, err = s.legacy(d.Key)
		}
		if err != nil {
			return out, err
		}
		out.Set = set
		out.ScopedSet, err = s.vault.list(vaultSetting + d.Key + "@")
		return out, err
	}
	v, set, err := s.valueScoped(d, "")
	if err != nil {
		return out, err
	}
	out.Set = set
	out.Value = formatSettingValue(v)
	s.mu.Lock()
	defer s.mu.Unlock()
	for scopeKey, m := range s.scoped {
		if sv, ok := m[d.Key]; ok && fits(d, sv) {
			if out.ScopedValues == nil {
				out.ScopedValues = map[string]string{}
			}
			out.ScopedValues[scopeKey] = formatSettingValue(sv)
		}
	}
	return out, nil
}

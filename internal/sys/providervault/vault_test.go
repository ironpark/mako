package providervault

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/mako/internal/sys/keychain"
)

func TestCustomSlotAndNormalize(t *testing.T) {
	tests := []struct {
		url     string
		want    string
		wantErr bool
	}{
		{"https://api.example.com/v1", "text_model:api.example.com:443", false},
		{"HTTP://LocalHost:8080/v1/chat", "text_model:localhost:8080", false},
		{"http://127.0.0.1/v1", "text_model:127.0.0.1:80", false},
		{"http://[::1]:11434/v1", "text_model:[::1]:11434", false},
		{"ftp://example.com/v1", "", true},
		{"https://user:pass@example.com/v1", "", true},
		{"not-a-url", "", true},
		{"", "", true},
	}
	for _, tc := range tests {
		got, err := CustomSlot(tc.url)
		if tc.wantErr {
			if err == nil {
				t.Errorf("CustomSlot(%q) = %q, want error", tc.url, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("CustomSlot(%q) = (%q, %v), want (%q, nil)", tc.url, got, err, tc.want)
		}
		if !IsCustomSlot(got) {
			t.Errorf("IsCustomSlot(%q) = false, want true", got)
		}
		if norm := NormalizeSlot(got); norm != got {
			t.Errorf("NormalizeSlot(%q) = %q, want %q", got, norm, got)
		}
	}

	if NormalizeSlot("anthropic") != ProviderAnthropic {
		t.Fatalf("NormalizeSlot(anthropic) = %q", NormalizeSlot("anthropic"))
	}
	if NormalizeSlot("text_model:bad") != "" {
		t.Fatalf("expected invalid custom slot rejected")
	}
}

func TestVaultAnthropicAndCustomSlotIsolation(t *testing.T) {
	dir := t.TempDir()
	v := New(dir, nil, "no keychain")

	t.Setenv("ANTHROPIC_API_KEY", "env-ant")
	if k, src, err := v.ResolveKey(ProviderAnthropic); err != nil || k != "env-ant" || src != "env" {
		t.Fatalf("anthropic env = %q %q %v", k, src, err)
	}
	if err := v.Set(ProviderAnthropic, "stored-ant"); err != nil {
		t.Fatal(err)
	}
	if k, src, err := v.ResolveKey(ProviderAnthropic); err != nil || k != "stored-ant" || src != "vault" {
		t.Fatalf("anthropic vault = %q %q %v", k, src, err)
	}

	slotA, err := CustomSlot("https://a.example.com/v1")
	if err != nil {
		t.Fatal(err)
	}
	slotB, err := CustomSlot("https://b.example.com/v1")
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Set(slotA, "secret-a"); err != nil {
		t.Fatal(err)
	}
	if k, src, err := v.ResolveKey(slotA); err != nil || k != "secret-a" || src != "vault" {
		t.Fatalf("slotA resolve = %q %q %v", k, src, err)
	}
	if k, src, err := v.ResolveKey(slotB); err != nil || k != "" || src != "" {
		t.Fatalf("slotB leaked key = %q %q %v", k, src, err)
	}

	// Verify file permissions and migration into keychain.
	fi, err := os.Stat(filepath.Join(dir, "provider-keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 0600", fi.Mode().Perm())
	}

	kc := &keychain.Fake{}
	v2 := New(dir, kc, "")
	if k, ok, err := v2.Get(slotA); err != nil || !ok || k != "secret-a" {
		t.Fatalf("migrated custom slot = %q %v %v", k, ok, err)
	}
	if err := v2.Delete(slotA); err != nil {
		t.Fatal(err)
	}
	if v2.Has(slotA) {
		t.Fatal("deleted custom slot still present")
	}
}

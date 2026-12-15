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
		{"https://api.example.com/v1", "text_model:https://api.example.com:443", false},
		{"HTTP://LocalHost:8080/v1/chat", "text_model:http://localhost:8080", false},
		{"HTTPS://LocalHost:8080/v1/chat", "text_model:https://localhost:8080", false},
		{"http://127.0.0.1/v1", "text_model:http://127.0.0.1:80", false},
		{"http://[::1]:11434/v1", "text_model:http://[::1]:11434", false},
		{"https://api.example.com/v1?api_key=secret", "", true},
		{"https://api.example.com/v1#frag", "", true},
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
	if NormalizeSlot("text_model:example.com:8443") != "" {
		t.Fatalf("expected schemeless custom slot rejected")
	}
}

func TestVaultAnthropicAndSchemeOriginSlotIsolation(t *testing.T) {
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

	// Same explicit host:port with HTTPS vs HTTP MUST resolve to distinct slots.
	slotHTTPS, err := CustomSlot("https://api.example.com:8443/v1")
	if err != nil {
		t.Fatal(err)
	}
	slotHTTP, err := CustomSlot("http://api.example.com:8443/v1")
	if err != nil {
		t.Fatal(err)
	}
	if slotHTTPS == slotHTTP {
		t.Fatalf("HTTPS and HTTP on same port collided: %q", slotHTTPS)
	}
	if err := v.Set(slotHTTPS, "https-secret"); err != nil {
		t.Fatal(err)
	}
	if k, src, err := v.ResolveKey(slotHTTPS); err != nil || k != "https-secret" || src != "vault" {
		t.Fatalf("slotHTTPS resolve = %q %q %v", k, src, err)
	}
	if k, src, err := v.ResolveKey(slotHTTP); err != nil || k != "" || src != "" {
		t.Fatalf("http downgrade leaked https key = %q %q %v", k, src, err)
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
	if k, ok, err := v2.Get(slotHTTPS); err != nil || !ok || k != "https-secret" {
		t.Fatalf("migrated custom slot = %q %v %v", k, ok, err)
	}
	if err := v2.Delete(slotHTTPS); err != nil {
		t.Fatal(err)
	}
	if v2.Has(slotHTTPS) {
		t.Fatal("deleted custom slot still present")
	}
}

func TestVaultCachedValuesNeverTouchesColdKeychain(t *testing.T) {
	dir := t.TempDir()
	seedKC := &keychain.Fake{}
	seedVault := New(dir, seedKC, "")
	if err := seedVault.Set(ProviderOpenAI, "cold-openai-key-12345"); err != nil {
		t.Fatal(err)
	}
	if err := seedVault.Set(ProviderAnthropic, "warm-anthropic-key-67890"); err != nil {
		t.Fatal(err)
	}

	// Simulate fresh daemon startup with a cold OS keychain whose slots are
	// listed in provider-keys-index.json on disk, but not yet fetched into RAM.
	coldVault := New(dir, seedKC, "")
	seedKC.Calls = 0

	if got := coldVault.CachedValues(); len(got) != 0 {
		t.Fatalf("cold CachedValues() = %v, want empty", got)
	}
	if seedKC.Calls != 0 {
		t.Fatalf("CachedValues() triggered %d keychain calls on cold vault, want 0", seedKC.Calls)
	}

	// Warm a single slot via Get; subsequent CachedValues() must return only
	// that warmed value with zero additional keychain calls.
	if val, ok, err := coldVault.Get(ProviderAnthropic); err != nil || !ok || val != "warm-anthropic-key-67890" {
		t.Fatalf("Get(anthropic) = %q %v %v", val, ok, err)
	}
	callsAfterWarm := seedKC.Calls
	cached := coldVault.CachedValues()
	if seedKC.Calls != callsAfterWarm {
		t.Fatalf("CachedValues() made extra keychain calls: before=%d after=%d", callsAfterWarm, seedKC.Calls)
	}
	if len(cached) != 1 || cached[0] != "warm-anthropic-key-67890" {
		t.Fatalf("CachedValues() = %v, want [warm-anthropic-key-67890]", cached)
	}
}

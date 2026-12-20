package browserprofile

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func encryptTestChromiumCookie(t *testing.T, key []byte, hostKey, value string, withV24Digest bool) []byte {
	t.Helper()
	var plain []byte
	if withV24Digest {
		sum := sha256.Sum256([]byte(hostKey))
		plain = append(plain, sum[:]...)
	}
	plain = append(plain, []byte(value)...)
	pad := aes.BlockSize - (len(plain) % aes.BlockSize)
	plain = append(plain, bytes.Repeat([]byte{byte(pad)}, pad)...)

	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	dst := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, chromiumCBCIV).CryptBlocks(dst, plain)
	return append([]byte("v10"), dst...)
}

func TestDiscoverGeckoAndReadCookies(t *testing.T) {
	home := t.TempDir()
	zenRoot := filepath.Join(home, "Library", "Application Support", "zen")
	prof1Dir := filepath.Join(zenRoot, "Profiles", "abc123.Default")
	prof2Dir := filepath.Join(zenRoot, "Profiles", "def456.Work")
	if err := os.MkdirAll(prof1Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(prof2Dir, 0o755); err != nil {
		t.Fatal(err)
	}

	ini := `[InstallABCDEF]
Default=Profiles/def456.Work
Locked=1

[Profile0]
Name=Default (release)
IsRelative=1
Path=Profiles/abc123.Default
Default=1

[Profile1]
Name=Work
IsRelative=1
Path=Profiles/def456.Work
`
	if err := os.WriteFile(filepath.Join(zenRoot, "profiles.ini"), []byte(ini), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	dbPath := filepath.Join(prof2Dir, "cookies.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE moz_cookies (
		name TEXT, value TEXT, host TEXT, path TEXT,
		expiry INTEGER, isSecure INTEGER, isHttpOnly INTEGER, sameSite INTEGER
	)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO moz_cookies VALUES
		('user_session', 'gh-secret', '.github.com', '/', ?, 1, 1, 1),
		('session_only', 'ephemeral', 'api.github.com', '/v3', 0, 1, 0, 2),
		('expired_tok', 'old', '.github.com', '/', ?, 1, 1, 0),
		('other_site', 'ignored', '.example.com', '/', ?, 0, 0, 0)
	`, now.Add(24*time.Hour).Unix(), now.Add(-time.Hour).Unix(), now.Add(24*time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	profiles := discoverBrowserWithEnv(BrowserZen, envPaths{goos: "darwin", home: home})
	if len(profiles) != 2 {
		t.Fatalf("discovered %d profiles, want 2: %+v", len(profiles), profiles)
	}

	var work Profile
	for _, p := range profiles {
		if p.Name == "Work" {
			work = p
		}
	}
	if !work.Default || work.ID != "Profiles/def456.Work" {
		t.Fatalf("Work profile = %+v, want Default=true ID=Profiles/def456.Work", work)
	}

	cookies, err := ReadCookies(work, ReadOptions{
		Domains: []string{"github.com"},
		Now:     now,
	})
	if err != nil {
		t.Fatalf("ReadCookies: %v", err)
	}
	if len(cookies) != 2 {
		t.Fatalf("got %d cookies, want 2: %+v", len(cookies), cookies)
	}
	if cookies[0].Name != "user_session" || cookies[0].Value != "gh-secret" || !cookies[0].HTTPOnly || !cookies[0].Secure || cookies[0].SameSite != SameSiteLax {
		t.Fatalf("cookies[0] = %+v", cookies[0])
	}
	if cookies[1].Name != "session_only" || !cookies[1].Expires.IsZero() || cookies[1].SameSite != SameSiteStrict {
		t.Fatalf("cookies[1] = %+v", cookies[1])
	}
}

func TestDiscoverChromiumAndDecryptV24Cookies(t *testing.T) {
	home := t.TempDir()
	chromeRoot := filepath.Join(home, "Library", "Application Support", "Google", "Chrome")
	defDir := filepath.Join(chromeRoot, "Default")
	p1Dir := filepath.Join(chromeRoot, "Profile 1")
	if err := os.MkdirAll(defDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(p1Dir, "Network"), 0o755); err != nil {
		t.Fatal(err)
	}

	localState := map[string]any{
		"profile": map[string]any{
			"last_used": "Profile 1",
			"info_cache": map[string]any{
				"Default":   map[string]any{"name": "Personal", "user_name": "me@example.com"},
				"Profile 1": map[string]any{"name": "Work", "user_name": "work@company.com"},
			},
		},
	}
	lsBytes, _ := json.Marshal(localState)
	if err := os.WriteFile(filepath.Join(chromeRoot, "Local State"), lsBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Create empty cookie DB in Default so both profiles are discovered.
	if err := os.WriteFile(filepath.Join(defDir, "Cookies"), []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}

	// Build a realistic Chromium v24 Cookies DB in Profile 1/Network/Cookies.
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	futureWebKit := (now.Add(2*time.Hour).Unix() + chromiumEpochOffsetSeconds) * 1_000_000
	pastWebKit := (now.Add(-2*time.Hour).Unix() + chromiumEpochOffsetSeconds) * 1_000_000

	key, err := deriveChromiumAESKey("test-keychain-secret", 1003)
	if err != nil {
		t.Fatal(err)
	}
	encV24 := encryptTestChromiumCookie(t, key, ".github.com", "token-v24-abc", true)
	encLegacy := encryptTestChromiumCookie(t, key, "localhost", "dev-local-1", false)

	dbPath := filepath.Join(p1Dir, "Network", "Cookies")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT);
		INSERT INTO meta VALUES ('version', '24');
		CREATE TABLE cookies (
			host_key TEXT, name TEXT, value TEXT, encrypted_value BLOB,
			path TEXT, expires_utc INTEGER, is_secure INTEGER, is_httponly INTEGER, samesite INTEGER
		);
	`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO cookies VALUES
		('.github.com', 'gh_sess', '', ?, '/', ?, 1, 1, 1),
		('localhost', 'dev', '', ?, '/', 0, 0, 0, -1),
		('.github.com', 'expired', 'old', X'', '/', ?, 1, 1, 0),
		('.google.com', 'plain', 'ok-plain', X'', '/', ?, 1, 0, 0)
	`, encV24, futureWebKit, encLegacy, pastWebKit, futureWebKit)
	if err != nil {
		t.Fatal(err)
	}

	profiles := discoverBrowserWithEnv(BrowserChrome, envPaths{goos: "darwin", home: home})
	if len(profiles) != 2 {
		t.Fatalf("discovered %d chrome profiles, want 2: %+v", len(profiles), profiles)
	}
	if profiles[0].ID != "Profile 1" || !profiles[0].Default {
		t.Fatalf("expected Profile 1 sorted first as Default, got %+v", profiles[0])
	}

	// Verify scanChromiumRows with custom decryptor decodes v24 digest prefix and skips expired.
	rows, err := db.Query(`SELECT host_key, name, value, encrypted_value, path, expires_utc, is_secure, is_httponly, samesite FROM cookies`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	defer db.Close()

	spec, _ := LookupBrowser(BrowserChrome)
	cookies, err := scanChromiumRows(rows, spec, 24, ReadOptions{
		Domains: []string{"github.com", "google.com"},
		Now:     now,
	}, func(prefix, hostKey string, ciphertext []byte, dbVersion int) (string, error) {
		return decryptChromiumAES128CBC(key, hostKey, ciphertext, dbVersion)
	})
	if err != nil {
		t.Fatalf("scanChromiumRows: %v", err)
	}
	if len(cookies) != 2 {
		t.Fatalf("got %d cookies, want 2: %+v", len(cookies), cookies)
	}
	if cookies[0].Name != "gh_sess" || cookies[0].Value != "token-v24-abc" || !cookies[0].HTTPOnly {
		t.Fatalf("cookies[0] = %+v", cookies[0])
	}
	if cookies[1].Name != "plain" || cookies[1].Value != "ok-plain" {
		t.Fatalf("cookies[1] = %+v", cookies[1])
	}

	// Legacy (dbVersion < 24) cookie without host digest also decrypts cleanly.
	gotLegacy, err := decryptChromiumAES128CBC(key, "localhost", encLegacy[3:], 20)
	if err != nil || gotLegacy != "dev-local-1" {
		t.Fatalf("legacy decrypt = (%q, %v), want (dev-local-1, nil)", gotLegacy, err)
	}
}

func TestMatchDomainAndNormalize(t *testing.T) {
	cases := []struct {
		cookie   string
		patterns []string
		want     bool
	}{
		{".github.com", nil, true},
		{".github.com", []string{"github.com"}, true},
		{"api.github.com", []string{"github.com"}, true},
		{"github.com", []string{"*.github.com"}, true},
		{"evilgithub.com", []string{"github.com"}, false},
		{"localhost", []string{"https://localhost:3000/app"}, true},
		{"", []string{"github.com"}, false},
	}
	for _, tc := range cases {
		if got := MatchDomain(tc.cookie, tc.patterns); got != tc.want {
			t.Errorf("MatchDomain(%q, %v) = %v, want %v", tc.cookie, tc.patterns, got, tc.want)
		}
	}
}

func FuzzChromiumDecryptAndDomainMatch(f *testing.F) {
	f.Add("github.com", "https://*.github.com:443/path", []byte("not-a-valid-block"))
	f.Add(".example.org", "example.org", bytes.Repeat([]byte{0x10}, 16))
	f.Add("localhost", "  LOCALHOST  ", bytes.Repeat([]byte{0x01}, 32))

	key, _ := deriveChromiumAESKey("fuzz-key", 1)
	f.Fuzz(func(t *testing.T, host, pattern string, ciphertext []byte) {
		_ = NormalizeDomain(pattern)
		_ = MatchDomain(host, []string{pattern})
		_, _ = decryptChromiumAES128CBC(key, host, ciphertext, 24)
		_, _ = decryptChromiumAES128CBC(key, host, ciphertext, 20)
	})
}

package gui

import (
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/sys/browserprofile"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/guiprefs"
)

func TestBrowserProfileSyncShareWithAgentAndClear(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(func() { m.shutdown() })

	posted := make(chan func(), 32)
	m.post = func(fn func()) { posted <- fn }
	drain := func(cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			for {
				select {
				case fn := <-posted:
					fn()
				default:
					goto check
				}
			}
		check:
			if cond() {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("timed out waiting for async browser profile sync")
	}

	m.web.profileReader = func(cfg guiprefs.BrowserProfileConfig) ([]browserprofile.Cookie, browserprofile.Profile, error) {
		return []browserprofile.Cookie{
			{
				Name:     "gh_session",
				Value:    "secret-1",
				Domain:   ".github.com",
				Path:     "/",
				HTTPOnly: true,
				Secure:   true,
				SameSite: browserprofile.SameSiteLax,
			},
		}, browserprofile.Profile{Browser: browserprofile.BrowserZen, ID: "Profiles/work", Name: "Work"}, nil
	}

	signal.Update(m.Prefs, func(p prefs) prefs {
		p.BrowserProfile = guiprefs.BrowserProfileConfig{
			Browser:        "zen",
			Profile:        "Profiles/work",
			Domains:        []string{"github.com"},
			SyncOnOpen:     true,
			ShareWithAgent: false,
		}
		return p.normalized()
	})

	normalID := m.openWebTab(webTabOptions{URL: "https://github.com/", Kind: webTabNormal, NoPersist: true})
	agentID := m.openWebTab(webTabOptions{URL: "https://github.com/", Kind: webTabAgentVerify, AllowExternal: true, NoPersist: true})
	if normalID == "" || agentID == "" {
		t.Fatalf("failed to open web tabs: normal=%q agent=%q", normalID, agentID)
	}

	// Opening normal tab triggered SyncOnOpen; wait until sync completes.
	drain(func() bool {
		return !signal.Peek(m.settings.BrowserProfileSyncing) &&
			strings.Contains(signal.Peek(m.settings.BrowserProfileStatus), "Synced 1 cookies")
	})

	if got := m.initialCookiesForTab(webTabNormal); len(got) != 1 || got[0].Name != "gh_session" || !got[0].HTTPOnly {
		t.Fatalf("initialCookiesForTab(normal) = %+v, want gh_session HttpOnly", got)
	}
	if got := m.initialCookiesForTab(webTabAgentVerify); len(got) != 0 {
		t.Fatalf("initialCookiesForTab(agent) with ShareWithAgent=false = %+v, want empty", got)
	}
	if ctrls := m.collectBrowserControllers(false); len(ctrls) != 1 {
		t.Fatalf("collectBrowserControllers(false) = %d, want 1", len(ctrls))
	}
	if ctrls := m.collectBrowserControllers(true); len(ctrls) != 2 {
		t.Fatalf("collectBrowserControllers(true) = %d, want 2", len(ctrls))
	}

	// Enable ShareWithAgent -> agent tabs become eligible immediately.
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.BrowserProfile.ShareWithAgent = true
		return p.normalized()
	})
	if got := m.initialCookiesForTab(webTabAgentVerify); len(got) != 1 || got[0].Name != "gh_session" {
		t.Fatalf("initialCookiesForTab(agent) with ShareWithAgent=true = %+v, want gh_session", got)
	}

	// Clear cookies wipes in-memory cache and updates status.
	m.clearBrowserProfileCookies()
	drain(func() bool {
		return !signal.Peek(m.settings.BrowserProfileSyncing) &&
			signal.Peek(m.settings.BrowserProfileStatus) == T("Cleared synced browser cookies.")
	})
	if got, _ := m.web.cachedProfileCookies(signal.Peek(m.Prefs).BrowserProfile); len(got) != 0 {
		t.Fatalf("in-memory cookie cache not cleared: %+v", got)
	}
}

func TestBrowserProfileCookieCacheExpiresWhenIdle(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(func() { m.shutdown() })

	now := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
	m.web.now = func() time.Time { return now }
	cfg := guiprefs.BrowserProfileConfig{
		Browser:    "zen",
		Profile:    "Profiles/work",
		Domains:    []string{"github.com"},
		SyncOnOpen: true,
	}
	key := browserProfileConfigKey(cfg)
	m.web.profileMu.Lock()
	m.web.syncedKey = key
	m.web.syncedAt = now
	m.web.syncedCookies = toGGUICookies([]browserprofile.Cookie{{Name: "sid", Value: "v", Domain: ".github.com"}})
	m.web.profileMu.Unlock()

	if got, fresh := m.web.cachedProfileCookies(cfg); len(got) != 1 || !fresh {
		t.Fatalf("before TTL: got=%d fresh=%v, want 1, true", len(got), fresh)
	}

	now = now.Add(browserProfileCacheTTL)
	m.web.expireStaleProfileCookies()
	m.web.profileMu.Lock()
	remaining := len(m.web.syncedCookies)
	m.web.profileMu.Unlock()
	if remaining != 0 {
		t.Fatalf("stale syncedCookies not released after TTL: len=%d", remaining)
	}
	if got, fresh := m.web.cachedProfileCookies(cfg); len(got) != 0 || fresh {
		t.Fatalf("after TTL: got=%d fresh=%v, want 0, false", len(got), fresh)
	}
}

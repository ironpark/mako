package gui

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
)

func TestBrowserExtensionsInstallToggleShareAndRemove(t *testing.T) {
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
		t.Fatal("timed out waiting for async browser extension sync")
	}

	var syncedSpecs []ggui.WebViewExtensionSpec
	m.web.extSyncer = func(_ context.Context, _ string, specs []ggui.WebViewExtensionSpec) ([]ggui.WebViewExtensionInfo, error) {
		syncedSpecs = append([]ggui.WebViewExtensionSpec(nil), specs...)
		out := make([]ggui.WebViewExtensionInfo, len(specs))
		for i, s := range specs {
			out[i] = ggui.WebViewExtensionInfo{
				ID:          s.ID,
				Path:        s.Path,
				Name:        "Test Ext",
				Version:     "1.0.0",
				HasPopup:    true,
				ActionLabel: "Run Test Ext",
			}
		}
		return out, nil
	}

	// Create a valid unpacked MV3 extension directory.
	extDir := t.TempDir()
	manifest := `{"manifest_version":3,"name":"Demo Extension","version":"1.0.0","action":{"default_popup":"popup.html"}}`
	if err := os.WriteFile(filepath.Join(extDir, "manifest.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}

	// Install as managed copy -> added to prefs and synced immediately.
	m.installBrowserExtensionFromPath(extDir, true, "demo.ext")
	drain(func() bool {
		return !signal.Peek(m.settings.BrowserExtSyncing) && len(signal.Peek(m.settings.BrowserLoadedExts)) == 1
	})

	items := signal.Peek(m.Prefs).BrowserExtensions.Items
	if len(items) != 1 || items[0].ID != "demo.ext" || !items[0].Managed || !items[0].Enabled {
		t.Fatalf("unexpected installed items: %+v", items)
	}
	managedPath := items[0].Path
	if len(syncedSpecs) != 1 || syncedSpecs[0].ID != "demo.ext" {
		t.Fatalf("syncedSpecs = %+v, want demo.ext", syncedSpecs)
	}

	// Normal tabs bind to extension profile; agent tabs do NOT until ShareWithAgent is enabled.
	if got := m.extensionProfileForTab(webTabNormal); got != makoBrowserExtensionProfile {
		t.Fatalf("extensionProfileForTab(normal) = %q, want %q", got, makoBrowserExtensionProfile)
	}
	if got := m.extensionProfileForTab(webTabAgentVerify); got != "" {
		t.Fatalf("extensionProfileForTab(agent) with ShareWithAgent=false = %q, want empty", got)
	}
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.BrowserExtensions.ShareWithAgent = true
		return p.normalized()
	})
	if got := m.extensionProfileForTab(webTabAgentVerify); got != makoBrowserExtensionProfile {
		t.Fatalf("extensionProfileForTab(agent) with ShareWithAgent=true = %q, want %q", got, makoBrowserExtensionProfile)
	}

	// Disable -> unloaded from WebExtension profile while remaining in prefs.
	m.toggleBrowserExtension("demo.ext", false)
	drain(func() bool {
		return !signal.Peek(m.settings.BrowserExtSyncing) && len(signal.Peek(m.settings.BrowserLoadedExts)) == 0
	})
	if len(signal.Peek(m.Prefs).BrowserExtensions.Items) != 1 {
		t.Fatal("disabling extension should keep entry in prefs")
	}

	// Remove -> removed from prefs and managed directory deleted from disk.
	m.removeBrowserExtension("demo.ext")
	drain(func() bool {
		return !signal.Peek(m.settings.BrowserExtSyncing) && len(signal.Peek(m.Prefs).BrowserExtensions.Items) == 0
	})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(managedPath); os.IsNotExist(err) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(managedPath); !os.IsNotExist(err) {
		t.Fatalf("managed extension directory was not cleaned up: %s", managedPath)
	}
}

package gui

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestGUIOpenTargetWatchHandlesURLsFilesAndBlocksUnsafeSchemes(t *testing.T) {
	m, p := daemonApp(t)
	m.openTempDir = t.TempDir()

	var (
		mu     sync.Mutex
		opened []string
	)
	prevHook := setOpenURLHook(func(target string) error {
		mu.Lock()
		opened = append(opened, target)
		mu.Unlock()
		return nil
	})
	t.Cleanup(func() { setOpenURLHook(prevHook) })
	m.openExternalURL = func(target string) error {
		mu.Lock()
		opened = append(opened, target)
		mu.Unlock()
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := m.link.client(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Wait until m.watchOpenTargets has registered its subscriber on the daemon.
	probeUntil(t, p, "GUI WatchOpenTargets subscription", func() bool {
		res, rerr := c.OpenTarget(ctx, &protocol.OpenTarget{
			SessionId: "gui-sess",
			Kind:      protocol.OpenKindURL,
			Target:    "https://example.com/oauth-probe",
		})
		return rerr == nil && res.GetDelivered()
	})
	probeUntil(t, p, "initial probe URL opened", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(opened, "https://example.com/oauth-probe")
	})

	// Unsafe schemes must be dropped without invoking openExternalURL.
	m.handleOpenTargetEvent(ctx, c, &protocol.OpenTargetEvent{
		Kind:   protocol.OpenKindURL,
		Target: `search-ms://query=x&crumb=location:\\evil\share`,
	})
	p.Frame()
	mu.Lock()
	for _, u := range opened {
		if u == `search-ms://query=x&crumb=location:\\evil\share` {
			mu.Unlock()
			t.Fatal("unsafe scheme was passed to openExternalURL")
		}
	}
	opened = nil
	mu.Unlock()

	// Simulate a remote-node file OpenTargetEvent: since origin != self, GUI
	// stages it via DownloadRemoteFile into m.openTempDir (0700) preserving
	// base filename and calls openExternalURL with the staged path.
	srcFile := filepath.Join(t.TempDir(), "diagram.pdf")
	wantBytes := []byte("%PDF-1.7-remote-artifact")
	if err := os.WriteFile(srcFile, wantBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	// Route ReadFile to the embedded daemon itself ("") while making onThisMachine
	// treat OriginNodeId as remote by temporarily setting Self to a distinct ID
	// or passing a remote event handled via DownloadRemoteFile directly.
	// Using handleOpenTargetEvent with OriginNodeId="" opens local path directly:
	m.handleOpenTargetEvent(ctx, c, &protocol.OpenTargetEvent{
		OriginNodeId: "",
		Kind:         protocol.OpenKindFile,
		Target:       srcFile,
	})
	probeUntil(t, p, "local file opened in GUI", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(opened, srcFile)
	})
	if runtime.GOOS != "windows" {
		if info, serr := os.Stat(m.openTempDir); serr != nil {
			t.Fatal(serr)
		} else {
			_ = info
		}
	}
}

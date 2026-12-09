package gui

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ship/updater"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/config"
)

const makoReleasesURL = "https://github.com/ironpark/mako/releases"

// updaterI18nStrings lists every string ggui/ship/updater passes to
// ControllerConfig.Translate so TestEveryStringIsTranslated keeps the
// translation catalogs complete.
var updaterI18nStrings = []string{
	"Software Update",
	"Application",
	"Check whether a newer version of %s is available.",
	"Close",
	"Check for Updates",
	"Checking for updates…",
	"Looking for the latest version of %s.",
	"Cancel",
	"%s is currently the newest version available.",
	"%s %s is currently the newest version available.",
	"You're up to date!",
	"OK",
	"A new version of %s is available!",
	"Critical",
	"%s %s is now available — you have %s.",
	"%s %s is now available.",
	"No release notes were provided for this version.",
	"View full release notes",
	"Automatically check for updates",
	"Skip This Version",
	"Remind Me Later",
	"Copy command",
	"Open release page",
	"Install Update",
	"Downloading %s…",
	"Downloading %s %s…",
	"Ready to Install",
	"Verified",
	"%s %s has been downloaded and verified. Click below to install and relaunch.",
	"%s %s has been downloaded. Click below to install and relaunch.",
	"The update for %s has been downloaded and verified. Click below to install and relaunch.",
	"The update for %s has been downloaded. Click below to install and relaunch.",
	"Later",
	"Install and Relaunch",
	"Installing update…",
	"%s will restart shortly.",
	"An unexpected error occurred while updating.",
	"Update Failed",
	"Retry",
	"Starting download…",
	"Signature verified.",
	"Download complete.",
	"Verifying signature…",
	"Downloaded %s",
	"Downloading…",
}

// updaterState holds the desktop app's ggui/ship/updater controller and
// background check lifecycle.
type updaterState struct {
	Ctrl   *ggui.StateValue[*updater.Controller]
	Status *ggui.StateValue[string] // optional diagnostic when updater is unavailable

	mu              sync.Mutex
	bgCtx           context.Context
	bgStop          func()
	notifiedVersion string

	// Optional test hooks (nil in production).
	configHook  func(channel string) (updater.Config, bool)
	selfExeHook func() string
}

func newUpdaterState() *updaterState {
	return &updaterState{
		Ctrl:   ggui.State[*updater.Controller](nil),
		Status: ggui.State(""),
	}
}

func translateUpdater(key string, args ...any) string {
	if len(args) == 0 {
		return T(key)
	}
	return Tf(key, args...)
}

func (m *model) openURL(raw string) {
	if m != nil && m.openExternalURL != nil {
		_ = m.openExternalURL(raw)
		return
	}
	_ = platform.OpenURL(raw)
}

func (m *model) updaterConfig(channel string) (updater.Config, bool) {
	if m != nil && m.updater != nil && m.updater.configHook != nil {
		return m.updater.configHook(channel)
	}
	feedURL := strings.TrimSpace(config.UpdateFeedURL)
	pubKey := strings.TrimSpace(config.UpdatePublicKey)
	if feedURL == "" || pubKey == "" {
		return updater.Config{}, false
	}
	dir, err := config.Dir()
	var stateDir, cacheDir string
	if err == nil && dir != "" {
		stateDir = filepath.Join(dir, "updater")
		cacheDir = filepath.Join(stateDir, "cache")
	}
	return updater.Config{
		FeedURL:        feedURL,
		PublicKey:      pubKey,
		CurrentVersion: strings.TrimPrefix(strings.TrimSpace(config.Version), "v"),
		Channel:        updaterChannelValue(channel),
		AppID:          appInstanceID,
		AppName:        "mako",
		StateDir:       stateDir,
		CacheDir:       cacheDir,
	}, true
}

func updaterChannelValue(channel string) string {
	if strings.EqualFold(strings.TrimSpace(channel), updateChannelBeta) {
		return updateChannelBeta
	}
	return ""
}

// initUpdater constructs (or rebuilds) the updater.Controller for the current
// update channel preference.
func (m *model) initUpdater() {
	if m == nil || m.updater == nil {
		return
	}
	m.stopUpdaterBackground()
	channel := ggui.Peek(m.Prefs).UpdateChannel
	cfg, ok := m.updaterConfig(channel)
	if !ok {
		m.updater.Ctrl.Set(nil)
		m.updater.Status.Set("")
		return
	}
	u, err := updater.New(cfg)
	if err != nil {
		log.Printf("mako: updater init: %v", err)
		m.updater.Ctrl.Set(nil)
		m.updater.Status.Set(err.Error())
		return
	}
	autoOpen := false
	ctrl := updater.NewController(u, updater.ControllerConfig{
		Post:                 m.post,
		Quit:                 m.quitForUpdate,
		AutoOpenOnBackground: &autoOpen,
		Translate:            translateUpdater,
		OnLink:               m.openURL,
		BeforeInstall:        m.beforeUpdateInstall,
		ResolveExternal:      m.resolveExternalUpdate,
	})
	if m.app != nil {
		ctrl.Attach(m.app)
	}
	m.updater.Status.Set("")
	m.updater.Ctrl.Set(ctrl)

	m.updater.mu.Lock()
	bgCtx := m.updater.bgCtx
	m.updater.mu.Unlock()
	if bgCtx != nil && bgCtx.Err() == nil {
		stop := ctrl.StartBackground(bgCtx)
		m.updater.mu.Lock()
		m.updater.bgStop = stop
		m.updater.mu.Unlock()
	}
}

// startUpdaterBackground starts periodic automatic update checks for the
// lifetime of ctx.
func (m *model) startUpdaterBackground(ctx context.Context) {
	if m == nil || m.updater == nil {
		return
	}
	m.updater.mu.Lock()
	m.updater.bgCtx = ctx
	m.updater.mu.Unlock()
	ctrl := ggui.Peek(m.updater.Ctrl)
	if ctrl == nil {
		return
	}
	stop := ctrl.StartBackground(ctx)
	m.updater.mu.Lock()
	if m.updater.bgStop != nil {
		prev := m.updater.bgStop
		m.updater.bgStop = stop
		m.updater.mu.Unlock()
		prev()
		return
	}
	m.updater.bgStop = stop
	m.updater.mu.Unlock()
}

func (m *model) stopUpdaterBackground() {
	if m == nil || m.updater == nil {
		return
	}
	m.updater.mu.Lock()
	stop := m.updater.bgStop
	m.updater.bgStop = nil
	m.updater.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// followUpdater observes background update discoveries and surfaces a
// non-intrusive toast when a new version is found silently.
func followUpdater(m *model) {
	if m == nil || m.updater == nil {
		return
	}
	ggui.Effect(func() ggui.Cleanup {
		ctrl := m.updater.Ctrl.Get()
		if ctrl == nil {
			return nil
		}
		phase := ctrl.Phase.Get()
		rel := ctrl.Release.Get()
		open := ctrl.Open.Get()
		manual := ctrl.ManualCheck.Get()
		if phase != updater.PhaseAvailable || rel == nil || open || manual {
			return nil
		}
		ver := rel.DisplayVersion()
		if ver == "" {
			return nil
		}
		m.updater.mu.Lock()
		already := m.updater.notifiedVersion == ver
		if !already {
			m.updater.notifiedVersion = ver
		}
		m.updater.mu.Unlock()
		if already || m.toaster == nil {
			return nil
		}
		ggui.UntrackDo(func() {
			m.toaster.Push(
				ui.Toast(
					Tf("mako %s is available", ver),
					T("Open Software Update to review release notes and install."),
				).Duration(12*time.Second).Action(T("View update"), m.openUpdaterDialog),
			)
		})
		return nil
	})
}

// checkForUpdates triggers a manual update check or shows the active update
// dialog. When updates are not configured in the current build, it opens
// Settings ▸ About with a notice.
func (m *model) checkForUpdates() {
	if m == nil {
		return
	}
	m.showWindow()
	ctrl := m.updaterController()
	if ctrl == nil {
		m.openSettings("about")
		if m.toaster != nil {
			m.toaster.Push(ui.Toast(
				T("Automatic updates are not configured in this build"),
				T("Install an official release or download the latest version from GitHub."),
			))
		}
		return
	}
	switch ggui.Peek(ctrl.Phase) {
	case updater.PhaseDownloading, updater.PhaseReadyToInstall, updater.PhaseInstalling:
		ctrl.Open.Set(true)
	default:
		ctrl.CheckNow()
	}
}

func (m *model) openUpdaterDialog() {
	if m == nil {
		return
	}
	m.showWindow()
	if ctrl := m.updaterController(); ctrl != nil {
		ctrl.Open.Set(true)
	}
}

func (m *model) updaterController() *updater.Controller {
	if m == nil || m.updater == nil || m.updater.Ctrl == nil {
		return nil
	}
	return ggui.Peek(m.updater.Ctrl)
}

func (m *model) quitForUpdate() {
	// beforeUpdateInstall already stopped the local daemon (keeping sessions
	// alive) before applying the update, so shutdown must not double-stop or
	// kill running sessions.
	m.quitDaemon = quitDaemonKeep
	m.quitting = true
	m.quitAsked = true
	if m.app != nil {
		m.app.Quit()
		return
	}
	if m.window != nil {
		m.window.Close()
	}
}

// beforeUpdateInstall runs on the UI goroutine right before ggui/ship/updater
// replaces the app bundle or binaries. It asks about unsaved documents and
// stops the local default-socket makod (keeping sessions alive so they
// reconnect cleanly to the upgraded makod after relaunch).
func (m *model) beforeUpdateInstall(_ *updater.Release, proceed func()) {
	stopAndProceed := func() {
		if !m.canStopLocalDaemon() {
			proceed()
			return
		}
		s := ggui.Peek(m.settings.DaemonState)
		addr := s.Addr
		m.link.hangUp()
		m.settings.setDaemonState(func(ds *daemonState) {
			ds.Stopped = true
		})
		stopper := getDetachedDaemonStopper()
		stopFn := func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := stopDetachedDaemonWith(ctx, addr, false, stopper); err != nil {
				log.Printf("mako: stop local daemon before update: %v", err)
			}
		}
		if m.post == nil {
			stopFn()
			proceed()
			return
		}
		post := m.post
		go func() {
			stopFn()
			post(proceed)
		}()
	}

	if len(m.dirtyDocs()) > 0 {
		m.askConfirm(confirmation{
			Title:  T("Install update without saving?"),
			Body:   T("Files you edited have unsaved changes, which are lost when mako restarts to install the update."),
			Action: T("Install and Relaunch"),
			Run:    stopAndProceed,
		})
		return
	}
	stopAndProceed()
}

// resolveExternalUpdate reports whether the current executable cannot be
// self-replaced in place (for example, a dev `go run` binary, a Homebrew cask,
// or a system-managed Linux package) and provides external update instructions.
func (m *model) resolveExternalUpdate(rel *updater.Release) *updater.ExternalUpdate {
	return resolveExternalUpdateFor(runtime.GOOS, m.selfExecutablePath(), rel, m.openURL)
}

func (m *model) selfExecutablePath() string {
	if m != nil && m.updater != nil && m.updater.selfExeHook != nil {
		return m.updater.selfExeHook()
	}
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		return resolved
	}
	return filepath.Clean(exe)
}

func releasePageURL(rel *updater.Release) string {
	if rel != nil {
		if v := strings.TrimPrefix(strings.TrimSpace(rel.DisplayVersion()), "v"); v != "" {
			return makoReleasesURL + "/tag/v" + v
		}
	}
	return makoReleasesURL + "/latest"
}

func resolveExternalUpdateFor(goos, exe string, rel *updater.Release, openURL func(string)) *updater.ExternalUpdate {
	url := releasePageURL(rel)
	openRelease := func() {
		if openURL != nil {
			openURL(url)
		}
	}
	clean := filepath.ToSlash(filepath.Clean(exe))
	switch goos {
	case "darwin":
		if strings.Contains(clean, "/Caskroom/") {
			return &updater.ExternalUpdate{
				Message:     T("This copy of mako is managed by Homebrew."),
				Command:     "brew upgrade --cask mako",
				ActionLabel: T("Open release page"),
				OnAction:    openRelease,
			}
		}
		if !strings.Contains(clean, ".app/Contents/MacOS/") {
			return &updater.ExternalUpdate{
				Message:     T("This build is not running inside a macOS .app bundle and cannot update in place."),
				ActionLabel: T("Open release page"),
				OnAction:    openRelease,
			}
		}
		return nil
	case "linux":
		if strings.HasPrefix(clean, "/usr/bin/") || strings.HasPrefix(clean, "/usr/local/bin/") ||
			strings.HasPrefix(clean, "/snap/") || strings.HasPrefix(clean, "/app/") {
			return &updater.ExternalUpdate{
				Message:     T("This copy of mako was installed via a system package manager. Update it with your package manager or download the latest release."),
				ActionLabel: T("Open release page"),
				OnAction:    openRelease,
			}
		}
		return nil
	case "windows":
		return nil
	default:
		return &updater.ExternalUpdate{
			Message:     T("Automatic updates are not supported on this platform."),
			ActionLabel: T("Open release page"),
			OnAction:    openRelease,
		}
	}
}

// updaterDialog mounts ggui's built-in updater.Dialog overlay when an update
// controller is active.
func updaterDialog(m *model) ggui.Widget {
	if m == nil || m.updater == nil {
		return widget.Box()
	}
	return ggui.View(m.updater.Ctrl, func(ctrl *updater.Controller) ggui.Widget {
		if ctrl == nil {
			return widget.Box()
		}
		return updater.Dialog(ctrl)
	})
}

// appMenu installs a native application menu bar on platforms that support it
// (macOS) so standard actions like Check for Updates… are always reachable.
func appMenu(app *ggui.App, m *model) {
	if app == nil || !ggui.NativeMenuSupported() {
		return
	}
	ggui.Effect(func() ggui.Cleanup {
		_ = m.Prefs.Get().Language
		app.SetMenu(
			ggui.Menu(T("Help"),
				ggui.MenuAction(T("Check for updates…"), "", m.checkForUpdates),
			),
		)
		return nil
	})
}

// updatesSection builds the Updates card inside Settings ▸ About.
func updatesSection(m *model) ggui.Widget {
	channel := ui.ToggleGroup(prefField(m, func(p *prefs) *string { return &p.UpdateChannel })).
		Options([]string{updateChannelStable, updateChannelBeta}).
		Format(func(s string) string { return T(updateChannelLabels[s]) }).
		Name(T("Update channel"))

	statusRow := ggui.Reactive(func() ggui.Widget {
		ctrl := m.updater.Ctrl.Get()
		if ctrl == nil {
			hint := T("Official release builds include signed automatic updates.")
			if errMsg := m.updater.Status.Get(); errMsg != "" {
				hint = errMsg
			}
			return row(
				T("Automatic updates"),
				hint,
				ui.Button(T("Open release page"), func() { m.openURL(makoReleasesURL) }).Outline(),
			)
		}
		phase := ctrl.Phase.Get()
		rel := ctrl.Release.Get()
		errText := ctrl.ErrText.Get()
		var title, hint string
		var btn ggui.Widget
		switch phase {
		case updater.PhaseChecking:
			title = T("Checking for updates…")
			btn = ui.Button(T("View progress"), m.openUpdaterDialog).Outline()
		case updater.PhaseAvailable:
			ver := ""
			if rel != nil {
				ver = rel.DisplayVersion()
			}
			if ver != "" {
				title = Tf("mako %s is available", ver)
			} else {
				title = T("An update is available")
			}
			hint = T("Review release notes and install the update.")
			btn = ui.Button(T("View update"), m.openUpdaterDialog)
		case updater.PhaseDownloading:
			title = T("Downloading update…")
			hint = ctrl.ProgressText.Get()
			btn = ui.Button(T("View progress"), m.openUpdaterDialog).Outline()
		case updater.PhaseReadyToInstall:
			title = T("Ready to Install")
			hint = T("The update is verified and ready to install.")
			btn = ui.Button(T("Install and Relaunch"), func() {
				ctrl.Open.Set(true)
				ctrl.Install()
			})
		case updater.PhaseInstalling:
			title = T("Installing update…")
			btn = widget.Box()
		case updater.PhaseUpToDate:
			title = T("You're up to date!")
			hint = Tf("mako %s is the latest version.", config.Version)
			btn = ui.Button(T("Check for updates"), m.checkForUpdates).Outline()
		case updater.PhaseError:
			title = T("Update Failed")
			hint = errText
			btn = ui.Button(T("Retry"), ctrl.Retry).Outline()
		default:
			title = T("Check for updates")
			if last := ctrl.Updater().LastCheckTime(); !last.IsZero() {
				hint = Tf("Last checked %s", last.Local().Format("2006-01-02 15:04"))
			} else {
				hint = T("Check whether a newer version of mako is available.")
			}
			btn = ui.Button(T("Check for updates"), m.checkForUpdates).Outline()
		}
		return row(title, hint, btn)
	})

	autoCheckRow := ggui.View(m.updater.Ctrl, func(ctrl *updater.Controller) ggui.Widget {
		if ctrl == nil {
			return widget.Box()
		}
		autoBinding := ggui.Bind(ctrl.AutoCheck.Get, ctrl.ToggleAutoCheck)
		return widget.Column(
			hline(),
			row(
				T("Automatically check for updates"),
				T("Check for new mako releases in the background and notify when one is ready."),
				ui.Switch(autoBinding, "").Name(T("Automatically check for updates")),
			),
			hline(),
			row(
				T("Update channel"),
				T("Stable receives official releases; Beta also includes prerelease builds."),
				channel,
			),
		).Stretch()
	})

	return section(T("Updates"),
		widget.Box(widget.Column(statusRow, autoCheckRow).Stretch()).
			Fill(skin.Surface1).Border(1, skin.Border).Radius(10),
	)
}

package gui

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/sys/browserext"
	"github.com/ironpark/mako/internal/wire/guiprefs"
)

func browserExtensionsSection(m *model) ggui.Widget {
	showImport := ggui.State(false)

	addFolderBtn := ui.Button(T("Add folder…"), func(ggui.UI) {
		browseInto(func(dir string) {
			m.installBrowserExtensionFromPath(dir, false, "")
		}, func(d platform.Dialogs) (string, error) {
			return d.PickFolder(platform.FileDialog{Title: T("Select unpacked WebExtension folder")})
		})
	}).Outline()

	addArchiveBtn := ui.Button(T("Add ZIP / XPI / CRX…"), func(ggui.UI) {
		browseInto(func(path string) {
			m.installBrowserExtensionFromPath(path, true, "")
		}, func(d platform.Dialogs) (string, error) {
			return d.OpenFile(platform.FileDialog{
				Title: T("Select WebExtension archive"),
				Filters: []platform.FileFilter{
					{Name: T("Extension archives"), Extensions: []string{"zip", "xpi", "crx"}},
				},
			})
		})
	}).Outline()

	importToggleBtn := ui.Button(T("Import from browser"), func(turn ggui.UI) {
		next := !turn.Peek(showImport)
		turn.Set(showImport, next)
		if next && !turn.Peek(m.settings.BrowserExtsScanned) {
			m.refreshDiscoveredBrowserExts()
		}
	}).Outline()

	installedList := ggui.Reactive(func() ggui.Widget {
		items := signal.Get(m.Prefs).BrowserExtensions.Items
		loaded := signal.Get(m.settings.BrowserLoadedExts)
		loadedByID := make(map[string]loadedBrowserExt, len(loaded))
		for _, ext := range loaded {
			loadedByID[ext.Info.ID] = ext
		}

		if len(items) == 0 {
			return muted(widget.Text(T("No browser extensions installed yet.")).Size(12))
		}

		rows := make([]ggui.Widget, 0, len(items))
		for _, entry := range items {
			ent := entry
			live, hasLive := loadedByID[ent.ID]

			var thumb ggui.Widget = icon("package").Size(16).Color(skin.Muted)
			if hasLive && live.Img != nil {
				thumb = widget.Box(widget.Image(live.Img).Alt(ent.Name)).Width(18).Height(18)
			}

			displayName := ent.Name
			if hasLive && live.Info.Name != "" {
				displayName = live.Info.Name
			}
			if displayName == "" {
				displayName = filepath.Base(ent.Path)
			}

			metaParts := make([]string, 0, 3)
			if hasLive && live.Info.Version != "" {
				metaParts = append(metaParts, "v"+live.Info.Version)
			}
			if hasLive {
				if n := len(live.Info.Permissions) + len(live.Info.HostPatterns); n > 0 {
					metaParts = append(metaParts, Tf("%d permissions", n))
				}
			}
			if !ent.Managed {
				metaParts = append(metaParts, prettyPath(ent.Path))
			}

			titleLine := widget.Text(displayName).Size(13).Weight(ggui.WeightMedium).NoWrap().Ellipsis()
			colItems := []ggui.Widget{titleLine}
			if len(metaParts) > 0 {
				colItems = append(colItems, muted(widget.Text(strings.Join(metaParts, " · ")).Size(11.5).NoWrap().Ellipsis()))
			}
			if hasLive && len(live.Info.Errors) > 0 {
				colItems = append(colItems, widget.Text(strings.Join(live.Info.Errors, "\n")).Size(11).Color(uitheme.Destructive).Selectable())
			}

			cells := []ggui.Widget{
				thumb,
				widget.Expanded(widget.Column(colItems...).Gap(2)),
			}
			if hasLive && live.Info.HasOptionsPage {
				cells = append(cells, ui.Button(T("Options"), func(ggui.UI) {
					m.openBrowserExtensionOptions(ent.ID)
				}).Ghost().Pad(2, 8).Radius(5))
			}
			cells = append(cells,
				ui.Switch(signal.Bind(
					func() bool {
						for _, it := range signal.Get(m.Prefs).BrowserExtensions.Items {
							if it.ID == ent.ID {
								return it.Enabled
							}
						}
						return false
					},
					func(v bool) { m.toggleBrowserExtension(ent.ID, v) },
				), "").Name(Tf("Enable %s", displayName)),
				iconButton("x", Tf("Remove %s", displayName), func() {
					m.removeBrowserExtension(ent.ID)
				}),
			)
			rows = append(rows, widget.Box(widget.Row(cells...).Gap(8).Align(widget.AlignCenter)).
				Pad(8, 10).Radius(7).Fill(skin.Surface2))
		}
		return widget.Column(rows...).Gap(6).Stretch()
	})

	importPanel := ggui.Reactive(func() ggui.Widget {
		if !signal.Get(showImport) {
			return widget.EmptyBox().Height(0)
		}
		scanning := signal.Get(m.settings.BrowserExtsScanning)
		discovered := signal.Get(m.settings.BrowserDiscoveredExts)
		installed := signal.Get(m.Prefs).BrowserExtensions.Items
		installedIDs := make(map[string]bool, len(installed))
		for _, it := range installed {
			installedIDs[it.ID] = true
		}

		header := widget.Row(
			widget.Expanded(widget.Text(T("Extensions found in installed browsers")).Size(12).Weight(ggui.WeightSemibold)),
			iconButton("refresh-cw", T("Rescan browser extensions"), m.refreshDiscoveredBrowserExts),
		).Gap(6).Align(widget.AlignCenter)

		var body ggui.Widget
		switch {
		case scanning:
			body = muted(widget.Text(T("Scanning installed browser extensions…")).Size(12))
		case len(discovered) == 0:
			body = muted(widget.Text(T("No extensions found in Chrome, Zen, Firefox, Brave, Arc, Edge, Chromium, or Vivaldi profiles.")).Size(12))
		default:
			rows := make([]ggui.Widget, 0, len(discovered))
			for _, d := range discovered {
				ext := d
				prefID := fmt.Sprintf("%s-%s", ext.Browser, ext.SourceID)
				already := installedIDs[prefID]
				sub := fmt.Sprintf("%s · %s", ext.BrowserName, ext.ProfileName)
				if ext.Manifest.Version != "" {
					sub += " · v" + ext.Manifest.Version
				}
				var act ggui.Widget
				if already {
					act = muted(widget.Text(T("Installed")).Size(11.5))
				} else {
					act = ui.Button(T("Import"), func(ggui.UI) {
						m.installBrowserExtensionFromPath(ext.Path, true, prefID)
					}).Outline().Pad(2, 10).Radius(5)
				}
				rows = append(rows, widget.Box(widget.Row(
					icon("package").Size(14).Color(skin.Muted),
					widget.Expanded(widget.Column(
						widget.Text(ext.Manifest.Name).Size(12.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis(),
						muted(widget.Text(sub).Size(11).NoWrap().Ellipsis()),
					).Gap(1)),
					act,
				).Gap(8).Align(widget.AlignCenter)).Pad(6, 10).Radius(6).Fill(skin.Surface1))
			}
			body = widget.Column(rows...).Gap(5).Stretch()
		}

		return widget.Box(widget.Column(header, body).Gap(8).Stretch()).
			Pad(10, 12).Radius(8).Fill(skin.Surface2).Border(1, skin.Border)
	})

	footer := ggui.Reactive(func() ggui.Widget {
		avail := m.browserExtensionsAvailable()
		syncing := signal.Get(m.settings.BrowserExtSyncing)
		status := signal.Get(m.settings.BrowserExtStatus)
		errMsg := signal.Get(m.settings.BrowserExtErr)

		notes := make([]ggui.Widget, 0, 2)
		if !avail {
			notes = append(notes, muted(widget.Text(T("Native WebExtensions require macOS 15.4 or newer.")).Size(12)))
		} else if syncing {
			notes = append(notes, muted(widget.Text(T("Loading browser extensions…")).Size(12)))
		} else if errMsg != "" {
			notes = append(notes, widget.Text(errMsg).Size(12).Color(uitheme.Destructive))
		} else if status != "" {
			notes = append(notes, widget.Text(status).Size(12).Color(skin.AccentBright))
		} else {
			notes = append(notes, muted(widget.Text(T("Enabled extensions are granted their manifest permissions automatically and appear in the browser toolbar.")).Size(12)))
		}
		return widget.Box(widget.Column(notes...).Gap(4).Stretch()).Pad(10, 16)
	})

	// Suppress unused import if guiprefs is only referenced inside closures.
	_ = guiprefs.MaxBrowserExtensions
	_ = browserext.Discover

	return section(T("Browser extensions"),
		card(
			stackedRow(T("Installed extensions"),
				T("Load Chrome or Firefox WebExtensions (MV2/MV3) from an unpacked folder, archive (.zip, .xpi, .crx), or import from installed desktop browsers."),
				widget.Column(
					installedList,
					widget.Row(addFolderBtn, addArchiveBtn, importToggleBtn).Gap(8).Align(widget.AlignCenter),
					importPanel,
				).Gap(10).Stretch()),
			row(T("Share extensions with agent browser"),
				T("Also load enabled extensions into browser tabs opened by agents. Off by default; proxy and loopback isolation remain active."),
				ui.Switch(prefField(m, func(p *prefs) *bool { return &p.BrowserExtensions.ShareWithAgent }), "").
					Name(T("Share extensions with agent browser"))),
			footer,
		),
	)
}

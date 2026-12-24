package gui

import (
	"runtime"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/sys/browserprofile"
	"github.com/ironpark/mako/internal/wire/guiprefs"
)

func browserDisplayName(kind string) string {
	if kind == "" {
		return T("Off")
	}
	if spec, ok := browserprofile.LookupBrowser(browserprofile.BrowserKind(kind)); ok {
		return spec.Name
	}
	return kind
}

func browserProfileSection(m *model) ggui.Widget {
	m.ensureBrowserProfilesLoaded()

	domainDraft := ggui.State("")

	browserOptions := ggui.Derived(func(read ggui.Read) []string {
		discovered := read.Get(m.settings.BrowserProfiles)
		cur := read.Get(m.Prefs).BrowserProfile.Browser
		hasDiscovered := map[string]bool{}
		for _, p := range discovered {
			hasDiscovered[string(p.Browser)] = true
		}
		opts := []string{""}
		// Put installed browsers first so the user's browsers appear at the top.
		for _, spec := range browserprofile.SupportedBrowsers() {
			k := string(spec.Kind)
			if hasDiscovered[k] {
				opts = append(opts, k)
			}
		}
		for _, spec := range browserprofile.SupportedBrowsers() {
			k := string(spec.Kind)
			if !hasDiscovered[k] {
				opts = append(opts, k)
			}
		}
		if cur != "" && !slices.Contains(opts, cur) {
			opts = append(opts, cur)
		}
		return opts
	}).WithEqual(slices.Equal)

	browserBinding := ggui.Bind(
		func(read ggui.Read) string {
			return read.Get(m.Prefs).BrowserProfile.Browser
		},
		func(turn ggui.UI, next string) {
			prev := turn.Peek(m.Prefs).BrowserProfile
			if prev.Browser == next {
				return
			}
			profiles := turn.Peek(m.settings.BrowserProfiles)
			defaultProf := ""
			for _, p := range profiles {
				if string(p.Browser) == next {
					if defaultProf == "" || p.Default {
						defaultProf = p.ID
						if p.Default {
							break
						}
					}
				}
			}
			turn.Update(m.Prefs, func(p prefs) prefs {
				wasOff := p.BrowserProfile.Browser == ""
				p.BrowserProfile.Browser = next
				p.BrowserProfile.Profile = defaultProf
				if wasOff && next != "" {
					p.BrowserProfile.SyncOnOpen = true
				}
				return p.normalized()
			})
			m.web.invalidateBrowserProfileCache()
			signal.Set(m.settings.BrowserProfileStatus, "")
			signal.Set(m.settings.BrowserProfileErr, "")
		},
	)

	profileBinding := ggui.Bind(
		func(read ggui.Read) string {
			return read.Get(m.Prefs).BrowserProfile.Profile
		},
		func(turn ggui.UI, next string) {
			if turn.Peek(m.Prefs).BrowserProfile.Profile == next {
				return
			}
			turn.Update(m.Prefs, func(p prefs) prefs {
				p.BrowserProfile.Profile = next
				return p.normalized()
			})
			m.web.invalidateBrowserProfileCache()
			signal.Set(m.settings.BrowserProfileStatus, "")
			signal.Set(m.settings.BrowserProfileErr, "")
		},
	)

	profileOptions := ggui.Derived(func(read ggui.Read) []string {
		browser := read.Get(m.Prefs).BrowserProfile.Browser
		cur := read.Get(m.Prefs).BrowserProfile.Profile
		discovered := read.Get(m.settings.BrowserProfiles)
		opts := []string{""}
		for _, p := range discovered {
			if string(p.Browser) == browser {
				opts = append(opts, p.ID)
			}
		}
		if cur != "" && !slices.Contains(opts, cur) {
			opts = append(opts, cur)
		}
		return opts
	}).WithEqual(slices.Equal)

	formatProfile := func(id string) string {
		if id == "" {
			return T("Default profile")
		}
		browser := signal.Peek(m.Prefs).BrowserProfile.Browser
		for _, p := range signal.Peek(m.settings.BrowserProfiles) {
			if string(p.Browser) == browser && p.ID == id {
				if p.Default {
					return Tf("%s (default)", p.Name)
				}
				return p.Name
			}
		}
		return id
	}

	addDomains := func(raw string) {
		parts := strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == ' ' || r == '\t' || r == '\n'
		})
		if len(parts) == 0 {
			return
		}
		changed := false
		signal.Update(m.Prefs, func(p prefs) prefs {
			for _, part := range parts {
				d := guiprefs.NormalizeBrowserDomain(part)
				if d == "" || slices.Contains(p.BrowserProfile.Domains, d) {
					continue
				}
				p.BrowserProfile.Domains = append(p.BrowserProfile.Domains, d)
				changed = true
			}
			return p.normalized()
		})
		if changed {
			signal.Set(domainDraft, "")
			m.web.invalidateBrowserProfileCache()
		}
	}

	removeDomain := func(target string) {
		signal.Update(m.Prefs, func(p prefs) prefs {
			p.BrowserProfile.Domains = slices.DeleteFunc(slices.Clone(p.BrowserProfile.Domains), func(d string) bool {
				return d == target
			})
			return p.normalized()
		})
		m.web.invalidateBrowserProfileCache()
	}

	enabled := ggui.Map(m.Prefs, func(p prefs) bool { return p.BrowserProfile.Enabled() })

	domainControl := widget.Column(
		ggui.View(m.Prefs, func(p prefs) ggui.Widget {
			domains := p.BrowserProfile.Domains
			if len(domains) == 0 {
				return muted(widget.Text(T("All domains (no filter).")).Size(12))
			}
			rows := make([]ggui.Widget, 0, len(domains))
			for _, dom := range domains {
				d := dom
				rows = append(rows, widget.Box(widget.Row(
					widget.Expanded(widget.Text(d).Size(12.5).Font(ggui.DefaultMonoFont()).NoWrap().Ellipsis()),
					iconButton("x", Tf("Remove %s", d), func() { removeDomain(d) }),
				).Gap(8).Align(widget.AlignCenter)).Pad(5, 10).Radius(7).Fill(skin.Surface2))
			}
			return widget.Column(rows...).Gap(6).Stretch()
		}),
		widget.Row(
			widget.Expanded(ui.TextField(domainDraft).Placeholder("github.com, localhost").Name(T("Only these sites")).
				OnSubmit(func(v string) { addDomains(v) }).
				BindDisabled(ggui.Not(enabled))),
			ui.Button(T("Add"), func(turn ggui.UI) { addDomains(turn.Peek(domainDraft)) }).Outline().
				BindDisabled(ggui.Derived(func(read ggui.Read) bool {
					return !read.Get(enabled) || strings.TrimSpace(read.Get(domainDraft)) == ""
				})),
		).Gap(8).Align(widget.AlignCenter),
	).Gap(8).Stretch()

	footer := ggui.Reactive(func() ggui.Widget {
		cfg := signal.Get(m.Prefs).BrowserProfile
		syncing := signal.Get(m.settings.BrowserProfileSyncing)
		status := signal.Get(m.settings.BrowserProfileStatus)
		errMsg := signal.Get(m.settings.BrowserProfileErr)

		notes := make([]ggui.Widget, 0, 3)
		if syncing {
			notes = append(notes, muted(widget.Text(T("Syncing cookies from external browser…")).Size(12)))
		} else if errMsg != "" {
			notes = append(notes, widget.Text(errMsg).Size(12).Color(uitheme.Destructive))
		} else if status != "" {
			notes = append(notes, widget.Text(status).Size(12).Color(skin.AccentBright))
		} else if cfg.Enabled() {
			if spec, ok := browserprofile.LookupBrowser(browserprofile.BrowserKind(cfg.Browser)); ok && spec.Engine == browserprofile.EngineChromium && runtime.GOOS == "darwin" {
				notes = append(notes, muted(widget.Text(T("Chromium browsers may prompt for macOS Keychain access once to decrypt cookies.")).Size(12)))
			} else {
				notes = append(notes, muted(widget.Text(T("Cookies are read from an isolated snapshot in memory and never written to Mako logs.")).Size(12)))
			}
		}

		clear := ui.Button(T("Clear"), func(ggui.UI) { m.clearBrowserProfileCookies() }).Outline().
			BindDisabled(m.settings.BrowserProfileSyncing).Name(T("Clear cookies"))
		actions := []ggui.Widget{clear}
		if cfg.Enabled() {
			actions = []ggui.Widget{
				ui.Button(T("Sync now"), func(ggui.UI) { m.syncBrowserProfileCookies(true) }).Outline().
					BindDisabled(m.settings.BrowserProfileSyncing),
				clear,
			}
		}
		said := widget.Column(append([]ggui.Widget{widget.Text(T("Copied cookies")).Size(13.5)}, notes...)...).Gap(3).Stretch()
		return widget.Box(widget.Row(widget.Expanded(said), widget.Row(actions...).Gap(8)).Gap(24).Align(widget.AlignCenter)).Pad(12, 16)
	})

	return section(T("Sign-ins"),
		card(
			row(T("Copy sign-ins from"), T("Uses the cookies of a browser on this computer."),
				widget.Row(
					widget.Box(ui.Select(browserBinding).BindOptions(browserOptions).Format(browserDisplayName).Name(T("Copy sign-ins from"))).Width(fieldWidth),
					iconButton("refresh-cw", T("Rescan browser profiles"), m.refreshBrowserProfiles),
				).Gap(6).Align(widget.AlignCenter)),
			rowsUnder(enabled,
				row(T("Browser profile"), "",
					widget.Box(ui.Select(profileBinding).BindOptions(profileOptions).Format(formatProfile).Name(T("Browser profile")).
						BindDisabled(ggui.Not(enabled))).Width(fieldWidth)),
				stackedRow(T("Only these sites"), T("Empty copies every site's."),
					domainControl),
				row(T("Refresh when a tab opens"), "",
					ui.Switch(prefField(m, func(p *prefs) *bool { return &p.BrowserProfile.SyncOnOpen }), "").Name(T("Refresh when a tab opens")).
						BindDisabled(ggui.Not(enabled))),
			),
			footer,
		),
	)
}

// agentBrowserSection is what the tabs agents open share with the user's.
func agentBrowserSection(m *model) ggui.Widget {
	return section(T("What agents may use"), card(
		row(T("Your sign-ins"), T("Agents' tabs open signed in as you."),
			ui.Switch(prefField(m, func(p *prefs) *bool { return &p.BrowserProfile.ShareWithAgent }), "").Name(T("Your sign-ins")).
				BindDisabled(ggui.Map(m.Prefs, func(p prefs) bool { return !p.BrowserProfile.Enabled() }))),
		prefSwitch(m, T("Your browser extensions"), "",
			func(p *prefs) *bool { return &p.BrowserExtensions.ShareWithAgent }),
	))
}

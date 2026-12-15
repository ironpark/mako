package gui

import (
	"cmp"
	"context"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/diag"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func hasGGUIHost() (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	return ggui.CurrentHost() != nil
}

func runDiagnosticsAsync[T any](m *model, work func() (T, error), done func(T, error)) {
	if post := m.post; post != nil {
		go func() {
			v, err := work()
			post(func() { done(v, err) })
		}()
		return
	}
	if hasGGUIHost() {
		signal.Async(work, done)
		return
	}
	v, err := work()
	done(v, err)
}

func canGUIDoctorFallbackOffline(err error, defaultSock bool) bool {
	if !defaultSock {
		return false
	}
	return client.Unreachable(err) || protocol.HasCode(err, protocol.CodeUnsupported)
}

func dialDiagnosticsClient(ctx context.Context, link *daemonLink, addr string) (cli *client.Client, closeAfter bool, err error) {
	if link != nil && link.isLinked() {
		c, derr := link.client(ctx)
		if derr == nil {
			return c, false, nil
		}
		return nil, false, derr
	}
	if addr == "" {
		return nil, false, &client.UnreachableError{Err: os.ErrNotExist}
	}
	dialCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	c, derr := client.Dial(dialCtx, addr)
	if derr != nil {
		return nil, false, derr
	}
	return c, true, nil
}

// refreshDiagnosticsBackground runs a non-intrusive one-shot diagnostics and
// crash summary check off the poll loop after startup or a daemon link swap so
// crashRecoveryBar discovers recent crashes without blocking UI polling.
func (m *model) refreshDiagnosticsBackground() {
	if signal.Peek(m.settings.DoctorLoading) {
		return
	}
	m.startDiagnosticsFetch(false, true)
}

func (m *model) refreshDiagnostics() {
	includeSSH := signal.Peek(m.settings.DoctorIncludeSSH)
	m.startDiagnosticsFetch(includeSSH, false)
}

func (m *model) startDiagnosticsFetch(includeSSH, quiet bool) {
	addr := m.externalAddr()
	defaultSock := isDefaultDaemonSocket(addr)
	link := m.link
	var linkGen int
	if link != nil {
		linkGen = link.generation()
	}
	if quiet && !defaultSock && (link == nil || !link.isLinked()) {
		return
	}

	reqSeq, baseCtx := m.settings.nextDoctorReq()
	if !quiet {
		signal.Set(m.settings.DoctorLoading, true)
		signal.Set(m.settings.DoctorErr, "")
	}

	timeout := 12 * time.Second
	if includeSSH {
		timeout = 25 * time.Second
	}

	runDiagnosticsAsync(m, func() (*protocol.DoctorReport, error) {
		rpcCtx, cancelRPC := context.WithTimeout(baseCtx, timeout)
		cli, closeAfter, derr := dialDiagnosticsClient(rpcCtx, link, addr)
		if derr == nil && cli != nil {
			rep, rerr := cli.RunDoctor(rpcCtx, &protocol.RunDoctor{
				IncludeSsh:     includeSSH,
				ClientVersion:  config.Version,
				ClientRevision: uint32(protocol.Revision),
			})
			if closeAfter {
				_ = cli.Close()
			}
			cancelRPC()
			if rerr == nil && rep != nil {
				return diag.MergeClientChecks(rep, config.Version, uint32(protocol.Revision), nil), nil
			}
			if !canGUIDoctorFallbackOffline(rerr, defaultSock) {
				return nil, rerr
			}
		} else {
			cancelRPC()
			if !canGUIDoctorFallbackOffline(derr, defaultSock) {
				return nil, derr
			}
		}

		// Offline local fallback uses a fresh bounded context and strictly
		// read-only config loading from MAKO_HOME.
		offlineCtx, cancelOffline := context.WithTimeout(baseCtx, timeout)
		defer cancelOffline()
		cfg, cfgErr := diag.LoadConfigReadOnly("")
		return diag.Run(offlineCtx, diag.Options{
			SocketAddr:     addr,
			Config:         cfg,
			ConfigErr:      cfgErr,
			ClientVersion:  config.Version,
			ClientRevision: uint32(protocol.Revision),
			IncludeSSH:     includeSSH,
		})
	}, func(rep *protocol.DoctorReport, err error) {
		if m.settings.doctorReqNow() != reqSeq {
			return
		}
		if link != nil && link.generation() != linkGen {
			signal.Set(m.settings.DoctorLoading, false)
			return
		}
		signal.Set(m.settings.DoctorLoading, false)
		if err != nil {
			if !quiet {
				signal.Set(m.settings.DoctorErr, nodeErr(err))
			}
			return
		}
		signal.Set(m.settings.Doctor, rep)
	})
}

func (m *model) exportDiagnosticBundle() {
	if signal.Peek(m.settings.BundleExporting) {
		return
	}
	anonymize := signal.Peek(m.settings.BundleAnonymize)
	includeSSH := signal.Peek(m.settings.DoctorIncludeSSH)
	addr := m.externalAddr()
	defaultSock := isDefaultDaemonSocket(addr)
	link := m.link
	var linkGen int
	if link != nil {
		linkGen = link.generation()
	}
	bundleSeq := m.settings.nextBundleReq()

	signal.Set(m.settings.BundleExporting, true)
	signal.Set(m.settings.BundleErr, "")

	timeout := 15 * time.Second
	if includeSSH {
		timeout = 30 * time.Second
	}

	type exportOutcome struct {
		path   string
		report *protocol.DoctorReport
	}

	runDiagnosticsAsync(m, func() (exportOutcome, error) {
		rpcCtx, cancelRPC := context.WithTimeout(context.Background(), timeout)
		cli, closeAfter, derr := dialDiagnosticsClient(rpcCtx, link, addr)
		if derr == nil && cli != nil {
			res, rerr := cli.ExportDiagnosticBundle(rpcCtx, &protocol.ExportDiagnosticBundle{
				Anonymize:      anonymize,
				IncludeSsh:     includeSSH,
				ReturnBytes:    false,
				ClientVersion:  config.Version,
				ClientRevision: uint32(protocol.Revision),
			})
			if closeAfter {
				_ = cli.Close()
			}
			cancelRPC()
			if rerr == nil && res.GetPath() != "" {
				rep := diag.MergeClientChecks(res.GetReport(), config.Version, uint32(protocol.Revision), nil)
				return exportOutcome{path: res.GetPath(), report: rep}, nil
			}
			if rerr != nil && !canGUIDoctorFallbackOffline(rerr, defaultSock) {
				return exportOutcome{}, rerr
			}
		} else {
			cancelRPC()
			if !canGUIDoctorFallbackOffline(derr, defaultSock) {
				return exportOutcome{}, derr
			}
		}

		// Fresh bounded context + strictly read-only config loading for offline fallback.
		offlineCtx, cancelOffline := context.WithTimeout(context.Background(), timeout)
		defer cancelOffline()
		cfg, cfgErr := diag.LoadConfigReadOnly("")
		savedPath, res, err := diag.ExportToDefaultDir(offlineCtx, diag.Options{
			SocketAddr:     addr,
			Config:         cfg,
			ConfigErr:      cfgErr,
			ClientVersion:  config.Version,
			ClientRevision: uint32(protocol.Revision),
			IncludeSSH:     includeSSH,
			Anonymize:      anonymize,
		})
		if err != nil {
			return exportOutcome{}, err
		}
		return exportOutcome{path: savedPath, report: res.Report}, nil
	}, func(out exportOutcome, err error) {
		if m.settings.bundleReqNow() != bundleSeq {
			return
		}
		signal.Set(m.settings.BundleExporting, false)
		if link != nil && link.generation() != linkGen {
			return
		}
		if err != nil {
			signal.Set(m.settings.BundleErr, nodeErr(err))
			return
		}
		signal.Set(m.settings.BundlePath, out.path)
		// Use the captured `anonymize` value from export start (not current switch state!)
		// and avoid clobbering an active Doctor refresh.
		if out.report != nil && !anonymize && !signal.Peek(m.settings.DoctorLoading) {
			signal.Set(m.settings.Doctor, out.report)
		}
	})
}

func (m *model) dismissCrashBanner(timestampUnixMs int64) {
	if timestampUnixMs <= 0 {
		return
	}
	signal.Update(m.Prefs, func(p prefs) prefs {
		if timestampUnixMs > p.DismissedCrashAt {
			p.DismissedCrashAt = timestampUnixMs
		}
		return p
	})
}

func diagnosticsSettings(m *model) ggui.Widget {
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		if signal.Peek(m.settings.Doctor) == nil && !signal.Peek(m.settings.DoctorLoading) {
			m.refreshDiagnostics()
		}
		return nil
	})

	exportBtn := ggui.Reactive(func() ggui.Widget {
		exporting := signal.Get(m.settings.BundleExporting)
		label := T("Export diagnostic bundle")
		var lead ggui.Widget = icon("download").Size(14).Color(skin.Fg)
		if exporting {
			label = T("Exporting…")
			lead = ui.Spinner().Size(13)
		}
		return ui.ButtonWith(
			widget.Row(lead, widget.Text(label).Size(12.5)).Gap(6).Align(widget.AlignCenter),
			signal.Action(m.exportDiagnosticBundle),
		).Outline().Disabled(exporting).Name(T("Export diagnostic bundle"))
	})

	bundleStatusTail := ggui.Reactive(func() ggui.Widget {
		path := signal.Get(m.settings.BundlePath)
		errText := signal.Get(m.settings.BundleErr)
		if path == "" && errText == "" {
			return widget.EmptyBox()
		}
		var rows []ggui.Widget
		if errText != "" {
			rows = append(rows, widget.Text(errText).Size(12).Color(skin.DotDown).Selectable())
		}
		if path != "" {
			dir := filepath.Dir(path)
			openFolder := ui.Button(T("Open folder"), func(ggui.UI) {
				go func() {
					if os.MkdirAll(dir, 0o700) == nil {
						_ = callOpenURL(dir)
					}
				}()
			}).Outline()
			rows = append(rows, widget.Row(
				icon("circle-check").Size(14).Color(skin.DotRunning),
				widget.Expanded(widget.Text(Tf("Exported to %s", path)).Font(ggui.DefaultMonoFont()).Size(12).Selectable()),
				openFolder,
			).Gap(8).Align(widget.AlignCenter))
		}
		return widget.Column(
			hline(),
			widget.Box(widget.Column(rows...).Gap(6).Stretch()).Pad(12, 16),
		).Stretch()
	})

	includeSSHBinding := signal.Bind(
		signal.Getter(m.settings.DoctorIncludeSSH),
		func(v bool) {
			signal.Set(m.settings.DoctorIncludeSSH, v)
			m.refreshDiagnostics()
		},
	)

	bundleSection := section(T("Diagnostic bundle"),
		cardWithTail(bundleStatusTail,
			row(T("Anonymize diagnostic bundle"),
				T("Hash node IDs, peer IDs, hostnames, and home directory paths when exporting a bundle."),
				ui.Switch(m.settings.BundleAnonymize, "").Name(T("Anonymize diagnostic bundle"))),
			row(T("Probe SSH hosts"),
				T("Test connectivity and remote makod version parity for configured SSH hosts when running checks."),
				ui.Switch(includeSSHBinding, "").Name(T("Probe SSH hosts"))),
			row(T("Export diagnostic bundle"),
				T("Save a secret-redacted .zip archive of health checks, sanitized config, logs, and crash dumps."),
				exportBtn),
		),
	)

	return page(T("Diagnostics"), T("Inspect node health checks, recent crash reports, and export secret-redacted diagnostic bundles."),
		bundleSection,
		section(T("Health checks"), doctorChecksCard(m)),
		section(T("Recent crash reports"), crashReportsCard(m)),
	)
}

func doctorStatusVisual(status string) (label string, col color.Color) {
	switch status {
	case protocol.DoctorStatusFail:
		return "FAIL", skin.DotDown
	case protocol.DoctorStatusWarn:
		return "WARN", skin.DotWaiting
	default:
		return "OK", skin.DotRunning
	}
}

func doctorStatusBadge(status string) ggui.Widget {
	label, col := doctorStatusVisual(status)
	return widget.Box(
		widget.Text(label).Font(ggui.DefaultMonoFont()).Size(10.5).Weight(ggui.WeightSemibold).Color(col).NoWrap(),
	).Pad(2, 7).Border(1, col).Radius(5)
}

func doctorChecksCard(m *model) ggui.Widget {
	return card(ggui.Reactive(func() ggui.Widget {
		rep := signal.Get(m.settings.Doctor)
		isLoading := signal.Get(m.settings.DoctorLoading)
		errText := signal.Get(m.settings.DoctorErr)

		var refreshIcon ggui.Widget = icon("refresh-cw").Size(13).Color(skin.Muted)
		if isLoading {
			refreshIcon = ui.Spinner().Size(13)
		}

		var summaryWidget ggui.Widget
		if rep != nil {
			modeText := T("Offline checks")
			modeCol := skin.DotWaiting
			if rep.GetDaemonOnline() {
				modeText = T("Daemon online")
				modeCol = skin.DotRunning
			}
			summaryWidget = widget.Row(
				doctorStatusBadge(rep.GetOverallStatus()),
				widget.Text(Tf("%d OK · %d warnings · %d failed", rep.GetOkCount(), rep.GetWarnCount(), rep.GetFailCount())).Size(12.5),
				sizedDot(6, modeCol),
				muted(widget.Text(modeText).Size(12)),
			).Gap(8).Align(widget.AlignCenter)
		} else if isLoading {
			summaryWidget = muted(widget.Text(T("Running health checks…")).Size(12.5))
		} else {
			summaryWidget = muted(widget.Text(T("No diagnostic results yet.")).Size(12.5))
		}

		header := widget.Box(widget.Row(
			widget.Expanded(summaryWidget),
			ui.ButtonWith(widget.Row(refreshIcon, widget.Text(T("Refresh")).Size(12)).Gap(5).Align(widget.AlignCenter), signal.Action(m.refreshDiagnostics)).
				Ghost().Pad(4, 8).Radius(6).Disabled(isLoading).Name(T("Refresh")),
		).Gap(8).Align(widget.AlignCenter)).Pad(12, 16)

		blocks := []ggui.Widget{header}
		if errText != "" {
			blocks = append(blocks,
				hline(),
				widget.Box(widget.Text(errText).Size(12).Color(skin.DotDown).Selectable()).Pad(10, 16),
			)
		}
		if rep == nil || len(rep.GetChecks()) == 0 {
			return widget.Column(blocks...).Stretch()
		}

		currentGroup := ""
		for _, chk := range rep.GetChecks() {
			if chk.GetGroup() != currentGroup {
				currentGroup = chk.GetGroup()
				blocks = append(blocks,
					hline(),
					widget.Box(widget.Text(currentGroup).Size(11.5).Weight(ggui.WeightSemibold).Color(skin.ExtraMuted)).
						Fill(skin.Surface2).Pad(7, 16),
				)
			} else {
				blocks = append(blocks, hline())
			}

			lines := []ggui.Widget{
				widget.Row(
					doctorStatusBadge(chk.GetStatus()),
					widget.Text(chk.GetTitle()).Size(13).Weight(ggui.WeightMedium),
				).Gap(8).Align(widget.AlignCenter),
				muted(widget.Text(chk.GetSummary()).Size(12.5).Selectable()),
			}
			if detail := strings.TrimSpace(chk.GetDetail()); detail != "" {
				lines = append(lines, muted(widget.Text(detail).Font(ggui.DefaultMonoFont()).Size(11.5).Selectable()))
			}
			if fix := strings.TrimSpace(chk.GetFix()); fix != "" {
				lines = append(lines, widget.Text(Tf("Fix: %s", fix)).Size(12).Color(skin.AccentBright).Selectable())
			}
			blocks = append(blocks, widget.Box(widget.Column(lines...).Gap(4).Stretch()).Pad(11, 16))
		}

		return widget.Column(blocks...).Stretch()
	}))
}

func crashReportsCard(m *model) ggui.Widget {
	return card(ggui.Reactive(func() ggui.Widget {
		rep := signal.Get(m.settings.Doctor)
		crashes := rep.GetCrashes()
		if len(crashes) == 0 {
			return widget.Box(muted(widget.Text(T("No recent crash reports.")).Size(12.5))).Pad(14, 16)
		}

		var rows []ggui.Widget
		for i, cs := range crashes {
			if i > 0 {
				rows = append(rows, hline())
			}
			tsStr := ""
			if cs.GetTimestampUnixMs() > 0 {
				tsStr = time.UnixMilli(cs.GetTimestampUnixMs()).Local().Format("2006-01-02 15:04:05")
			}
			comp := cmp.Or(cs.GetComponent(), "mako")
			ver := cmp.Or(cs.GetVersion(), "unknown")
			metaLine := Tf("%s %s · PID %d · %s", comp, ver, cs.GetPid(), tsStr)

			entryLines := []ggui.Widget{
				widget.Row(
					icon("triangle-alert").Size(14).Color(skin.DotWaiting),
					widget.Expanded(widget.Text(metaLine).Size(12.5).Weight(ggui.WeightMedium)),
				).Gap(8).Align(widget.AlignCenter),
			}
			if sum := strings.TrimSpace(cs.GetSummary()); sum != "" {
				entryLines = append(entryLines, widget.Text(sum).Font(ggui.DefaultMonoFont()).Size(12).Color(skin.DotDown).Selectable())
			}
			if prev := strings.TrimSpace(cs.GetPreview()); prev != "" && prev != strings.TrimSpace(cs.GetSummary()) {
				previewBox := widget.Box(
					widget.Text(prev).Font(ggui.DefaultMonoFont()).Size(11).Color(skin.Muted).Selectable(),
				).Fill(skin.Surface0).Border(1, skin.Border).Radius(6).Pad(8, 10)
				entryLines = append(entryLines, previewBox)
			}
			rows = append(rows, widget.Box(widget.Column(entryLines...).Gap(6).Stretch()).Pad(12, 16))
		}
		return widget.Column(rows...).Stretch()
	}))
}

// crashRecoveryBar surfaces a non-intrusive dismissible banner when a crash
// dump newer than Prefs.DismissedCrashAt is reported, yielding behind active
// layout/plugin approval bars and hiding when Settings ▸ Diagnostics is open.
func crashRecoveryBar(m *model) ggui.Widget {
	unseen := ggui.Derived(func(read ggui.Read) *protocol.CrashReportSummary {
		if m.layout.stage() != nil {
			return nil
		}
		if read.Get(m.settings.Page) == "settings" && canonicalSettingsSection(read.Get(m.settings.Section)) == "diagnostics" {
			return nil
		}
		later := read.Get(m.plugins.Later)
		for _, p := range read.Get(m.plugins.List) {
			if (p.GetState() == protocol.PluginWaiting && !later[p.GetId()]) || p.GetAgentAsk() != nil {
				return nil
			}
		}
		rep := read.Get(m.settings.Doctor)
		crashes := rep.GetCrashes()
		if len(crashes) == 0 {
			return nil
		}
		latest := crashes[0]
		if latest.GetTimestampUnixMs() <= read.Get(m.Prefs).DismissedCrashAt {
			return nil
		}
		return latest
	})

	return ggui.View(unseen, func(cs *protocol.CrashReportSummary) ggui.Widget {
		if cs == nil {
			return widget.EmptyBox()
		}
		ts := cs.GetTimestampUnixMs()
		comp := cmp.Or(cs.GetComponent(), "makod")
		lines := []ggui.Widget{
			widget.Text(Tf("%s recovered from an unexpected crash", comp)).Size(13.5).Weight(ggui.WeightMedium),
		}
		if sum := strings.TrimSpace(cs.GetSummary()); sum != "" {
			lines = append(lines, muted(widget.Text(sum).Size(12.5).NoWrap().Ellipsis()))
		}
		body := widget.Column(lines...).Gap(3).Stretch()
		buttons := []ggui.Widget{
			ui.Button(T("Dismiss"), func(ggui.UI) { m.dismissCrashBanner(ts) }).Ghost().Name(T("Dismiss")),
			ui.Button(T("Open Diagnostics"), func(ggui.UI) { m.openSettings("diagnostics") }).Name(T("Open Diagnostics")),
		}
		return askBarFrame("triangle-alert", body, buttons)
	})
}

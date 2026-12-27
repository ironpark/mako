package gui

import (
	"cmp"
	"context"
	"fmt"
	"image/color"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/ui/chart"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func (m *model) loadUsageAnalytics(period string) {
	st := m.AccountUsage
	if st == nil || st.analyticsInFlight || m.post == nil {
		return
	}
	if period == "" {
		period = cmp.Or(signal.Peek(st.AnalyticsPeriod), "daily")
	}
	st.analyticsInFlight = true
	signal.Set(st.AnalyticsLoading, true)
	signal.Set(st.AnalyticsErr, "")
	fetch(m, 25*time.Second, func(ctx context.Context, c *client.Client) (*protocol.UsageAnalytics, error) {
		return c.ReadUsageAnalytics(ctx, &protocol.ReadUsageAnalytics{Period: period})
	}, func(res *protocol.UsageAnalytics, err error) {
		st.analyticsInFlight = false
		signal.Set(st.AnalyticsLoading, false)
		if err != nil {
			signal.Set(st.AnalyticsErr, nodeErr(err))
			return
		}
		signal.Set(st.AnalyticsErr, "")
		signal.Set(st.Analytics, res)
	})
}

func providerChartColor(provider string, idx int) color.Color {
	if known, ok := registry.Lookup(provider); ok && known.Info.Color.A != 0 {
		return known.Info.Color
	}
	palette := []color.Color{skin.AccentBright, skin.DotRunning, skin.DotWaiting, skin.DotDone}
	return palette[idx%len(palette)]
}

func formatAnalyticsMetric(v float64, metric string) string {
	if metric == "cost" {
		if v > 0 && v < 0.01 {
			return fmt.Sprintf("$%.4f", v)
		}
		return fmt.Sprintf("$%.2f", v)
	}
	return tokens(int64(v))
}

func analyticsUsageBody(m *model) ggui.Widget {
	st := m.AccountUsage

	refreshBtn := ggui.Reactive(func() ggui.Widget {
		busy := signal.Get(st.AnalyticsLoading) || signal.Get(st.Sessions).running()
		var refreshIcon ggui.Widget = icon("refresh-cw").Size(13).Color(skin.Muted)
		if busy {
			refreshIcon = ui.Spinner().Size(13)
		}
		return ui.ButtonWith(widget.Row(refreshIcon, widget.Text(T("Refresh")).Size(12)).Gap(5).Align(widget.AlignCenter), func(turn ggui.UI) {
			m.loadUsageAnalytics(turn.Peek(st.AnalyticsPeriod))
			m.refreshSessionUsages()
		}).Name(T("Refresh")).Ghost().Pad(4, 8).Radius(6).Disabled(busy)
	})

	periodControls := ggui.Reactive(func() ggui.Widget {
		period := signal.Get(st.AnalyticsPeriod)
		periodBtn := func(id, label string) ggui.Widget {
			b := ui.Button(label, func(turn ggui.UI) {
				if turn.Peek(st.AnalyticsPeriod) != id {
					turn.Set(st.AnalyticsPeriod, id)
					m.loadUsageAnalytics(id)
				}
			}).Pad(3, 8).Radius(6)
			if period != id {
				b = b.Ghost()
			}
			return b
		}
		return widget.Row(
			periodBtn("daily", T("Daily")),
			periodBtn("weekly", T("Weekly")),
			periodBtn("monthly", T("Monthly")),
		).Gap(4).Align(widget.AlignCenter)
	})

	metricControls := ggui.Reactive(func() ggui.Widget {
		metric := signal.Get(st.AnalyticsMetric)
		metricBtn := func(id, label string) ggui.Widget {
			b := ui.Button(label, func(turn ggui.UI) { turn.Set(st.AnalyticsMetric, id) }).Pad(3, 8).Radius(6)
			if metric != id {
				b = b.Ghost()
			}
			return b
		}
		return widget.Row(
			metricBtn("cost", T("API Cost")),
			metricBtn("tokens", T("Tokens")),
		).Gap(4).Align(widget.AlignCenter)
	})

	controls := widget.Row(
		periodControls,
		widget.Spacer(),
		metricControls,
		refreshBtn,
	).Gap(4).Align(widget.AlignCenter)

	charts := ggui.Reactive(func() ggui.Widget {
		metric := signal.Get(st.AnalyticsMetric)
		errText := signal.Get(st.AnalyticsErr)
		analytics := signal.Get(st.Analytics)

		var rows []ggui.Widget
		if errText != "" {
			rows = append(rows, widget.Box(widget.Row(
				icon("info").Size(14).Color(skin.DotDown),
				widget.Expanded(widget.Text(errText).Size(12).Color(skin.DotDown).Selectable()),
			).Gap(8).Align(widget.AlignCenter)).Fill(skin.Surface0).Border(1, skin.Border).Radius(8).Pad(8, 10))
		}

		if analytics != nil {
			rows = append(rows, analyticsSummaryCards(analytics))
			if bar := analyticsTimelineChart(analytics, metric); bar != nil {
				rows = append(rows, widget.Box(bar).Fill(skin.Surface1).Border(1, skin.Border).Radius(8).Pad(10, 12))
			}
			if modelSection := analyticsModelBreakdown(analytics, metric); modelSection != nil {
				rows = append(rows, modelSection)
			}
		} else if signal.Get(st.AnalyticsLoading) {
			rows = append(rows, widget.Box(widget.Row(
				ui.Spinner().Size(14),
				muted(widget.Text(T("Scanning agent usage logs…")).Size(12.5)),
			).Gap(8).Align(widget.AlignCenter)).Pad(12, 0))
		}
		return widget.Column(rows...).Gap(10).Stretch()
	})

	return widget.Column(
		controls,
		charts,
		projectSessionUsageSection(m),
	).Gap(10).Stretch()
}

func analyticsSummaryCards(a *protocol.UsageAnalytics) ggui.Widget {
	totalTokens := a.GetTotalInput() + a.GetTotalCachedInput() + a.GetTotalOutput()
	topModel := "-"
	topShare := ""
	if models := a.GetModels(); len(models) > 0 {
		topModel = models[0].GetModel()
		topShare = fmt.Sprintf("%.1f%%", models[0].GetSharePct())
	}
	kpi := func(title, value, sub string) ggui.Widget {
		return widget.Expanded(widget.Box(widget.Column(
			muted(widget.Text(title).Size(11)),
			widget.Text(value).Size(15).Weight(ggui.WeightSemibold).NoWrap().Ellipsis(),
			muted(widget.Text(sub).Size(11).NoWrap().Ellipsis()),
		).Gap(2).Stretch()).Fill(skin.Surface1).Border(1, skin.Border).Radius(8).Pad(8, 10))
	}
	return widget.Row(
		kpi(T("Est. API Cost"), fmt.Sprintf("$%.2f", a.GetTotalApiCostUsd()), T("If billed at API rates")),
		kpi(T("Total Tokens"), tokens(totalTokens), Tf("%s in · %s cached · %s out", tokens(a.GetTotalInput()), tokens(a.GetTotalCachedInput()), tokens(a.GetTotalOutput()))),
		kpi(T("Top Model"), topModel, cmp.Or(topShare, Tf("%d logs", a.GetSessionsScanned()))),
	).Gap(8).Stretch()
}

func analyticsTimelineChart(a *protocol.UsageAnalytics, metric string) ggui.Widget {
	buckets := a.GetBuckets()
	if len(buckets) == 0 {
		return nil
	}
	providerSet := map[string]bool{}
	for _, b := range buckets {
		for _, p := range b.GetProviders() {
			providerSet[p.GetProvider()] = true
		}
	}
	if len(providerSet) == 0 {
		return muted(widget.Text(T("No token activity recorded in this period.")).Size(12.5))
	}
	providers := make([]string, 0, len(providerSet))
	for p := range providerSet {
		providers = append(providers, p)
	}
	slices.Sort(providers)

	cfg := make(chart.Config, 0, len(providers))
	for i, p := range providers {
		cfg = append(cfg, chart.Series{
			Key:   p,
			Label: targetLabel(p),
			Color: providerChartColor(p, i),
		})
	}
	data := make([]chart.Datum, 0, len(buckets))
	for _, b := range buckets {
		vals := make(map[string]float64, len(b.GetProviders()))
		for _, p := range b.GetProviders() {
			if metric == "cost" {
				vals[p.GetProvider()] = p.GetApiCostUsd()
			} else {
				vals[p.GetProvider()] = float64(p.GetInput() + p.GetCachedInput() + p.GetOutput())
			}
		}
		data = append(data, chart.Datum{Label: b.GetLabel(), Values: vals})
	}

	return widget.Column(
		muted(widget.Text(T("Usage over time by provider")).Size(11.5).Weight(ggui.WeightMedium)),
		chart.Bar(data, cfg).
			Height(175).
			Stack(chart.StackStacked).
			Axes(true, true).
			Grid(true).
			Legend(true).
			CornerRadius(3).
			Tooltip(chart.TooltipOptions{
				ShowTotal:  true,
				TotalLabel: T("Total"),
				FormatValue: func(v float64, _ chart.Series, _ chart.Datum) string {
					return formatAnalyticsMetric(v, metric)
				},
			}),
	).Gap(6).Stretch()
}

func analyticsModelBreakdown(a *protocol.UsageAnalytics, metric string) ggui.Widget {
	models := a.GetModels()
	if len(models) == 0 {
		return nil
	}

	const maxPieSlices = 5
	pieColors := []color.Color{
		skin.AccentBright,
		skin.DotRunning,
		skin.DotWaiting,
		skin.DotDone,
		skin.DotDown,
		skin.Muted,
	}
	pieData := make([]chart.Datum, 0, min(len(models), maxPieSlices+1))
	var otherVal float64
	for i, ms := range models {
		val := float64(ms.GetInput() + ms.GetCachedInput() + ms.GetOutput())
		if metric == "cost" {
			val = ms.GetApiCostUsd()
		}
		if i < maxPieSlices {
			pieData = append(pieData, chart.Datum{
				Label: ms.GetModel(),
				Values: map[string]float64{
					"share": val,
				},
			})
		} else {
			otherVal += val
		}
	}
	if otherVal > 0 {
		pieData = append(pieData, chart.Datum{
			Label:  T("Other"),
			Values: map[string]float64{"share": otherVal},
		})
	}

	centerVal := fmt.Sprintf("$%.2f", a.GetTotalApiCostUsd())
	centerLbl := T("API Est.")
	if metric == "tokens" {
		centerVal = tokens(a.GetTotalInput() + a.GetTotalCachedInput() + a.GetTotalOutput())
		centerLbl = T("Tokens")
	}

	pie := widget.Box(chart.Pie(pieData, chart.Config{{Key: "share", Label: centerLbl}}).
		Height(150).
		InnerRadius(0.58).
		CategoryColors(true).
		CenterText(centerVal, centerLbl).
		Tooltip(chart.TooltipOptions{
			FormatValue: func(v float64, _ chart.Series, _ chart.Datum) string {
				return formatAnalyticsMetric(v, metric)
			},
		})).Size(150, 150)

	listRows := make([]ggui.Widget, 0, min(len(models), 8))
	for i, ms := range models[:min(len(models), 8)] {
		dotColor := pieColors[min(i, len(pieColors)-1)]
		costStr := fmt.Sprintf("$%.2f", ms.GetApiCostUsd())
		switch usd := ms.GetApiCostUsd(); {
		case usd == 0:
			costStr = "-" // no price is known for the model
		case usd < 0.01:
			costStr = fmt.Sprintf("$%.4f", usd)
		}
		tokStr := Tf("%s in · %s cached · %s out", tokens(ms.GetInput()), tokens(ms.GetCachedInput()), tokens(ms.GetOutput()))
		listRows = append(listRows, widget.Row(
			widget.EmptyBox().Size(8, 8).Fill(dotColor).Radius(4),
			widget.Expanded(widget.Column(
				widget.Row(
					widget.Text(targetLabel(ms.GetProvider())).Size(11.5).Color(skin.Muted).NoWrap(),
					widget.Text("·").Size(11.5).Color(skin.Muted),
					widget.Flexible(widget.Text(ms.GetModel()).Size(12).Weight(ggui.WeightMedium).NoWrap().Ellipsis()),
				).Gap(4).Align(widget.AlignCenter),
				muted(widget.Text(tokStr).Size(11).NoWrap().Ellipsis()),
			).Gap(1).Stretch()),
			widget.Column(
				widget.Text(fmt.Sprintf("%.1f%%", ms.GetSharePct())).Size(12).Weight(ggui.WeightSemibold).NoWrap(),
				muted(widget.Text(costStr).Size(11).NoWrap()),
			).Gap(1).Align(widget.AlignEnd),
		).Gap(8).Align(widget.AlignCenter))
	}

	return widget.Box(widget.Column(
		muted(widget.Text(T("Provider & model breakdown")).Size(11.5).Weight(ggui.WeightMedium)),
		widget.Row(
			pie,
			widget.Expanded(widget.Column(listRows...).Gap(6).Stretch()),
		).Gap(14).Align(widget.AlignCenter),
	).Gap(8).Stretch()).Fill(skin.Surface1).Border(1, skin.Border).Radius(8).Pad(10, 12)
}

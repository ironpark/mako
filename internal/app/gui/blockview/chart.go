package blockview

import (
	"encoding/json"
	"image/color"
	"math"
	"strconv"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/chart"
	uitheme "github.com/ironpark/ggui/ui/theme"

	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A chart node of a block's tree, drawn with ggui's charts (line, area, bar,
// stacked-bar, sparkline, donut, pie) or a 2D heatmap grid canvas. A series's
// colour is its tone's token, or the theme's chart colours in order for none;
// the daemon checked the numbers finite and few.

// chartAnimation is short: a block is drawn again on every update.
const chartAnimation = 250 * time.Millisecond

// seriesToneColor returns the theme color token for series index: its explicit
// tone when set, otherwise the theme's chart palette color in order.
func seriesToneColor(index int, tone string) color.Color {
	if tone != "" {
		return toneColor(tone)
	}
	return uitheme.ChartColor(index).Or(uitheme.Primary)
}

func (v *treeView) chartNode(n *protocol.UiNode) ggui.Widget {
	id := n.GetId()
	name := cmpTone(n.GetText(), T("Chart"))
	interactive := n.GetChange() && !n.GetDisabled()
	fill := n.GetFill() || n.GetGrow() > 0
	maxHeight := n.GetMaxHeight()
	caption := n.GetText()
	captionTone := cmpTone(n.GetTone(), "muted")

	if n.GetChart() == "heatmap" {
		rows := make([]chart.HeatmapRow, len(n.GetSeries()))
		for i, s := range n.GetSeries() {
			rows[i] = chart.HeatmapRow{
				Label:  s.GetName(),
				Values: s.GetValues(),
				Color:  seriesToneColor(i, s.GetTone()),
			}
		}
		hm := chart.Heatmap(rows, n.GetLabels()).
			Name(name).
			EmptyText(T("No data.")).
			Key("heatmap:" + v.block + ":" + v.scope + ":" + id).
			Disabled(n.GetDisabled()).
			Selectable(interactive).
			SelectionState(v.form.heatmapSelection(id))
		if interactive {
			hm.OnSelect(func(sel chart.HeatmapSelection) {
				payload, err := json.Marshal(struct {
					Row    int     `json:"row"`
					Col    int     `json:"col"`
					Series string  `json:"series,omitempty"`
					Label  string  `json:"label,omitempty"`
					Value  float64 `json:"value"`
				}{
					Row:    sel.Row,
					Col:    sel.Col,
					Series: sel.Series,
					Label:  sel.Label,
					Value:  sel.Value,
				})
				if err == nil {
					v.send(id, protocol.UiChange, string(payload))
				}
			})
		}
		return surface.Widget(&pluginChartBox{
			inner:       hm,
			defaultH:    160,
			maxHeight:   maxHeight,
			fill:        fill,
			caption:     caption,
			captionTone: captionTone,
			captionSize: textSize(n.GetSize()),
		})
	}

	config := make(chart.Config, len(n.GetSeries()))
	points := 0
	for j, s := range n.GetSeries() {
		config[j] = chart.Series{
			Key:   strconv.Itoa(j),
			Label: s.GetName(),
			Color: seriesToneColor(j, s.GetTone()),
		}
		points = max(points, len(s.GetValues()))
	}
	data := make([]chart.Datum, points)
	for i := range data {
		label := strconv.Itoa(i + 1)
		if i < len(n.GetLabels()) {
			label = n.GetLabels()[i]
		}
		data[i] = chart.Datum{Label: label, Values: map[string]float64{}}
		for j, s := range n.GetSeries() {
			if i < len(s.GetValues()) {
				data[i].Values[strconv.Itoa(j)] = s.GetValues()[i]
			}
		}
	}

	var cart *chart.CartesianChartWidget
	var radial *chart.RadialChartWidget
	defaultH := 160.0
	switch n.GetChart() {
	case "bar":
		cart = chart.Bar(data, config).Height(defaultH).Legend(len(config) > 1)
	case "stacked-bar":
		cart = chart.Bar(data, config).Stack(chart.StackStacked).Height(defaultH).Legend(len(config) > 1)
	case "area":
		cart = chart.Area(data, config).Height(defaultH).Legend(len(config) > 1).Curve(chart.CurveMonotone).FillOpacity(0.28)
	case "sparkline":
		defaultH = 36
		cart = chart.Line(data, config).Height(defaultH).Axes(false, false).Grid(false).Legend(false).Dots(false).
			Curve(chart.CurveLinear).TooltipCursor(false).StrokeWidth(1.5)
	case "donut":
		defaultH = 190
		radial = chart.Pie(data, config).Height(defaultH).InnerRadius(0.55).OuterRadius(0.85).Legend(true).AnimationDelay(0)
	case "pie":
		defaultH = 190
		radial = chart.Pie(data, config).Height(defaultH).InnerRadius(0).OuterRadius(0.85).Legend(true).AnimationDelay(0)
	default:
		cart = chart.Line(data, config).Height(defaultH).Legend(len(config) > 1).Dots(false).Curve(chart.CurveMonotone)
	}
	var selectDatum func(int, chart.Datum)
	if interactive {
		selectDatum = func(idx int, d chart.Datum) {
			if idx < 0 {
				return
			}
			payload, err := json.Marshal(struct {
				Index int    `json:"index"`
				Label string `json:"label,omitempty"`
			}{
				Index: idx,
				Label: d.Label,
			})
			if err != nil {
				return
			}
			v.send(id, protocol.UiChange, string(payload))
		}
	}
	var c ggui.Widget
	if radial != nil {
		c = radial.Animation(chartAnimation).Name(name).OnSelect(selectDatum)
	} else {
		c = cart.Animation(chartAnimation).Name(name).OnSelect(selectDatum)
	}
	return surface.Widget(&pluginChartBox{
		inner:       c,
		defaultH:    defaultH,
		maxHeight:   maxHeight,
		fill:        fill,
		caption:     caption,
		captionTone: captionTone,
		captionSize: textSize(n.GetSize()),
	})
}

// pluginChartBox sizes a chart or heatmap dynamically for maxHeight/fill/grow
// and paints an optional visual caption without emitting a preceding RoleText
// semantic node ahead of the interactive chart plot.
type pluginChartBox struct {
	inner ggui.Widget

	defaultH    float64
	maxHeight   float64
	fill        bool
	caption     string
	captionTone string
	captionSize float64

	font     *ggui.Font
	capColor color.Color
	capH     float64
}

func (b *pluginChartBox) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	th := uitheme.Of(env)
	b.font = env.ResolveText(ggui.TextStyle{Size: b.captionSize}).Font
	b.capColor = resolveOr(toneColor(b.captionTone), env, th.MutedFg)
	b.capH = 0
	if b.caption != "" {
		b.capH = 22
	}

	targetH := b.defaultH + b.capH
	if b.maxHeight > 0 && targetH > b.maxHeight {
		targetH = b.maxHeight
	}
	if b.fill && !math.IsInf(c.MaxH, 1) && c.MaxH > 0 {
		targetH = c.MaxH
		if b.maxHeight > 0 && targetH > b.maxHeight {
			targetH = b.maxHeight
		}
	} else if !math.IsInf(c.MaxH, 1) && c.MaxH > 0 && targetH > c.MaxH {
		targetH = c.MaxH
	}

	plotH := max(targetH-b.capH, 40)
	switch plot := b.inner.(type) {
	case *chart.CartesianChartWidget:
		plot.Height(plotH)
	case *chart.RadialChartWidget:
		plot.Height(plotH)
	}
	innerC := ggui.Constraints{
		MinW: c.MinW,
		MaxW: c.MaxW,
		MinH: plotH,
		MaxH: plotH,
	}
	sz := ggui.MeasureWidget(b.inner, innerC, env)
	return c.Constrain(ggui.Sz(sz.W, sz.H+b.capH))
}

func (b *pluginChartBox) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if b.caption != "" && b.font != nil {
		fitted := dst.FitText(b.caption, b.font, b.captionSize, max(r.Size.W, 24))
		dst.DrawText(fitted, b.font, b.captionSize, r.Origin, b.capColor)
	}
	plotRect := ggui.Rct(ggui.Pt(r.Origin.X, r.Origin.Y+b.capH), ggui.Sz(r.Size.W, max(r.Size.H-b.capH, 0)))
	dst.Paint(b.inner, plotRect)
}

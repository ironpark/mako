package gui

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/ironpark/ggui/inspect"
)

// layoutFinding is one place a painted frame's text does not fit where it
// was put.
type layoutFinding struct {
	Shot   string  `json:"shot"`
	Kind   string  `json:"kind"`
	Text   string  `json:"text"`
	Other  string  `json:"other,omitempty"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	W      float64 `json:"w"`
	H      float64 `json:"h"`
	Detail string  `json:"detail,omitempty"`
}

// layoutAudit looks over the frames a preview paints for text that
// overlaps other text, is clipped where nothing scrolls, or broke a short
// label across lines.
type layoutAudit struct {
	path string
	last *auditFrame
	out  []layoutFinding
}

type auditText struct {
	label         string
	rect, visible inspect.Rect
	lines         int
	scrolled      bool
	path          []string // the widget's place in the tree, by index
}

type auditFrame struct{ texts []auditText }

// observe keeps what the audit needs of f, whose buffers are the app's.
func (a *layoutAudit) observe(f *inspect.Frame) {
	dumpNodes(f, "")
	af := &auditFrame{}
	for i := range f.Nodes {
		n := f.Describe(i)
		if n.Name != "Text" || strings.TrimSpace(n.Label) == "" {
			continue
		}
		vis := n.Rect
		if n.Clipped {
			vis = n.Rect.Intersect(n.Clip)
		}
		if vis.Size.W <= 0.5 || vis.Size.H <= 0.5 {
			continue
		}
		t := auditText{label: n.Label, rect: n.Rect, visible: vis, path: strings.Split(n.Path, "/")}
		for _, fld := range f.Source.Fields(i) {
			if fld.Key == "lines" {
				t.lines, _ = strconv.Atoi(fld.Value)
			}
		}
		for _, j := range inspect.Ancestors(f.Nodes, i) {
			if f.Nodes[j].Kind == "scroll" {
				t.scrolled = true
			}
		}
		af.texts = append(af.texts, t)
	}
	a.last = af
}

// check records what is wrong in the last frame observed, under shot.
func (a *layoutAudit) check(shot string) {
	if a.last == nil {
		return
	}
	const slack = 1.0
	texts := a.last.texts
	add := func(kind string, t auditText, other, detail string) {
		a.out = append(a.out, layoutFinding{Shot: shot, Kind: kind, Text: clip(t.label, 60), Other: clip(other, 60),
			X: t.rect.Origin.X, Y: t.rect.Origin.Y, W: t.rect.Size.W, H: t.rect.Size.H, Detail: detail})
	}
	for i, t := range texts {
		for _, o := range texts[i+1:] {
			x := t.visible.Intersect(o.visible)
			if x.Size.W > 1.5 && x.Size.H > 1.5 && related(t.path, o.path) {
				add("overlap", t, o.label, fmt.Sprintf("%.1fx%.1f", x.Size.W, x.Size.H))
			}
		}
		if !t.scrolled && (t.visible.Size.W < t.rect.Size.W-slack || t.visible.Size.H < t.rect.Size.H-slack) {
			add("clipped", t, "", fmt.Sprintf("visible %.1fx%.1f", t.visible.Size.W, t.visible.Size.H))
		}
		if t.lines >= 2 && len([]rune(t.label)) <= 28 && !strings.Contains(t.label, "\n") {
			add("wrapped", t, "", fmt.Sprintf("%d lines", t.lines))
		}
	}
}

// clip is s cut to n runes.
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

// write lists the findings in the audit's file, a JSON object a line.
func (a *layoutAudit) write() error {
	f, err := os.Create(a.path)
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, fd := range a.out {
		if err := enc.Encode(fd); err != nil {
			return err
		}
	}
	return nil
}

// settingsPreviewWidths are the window widths the settings pages render
// at: wide and 900, or what MAKO_PREVIEW_WIDTHS lists, separated by commas.
func settingsPreviewWidths(wide int) []int {
	var out []int
	for _, s := range strings.Split(os.Getenv("MAKO_PREVIEW_WIDTHS"), ",") {
		if w, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && w >= 320 && w <= 4096 {
			out = append(out, w)
		}
	}
	if len(out) == 0 {
		return []int{wide, 900}
	}
	return out
}

// related reports whether two widgets sit within a few levels of a common
// ancestor, as the parts of one row or card do and a dialog and what it
// covers do not.
func related(a, b []string) bool {
	common := 0
	for common < len(a) && common < len(b) && a[common] == b[common] {
		common++
	}
	const near = 6
	return len(a)-common <= near && len(b)-common <= near
}

// dumpNodes prints the painted widgets labelled as MAKO_PREVIEW_DUMP says,
// each under its ancestors, for working out which of them placed it.
func dumpNodes(f *inspect.Frame, shot string) {
	want := os.Getenv("MAKO_PREVIEW_DUMP")
	if want == "" {
		return
	}
	for i := range f.Nodes {
		n := f.Describe(i)
		if n.Label != want {
			continue
		}
		fmt.Fprintf(os.Stderr, "== %s: %s %q\n", shot, n.Name, n.Label)
		anc := inspect.Ancestors(f.Nodes, i)
		for k := min(len(anc), 9) - 1; k >= 0; k-- {
			a := f.Nodes[anc[k]]
			fmt.Fprintf(os.Stderr, "  %-14s %-6s x%.1f y%.1f w%.1f h%.1f clip=%v\n", a.Name, a.Kind, a.Rect.Origin.X, a.Rect.Origin.Y, a.Rect.Size.W, a.Rect.Size.H, a.Clipped)
		}
		fmt.Fprintf(os.Stderr, "  > %-12s x%.1f y%.1f w%.1f h%.1f clipped=%v clip=%+v\n", n.Name, n.Rect.Origin.X, n.Rect.Origin.Y, n.Rect.Size.W, n.Rect.Size.H, n.Clipped, n.Clip)
	}
}

package gui

import (
	"bytes"
	"strings"

	"github.com/ironpark/ggrep/regexp"
)

// Keep elegant-mermaid's text contrast, status colors and data series.
type mermaidTheme struct {
	base             string
	node, border     string
	edge, group      string
	note, noteBorder string
}

var (
	mermaidLight = mermaidTheme{
		base: "elegant-light",
		node: "#eef2ff", border: "#7989dc", edge: "#16837e",
		group: "#a5afc6", note: "#fff6df", noteBorder: "#c79030",
	}
	mermaidDark = mermaidTheme{
		base: "elegant-dark",
		node: "#282f4a", border: "#8799f1", edge: "#5cc7b8",
		group: "#616e8b", note: "#403424", noteBorder: "#dfad58",
	}
	mermaidRect = regexp.MustCompile(`<rect class='emd-s-(node|group|note)'[^>]*>`)
)

func (t mermaidTheme) style(class, original string) string {
	const round = ";stroke-linecap:round;stroke-linejoin:round"
	switch class {
	case "emd-bg":
		return "fill:none"
	case "emd-s-node":
		return "fill:" + t.node + ";stroke:" + t.border + round
	case "emd-s-edge":
		return "fill:none;stroke:" + t.edge + round
	case "emd-s-mark":
		return "fill:" + t.edge + ";stroke:" + t.edge + round
	case "emd-s-group":
		return "fill:none;stroke:" + t.group + round
	case "emd-s-note":
		return "fill:" + t.note + ";stroke:" + t.noteBorder + round
	}
	return original
}

var mermaidTextClass = regexp.MustCompile(`<text class='(emd-t-[a-z-]+) (emd-s-[a-z0-9-]+)'`)

// pageSVG adapts elegant-mermaid's generated SVG. svgx resolves
// classes for shapes, but svgdraw extracts labels before that step and
// needs their styles inline. Only the canvas should be transparent.
func (t mermaidTheme) pageSVG(svg []byte) []byte {
	header, rest, ok := bytes.Cut(svg, []byte("<style>"))
	css, body, closed := bytes.Cut(rest, []byte("</style>"))
	if !ok || !closed {
		return svg
	}
	var out bytes.Buffer
	out.Grow(len(svg))
	out.Write(header)
	out.WriteString("<style>\n")
	rules := make(map[string]string)
	for rule := range strings.SplitSeq(string(css), "}") {
		name, style, ok := strings.Cut(strings.TrimSpace(rule), "{")
		if ok {
			class := strings.TrimPrefix(name, ".")
			style = t.style(class, style)
			rules[class] = style
			out.WriteString(name + "{" + style + "}\n")
		}
	}
	out.WriteString("</style>")
	// Preserve explicit radii, including rounded sequence participants.
	body = mermaidRect.ReplaceAllFunc(body, func(tag []byte) []byte {
		if bytes.Contains(tag, []byte(" rx=")) || bytes.Contains(tag, []byte(" ry=")) {
			return tag
		}
		return bytes.Replace(tag, []byte("<rect "), []byte("<rect rx='7' ry='7' "), 1)
	})
	body = mermaidTextClass.ReplaceAllFunc(body, func(tag []byte) []byte {
		classes := mermaidTextClass.FindSubmatch(tag)
		return []byte("<text style='" + rules[string(classes[1])] + ";" + rules[string(classes[2])] + "'")
	})
	out.Write(body)
	return out.Bytes()
}

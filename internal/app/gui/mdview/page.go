// Package mdview lays a Markdown page out as widgets from its syntax
// tree, as GitHub renders one: headings, paragraphs with their emphasis,
// code and links, lists and task lists, quotes, tables, code blocks
// highlighted in their language, and the images beside the file. What
// it needs of the window around it, it asks of a Host.
package mdview

import (
	"cmp"
	"context"
	"html"
	"image/color"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"github.com/yuin/goldmark"
	emoji "github.com/yuin/goldmark-emoji"
	eemoji "github.com/yuin/goldmark-emoji/ast"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/iconset"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/app/gui/svgdraw"
)

// markdown uses GFM features with double-tilde-only strikethrough ("~~text~~")
// so single tildes in technical prose (e.g. "~90 evals ... ~4,340 evals") are
// not misparsed as strikethrough.
var markdown = goldmark.New(goldmark.WithExtensions(
	extension.Linkify,
	extension.Table,
	doubleTildeStrikethrough{},
	extension.TaskList,
	extension.Footnote,
	emoji.Emoji,
	mathSyntax{},
	drawnRules{},
))

type doubleTildeStrikethrough struct{}

type doubleTildeDelimiterProcessor struct{}

func (doubleTildeDelimiterProcessor) IsDelimiter(b byte) bool { return b == '~' }

func (doubleTildeDelimiterProcessor) CanOpenCloser(opener, closer *parser.Delimiter) bool {
	return opener.Char == closer.Char && opener.OriginalLength == 2 && closer.OriginalLength == 2
}

func (doubleTildeDelimiterProcessor) OnMatch(consumes int) ast.Node {
	return east.NewStrikethrough()
}

type doubleTildeParser struct{}

func (doubleTildeParser) Trigger() []byte { return []byte{'~'} }

func (doubleTildeParser) Parse(parent ast.Node, block text.Reader, pc parser.Context) ast.Node {
	before := block.PrecendingCharacter()
	line, segment := block.PeekLine()
	node := parser.ScanDelimiter(line, before, 2, doubleTildeDelimiterProcessor{})
	if node == nil || node.OriginalLength != 2 || before == '~' {
		return nil
	}
	node.Segment = segment.WithStop(segment.Start + node.OriginalLength)
	block.Advance(node.OriginalLength)
	pc.PushDelimiter(node)
	return node
}

func (doubleTildeParser) CloseBlock(parent ast.Node, pc parser.Context) {}

func (doubleTildeStrikethrough) Extend(m goldmark.Markdown) {
	m.Parser().AddOptions(parser.WithInlineParsers(
		util.Prioritized(doubleTildeParser{}, 500),
	))
}

// mdBodySize is the page's text size; headings scale from it.
const mdBodySize = 14

// mdRenderer turns one file's syntax tree into widgets.
type mdRenderer struct {
	host     Host
	src      []byte
	depth    int // how deep the list being rendered is nested
	numCode  int // code blocks in source order
	folds    int // the details rendered so far
	onText   func(text string, selectable bool, visible func() bool)
	visStack []func() bool // enclosing visibility predicates (e.g. open <details> folds)
	onVisDep func(dep func() bool)
}

// Page is a Markdown file rendered, scrolling. Its text selects as one
// page: a drag runs from one block into the next, and a click anywhere in
// the view, a block or the space around them, drops the whole selection.
func Page(h Host, src string) ggui.Widget {
	return PageWithFind(h, src, nil)
}

// Column is Markdown's blocks alone, to set in a column of their own: a
// message, or text written somewhere other than a file, as on GitHub.
func Column(h Host, src string) ggui.Widget {
	return widget.Column(render(h, src)...).Gap(10).Stretch()
}

// render is src's blocks, parsed and laid out.
func render(h Host, src string) []ggui.Widget {
	r := &mdRenderer{host: h, src: []byte(src)}
	return r.blocks(markdown.Parser().Parse(text.NewReader(r.src)))
}

// blocks renders the block children of n.
func (r *mdRenderer) blocks(n ast.Node) []ggui.Widget {
	var nodes []ast.Node
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		nodes = append(nodes, c)
	}
	return r.blockList(nodes)
}

func (r *mdRenderer) block(n ast.Node) ggui.Widget {
	switch n := n.(type) {
	case *ast.Heading:
		sizes := [...]float64{0, 26, 21, 17.5, 15.5, 14, 13.5}
		rt, hasLink := r.paragraph(n, sizes[min(n.Level, 6)])
		rt.Weight(ggui.WeightSemibold).LineHeight(1.3)
		t := r.wrapLinks(rt, hasLink)
		if n.Level <= 2 {
			return widget.Column(widget.Padding(t, 6, 0, 0, 0), hline()).Gap(8).Stretch()
		}
		return widget.Padding(t, 4, 0, 0, 0)
	case *ast.Paragraph, *ast.TextBlock:
		if pics, ok := r.picturesOnly(n); ok {
			if len(pics) == 0 {
				return nil
			}
			return r.pictures(pics, false)
		}
		if h, ok := r.host.(interface{ ExpandInlineImages() bool }); ok && h.ExpandInlineImages() {
			return r.illustratedParagraph(n)
		}
		rt, hasLink := r.paragraph(n, mdBodySize)
		return r.wrapLinks(rt, hasLink)
	case *ast.ThematicBreak:
		return hline()
	case *drawnRule:
		return r.drawnRule(n)
	case *ast.FencedCodeBlock:
		return r.code(n, string(n.Language(r.src)))
	case *ast.CodeBlock:
		return r.code(n, "")
	case *ast.HTMLBlock:
		return r.html(r.htmlBlockText(n))
	case *ast.Blockquote:
		return r.quote(n)
	case *ast.List:
		return r.list(n)
	case *east.Table:
		return r.table(n)
	case *east.FootnoteList:
		return r.footnotes(n)
	case *mathBlock:
		return r.math(strings.TrimSpace(r.segmentsText(n.Lines())), n.closed, func() ggui.Widget { return r.code(n, "") })
	}
	if n.HasChildren() {
		return widget.Column(r.blocks(n)...).Gap(10).Stretch()
	}
	return nil
}

// mdPicture is an image a page shows: where it is, what it shows, the
// link it opens, and the size its tag asks for, 0 for its own.
type mdPicture struct {
	dest, alt, link string
	width, height   float64
	inline          *Image // pre-rendered inline <svg> media when non-nil
}

func (r *mdRenderer) dark() bool {
	if th, ok := r.host.(ThemeHost); ok {
		return th.Dark()
	}
	return false
}

func (r *mdRenderer) svgDrawOptions() svgdraw.Options {
	if r.dark() {
		return svgdraw.Options{Dark: true, CurrentColor: skin.Dark.Fg}
	}
	return svgdraw.Options{Dark: false, CurrentColor: skin.Light.Fg}
}

// themeMatchesDest honors GitHub's #gh-dark-mode-only and #gh-light-mode-only
// image URL fragment conventions.
func (r *mdRenderer) themeMatchesDest(dest string) bool {
	_, frag, ok := strings.Cut(dest, "#")
	if !ok {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(frag)) {
	case "gh-dark-mode-only":
		return r.dark()
	case "gh-light-mode-only":
		return !r.dark()
	default:
		return true
	}
}

// pictureSourceMatches reports whether a <picture> <source> tag's media
// attribute matches the active color scheme.
func pictureSourceMatches(media string, dark bool) bool {
	media = strings.ToLower(strings.TrimSpace(media))
	if media == "" {
		return true
	}
	if !strings.Contains(media, "prefers-color-scheme") {
		return false
	}
	for item := range strings.SplitSeq(media, ",") {
		q := strings.TrimSpace(item)
		if q == "" {
			continue
		}
		neg := false
		if strings.HasPrefix(q, "not ") || strings.HasPrefix(q, "not(") {
			neg = true
			q = strings.TrimSpace(q[3:])
		} else if strings.HasPrefix(q, "only ") {
			q = strings.TrimSpace(q[5:])
		}
		matched := false
		if strings.Contains(q, "prefers-color-scheme") {
			for i := 0; i < len(q); i++ {
				if q[i] != '(' {
					continue
				}
				end := strings.IndexByte(q[i+1:], ')')
				if end < 0 {
					break
				}
				cond := strings.TrimSpace(q[i+1 : i+1+end])
				i += end + 1
				feat, val, hasColon := strings.Cut(cond, ":")
				if strings.TrimSpace(feat) != "prefers-color-scheme" {
					continue
				}
				val = strings.TrimSpace(val)
				if !hasColon {
					matched = true
				} else if val == "dark" {
					matched = dark
				} else if val == "light" {
					matched = !dark
				}
			}
		}
		if neg {
			matched = !matched
		}
		if matched {
			return true
		}
	}
	return false
}

// firstSrcsetURL extracts the first image URL from an HTML srcset attribute.
func firstSrcsetURL(srcset string) string {
	for cand := range strings.SplitSeq(srcset, ",") {
		fields := strings.Fields(cand)
		if len(fields) > 0 && fields[0] != "" {
			return fields[0]
		}
	}
	return ""
}

// picturesOnly is a paragraph's images when it holds nothing else but the
// links around them and the space between, as a README's row of badges:
// they show as images, not their alt text.
func (r *mdRenderer) picturesOnly(n ast.Node) ([]mdPicture, bool) {
	var pics []mdPicture
	sawPic := false
	inPicture := false
	pictureSrc := ""
	dark := r.dark()
	var walk func(n ast.Node, link string) bool
	walk = func(n ast.Node, link string) bool {
		for c := n.FirstChild(); c != nil; c = c.NextSibling() {
			switch c := c.(type) {
			case *ast.Image:
				sawPic = true
				dest := string(c.Destination)
				if r.themeMatchesDest(dest) {
					pics = append(pics, mdPicture{dest: dest, alt: r.altText(c), link: link})
				}
			case *ast.Link:
				if !walk(c, string(c.Destination)) {
					return false
				}
			case *ast.Text:
				if strings.TrimSpace(string(c.Value(r.src))) != "" {
					return false
				}
			case *ast.RawHTML:
				tag := r.segmentsText(c.Segments)
				lower := strings.ToLower(tag)
				name, closing, _ := htmlTagName(tag)
				switch {
				case strings.HasPrefix(lower, "<picture"):
					inPicture, pictureSrc = true, ""
				case strings.HasPrefix(lower, "</picture"):
					inPicture, pictureSrc = false, ""
				case strings.HasPrefix(lower, "<source"):
					if inPicture && pictureSrc == "" && pictureSourceMatches(attr(tag, "media"), dark) {
						pictureSrc = firstSrcsetURL(attr(tag, "srcset"))
					}
				case strings.HasPrefix(lower, "<img"):
					sawPic = true
					p := imgPicture(tag, link)
					if inPicture && pictureSrc != "" {
						p.dest = pictureSrc
					}
					if p.dest != "" && r.themeMatchesDest(p.dest) {
						pics = append(pics, p)
					}
				case name == "a" && !closing:
					link = attr(tag, "href")
				case name == "a":
					link = ""
				case name != "br" && name != "p":
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	return pics, walk(n, "") && sawPic
}

// imgPicture is the image an <img> tag shows, inside the link link.
func imgPicture(tag, link string) mdPicture {
	src, alt := imgAttrs(tag)
	w, _ := strconv.ParseFloat(strings.TrimSuffix(attr(tag, "width"), "px"), 64)
	h, _ := strconv.ParseFloat(strings.TrimSuffix(attr(tag, "height"), "px"), 64)
	return mdPicture{dest: src, alt: alt, link: link, width: w, height: h}
}

// pictures shows images in a row that wraps, each opening its link when
// it has one; centred as a tag that says so has them.
func (r *mdRenderer) pictures(pics []mdPicture, center bool) ggui.Widget {
	mh, _ := r.host.(LinkMenuHost)
	items := make([]ggui.Widget, len(pics))
	for i, p := range pics {
		items[i] = r.image(p)
		if p.link != "" {
			dest := p.link
			var w ggui.Widget = ui.Tooltip(widget.Tap(items[i], func(ggui.UI) { r.open(dest) }).Cursor(ggui.CursorShapePointer), dest)
			if mh != nil {
				w = ui.ContextMenuFunc(w, func() []ui.MenuEntry { return mh.LinkMenu(dest) })
			}
			items[i] = w
		}
	}
	var w ggui.Widget = items[0]
	if len(items) > 1 {
		w = widget.Wrap(items...).Gap(6).RunGap(6)
	}
	if center {
		return widget.Align(w).At(0.5, 0)
	}
	return w
}

// A pasted screenshot often follows text without a blank line. Split
// the paragraph at each image, keeping text styles and links on both sides.
func (r *mdRenderer) illustratedParagraph(n ast.Node) ggui.Widget {
	var spans []widget.TextSpan
	var parts []ggui.Widget
	var linked bool
	flush := func() {
		if len(spans) == 0 {
			return
		}
		r.noteSpans(spans)
		rt := widget.RichText(spans...).Size(mdBodySize).LineHeight(1.55).Selectable()
		parts = append(parts, r.wrapLinks(rt, linked))
		spans, linked = nil, false
	}
	style := mdStyle{r: r, size: mdBodySize, hasLink: &linked, picture: func(pic mdPicture) {
		flush()
		parts = append(parts, r.pictures([]mdPicture{pic}, false))
	}}
	r.inline(n, style, &spans)
	flush()
	if len(parts) == 1 {
		return parts[0]
	}
	return widget.Column(parts...).Gap(6).Stretch()
}

// paragraph is n's inline content as one paragraph of text at size, which
// the reader can select and copy, plus whether it contains at least one link.
func (r *mdRenderer) paragraph(n ast.Node, size float64) (*widget.RichTextWidget, bool) {
	var spans []widget.TextSpan
	hasLink := false
	r.inline(n, mdStyle{r: r, size: size, hasLink: &hasLink}, &spans)
	r.noteSpans(spans)
	return widget.RichText(spans...).Size(size).LineHeight(1.55).Selectable(), hasLink
}

// wrapLinks wraps a link-bearing RichTextWidget with a link context menu when
// the host supports LinkMenuHost.
func (r *mdRenderer) wrapLinks(rt *widget.RichTextWidget, hasLink bool) ggui.Widget {
	if !hasLink {
		return rt
	}
	if mh, ok := r.host.(LinkMenuHost); ok {
		return WithLinkMenu(rt, mh)
	}
	return rt
}

// currentVisible returns the composed visibility predicate for all enclosing
// visibility scopes, or nil when unconditionally visible.
func (r *mdRenderer) currentVisible() func() bool {
	if len(r.visStack) == 0 {
		return nil
	}
	if len(r.visStack) == 1 {
		return r.visStack[0]
	}
	preds := append([]func() bool(nil), r.visStack...)
	return func() bool {
		for _, p := range preds {
			if !p() {
				return false
			}
		}
		return true
	}
}

// withVisible runs fn with pred composed onto the active visibility stack.
func (r *mdRenderer) withVisible(pred func() bool, fn func()) {
	r.visStack = append(r.visStack, pred)
	defer func() { r.visStack = r.visStack[:len(r.visStack)-1] }()
	fn()
}

// noteVisDep registers a reactive visibility probe so Finder can refresh when
// a fold or diagram view changes what text is visible.
func (r *mdRenderer) noteVisDep(dep func() bool) {
	if r.onVisDep != nil && dep != nil {
		r.onVisDep(dep)
	}
}

func (r *mdRenderer) noteText(s string, selectable bool) {
	if r.onText != nil && s != "" {
		r.onText(s, selectable, r.currentVisible())
	}
}

func (r *mdRenderer) noteSpans(spans []widget.TextSpan) {
	if r.onText == nil || len(spans) == 0 {
		return
	}
	var b strings.Builder
	for _, sp := range spans {
		b.WriteString(sp.Plain()) // a formula as it was written
	}
	if b.Len() > 0 {
		r.onText(b.String(), true, r.currentVisible())
	}
}

// alerts are the kinds of GitHub's alert quotes, "> [!NOTE]", and their
// colours.
var alerts = map[string]struct {
	Title string
	Color color.Color
}{
	"NOTE":      {i18n.N("Note"), color.RGBA{0x44, 0x93, 0xf8, 0xff}},
	"TIP":       {i18n.N("Tip"), color.RGBA{0x3f, 0xb9, 0x50, 0xff}},
	"IMPORTANT": {i18n.N("Important"), color.RGBA{0xab, 0x7d, 0xf8, 0xff}},
	"WARNING":   {i18n.N("Warning"), color.RGBA{0xd2, 0x99, 0x22, 0xff}},
	"CAUTION":   {i18n.N("Caution"), color.RGBA{0xf8, 0x51, 0x49, 0xff}},
}

// quote is a block quote, or an alert where its first line names one.
func (r *mdRenderer) quote(n *ast.Blockquote) ggui.Widget {
	bar := color.Color(skin.Border)
	var body []ggui.Widget
	if p, ok := n.FirstChild().(*ast.Paragraph); ok && p.Lines().Len() > 0 {
		first := p.Lines().At(0)
		line := strings.TrimSpace(string(first.Value(r.src)))
		if kind, ok := strings.CutPrefix(line, "[!"); ok {
			if a, ok := alerts[strings.ToUpper(strings.TrimSuffix(kind, "]"))]; ok && strings.HasSuffix(kind, "]") {
				bar = a.Color
				body = append(body, widget.Row(iconset.Icon("info").Size(15).Color(a.Color),
					widget.Text(i18n.T(a.Title)).Size(mdBodySize).Weight(ggui.WeightSemibold).Color(a.Color)).Gap(8))
				// The rest of the paragraph, after the line naming it.
				var spans []widget.TextSpan
				hasLink := r.inlineAfter(p, first.Stop, &spans)
				if len(spans) > 0 {
					r.noteSpans(spans)
					rt := widget.RichText(spans...).Size(mdBodySize).LineHeight(1.55).Selectable()
					body = append(body, r.wrapLinks(rt, hasLink))
				}
				for c := p.NextSibling(); c != nil; c = c.NextSibling() {
					if w := r.block(c); w != nil {
						body = append(body, w)
					}
				}
			}
		}
	}
	if body == nil {
		body = r.blocks(n)
	}
	return surface.Widget(&quoteBar{child: widget.Column(body...).Gap(10).Stretch(), color: bar})
}

// quoteBar draws a bar down the left of its child, as tall as it is.
type quoteBar struct {
	child           ggui.Widget
	color, resolved color.Color
	size            ggui.Size
}

const quoteIndent = 17 // the bar and the gap after it

func (q *quoteBar) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	q.resolved = ggui.ResolveColor(q.color, env)
	q.size = ggui.MeasureWidget(q.child, ggui.Loose(ggui.Sz(max(c.MaxW-quoteIndent, 0), c.MaxH)), env)
	return c.Constrain(ggui.Sz(q.size.W+quoteIndent, q.size.H))
}

func (q *quoteBar) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.FillRoundRect(ggui.Rct(r.Origin, ggui.Sz(3, r.Size.H)), 1.5, q.resolved)
	dst.Paint(q.child, ggui.Rct(ggui.Pt(r.Origin.X+quoteIndent, r.Origin.Y), q.size))
}

// inlineAfter is inline for the children of n that start at or after
// the source offset from, reporting whether any emitted span is a link.
func (r *mdRenderer) inlineAfter(n ast.Node, from int, out *[]widget.TextSpan) bool {
	hasLink := false
	st := mdStyle{r: r, size: mdBodySize, hasLink: &hasLink}
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		if t, ok := c.(*ast.Text); !ok || t.Segment.Start >= from {
			r.inlineNode(c, st, out)
		}
	}
	return hasLink
}

// html is a block of HTML as GitHub shows what it allows: its images
// (including <picture>/<source media="(prefers-color-scheme: ...)"> and inline
// <svg> blocks), each opening the link around it, then its text without the
// tags, centred where the block asks to be, as a README's header is.
func (r *mdRenderer) html(s string) ggui.Widget {
	s = htmlComment.ReplaceAllString(s, "")
	center := alignCenter.MatchString(s)
	dark := r.dark()
	var pics []mdPicture
	link := ""
	inPicture := false
	pictureSrc := ""

	// Extract inline <svg ...>...</svg> blocks before stripping HTML tags so
	// CSS inside <style> does not leak as plain text and inline SVGs render in
	// the active color scheme.
	const svgPlaceholder = "\x00SVG\x00"
	var inlineSVGs []string
	s = inlineSVGBlock.ReplaceAllStringFunc(s, func(raw string) string {
		idx := len(inlineSVGs)
		inlineSVGs = append(inlineSVGs, raw)
		return "<" + svgPlaceholder + strconv.Itoa(idx) + ">"
	})

	for _, tag := range htmlTag.FindAllString(s, -1) {
		if rest, ok := strings.CutPrefix(tag, "<"+svgPlaceholder); ok {
			if idx, err := strconv.Atoi(strings.TrimSuffix(rest, ">")); err == nil && idx >= 0 && idx < len(inlineSVGs) {
				if pic, ok := svgdraw.DrawWithOptions([]byte(inlineSVGs[idx]), r.svgDrawOptions()); ok {
					img := ImageOf(nil, &pic)
					if img.Ready() {
						pics = append(pics, mdPicture{alt: "svg", link: link, inline: &img})
					}
				}
			}
			continue
		}
		lower := strings.ToLower(tag)
		name, closing, _ := htmlTagName(tag)
		switch {
		case strings.HasPrefix(lower, "<picture"):
			inPicture, pictureSrc = true, ""
		case strings.HasPrefix(lower, "</picture"):
			inPicture, pictureSrc = false, ""
		case strings.HasPrefix(lower, "<source"):
			if inPicture && pictureSrc == "" && pictureSourceMatches(attr(tag, "media"), dark) {
				pictureSrc = firstSrcsetURL(attr(tag, "srcset"))
			}
		case strings.HasPrefix(lower, "<img"):
			p := imgPicture(tag, link)
			if inPicture && pictureSrc != "" {
				p.dest = pictureSrc
			}
			if p.dest != "" && r.themeMatchesDest(p.dest) {
				pics = append(pics, p)
			}
		case name == "a" && !closing:
			link = attr(tag, "href")
		case name == "a":
			link = ""
		}
	}
	var out []ggui.Widget
	if len(pics) > 0 {
		out = append(out, r.pictures(pics, center))
	}
	text := strings.Join(strings.Fields(htmlTag.ReplaceAllString(s, " ")), " ")
	if text != "" {
		unescaped := html.UnescapeString(text)
		r.noteText(unescaped, true)
		var t ggui.Widget = widget.Text(unescaped).Size(mdBodySize).LineHeight(1.55).Selectable()
		if center {
			t = widget.Align(t).At(0.5, 0)
		}
		out = append(out, t)
	}
	switch len(out) {
	case 0:
		return nil
	case 1:
		return out[0]
	}
	return widget.Column(out...).Gap(8).Stretch()
}

var (
	alignCenter    = regexp.MustCompile(`(?i)align\s*=\s*["']?center`)
	htmlTag        = regexp.MustCompile(`(?s)<[^>]*>`)
	htmlComment    = regexp.MustCompile(`(?s)<!--.*?-->`)
	inlineSVGBlock = regexp.MustCompile(`(?is)<svg\b[^>]*>.*?</svg>`)
	htmlAttr       = regexp.MustCompile(`(?i)\b([a-z-]+)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))`)
)

// attr is the value of an HTML tag's attribute.
func attr(tag, name string) string {
	for _, m := range htmlAttr.FindAllStringSubmatch(tag, -1) {
		if strings.EqualFold(m[1], name) {
			return html.UnescapeString(m[2] + m[3] + m[4])
		}
	}
	return ""
}

// imgAttrs are an <img> tag's source and description, or its file's name.
func imgAttrs(tag string) (src, alt string) {
	src, alt = attr(tag, "src"), attr(tag, "alt")
	if alt == "" {
		alt = path.Base(src)
	}
	return src, alt
}

// segmentsText is the source of segments, joined.
func (r *mdRenderer) segmentsText(segs *text.Segments) string {
	var b strings.Builder
	for i := 0; i < segs.Len(); i++ {
		seg := segs.At(i)
		b.Write(seg.Value(r.src))
	}
	return b.String()
}

// mdStyle is what a span of inline text is drawn in: the weight and colour
// its emphasis gives it, whether it is italic, code or struck out, the
// paragraph's size, which code is set a little under, and the link it is
// part of.
type mdStyle struct {
	text                 ggui.TextStyle
	italic, code, strike bool
	size                 float64
	link                 string // where a click goes, or ""
	r                    *mdRenderer
	hasLink              *bool
	picture              func(mdPicture)
	pictureSrc           string // selected <picture><source> URL while inside <picture>
	inPicture            bool
}

// mdCodeScale is inline code's size, of its paragraph's: monospace runs
// larger than the text around it.
const mdCodeScale = 0.88

func (st mdStyle) span(s string) widget.TextSpan {
	ts := st.text
	sans, mono := ggui.SystemItalicFonts()
	switch {
	case st.code:
		ts.Font, ts.Size = ggui.DefaultMonoFont(), cmp.Or(st.size, mdBodySize)*mdCodeScale
		if st.italic && mono != nil {
			ts.Font = mono
		}
	case st.italic && sans != nil:
		ts.Font = sans
	case st.italic && ts.Weight == 0:
		ts.Weight = ggui.WeightMedium // where the platform has no italic
	}
	sp := widget.Span(s).Style(ts)
	if st.code {
		sp = sp.Background(skin.Surface2)
	}
	if st.strike {
		sp = sp.Strike()
	}
	if st.link != "" {
		if st.hasLink != nil {
			*st.hasLink = true
		}
		dest, r := st.link, st.r
		sp = sp.Color(skin.AccentBright).Underline().OnTap(func() { r.open(dest) }).Name(dest)
	}
	return sp
}

func (st mdStyle) with(ts ggui.TextStyle) mdStyle { st.text = st.text.Merge(ts); return st }

// tagged is style inside the inline HTML tag name, opened by tag: bold,
// italic, code, struck out or a link; the same for a tag of none of these,
// whose text shows as it is.
func (st mdStyle) tagged(name, tag string) mdStyle {
	switch name {
	case "b", "strong":
		return st.with(ggui.TextStyle{Weight: ggui.WeightBold})
	case "i", "em", "cite", "var":
		st.italic = true
	case "code", "kbd", "samp", "tt":
		st.code = true
	case "s", "del", "strike":
		st.strike = true
	case "a":
		if href := attr(tag, "href"); href != "" {
			st.link = href
		}
	}
	return st
}

// htmlTagName is the name of an inline HTML tag, lower case, and whether
// it closes one; ok is false for what is not an opening or closing tag,
// as a comment, and for one that closes itself, as <br/>.
func htmlTagName(tag string) (name string, closing, ok bool) {
	m := tagName.FindStringSubmatch(tag)
	if m == nil || strings.HasSuffix(tag, "/>") {
		return "", false, false
	}
	return strings.ToLower(m[2]), m[1] == "/", true
}

var tagName = regexp.MustCompile(`^<(/?)([A-Za-z][A-Za-z0-9]*)\b`)

// inline appends the spans of n's inline children, each in style with
// its own laid on. An inline HTML tag, as <b> or <kbd>, styles what
// follows it up to the tag that closes it.
func (r *mdRenderer) inline(n ast.Node, style mdStyle, out *[]widget.TextSpan) {
	var open []mdStyle // the styles the tags open replaced
	dark := r.dark()
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		if raw, ok := c.(*ast.RawHTML); ok {
			tag := r.segmentsText(raw.Segments)
			lower := strings.ToLower(tag)
			switch {
			case strings.HasPrefix(lower, "<picture"):
				style.inPicture, style.pictureSrc = true, ""
				continue
			case strings.HasPrefix(lower, "</picture"):
				style.inPicture, style.pictureSrc = false, ""
				continue
			case strings.HasPrefix(lower, "<source"):
				if style.inPicture && style.pictureSrc == "" && pictureSourceMatches(attr(tag, "media"), dark) {
					style.pictureSrc = firstSrcsetURL(attr(tag, "srcset"))
				}
				continue
			}
			if name, closing, ok := htmlTagName(tag); ok && name != "br" && name != "img" && name != "source" {
				switch {
				case !closing:
					open = append(open, style)
					style = style.tagged(name, tag)
				case len(open) > 0:
					style, open = open[len(open)-1], open[:len(open)-1]
				}
				continue
			}
		}
		r.inlineNode(c, style, out)
	}
}

// inlineNode appends the spans of one inline node.
func (r *mdRenderer) inlineNode(c ast.Node, style mdStyle, out *[]widget.TextSpan) {
	add := func(s string, st mdStyle) {
		if s != "" {
			*out = append(*out, st.span(s))
		}
	}
	switch c := c.(type) {
	case *ast.Text:
		val := c.Value(r.src)
		if !c.IsRaw() {
			val = util.UnescapePunctuations(val)
		}
		add(string(val), style)
		switch {
		case c.HardLineBreak():
			add("\n", style)
		case c.SoftLineBreak():
			add(" ", style)
		}
	case *ast.String:
		add(string(c.Value), style)
	case *ast.CodeSpan:
		var b strings.Builder
		for t := c.FirstChild(); t != nil; t = t.NextSibling() {
			if t, ok := t.(*ast.Text); ok {
				b.Write(t.Value(r.src))
			}
		}
		code := style
		code.code = true
		add(b.String(), code)
	case *ast.Emphasis:
		// *one* is italic, **two** bold, ***three*** both.
		if c.Level >= 2 {
			r.inline(c, style.with(ggui.TextStyle{Weight: ggui.WeightBold}), out)
		} else {
			italic := style
			italic.italic = true
			r.inline(c, italic, out)
		}
	case *mathInline:
		*out = append(*out, r.mathSpan(c, style))
	case *eemoji.Emoji:
		add(string(c.Value.Unicode), style)
	case *east.FootnoteLink:
		add(superscript(c.Index), style)
	case *east.FootnoteBacklink:
		// Back to the reference, which the page has no way to scroll to.
	case *east.Strikethrough:
		struck := style
		struck.strike = true
		r.inline(c, struck, out)
	case *ast.Link:
		r.inline(c, r.linked(style, string(c.Destination)), out)
	case *ast.AutoLink:
		add(string(c.Label(r.src)), r.linked(style, string(c.URL(r.src))))
	case *ast.Image:
		dest := string(c.Destination)
		if !r.themeMatchesDest(dest) {
			return
		}
		if style.picture != nil {
			style.picture(mdPicture{dest: dest, alt: r.altText(c), link: style.link})
			return
		}
		add("🖼 "+r.altText(c), r.linked(style, dest))
	case *ast.RawHTML:
		// Of the tags, a line break breaks the line and an image is
		// its alt text; the rest only mark up text that shows anyway.
		tag := r.segmentsText(c.Segments)
		switch lower := strings.ToLower(tag); {
		case strings.HasPrefix(lower, "<br"):
			add("\n", style)
		case strings.HasPrefix(lower, "<img"):
			p := imgPicture(tag, style.link)
			if style.inPicture && style.pictureSrc != "" {
				p.dest = style.pictureSrc
			}
			if !r.themeMatchesDest(p.dest) {
				return
			}
			if style.picture != nil {
				style.picture(p)
				return
			}
			add("🖼 "+p.alt, r.linked(style, p.dest))
		}
	case *east.TaskCheckBox:
		mark := "☐ "
		if c.IsChecked {
			mark = "☑ "
		}
		add(mark, style.with(ggui.TextStyle{Color: skin.Muted}))
	default:
		r.inline(c, style, out)
	}
}

// altText is an image's description, or its file's name.
func (r *mdRenderer) altText(n *ast.Image) string {
	var alt []widget.TextSpan
	r.inline(n, mdStyle{r: r}, &alt)
	var b strings.Builder
	for _, s := range alt {
		b.WriteString(s.Text())
	}
	if b.Len() == 0 {
		return path.Base(string(n.Destination))
	}
	return b.String()
}

// linked is style inside a link to dest.
func (r *mdRenderer) linked(style mdStyle, dest string) mdStyle {
	style.link = dest
	return style
}

// open follows a link, as the host has it. When activated with the command
// modifier (Cmd+click on macOS, Ctrl+click elsewhere) and the host implements
// ExternalOpener, it opens externally instead.
func (r *mdRenderer) open(dest string) {
	if ggui.CurrentMods().Cmd() {
		if ext, ok := r.host.(ExternalOpener); ok {
			ext.OpenExternal(dest)
			return
		}
	}
	r.host.Open(dest)
}

// code is a code block, highlighted in its language when there is one,
// selectable, and scrolling sideways rather than wrapping.
func (r *mdRenderer) code(n ast.Node, lang string) ggui.Widget {
	if f := strings.Fields(lang); len(f) > 0 {
		lang = f[0] // the info string's first word
	} else {
		lang = ""
	}
	index := r.numCode
	r.numCode++
	src := r.segmentsText(n.Lines())
	trimmed := strings.TrimSuffix(src, "\n")
	fenced, _ := n.(*ast.FencedCodeBlock)
	closed := fenced != nil && r.fenceClosed(fenced)
	if lang == "math" {
		return r.math(strings.TrimSpace(src), closed, func() ggui.Widget { return r.code(n, "") })
	}
	buildBlock := func(withCopy bool) (ggui.Widget, bool) {
		text := r.host.Code(index, src, lang)
		_, selectable := text.(*widget.RichTextWidget)
		padRight := 14.0
		if withCopy {
			padRight = 40
		}
		var w ggui.Widget = widget.Box(skin.Scroll(widget.Padding(text, 12, padRight, 2, 14)).Horizontal().Gutter()).
			Fill(skin.Surface1).Border(1, skin.Border).Radius(8)
		if withCopy {
			w = surface.Widget(&codeOverlay{child: w, corner: copyCodeOverlay(trimmed), inset: 6})
		}
		return w, selectable
	}
	// A diagram still being written is another at every word, each drawn and
	// kept for nothing: it shows as code until it is whole.
	if lang != "" && closed {
		if img := r.host.Diagram(src, lang); img != nil {
			block := func(withCopy bool) ggui.Widget {
				w, _ := buildBlock(withCopy)
				return w
			}
			selectable := false
			if r.onText != nil {
				_, selectable = r.host.Code(index, src, lang).(*widget.RichTextWidget)
			}
			return r.diagram(index, img, block, trimmed, selectable, lang)
		}
	}
	w, selectable := buildBlock(true)
	r.noteText(trimmed, selectable)
	return w
}

// codeOverlay paints corner over child's top-right inside inset without
// inflating child's height or intercepting text selection on the code area.
type codeOverlay struct {
	child, corner ggui.Widget
	inset         float64
	cornerSize    ggui.Size
}

func (c *codeOverlay) Layout(cs ggui.Constraints, env ggui.Env) ggui.Size {
	size := ggui.MeasureWidget(c.child, cs, env)
	c.cornerSize = ggui.MeasureWidget(c.corner, ggui.Loose(size), env)
	return size
}

func (c *codeOverlay) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(c.child, r)
	if r.Size.W < c.cornerSize.W+2*c.inset || r.Size.H < c.cornerSize.H {
		return
	}
	top := min(c.inset, (r.Size.H-c.cornerSize.H)/2)
	at := ggui.Pt(r.Origin.X+r.Size.W-c.cornerSize.W-c.inset, r.Origin.Y+max(0, top))
	dst.Paint(c.corner, ggui.Rct(at, c.cornerSize))
}

func copyCodeOverlay(src string) ggui.Widget {
	copied := ggui.State(0)
	return ggui.View(copied, func(epoch int) ggui.Widget {
		done := epoch > 0
		glyph := "copy"
		col := color.Color(skin.Muted)
		tip := i18n.T("Copy code")
		if done {
			glyph = "check"
			col = skin.DiffAdded
			tip = i18n.T("Copied")
		}
		btn := ui.ButtonWith(iconset.Icon(glyph).Size(12.5).Color(col), func(turn ggui.UI) {
			ggui.CurrentClipboard().Write(src)
			next := turn.Peek(copied) + 1
			turn.Set(copied, next)
			turn.Async(next, func(ctx context.Context, _ int) (struct{}, error) {
				t := time.NewTimer(1500 * time.Millisecond)
				defer t.Stop()
				select {
				case <-t.C:
				case <-ctx.Done():
				}
				return struct{}{}, nil
			}, func(u ggui.UI, _ struct{}, _ error) {
				if u.Peek(copied) == next {
					u.Set(copied, 0)
				}
			})
		}).Ghost().Pad(4).Radius(5).Name(tip)
		pill := widget.Box(btn).Fill(skin.Surface2).Border(1, skin.Border).Radius(6)
		return ui.Tooltip(pill, tip)
	})
}

// listMarks are a list's bullets, by how deep it is nested.
var listMarks = [...]string{"•", "◦", "▪"}

func (r *mdRenderer) list(n *ast.List) ggui.Widget {
	var rows []ggui.Widget
	num := n.Start
	r.depth++
	defer func() { r.depth-- }()
	for item := n.FirstChild(); item != nil; item = item.NextSibling() {
		marker := listMarks[(r.depth-1)%len(listMarks)]
		if n.IsOrdered() {
			marker = strconv.Itoa(num) + "."
			num++
		}
		var mark ggui.Widget = widget.Box(muted(widget.Text(marker).Size(mdBodySize))).Width(22)
		if isTask(item) {
			mark = widget.EmptyBox().Width(4) // the box is the item's first span
		}
		rows = append(rows, widget.Row(
			mark,
			widget.Expanded(widget.Column(r.blocks(item)...).Gap(6).Stretch()),
		).Align(widget.AlignStart).Stretch())
	}
	gap := 4.0
	if !n.IsTight {
		gap = 10
	}
	return widget.Padding(widget.Column(rows...).Gap(gap).Stretch(), 0, 0, 0, 4)
}

// isTask reports whether a list item starts with a task's checkbox.
func isTask(item ast.Node) bool {
	if p := item.FirstChild(); p != nil {
		_, ok := p.FirstChild().(*east.TaskCheckBox)
		return ok
	}
	return false
}

func (r *mdRenderer) table(t *east.Table) ggui.Widget {
	var rows []ggui.Widget
	for row := t.FirstChild(); row != nil; row = row.NextSibling() {
		_, head := row.(*east.TableHeader)
		var cells []ggui.Widget
		for cell := row.FirstChild(); cell != nil; cell = cell.NextSibling() {
			rt, hasLink := r.paragraph(cell, 13.5)
			if head {
				rt.Weight(ggui.WeightSemibold)
			}
			p := r.wrapLinks(rt, hasLink)
			aligned := widget.Align(p).At(0, 0)
			switch cell.(*east.TableCell).Alignment {
			case east.AlignRight:
				aligned = widget.Align(p).At(1, 0)
			case east.AlignCenter:
				aligned = widget.Align(p).At(0.5, 0)
			}
			if len(cells) > 0 {
				cells = append(cells, vline())
			}
			cells = append(cells, widget.Expanded(widget.Box(aligned).Pad(7, 12)))
		}
		var w ggui.Widget = widget.Row(cells...).Stretch()
		if head {
			w = widget.Box(w).Fill(skin.Surface1)
		}
		if len(rows) > 0 {
			rows = append(rows, hline())
		}
		rows = append(rows, w)
	}
	return widget.Box(widget.Column(rows...).Stretch()).Border(1, skin.Border).Radius(6)
}

// hline and vline are rules between blocks, and muted is the text of
// what is said in passing, drawn as the window's own (gui's view.go),
// which this package cannot reach.
func hline() ggui.Widget                            { return ui.Divider() }
func vline() ggui.Widget                            { return ui.Divider().Vertical() }
func muted(t *widget.TextWidget) *widget.TextWidget { return t.Color(skin.Muted) }

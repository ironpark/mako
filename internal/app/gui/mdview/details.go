package mdview

import (
	"html"
	"strings"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"github.com/yuin/goldmark/ast"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
)

// <details> folds what it holds away under its <summary>, as on GitHub.
// Markdown inside it is parted from the tags by blank lines, which makes
// the tags HTML blocks of their own around the Markdown's blocks:
//
//	<details>
//	<summary>More</summary>
//
//	Markdown
//
//	</details>
//
// so a details is the blocks from the one that opens it to the one that
// closes it.

var (
	detailsOpen  = regexp.MustCompile(`(?i)<details\b[^>]*>`)
	detailsClose = regexp.MustCompile(`(?i)</details\s*>`)
	summaryTag   = regexp.MustCompile(`(?is)<summary\b[^>]*>(.*?)</summary\s*>`)
	openAttr     = regexp.MustCompile(`(?i)\sopen\b`)
)

// blockList renders blocks, a details and what it holds as one.
func (r *mdRenderer) blockList(nodes []ast.Node) []ggui.Widget {
	var out []ggui.Widget
	add := func(w ggui.Widget) {
		if w != nil {
			out = append(out, w)
		}
	}
	for len(nodes) > 0 {
		span, closed := r.detailsSpan(nodes)
		group := nodes[:span]
		nodes = nodes[span:]
		hb, ok := group[0].(*ast.HTMLBlock)
		if !ok {
			add(r.block(group[0]))
			continue
		}
		s := r.htmlBlockText(hb)
		open := detailsOpen.FindStringIndex(s)
		if open == nil {
			add(r.block(hb))
			continue
		}
		add(r.html(s[:open[0]]))
		head, body, tail := s[open[0]:], group[1:], ""
		switch {
		case closed && span > 1:
			last := len(body) - 1
			tail, body = r.htmlBlockText(body[last].(*ast.HTMLBlock)), body[:last]
		case closed:
			// It closes in the block that opens it.
			if end := detailsClose.FindAllStringIndex(head, -1); len(end) > 0 {
				last := end[len(end)-1]
				head, tail = head[:last[0]], head[last[0]:]
			}
		}
		add(r.details(head, body, tail))
	}
	return out
}

// detailsSpan is how many of nodes, from the first, are one: a details to
// the block that closes it, or, not closed, all of them; any other block
// alone.
func (r *mdRenderer) detailsSpan(nodes []ast.Node) (n int, closed bool) {
	depth := 0
	for i, node := range nodes {
		if hb, ok := node.(*ast.HTMLBlock); ok {
			s := r.htmlBlockText(hb)
			if i == 0 {
				open := detailsOpen.FindStringIndex(s)
				if open == nil {
					return 1, true
				}
				s = s[open[0]:]
			}
			depth += len(detailsOpen.FindAllString(s, -1)) - len(detailsClose.FindAllString(s, -1))
		}
		if depth <= 0 {
			return i + 1, true
		}
	}
	return len(nodes), false
}

// details is a fold: head is from its tag to the Markdown it holds, body
// that Markdown, tail from the end of it to past the closing tag.
func (r *mdRenderer) details(head string, body []ast.Node, tail string) ggui.Widget {
	tag := detailsOpen.FindString(head)
	head = head[len(tag):]
	title := i18n.T("Details")
	if m := summaryTag.FindStringSubmatchIndex(head); m != nil {
		inner := htmlTag.ReplaceAllString(head[m[2]:m[3]], " ")
		if t := strings.Join(strings.Fields(html.UnescapeString(inner)), " "); t != "" {
			title = t
		}
		head = head[:m[0]] + head[m[1]:]
	}
	// Summary is visible whenever this <details> is visible (under enclosing
	// predicates only) and renders as a non-selectable disclosure header.
	r.noteText(title, false)

	open := r.fold(openAttr.MatchString(tag))
	r.noteVisDep(func() bool { return signal.Get(open) })

	before, after := tail, ""
	if end := detailsClose.FindStringIndex(tail); end != nil {
		before, after = tail[:end[0]], tail[end[1]:]
	}

	var content []ggui.Widget
	r.withVisible(func() bool { return signal.Peek(open) }, func() {
		if w := r.html(head); w != nil {
			content = append(content, w)
		}
		content = append(content, r.blockList(body)...)
		if w := r.html(before); w != nil {
			content = append(content, w)
		}
	})

	fold := ui.Collapsible(open, title,
		widget.Padding(widget.Column(content...).Gap(10).Stretch(), 6, 0, 0, 18))
	if w := r.html(after); w != nil {
		return widget.Column(fold, w).Gap(14).Stretch()
	}
	return fold
}

// fold is whether the page's next details is open, as the host keeps it.
func (r *mdRenderer) fold(open bool) *ggui.StateValue[bool] {
	n := r.folds
	r.folds++
	return r.host.Fold(n, open)
}

// htmlBlockText is an HTML block's source, its closing line with it.
func (r *mdRenderer) htmlBlockText(n *ast.HTMLBlock) string {
	s := r.segmentsText(n.Lines())
	if n.HasClosure() {
		s += string(n.ClosureLine.Value(r.src))
	}
	return s
}

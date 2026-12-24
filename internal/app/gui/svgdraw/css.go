package svgdraw

import (
	"bytes"
	"encoding/xml"
	"io"
	"strings"
)

// rewriteColorSchemeCSS evaluates @media (prefers-color-scheme: dark|light)
// blocks in an SVG stylesheet according to dark. Matching blocks are unwrapped
// in place so their declarations participate in normal CSS cascade order;
// non-matching color-scheme blocks are dropped; unrelated @media rules are
// preserved verbatim with their bodies recursively rewritten.
func rewriteColorSchemeCSS(css string, dark bool) string {
	if !containsFold(css, "prefers-color-scheme") {
		return css
	}
	var out strings.Builder
	out.Grow(len(css))
	rewriteCSSBlock(css, dark, &out)
	return out.String()
}

func rewriteCSSBlock(css string, dark bool, out *strings.Builder) {
	n := len(css)
	i := 0
	for i < n {
		switch {
		case i+1 < n && css[i] == '/' && css[i+1] == '*':
			end := skipCSSComment(css, i)
			out.WriteString(css[i:end])
			i = end
		case css[i] == '"' || css[i] == '\'':
			end := skipCSSString(css, i)
			out.WriteString(css[i:end])
			i = end
		case css[i] == '@':
			nameStart := i + 1
			nameEnd := nameStart
			for nameEnd < n && isCSSIdentChar(css[nameEnd]) {
				nameEnd++
			}
			atName := strings.ToLower(css[nameStart:nameEnd])
			preludeEnd, term := scanCSSPrelude(css, nameEnd)
			if term == ';' || term == 0 {
				end := preludeEnd
				if term == ';' {
					end++
				}
				out.WriteString(css[i:end])
				i = end
				continue
			}
			bodyStart := preludeEnd + 1
			bodyEnd := findCSSBlockEnd(css, bodyStart)
			prelude := strings.TrimSpace(css[nameEnd:preludeEnd])
			body := css[bodyStart:bodyEnd]
			next := bodyEnd
			if next < n && css[next] == '}' {
				next++
			}
			switch atName {
			case "media":
				if handled, match := evalColorSchemeMedia(prelude, dark); handled {
					if match {
						rewriteCSSBlock(body, dark, out)
					}
					i = next
					continue
				}
				out.WriteString(css[i:bodyStart])
				rewriteCSSBlock(body, dark, out)
				if bodyEnd < n {
					out.WriteByte('}')
				}
			case "supports", "layer":
				out.WriteString(css[i:bodyStart])
				rewriteCSSBlock(body, dark, out)
				if bodyEnd < n {
					out.WriteByte('}')
				}
			default:
				out.WriteString(css[i:next])
			}
			i = next
		default:
			out.WriteByte(css[i])
			i++
		}
	}
}

func skipCSSComment(s string, i int) int {
	if end := strings.Index(s[i+2:], "*/"); end >= 0 {
		return i + 2 + end + 2
	}
	return len(s)
}

func skipCSSString(s string, i int) int {
	q := s[i]
	i++
	for i < len(s) {
		if s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if s[i] == q {
			return i + 1
		}
		i++
	}
	return len(s)
}

func isCSSIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-' || b == '_'
}

// scanCSSPrelude scans from i until an unquoted top-level '{' or ';'.
func scanCSSPrelude(s string, i int) (int, byte) {
	n := len(s)
	for i < n {
		switch {
		case i+1 < n && s[i] == '/' && s[i+1] == '*':
			i = skipCSSComment(s, i)
		case s[i] == '"' || s[i] == '\'':
			i = skipCSSString(s, i)
		case s[i] == '{' || s[i] == ';':
			return i, s[i]
		default:
			i++
		}
	}
	return n, 0
}

// findCSSBlockEnd returns the index of the '}' matching the '{' just before i,
// or len(s) if unclosed.
func findCSSBlockEnd(s string, i int) int {
	n := len(s)
	depth := 1
	for i < n {
		switch {
		case i+1 < n && s[i] == '/' && s[i+1] == '*':
			i = skipCSSComment(s, i)
		case s[i] == '"' || s[i] == '\'':
			i = skipCSSString(s, i)
		case s[i] == '{':
			depth++
			i++
		case s[i] == '}':
			depth--
			if depth == 0 {
				return i
			}
			i++
		default:
			i++
		}
	}
	return n
}

// evalColorSchemeMedia reports whether a @media prelude tests
// prefers-color-scheme and whether it matches dark.
func evalColorSchemeMedia(prelude string, dark bool) (handled bool, match bool) {
	if !containsFold(prelude, "prefers-color-scheme") {
		return false, false
	}
	for item := range strings.SplitSeq(prelude, ",") {
		q := strings.ToLower(strings.TrimSpace(stripCSSComments(item)))
		if q == "" {
			continue
		}
		neg := false
		if rest, ok := cutKeyword(q, "not"); ok {
			neg = true
			q = rest
		} else if rest, ok := cutKeyword(q, "only"); ok {
			q = rest
		}
		itemMatch := evalMediaQueryItem(q, dark)
		if neg {
			itemMatch = !itemMatch
		}
		if itemMatch {
			return true, true
		}
	}
	return true, false
}

func evalMediaQueryItem(q string, dark bool) bool {
	// Reject non-screen media types such as print.
	if head, _, _ := strings.Cut(q, "("); head != "" {
		head = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(head), "and"))
		head = strings.TrimSpace(head)
		if head != "" && head != "all" && head != "screen" {
			return false
		}
	}
	matchedFeature := false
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
		feat = strings.TrimSpace(feat)
		val = strings.TrimSpace(val)
		if feat != "prefers-color-scheme" {
			continue
		}
		matchedFeature = true
		if !hasColon {
			continue
		}
		switch val {
		case "dark":
			if !dark {
				return false
			}
		case "light":
			if dark {
				return false
			}
		default:
			return false
		}
	}
	return matchedFeature
}

func cutKeyword(s, kw string) (string, bool) {
	if !strings.HasPrefix(s, kw) || len(s) <= len(kw) {
		return "", false
	}
	next := s[len(kw)]
	if next != ' ' && next != '\t' && next != '\n' && next != '\r' && next != '(' {
		return "", false
	}
	return strings.TrimSpace(s[len(kw):]), true
}

func stripCSSComments(s string) string {
	if !strings.Contains(s, "/*") {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if i+1 < len(s) && s[i] == '/' && s[i+1] == '*' {
			i = skipCSSComment(s, i)
			out.WriteByte(' ')
			continue
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

func containsFold(s, sub string) bool {
	return strings.Contains(strings.ToLower(s), sub)
}

// hasCSSStyledText reports whether data contains a <style> sheet that styles
// <text>/<tspan> elements (via prefers-color-scheme, CSS custom properties,
// classes, or uninlined text rules), in which case <text> should remain in the
// SVG for svgx's native CSS-aware text renderer instead of being stripped into
// style-unaware static Labels.
func hasCSSStyledText(data []byte) bool {
	low := bytes.ToLower(data)
	if !bytes.Contains(low, []byte("<style")) || !bytes.Contains(low, []byte("<text")) {
		return false
	}
	if bytes.Contains(low, []byte("prefers-color-scheme")) || bytes.Contains(low, []byte("var(")) {
		return true
	}
	dec := newDecoder(data)
	inStyle := false
	var styleBuf strings.Builder
	styleSelectsText := false
	var hasInlineFill []bool
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := t.Name.Local
			inheritedFill := len(hasInlineFill) > 0 && hasInlineFill[len(hasInlineFill)-1]
			props := svgProps(t.Attr)
			curFill := inheritedFill || props["fill"] != ""
			hasInlineFill = append(hasInlineFill, curFill)
			if name == "style" {
				inStyle = true
				styleBuf.Reset()
				continue
			}
			if name == "text" || name == "tspan" {
				if props["class"] != "" {
					return true
				}
				if styleSelectsText && !curFill {
					return true
				}
			}
		case xml.EndElement:
			if len(hasInlineFill) > 0 {
				hasInlineFill = hasInlineFill[:len(hasInlineFill)-1]
			}
			if t.Name.Local == "style" && inStyle {
				inStyle = false
				if cssSelectorsMentionText(styleBuf.String()) {
					styleSelectsText = true
				}
				styleBuf.Reset()
			}
		case xml.CharData:
			if inStyle {
				styleBuf.Write(t)
			}
		}
	}
	return false
}

// cssSelectorsMentionText reports whether any CSS rule selector in css names
// the SVG text or tspan element (ignoring CSS property names like text-anchor).
func cssSelectorsMentionText(css string) bool {
	n := len(css)
	i := 0
	for i < n {
		switch {
		case i+1 < n && css[i] == '/' && css[i+1] == '*':
			i = skipCSSComment(css, i)
		case css[i] == '"' || css[i] == '\'':
			i = skipCSSString(css, i)
		case css[i] == '@':
			preludeEnd, term := scanCSSPrelude(css, i+1)
			if term == ';' || term == 0 {
				i = preludeEnd
				if term == ';' {
					i++
				}
				continue
			}
			bodyStart := preludeEnd + 1
			bodyEnd := findCSSBlockEnd(css, bodyStart)
			if cssSelectorsMentionText(css[bodyStart:bodyEnd]) {
				return true
			}
			i = bodyEnd
			if i < n && css[i] == '}' {
				i++
			}
		default:
			selEnd, term := scanCSSPrelude(css, i)
			if term == '{' {
				if selectorHasTag(css[i:selEnd], "text") || selectorHasTag(css[i:selEnd], "tspan") {
					return true
				}
				bodyEnd := findCSSBlockEnd(css, selEnd+1)
				i = bodyEnd
				if i < n && css[i] == '}' {
					i++
				}
			} else {
				i = selEnd
				if term == ';' {
					i++
				}
			}
		}
	}
	return false
}

func selectorHasTag(sel, tag string) bool {
	sel = strings.ToLower(stripCSSComments(sel))
	for off := 0; off < len(sel); {
		idx := strings.Index(sel[off:], tag)
		if idx < 0 {
			return false
		}
		pos := off + idx
		beforeOK := pos == 0 || !isCSSIdentChar(sel[pos-1]) && sel[pos-1] != '.' && sel[pos-1] != '#'
		afterPos := pos + len(tag)
		afterOK := afterPos == len(sel) || !isCSSIdentChar(sel[afterPos])
		if beforeOK && afterOK {
			return true
		}
		off = afterPos
	}
	return false
}

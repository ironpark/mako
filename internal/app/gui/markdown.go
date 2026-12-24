package gui

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/svgdraw"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A Markdown file's tab shows it rendered as well as its source: the
// header's switch flips between them. mdview lays the page out; the
// window is its Host, pageHost (mdhost.go).

// isMarkdown reports whether a file's name says it is Markdown.
func isMarkdown(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".md", ".markdown", ".mdown", ".mkd", ".mdx":
		return true
	}
	return false
}

// markdownView is a Markdown file rendered, scrolling; see mdview.PageWithFind.
func markdownView(m *model, id string, src string) ggui.Widget {
	var f *mdview.Finder
	if m != nil && id != "" {
		f = m.docMDFinder(id)
	}
	d, _ := m.doc(id)
	return mdview.PageWithFind(pageHost{m: m, id: id, doc: d}, src, f)
}

// markdownText is Markdown written somewhere other than a file, as on
// GitHub: its blocks, to set in a column of their own. Its file links
// lead nowhere because it has no document or session context.
func markdownText(m *model, src string) ggui.Widget {
	return mdview.Column(pageHost{m: m}, src)
}

// sessionPageHost returns a pageHost bound to sessionID's owning node and
// project directory. When sessionID cannot be resolved, it falls back to a
// context-less host whose file links are disabled.
func sessionPageHost(m *model, sessionID, name string) pageHost {
	if m == nil || sessionID == "" {
		return pageHost{m: m}
	}
	info, ok := m.session(sessionID)
	if !ok || info == nil {
		return pageHost{m: m}
	}
	return sessionPageHostFor(m, sessionID, info, name)
}

// sessionPageHostFor builds a pageHost from a known session's metadata.
func sessionPageHostFor(m *model, sessionID string, info *protocol.SessionInfo, name string) pageHost {
	if m == nil || info == nil {
		return pageHost{m: m}
	}
	doc := docInfo{Node: info.GetNodeId()}
	if project := info.GetProject(); project != "" {
		doc.Path = joinPath(project, name)
	}
	return pageHost{m: m, id: sessionID, doc: doc, chat: true}
}

// webImageLimit bounds an image read from the web.
const webImageLimit = 20 << 20

// isSVG reports whether a name or address names an SVG.
func isSVG(name string) bool {
	if i := strings.IndexAny(name, "?#"); i >= 0 {
		name = name[:i]
	}
	return strings.EqualFold(path.Ext(name), ".svg")
}

// asMDImage is an image file as read, for a page: an SVG drawn, a raster
// animation, or anything else decoded as it came.
func asMDImage(d decodedImage, err error) mdview.Image {
	if err != nil {
		d.Img, d.Anim = nil, nil // an SVG drawn shows all the same
	}
	var v mdview.Image
	if d.Anim != nil {
		v = mdview.ImageOfAnim(d.Anim)
	} else {
		v = mdview.ImageOf(d.Img, d.Drawn)
	}
	if d.Shown.W > 0 && v.Img != nil && d.Img != nil {
		v.Size = d.Shown // shown at the size it was read at
	}
	if !v.Ready() && err != nil {
		v.Err = err.Error()
	}
	return v
}

// pageImageMax is the most pixels on its long side an image of a page is
// kept with: more than a page's width shows, at twice the pixels.
const pageImageMax = 2048

// webImage is the image at the web address url, read once per theme for the window.
func (m *model) webImage(url string) *ggui.StateValue[mdview.Image] {
	url, _, _ = strings.Cut(url, "#")
	opts := m.svgDrawOptions()
	return m.cachedImage("web\x00"+svgThemeKey(opts)+"\x00"+url, func(done func(decodedImage, error)) {
		go func() {
			d, err := readWebImage(url, opts)
			d = shrinkImage(d, ggui.Sz(pageImageMax, pageImageMax))
			m.post(func() { done(d, err) })
		}()
	})
}

// readWebImage reads and decodes the image at url, drawing an SVG.
func readWebImage(url string, svgOpts svgdraw.Options) (decodedImage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return decodedImage{}, err
	}
	req.Header.Set("User-Agent", "mako")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return decodedImage{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return decodedImage{}, fmt.Errorf("%s answered %s", url, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, webImageLimit+1))
	if err != nil {
		return decodedImage{}, err
	}
	if len(data) > webImageLimit {
		return decodedImage{}, fmt.Errorf("%s is too large", url)
	}
	isSVGResp := isSVG(url) || strings.Contains(resp.Header.Get("Content-Type"), "svg") || looksLikeSVG(data)
	return decodeImage(data, ggui.Sz(pageImageMax, pageImageMax), isSVGResp, svgOpts)
}

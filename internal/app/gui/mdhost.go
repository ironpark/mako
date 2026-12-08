package gui

import (
	"cmp"
	"context"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/termview"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// pageHost is a Markdown page's window: the file it is, on its node, and
// the tab it shows in. Text written somewhere other than a file, as on
// GitHub, has no tab and no path, so nothing is beside it.
type pageHost struct {
	m   *model
	id  string  // the file's tab; "" for none
	doc docInfo // its node and path; Path is "" for none
}

// isFileURL reports whether dest uses the file:// scheme (case-insensitive).
func isFileURL(dest string) bool {
	return len(dest) >= len("file://") && strings.EqualFold(dest[:len("file://")], "file://")
}

// targetGOOS returns the operating system flavor used to interpret file://
// authorities for h's owning node.
func (h pageHost) targetGOOS() string {
	if h.m == nil || h.m.onThisMachine(h.doc.Node) {
		return runtime.GOOS
	}
	if pathSep(h.doc.Path) == `\` {
		return "windows"
	}
	return "unix"
}

// resolveFileLink resolves a file:// URL or local/relative path link into a
// concrete path on h.doc.Node and an optional 1-based line number. When h has
// no document or session context (both h.doc.Path and h.id are empty), file
// links are refused so context-less Markdown can never open files on the local
// GUI machine.
func (h pageHost) resolveFileLink(dest string) (string, int, bool) {
	if dest == "" || strings.HasPrefix(dest, "#") || (h.doc.Path == "" && h.id == "") {
		return "", 0, false
	}
	fileURL := isFileURL(dest)
	if !fileURL && (strings.Contains(dest, "://") || strings.HasPrefix(strings.ToLower(dest), "mailto:")) {
		return "", 0, false
	}
	var p string
	var line int
	if fileURL {
		p, line = termview.LinkPathForOS(dest, h.targetGOOS())
	} else {
		raw := dest
		if i := strings.IndexByte(raw, '#'); i >= 0 {
			line = termview.ParseLineFragment(raw[i+1:])
			raw = raw[:i]
		}
		if i := strings.IndexByte(raw, '?'); i >= 0 {
			raw = raw[:i]
		}
		if unescaped, err := url.PathUnescape(raw); err == nil {
			raw = unescaped
		}
		if line == 0 {
			p, line = termview.SplitLineSuffix(raw)
		} else {
			p = raw
		}
	}
	if p == "" {
		return "", 0, false
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h.m != nil && h.m.onThisMachine(h.doc.Node) {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				if p == "~" {
					p = home
				} else {
					p = filepath.Join(home, p[2:])
				}
			}
		}
		return p, line, true
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\\`) || filepath.IsAbs(p) || winDrive(p) {
		return p, line, true
	}
	if h.doc.Path == "" {
		return "", 0, false
	}
	return h.beside(p), line, true
}

func trimTrailingDirSep(p string) string {
	for len(p) > 1 && (strings.HasSuffix(p, "/") || strings.HasSuffix(p, `\`)) {
		if len(p) == 3 && p[1] == ':' {
			break
		}
		p = p[:len(p)-1]
	}
	return p
}

func destHasTrailingDirSep(dest string) bool {
	if i := strings.IndexAny(dest, "?#"); i >= 0 {
		dest = dest[:i]
	}
	return strings.HasSuffix(dest, "/") || strings.HasSuffix(dest, `\`)
}

// openRemoteTarget resolves a link target on a remote node before opening it:
// home-relative paths (~/) are canonicalized on the owning node so saving works,
// and directories route to the remote file browser instead of a failed editor tab.
func (h pageHost) openRemoteTarget(p string, line int) {
	if h.m == nil {
		return
	}
	node := h.doc.Node
	if strings.HasSuffix(p, "/") || strings.HasSuffix(p, `\`) {
		h.m.openBrowser(node, trimTrailingDirSep(p), "")
		return
	}
	if h.m.link == nil {
		return
	}
	type remoteTarget struct {
		path  string
		isDir bool
	}
	remoteID := h.m.remoteID(node)
	fetch(h.m, 10*time.Second, func(ctx context.Context, c *client.Client) (remoteTarget, error) {
		f, err := c.ReadFile(ctx, &protocol.ReadFile{NodeId: remoteID, Path: p, Max: 1})
		if err == nil {
			return remoteTarget{path: cmp.Or(f.GetPath(), p)}, nil
		}
		dir, dirErr := c.ListDir(ctx, &protocol.ListDir{NodeId: remoteID, Path: p})
		if dirErr == nil {
			return remoteTarget{path: cmp.Or(dir.GetPath(), p), isDir: true}, nil
		}
		return remoteTarget{}, err
	}, func(res remoteTarget, err error) {
		if err != nil {
			h.m.toaster.Push(ui.Toast(Tf("Could not open %s", baseName(p)), nodeErr(err)).Destructive())
			return
		}
		if res.isDir {
			h.m.openBrowser(node, res.path, "")
			return
		}
		h.m.openItem(fileItem{Key: dirKey(node, res.path), Node: node, Path: res.path, Name: baseName(res.path)}, line)
	})
}

// Open follows a link: web addresses in the browser, file links (including
// file:// URLs and relative paths) in a Mako tab at the referenced line.
func (h pageHost) Open(dest string) {
	if dest == "" || strings.HasPrefix(dest, "#") || h.m == nil {
		return
	}
	if !isFileURL(dest) && (strings.Contains(dest, "://") || strings.HasPrefix(strings.ToLower(dest), "mailto:")) {
		h.m.openWeb(h.doc.Node, dest) // a server a file on another node names, as a README's
		return
	}
	p, line, ok := h.resolveFileLink(dest)
	if !ok {
		return
	}
	if !h.m.onThisMachine(h.doc.Node) {
		h.openRemoteTarget(p, line)
		return
	}
	if strings.HasSuffix(p, "/") || strings.HasSuffix(p, `\`) {
		h.m.openExternal(p)
		return
	}
	if fi, err := os.Stat(p); err == nil && fi.IsDir() {
		h.m.openExternal(p)
		return
	}
	h.m.openItem(fileItem{Key: dirKey(h.doc.Node, p), Node: h.doc.Node, Path: p, Name: baseName(p)}, line)
}

// OpenExternal opens a link with the OS default handler (invoked on Cmd+click
// on macOS / Ctrl+click elsewhere), preserving OS open for file links.
func (h pageHost) OpenExternal(dest string) {
	if dest == "" || strings.HasPrefix(dest, "#") || h.m == nil {
		return
	}
	if !isFileURL(dest) && (strings.Contains(dest, "://") || strings.HasPrefix(strings.ToLower(dest), "mailto:")) {
		h.m.openWeb(h.doc.Node, dest)
		return
	}
	p, line, ok := h.resolveFileLink(dest)
	if !ok {
		return
	}
	if h.m.onThisMachine(h.doc.Node) {
		h.m.openExternal(p)
		return
	}
	// Remote files cannot be opened by the local OS handler; resolve on the
	// owning node and open in a tab or remote file browser instead.
	h.openRemoteTarget(p, line)
}

// LinkMenu implements mdview.LinkMenuHost, returning context-menu entries for
// web, mailto, and resolved file/directory links. Anchor-only and unresolvable
// links return nil to suppress the menu.
func (h pageHost) LinkMenu(dest string) []ggui.Widget {
	if dest == "" || strings.HasPrefix(dest, "#") {
		return nil
	}
	lower := strings.ToLower(dest)
	if !isFileURL(dest) && (strings.Contains(dest, "://") || strings.HasPrefix(lower, "mailto:")) {
		if strings.HasPrefix(lower, "mailto:") {
			items := []ggui.Widget{
				ui.MenuItem(T("Open link"), func() { h.Open(dest) }),
			}
			email := dest[len("mailto:"):]
			if i := strings.IndexByte(email, '?'); i >= 0 {
				email = email[:i]
			}
			if unescaped, err := url.PathUnescape(email); err == nil {
				email = unescaped
			}
			email = strings.TrimSpace(email)
			if email != "" {
				items = append(items, ui.MenuItem(T("Copy email address"), func() { ggui.CurrentClipboard().Write(email) }))
			}
			items = append(items, ui.MenuItem(T("Copy link"), func() { ggui.CurrentClipboard().Write(dest) }))
			return items
		}
		return []ggui.Widget{
			ui.MenuItem(T("Open in browser"), func() { h.Open(dest) }),
			ui.MenuItem(T("Copy link"), func() { ggui.CurrentClipboard().Write(dest) }),
		}
	}
	if h.m == nil {
		return nil
	}
	p, line, ok := h.resolveFileLink(dest)
	if !ok {
		return nil
	}
	isDir := strings.HasSuffix(p, "/") || strings.HasSuffix(p, `\`) || destHasTrailingDirSep(dest)
	clean := trimTrailingDirSep(p)
	local := h.m.onThisMachine(h.doc.Node)
	if !isDir && local {
		if fi, err := os.Stat(clean); err == nil && fi.IsDir() {
			isDir = true
		}
	}
	var items []ggui.Widget
	if !isDir {
		items = append(items, ui.MenuItem(T("Open"), func() { h.Open(dest) }))
	} else if !local {
		items = append(items, ui.MenuItem(T("Open folder"), func() { h.Open(dest) }))
	}
	if ext := h.m.pathExternalMenuItems(h.doc.Node, clean, isDir, h.doc.Root.Path, func() int { return line }, h.m.toastEditorErr); len(ext) > 0 {
		if len(items) > 0 {
			items = append(items, ui.MenuSeparator())
		}
		items = append(items, ext...)
	}
	if cp := h.m.pathCopyMenuItems(h.doc.Node, clean, h.doc.Root.Path); len(cp) > 0 {
		if len(items) > 0 {
			items = append(items, ui.MenuSeparator())
		}
		items = append(items, cp...)
	}
	if isFileURL(dest) || line > 0 || dest != clean {
		items = append(items, ui.MenuItem(T("Copy link"), func() { ggui.CurrentClipboard().Write(dest) }))
	}
	return items
}

// beside is a relative path from the file's folder, on its node.
func (h pageHost) beside(rel string) string {
	return resolvePath(parentDir(h.doc.Path), rel)
}

// Image is a picture read once: for the window from the web, or for the
// file from beside it on its node.
func (h pageHost) Image(dest string) *ggui.StateValue[mdview.Image] {
	switch {
	case strings.HasPrefix(dest, "http://") || strings.HasPrefix(dest, "https://"):
		return h.m.webImage(dest)
	case isImage(dest) || isSVG(dest):
		doc := h.m.docs[h.id]
		if doc == nil || h.doc.Path == "" {
			return nil // nothing it is beside
		}
		where := h.beside(dest)
		if doc.images == nil {
			doc.images = map[string]*ggui.StateValue[mdview.Image]{}
		}
		img, ok := doc.images[where]
		if !ok {
			img = ggui.State(mdview.Image{Loading: true})
			doc.images[where] = img
			fetchImage(h.m, h.doc.Node, where, ggui.Sz(pageImageMax, pageImageMax), func(d decodedImage, err error) { img.Set(asMDImage(d, err)) })
		}
		return img
	}
	return nil
}

// Code is a code block highlighted in its language, as the editor would.
func (h pageHost) Code(src, lang string) ggui.Widget {
	var l language
	ok := false
	if lang != "" {
		l, ok = h.m.hl.languageNamed(lang)
	}
	return codeText(h.m, src, l, ok, ggui.Peek(h.m.Prefs).FontSize)
}

// Fold keeps a details open or folded with the file, so it stays as the
// reader left it while the page is drawn again.
func (h pageHost) Fold(n int, open bool) *ggui.StateValue[bool] {
	doc := h.m.docs[h.id]
	if doc == nil {
		return ggui.State(open)
	}
	if doc.folds == nil {
		doc.folds = map[int]*ggui.StateValue[bool]{}
	}
	s, ok := doc.folds[n]
	if !ok {
		s = ggui.State(open)
		doc.folds[n] = s
	}
	return s
}

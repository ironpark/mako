package gui

import (
	"cmp"
	"context"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/termview"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// pageHost is a Markdown page's window: the file it is, on its node, and
// the tab it shows in. Text written somewhere other than a file, as on
// GitHub, has no tab and no path, so nothing is beside it.
type pageHost struct {
	chat bool
	code codeBlocks // retained by a streaming chat turn
	m    *model
	id   string  // the file's tab; "" for none
	doc  docInfo // its node and path; Path is "" for none
}

// isHTTPURL reports whether dest uses the http:// or https:// scheme (case-insensitive).
func isHTTPURL(dest string) bool {
	return (len(dest) >= len("https://") && strings.EqualFold(dest[:len("https://")], "https://")) ||
		(len(dest) >= len("http://") && strings.EqualFold(dest[:len("http://")], "http://"))
}

// isMailtoURL reports whether dest uses the mailto: scheme (case-insensitive).
func isMailtoURL(dest string) bool {
	return len(dest) >= len("mailto:") && strings.EqualFold(dest[:len("mailto:")], "mailto:")
}

// isFileURL reports whether dest uses the file:// scheme (case-insensitive).
func isFileURL(dest string) bool {
	return len(dest) >= len("file://") && strings.EqualFold(dest[:len("file://")], "file://")
}

// hasOtherScheme reports whether dest carries a non-file URL scheme
// (any "://" scheme other than file://, or mailto:).
func hasOtherScheme(dest string) bool {
	return !isFileURL(dest) && (strings.Contains(dest, "://") || isMailtoURL(dest))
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

// resolveNodePath resolves an already-parsed filesystem path (expanding ~ on
// the local machine, keeping absolute paths, and resolving relative paths
// beside h.doc.Path) while preserving any trailing directory separator.
func (h pageHost) resolveNodePath(p string) (string, bool) {
	if p == "" {
		return "", false
	}
	trailingSep := strings.HasSuffix(p, "/") || strings.HasSuffix(p, `\`)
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
		if trailingSep && !strings.HasSuffix(p, "/") && !strings.HasSuffix(p, `\`) {
			p += pathSep(p)
		}
		return p, true
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\\`) || filepath.IsAbs(p) || winDrive(p) {
		return p, true
	}
	if h.doc.Path == "" {
		return "", false
	}
	resolved := h.beside(p)
	if trailingSep && !strings.HasSuffix(resolved, "/") && !strings.HasSuffix(resolved, `\`) {
		resolved += pathSep(resolved)
	}
	return resolved, true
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
	if hasOtherScheme(dest) {
		return "", 0, false
	}
	var p string
	var line int
	if isFileURL(dest) {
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
	resolved, ok := h.resolveNodePath(p)
	if !ok {
		return "", 0, false
	}
	return resolved, line, true
}

// resolveLiteralPath resolves a raw filesystem path on h.doc.Node without
// Markdown/URL parsing: '#', '?', percent-escapes, and ':line' suffixes are
// preserved verbatim.
func (h pageHost) resolveLiteralPath(rawPath string) (string, bool) {
	if rawPath == "" || (h.doc.Path == "" && h.id == "") {
		return "", false
	}
	return h.resolveNodePath(rawPath)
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

func (h pageHost) openResolvedPath(p string, line int) {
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

func (h pageHost) openResolvedPathExternal(p string, line int) {
	if h.m.onThisMachine(h.doc.Node) {
		h.m.openExternal(p)
		return
	}
	// Remote files cannot be opened by the local OS handler; resolve on the
	// owning node and open in a tab or remote file browser instead.
	h.openRemoteTarget(p, line)
}

// openLiteralPath opens a literal filesystem path (without Markdown link or URL
// parsing) in a Mako tab or external directory view.
func (h pageHost) openLiteralPath(rawPath string, line int) {
	if h.m == nil {
		return
	}
	p, ok := h.resolveLiteralPath(rawPath)
	if !ok {
		return
	}
	h.openResolvedPath(p, line)
}

// openLiteralPathExternal opens a literal filesystem path with the OS default
// handler (or via remote resolution when on another node).
func (h pageHost) openLiteralPathExternal(rawPath string, line int) {
	if h.m == nil {
		return
	}
	p, ok := h.resolveLiteralPath(rawPath)
	if !ok {
		return
	}
	h.openResolvedPathExternal(p, line)
}

// Open follows a link: http(s) and mailto addresses in the browser/mail app,
// file links (including file:// URLs and relative paths) in a Mako tab at the
// referenced line. Unknown URL schemes are refused so Markdown cannot invoke
// arbitrary OS protocol handlers.
func (h pageHost) Open(dest string) {
	if dest == "" || strings.HasPrefix(dest, "#") || h.m == nil || h.m.lookedUp {
		return
	}
	if hasOtherScheme(dest) {
		if isHTTPURL(dest) || isMailtoURL(dest) {
			h.m.openWeb(h.doc.Node, dest) // a server a file on another node names, as a README's
		}
		return
	}
	p, line, ok := h.resolveFileLink(dest)
	if !ok {
		return
	}
	h.openResolvedPath(p, line)
}

// OpenExternal opens a link with the OS default handler (invoked on Cmd+click
// on macOS / Ctrl+click elsewhere), preserving OS open for file links while
// refusing unknown URL schemes.
func (h pageHost) OpenExternal(dest string) {
	if dest == "" || strings.HasPrefix(dest, "#") || h.m == nil || h.m.lookedUp {
		return
	}
	if hasOtherScheme(dest) {
		if isHTTPURL(dest) || isMailtoURL(dest) {
			h.m.openWebExternal(h.doc.Node, dest)
		}
		return
	}
	p, line, ok := h.resolveFileLink(dest)
	if !ok {
		return
	}
	h.openResolvedPathExternal(p, line)
}

// filePathMenuItems assembles the shared context-menu entries for a resolved
// file or directory path without touching the filesystem on the UI goroutine.
func (h pageHost) filePathMenuItems(rawDest, resolvedPath string, line int, isDir bool) []ui.MenuEntry {
	clean := trimTrailingDirSep(resolvedPath)
	local := h.m.onThisMachine(h.doc.Node)
	var items []ui.MenuEntry
	if !isDir {
		items = append(items, ui.MenuItem(T("Open"), func(ggui.UI) { h.openResolvedPath(resolvedPath, line) }))
	} else if !local {
		items = append(items, ui.MenuItem(T("Open folder"), func(ggui.UI) { h.openResolvedPath(resolvedPath, line) }))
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
	if rawDest != "" && (isFileURL(rawDest) || line > 0 || rawDest != clean) {
		items = append(items, ui.MenuItem(T("Copy link"), func(ggui.UI) { ggui.CurrentClipboard().Write(rawDest) }))
	}
	return items
}

// literalPathMenu builds context-menu entries for a literal filesystem path
// (such as tool-call file headers) without URL or Markdown link parsing.
func (h pageHost) literalPathMenu(rawPath string, line int) []ui.MenuEntry {
	if h.m == nil {
		return nil
	}
	p, ok := h.resolveLiteralPath(rawPath)
	if !ok {
		return nil
	}
	isDir := strings.HasSuffix(p, "/") || strings.HasSuffix(p, `\`)
	rawDest := ""
	if line > 0 {
		rawDest = trimTrailingDirSep(p) + ":" + strconv.Itoa(line)
	}
	return h.filePathMenuItems(rawDest, p, line, isDir)
}

// LinkMenu implements mdview.LinkMenuHost, returning context-menu entries for
// web, mailto, unknown-scheme (copy-only), and resolved file/directory links.
// Anchor-only and unresolvable links return nil to suppress the menu.
func (h pageHost) LinkMenu(dest string) []ui.MenuEntry {
	if dest == "" || strings.HasPrefix(dest, "#") {
		return nil
	}
	if isHTTPURL(dest) {
		return []ui.MenuEntry{
			ui.MenuItem(T("Open in browser"), func(ggui.UI) { h.Open(dest) }),
			ui.MenuItem(T("Copy link"), func(ggui.UI) { ggui.CurrentClipboard().Write(dest) }),
		}
	}
	if isMailtoURL(dest) {
		items := []ui.MenuEntry{
			ui.MenuItem(T("Open link"), func(ggui.UI) { h.Open(dest) }),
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
			items = append(items, ui.MenuItem(T("Copy email address"), func(ggui.UI) { ggui.CurrentClipboard().Write(email) }))
		}
		items = append(items, ui.MenuItem(T("Copy link"), func(ggui.UI) { ggui.CurrentClipboard().Write(dest) }))
		return items
	}
	if hasOtherScheme(dest) {
		return []ui.MenuEntry{
			ui.MenuItem(T("Copy link"), func(ggui.UI) { ggui.CurrentClipboard().Write(dest) }),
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
	return h.filePathMenuItems(dest, p, line, isDir)
}

// beside is a relative path from the file's folder, on its node.
func (h pageHost) beside(rel string) string {
	return resolvePath(parentDir(h.doc.Path), rel)
}

func (h pageHost) ExpandInlineImages() bool { return h.chat }

// OpenImage keeps embedded pictures in the current conversation or document.
func (h pageHost) OpenImage(dest, label string, img mdview.Image) {
	if path, _, ok := h.resolveFileLink(dest); ok {
		h.m.showChatImage(h.doc.Node, path, img)
		return
	}
	h.m.showMedia(label, img)
}

// Dark implements mdview.ThemeHost, subscribing the caller to dark/light mode changes.
func (h pageHost) Dark() bool {
	if h.m == nil {
		return false
	}
	return signal.Get(h.m.dark)
}

// Image reads local pictures on the owning node. Document tabs keep their
// own images. Chat uses the bounded window cache, separate from thumbnails.
func (h pageHost) Image(dest string) *ggui.StateValue[mdview.Image] {
	if isHTTPURL(dest) {
		rawURL, _, _ := strings.Cut(dest, "#")
		return h.m.webImage(rawURL)
	}
	where, _, ok := h.resolveFileLink(dest)
	if !ok || !(isImage(where) || isSVG(where)) {
		return nil
	}
	themeSuffix := ""
	if isSVG(where) {
		themeSuffix = "\x00" + svgThemeKey(h.m.svgDrawOptions())
	}
	read := func(done func(decodedImage, error)) {
		fetchImage(h.m, h.doc.Node, where, ggui.Sz(pageImageMax, pageImageMax), done)
	}
	doc := h.m.layout.docModel(h.id)
	if doc == nil {
		return h.m.cachedImage("markdown\x00"+h.doc.Node+"\x00"+where+themeSuffix, read)
	}
	if doc.images == nil {
		doc.images = map[string]*ggui.StateValue[mdview.Image]{}
	}
	cacheKey := where + themeSuffix
	if img := doc.images[cacheKey]; img != nil {
		return img
	}
	img := ggui.State(mdview.Image{Loading: true})
	doc.images[cacheKey] = img
	read(func(d decodedImage, err error) { signal.Set(img, asMDImage(d, err)) })
	return img
}

// Code is a code block highlighted in its language, as the editor would.
func (h pageHost) Code(n int, src, lang string) ggui.Widget {
	var l language
	ok := false
	if lang != "" {
		l, ok = h.m.hl.languageNamed(lang)
	}
	return h.code.text(n, h.m, src, l, ok, signal.Peek(h.m.Prefs).FontSize)
}

// Fold keeps a details open or folded with the file, so it stays as the
// reader left it while the page is drawn again.
func (h pageHost) Fold(n int, open bool) *ggui.StateValue[bool] {
	doc := h.m.layout.docModel(h.id)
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

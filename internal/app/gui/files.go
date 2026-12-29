package gui

import (
	"github.com/ironpark/mako/internal/app/gui/signal"

	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif" // the formats the preview shows
	_ "image/jpeg"
	_ "image/png"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	_ "golang.org/x/image/bmp"

	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/svgdraw"
	gitops "github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The right panel's Files tab browses the selected session's project on
// the node it runs on, through that node's daemon: a tree whose folders are
// read as they open, over a preview of the file chosen.

// fileRoot is a project folder on a node: the one the panel browses, or one
// the sidebar keeps after its last session.
type fileRoot struct {
	Node string `json:"node"`
	Path string `json:"path"`
}

// dirKey names a directory, or a file, on a node: the tree's keys.
func dirKey(node, path string) string { return node + "\x00" + path }

func splitKey(key string) (node, path string) {
	node, path, _ = strings.Cut(key, "\x00")
	return node, path
}

// dirListing is what is known of a directory: its entries once read, and
// while it is read again, the ones from before. Stale says that it changed
// as it was read, so what comes may be from before, and is read again.
type dirListing struct {
	Entries []*protocol.DirEntry
	Err     string
	Loading bool
	Stale   bool
}

// fileItem is one row of the tree. A stub stands under a folder not yet
// read, so it shows a chevron, and says it is loading or why it failed.
type fileItem struct {
	Key, Node, Path, Name string
	Dir, Stub             bool
	Root                  bool // a project's folder, at the top of the tree
	Ignored               bool // left out of the repository, and shown dimmed
	Size                  int64
	Mod                   time.Time
}

// filePreview is the file shown under the tree.
type filePreview struct {
	fileItem
	File    *protocol.File
	Img     *ggfx.Image       // a static image file, decoded; its bytes are not kept
	Anim    *widget.Animation // an animated GIF/APNG/WebP file, streamed
	Media   mdview.Image      // a decoded SVG file (static or animated)
	Err     string
	Loading bool
}

// same reports whether two previews show the same, telling images apart by
// identity rather than by their pixels.
func (p filePreview) same(o filePreview) bool {
	if p.Img != o.Img || p.Anim != o.Anim ||
		p.Media.Img != o.Media.Img || p.Media.SVG != o.Media.SVG || p.Media.Anim != o.Media.Anim ||
		p.Media.Size != o.Media.Size || len(p.Media.Labels) != len(o.Media.Labels) {
		return false
	}
	p.Img, o.Img = nil, nil
	p.Anim, o.Anim = nil, nil
	p.Media, o.Media = mdview.Image{}, mdview.Image{}
	return deepEqual(p, o)
}

// isImage reports whether a file's name says it is an image the preview
// decodes.
func isImage(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
		return true
	}
	return false
}

// decodedImage is an image file as read, and decoded off the window's
// goroutine: a static picture, a raster animation, or an SVG drawn.
type decodedImage struct {
	File  *protocol.File
	Img   image.Image
	Anim  *widget.Animation
	Drawn *svgdraw.Picture // an SVG's; nil for none, or one that cannot be drawn
	Shown ggui.Size        // the size Img had as read, when it was shrunk to it
}

// svgDrawOptions returns the active color-scheme and root currentColor options
// for rasterizing SVGs in m's theme. Calling this inside a reactive view
// subscribes the caller to theme changes.
func (m *model) svgDrawOptions() svgdraw.Options {
	if m == nil {
		return svgdraw.Options{}
	}
	pal := m.themePalette()
	return svgdraw.Options{Dark: pal.Dark, CurrentColor: pal.Fg}
}

func svgThemeKey(opts svgdraw.Options) string {
	var r, g, b, a uint8
	if opts.CurrentColor != nil {
		c := color.NRGBAModel.Convert(opts.CurrentColor).(color.NRGBA)
		r, g, b, a = c.R, c.G, c.B, c.A
	}
	return fmt.Sprintf("%t:%02x%02x%02x%02x", opts.Dark, r, g, b, a)
}

// looksLikeSVG reports whether raw response bytes begin with an SVG document
// (including XML declarations or comments preceding <svg), for extensionless
// endpoints such as badge and diagram URLs.
func looksLikeSVG(data []byte) bool {
	head := bytes.TrimSpace(data)
	if len(head) > 1024 {
		head = head[:1024]
	}
	low := bytes.ToLower(head)
	if bytes.HasPrefix(low, []byte("<svg")) {
		return true
	}
	return (bytes.HasPrefix(low, []byte("<?xml")) || bytes.HasPrefix(low, []byte("<!--")) || bytes.HasPrefix(low, []byte("<!doctype"))) &&
		bytes.Contains(low, []byte("<svg"))
}

// drawnSVG is an SVG read as f, drawn, as it is read: off the window's
// goroutine, which only wraps its pixels.
func drawnSVG(f *protocol.File, data []byte, opts svgdraw.Options) decodedImage {
	d := decodedImage{File: f}
	if p, ok := svgdraw.DrawWithOptions(data, opts); ok {
		d.Drawn = &p
	}
	return d
}

// fetch makes a daemon call off the window's goroutine and hands done its
// result back on it.
func fetch[T any](m *model, timeout time.Duration, call func(context.Context, *client.Client) (T, error), done func(T, error)) {
	offUI(m, timeout, func(ctx context.Context) (v T, err error) {
		c, err := m.link.client(ctx)
		if err != nil {
			return v, err
		}
		return call(ctx, c)
	}, done)
}

// offUI is fetch for a call that may do without the daemon.
func offUI[T any](m *model, timeout time.Duration, call func(context.Context) (T, error), done func(T, error)) {
	post := m.post
	if post == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		v, err := call(ctx)
		post(func() { done(v, err) })
	}()
}

// remoteID is the node a request names: "" for the daemon the window talks
// through, which serves its own node.
func (m *model) remoteID(node string) string { return m.sessions.remoteID(node) }

func sameRealOrClean(a, b string, local bool) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	if !local {
		return false
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

func pathWithin(target, base string, local bool) bool {
	if pathscope.Within(target, base) {
		return true
	}
	if !local {
		return false
	}
	rt, errT := filepath.EvalSymlinks(target)
	rb, errB := filepath.EvalSymlinks(base)
	return errT == nil && errB == nil && pathscope.Within(rt, rb)
}

// nestedWorkTreeRoot returns dir's git work tree root when dir sits inside a
// linked work tree nested beneath container (such as <repo>/.claude/worktrees/x),
// or "" when dir is a plain subfolder of container or not a local git work tree.
func nestedWorkTreeRoot(dir, container string) string {
	if dir == "" || container == "" || sameRealOrClean(dir, container, true) {
		return ""
	}
	wt := gitops.WorkTreeRoot(dir)
	if wt == "" || sameRealOrClean(wt, container, true) || !pathWithin(wt, container, true) {
		return ""
	}
	return wt
}

// sessionProjectRoot is the project folder a session's panels browse: the
// repository's main work tree when the session runs inside a subfolder of it,
// else its own working directory (such as a standalone folder or a linked git
// worktree, whether external or nested inside the main repository).
func sessionProjectRoot(s *protocol.SessionInfo) string {
	return sessionProjectRootFor(s, true)
}

func (m *model) sessionRoot(s *protocol.SessionInfo) string {
	return sessionProjectRootFor(s, m.remoteID(s.GetNodeId()) == "")
}

func sessionProjectRootFor(s *protocol.SessionInfo, local bool) string {
	if wt := s.GetWorktree().GetPath(); wt != "" {
		return wt
	}
	dir, repo := s.GetProject(), s.GetRepo()
	if repo != "" && !sameRealOrClean(dir, repo, local) && pathWithin(dir, repo, local) {
		if local {
			if wt := nestedWorkTreeRoot(dir, repo); wt != "" {
				return wt
			}
		}
		return repo
	}
	return dir
}

// filesRoot is the selected session's project, or the one the selected
// file or diff was opened from. If no session is selected or the selected
// session is from another project, it falls back to the sidebar's selected
// project/sub-project.
func (m *model) filesRoot() fileRoot {
	return m.filesRootIn(nil)
}

// filesRootIn resolves the active folder for sw (or the main window when sw ==
// nil): an open doc/diff/plugin/web tab's root, else the active session's root
// (when compatible with the active sidebar scope), else the selected sidebar
// project/folder, else the active session's root.
func (m *model) filesRootIn(sw *spaceWindowState) fileRoot {
	wc := m.activeWorkspaceContext(sw)
	sel := wc.tabID
	switch tabKindOf(sel) {
	case tabKindDoc:
		return signal.Get(m.layout.Docs)[sel].Root
	case tabKindDiff:
		return signal.Get(m.layout.Diffs)[sel].Root
	case tabKindPlugin:
		if r := signal.Get(m.layout.PluginTabs)[sel].Root; r.Path != "" {
			return r
		}
	case tabKindWeb:
		if r := signal.Get(m.layout.WebTabs)[sel].Root; r.Path != "" {
			return r
		}
	}
	sessions := m.sessions.list()
	if s, ok := sessionIn(sessions, sel); ok {
		if !wc.scopedHere || wc.curScope.holds(m.listedScope(wc.spaces.Projects, s)) {
			return fileRoot{Node: s.GetNodeId(), Path: m.sessionRoot(s)}
		}
	}
	if wc.scopedHere {
		if node, dir, ok := m.scopeKeyLocation(wc.curScope, wc.spaces); ok && dir != "" {
			return fileRoot{Node: node, Path: dir}
		}
	}
	if s, ok := sessionIn(sessions, sel); ok {
		return fileRoot{Node: s.GetNodeId(), Path: m.sessionRoot(s)}
	}
	return fileRoot{}
}

// loadDir reads a directory unless it has been, or always when force is
// set, keeping what was read before on show until the new entries come. A
// read out when force is set may be of what was there before: another
// follows it.
func (m *model) loadDir(node, path string, force bool) {
	key := dirKey(node, path)
	dirs := signal.Peek(m.files.Dirs)
	l, ok := dirs[key]
	if ok && !force || l.Stale {
		return
	}
	reading := l.Loading
	l.Loading, l.Stale = true, reading
	next := maps.Clone(dirs)
	next[key] = l
	signal.Set(m.files.Dirs, next)
	if reading {
		return
	}

	req := &protocol.ListDir{NodeId: m.remoteID(node), Path: path}
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Dir, error) {
		return c.ListDir(ctx, req)
	}, func(dir *protocol.Dir, err error) {
		next := maps.Clone(signal.Peek(m.files.Dirs))
		stale := next[key].Stale
		if err != nil {
			next[key] = dirListing{Err: err.Error()}
		} else {
			next[key] = dirListing{Entries: dir.GetEntries()}
		}
		signal.Set(m.files.Dirs, next)
		if stale {
			m.loadDir(node, path, true)
		}
	})
}

// pruneDirs lets go of the listings of folders nothing shows, as the
// window would otherwise keep every folder it ever listed: it keeps those
// in the project shown and those open in the Files tab, which show again
// with their project, and every folder of a node a file browser or the
// folder picker is open on, as either goes anywhere there. A folder let
// go of is read again when it is opened.
func (m *model) pruneDirs() {
	roots := slices.Clone(signal.Peek(m.Roots).Roots)
	for _, sw := range m.layout.spaceWindows {
		if sw != nil {
			roots = append(roots, signal.Untrack(func() panelRoots { return m.panelRootsIn(sw) }).Roots...)
		}
	}
	open := signal.Peek(m.files.Open)
	picking := signal.Peek(m.Pick.On)
	dirs := signal.Peek(m.files.Dirs)
	keep := func(key string, l dirListing) bool {
		node, p := splitKey(key)
		return l.Loading || open[key] || m.files.browsing[node] > 0 || picking && node == m.Pick.Node ||
			slices.ContainsFunc(roots, func(r panelRoot) bool { return r.Node == node && pathscope.Within(p, r.Path) })
	}
	var next map[string]dirListing
	for key, l := range dirs {
		if keep(key, l) {
			continue
		}
		if next == nil {
			next = maps.Clone(dirs)
		}
		delete(next, key)
	}
	if next != nil {
		signal.Set(m.files.Dirs, next)
	}
}

// refreshFilesIn reads the project again, every folder of it shown, and
// every folder open in them.
func (m *model) refreshFilesIn(sw *spaceWindowState) {
	for _, g := range signal.Peek(m.diffChanges.FileGroups) {
		m.loadDiffChanges(g, true)
	}
	open := signal.Peek(m.files.Open)
	var roots []panelRoot
	if sw == nil {
		roots = signal.Peek(m.Roots).Roots
	} else {
		roots = signal.Untrack(func() panelRoots { return m.panelRootsIn(sw) }).Roots
	}
	for _, r := range roots {
		m.reloadOpen(r.Node, r.Path, open)
	}
	pv := m.previewStateIn(sw)
	if p := signal.Peek(pv); p.Key != "" {
		m.openPreviewIn(sw, p.fileItem)
	}
}

// reloadOpen reads the folder dir of node again, and every folder open in
// it, by the keys of open.
func (m *model) reloadOpen(node, dir string, open map[string]bool) {
	m.loadDir(node, dir, true)
	for key, o := range open {
		if n, p := splitKey(key); o && n == node && pathscope.Within(p, dir) {
			m.loadDir(n, p, true)
		}
	}
}

// children are the rows under a folder: its entries once read, else a stub.
// Dotfiles are left out unless the settings show them.
func (m *model) children(it fileItem) []fileItem {
	if !it.Dir || it.Stub {
		return nil
	}
	l, ok := signal.Get(m.files.Dirs)[it.Key]
	switch {
	case l.Err != "":
		return []fileItem{{Key: it.Key + "\x00stub", Name: l.Err, Stub: true}}
	case !ok || (l.Loading && l.Entries == nil):
		return []fileItem{{Key: it.Key + "\x00stub", Name: T("Loading…"), Stub: true}}
	}
	hidden := signal.Get(m.Prefs).ShowHidden
	items := make([]fileItem, 0, len(l.Entries))
	for _, e := range l.Entries {
		if !hidden && strings.HasPrefix(e.GetName(), ".") {
			continue
		}
		path := joinPath(it.Path, e.GetName())
		items = append(items, fileItem{Key: dirKey(it.Node, path), Node: it.Node, Path: path, Name: e.GetName(), Dir: e.GetDir(), Ignored: e.GetIgnored(),
			Size: e.GetSize(), Mod: protocol.TimeOf(e.GetModTime())})
	}
	return items
}

// joinPath joins a name onto a directory of the node it is on, which may
// not share this machine's separator.
func joinPath(dir, name string) string {
	return pathscope.JoinRemote(dir, name)
}

// resolvePath is rel from dir on a node, cleaned, or rel itself when it is
// absolute there. A Windows node's paths, by their separator, resolve the
// same on whatever this machine is: a link in them may be written with
// either.
func resolvePath(dir, rel string) string {
	if strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) {
		return rel
	}
	if pathSep(dir) != `\` {
		return path.Join(dir, rel)
	}
	rel = strings.ReplaceAll(rel, `\`, "/")
	if strings.HasPrefix(rel, "/") || winDrive(rel) {
		return strings.ReplaceAll(rel, "/", `\`) // absolute on the node
	}
	slashed := strings.ReplaceAll(dir, `\`, "/")
	unc := strings.HasPrefix(slashed, "//") // \\server\share, which Join would fold
	joined := path.Join(slashed, rel)
	if unc {
		joined = "/" + joined
	}
	return strings.ReplaceAll(joined, "/", `\`)
}

// winDrive reports whether p starts with a Windows drive, as C: does.
func winDrive(p string) bool {
	return len(p) >= 2 && p[1] == ':' && ('a' <= p[0]|0x20 && p[0]|0x20 <= 'z')
}

// openItem opens a file in what shows it: an image in the Files tab's
// preview, which it brings out, any other file in a tab, at line when it
// is not 0.
func (m *model) openItem(it fileItem, line int) {
	switch {
	case isImage(it.Name):
		m.revealBlock(filesTab)
		m.openPreview(it)
	case line > 0:
		m.openFileAt(it, line)
	default:
		m.openFile(it)
	}
}

// pathSep is the separator of a path on a node: a backslash for a
// Windows path, which has no slashes.
func pathSep(p string) string {
	if strings.Contains(p, `\`) && !strings.Contains(p, "/") {
		return `\`
	}
	return "/"
}

// baseName is a path's last element, by either separator.
func baseName(p string) string { return path.Base(strings.ReplaceAll(p, `\`, "/")) }

// toggleHidden shows or hides dotfiles in the Files tab.
func (m *model) toggleHidden() {
	signal.Update(m.Prefs, func(p prefs) prefs { p.ShowHidden = !p.ShowHidden; return p })
}

// toggleDir opens a closed folder, reading it, and closes an open one.
func (m *model) toggleDir(it fileItem) {
	open := maps.Clone(signal.Peek(m.files.Open))
	open[it.Key] = !open[it.Key]
	if open[it.Key] {
		m.loadDir(it.Node, it.Path, false)
	}
	signal.Set(m.files.Open, open)
}

// maxLocalImage caps an image file read from this machine's disk, whose
// pixels are bounded apart as it is decoded.
const maxLocalImage = 64 << 20

// readLocalImage reads the image file at path on this machine, whatever its
// size was said to be: none for one over maxLocalImage.
func readLocalImage(path string) ([]byte, error) {
	// Before it is opened, which waits on a pipe for a writer.
	if info, err := os.Stat(path); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	} else if info.Size() > maxLocalImage {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	} else if info.Size() > maxLocalImage {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLocalImage+1))
	if err != nil || len(data) > maxLocalImage {
		return nil, err
	}
	return data, nil
}

// maxImageHeader bounds how much of a local image file localImageSize reads
// while looking for its dimensions, so metadata-heavy files cannot keep a
// header probe scanning indefinitely.
const maxImageHeader = 1 << 20

// localImageSize is the size of the image file at path on this machine, read
// from its start alone. Files larger than maxLocalImage, non-regular files,
// or headers exceeding svgdraw.ImagePixels are rejected so placeholders match
// what fetchImage will actually decode.
func localImageSize(path string) (ggui.Size, error) {
	// Before it is opened, which waits on a pipe for a writer.
	if info, err := os.Stat(path); err != nil {
		return ggui.Size{}, err
	} else if !info.Mode().IsRegular() {
		return ggui.Size{}, errors.New("not a regular file")
	} else if info.Size() > maxLocalImage {
		return ggui.Size{}, errors.New("image file too large")
	}
	f, err := os.Open(path)
	if err != nil {
		return ggui.Size{}, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil {
		return ggui.Size{}, err
	} else if !info.Mode().IsRegular() {
		return ggui.Size{}, errors.New("not a regular file")
	} else if info.Size() > maxLocalImage {
		return ggui.Size{}, errors.New("image file too large")
	}
	cfg, _, err := image.DecodeConfig(io.LimitReader(f, maxImageHeader))
	if err != nil {
		return ggui.Size{}, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return ggui.Size{}, errors.New("invalid image dimensions")
	}
	if int64(cfg.Width)*int64(cfg.Height) > svgdraw.ImagePixels {
		return ggui.Size{}, errors.New("image dimensions exceed limit")
	}
	return ggui.Sz(float64(cfg.Width), float64(cfg.Height)), nil
}

// fetchImage reads an image file from its node and decodes it, off the
// window's goroutine, shrunk to fit box (none for an empty one). One too
// large to send is read from the disk when it is on this machine, as a
// screenshot of a 4K display is, and comes without an image from another.
// Read so, an animation shows its first frame alone, as all of them would
// take many times the file's size, and an SVG is not drawn.
func fetchImage(m *model, node, path string, box ggui.Size, done func(decodedImage, error)) {
	svgOpts := m.svgDrawOptions()
	here := m.onThisMachine(node)
	req := &protocol.ReadFile{NodeId: m.remoteID(node), Path: path, Image: true}
	fetch(m, 30*time.Second, func(ctx context.Context, c *client.Client) (decodedImage, error) {
		f, err := c.ReadFile(ctx, req)
		if err == nil && here && f.GetTruncated() && !isSVG(path) {
			data, err := readLocalImage(path)
			if err != nil || data == nil {
				return decodedImage{File: f}, err
			}
			f.Truncated = false
			still, err := widget.DecodeFirstFrame(data, svgdraw.ImagePixels)
			return shrinkImage(decodedImage{File: f, Img: still}, box), err
		}
		if err != nil || f.GetData() == nil {
			return decodedImage{File: f}, err
		}
		data := f.GetData()
		f.Data = nil
		d, err := decodeImage(data, box, isSVG(path), svgOpts)
		d.File = f
		return shrinkImage(d, box), err
	}, done)
}

// decodeImage decodes an image read (including streaming animated GIF, APNG,
// and WebP), or draws it for an SVG; one larger than an image is shown at is
// refused before its pixels are made.
func decodeImage(data []byte, _ ggui.Size, svg bool, svgOpts svgdraw.Options) (decodedImage, error) {
	if svg {
		return drawnSVG(nil, data, svgOpts), nil
	}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > int64(svgdraw.ImagePixels) {
			return decodedImage{}, errors.New("image too large")
		}
	}
	img, err := widget.DecodeFrames(data)
	if err != nil {
		return decodedImage{}, err
	}
	if anim, ok := img.(*widget.Animation); ok {
		return decodedImage{Anim: anim}, nil
	}
	return decodedImage{Img: img}, nil
}

func (m *model) previewStateIn(sw *spaceWindowState) *ggui.StateValue[filePreview] {
	if sw != nil {
		return sw.filePreviewState()
	}
	return m.files.Preview
}

func (m *model) clearFilePreview(sw *spaceWindowState, key string) {
	if p := signal.Peek(m.files.Preview); p.Key == key {
		signal.Set(m.files.Preview, filePreview{})
	}
	if sw != nil && sw.filePreview != nil {
		if p := signal.Peek(sw.filePreview); p.Key == key {
			signal.Set(sw.filePreview, filePreview{})
		}
	}
}

func (m *model) shownRootsIn(sw *spaceWindowState) ggui.Readable[panelRoots] {
	if sw == nil {
		return m.Roots
	}
	return ggui.Derived(func(read ggui.Read) panelRoots { return m.panelRootsIn(sw) }).WithEqual(deepEqual)
}

// openPreview reads an image into the preview under the tree; any other
// file opens in a tab.
func (m *model) openPreview(it fileItem) {
	m.openPreviewIn(nil, it)
}

func (m *model) openPreviewIn(sw *spaceWindowState, it fileItem) {
	pv := m.previewStateIn(sw)
	signal.Set(pv, filePreview{fileItem: it, Loading: true})
	fetchImage(m, it.Node, it.Path, ggui.Size{}, func(d decodedImage, err error) {
		if signal.Peek(pv).Key != it.Key {
			return // another file was chosen meanwhile
		}
		p := filePreview{fileItem: it, File: d.File}
		switch {
		case err != nil:
			p.Err = err.Error()
		case d.Anim != nil:
			p.Anim = d.Anim
		case d.Drawn != nil:
			p.Media = mdview.ImageOf(nil, d.Drawn)
		case d.Img != nil:
			if b := d.Img.Bounds(); b.Dx() > 512 || b.Dy() > 512 {
				p.Img = ggfx.NewImageFromImageWithOptions(d.Img, &ggfx.NewImageFromImageOptions{Unmanaged: true})
			} else {
				p.Img = ggfx.NewImageFromImage(d.Img)
			}
		}
		signal.Set(pv, p)
	})
}

// insertPath types a path, relative to the project, into a session's
// composer draft. With no session named, it goes to the chat in view.
func (m *model) insertPath(id, path string) {
	m.insertPathIn(nil, id, path)
}

func (m *model) insertPathIn(sw *spaceWindowState, id, path string) {
	if id == "" {
		id = m.chatTargetIn(sw)
	}
	if id == "" {
		return
	}
	root := signal.Untrack(func() fileRoot { return m.filesRootIn(sw) })
	rel := path
	if r := subfolder(path, root.Path); r != "" {
		rel = r
	}
	text := m.composerDraft(id)
	if text != "" && !strings.HasSuffix(text, " ") {
		text += " "
	}
	m.setComposerDraft(id, text+rel+" ") // to write on after it
}

// Panel -------------------------------------------------------------------------

func filesPanel(m *model) ggui.Widget {
	return filesPanelBody(m, true)
}

func filesPanelView(m *model, at blockPlace) blockView {
	sw := at.SpaceWindow
	shown := m.shownRootsIn(sw)
	hasRoots := ggui.Map(shown, func(p panelRoots) bool { return len(p.Roots) > 0 })
	tools := ggui.Reactive(func() ggui.Widget {
		p := signal.Get(shown)
		solo := at.isSolo()
		return signal.Untrack(func() ggui.Widget {
			if len(p.Roots) == 0 {
				return widget.EmptyBox()
			}
			return filesHeaderRowIn(m, sw, p, !solo)
		})
	})
	return blockView{
		Body:     filesPanelBodyIn(m, sw, false),
		Tools:    tools,
		hasTools: hasRoots,
	}
}

func filesHeaderRowIn(m *model, sw *spaceWindowState, p panelRoots, showIcon bool) ggui.Widget {
	r := p.own()
	name, where := projectName(r.Path), prettyPath(r.Path)
	if p.multi() {
		name, where = p.Name, Tf("%d folders", len(p.Roots))
	}
	items := make([]ggui.Widget, 0, 3)
	if showIcon {
		items = append(items, icon("folder-open").Size(15))
	}
	items = append(items,
		widget.Expanded(widget.Row(
			widget.Text(name).Size(13).Weight(ggui.WeightMedium).NoWrap(),
			widget.Expanded(widget.Text(where).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()),
		).Gap(8).Align(widget.AlignBaseline)),
		widget.Row(
			hiddenFilesToggle(m),
			newInRootIn(m, sw, r),
			iconButton("refresh-cw", T("Refresh"), func() { m.refreshFilesIn(sw) }),
		).Gap(2),
	)
	return widget.Row(items...).Gap(8).Align(widget.AlignCenter)
}

func filesPanelBody(m *model, withHeader bool) ggui.Widget {
	return filesPanelBodyIn(m, nil, withHeader)
}

func filesPanelBodyIn(m *model, sw *spaceWindowState, withHeader bool) ggui.Widget {
	shown := m.shownRootsIn(sw)
	preview := m.previewStateIn(sw)
	// The project is read when it is shown, and a new one clears the
	// preview of the last. Of a project of several folders, the session's
	// own opens at first, and those left open are read.
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		p := read.Get(shown)
		if len(p.Roots) == 0 {
			return nil
		}
		open := signal.Peek(m.files.Open)
		own := p.own()
		if _, seen := open[dirKey(own.Node, own.Path)]; p.multi() && !seen {
			open = maps.Clone(open)
			open[dirKey(own.Node, own.Path)] = true
			signal.Set(m.files.Open, open)
		}
		m.pruneDirs()
		for _, r := range p.Roots {
			if !p.multi() || open[dirKey(r.Node, r.Path)] {
				m.loadDir(r.Node, r.Path, false)
			}
		}
		if pv := signal.Peek(preview); pv.Key != "" && !slices.ContainsFunc(p.Roots, func(r panelRoot) bool {
			return pv.Node == r.Node && strings.HasPrefix(pv.Path, r.Path)
		}) {
			signal.Set(preview, filePreview{})
		}
		return nil
	})
	return ggui.View(shown, func(p panelRoots) ggui.Widget {
		if len(p.Roots) == 0 {
			return widget.Box(muted(widget.Text(T("Open a session to browse its project.")).Size(13))).Pad(16)
		}
		return filesViewIn(m, sw, p, withHeader)
	})
}

// rootItems are the rows at the top of the tree: the folder's entries, or
// of a project of several folders, each folder.
func (m *model) rootItems(p panelRoots) []fileItem {
	if !p.multi() {
		r := p.Roots[0]
		return m.children(fileItem{Key: dirKey(r.Node, r.Path), Node: r.Node, Path: r.Path, Dir: true})
	}
	items := make([]fileItem, len(p.Roots))
	for i, r := range p.Roots {
		items[i] = fileItem{Key: dirKey(r.Node, r.Path), Node: r.Node, Path: r.Path, Name: r.Label, Dir: true, Root: true}
	}
	return items
}

func filesView(m *model, p panelRoots, withHeader bool) ggui.Widget {
	return filesViewIn(m, nil, p, withHeader)
}

func filesViewIn(m *model, sw *spaceWindowState, p panelRoots, withHeader bool) ggui.Widget {
	r := p.own()
	owner := ""
	if sw != nil {
		owner = sw.spaceID
	}
	preview := m.previewStateIn(sw)
	askFn := func(op string, it fileItem) { m.askFileIn(owner, op, it) }
	roots := ggui.Derived(func(read ggui.Read) []fileItem { return m.rootItems(p) })
	// A folder of the project inside another is shown at the top, and not
	// again in the one it is in: the tree keys a folder by where it is.
	tops := map[string]bool{}
	if p.multi() {
		for _, r := range p.Roots {
			tops[dirKey(r.Node, r.Path)] = true
		}
	}
	children := func(it fileItem) []fileItem {
		kids := m.children(it)
		if len(tops) == 0 {
			return kids
		}
		return slices.DeleteFunc(kids, func(k fileItem) bool { return tops[k.Key] })
	}
	marks := ggui.Derived(func(read ggui.Read) map[string]string {
		return m.fileGitMarks(read.Get(m.diffChanges.FileGroups), read.Get(m.diffChanges.Groups))
	}).WithEqual(maps.Equal)
	const rowH = 26.0
	hits := &fileTreeHits{rowH: rowH}
	tree := ui.Tree(roots, func(it fileItem) string { return it.Key }, children,
		func(item ggui.Readable[fileItem]) ggui.Widget {
			it := signal.Peek(item)
			if it.Stub {
				return muted(widget.Text(it.Name).Size(12.5).NoWrap().Ellipsis())
			}
			status := ggui.Map(marks, func(index map[string]string) string { return index[it.Key] })
			var row ggui.Widget = ggui.View(status, func(change string) ggui.Widget {
				return fileTreeLabel(m, it, change)
			})
			if it.Dir {
				if m.onThisMachine(it.Node) {
					row = litDrop(row, func(d pathDrag) { m.dropInto(d, it) }, func(paths []string) {
						m.copyInto(it.Node, it.Path, filterLocalDropPaths(paths, it.Path))
					})
				} else {
					row = folderDrop(m, row, it)
				}
			}
			// Local-node rows promote at the drag threshold into a native OS
			// outbound file drag so they can be dragged out to Finder/Explorer
			// as well as dropped onto in-app targets (composer, terminal,
			// folders). Remote-node rows carry an in-app pathDrag because their
			// paths do not exist on this machine's disk.
			drag := fileRowDrag(m, row, it)
			return hits.wrapRow(drag, it)
		}).
		RowName(func(it fileItem) string { return it.Name }).
		// A folder says it is open by its icon, and opens on a press.
		RowHeight(rowH).Height(fileTreeVirtualHeight).Indent(14).Chevrons(false).
		BindExpanded(m.files.Open).
		OnToggle(func(it fileItem, open bool) {
			if open {
				m.loadDir(it.Node, it.Path, false)
			}
		}).
		BindSelected(m.files.Sel).
		OnSelect(func(it fileItem) {
			switch {
			case it.Stub:
			case it.Dir:
				m.toggleDir(it)
			case isImage(it.Name):
				m.openPreviewIn(sw, it)
			default:
				m.previewFileIn(sw, it)
			}
		}).
		Name(T("Files"))

	note := reveal(ggui.Map(m.files.Note, func(s string) bool { return s != "" }), func() ggui.Widget {
		return widget.Box(widget.Row(
			widget.Expanded(widget.TextOf(m.files.Note).Size(12).Color(skin.DotDown)),
			iconButton("x", T("Dismiss"), func() { signal.Set(m.files.Note, "") }),
		).Gap(6)).Pad(4, 6, 4, 12)
	})
	hasPreview := ggui.Map(preview, func(p filePreview) bool { return p.Key != "" })
	// Files dropped below the folders go into the project, from the
	// desktop and from the tab; a right click there makes or pastes there.
	root := dirItem(r.Node, r.Path)
	var list ggui.Widget = widget.Pointer(widget.Padding(hits.wrapTree(tree), 4, 4)).OnDrop(func(ev ggui.DropEvent) {
		paths := ev.Paths()
		if m.onThisMachine(r.Node) {
			paths = filterLocalDropPaths(paths, r.Path)
		}
		m.copyInto(r.Node, r.Path, paths)
	})
	list = widget.DropZone(list, func(d widget.Dropped[pathDrag]) { m.dropInto(d.Value, root) })
	list = ui.ContextMenuAt(hits.wrapScope(list), func(localAt ggui.Point) []ui.MenuEntry {
		if it, ok := hits.rowAt(localAt); ok {
			return fileMenuItemsIn(m, sw, it)
		}
		return append(folderItems(m, root, askFn), ui.MenuSeparator(), ui.MenuItem(T("Refresh"), func(ggui.UI) { m.refreshFilesIn(sw) }))
	}).Name(T("File actions"))
	if !withHeader {
		split := ggui.State(0.55)
		content := ggui.If(hasPreview, func() ggui.Widget {
			return ui.Resizable(split, list, previewPaneIn(m, sw)).Vertical().MinSizes(80, 80).Hairline().Name(T("Preview divider"))
		}).Else(func() ggui.Widget { return list })
		return widget.Column(note, widget.Expanded(content)).Stretch()
	}
	header := widget.Column(
		widget.Box(filesHeaderRowIn(m, sw, p, true)).BindHeight(m.tabBarHeightVal()).Pad(0, 6, 0, 12),
		note,
	).Stretch()
	return treeOverPane(header, list,
		hasPreview, 0.55, func() ggui.Widget { return previewPaneIn(m, sw) }, T("Preview divider"))
}

// fileRowDrag wraps a file-tree row as a drag source. Local-node rows pass a
// ggui.FileDrag value so widget.DragSource promotes past the drag threshold
// directly into a native OS outbound file drag (Window.StartFileDrag /
// ggui.StartFileDrag). Remote-node rows keep an in-app pathDrag because their
// paths are not on this machine's filesystem.
func fileRowDrag(m *model, row ggui.Widget, it fileItem) ggui.Widget {
	if m.onThisMachine(it.Node) && it.Path != "" {
		return widget.DragSource(row, ggui.FileDrag{Paths: []string{it.Path}})
	}
	return widget.DragSource(row, pathDrag{Node: it.Node, Path: it.Path, Dir: it.Dir})
}

// filterLocalDropPaths removes local paths that are destDir itself, already a
// direct child of destDir, or an ancestor of destDir so a local outbound file
// drag landing back on its own folder never duplicates or copies a directory
// into itself.
func filterLocalDropPaths(paths []string, destDir string) []string {
	if len(paths) == 0 || destDir == "" {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		if sameRealOrClean(p, destDir, true) ||
			sameRealOrClean(parentDir(p), destDir, true) ||
			pathWithin(destDir, p, true) {
			continue
		}
		out = append(out, p)
	}
	return out
}

func previewPane(m *model) ggui.Widget {
	return previewPaneIn(m, nil)
}

func previewPaneIn(m *model, sw *spaceWindowState) ggui.Widget {
	preview := m.previewStateIn(sw)
	owner := ""
	if sw != nil {
		owner = sw.spaceID
	}
	head := ggui.View(preview, func(p filePreview) ggui.Widget {
		path := p.Path
		info := ""
		switch {
		case p.Loading:
			info = T("Reading…")
		case p.Anim != nil:
			s := p.Anim.Size()
			info = fmt.Sprintf("%d × %d · %s", s.X, s.Y, byteSize(p.File.GetSize()))
		case p.Media.Ready():
			info = fmt.Sprintf("%.0f × %.0f · %s", p.Media.Size.W, p.Media.Size.H, byteSize(p.File.GetSize()))
		case p.Img != nil:
			b := p.Img.Bounds()
			info = fmt.Sprintf("%d × %d · %s", b.Dx(), b.Dy(), byteSize(p.File.GetSize()))
		case p.Err == "":
			info = byteSize(p.File.GetSize())
		}
		var enlarge ggui.Widget = widget.EmptyBox()
		if p.Anim != nil {
			enlarge = iconButton("maximize-2", T("Enlarge"), func() { m.showMediaIn(owner, p.Name, mdview.ImageOfAnim(p.Anim)) })
		} else if p.Media.Ready() {
			enlarge = iconButton("maximize-2", T("Enlarge"), func() { m.showMediaIn(owner, p.Name, p.Media) })
		} else if p.Img != nil {
			enlarge = iconButton("maximize-2", T("Enlarge"), func() { m.showImageIn(owner, p.Name, p.Img) })
		}
		return panelHeader(
			fileTypeIcon(p.Name, false, false).Size(14),
			widget.Expanded(widget.Row(
				widget.Box(widget.Text(p.Name).Size(12.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis()).MaxWidth(170),
				widget.Text(info).Size(11.5).Color(skin.ExtraMuted).NoWrap(),
			).Gap(8).Align(widget.AlignBaseline)),
			widget.Row(
				enlarge,
				iconButton("terminal", T("Insert path in the message"), func() { m.insertPathIn(sw, "", path) }),
				iconButton("copy", T("Copy path"), func() { ggui.CurrentClipboard().Write(path) }),
				iconButton("x", T("Close preview"), func() { signal.Set(preview, filePreview{}); signal.Set(m.files.Sel, "") }),
			).Gap(2),
		)
	})
	content := ggui.View(preview, func(p filePreview) ggui.Widget {
		var note string
		switch {
		case p.Loading:
			return widget.Center(ui.Spinner())
		case p.Err != "":
			note = p.Err
		case p.Anim != nil:
			img := widget.Pointer(widget.AnimatedImage(p.Anim).Alt(p.Name)).OnTap(func(ggui.UI) {
				m.showMediaIn(owner, p.Name, mdview.ImageOfAnim(p.Anim))
			})
			return widget.Padding(widget.Center(img), 12)
		case p.Media.Ready():
			img := widget.Pointer(mdview.FitMedia(p.Media, p.Name)).OnTap(func(ggui.UI) {
				m.showMediaIn(owner, p.Name, p.Media)
			})
			return widget.Padding(widget.Center(img), 12)
		case p.Img != nil:
			// Clicked, it shows as large as the window allows.
			img := widget.Pointer(widget.Image(p.Img).Alt(p.Name)).OnTap(func(ggui.UI) { m.showImageIn(owner, p.Name, p.Img) })
			return widget.Padding(widget.Center(img), 12)
		case p.File.GetTruncated():
			note = Tf("An image of %s, too large to show.", byteSize(p.File.GetSize()))
		default:
			note = T("Not an image this can show.")
		}
		return paneNote(note)
	})
	return lowerPane(head, content)
}

// panelHeader is a side panel's top line, as tall as the panes' tab bars
// so the line under it runs on from theirs.
func panelHeader(children ...ggui.Widget) ggui.Widget {
	return widget.Box(widget.Row(children...).Gap(8)).Height(tabBarHeight).Pad(0, 6, 0, 12)
}

// treeOverPane is a panel's header over its tree, and once open turns
// true, the pane the tree opens under it, at ratio of the height to start.
func treeOverPane(header, tree ggui.Widget, open ggui.Readable[bool], ratio float64, pane func() ggui.Widget, divider string) ggui.Widget {
	split := ggui.State(ratio)
	return widget.Column(
		header,
		hline(),
		widget.Expanded(ggui.If(open, func() ggui.Widget {
			return ui.Resizable(split, tree, pane()).Vertical().MinSizes(80, 80).Hairline().Name(divider)
		}).Else(func() ggui.Widget { return tree })),
	).Stretch()
}

// lowerPane frames the pane under a tree: its head line, then its content
// on the sunken surface.
func lowerPane(head, content ggui.Widget) ggui.Widget {
	return widget.Column(hline(), head, hline(), widget.Expanded(widget.Box(content).Fill(skin.Surface1))).Stretch()
}

// paneNote stands in a lower pane for content it has none of.
func paneNote(text string) ggui.Widget {
	return widget.Box(muted(widget.Text(text).Size(12.5))).Pad(12)
}

// byteSize writes a size as people read one.
func byteSize(n int64) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%d bytes", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	case n < 1<<30:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
}

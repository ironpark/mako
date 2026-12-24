package gui

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Files dropped on a session from the desktop are handed to it by path.
// A session on this machine reads the dropped file where it is; one on
// another node cannot, so the file is sent there first, in pieces, and the
// session is given the path of the copy its node keeps.

// stageChunk is how much of a file one piece carries, well inside a frame.
const stageChunk = 4 << 20

// stageTimeout bounds sending one file.
const stageTimeout = 5 * time.Minute

// onThisMachine reports whether node runs on the machine the window does,
// and so reads the same disk: the window's own daemon, whose socket is
// here.
func (m *model) onThisMachine(node string) bool { return m.sessions.onThisMachine(node) }

// handOver gives session id the files at paths on this machine: the paths
// themselves for a session here, or for one on another node, the paths of
// copies sent there. done gets them on the UI goroutine, those that could
// be sent, and a toast says what could not.
func (m *model) handOver(id string, paths []string, done func([]string)) {
	s, ok := m.session(id)
	if !ok || len(paths) == 0 {
		return
	}
	node := s.GetNodeId()
	m.keepScreenshots(paths, func(paths []string, _ bool) {
		if len(paths) == 0 {
			return
		}
		if m.onThisMachine(node) {
			done(paths)
			return
		}
		m.sendFiles(node, paths, func(sent []string, err error) {
			if err != nil {
				where := nodeName(m.sessions.peekNodes(), node)
				m.toaster.Push(ui.Toast(Tf("Could not send to %s", where), err.Error()).Destructive())
			}
			if len(sent) > 0 {
				done(sent)
			}
		})
	})
}

// sendFiles copies the files at paths on this machine to node, another one,
// under a toast. done gets the paths of the copies on the UI goroutine, and
// why any were not made.
func (m *model) sendFiles(node string, paths []string, done func(sent []string, err error)) {
	where, remote := nodeName(m.sessions.peekNodes(), node), m.remoteID(node)
	sending := m.toaster.Push(ui.Toast(Tf("Sending to %s…", where), filesLabel(paths)).Duration(0))
	go func() {
		var sent []string
		var failed error
		for _, p := range paths {
			copied, err := m.stage(remote, p)
			if err != nil {
				failed = errors.Join(failed, err)
				continue
			}
			sent = append(sent, copied)
		}
		m.post(func() {
			m.toaster.Dismiss(sending)
			done(sent, failed)
		})
	}()
}

// filesLabel names the files dropped: the one, or how many.
func filesLabel(paths []string) string {
	if len(paths) == 1 {
		return filepath.Base(paths[0])
	}
	return Tf("%d files", len(paths))
}

// stage sends the file at path to the node a request names remote, a piece
// at a time, and returns where the node keeps it. Off the UI goroutine.
func (m *model) stage(remote, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", errors.New(Tf("%s is a folder; only files can be sent", info.Name()))
	}
	ctx, cancel := context.WithTimeout(context.Background(), stageTimeout)
	defer cancel()
	c, err := m.link.client(ctx)
	if err != nil {
		return "", err
	}
	return stageFile(ctx, c, remote, info.Name(), f)
}

// stageFile sends what r holds to node as a staged file named name.
func stageFile(ctx context.Context, c *client.Client, node, name string, r io.Reader) (string, error) {
	var path string
	err := sendPieces(r, make([]byte, stageChunk), func(off int64, p []byte) error {
		st, err := c.StageFile(ctx, &protocol.StageFile{NodeId: node, Name: name, Path: path, Offset: off, Data: p})
		if err != nil {
			return nodeErrOf(err)
		}
		path = st.GetPath()
		return nil
	})
	return path, err
}

// sendPieces reads r into buf a piece at a time and hands send each piece
// with where it goes in the file, until r ends; an empty r is one empty
// piece, so the file is still made.
func sendPieces(r io.Reader, buf []byte, send func(off int64, p []byte) error) error {
	var off int64
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 || off == 0 {
			if serr := send(off, buf[:n]); serr != nil {
				return serr
			}
			off += int64(n)
		}
		switch {
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			return nil
		case err != nil:
			return err
		}
	}
}

// nodeErrOf is err as nodeErr words it, as an error.
func nodeErrOf(err error) error { return errors.New(nodeErr(err)) }

// Images pasted from the clipboard are files to an agent: one is written
// to a folder of the window's own, then handed over as a dropped file is.
// A day on, the next paste clears it away.

// clipboardFor is how long a pasted image is kept.
const clipboardFor = 24 * time.Hour

// clipboardDir is where pasted images are written on this machine.
func clipboardDir() string { return filepath.Join(os.TempDir(), "mako-clipboard") }

// clearClipboard makes the folder pasted and marked images are written to,
// and clears away from it those from before clipboardFor but for keep:
// files a draft still goes with.
func clearClipboard(keep []string) error {
	dir := clipboardDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	before := time.Now().Add(-clipboardFor)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if info, err := e.Info(); err != nil || !info.ModTime().Before(before) || slices.Contains(keep, path) {
			continue
		}
		switch {
		case strings.HasPrefix(e.Name(), pastedPrefix) && !e.IsDir():
			_ = os.Remove(path)
		case strings.HasPrefix(e.Name(), markedPrefix) && e.IsDir() &&
			!slices.ContainsFunc(keep, func(p string) bool { return filepath.Dir(p) == path }):
			_ = os.RemoveAll(path)
		}
	}
	return nil
}

// The names of what is written there start with these; nothing else in it
// is cleared away.
const (
	pastedPrefix = "clipboard-"
	markedPrefix = "marked-"
)

// saveImage writes png, an image pasted, to a file of its own and returns
// its path, clearing away those from before clipboardFor but for keep.
func saveImage(png []byte, keep []string) (string, error) {
	if err := clearClipboard(keep); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(clipboardDir(), pastedPrefix+time.Now().Format("20060102-150405-*.png"))
	if err != nil {
		return "", err
	}
	_, err = f.Write(png)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// screenshotDir is where macOS keeps a screenshot or recording while its
// thumbnail floats over the desktop. A file dragged from the thumbnail is in
// it: the window may read it, an agent may not, and macOS soon removes it.
func screenshotDir() string { return filepath.Join(os.TempDir(), "TemporaryItems") }

// isFloatingScreenshot reports whether path lies inside macOS's
// $TMPDIR/TemporaryItems folder, matching both the raw and symlink-resolved
// temp root (e.g. /var vs /private/var) even when the leaf has already gone
// or is itself a symlink.
func isFloatingScreenshot(path string) bool {
	clean := filepath.Clean(path)
	rawRoot := screenshotDir()
	if clean != rawRoot && pathscope.Within(clean, rawRoot) {
		return true
	}
	resolvedTemp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return false
	}
	resolvedRoot := filepath.Join(resolvedTemp, "TemporaryItems")
	if resolvedRoot != rawRoot && clean != resolvedRoot && pathscope.Within(clean, resolvedRoot) {
		return true
	}
	// Resolve symlinks on the parent directory (never the leaf itself, so a
	// symlink leaf inside TemporaryItems is still caught and rejected).
	resolvedPath := filepath.Join(resolveExistingAncestor(filepath.Dir(clean)), filepath.Base(clean))
	return resolvedPath != resolvedRoot && pathscope.Within(resolvedPath, resolvedRoot)
}

// resolveExistingAncestor resolves symlinks on the longest existing prefix of
// path, preserving any trailing non-existent components.
func resolveExistingAncestor(path string) string {
	cur := filepath.Clean(path)
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Join(parts...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(path)
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
}

// cleanCopyExt returns filepath.Ext(path) without '*' so os.CreateTemp never
// treats part of the extension as its random wildcard.
func cleanCopyExt(path string) string {
	ext := filepath.Ext(path)
	if strings.Contains(ext, "*") {
		ext = strings.ReplaceAll(ext, "*", "")
	}
	if ext == "." {
		return ""
	}
	return ext
}

// openScreenshotSource opens a regular file dropped from TemporaryItems on the
// UI goroutine so the open file descriptor survives macOS unlinking the
// thumbnail capture before the background copy finishes. Directories are left
// alone (isDir=true); symlinks and special files are rejected.
func openScreenshotSource(path string) (src *os.File, isDir bool, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, false, err
	}
	if info.IsDir() {
		return nil, true, nil
	}
	if !info.Mode().IsRegular() {
		return nil, false, errors.New("not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	if fi, err := f.Stat(); err != nil {
		_ = f.Close()
		return nil, false, err
	} else if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, false, errors.New("not a regular file")
	}
	return f, false, nil
}

// keepScreenshots replaces files dropped from floating screenshot thumbnails
// with copies an agent can read, preserving order. Each source is opened
// synchronously so it survives macOS unlinking the original, while copying
// runs off the UI goroutine. Ordinary paths take a synchronous fast path.
func (m *model) keepScreenshots(paths []string, done func(kept []string, failed bool)) {
	type pendingCopy struct {
		slot int
		src  *os.File
		ext  string
	}
	slots := make([]string, len(paths))
	var pending []pendingCopy
	failed := false
	for i, p := range paths {
		if !isFloatingScreenshot(p) {
			slots[i] = p
			continue
		}
		src, isDir, err := openScreenshotSource(p)
		if isDir {
			slots[i] = p
			continue
		}
		if err != nil {
			failed = true
			m.toaster.Push(ui.Toast(T("Could not copy the file"), err.Error()).Destructive())
			continue
		}
		pending = append(pending, pendingCopy{slot: i, src: src, ext: cleanCopyExt(p)})
	}
	if len(pending) == 0 {
		var kept []string
		for _, p := range slots {
			if p != "" {
				kept = append(kept, p)
			}
		}
		done(kept, failed)
		return
	}
	keep := m.sessions.attachedFiles()
	go func() {
		defer func() {
			for _, item := range pending {
				_ = item.src.Close()
			}
		}()
		var copyErrs []error
		if err := clearClipboard(keep); err != nil {
			copyErrs = append(copyErrs, err)
		} else {
			for _, item := range pending {
				held, err := copyOpenFileToClipboardDir(item.src, item.ext)
				if err != nil {
					copyErrs = append(copyErrs, err)
					continue
				}
				slots[item.slot] = held
			}
		}
		kept := make([]string, 0, len(slots))
		for _, p := range slots {
			if p != "" {
				kept = append(kept, p)
			}
		}
		m.post(func() {
			for _, err := range copyErrs {
				m.toaster.Push(ui.Toast(T("Could not copy the file"), err.Error()).Destructive())
			}
			done(kept, failed || len(copyErrs) > 0)
		})
	}()
}

// copyOpenFileToClipboardDir streams an already-opened screenshot/recording
// into clipboardDir with ext preserved and returns the copy's path.
func copyOpenFileToClipboardDir(src *os.File, ext string) (string, error) {
	dst, err := os.CreateTemp(clipboardDir(), pastedPrefix+time.Now().Format("20060102-150405-*")+ext)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(dst, src)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(dst.Name())
		return "", err
	}
	return dst.Name(), nil
}

// pasteImage hands session id png, an image pasted, as a file, and gives
// done its path there.
func (m *model) pasteImage(id string, png []byte, done func([]string)) {
	m.keepImage(png, func(path string) {
		if path != "" {
			m.handOver(id, []string{path}, done)
		}
	})
}

// keepImage writes png, an image pasted, to a file on this machine, off the
// UI goroutine, and gives done its path: "" for one that could not be,
// which a toast says.
func (m *model) keepImage(png []byte, done func(path string)) {
	keep := m.sessions.attachedFiles()
	go func() {
		path, err := saveImage(png, keep)
		m.post(func() {
			if err != nil {
				m.toaster.Push(ui.Toast(T("Could not paste the image"), err.Error()).Destructive())
				path = ""
			}
			done(path)
		})
	}()
}

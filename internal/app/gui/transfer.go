package gui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Files and folders go to a node and come back from one in pieces, through
// the daemons: dropped on the Files tab or a node's file browser, or
// downloaded from one. Nothing is replaced: a name taken where a file goes
// is given a number, as a desktop's file manager does.

// errOlder is a node whose daemon cannot move a file in pieces, or open a
// tunnel.
var errOlder = &protocol.CodedError{Code: protocol.CodeUnsupported, Message: "this node's daemon is too old"}

// canTransfer says why node cannot move files in pieces or open tunnels,
// when its daemon is from before them: nil when it can, or is not known.
func (m *model) canTransfer(node string) error {
	n, ok := m.nodeInfo(node)
	if !ok {
		return nil
	}
	if n.GetRevision() < protocol.RevisionTransfers {
		return errOlder
	}
	return nil
}

// transfer is a copy under way, which a goroutine moves and the window
// shows: how much has moved, of how much when that is known.
type transfer struct {
	done, total atomic.Int64
	buf         []byte           // the piece an upload reads into, one for all its files
	tracker     *transferTracker // optional override; nil uses the active window tracker
}

// transferTracker aggregates active file uploads and downloads and reflects
// their progress on the window's dock/taskbar progress indicator.
type transferTracker struct {
	m       *model
	mu      sync.Mutex
	applyMu sync.Mutex // serializes SetProgress deliveries so final ProgressNone always wins
	active  map[*transfer]struct{}
	has     bool
	state   ggui.ProgressState
	value   float64
}

var (
	activeTransferTrackerMu sync.RWMutex
	activeTransferTracker   *transferTracker
)

func newTransferTracker(m *model) *transferTracker {
	return &transferTracker{
		m:      m,
		active: map[*transfer]struct{}{},
	}
}

func currentTransferTracker() *transferTracker {
	activeTransferTrackerMu.RLock()
	tr := activeTransferTracker
	activeTransferTrackerMu.RUnlock()
	return tr
}

// bindTransferTracker connects package-level upload/download calls to m's
// window progress tracker while the real desktop window is active.
func (m *model) bindTransferTracker() func() {
	if m == nil || m.transfers == nil {
		return func() {}
	}
	activeTransferTrackerMu.Lock()
	activeTransferTracker = m.transfers
	activeTransferTrackerMu.Unlock()
	return m.unbindTransferTracker
}

func (m *model) unbindTransferTracker() {
	if m == nil || m.transfers == nil {
		return
	}
	activeTransferTrackerMu.Lock()
	if activeTransferTracker == m.transfers {
		activeTransferTracker = nil
	}
	activeTransferTrackerMu.Unlock()
	m.transfers.clear()
}

func (m *model) setWindowProgress(state ggui.ProgressState, value float64) {
	if m == nil {
		return
	}
	if m.setProgressHook != nil {
		m.setProgressHook(state, value)
		return
	}
	if m.window != nil {
		m.window.SetProgress(state, value)
	}
}

func (tr *transferTracker) begin(t *transfer) func() {
	if tr == nil || t == nil {
		return func() {}
	}
	tr.mu.Lock()
	tr.active[t] = struct{}{}
	tr.mu.Unlock()
	tr.flush()

	var once sync.Once
	return func() {
		once.Do(func() {
			tr.mu.Lock()
			delete(tr.active, t)
			tr.mu.Unlock()
			tr.flush()
		})
	}
}

func (tr *transferTracker) clear() {
	if tr == nil {
		return
	}
	tr.mu.Lock()
	if len(tr.active) == 0 && (!tr.has || tr.state == ggui.ProgressNone) {
		tr.mu.Unlock()
		return
	}
	clear(tr.active)
	tr.mu.Unlock()
	tr.flush()
}

func (tr *transferTracker) computeLocked() (ggui.ProgressState, float64) {
	if len(tr.active) == 0 {
		return ggui.ProgressNone, 0
	}
	var done, total int64
	for t := range tr.active {
		done += max(t.done.Load(), 0)
		total += max(t.total.Load(), 0)
	}
	if total <= 0 {
		return ggui.ProgressIndeterminate, 0
	}
	v := min(max(float64(done)/float64(total), 0), 1)
	return ggui.ProgressNormal, v
}

func (tr *transferTracker) flush() {
	if tr == nil {
		return
	}
	tr.applyMu.Lock()
	defer tr.applyMu.Unlock()

	tr.mu.Lock()
	state, value := tr.computeLocked()
	if tr.has && tr.state == state && (state != ggui.ProgressNormal || (math.Abs(tr.value-value) < 0.005 && value > 0 && value < 1)) {
		tr.mu.Unlock()
		return
	}
	tr.has, tr.state, tr.value = true, state, value
	m := tr.m
	tr.mu.Unlock()

	m.setWindowProgress(state, value)
}

func (t *transfer) activeTracker() *transferTracker {
	if t != nil && t.tracker != nil {
		return t.tracker
	}
	return currentTransferTracker()
}

func (t *transfer) addDone(n int64) {
	if n <= 0 {
		return
	}
	t.done.Add(n)
	if tr := t.activeTracker(); tr != nil {
		tr.flush()
	}
}

func (t *transfer) addTotal(n int64) {
	if n <= 0 {
		return
	}
	t.total.Add(n)
	if tr := t.activeTracker(); tr != nil {
		tr.flush()
	}
}

// freeName is name, or name with a number before its extension, whichever
// taken does not hold.
func freeName(name string, taken func(string) bool) string {
	if !taken(name) {
		return name
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if stem == "" { // a dotfile
		stem, ext = name, ""
	}
	for i := 2; ; i++ {
		if n := fmt.Sprintf("%s %d%s", stem, i, ext); !taken(n) {
			return n
		}
	}
}

// localSize is how many bytes the files at paths hold, folders and all.
func localSize(paths []string) int64 {
	var n int64
	for _, p := range paths {
		_ = filepath.WalkDir(p, func(_ string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if info, err := d.Info(); err == nil {
					n += info.Size()
				}
			}
			return nil
		})
	}
	return n
}

// upload copies the files and folders at paths on this machine into the
// folder dir on node.
func upload(ctx context.Context, c *client.Client, node, dir string, paths []string, t *transfer) error {
	if t == nil {
		t = &transfer{}
	}
	if t.total.Load() == 0 {
		if total := localSize(paths); total > 0 {
			t.total.Store(total)
		}
	}
	if tr := t.activeTracker(); tr != nil {
		defer tr.begin(t)()
	}
	taken, err := remoteNames(ctx, c, node, dir)
	if err != nil {
		return err
	}
	var failed error
	for _, p := range paths {
		if err := uploadOne(ctx, c, node, dir, p, taken, t); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failed = errors.Join(failed, fmt.Errorf("%s: %w", filepath.Base(p), err))
		}
	}
	return failed
}

// remoteNames is the names in the folder dir on node.
func remoteNames(ctx context.Context, c *client.Client, node, dir string) (map[string]bool, error) {
	d, err := c.ListDir(ctx, &protocol.ListDir{NodeId: node, Path: dir})
	if err != nil {
		return nil, err
	}
	taken := map[string]bool{}
	for _, e := range d.GetEntries() {
		taken[e.GetName()] = true
	}
	return taken, nil
}

// uploadOne copies the file or folder at p into dir on node, under a name
// not in taken, which it adds to.
func uploadOne(ctx context.Context, c *client.Client, node, dir, p string, taken map[string]bool, t *transfer) error {
	info, err := os.Stat(p) // through a link, to what it names
	if err != nil {
		return err
	}
	name := freeName(filepath.Base(p), func(n string) bool { return taken[n] })
	taken[name] = true
	to := joinPath(dir, name)
	if !info.IsDir() {
		return uploadFile(ctx, c, node, p, to, t)
	}
	if _, err := c.FileOp(ctx, &protocol.FileOp{NodeId: node, Op: protocol.FileMkdir, Path: to}); err != nil {
		return err
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return err
	}
	inside := map[string]bool{}
	for _, e := range entries {
		// A folder dropped is followed through a link, but a link to a
		// folder inside it is not: one naming a folder above it would
		// have the copy go round for ever.
		if e.Type()&os.ModeSymlink != 0 {
			if info, err := os.Stat(filepath.Join(p, e.Name())); err == nil && info.IsDir() {
				continue
			}
		}
		err := uploadOne(ctx, c, node, to, filepath.Join(p, e.Name()), inside, t)
		if errors.Is(err, fs.ErrNotExist) && e.Type()&os.ModeSymlink != 0 {
			continue // a link to nothing
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// uploadFile copies the file at from to the path to on node, which it
// makes, refusing a name taken: the first piece writes it, and the rest
// grow it.
func uploadFile(ctx context.Context, c *client.Client, node, from, to string, t *transfer) error {
	f, err := os.Open(from)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := c.FileOp(ctx, &protocol.FileOp{NodeId: node, Op: protocol.FileCreate, Path: to}); err != nil {
		return err
	}
	if t.buf == nil {
		t.buf = make([]byte, stageChunk)
	}
	return sendPieces(f, t.buf, func(off int64, p []byte) error {
		if _, err := c.WriteFile(ctx, &protocol.WriteFile{NodeId: node, Path: to, Data: p, Offset: off}); err != nil {
			return err
		}
		t.addDone(int64(len(p)))
		return nil
	})
}

// download copies the file or folder at from on node into the folder dir
// here, and returns where it went.
func download(ctx context.Context, c *client.Client, node, from string, isDir bool, dir string, t *transfer) (string, error) {
	if t == nil {
		t = &transfer{}
	}
	if tr := t.activeTracker(); tr != nil {
		defer tr.begin(t)()
	}
	return downloadEntry(ctx, c, node, from, isDir, dir, t)
}

func downloadEntry(ctx context.Context, c *client.Client, node, from string, isDir bool, dir string, t *transfer) (string, error) {
	name := freeName(baseName(from), func(n string) bool {
		_, err := os.Lstat(filepath.Join(dir, n))
		return err == nil
	})
	to := filepath.Join(dir, name)
	if !isDir {
		return to, downloadFile(ctx, c, node, from, to, t)
	}
	d, err := c.ListDir(ctx, &protocol.ListDir{NodeId: node, Path: from})
	if err != nil {
		return "", err
	}
	if err := os.Mkdir(to, 0o755); err != nil {
		return "", err
	}
	var added int64
	for _, e := range d.GetEntries() {
		added += e.GetSize()
	}
	t.addTotal(added)
	for _, e := range d.GetEntries() {
		if _, err := downloadEntry(ctx, c, node, joinPath(from, e.GetName()), e.GetDir(), to, t); err != nil {
			return to, err
		}
	}
	return to, nil
}

// downloadFile copies the file at from on node to the new file to, a piece
// at a time; a copy that fails is not left half done.
func downloadFile(ctx context.Context, c *client.Client, node, from, to string, t *transfer) (err error) {
	f, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(to)
		}
	}()
	return readPieces(ctx, c, node, from, func(_ int64, piece *protocol.File) error {
		p := piece.GetData()
		if _, err := f.Write(p); err != nil {
			return err
		}
		t.addDone(int64(len(p)))
		return nil
	})
}

// readPieces reads the file at from on node a piece at a time, handing
// each to got with where in the file it goes, until its end. An empty file
// is one empty piece, so got always hears of the file.
func readPieces(ctx context.Context, c *client.Client, node, from string, got func(off int64, piece *protocol.File) error) error {
	for off := int64(0); ; {
		piece, err := c.ReadFile(ctx, &protocol.ReadFile{NodeId: node, Path: from, Offset: off, Raw: true, Max: stageChunk})
		if err != nil {
			return err
		}
		if len(piece.GetData()) == 0 {
			if piece.GetTruncated() {
				return io.ErrUnexpectedEOF
			}
			if off > 0 {
				return nil
			}
		}
		if err := got(off, piece); err != nil {
			return err
		}
		off += int64(len(piece.GetData()))
		if !piece.GetTruncated() {
			return nil
		}
	}
}

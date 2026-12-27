// Package crashdump manages secret-redacted crash dump files under
// $MAKO_HOME/crashes/ using Go's runtime/debug.SetCrashOutput and top-level
// panic recovery, with bounded rotation and clean-exit session stub pruning.
//
// It is a pure L0 foundation package.
package crashdump

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/redact"
)

const (
	// DirName is the subdirectory inside MAKO_HOME storing crash dumps.
	DirName = "crashes"
	// FileExt is the extension of individual crash dump files.
	FileExt = ".crash"
	// MaxRecentCrashes is the maximum number of crash dumps kept on disk.
	MaxRecentCrashes = 10
	// DefaultPreviewMaxBytes caps Summary.Preview size.
	DefaultPreviewMaxBytes = 4 << 10
	// DefaultReadMaxBytes caps ReadRedacted payload size for diagnostic bundles.
	DefaultReadMaxBytes = 256 << 10

	redactBoundaryOverlap = 4 << 10

	headerMagic = "=== mako-crash v1"
	headerEnd   = "==="
)

// Options configures Install.
type Options struct {
	// MakoDir overrides makoenv.Dir() when non-empty.
	MakoDir string
	// Component identifies the crashing binary ("makod", "mako-gui", etc.).
	Component string
	// Version identifies the binary version or VCS revision.
	Version string
	// PID overrides os.Getpid() when > 0 (for testing).
	PID int
	// Now overrides time.Now when non-nil (for testing).
	Now func() time.Time
	// MaxFiles overrides MaxRecentCrashes when > 0.
	MaxFiles int
	// Redactor overrides the default write-time secret redactor for RecordPanic
	// and RecordFatal when non-nil.
	Redactor *redact.Redactor
	// SetTraceback calls debug.SetTraceback("crash") when GOTRACEBACK is unset.
	SetTraceback bool
	// DisableRuntimeCrashOutput skips process-global debug.SetCrashOutput (used
	// by in-process unit tests so concurrent tests do not race on runtime crash fds).
	DisableRuntimeCrashOutput bool
	// OnPanicExit overrides os.Exit(2) inside Recover when non-nil (for testing).
	OnPanicExit func(code int)
	// Stderr overrides os.Stderr when non-nil (for testing).
	Stderr io.Writer
}

// Summary describes a single persisted crash dump with redacted summary/preview.
type Summary struct {
	ID        string    `json:"id"`
	Component string    `json:"component"`
	Version   string    `json:"version"`
	PID       int       `json:"pid"`
	Timestamp time.Time `json:"timestamp"`
	Summary   string    `json:"summary"`
	Preview   string    `json:"preview"`
	Path      string    `json:"-"`
	Size      int64     `json:"size_bytes"`
}

// Guard tracks an active process's crash output stub file and prunes it on
// clean exit if no crash occurred.
type Guard struct {
	mu           sync.Mutex
	makoDir      string
	crashesDir   string
	fileName     string
	path         string
	id           string
	headerLen    int64
	maxFiles     int
	runtimeOwned bool
	crashed      bool
	closed       bool
	redactor     *redact.Redactor
	now          func() time.Time
	onPanicExit  func(int)
	stderr       io.Writer
	cleanups     []func()
}

// resolveMakoDir is makoDir, or the one of makoenv for "". The user may keep it
// elsewhere and link to it: the link is followed here, once, as only what is
// inside the folder is held to be no link.
func resolveMakoDir(makoDir string) (string, error) {
	if makoDir == "" {
		var err error
		makoDir, err = makoenv.Dir()
		if err != nil {
			return "", err
		}
	}
	makoDir = filepath.Clean(makoDir)
	if fi, err := os.Lstat(makoDir); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return filepath.EvalSymlinks(makoDir)
	}
	return makoDir, nil
}

// Dir resolves $MAKO_HOME/crashes without creating it.
func Dir(makoDir string) (string, error) {
	base, err := resolveMakoDir(makoDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, DirName), nil
}

func newDefaultWriteRedactor() *redact.Redactor {
	r := redact.New()
	for _, entry := range os.Environ() {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		if redact.IsSensitiveKey(k) {
			r.RegisterSecret(v)
		}
	}
	return r
}

func sanitizeComponent(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "mako"
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "mako"
	}
	return out
}

func openConfinedCrashesRoot(makoDir string) (*os.Root, string, error) {
	base, err := resolveMakoDir(makoDir)
	if err != nil {
		return nil, "", err
	}
	mfi, err := os.Lstat(base)
	if err != nil {
		return nil, "", err
	}
	if !mfi.IsDir() {
		return nil, "", fmt.Errorf("crashdump: MAKO_HOME %s is not a directory", base)
	}

	makoRoot, err := os.OpenRoot(base)
	if err != nil {
		return nil, "", err
	}
	defer makoRoot.Close()

	cfi, err := makoRoot.Lstat(DirName)
	if err != nil {
		return nil, "", err
	}
	if cfi.Mode()&os.ModeSymlink != 0 {
		return nil, "", fmt.Errorf("crashdump: %s/%s is a symbolic link", base, DirName)
	}
	if !cfi.IsDir() {
		return nil, "", fmt.Errorf("crashdump: %s/%s is not a directory", base, DirName)
	}

	crashRoot, err := makoRoot.OpenRoot(DirName)
	if err != nil {
		return nil, "", err
	}
	ofi, err := crashRoot.Stat(".")
	if err != nil || !ofi.IsDir() || !os.SameFile(cfi, ofi) {
		_ = crashRoot.Close()
		return nil, "", fmt.Errorf("crashdump: %s/%s changed during open", base, DirName)
	}
	return crashRoot, filepath.Join(base, DirName), nil
}

func readConfinedRegular(root *os.Root, fileName string, maxBytes int) ([]byte, os.FileInfo, error) {
	lfi, err := root.Lstat(fileName)
	if err != nil {
		return nil, nil, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("crashdump: %s is not a regular file", fileName)
	}
	f, err := root.Open(fileName)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	ffi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !ffi.Mode().IsRegular() || !os.SameFile(lfi, ffi) {
		return nil, nil, fmt.Errorf("crashdump: %s changed during open", fileName)
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)))
	if err != nil {
		return nil, nil, err
	}
	return raw, ffi, nil
}

func readDirConfined(root *os.Root) ([]os.DirEntry, error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

// Install prepares a 0600 crash dump file under $MAKO_HOME/crashes/, prunes
// dead empty session stubs, enforces bounded rotation, and installs
// runtime/debug.SetCrashOutput unless DisableRuntimeCrashOutput is true.
func Install(opts Options) (*Guard, error) {
	makoDir, err := resolveMakoDir(opts.MakoDir)
	if err != nil {
		return nil, err
	}
	crashesDir := filepath.Join(makoDir, DirName)
	if err := os.MkdirAll(crashesDir, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(crashesDir, 0o700)

	crashRoot, _, err := openConfinedCrashesRoot(makoDir)
	if err != nil {
		return nil, err
	}
	defer crashRoot.Close()

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	pid := opts.PID
	if pid <= 0 {
		pid = os.Getpid()
	}
	maxFiles := opts.MaxFiles
	if maxFiles <= 0 {
		maxFiles = MaxRecentCrashes
	}
	comp := sanitizeComponent(opts.Component)
	ver := strings.TrimSpace(opts.Version)
	if ver == "" {
		ver = "unknown"
	}
	writeRed := opts.Redactor
	if writeRed == nil {
		writeRed = newDefaultWriteRedactor()
	}

	// Prune stale header-only stubs from dead PIDs and rotate old crashes.
	pruneAndRotate(makoDir, maxFiles, pid)

	started := nowFn().UTC()
	tsToken := started.Format("20060102T150405.000000000Z")
	baseID := fmt.Sprintf("%s-%s-pid%d", tsToken, comp, pid)

	var (
		f        *os.File
		id       string
		fileName string
		path     string
	)
	for seq := 0; seq < 100; seq++ {
		if seq == 0 {
			id = baseID
		} else {
			id = fmt.Sprintf("%s-%d", baseID, seq)
		}
		fileName = id + FileExt
		path = filepath.Join(crashesDir, fileName)
		f, err = crashRoot.OpenFile(fileName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	if f == nil {
		return nil, fmt.Errorf("crashdump: could not allocate crash file in %s", crashesDir)
	}

	header := fmt.Sprintf(
		"%s\ncomponent: %s\nversion: %s\npid: %d\nstarted: %s\nos/arch: %s/%s\n%s\n",
		headerMagic,
		comp,
		ver,
		pid,
		started.Format(time.RFC3339Nano),
		runtime.GOOS,
		runtime.GOARCH,
		headerEnd,
	)
	n, writeErr := io.WriteString(f, header)
	if writeErr != nil {
		_ = f.Close()
		_ = crashRoot.Remove(fileName)
		return nil, writeErr
	}

	runtimeOwned := false
	if !opts.DisableRuntimeCrashOutput {
		if err := debug.SetCrashOutput(f, debug.CrashOptions{}); err == nil {
			runtimeOwned = true
		}
		if opts.SetTraceback && os.Getenv("GOTRACEBACK") == "" {
			debug.SetTraceback("crash")
		}
	}
	// SetCrashOutput duplicates the file descriptor internally.
	_ = f.Close()

	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	exitFn := opts.OnPanicExit
	if exitFn == nil {
		exitFn = os.Exit
	}

	return &Guard{
		makoDir:      makoDir,
		crashesDir:   crashesDir,
		fileName:     fileName,
		path:         path,
		id:           id,
		headerLen:    int64(n),
		maxFiles:     maxFiles,
		runtimeOwned: runtimeOwned,
		redactor:     writeRed,
		now:          nowFn,
		onPanicExit:  exitFn,
		stderr:       stderr,
	}, nil
}

// Path returns the filesystem path of the active session's crash file.
func (g *Guard) Path() string {
	if g == nil {
		return ""
	}
	return g.path
}

// ID returns the crash dump identifier (filename without extension).
func (g *Guard) ID() string {
	if g == nil {
		return ""
	}
	return g.id
}

// OnCrash registers a cleanup callback (such as releasing a directory lock) to
// run before Recover terminates the process.
func (g *Guard) OnCrash(fn func()) {
	if g == nil || fn == nil {
		return
	}
	g.mu.Lock()
	g.cleanups = append(g.cleanups, fn)
	g.mu.Unlock()
}

// RecordPanic scrubs secrets from rec and stack, appends the redacted panic
// trace to the crash dump file, and rotates the crash directory.
func (g *Guard) RecordPanic(rec any, stack []byte) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	red := g.redactor
	if red == nil {
		red = redact.New()
	}
	panicLine := red.RedactString(fmt.Sprintf("panic: %v", rec))
	cleanStack := red.RedactString(string(bytes.TrimRight(stack, "\r\n")))
	payload := fmt.Sprintf(
		"crashed: %s\n%s\n\n%s\n",
		g.now().UTC().Format(time.RFC3339Nano),
		panicLine,
		cleanStack,
	)
	return g.appendPayloadLocked(payload)
}

// RecordFatal scrubs secrets from err, appends a fatal error termination entry
// to the crash dump file, and rotates the crash directory.
func (g *Guard) RecordFatal(err error) error {
	if g == nil || err == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	red := g.redactor
	if red == nil {
		red = redact.New()
	}
	fatalLine := red.RedactString(fmt.Sprintf("fatal: %v", err))
	payload := fmt.Sprintf(
		"crashed: %s\n%s\n",
		g.now().UTC().Format(time.RFC3339Nano),
		fatalLine,
	)
	return g.appendPayloadLocked(payload)
}

func (g *Guard) appendPayloadLocked(payload string) error {
	if g.runtimeOwned {
		_ = debug.SetCrashOutput(nil, debug.CrashOptions{})
		g.runtimeOwned = false
	}
	crashRoot, _, err := openConfinedCrashesRoot(g.makoDir)
	if err != nil {
		return err
	}
	defer crashRoot.Close()

	if lfi, lerr := crashRoot.Lstat(g.fileName); lerr == nil && (lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular()) {
		return fmt.Errorf("crashdump: refusing to append to non-regular file %s", g.fileName)
	}
	f, err := crashRoot.OpenFile(g.fileName, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := io.WriteString(f, payload)
	_ = f.Chmod(0o600)
	closeErr := f.Close()
	g.crashed = true
	pruneAndRotate(g.makoDir, g.maxFiles, 0)
	return cmp.Or(writeErr, closeErr)
}

// Recover is a top-level deferred panic handler (`defer guard.Recover()`).
// Note: Go requires recover() to be called directly inside the deferred
// function, so callers must write `defer guard.Recover()` directly.
func (g *Guard) Recover() {
	if g == nil {
		return
	}
	rec := recover()
	if rec == nil {
		return
	}
	stack := debug.Stack()
	_ = g.RecordPanic(rec, stack)

	g.mu.Lock()
	cleanups := slices.Clone(g.cleanups)
	stderr := g.stderr
	exitFn := g.onPanicExit
	red := g.redactor
	g.mu.Unlock()

	if stderr != nil {
		if red == nil {
			red = redact.New()
		}
		fmt.Fprintf(stderr, "%s\n\n%s\n",
			red.RedactString(fmt.Sprintf("panic: %v", rec)),
			red.RedactString(string(stack)),
		)
	}
	for i := len(cleanups) - 1; i >= 0; i-- {
		func() {
			defer func() { _ = recover() }()
			cleanups[i]()
		}()
	}
	if exitFn != nil {
		exitFn(2)
	}
}

// Close detaches runtime crash output and removes the session's crash stub file
// if no crash payload was written during the run.
func (g *Guard) Close() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil
	}
	g.closed = true
	if g.runtimeOwned {
		_ = debug.SetCrashOutput(nil, debug.CrashOptions{})
		g.runtimeOwned = false
	}
	if !g.crashed {
		if crashRoot, _, err := openConfinedCrashesRoot(g.makoDir); err == nil {
			if empty, serr := isStubWithoutCrashPayload(crashRoot, g.fileName, g.headerLen); serr == nil && empty {
				_ = crashRoot.Remove(g.fileName)
			}
			_ = crashRoot.Close()
		}
	}
	pruneAndRotate(g.makoDir, g.maxFiles, 0)
	return nil
}

func isStubWithoutCrashPayload(crashRoot *os.Root, fileName string, headerLen int64) (bool, error) {
	raw, info, err := readConfinedRegular(crashRoot, fileName, 8<<10)
	if err != nil {
		return false, err
	}
	if headerLen > 0 && info.Size() <= headerLen {
		return true, nil
	}
	meta, body := parseCrashDocument(raw)
	if !meta.hasHeader {
		return len(bytes.TrimSpace(raw)) == 0, nil
	}
	return len(bytes.TrimSpace(body)) == 0, nil
}

type parsedHeader struct {
	hasHeader bool
	component string
	version   string
	pid       int
	started   time.Time
	crashed   time.Time
}

func parseCrashDocument(raw []byte) (parsedHeader, []byte) {
	var meta parsedHeader
	trimmed := bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	if !bytes.HasPrefix(trimmed, []byte(headerMagic+"\n")) && !bytes.HasPrefix(trimmed, []byte(headerMagic+"\r\n")) {
		return meta, raw
	}
	lines := bytes.Split(trimmed, []byte("\n"))
	bodyOffset := 0
	foundEnd := false
	for i, lineBytes := range lines {
		bodyOffset += len(lineBytes)
		if i < len(lines)-1 {
			bodyOffset++ // '\n'
		}
		line := strings.TrimSpace(string(lineBytes))
		if i == 0 {
			continue
		}
		if line == headerEnd {
			meta.hasHeader = true
			foundEnd = true
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "component":
			meta.component = v
		case "version":
			meta.version = v
		case "pid":
			meta.pid, _ = strconv.Atoi(v)
		case "started":
			if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
				meta.started = t
			}
		}
	}
	if !foundEnd {
		return parsedHeader{}, raw
	}
	body := trimmed[min(bodyOffset, len(trimmed)):]
	// Check optional leading "crashed: <RFC3339Nano>" line in body.
	firstLine, rest, hasNL := bytes.Cut(body, []byte("\n"))
	if k, v, ok := strings.Cut(strings.TrimSpace(string(firstLine)), ":"); ok && strings.EqualFold(strings.TrimSpace(k), "crashed") {
		if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(v)); err == nil {
			meta.crashed = t
			if hasNL {
				body = rest
			} else {
				body = nil
			}
		}
	}
	return meta, body
}

func pruneAndRotate(makoDir string, maxFiles int, activePID int) {
	if maxFiles <= 0 {
		maxFiles = MaxRecentCrashes
	}
	crashRoot, _, err := openConfinedCrashesRoot(makoDir)
	if err != nil {
		return
	}
	defer crashRoot.Close()

	entries, err := readDirConfined(crashRoot)
	if err != nil {
		return
	}
	type crashFile struct {
		name    string
		modTime time.Time
	}
	var valid []crashFile
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, FileExt) {
			continue
		}
		raw, info, err := readConfinedRegular(crashRoot, name, 8<<10)
		if err != nil {
			continue
		}
		meta, body := parseCrashDocument(raw)
		if len(bytes.TrimSpace(body)) == 0 {
			// Empty session stub: keep if owned by activePID or another still-live process.
			if meta.pid > 0 && (meta.pid == activePID || PIDAlive(meta.pid)) {
				continue
			}
			_ = crashRoot.Remove(name)
			continue
		}
		ts := info.ModTime()
		if !meta.crashed.IsZero() {
			ts = meta.crashed
		} else if !meta.started.IsZero() && ts.IsZero() {
			ts = meta.started
		}
		valid = append(valid, crashFile{
			name:    name,
			modTime: ts,
		})
	}
	if len(valid) <= maxFiles {
		return
	}
	// Sort newest-first; remove everything after maxFiles.
	slices.SortFunc(valid, func(a, b crashFile) int {
		if !a.modTime.Equal(b.modTime) {
			if a.modTime.After(b.modTime) {
				return -1
			}
			return 1
		}
		return strings.Compare(b.name, a.name)
	})
	for _, old := range valid[maxFiles:] {
		_ = crashRoot.Remove(old.name)
	}
}

// List reads recent non-empty crash dump summaries from $MAKO_HOME/crashes/,
// sorted newest-first, passing every summary and preview through redactor.
// Symlinks, FIFOs, and non-regular files are rejected via os.OpenRoot.
func List(makoDir string, redactor *redact.Redactor) ([]Summary, error) {
	crashRoot, crashesDir, err := openConfinedCrashesRoot(makoDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer crashRoot.Close()

	entries, err := readDirConfined(crashRoot)
	if err != nil {
		return nil, err
	}
	if redactor == nil {
		redactor = redact.New()
	}

	var out []Summary
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, FileExt) {
			continue
		}
		sum, ok, err := readSummaryFromConfinedRoot(crashRoot, crashesDir, name, redactor)
		if err != nil || !ok {
			continue
		}
		out = append(out, sum)
	}

	slices.SortFunc(out, func(a, b Summary) int {
		if !a.Timestamp.Equal(b.Timestamp) {
			if a.Timestamp.After(b.Timestamp) {
				return -1
			}
			return 1
		}
		return strings.Compare(b.ID, a.ID)
	})
	if len(out) > MaxRecentCrashes {
		out = out[:MaxRecentCrashes]
	}
	return out, nil
}

// ReadRedacted reads a single crash dump by ID (without extension or with
// .crash) through os.OpenRoot(makoDir), scrubs its contents before applying the
// maxBytes output cap (preventing secrets sliced at the boundary from leaking),
// and returns the redacted document and parsed Summary.
func ReadRedacted(makoDir, id string, redactor *redact.Redactor, maxBytes int) ([]byte, Summary, error) {
	cleanID := strings.TrimSuffix(strings.TrimSpace(id), FileExt)
	if cleanID == "" || cleanID == "." || cleanID == ".." || strings.ContainsAny(cleanID, "/\\\x00") || strings.Contains(cleanID, "..") {
		return nil, Summary{}, fmt.Errorf("crashdump: invalid crash ID %q", id)
	}
	crashRoot, crashesDir, err := openConfinedCrashesRoot(makoDir)
	if err != nil {
		return nil, Summary{}, err
	}
	defer crashRoot.Close()

	if redactor == nil {
		redactor = redact.New()
	}
	if maxBytes <= 0 {
		maxBytes = DefaultReadMaxBytes
	}
	fileName := cleanID + FileExt
	sum, ok, err := readSummaryFromConfinedRoot(crashRoot, crashesDir, fileName, redactor)
	if err != nil {
		return nil, Summary{}, err
	}
	if !ok {
		return nil, Summary{}, os.ErrNotExist
	}
	// Read with overlap beyond maxBytes so any secret straddling the maxBytes
	// boundary is matched and scrubbed in full before truncation!
	raw, _, err := readConfinedRegular(crashRoot, fileName, maxBytes+redactBoundaryOverlap)
	if err != nil {
		return nil, Summary{}, err
	}
	redacted := redactor.RedactBytes(raw)
	if len(redacted) > maxBytes {
		redacted = truncateRedactedCleanly(redacted, maxBytes)
	}
	return redacted, sum, nil
}

func truncateRedactedCleanly(b []byte, maxBytes int) []byte {
	const suffix = "\n...[truncated]\n"
	if maxBytes <= len(suffix) {
		return safeUTF8Prefix(b, maxBytes)
	}
	budget := maxBytes - len(suffix)
	cut := b[:min(len(b), budget)]
	// Prefer truncating at the last complete line boundary when reasonable so
	// partial tokens or placeholders at the cut point are never split.
	if nl := bytes.LastIndexByte(cut, '\n'); nl >= budget/2 {
		cut = cut[:nl]
	} else {
		cut = safeUTF8Prefix(cut, len(cut))
		// Avoid slicing mid-placeholder ("[REDACTED...]") or mid-pseudonym ("<...>").
		if open := bytes.LastIndexByte(cut, '['); open >= 0 && bytes.IndexByte(cut[open:], ']') < 0 && len(cut)-open < 32 {
			cut = cut[:open]
		}
		if open := bytes.LastIndexByte(cut, '<'); open >= 0 && bytes.IndexByte(cut[open:], '>') < 0 && len(cut)-open < 32 {
			cut = cut[:open]
		}
	}
	out := make([]byte, 0, len(cut)+len(suffix))
	out = append(out, cut...)
	out = append(out, suffix...)
	return out
}

func safeUTF8Prefix(b []byte, limit int) []byte {
	if len(b) <= limit {
		return b
	}
	b = b[:limit]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return b
}

func readSummaryFromConfinedRoot(crashRoot *os.Root, crashesDir, fileName string, redactor *redact.Redactor) (Summary, bool, error) {
	raw, info, err := readConfinedRegular(crashRoot, fileName, max(DefaultPreviewMaxBytes*2, 16<<10)+redactBoundaryOverlap)
	if err != nil {
		return Summary{}, false, err
	}
	meta, body := parseCrashDocument(raw)
	trimmedBody := bytes.TrimSpace(body)
	if len(trimmedBody) == 0 {
		return Summary{}, false, nil
	}

	id := strings.TrimSuffix(fileName, FileExt)
	comp := meta.component
	if comp == "" {
		comp = inferComponentFromID(id)
	}
	ver := cmp.Or(meta.version, "unknown")
	ts := info.ModTime().UTC()
	if !meta.crashed.IsZero() {
		ts = meta.crashed.UTC()
	} else if !meta.started.IsZero() && ts.IsZero() {
		ts = meta.started.UTC()
	}

	redactedBody := strings.TrimSpace(redactor.RedactString(string(trimmedBody)))
	summaryLine := extractSummaryLine(redactedBody)
	preview := redactedBody
	if len(preview) > DefaultPreviewMaxBytes {
		preview = string(truncateRedactedCleanly([]byte(preview), DefaultPreviewMaxBytes))
		preview = strings.TrimRight(preview, "\n")
	}

	return Summary{
		ID:        id,
		Component: comp,
		Version:   ver,
		PID:       meta.pid,
		Timestamp: ts,
		Summary:   summaryLine,
		Preview:   preview,
		Path:      filepath.Join(crashesDir, fileName),
		Size:      info.Size(),
	}, true, nil
}

func inferComponentFromID(id string) string {
	// Format: <timestamp>-<component>-pid<pid>
	parts := strings.Split(id, "-")
	if len(parts) >= 3 {
		last := parts[len(parts)-1]
		if strings.HasPrefix(last, "pid") {
			return strings.Join(parts[1:len(parts)-1], "-")
		}
	}
	return "mako"
}

func extractSummaryLine(body string) string {
	var fallback string
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if fallback == "" {
			fallback = line
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "panic:") ||
			strings.HasPrefix(lower, "fatal error:") ||
			strings.HasPrefix(lower, "fatal:") ||
			strings.HasPrefix(lower, "sig") {
			return truncateRunes(line, 240)
		}
	}
	return truncateRunes(fallback, 240)
}

func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "…"
}

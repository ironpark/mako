package gui

import (
	"bufio"
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A developer option records the bytes of every terminal stream the window
// receives, as the session's program wrote them, to train compression
// dictionaries on later: zstd --train takes the files as its samples. They
// are kept by agent and by the system of the session's node, as
// <agent>/<os>/<when>-<session>-<part>.pty under recordDir, each part up
// to recordPart, and recording stops once they hold recordMax.
const (
	recordMax  = 10 << 30
	recordPart = 8 << 20
)

// recordDir is where the recordings are kept.
func recordDir() string {
	dir, _ := config.Dir()
	return filepath.Join(dir, "dev", "pty-streams")
}

// streamRecorder keeps the window's recordings within recordMax.
type streamRecorder struct {
	on  atomic.Bool // the option, as set
	dir string

	mu      sync.Mutex
	used    int64 // bytes the recordings hold
	scanned bool  // used was read from the disk
}

func newStreamRecorder(dir string) *streamRecorder { return &streamRecorder{dir: dir} }

// reserve takes n bytes of the room left, reporting whether there was.
func (r *streamRecorder) reserve(n int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.scanned {
		r.scanned, r.used = true, dirSize(r.dir)
	}
	if r.used+n > recordMax {
		return false
	}
	r.used += n
	return true
}

// size is how many bytes the recordings hold, read from the disk again.
func (r *streamRecorder) size() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scanned, r.used = true, dirSize(r.dir)
	return r.used
}

func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

// tap is the recording of one attach of a session, by its agent, as
// "claude" or "claude:opus", and the system its node runs.
func (r *streamRecorder) tap(session, agent, goos string) *streamTap {
	agent, _, _ = strings.Cut(agent, ":")
	return &streamTap{
		r:    r,
		dir:  filepath.Join(r.dir, pathPart(agent, "shell"), pathPart(goos, "unknown")),
		base: time.Now().Format("20060102-150405") + "-" + pathPart(session, "session"),
	}
}

// pathPart is s fit for a file name, or or for none.
func pathPart(s, or string) string {
	s = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '_'
	}, s)
	if strings.Trim(s, "._") == "" {
		return or
	}
	return s
}

// streamTap writes what one attach receives, in parts, while the option
// is on; turned off, it closes its part.
type streamTap struct {
	r         *streamRecorder
	dir, base string

	mu      sync.Mutex
	f       *os.File
	w       *bufio.Writer
	part    int
	written int64 // in the part open
	full    bool  // recordMax was reached, or the folder cannot be written
}

func (t *streamTap) write(p []byte) {
	if t == nil || len(p) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.r.on.Load() {
		t.closeLocked()
		return
	}
	if t.full || !t.r.reserve(int64(len(p))) {
		t.full = true
		t.closeLocked()
		return
	}
	if t.f != nil && t.written+int64(len(p)) > recordPart {
		t.closeLocked()
	}
	if t.f == nil {
		if err := os.MkdirAll(t.dir, 0o700); err != nil {
			t.full = true
			return
		}
		t.part++
		f, err := os.OpenFile(filepath.Join(t.dir, fmt.Sprintf("%s-%03d.pty", t.base, t.part)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			t.full = true
			return
		}
		t.f, t.w, t.written = f, bufio.NewWriterSize(f, 64<<10), 0
	}
	if _, err := t.w.Write(p); err != nil {
		t.full = true
		t.closeLocked()
		return
	}
	t.written += int64(len(p))
}

// WriteTap records a chunk of raw terminal output when stream recording is on.
func (t *streamTap) WriteTap(p []byte) { t.write(p) }

// Close ends the currently open recording part.
func (t *streamTap) Close() { t.close() }

// close ends the part open.
func (t *streamTap) close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closeLocked()
}

func (t *streamTap) closeLocked() {
	if t.f == nil {
		return
	}
	_ = t.w.Flush()
	_ = t.f.Close()
	t.f, t.w = nil, nil
}

// developerSettings are the options for working on mako itself.
func developerSettings(m *model) ggui.Widget {
	dir := m.recorder.dir
	used := ggui.State(int64(0))
	// What the recordings hold is read again each few seconds while the
	// page shows.
	measure := func() {
		signal.Async(func() (int64, error) { return m.recorder.size(), nil }, func(n int64, _ error) { signal.Set(used, n) })
	}
	signal.Effect(func(read ggui.Read) ggui.Cleanup { measure(); return m.every(3*time.Second, measure) })
	usage := ggui.View(used, func(n int64) ggui.Widget {
		return muted(widget.Text(Tf("%s used of %s", byteSize(n), byteSize(recordMax))).Size(12.5).NoWrap())
	})
	open := ui.Button(T("Open folder"), func(ggui.UI) {
		go func() {
			if os.MkdirAll(dir, 0o700) == nil {
				_ = callOpenURL(dir)
			}
		}()
	}).Outline()
	return page(T("Developer"), T("Options for working on mako itself."),
		section(T("mako-core processes"),
			coreProcessesCard(m),
		),
		section(T("Daemon profiling"),
			daemonPprofCard(m),
		),
		section(T("JavaScript runtimes"),
			jsRuntimeSettingsCard(m),
		),
		section(T("Terminal streams"),
			card(
				row(T("Record terminal streams"), T("Keep every byte the terminals of this window receive, by agent and the system of the session's node, to train compression dictionaries on. Recording stops at 10 GB."),
					ui.Switch(prefField(m, func(p *prefs) *bool { return &p.RecordStreams }), "").Name(T("Record terminal streams"))),
				row(T("Recordings"), dir, widget.Row(usage, open).Gap(12).Align(widget.AlignCenter)),
			),
		),
	)
}

func coreProcessesCard(m *model) ggui.Widget {
	procs := ggui.State([]*protocol.CoreProcessInfo(nil))
	loading := ggui.State(false)
	errMsg := ggui.State("")
	killing := ggui.State("")

	refresh := func() {
		if m.post == nil || signal.Peek(loading) {
			return
		}
		signal.Set(loading, true)
		signal.Set(errMsg, "")
		fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.CoreProcesses, error) {
			return c.ListCoreProcesses(ctx, &protocol.ListCoreProcesses{})
		}, func(res *protocol.CoreProcesses, err error) {
			signal.Set(loading, false)
			if err != nil {
				signal.Set(errMsg, nodeErr(err))
				return
			}
			signal.Set(procs, res.GetProcesses())
		})
	}

	killProc := func(p *protocol.CoreProcessInfo) {
		if m.post == nil {
			return
		}
		key := fmt.Sprintf("%d:%s", p.GetPid(), p.GetRunId())
		signal.Set(killing, key)
		signal.Set(errMsg, "")
		fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.KillCoreProcessResult, error) {
			return c.KillCoreProcess(ctx, &protocol.KillCoreProcess{
				Pid:       p.GetPid(),
				SessionId: p.GetSessionId(),
				RunId:     p.GetRunId(),
			})
		}, func(_ *protocol.KillCoreProcessResult, err error) {
			signal.Set(killing, "")
			if err != nil {
				signal.Set(errMsg, nodeErr(err))
				return
			}
			refresh()
		})
	}

	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		refresh()
		return nil
	})

	// The list is one padded block of the card: a card's rows pad
	// themselves, and this is not one of them.
	return card(widget.Box(ggui.Reactive(func() ggui.Widget {
		list := signal.Get(procs)
		isLoading := signal.Get(loading)
		errText := signal.Get(errMsg)
		killingKey := signal.Get(killing)

		var refreshIcon ggui.Widget = icon("refresh-cw").Size(13).Color(skin.Muted)
		if isLoading {
			refreshIcon = ui.Spinner().Size(13)
		}
		header := widget.Row(
			widget.Expanded(muted(widget.Text(Tf("%d running", len(list))).Size(12.5))),
			ui.ButtonWith(widget.Row(refreshIcon, widget.Text(T("Refresh")).Size(12)).Gap(5).Align(widget.AlignCenter), signal.Action(refresh)).
				Ghost().Pad(4, 8).Radius(6).Disabled(isLoading),
		).Gap(8).Align(widget.AlignCenter)

		items := []ggui.Widget{header}
		if errText != "" {
			items = append(items, widget.Text(errText).Size(12).Color(skin.DotDown).Selectable())
		}
		if len(list) == 0 && !isLoading {
			items = append(items, muted(widget.Text(T("No running mako-core processes.")).Size(12.5)))
			return widget.Column(items...).Gap(8).Stretch()
		}

		for _, p := range list {
			ver := cmp.Or(p.GetVersion(), p.GetBuild(), "unknown")
			if p.GetVersion() != "" && p.GetBuild() != "" {
				ver = fmt.Sprintf("%s (%s)", p.GetVersion(), p.GetBuild())
			}
			role := cmp.Or(p.GetRole(), p.GetMode(), "core")
			proj := T("Orphaned")
			if p.GetProject() != "" {
				proj = projectName(p.GetProject())
			}
			sess := p.GetSessionId()
			if p.GetSessionName() != "" {
				sess = p.GetSessionName()
			}
			if p.GetAgent() != "" {
				sess = fmt.Sprintf("%s · %s", targetLabel(p.GetAgent()), sess)
			}

			metaLine := Tf("PID %d · %s · %s", p.GetPid(), ver, role)
			locLine := fmt.Sprintf("%s · %s", proj, sess)

			key := fmt.Sprintf("%d:%s", p.GetPid(), p.GetRunId())
			isKilling := killingKey == key
			btnLabel := T("Terminate")
			if isKilling {
				btnLabel = T("Terminating…")
			}
			procCopy := p
			killBtn := ui.ButtonWith(widget.Text(btnLabel).Size(12).Color(skin.DotDown), func(ggui.UI) { killProc(procCopy) }).
				Ghost().Pad(4, 10).Radius(6).Disabled(isKilling)

			items = append(items, widget.Box(widget.Row(
				widget.Expanded(widget.Column(
					widget.Text(locLine).Size(12.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis(),
					muted(widget.Text(metaLine).Size(11.5).NoWrap().Ellipsis()),
				).Gap(2).Stretch()),
				killBtn,
			).Gap(10).Align(widget.AlignCenter)).Fill(skin.Surface1).Border(1, skin.Border).Radius(8).Pad(8, 12))
		}
		return widget.Column(items...).Gap(8).Stretch()
	})).Pad(12, 16))
}

const defaultDaemonPprofAddr = "127.0.0.1:6061"

func daemonPprofCard(m *model) ggui.Widget {
	cur := strings.TrimSpace(m.cfg.PprofAddr)
	enabled := ggui.State(cur != "")
	addr := ggui.State(pick(cur != "", cur, defaultDaemonPprofAddr))
	errMsg := ggui.State("")

	saveAddr := func(next string) {
		norm, err := config.ValidatePprofAddr(next)
		if err != nil {
			signal.Set(errMsg, err.Error())
			return
		}
		signal.Set(errMsg, "")
		res, err := config.Edit(config.EditOptions{Fallback: m.cfg, Base: m.cfg}, func(doc *config.Document) (config.MergeReport, error) {
			doc.Config.PprofAddr = norm
			doc.MarkSection("pprof_addr")
			return config.MergeReport{}, nil
		})
		if err != nil {
			signal.Set(errMsg, err.Error())
			return
		}
		m.applyImmediateSave(res)
		signal.Set(enabled, norm != "")
		if norm != "" {
			signal.Set(addr, norm)
		}
	}

	sw := signal.Bind(
		signal.Getter(enabled),
		func(on bool) {
			if !on {
				saveAddr("")
				return
			}
			v := strings.TrimSpace(signal.Peek(addr))
			if v == "" {
				v = defaultDaemonPprofAddr
				signal.Set(addr, v)
			}
			saveAddr(v)
		},
	)

	addrField := signal.Bind(
		signal.Getter(addr),
		func(v string) {
			signal.Set(addr, v)
			signal.Set(errMsg, "")
		},
	)

	applyBtn := ui.Button(T("Apply"), func(turn ggui.UI) {
		v := strings.TrimSpace(turn.Peek(addr))
		if v == "" {
			saveAddr("")
			return
		}
		saveAddr(v)
	}).Outline()

	type pprofStatus struct {
		on   bool
		addr string
		err  string
	}
	status := ggui.Derived(func(read ggui.Read) pprofStatus {
		return pprofStatus{on: read.Get(enabled), addr: read.Get(addr), err: read.Get(errMsg)}
	})
	statusRow := ggui.View(status, func(st pprofStatus) ggui.Widget {
		if st.err != "" {
			return widget.Text(st.err).Size(12).Color(skin.DotDown)
		}
		if !st.on {
			return muted(widget.Text(T("Off. Applies immediately to the running makod without restarting.")).Size(12))
		}
		url := fmt.Sprintf("http://%s/debug/pprof/", strings.TrimSpace(st.addr))
		return widget.Row(
			muted(widget.Text(url).Size(12).Font(ggui.DefaultMonoFont()).Selectable()),
			ui.Button(T("Open"), func(ggui.UI) {
				go func() { _ = callOpenURL(url) }()
			}).Outline(),
		).Gap(8).Align(widget.AlignCenter)
	})

	return card(
		row(T("Enable makod pprof"), T("Serve Go net/http/pprof endpoints from makod on a loopback address to inspect daemon heap and CPU profiles."),
			ui.Switch(sw, "").Name(T("Enable makod pprof"))),
		row(T("Listen address"), T("Loopback host:port only (for example 127.0.0.1:6061)."),
			widget.Row(
				widget.Box(ui.TextField(addrField).Placeholder(defaultDaemonPprofAddr).Name(T("Listen address"))).Width(180),
				applyBtn,
			).Gap(8).Align(widget.AlignCenter)),
		row(T("Endpoint"), "", statusRow),
	)
}

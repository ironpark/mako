package gui

import (
	"bytes"
	"image/color"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/annotate"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
)

// launchWindow is a window started on the files in MAKO_HOME.
func launchWindow(t *testing.T) (*model, *ggui.Probe) {
	t.Helper()
	return launchWindowAt(t, "")
}

// launchWindowAt is launchWindow with the -daemon address addr.
func launchWindowAt(t *testing.T, addr string) (*model, *ggui.Probe) {
	t.Helper()
	m := newModel(&config.Config{NodeID: "n1", Name: "test", Agents: agentspec.Defaults()}, addr)
	t.Cleanup(func() { m.prefsWriter.wait() })
	return m, newShortcutsProbe(t, m)
}

func launchForms(m *model) []newSession {
	var forms []newSession
	for _, id := range m.sessions.launchIDs() {
		if m.findLayoutOfTab(id) != "" {
			forms = append(forms, signal.Peek(m.sessions.peekLaunch(id).Form))
		}
	}
	return forms
}

// New sessions not started are back, with what was typed, in a window started
// after one that crashed; one closed is not.
func TestNewSessionsOutlastTheWindow(t *testing.T) {
	useEnglish(t)
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	kept := filepath.Join(home, "kept.txt")
	if err := os.WriteFile(kept, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	m, p := launchWindow(t)
	closed, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/work/a"})
	p.Frame()
	_, l := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/work/b"})
	p.Frame()
	signal.Update(l.Form, func(f newSession) newSession {
		f.Prompt, f.Attached = "translate what I hear", []string{kept, filepath.Join(home, "gone.png")}
		return f
	})
	p.Frame()
	m.closeLaunch(closed)
	m.launches.writer.wait() // no shutdown: the window crashed

	info, err := os.Stat(filepath.Join(home, launchesFile))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Errorf("the prompts are readable by others: %v", info.Mode())
	}

	again, p := launchWindow(t)
	p.Frame()
	got := launchForms(again)
	if len(got) != 1 || got[0].Prompt != "translate what I hear" || got[0].Project != "/work/b" {
		t.Fatalf("the new sessions back are %+v", got)
	}
	if len(got[0].Attached) != 1 || got[0].Attached[0] != kept {
		t.Errorf("attached = %q, want the file there still", got[0].Attached)
	}

	// Started, it is not to come back.
	started := slotSessions("ant")[0]
	again.sessions.appendIfMissing(started)
	again.showStarted(origin{tab: again.sessions.launchIDs()[0]}, started)
	again.launches.writer.wait()
	third, _ := launchWindow(t)
	if got := launchForms(third); len(got) != 0 {
		t.Fatalf("a session started came back as new: %+v", got)
	}
}

// A new session whose space is gone comes back in the layout shown.
func TestNewSessionOfASpaceGoneComesBack(t *testing.T) {
	useEnglish(t)
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	body := `[{"key":"gone|project:x","form":{"Agent":"claude","NodeID":"n1","Prompt":"hello"}}]`
	if err := os.WriteFile(filepath.Join(home, launchesFile), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	m, _ := launchWindow(t)
	ids := m.sessions.launchIDs()
	if len(ids) != 1 || m.findLayoutOfTab(ids[0]) != m.ws.layoutKey {
		t.Fatalf("new sessions %q, want one in the layout shown", ids)
	}
}

// With no new session there is nothing to write down.
func TestNoNewSessionsWriteNoFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	m, p := launchWindow(t)
	p.Frame()
	m.saveLaunches()
	m.launches.writer.wait()
	if _, err := os.Stat(filepath.Join(home, launchesFile)); !os.IsNotExist(err) {
		t.Fatalf("the file is there: %v", err)
	}
}

// Windows of different daemons run side by side under one MAKO_HOME, and
// neither has the other's new sessions.
func TestEachDaemonsWindowKeepsItsOwnNewSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	addrs := []string{"", "/run/a.sock", "/run/b.sock"}
	var models []*model
	for _, addr := range addrs {
		m, p := launchWindowAt(t, addr)
		m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Prompt: "for " + addr})
		p.Frame()
		models = append(models, m)
	}
	for _, m := range models {
		m.saveLaunches()
		m.launches.writer.wait()
	}
	for _, addr := range addrs {
		m, _ := launchWindowAt(t, addr)
		if got := launchForms(m); len(got) != 1 || got[0].Prompt != "for "+addr {
			t.Errorf("the window of %q has %+v", addr, got)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "new-sessions.json")); err != nil {
		t.Errorf("the default daemon's file: %v", err)
	}
}

// What is drawn on an image attached is back with it, on the same image, and
// is written down as it is drawn.
func TestNewSessionKeepsItsMarks(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	shot, plain := markable(t, "shot.png", 1000, 800), markable(t, "plain.png", 40, 40)
	m, p := launchWindow(t)
	_, l := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Attached: []string{shot, plain}})
	held := holdPosts(m)
	p.Frame()
	m.saveLaunches()
	m.ws.timer.Stop() // its save would take the marks along
	held.drop()

	data, err := os.ReadFile(shot)
	if err != nil {
		t.Fatal(err)
	}
	o, err := decodeOriginal(data)
	if err != nil {
		t.Fatal(err)
	}
	img := l.marks.of(shot)
	img.drawnOn(o)
	red := color.NRGBA{0xF1, 0x2E, 0x2F, 0xFF}
	h := signal.Peek(img.history).
		Add(annotate.Item{Kind: annotate.Arrow, Color: red, Weight: annotate.Thick, Points: []ggui.Point{ggui.Pt(10, 20), ggui.Pt(300, 400)}}).
		Add(annotate.Item{Kind: annotate.Comment, Text: "too close", Points: []ggui.Point{ggui.Pt(5, 6)}})
	signal.Set(img.history, h)
	waitFrames(t, p, "the marks to be written", func() bool {
		held.run()
		body, _ := os.ReadFile(m.launches.path)
		return strings.Contains(string(body), "too close")
	})

	again, _ := launchWindow(t)
	got := &again.sessions.peekLaunch(again.sessions.launchIDs()[0]).marks
	if got.has(plain) || !got.has(shot) {
		t.Fatalf("marked: plain %v, shot %v", got.has(plain), got.has(shot))
	}
	back := got.of(shot)
	if !reflect.DeepEqual(back.items(), h.Items()) || back.size != img.size || back.sum != o.sum {
		t.Errorf("back are %+v on %v, want %+v on %v", back.items(), back.size, h.Items(), img.size)
	}
	if signal.Peek(back.history).CanUndo() {
		t.Error("the marks back can be undone")
	}
}

// A file that cannot be read is kept, and one after it written as ever.
func TestUnreadableNewSessionsAreKeptAside(t *testing.T) {
	const cut = `[{"key":"all|","form":{"Agent":"claude","Prompt":"half a prom`
	for name, put := range map[string]func(path string) error{
		"cut short": func(path string) error { return os.WriteFile(path, []byte(cut), 0o600) },
		"no file":   func(path string) error { return os.MkdirAll(filepath.Join(path, "kept"), 0o700) },
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("MAKO_HOME", home)
			path := filepath.Join(home, launchesFile)
			if err := put(path); err != nil {
				t.Fatal(err)
			}
			logged := captureLog(t)
			m, p := launchWindow(t)
			m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Prompt: "next"})
			p.Frame()
			m.saveLaunches()
			m.launches.writer.wait()

			aside, _ := filepath.Glob(filepath.Join(home, "new-sessions.unread-*.json"))
			if len(aside) != 1 {
				t.Fatalf("kept aside: %q", aside)
			}
			if name == "cut short" {
				if body, err := os.ReadFile(aside[0]); err != nil || string(body) != cut {
					t.Errorf("kept is %q (%v)", body, err)
				}
			}
			if !strings.Contains(logged.String(), aside[0]) {
				t.Errorf("the log does not name the file kept: %s", logged)
			}
			again, _ := launchWindow(t)
			if got := launchForms(again); len(got) != 1 || got[0].Prompt != "next" {
				t.Errorf("the new sessions after are %+v", got)
			}
		})
	}
}

// The first window finds no file, which is nothing to log or keep.
func TestNoNewSessionsFileIsNoError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	logged := captureLog(t)
	launchWindow(t)
	if aside, _ := filepath.Glob(filepath.Join(home, "new-sessions*")); len(aside) != 0 || strings.Contains(logged.String(), "new sessions") {
		t.Errorf("files %q, log %s", aside, logged)
	}
}

// What is typed is written once the typing pauses, not at each key; a tab
// closed and the window's end do not wait for the pause.
func TestTypingIsWrittenOnceItPauses(t *testing.T) {
	useEnglish(t)
	t.Setenv("MAKO_HOME", t.TempDir())
	m, p := launchWindow(t)
	held := holdPosts(m) // however slow the typing below is, no pause ends in it
	closed, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Prompt: "closed"})
	p.Frame()
	_, l := m.newLaunch(newSession{Agent: "claude", NodeID: "n1"})
	p.Frame()
	m.saveLaunches()
	m.launches.writer.wait()
	written := func() string {
		m.launches.writer.wait()
		body, err := os.ReadFile(m.launches.path)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	typed := func(s string) {
		signal.Update(l.Form, func(f newSession) newSession { f.Prompt = s; return f })
		p.Frame()
	}

	before := string(m.launches.last)
	for _, s := range []string{"t", "ty", "typ"} {
		typed(s)
		if got := string(m.launches.last); got != before {
			t.Fatalf("written while typing: %s", got)
		}
	}
	waitFrames(t, p, "the pause to write", func() bool { held.run(); return strings.Contains(written(), `"typ"`) })

	typed("typed")
	m.closeLaunch(closed)
	if got := written(); !strings.Contains(got, `"typed"`) || strings.Contains(got, `"closed"`) {
		t.Errorf("once a tab was closed: %s", got)
	}
	typed("typed to the end")
	m.shutdown()
	if got := written(); !strings.Contains(got, "typed to the end") {
		t.Errorf("once the window ended: %s", got)
	}
}

// New sessions that did not reach the disk are written again though nothing
// changed since.
func TestNewSessionsNotWrittenAreWrittenAgain(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "n1", Name: "test", Agents: agentspec.Defaults()}, "")
	t.Cleanup(func() { m.prefsWriter.wait() })
	var p *ggui.Probe
	m.post = func(f func()) { p.Post(f) }
	p = newShortcutsProbe(t, m)
	m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Prompt: "kept"})
	p.Frame()
	path := m.launches.path
	if err := os.MkdirAll(filepath.Join(path, "in the way"), 0o700); err != nil {
		t.Fatal(err)
	}
	m.saveLaunches()
	m.launches.writer.wait()
	m.launches.stopTimer()
	m.launches.timer = nil
	waitFrames(t, p, "another try to be set", func() bool { return m.launches.timer != nil })
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	m.saveLaunches() // as the timer does
	m.launches.writer.wait()
	again, _ := launchWindow(t)
	if got := launchForms(again); len(got) != 1 || got[0].Prompt != "kept" {
		t.Errorf("the new sessions back are %+v", got)
	}
}

// A preview opens new sessions of its own over the user's folder, whose file
// it neither shows nor writes.
func TestPreviewLeavesNewSessionsAlone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	path := filepath.Join(home, launchesFile)
	const body = `[{"key":"all|","form":{"Agent":"claude","NodeID":"n1","Prompt":"the user's"}}]`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newPreviewModel(&config.Config{NodeID: "n1", Name: "test", Agents: agentspec.Defaults()}, "")
	p := newShortcutsProbe(t, m)
	if got := launchForms(m); len(got) != 0 {
		t.Errorf("shown: %+v", got)
	}
	m.openNew("", "")
	p.Frame()
	m.shutdown()
	if got, err := os.ReadFile(path); err != nil || string(got) != body {
		t.Errorf("the user's new sessions are %s (%v)", got, err)
	}
}

// waitFrames draws frames until done, which the test waits for as what.
func waitFrames(t *testing.T, p *ggui.Probe, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		p.Frame()
	}
}

// heldPosts are what was posted to the window, for the test to run.
type heldPosts struct {
	mu  sync.Mutex
	fns []func()
}

func holdPosts(m *model) *heldPosts {
	h := &heldPosts{}
	m.post = func(f func()) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.fns = append(h.fns, f)
	}
	return h
}

func (h *heldPosts) drop() []func() {
	h.mu.Lock()
	defer h.mu.Unlock()
	fns := h.fns
	h.fns = nil
	return fns
}

func (h *heldPosts) run() {
	for _, f := range h.drop() {
		f()
	}
}

// logBuffer is a log goroutines write to.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog has the test's log written to the buffer returned.
func captureLog(t *testing.T) *logBuffer {
	t.Helper()
	b, out := &logBuffer{}, log.Writer()
	log.SetOutput(b)
	t.Cleanup(func() { log.SetOutput(out) })
	return b
}

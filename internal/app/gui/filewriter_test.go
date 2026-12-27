package gui

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// loadPrefs is gui.json as a window that starts reads it.
func loadPrefs() prefs { return readPrefs(&fileWriter{what: "settings"}) }

// startedWindow is a window started on the files in MAKO_HOME, as Run starts
// one: it knows no node before its first poll.
func startedWindow(t *testing.T) (*model, *ggui.Probe) {
	t.Helper()
	m := newModel(config.Default(), "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return window(m) }, ggui.Sz(1000, 700))
	p.Setup(func() { setup(m) })
	p.Frame()
	t.Cleanup(func() { p.Close(); m.shutdown() })
	return m, p
}

// keptAside is what stands in dir of the file name the window could not read.
func keptAside(t *testing.T, dir, name string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(dir, strings.TrimSuffix(name, ".json")+".unread-*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// stateFiles are the files the window keeps, by what has it write each.
var stateFiles = map[string]func(m *model){
	"gui.json": func(m *model) {
		signal.Update(m.Prefs, func(p prefs) prefs { p.DetailsWidth = 321; return p })
	},
	browserTabsFile:  func(m *model) { m.openWebTab(webTabOptions{URL: "https://example.com/"}) },
	"workspace.json": func(m *model) { m.updateSpaces(func([]space) []space { return []space{{ID: "one", Name: "one"}} }) },
	"titles.json": func(m *model) {
		m.titleCache.known["s1"] = cachedTitle{Title: "one", At: time.Now()}
		m.titleCache.dirty = true
	},
}

// A file of the window's it cannot read, one comma too many or a value of
// another kind, is the user's still: the window says so, in the user's
// language, and the first write leaves it whole beside its own.
func TestAFileTheWindowCannotReadIsKept(t *testing.T) {
	for name, change := range stateFiles {
		for what, body := range map[string]string{
			"comma": `{"language":"ko","tabs":[{"url":"https://kept.example/"}],}`,
			"kind":  `["not","what","it","holds"]`,
			"empty": ``,
		} {
			t.Run(name+"/"+what, func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("MAKO_HOME", home)
				old := i18n.Current()
				t.Cleanup(func() { i18n.Set(old) })
				if err := os.WriteFile(filepath.Join(home, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				i18n.Set("ko")
				m, p := startedWindow(t)
				i18n.Set("ko") // the prefs' language is the machine's
				if _, ok := p.FindText(Tf("Could not read %s", name)); !ok {
					t.Error("the window does not say it could not read the file")
				}
				change(m)
				p.Frame()
				m.shutdown()

				aside := keptAside(t, home, name)
				if len(aside) != 1 {
					t.Fatalf("kept aside: %q", aside)
				}
				if got, err := os.ReadFile(aside[0]); err != nil || string(got) != body {
					t.Errorf("kept is %q (%v), want %q", got, err, body)
				}
				if got, err := os.ReadFile(filepath.Join(home, name)); err != nil || !json.Valid(got) {
					t.Errorf("the window's own is %q (%v)", got, err)
				}
			})
		}
	}
}

// The first window finds none of its files, which is nothing to tell of.
func TestAWindowWithNoFilesTellsNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	logged := captureLog(t)
	m, p := startedWindow(t)
	for name, change := range stateFiles {
		if _, ok := p.FindText(Tf("Could not read %s", name)); ok {
			t.Errorf("told of %s, which is not there", name)
		}
		change(m)
	}
	p.Frame()
	m.shutdown()
	for name := range stateFiles {
		if aside := keptAside(t, home, name); len(aside) != 0 {
			t.Errorf("kept aside: %q", aside)
		}
	}
	if strings.Contains(logged.String(), "mako: read ") {
		t.Errorf("logged: %s", logged)
	}
}

// A file that cannot be moved aside is not written over, and the window says
// its own is not saved.
func TestAFileThatCannotBeMovedAsideIsNotWrittenOver(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("a folder that takes no change is not made by its mode here")
	}
	useEnglish(t)
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	dir := filepath.Join(home, "gui-btw")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "a.json")
	const body = `[{"half":`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	m, p := startedWindow(t)
	var ui uiQueue
	m.post = ui.post
	w := &fileWriter{what: "test"}
	var v []string
	if _, err := w.load(path, &v); err == nil {
		t.Fatal("read half a file")
	}
	m.tellUnread(w)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	for range 2 {
		w.write(path, []byte(`["own"]`))
		w.wait()
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != body {
		t.Fatalf("the file is %q (%v), want it as it was", got, err)
	}
	if len(ui.fns) != 1 {
		t.Fatalf("told %d times, want once", len(ui.fns))
	}
	ui.fns[0]()
	p.Frame()
	if _, ok := p.FindText("Could not save a.json"); !ok {
		t.Error("the window does not say its own is not saved")
	}

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	w.write(path, []byte(`["own"]`))
	w.wait()
	if got, _ := os.ReadFile(path); string(got) != `["own"]` || len(keptAside(t, dir, "a.json")) != 1 {
		t.Fatalf("once it can be moved: %q, aside %q", got, keptAside(t, dir, "a.json"))
	}
}

// What was asked beside a session and cannot be read back is kept, as the
// window's other files are.
func TestSideQuestionsThatCannotBeReadAreKept(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	info := &protocol.SessionInfo{Id: "s1", NodeId: "n1", Agent: "omp", Headless: true}
	open := func() (*model, *sideQuestionState) {
		m := newModel(config.Default(), "")
		sq := newSideQuestionState()
		sq.loadHistory(m, info)
		if sq.history == nil {
			t.Fatal("the session keeps no history")
		}
		return m, sq
	}
	_, sq := open()
	const body = `[{"Question":"kept?",`
	if err := os.MkdirAll(filepath.Dir(sq.history.path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sq.history.path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	_, sq = open()
	sq.saveHistory()
	sq.history.writer.wait()
	aside := keptAside(t, filepath.Dir(sq.history.path), filepath.Base(sq.history.path))
	if len(aside) != 1 {
		t.Fatalf("kept aside: %q", aside)
	}
	if got, err := os.ReadFile(aside[0]); err != nil || string(got) != body {
		t.Fatalf("kept is %q (%v)", got, err)
	}
}

// Whatever stands in gui.json, its bytes are still there after the window has
// written its own, in the file or beside it, unless the window read them.
func FuzzPrefsFileIsNeverLost(f *testing.F) {
	for _, s := range []string{``, `{}`, `null`, `{"language":"ko",}`, `{"details_width":"wide"}`, "\xef\xbb\xbf{}", `{"language":"ko"} x`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		home := t.TempDir()
		t.Setenv("MAKO_HOME", home)
		path := filepath.Join(home, "gui.json")
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		w := &fileWriter{what: "settings"}
		_, own, err := prefsFile(readPrefs(w))
		if err != nil {
			t.Fatal(err)
		}
		w.write(path, own)
		w.wait()
		var any prefs
		aside := keptAside(t, home, "gui.json")
		if read := json.Unmarshal(body, &any) == nil; read != (len(aside) == 0) {
			t.Fatalf("read %v, kept aside %q", read, aside)
		}
		for _, name := range aside {
			if got, err := os.ReadFile(name); err != nil || !bytes.Equal(got, body) {
				t.Fatalf("kept is %q (%v), want %q", got, err, body)
			}
		}
		if got, err := fs.ReadFile(os.DirFS(home), "gui.json"); err != nil || !bytes.Equal(got, own) {
			t.Fatalf("the window's own is %q (%v)", got, err)
		}
	})
}

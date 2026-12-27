package gui

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
)

// launchWindow is a window started on the files in MAKO_HOME.
func launchWindow(t *testing.T) (*model, *ggui.Probe) {
	t.Helper()
	m := newModel(&config.Config{NodeID: "n1", Name: "test", Agents: agentspec.Defaults()}, "")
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

package daemon

import (
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A failed start's undo gives each field back as it was before the start
// only if the start changed it and nothing has since: of a session's own
// fields and of its Info's alike. Its run's are given back whatever.
func FuzzUndoStart(f *testing.F) {
	f.Add("original", "original", "renamed", "", "", "", "/old", "/new", "/new", "run-a", "run-b")
	f.Add("renamed", "original", "original", "t", "", "t2", "/old", "/old", "/x", "", "run-b")
	f.Fuzz(func(t *testing.T, baseName, pubName, curName, baseTitle, pubTitle, curTitle, basePath, pubPath, curPath, baseRun, curRun string) {
		entry := func(name, title, path, run string, state protocol.SessionState) savedSession {
			return savedSession{
				Info:           &protocol.SessionInfo{Id: "s", Name: name, Title: title, State: state},
				TranscriptPath: path,
				RunID:          run,
			}
		}
		base := entry(baseName, baseTitle, basePath, baseRun, protocol.StateStopped)
		published := entry(pubName, pubTitle, pubPath, curRun, protocol.StateStarting)
		published.Intent, published.StartID = "starting", "start"
		cur := entry(curName, curTitle, curPath, curRun, protocol.StateStarting)
		cur.Intent, cur.StartID = "starting", "start"

		got := published.undoStart(base, cur)
		want := func(b, p, c string) string {
			if p != b && c == p {
				return b
			}
			return c
		}
		if g, w := got.Info.GetName(), want(baseName, pubName, curName); g != w {
			t.Errorf("name %q, want %q", g, w)
		}
		if g, w := got.Info.GetTitle(), want(baseTitle, pubTitle, curTitle); g != w {
			t.Errorf("title %q, want %q", g, w)
		}
		if g, w := got.TranscriptPath, want(basePath, pubPath, curPath); g != w {
			t.Errorf("transcript %q, want %q", g, w)
		}
		if got.Info.GetState() != protocol.StateStopped {
			t.Errorf("state %s, want the stopped state the start changed", got.Info.GetState())
		}
		if got.RunID != baseRun || got.Intent != "" || got.StartID != "" {
			t.Errorf("run %q, intent %q, start %q: want base's", got.RunID, got.Intent, got.StartID)
		}
		if cur.Info.GetName() != curName {
			t.Error("the undo changed the entry it undid")
		}
	})
}

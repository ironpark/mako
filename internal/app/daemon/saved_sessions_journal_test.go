package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// journalDaemon is a daemon whose launch history is journaled to a
// temporary sessions.json through write.
func journalDaemon(t *testing.T, write func(path string, data []byte) error) *Daemon {
	t.Helper()
	d := New(&config.Config{NodeID: "node"}, nil)
	d.mcp = nil
	if err := d.loadSessions(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	d.sessionMu.journal.write = write
	return d
}

func readJournal(t *testing.T, d *Daemon) map[string]savedSession {
	t.Helper()
	data, err := os.ReadFile(d.sessionPath)
	if err != nil {
		t.Fatal(err)
	}
	var f sessionFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	return f.Sessions
}

func journalEntry(id string) savedSession {
	return savedSession{Info: &protocol.SessionInfo{Id: id, Name: id}, Request: &protocol.OpenSession{Project: "/p/" + id}}
}

// While sessions.json is being written, the lock the daemon's readers take
// is free: lookups and the mesh's listing go on, and the change is on disk
// once the Unlock that journaled it returns.
func TestTheJournalIsWrittenOffTheSessionLock(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	d := journalDaemon(t, func(path string, data []byte) error {
		once.Do(func() {
			close(entered)
			<-release
		})
		return fsutil.Write(path, data)
	})

	unlocked := make(chan struct{})
	go func() {
		defer close(unlocked)
		d.sessionMu.Lock()
		d.journalSessionLocked("a", journalEntry("a"))
		d.sessionMu.Unlock()
	}()
	<-entered

	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, ok := d.savedEntry("a"); !ok {
			t.Error("the change is not in memory while it is written")
		}
		if list := d.listSessions(); len(list) != 1 {
			t.Errorf("listed %d sessions", len(list))
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("readers of the sessions waited for the journal's write")
	}
	select {
	case <-unlocked:
		t.Fatal("Unlock returned before its change was written")
	default:
	}
	close(release)
	<-unlocked
	if _, ok := readJournal(t, d)["a"]; !ok {
		t.Fatal("the change is not on disk once Unlock returned")
	}
}

// Changes journaled while a write is under way are written together, by
// one write of the latest of them.
func TestJournalWritesCoalesce(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var writes atomic.Int32
	d := journalDaemon(t, func(path string, data []byte) error {
		if writes.Add(1) == 1 {
			close(entered)
			<-release
		}
		return fsutil.Write(path, data)
	})
	var wg sync.WaitGroup
	wg.Go(func() {
		d.sessionMu.Lock()
		d.journalSessionLocked("first", journalEntry("first"))
		d.sessionMu.Unlock()
	})
	<-entered
	// n more changes, each Unlock waiting behind the first write.
	const n = 8
	for i := range n {
		wg.Go(func() {
			d.sessionMu.Lock()
			d.journalSessionLocked(fmt.Sprint(i), journalEntry(fmt.Sprint(i)))
			d.sessionMu.Unlock()
		})
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		j := &d.sessionMu.journal
		j.mu.Lock()
		staged := j.gen
		j.mu.Unlock()
		if staged == n+1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d generations staged", staged)
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()
	if got := writes.Load(); got != 2 {
		t.Fatalf("%d writes, want the first and one of the rest", got)
	}
	if got := len(readJournal(t, d)); got != n+1 {
		t.Fatalf("%d sessions on disk, want %d", got, n+1)
	}
}

// However the writes of concurrent changes interleave, none replaces a
// later generation with an earlier one, and the last on disk has them all.
func TestJournalNeverWritesAnOlderGeneration(t *testing.T) {
	var mu sync.Mutex
	var written []int // the number of sessions of each write, in order
	d := journalDaemon(t, func(path string, data []byte) error {
		var f sessionFile
		if err := json.Unmarshal(data, &f); err != nil {
			return err
		}
		mu.Lock()
		written = append(written, len(f.Sessions))
		mu.Unlock()
		return fsutil.Write(path, data)
	})
	const n = 64
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			id := fmt.Sprint(i)
			d.sessionMu.Lock()
			d.journalSessionLocked(id, journalEntry(id))
			d.sessionMu.Unlock()
			if _, ok := d.savedEntry(id); !ok {
				t.Errorf("session %s lost", id)
			}
		})
		wg.Go(func() { _ = d.listSessions() })
	}
	wg.Wait()
	// Each generation adds a session, so a later one has more.
	for i := 1; i < len(written); i++ {
		if written[i] <= written[i-1] {
			t.Fatalf("write %d had %d sessions after one with %d: %v", i, written[i], written[i-1], written)
		}
	}
	if got := len(readJournal(t, d)); got != n {
		t.Fatalf("%d sessions on disk, want %d", got, n)
	}
}

// A write that fails stays pending: flushSessions, as the daemon's exit
// does, writes it.
func TestAFailedJournalWriteIsRetried(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	d := journalDaemon(t, func(path string, data []byte) error {
		if fail.Load() {
			return errors.New("disk full")
		}
		return fsutil.Write(path, data)
	})
	d.sessionMu.Lock()
	d.journalSessionLocked("a", journalEntry("a"))
	d.sessionMu.Unlock()
	if _, err := os.Stat(d.sessionPath); !os.IsNotExist(err) {
		t.Fatalf("a failed write left %v", err)
	}
	if err := d.flushSessions(); err == nil {
		t.Fatal("flushSessions reported no error with the disk still failing")
	}
	fail.Store(false)
	if err := d.flushSessions(); err != nil {
		t.Fatal(err)
	}
	if _, ok := readJournal(t, d)["a"]; !ok {
		t.Fatal("the retried write lost the change")
	}
}

// A change written under the lock whose write fails is undone by its
// caller: nothing of it is left to a later write, while a change staged
// before it still is.
func TestAFailedCommitLeavesNothingToWrite(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	d := journalDaemon(t, func(path string, data []byte) error {
		if fail.Load() {
			return errors.New("disk full")
		}
		return fsutil.Write(path, data)
	})
	d.sessionMu.Lock()
	d.journalSessionLocked("staged", journalEntry("staged"))
	d.sessionMu.Unlock()
	d.sessionMu.Lock()
	if err := d.storeSessionLocked("committed", journalEntry("committed")); err == nil {
		t.Fatal("the commit reported no error")
	}
	d.sessionMu.Unlock()
	if _, ok := d.savedEntry("committed"); ok {
		t.Fatal("the failed commit was not undone")
	}
	fail.Store(false)
	if err := d.flushSessions(); err != nil {
		t.Fatal(err)
	}
	onDisk := readJournal(t, d)
	if _, ok := onDisk["committed"]; ok {
		t.Fatal("the undone change was written")
	}
	if _, ok := onDisk["staged"]; !ok {
		t.Fatal("the staged change was lost")
	}
	// A commit that succeeds writes what was staged before it too.
	d.sessionMu.Lock()
	d.journalSessionLocked("next", journalEntry("next"))
	if err := d.storeSessionLocked("committed", journalEntry("committed")); err != nil {
		t.Fatal(err)
	}
	if got := len(readJournal(t, d)); got != 3 {
		t.Fatalf("%d sessions on disk under the lock, want 3", got)
	}
	d.sessionMu.Unlock()
}

type fakeSpawnProc struct{}

func (fakeSpawnProc) Close() error { return nil }

// A restart whose next run ID cannot be journaled starts no process, and
// leaves the session's launch as it was: no core runs that recovery would
// not know of.
func TestARestartIsJournaledBeforeItSpawns(t *testing.T) {
	d := journalDaemon(t, func(string, []byte) error { return errors.New("disk full") })
	live := journalEntry("s")
	live.Intent, live.RunID = "live", "old"
	d.sessionMu.Lock()
	d.saved["s"] = live
	d.sessionMu.Unlock()

	spawned := false
	j := journalSpawn(d, func(context.Context, session.SpawnRequest) (fakeSpawnProc, error) {
		spawned = true
		return fakeSpawnProc{}, nil
	})
	if _, err := j.Spawn(t.Context(), session.SpawnRequest{SessionID: "s", RunID: "next"}); err == nil {
		t.Fatal("the restart spawned with its run ID not on disk")
	}
	if spawned {
		t.Fatal("a process was spawned")
	}
	if e, _ := d.savedEntry("s"); e.Intent != "live" || e.RunID != "old" {
		t.Fatalf("launch left as %q %q", e.Intent, e.RunID)
	}
}

// A clone of a saved launch shares nothing with it: the journal marshals
// clones off the lock while the lock's holders change the originals. A
// field added to savedSession must be filled here, and cloned.
func TestASavedSessionCloneSharesNothing(t *testing.T) {
	repo, remote := "repo", "remote"
	orig := savedSession{
		RunID: "run", CodexRunID: "codex", Intent: "live", AgentPID: 7, StartID: "start", Run: 4,
		Info: &protocol.SessionInfo{Id: "s", Name: "n", Worktree: &protocol.Worktree{Path: "/w", Branch: "b"}},
		Request: &protocol.OpenSession{Project: "/p", Args: []string{"-x"}, Env: map[string]string{"K": "V"},
			Worktree: &protocol.Worktree{Path: "/w"}},
		TranscriptPath: "/t", ACPSessionID: "acp", OMPTranscriptExpected: true,
		ACP:      &corewire.ACPMeta{Transport: "stdio", AgentSessionID: "a"},
		ACPInit:  json.RawMessage(`{"a":1}`),
		ParentID: "parent", ParentNodeID: "pn", PluginID: "plug", PluginInstallID: 3,
		PinnedRepo: &repo, PinnedRemote: &remote, Sandbox: "workspace",
		Segments:       []transcriptSegment{{Agent: "claude", ConversationID: "c"}},
		PendingHandoff: "h", ForceFresh: true,
		PendingPromotion: &pendingPromotion{Repo: "r", Phase: "preparing", Base: "b", Token: "t"},
		TurnCheckpoint:   &savedTurnCheckpoint{Commit: "c"},
		ResumeHint:       &resume.Hint{Argv: []string{"vim", "f"}, CWD: "/w"},
		WasRunning:       true, Restored: true, WorkDir: "/w", ExternalRemote: true,
		ExemptADBPorts: []int{25038},
	}
	v := reflect.ValueOf(orig)
	for i := range v.NumField() {
		f := v.Type().Field(i)
		if f.IsExported() && v.Field(i).IsZero() {
			t.Fatalf("savedSession.%s is not filled in this test", f.Name)
		}
	}
	before, err := json.Marshal(orig)
	if err != nil {
		t.Fatal(err)
	}
	clone := orig.clone()
	if after, _ := json.Marshal(clone); string(after) != string(before) {
		t.Fatalf("clone differs:\n%s\n%s", after, before)
	}
	mutate(reflect.ValueOf(&clone).Elem())
	if !slices.Equal(clone.ExemptADBPorts, []int{25039}) {
		t.Fatalf("mutate did not mutate clone.ExemptADBPorts in place: got %v, want [25039]", clone.ExemptADBPorts)
	}
	if !slices.Equal(orig.ExemptADBPorts, []int{25038}) {
		t.Fatalf("orig.ExemptADBPorts mutated: got %v, want [25038]", orig.ExemptADBPorts)
	}
	if after, _ := json.Marshal(orig); string(after) != string(before) {
		t.Fatalf("changing the clone changed the original:\n%s\n%s", after, before)
	}
}

var protoMessage = reflect.TypeFor[proto.Message]()

// mutate changes every value reachable from v in place: through pointers,
// slices, maps and messages.
func mutate(v reflect.Value) {
	if v.Kind() == reflect.Pointer && !v.IsNil() && v.Type().Implements(protoMessage) {
		mutateMessage(v.Interface().(proto.Message).ProtoReflect())
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			mutate(v.Elem())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				mutate(v.Field(i))
			}
		}
	case reflect.Slice:
		for i := range v.Len() {
			mutate(v.Index(i))
		}
	case reflect.Map:
		for _, k := range v.MapKeys() {
			e := reflect.New(v.Type().Elem()).Elem()
			e.Set(v.MapIndex(k))
			mutate(e)
			v.SetMapIndex(k, e)
		}
	case reflect.String:
		v.SetString(v.String() + "!")
	case reflect.Bool:
		v.SetBool(!v.Bool())
	case reflect.Int, reflect.Int64, reflect.Int32:
		v.SetInt(v.Int() + 1)
	case reflect.Uint, reflect.Uint64, reflect.Uint32, reflect.Uint8:
		v.SetUint(v.Uint() + 1)
	}
}

func mutateMessage(m protoreflect.Message) {
	var set []protoreflect.FieldDescriptor
	m.Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		set = append(set, fd)
		return true
	})
	for _, fd := range set {
		switch {
		case fd.IsList() && fd.Kind() == protoreflect.StringKind:
			l := m.Mutable(fd).List()
			for i := range l.Len() {
				l.Set(i, protoreflect.ValueOfString(l.Get(i).String()+"!"))
			}
		case fd.IsMap() && fd.MapValue().Kind() == protoreflect.StringKind:
			mp := m.Mutable(fd).Map()
			mp.Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
				mp.Set(k, protoreflect.ValueOfString(v.String()+"!"))
				return true
			})
		case fd.Kind() == protoreflect.MessageKind && !fd.IsList() && !fd.IsMap():
			mutateMessage(m.Mutable(fd).Message())
		case fd.Kind() == protoreflect.StringKind && !fd.IsList():
			m.Set(fd, protoreflect.ValueOfString(m.Get(fd).String()+"!"))
		}
	}
}

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// journalDaemon is a daemon whose sessionstore writes to a temporary
// sessions.v2.json through write.
func journalDaemon(t *testing.T, write func(path string, data []byte) error) (*Daemon, string) {
	t.Helper()
	dir := t.TempDir()
	d := New(&config.Config{NodeID: "node"}, nil)
	d.mcp = nil
	if err := d.loadSessions(dir); err != nil {
		t.Fatal(err)
	}
	d.storeSessions().SetWriteFunc(write)
	return d, filepath.Join(dir, "sessions.v2.json")
}

func readJournal(t *testing.T, path string) map[string]*sessionstore.Record {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := sessionstore.ParseFileV2(data, "node")
	if err != nil {
		t.Fatal(err)
	}
	return f.Records
}

func journalRecord(id string) sessionstore.Record {
	return sessionstore.Record{
		ID: id,
		Def: sessionstore.Definition{
			NodeID:  "node",
			Agent:   "shell",
			Request: &protocol.OpenSession{Project: "/p/" + id},
		},
		Meta:  sessionstore.Meta{Name: id},
		Place: sessionstore.Place{Project: "/p/" + id},
	}
}

// While sessions.v2.json is being written, Store.mu is NOT held: readers and
// listSessions proceed without blocking, and the change is on disk once Update
// returns.
func TestTheJournalIsWrittenOffTheSessionLock(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	d, path := journalDaemon(t, func(p string, data []byte) error {
		once.Do(func() {
			close(entered)
			<-release
		})
		return fsutil.Write(p, data)
	})

	updated := make(chan struct{})
	go func() {
		defer close(updated)
		d.storeSessions().Update(func(records map[string]*sessionstore.Record) bool {
			r := journalRecord("a")
			records["a"] = r.Clone()
			return true
		})
	}()
	<-entered

	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, ok := d.savedRecord("a"); !ok {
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
	case <-updated:
		t.Fatal("Update returned before its change was written")
	default:
	}
	close(release)
	<-updated
	if _, ok := readJournal(t, path)["a"]; !ok {
		t.Fatal("the change is not on disk once Update returned")
	}
}

// Changes updated while a write is under way are written together, by one
// coalesced write of the latest generation.
func TestJournalWritesCoalesce(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var writes atomic.Int32
	d, path := journalDaemon(t, func(p string, data []byte) error {
		if writes.Add(1) == 1 {
			close(entered)
			<-release
		}
		return fsutil.Write(p, data)
	})
	var wg sync.WaitGroup
	wg.Go(func() {
		d.storeSessions().Update(func(records map[string]*sessionstore.Record) bool {
			r := journalRecord("first")
			records["first"] = r.Clone()
			return true
		})
	})
	<-entered
	// n more changes, each Update waiting behind the first write.
	const n = 8
	for i := range n {
		id := fmt.Sprint(i)
		wg.Go(func() {
			d.storeSessions().Update(func(records map[string]*sessionstore.Record) bool {
				r := journalRecord(id)
				records[id] = r.Clone()
				return true
			})
		})
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		if d.storeSessions().RecordCount() == n+1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d records staged, want %d", d.storeSessions().RecordCount(), n+1)
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()
	if got := writes.Load(); got != 2 {
		t.Fatalf("%d writes, want the first and one coalesced write of the rest", got)
	}
	if got := len(readJournal(t, path)); got != n+1 {
		t.Fatalf("%d sessions on disk, want %d", got, n+1)
	}
}

// However the writes of concurrent changes interleave, none replaces a
// later generation with an earlier one, and the last on disk has them all.
func TestJournalNeverWritesAnOlderGeneration(t *testing.T) {
	var mu sync.Mutex
	var written []int
	d, path := journalDaemon(t, func(p string, data []byte) error {
		f, err := sessionstore.ParseFileV2(data, "node")
		if err != nil {
			return err
		}
		mu.Lock()
		written = append(written, len(f.Records))
		mu.Unlock()
		return fsutil.Write(p, data)
	})
	const n = 64
	var wg sync.WaitGroup
	for i := range n {
		id := fmt.Sprint(i)
		wg.Go(func() {
			d.storeSessions().Update(func(records map[string]*sessionstore.Record) bool {
				r := journalRecord(id)
				records[id] = r.Clone()
				return true
			})
			if _, ok := d.savedRecord(id); !ok {
				t.Errorf("session %s lost", id)
			}
		})
		wg.Go(func() { _ = d.listSessions() })
	}
	wg.Wait()
	for i := 1; i < len(written); i++ {
		if written[i] <= written[i-1] {
			t.Fatalf("write %d had %d sessions after one with %d: %v", i, written[i], written[i-1], written)
		}
	}
	if got := len(readJournal(t, path)); got != n {
		t.Fatalf("%d sessions on disk, want %d", got, n)
	}
}

// A write that fails stays pending: flushSessions, as the daemon's exit
// does, writes it.
func TestAFailedJournalWriteIsRetried(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	d, path := journalDaemon(t, func(p string, data []byte) error {
		if fail.Load() {
			return errors.New("disk full")
		}
		return fsutil.Write(p, data)
	})
	d.storeSessions().Update(func(records map[string]*sessionstore.Record) bool {
		r := journalRecord("a")
		records["a"] = r.Clone()
		return true
	})
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a failed write left %v", err)
	}
	if err := d.flushSessions(); err == nil {
		t.Fatal("flushSessions reported no error with the disk still failing")
	}
	fail.Store(false)
	if err := d.flushSessions(); err != nil {
		t.Fatal(err)
	}
	if _, ok := readJournal(t, path)["a"]; !ok {
		t.Fatal("the retried write lost the change")
	}
}

// A COW Commit whose disk write fails leaves zero uncommitted changes in memory
// or on disk, while a change staged via Update before it still flushes cleanly.
func TestAFailedCommitLeavesNothingToWrite(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	d, path := journalDaemon(t, func(p string, data []byte) error {
		if fail.Load() {
			return errors.New("disk full")
		}
		return fsutil.Write(p, data)
	})
	d.storeSessions().Update(func(records map[string]*sessionstore.Record) bool {
		r := journalRecord("staged")
		records["staged"] = r.Clone()
		return true
	})
	lease, err := d.storeSessions().AcquireLease(t.Context(), "committed", sessionstore.LeaseStart)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		_, serr := tx.SeedRecord(lease, journalRecord("committed"))
		return serr
	}); err == nil {
		t.Fatal("the commit reported no error")
	}
	if _, ok := d.savedRecord("committed"); ok {
		t.Fatal("the failed COW commit leaked into memory")
	}
	fail.Store(false)
	if err := d.flushSessions(); err != nil {
		t.Fatal(err)
	}
	onDisk := readJournal(t, path)
	if _, ok := onDisk["committed"]; ok {
		t.Fatal("the failed commit change was written")
	}
	if _, ok := onDisk["staged"]; !ok {
		t.Fatal("the staged change was lost")
	}
	// A commit that succeeds writes what was staged before it too.
	d.storeSessions().StageUpdate(func(records map[string]*sessionstore.Record) bool {
		r := journalRecord("next")
		records["next"] = r.Clone()
		return true
	})
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		_, serr := tx.SeedRecord(lease, journalRecord("committed"))
		return serr
	}); err != nil {
		t.Fatal(err)
	}
	lease.Release()
	if got := len(readJournal(t, path)); got != 3 {
		t.Fatalf("%d sessions on disk after commit, want 3", got)
	}
}

type fakeSpawnProc struct{}

func (fakeSpawnProc) Close() error { return nil }

// A restart whose next run ID cannot be journaled starts no process, and
// leaves the session's run state as it was: no core runs that recovery would
// not know of.
func TestARestartIsJournaledBeforeItSpawns(t *testing.T) {
	var fail atomic.Bool
	d, _ := journalDaemon(t, func(p string, data []byte) error {
		if fail.Load() {
			return errors.New("disk full")
		}
		return fsutil.Write(p, data)
	})
	_, run := seedTestRecordWithRun(t, d, journalRecord("s"), sessionstore.PhaseLive, sessionstore.ExecState{RunID: "old"})
	fail.Store(true)

	spawned := false
	j := journalSpawn(d, run, func(context.Context, session.SpawnRequest) (fakeSpawnProc, error) {
		spawned = true
		return fakeSpawnProc{}, nil
	})
	if _, err := j.Spawn(t.Context(), session.SpawnRequest{SessionID: "s", RunID: "next"}); err == nil {
		t.Fatal("the restart spawned with its run ID not on disk")
	}
	if spawned {
		t.Fatal("a process was spawned")
	}
	if rp, ok := d.storeSessions().RunPersist("s"); !ok || rp.Phase != sessionstore.PhaseLive || rp.Exec.RunID != "old" {
		t.Fatalf("run left as ok=%v %+v", ok, rp)
	}
}

// Clones of sessionstore.Record and sessionstore.RunPersist share nothing with
// the original: COW snapshots marshal clones off Store.mu while writers mutate
// subsequent generations.
func TestASavedSessionCloneSharesNothing(t *testing.T) {
	repo, remote := "repo", "remote"
	now := time.Now().UTC().Truncate(time.Second)
	exitCode := int64(2)
	origRec := sessionstore.Record{
		ID:  "s",
		Rev: 5,
		Def: sessionstore.Definition{
			Request: &protocol.OpenSession{
				Project:  "/p",
				Args:     []string{"-x"},
				Env:      map[string]string{"K": "V"},
				Worktree: &protocol.Worktree{Path: "/w"},
			},
			NodeID:          "node",
			Agent:           "claude",
			Profile:         "prof",
			Protocol:        "pty",
			Headless:        true,
			Sandbox:         "workspace",
			ParentID:        "parent",
			ParentNodeID:    "pn",
			PluginID:        "plug",
			PluginInstallID: 3,
			PinnedRepo:      &repo,
			PinnedRemote:    &remote,
			ExternalRemote:  true,
		},
		Meta: sessionstore.Meta{
			Name:      "n",
			AutoTitle: "auto",
			Title:     "title",
			Rev:       2,
		},
		Place: sessionstore.Place{
			Project:        "/p",
			Worktree:       &protocol.Worktree{Path: "/w", Branch: "b"},
			PromotionToken: "tok",
		},
		Conv: sessionstore.Conversation{
			ConversationID:        "conv",
			TranscriptPath:        "/t",
			ACPSessionID:          "acp",
			OMPTranscriptExpected: true,
			Segments:              []sessionstore.TranscriptSegment{{Agent: "claude", ConversationID: "c"}},
			LastMessage:           &now,
		},
		Provider: sessionstore.ProviderState{
			Controls: &protocol.AgentControls{Models: []string{"m"}},
			Goal:     &protocol.GoalStatus{Text: "g"},
			FastMode: true,
			Cols:     113,
			Rows:     37,
			Turns:    4,
			Rev:      3,
		},
		Restore: sessionstore.RestorePolicy{
			WasRunning: true,
			Hint:       &resume.Hint{Argv: []string{"vim", "f"}, CWD: "/w"},
			Restored:   true,
			WorkDir:    "/w",
			Rev:        1,
		},
		Outbox: sessionstore.Outbox{
			PendingHandoff: "h",
			ForceFresh:     true,
		},
		Checkpoint: &sessionstore.TurnCheckpoint{
			Commit:      "c",
			WorktreeKey: "wk",
			CreatedAt:   123,
			Captured:    true,
			Disabled:    "none",
			Seq:         9,
		},
		Last: sessionstore.LastRun{
			StartedAt: &now,
			EndedAt:   &now,
			ExitCode:  &exitCode,
		},
	}
	v := reflect.ValueOf(origRec)
	for i := range v.NumField() {
		f := v.Type().Field(i)
		if f.IsExported() && v.Field(i).IsZero() {
			t.Fatalf("Record.%s is not filled in this test", f.Name)
		}
	}
	before, err := json.Marshal(origRec)
	if err != nil {
		t.Fatal(err)
	}
	cloneRec := origRec.Clone()
	if after, _ := json.Marshal(cloneRec); string(after) != string(before) {
		t.Fatalf("Record clone differs:\n%s\n%s", after, before)
	}
	mutate(reflect.ValueOf(cloneRec).Elem())
	if after, _ := json.Marshal(origRec); string(after) != string(before) {
		t.Fatalf("mutating Record clone changed original:\n%s\n%s", after, before)
	}

	origRun := sessionstore.RunPersist{
		SessionID: "s",
		Phase:     sessionstore.PhaseLive,
		Launch:    origRec.Def.Clone(),
		Place:     origRec.Place.Clone(),
		Exec: sessionstore.ExecState{
			RunID:          "run",
			CodexRunID:     "codex",
			AgentPID:       7,
			ACP:            &corewire.ACPMeta{Transport: "stdio", AgentSessionID: "a"},
			ACPInit:        json.RawMessage(`{"a":1}`),
			ExemptADBPorts: []int{25038},
		},
	}
	beforeRun, err := json.Marshal(origRun)
	if err != nil {
		t.Fatal(err)
	}
	cloneRun := origRun.Clone()
	if after, _ := json.Marshal(cloneRun); string(after) != string(beforeRun) {
		t.Fatalf("RunPersist clone differs:\n%s\n%s", after, beforeRun)
	}
	mutate(reflect.ValueOf(&cloneRun).Elem())
	if !slices.Equal(cloneRun.Exec.ExemptADBPorts, []int{25039}) {
		t.Fatalf("mutate did not mutate cloneRun.Exec.ExemptADBPorts in place: got %v, want [25039]", cloneRun.Exec.ExemptADBPorts)
	}
	if !slices.Equal(origRun.Exec.ExemptADBPorts, []int{25038}) {
		t.Fatalf("origRun.Exec.ExemptADBPorts mutated: got %v, want [25038]", origRun.Exec.ExemptADBPorts)
	}
	if after, _ := json.Marshal(origRun); string(after) != string(beforeRun) {
		t.Fatalf("mutating RunPersist clone changed original:\n%s\n%s", after, beforeRun)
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
	case reflect.String:
		if v.CanSet() {
			v.SetString(v.String() + "!")
		}
	case reflect.Bool:
		if v.CanSet() {
			v.SetBool(!v.Bool())
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if v.CanSet() {
			v.SetInt(v.Int() + 1)
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if v.CanSet() {
			v.SetUint(v.Uint() + 1)
		}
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
			val := v.MapIndex(k)
			if val.Kind() == reflect.String {
				v.SetMapIndex(k, reflect.ValueOf(val.String()+"!"))
			}
		}
	}
}

func mutateMessage(m protoreflect.Message) {
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsList():
			list := v.List()
			for i := range list.Len() {
				if fd.Kind() == protoreflect.StringKind {
					list.Set(i, protoreflect.ValueOfString(list.Get(i).String()+"!"))
				}
			}
		case fd.IsMap():
			mp := v.Map()
			mp.Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
				if fd.MapValue().Kind() == protoreflect.StringKind {
					mp.Set(k, protoreflect.ValueOfString(mv.String()+"!"))
				}
				return true
			})
		case fd.Kind() == protoreflect.MessageKind:
			mutateMessage(v.Message())
		case fd.Kind() == protoreflect.StringKind:
			m.Set(fd, protoreflect.ValueOfString(v.String()+"!"))
		case fd.Kind() == protoreflect.BoolKind:
			m.Set(fd, protoreflect.ValueOfBool(!v.Bool()))
		}
		return true
	})
}

package sessionstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const homunNodeID = "node-homun"

var (
	homunParSessions   = []string{"s0", "s1"}
	homunCrashSessions = []string{"s0", "s1", "s2"}
	homunAgents        = []string{"agent-a", "agent-b"}
	homunSandboxes     = []string{"", "workspace-ssh", "workspace"}
	homunNonCloseKinds = []LeaseKind{LeaseStart, LeaseSwitch, LeasePromote, LeaseSleep, LeaseResume}
	homunAllLeaseKinds = []LeaseKind{LeaseStart, LeaseSwitch, LeasePromote, LeaseSleep, LeaseResume, LeaseClose}
	homunBaseTime      = time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
)

// atomicWriteNoSync writes data atomically via temp file + rename in the same
// directory (no fsync so parallel PBT stays fast under -race) and optionally
// yields before renaming to widen the off-Store.mu window during Commit/Update.
func atomicWriteNoSync(path string, data []byte, yield bool) error {
	if yield {
		runtime.Gosched()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".sessions.v2.tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func canonicalV2Equal(label, nodeID string, recsA map[string]*Record, runsA map[string]RunPersist, recsB map[string]*Record, runsB map[string]RunPersist) error {
	bA, err := marshalFileV2(nodeID, recsA, runsA)
	if err != nil {
		return fmt.Errorf("%s: marshal A: %w", label, err)
	}
	bB, err := marshalFileV2(nodeID, recsB, runsB)
	if err != nil {
		return fmt.Errorf("%s: marshal B: %w", label, err)
	}
	decA := json.NewDecoder(bytes.NewReader(bA))
	decA.UseNumber()
	var vA any
	if err := decA.Decode(&vA); err != nil {
		return fmt.Errorf("%s: decode A: %w", label, err)
	}
	decB := json.NewDecoder(bytes.NewReader(bB))
	decB.UseNumber()
	var vB any
	if err := decB.Decode(&vB); err != nil {
		return fmt.Errorf("%s: decode B: %w", label, err)
	}
	if !reflect.DeepEqual(vA, vB) {
		return fmt.Errorf("%s mismatch:\n--- A ---\n%s\n--- B ---\n%s", label, bA, bB)
	}
	return nil
}

func checkStoppedInfoClean(recs map[string]*Record, nodeID string) error {
	for id, rec := range recs {
		info := SynthesizeStoppedInfo(rec, nodeID)
		if info == nil || info.State != protocol.StateStopped || info.Busy || info.Idle ||
			info.Status != "" || info.StatusAt != nil || info.LastOutput != nil ||
			info.Approval != nil || info.Dialog != nil || info.AuthError != nil ||
			info.ProgramStatus != nil || len(info.Tasks) != 0 || info.Caps != 0 {
			return fmt.Errorf("SynthesizeStoppedInfo(%s) leaked ephemeral UI state: %+v", id, info)
		}
	}
	return nil
}

// ============================================================================
// 1. Concurrent Lease, Lifecycle, Mutation & Shutdown Linearizability
// ============================================================================

type parSUT struct {
	dir   string
	store *Store

	mu          sync.Mutex
	nextLeaseID int
	leases      map[int]*Lease
	nextRunID   int
	runs        map[int]*Run
}

func newParSUT() *parSUT {
	dir, err := os.MkdirTemp("", "sessionstore-homun-par-*")
	if err != nil {
		panic(fmt.Sprintf("mkdirtemp: %v", err))
	}
	s := New(homunNodeID, testLogger())
	s.SetWriteFunc(func(path string, data []byte) error {
		return atomicWriteNoSync(path, data, true)
	})
	if _, err := s.Load(dir, homunNodeID); err != nil {
		_ = os.RemoveAll(dir)
		panic(fmt.Sprintf("load empty dir: %v", err))
	}
	// Seed s0 as an initial committed record while leaving s1 uncreated so
	// concurrent workers immediately exercise both existing-record mutations
	// (SetName/SetTitles/SetCheckpoint/Move/CommitSwitch) and fresh-session
	// creation/missing-record rejection on s1.
	seedLease, ok, err := s.TryAcquireLease("s0", LeaseStart)
	if err != nil || !ok {
		_ = os.RemoveAll(dir)
		panic(fmt.Sprintf("seed lease: ok=%v err=%v", ok, err))
	}
	if err := s.Commit(func(tx *Tx) error {
		_, err := tx.SeedRecord(seedLease, Record{
			ID:    "s0",
			Def:   Definition{NodeID: homunNodeID, Agent: "agent-a", Sandbox: ""},
			Meta:  Meta{Name: "seed-s0"},
			Place: Place{Project: "/p/a"},
			Conv:  Conversation{ConversationID: "conv-seed"},
		})
		return err
	}); err != nil {
		seedLease.Release()
		_ = os.RemoveAll(dir)
		panic(fmt.Sprintf("seed record: %v", err))
	}
	seedLease.Release()
	return &parSUT{
		dir:    dir,
		store:  s,
		leases: map[int]*Lease{},
		runs:   map[int]*Run{},
	}
}

func (p *parSUT) close() {
	p.mu.Lock()
	ls := make([]*Lease, 0, len(p.leases))
	for _, l := range p.leases {
		ls = append(ls, l)
	}
	p.mu.Unlock()
	for _, l := range ls {
		l.Release()
	}
	_ = os.RemoveAll(p.dir)
}

func (p *parSUT) registerLease(l *Lease) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextLeaseID++
	id := p.nextLeaseID
	p.leases[id] = l
	return id
}

func (p *parSUT) getLease(id int) *Lease {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.leases[id]
}

func (p *parSUT) registerRun(r *Run) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextRunID++
	id := p.nextRunID
	p.runs[id] = r
	return id
}

func (p *parSUT) getRun(id int) *Run {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.runs[id]
}

type parLease struct {
	SessionID string
	Kind      LeaseKind
	Active    bool
}

type parRun struct {
	SessionID string
}

type parRunState struct {
	RunID   int
	Phase   RunPhase
	Agent   string
	Sandbox string
	Project string
	RunTag  string
}

type parRecord struct {
	Agent          string
	Sandbox        string
	Name           string
	UserNamed      bool
	AutoTitle      string
	Title          string
	Project        string
	ExtraDirs      []string
	PromotionToken string
	ConvID         string
	PendingHandoff string
	ForceFresh     bool
	SegmentCount   int
	HasCheckpoint  bool
	CPCommit       string
	CPSeq          uint64
	CPCaptured     bool
	WasRunning     bool
	HasExitCode    bool
	ExitCode       int64
}

func (r parRecord) clone() parRecord {
	r.ExtraDirs = slices.Clone(r.ExtraDirs)
	return r
}

func (r parRecord) equal(o parRecord) bool {
	return r.Agent == o.Agent &&
		r.Sandbox == o.Sandbox &&
		r.Name == o.Name &&
		r.UserNamed == o.UserNamed &&
		r.AutoTitle == o.AutoTitle &&
		r.Title == o.Title &&
		r.Project == o.Project &&
		slices.Equal(r.ExtraDirs, o.ExtraDirs) &&
		r.PromotionToken == o.PromotionToken &&
		r.ConvID == o.ConvID &&
		r.PendingHandoff == o.PendingHandoff &&
		r.ForceFresh == o.ForceFresh &&
		r.SegmentCount == o.SegmentCount &&
		r.HasCheckpoint == o.HasCheckpoint &&
		r.CPCommit == o.CPCommit &&
		r.CPSeq == o.CPSeq &&
		r.CPCaptured == o.CPCaptured &&
		r.WasRunning == o.WasRunning &&
		r.HasExitCode == o.HasExitCode &&
		r.ExitCode == o.ExitCode
}

type parModel struct {
	ShuttingDown   bool
	ActiveLeases   stateful.Bundle[int]
	ReleasedLeases stateful.Bundle[int]
	AllLeases      stateful.Bundle[int]
	LeaseInfo      map[int]parLease
	ActiveLease    map[string]int
	StartingRuns   stateful.Bundle[int]
	AllRuns        stateful.Bundle[int]
	RunInfo        map[int]parRun
	ActiveRun      map[string]parRunState
	Records        map[string]parRecord
}

func newParModel() parModel {
	return parModel{
		LeaseInfo:   map[int]parLease{},
		ActiveLease: map[string]int{},
		RunInfo:     map[int]parRun{},
		ActiveRun:   map[string]parRunState{},
		Records: map[string]parRecord{
			"s0": {
				Agent:   "agent-a",
				Sandbox: "",
				Name:    "seed-s0",
				Project: "/p/a",
				ConvID:  "conv-seed",
			},
		},
	}
}

func cloneParModel(m parModel) parModel {
	out := parModel{
		ShuttingDown:   m.ShuttingDown,
		ActiveLeases:   m.ActiveLeases.Clone(),
		ReleasedLeases: m.ReleasedLeases.Clone(),
		AllLeases:      m.AllLeases.Clone(),
		LeaseInfo:      maps.Clone(m.LeaseInfo),
		ActiveLease:    maps.Clone(m.ActiveLease),
		StartingRuns:   m.StartingRuns.Clone(),
		AllRuns:        m.AllRuns.Clone(),
		RunInfo:        maps.Clone(m.RunInfo),
		ActiveRun:      maps.Clone(m.ActiveRun),
		Records:        make(map[string]parRecord, len(m.Records)),
	}
	for k, v := range m.Records {
		out.Records[k] = v.clone()
	}
	return out
}

func equalParModel(a, b parModel) bool {
	if a.ShuttingDown != b.ShuttingDown ||
		len(a.ActiveLease) != len(b.ActiveLease) ||
		len(a.LeaseInfo) != len(b.LeaseInfo) ||
		len(a.RunInfo) != len(b.RunInfo) ||
		len(a.ActiveRun) != len(b.ActiveRun) ||
		len(a.Records) != len(b.Records) {
		return false
	}
	if !maps.Equal(a.ActiveLease, b.ActiveLease) ||
		!maps.Equal(a.LeaseInfo, b.LeaseInfo) ||
		!maps.Equal(a.RunInfo, b.RunInfo) ||
		!maps.Equal(a.ActiveRun, b.ActiveRun) {
		return false
	}
	for k, ra := range a.Records {
		rb, ok := b.Records[k]
		if !ok || !ra.equal(rb) {
			return false
		}
	}
	return true
}

func hashParModel(m parModel) uint64 {
	h := fnv.New64a()
	writeStr := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	writeU64 := func(v uint64) {
		var buf [8]byte
		for i := range 8 {
			buf[i] = byte(v >> (8 * i))
		}
		_, _ = h.Write(buf[:])
	}
	writeBool := func(b bool) {
		if b {
			_, _ = h.Write([]byte{1})
		} else {
			_, _ = h.Write([]byte{0})
		}
	}

	writeBool(m.ShuttingDown)

	lids := make([]int, 0, len(m.LeaseInfo))
	for id := range m.LeaseInfo {
		lids = append(lids, id)
	}
	slices.Sort(lids)
	for _, id := range lids {
		li := m.LeaseInfo[id]
		writeU64(uint64(id))
		writeStr(li.SessionID)
		writeStr(string(li.Kind))
		writeBool(li.Active)
	}

	rids := make([]int, 0, len(m.RunInfo))
	for id := range m.RunInfo {
		rids = append(rids, id)
	}
	slices.Sort(rids)
	for _, id := range rids {
		writeU64(uint64(id))
		writeStr(m.RunInfo[id].SessionID)
	}

	for _, sid := range homunParSessions {
		writeStr(sid)
		writeU64(uint64(m.ActiveLease[sid]))
		if ar, ok := m.ActiveRun[sid]; ok {
			writeBool(true)
			writeU64(uint64(ar.RunID))
			writeStr(string(ar.Phase))
			writeStr(ar.Agent)
			writeStr(ar.Sandbox)
			writeStr(ar.Project)
			writeStr(ar.RunTag)
		} else {
			writeBool(false)
		}
		if rec, ok := m.Records[sid]; ok {
			writeBool(true)
			writeStr(rec.Agent)
			writeStr(rec.Sandbox)
			writeStr(rec.Name)
			writeBool(rec.UserNamed)
			writeStr(rec.AutoTitle)
			writeStr(rec.Title)
			writeStr(rec.Project)
			writeU64(uint64(len(rec.ExtraDirs)))
			for _, d := range rec.ExtraDirs {
				writeStr(d)
			}
			writeStr(rec.PromotionToken)
			writeStr(rec.ConvID)
			writeStr(rec.PendingHandoff)
			writeBool(rec.ForceFresh)
			writeU64(uint64(rec.SegmentCount))
			writeBool(rec.HasCheckpoint)
			writeStr(rec.CPCommit)
			writeU64(rec.CPSeq)
			writeBool(rec.CPCaptured)
			writeBool(rec.WasRunning)
			writeBool(rec.HasExitCode)
			writeU64(uint64(rec.ExitCode))
		} else {
			writeBool(false)
		}
	}
	return h.Sum64()
}

func (m parModel) isLeaseActive(lid int) (parLease, bool) {
	info, ok := m.LeaseInfo[lid]
	if !ok || !info.Active {
		return parLease{}, false
	}
	return info, true
}

func compareParModelToLive(m parModel, liveRecs map[string]*Record, liveRuns map[string]RunPersist) error {
	if len(liveRecs) != len(m.Records) {
		return fmt.Errorf("record count live=%d model=%d", len(liveRecs), len(m.Records))
	}
	for sid, want := range m.Records {
		got, ok := liveRecs[sid]
		if !ok || got == nil {
			return fmt.Errorf("missing live record %q", sid)
		}
		gotExtra := got.Place.ExtraDirs
		if len(gotExtra) == 0 {
			gotExtra = nil
		}
		wantExtra := want.ExtraDirs
		if len(wantExtra) == 0 {
			wantExtra = nil
		}
		if got.Def.Agent != want.Agent ||
			got.Def.Sandbox != want.Sandbox ||
			got.Meta.Name != want.Name ||
			got.Meta.UserNamed != want.UserNamed ||
			got.Meta.AutoTitle != want.AutoTitle ||
			got.Meta.Title != want.Title ||
			got.Place.Project != want.Project ||
			!slices.Equal(gotExtra, wantExtra) ||
			got.Place.PromotionToken != want.PromotionToken ||
			got.Conv.ConversationID != want.ConvID ||
			got.Outbox.PendingHandoff != want.PendingHandoff ||
			got.Outbox.ForceFresh != want.ForceFresh ||
			len(got.Conv.Segments) != want.SegmentCount ||
			got.Restore.WasRunning != want.WasRunning {
			return fmt.Errorf("record %q mismatch:\ngot  = %+v\nwant = %+v", sid, got, want)
		}
		if want.HasCheckpoint {
			if got.Checkpoint == nil ||
				got.Checkpoint.Commit != want.CPCommit ||
				got.Checkpoint.Seq != want.CPSeq ||
				got.Checkpoint.Captured != want.CPCaptured {
				return fmt.Errorf("record %q checkpoint mismatch: got=%+v want=(%q, seq=%d, cap=%v)",
					sid, got.Checkpoint, want.CPCommit, want.CPSeq, want.CPCaptured)
			}
		} else if got.Checkpoint != nil {
			return fmt.Errorf("record %q unexpected checkpoint: %+v", sid, got.Checkpoint)
		}
		if want.HasExitCode {
			if got.Last.ExitCode == nil || *got.Last.ExitCode != want.ExitCode {
				return fmt.Errorf("record %q exit code mismatch: got=%v want=%d", sid, got.Last.ExitCode, want.ExitCode)
			}
		} else if got.Last.ExitCode != nil {
			return fmt.Errorf("record %q unexpected exit code: %d", sid, *got.Last.ExitCode)
		}
	}

	if len(liveRuns) != len(m.ActiveRun) {
		return fmt.Errorf("run count live=%d model=%d", len(liveRuns), len(m.ActiveRun))
	}
	for sid, want := range m.ActiveRun {
		got, ok := liveRuns[sid]
		if !ok {
			return fmt.Errorf("missing live run %q", sid)
		}
		if got.Phase != want.Phase ||
			got.Launch.Agent != want.Agent ||
			got.Launch.Sandbox != want.Sandbox ||
			got.Place.Project != want.Project ||
			got.Exec.RunID != want.RunTag {
			return fmt.Errorf("run %q mismatch: got=%+v want=%+v", sid, got, want)
		}
	}
	return nil
}

func TestSessionStoreConcurrentLinearizabilityHomun(t *testing.T) {
	type leaseReq struct {
		SessionID string
		Kind      LeaseKind
	}
	type acqReq struct {
		SessionID   string
		Kind        LeaseKind
		PreCanceled bool
	}
	type tryLeaseRes struct {
		LeaseID int
		OK      bool
		Err     error
	}
	type acqLeaseRes struct {
		LeaseID int
		Err     error
	}
	type beginArgs struct {
		Agent   string
		Sandbox string
		Project string
		RunTag  string
	}
	type beginRes struct {
		RunID int
		Err   error
	}
	type commitArgs struct {
		LeaseID         int
		Agent           string
		Sandbox         string
		Project         string
		InitialName     string
		ConvID          string
		RunTag          string
		ClearForceFresh bool
	}
	type abortArgs struct {
		LeaseID int
	}
	type endArgs struct {
		RunID        int
		UseRun       bool
		ExitCode     int64
		ClearRestore bool
	}
	type nameArgs struct {
		SessionID string
		Name      string
	}
	type titleArgs struct {
		SessionID string
		AutoTitle string
		Title     string
	}
	type cpArgs struct {
		SessionID string
		Commit    string
		Seq       uint64
		Captured  bool
	}
	type moveArgs struct {
		ExpectedProject string
		Project         string
		ExtraDirs       []string
		Token           string
		Handoff         string
		ForceFresh      bool
	}
	type switchArgs struct {
		Agent      string
		Sandbox    string
		ConvID     string
		Handoff    string
		ForceFresh bool
		Segments   []TranscriptSegment
	}

	sidGen := gen.OneOf(homunParSessions...)
	agentGen := gen.OneOf(homunAgents...)
	sandboxGen := gen.OneOf(homunSandboxes...)
	kindGen := gen.OneOf(homunAllLeaseKinds...)

	leaseReqGen := homun.Custom(func(s *homun.Source) leaseReq {
		return leaseReq{
			SessionID: s.Draw(sidGen),
			Kind:      s.Draw(kindGen),
		}
	})
	acqReqGen := homun.Custom(func(s *homun.Source) acqReq {
		return acqReq{
			SessionID:   s.Draw(sidGen),
			Kind:        s.Draw(kindGen),
			PreCanceled: s.Draw(gen.Bool()),
		}
	})
	beginArgsGen := homun.Custom(func(s *homun.Source) beginArgs {
		return beginArgs{
			Agent:   s.Draw(agentGen),
			Sandbox: s.Draw(sandboxGen),
			Project: s.Draw(gen.OneOf("/p/a", "/p/b")),
			RunTag:  s.Draw(gen.OneOf("r1", "r2", "r3")),
		}
	})
	nameArgsGen := homun.Custom(func(s *homun.Source) nameArgs {
		return nameArgs{
			SessionID: s.Draw(sidGen),
			Name:      s.Draw(gen.OneOf("alpha", "beta", "gamma")),
		}
	})
	titleArgsGen := homun.Custom(func(s *homun.Source) titleArgs {
		return titleArgs{
			SessionID: s.Draw(sidGen),
			AutoTitle: s.Draw(gen.OneOf("", "auto-1", "auto-2")),
			Title:     s.Draw(gen.OneOf("", "title-1", "title-2")),
		}
	})
	cpArgsGen := homun.Custom(func(s *homun.Source) cpArgs {
		return cpArgs{
			SessionID: s.Draw(sidGen),
			Commit:    s.Draw(gen.OneOf("c1", "c2", "c3")),
			Seq:       s.Draw(gen.UintRange[uint64](1, 4)),
			Captured:  s.Draw(gen.Bool()),
		}
	})
	moveArgsGen := homun.Custom(func(s *homun.Source) moveArgs {
		return moveArgs{
			ExpectedProject: s.Draw(gen.OneOf("", "/p/a", "/p/b")),
			Project:         s.Draw(gen.OneOf("/p/a", "/p/b", "/p/wt1")),
			ExtraDirs:       s.Draw(gen.SliceOf(gen.OneOf("/ext/1", "/ext/2"), 0, 2)),
			Token:           s.Draw(gen.OneOf("tok-1", "tok-2")),
			Handoff:         s.Draw(gen.OneOf("", "ho-1", "ho-2")),
			ForceFresh:      s.Draw(gen.Bool()),
		}
	})
	switchArgsGen := homun.Custom(func(s *homun.Source) switchArgs {
		segCount := s.Draw(gen.IntRange(0, 2))
		segs := make([]TranscriptSegment, segCount)
		for i := range segCount {
			segs[i] = TranscriptSegment{
				Agent:          s.Draw(agentGen),
				ConversationID: fmt.Sprintf("seg-%d", i),
				SwitchedAt:     homunBaseTime,
			}
		}
		return switchArgs{
			Agent:      s.Draw(agentGen),
			Sandbox:    s.Draw(sandboxGen),
			ConvID:     s.Draw(gen.OneOf("sw-1", "sw-2")),
			Handoff:    s.Draw(gen.OneOf("", "swho-1")),
			ForceFresh: s.Draw(gen.Bool()),
			Segments:   segs,
		}
	})

	tryAcquireRule := stateful.StaticRule("TryAcquireLease", 18, leaseReqGen,
		func(sut *parSUT, req leaseReq) tryLeaseRes {
			l, ok, err := sut.store.TryAcquireLease(req.SessionID, req.Kind)
			if err != nil || !ok {
				return tryLeaseRes{OK: ok, Err: err}
			}
			return tryLeaseRes{LeaseID: sut.registerLease(l), OK: true}
		},
		func(m *parModel, req leaseReq, res tryLeaseRes) error {
			if m.ShuttingDown && req.Kind != LeaseClose {
				if !errors.Is(res.Err, ErrShuttingDown) || res.OK || res.LeaseID != 0 {
					return fmt.Errorf("TryAcquireLease(%s,%s) during shutdown: got=(id=%d,ok=%v,err=%v), want ErrShuttingDown",
						req.SessionID, req.Kind, res.LeaseID, res.OK, res.Err)
				}
				return nil
			}
			if res.Err != nil {
				return fmt.Errorf("TryAcquireLease(%s,%s) unexpected err: %v", req.SessionID, req.Kind, res.Err)
			}
			if m.ActiveLease[req.SessionID] != 0 {
				if res.OK || res.LeaseID != 0 {
					return fmt.Errorf("TryAcquireLease(%s,%s) violated mutex: acquired id=%d while active=%d",
						req.SessionID, req.Kind, res.LeaseID, m.ActiveLease[req.SessionID])
				}
				return nil
			}
			if !res.OK || res.LeaseID == 0 {
				return fmt.Errorf("TryAcquireLease(%s,%s) failed on free session: got=(id=%d,ok=%v)",
					req.SessionID, req.Kind, res.LeaseID, res.OK)
			}
			m.ActiveLeases.Add(res.LeaseID)
			m.AllLeases.Add(res.LeaseID)
			m.LeaseInfo[res.LeaseID] = parLease{SessionID: req.SessionID, Kind: req.Kind, Active: true}
			m.ActiveLease[req.SessionID] = res.LeaseID
			return nil
		},
	)

	acquireLeaseRule := stateful.StaticRule("AcquireLease", 8, acqReqGen,
		func(sut *parSUT, req acqReq) acqLeaseRes {
			var ctx context.Context
			var cancel context.CancelFunc
			if req.PreCanceled {
				ctx, cancel = context.WithCancel(context.Background())
				cancel()
			} else {
				ctx, cancel = context.WithTimeout(context.Background(), 2*time.Millisecond)
			}
			defer cancel()
			l, err := sut.store.AcquireLease(ctx, req.SessionID, req.Kind)
			if err != nil {
				return acqLeaseRes{Err: err}
			}
			return acqLeaseRes{LeaseID: sut.registerLease(l)}
		},
		func(m *parModel, req acqReq, res acqLeaseRes) error {
			if m.ShuttingDown && req.Kind != LeaseClose {
				if !errors.Is(res.Err, ErrShuttingDown) || res.LeaseID != 0 {
					return fmt.Errorf("AcquireLease(%s,%s) during shutdown: got=(id=%d,err=%v), want ErrShuttingDown",
						req.SessionID, req.Kind, res.LeaseID, res.Err)
				}
				return nil
			}
			if m.ActiveLease[req.SessionID] != 0 {
				if !errors.Is(res.Err, context.DeadlineExceeded) && !errors.Is(res.Err, context.Canceled) {
					return fmt.Errorf("AcquireLease(%s,%s) while held: got=(id=%d,err=%v), want ctx err",
						req.SessionID, req.Kind, res.LeaseID, res.Err)
				}
				return nil
			}
			if res.Err != nil || res.LeaseID == 0 {
				return fmt.Errorf("AcquireLease(%s,%s) on free session: got=(id=%d,err=%v), want lease",
					req.SessionID, req.Kind, res.LeaseID, res.Err)
			}
			m.ActiveLeases.Add(res.LeaseID)
			m.AllLeases.Add(res.LeaseID)
			m.LeaseInfo[res.LeaseID] = parLease{SessionID: req.SessionID, Kind: req.Kind, Active: true}
			m.ActiveLease[req.SessionID] = res.LeaseID
			return nil
		},
	)

	releaseLeaseRule := stateful.BundleRule("ReleaseLease", 10,
		func(m parModel) stateful.Bundle[int] { return m.ActiveLeases },
		nil,
		func(sut *parSUT, lid int, _ struct{}) struct{} {
			if l := sut.getLease(lid); l != nil {
				l.Release()
			}
			return struct{}{}
		},
		func(m *parModel, lid int, _ struct{}, _ struct{}) error {
			if info, ok := m.LeaseInfo[lid]; ok && info.Active {
				info.Active = false
				m.LeaseInfo[lid] = info
				m.ActiveLeases.Remove(lid)
				m.ReleasedLeases.Add(lid)
				if m.ActiveLease[info.SessionID] == lid {
					delete(m.ActiveLease, info.SessionID)
				}
			}
			return nil
		},
	)

	beginRunRule := stateful.BundleRule("BeginRun", 14,
		func(m parModel) stateful.Bundle[int] { return m.ActiveLeases },
		func(_ int, _ parModel) homun.Gen[beginArgs] { return beginArgsGen },
		func(sut *parSUT, lid int, a beginArgs) beginRes {
			l := sut.getLease(lid)
			var run *Run
			err := sut.store.Commit(func(tx *Tx) error {
				var err error
				run, err = tx.BeginRun(l,
					Definition{NodeID: homunNodeID, Agent: a.Agent, Sandbox: a.Sandbox},
					Place{Project: a.Project},
					ExecState{RunID: a.RunTag},
				)
				return err
			})
			if err != nil {
				return beginRes{Err: err}
			}
			return beginRes{RunID: sut.registerRun(run)}
		},
		func(m *parModel, lid int, a beginArgs, res beginRes) error {
			li, active := m.isLeaseActive(lid)
			if !active {
				if res.Err == nil || res.RunID != 0 {
					return fmt.Errorf("BeginRun with stale lease %d unexpectedly succeeded (runID=%d)", lid, res.RunID)
				}
				return nil
			}
			sid := li.SessionID
			if _, exists := m.ActiveRun[sid]; exists {
				if res.Err == nil || res.RunID != 0 {
					return fmt.Errorf("BeginRun(%s) with active run unexpectedly succeeded", sid)
				}
				return nil
			}
			if res.Err != nil || res.RunID == 0 {
				return fmt.Errorf("BeginRun(%s) failed: %v", sid, res.Err)
			}
			sb := a.Sandbox
			if rec, ok := m.Records[sid]; ok {
				sb = MonotonicSandbox(rec.Sandbox, sb)
			}
			m.StartingRuns.Add(res.RunID)
			m.AllRuns.Add(res.RunID)
			m.RunInfo[res.RunID] = parRun{SessionID: sid}
			m.ActiveRun[sid] = parRunState{
				RunID:   res.RunID,
				Phase:   PhaseStarting,
				Agent:   a.Agent,
				Sandbox: sb,
				Project: a.Project,
				RunTag:  a.RunTag,
			}
			return nil
		},
	)

	// CommitRun draws a starting Run handle and pairs it with either its session's
	// active lease or any lease from AllLeases (testing both valid commit and
	// stale/wrong-session lease rejection).
	commitRunRule := stateful.BundleRule("CommitRun", 16,
		func(m parModel) stateful.Bundle[int] { return m.StartingRuns },
		func(rid int, m parModel) homun.Gen[commitArgs] {
			return homun.Custom(func(s *homun.Source) commitArgs {
				var lid int
				sid := m.RunInfo[rid].SessionID
				if curLid := m.ActiveLease[sid]; curLid != 0 && s.Draw(gen.IntRange(0, 3)) < 3 {
					lid = curLid
				} else if !m.AllLeases.Empty() {
					lid = s.Draw(m.AllLeases.Gen())
				}
				return commitArgs{
					LeaseID:         lid,
					Agent:           s.Draw(agentGen),
					Sandbox:         s.Draw(sandboxGen),
					Project:         s.Draw(gen.OneOf("/p/a", "/p/b")),
					InitialName:     s.Draw(gen.OneOf("init-a", "init-b")),
					ConvID:          s.Draw(gen.OneOf("conv-1", "conv-2")),
					RunTag:          s.Draw(gen.OneOf("live-1", "live-2")),
					ClearForceFresh: s.Draw(gen.Bool()),
				}
			})
		},
		func(sut *parSUT, rid int, a commitArgs) error {
			l := sut.getLease(a.LeaseID)
			r := sut.getRun(rid)
			return sut.store.Commit(func(tx *Tx) error {
				_, err := tx.CommitRun(l, r, CommitRunOpts{
					Def: Definition{
						NodeID:  homunNodeID,
						Agent:   a.Agent,
						Sandbox: a.Sandbox,
					},
					InitialMeta:     Meta{Name: a.InitialName},
					Place:           Place{Project: a.Project},
					Conv:            Conversation{ConversationID: a.ConvID},
					Exec:            ExecState{RunID: a.RunTag},
					ClearForceFresh: a.ClearForceFresh,
				})
				return err
			})
		},
		func(m *parModel, rid int, a commitArgs, err error) error {
			li, active := m.isLeaseActive(a.LeaseID)
			if !active {
				if err == nil {
					return fmt.Errorf("CommitRun with stale/nil lease %d unexpectedly succeeded", a.LeaseID)
				}
				return nil
			}
			ri, runKnown := m.RunInfo[rid]
			if !runKnown || ri.SessionID != li.SessionID {
				if err == nil {
					return fmt.Errorf("CommitRun with mismatched run %d (sid=%q) vs lease %d (sid=%q) succeeded",
						rid, ri.SessionID, a.LeaseID, li.SessionID)
				}
				return nil
			}
			sid := li.SessionID
			ar, hasRun := m.ActiveRun[sid]
			if !hasRun || ar.RunID != rid || ar.Phase != PhaseStarting {
				if err == nil {
					return fmt.Errorf("CommitRun(%s) on non-starting run %d succeeded (active=%+v)", sid, rid, ar)
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("CommitRun(%s) failed: %v", sid, err)
			}
			prev, hasPrev := m.Records[sid]
			rec := prev.clone()
			sb := a.Sandbox
			if hasPrev {
				sb = MonotonicSandbox(prev.Sandbox, sb)
			}
			rec.Agent = a.Agent
			rec.Sandbox = sb
			if !hasPrev {
				rec.Name = a.InitialName
				rec.UserNamed = false
			}
			rec.Project = a.Project
			rec.ExtraDirs = nil
			rec.PromotionToken = ""
			rec.ConvID = a.ConvID
			if !hasPrev {
				rec.SegmentCount = 0
			}
			rec.WasRunning = true
			if a.ClearForceFresh {
				rec.ForceFresh = false
			}
			rec.HasExitCode = false
			rec.ExitCode = 0
			m.Records[sid] = rec

			m.StartingRuns.Remove(rid)
			m.ActiveRun[sid] = parRunState{
				RunID:   rid,
				Phase:   PhaseLive,
				Agent:   rec.Agent,
				Sandbox: rec.Sandbox,
				Project: rec.Project,
				RunTag:  a.RunTag,
			}
			return nil
		},
		stateful.BundleRuleOpts[parModel, int, commitArgs]{
			Pre: func(m parModel, _ int, a commitArgs) bool { return a.LeaseID != 0 },
		},
	)

	abortRunRule := stateful.BundleRule("AbortRun", 6,
		func(m parModel) stateful.Bundle[int] { return m.StartingRuns },
		func(rid int, m parModel) homun.Gen[abortArgs] {
			return homun.Custom(func(s *homun.Source) abortArgs {
				var lid int
				sid := m.RunInfo[rid].SessionID
				if curLid := m.ActiveLease[sid]; curLid != 0 && s.Draw(gen.IntRange(0, 3)) < 3 {
					lid = curLid
				} else if !m.AllLeases.Empty() {
					lid = s.Draw(m.AllLeases.Gen())
				}
				return abortArgs{LeaseID: lid}
			})
		},
		func(sut *parSUT, rid int, a abortArgs) error {
			l := sut.getLease(a.LeaseID)
			r := sut.getRun(rid)
			return sut.store.Commit(func(tx *Tx) error {
				return tx.AbortRun(l, r)
			})
		},
		func(m *parModel, rid int, a abortArgs, err error) error {
			li, active := m.isLeaseActive(a.LeaseID)
			if !active {
				if err == nil {
					return fmt.Errorf("AbortRun with stale lease %d unexpectedly succeeded", a.LeaseID)
				}
				return nil
			}
			ri, runKnown := m.RunInfo[rid]
			if !runKnown {
				if err != nil {
					return fmt.Errorf("AbortRun(nil run) failed: %v", err)
				}
				return nil
			}
			if ri.SessionID != li.SessionID {
				if err == nil {
					return fmt.Errorf("AbortRun with wrong-session lease %d (%s) vs run %d (%s) succeeded",
						a.LeaseID, li.SessionID, rid, ri.SessionID)
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("AbortRun(%s) failed: %v", li.SessionID, err)
			}
			if ar, ok := m.ActiveRun[li.SessionID]; ok && ar.RunID == rid && ar.Phase == PhaseStarting {
				delete(m.ActiveRun, li.SessionID)
				m.StartingRuns.Remove(rid)
			}
			return nil
		},
		stateful.BundleRuleOpts[parModel, int, abortArgs]{
			Pre: func(m parModel, _ int, a abortArgs) bool { return a.LeaseID != 0 },
		},
	)

	endRunRule := stateful.BundleRule("EndRun", 6,
		func(m parModel) stateful.Bundle[int] { return m.ActiveLeases },
		func(lid int, m parModel) homun.Gen[endArgs] {
			return homun.Custom(func(s *homun.Source) endArgs {
				useRun := !m.AllRuns.Empty() && s.Draw(gen.Bool())
				var rid int
				if useRun {
					sid := m.LeaseInfo[lid].SessionID
					if ar, ok := m.ActiveRun[sid]; ok && s.Draw(gen.Bool()) {
						rid = ar.RunID
					} else {
						rid = s.Draw(m.AllRuns.Gen())
					}
				}
				return endArgs{
					RunID:        rid,
					UseRun:       useRun,
					ExitCode:     s.Draw(gen.IntRange[int64](0, 3)),
					ClearRestore: s.Draw(gen.Bool()),
				}
			})
		},
		func(sut *parSUT, lid int, a endArgs) error {
			l := sut.getLease(lid)
			var r *Run
			if a.UseRun {
				r = sut.getRun(a.RunID)
			}
			code := a.ExitCode
			return sut.store.Commit(func(tx *Tx) error {
				return tx.EndRun("", r, l, EndRunOpts{
					ExitCode:     &code,
					ClearRestore: a.ClearRestore,
				})
			})
		},
		func(m *parModel, lid int, a endArgs, err error) error {
			li, active := m.isLeaseActive(lid)
			if !active {
				if err == nil {
					return fmt.Errorf("EndRun with stale lease %d unexpectedly succeeded", lid)
				}
				return nil
			}
			sid := li.SessionID
			if a.UseRun {
				ri, ok := m.RunInfo[a.RunID]
				if ok && ri.SessionID != sid {
					if err == nil {
						return fmt.Errorf("EndRun with mismatched run %d (%s) vs lease %d (%s) succeeded",
							a.RunID, ri.SessionID, lid, sid)
					}
					return nil
				}
				if ok {
					ar, hasActive := m.ActiveRun[sid]
					if !hasActive || ar.RunID != a.RunID {
						if err != nil {
							return fmt.Errorf("EndRun stale run returned err: %v", err)
						}
						return nil
					}
				}
			}
			if err != nil {
				return fmt.Errorf("EndRun(%s) failed: %v", sid, err)
			}
			if ar, ok := m.ActiveRun[sid]; ok {
				m.StartingRuns.Remove(ar.RunID)
				delete(m.ActiveRun, sid)
			}
			if rec, ok := m.Records[sid]; ok {
				rec.HasExitCode = true
				rec.ExitCode = a.ExitCode
				if a.ClearRestore {
					rec.WasRunning = false
				}
				m.Records[sid] = rec
			}
			return nil
		},
		stateful.BundleRuleOpts[parModel, int, endArgs]{
			Pre: func(m parModel, _ int, _ endArgs) bool { return len(m.ActiveRun) > 0 || len(m.Records) > 0 },
		},
	)

	// Explicitly exercise stale/released lease commits without starving active ops.
	staleLeaseMoveRule := stateful.BundleRule("StaleLeaseMove", 8,
		func(m parModel) stateful.Bundle[int] { return m.ReleasedLeases },
		func(_ int, _ parModel) homun.Gen[moveArgs] { return moveArgsGen },
		func(sut *parSUT, lid int, a moveArgs) error {
			l := sut.getLease(lid)
			return sut.store.Commit(func(tx *Tx) error {
				_, err := tx.Move(l, MoveOpts{
					Place: Place{Project: a.Project, ExtraDirs: a.ExtraDirs, PromotionToken: a.Token},
				})
				return err
			})
		},
		func(m *parModel, lid int, _ moveArgs, err error) error {
			if _, active := m.isLeaseActive(lid); active {
				return fmt.Errorf("ReleasedLeases contained active lease %d", lid)
			}
			if err == nil {
				return fmt.Errorf("Move with released lease %d unexpectedly succeeded", lid)
			}
			return nil
		},
		stateful.BundleRuleOpts[parModel, int, moveArgs]{
			CloneArgs: func(a moveArgs) moveArgs {
				a.ExtraDirs = slices.Clone(a.ExtraDirs)
				return a
			},
		},
	)

	setNameRule := stateful.Rule("SetName", 7,
		func(_ parModel) homun.Gen[nameArgs] { return nameArgsGen },
		func(sut *parSUT, a nameArgs) error {
			_, err := sut.store.SetName(a.SessionID, a.Name)
			return err
		},
		func(m *parModel, a nameArgs, err error) error {
			rec, ok := m.Records[a.SessionID]
			if !ok {
				if err == nil {
					return fmt.Errorf("SetName(%s) on missing record succeeded", a.SessionID)
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("SetName(%s) failed: %v", a.SessionID, err)
			}
			rec.Name = a.Name
			rec.UserNamed = true
			m.Records[a.SessionID] = rec
			return nil
		},
		stateful.RuleOpts[parModel, nameArgs]{
			Pre: func(m parModel, _ nameArgs) bool { return len(m.Records) > 0 },
		},
	)

	setTitlesRule := stateful.Rule("SetTitles", 7,
		func(_ parModel) homun.Gen[titleArgs] { return titleArgsGen },
		func(sut *parSUT, a titleArgs) bool {
			return sut.store.SetTitles(a.SessionID, func(meta *Meta) bool {
				changed := false
				if a.AutoTitle != "" && meta.AutoTitle != a.AutoTitle {
					meta.AutoTitle = a.AutoTitle
					changed = true
				}
				if a.Title != "" && meta.Title != a.Title {
					meta.Title = a.Title
					changed = true
				}
				return changed
			})
		},
		func(m *parModel, a titleArgs, got bool) error {
			rec, ok := m.Records[a.SessionID]
			if !ok {
				if got {
					return fmt.Errorf("SetTitles(%s) on missing record returned true", a.SessionID)
				}
				return nil
			}
			changed := false
			if a.AutoTitle != "" && rec.AutoTitle != a.AutoTitle {
				rec.AutoTitle = a.AutoTitle
				changed = true
			}
			if a.Title != "" && rec.Title != a.Title {
				rec.Title = a.Title
				changed = true
			}
			if got != changed {
				return fmt.Errorf("SetTitles(%s) got=%v want=%v", a.SessionID, got, changed)
			}
			if changed {
				m.Records[a.SessionID] = rec
			}
			return nil
		},
		stateful.RuleOpts[parModel, titleArgs]{
			Pre: func(m parModel, _ titleArgs) bool { return len(m.Records) > 0 },
		},
	)

	setCheckpointRule := stateful.Rule("SetCheckpoint", 7,
		func(_ parModel) homun.Gen[cpArgs] { return cpArgsGen },
		func(sut *parSUT, a cpArgs) bool {
			return sut.store.SetCheckpoint(a.SessionID, TurnCheckpoint{
				Commit:      a.Commit,
				WorktreeKey: a.SessionID,
				Captured:    a.Captured,
				Seq:         a.Seq,
			})
		},
		func(m *parModel, a cpArgs, got bool) error {
			rec, ok := m.Records[a.SessionID]
			if !ok {
				if got {
					return fmt.Errorf("SetCheckpoint(%s) on missing record returned true", a.SessionID)
				}
				return nil
			}
			if rec.HasCheckpoint && rec.CPSeq > a.Seq {
				if got {
					return fmt.Errorf("SetCheckpoint(%s) accepted regressed seq %d < %d", a.SessionID, a.Seq, rec.CPSeq)
				}
				return nil
			}
			if !got {
				return fmt.Errorf("SetCheckpoint(%s) rejected valid seq %d (cur=%d)", a.SessionID, a.Seq, rec.CPSeq)
			}
			rec.HasCheckpoint = true
			rec.CPCommit = a.Commit
			rec.CPSeq = a.Seq
			rec.CPCaptured = a.Captured
			m.Records[a.SessionID] = rec
			return nil
		},
		stateful.RuleOpts[parModel, cpArgs]{
			Pre: func(m parModel, _ cpArgs) bool { return len(m.Records) > 0 },
		},
	)

	moveRule := stateful.BundleRule("Move", 6,
		func(m parModel) stateful.Bundle[int] { return m.ActiveLeases },
		func(_ int, _ parModel) homun.Gen[moveArgs] { return moveArgsGen },
		func(sut *parSUT, lid int, a moveArgs) error {
			l := sut.getLease(lid)
			return sut.store.Commit(func(tx *Tx) error {
				_, err := tx.Move(l, MoveOpts{
					ExpectedProject: a.ExpectedProject,
					Place: Place{
						Project:        a.Project,
						ExtraDirs:      a.ExtraDirs,
						PromotionToken: a.Token,
					},
					Outbox: &Outbox{
						PendingHandoff: a.Handoff,
						ForceFresh:     a.ForceFresh,
					},
				})
				return err
			})
		},
		func(m *parModel, lid int, a moveArgs, err error) error {
			li, active := m.isLeaseActive(lid)
			if !active {
				if err == nil {
					return fmt.Errorf("Move with stale lease %d unexpectedly succeeded", lid)
				}
				return nil
			}
			rec, ok := m.Records[li.SessionID]
			if !ok {
				if err == nil {
					return fmt.Errorf("Move(%s) on missing record succeeded", li.SessionID)
				}
				return nil
			}
			if a.ExpectedProject != "" && rec.Project != "" && rec.Project != a.ExpectedProject {
				if err == nil {
					return fmt.Errorf("Move(%s) bypassed ExpectedProject guard (%q != %q)", li.SessionID, rec.Project, a.ExpectedProject)
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("Move(%s) failed: %v", li.SessionID, err)
			}
			rec.Project = a.Project
			if len(a.ExtraDirs) == 0 {
				rec.ExtraDirs = nil
			} else {
				rec.ExtraDirs = slices.Clone(a.ExtraDirs)
			}
			rec.PromotionToken = a.Token
			rec.PendingHandoff = a.Handoff
			rec.ForceFresh = a.ForceFresh
			m.Records[li.SessionID] = rec
			return nil
		},
		stateful.BundleRuleOpts[parModel, int, moveArgs]{
			Pre: func(m parModel, _ int, _ moveArgs) bool { return len(m.Records) > 0 },
			CloneArgs: func(a moveArgs) moveArgs {
				a.ExtraDirs = slices.Clone(a.ExtraDirs)
				return a
			},
		},
	)

	commitSwitchRule := stateful.BundleRule("CommitSwitch", 6,
		func(m parModel) stateful.Bundle[int] { return m.ActiveLeases },
		func(_ int, _ parModel) homun.Gen[switchArgs] { return switchArgsGen },
		func(sut *parSUT, lid int, a switchArgs) error {
			l := sut.getLease(lid)
			return sut.store.Commit(func(tx *Tx) error {
				_, err := tx.CommitSwitch(l, SwitchOpts{
					Def: Definition{
						NodeID:  homunNodeID,
						Agent:   a.Agent,
						Sandbox: a.Sandbox,
					},
					Conv: Conversation{
						ConversationID: a.ConvID,
						Segments:       a.Segments,
					},
					Outbox: Outbox{
						PendingHandoff: a.Handoff,
						ForceFresh:     a.ForceFresh,
					},
				})
				return err
			})
		},
		func(m *parModel, lid int, a switchArgs, err error) error {
			li, active := m.isLeaseActive(lid)
			if !active {
				if err == nil {
					return fmt.Errorf("CommitSwitch with stale lease %d unexpectedly succeeded", lid)
				}
				return nil
			}
			rec, ok := m.Records[li.SessionID]
			if !ok {
				if err == nil {
					return fmt.Errorf("CommitSwitch(%s) on missing record succeeded", li.SessionID)
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("CommitSwitch(%s) failed: %v", li.SessionID, err)
			}
			rec.Agent = a.Agent
			rec.Sandbox = MonotonicSandbox(rec.Sandbox, a.Sandbox)
			rec.ConvID = a.ConvID
			rec.SegmentCount = len(a.Segments)
			rec.PendingHandoff = a.Handoff
			rec.ForceFresh = a.ForceFresh
			m.Records[li.SessionID] = rec
			return nil
		},
		stateful.BundleRuleOpts[parModel, int, switchArgs]{
			Pre: func(m parModel, _ int, _ switchArgs) bool { return len(m.Records) > 0 },
			CloneArgs: func(a switchArgs) switchArgs {
				a.Segments = slices.Clone(a.Segments)
				return a
			},
		},
	)

	beginShutdownRule := stateful.Rule("BeginShutdown", 5,
		func(_ parModel) homun.Gen[struct{}] { return gen.Const(struct{}{}) },
		func(sut *parSUT, _ struct{}) int {
			return len(sut.store.BeginShutdown())
		},
		func(m *parModel, _ struct{}, gotCount int) error {
			wantCount := 0
			for _, li := range m.LeaseInfo {
				if li.Active && li.Kind != LeaseClose {
					wantCount++
				}
			}
			if gotCount != wantCount {
				return fmt.Errorf("BeginShutdown returned %d wait chans, want %d", gotCount, wantCount)
			}
			m.ShuttingDown = true
			return nil
		},
		stateful.RuleOpts[parModel, struct{}]{
			Pre: func(m parModel, _ struct{}) bool { return !m.ShuttingDown && !m.AllLeases.Empty() },
		},
	)

	stateful.RunParallel(t, stateful.ParallelConfig[*parSUT, parModel]{
		Config: stateful.Config[*parSUT, parModel]{
			NewSUT:   newParSUT,
			CloseSUT: func(s *parSUT) { s.close() },
			NewModel: newParModel,
			Actions: []stateful.ActionSpec[*parSUT, parModel]{
				tryAcquireRule,
				acquireLeaseRule,
				releaseLeaseRule,
				beginRunRule,
				commitRunRule,
				abortRunRule,
				endRunRule,
				staleLeaseMoveRule,
				setNameRule,
				setTitlesRule,
				setCheckpointRule,
				moveRule,
				commitSwitchRule,
				beginShutdownRule,
			},
			AfterStep: func(t *homun.T, _ *parSUT, m parModel) {
				score := float64(len(m.Records)*15 + len(m.ActiveRun)*10 + len(m.ActiveLease)*6 + m.ReleasedLeases.Len()*8)
				if m.ShuttingDown {
					score += 6
				}
				t.Target(score)
				t.Cover("prefix_has_active_lease", 40, len(m.ActiveLease) > 0)
				t.Cover("prefix_has_active_run", 15, len(m.ActiveRun) > 0)
				t.Cover("prefix_has_released_lease", 8, !m.ReleasedLeases.Empty())
				t.Cover("prefix_shutdown", 5, m.ShuttingDown)
			},
		},
		Workers:          3,
		MaxPrefixSteps:   10,
		MaxParallelSteps: 4,
		ParallelRetries:  5,
		AttemptTimeout:   5 * time.Second,
		CloneModel:       cloneParModel,
		EqualModel:       equalParModel,
		HashModel:        hashParModel,
		FinalSnapshot: func(sut *parSUT) func(parModel) error {
			liveRecs, liveRuns := sut.store.SnapshotClone()
			liveShutdown := sut.store.IsShuttingDown()
			liveNonClose := sut.store.ActiveNonCloseLeaseIDs()
			liveHasLease := make(map[string]bool, len(homunParSessions))
			for _, sid := range homunParSessions {
				liveHasLease[sid] = sut.store.HasLease(sid)
			}

			reloaded := New(homunNodeID, testLogger())
			loadRes, loadErr := reloaded.Load(sut.dir, homunNodeID)
			diskRecs, diskRuns := reloaded.SnapshotClone()

			return func(finalM parModel) error {
				m := cloneParModel(finalM)
				if loadErr != nil {
					return fmt.Errorf("reload from disk failed: %w", loadErr)
				}
				if loadRes.Migrated {
					return fmt.Errorf("unexpected v1 migration on reload")
				}
				if err := canonicalV2Equal("live vs disk reload", homunNodeID, liveRecs, liveRuns, diskRecs, diskRuns); err != nil {
					return err
				}
				if err := checkStoppedInfoClean(diskRecs, homunNodeID); err != nil {
					return err
				}
				if liveShutdown != m.ShuttingDown {
					return fmt.Errorf("IsShuttingDown live=%v model=%v", liveShutdown, m.ShuttingDown)
				}
				for _, sid := range homunParSessions {
					wantHeld := m.ActiveLease[sid] != 0
					if liveHasLease[sid] != wantHeld {
						return fmt.Errorf("HasLease(%s) live=%v model=%v", sid, liveHasLease[sid], wantHeld)
					}
				}
				wantNonClose := make([]string, 0, len(m.ActiveLease))
				for sid, lid := range m.ActiveLease {
					if li, ok := m.LeaseInfo[lid]; ok && li.Active && li.Kind != LeaseClose {
						wantNonClose = append(wantNonClose, sid)
					}
				}
				slices.Sort(wantNonClose)
				if !slices.Equal(liveNonClose, wantNonClose) {
					return fmt.Errorf("ActiveNonCloseLeaseIDs live=%v model=%v", liveNonClose, wantNonClose)
				}
				return compareParModelToLive(m, liveRecs, liveRuns)
			}
		},
	}, homun.WithChecks(120), homun.WithPropID("sessionstore_concurrent_linearizability"))
}

// TestCommitConcurrentMetaCheckpointOutboxNoLostUpdates deterministically pins
// the off-Store.mu disk-write race window uncovered by homun RunParallel:
//   - Concurrent SetName + SetTitles / RunSetAgentTitle(PhaseLive) must never lose titles.
//   - Concurrent SetName + RunAckHandoff must never resurrect an acked handoff.
//   - Concurrent Commit + SetCheckpoint with equal Seq or Seq==0 must never clobber Checkpoint.
func TestCommitConcurrentMetaCheckpointOutboxNoLostUpdates(t *testing.T) {
	t.Parallel()

	s, dir := newTempStore(t, homunNodeID)
	l, ok, err := s.TryAcquireLease("s0", LeaseStart)
	if err != nil || !ok {
		t.Fatalf("TryAcquireLease: ok=%v err=%v", ok, err)
	}
	var run *Run
	if err := s.Commit(func(tx *Tx) error {
		var err error
		run, err = tx.BeginRun(l, Definition{NodeID: homunNodeID, Agent: "agent-a"}, Place{Project: "/p/0"}, ExecState{RunID: "r1"})
		if err != nil {
			return err
		}
		_, err = tx.CommitRun(l, run, CommitRunOpts{
			Def:         Definition{NodeID: homunNodeID, Agent: "agent-a"},
			InitialMeta: Meta{Name: "initial"},
			Place:       Place{Project: "/p/0"},
			Exec:        ExecState{RunID: "r1"},
		})
		if err != nil {
			return err
		}
		_, err = tx.Move(l, MoveOpts{
			Place:  Place{Project: "/p/0"},
			Outbox: &Outbox{PendingHandoff: "ho-1", ForceFresh: true},
		})
		return err
	}); err != nil {
		l.Release()
		t.Fatalf("setup commit: %v", err)
	}
	l.Release()

	// Seed an initial Seq=2 checkpoint so we test equal-Seq replacement during Commit.
	if !s.SetCheckpoint("s0", TurnCheckpoint{Commit: "c-old", WorktreeKey: "s0", Seq: 2}) {
		t.Fatal("initial SetCheckpoint failed")
	}

	inWrite := make(chan struct{})
	releaseWrite := make(chan struct{})
	var interceptOnce sync.Once
	s.SetWriteFunc(func(path string, data []byte) error {
		interceptOnce.Do(func() {
			close(inWrite)
			<-releaseWrite
		})
		return atomicWriteNoSync(path, data, false)
	})

	var wg sync.WaitGroup
	var setNameErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, setNameErr = s.SetName("s0", "renamed")
	}()

	<-inWrite

	// Fire concurrent independent mutations while SetName is in writeFile off Store.mu.
	var titlesOK, agentTitleOK, ackOK, cpOK bool
	wg.Add(4)
	go func() {
		defer wg.Done()
		titlesOK = s.SetTitles("s0", func(m *Meta) bool {
			m.Title = "user-title"
			return true
		})
	}()
	go func() {
		defer wg.Done()
		agentTitleOK = s.RunSetAgentTitle(run, "agent-auto", "")
	}()
	go func() {
		defer wg.Done()
		ackOK = s.RunAckHandoff(run, "ho-1")
	}()
	go func() {
		defer wg.Done()
		// Same Seq=2 with a new Commit must survive SetName's post-write swap.
		cpOK = s.SetCheckpoint("s0", TurnCheckpoint{Commit: "c-new", WorktreeKey: "s0", Seq: 2, Captured: true})
	}()

	// Wait until SetCheckpoint has staged its equal-Seq update in memory while
	// SetName is still blocked inside writeFile.
	deadline := time.Now().Add(2 * time.Second)
	for {
		rec, ok := s.Get("s0")
		if ok && rec.Checkpoint != nil && rec.Checkpoint.Commit == "c-new" {
			break
		}
		if time.Now().After(deadline) {
			close(releaseWrite)
			t.Fatal("timed out waiting for SetCheckpoint StageUpdate during SetName writeFile")
		}
		time.Sleep(time.Millisecond)
	}

	close(releaseWrite)
	wg.Wait()

	if setNameErr != nil {
		t.Fatalf("SetName failed: %v", setNameErr)
	}
	if !titlesOK || !agentTitleOK || !ackOK || !cpOK {
		t.Fatalf("unexpected false return: titles=%v agentTitle=%v ack=%v cp=%v", titlesOK, agentTitleOK, ackOK, cpOK)
	}

	checkFinal := func(label string, rec *Record) {
		t.Helper()
		if rec == nil {
			t.Fatalf("%s: missing s0", label)
		}
		if rec.Meta.Name != "renamed" || !rec.Meta.UserNamed {
			t.Errorf("%s: Meta.Name=%q UserNamed=%v, want renamed/true", label, rec.Meta.Name, rec.Meta.UserNamed)
		}
		if rec.Meta.Title != "user-title" || rec.Meta.AutoTitle != "agent-auto" {
			t.Errorf("%s: Meta titles=(%q,%q), want (user-title,agent-auto)", label, rec.Meta.Title, rec.Meta.AutoTitle)
		}
		if rec.Outbox.PendingHandoff != "" || rec.Outbox.ForceFresh {
			t.Errorf("%s: Outbox=%+v, want cleared", label, rec.Outbox)
		}
		if rec.Checkpoint == nil || rec.Checkpoint.Commit != "c-new" || rec.Checkpoint.Seq != 2 || !rec.Checkpoint.Captured {
			t.Errorf("%s: Checkpoint=%+v, want {Commit:c-new Seq:2 Captured:true}", label, rec.Checkpoint)
		}
	}

	liveRec, _ := s.Get("s0")
	checkFinal("live", liveRec)

	reloaded := New(homunNodeID, testLogger())
	if _, err := reloaded.Load(dir, homunNodeID); err != nil {
		t.Fatalf("reload: %v", err)
	}
	diskRec, _ := reloaded.Get("s0")
	checkFinal("disk", diskRec)
}

// ============================================================================
// 2. Sequential Stateful Persistence + Fault-Injection Crash-Recovery
// ============================================================================

type diskFault uint8

const (
	faultNone diskFault = iota
	faultEIO
	faultENOSPC
)

var (
	errInjectedEIO    = errors.New("homun injected disk EIO")
	errInjectedENOSPC = errors.New("homun injected disk ENOSPC")
)

type crashSUT struct {
	dir        string
	store      *Store
	fault      diskFault
	writeCalls int
	failCount  int

	nextLeaseID int
	leases      map[int]*Lease
	nextRunID   int
	runs        map[int]*Run
}

func newCrashSUT() *crashSUT {
	dir, err := os.MkdirTemp("", "sessionstore-homun-crash-*")
	if err != nil {
		panic(fmt.Sprintf("mkdirtemp: %v", err))
	}
	cs := &crashSUT{
		dir:    dir,
		leases: map[int]*Lease{},
		runs:   map[int]*Run{},
	}
	cs.store = cs.newBoundStore()
	if _, err := cs.store.Load(dir, homunNodeID); err != nil {
		_ = os.RemoveAll(dir)
		panic(fmt.Sprintf("load empty dir: %v", err))
	}
	// Seed s0 so persistence, mutations, fault injection, and multi-session
	// creation (s1/s2) are immediately reachable without wasting prefix steps.
	seedLease, ok, err := cs.store.TryAcquireLease("s0", LeaseStart)
	if err != nil || !ok {
		_ = os.RemoveAll(dir)
		panic(fmt.Sprintf("seed lease: ok=%v err=%v", ok, err))
	}
	if err := cs.store.Commit(func(tx *Tx) error {
		_, err := tx.SeedRecord(seedLease, Record{
			ID:    "s0",
			Def:   Definition{NodeID: homunNodeID, Agent: "agent-a", Sandbox: ""},
			Meta:  Meta{Name: "seed-s0"},
			Place: Place{Project: "/p/0"},
			Conv:  Conversation{ConversationID: "c-seed"},
		})
		return err
	}); err != nil {
		seedLease.Release()
		_ = os.RemoveAll(dir)
		panic(fmt.Sprintf("seed record: %v", err))
	}
	seedLease.Release()
	return cs
}

func (c *crashSUT) newBoundStore() *Store {
	s := New(homunNodeID, testLogger())
	s.SetWriteFunc(func(path string, data []byte) error {
		c.writeCalls++
		switch c.fault {
		case faultEIO:
			c.failCount++
			return errInjectedEIO
		case faultENOSPC:
			c.failCount++
			return errInjectedENOSPC
		default:
			return atomicWriteNoSync(path, data, false)
		}
	})
	return s
}

func (c *crashSUT) close() {
	for _, l := range c.leases {
		l.Release()
	}
	_ = os.RemoveAll(c.dir)
}

func (c *crashSUT) registerLease(l *Lease) int {
	c.nextLeaseID++
	c.leases[c.nextLeaseID] = l
	return c.nextLeaseID
}

func (c *crashSUT) registerRun(r *Run) int {
	c.nextRunID++
	c.runs[c.nextRunID] = r
	return c.nextRunID
}

type crashSnap struct {
	Records map[string]crashRecord
	Runs    map[string]crashRunPersist
}

type crashRecord struct {
	Agent          string
	Sandbox        string
	Name           string
	UserNamed      bool
	AutoTitle      string
	Title          string
	Project        string
	ExtraDirs      []string
	PromotionToken string
	ConvID         string
	PendingHandoff string
	ForceFresh     bool
	SegmentCount   int
	FastMode       bool
	Turns          uint64
	HasCheckpoint  bool
	CPCommit       string
	CPSeq          uint64
	WasRunning     bool
	HintCmd        string // "" when nil hint
	HasExitCode    bool
	ExitCode       int64
}

func (r crashRecord) clone() crashRecord {
	r.ExtraDirs = slices.Clone(r.ExtraDirs)
	return r
}

type crashRunPersist struct {
	RunID   int
	Phase   RunPhase
	Agent   string
	Sandbox string
	Project string
	RunTag  string
}

type stagedStart struct {
	HintSet     bool
	HintCmd     string
	FastModeSet bool
	FastMode    bool
	TurnsSet    bool
	Turns       uint64
	ConvID      string
	AutoTitle   string
	Title       string
}

func cloneCrashSnap(s crashSnap) crashSnap {
	out := crashSnap{
		Records: make(map[string]crashRecord, len(s.Records)),
		Runs:    maps.Clone(s.Runs),
	}
	for k, v := range s.Records {
		out.Records[k] = v.clone()
	}
	return out
}

type crashModel struct {
	Fault          diskFault
	DirtyJournal   bool
	ActiveLeases   stateful.Bundle[int]
	AllLeases      stateful.Bundle[int]
	LeaseInfo      map[int]parLease
	ActiveLease    map[string]int
	StartingRuns   stateful.Bundle[int]
	ActiveRuns     stateful.Bundle[int]
	AllRuns        stateful.Bundle[int]
	RunInfo        map[int]parRun
	Staged         map[string]stagedStart
	Mem            crashSnap
	Durable        crashSnap
	MaxSandboxRank map[string]int
	FaultedCommits int
	CrashReloads   int
	UncleanDrops   int
	AbortedStarts  int
}

func newCrashModel() crashModel {
	initRecs := map[string]crashRecord{
		"s0": {
			Agent:   "agent-a",
			Sandbox: "",
			Name:    "seed-s0",
			Project: "/p/0",
			ConvID:  "c-seed",
		},
	}
	initSnap := crashSnap{Records: initRecs, Runs: map[string]crashRunPersist{}}
	return crashModel{
		LeaseInfo:      map[int]parLease{},
		ActiveLease:    map[string]int{},
		RunInfo:        map[int]parRun{},
		Staged:         map[string]stagedStart{},
		Mem:            cloneCrashSnap(initSnap),
		Durable:        cloneCrashSnap(initSnap),
		MaxSandboxRank: map[string]int{"s0": 0},
	}
}

func sandboxRank(sb string) int {
	switch sb {
	case "":
		return 0
	case "workspace-ssh":
		return 1
	default:
		return 2
	}
}

func (m *crashModel) recordSandbox(sid, sb string) {
	r := sandboxRank(sb)
	if r > m.MaxSandboxRank[sid] {
		m.MaxSandboxRank[sid] = r
	}
}

func (m *crashModel) expectedFaultErr() error {
	switch m.Fault {
	case faultEIO:
		return errInjectedEIO
	case faultENOSPC:
		return errInjectedENOSPC
	default:
		return nil
	}
}

func compareCrashSnap(label string, want crashSnap, gotRecs map[string]*Record, gotRuns map[string]RunPersist) error {
	if len(gotRecs) != len(want.Records) {
		return fmt.Errorf("%s: record count got=%d want=%d", label, len(gotRecs), len(want.Records))
	}
	for sid, w := range want.Records {
		g, ok := gotRecs[sid]
		if !ok || g == nil {
			return fmt.Errorf("%s: missing record %q", label, sid)
		}
		gExtra := g.Place.ExtraDirs
		if len(gExtra) == 0 {
			gExtra = nil
		}
		wExtra := w.ExtraDirs
		if len(wExtra) == 0 {
			wExtra = nil
		}
		gotHint := ""
		if g.Restore.Hint != nil && len(g.Restore.Hint.Argv) > 0 {
			gotHint = g.Restore.Hint.Argv[0]
		}
		if g.Def.Agent != w.Agent ||
			g.Def.Sandbox != w.Sandbox ||
			g.Meta.Name != w.Name ||
			g.Meta.UserNamed != w.UserNamed ||
			g.Meta.AutoTitle != w.AutoTitle ||
			g.Meta.Title != w.Title ||
			g.Place.Project != w.Project ||
			!slices.Equal(gExtra, wExtra) ||
			g.Place.PromotionToken != w.PromotionToken ||
			g.Conv.ConversationID != w.ConvID ||
			g.Outbox.PendingHandoff != w.PendingHandoff ||
			g.Outbox.ForceFresh != w.ForceFresh ||
			len(g.Conv.Segments) != w.SegmentCount ||
			g.Provider.FastMode != w.FastMode ||
			g.Provider.Turns != w.Turns ||
			g.Restore.WasRunning != w.WasRunning ||
			gotHint != w.HintCmd {
			return fmt.Errorf("%s: record %q mismatch:\ngot  = %+v (hint=%q)\nwant = %+v", label, sid, g, gotHint, w)
		}
		if w.HasCheckpoint {
			if g.Checkpoint == nil || g.Checkpoint.Commit != w.CPCommit || g.Checkpoint.Seq != w.CPSeq {
				return fmt.Errorf("%s: record %q checkpoint got=%+v want=(%q, seq=%d)", label, sid, g.Checkpoint, w.CPCommit, w.CPSeq)
			}
		} else if g.Checkpoint != nil {
			return fmt.Errorf("%s: record %q unexpected checkpoint %+v", label, sid, g.Checkpoint)
		}
		if w.HasExitCode {
			if g.Last.ExitCode == nil || *g.Last.ExitCode != w.ExitCode {
				return fmt.Errorf("%s: record %q exit code got=%v want=%d", label, sid, g.Last.ExitCode, w.ExitCode)
			}
		} else if g.Last.ExitCode != nil {
			return fmt.Errorf("%s: record %q unexpected exit code %d", label, sid, *g.Last.ExitCode)
		}
	}

	if len(gotRuns) != len(want.Runs) {
		return fmt.Errorf("%s: run count got=%d want=%d", label, len(gotRuns), len(want.Runs))
	}
	for sid, w := range want.Runs {
		g, ok := gotRuns[sid]
		if !ok {
			return fmt.Errorf("%s: missing run %q", label, sid)
		}
		if g.Phase != w.Phase ||
			g.Launch.Agent != w.Agent ||
			g.Launch.Sandbox != w.Sandbox ||
			g.Place.Project != w.Project ||
			g.Exec.RunID != w.RunTag {
			return fmt.Errorf("%s: run %q mismatch: got=%+v want=%+v", label, sid, g, w)
		}
	}
	return nil
}

func TestSessionStoreCrashRecoveryHomun(t *testing.T) {
	type leaseArgs struct {
		SessionID string
		Kind      LeaseKind
	}
	type beginArgs struct {
		Agent   string
		Sandbox string
		Project string
		RunTag  string
	}
	type hintArgs struct {
		Cmd string // "" means explicit nil clear
	}
	type provArgs struct {
		FastMode bool
		Turns    uint64
	}
	type commitArgs struct {
		LeaseID     int
		Agent       string
		Sandbox     string
		Project     string
		InitialName string
		ConvID      string
		AppliedCmd  string
		RunTag      string
		FastMode    bool
	}
	type abortArgs struct {
		LeaseID int
	}
	type endArgs struct {
		LeaseID      int
		ExitCode     int64
		ClearRestore bool
	}
	type nameArgs struct {
		SessionID string
		Name      string
	}
	type cpArgs struct {
		SessionID string
		Commit    string
		Seq       uint64
	}
	type moveArgs struct {
		Project    string
		ExtraDirs  []string
		Token      string
		Handoff    string
		ForceFresh bool
	}
	type switchArgs struct {
		Agent    string
		Sandbox  string
		ConvID   string
		Handoff  string
		Segments []TranscriptSegment
	}
	type reloadArgs struct {
		GracefulFlush bool
	}
	type reloadRes struct {
		FlushErr  error
		LoadErr   error
		Migrated  bool
		ReboundID map[string]int
	}

	sidGen := gen.OneOf(homunCrashSessions...)
	agentGen := gen.OneOf(homunAgents...)
	sandboxGen := gen.OneOf(homunSandboxes...)

	acquireLeaseRule := stateful.Rule("AcquireLease", 16,
		func(_ crashModel) homun.Gen[leaseArgs] {
			return homun.Custom(func(s *homun.Source) leaseArgs {
				return leaseArgs{
					SessionID: s.Draw(sidGen),
					Kind:      s.Draw(gen.OneOf(homunNonCloseKinds...)),
				}
			})
		},
		func(sut *crashSUT, a leaseArgs) struct {
			ID  int
			OK  bool
			Err error
		} {
			l, ok, err := sut.store.TryAcquireLease(a.SessionID, a.Kind)
			if err != nil || !ok {
				return struct {
					ID  int
					OK  bool
					Err error
				}{OK: ok, Err: err}
			}
			return struct {
				ID  int
				OK  bool
				Err error
			}{ID: sut.registerLease(l), OK: true}
		},
		func(m *crashModel, a leaseArgs, res struct {
			ID  int
			OK  bool
			Err error
		}) error {
			if res.Err != nil {
				return fmt.Errorf("TryAcquireLease(%s) unexpected err: %v", a.SessionID, res.Err)
			}
			if m.ActiveLease[a.SessionID] != 0 {
				if res.OK {
					return fmt.Errorf("TryAcquireLease(%s) acquired duplicate lease", a.SessionID)
				}
				return nil
			}
			if !res.OK || res.ID == 0 {
				return fmt.Errorf("TryAcquireLease(%s) failed on free session", a.SessionID)
			}
			m.ActiveLeases.Add(res.ID)
			m.AllLeases.Add(res.ID)
			m.LeaseInfo[res.ID] = parLease{SessionID: a.SessionID, Kind: a.Kind, Active: true}
			m.ActiveLease[a.SessionID] = res.ID
			return nil
		},
		stateful.RuleOpts[crashModel, leaseArgs]{
			Pre: func(m crashModel, a leaseArgs) bool { return m.ActiveLease[a.SessionID] == 0 },
		},
	)

	releaseLeaseRule := stateful.BundleRule("ReleaseLease", 4,
		func(m crashModel) stateful.Bundle[int] { return m.ActiveLeases },
		nil,
		func(sut *crashSUT, lid int, _ struct{}) struct{} {
			if l := sut.leases[lid]; l != nil {
				l.Release()
			}
			return struct{}{}
		},
		func(m *crashModel, lid int, _ struct{}, _ struct{}) error {
			if li, ok := m.LeaseInfo[lid]; ok && li.Active {
				li.Active = false
				m.LeaseInfo[lid] = li
				m.ActiveLeases.Remove(lid)
				if m.ActiveLease[li.SessionID] == lid {
					delete(m.ActiveLease, li.SessionID)
				}
			}
			return nil
		},
	)

	// Fault enum starts at 0 = faultNone so Choice-Tape shortlex shrinking strips faults.
	setFaultRule := stateful.Rule("SetDiskFault", 8,
		func(_ crashModel) homun.Gen[diskFault] {
			return gen.OneOf(faultNone, faultNone, faultEIO, faultENOSPC)
		},
		func(sut *crashSUT, f diskFault) struct{} {
			sut.fault = f
			return struct{}{}
		},
		func(m *crashModel, f diskFault, _ struct{}) error {
			m.Fault = f
			return nil
		},
		stateful.RuleOpts[crashModel, diskFault]{
			Pre: func(m crashModel, f diskFault) bool {
				if f == m.Fault {
					return false
				}
				return f == faultNone || !m.ActiveLeases.Empty() || len(m.Mem.Records) > 0 || m.DirtyJournal
			},
		},
	)

	beginRunRule := stateful.BundleRule("BeginRun", 16,
		func(m crashModel) stateful.Bundle[int] { return m.ActiveLeases },
		func(_ int, _ crashModel) homun.Gen[beginArgs] {
			return homun.Custom(func(s *homun.Source) beginArgs {
				return beginArgs{
					Agent:   s.Draw(agentGen),
					Sandbox: s.Draw(sandboxGen),
					Project: s.Draw(gen.OneOf("/p/0", "/p/1")),
					RunTag:  s.Draw(gen.OneOf("run-a", "run-b")),
				}
			})
		},
		func(sut *crashSUT, lid int, a beginArgs) struct {
			RunID int
			Err   error
		} {
			l := sut.leases[lid]
			var run *Run
			err := sut.store.Commit(func(tx *Tx) error {
				var err error
				run, err = tx.BeginRun(l,
					Definition{NodeID: homunNodeID, Agent: a.Agent, Sandbox: a.Sandbox},
					Place{Project: a.Project},
					ExecState{RunID: a.RunTag},
				)
				return err
			})
			if err != nil {
				return struct {
					RunID int
					Err   error
				}{Err: err}
			}
			return struct {
				RunID int
				Err   error
			}{RunID: sut.registerRun(run)}
		},
		func(m *crashModel, lid int, a beginArgs, res struct {
			RunID int
			Err   error
		}) error {
			li, active := m.LeaseInfo[lid]
			if !active || !li.Active {
				if res.Err == nil {
					return fmt.Errorf("BeginRun accepted stale lease %d", lid)
				}
				return nil
			}
			sid := li.SessionID
			if _, exists := m.Mem.Runs[sid]; exists {
				if res.Err == nil {
					return fmt.Errorf("BeginRun(%s) succeeded with existing run", sid)
				}
				return nil
			}
			if wantErr := m.expectedFaultErr(); wantErr != nil {
				if !errors.Is(res.Err, wantErr) || res.RunID != 0 {
					return fmt.Errorf("BeginRun(%s) under fault=%d: got=(%d,%v), want %v", sid, m.Fault, res.RunID, res.Err, wantErr)
				}
				m.FaultedCommits++
				return nil
			}
			if res.Err != nil || res.RunID == 0 {
				return fmt.Errorf("BeginRun(%s) failed: %v", sid, res.Err)
			}
			sb := a.Sandbox
			if rec, ok := m.Mem.Records[sid]; ok {
				sb = MonotonicSandbox(rec.Sandbox, sb)
			}
			m.StartingRuns.Add(res.RunID)
			m.ActiveRuns.Add(res.RunID)
			m.AllRuns.Add(res.RunID)
			m.RunInfo[res.RunID] = parRun{SessionID: sid}
			m.Mem.Runs[sid] = crashRunPersist{
				RunID:   res.RunID,
				Phase:   PhaseStarting,
				Agent:   a.Agent,
				Sandbox: sb,
				Project: a.Project,
				RunTag:  a.RunTag,
			}
			delete(m.Staged, sid)
			m.Durable = cloneCrashSnap(m.Mem)
			m.DirtyJournal = false
			return nil
		},
		stateful.BundleRuleOpts[crashModel, int, beginArgs]{
			Pre: func(m crashModel, lid int, _ beginArgs) bool {
				li, ok := m.LeaseInfo[lid]
				if !ok || !li.Active {
					return false
				}
				_, exists := m.Mem.Runs[li.SessionID]
				return !exists
			},
		},
	)

	runSetHintRule := stateful.BundleRule("RunSetHint", 10,
		func(m crashModel) stateful.Bundle[int] { return m.ActiveRuns },
		func(_ int, _ crashModel) homun.Gen[hintArgs] {
			return homun.Custom(func(s *homun.Source) hintArgs {
				return hintArgs{Cmd: s.Draw(gen.OneOf("", "vim", "claude"))}
			})
		},
		func(sut *crashSUT, rid int, a hintArgs) struct {
			Accepted bool
			Changed  bool
		} {
			r := sut.runs[rid]
			var hint *resume.Hint
			if a.Cmd != "" {
				hint = &resume.Hint{
					Argv:      []string{a.Cmd},
					Source:    resume.SourceOSC7577,
					UpdatedAt: homunBaseTime,
				}
			}
			acc, ch := sut.store.RunSetHint(r, hint)
			return struct {
				Accepted bool
				Changed  bool
			}{Accepted: acc, Changed: ch}
		},
		func(m *crashModel, rid int, a hintArgs, res struct {
			Accepted bool
			Changed  bool
		}) error {
			ri, ok := m.RunInfo[rid]
			if !ok {
				if res.Accepted || res.Changed {
					return fmt.Errorf("RunSetHint accepted unknown run %d", rid)
				}
				return nil
			}
			ar, active := m.Mem.Runs[ri.SessionID]
			if !active || ar.RunID != rid {
				if res.Accepted || res.Changed {
					return fmt.Errorf("RunSetHint accepted stale run %d", rid)
				}
				return nil
			}
			switch ar.Phase {
			case PhaseStarting:
				st := m.Staged[ri.SessionID]
				wantChanged := !(st.HintSet && st.HintCmd == a.Cmd)
				if !res.Accepted || res.Changed != wantChanged {
					return fmt.Errorf("RunSetHint starting(%s): got=(%v,%v), want=(true,%v)", ri.SessionID, res.Accepted, res.Changed, wantChanged)
				}
				st.HintSet = true
				st.HintCmd = a.Cmd
				m.Staged[ri.SessionID] = st
			case PhaseLive:
				rec, hasRec := m.Mem.Records[ri.SessionID]
				if !hasRec {
					if res.Accepted || res.Changed {
						return fmt.Errorf("RunSetHint live(%s) without record returned (%v,%v)", ri.SessionID, res.Accepted, res.Changed)
					}
					return nil
				}
				wantChanged := rec.HintCmd != a.Cmd
				if !res.Accepted || res.Changed != wantChanged {
					return fmt.Errorf("RunSetHint live(%s): got=(%v,%v), want=(true,%v)", ri.SessionID, res.Accepted, res.Changed, wantChanged)
				}
				if wantChanged {
					rec.HintCmd = a.Cmd
					m.Mem.Records[ri.SessionID] = rec
					// PhaseLive RunSetHint stages journal only (does NOT auto-flush).
					m.DirtyJournal = true
				}
			default:
				if res.Accepted || res.Changed {
					return fmt.Errorf("RunSetHint phase=%s returned (%v,%v)", ar.Phase, res.Accepted, res.Changed)
				}
			}
			return nil
		},
	)

	runReportProviderRule := stateful.BundleRule("RunReportProvider", 6,
		func(m crashModel) stateful.Bundle[int] { return m.ActiveRuns },
		func(_ int, _ crashModel) homun.Gen[provArgs] {
			return homun.Custom(func(s *homun.Source) provArgs {
				return provArgs{
					FastMode: s.Draw(gen.Bool()),
					Turns:    s.Draw(gen.UintRange[uint64](1, 5)),
				}
			})
		},
		func(sut *crashSUT, rid int, a provArgs) bool {
			r := sut.runs[rid]
			fast := a.FastMode
			turns := a.Turns
			return sut.store.RunReportProvider(r, ProviderUpdate{
				FastMode: &fast,
				Turns:    &turns,
			})
		},
		func(m *crashModel, rid int, a provArgs, accepted bool) error {
			ri, ok := m.RunInfo[rid]
			if !ok {
				if accepted {
					return fmt.Errorf("RunReportProvider accepted unknown run %d", rid)
				}
				return nil
			}
			ar, active := m.Mem.Runs[ri.SessionID]
			if !active || ar.RunID != rid {
				if accepted {
					return fmt.Errorf("RunReportProvider accepted stale run %d", rid)
				}
				return nil
			}
			switch ar.Phase {
			case PhaseStarting:
				if !accepted {
					return fmt.Errorf("RunReportProvider starting(%s) rejected", ri.SessionID)
				}
				st := m.Staged[ri.SessionID]
				st.FastModeSet = true
				st.FastMode = a.FastMode
				if a.Turns != 0 {
					st.TurnsSet = true
					st.Turns = a.Turns
				}
				m.Staged[ri.SessionID] = st
			case PhaseLive:
				rec, hasRec := m.Mem.Records[ri.SessionID]
				if !hasRec {
					if accepted {
						return fmt.Errorf("RunReportProvider live(%s) without record accepted", ri.SessionID)
					}
					return nil
				}
				if !accepted {
					return fmt.Errorf("RunReportProvider live(%s) rejected", ri.SessionID)
				}
				changed := rec.FastMode != a.FastMode || rec.Turns != a.Turns
				rec.FastMode = a.FastMode
				rec.Turns = a.Turns
				m.Mem.Records[ri.SessionID] = rec
				if changed {
					if m.Fault == faultNone {
						m.Durable = cloneCrashSnap(m.Mem)
						m.DirtyJournal = false
					} else {
						m.DirtyJournal = true
					}
				}
			default:
				if accepted {
					return fmt.Errorf("RunReportProvider phase=%s accepted", ar.Phase)
				}
			}
			return nil
		},
	)

	commitRunRule := stateful.BundleRule("CommitRun", 16,
		func(m crashModel) stateful.Bundle[int] { return m.StartingRuns },
		func(rid int, m crashModel) homun.Gen[commitArgs] {
			return homun.Custom(func(s *homun.Source) commitArgs {
				sid := m.RunInfo[rid].SessionID
				return commitArgs{
					LeaseID:     m.ActiveLease[sid],
					Agent:       s.Draw(agentGen),
					Sandbox:     s.Draw(sandboxGen),
					Project:     s.Draw(gen.OneOf("/p/0", "/p/1")),
					InitialName: s.Draw(gen.OneOf("init-0", "init-1")),
					ConvID:      s.Draw(gen.OneOf("c-1", "c-2")),
					AppliedCmd:  s.Draw(gen.OneOf("", "bash")),
					RunTag:      s.Draw(gen.OneOf("live-a", "live-b")),
					FastMode:    s.Draw(gen.Bool()),
				}
			})
		},
		func(sut *crashSUT, rid int, a commitArgs) error {
			l := sut.leases[a.LeaseID]
			r := sut.runs[rid]
			var applied *resume.Hint
			if a.AppliedCmd != "" {
				applied = &resume.Hint{
					Argv:      []string{a.AppliedCmd},
					Source:    resume.SourceOSC7577,
					UpdatedAt: homunBaseTime,
				}
			}
			return sut.store.Commit(func(tx *Tx) error {
				_, err := tx.CommitRun(l, r, CommitRunOpts{
					Def:             Definition{NodeID: homunNodeID, Agent: a.Agent, Sandbox: a.Sandbox},
					InitialMeta:     Meta{Name: a.InitialName},
					Place:           Place{Project: a.Project},
					Conv:            Conversation{ConversationID: a.ConvID},
					Provider:        ProviderState{FastMode: a.FastMode},
					AppliedHint:     applied,
					Exec:            ExecState{RunID: a.RunTag},
					ClearForceFresh: true,
				})
				return err
			})
		},
		func(m *crashModel, rid int, a commitArgs, err error) error {
			li, active := m.LeaseInfo[a.LeaseID]
			if !active || !li.Active {
				if err == nil {
					return fmt.Errorf("CommitRun accepted stale lease %d", a.LeaseID)
				}
				return nil
			}
			ri, runKnown := m.RunInfo[rid]
			if !runKnown || ri.SessionID != li.SessionID {
				if err == nil {
					return fmt.Errorf("CommitRun accepted mismatched run %d", rid)
				}
				return nil
			}
			sid := li.SessionID
			ar, hasRun := m.Mem.Runs[sid]
			if !hasRun || ar.RunID != rid || ar.Phase != PhaseStarting {
				if err == nil {
					return fmt.Errorf("CommitRun(%s) accepted non-starting run", sid)
				}
				return nil
			}
			if wantErr := m.expectedFaultErr(); wantErr != nil {
				if !errors.Is(err, wantErr) {
					return fmt.Errorf("CommitRun(%s) under fault=%d: got=%v want=%v", sid, m.Fault, err, wantErr)
				}
				m.FaultedCommits++
				return nil
			}
			if err != nil {
				return fmt.Errorf("CommitRun(%s) failed: %v", sid, err)
			}

			prev, hasPrev := m.Mem.Records[sid]
			rec := prev.clone()
			sb := a.Sandbox
			if hasPrev {
				sb = MonotonicSandbox(prev.Sandbox, sb)
			}
			rec.Agent = a.Agent
			rec.Sandbox = sb
			m.recordSandbox(sid, sb)
			if !hasPrev {
				rec.Name = a.InitialName
				rec.UserNamed = false
			}
			st := m.Staged[sid]
			if st.AutoTitle != "" {
				rec.AutoTitle = st.AutoTitle
			}
			if st.Title != "" {
				rec.Title = st.Title
			}
			rec.Project = a.Project
			rec.ExtraDirs = nil
			rec.PromotionToken = ""
			rec.ConvID = a.ConvID
			if st.ConvID != "" {
				rec.ConvID = st.ConvID
			}
			if !hasPrev {
				rec.SegmentCount = 0
			}
			rec.FastMode = a.FastMode
			if st.FastModeSet {
				rec.FastMode = st.FastMode
			}
			rec.Turns = 0
			if st.TurnsSet {
				rec.Turns = st.Turns
			}
			rec.WasRunning = true
			if st.HintSet {
				rec.HintCmd = st.HintCmd
			} else {
				rec.HintCmd = a.AppliedCmd
			}
			rec.ForceFresh = false
			rec.HasExitCode = false
			rec.ExitCode = 0
			m.Mem.Records[sid] = rec
			delete(m.Staged, sid)
			m.StartingRuns.Remove(rid)

			m.Mem.Runs[sid] = crashRunPersist{
				RunID:   rid,
				Phase:   PhaseLive,
				Agent:   rec.Agent,
				Sandbox: rec.Sandbox,
				Project: rec.Project,
				RunTag:  a.RunTag,
			}
			m.Durable = cloneCrashSnap(m.Mem)
			m.DirtyJournal = false
			return nil
		},
		stateful.BundleRuleOpts[crashModel, int, commitArgs]{
			Pre: func(m crashModel, _ int, a commitArgs) bool { return a.LeaseID != 0 },
		},
	)

	abortRunRule := stateful.BundleRule("AbortRun", 10,
		func(m crashModel) stateful.Bundle[int] { return m.StartingRuns },
		func(rid int, m crashModel) homun.Gen[abortArgs] {
			sid := m.RunInfo[rid].SessionID
			return gen.Const(abortArgs{LeaseID: m.ActiveLease[sid]})
		},
		func(sut *crashSUT, rid int, a abortArgs) error {
			return sut.store.Commit(func(tx *Tx) error {
				return tx.AbortRun(sut.leases[a.LeaseID], sut.runs[rid])
			})
		},
		func(m *crashModel, rid int, a abortArgs, err error) error {
			li, active := m.LeaseInfo[a.LeaseID]
			if !active || !li.Active {
				if err == nil {
					return fmt.Errorf("AbortRun accepted stale lease %d", a.LeaseID)
				}
				return nil
			}
			sid := li.SessionID
			ar, hasRun := m.Mem.Runs[sid]
			dirty := hasRun && ar.RunID == rid && ar.Phase == PhaseStarting
			if dirty {
				if wantErr := m.expectedFaultErr(); wantErr != nil {
					if !errors.Is(err, wantErr) {
						return fmt.Errorf("AbortRun(%s) under fault=%d: got=%v want=%v", sid, m.Fault, err, wantErr)
					}
					m.FaultedCommits++
					return nil
				}
			}
			if err != nil {
				return fmt.Errorf("AbortRun(%s) failed: %v", sid, err)
			}
			if dirty {
				delete(m.Mem.Runs, sid)
				delete(m.Staged, sid)
				m.StartingRuns.Remove(rid)
				m.ActiveRuns.Remove(rid)
				m.AbortedStarts++
				m.Durable = cloneCrashSnap(m.Mem)
				m.DirtyJournal = false
			}
			return nil
		},
		stateful.BundleRuleOpts[crashModel, int, abortArgs]{
			Pre: func(m crashModel, _ int, a abortArgs) bool { return a.LeaseID != 0 },
		},
	)

	endRunRule := stateful.BundleRule("EndRun", 5,
		func(m crashModel) stateful.Bundle[int] { return m.ActiveRuns },
		func(rid int, m crashModel) homun.Gen[endArgs] {
			sid := m.RunInfo[rid].SessionID
			return homun.Custom(func(s *homun.Source) endArgs {
				return endArgs{
					LeaseID:      m.ActiveLease[sid],
					ExitCode:     s.Draw(gen.IntRange[int64](0, 2)),
					ClearRestore: s.Draw(gen.Bool()),
				}
			})
		},
		func(sut *crashSUT, rid int, a endArgs) error {
			code := a.ExitCode
			return sut.store.Commit(func(tx *Tx) error {
				return tx.EndRun("", sut.runs[rid], sut.leases[a.LeaseID], EndRunOpts{
					ExitCode:     &code,
					ClearRestore: a.ClearRestore,
				})
			})
		},
		func(m *crashModel, rid int, a endArgs, err error) error {
			li, active := m.LeaseInfo[a.LeaseID]
			if !active || !li.Active {
				if err == nil {
					return fmt.Errorf("EndRun accepted stale lease")
				}
				return nil
			}
			sid := li.SessionID
			ar, hasRun := m.Mem.Runs[sid]
			if !hasRun || ar.RunID != rid {
				if err != nil {
					return fmt.Errorf("EndRun stale run returned err: %v", err)
				}
				return nil
			}
			if wantErr := m.expectedFaultErr(); wantErr != nil {
				if !errors.Is(err, wantErr) {
					return fmt.Errorf("EndRun(%s) under fault=%d: got=%v want=%v", sid, m.Fault, err, wantErr)
				}
				m.FaultedCommits++
				return nil
			}
			if err != nil {
				return fmt.Errorf("EndRun(%s) failed: %v", sid, err)
			}
			delete(m.Mem.Runs, sid)
			delete(m.Staged, sid)
			m.StartingRuns.Remove(rid)
			m.ActiveRuns.Remove(rid)
			if rec, exists := m.Mem.Records[sid]; exists {
				rec.HasExitCode = true
				rec.ExitCode = a.ExitCode
				if a.ClearRestore {
					rec.WasRunning = false
					rec.HintCmd = ""
				}
				m.Mem.Records[sid] = rec
			}
			m.Durable = cloneCrashSnap(m.Mem)
			m.DirtyJournal = false
			return nil
		},
		stateful.BundleRuleOpts[crashModel, int, endArgs]{
			Pre: func(m crashModel, _ int, a endArgs) bool { return a.LeaseID != 0 },
		},
	)

	setNameRule := stateful.Rule("SetName", 6,
		func(_ crashModel) homun.Gen[nameArgs] {
			return homun.Custom(func(s *homun.Source) nameArgs {
				return nameArgs{
					SessionID: s.Draw(sidGen),
					Name:      s.Draw(gen.OneOf("n1", "n2", "n3")),
				}
			})
		},
		func(sut *crashSUT, a nameArgs) error {
			_, err := sut.store.SetName(a.SessionID, a.Name)
			return err
		},
		func(m *crashModel, a nameArgs, err error) error {
			rec, ok := m.Mem.Records[a.SessionID]
			if !ok {
				if err == nil {
					return fmt.Errorf("SetName(%s) on missing record succeeded", a.SessionID)
				}
				return nil
			}
			if wantErr := m.expectedFaultErr(); wantErr != nil {
				if !errors.Is(err, wantErr) {
					return fmt.Errorf("SetName(%s) under fault=%d: got=%v want=%v", a.SessionID, m.Fault, err, wantErr)
				}
				m.FaultedCommits++
				return nil
			}
			if err != nil {
				return fmt.Errorf("SetName(%s) failed: %v", a.SessionID, err)
			}
			rec.Name = a.Name
			rec.UserNamed = true
			m.Mem.Records[a.SessionID] = rec
			m.Durable = cloneCrashSnap(m.Mem)
			m.DirtyJournal = false
			return nil
		},
		stateful.RuleOpts[crashModel, nameArgs]{
			Pre: func(m crashModel, _ nameArgs) bool { return len(m.Mem.Records) > 0 },
		},
	)

	setCheckpointRule := stateful.Rule("SetCheckpoint", 5,
		func(_ crashModel) homun.Gen[cpArgs] {
			return homun.Custom(func(s *homun.Source) cpArgs {
				return cpArgs{
					SessionID: s.Draw(sidGen),
					Commit:    s.Draw(gen.OneOf("c1", "c2", "c3")),
					Seq:       s.Draw(gen.UintRange[uint64](1, 4)),
				}
			})
		},
		func(sut *crashSUT, a cpArgs) bool {
			return sut.store.SetCheckpoint(a.SessionID, TurnCheckpoint{
				Commit:      a.Commit,
				WorktreeKey: a.SessionID,
				Seq:         a.Seq,
			})
		},
		func(m *crashModel, a cpArgs, got bool) error {
			rec, ok := m.Mem.Records[a.SessionID]
			if !ok {
				if got {
					return fmt.Errorf("SetCheckpoint(%s) on missing record returned true", a.SessionID)
				}
				return nil
			}
			if rec.HasCheckpoint && rec.CPSeq > a.Seq {
				if got {
					return fmt.Errorf("SetCheckpoint(%s) accepted regressed seq %d < %d", a.SessionID, a.Seq, rec.CPSeq)
				}
				return nil
			}
			if !got {
				return fmt.Errorf("SetCheckpoint(%s) rejected valid seq %d", a.SessionID, a.Seq)
			}
			if rec.HasCheckpoint && rec.CPCommit == a.Commit && rec.CPSeq == a.Seq && !m.DirtyJournal {
				return nil // on disk as it is, so nothing is written
			}
			rec.HasCheckpoint = true
			rec.CPCommit = a.Commit
			rec.CPSeq = a.Seq
			m.Mem.Records[a.SessionID] = rec
			if m.Fault == faultNone {
				m.Durable = cloneCrashSnap(m.Mem)
				m.DirtyJournal = false
			} else {
				m.DirtyJournal = true
			}
			return nil
		},
		stateful.RuleOpts[crashModel, cpArgs]{
			Pre: func(m crashModel, _ cpArgs) bool { return len(m.Mem.Records) > 0 },
		},
	)

	moveRule := stateful.BundleRule("Move", 4,
		func(m crashModel) stateful.Bundle[int] { return m.ActiveLeases },
		func(_ int, _ crashModel) homun.Gen[moveArgs] {
			return homun.Custom(func(s *homun.Source) moveArgs {
				return moveArgs{
					Project:    s.Draw(gen.OneOf("/p/wt0", "/p/wt1")),
					ExtraDirs:  s.Draw(gen.SliceOf(gen.OneOf("/d1", "/d2"), 0, 2)),
					Token:      s.Draw(gen.OneOf("prm-1", "prm-2")),
					Handoff:    s.Draw(gen.OneOf("", "ho-1")),
					ForceFresh: s.Draw(gen.Bool()),
				}
			})
		},
		func(sut *crashSUT, lid int, a moveArgs) error {
			return sut.store.Commit(func(tx *Tx) error {
				_, err := tx.Move(sut.leases[lid], MoveOpts{
					Place:  Place{Project: a.Project, ExtraDirs: a.ExtraDirs, PromotionToken: a.Token},
					Outbox: &Outbox{PendingHandoff: a.Handoff, ForceFresh: a.ForceFresh},
				})
				return err
			})
		},
		func(m *crashModel, lid int, a moveArgs, err error) error {
			li, active := m.LeaseInfo[lid]
			if !active || !li.Active {
				if err == nil {
					return fmt.Errorf("Move accepted stale lease")
				}
				return nil
			}
			rec, ok := m.Mem.Records[li.SessionID]
			if !ok {
				if err == nil {
					return fmt.Errorf("Move on missing record succeeded")
				}
				return nil
			}
			if wantErr := m.expectedFaultErr(); wantErr != nil {
				if !errors.Is(err, wantErr) {
					return fmt.Errorf("Move(%s) under fault=%d: got=%v want=%v", li.SessionID, m.Fault, err, wantErr)
				}
				m.FaultedCommits++
				return nil
			}
			if err != nil {
				return fmt.Errorf("Move(%s) failed: %v", li.SessionID, err)
			}
			rec.Project = a.Project
			if len(a.ExtraDirs) == 0 {
				rec.ExtraDirs = nil
			} else {
				rec.ExtraDirs = slices.Clone(a.ExtraDirs)
			}
			rec.PromotionToken = a.Token
			rec.PendingHandoff = a.Handoff
			rec.ForceFresh = a.ForceFresh
			m.Mem.Records[li.SessionID] = rec
			m.Durable = cloneCrashSnap(m.Mem)
			m.DirtyJournal = false
			return nil
		},
		stateful.BundleRuleOpts[crashModel, int, moveArgs]{
			Pre: func(m crashModel, lid int, _ moveArgs) bool {
				_, ok := m.Mem.Records[m.LeaseInfo[lid].SessionID]
				return ok
			},
			CloneArgs: func(a moveArgs) moveArgs {
				a.ExtraDirs = slices.Clone(a.ExtraDirs)
				return a
			},
		},
	)

	commitSwitchRule := stateful.BundleRule("CommitSwitch", 4,
		func(m crashModel) stateful.Bundle[int] { return m.ActiveLeases },
		func(_ int, _ crashModel) homun.Gen[switchArgs] {
			return homun.Custom(func(s *homun.Source) switchArgs {
				n := s.Draw(gen.IntRange(0, 2))
				segs := make([]TranscriptSegment, n)
				for i := range n {
					segs[i] = TranscriptSegment{
						Agent:          s.Draw(agentGen),
						ConversationID: fmt.Sprintf("seg-%d", i),
						SwitchedAt:     homunBaseTime,
					}
				}
				return switchArgs{
					Agent:    s.Draw(agentGen),
					Sandbox:  s.Draw(sandboxGen),
					ConvID:   s.Draw(gen.OneOf("sw-1", "sw-2")),
					Handoff:  s.Draw(gen.OneOf("", "sw-ho")),
					Segments: segs,
				}
			})
		},
		func(sut *crashSUT, lid int, a switchArgs) error {
			return sut.store.Commit(func(tx *Tx) error {
				_, err := tx.CommitSwitch(sut.leases[lid], SwitchOpts{
					Def:    Definition{NodeID: homunNodeID, Agent: a.Agent, Sandbox: a.Sandbox},
					Conv:   Conversation{ConversationID: a.ConvID, Segments: a.Segments},
					Outbox: Outbox{PendingHandoff: a.Handoff, ForceFresh: true},
				})
				return err
			})
		},
		func(m *crashModel, lid int, a switchArgs, err error) error {
			li, active := m.LeaseInfo[lid]
			if !active || !li.Active {
				if err == nil {
					return fmt.Errorf("CommitSwitch accepted stale lease")
				}
				return nil
			}
			rec, ok := m.Mem.Records[li.SessionID]
			if !ok {
				if err == nil {
					return fmt.Errorf("CommitSwitch on missing record succeeded")
				}
				return nil
			}
			if wantErr := m.expectedFaultErr(); wantErr != nil {
				if !errors.Is(err, wantErr) {
					return fmt.Errorf("CommitSwitch(%s) under fault=%d: got=%v want=%v", li.SessionID, m.Fault, err, wantErr)
				}
				m.FaultedCommits++
				return nil
			}
			if err != nil {
				return fmt.Errorf("CommitSwitch(%s) failed: %v", li.SessionID, err)
			}
			rec.Agent = a.Agent
			rec.Sandbox = MonotonicSandbox(rec.Sandbox, a.Sandbox)
			m.recordSandbox(li.SessionID, rec.Sandbox)
			rec.ConvID = a.ConvID
			rec.SegmentCount = len(a.Segments)
			rec.PendingHandoff = a.Handoff
			rec.ForceFresh = true
			m.Mem.Records[li.SessionID] = rec
			m.Durable = cloneCrashSnap(m.Mem)
			m.DirtyJournal = false
			return nil
		},
		stateful.BundleRuleOpts[crashModel, int, switchArgs]{
			Pre: func(m crashModel, lid int, _ switchArgs) bool {
				_, ok := m.Mem.Records[m.LeaseInfo[lid].SessionID]
				return ok
			},
			CloneArgs: func(a switchArgs) switchArgs {
				a.Segments = slices.Clone(a.Segments)
				return a
			},
		},
	)

	deleteSessionRule := stateful.BundleRule("DeleteSession", 3,
		func(m crashModel) stateful.Bundle[int] { return m.ActiveLeases },
		nil,
		func(sut *crashSUT, lid int, _ struct{}) error {
			return sut.store.Commit(func(tx *Tx) error {
				return tx.DeleteSession(sut.leases[lid])
			})
		},
		func(m *crashModel, lid int, _ struct{}, err error) error {
			li, active := m.LeaseInfo[lid]
			if !active || !li.Active {
				if err == nil {
					return fmt.Errorf("DeleteSession accepted stale lease")
				}
				return nil
			}
			_, hasRec := m.Mem.Records[li.SessionID]
			ar, hasRun := m.Mem.Runs[li.SessionID]
			dirty := hasRec || hasRun
			if dirty {
				if wantErr := m.expectedFaultErr(); wantErr != nil {
					if !errors.Is(err, wantErr) {
						return fmt.Errorf("DeleteSession(%s) under fault=%d: got=%v want=%v", li.SessionID, m.Fault, err, wantErr)
					}
					m.FaultedCommits++
					return nil
				}
			}
			if err != nil {
				return fmt.Errorf("DeleteSession(%s) failed: %v", li.SessionID, err)
			}
			delete(m.Mem.Records, li.SessionID)
			delete(m.Mem.Runs, li.SessionID)
			delete(m.Staged, li.SessionID)
			delete(m.MaxSandboxRank, li.SessionID)
			if hasRun {
				m.StartingRuns.Remove(ar.RunID)
				m.ActiveRuns.Remove(ar.RunID)
			}
			if dirty {
				m.Durable = cloneCrashSnap(m.Mem)
				m.DirtyJournal = false
			}
			return nil
		},
		stateful.BundleRuleOpts[crashModel, int, struct{}]{
			Pre: func(m crashModel, lid int, _ struct{}) bool {
				sid := m.LeaseInfo[lid].SessionID
				_, hasRec := m.Mem.Records[sid]
				_, hasRun := m.Mem.Runs[sid]
				return hasRec || hasRun
			},
		},
	)

	flushRule := stateful.Rule("Flush", 12,
		func(_ crashModel) homun.Gen[struct{}] { return gen.Const(struct{}{}) },
		func(sut *crashSUT, _ struct{}) error {
			return sut.store.Flush()
		},
		func(m *crashModel, _ struct{}, err error) error {
			if !m.DirtyJournal {
				if err != nil {
					return fmt.Errorf("Flush with clean journal failed: %v", err)
				}
				return nil
			}
			if wantErr := m.expectedFaultErr(); wantErr != nil {
				if !errors.Is(err, wantErr) {
					return fmt.Errorf("Flush dirty journal under fault=%d: got=%v want=%v", m.Fault, err, wantErr)
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("Flush failed: %v", err)
			}
			m.Durable = cloneCrashSnap(m.Mem)
			m.DirtyJournal = false
			return nil
		},
		stateful.RuleOpts[crashModel, struct{}]{
			Pre: func(m crashModel, _ struct{}) bool { return m.DirtyJournal },
		},
	)

	crashAndReloadRule := stateful.Rule("CrashAndReload", 8,
		func(_ crashModel) homun.Gen[reloadArgs] {
			return homun.Custom(func(s *homun.Source) reloadArgs {
				return reloadArgs{GracefulFlush: s.Draw(gen.Bool())}
			})
		},
		func(sut *crashSUT, a reloadArgs) reloadRes {
			var flushErr error
			if a.GracefulFlush {
				flushErr = sut.store.Flush()
			}
			reloaded := sut.newBoundStore()
			loadRes, loadErr := reloaded.Load(sut.dir, homunNodeID)
			if loadErr != nil {
				return reloadRes{FlushErr: flushErr, LoadErr: loadErr}
			}
			for _, l := range sut.leases {
				l.Release()
			}
			sut.store = reloaded
			rebound := map[string]int{}
			for _, sid := range homunCrashSessions {
				if r, ok := sut.store.Run(sid); ok {
					rebound[sid] = sut.registerRun(r)
				}
			}
			return reloadRes{
				FlushErr:  flushErr,
				LoadErr:   nil,
				Migrated:  loadRes.Migrated,
				ReboundID: rebound,
			}
		},
		func(m *crashModel, a reloadArgs, res reloadRes) error {
			if a.GracefulFlush {
				if m.DirtyJournal {
					if wantErr := m.expectedFaultErr(); wantErr != nil {
						if !errors.Is(res.FlushErr, wantErr) {
							return fmt.Errorf("graceful Flush under fault=%d: got=%v want=%v", m.Fault, res.FlushErr, wantErr)
						}
					} else if res.FlushErr != nil {
						return fmt.Errorf("graceful Flush failed: %v", res.FlushErr)
					} else {
						m.Durable = cloneCrashSnap(m.Mem)
						m.DirtyJournal = false
					}
				} else if res.FlushErr != nil {
					return fmt.Errorf("graceful Flush clean failed: %v", res.FlushErr)
				}
			}
			if res.LoadErr != nil {
				return fmt.Errorf("CrashAndReload Load failed: %v", res.LoadErr)
			}
			if res.Migrated {
				return fmt.Errorf("CrashAndReload unexpectedly migrated")
			}
			if m.DirtyJournal {
				m.UncleanDrops++
			}
			m.Mem = cloneCrashSnap(m.Durable)
			m.DirtyJournal = false
			m.Staged = map[string]stagedStart{}
			for lid, li := range m.LeaseInfo {
				if li.Active {
					li.Active = false
					m.LeaseInfo[lid] = li
				}
			}
			m.ActiveLeases = stateful.Bundle[int]{}
			m.ActiveLease = map[string]int{}
			m.StartingRuns = stateful.Bundle[int]{}
			m.ActiveRuns = stateful.Bundle[int]{}

			if len(res.ReboundID) != len(m.Mem.Runs) {
				return fmt.Errorf("rebound runs=%v != durable runs=%v", res.ReboundID, m.Mem.Runs)
			}
			for sid, newRID := range res.ReboundID {
				rp, ok := m.Mem.Runs[sid]
				if !ok {
					return fmt.Errorf("rebound unexpected run for %s", sid)
				}
				rp.RunID = newRID
				m.Mem.Runs[sid] = rp
				drp := m.Durable.Runs[sid]
				drp.RunID = newRID
				m.Durable.Runs[sid] = drp
				m.ActiveRuns.Add(newRID)
				if rp.Phase == PhaseStarting {
					m.StartingRuns.Add(newRID)
				}
				m.AllRuns.Add(newRID)
				m.RunInfo[newRID] = parRun{SessionID: sid}
			}
			m.CrashReloads++
			return nil
		},
		stateful.RuleOpts[crashModel, reloadArgs]{
			Pre: func(m crashModel, _ reloadArgs) bool {
				return len(m.Mem.Records) > 0 || len(m.Mem.Runs) > 0
			},
		},
	)

	stateful.Run(t, stateful.Config[*crashSUT, crashModel]{
		MaxSteps: 75,
		NewSUT:   newCrashSUT,
		CloseSUT: func(s *crashSUT) { s.close() },
		NewModel: newCrashModel,
		Actions: []stateful.ActionSpec[*crashSUT, crashModel]{
			acquireLeaseRule,
			releaseLeaseRule,
			setFaultRule,
			beginRunRule,
			runSetHintRule,
			runReportProviderRule,
			commitRunRule,
			abortRunRule,
			endRunRule,
			setNameRule,
			setCheckpointRule,
			moveRule,
			commitSwitchRule,
			deleteSessionRule,
			flushRule,
			crashAndReloadRule,
		},
		CheckInvariant: func(sut *crashSUT, m crashModel) error {
			memRecs, memRuns := sut.store.SnapshotClone()
			if err := compareCrashSnap("live mem", m.Mem, memRecs, memRuns); err != nil {
				return err
			}
			if err := checkStoppedInfoClean(memRecs, homunNodeID); err != nil {
				return err
			}
			for id, rec := range memRecs {
				if maxRank, ok := m.MaxSandboxRank[id]; ok && sandboxRank(rec.Def.Sandbox) < maxRank {
					return fmt.Errorf("record %s sandbox weakened to %q (min rank %d)", id, rec.Def.Sandbox, maxRank)
				}
			}
			v2Path := filepath.Join(sut.dir, V2Filename)
			data, err := os.ReadFile(v2Path)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					if len(m.Durable.Records) != 0 || len(m.Durable.Runs) != 0 {
						return fmt.Errorf("missing %s on disk despite non-empty durable model", V2Filename)
					}
					return nil
				}
				return fmt.Errorf("read %s: %w", v2Path, err)
			}
			f, err := ParseFileV2(data, homunNodeID)
			if err != nil {
				return fmt.Errorf("corrupt %s on disk: %w", V2Filename, err)
			}
			if err := compareCrashSnap("disk durable", m.Durable, f.Records, f.Runs); err != nil {
				return err
			}
			return nil
		},
		AfterStep: func(t *homun.T, _ *crashSUT, m crashModel) {
			t.Target(float64(len(m.Mem.Records)*10 + m.FaultedCommits*15 + m.CrashReloads*12 + m.UncleanDrops*20 + m.AbortedStarts*8))
			t.Cover("multi_session_records", 15, len(m.Mem.Records) >= 2)
			t.Cover("faulted_commit_rollback", 20, m.FaultedCommits > 0)
			t.Cover("crash_reload_verified", 35, m.CrashReloads > 0)
			t.Cover("unclean_journal_drop_verified", 5, m.UncleanDrops > 0)
			t.Cover("aborted_start_verified", 5, m.AbortedStarts > 0)
		},
	}, homun.WithChecks(150), homun.WithPropID("sessionstore_crash_recovery_seq"))
}

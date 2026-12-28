package session

import (
	"cmp"
	"fmt"
	"hash/fnv"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	// testSpecCaps intentionally includes both static non-dynamic bits and a
	// dynamic bit (CapForkTip) so every Info() check verifies static bits are
	// preserved while dynamic bits in Spec.Caps are masked out.
	testSpecCaps = protocol.CapChat | protocol.CapACP | protocol.CapHooks | protocol.CapForkTip
	testBaseCaps = testSpecCaps &^ DynamicSessionCapMask
)

var (
	allAgentStatuses = []protocol.AgentStatus{
		protocol.AgentIdle,
		protocol.AgentWorking,
		protocol.AgentWaiting,
		protocol.AgentDone,
		protocol.AgentCompacting,
		protocol.AgentError,
	}
	finishAgentStatuses = []protocol.AgentStatus{
		protocol.AgentIdle,
		protocol.AgentWorking,
		protocol.AgentDone,
		protocol.AgentCompacting,
		protocol.AgentError,
	}
	approvalIDs   = []string{"ap-1", "ap-2", "ap-3", ""}
	approvalTools = []string{"Bash", "Edit", "Read"}
)

type approvalRef struct {
	seq int64
	id  string
}

type sessionSUT struct {
	s *Session

	onChangeCount      atomic.Int64
	onCloseCount       atomic.Int64
	onUsageReportCount atomic.Int64

	mu              sync.Mutex
	approvalChs     []<-chan struct{}
	activeCh        <-chan struct{}
	lastUsageReport *protocol.Usage
}

func newHeadlessSessionSUT(remote bool) *sessionSUT {
	sut := &sessionSUT{}
	s, err := StartHeadless(Spec{
		ID:     "homun-headless",
		NodeID: "node-homun",
		Agent:  "homun-test-agent",
		Cols:   40,
		Rows:   10,
		Caps:   testSpecCaps,
		Remote: remote,
		OnChange: func() {
			sut.onChangeCount.Add(1)
		},
		OnClose: func() error {
			sut.onCloseCount.Add(1)
			return nil
		},
		OnUsageReport: func(u *protocol.Usage) {
			sut.onUsageReportCount.Add(1)
			sut.mu.Lock()
			sut.lastUsageReport = proto.CloneOf(u)
			sut.mu.Unlock()
		},
	})
	if err != nil {
		panic(fmt.Sprintf("StartHeadless: %v", err))
	}
	sut.s = s
	// Ignore initial StartHeadless publish notification so post-start deltas are exact.
	sut.onChangeCount.Store(0)
	return sut
}

func closeAndVerifyHeadlessSUT(sut *sessionSUT) {
	if sut == nil || sut.s == nil {
		return
	}
	_ = sut.s.Close()
	if !chanClosed(sut.s.Done()) {
		panic("session Done() not closed after Close()")
	}
	sut.mu.Lock()
	defer sut.mu.Unlock()
	for i, ch := range sut.approvalChs {
		if !chanClosed(ch) {
			panic(fmt.Sprintf("approvalDone channel #%d leaked open after Close()", i))
		}
	}
}

func chanClosed(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

type sessionModel struct {
	baseCaps uint32
	remote   bool

	state        protocol.SessionState
	status       protocol.AgentStatus
	statusSeq    int64
	hasApproval  bool
	approvalID   string
	approvalTool string

	pubStatus    protocol.AgentStatus
	pubApproval  string
	pubSeq       uint64
	pubAttention uint64
	pubSeen      uint64
	pubTurns     uint64
	pubInTurn    bool

	reported       *protocol.Usage
	fastMode       bool
	usageCallbacks int64
	dynCaps        uint32
	onCloseCalls   int64

	// Generation hints only (excluded from EqualModel / HashModel).
	approvalHistory []approvalRef
	// Coverage flags for sequential AfterStep classification (excluded from EqualModel / HashModel).
	sawStaleStatus       bool
	sawToolBlocked       bool
	sawApprovalCleared   bool
	sawApprovalDone      bool
	sawPostExitOp        bool
	sawPostExitFastMode  bool
	sawDynCapsChange     bool
	sawUsageCallback     bool
	sawDoubleClose       bool
	sawAnonymousApproval bool
}

func newSessionModel(remote bool) sessionModel {
	m := sessionModel{
		baseCaps: testBaseCaps,
		remote:   remote,
		state:    protocol.StateRunning,
		status:   protocol.AgentIdle,
	}
	m.recompute()
	return m
}

func cloneSessionModel(m sessionModel) sessionModel {
	out := m
	out.reported = proto.CloneOf(m.reported)
	out.approvalHistory = slices.Clone(m.approvalHistory)
	return out
}

func equalSessionModel(a, b sessionModel) bool {
	if a.baseCaps != b.baseCaps ||
		a.remote != b.remote ||
		a.state != b.state ||
		a.status != b.status ||
		a.statusSeq != b.statusSeq ||
		a.hasApproval != b.hasApproval ||
		a.approvalID != b.approvalID ||
		a.approvalTool != b.approvalTool ||
		a.pubStatus != b.pubStatus ||
		a.pubApproval != b.pubApproval ||
		a.pubSeq != b.pubSeq ||
		a.pubAttention != b.pubAttention ||
		a.pubSeen != b.pubSeen ||
		a.pubTurns != b.pubTurns ||
		a.pubInTurn != b.pubInTurn ||
		a.fastMode != b.fastMode ||
		a.usageCallbacks != b.usageCallbacks ||
		a.dynCaps != b.dynCaps ||
		a.onCloseCalls != b.onCloseCalls {
		return false
	}
	if (a.reported == nil) != (b.reported == nil) {
		return false
	}
	return proto.Equal(a.reported, b.reported)
}

func hashSessionModel(m sessionModel) uint64 {
	h := fnv.New64a()
	writeU64 := func(v uint64) {
		var b [8]byte
		b[0] = byte(v)
		b[1] = byte(v >> 8)
		b[2] = byte(v >> 16)
		b[3] = byte(v >> 24)
		b[4] = byte(v >> 32)
		b[5] = byte(v >> 40)
		b[6] = byte(v >> 48)
		b[7] = byte(v >> 56)
		_, _ = h.Write(b[:])
	}
	writeBool := func(v bool) {
		if v {
			writeU64(1)
		} else {
			writeU64(0)
		}
	}
	writeStr := func(s string) {
		writeU64(uint64(len(s)))
		_, _ = h.Write([]byte(s))
	}

	writeU64(uint64(m.baseCaps))
	writeBool(m.remote)
	writeStr(m.state)
	writeStr(m.status)
	writeU64(uint64(m.statusSeq))
	writeBool(m.hasApproval)
	writeStr(m.approvalID)
	writeStr(m.approvalTool)
	writeStr(m.pubStatus)
	writeStr(m.pubApproval)
	writeU64(m.pubSeq)
	writeU64(m.pubAttention)
	writeU64(m.pubSeen)
	writeU64(m.pubTurns)
	writeBool(m.pubInTurn)
	writeBool(m.fastMode)
	writeU64(uint64(m.usageCallbacks))
	writeU64(uint64(m.dynCaps))
	writeU64(uint64(m.onCloseCalls))
	writeBool(m.reported != nil)
	if m.reported != nil {
		writeU64(uint64(m.reported.GetWindow()))
		writeU64(uint64(m.reported.GetInput()))
		writeU64(uint64(m.reported.GetOutput()))
		writeU64(uint64(m.reported.GetCachedInput()))
		writeU64(uint64(m.reported.GetContext()))
		writeStr(m.reported.GetModel())
		writeStr(m.reported.GetEffort())
		writeStr(m.reported.GetPermissionMode())
		if m.reported.FastMode == nil {
			writeU64(0)
		} else if *m.reported.FastMode {
			writeU64(2)
		} else {
			writeU64(1)
		}
		writeU64(math.Float64bits(m.reported.GetCostUsd()))
		writeU64(uint64(len(m.reported.GetLimits())))
		for _, lim := range m.reported.GetLimits() {
			writeU64(uint64(lim.GetMinutes()))
			writeU64(math.Float64bits(lim.GetUsed()))
			writeU64(uint64(lim.GetResets()))
		}
	}
	return h.Sum64()
}

func (m *sessionModel) derive() protocol.AgentStatus {
	if m.state == protocol.StateExited {
		return ""
	}
	if m.hasApproval {
		return protocol.AgentWaiting
	}
	return m.status
}

func (m *sessionModel) recompute() bool {
	status := m.derive()
	approval := ""
	if m.hasApproval {
		approval = m.approvalID
	}
	if status == m.pubStatus && approval == m.pubApproval {
		return false
	}
	prev, prevApproval := m.pubStatus, m.pubApproval
	m.pubStatus, m.pubApproval = status, approval
	m.pubSeq++
	switch {
	case protocol.AtWork(status):
		m.pubInTurn = true
	case status != protocol.AgentWaiting && m.pubInTurn:
		m.pubTurns++
		m.pubInTurn = false
	}
	asks := status == protocol.AgentWaiting && (prev != protocol.AgentWaiting || (approval != prevApproval && approval != ""))
	if asks ||
		(status == protocol.AgentDone && prev != protocol.AgentDone) ||
		(status == protocol.AgentError && prev != protocol.AgentError) {
		m.pubAttention = m.pubSeq
	}
	return true
}

func (m *sessionModel) expectedCaps() uint32 {
	caps := m.baseCaps | (m.dynCaps & DynamicSessionCapMask)
	if m.remote {
		caps = (caps &^ (protocol.CapChat | protocol.CapHooks | protocol.CapSubAgents | DynamicSessionCapMask)) | protocol.CapDirectSSH
	}
	return caps
}

func (m *sessionModel) expectedIdle() bool {
	return m.state == protocol.StateRunning && (m.pubStatus == protocol.AgentIdle || m.pubStatus == protocol.AgentDone)
}

func (m *sessionModel) expectedFastMode() bool {
	return m.state != protocol.StateExited && m.fastMode
}

func (m *sessionModel) recordApprovalHistory(seq int64, id string) {
	ref := approvalRef{seq: seq, id: id}
	if !slices.Contains(m.approvalHistory, ref) {
		if len(m.approvalHistory) >= 6 {
			m.approvalHistory = append(m.approvalHistory[1:], ref)
		} else {
			m.approvalHistory = append(m.approvalHistory, ref)
		}
	}
}

func (m *sessionModel) applyReportStatus(status protocol.AgentStatus, seq int64) (accepted, changed bool) {
	if m.state == protocol.StateExited || seq <= m.statusSeq {
		if m.state == protocol.StateExited {
			m.sawPostExitOp = true
		} else {
			m.sawStaleStatus = true
		}
		return false, false
	}
	if m.hasApproval {
		m.sawApprovalCleared = true
	}
	m.hasApproval = false
	m.approvalID = ""
	m.approvalTool = ""
	m.status = status
	m.statusSeq = seq
	return true, m.recompute()
}

func (m *sessionModel) applyReportToolStatus(status protocol.AgentStatus, seq int64) (accepted, changed bool) {
	if m.hasApproval {
		m.sawToolBlocked = true
		return false, false
	}
	return m.applyReportStatus(status, seq)
}

func (m *sessionModel) applyBeginApproval(seq int64, id, tool string) (accepted, changed bool) {
	if m.state == protocol.StateExited {
		m.sawPostExitOp = true
		return false, false
	}
	if m.statusSeq != seq {
		return false, false
	}
	if m.hasApproval {
		m.sawApprovalCleared = true
	}
	if id == "" {
		m.sawAnonymousApproval = true
	}
	m.hasApproval = true
	m.approvalID = id
	m.approvalTool = tool
	m.recordApprovalHistory(seq, id)
	return true, m.recompute()
}

func (m *sessionModel) applyHoldApproval(gotSeq int64, gotOK bool, id, tool string) (changed bool, err error) {
	if m.state == protocol.StateExited {
		m.sawPostExitOp = true
		if gotOK || gotSeq != 0 {
			return false, fmt.Errorf("HoldApproval on exited session: got (seq=%d, ok=%v), want (0, false)", gotSeq, gotOK)
		}
		return false, nil
	}
	if !gotOK {
		return false, fmt.Errorf("HoldApproval on running session returned ok=false")
	}
	if gotSeq <= m.statusSeq {
		return false, fmt.Errorf("HoldApproval returned non-monotonic seq=%d <= model statusSeq=%d", gotSeq, m.statusSeq)
	}
	_, ch1 := m.applyReportStatus(protocol.AgentWaiting, gotSeq)
	if id == "" {
		m.sawAnonymousApproval = true
	}
	m.hasApproval = true
	m.approvalID = id
	m.approvalTool = tool
	m.recordApprovalHistory(gotSeq, id)
	ch2 := m.recompute()
	return ch1 || ch2, nil
}

func (m *sessionModel) applyFinishApproval(seq int64, id string, status protocol.AgentStatus) (accepted, changed bool) {
	if m.state == protocol.StateExited {
		m.sawPostExitOp = true
		return false, false
	}
	if !m.hasApproval || m.statusSeq != seq || m.approvalID != id {
		return false, false
	}
	m.sawApprovalDone = true
	m.hasApproval = false
	m.approvalID = ""
	m.approvalTool = ""
	m.status = status
	return true, m.recompute()
}

// applyUsageReference independently implements Usage.Apply semantics as a
// differential oracle against protocol.Usage.Apply.
func applyUsageReference(dst, src *protocol.Usage) {
	if src == nil {
		return
	}
	if src.Window != 0 {
		dst.Window = src.Window
	}
	if src.Input != 0 || src.Output != 0 {
		dst.Input = src.Input
		dst.Output = src.Output
	}
	if src.CachedInput != 0 {
		dst.CachedInput = src.CachedInput
	}
	if src.Context != 0 {
		dst.Context = src.Context
	}
	if src.Model != "" {
		dst.Model = src.Model
	}
	if src.Effort != "" {
		dst.Effort = src.Effort
	}
	if src.PermissionMode != "" {
		dst.PermissionMode = src.PermissionMode
	}
	if src.FastMode != nil {
		v := *src.FastMode
		dst.FastMode = &v
	}
	if src.CostUsd > 0 {
		dst.CostUsd = src.CostUsd
	}
	for _, lim := range src.Limits {
		cp := proto.CloneOf(lim)
		replaced := false
		for i, existing := range dst.Limits {
			if existing.GetMinutes() == cp.GetMinutes() {
				dst.Limits[i] = cp
				replaced = true
				break
			}
		}
		if !replaced {
			dst.Limits = append(dst.Limits, cp)
		}
		slices.SortFunc(dst.Limits, func(a, b *protocol.RateLimit) int {
			return cmp.Compare(a.GetMinutes(), b.GetMinutes())
		})
	}
}

func (m *sessionModel) applyReport(u *protocol.Usage) (changed, invokedCallback bool) {
	if m.state == protocol.StateExited {
		m.sawPostExitOp = true
		if u != nil && u.FastMode != nil && *u.FastMode {
			m.sawPostExitFastMode = true
		}
	}
	if m.reported == nil {
		m.reported = &protocol.Usage{}
	}
	applyUsageReference(m.reported, u)
	if u != nil && u.FastMode != nil && m.state != protocol.StateExited && m.fastMode != *u.FastMode {
		m.fastMode = *u.FastMode
		changed = true
	}
	if u != nil && len(u.GetLimits()) > 0 {
		m.usageCallbacks++
		m.sawUsageCallback = true
		invokedCallback = true
	}
	return changed, invokedCallback
}

func (m *sessionModel) applySetDynamicCaps(next uint32) (changed bool) {
	if m.state == protocol.StateExited {
		m.sawPostExitOp = true
	}
	eff := next & DynamicSessionCapMask
	if m.remote {
		eff = 0
	}
	if m.dynCaps != eff {
		m.dynCaps = eff
		m.sawDynCapsChange = true
		return true
	}
	return false
}

func (m *sessionModel) applyClose() (changed bool) {
	if m.state == protocol.StateExited {
		m.sawPostExitOp = true
		m.sawDoubleClose = true
		return false
	}
	m.onCloseCalls = 1
	m.state = protocol.StateExited
	if m.hasApproval {
		m.sawApprovalCleared = true
	}
	m.hasApproval = false
	m.approvalID = ""
	m.approvalTool = ""
	m.fastMode = false
	m.recompute()
	return true
}

func compareInfoSnapshot(got *protocol.SessionInfo, m sessionModel) error {
	if got == nil {
		return fmt.Errorf("Info() returned nil")
	}
	if !got.GetHeadless() {
		return fmt.Errorf("Info().Headless = false, want true")
	}
	if got.GetState() != m.state {
		return fmt.Errorf("Info().State = %q, want %q", got.GetState(), m.state)
	}
	if got.GetStatus() != m.pubStatus {
		return fmt.Errorf("Info().Status = %q, want %q", got.GetStatus(), m.pubStatus)
	}
	if got.GetIdle() != m.expectedIdle() {
		return fmt.Errorf("Info().Idle = %v, want %v (state=%q status=%q)", got.GetIdle(), m.expectedIdle(), m.state, m.pubStatus)
	}
	if wantCaps := m.expectedCaps(); got.GetCaps() != wantCaps {
		return fmt.Errorf("Info().Caps = %#x, want %#x", got.GetCaps(), wantCaps)
	}
	if (got.GetApproval() != nil) != m.hasApproval {
		return fmt.Errorf("Info().Approval != nil is %v, want %v (got=%+v)", got.GetApproval() != nil, m.hasApproval, got.GetApproval())
	}
	if m.hasApproval {
		if got.GetApproval().GetId() != m.approvalID || got.GetApproval().GetTool() != m.approvalTool {
			return fmt.Errorf("Info().Approval = (%q,%q), want (%q,%q)",
				got.GetApproval().GetId(), got.GetApproval().GetTool(), m.approvalID, m.approvalTool)
		}
	}
	if got.GetTurns() != m.pubTurns {
		return fmt.Errorf("Info().Turns = %d, want %d", got.GetTurns(), m.pubTurns)
	}
	if got.GetStateSeq() != m.pubSeq {
		return fmt.Errorf("Info().StateSeq = %d, want %d", got.GetStateSeq(), m.pubSeq)
	}
	if got.GetAttentionSeq() != m.pubAttention {
		return fmt.Errorf("Info().AttentionSeq = %d, want %d", got.GetAttentionSeq(), m.pubAttention)
	}
	if got.GetSeenSeq() != m.pubSeen {
		return fmt.Errorf("Info().SeenSeq = %d, want %d", got.GetSeenSeq(), m.pubSeen)
	}
	if got.GetFastMode() != m.expectedFastMode() {
		return fmt.Errorf("Info().FastMode = %v, want %v (state=%q)", got.GetFastMode(), m.expectedFastMode(), m.state)
	}
	wantExit := m.state == protocol.StateExited
	if (got.ExitCode != nil) != wantExit {
		return fmt.Errorf("Info().ExitCode != nil is %v, want %v", got.ExitCode != nil, wantExit)
	}
	if wantExit && got.GetExitCode() != 0 {
		return fmt.Errorf("Info().ExitCode = %d, want 0", got.GetExitCode())
	}
	return nil
}

func compareUsage(got, want *protocol.Usage) error {
	if (got == nil) != (want == nil) {
		return fmt.Errorf("Reported() nil=%v, want nil=%v (got=%+v want=%+v)", got == nil, want == nil, got, want)
	}
	if !proto.Equal(got, want) {
		return fmt.Errorf("Reported() = %+v, want %+v", got, want)
	}
	return nil
}

// --- Argument types & generators ---

type statusArgs struct {
	Status protocol.AgentStatus
	Seq    int64
}

type beginApprovalArgs struct {
	Seq  int64
	ID   string
	Tool string
}

type holdApprovalArgs struct {
	ID   string
	Tool string
}

type finishApprovalArgs struct {
	Seq    int64
	ID     string
	Status protocol.AgentStatus
}

func usageGen() homun.Gen[*protocol.Usage] {
	return homun.Custom(func(s *homun.Source) *protocol.Usage {
		if s.Draw(gen.IntRange(0, 7)) == 0 {
			return nil
		}
		u := &protocol.Usage{}
		if s.Draw(gen.Bool()) {
			u.Window = s.Draw(gen.OneOf[int64](0, 128000, 200000, 1000000))
		}
		if s.Draw(gen.Bool()) {
			u.Input = s.Draw(gen.OneOf[int64](0, 100, 500, 2000))
			u.Output = s.Draw(gen.OneOf[int64](0, 50, 300, 1000))
		}
		if s.Draw(gen.Bool()) {
			u.CachedInput = s.Draw(gen.OneOf[int64](0, 25, 250))
		}
		if s.Draw(gen.Bool()) {
			u.Context = s.Draw(gen.OneOf[int64](0, 1500, 45000, 180000))
		}
		if s.Draw(gen.Bool()) {
			u.Model = s.Draw(gen.OneOf("", "claude-sonnet", "gpt-5"))
		}
		if s.Draw(gen.Bool()) {
			u.Effort = s.Draw(gen.OneOf("", "low", "high"))
		}
		if s.Draw(gen.Bool()) {
			u.PermissionMode = s.Draw(gen.OneOf("", "default", "plan"))
		}
		switch s.Draw(gen.IntRange(0, 2)) {
		case 1:
			v := false
			u.FastMode = &v
		case 2:
			v := true
			u.FastMode = &v
		}
		if s.Draw(gen.Bool()) {
			u.CostUsd = s.Draw(gen.OneOf(0.0, 0.05, 0.42, 1.25))
		}
		numLimits := s.Draw(gen.IntRange(0, 2))
		for range numLimits {
			u.Limits = append(u.Limits, &protocol.RateLimit{
				Minutes: s.Draw(gen.OneOf[int64](60, protocol.FiveHours, protocol.Week)),
				Used:    s.Draw(gen.OneOf(10.0, 50.5, 95.0)),
			})
		}
		return u
	})
}

func dynamicCapsGen() homun.Gen[uint32] {
	dynBits := []uint32{
		protocol.CapRewind,
		protocol.CapRewindByMessageID,
		protocol.CapRewindFresh,
		protocol.CapForkTip,
		protocol.CapGoal,
		protocol.CapQueueSteer,
	}
	nonDynBits := []uint32{
		protocol.CapChat,
		protocol.CapHooks,
		protocol.CapSubAgents,
		protocol.CapDirectSSH,
		protocol.CapACP,
		protocol.CapLaunchFastFlag,
		protocol.CapAutoMemory,
	}
	return homun.Custom(func(s *homun.Source) uint32 {
		switch s.Draw(gen.IntRange(0, 5)) {
		case 0:
			return 0
		case 1:
			return ^uint32(0)
		case 2:
			return s.Draw(gen.OneOf(nonDynBits...))
		default:
			var mask uint32
			for _, b := range dynBits {
				if s.Draw(gen.Bool()) {
					mask |= b
				}
			}
			if s.Draw(gen.Bool()) {
				mask |= s.Draw(gen.OneOf(nonDynBits...))
			}
			return mask
		}
	})
}

// --- Sequential Stateful Model Tests ---

type seqCallResult struct {
	accepted       bool
	changedClosed  bool
	onChangeBefore int64
	onChangeAfter  int64
}

type seqHoldResult struct {
	seq            int64
	ok             bool
	chOpen         bool
	prevChClosed   bool
	hadPrevCh      bool
	changedClosed  bool
	onChangeBefore int64
	onChangeAfter  int64
}

type seqBeginResult struct {
	ok             bool
	chOpen         bool
	prevChClosed   bool
	hadPrevCh      bool
	changedClosed  bool
	onChangeBefore int64
	onChangeAfter  int64
}

type seqReportResult struct {
	changedClosed      bool
	onChangeBefore     int64
	onChangeAfter      int64
	usageBefore        int64
	usageAfter         int64
	lastCallbackReport *protocol.Usage
}

type seqSimpleResult struct {
	changedClosed  bool
	onChangeBefore int64
	onChangeAfter  int64
}

func checkChangeWakeup(op string, wantChanged bool, chClosed bool, before, after int64) error {
	if chClosed != wantChanged {
		return fmt.Errorf("%s: Changed() closed=%v, want %v", op, chClosed, wantChanged)
	}
	if wantChanged {
		if after <= before {
			return fmt.Errorf("%s: OnChange count did not advance (before=%d after=%d)", op, before, after)
		}
	} else {
		if after != before {
			return fmt.Errorf("%s: spurious OnChange wakeup (before=%d after=%d)", op, before, after)
		}
	}
	return nil
}

func buildSequentialActions(baseSeq int64) []stateful.ActionSpec[*sessionSUT, sessionModel] {
	statusArgsGen := func(m sessionModel) homun.Gen[statusArgs] {
		return homun.Custom(func(s *homun.Source) statusArgs {
			st := s.Draw(gen.OneOf(allAgentStatuses...))
			var seq int64
			anchor := max(baseSeq, m.statusSeq)
			switch s.Draw(gen.IntRange(0, 4)) {
			case 0:
				// Stale seq: equal to or below current watermark.
				seq = max(int64(0), m.statusSeq-s.Draw(gen.IntRange[int64](0, 2)))
			case 1:
				// Small low seq (fresh initially, stale after future/HoldApproval).
				seq = s.Draw(gen.IntRange[int64](1, 5))
			default:
				// Fresh advancing seq.
				seq = anchor + s.Draw(gen.IntRange[int64](1, 3))
			}
			return statusArgs{Status: st, Seq: seq}
		})
	}

	reportStatusRule := stateful.Rule("ReportStatus", 6, statusArgsGen,
		func(sut *sessionSUT, a statusArgs) seqCallResult {
			ch := sut.s.Changed()
			before := sut.onChangeCount.Load()
			ok := sut.s.ReportStatus(a.Status, a.Seq)
			after := sut.onChangeCount.Load()
			if ok {
				sut.mu.Lock()
				sut.activeCh = nil
				sut.mu.Unlock()
			}
			return seqCallResult{
				accepted:       ok,
				changedClosed:  chanClosed(ch),
				onChangeBefore: before,
				onChangeAfter:  after,
			}
		},
		func(m *sessionModel, a statusArgs, res seqCallResult) error {
			wantOK, wantChg := m.applyReportStatus(a.Status, a.Seq)
			if res.accepted != wantOK {
				return fmt.Errorf("ReportStatus(%q, %d) = %v, want %v", a.Status, a.Seq, res.accepted, wantOK)
			}
			return checkChangeWakeup("ReportStatus", wantChg, res.changedClosed, res.onChangeBefore, res.onChangeAfter)
		},
	)

	reportToolStatusRule := stateful.Rule("ReportToolStatus", 5, statusArgsGen,
		func(sut *sessionSUT, a statusArgs) seqCallResult {
			ch := sut.s.Changed()
			before := sut.onChangeCount.Load()
			ok := sut.s.ReportToolStatus(a.Status, a.Seq)
			after := sut.onChangeCount.Load()
			if ok {
				sut.mu.Lock()
				sut.activeCh = nil
				sut.mu.Unlock()
			}
			return seqCallResult{
				accepted:       ok,
				changedClosed:  chanClosed(ch),
				onChangeBefore: before,
				onChangeAfter:  after,
			}
		},
		func(m *sessionModel, a statusArgs, res seqCallResult) error {
			wantOK, wantChg := m.applyReportToolStatus(a.Status, a.Seq)
			if res.accepted != wantOK {
				return fmt.Errorf("ReportToolStatus(%q, %d) = %v, want %v", a.Status, a.Seq, res.accepted, wantOK)
			}
			return checkChangeWakeup("ReportToolStatus", wantChg, res.changedClosed, res.onChangeBefore, res.onChangeAfter)
		},
	)

	beginApprovalRule := stateful.Rule("BeginApproval", 5,
		func(m sessionModel) homun.Gen[beginApprovalArgs] {
			return homun.Custom(func(s *homun.Source) beginApprovalArgs {
				var seq int64
				switch s.Draw(gen.IntRange(0, 3)) {
				case 0:
					seq = max(int64(0), m.statusSeq-1)
				case 1:
					seq = m.statusSeq + 1
				default:
					seq = m.statusSeq
				}
				return beginApprovalArgs{
					Seq:  seq,
					ID:   s.Draw(gen.OneOf(approvalIDs...)),
					Tool: s.Draw(gen.OneOf(approvalTools...)),
				}
			})
		},
		func(sut *sessionSUT, a beginApprovalArgs) seqBeginResult {
			ch := sut.s.Changed()
			before := sut.onChangeCount.Load()
			sut.mu.Lock()
			prevCh := sut.activeCh
			sut.mu.Unlock()

			done, ok := sut.s.BeginApproval(a.Seq, &protocol.Approval{Id: a.ID, Tool: a.Tool})
			after := sut.onChangeCount.Load()

			res := seqBeginResult{
				ok:             ok,
				hadPrevCh:      prevCh != nil,
				prevChClosed:   chanClosed(prevCh),
				changedClosed:  chanClosed(ch),
				onChangeBefore: before,
				onChangeAfter:  after,
			}
			if ok {
				res.chOpen = done != nil && !chanClosed(done)
				sut.mu.Lock()
				sut.approvalChs = append(sut.approvalChs, done)
				sut.activeCh = done
				sut.mu.Unlock()
			}
			return res
		},
		func(m *sessionModel, a beginApprovalArgs, res seqBeginResult) error {
			wantOK, wantChg := m.applyBeginApproval(a.Seq, a.ID, a.Tool)
			if res.ok != wantOK {
				return fmt.Errorf("BeginApproval(%d, %q) ok=%v, want %v", a.Seq, a.ID, res.ok, wantOK)
			}
			if wantOK {
				if !res.chOpen {
					return fmt.Errorf("BeginApproval(%d, %q) returned nil or pre-closed done channel", a.Seq, a.ID)
				}
				if res.hadPrevCh && !res.prevChClosed {
					return fmt.Errorf("BeginApproval(%d, %q) did not close superseded approvalDone channel", a.Seq, a.ID)
				}
			}
			return checkChangeWakeup("BeginApproval", wantChg, res.changedClosed, res.onChangeBefore, res.onChangeAfter)
		},
	)

	holdApprovalRule := stateful.StaticRule("HoldApproval", 4,
		homun.Custom(func(s *homun.Source) holdApprovalArgs {
			return holdApprovalArgs{
				ID:   s.Draw(gen.OneOf(approvalIDs...)),
				Tool: s.Draw(gen.OneOf(approvalTools...)),
			}
		}),
		func(sut *sessionSUT, a holdApprovalArgs) seqHoldResult {
			ch := sut.s.Changed()
			before := sut.onChangeCount.Load()
			sut.mu.Lock()
			prevCh := sut.activeCh
			sut.mu.Unlock()

			seq, done, ok := sut.s.HoldApproval(&protocol.Approval{Id: a.ID, Tool: a.Tool})
			after := sut.onChangeCount.Load()

			res := seqHoldResult{
				seq:            seq,
				ok:             ok,
				hadPrevCh:      prevCh != nil,
				prevChClosed:   chanClosed(prevCh),
				changedClosed:  chanClosed(ch),
				onChangeBefore: before,
				onChangeAfter:  after,
			}
			if ok {
				res.chOpen = done != nil && !chanClosed(done)
				sut.mu.Lock()
				sut.approvalChs = append(sut.approvalChs, done)
				sut.activeCh = done
				sut.mu.Unlock()
			}
			return res
		},
		func(m *sessionModel, a holdApprovalArgs, res seqHoldResult) error {
			wantChg, err := m.applyHoldApproval(res.seq, res.ok, a.ID, a.Tool)
			if err != nil {
				return err
			}
			if res.ok {
				if !res.chOpen {
					return fmt.Errorf("HoldApproval(%q) returned nil or pre-closed done channel", a.ID)
				}
				if res.hadPrevCh && !res.prevChClosed {
					return fmt.Errorf("HoldApproval(%q) did not close superseded approvalDone channel", a.ID)
				}
			}
			return checkChangeWakeup("HoldApproval", wantChg, res.changedClosed, res.onChangeBefore, res.onChangeAfter)
		},
	)

	finishApprovalRule := stateful.Rule("FinishApproval", 5,
		func(m sessionModel) homun.Gen[finishApprovalArgs] {
			return homun.Custom(func(s *homun.Source) finishApprovalArgs {
				st := s.Draw(gen.OneOf(finishAgentStatuses...))
				switch s.Draw(gen.IntRange(0, 4)) {
				case 0, 1:
					if m.hasApproval {
						return finishApprovalArgs{Seq: m.statusSeq, ID: m.approvalID, Status: st}
					}
					// Probe empty-ID FinishApproval when no approval is held (including post-exit).
					return finishApprovalArgs{Seq: m.statusSeq, ID: "", Status: st}
				case 2:
					if len(m.approvalHistory) > 0 {
						ref := m.approvalHistory[s.Draw(gen.IntRange(0, len(m.approvalHistory)-1))]
						return finishApprovalArgs{Seq: ref.seq, ID: ref.id, Status: st}
					}
					return finishApprovalArgs{Seq: max(int64(0), m.statusSeq-1), ID: "ap-1", Status: st}
				case 3:
					// Matching seq with mismatched ID.
					return finishApprovalArgs{Seq: m.statusSeq, ID: "wrong-id", Status: st}
				default:
					// Stale seq with active/known ID.
					return finishApprovalArgs{Seq: max(int64(0), m.statusSeq-1), ID: s.Draw(gen.OneOf(approvalIDs...)), Status: st}
				}
			})
		},
		func(sut *sessionSUT, a finishApprovalArgs) seqSimpleResult {
			ch := sut.s.Changed()
			before := sut.onChangeCount.Load()
			sut.s.FinishApproval(a.Seq, a.ID, a.Status)
			after := sut.onChangeCount.Load()
			return seqSimpleResult{
				changedClosed:  chanClosed(ch),
				onChangeBefore: before,
				onChangeAfter:  after,
			}
		},
		func(m *sessionModel, a finishApprovalArgs, res seqSimpleResult) error {
			_, wantChg := m.applyFinishApproval(a.Seq, a.ID, a.Status)
			return checkChangeWakeup("FinishApproval", wantChg, res.changedClosed, res.onChangeBefore, res.onChangeAfter)
		},
	)

	reportUsageRule := stateful.StaticRule("Report", 5, usageGen(),
		func(sut *sessionSUT, u *protocol.Usage) seqReportResult {
			ch := sut.s.Changed()
			beforeChg := sut.onChangeCount.Load()
			beforeUsage := sut.onUsageReportCount.Load()
			sut.mu.Lock()
			sut.lastUsageReport = nil
			sut.mu.Unlock()

			sut.s.Report(u)

			afterChg := sut.onChangeCount.Load()
			afterUsage := sut.onUsageReportCount.Load()
			sut.mu.Lock()
			cbPayload := proto.CloneOf(sut.lastUsageReport)
			sut.mu.Unlock()
			return seqReportResult{
				changedClosed:      chanClosed(ch),
				onChangeBefore:     beforeChg,
				onChangeAfter:      afterChg,
				usageBefore:        beforeUsage,
				usageAfter:         afterUsage,
				lastCallbackReport: cbPayload,
			}
		},
		func(m *sessionModel, u *protocol.Usage, res seqReportResult) error {
			wantChg, wantCB := m.applyReport(u)
			if err := checkChangeWakeup("Report", wantChg, res.changedClosed, res.onChangeBefore, res.onChangeAfter); err != nil {
				return err
			}
			wantDelta := int64(0)
			if wantCB {
				wantDelta = 1
			}
			if gotDelta := res.usageAfter - res.usageBefore; gotDelta != wantDelta {
				return fmt.Errorf("Report: OnUsageReport delta=%d, want %d", gotDelta, wantDelta)
			}
			if wantCB && !proto.Equal(res.lastCallbackReport, u) {
				return fmt.Errorf("Report: OnUsageReport payload=%+v, want %+v", res.lastCallbackReport, u)
			}
			return nil
		},
		stateful.RuleOpts[sessionModel, *protocol.Usage]{
			CloneArgs: proto.CloneOf[*protocol.Usage],
		},
	)

	setDynamicCapsRule := stateful.StaticRule("SetDynamicCaps", 5, dynamicCapsGen(),
		func(sut *sessionSUT, caps uint32) seqSimpleResult {
			ch := sut.s.Changed()
			before := sut.onChangeCount.Load()
			sut.s.SetDynamicCaps(caps)
			after := sut.onChangeCount.Load()
			return seqSimpleResult{
				changedClosed:  chanClosed(ch),
				onChangeBefore: before,
				onChangeAfter:  after,
			}
		},
		func(m *sessionModel, caps uint32, res seqSimpleResult) error {
			wantChg := m.applySetDynamicCaps(caps)
			return checkChangeWakeup("SetDynamicCaps", wantChg, res.changedClosed, res.onChangeBefore, res.onChangeAfter)
		},
	)

	closeRule := stateful.StaticRule("Close", 2, gen.Const(struct{}{}),
		func(sut *sessionSUT, _ struct{}) seqSimpleResult {
			ch := sut.s.Changed()
			before := sut.onChangeCount.Load()
			if err := sut.s.Close(); err != nil {
				panic(fmt.Sprintf("Close returned unexpected error: %v", err))
			}
			after := sut.onChangeCount.Load()
			sut.mu.Lock()
			sut.activeCh = nil
			sut.mu.Unlock()
			return seqSimpleResult{
				changedClosed:  chanClosed(ch),
				onChangeBefore: before,
				onChangeAfter:  after,
			}
		},
		func(m *sessionModel, _ struct{}, res seqSimpleResult) error {
			wantChg := m.applyClose()
			return checkChangeWakeup("Close", wantChg, res.changedClosed, res.onChangeBefore, res.onChangeAfter)
		},
	)

	return []stateful.ActionSpec[*sessionSUT, sessionModel]{
		reportStatusRule,
		reportToolStatusRule,
		beginApprovalRule,
		holdApprovalRule,
		finishApprovalRule,
		reportUsageRule,
		setDynamicCapsRule,
		closeRule,
	}
}

func checkSequentialInvariant(sut *sessionSUT, m sessionModel) error {
	if err := compareInfoSnapshot(sut.s.Info(), m); err != nil {
		return err
	}
	if err := compareUsage(sut.s.Reported(), m.reported); err != nil {
		return err
	}
	if got := sut.onCloseCount.Load(); got != m.onCloseCalls {
		return fmt.Errorf("OnClose count = %d, want %d", got, m.onCloseCalls)
	}
	if got := sut.onUsageReportCount.Load(); got != m.usageCallbacks {
		return fmt.Errorf("OnUsageReport count = %d, want %d", got, m.usageCallbacks)
	}
	wantDone := m.state == protocol.StateExited
	if gotDone := chanClosed(sut.s.Done()); gotDone != wantDone {
		return fmt.Errorf("Done() closed = %v, want %v", gotDone, wantDone)
	}

	sut.mu.Lock()
	defer sut.mu.Unlock()
	openCount := 0
	for i, ch := range sut.approvalChs {
		if !chanClosed(ch) {
			openCount++
			if !m.hasApproval || m.state == protocol.StateExited {
				return fmt.Errorf("approvalDone channel #%d still open with hasApproval=%v state=%q", i, m.hasApproval, m.state)
			}
		}
	}
	wantOpen := 0
	if m.hasApproval && m.state == protocol.StateRunning {
		wantOpen = 1
	}
	if openCount != wantOpen {
		return fmt.Errorf("open approvalDone channels = %d, want %d", openCount, wantOpen)
	}
	return nil
}

func TestSessionHeadlessSequentialHomun(t *testing.T) {
	t.Parallel()
	baseSeq := time.Now().Add(24 * time.Hour).UnixNano()

	stateful.Run(t, stateful.Config[*sessionSUT, sessionModel]{
		MaxSteps:       45,
		NewSUT:         func() *sessionSUT { return newHeadlessSessionSUT(false) },
		CloseSUT:       closeAndVerifyHeadlessSUT,
		NewModel:       func() sessionModel { return newSessionModel(false) },
		Actions:        buildSequentialActions(baseSeq),
		CheckInvariant: checkSequentialInvariant,
		AfterStep: func(t *homun.T, _ *sessionSUT, m sessionModel) {
			t.Cover("stale_status_rejected", 15, m.sawStaleStatus)
			t.Cover("tool_blocked_by_approval", 15, m.sawToolBlocked)
			t.Cover("approval_superseded", 15, m.sawApprovalCleared)
			t.Cover("approval_finished", 15, m.sawApprovalDone)
			t.Cover("post_exit_ops_checked", 15, m.sawPostExitOp)
			t.Cover("dynamic_caps_changed", 15, m.sawDynCapsChange)
			t.Cover("usage_callback_fired", 15, m.sawUsageCallback)
			t.Classify("post_exit_fastmode_blocked", m.sawPostExitFastMode)
			t.Classify("double_close_idempotent", m.sawDoubleClose)
			t.Classify("anonymous_approval_held", m.sawAnonymousApproval)
			t.Target(float64(m.pubTurns*10 + m.pubSeq))
		},
	}, homun.WithPropID("session_headless_sequential"))
}

func TestSessionHeadlessRemoteDynamicCapsHomun(t *testing.T) {
	t.Parallel()
	baseSeq := time.Now().Add(24 * time.Hour).UnixNano()

	stateful.Run(t, stateful.Config[*sessionSUT, sessionModel]{
		MaxSteps:       25,
		NewSUT:         func() *sessionSUT { return newHeadlessSessionSUT(true) },
		CloseSUT:       closeAndVerifyHeadlessSUT,
		NewModel:       func() sessionModel { return newSessionModel(true) },
		Actions:        buildSequentialActions(baseSeq),
		CheckInvariant: checkSequentialInvariant,
	}, homun.WithPropID("session_headless_remote_caps"), homun.WithChecks(40))
}

// --- Concurrent Linearizability Tests ---

type parHoldResult struct {
	seq int64
	ok  bool
}

type parInfoResult struct {
	info *protocol.SessionInfo
}

type parFinalState struct {
	info               *protocol.SessionInfo
	reported           *protocol.Usage
	doneClosed         bool
	onCloseCount       int64
	onUsageReportCount int64
	openApprovalChs    int
}

func buildParallelActions(baseSeq int64) []stateful.ActionSpec[*sessionSUT, sessionModel] {
	// Worker seq generator creates overlapping offsets around max(baseSeq, m.statusSeq)
	// so concurrent workers race with both stale and advancing sequences.
	parStatusArgsGen := func(m sessionModel) homun.Gen[statusArgs] {
		return homun.Custom(func(s *homun.Source) statusArgs {
			st := s.Draw(gen.OneOf(allAgentStatuses...))
			anchor := max(baseSeq, m.statusSeq)
			var seq int64
			switch s.Draw(gen.IntRange(0, 4)) {
			case 0:
				seq = m.statusSeq
			case 1:
				seq = max(int64(0), m.statusSeq-1)
			default:
				seq = anchor + s.Draw(gen.IntRange[int64](1, 4))
			}
			return statusArgs{Status: st, Seq: seq}
		})
	}

	reportStatusRule := stateful.Rule("ReportStatus", 6, parStatusArgsGen,
		func(sut *sessionSUT, a statusArgs) bool {
			return sut.s.ReportStatus(a.Status, a.Seq)
		},
		func(m *sessionModel, a statusArgs, got bool) error {
			want, _ := m.applyReportStatus(a.Status, a.Seq)
			if got != want {
				return fmt.Errorf("ReportStatus(%q, %d) = %v, want %v", a.Status, a.Seq, got, want)
			}
			return nil
		},
	)

	reportToolStatusRule := stateful.Rule("ReportToolStatus", 5, parStatusArgsGen,
		func(sut *sessionSUT, a statusArgs) bool {
			return sut.s.ReportToolStatus(a.Status, a.Seq)
		},
		func(m *sessionModel, a statusArgs, got bool) error {
			want, _ := m.applyReportToolStatus(a.Status, a.Seq)
			if got != want {
				return fmt.Errorf("ReportToolStatus(%q, %d) = %v, want %v", a.Status, a.Seq, got, want)
			}
			return nil
		},
	)

	beginApprovalRule := stateful.Rule("BeginApproval", 4,
		func(m sessionModel) homun.Gen[beginApprovalArgs] {
			return homun.Custom(func(s *homun.Source) beginApprovalArgs {
				anchor := max(baseSeq, m.statusSeq)
				var seq int64
				switch s.Draw(gen.IntRange(0, 3)) {
				case 0:
					seq = m.statusSeq
				case 1:
					seq = anchor + 1
				case 2:
					seq = anchor + 2
				default:
					seq = max(int64(0), m.statusSeq-1)
				}
				return beginApprovalArgs{
					Seq:  seq,
					ID:   s.Draw(gen.OneOf("ap-1", "ap-2", "")),
					Tool: s.Draw(gen.OneOf("Bash", "Read")),
				}
			})
		},
		func(sut *sessionSUT, a beginApprovalArgs) bool {
			done, ok := sut.s.BeginApproval(a.Seq, &protocol.Approval{Id: a.ID, Tool: a.Tool})
			if ok {
				if done == nil {
					panic("BeginApproval returned ok=true with nil channel")
				}
				sut.mu.Lock()
				sut.approvalChs = append(sut.approvalChs, done)
				sut.mu.Unlock()
			}
			return ok
		},
		func(m *sessionModel, a beginApprovalArgs, got bool) error {
			want, _ := m.applyBeginApproval(a.Seq, a.ID, a.Tool)
			if got != want {
				return fmt.Errorf("BeginApproval(%d, %q) = %v, want %v", a.Seq, a.ID, got, want)
			}
			return nil
		},
	)

	holdApprovalRule := stateful.StaticRule("HoldApproval", 4,
		homun.Custom(func(s *homun.Source) holdApprovalArgs {
			return holdApprovalArgs{
				ID:   s.Draw(gen.OneOf("ap-1", "ap-2", "")),
				Tool: s.Draw(gen.OneOf("Bash", "Read")),
			}
		}),
		func(sut *sessionSUT, a holdApprovalArgs) parHoldResult {
			seq, done, ok := sut.s.HoldApproval(&protocol.Approval{Id: a.ID, Tool: a.Tool})
			if ok {
				if done == nil {
					panic("HoldApproval returned ok=true with nil channel")
				}
				sut.mu.Lock()
				sut.approvalChs = append(sut.approvalChs, done)
				sut.mu.Unlock()
			}
			return parHoldResult{seq: seq, ok: ok}
		},
		func(m *sessionModel, a holdApprovalArgs, got parHoldResult) error {
			_, err := m.applyHoldApproval(got.seq, got.ok, a.ID, a.Tool)
			return err
		},
	)

	finishApprovalRule := stateful.Rule("FinishApproval", 5,
		func(m sessionModel) homun.Gen[finishApprovalArgs] {
			return homun.Custom(func(s *homun.Source) finishApprovalArgs {
				st := s.Draw(gen.OneOf(protocol.AgentIdle, protocol.AgentWorking, protocol.AgentDone))
				anchor := max(baseSeq, m.statusSeq)
				switch s.Draw(gen.IntRange(0, 4)) {
				case 0:
					if m.hasApproval {
						return finishApprovalArgs{Seq: m.statusSeq, ID: m.approvalID, Status: st}
					}
					return finishApprovalArgs{Seq: m.statusSeq, ID: "", Status: st}
				case 1:
					return finishApprovalArgs{Seq: anchor + 1, ID: s.Draw(gen.OneOf("ap-1", "ap-2", "")), Status: st}
				case 2:
					return finishApprovalArgs{Seq: anchor + 2, ID: s.Draw(gen.OneOf("ap-1", "ap-2", "")), Status: st}
				case 3:
					return finishApprovalArgs{Seq: m.statusSeq, ID: "wrong-id", Status: st}
				default:
					return finishApprovalArgs{Seq: max(int64(0), m.statusSeq-1), ID: "ap-1", Status: st}
				}
			})
		},
		func(sut *sessionSUT, a finishApprovalArgs) struct{} {
			sut.s.FinishApproval(a.Seq, a.ID, a.Status)
			return struct{}{}
		},
		func(m *sessionModel, a finishApprovalArgs, _ struct{}) error {
			m.applyFinishApproval(a.Seq, a.ID, a.Status)
			return nil
		},
	)

	reportUsageRule := stateful.StaticRule("Report", 5, usageGen(),
		func(sut *sessionSUT, u *protocol.Usage) struct{} {
			sut.s.Report(u)
			return struct{}{}
		},
		func(m *sessionModel, u *protocol.Usage, _ struct{}) error {
			m.applyReport(u)
			return nil
		},
		stateful.RuleOpts[sessionModel, *protocol.Usage]{
			CloneArgs: proto.CloneOf[*protocol.Usage],
		},
	)

	setDynamicCapsRule := stateful.StaticRule("SetDynamicCaps", 5, dynamicCapsGen(),
		func(sut *sessionSUT, caps uint32) struct{} {
			sut.s.SetDynamicCaps(caps)
			return struct{}{}
		},
		func(m *sessionModel, caps uint32, _ struct{}) error {
			m.applySetDynamicCaps(caps)
			return nil
		},
	)

	infoRule := stateful.StaticRule("Info", 5, gen.Const(struct{}{}),
		func(sut *sessionSUT, _ struct{}) parInfoResult {
			return parInfoResult{info: sut.s.Info()}
		},
		func(m *sessionModel, _ struct{}, res parInfoResult) error {
			return compareInfoSnapshot(res.info, *m)
		},
	)

	reportedRule := stateful.StaticRule("Reported", 5, gen.Const(struct{}{}),
		func(sut *sessionSUT, _ struct{}) *protocol.Usage {
			return sut.s.Reported()
		},
		func(m *sessionModel, _ struct{}, got *protocol.Usage) error {
			return compareUsage(got, m.reported)
		},
	)

	closeRule := stateful.StaticRule("Close", 2, gen.Const(struct{}{}),
		func(sut *sessionSUT, _ struct{}) error {
			return sut.s.Close()
		},
		func(m *sessionModel, _ struct{}, err error) error {
			if err != nil {
				return fmt.Errorf("Close returned unexpected error: %v", err)
			}
			m.applyClose()
			return nil
		},
	)

	return []stateful.ActionSpec[*sessionSUT, sessionModel]{
		reportStatusRule,
		reportToolStatusRule,
		beginApprovalRule,
		holdApprovalRule,
		finishApprovalRule,
		reportUsageRule,
		setDynamicCapsRule,
		infoRule,
		reportedRule,
		closeRule,
	}
}

func TestSessionHeadlessParallelLinearizabilityHomun(t *testing.T) {
	t.Parallel()
	baseSeq := time.Now().Add(24 * time.Hour).UnixNano()

	stateful.RunParallel(t, stateful.ParallelConfig[*sessionSUT, sessionModel]{
		Config: stateful.Config[*sessionSUT, sessionModel]{
			NewSUT:   func() *sessionSUT { return newHeadlessSessionSUT(false) },
			CloseSUT: closeAndVerifyHeadlessSUT,
			NewModel: func() sessionModel { return newSessionModel(false) },
			Actions:  buildParallelActions(baseSeq),
			AfterStep: func(t *homun.T, _ *sessionSUT, m sessionModel) {
				score := float64(m.pubSeq*3 + m.pubTurns*5)
				if m.hasApproval {
					score += 4
				}
				if m.reported != nil {
					score += 4
				}
				if m.dynCaps != 0 {
					score += 4
				}
				t.Target(score)
			},
		},
		Workers:          3,
		MaxPrefixSteps:   4,
		MaxParallelSteps: 4,
		ParallelRetries:  5,
		AttemptTimeout:   3 * time.Second,
		LinearizeTimeout: 5 * time.Second,
		MaxUnknownRatio:  0.05,
		AbortSUT: func(sut *sessionSUT) {
			if sut != nil && sut.s != nil {
				_ = sut.s.Close()
			}
		},
		CloneModel: cloneSessionModel,
		EqualModel: equalSessionModel,
		HashModel:  hashSessionModel,
		FinalSnapshot: func(sut *sessionSUT) func(sessionModel) error {
			sut.mu.Lock()
			openChs := 0
			for _, ch := range sut.approvalChs {
				if !chanClosed(ch) {
					openChs++
				}
			}
			sut.mu.Unlock()

			snap := parFinalState{
				info:               sut.s.Info(),
				reported:           sut.s.Reported(),
				doneClosed:         chanClosed(sut.s.Done()),
				onCloseCount:       sut.onCloseCount.Load(),
				onUsageReportCount: sut.onUsageReportCount.Load(),
				openApprovalChs:    openChs,
			}

			return func(finalM sessionModel) error {
				if err := compareInfoSnapshot(snap.info, finalM); err != nil {
					return fmt.Errorf("final Info mismatch: %w", err)
				}
				if err := compareUsage(snap.reported, finalM.reported); err != nil {
					return fmt.Errorf("final Reported mismatch: %w", err)
				}
				wantDone := finalM.state == protocol.StateExited
				if snap.doneClosed != wantDone {
					return fmt.Errorf("final Done() closed = %v, want %v", snap.doneClosed, wantDone)
				}
				if snap.onCloseCount != finalM.onCloseCalls {
					return fmt.Errorf("final OnClose count = %d, want %d", snap.onCloseCount, finalM.onCloseCalls)
				}
				if snap.onUsageReportCount != finalM.usageCallbacks {
					return fmt.Errorf("final OnUsageReport count = %d, want %d", snap.onUsageReportCount, finalM.usageCallbacks)
				}
				wantOpen := 0
				if finalM.hasApproval && finalM.state == protocol.StateRunning {
					wantOpen = 1
				}
				if snap.openApprovalChs != wantOpen {
					return fmt.Errorf("final open approvalDone channels = %d, want %d", snap.openApprovalChs, wantOpen)
				}
				return nil
			}
		},
	}, homun.WithPropID("session_headless_parallel_linearizability"), homun.WithChecks(100))
}

func TestFinishApprovalRequiresActiveApprovalAndRunningState(t *testing.T) {
	t.Parallel()
	s, err := StartHeadless(Spec{
		ID:     "finish-guard",
		NodeID: "node-1",
		Agent:  "homun-test-agent",
		Cols:   40,
		Rows:   10,
	})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	defer s.Close()

	// No approval is held: FinishApproval with empty ID matching statusSeq must be a no-op.
	ch := s.Changed()
	s.FinishApproval(0, "", protocol.AgentWorking)
	if chanClosed(ch) {
		t.Fatal("FinishApproval woke Changed() when no approval was held")
	}
	if got := s.Info().GetStatus(); got != protocol.AgentIdle {
		t.Fatalf("status after spurious FinishApproval = %q, want %q", got, protocol.AgentIdle)
	}

	// Hold an anonymous (empty-ID) approval, finish it once, then repeat FinishApproval:
	// the duplicate call must not overwrite the post-approval status.
	seq, done, ok := s.HoldApproval(&protocol.Approval{Tool: "Read"})
	if !ok || done == nil {
		t.Fatal("HoldApproval failed")
	}
	s.FinishApproval(seq, "", protocol.AgentWorking)
	if !chanClosed(done) {
		t.Fatal("FinishApproval did not close approvalDone channel")
	}
	if got := s.Info().GetStatus(); got != protocol.AgentWorking {
		t.Fatalf("status after FinishApproval = %q, want %q", got, protocol.AgentWorking)
	}
	ch2 := s.Changed()
	s.FinishApproval(seq, "", protocol.AgentIdle)
	if chanClosed(ch2) {
		t.Fatal("duplicate FinishApproval woke Changed() after approval was already cleared")
	}
	if got := s.Info().GetStatus(); got != protocol.AgentWorking {
		t.Fatalf("status after duplicate FinishApproval = %q, want %q", got, protocol.AgentWorking)
	}

	// After Close(), FinishApproval with matching seq and empty ID must be ignored.
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	exitedInfo := s.Info()
	s.FinishApproval(seq, "", protocol.AgentWorking)
	afterInfo := s.Info()
	if afterInfo.GetState() != protocol.StateExited || afterInfo.GetStatus() != "" {
		t.Fatalf("exited session mutated by FinishApproval: state=%q status=%q", afterInfo.GetState(), afterInfo.GetStatus())
	}
	if !afterInfo.GetStatusAt().AsTime().Equal(exitedInfo.GetStatusAt().AsTime()) {
		t.Fatalf("exited session StatusAt mutated by FinishApproval: got %v, want %v", afterInfo.GetStatusAt(), exitedInfo.GetStatusAt())
	}
}

//go:build unix

package session

import (
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A turn ends where work goes idle or done: by the hooks, an approval
// answered, or the screen.
func TestTurnsAreCounted(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning}
	s.SetStatus(protocol.AgentIdle)
	s.SetStatus(protocol.AgentWorking)
	s.SetStatus(protocol.AgentWaiting)
	if s.Turns() != 0 {
		t.Fatal("a turn ended on asking the user")
	}
	s.SetStatus(protocol.AgentWorking)
	s.SetStatus(protocol.AgentDone)
	s.SetStatus(protocol.AgentDone)
	if s.Turns() != 1 {
		t.Fatalf("turns %d after one", s.Turns())
	}
	s.SetStatus(protocol.AgentCompacting)
	s.mu.Lock()
	s.endWorkLocked(time.Now())
	s.recomputeLocked(time.Now())
	s.mu.Unlock()
	if s.Turns() != 2 {
		t.Fatalf("turns %d after a turn ended unreported", s.Turns())
	}
}

// Changed closes as the status, an approval or the state changes, and not
// for a status said again.
func TestChangesAreAnnounced(t *testing.T) {
	t.Parallel()
	pokes := 0
	s := &Session{state: protocol.StateRunning, spec: Spec{OnChange: func() { pokes++ }}}
	closed := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	ch := s.Changed()
	s.SetStatus(protocol.AgentWorking)
	if !closed(ch) || pokes != 1 {
		t.Fatal("a status that changed was not announced")
	}
	ch = s.Changed()
	s.SetStatus(protocol.AgentWorking)
	if closed(ch) || pokes != 1 {
		t.Fatal("a status said again was announced")
	}
	s.mu.Lock()
	seq := s.statusSeq
	s.mu.Unlock()
	if _, ok := s.BeginApproval(seq, &protocol.Approval{Id: "a"}); !ok || !closed(ch) {
		t.Fatal("an approval was not announced")
	}
	ch = s.Changed()
	s.FinishApproval(seq, "a", protocol.AgentWorking)
	if !closed(ch) {
		t.Fatal("an approval answered was not announced")
	}
}

// Keys sent after a paste come a moment after it, not in its burst.
func TestKeysWaitOnAPaste(t *testing.T) {
	s, err := Start(Spec{ID: "send", Command: []string{"sh", "-c", "stty raw -echo; od -c"}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	if err := s.Send("text", []byte{'\r'}); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < pasteGap(len("text")) {
		t.Fatal("the keys went with the paste")
	}
}

func TestFastModeControlsStateAndExitCleanup(t *testing.T) {
	t.Parallel()
	pokes := 0
	s := &Session{
		state: protocol.StateRunning,
		spec:  Spec{ID: "codex-fast", Agent: "codex", OnChange: func() { pokes++ }},
	}
	closed := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}

	// Initially unsupported: Codex TUI fallback exposes default/plan modes with FastMode false.
	info := s.Info()
	if info.GetControls().GetFastMode() || info.GetFastMode() || len(info.GetControls().GetModes()) != 2 {
		t.Fatalf("initial codex session controls=%v fastMode=%v, want [default plan] / false", info.GetControls(), info.GetFastMode())
	}

	// Enabling fast mode support allocates AgentControls{FastMode: true} and notifies once.
	ch := s.Changed()
	s.SetFastModeSupported(true)
	if !closed(ch) || pokes != 1 {
		t.Fatalf("SetFastModeSupported(true) did not announce change: closed=%v pokes=%d", closed(ch), pokes)
	}
	info = s.Info()
	if info.GetControls() == nil || !info.GetControls().GetFastMode() || info.GetFastMode() {
		t.Fatalf("after SetFastModeSupported(true): controls=%v fastMode=%v", info.GetControls(), info.GetFastMode())
	}

	// Duplicate SetFastModeSupported(true) is a no-op.
	ch = s.Changed()
	s.SetFastModeSupported(true)
	if closed(ch) || pokes != 1 {
		t.Fatalf("duplicate SetFastModeSupported(true) announced spuriously: closed=%v pokes=%d", closed(ch), pokes)
	}

	// ReportFastMode toggles state and announces only on actual changes.
	ch = s.Changed()
	s.ReportFastMode(true)
	if !closed(ch) || pokes != 2 || !s.Info().GetFastMode() {
		t.Fatalf("ReportFastMode(true): closed=%v pokes=%d fast=%v", closed(ch), pokes, s.Info().GetFastMode())
	}
	ch = s.Changed()
	s.ReportFastMode(true)
	if closed(ch) || pokes != 2 {
		t.Fatalf("duplicate ReportFastMode(true) announced spuriously: closed=%v pokes=%d", closed(ch), pokes)
	}
	ch = s.Changed()
	s.ReportFastMode(false)
	if !closed(ch) || pokes != 3 || s.Info().GetFastMode() {
		t.Fatalf("ReportFastMode(false): closed=%v pokes=%d fast=%v", closed(ch), pokes, s.Info().GetFastMode())
	}

	// Live process exit clears fastMode and Controls.FastMode.
	live, err := Start(Spec{ID: "codex-exit-fast", Agent: "codex", Command: []string{"sh", "-c", "sleep 30"}})
	if err != nil {
		t.Fatal(err)
	}
	live.SetFastModeSupported(true)
	live.ReportFastMode(true)
	if info := live.Info(); !info.GetFastMode() || !info.GetControls().GetFastMode() {
		live.Close()
		t.Fatalf("live codex session missing fast mode before exit: fast=%v controls=%v", info.GetFastMode(), info.GetControls())
	}
	if err := live.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	exited := live.Info()
	if exited.GetState() != protocol.StateExited || exited.GetFastMode() || exited.GetControls().GetFastMode() {
		t.Fatalf("exited session kept fast mode: state=%s fast=%v controls=%v", exited.GetState(), exited.GetFastMode(), exited.GetControls())
	}
	// Late reports after exit are ignored.
	live.SetFastModeSupported(true)
	live.ReportFastMode(true)
	if info := live.Info(); info.GetFastMode() || info.GetControls().GetFastMode() {
		t.Fatalf("late fast mode reports resurrected exited state: fast=%v controls=%v", info.GetFastMode(), info.GetControls())
	}
}

func TestSetDynamicCapsAndFastModeAtomicSingleWakeup(t *testing.T) {
	t.Parallel()
	pokes := 0
	s := &Session{
		state: protocol.StateRunning,
		spec:  Spec{ID: "codex-atomic", Agent: "codex", OnChange: func() { pokes++ }},
	}
	closed := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}

	// Atomically enable CapGoal + fastModeSupported in a single wakeup.
	wantTrue := true
	ch := s.Changed()
	s.SetDynamicCapsAndFastMode(protocol.CapGoal|protocol.CapRewind, &wantTrue)
	if !closed(ch) || pokes != 1 {
		t.Fatalf("atomic enable: closed=%v pokes=%d, want true / 1", closed(ch), pokes)
	}
	info := s.Info()
	if info.GetCaps()&protocol.CapGoal == 0 || !info.GetControls().GetFastMode() {
		t.Fatalf("after atomic enable: caps=%#x fast=%v", info.GetCaps(), info.GetControls().GetFastMode())
	}

	// Duplicate atomic update emits zero wakeups.
	ch = s.Changed()
	s.SetDynamicCapsAndFastMode(protocol.CapGoal|protocol.CapRewind, &wantTrue)
	if closed(ch) || pokes != 1 {
		t.Fatalf("duplicate atomic update announced spuriously: closed=%v pokes=%d", closed(ch), pokes)
	}

	// nil fastSupported leaves fastModeSupported untouched while updating dynCaps.
	ch = s.Changed()
	s.SetDynamicCapsAndFastMode(protocol.CapGoal|protocol.CapRewind|protocol.CapRewindFresh, nil)
	if !closed(ch) || pokes != 2 || !s.Info().GetControls().GetFastMode() {
		t.Fatalf("nil fastSupported clobbered fast mode: closed=%v pokes=%d fast=%v", closed(ch), pokes, s.Info().GetControls().GetFastMode())
	}

	// Atomically demote CapGoal + fastModeSupported in one wakeup.
	wantFalse := false
	ch = s.Changed()
	s.SetDynamicCapsAndFastMode(protocol.CapRewind|protocol.CapRewindFresh, &wantFalse)
	if !closed(ch) || pokes != 3 {
		t.Fatalf("atomic demote: closed=%v pokes=%d, want true / 3", closed(ch), pokes)
	}
	info = s.Info()
	if info.GetCaps()&protocol.CapGoal != 0 || info.GetControls().GetFastMode() {
		t.Fatalf("after atomic demote: caps=%#x fast=%v", info.GetCaps(), info.GetControls().GetFastMode())
	}
	if info.GetCaps()&(protocol.CapRewind|protocol.CapRewindFresh) != (protocol.CapRewind | protocol.CapRewindFresh) {
		t.Fatalf("after atomic demote rewind caps lost: caps=%#x", info.GetCaps())
	}
}

func TestDynamicModelsControlsConfigureAndExit(t *testing.T) {
	t.Parallel()
	pokes := 0
	s := &Session{
		state: protocol.StateRunning,
		spec:  Spec{ID: "agy-dyn", Agent: "agy", OnChange: func() { pokes++ }},
	}
	closed := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}

	// agy has empty static Models() initially.
	if got := s.Info().GetControls().GetModels(); len(got) != 0 {
		t.Fatalf("initial agy models = %v, want empty", got)
	}

	// SetDynamicModels populates Controls.Models and announces once.
	ch := s.Changed()
	s.SetDynamicModels([]string{"gemini-4-neon", "gpt-oss-120b-medium"})
	if !closed(ch) || pokes != 1 {
		t.Fatalf("SetDynamicModels did not announce change: closed=%v pokes=%d", closed(ch), pokes)
	}
	if got := s.Info().GetControls().GetModels(); len(got) != 2 || got[0] != "gemini-4-neon" || got[1] != "gpt-oss-120b-medium" {
		t.Fatalf("Controls.Models = %v, want [gemini-4-neon gpt-oss-120b-medium]", got)
	}

	// Duplicate SetDynamicModels is a no-op.
	ch = s.Changed()
	s.SetDynamicModels([]string{"gemini-4-neon", "gpt-oss-120b-medium"})
	if closed(ch) || pokes != 1 {
		t.Fatalf("duplicate SetDynamicModels announced spuriously: closed=%v pokes=%d", closed(ch), pokes)
	}

	// Live PTY session accepts base model ID and registered variant ID, rejects unknown.
	live, err := Start(Spec{
		ID:      "agy-live-models",
		Agent:   "agy",
		Project: t.TempDir(),
		Command: []string{"sh", "-c", "stty raw -echo; cat >/dev/null"},
	})
	if err != nil {
		t.Fatal(err)
	}
	live.SetDynamicModelVariants([]string{"gemini-4-neon-high"})
	live.SetDynamicModels([]string{"gemini-4-neon"})
	if err := live.Configure(nil, "", "gemini-4-neon", ""); err != nil {
		live.Close()
		t.Fatalf("Configure base dynamic model failed: %v", err)
	}
	if err := live.Configure(nil, "", "gemini-4-neon-high", ""); err != nil {
		live.Close()
		t.Fatalf("Configure variant dynamic model failed: %v", err)
	}
	if err := live.Configure(nil, "", "gemini-4-neon-bogus", ""); err == nil {
		live.Close()
		t.Fatal("Configure accepted unknown dynamic model")
	}

	// Exiting clears dynamic models and ignores late updates.
	if err := live.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := live.Info().GetControls().GetModels(); len(got) != 0 {
		t.Fatalf("exited session retained dynamic models: %v", got)
	}
	live.SetDynamicModels([]string{"gemini-4-neon"})
	if got := live.Info().GetControls().GetModels(); len(got) != 0 {
		t.Fatalf("late SetDynamicModels resurrected exited state: %v", got)
	}
}

func TestConfigureRejectsNonModelAgentWithoutPanic(t *testing.T) {
	t.Parallel()
	for _, agentName := range []string{"codex", "shell"} {
		t.Run(agentName, func(t *testing.T) {
			s := &Session{
				state: protocol.StateRunning,
				spec:  Spec{ID: agentName + "-nomodel", Agent: agentName},
			}
			if err := s.Configure(nil, "", "gpt-5.4", ""); err == nil {
				t.Fatalf("%s: Configure(model) succeeded, want error", agentName)
			}
			if err := s.Configure(nil, "", "", "high"); err == nil {
				t.Fatalf("%s: Configure(effort) succeeded, want error", agentName)
			}
			if err := s.Configure(nil, "auto", "", ""); err == nil {
				t.Fatalf("%s: Configure(mode) succeeded, want error", agentName)
			}
		})
	}
}

func TestSetDynamicControlsAndAtomicCodexDemotion(t *testing.T) {
	t.Parallel()
	pokes := 0
	codexSess := &Session{
		state: protocol.StateRunning,
		spec:  Spec{ID: "codex-dyn", Agent: "codex", OnChange: func() { pokes++ }},
	}
	closed := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}

	catalog := []*protocol.AgentModel{
		{Id: "gpt-6.2-sol", Name: "GPT-6.2-Sol", Efforts: []string{"low", "medium", "high", "ultra"}},
	}
	ch := codexSess.Changed()
	codexSess.SetDynamicControls(
		[]string{"default", "readOnly", "acceptEdits", "plan", "bypassPermissions"},
		[]string{"gpt-6.2-sol"},
		[]string{"low", "medium", "high", "ultra"},
		catalog,
	)
	if !closed(ch) || pokes != 1 {
		t.Fatalf("SetDynamicControls wakeup: closed=%v pokes=%d, want true / 1", closed(ch), pokes)
	}
	ctrl := codexSess.Info().GetControls()
	if len(ctrl.GetModes()) != 5 || len(ctrl.GetModels()) != 1 || len(ctrl.GetEfforts()) != 4 || len(ctrl.GetModelCatalog()) != 1 {
		t.Fatalf("Controls after SetDynamicControls = %+v", ctrl)
	}

	// Duplicate SetDynamicControls is a no-op.
	ch = codexSess.Changed()
	codexSess.SetDynamicControls(
		[]string{"default", "readOnly", "acceptEdits", "plan", "bypassPermissions"},
		[]string{"gpt-6.2-sol"},
		[]string{"low", "medium", "high", "ultra"},
		catalog,
	)
	if closed(ch) || pokes != 1 {
		t.Fatalf("duplicate SetDynamicControls announced spuriously: closed=%v pokes=%d", closed(ch), pokes)
	}

	// Atomic Codex demotion clears CapGoal, FastMode, and dynamic controls in ONE wakeup.
	wantTrue, wantFalse := true, false
	codexSess.SetDynamicCapsAndFastMode(protocol.CapGoal, &wantTrue)
	pokes = 0
	ch = codexSess.Changed()
	codexSess.SetDynamicCapsAndFastMode(0, &wantFalse)
	if !closed(ch) || pokes != 1 {
		t.Fatalf("atomic demotion wakeup: closed=%v pokes=%d, want true / 1", closed(ch), pokes)
	}
	info := codexSess.Info()
	if info.GetCaps()&protocol.CapGoal != 0 || info.GetControls().GetFastMode() ||
		len(info.GetControls().GetModels()) != 0 || len(info.GetControls().GetEfforts()) != 0 ||
		len(info.GetControls().GetModelCatalog()) != 0 || len(info.GetControls().GetModes()) != 2 {
		t.Fatalf("after Codex demotion: caps=%#x controls=%+v, want 0 / TUI [default plan] fallback only", info.GetCaps(), info.GetControls())
	}

	// Non-Codex (agy) dynamic models must NOT be cleared by fastSupported=false.
	agySess := &Session{
		state: protocol.StateRunning,
		spec:  Spec{ID: "agy-dyn", Agent: "agy"},
	}
	agySess.SetDynamicModels([]string{"gemini-4-neon"})
	agySess.SetDynamicCapsAndFastMode(0, &wantFalse)
	if got := agySess.Info().GetControls().GetModels(); len(got) != 1 || got[0] != "gemini-4-neon" {
		t.Fatalf("agy dynamic models clobbered on fastSupported=false: %v", got)
	}
}

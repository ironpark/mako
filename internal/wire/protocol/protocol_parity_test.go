package protocol_test

import (
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestSameGoalComparesCanPauseAndCanDrop(t *testing.T) {
	base := &protocol.GoalStatus{
		Source:          "omp",
		Status:          protocol.GoalActive,
		Text:            "Finish Step A",
		ProviderStatus:  "active",
		SourceSessionId: "s1",
		SourceRevision:  "g1",
		CanEdit:         false,
		CanClear:        false,
		CanPause:        true,
		CanDrop:         true,
	}
	clone := &protocol.GoalStatus{
		Source:          base.Source,
		Status:          base.Status,
		Text:            base.Text,
		ProviderStatus:  base.ProviderStatus,
		SourceSessionId: base.SourceSessionId,
		SourceRevision:  base.SourceRevision,
		CanPause:        true,
		CanDrop:         true,
	}
	if !protocol.SameGoal(base, clone) {
		t.Fatal("identical GoalStatus values should match")
	}

	diffPause := &protocol.GoalStatus{
		Source:          base.Source,
		Status:          base.Status,
		Text:            base.Text,
		ProviderStatus:  base.ProviderStatus,
		SourceSessionId: base.SourceSessionId,
		SourceRevision:  base.SourceRevision,
		CanPause:        false,
		CanDrop:         true,
	}
	if protocol.SameGoal(base, diffPause) {
		t.Fatal("SameGoal must detect CanPause difference")
	}

	diffDrop := &protocol.GoalStatus{
		Source:          base.Source,
		Status:          base.Status,
		Text:            base.Text,
		ProviderStatus:  base.ProviderStatus,
		SourceSessionId: base.SourceSessionId,
		SourceRevision:  base.SourceRevision,
		CanPause:        true,
		CanDrop:         false,
	}
	if protocol.SameGoal(base, diffDrop) {
		t.Fatal("SameGoal must detect CanDrop difference")
	}
}

func TestProviderParityCapabilityBitLayout(t *testing.T) {
	if protocol.Revision < protocol.RevisionProviderParity || protocol.RevisionProviderParity != 77 {
		t.Fatalf("Revision=%d RevisionProviderParity=%d, want >=77 and 77", protocol.Revision, protocol.RevisionProviderParity)
	}
	wantBits := map[string]struct {
		got  uint32
		want uint32
	}{
		"CapRewind":            {protocol.CapRewind, 1 << 8},
		"CapRewindByMessageID": {protocol.CapRewindByMessageID, 1 << 9},
		"CapRewindFresh":       {protocol.CapRewindFresh, 1 << 10},
		"CapForkTip":           {protocol.CapForkTip, 1 << 11},
		"CapLaunchFastFlag":    {protocol.CapLaunchFastFlag, 1 << 12},
		"CapCommitSignature":   {protocol.CapCommitSignature, 1 << 13},
		"CapAgentsMDFallback":  {protocol.CapAgentsMDFallback, 1 << 14},
		"CapAutoMemory":        {protocol.CapAutoMemory, 1 << 15},
		"CapNoToolsOneShot":    {protocol.CapNoToolsOneShot, 1 << 16},
		"CapGoal":              {protocol.CapGoal, 1 << 17},
	}
	for name, tc := range wantBits {
		if tc.got != tc.want {
			t.Errorf("%s = %#x, want %#x", name, tc.got, tc.want)
		}
	}
}

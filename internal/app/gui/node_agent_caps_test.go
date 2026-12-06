package gui

import (
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestNodeAgentLaunchCapsAndNoToolsOneShotFiltering(t *testing.T) {
	selfNode := &protocol.Node{
		Id:       "self",
		Revision: protocol.RevisionProviderParity,
		Agents: []*protocol.AgentInfo{
			{
				Name:     "claude",
				Profiles: []string{"fast"},
				Caps: protocol.CapChat |
					protocol.CapLaunchFastFlag |
					protocol.CapCommitSignature |
					protocol.CapAgentsMDFallback |
					protocol.CapAutoMemory |
					protocol.CapNoToolsOneShot,
			},
			{
				Name: "codex",
				Caps: protocol.CapChat | protocol.CapLaunchFastFlag,
			},
			{
				Name: "agy",
				Caps: protocol.CapChat,
			},
		},
	}
	remoteParityNode := &protocol.Node{
		Id:       "peer-77",
		Revision: protocol.RevisionProviderParity,
		Agents: []*protocol.AgentInfo{
			{
				// Remote node configured claude via ACP or wrapper -> NO launch caps, NO CapNoToolsOneShot!
				Name: "claude",
				Caps: protocol.CapChat | protocol.CapACP,
			},
			{
				// Custom agent advertising Fast + NoToolsOneShot on remote node.
				Name:     "custom-claude",
				Profiles: []string{"review"},
				Caps:     protocol.CapChat | protocol.CapLaunchFastFlag | protocol.CapCommitSignature | protocol.CapNoToolsOneShot,
			},
			{
				Name: "agy",
				Caps: protocol.CapChat,
			},
			{
				Name: "shell",
			},
		},
	}
	remoteLegacyNode := &protocol.Node{
		Id:       "peer-76",
		Revision: protocol.RevisionProviderParity - 1,
		Agents: []*protocol.AgentInfo{
			// Legacy < 77 daemon does not advertise bits 12..16; GUI falls back to local registry.
			{Name: "claude", Caps: protocol.CapChat},
			{Name: "codex", Caps: protocol.CapChat},
			{Name: "agy", Caps: protocol.CapChat},
		},
	}

	conn := connState{OK: true, Self: selfNode}
	nodes := []*protocol.Node{selfNode, remoteParityNode, remoteLegacyNode}

	// 1. >= 77 remote node: AgentInfo.Caps is authoritative (claude configured as ACP has 0 launch caps).
	if got := nodeAgentLaunchCaps(conn, nodes, "peer-77", "claude"); got&(protocol.CapLaunchFastFlag|protocol.CapCommitSignature|protocol.CapNoToolsOneShot) != 0 {
		t.Fatalf("peer-77 claude(ACP) launch caps = %#x, want 0 launch bits", got)
	}
	wantCustom := protocol.CapLaunchFastFlag | protocol.CapCommitSignature | protocol.CapNoToolsOneShot
	if got := nodeAgentLaunchCaps(conn, nodes, "peer-77", "custom-claude") & wantCustom; got != wantCustom {
		t.Fatalf("peer-77 custom-claude launch caps = %#x, want %#x", got, wantCustom)
	}
	// Remote >= 77 node not advertising codex must NOT fall back to local registry.
	if got := nodeAgentLaunchCaps(conn, nodes, "peer-77", "codex"); got != 0 {
		t.Fatalf("peer-77 unadvertised codex launch caps = %#x, want 0", got)
	}

	// 2. < 77 legacy node: falls back to local registry LaunchCaps.
	if got := nodeAgentLaunchCaps(conn, nodes, "peer-76", "claude"); got&(protocol.CapLaunchFastFlag|protocol.CapCommitSignature|protocol.CapNoToolsOneShot) == 0 {
		t.Fatalf("peer-76 legacy claude fallback caps = %#x, want local registry launch caps", got)
	}
	if got := nodeAgentLaunchCaps(conn, nodes, "peer-76", "codex"); got&protocol.CapLaunchFastFlag == 0 {
		t.Fatalf("peer-76 legacy codex fallback caps = %#x, want CapLaunchFastFlag", got)
	}

	// 3. noTools == true one-shot picker filters strictly by CapNoToolsOneShot on >= 77 nodes,
	//    while noTools == false keeps all non-shell targets unrestricted.
	gotNoTools := nodeOneShotTargets(conn, nodes, "peer-77", nil, true)
	wantNoTools := []string{"custom-claude", "custom-claude:review"}
	if !slices.Equal(gotNoTools, wantNoTools) {
		t.Fatalf("peer-77 noTools targets = %v, want %v", gotNoTools, wantNoTools)
	}
	gotNormal := nodeOneShotTargets(conn, nodes, "peer-77", nil, false)
	wantNormal := []string{"claude", "custom-claude", "custom-claude:review", "agy"}
	if !slices.Equal(gotNormal, wantNormal) {
		t.Fatalf("peer-77 normal one-shot targets = %v, want %v", gotNormal, wantNormal)
	}

	// On self (>= 77), noTools keeps claude + claude:fast and excludes codex & agy.
	gotSelfNoTools := nodeOneShotTargets(conn, nodes, "self", nil, true)
	wantSelfNoTools := []string{"claude", "claude:fast"}
	if !slices.Equal(gotSelfNoTools, wantSelfNoTools) {
		t.Fatalf("self noTools targets = %v, want %v", gotSelfNoTools, wantSelfNoTools)
	}

	// On legacy (< 77), noTools falls back to local registry NoToolsOneShot (claude only).
	gotLegacyNoTools := nodeOneShotTargets(conn, nodes, "peer-76", nil, true)
	wantLegacyNoTools := []string{"claude"}
	if !slices.Equal(gotLegacyNoTools, wantLegacyNoTools) {
		t.Fatalf("peer-76 legacy noTools targets = %v, want %v", gotLegacyNoTools, wantLegacyNoTools)
	}
}

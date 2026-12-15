package gui

import (
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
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

func TestDraftAgentLaunchCapsHidesNativeTogglesForUnsavedWrapper(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	selfNode := &protocol.Node{
		Id:       "self",
		Revision: protocol.RevisionProviderParity,
		Agents: []*protocol.AgentInfo{
			{
				Name: "claude",
				Caps: protocol.CapChat |
					protocol.CapLaunchFastFlag |
					protocol.CapCommitSignature |
					protocol.CapAgentsMDFallback |
					protocol.CapAutoMemory |
					protocol.CapNoToolsOneShot,
			},
		},
	}

	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: selfNode})
	signal.Set(m.sessions.Nodes, []*protocol.Node{selfNode})
	signal.Set(m.settings.AgentDraft, []agentDraft{
		{ID: 1, Agent: "claude", Command: ""},
	})

	probe := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Column(
			fastModeSection(m, 1, "claude", "claude", false),
			claudeSettingsSection(m, 1, "claude", "claude", false),
		).Stretch()
	}, ggui.Sz(640, 480))
	defer probe.Close()

	// Default native claude shows both Fast mode and Claude settings.
	probe.Frame()
	sem := probe.Semantics().String()
	if !strings.Contains(sem, T("Fast mode")) || !strings.Contains(sem, T("Commit signature")) {
		t.Fatalf("expected native claude toggles to render, got:\n%s", sem)
	}

	// Typing an unsaved custom wrapper Command immediately hides both native sections.
	signal.Set(m.settings.AgentDraft, []agentDraft{
		{ID: 1, Agent: "claude", Command: "/usr/local/bin/my-wrapper"},
	})
	probe.Frame()
	sem = probe.Semantics().String()
	if strings.Contains(sem, T("Fast mode")) || strings.Contains(sem, T("Commit signature")) {
		t.Fatalf("expected unsaved custom wrapper Command to hide native toggles, got:\n%s", sem)
	}

	// Switching to a native claude path restores the toggles reactively.
	signal.Set(m.settings.AgentDraft, []agentDraft{
		{ID: 1, Agent: "claude", Command: "/opt/homebrew/bin/claude"},
	})
	probe.Frame()
	sem = probe.Semantics().String()
	if !strings.Contains(sem, T("Fast mode")) || !strings.Contains(sem, T("Commit signature")) {
		t.Fatalf("expected native claude path to restore toggles, got:\n%s", sem)
	}

	// Switching Protocol to ACP hides them reactively.
	signal.Set(m.settings.AgentDraft, []agentDraft{
		{ID: 1, Agent: "claude", Command: "", Protocol: agentspec.ProtocolACP},
	})
	probe.Frame()
	sem = probe.Semantics().String()
	if strings.Contains(sem, T("Fast mode")) || strings.Contains(sem, T("Commit signature")) {
		t.Fatalf("expected ACP draft protocol to hide native toggles, got:\n%s", sem)
	}
}

func TestCanAskSideQuestionRequiresNoToolsOneShotFallbackOnParityNodes(t *testing.T) {
	useEnglish(t)

	selfNode := &protocol.Node{
		Id:       "self",
		Revision: protocol.RevisionProviderParity,
		Agents: []*protocol.AgentInfo{
			{Name: "codex", Caps: protocol.CapChat},
			{Name: "agy", Caps: protocol.CapChat},
		},
	}
	peerWithFallback := &protocol.Node{
		Id:       "peer-fallback",
		Revision: protocol.RevisionProviderParity,
		Agents: []*protocol.AgentInfo{
			{Name: "claude", Caps: protocol.CapChat | protocol.CapNoToolsOneShot},
			{Name: "agy", Caps: protocol.CapChat},
		},
	}
	peerNoFallback := &protocol.Node{
		Id:       "peer-no-fallback",
		Revision: protocol.RevisionProviderParity,
		Agents: []*protocol.AgentInfo{
			{Name: "claude", Caps: protocol.CapChat | protocol.CapACP},
			{Name: "agy", Caps: protocol.CapChat},
		},
	}
	peerLegacy := &protocol.Node{
		Id:       "peer-legacy",
		Revision: protocol.RevisionProviderParity - 1,
		Agents: []*protocol.AgentInfo{
			{Name: "agy", Caps: protocol.CapChat},
		},
	}

	conn := connState{OK: true, Self: selfNode}
	nodes := []*protocol.Node{selfNode, peerWithFallback, peerNoFallback, peerLegacy}

	// CapChat-only session on >= 77 node with zero CapNoToolsOneShot agents -> disabled!
	if ok, reason := canAskSideQuestion(conn, nodes, &protocol.SessionInfo{
		Id: "s-self-agy", NodeId: "self", Agent: "agy", Caps: protocol.CapChat,
	}, nil); ok || reason == "" {
		t.Fatalf("self CapChat-only without CapNoToolsOneShot = (%v, %q), want (false, reason)", ok, reason)
	}
	if ok, reason := canAskSideQuestion(conn, nodes, &protocol.SessionInfo{
		Id: "s-peer-agy", NodeId: "peer-no-fallback", Agent: "agy", Caps: protocol.CapChat,
	}, nil); ok || reason == "" {
		t.Fatalf("peer-no-fallback CapChat-only = (%v, %q), want (false, reason)", ok, reason)
	}

	// Native CapSideQuestion remains allowed even with zero CapNoToolsOneShot agents.
	if ok, reason := canAskSideQuestion(conn, nodes, &protocol.SessionInfo{
		Id: "s-native", NodeId: "peer-no-fallback", Agent: "codex", Caps: protocol.CapChat | protocol.CapSideQuestion,
	}, nil); !ok {
		t.Fatalf("native CapSideQuestion blocked: %q", reason)
	}

	// CapChat-only session on >= 77 node WITH a CapNoToolsOneShot agent -> allowed!
	if ok, reason := canAskSideQuestion(conn, nodes, &protocol.SessionInfo{
		Id: "s-fallback", NodeId: "peer-fallback", Agent: "agy", Caps: protocol.CapChat,
	}, nil); !ok {
		t.Fatalf("peer-fallback CapChat-only blocked: %q", reason)
	}

	// Legacy (< 77) node continues to allow CapChat fallback.
	if ok, reason := canAskSideQuestion(conn, nodes, &protocol.SessionInfo{
		Id: "s-legacy", NodeId: "peer-legacy", Agent: "agy", Caps: protocol.CapChat,
	}, nil); !ok {
		t.Fatalf("peer-legacy CapChat-only blocked: %q", reason)
	}
}

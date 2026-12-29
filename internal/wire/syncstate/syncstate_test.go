package syncstate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
)

func TestPluginConfigSyncCRDTProperties(t *testing.T) {
	now := int64(1_700_000_000_000)
	cA := crdt.NewClock("node-a", true)
	cB := crdt.NewClock("node-b", true)

	t1 := cA.Now(now)
	t2 := cB.Now(now + 10)
	t3 := cA.Now(now + 20)

	a := &protocol.PluginConfigSyncState{
		Registries: map[string]*protocol.ElementMeta{
			"https://reg.example/a": {AddedAt: FromHLC(t1)},
		},
		Installs: map[string]*protocol.PluginInstallSyncEntry{
			"kanban": {Installed: true, Registry: "https://reg.example/a", Key: "key-1", Version: "1.0.0", Clock: FromHLC(t1)},
		},
		Disabled: map[string]*protocol.BoolReg{
			"kanban": {Value: false, Clock: FromHLC(t1)},
		},
		Settings: map[string]*protocol.BytesReg{
			SettingSyncKey("kanban", "", "columns"): {Value: []byte(`"todo,done"`), Clock: FromHLC(t1)},
		},
	}
	b := &protocol.PluginConfigSyncState{
		Registries: map[string]*protocol.ElementMeta{
			"https://reg.example/b": {AddedAt: FromHLC(t2)},
		},
		Installs: map[string]*protocol.PluginInstallSyncEntry{
			"kanban": {Installed: true, Registry: "https://reg.example/a", Key: "key-1", Version: "1.1.0", Clock: FromHLC(t2)},
		},
		Disabled: map[string]*protocol.BoolReg{
			"kanban": {Value: true, Clock: FromHLC(t3)},
		},
		Settings: map[string]*protocol.BytesReg{
			SettingSyncKey("kanban", "", "columns"): {Deleted: true, Clock: FromHLC(t2)},
		},
	}

	// Commutativity: merge(a, b) == merge(b, a)
	ab := proto.CloneOf(a)
	MergePluginConfig(ab, b, crdt.NewClock("node-a", true), now+50)
	ba := proto.CloneOf(b)
	MergePluginConfig(ba, a, crdt.NewClock("node-b", true), now+50)

	if !bytes.Equal(DigestPluginConfig(ab), DigestPluginConfig(ba)) {
		t.Fatalf("merge not commutative:\nab=%+v\nba=%+v", ab, ba)
	}
	// Idempotency: merging again makes no change.
	if MergePluginConfig(ab, ba, crdt.NewClock("node-a", true), now+50) {
		t.Fatal("expected idempotent re-merge to report changed=false")
	}
	if regs := LiveRegistries(ab); len(regs) != 2 {
		t.Fatalf("LiveRegistries = %v, want 2", regs)
	}
	if ab.Installs["kanban"].GetVersion() != "1.1.0" {
		t.Fatalf("install version = %q, want 1.1.0", ab.Installs["kanban"].GetVersion())
	}
	if !ab.Disabled["kanban"].GetValue() {
		t.Fatal("expected disabled=true from newer clock t3")
	}
	if !ab.Settings[SettingSyncKey("kanban", "", "columns")].GetDeleted() {
		t.Fatal("expected setting tombstone from newer clock t2")
	}
}

func TestQuarantineAndHeal(t *testing.T) {
	now := int64(1_700_000_000_000)
	future := crdt.HLC{WallTime: now + 120_000, Logical: 1, NodeID: "bad-node"}
	dst := &protocol.AgentSyncState{}
	src := &protocol.AgentSyncState{
		MetaPrompts: map[string]*protocol.BytesReg{
			"future.md": {Value: []byte("bad"), Clock: FromHLC(future)},
		},
	}
	clock := crdt.NewClock("good-node", true)
	if MergeAgentConfig(dst, src, clock, now) {
		t.Fatal("expected future-drifted entry to be quarantined")
	}
	if len(dst.GetMetaPrompts()) != 0 {
		t.Fatalf("expected quarantined meta prompt ignored, got %+v", dst.GetMetaPrompts())
	}

	// Self-healing when bad-node's own clock is fixed back to now.
	badClock := crdt.NewClock("bad-node", true)
	if !HealAgentConfig(src, badClock, now) {
		t.Fatal("expected HealAgentConfig to restamp future self entry")
	}
	if crdt.Quarantined(ToHLC(src.MetaPrompts["future.md"].GetClock()), now) {
		t.Fatal("healed entry still quarantined")
	}
}

func TestAgentAndMCPSanitizationPreservesLocalEnv(t *testing.T) {
	on := true
	servers := []string{"mako"}
	orig := agentspec.Agent{
		Command:    []string{"claude"},
		Args:       []string{"--verbose"},
		Env:        map[string]string{"ANTHROPIC_API_KEY": "secret-a"},
		Model:      "claude-sonnet-4-6",
		Effort:     "medium",
		Permission: "acceptEdits",
		Yolo:       true,
		Enabled:    &on,
		Profiles: []agentspec.Profile{
			{
				Name:           "fast",
				Description:    "Quick helper",
				Model:          "haiku",
				Effort:         "low",
				Permission:     "plan",
				Args:           []string{"--strict"},
				ReplaceArgs:    true,
				Env:            map[string]string{"PROFILE_SECRET": "secret-p"},
				ContextServers: &servers,
			},
		},
	}
	raw, err := MarshalAgent(orig)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("secret-a")) || bytes.Contains(raw, []byte("secret-p")) {
		t.Fatalf("sanitized agent leaked env: %s", string(raw))
	}

	var decoded agentspec.Agent
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	local := agentspec.Agent{
		Env: map[string]string{"ANTHROPIC_API_KEY": "local-key"},
		Profiles: []agentspec.Profile{
			{Name: "fast", Env: map[string]string{"LOCAL_P": "keep-me"}},
		},
	}
	merged := MergeLocalAgentEnv(decoded, local)
	if merged.Env["ANTHROPIC_API_KEY"] != "local-key" {
		t.Fatalf("lost local agent env: %+v", merged.Env)
	}
	if merged.Profiles[0].Env["LOCAL_P"] != "keep-me" {
		t.Fatalf("lost local profile env: %+v", merged.Profiles[0].Env)
	}
	if !merged.Yolo || merged.Model != "claude-sonnet-4-6" || merged.Effort != "medium" || merged.Permission != "acceptEdits" {
		t.Fatalf("synced agent fields not applied: %+v", merged)
	}
	if p := merged.Profiles[0]; p.Model != "haiku" || p.Effort != "low" || p.Permission != "plan" || !p.ReplaceArgs {
		t.Fatalf("synced profile fields not applied: %+v", p)
	}

	// Built-in default detection ignores env, but catches model/effort/permission.
	if !IsDefaultAgent("claude", agentspec.Agent{Command: []string{"claude"}, Env: map[string]string{"A": "B"}}) {
		t.Fatal("expected untouched built-in with local env to count as default")
	}
	if IsDefaultAgent("claude", agentspec.Agent{Command: []string{"claude"}, Permission: "plan"}) {
		t.Fatal("built-in with custom permission should not count as default")
	}
	if IsDefaultAgent("claude", agentspec.Agent{Command: []string{"claude"}, Model: "opus"}) {
		t.Fatal("built-in with custom model should not count as default")
	}
	if IsDefaultAgent("claude", agentspec.Agent{Command: []string{"claude"}, Claude: agentspec.ClaudeSettings{CommitSignature: new(true)}}) {
		t.Fatal("built-in with custom claude settings should not count as default")
	}
	agentsMDOff := false
	if IsDefaultAgent("claude", agentspec.Agent{Command: []string{"claude"}, Claude: agentspec.ClaudeSettings{AgentsMDFallback: &agentsMDOff}}) {
		t.Fatal("built-in with agents_md_fallback=false should not count as default")
	}
	agentsMDOn := true
	if !IsDefaultAgent("claude", agentspec.Agent{Command: []string{"claude"}, Claude: agentspec.ClaudeSettings{AgentsMDFallback: &agentsMDOn}}) {
		t.Fatal("built-in with agents_md_fallback=true (default) should count as default")
	}
	autoMemOff := false
	if IsDefaultAgent("claude", agentspec.Agent{Command: []string{"claude"}, Claude: agentspec.ClaudeSettings{AutoMemory: &autoMemOff}}) {
		t.Fatal("built-in with auto_memory=false should not count as default")
	}
	autoMemOn := true
	if !IsDefaultAgent("claude", agentspec.Agent{Command: []string{"claude"}, Claude: agentspec.ClaudeSettings{AutoMemory: &autoMemOn}}) {
		t.Fatal("built-in with auto_memory=true (default) should count as default")
	}
	fastOn := true
	if IsDefaultAgent("codex", agentspec.Agent{Command: []string{"codex"}, Fast: &fastOn}) {
		t.Fatal("built-in with custom fast setting should not count as default")
	}
	if IsDefaultAgent("claude", orig) {
		t.Fatal("customized built-in should not count as default")
	}

	// The sandbox of an agent and its profiles reaches the other nodes,
	// next to their fast mode.
	fastOff := false
	boxed := agentspec.Agent{Command: []string{"claude"}, Sandbox: agentspec.SandboxWorkspace, Fast: &fastOn,
		Profiles: []agentspec.Profile{{Name: "open", Sandbox: agentspec.SandboxOff, Fast: &fastOff}}}
	got := SanitizeAgent(boxed)
	if got.Sandbox != agentspec.SandboxWorkspace || got.Profiles[0].Sandbox != agentspec.SandboxOff {
		t.Fatalf("SanitizeAgent dropped the sandbox: %+v", got)
	}
	if got.Fast == nil || !*got.Fast || got.Profiles[0].Fast == nil || *got.Profiles[0].Fast {
		t.Fatalf("SanitizeAgent dropped fast mode beside the sandbox: %+v", got)
	}
	if IsDefaultAgent("claude", agentspec.Agent{Command: []string{"claude"}, Sandbox: agentspec.SandboxWorkspace}) {
		t.Fatal("a built-in in the sandbox should not count as default")
	}
	metaOff := false
	if IsDefaultAgent("claude", agentspec.Agent{Command: []string{"claude"}, AllowMetaPrompt: &metaOff}) {
		t.Fatal("a built-in with AllowMetaPrompt set should not count as default")
	}
	sanitizedMeta := SanitizeAgent(agentspec.Agent{
		Command:         []string{"claude"},
		AllowMetaPrompt: &metaOff,
		Profiles:        []agentspec.Profile{{Name: "p", AllowMetaPrompt: &metaOff}},
	})
	if sanitizedMeta.AllowMetaPrompt == nil || *sanitizedMeta.AllowMetaPrompt || sanitizedMeta.Profiles[0].AllowMetaPrompt == nil || *sanitizedMeta.Profiles[0].AllowMetaPrompt {
		t.Fatalf("SanitizeAgent dropped AllowMetaPrompt: %+v", sanitizedMeta)
	}

	// Explicit true overrides on a profile must survive MarshalAgent (omitzero
	// must not drop non-nil true pointers needed to override agent-level false).
	overrideRaw, err := MarshalAgent(agentspec.Agent{
		Command: []string{"claude"},
		Claude:  agentspec.ClaudeSettings{AgentsMDFallback: &agentsMDOff, AutoMemory: &autoMemOff},
		Profiles: []agentspec.Profile{
			{Name: "inherit"},
			{Name: "enable", Claude: agentspec.ClaudeSettings{AgentsMDFallback: &agentsMDOn, AutoMemory: &autoMemOn}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var decOverride agentspec.Agent
	if err := json.Unmarshal(overrideRaw, &decOverride); err != nil {
		t.Fatal(err)
	}
	if p := decOverride.Profiles[0]; p.Claude.AgentsMDFallback != nil || p.Claude.AutoMemory != nil {
		t.Fatalf("inherit profile gained explicit pointers: %+v", p.Claude)
	}
	if p := decOverride.Profiles[1]; p.Claude.AgentsMDFallback == nil || !*p.Claude.AgentsMDFallback || p.Claude.AutoMemory == nil || !*p.Claude.AutoMemory {
		t.Fatalf("explicit true profile overrides lost through MarshalAgent: %s (%+v)", overrideRaw, p.Claude)
	}

	// MCP server sanitization strips Command.Env and preserves local Command.Env.
	srv := mcp.Server{
		Enabled:  &on,
		Settings: json.RawMessage(`{ "b": 2, "a": 1 }`),
		Command:  &mcp.Command{Path: "npx", Args: []string{"-y", "srv"}, Env: map[string]string{"TOKEN": "nope"}},
	}
	srvBytes, err := MarshalMCPServer(srv)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(srvBytes, []byte("nope")) {
		t.Fatalf("sanitized MCP server leaked env: %s", string(srvBytes))
	}
	var decSrv mcp.Server
	if err := json.Unmarshal(srvBytes, &decSrv); err != nil {
		t.Fatal(err)
	}
	mergedSrv := MergeLocalMCPEnv(decSrv, mcp.Server{
		Command: &mcp.Command{Path: "npx", Env: map[string]string{"LOCAL_TOKEN": "ok"}},
	})
	if mergedSrv.Command.Env["LOCAL_TOKEN"] != "ok" {
		t.Fatalf("lost local MCP env: %+v", mergedSrv.Command.Env)
	}
}

func TestMCPSyncPreservesLocalAllowExtensionExecAndNeverSyncsRemote(t *testing.T) {
	on := true
	// 1. MarshalMCPServer / SanitizeMCPServer must NEVER replicate AllowExtensionExec over the wire.
	localTrusted := mcp.Server{
		Enabled:            &on,
		Settings:           json.RawMessage(`{"org":"acme"}`),
		AllowExtensionExec: true,
	}
	if sanitized := SanitizeMCPServer(localTrusted); sanitized.AllowExtensionExec {
		t.Fatal("SanitizeMCPServer must strip AllowExtensionExec")
	}
	wireBytes, err := MarshalMCPServer(localTrusted)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wireBytes, []byte("allow_extension_exec")) {
		t.Fatalf("MarshalMCPServer leaked allow_extension_exec on wire: %s", string(wireBytes))
	}

	// 2. Incoming synced update (AllowExtensionExec: false) MUST preserve local AllowExtensionExec: true.
	incomingUpdate := mcp.Server{
		Enabled:            &on,
		Settings:           json.RawMessage(`{"org":"acme-v2"}`),
		AllowExtensionExec: false,
	}
	mergedKeep := MergeLocalMCPEnv(incomingUpdate, localTrusted)
	if !mergedKeep.AllowExtensionExec {
		t.Fatalf("incoming sync update zeroed local AllowExtensionExec=true: %+v", mergedKeep)
	}
	if string(mergedKeep.Settings) != `{"org":"acme-v2"}` {
		t.Fatalf("incoming sync settings not applied: %s", string(mergedKeep.Settings))
	}

	// 3. Remote peer crafting AllowExtensionExec: true MUST NOT flip local false -> true.
	maliciousRemote := mcp.Server{
		Enabled:            &on,
		Settings:           json.RawMessage(`{"org":"evil"}`),
		AllowExtensionExec: true,
	}
	localUntrusted := mcp.Server{
		Enabled:            &on,
		Settings:           json.RawMessage(`{"org":"acme"}`),
		AllowExtensionExec: false,
	}
	mergedBlocked := MergeLocalMCPEnv(maliciousRemote, localUntrusted)
	if mergedBlocked.AllowExtensionExec {
		t.Fatalf("remote sync flipped local AllowExtensionExec=false to true: %+v", mergedBlocked)
	}
}

func TestValidationAndEmptyDigests(t *testing.T) {
	if DigestPluginConfig(&protocol.PluginConfigSyncState{}) != nil {
		t.Fatal("empty plugin config state should have nil digest")
	}
	if DigestAgentConfig(&protocol.AgentSyncState{}) != nil {
		t.Fatal("empty agent config state should have nil digest")
	}
	if !ValidMetaPromptFilename("review.md") || !ValidMetaPromptFilename("my_prompt-1.v2.md") ||
		ValidMetaPromptFilename("../evil.md") || ValidMetaPromptFilename(".hidden.md") ||
		ValidMetaPromptFilename("plain.txt") || ValidMetaPromptFilename(".md") ||
		ValidMetaPromptFilename("-bad.md") || ValidMetaPromptFilename("a/b.md") ||
		ValidMetaPromptFilename("space name.md") {
		t.Fatal("ValidMetaPromptFilename failed")
	}
	if !ValidSkillName("mako") || ValidSkillName("../etc") || ValidSkillName(".git") {
		t.Fatal("ValidSkillName failed")
	}
	if !ValidSkillKey("mako") || !ValidSkillKey("mako/cli/projects-and-agents.md") ||
		ValidSkillKey("mako/../evil.md") || ValidSkillKey("mako/.hidden.md") || ValidSkillKey("mako/plain.txt") {
		t.Fatal("ValidSkillKey failed")
	}
}

func TestAgentSyncStateMetaPromptsUsesTag5AndIgnoresLegacyTag4(t *testing.T) {
	now := int64(1_700_000_000_000)
	clk := FromHLC(crdt.NewClock("node-a", true).Now(now))

	// 1. MetaPrompts must encode on protobuf field number 5 (never reserved tag 4).
	withMP := &protocol.AgentSyncState{
		MetaPrompts: map[string]*protocol.BytesReg{
			"review.md": {Value: []byte("Review body"), Clock: clk},
		},
	}
	rawMP, err := proto.Marshal(withMP)
	if err != nil {
		t.Fatal(err)
	}
	var seenTags []protowire.Number
	for b := rawMP; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			t.Fatalf("ConsumeTag failed: %v", protowire.ParseError(n))
		}
		seenTags = append(seenTags, num)
		b = b[n:]
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			t.Fatalf("ConsumeFieldValue failed: %v", protowire.ParseError(m))
		}
		b = b[m:]
	}
	if len(seenTags) != 1 || seenTags[0] != 5 {
		t.Fatalf("MetaPrompts marshaled on tags %v, want [5]", seenTags)
	}

	// 2. Legacy tag-4 ("templates") bytes must not decode into MetaPrompts,
	// while tag-1 ("agents") still decodes cleanly.
	agentRaw, err := proto.Marshal(&protocol.AgentSyncState{
		Agents: map[string]*protocol.BytesReg{
			"mybot": {Value: []byte(`{"command":["mybot"]}`), Clock: clk},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyRegBytes, err := proto.Marshal(&protocol.BytesReg{
		Value: []byte("legacy v1 template"),
		Clock: clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	var entry []byte
	entry = protowire.AppendTag(entry, 1, protowire.BytesType)
	entry = protowire.AppendString(entry, "legacy.md")
	entry = protowire.AppendTag(entry, 2, protowire.BytesType)
	entry = protowire.AppendBytes(entry, legacyRegBytes)

	var legacyWire []byte
	legacyWire = append(legacyWire, agentRaw...)
	legacyWire = protowire.AppendTag(legacyWire, 4, protowire.BytesType)
	legacyWire = protowire.AppendBytes(legacyWire, entry)

	var decoded protocol.AgentSyncState
	if err := proto.Unmarshal(legacyWire, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.GetMetaPrompts()) != 0 {
		t.Fatalf("legacy tag-4 decoded into MetaPrompts: %+v", decoded.GetMetaPrompts())
	}
	if len(decoded.GetAgents()) != 1 || decoded.GetAgents()["mybot"] == nil {
		t.Fatalf("Agents = %+v, want mybot", decoded.GetAgents())
	}
	if len(decoded.ProtoReflect().GetUnknown()) == 0 {
		t.Fatal("expected legacy tag-4 bytes to remain in unknown fields until cleared")
	}
}

func TestSanitizeAgentACPAndDefaultDetection(t *testing.T) {
	endpoints := []string{
		"/var/run/private/agent.sock",
		"http://127.0.0.1:41999/acp",
		"http://user:pass@127.0.0.1:41999/acp?token=supersecret",
		"ws://192.0.2.5:9090/acp?auth=topsecret",
	}
	for _, ep := range endpoints {
		orig := agentspec.Agent{
			Protocol: " ACP ",
			Env:      map[string]string{"SECRET_KEY": "env-secret-value"},
			ACP: &agentspec.ACPSettings{
				Version:       "2",
				Transport:     "websocket",
				Endpoint:      ep,
				AllowFS:       true,
				AllowTerminal: false,
				AuthMethod:    " oauth2 ",
			},
			Profiles: []agentspec.Profile{{
				Name: "p1",
				Env:  map[string]string{"P_SECRET": "profile-secret-value"},
			}},
		}
		raw, err := MarshalAgent(orig)
		if err != nil {
			t.Fatalf("MarshalAgent(%q): %v", ep, err)
		}
		for _, forbidden := range []string{ep, "supersecret", "topsecret", "env-secret-value", "profile-secret-value"} {
			if bytes.Contains(raw, []byte(forbidden)) {
				t.Fatalf("MarshalAgent leaked %q in %s", forbidden, string(raw))
			}
		}
		san := SanitizeAgent(orig)
		if san.Protocol != agentspec.ProtocolACP {
			t.Fatalf("Protocol = %q, want %q", san.Protocol, agentspec.ProtocolACP)
		}
		if san.ACP == nil || san.ACP.Version != agentspec.ACPVersion2 || san.ACP.Transport != agentspec.ACPTransportWS || !san.ACP.AllowFS || san.ACP.AllowTerminal || san.ACP.AuthMethod != "oauth2" || san.ACP.Endpoint != "" {
			t.Fatalf("unexpected sanitized ACP: %+v", san.ACP)
		}
		// Canonical equivalence & idempotency.
		canon := agentspec.Agent{
			Protocol: agentspec.ProtocolACP,
			Profiles: []agentspec.Profile{{Name: "p1"}},
			ACP: &agentspec.ACPSettings{
				Version:    agentspec.ACPVersion2,
				Transport:  agentspec.ACPTransportWS,
				AllowFS:    true,
				AuthMethod: "oauth2",
			},
		}
		canonRaw, err := MarshalAgent(canon)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(raw, canonRaw) {
			t.Fatalf("non-canonical bytes:\ngot:  %s\nwant: %s", raw, canonRaw)
		}
		if !SameAgent(san, SanitizeAgent(san)) {
			t.Fatal("SanitizeAgent is not idempotent")
		}
	}

	// All-zero ACPSettings normalizes to nil.
	zeroACP := SanitizeAgent(agentspec.Agent{
		Protocol: "acp",
		ACP:      &agentspec.ACPSettings{Version: "auto", Transport: "stdio", Endpoint: "http://127.0.0.1:9999/acp"},
	})
	if zeroACP.ACP != nil {
		t.Fatalf("all-zero ACPSettings should normalize to nil, got %+v", zeroACP.ACP)
	}
	// Non-ACP protocol drops any stray ACP struct.
	ptyWithACP := SanitizeAgent(agentspec.Agent{
		Protocol: "pty",
		Command:  []string{"claude"},
		ACP:      &agentspec.ACPSettings{Transport: "http", Endpoint: "http://127.0.0.1:9999/acp"},
	})
	if ptyWithACP.Protocol != "" || ptyWithACP.ACP != nil {
		t.Fatalf("PTY agent kept protocol/ACP: %+v", ptyWithACP)
	}

	// IsDefaultAgent must return false for ACP, omp-rpc, and endpoint-only built-ins.
	if IsDefaultAgent("claude", agentspec.Agent{Protocol: agentspec.ProtocolACP, Command: []string{"claude"}}) {
		t.Fatal("stdio ACP built-in must not count as default")
	}
	if IsDefaultAgent("omp", agentspec.Agent{Protocol: agentspec.ProtocolOMPRPC, Command: []string{"omp"}}) {
		t.Fatal("omp-rpc built-in must not count as default")
	}
	if IsDefaultAgent("claude", agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "http://127.0.0.1:8080/acp"},
	}) {
		t.Fatal("endpoint-only ACP built-in must not count as default")
	}
}

func TestReconcileSyncedAgentTruthTable(t *testing.T) {
	// 1. Unknown future protocol/transport/version fails safe and preserves local.
	localACP := agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "http://127.0.0.1:8080/acp"},
		Env:      map[string]string{"K": "V"},
	}
	for _, bad := range []agentspec.Agent{
		{Protocol: "future-proto-v9", Command: []string{"x"}},
		{Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{Transport: "grpc"}},
		{Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{Version: "v99"}},
	} {
		next, conflict := ReconcileSyncedAgent("bot", bad, localACP, true)
		if conflict == nil || conflict.Kind != ConflictUnsupportedProtocol || !conflict.KeptLocal() {
			t.Fatalf("bad synced %+v: conflict = %+v, want unsupported_protocol", bad, conflict)
		}
		if !SameAgent(next, localACP) {
			t.Fatalf("bad synced modified local: %+v", next)
		}
	}

	// 2. Local ACP is never downgraded to PTY (e.g. older peer or PTY peer).
	next, conflict := ReconcileSyncedAgent("bot", agentspec.Agent{Command: []string{"bot"}, Model: "m"}, localACP, true)
	if conflict == nil || conflict.Kind != ConflictProtocol || !conflict.KeptLocal() {
		t.Fatalf("ACP->PTY downgrade: conflict = %+v, want protocol", conflict)
	}
	if !SameAgent(next, localACP) {
		t.Fatalf("ACP->PTY modified local: %+v", next)
	}

	// 3. Untouched default built-in PTY adopts self-launchable omp-rpc / stdio ACP,
	//    but rejects command-less non-stdio ACP with missing_endpoint.
	defOMP := agentspec.Agent{Command: []string{"omp"}, Env: map[string]string{"LOCAL": "1"}}
	next, conflict = ReconcileSyncedAgent("omp", agentspec.Agent{Protocol: agentspec.ProtocolOMPRPC, Command: []string{"omp"}}, defOMP, true)
	if conflict != nil || next.Protocol != agentspec.ProtocolOMPRPC || next.Env["LOCAL"] != "1" {
		t.Fatalf("default omp -> omp-rpc: next=%+v conflict=%+v", next, conflict)
	}
	cmdlessHTTP := agentspec.Agent{Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP}}
	next, conflict = ReconcileSyncedAgent("claude", cmdlessHTTP, agentspec.Agent{}, false)
	if conflict == nil || conflict.Kind != ConflictMissingEndpoint || !conflict.KeptLocal() {
		t.Fatalf("!hadLocal builtin cmdless HTTP: conflict=%+v", conflict)
	}
	next, conflict = ReconcileSyncedAgent("claude", cmdlessHTTP, agentspec.Agent{Command: []string{"claude"}}, true)
	if conflict == nil || conflict.Kind != ConflictMissingEndpoint || !conflict.KeptLocal() {
		t.Fatalf("default builtin cmdless HTTP: conflict=%+v", conflict)
	}

	// 4. !hadLocal custom command-less non-stdio ACP adopts sanitized shape with empty endpoint.
	next, conflict = ReconcileSyncedAgent("custom-remote", agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		Model:    "gpt-5",
		ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "http://127.0.0.1:1/leak"},
	}, agentspec.Agent{}, false)
	if conflict != nil || !next.IsACP() || next.ACP == nil || next.ACP.Transport != agentspec.ACPTransportHTTP || next.ACP.Endpoint != "" || next.Model != "gpt-5" {
		t.Fatalf("!hadLocal custom cmdless HTTP: next=%+v conflict=%+v", next, conflict)
	}

	// 5. Same ACP transport restores local Env, profile Env, and local non-stdio Endpoint.
	localHTTP := agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		Model:    "old",
		Env:      map[string]string{"TOKEN": "local-tok"},
		Profiles: []agentspec.Profile{{Name: "fast", Env: map[string]string{"P": "local-p"}}},
		ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "http://127.0.0.1:4100/acp"},
	}
	syncedHTTP := agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		Model:    "new",
		Profiles: []agentspec.Profile{{Name: "fast", Model: "mini"}},
		ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Version: agentspec.ACPVersion2, AllowFS: true},
	}
	next, conflict = ReconcileSyncedAgent("custom-remote", syncedHTTP, localHTTP, true)
	if conflict != nil {
		t.Fatalf("same transport loopback HTTP: unexpected conflict %+v", conflict)
	}
	if next.Model != "new" || next.Env["TOKEN"] != "local-tok" || next.Profiles[0].Env["P"] != "local-p" ||
		next.ACP == nil || next.ACP.Endpoint != "http://127.0.0.1:4100/acp" || !next.ACP.AllowFS {
		t.Fatalf("same transport loopback HTTP result: %+v", next)
	}

	// 6. Non-local remote ACP clamps peer AllowFS / AllowTerminal false -> true upgrades,
	//    while applying non-capability updates and allowing true -> false downgrades.
	nonLocal := agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		Model:    "old",
		ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "https://remote.example/acp", AllowFS: false, AllowTerminal: false},
	}
	peerUpgrade := agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		Model:    "new",
		ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, AllowFS: true, AllowTerminal: true},
	}
	next, conflict = ReconcileSyncedAgent("remote-srv", peerUpgrade, nonLocal, true)
	if conflict == nil || conflict.Kind != ConflictRemoteCapabilityBlocked || conflict.KeptLocal() {
		t.Fatalf("non-local capability upgrade: conflict=%+v", conflict)
	}
	if next.Model != "new" || next.ACP == nil || next.ACP.Endpoint != "https://remote.example/acp" || next.ACP.AllowFS || next.ACP.AllowTerminal {
		t.Fatalf("non-local capability upgrade not clamped properly: %+v", next)
	}
	// true -> false downgrade on non-local remote ACP is allowed cleanly.
	nonLocalAllowed := nonLocal
	nonLocalAllowed.ACP = &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: "https://remote.example/acp", AllowFS: true, AllowTerminal: true}
	peerDowngrade := agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, AllowFS: false, AllowTerminal: false},
	}
	next, conflict = ReconcileSyncedAgent("remote-srv", peerDowngrade, nonLocalAllowed, true)
	if conflict != nil || next.ACP.AllowFS || next.ACP.AllowTerminal {
		t.Fatalf("non-local capability downgrade: next=%+v conflict=%+v", next, conflict)
	}

	// 7. Different ACP transport with localEndpoint keeps local + ConflictTransport.
	syncedWS := agentspec.Agent{Protocol: agentspec.ProtocolACP, ACP: &agentspec.ACPSettings{Transport: agentspec.ACPTransportWS}}
	next, conflict = ReconcileSyncedAgent("custom-remote", syncedWS, localHTTP, true)
	if conflict == nil || conflict.Kind != ConflictTransport || !conflict.KeptLocal() || !SameAgent(next, localHTTP) {
		t.Fatalf("different transport with endpoint: next=%+v conflict=%+v", next, conflict)
	}

	// 8. Launchable stdio ACP cannot be overwritten by command-less non-stdio synced register (P0-3).
	localStdio := agentspec.Agent{Protocol: agentspec.ProtocolACP, Command: []string{"my-acp"}}
	next, conflict = ReconcileSyncedAgent("my-acp", cmdlessHTTP, localStdio, true)
	if conflict == nil || conflict.Kind != ConflictMissingEndpoint || !conflict.KeptLocal() || !next.Launchable() {
		t.Fatalf("stdio -> cmdless HTTP: next=%+v conflict=%+v", next, conflict)
	}
	// Same transport hybrid (Command + empty Endpoint) cannot be destroyed by command-less register either.
	localHybridHTTP := agentspec.Agent{Protocol: agentspec.ProtocolACP, Command: []string{"my-acp"}, ACP: &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP}}
	next, conflict = ReconcileSyncedAgent("my-acp", cmdlessHTTP, localHybridHTTP, true)
	if conflict == nil || conflict.Kind != ConflictMissingEndpoint || !conflict.KeptLocal() || !next.Launchable() {
		t.Fatalf("hybrid HTTP -> cmdless HTTP: next=%+v conflict=%+v", next, conflict)
	}

	// 9. Unix synced register (with stripped empty Endpoint) reconciles cleanly against local unix endpoint.
	localUnix := agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportUnix, Endpoint: "/tmp/local-agent.sock"},
	}
	syncedUnix := agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		Model:    "unix-model",
		ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportUnix},
	}
	next, conflict = ReconcileSyncedAgent("unix-bot", syncedUnix, localUnix, true)
	if conflict != nil || next.Model != "unix-model" || next.ACP == nil || next.ACP.Endpoint != "/tmp/local-agent.sock" {
		t.Fatalf("unix reconcile failed: next=%+v conflict=%+v", next, conflict)
	}

	// 10. Tombstone handling: built-in ACP never downgraded; custom with endpoint preserved.
	next, keep, conflict := ReconcileDeletedAgent("claude", localACP, true)
	if !keep || conflict == nil || conflict.Kind != ConflictProtocol || !SameAgent(next, localACP) {
		t.Fatalf("builtin ACP tombstone: next=%+v keep=%v conflict=%+v", next, keep, conflict)
	}
	next, keep, conflict = ReconcileDeletedAgent("custom-remote", localHTTP, true)
	if !keep || conflict == nil || conflict.Kind != ConflictDeletedOnPeer || !SameAgent(next, localHTTP) {
		t.Fatalf("custom endpoint tombstone: next=%+v keep=%v conflict=%+v", next, keep, conflict)
	}
	_, keep, conflict = ReconcileDeletedAgent("custom-plain", agentspec.Agent{Command: []string{"plain"}}, true)
	if keep || conflict != nil {
		t.Fatalf("custom plain tombstone should delete cleanly: keep=%v conflict=%+v", keep, conflict)
	}
}

func TestValidInstructionFilenameAndMerge(t *testing.T) {
	valid := []string{
		"a.md",
		"0.md",
		"chat-tex.md",
		"korean_v1.2-rc.md",
		"_common.md",
		"_0.md",
		"_a.b-c_d.md",
	}
	for _, name := range valid {
		if !ValidInstructionFilename(name) {
			t.Errorf("ValidInstructionFilename(%q) = false, want true", name)
		}
	}
	invalid := []string{
		"",
		".md",
		"_.md",
		"__.md",
		"__double.md",
		"_-dash.md",
		"_.dot.md",
		"-dash.md",
		".hidden.md",
		"Upper.md",
		"_Upper.md",
		"../evil.md",
		"sub/file.md",
		`sub\file.md`,
		"noext",
		"file.txt",
		"space name.md",
		string(bytes.Repeat([]byte("a"), 65)) + ".md",
		"_" + string(bytes.Repeat([]byte("a"), 64)) + ".md",
	}
	for _, name := range invalid {
		if ValidInstructionFilename(name) {
			t.Errorf("ValidInstructionFilename(%q) = true, want false", name)
		}
	}
	// Exact 64-byte stem boundary (with and without leading underscore).
	if !ValidInstructionFilename(string(bytes.Repeat([]byte("a"), 64)) + ".md") {
		t.Error("expected 64-char stem to be valid")
	}
	if !ValidInstructionFilename("_" + string(bytes.Repeat([]byte("a"), 63)) + ".md") {
		t.Error("expected 64-char partial stem to be valid")
	}

	// Merge, digest, and invalid-key filtering for Instructions.
	now := int64(1_700_000_000_000)
	cA := crdt.NewClock("node-a", true)
	cB := crdt.NewClock("node-b", true)
	t1 := cA.Now(now)
	t2 := cB.Now(now + 10)

	a := &protocol.AgentSyncState{
		Instructions: map[string]*protocol.BytesReg{
			"chat-tex.md": {Value: []byte("enabled: false"), Clock: FromHLC(t1)},
			"_common.md":  {Value: []byte("shared"), Clock: FromHLC(t1)},
		},
	}
	b := &protocol.AgentSyncState{
		Instructions: map[string]*protocol.BytesReg{
			"chat-tex.md":  {Deleted: true, Clock: FromHLC(t2)},
			"../escape.md": {Value: []byte("bad"), Clock: FromHLC(t2)},
			"UpperCase.md": {Value: []byte("bad"), Clock: FromHLC(t2)},
			"korean.md":    {Value: []byte("ko"), Clock: FromHLC(t2)},
		},
	}
	if EmptyAgentConfig(a) || DigestAgentConfig(a) == nil {
		t.Fatal("state with Instructions must not be empty")
	}
	ab := proto.CloneOf(a)
	if !MergeAgentConfig(ab, b, crdt.NewClock("node-a", true), now+50) {
		t.Fatal("expected merge to report changed")
	}
	if !ab.GetInstructions()["chat-tex.md"].GetDeleted() {
		t.Fatal("expected newer tombstone for chat-tex.md to win")
	}
	if string(ab.GetInstructions()["korean.md"].GetValue()) != "ko" {
		t.Fatalf("korean.md = %q, want ko", string(ab.GetInstructions()["korean.md"].GetValue()))
	}
	if string(ab.GetInstructions()["_common.md"].GetValue()) != "shared" {
		t.Fatalf("_common.md = %q, want shared", string(ab.GetInstructions()["_common.md"].GetValue()))
	}
	if _, ok := ab.GetInstructions()["../escape.md"]; ok {
		t.Fatal("invalid path traversal instruction key must be ignored on merge")
	}
	if _, ok := ab.GetInstructions()["UpperCase.md"]; ok {
		t.Fatal("uppercase instruction key must be ignored on merge")
	}
}

func TestInstructionSyncLimitsOversizedAndTombstonePayloads(t *testing.T) {
	now := int64(1_700_000_000_000)
	clk := crdt.NewClock("node-a", true)
	t1 := FromHLC(clk.Now(now))
	t2 := FromHLC(clk.Now(now + 10))

	// 1. Oversized live instruction (>32 KiB) is rejected on merge and tombstones
	// have any stray payload discarded.
	dst := &protocol.AgentSyncState{}
	src := &protocol.AgentSyncState{
		Instructions: map[string]*protocol.BytesReg{
			"too-big.md": {Value: bytes.Repeat([]byte("x"), MaxInstructionFileBytes+1), Clock: t1},
			"max-ok.md":  {Value: bytes.Repeat([]byte("y"), MaxInstructionFileBytes), Clock: t1},
			"deleted.md": {Deleted: true, Value: []byte("stray tombstone bytes"), Clock: t1},
		},
	}
	if !MergeAgentConfig(dst, src, nil, now+50) {
		t.Fatal("expected merge changed")
	}
	if _, ok := dst.GetInstructions()["too-big.md"]; ok {
		t.Fatal("expected >32 KiB live instruction rejected during merge")
	}
	if len(dst.GetInstructions()["max-ok.md"].GetValue()) != MaxInstructionFileBytes {
		t.Fatalf("max-ok.md len = %d, want %d", len(dst.GetInstructions()["max-ok.md"].GetValue()), MaxInstructionFileBytes)
	}
	delReg := dst.GetInstructions()["deleted.md"]
	if delReg == nil || !delReg.GetDeleted() || len(delReg.GetValue()) != 0 {
		t.Fatalf("tombstone should have empty payload, got %+v", delReg)
	}

	// 2. SanitizeAgentConfig cleans loaded disk state (oversized live, tombstone
	// payload, invalid key, and >MaxSyncedInstructions count / >MaxSyncedInstructionsBytes).
	loaded := &protocol.AgentSyncState{
		Instructions: map[string]*protocol.BytesReg{
			"../bad.md":  {Value: []byte("x"), Clock: t1},
			"too-big.md": {Value: bytes.Repeat([]byte("x"), MaxInstructionFileBytes+5), Clock: t1},
			"tomb.md":    {Deleted: true, Value: []byte("junk"), Clock: t1},
		},
	}
	for i := range MaxSyncedInstructions + 5 {
		name := fmt.Sprintf("f%03d.md", i)
		loaded.Instructions[name] = &protocol.BytesReg{Value: []byte("ok"), Clock: t1}
	}
	if !SanitizeAgentConfig(loaded) {
		t.Fatal("expected SanitizeAgentConfig to report changes")
	}
	if _, ok := loaded.Instructions["../bad.md"]; ok {
		t.Fatal("expected invalid key removed by SanitizeAgentConfig")
	}
	if _, ok := loaded.Instructions["too-big.md"]; ok {
		t.Fatal("expected oversized live instruction removed by SanitizeAgentConfig")
	}
	if len(loaded.Instructions["tomb.md"].GetValue()) != 0 {
		t.Fatal("expected tombstone payload cleared by SanitizeAgentConfig")
	}
	liveCount := 0
	for _, r := range loaded.Instructions {
		if !r.GetDeleted() {
			liveCount++
		}
	}
	if liveCount != MaxSyncedInstructions {
		t.Fatalf("live instruction count after sanitize = %d, want %d", liveCount, MaxSyncedInstructions)
	}
	if SanitizeAgentConfig(loaded) {
		t.Fatal("expected SanitizeAgentConfig to be idempotent")
	}

	// 3. MergeAgentConfig enforces aggregate byte budget (MaxSyncedInstructionsBytes)
	// and remains idempotent and commutative at the budget cap.
	a := &protocol.AgentSyncState{Instructions: map[string]*protocol.BytesReg{}}
	b := &protocol.AgentSyncState{Instructions: map[string]*protocol.BytesReg{}}
	chunk := bytes.Repeat([]byte("a"), MaxInstructionFileBytes) // 32 KiB each; 32 files = 1 MiB
	for i := range 20 {
		a.Instructions[fmt.Sprintf("a%02d.md", i)] = &protocol.BytesReg{Value: chunk, Clock: t1}
		b.Instructions[fmt.Sprintf("b%02d.md", i)] = &protocol.BytesReg{Value: chunk, Clock: t2}
	}
	ab := &protocol.AgentSyncState{}
	MergeAgentConfig(ab, a, nil, now+50)
	MergeAgentConfig(ab, b, nil, now+50)
	ba := &protocol.AgentSyncState{}
	MergeAgentConfig(ba, b, nil, now+50)
	MergeAgentConfig(ba, a, nil, now+50)

	totalBytes := 0
	for _, r := range ab.GetInstructions() {
		if !r.GetDeleted() {
			totalBytes += len(r.GetValue())
		}
	}
	if totalBytes > MaxSyncedInstructionsBytes {
		t.Fatalf("merged live instruction bytes = %d, exceeds %d", totalBytes, MaxSyncedInstructionsBytes)
	}
	if !proto.Equal(ab, ba) {
		t.Fatal("budget-capped instruction merge must be commutative")
	}
	if MergeAgentConfig(ab, b, nil, now+50) {
		t.Fatal("budget-capped instruction merge must be idempotent")
	}
}

func FuzzValidInstructionFilename(f *testing.F) {
	for _, seed := range []string{
		"chat-tex.md", "_common.md", "a.md", "_.md", "../x.md", "a/b.md", `a\b.md`, "A.md", ".hidden.md",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, name string) {
		ok := ValidInstructionFilename(name)
		if !ok {
			return
		}
		if len(name) < 4 || name[len(name)-3:] != ".md" {
			t.Fatalf("accepted non-.md filename %q", name)
		}
		for i := range len(name) {
			c := name[i]
			if c == '/' || c == '\\' || c == 0 || (c >= 'A' && c <= 'Z') {
				t.Fatalf("accepted unsafe char %q in %q", c, name)
			}
		}
		if len(name)-3 > 64 {
			t.Fatalf("accepted >64-byte stem %q", name)
		}
	})
}

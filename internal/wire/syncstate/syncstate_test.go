package syncstate

import (
	"bytes"
	"encoding/json"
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
	if IsDefaultAgent("claude", agentspec.Agent{Command: []string{"claude"}, Claude: agentspec.ClaudeSettings{CommitSignature: true}}) {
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

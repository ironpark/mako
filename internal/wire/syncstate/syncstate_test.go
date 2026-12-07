package syncstate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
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

func TestHealPluginConfigPreservesRegistryAddRemoveOrder(t *testing.T) {
	const (
		now    = int64(1_700_000_000_000)
		future = now + 180_000
		self   = "node-a"
	)
	for trial := range 32 {
		readdedURL := fmt.Sprintf("https://reg.example/readded-%d", trial)
		removedURL := fmt.Sprintf("https://reg.example/removed-%d", trial)
		simultaneousURL := fmt.Sprintf("https://reg.example/same-%d", trial)
		nearOwn := crdt.HLC{WallTime: now + 10_000, Logical: 3, NodeID: self}
		peerFuture := crdt.HLC{WallTime: future + 50_000, Logical: 9, NodeID: "node-b"}

		st := &protocol.PluginConfigSyncState{
			Registries: map[string]*protocol.ElementMeta{
				// Removed at Logical 1, then re-added at Logical 2 (active before heal).
				readdedURL: {
					RemovedAt: FromHLC(crdt.HLC{WallTime: future, Logical: 1, NodeID: self}),
					AddedAt:   FromHLC(crdt.HLC{WallTime: future, Logical: 2, NodeID: self}),
				},
				// Added at Logical 3, then removed at Logical 4 (removed before heal).
				removedURL: {
					AddedAt:   FromHLC(crdt.HLC{WallTime: future, Logical: 3, NodeID: self}),
					RemovedAt: FromHLC(crdt.HLC{WallTime: future, Logical: 4, NodeID: self}),
				},
				// Added and removed with one stamp (active before heal).
				simultaneousURL: {
					AddedAt:   FromHLC(crdt.HLC{WallTime: future + 5, Logical: 0, NodeID: self}),
					RemovedAt: FromHLC(crdt.HLC{WallTime: future + 5, Logical: 0, NodeID: self}),
				},
			},
			NoDefaultRegistry: &protocol.BoolReg{
				Value: true,
				Clock: FromHLC(nearOwn),
			},
			Installs: map[string]*protocol.PluginInstallSyncEntry{
				"first":  {Installed: true, Registry: readdedURL, Key: "k1", Version: "1.0.0", Clock: FromHLC(crdt.HLC{WallTime: future + 1, Logical: 0, NodeID: self})},
				"second": {Installed: true, Registry: readdedURL, Key: "k1", Version: "2.0.0", Clock: FromHLC(crdt.HLC{WallTime: future + 2, Logical: 0, NodeID: self})},
				"peer":   {Installed: true, Registry: readdedURL, Key: "k2", Version: "1.0.0", Clock: FromHLC(peerFuture)},
			},
			Disabled: map[string]*protocol.BoolReg{
				"first": {Value: true, Clock: FromHLC(crdt.HLC{WallTime: future + 3, Logical: 0, NodeID: self})},
			},
			Settings: map[string]*protocol.BytesReg{
				SettingSyncKey("first", "", "theme"): {Value: []byte(`"dark"`), Clock: FromHLC(crdt.HLC{WallTime: future + 4, Logical: 0, NodeID: self})},
			},
		}

		// Advance the in-memory clock ahead of now to simulate a forward clock jump.
		clock := crdt.NewClock(self, false)
		clock.Anchor()
		_ = clock.Now(future + 10_000)

		if !HealPluginConfig(st, clock, now) {
			t.Fatal("expected HealPluginConfig to restamp quarantined entries")
		}
		if HealPluginConfig(st, clock, now) {
			t.Fatal("expected second HealPluginConfig call to be a no-op")
		}

		if !ElementLive(st.Registries[readdedURL], "plugin:reg:"+readdedURL) {
			t.Fatalf("trial %d: re-added registry flipped to deleted: %+v", trial, st.Registries[readdedURL])
		}
		if ElementLive(st.Registries[removedURL], "plugin:reg:"+removedURL) {
			t.Fatalf("trial %d: removed registry flipped to live: %+v", trial, st.Registries[removedURL])
		}
		if !ElementLive(st.Registries[simultaneousURL], "plugin:reg:"+simultaneousURL) {
			t.Fatalf("trial %d: equal-stamp registry flipped to deleted: %+v", trial, st.Registries[simultaneousURL])
		}
		if ToHLC(st.Registries[simultaneousURL].GetAddedAt()) != ToHLC(st.Registries[simultaneousURL].GetRemovedAt()) {
			t.Fatalf("trial %d: equal stamps diverged after heal: %+v", trial, st.Registries[simultaneousURL])
		}

		// Check causal order across all healed fields.
		chain := []crdt.HLC{
			ToHLC(st.NoDefaultRegistry.GetClock()),
			ToHLC(st.Registries[readdedURL].GetRemovedAt()),
			ToHLC(st.Registries[readdedURL].GetAddedAt()),
			ToHLC(st.Registries[removedURL].GetAddedAt()),
			ToHLC(st.Registries[removedURL].GetRemovedAt()),
			ToHLC(st.Installs["first"].GetClock()),
			ToHLC(st.Installs["second"].GetClock()),
			ToHLC(st.Disabled["first"].GetClock()),
			ToHLC(st.Settings[SettingSyncKey("first", "", "theme")].GetClock()),
			ToHLC(st.Registries[simultaneousURL].GetAddedAt()),
		}
		for i, h := range chain {
			if crdt.Quarantined(h, now) {
				t.Fatalf("trial %d: chain[%d] still quarantined: %+v", trial, i, h)
			}
			if i > 0 && !h.After(chain[i-1], "order") {
				t.Fatalf("trial %d: causal order broken at %d: %+v not after %+v", trial, i, h, chain[i-1])
			}
		}
		if got := ToHLC(st.Installs["peer"].GetClock()); got != peerFuture {
			t.Fatalf("trial %d: foreign peer stamp modified: got %+v, want %+v", trial, got, peerFuture)
		}
	}
}

func TestHealAgentConfigPreservesCausalOrderAcrossAllMaps(t *testing.T) {
	const (
		now    = int64(1_700_000_000_000)
		future = now + 240_000
		self   = "node-a"
	)
	for trial := range 32 {
		nearOwn := crdt.HLC{WallTime: now + 5_000, Logical: 2, NodeID: self}
		peerFuture := crdt.HLC{WallTime: future + 30_000, Logical: 1, NodeID: "node-b"}
		st := &protocol.AgentSyncState{
			Agents: map[string]*protocol.BytesReg{
				"near":  {Value: []byte(`{"command":["near"]}`), Clock: FromHLC(nearOwn)},
				"zeta":  {Value: []byte(`{"command":["zeta"]}`), Clock: FromHLC(crdt.HLC{WallTime: future, Logical: 1, NodeID: self})},
				"alpha": {Value: []byte(`{"command":["alpha"]}`), Clock: FromHLC(crdt.HLC{WallTime: future, Logical: 5, NodeID: self})},
				"peer":  {Value: []byte(`{"command":["peer"]}`), Clock: FromHLC(peerFuture)},
			},
			ContextServers: map[string]*protocol.BytesReg{
				"mcp1": {Value: []byte(`{}`), Clock: FromHLC(crdt.HLC{WallTime: future, Logical: 2, NodeID: self})},
			},
			Skills: map[string]*protocol.BytesReg{
				"mako": {Value: []byte("# skill"), Clock: FromHLC(crdt.HLC{WallTime: future, Logical: 3, NodeID: self})},
			},
			MetaPrompts: map[string]*protocol.BytesReg{
				"mp-early.md": {Value: []byte("early"), Clock: FromHLC(crdt.HLC{WallTime: future, Logical: 4, NodeID: self})},
				"mp-late.md":  {Value: []byte("late"), Clock: FromHLC(crdt.HLC{WallTime: future + 10, Logical: 0, NodeID: self})},
			},
		}

		clock := crdt.NewClock(self, false)
		if !HealAgentConfig(st, clock, now) {
			t.Fatal("expected HealAgentConfig to restamp quarantined entries")
		}
		if !clock.Anchored() {
			t.Fatal("expected HealAgentConfig to anchor clock")
		}
		chain := []crdt.HLC{
			ToHLC(st.Agents["near"].GetClock()),
			ToHLC(st.Agents["zeta"].GetClock()),
			ToHLC(st.ContextServers["mcp1"].GetClock()),
			ToHLC(st.Skills["mako"].GetClock()),
			ToHLC(st.MetaPrompts["mp-early.md"].GetClock()),
			ToHLC(st.Agents["alpha"].GetClock()),
			ToHLC(st.MetaPrompts["mp-late.md"].GetClock()),
		}
		for i, h := range chain {
			if crdt.Quarantined(h, now) {
				t.Fatalf("trial %d: chain[%d] still quarantined: %+v", trial, i, h)
			}
			if i > 0 && !h.After(chain[i-1], "order") {
				t.Fatalf("trial %d: causal order broken at %d: %+v not after %+v", trial, i, h, chain[i-1])
			}
		}
		if got := ToHLC(st.Agents["peer"].GetClock()); got != peerFuture {
			t.Fatalf("trial %d: peer stamp mutated: got %+v, want %+v", trial, got, peerFuture)
		}
	}
}

func TestEqualHLCTieBreakAndElementMetaKeyConsistency(t *testing.T) {
	const now = int64(1_700_000_000_000)
	same := FromHLC(crdt.HLC{WallTime: now, Logical: 7, NodeID: "node-a"})

	plugA := &protocol.PluginConfigSyncState{
		NoDefaultRegistry: &protocol.BoolReg{Value: false, Clock: same},
		Registries: map[string]*protocol.ElementMeta{
			"https://reg.example/tie": {AddedAt: same, Rank: "a", RankClock: same},
		},
		Installs: map[string]*protocol.PluginInstallSyncEntry{
			"p1": {Installed: true, Registry: "https://r1", Key: "k1", Version: "1.0.0", Clock: same},
			"p2": {Installed: false, Clock: same},
		},
		Disabled: map[string]*protocol.BoolReg{
			"p1": {Value: false, Clock: same},
		},
		Settings: map[string]*protocol.BytesReg{
			SettingSyncKey("p1", "", "mode"): {Value: []byte(`"alpha"`), Clock: same},
			SettingSyncKey("p1", "", "gone"): {Value: []byte(`"live"`), Deleted: false, Clock: same},
		},
	}
	plugB := &protocol.PluginConfigSyncState{
		NoDefaultRegistry: &protocol.BoolReg{Value: true, Clock: same},
		Registries: map[string]*protocol.ElementMeta{
			"https://reg.example/tie": {AddedAt: same, Rank: "b", RankClock: same},
		},
		Installs: map[string]*protocol.PluginInstallSyncEntry{
			"p1": {Installed: true, Registry: "https://r1", Key: "k1", Version: "1.1.0", Clock: same},
			"p2": {Installed: true, Registry: "https://r1", Key: "k1", Version: "1.0.0", Clock: same},
		},
		Disabled: map[string]*protocol.BoolReg{
			"p1": {Value: true, Clock: same},
		},
		Settings: map[string]*protocol.BytesReg{
			SettingSyncKey("p1", "", "mode"): {Value: []byte(`"beta"`), Clock: same},
			SettingSyncKey("p1", "", "gone"): {Deleted: true, Clock: same},
		},
	}

	abPlug := proto.CloneOf(plugA)
	MergePluginConfig(abPlug, plugB, crdt.NewClock("x", true), now+100)
	baPlug := proto.CloneOf(plugB)
	MergePluginConfig(baPlug, plugA, crdt.NewClock("y", true), now+100)
	if !proto.Equal(abPlug, baPlug) || !bytes.Equal(DigestPluginConfig(abPlug), DigestPluginConfig(baPlug)) {
		t.Fatalf("equal-HLC PluginConfigSyncState did not converge:\nab=%+v\nba=%+v", abPlug, baPlug)
	}
	if MergePluginConfig(abPlug, baPlug, nil, math.MaxInt64) {
		t.Fatal("merged equal-HLC PluginConfigSyncState was not idempotent")
	}

	agentA := &protocol.AgentSyncState{
		Agents:         map[string]*protocol.BytesReg{"claude": {Value: []byte(`{"model":"a"}`), Clock: same}},
		ContextServers: map[string]*protocol.BytesReg{"mcp": {Value: []byte(`{"a":1}`), Clock: same}},
		Skills:         map[string]*protocol.BytesReg{"mako": {Value: []byte("v1"), Clock: same}},
		MetaPrompts: map[string]*protocol.BytesReg{
			"review.md": {Value: []byte("prompt-a"), Clock: same},
			"gone.md":   {Value: []byte("alive"), Deleted: false, Clock: same},
		},
	}
	agentB := &protocol.AgentSyncState{
		Agents:         map[string]*protocol.BytesReg{"claude": {Value: []byte(`{"model":"b"}`), Clock: same}},
		ContextServers: map[string]*protocol.BytesReg{"mcp": {Value: []byte(`{"a":2}`), Clock: same}},
		Skills:         map[string]*protocol.BytesReg{"mako": {Value: []byte("v2"), Clock: same}},
		MetaPrompts: map[string]*protocol.BytesReg{
			"review.md": {Value: []byte("prompt-b"), Clock: same},
			"gone.md":   {Deleted: true, Clock: same},
		},
	}

	abAgent := proto.CloneOf(agentA)
	MergeAgentConfig(abAgent, agentB, crdt.NewClock("x", true), now+100)
	baAgent := proto.CloneOf(agentB)
	MergeAgentConfig(baAgent, agentA, crdt.NewClock("y", true), now+100)
	if !proto.Equal(abAgent, baAgent) || !bytes.Equal(DigestAgentConfig(abAgent), DigestAgentConfig(baAgent)) {
		t.Fatalf("equal-HLC AgentSyncState did not converge:\nab=%+v\nba=%+v", abAgent, baAgent)
	}
	if MergeAgentConfig(abAgent, baAgent, nil, math.MaxInt64) {
		t.Fatal("merged equal-HLC AgentSyncState was not idempotent")
	}

	// Check that ElementMeta merge and ElementLive share one tie-break key.
	// Two active replicas with equal concurrent stamps must stay active after merge.
	hA := FromHLC(crdt.HLC{WallTime: now, Logical: 1, NodeID: "node-a"})
	hB := FromHLC(crdt.HLC{WallTime: now, Logical: 1, NodeID: "node-b"})
	for i := range 64 {
		u := fmt.Sprintf("https://reg.example/%d", i)
		s1 := &protocol.PluginConfigSyncState{
			Registries: map[string]*protocol.ElementMeta{u: {AddedAt: hA, RemovedAt: hA}},
		}
		s2 := &protocol.PluginConfigSyncState{
			Registries: map[string]*protocol.ElementMeta{u: {AddedAt: hB, RemovedAt: hB}},
		}
		if !ElementLive(s1.Registries[u], "plugin:reg:"+u) || !ElementLive(s2.Registries[u], "plugin:reg:"+u) {
			t.Fatalf("precondition failed for %s: expected both replicas live", u)
		}
		m12 := proto.CloneOf(s1)
		MergePluginConfig(m12, s2, nil, math.MaxInt64)
		m21 := proto.CloneOf(s2)
		MergePluginConfig(m21, s1, nil, math.MaxInt64)
		if !proto.Equal(m12, m21) {
			t.Fatalf("ElementMeta merge not commutative for %s", u)
		}
		if !ElementLive(m12.Registries[u], "plugin:reg:"+u) {
			t.Fatalf("merging two live replicas flipped %s to deleted: %+v", u, m12.Registries[u])
		}
	}
}

func TestAnchoredPluginAndAgentConfig(t *testing.T) {
	const self = "node-self"
	countedSelf := FromHLC(crdt.HLC{Logical: 3, NodeID: self})
	countedPeer := FromHLC(crdt.HLC{Logical: 1, NodeID: "node-peer"})
	timedSelf := FromHLC(crdt.HLC{WallTime: 1000, Logical: 0, NodeID: self})

	if AnchoredPluginConfig(nil, self) || AnchoredPluginConfig(&protocol.PluginConfigSyncState{}, self) {
		t.Fatal("empty PluginConfigSyncState reported anchored")
	}
	unanchoredPlug := &protocol.PluginConfigSyncState{
		Registries:        map[string]*protocol.ElementMeta{"https://r": {AddedAt: countedSelf}},
		NoDefaultRegistry: &protocol.BoolReg{Value: true, Clock: countedSelf},
		Installs:          map[string]*protocol.PluginInstallSyncEntry{"p": {Installed: true, Clock: countedSelf}},
		Disabled:          map[string]*protocol.BoolReg{"p": {Value: true, Clock: countedSelf}},
		Settings:          map[string]*protocol.BytesReg{SettingSyncKey("p", "", "k"): {Value: []byte("1"), Clock: countedSelf}},
	}
	if AnchoredPluginConfig(unanchoredPlug, self) {
		t.Fatal("counted own stamps reported anchored on PluginConfigSyncState")
	}
	if !AnchoredPluginConfig(&protocol.PluginConfigSyncState{
		NoDefaultRegistry: &protocol.BoolReg{Value: true, Clock: timedSelf},
	}, self) {
		t.Fatal("timed own stamp did not report anchored on PluginConfigSyncState")
	}
	if !AnchoredPluginConfig(&protocol.PluginConfigSyncState{
		Registries: map[string]*protocol.ElementMeta{"https://r": {RemovedAt: countedPeer}},
	}, self) {
		t.Fatal("peer counted stamp did not report anchored on PluginConfigSyncState")
	}

	if AnchoredAgentConfig(nil, self) || AnchoredAgentConfig(&protocol.AgentSyncState{}, self) {
		t.Fatal("empty AgentSyncState reported anchored")
	}
	unanchoredAgent := &protocol.AgentSyncState{
		Agents:         map[string]*protocol.BytesReg{"claude": {Value: []byte("{}"), Clock: countedSelf}},
		ContextServers: map[string]*protocol.BytesReg{"m": {Value: []byte("{}"), Clock: countedSelf}},
		Skills:         map[string]*protocol.BytesReg{"mako": {Value: []byte("x"), Clock: countedSelf}},
		MetaPrompts:    map[string]*protocol.BytesReg{"review.md": {Value: []byte("x"), Clock: countedSelf}},
	}
	if AnchoredAgentConfig(unanchoredAgent, self) {
		t.Fatal("counted own stamps reported anchored on AgentSyncState")
	}
	if !AnchoredAgentConfig(&protocol.AgentSyncState{
		MetaPrompts: map[string]*protocol.BytesReg{"review.md": {Value: []byte("x"), Clock: timedSelf}},
	}, self) {
		t.Fatal("timed MetaPrompts stamp did not report anchored on AgentSyncState")
	}
	if !AnchoredAgentConfig(&protocol.AgentSyncState{
		MetaPrompts: map[string]*protocol.BytesReg{"review.md": {Value: []byte("x"), Clock: countedPeer}},
	}, self) {
		t.Fatal("peer MetaPrompts stamp did not report anchored on AgentSyncState")
	}
}

type byteCursor struct {
	data []byte
	pos  int
}

func (c *byteCursor) next() byte {
	if len(c.data) == 0 {
		return 0
	}
	b := c.data[c.pos%len(c.data)]
	c.pos++
	return b
}

func (c *byteCursor) hlc() *protocol.HLC {
	nodes := []string{"node-a", "node-b", "node-c"}
	wall := int64(c.next() % 4)
	logical := uint32(c.next()%3) + 1
	return FromHLC(crdt.HLC{
		WallTime: wall * 1000,
		Logical:  logical,
		NodeID:   nodes[int(c.next())%len(nodes)],
	})
}

func decodeFuzzPluginState(c *byteCursor, count int) *protocol.PluginConfigSyncState {
	st := &protocol.PluginConfigSyncState{}
	regURLs := []string{"https://reg.example/a", "https://reg.example/b"}
	plugIDs := []string{"kanban", "notes"}
	setKeys := []string{SettingSyncKey("kanban", "", "cols"), SettingSyncKey("notes", "proj", "font")}
	vals := [][]byte{nil, []byte(`"a"`), []byte(`"b"`)}
	ranks := []string{"", "a", "b"}
	versions := []string{"1.0.0", "1.1.0", "2.0.0"}

	for range count {
		switch c.next() % 5 {
		case 0:
			st.NoDefaultRegistry = &protocol.BoolReg{Value: c.next()%2 == 1, Clock: c.hlc()}
		case 1:
			if st.Registries == nil {
				st.Registries = map[string]*protocol.ElementMeta{}
			}
			u := regURLs[int(c.next())%len(regURLs)]
			m := &protocol.ElementMeta{}
			mode := c.next() % 4
			if mode != 1 {
				m.AddedAt = c.hlc()
			}
			if mode != 0 {
				if mode == 3 && m.AddedAt != nil {
					m.RemovedAt = proto.CloneOf(m.AddedAt)
				} else {
					m.RemovedAt = c.hlc()
				}
			}
			if c.next()%2 == 1 {
				m.Rank = ranks[int(c.next())%len(ranks)]
				m.RankClock = c.hlc()
			}
			st.Registries[u] = m
		case 2:
			if st.Installs == nil {
				st.Installs = map[string]*protocol.PluginInstallSyncEntry{}
			}
			id := plugIDs[int(c.next())%len(plugIDs)]
			inst := c.next()%2 == 1
			st.Installs[id] = &protocol.PluginInstallSyncEntry{
				Installed: inst,
				Registry:  regURLs[int(c.next())%len(regURLs)],
				Key:       fmt.Sprintf("k%d", c.next()%2),
				Version:   versions[int(c.next())%len(versions)],
				Clock:     c.hlc(),
			}
		case 3:
			if st.Disabled == nil {
				st.Disabled = map[string]*protocol.BoolReg{}
			}
			id := plugIDs[int(c.next())%len(plugIDs)]
			st.Disabled[id] = &protocol.BoolReg{Value: c.next()%2 == 1, Clock: c.hlc()}
		case 4:
			if st.Settings == nil {
				st.Settings = map[string]*protocol.BytesReg{}
			}
			k := setKeys[int(c.next())%len(setKeys)]
			st.Settings[k] = &protocol.BytesReg{
				Value:   bytes.Clone(vals[int(c.next())%len(vals)]),
				Deleted: c.next()%2 == 1,
				Clock:   c.hlc(),
			}
		}
	}
	return st
}

func decodeFuzzAgentState(c *byteCursor, count int) *protocol.AgentSyncState {
	st := &protocol.AgentSyncState{}
	agentNames := []string{"claude", "codex", "mybot"}
	mcpIDs := []string{"m1", "m2"}
	skillKeys := []string{"mako", "mako/cli/guide.md"}
	mpFiles := []string{"review.md", "commit.md"}
	vals := [][]byte{nil, []byte("alpha"), []byte("beta")}

	for range count {
		reg := &protocol.BytesReg{
			Value:   bytes.Clone(vals[int(c.next())%len(vals)]),
			Deleted: c.next()%2 == 1,
			Clock:   c.hlc(),
		}
		switch c.next() % 4 {
		case 0:
			if st.Agents == nil {
				st.Agents = map[string]*protocol.BytesReg{}
			}
			st.Agents[agentNames[int(c.next())%len(agentNames)]] = reg
		case 1:
			if st.ContextServers == nil {
				st.ContextServers = map[string]*protocol.BytesReg{}
			}
			st.ContextServers[mcpIDs[int(c.next())%len(mcpIDs)]] = reg
		case 2:
			if st.Skills == nil {
				st.Skills = map[string]*protocol.BytesReg{}
			}
			st.Skills[skillKeys[int(c.next())%len(skillKeys)]] = reg
		case 3:
			if st.MetaPrompts == nil {
				st.MetaPrompts = map[string]*protocol.BytesReg{}
			}
			st.MetaPrompts[mpFiles[int(c.next())%len(mpFiles)]] = reg
		}
	}
	return st
}

func FuzzMergePluginConfigLattice(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7})
	f.Add([]byte{1, 1, 1, 1, 1, 1, 1, 1, 2, 2, 2, 2})
	f.Add([]byte{4, 0, 0, 1, 4, 0, 0, 2, 3, 1, 0, 0})
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) == 0 {
			return
		}
		cur := &byteCursor{data: raw}
		a := decodeFuzzPluginState(cur, int(cur.next()%6)+1)
		b := decodeFuzzPluginState(cur, int(cur.next()%6)+1)
		c := decodeFuzzPluginState(cur, int(cur.next()%6)+1)

		merge := func(x, y *protocol.PluginConfigSyncState) *protocol.PluginConfigSyncState {
			dst := proto.CloneOf(x)
			srcBefore := proto.CloneOf(y)
			changed := MergePluginConfig(dst, y, nil, math.MaxInt64)
			if !proto.Equal(y, srcBefore) {
				t.Fatal("MergePluginConfig mutated src")
			}
			if changed == proto.Equal(x, dst) {
				t.Fatalf("MergePluginConfig changed=%v disagreed with proto.Equal:\nbefore=%+v\nafter=%+v", changed, x, dst)
			}
			return dst
		}

		ab, ba := merge(a, b), merge(b, a)
		if !proto.Equal(ab, ba) || !bytes.Equal(DigestPluginConfig(ab), DigestPluginConfig(ba)) {
			t.Fatalf("PluginConfigSyncState merge not commutative:\nab=%+v\nba=%+v", ab, ba)
		}
		abc1, abc2 := merge(ab, c), merge(a, merge(b, c))
		if !proto.Equal(abc1, abc2) || !bytes.Equal(DigestPluginConfig(abc1), DigestPluginConfig(abc2)) {
			t.Fatalf("PluginConfigSyncState merge not associative:\n(ab)c=%+v\na(bc)=%+v", abc1, abc2)
		}
		if MergePluginConfig(proto.CloneOf(a), a, nil, math.MaxInt64) {
			t.Fatal("PluginConfigSyncState self-merge reported changed=true")
		}
	})
}

func FuzzMergeAgentConfigLattice(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7})
	f.Add([]byte{3, 0, 0, 0, 3, 1, 0, 0, 3, 2, 0, 0})
	f.Add([]byte{0, 1, 0, 1, 0, 0, 3, 0, 0, 2, 0, 1, 0, 0, 3, 0, 0, 0, 0, 1, 0, 0, 3, 0})
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) == 0 {
			return
		}
		cur := &byteCursor{data: raw}
		a := decodeFuzzAgentState(cur, int(cur.next()%6)+1)
		b := decodeFuzzAgentState(cur, int(cur.next()%6)+1)
		c := decodeFuzzAgentState(cur, int(cur.next()%6)+1)

		merge := func(x, y *protocol.AgentSyncState) *protocol.AgentSyncState {
			dst := proto.CloneOf(x)
			srcBefore := proto.CloneOf(y)
			changed := MergeAgentConfig(dst, y, nil, math.MaxInt64)
			if !proto.Equal(y, srcBefore) {
				t.Fatal("MergeAgentConfig mutated src")
			}
			if changed == proto.Equal(x, dst) {
				t.Fatalf("MergeAgentConfig changed=%v disagreed with proto.Equal:\nbefore=%+v\nafter=%+v", changed, x, dst)
			}
			return dst
		}

		ab, ba := merge(a, b), merge(b, a)
		if !proto.Equal(ab, ba) || !bytes.Equal(DigestAgentConfig(ab), DigestAgentConfig(ba)) {
			t.Fatalf("AgentSyncState merge not commutative:\nab=%+v\nba=%+v", ab, ba)
		}
		abc1, abc2 := merge(ab, c), merge(a, merge(b, c))
		if !proto.Equal(abc1, abc2) || !bytes.Equal(DigestAgentConfig(abc1), DigestAgentConfig(abc2)) {
			t.Fatalf("AgentSyncState merge not associative:\n(ab)c=%+v\na(bc)=%+v", abc1, abc2)
		}
		if MergeAgentConfig(proto.CloneOf(a), a, nil, math.MaxInt64) {
			t.Fatal("AgentSyncState self-merge reported changed=true")
		}
	})
}

package daemon

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/plugin/pack"
	pluginregistry "github.com/ironpark/mako/internal/plugin/registry"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/syncstate"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/pkg/crdt"
)

// TestPluginConfigSyncAcrossMesh verifies end-to-end P2P sync of registries,
// store installs, non-secret settings, disabled flags, and removals across two
// mutually trusted daemons while keeping permissions and secrets node-local.
func TestPluginConfigSyncAcrossMesh(t *testing.T) {
	testRegistries = true
	t.Cleanup(func() { testRegistries = false })

	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	manifest := `id = "hello"
version = "1.0.0"
publisher = "test"
api = 2
entry = "main.js"
permissions = ["storage"]

[[contributes.block]]
id = "hi"
title = "Hello"

[contributes.settings.greeting]
type = "string"
label = "Greeting"

[contributes.settings.api_token]
type = "secret"
label = "API Token"
`
	data, pkg, err := pack.Build(map[string][]byte{
		"plugin.toml": []byte(manifest),
		"main.js":     []byte(`export default { activate(m) { m.blocks.register("hi", { state: {}, render: (s, ui) => ui.text("hi") }) } }`),
	}, priv)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	sum := sha256.Sum256(data)
	idx := &pluginregistry.Index{
		Format: pluginregistry.Format,
		Name:   "test",
		Plugins: []*pluginregistry.Entry{{
			ID:        "hello",
			Publisher: "test",
			Key:       pack.PublicKey(priv),
			Versions: []*pluginregistry.Version{{
				Version:     "1.0.0",
				API:         pkg.Manifest.API,
				URL:         srv.URL + "/hello.makoplugin",
				SHA256:      hex.EncodeToString(sum[:]),
				Size:        int64(len(data)),
				Permissions: []string{"storage"},
			}},
		}},
	}
	indexJSON, err := idx.Marshal(true)
	if err != nil {
		t.Fatal(err)
	}
	regURL := srv.URL + "/reg/mako-registry.json"
	mux.HandleFunc("/reg/mako-registry.json", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(indexJSON) })
	mux.HandleFunc("/hello.makoplugin", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) })

	a := meshDaemon(t, "a")
	b := meshDaemon(t, "b", p2pAddr(a))
	letIn(t, a, b)
	letIn(t, b, a)

	ca := dialDaemon(t, a)
	cb := dialDaemon(t, b)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Add registry and install plugin on node A.
	if _, err := ca.RegistryAction(ctx, &protocol.RegistryAction{Op: protocol.RegistryAdd, Url: regURL}); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.InstallPlugin(ctx, &protocol.InstallPlugin{Op: protocol.InstallOp, Id: "hello"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "hello loaded on A", func() bool {
		list, err := ca.Plugins(ctx)
		return err == nil && findPlugin(list.GetPlugins(), "hello") != nil
	})
	if _, err := ca.PluginAction(ctx, &protocol.PluginAction{PluginId: "hello", Op: protocol.PluginGrant}); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.PluginAction(ctx, &protocol.PluginAction{PluginId: "hello", Op: protocol.PluginSet, Key: "greeting", Value: "annyeong"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.PluginAction(ctx, &protocol.PluginAction{PluginId: "hello", Op: protocol.PluginSet, Key: "api_token", Value: "super-secret"}); err != nil {
		t.Fatal(err)
	}

	// Verify node B receives the registry, installs hello in Waiting state (grants NOT synced),
	// receives the non-secret setting, and does NOT receive the secret setting.
	waitForWithin(t, 15*time.Second, "hello installed with synced non-secret setting on B", func() bool {
		regs, err := cb.Registries(ctx)
		if err != nil || len(regs.GetRegistries()) != 1 {
			return false
		}
		list, err := cb.Plugins(ctx)
		if err != nil {
			return false
		}
		p := findPlugin(list.GetPlugins(), "hello")
		if p == nil || !p.GetInstalled() || p.GetState() != protocol.PluginWaiting {
			return false
		}
		var gotGreeting string
		var gotSecretSet bool
		for _, s := range p.GetSettings() {
			if s.GetKey() == "greeting" {
				gotGreeting = s.GetValue()
			}
			if s.GetKey() == "api_token" {
				gotSecretSet = s.GetSet()
			}
		}
		return gotGreeting == "annyeong" && !gotSecretSet
	})

	// Disable on A -> disabled on B.
	if _, err := ca.PluginAction(ctx, &protocol.PluginAction{PluginId: "hello", Op: protocol.PluginDisable}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "hello disabled on B", func() bool {
		list, err := cb.Plugins(ctx)
		if err != nil {
			return false
		}
		p := findPlugin(list.GetPlugins(), "hello")
		return p != nil && p.GetState() == protocol.PluginDisabled
	})

	// Enable on A -> returns to Waiting (still ungranted) on B.
	if _, err := ca.PluginAction(ctx, &protocol.PluginAction{PluginId: "hello", Op: protocol.PluginEnable}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "hello re-enabled on B", func() bool {
		list, err := cb.Plugins(ctx)
		if err != nil {
			return false
		}
		p := findPlugin(list.GetPlugins(), "hello")
		return p != nil && p.GetState() == protocol.PluginWaiting
	})

	// Remove on A -> removed on B.
	if _, err := ca.InstallPlugin(ctx, &protocol.InstallPlugin{Op: protocol.RemoveOp, Id: "hello"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "hello removed on B", func() bool {
		list, err := cb.Plugins(ctx)
		return err == nil && findPlugin(list.GetPlugins(), "hello") == nil
	})

	// Non-peer caller must be refused.
	env, err := protocol.Encode(protocol.TypeSyncPluginConfig, "1", &protocol.SyncPluginConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.dispatch(ctx, nil, env, false); err == nil || !strings.Contains(err.Error(), "mutually trusted peer") {
		t.Fatalf("non-peer sync call: got %v, want peer-only refusal", err)
	}
}

func writeConfigJSON(t *testing.T, path string, cfg *config.Config) {
	t.Helper()
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestAgentConfigSyncAcrossMesh verifies end-to-end P2P sync of agent
// definitions/profiles, MCP context servers, skill overrides, and prompt
// templates while strictly keeping node-local Env maps untouched.
func TestAgentConfigSyncAcrossMesh(t *testing.T) {
	a := meshDaemon(t, "a")
	b := meshDaemon(t, "b", p2pAddr(a))
	letIn(t, a, b)
	letIn(t, b, a)

	cfgPathA := filepath.Join(a.dir, "config.json")
	cfgPathB := filepath.Join(b.dir, "config.json")

	// Node B starts with node-local secrets in Env on claude, profile fast, and MCP server localmcp.
	cfgB := cloneConfig(b.config())
	cfgB.Agents["claude"] = agentspec.Agent{
		Command: []string{"claude"},
		Env:     map[string]string{"ANTHROPIC_API_KEY": "b-local-secret"},
		Profiles: []agentspec.Profile{
			{Name: "fast", Env: map[string]string{"PROFILE_SECRET": "b-profile-secret"}},
		},
	}
	cfgB.ContextServers = map[string]mcp.Server{
		"localmcp": {
			Command: &mcp.Command{Path: "npx", Env: map[string]string{"MCP_SECRET": "b-mcp-secret"}},
		},
	}
	writeConfigJSON(t, cfgPathB, cfgB)
	b.FollowAgents(cfgPathB)
	// Ensure Node A's subsequent edits carry strictly later timestamps than Node B's initial state.
	time.Sleep(5 * time.Millisecond)

	// Node A configures custom agent, claude profile, MCP server, skill override, and meta prompt.
	cfgA := cloneConfig(a.config())
	cfgA.Agents["claude"] = agentspec.Agent{
		Command: []string{"claude"},
		Args:    []string{"--verbose"},
		Yolo:    true,
		Env:     map[string]string{"ANTHROPIC_API_KEY": "a-secret-do-not-sync"},
		Profiles: []agentspec.Profile{
			{
				Name:        "fast",
				Description: "Quick model",
				Model:       "haiku",
				Env:         map[string]string{"PROFILE_SECRET": "a-profile-secret-do-not-sync"},
			},
		},
	}
	cfgA.Agents["mybot"] = agentspec.Agent{
		Command: []string{"mybot"},
		Args:    []string{"--run"},
	}
	on := true
	cfgA.ContextServers = map[string]mcp.Server{
		"localmcp": {
			Enabled: &on,
			Command: &mcp.Command{Path: "npx", Args: []string{"-y", "srv"}, Env: map[string]string{"MCP_SECRET": "a-mcp-secret-do-not-sync"}},
		},
	}
	writeConfigJSON(t, cfgPathA, cfgA)
	a.FollowAgents(cfgPathA)

	skillContent := "---\nname: mako\ndescription: Custom synced skill\n---\n# Synced skill body\n"
	skillPathA := filepath.Join(a.dir, "skills", "mako", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillPathA), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillPathA, []byte(skillContent), 0o644); err != nil {
		t.Fatal(err)
	}

	mpContent := "---\ndescription: Quick review\n---\nPlease review the diff.\n"
	mpPathA := filepath.Join(a.dir, "meta-prompts", "review.md")
	if err := os.MkdirAll(filepath.Dir(mpPathA), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mpPathA, []byte(mpContent), 0o644); err != nil {
		t.Fatal(err)
	}
	a.pokeStatus()

	// Wait for everything to converge on Node B.
	skillPathB := filepath.Join(b.dir, "skills", "mako", "SKILL.md")
	mpPathB := filepath.Join(b.dir, "meta-prompts", "review.md")

	deadline := time.Now().Add(15 * time.Second)
	for {
		fb := b.followed()
		cl, hasClaude := fb.agents["claude"]
		_, hasMybot := fb.agents["mybot"]
		srv, hasMCP := fb.servers["localmcp"]
		skData, skErr := os.ReadFile(skillPathB)
		mpData, mpErr := os.ReadFile(mpPathB)
		if hasClaude && cl.Yolo && slices.Equal(cl.Args, []string{"--verbose"}) &&
			hasMybot &&
			hasMCP && srv.Command != nil && slices.Equal(srv.Command.Args, []string{"-y", "srv"}) &&
			skErr == nil && string(skData) == skillContent &&
			mpErr == nil && string(mpData) == mpContent {
			break
		}
		if time.Now().After(deadline) {
			stA, digA := a.agentSync.snapshot()
			stB, digB := b.agentSync.snapshot()
			t.Fatalf("agent config, MCP server, skill, and meta prompt not synced to B:\n"+
				"claude=%+v mybot=%v mcp=%+v skErr=%v mpErr=%v\n"+
				"digA=%x digB=%x\nstA=%+v\nstB=%+v",
				cl, hasMybot, srv, skErr, mpErr, digA, digB, stA, stB)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Verify Node B's local Env secrets were preserved and Node A's secrets never leaked.
	fb := b.followed()
	cl := fb.agents["claude"]
	if cl.Env["ANTHROPIC_API_KEY"] != "b-local-secret" {
		t.Fatalf("claude local env = %+v, want b-local-secret", cl.Env)
	}
	prof, ok := cl.Profile("fast")
	if !ok || prof.Model != "haiku" || prof.Env["PROFILE_SECRET"] != "b-profile-secret" {
		t.Fatalf("claude fast profile = %+v", prof)
	}
	if fb.servers["localmcp"].Command.Env["MCP_SECRET"] != "b-mcp-secret" {
		t.Fatalf("localmcp local env = %+v, want b-mcp-secret", fb.servers["localmcp"].Command.Env)
	}

	// Deleting meta prompt on A propagates deletion to B.
	if err := os.Remove(mpPathA); err != nil {
		t.Fatal(err)
	}
	a.pokeStatus()
	waitFor(t, "deleted meta prompt removed on B", func() bool {
		_, err := os.Stat(mpPathB)
		return os.IsNotExist(err)
	})

	// Non-peer caller must be refused.
	env, err := protocol.Encode(protocol.TypeSyncAgentConfig, "1", &protocol.SyncAgentConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.dispatch(context.Background(), nil, env, false); err == nil || !strings.Contains(err.Error(), "mutually trusted peer") {
		t.Fatalf("non-peer sync call: got %v, want peer-only refusal", err)
	}
}

// TestSyncTogglesRespected verifies that turning off SyncPlugins or SyncAgents
// prevents replication even while Follow other nodes (Workspace.Sync) stays on.
func TestSyncTogglesRespected(t *testing.T) {
	testRegistries = true
	t.Cleanup(func() { testRegistries = false })

	off := false
	on := true
	a := meshDaemon(t, "a")
	b := meshDaemonWith(t, "b", func(c *config.Config) {
		c.Workspace.Sync = &on
		c.Workspace.SyncPlugins = &off
		c.Workspace.SyncAgents = &off
	}, p2pAddr(a))
	letIn(t, a, b)
	letIn(t, b, a)

	mpPathA := filepath.Join(a.dir, "meta-prompts", "only-a.md")
	if err := os.MkdirAll(filepath.Dir(mpPathA), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mpPathA, []byte("# only on a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.captureLocalAgentConfig()
	a.pokeStatus()

	// Wait until mesh nodes see each other, then verify B never synced only-a.md.
	waitFor(t, "b linked with a", func() bool {
		for _, n := range b.nodes() {
			if n.GetId() == a.config().NodeID && n.GetTrusted() && n.GetTrustsUs() {
				return true
			}
		}
		return false
	})
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(b.dir, "meta-prompts", "only-a.md")); !os.IsNotExist(err) {
		t.Fatalf("expected meta prompt not synced while SyncAgents=false, err=%v", err)
	}
}

// TestAgentSyncMetaPromptsMigrationAndRejection verifies that applySyncedMetaPrompts
// auto-upgrades incoming migratable legacy v1 CRDT entries to v2 and rejects
// unmigratable/invalid v1 entries so they never pollute ~/.mako/meta-prompts.
func TestAgentSyncMetaPromptsMigrationAndRejection(t *testing.T) {
	d := meshDaemon(t, "mp-sync-validate")

	migratableV1 := []byte("---\nargs:\n  - name: tone\n    type: choice\n    options: [kind, blunt]\n    default: kind\n---\nBe {{tone}}.\n")
	unmigratableV1 := []byte("```js run\nreturn 'early';\n```\nBody\n")
	validV2 := []byte("---\ndescription: Clean v2\n---\nHello {{agent}}.\n")

	clk := syncstate.FromHLC(crdt.NewClock("peer", true).Now(physNow()))
	st := &protocol.AgentSyncState{
		MetaPrompts: map[string]*protocol.BytesReg{
			"upgraded.md": {Value: migratableV1, Clock: clk},
			"rejected.md": {Value: unmigratableV1, Clock: clk},
			"clean.md":    {Value: validV2, Clock: clk},
		},
	}
	if _, changed := d.agentSync.merge(st); !changed {
		t.Fatal("expected merge to report changed")
	}
	d.applyAgentConfigSync()

	// 1. Clean v2 written verbatim.
	gotClean, err := os.ReadFile(filepath.Join(d.metaPromptsDir(), "clean.md"))
	if err != nil || string(gotClean) != string(validV2) {
		t.Fatalf("clean.md = %q, err=%v", string(gotClean), err)
	}
	// 2. Migratable v1 auto-upgraded to v2 (type: select).
	gotUpgraded, err := os.ReadFile(filepath.Join(d.metaPromptsDir(), "upgraded.md"))
	if err != nil || !strings.Contains(string(gotUpgraded), "type: select") {
		t.Fatalf("upgraded.md = %q, err=%v", string(gotUpgraded), err)
	}
	// 3. Unmigratable v1 rejected (never written to disk).
	if _, err := os.Stat(filepath.Join(d.metaPromptsDir(), "rejected.md")); !os.IsNotExist(err) {
		t.Fatalf("expected unmigratable rejected.md to be skipped, err=%v", err)
	}
}

func encodeLegacyTag4Template(t *testing.T, key string, reg *protocol.BytesReg) []byte {
	t.Helper()
	regBytes, err := proto.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	var entry []byte
	entry = protowire.AppendTag(entry, 1, protowire.BytesType)
	entry = protowire.AppendString(entry, key)
	entry = protowire.AppendTag(entry, 2, protowire.BytesType)
	entry = protowire.AppendBytes(entry, regBytes)

	var wire []byte
	wire = protowire.AppendTag(wire, 4, protowire.BytesType)
	wire = protowire.AppendBytes(wire, entry)
	return wire
}

// TestAgentConfigSyncMixedRevisionPeer verifies that a Revision >= RevisionMetaPrompts
// node syncing with a pre-79 peer (e.g. Revision 78) still syncs agents,
// context_servers, and skills cleanly in both directions while stripping
// MetaPrompts in both outbound (syncAgentConfigOnce) and inbound
// (handleSyncAgentConfig) exchanges, and resumes full MetaPrompts sync once the
// peer advertises Revision >= RevisionMetaPrompts.
func TestAgentConfigSyncMixedRevisionPeer(t *testing.T) {
	a := meshDaemon(t, "rev79")

	// Seed node A with an agent, an MCP server, a skill override, and a v2 meta prompt.
	cfgPathA := filepath.Join(a.dir, "config.json")
	cfgA := cloneConfig(a.config())
	cfgA.Agents["rev79bot"] = agentspec.Agent{Command: []string{"rev79bot"}, Args: []string{"--v2"}}
	on := true
	cfgA.ContextServers = map[string]mcp.Server{
		"rev79mcp": {Enabled: &on, Command: &mcp.Command{Path: "npx", Args: []string{"-y", "rev79"}}},
	}
	writeConfigJSON(t, cfgPathA, cfgA)
	a.FollowAgents(cfgPathA)

	skillA := "---\nname: mako\ndescription: Rev79 skill\n---\n# Rev79\n"
	skillPathA := filepath.Join(a.dir, "skills", "mako", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillPathA), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillPathA, []byte(skillA), 0o644); err != nil {
		t.Fatal(err)
	}
	mpA := "---\ndescription: Rev79 meta prompt\n---\nHello from rev 79.\n"
	mpPathA := filepath.Join(a.dir, "meta-prompts", "rev79-mp.md")
	if err := os.MkdirAll(filepath.Dir(mpPathA), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mpPathA, []byte(mpA), 0o644); err != nil {
		t.Fatal(err)
	}
	a.captureLocalAgentConfig()

	// Spin up a peer IVNP host simulating a Revision-78 peer.
	const peerNodeID = "legacy-node"
	hostCtx, cancelHost := context.WithCancel(context.Background())
	peerHost, err := p2p.New(hostCtx, p2p.Config{
		Dir:            t.TempDir(),
		Host:           "127.0.0.1",
		Port:           0,
		ExplicitListen: true,
		Node:           peerNodeID,
		Name:           "legacy",
		LANOnly:        true,
		NoNAT:          true,
		Log:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		cancelHost()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancelHost()
		_ = peerHost.Close()
	})

	// Mutual trust between node A and peerHost.
	if err := a.p2p.Keys().Add(peerHost.Key(), "legacy"); err != nil {
		t.Fatal(err)
	}
	a.p2p.Reconsider()
	if err := peerHost.Keys().Add(a.p2p.Key(), "rev79"); err != nil {
		t.Fatal(err)
	}
	peerHost.Reconsider()

	var (
		mu          sync.Mutex
		nextReply   *protocol.AgentSyncState
		capturedOut *protocol.AgentSyncState
	)
	peerHost.HandleStreams(func(s *p2p.Stream) {
		defer s.Close()
		stream := transport.NewPeerStream(s)
		env, err := stream.Recv()
		if err != nil || env.Type() != protocol.TypeHello {
			return
		}
		if err := stream.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{
			Node: &protocol.Node{Id: peerNodeID, Name: "legacy"},
		}); err != nil {
			return
		}
		reqEnv, err := stream.Recv()
		if err != nil || reqEnv.Type() != protocol.TypeSyncAgentConfig {
			return
		}
		req, err := protocol.Body[*protocol.SyncAgentConfig](reqEnv)
		if err != nil {
			return
		}
		mu.Lock()
		capturedOut = proto.CloneOf(req.GetState())
		reply := proto.CloneOf(nextReply)
		mu.Unlock()
		if reply == nil {
			reply = &protocol.AgentSyncState{}
		}
		_ = stream.Send(protocol.TypeAgentSyncState, reqEnv.GetId(), reply)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := peerHost.Ensure(ctx, a.peerID(), a.p2p.Addrs()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "mutual trust between rev79 and legacy peer", func() bool {
		p1, ok1 := a.p2p.Peer(peerHost.ID().String())
		p2, ok2 := peerHost.Peer(a.peerID())
		return ok1 && p1.Trusts && p1.TrustedBy && ok2 && p2.Trusts && p2.TrustedBy
	})

	advertiseRevision := func(rev int64) {
		t.Helper()
		rawState, err := proto.Marshal(&protocol.NodeState{
			Node: &protocol.Node{
				Id:         peerNodeID,
				Name:       "legacy",
				Revision:   rev,
				PeerId:     peerHost.ID().String(),
				Multiaddrs: peerHost.Addrs(),
			},
			// Match A's current digest so takeAgentSyncDigest does not trigger a
			// background sync racing with our explicit outbound/inbound calls.
			AgentSyncDigest: a.agentSyncDigest(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := peerHost.SendState(ctx, a.p2p.ID(), protocol.Compress(rawState)); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "rev79 learns peer revision", func() bool {
			n, err := a.node(peerNodeID)
			return err == nil && n.GetRevision() == rev
		})
	}

	// Advertise pre-79 revision (78).
	advertiseRevision(protocol.RevisionMetaPrompts - 1)

	peerClock := crdt.NewClock(peerNodeID, true)
	now := physNow() + 50
	legacyAgentRaw, err := syncstate.MarshalAgent(agentspec.Agent{Command: []string{"legacybot"}, Args: []string{"--old"}})
	if err != nil {
		t.Fatal(err)
	}
	legacyMCPRaw, err := syncstate.MarshalMCPServer(mcp.Server{Enabled: &on, Command: &mcp.Command{Path: "npx", Args: []string{"legacy"}}})
	if err != nil {
		t.Fatal(err)
	}
	legacySkill := "---\nname: mako\ndescription: Skill from rev78\n---\n# From rev78\n"

	// 1. Outbound syncAgentConfigOnce to a Revision-78 peer:
	//    - A must omit MetaPrompts when sending to the rev-78 peer.
	//    - A must merge agents, context_servers, and skills returned by the peer.
	//    - A must ignore both tag-5 MetaPrompts and legacy tag-4 template bytes from the peer.
	outReply := &protocol.AgentSyncState{
		Agents: map[string]*protocol.BytesReg{
			"legacybot": {Value: legacyAgentRaw, Clock: syncstate.FromHLC(peerClock.Now(now))},
		},
		ContextServers: map[string]*protocol.BytesReg{
			"legacymcp": {Value: legacyMCPRaw, Clock: syncstate.FromHLC(peerClock.Now(now + 1))},
		},
		Skills: map[string]*protocol.BytesReg{
			"mako": {Value: []byte(legacySkill), Clock: syncstate.FromHLC(peerClock.Now(now + 2))},
		},
		MetaPrompts: map[string]*protocol.BytesReg{
			"outbound-blocked.md": {Value: []byte("---\ndescription: Blocked\n---\nShould not merge.\n"), Clock: syncstate.FromHLC(peerClock.Now(now + 3))},
		},
	}
	outReply.ProtoReflect().SetUnknown(encodeLegacyTag4Template(t, "legacy-v1.md", &protocol.BytesReg{
		Value: []byte("```js run\nreturn 'v1';\n```\n"),
		Clock: syncstate.FromHLC(peerClock.Now(now + 4)),
	}))
	mu.Lock()
	nextReply = outReply
	capturedOut = nil
	mu.Unlock()

	if !a.syncAgentConfigOnce(peerNodeID) {
		t.Fatal("outbound syncAgentConfigOnce to rev-78 peer failed")
	}

	mu.Lock()
	sentOut := capturedOut
	mu.Unlock()
	if sentOut == nil {
		t.Fatal("legacy peer did not receive outbound SyncAgentConfig")
	}
	if _, ok := sentOut.GetAgents()["rev79bot"]; !ok {
		t.Fatalf("outbound Agents missing rev79bot: %+v", sentOut.GetAgents())
	}
	if _, ok := sentOut.GetContextServers()["rev79mcp"]; !ok {
		t.Fatalf("outbound ContextServers missing rev79mcp: %+v", sentOut.GetContextServers())
	}
	if _, ok := sentOut.GetSkills()["mako"]; !ok {
		t.Fatalf("outbound Skills missing mako: %+v", sentOut.GetSkills())
	}
	if len(sentOut.GetMetaPrompts()) != 0 {
		t.Fatalf("outbound MetaPrompts pushed to rev-78 peer: %+v", sentOut.GetMetaPrompts())
	}

	fb := a.followed()
	if _, ok := fb.agents["legacybot"]; !ok {
		t.Fatalf("rev79 did not apply legacybot from outbound sync: %+v", fb.agents)
	}
	if _, ok := fb.servers["legacymcp"]; !ok {
		t.Fatalf("rev79 did not apply legacymcp from outbound sync: %+v", fb.servers)
	}
	if skData, err := os.ReadFile(skillPathA); err != nil || string(skData) != legacySkill {
		t.Fatalf("rev79 skill = %q, err=%v, want %q", string(skData), err, legacySkill)
	}
	if stA, _ := a.agentSync.snapshot(); stA.GetMetaPrompts()["outbound-blocked.md"] != nil || stA.GetMetaPrompts()["legacy-v1.md"] != nil {
		t.Fatalf("rev79 merged MetaPrompts from rev-78 peer: %+v", stA.GetMetaPrompts())
	}
	if _, err := os.Stat(filepath.Join(a.metaPromptsDir(), "outbound-blocked.md")); !os.IsNotExist(err) {
		t.Fatalf("outbound-blocked.md should not exist on disk, err=%v", err)
	}

	// 2. Inbound handleSyncAgentConfig from a Revision-78 peer:
	//    - A must merge agents, context_servers, and skills sent by the peer.
	//    - A must ignore incoming MetaPrompts and legacy tag-4 bytes.
	//    - A must strip MetaPrompts from its reply.
	inboundAgentRaw, err := syncstate.MarshalAgent(agentspec.Agent{Command: []string{"inboundbot"}})
	if err != nil {
		t.Fatal(err)
	}
	inboundMCPRaw, err := syncstate.MarshalMCPServer(mcp.Server{Enabled: &on, Command: &mcp.Command{Path: "npx", Args: []string{"inbound"}}})
	if err != nil {
		t.Fatal(err)
	}
	inboundSkill := "---\nname: mako\ndescription: Inbound skill from rev78\n---\n# Inbound rev78\n"
	inboundReq := &protocol.AgentSyncState{
		Agents: map[string]*protocol.BytesReg{
			"inboundbot": {Value: inboundAgentRaw, Clock: syncstate.FromHLC(peerClock.Now(now + 10))},
		},
		ContextServers: map[string]*protocol.BytesReg{
			"inboundmcp": {Value: inboundMCPRaw, Clock: syncstate.FromHLC(peerClock.Now(now + 11))},
		},
		Skills: map[string]*protocol.BytesReg{
			"mako": {Value: []byte(inboundSkill), Clock: syncstate.FromHLC(peerClock.Now(now + 12))},
		},
		MetaPrompts: map[string]*protocol.BytesReg{
			"inbound-blocked.md": {Value: []byte("---\ndescription: Blocked inbound\n---\nNo.\n"), Clock: syncstate.FromHLC(peerClock.Now(now + 13))},
		},
	}
	inboundReq.ProtoReflect().SetUnknown(encodeLegacyTag4Template(t, "legacy-inbound-v1.md", &protocol.BytesReg{
		Value: []byte("legacy inbound v1"),
		Clock: syncstate.FromHLC(peerClock.Now(now + 14)),
	}))

	callInbound := func(state *protocol.AgentSyncState) *protocol.AgentSyncState {
		t.Helper()
		s, err := peerHost.Open(ctx, a.peerID(), a.p2p.Addrs())
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		stream := transport.NewPeerStream(s)
		if err := stream.Hail(&protocol.Hello{Name: "legacy", Version: "0.0.0"}); err != nil {
			t.Fatal(err)
		}
		reply, err := transport.Ask[*protocol.AgentSyncState](ctx, stream, protocol.TypeSyncAgentConfig, &protocol.SyncAgentConfig{State: state})
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}

	inReply := callInbound(inboundReq)
	if _, ok := inReply.GetAgents()["rev79bot"]; !ok {
		t.Fatalf("inbound reply missing rev79bot: %+v", inReply.GetAgents())
	}
	if _, ok := inReply.GetAgents()["inboundbot"]; !ok {
		t.Fatalf("inbound reply missing inboundbot: %+v", inReply.GetAgents())
	}
	if _, ok := inReply.GetContextServers()["inboundmcp"]; !ok {
		t.Fatalf("inbound reply missing inboundmcp: %+v", inReply.GetContextServers())
	}
	if len(inReply.GetMetaPrompts()) != 0 {
		t.Fatalf("inbound reply leaked MetaPrompts to rev-78 peer: %+v", inReply.GetMetaPrompts())
	}

	fb = a.followed()
	if _, ok := fb.agents["inboundbot"]; !ok {
		t.Fatalf("rev79 did not apply inboundbot: %+v", fb.agents)
	}
	if _, ok := fb.servers["inboundmcp"]; !ok {
		t.Fatalf("rev79 did not apply inboundmcp: %+v", fb.servers)
	}
	if skData, err := os.ReadFile(skillPathA); err != nil || string(skData) != inboundSkill {
		t.Fatalf("rev79 skill after inbound = %q, err=%v, want %q", string(skData), err, inboundSkill)
	}
	if stA, _ := a.agentSync.snapshot(); stA.GetMetaPrompts()["inbound-blocked.md"] != nil || stA.GetMetaPrompts()["legacy-inbound-v1.md"] != nil {
		t.Fatalf("rev79 merged inbound MetaPrompts from rev-78 peer: %+v", stA.GetMetaPrompts())
	}
	if _, err := os.Stat(filepath.Join(a.metaPromptsDir(), "inbound-blocked.md")); !os.IsNotExist(err) {
		t.Fatalf("inbound-blocked.md should not exist on disk, err=%v", err)
	}

	// 3. Upgrade peer to RevisionMetaPrompts (79): MetaPrompts now sync cleanly
	//    in both inbound and outbound exchanges.
	advertiseRevision(protocol.RevisionMetaPrompts)

	v2PeerMP := "---\ndescription: Peer v2\n---\nSynced at rev 79.\n"
	v2Reply := callInbound(&protocol.AgentSyncState{
		MetaPrompts: map[string]*protocol.BytesReg{
			"peer-v2.md": {Value: []byte(v2PeerMP), Clock: syncstate.FromHLC(peerClock.Now(now + 20))},
		},
	})
	if reg := v2Reply.GetMetaPrompts()["rev79-mp.md"]; reg == nil || string(reg.GetValue()) != mpA {
		t.Fatalf("rev-79 inbound reply missing rev79-mp.md: %+v", v2Reply.GetMetaPrompts())
	}
	if got, err := os.ReadFile(filepath.Join(a.metaPromptsDir(), "peer-v2.md")); err != nil || string(got) != v2PeerMP {
		t.Fatalf("peer-v2.md = %q, err=%v, want %q", string(got), err, v2PeerMP)
	}

	mu.Lock()
	nextReply = &protocol.AgentSyncState{}
	capturedOut = nil
	mu.Unlock()
	if !a.syncAgentConfigOnce(peerNodeID) {
		t.Fatal("outbound syncAgentConfigOnce to rev-79 peer failed")
	}
	mu.Lock()
	sentV2Out := capturedOut
	mu.Unlock()
	if sentV2Out.GetMetaPrompts()["rev79-mp.md"] == nil || sentV2Out.GetMetaPrompts()["peer-v2.md"] == nil {
		t.Fatalf("rev-79 outbound sync missing MetaPrompts: %+v", sentV2Out.GetMetaPrompts())
	}
}

type capturingLogHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *capturingLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *capturingLogHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, r.Clone())
	h.mu.Unlock()
	return nil
}
func (h *capturingLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *capturingLogHandler) WithGroup(string) slog.Handler      { return h }

// TestAgentConfigSyncLoadPurgesLegacyTag4 verifies that loading an agent-sync.pb
// containing legacy tag-4 ("templates") wire bytes ignores and purges tag 4
// from disk, does not skew DigestAgentConfig, does not populate MetaPrompts,
// and does not emit rejected meta prompt warnings during apply.
func TestAgentConfigSyncLoadPurgesLegacyTag4(t *testing.T) {
	logs := &capturingLogHandler{}
	cfg := config.Default()
	cfg.Name = "legacy-load"
	d := New(cfg, slog.New(logs))
	d.dir = t.TempDir()

	clk := syncstate.FromHLC(crdt.NewClock("old-node", true).Now(physNow()))
	savedAgentRaw, err := syncstate.MarshalAgent(agentspec.Agent{Command: []string{"savedbot"}})
	if err != nil {
		t.Fatal(err)
	}
	cleanState := &protocol.AgentSyncState{
		Agents: map[string]*protocol.BytesReg{
			"savedbot": {Value: savedAgentRaw, Clock: clk},
		},
	}
	cleanBytes, err := proto.Marshal(cleanState)
	if err != nil {
		t.Fatal(err)
	}
	legacyTag4 := encodeLegacyTag4Template(t, "old-v1.md", &protocol.BytesReg{
		Value: []byte("```js run\nreturn 'unmigratable';\n```\nBody\n"),
		Clock: clk,
	})
	pbPath := filepath.Join(d.dir, "agent-sync.pb")
	if err := os.WriteFile(pbPath, append(cleanBytes, legacyTag4...), 0o600); err != nil {
		t.Fatal(err)
	}

	d.agentSync.load(d.dir, cfg.NodeID)

	st, dig := d.agentSync.snapshot()
	if st.GetAgents()["savedbot"] == nil {
		t.Fatalf("savedbot missing after load: %+v", st.GetAgents())
	}
	if len(st.GetMetaPrompts()) != 0 {
		t.Fatalf("legacy tag-4 populated MetaPrompts: %+v", st.GetMetaPrompts())
	}
	if len(st.ProtoReflect().GetUnknown()) != 0 {
		t.Fatalf("unknown fields not cleared after load: %x", st.ProtoReflect().GetUnknown())
	}
	wantDig := syncstate.DigestAgentConfig(cleanState)
	if !bytes.Equal(dig, wantDig) {
		t.Fatalf("digest = %x, want clean digest %x", dig, wantDig)
	}

	// Verify agent-sync.pb on disk was rewritten without legacy tag-4 bytes.
	diskData, err := os.ReadFile(pbPath)
	if err != nil {
		t.Fatal(err)
	}
	var reloaded protocol.AgentSyncState
	if err := proto.Unmarshal(diskData, &reloaded); err != nil {
		t.Fatal(err)
	}
	if len(reloaded.ProtoReflect().GetUnknown()) != 0 {
		t.Fatalf("legacy tag-4 bytes still present on disk: %x", reloaded.ProtoReflect().GetUnknown())
	}
	if reloaded.GetAgents()["savedbot"] == nil {
		t.Fatalf("savedbot lost from rewritten agent-sync.pb: %+v", reloaded.GetAgents())
	}

	// Apply synced config and ensure no rejected meta prompt warnings are logged.
	d.applyAgentConfigSync()
	if _, ok := d.followed().agents["savedbot"]; !ok {
		t.Fatalf("savedbot not applied after load: %+v", d.followed().agents)
	}
	if _, err := os.Stat(filepath.Join(d.metaPromptsDir(), "old-v1.md")); !os.IsNotExist(err) {
		t.Fatalf("legacy old-v1.md should not be written to meta-prompts, err=%v", err)
	}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	for _, r := range logs.records {
		if strings.Contains(r.Message, "synced meta prompt rejected") {
			t.Fatalf("unexpected rejected meta prompt log after loading legacy tag-4: %q", r.Message)
		}
	}
}

// TestFreshUnjoinedNodeYieldsToExistingMeshConfig checks unjoined HLC anchoring.
// An unjoined node stamps pre-join config at WallTime 0 across restarts.
// When paired, it yields overlapping keys to existing mesh config and keeps unique keys.
// Post-join edits anchor the clock and replicate with timed stamps.
func TestFreshUnjoinedNodeYieldsToExistingMeshConfig(t *testing.T) {
	testRegistries = true
	t.Cleanup(func() { testRegistries = false })

	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	manifest := `id = "hello"
version = "1.0.0"
publisher = "test"
api = 2
entry = "main.js"
permissions = ["storage"]

[[contributes.block]]
id = "hi"
title = "Hello"

[contributes.settings.greeting]
type = "string"
label = "Greeting"
`
	pkgBytes, pkg, err := pack.Build(map[string][]byte{
		"plugin.toml": []byte(manifest),
		"main.js":     []byte(`export default { activate(m) { m.blocks.register("hi", { state: {}, render: (s, ui) => ui.text("hi") }) } }`),
	}, priv)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	sum := sha256.Sum256(pkgBytes)
	idx := &pluginregistry.Index{
		Format: pluginregistry.Format,
		Name:   "mesh-reg",
		Plugins: []*pluginregistry.Entry{{
			ID:        "hello",
			Publisher: "test",
			Key:       pack.PublicKey(priv),
			Versions: []*pluginregistry.Version{{
				Version:     "1.0.0",
				API:         pkg.Manifest.API,
				URL:         srv.URL + "/hello.makoplugin",
				SHA256:      hex.EncodeToString(sum[:]),
				Size:        int64(len(pkgBytes)),
				Permissions: []string{"storage"},
			}},
		}},
	}
	indexJSON, err := idx.Marshal(true)
	if err != nil {
		t.Fatal(err)
	}
	emptyIdxJSON, err := (&pluginregistry.Index{Format: pluginregistry.Format, Name: "fresh-reg"}).Marshal(true)
	if err != nil {
		t.Fatal(err)
	}
	mux.HandleFunc("/mesh/mako-registry.json", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(indexJSON) })
	mux.HandleFunc("/fresh/mako-registry.json", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(emptyIdxJSON) })
	mux.HandleFunc("/hello.makoplugin", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(pkgBytes) })
	meshRegURL := srv.URL + "/mesh/mako-registry.json"
	freshRegURL := srv.URL + "/fresh/mako-registry.json"

	// Start a two-node mesh (m1 and m2) with timed config stamps.
	m1 := meshDaemon(t, "mesh-1")
	m2 := meshDaemon(t, "mesh-2", p2pAddr(m1))
	letIn(t, m1, m2)
	letIn(t, m2, m1)
	waitFor(t, "m1 and m2 mutually trusted", func() bool {
		return trustedBy(m1, m2) && trustedBy(m2, m1)
	})

	cfgPathM1 := filepath.Join(m1.dir, "config.json")
	cfgM1 := cloneConfig(m1.config())
	cfgM1.Agents["claude"] = agentspec.Agent{
		Command: []string{"claude"},
		Model:   "claude-opus-4-6",
	}
	on := true
	cfgM1.ContextServers = map[string]mcp.Server{
		"sharedmcp": {Enabled: &on, Command: &mcp.Command{Path: "npx", Args: []string{"-y", "mesh-mcp"}}},
	}
	writeConfigJSON(t, cfgPathM1, cfgM1)
	m1.FollowAgents(cfgPathM1)

	meshMP := "---\ndescription: Mesh review\n---\nEstablished mesh prompt.\n"
	mpDirM1 := filepath.Join(m1.dir, "meta-prompts")
	if err := os.MkdirAll(mpDirM1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mpDirM1, "review.md"), []byte(meshMP), 0o644); err != nil {
		t.Fatal(err)
	}
	m1.captureLocalAgentConfig()

	cm1 := dialDaemon(t, m1)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := cm1.RegistryAction(ctx, &protocol.RegistryAction{Op: protocol.RegistryAdd, Url: meshRegURL}); err != nil {
		t.Fatal(err)
	}
	if _, err := cm1.InstallPlugin(ctx, &protocol.InstallPlugin{Op: protocol.InstallOp, Id: "hello"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "hello loaded on m1", func() bool {
		list, err := cm1.Plugins(ctx)
		return err == nil && findPlugin(list.GetPlugins(), "hello") != nil
	})
	if _, err := cm1.PluginAction(ctx, &protocol.PluginAction{PluginId: "hello", Op: protocol.PluginSet, Key: "greeting", Value: "from-mesh"}); err != nil {
		t.Fatal(err)
	}

	waitFor(t, "m2 converged with m1 before fresh node exists", func() bool {
		data, err := os.ReadFile(filepath.Join(m2.dir, "meta-prompts", "review.md"))
		return err == nil && string(data) == meshMP
	})

	// Start a fresh unjoined node at a later wall-clock time.
	time.Sleep(15 * time.Millisecond)
	fresh := meshDaemon(t, "fresh")
	cfresh := dialDaemon(t, fresh)

	cfgPathFresh := filepath.Join(fresh.dir, "config.json")
	cfgFresh := cloneConfig(fresh.config())
	cfgFresh.Agents["claude"] = agentspec.Agent{
		Command: []string{"claude"},
		Model:   "fresh-default-haiku",
	}
	cfgFresh.ContextServers = map[string]mcp.Server{
		"sharedmcp": {Enabled: &on, Command: &mcp.Command{Path: "npx", Args: []string{"-y", "fresh-mcp"}}},
	}
	writeConfigJSON(t, cfgPathFresh, cfgFresh)
	fresh.FollowAgents(cfgPathFresh)

	freshMPDir := filepath.Join(fresh.dir, "meta-prompts")
	if err := os.MkdirAll(freshMPDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(freshMPDir, "review.md"), []byte("---\ndescription: Fresh default\n---\nFresh local prompt.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	freshOnlyMP := "---\ndescription: Unique to fresh\n---\nKeep me.\n"
	if err := os.WriteFile(filepath.Join(freshMPDir, "fresh-only.md"), []byte(freshOnlyMP), 0o644); err != nil {
		t.Fatal(err)
	}
	fresh.captureLocalAgentConfig()

	// Write an overlapping plugin setting and a unique registry while unjoined.
	if _, err := cfresh.RegistryAction(ctx, &protocol.RegistryAction{Op: protocol.RegistryAdd, Url: meshRegURL}); err != nil {
		t.Fatal(err)
	}
	if _, err := cfresh.RegistryAction(ctx, &protocol.RegistryAction{Op: protocol.RegistryAdd, Url: freshRegURL}); err != nil {
		t.Fatal(err)
	}
	if _, err := cfresh.InstallPlugin(ctx, &protocol.InstallPlugin{Op: protocol.InstallOp, Id: "hello"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "hello loaded on fresh", func() bool {
		list, err := cfresh.Plugins(ctx)
		return err == nil && findPlugin(list.GetPlugins(), "hello") != nil
	})
	if _, err := cfresh.PluginAction(ctx, &protocol.PluginAction{PluginId: "hello", Op: protocol.PluginSet, Key: "greeting", Value: "from-fresh-default"}); err != nil {
		t.Fatal(err)
	}
	fresh.captureLocalPluginConfig()

	// Check that pre-join stamps keep WallTime 0 across reload.
	agentSnap, _ := fresh.agentSync.snapshot()
	if got := agentSnap.GetAgents()["claude"].GetClock().GetWallTime(); got != 0 {
		t.Fatalf("unjoined fresh agent WallTime = %d, want 0", got)
	}
	if got := agentSnap.GetMetaPrompts()["review.md"].GetClock().GetWallTime(); got != 0 {
		t.Fatalf("unjoined fresh meta prompt WallTime = %d, want 0", got)
	}
	pluginSnap, _ := fresh.pluginConfigSync.snapshot()
	settingKey := syncstate.SettingSyncKey("hello", "", "greeting")
	if got := pluginSnap.GetSettings()[settingKey].GetClock().GetWallTime(); got != 0 {
		t.Fatalf("unjoined fresh plugin setting WallTime = %d, want 0", got)
	}

	var reloadedAgent agentConfigSync
	reloadedAgent.load(fresh.dir, fresh.config().NodeID)
	if reloadedAgent.clock.Anchored() {
		t.Fatal("reloaded unjoined agentConfigSync should remain unanchored")
	}
	var reloadedPlugin pluginConfigSync
	reloadedPlugin.load(fresh.dir, fresh.config().NodeID)
	if reloadedPlugin.clock.Anchored() {
		t.Fatal("reloaded unjoined pluginConfigSync should remain unanchored")
	}

	// Pair fresh with m1.
	letIn(t, fresh, m1)
	letIn(t, m1, fresh)
	if err := fresh.p2p.Ensure(ctx, m1.peerID(), m1.p2p.Addrs()); err != nil {
		t.Fatal(err)
	}
	fresh.pokeStatus()
	m1.pokeStatus()

	// Mesh config on m1 wins on overlapping keys. Unique entries from fresh remain.
	waitForWithin(t, 15*time.Second, "fresh adopts established mesh config and keeps unique entries", func() bool {
		ff := fresh.followed()
		cl := ff.agents["claude"]
		srv := ff.servers["sharedmcp"]
		mpReview, err1 := os.ReadFile(filepath.Join(freshMPDir, "review.md"))
		mpUniqueOnM1, err2 := os.ReadFile(filepath.Join(mpDirM1, "fresh-only.md"))
		plugSt, _ := fresh.pluginConfigSync.snapshot()
		regs := syncstate.LiveRegistries(plugSt)
		list, err3 := cfresh.Plugins(ctx)
		var greeting string
		if err3 == nil {
			if p := findPlugin(list.GetPlugins(), "hello"); p != nil {
				for _, s := range p.GetSettings() {
					if s.GetKey() == "greeting" {
						greeting = s.GetValue()
					}
				}
			}
		}
		return cl.Model == "claude-opus-4-6" &&
			srv.Command != nil && slices.Equal(srv.Command.Args, []string{"-y", "mesh-mcp"}) &&
			err1 == nil && string(mpReview) == meshMP &&
			err2 == nil && string(mpUniqueOnM1) == freshOnlyMP &&
			greeting == "from-mesh" &&
			slices.Contains(regs, meshRegURL) && slices.Contains(regs, freshRegURL)
	})

	// Post-join edits on fresh use timed stamps (WallTime > 0) and win on the mesh.
	postJoinMP := "---\ndescription: Edited after join\n---\nPost-join update.\n"
	if err := os.WriteFile(filepath.Join(freshMPDir, "review.md"), []byte(postJoinMP), 0o644); err != nil {
		t.Fatal(err)
	}
	fresh.captureLocalAgentConfig()
	fresh.pokeStatus()
	postSnap, _ := fresh.agentSync.snapshot()
	if got := postSnap.GetMetaPrompts()["review.md"].GetClock().GetWallTime(); got <= 0 {
		t.Fatalf("post-join fresh edit WallTime = %d, want > 0", got)
	}
	waitForWithin(t, 15*time.Second, "post-join edit on fresh replicates to m1", func() bool {
		data, err := os.ReadFile(filepath.Join(mpDirM1, "review.md"))
		return err == nil && string(data) == postJoinMP
	})
}

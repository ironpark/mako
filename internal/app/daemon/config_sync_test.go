package daemon

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/mesh/meshstate"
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

// What a peer's state asks for is applied when the daemon starts, and again
// while the registry it comes from does not answer, until it does.
func TestPluginConfigSyncInstallsOnceTheRegistryAnswers(t *testing.T) {
	testRegistries, pluginApplyRetry = true, time.Millisecond
	t.Cleanup(func() { testRegistries, pluginApplyRetry = false, 15*time.Second })

	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	data, pkg, err := pack.Build(map[string][]byte{
		"plugin.toml": []byte("id = \"hello\"\nversion = \"1.0.0\"\npublisher = \"test\"\napi = 2\nentry = \"main.js\"\n"),
		"main.js":     []byte(`export default { activate() {} }`),
	}, priv)
	if err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	var up atomic.Bool
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	sum := sha256.Sum256(data)
	index, err := (&pluginregistry.Index{
		Format: pluginregistry.Format, Name: "test",
		Plugins: []*pluginregistry.Entry{{
			ID: "hello", Publisher: "test", Key: pack.PublicKey(priv),
			Versions: []*pluginregistry.Version{{
				Version: "1.0.0", API: pkg.Manifest.API, URL: srv.URL + "/hello.makoplugin",
				SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)),
			}},
		}},
	}).Marshal(true)
	if err != nil {
		t.Fatal(err)
	}
	mux.HandleFunc("/reg/mako-registry.json", func(w http.ResponseWriter, _ *http.Request) {
		if asked.Add(1); !up.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(index)
	})
	mux.HandleFunc("/hello.makoplugin", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) })
	regURL := srv.URL + "/reg/mako-registry.json"

	// The state as merged from a peer, by a daemon stopped before it applied it.
	now := time.Now().UnixMilli()
	stamp := func() *protocol.HLC { return &protocol.HLC{WallTime: now, NodeId: "peer"} }
	state, err := proto.Marshal(&protocol.PluginConfigSyncState{
		Registries: map[string]*protocol.ElementMeta{regURL: {AddedAt: stamp()}},
		Installs: map[string]*protocol.PluginInstallSyncEntry{
			"hello": {Installed: true, Registry: regURL, Key: pack.PublicKey(priv), Version: "1.0.0", Clock: stamp()},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	d := meshDaemonPrepared(t, "a", nil, func(d *Daemon) {
		if err := os.WriteFile(filepath.Join(d.dir, "plugin-config-sync.pb"), state, 0o600); err != nil {
			t.Fatal(err)
		}
	})
	waitFor(t, "the registry asked again and again", func() bool { return asked.Load() >= 10 })
	if _, had := d.store.Installed("hello"); had {
		t.Fatal("installed from a registry that does not answer")
	}
	up.Store(true)
	d.pluginConfigSync.applyWanted() // should it have given up meanwhile
	waitFor(t, "hello installed", func() bool { _, had := d.store.Installed("hello"); return had })

	// An update wanted and not applied before the daemon stopped is not
	// taken for this node's going back to the version it has.
	p := &d.pluginConfigSync
	p.mu.Lock()
	p.base = pluginLocalBaseline{}
	p.state.Installs["hello"].Version = "1.1.0"
	p.mu.Unlock()
	d.captureLocalPluginConfig()
	if st, _ := p.snapshot(); st.GetInstalls()["hello"].GetVersion() != "1.1.0" {
		t.Errorf("the version wanted became %s", st.GetInstalls()["hello"].GetVersion())
	}
}

// An apply that fails is run again later and later, a bounded number of
// times, and at once when what is wanted changes.
func TestApplyWhenWantedBacksOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		var runs []time.Duration
		var offline atomic.Bool
		wake := make(chan struct{}, 1)
		want := func() { start = time.Now(); runs = nil; wake <- struct{}{} }
		go applyWhenWanted(ctx, wake, func(context.Context) error {
			runs = append(runs, time.Since(start))
			if offline.Load() {
				return errors.New("offline")
			}
			return nil
		})
		synctest.Wait()
		if len(runs) != 0 {
			t.Fatal("applied before it was wanted")
		}

		want()
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if len(runs) != 1 {
			t.Fatalf("an apply that went well was run %d times", len(runs))
		}

		offline.Store(true)
		want()
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if len(runs) != 1+pluginApplyRetries {
			t.Fatalf("run %d times", len(runs))
		}
		for i := 1; i < len(runs); i++ {
			if gap := runs[i] - runs[i-1]; gap != min(pluginApplyRetry<<(i-1), pluginApplyRetryMax) {
				t.Errorf("run %d came %s after the one before", i, gap)
			}
		}

		// Changed in the middle of the waiting, it starts anew.
		want()
		time.Sleep(10 * pluginApplyRetry) // four runs: at 0, 1, 3 and 7
		synctest.Wait()
		if len(runs) != 4 {
			t.Fatalf("run %d times before the change", len(runs))
		}
		want()
		synctest.Wait()
		offline.Store(false)
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if len(runs) != 2 || runs[0] != 0 || runs[1] != pluginApplyRetry {
			t.Fatalf("after the change it was run at %v", runs)
		}
	})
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
	// Node A's subsequent edits come after Node B's initial state once A has
	// joined it: both fresh nodes count their stamps until they first merge a
	// peer's state, and only then time them.
	b.pokeStatus()
	waitFor(t, "B's initial agent state merged into A", func() bool {
		st, _ := a.agentSync.snapshot()
		return st.GetAgents()["claude"] != nil
	})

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

// TestAgentSyncMetaPromptsValidationAndRejection verifies that applySyncedMetaPrompts
// writes valid v2 entries and rejects invalid entries so they never pollute ~/.mako/meta-prompts.
func TestAgentSyncMetaPromptsValidationAndRejection(t *testing.T) {
	d := meshDaemon(t, "mp-sync-validate")

	invalidChoice := []byte("---\nargs:\n  - name: tone\n    type: choice\n    options: [kind, blunt]\n    default: kind\n---\nBe {{tone}}.\n")
	invalidScript := []byte("```js run\nreturn 'early';\n```\nBody\n")
	validV2 := []byte("---\ndescription: Clean v2\n---\nHello {{agent}}.\n")

	clk := syncstate.FromHLC(crdt.NewClock("peer", true).Now(physNow()))
	st := &protocol.AgentSyncState{
		MetaPrompts: map[string]*protocol.BytesReg{
			"invalid-choice.md": {Value: invalidChoice, Clock: clk},
			"rejected.md":       {Value: invalidScript, Clock: clk},
			"clean.md":          {Value: validV2, Clock: clk},
		},
	}
	if _, changed, err := d.agentSync.merge(d.config().NodeID, st); err != nil || !changed {
		t.Fatal("expected merge to report changed")
	}
	d.applyAgentConfigSync()

	// 1. Clean v2 written verbatim.
	gotClean, err := os.ReadFile(filepath.Join(d.metaPromptsDir(), "clean.md"))
	if err != nil || string(gotClean) != string(validV2) {
		t.Fatalf("clean.md = %q, err=%v", string(gotClean), err)
	}
	// 2. Invalid entries rejected (never written to disk).
	for _, name := range []string{"invalid-choice.md", "rejected.md"} {
		if _, err := os.Stat(filepath.Join(d.metaPromptsDir(), name)); !os.IsNotExist(err) {
			t.Fatalf("expected invalid %s to be skipped, err=%v", name, err)
		}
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
		if err := peerHost.SendState(ctx, a.p2p.ID(), meshstate.New(rawState)); err != nil {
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

// testPrompt is a meta prompt whose text is body.
func testPrompt(body string) []byte {
	return []byte("---\ndescription: d\n---\n" + body + "\n")
}

// writePrompt saves a user meta prompt of d's as an editor does, and returns
// its path.
func writePrompt(t *testing.T, d *Daemon, file string, body []byte) string {
	t.Helper()
	path := filepath.Join(d.metaPromptsDir(), file)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// giveAgentConfig is one exchange of agent config, from's side taken in by to.
func giveAgentConfig(from, to *Daemon) {
	from.captureLocalAgentConfig()
	st, _ := from.agentSync.snapshot()
	to.mergeAgentConfig(st)
}

// TestAgentSyncFileThatCannotBeReadIsNotDeleted: a meta prompt that is there
// but cannot be read, or is too large to sync, stays on this node and its
// peers whatever else syncs, and syncs again once it can be read. Only one
// that is gone is deleted.
func TestAgentSyncFileThatCannotBeReadIsNotDeleted(t *testing.T) {
	large := testPrompt(strings.Repeat("x", maxSyncedFileBytes))
	for name, tc := range map[string]struct {
		hide func(path string) error
		back func(path string) error // what makes the file readable again
	}{
		"no regular file": {
			hide: func(path string) error { return errors.Join(os.Rename(path, path+".away"), os.Mkdir(path, 0o755)) },
			back: func(path string) error { return errors.Join(os.Remove(path), os.Rename(path+".away", path)) },
		},
		"link into a volume not mounted": {
			hide: func(path string) error {
				return errors.Join(os.Rename(path, path+".away"), os.Symlink(filepath.Join(filepath.Dir(path), "volume", "review.md"), path))
			},
			back: func(path string) error { return errors.Join(os.Remove(path), os.Rename(path+".away", path)) },
		},
		"folder a link into a volume not mounted": {
			hide: func(path string) error {
				dir := filepath.Dir(path)
				return errors.Join(os.Rename(dir, dir+".away"), os.Symlink(dir+".volume", dir))
			},
			back: func(path string) error {
				dir := filepath.Dir(path)
				return errors.Join(os.Remove(dir), os.Rename(dir+".away", dir))
			},
		},
		"too large": {
			hide: func(path string) error { return os.WriteFile(path, large, 0o644) },
			back: func(path string) error { return os.WriteFile(path, testPrompt("mine"), 0o644) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, b := meshDaemon(t, "a"), meshDaemon(t, "b")
			pa := writePrompt(t, a, "review.md", testPrompt("mine"))
			pb := filepath.Join(b.metaPromptsDir(), "review.md")
			giveAgentConfig(a, b)
			if got, err := os.ReadFile(pb); err != nil || !bytes.Equal(got, testPrompt("mine")) {
				t.Fatalf("not synced: %q %v", got, err)
			}

			if err := tc.hide(pa); err != nil {
				t.Fatal(err)
			}
			hidden, err := os.Lstat(pa)
			hiddenGone := err != nil // the folder is what is hidden
			giveAgentConfig(a, b)
			if st, _ := a.agentSync.snapshot(); st.GetMetaPrompts()["review.md"].GetDeleted() {
				t.Fatal("recorded as deleted")
			}
			if got, err := os.ReadFile(pb); err != nil || !bytes.Equal(got, testPrompt("mine")) {
				t.Fatalf("the peer's was changed: %q %v", got, err)
			}
			// What the peer changes meanwhile leaves the file alone too, its
			// deletion of it included.
			if err := os.Remove(pb); err != nil {
				t.Fatal(err)
			}
			writePrompt(t, b, "other.md", testPrompt("unrelated"))
			giveAgentConfig(b, a)
			if fi, err := os.Lstat(pa); !hiddenGone && (err != nil || !os.SameFile(fi, hidden) || fi.Size() != hidden.Size()) {
				t.Fatalf("the file was touched: %v %v", fi, err)
			}

			if err := tc.back(pa); err != nil {
				t.Fatal(err)
			}
			writePrompt(t, a, "review.md", testPrompt("edited"))
			giveAgentConfig(a, b)
			if got, err := os.ReadFile(pb); err != nil || !bytes.Equal(got, testPrompt("edited")) {
				t.Fatalf("an edit after it could be read did not sync: %q %v", got, err)
			}

			if err := os.Remove(pa); err != nil {
				t.Fatal(err)
			}
			giveAgentConfig(a, b)
			if _, err := os.Stat(pb); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a deletion did not sync: %v", err)
			}
		})
	}
}

// TestAgentSyncKeepsEditsSavedDuringAnExchange: what the user saves after
// this node's state was captured for a peer, and before the peer's answer is
// applied, wins over it and syncs.
func TestAgentSyncKeepsEditsSavedDuringAnExchange(t *testing.T) {
	a := meshDaemon(t, "a")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	saveConfig := func(arg string) {
		t.Helper()
		body := fmt.Sprintf(`{"context_servers":{"docs":{"command":{"path":"docs","args":[%q]}}}}`, arg)
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	saveConfig("old")
	a.FollowAgents(cfgPath)
	path := writePrompt(t, a, "review.md", testPrompt("old"))
	gone := writePrompt(t, a, "gone.md", testPrompt("gone"))
	a.captureLocalAgentConfig()

	writePrompt(t, a, "review.md", testPrompt("edited"))
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	saveConfig("new")
	server, err := syncstate.MarshalMCPServer(mcp.Server{Command: &mcp.Command{Path: "peer"}})
	if err != nil {
		t.Fatal(err)
	}
	clock := syncstate.FromHLC(crdt.HLC{WallTime: physNow() - 1000, NodeID: "peer"})
	a.mergeAgentConfig(&protocol.AgentSyncState{
		MetaPrompts:    map[string]*protocol.BytesReg{"other.md": {Value: testPrompt("unrelated"), Clock: clock}},
		ContextServers: map[string]*protocol.BytesReg{"peer": {Value: server, Clock: clock}},
	})

	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, testPrompt("edited")) {
		t.Errorf("the edit was undone: %q %v", got, err)
	}
	if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the deletion was undone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(a.metaPromptsDir(), "other.md")); err != nil {
		t.Errorf("the peer's own change was not applied: %v", err)
	}
	servers := a.followed().servers
	if docs, peer := servers["docs"].Command, servers["peer"].Command; docs == nil || !slices.Equal(docs.Args, []string{"new"}) || peer == nil {
		t.Errorf("servers %+v", servers)
	}
	a.captureLocalAgentConfig()
	st, _ := a.agentSync.snapshot()
	if !bytes.Equal(st.GetMetaPrompts()["review.md"].GetValue(), testPrompt("edited")) || !st.GetMetaPrompts()["gone.md"].GetDeleted() ||
		!bytes.Contains(st.GetContextServers()["docs"].GetValue(), []byte(`"new"`)) {
		t.Errorf("the edits do not sync: %v", st)
	}
}

// TestApplySyncedServersLeavesAConfigNotCaptured: a config.json saved since
// the capture is not written over, but captured first.
func TestApplySyncedServersLeavesAConfigNotCaptured(t *testing.T) {
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()
	path := filepath.Join(d.dir, "config.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d.FollowAgents(path)
	d.captureLocalAgentConfig()
	saved := []byte(`{"context_servers":{"docs":{"command":{"path":"docs"}}}}`)
	if err := os.WriteFile(path, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	server, err := syncstate.MarshalMCPServer(mcp.Server{Command: &mcp.Command{Path: "peer"}})
	if err != nil {
		t.Fatal(err)
	}
	synced := map[string]*protocol.BytesReg{"peer": {Value: server}}
	if _, err := d.applySyncedAgentsAndServers(nil, synced); !errors.Is(err, errConfigMoved) {
		t.Fatalf("applied over a config.json not captured: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, saved) {
		t.Fatalf("config.json was written over: %s %v", got, err)
	}
	d.captureLocalAgentConfig()
	if changed, err := d.applySyncedAgentsAndServers(nil, synced); err != nil || !changed {
		t.Fatalf("applied once captured: %v, %v", changed, err)
	}
	if servers := d.followed().servers; servers["docs"].Command == nil || servers["peer"].Command == nil {
		t.Fatalf("servers %+v", servers)
	}
}

// TestApplySyncedFileLeavesWhatChangedSinceTheCapture: right before it is
// replaced or removed, a file is still checked to be what was captured.
func TestApplySyncedFileLeavesWhatChangedSinceTheCapture(t *testing.T) {
	d := New(config.Default(), slog.New(slog.DiscardHandler))
	path := filepath.Join(t.TempDir(), "review.md")
	for name, reg := range map[string]*protocol.BytesReg{"written": {Value: []byte("peer's")}, "deleted": {Deleted: true}} {
		for base, captured := range map[string]map[string][]byte{"edited": {"k": []byte("old")}, "created": {}} {
			if err := os.WriteFile(path, []byte("mine"), 0o644); err != nil {
				t.Fatal(err)
			}
			if changed, err := d.applySyncedFile(captured, "k", path, reg); changed || err != nil {
				t.Errorf("%s by a peer, %s here: changed=%v %v", name, base, changed, err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != "mine" {
				t.Errorf("%s by a peer, %s here: %q %v", name, base, got, err)
			}
		}
	}
}

// TestConfigSyncLoadKeepsWhatItCannotRead: a state file that cannot be read
// stops the load, and a damaged one is moved aside, not saved over.
func TestConfigSyncLoadKeepsWhatItCannotRead(t *testing.T) {
	for name, load := range map[string]func(dir string) (string, error){
		"agent-sync.pb":         func(dir string) (string, error) { return new(agentConfigSync).load(dir, "self") },
		"plugin-config-sync.pb": func(dir string) (string, error) { return new(pluginConfigSync).load(dir, "self") },
	} {
		t.Run(name, func(t *testing.T) {
			unreadable := t.TempDir()
			if err := os.Mkdir(filepath.Join(unreadable, name), 0o700); err != nil {
				t.Fatal(err)
			}
			if _, err := load(unreadable); err == nil {
				t.Fatal("a state that cannot be read was taken for empty")
			}

			dir, damaged := t.TempDir(), []byte{0xff, 0xff, 0xff}
			if err := os.WriteFile(filepath.Join(dir, name), damaged, 0o600); err != nil {
				t.Fatal(err)
			}
			aside, err := load(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(aside); err != nil || !bytes.Equal(got, damaged) {
				t.Fatalf("kept aside at %q: %x, %v", aside, got, err)
			}
		})
	}
}

// TestAgentConfigSyncFreshNodeYieldsToMesh: a node that never joined a peer
// counts its stamps, so that what it captured on its own loses to the
// mesh's settings once it joins, however much later in real time it was
// made; from then on it times them, its edits winning as anyone's, and a
// restart keeps that it joined.
func TestAgentConfigSyncFreshNodeYieldsToMesh(t *testing.T) {
	d := meshDaemon(t, "fresh")
	node := d.config().NodeID
	if d.agentSync.clock.Anchored() {
		t.Fatal("a node that never joined a peer times its stamps")
	}

	mpPath := filepath.Join(d.metaPromptsDir(), "review.md")
	if err := os.MkdirAll(filepath.Dir(mpPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mpPath, []byte("---\ndescription: local\n---\nLocal.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d.captureLocalAgentConfig()
	if st, _ := d.agentSync.snapshot(); st.GetMetaPrompts()["review.md"] == nil {
		t.Fatal("capture stamped nothing")
	} else if st.GetMetaPrompts()["review.md"].GetClock().GetWallTime() != 0 {
		t.Fatalf("fresh node timed its stamp: %v", st.GetMetaPrompts()["review.md"])
	}

	meshContent := []byte("---\ndescription: mesh\n---\nMesh.\n")
	mesh := &protocol.AgentSyncState{MetaPrompts: map[string]*protocol.BytesReg{
		"review.md": {Value: meshContent, Clock: syncstate.FromHLC(crdt.HLC{WallTime: physNow() - 3_600_000, NodeID: "old-node"})},
	}}
	if _, changed, err := d.agentSync.merge(node, mesh); err != nil || !changed {
		t.Fatal("merging the mesh changed nothing")
	}
	d.applyAgentConfigSync()
	if got, _ := os.ReadFile(mpPath); !bytes.Equal(got, meshContent) {
		t.Fatalf("fresh node's meta prompt won over the mesh's: %q", got)
	}
	if !d.agentSync.clock.Anchored() {
		t.Fatal("clock not anchored on joining")
	}

	edited := []byte("---\ndescription: edited\n---\nEdited.\n")
	if err := os.WriteFile(mpPath, edited, 0o644); err != nil {
		t.Fatal(err)
	}
	d.captureLocalAgentConfig()
	st, _ := d.agentSync.snapshot()
	if !bytes.Equal(st.GetMetaPrompts()["review.md"].GetValue(), edited) || st.GetMetaPrompts()["review.md"].GetClock().GetWallTime() == 0 {
		t.Fatalf("joined node's edit = %v", st.GetMetaPrompts()["review.md"])
	}
	peer := proto.CloneOf(mesh)
	syncstate.MergeAgentConfig(peer, st, nil, physNow())
	if !bytes.Equal(peer.GetMetaPrompts()["review.md"].GetValue(), edited) {
		t.Fatal("joined node's edit lost to the mesh")
	}

	var restarted agentConfigSync
	restarted.load(d.dir, node)
	if !restarted.clock.Anchored() {
		t.Fatal("restart forgot the node joined")
	}
}

// TestPluginConfigSyncAnchoredFromState: the plugin config clock is
// anchored as the kept state says, and by merging a peer's.
func TestPluginConfigSyncAnchoredFromState(t *testing.T) {
	dir := t.TempDir()
	var p pluginConfigSync
	p.load(dir, "self")
	if p.clock.Anchored() {
		t.Fatal("empty state anchored")
	}
	key := syncstate.SettingSyncKey("p", "", "k")
	// What capture does with a setting customised before the node joined.
	p.mu.Lock()
	h := p.clock.Now(physNow())
	p.state.Settings = map[string]*protocol.BytesReg{key: {Value: []byte(`"local"`), Clock: syncstate.FromHLC(h)}}
	p.mu.Unlock()
	if h.WallTime != 0 {
		t.Fatalf("fresh node stamp %v is timed", h)
	}
	mesh := &protocol.PluginConfigSyncState{Settings: map[string]*protocol.BytesReg{
		key: {Value: []byte(`"mesh"`), Clock: syncstate.FromHLC(crdt.HLC{WallTime: physNow() - 3_600_000, NodeID: "peer"})},
	}}
	merged, _ := p.merge("self", mesh)
	if got := string(merged.GetSettings()[key].GetValue()); got != `"mesh"` {
		t.Fatalf("fresh node's setting won over the mesh's: %s", got)
	}
	if !p.clock.Anchored() {
		t.Fatal("clock not anchored on merging a peer's state")
	}
	var again pluginConfigSync
	again.load(dir, "self")
	if !again.clock.Anchored() {
		t.Fatal("restart forgot the node joined")
	}
}

// TestConfigSyncLoadHealsInOrderAndCompacts: a state stamped while the
// node's clock was ahead is healed on load without reordering a registry
// removed and added again, and expired tombstones are dropped and the
// state written back.
func TestConfigSyncLoadHealsInOrderAndCompacts(t *testing.T) {
	dir := t.TempDir()
	now := physNow()
	ahead, expired := now+3_600_000, now-int64(crdt.TombstoneRetention/time.Millisecond)-60_000
	st := &protocol.PluginConfigSyncState{
		Registries: map[string]*protocol.ElementMeta{},
		Settings: map[string]*protocol.BytesReg{
			syncstate.SettingSyncKey("p", "", "gone"): {Deleted: true, Clock: syncstate.FromHLC(crdt.HLC{WallTime: expired, NodeID: "peer"})},
		},
	}
	for i := range 6 {
		st.Registries[fmt.Sprintf("https://reg.example/%d", i)] = &protocol.ElementMeta{
			RemovedAt: syncstate.FromHLC(crdt.HLC{WallTime: ahead, Logical: uint32(2 * i), NodeID: "self"}),
			AddedAt:   syncstate.FromHLC(crdt.HLC{WallTime: ahead, Logical: uint32(2*i + 1), NodeID: "self"}),
		}
	}
	data, err := proto.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "plugin-config-sync.pb")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	var p pluginConfigSync
	p.load(dir, "self")
	got, digest := p.snapshot()
	if live := syncstate.LiveRegistries(got); len(live) != 6 {
		t.Fatalf("healing flipped registries to removed: live %v", live)
	}
	if len(got.GetSettings()) != 0 {
		t.Fatalf("expired tombstone kept: %v", got.GetSettings())
	}
	var disk protocol.PluginConfigSyncState
	if data, err := os.ReadFile(path); err != nil || proto.Unmarshal(data, &disk) != nil {
		t.Fatalf("read back: %v", err)
	}
	if !bytes.Equal(syncstate.DigestPluginConfig(&disk), digest) {
		t.Fatal("healed state not written back")
	}
}

// TestConfigSyncCompactedNodeSettles: a node that compacted merging a peer
// that has not yet takes back nothing and keeps its digest, so the two do
// not sync again and again over tombstones one of them let go of.
func TestConfigSyncCompactedNodeSettles(t *testing.T) {
	expired := syncstate.FromHLC(crdt.HLC{WallTime: physNow() - int64(crdt.TombstoneRetention/time.Millisecond) - 60_000, NodeID: "peer"})
	live := syncstate.FromHLC(crdt.HLC{WallTime: physNow() - 1000, NodeID: "peer"})

	var a agentConfigSync
	a.load(t.TempDir(), "self")
	a.merge("self", &protocol.AgentSyncState{MetaPrompts: map[string]*protocol.BytesReg{"live.md": {Value: []byte("x"), Clock: live}}})
	before := a.currentDigest()
	peer := &protocol.AgentSyncState{MetaPrompts: map[string]*protocol.BytesReg{
		"live.md": {Value: []byte("x"), Clock: live},
		"gone.md": {Deleted: true, Clock: expired},
	}}
	if _, changed, err := a.merge("self", peer); err != nil || changed || !bytes.Equal(before, a.currentDigest()) {
		t.Fatalf("merging an expired tombstone changed the state (changed=%v)", changed)
	}

	var w workspaces
	w.load(t.TempDir(), "self")
	w.merge(&protocol.Workspace{State: &protocol.WorkspaceState{NoAll: &protocol.BoolReg{Value: true, Clock: live}}})
	wbefore := w.currentDigest()
	stale := &protocol.WorkspaceState{
		NoAll:          &protocol.BoolReg{Value: true, Clock: live},
		PinnedSessions: map[string]*protocol.ElementMeta{"s": {AddedAt: syncstate.FromHLC(crdt.HLC{WallTime: 1, NodeID: "peer"}), RemovedAt: expired}},
		Layouts:        map[string]*protocol.LayoutEntry{"x|y": {Deleted: true, Clock: expired}},
	}
	if changed, err := w.merge(&protocol.Workspace{State: stale}); err != nil || changed || !bytes.Equal(wbefore, w.currentDigest()) {
		t.Fatal("merging expired workspace tombstones changed the state")
	}
}

// TestConfigSyncCompactedToEmptyRestartsUnanchored pins a deliberate
// choice: a state that held only tombstones, all expired, holds nothing,
// and the node it is kept by is then as a fresh one, counting until it
// joins a peer's state again.
func TestConfigSyncCompactedToEmptyRestartsUnanchored(t *testing.T) {
	dir := t.TempDir()
	expired := syncstate.FromHLC(crdt.HLC{WallTime: physNow() - int64(crdt.TombstoneRetention/time.Millisecond) - 60_000, NodeID: "peer"})
	data, err := proto.Marshal(&protocol.AgentSyncState{Agents: map[string]*protocol.BytesReg{"bot": {Deleted: true, Clock: expired}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agent-sync.pb"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	var a agentConfigSync
	a.load(dir, "self")
	if st, _ := a.snapshot(); !syncstate.EmptyAgentConfig(st) {
		t.Fatalf("expired tombstone kept: %v", st)
	}
	var again agentConfigSync
	again.load(dir, "self")
	if again.clock.Anchored() {
		t.Fatal("a state compacted to nothing still anchors the clock")
	}
}

// TestAgentConfigSyncACPEndpointIsolationAndConflicts verifies:
//  1. Custom endpoint-only ACP syncs non-secret ACP shape (Protocol, Version,
//     Transport, AllowFS, AllowTerminal, AuthMethod) while keeping Endpoint and
//     Env strictly node-local (0 bytes in peer config.json and agent-sync.pb).
//  2. Peer edits to model/allow_fs apply back without dropping local Endpoint/Env.
//  3. Protocol conflicts preserve local config on both nodes, surface sanitized
//     conflicts without leaking endpoints, suppress CRDT re-stamping during
//     conflicted edits (Rule B) and cold-start restart (Rule A), isolate built-in
//     endpoint-only bindings (Rule C), and clear conflicts immediately when
//     resolved locally (Rule E).
func TestAgentConfigSyncACPEndpointIsolationAndConflicts(t *testing.T) {
	a := meshDaemon(t, "acp-sync-a")
	b := meshDaemon(t, "acp-sync-b", p2pAddr(a))
	letIn(t, a, b)
	letIn(t, b, a)

	cfgPathA := filepath.Join(a.dir, "config.json")
	cfgPathB := filepath.Join(b.dir, "config.json")
	writeConfigJSON(t, cfgPathA, cloneConfig(a.config()))
	a.FollowAgents(cfgPathA)
	secretEndpoint := "http://127.0.0.1:41987/acp?token=ep-secret-only-on-b"
	remoteEndpoint := "https://remote.example.test/acp?token=nonlocal-secret"

	// Node B configures:
	// - custom endpoint-only ACP "remote-bot" (loopback)
	// - custom non-local remote ACP "far-bot" (AllowFS=false, AllowTerminal=false)
	// - built-in endpoint-only ACP "claude" (Rule C: must NOT publish command-less non-stdio to CRDT)
	// - custom endpoint-only ACP "shared" (will conflict with Node A's PTY "shared")
	cfgB := cloneConfig(b.config())
	cfgB.Agents["remote-bot"] = agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		Model:    "model-v1",
		Env:      map[string]string{"LOCAL_TOKEN": "b-only-env"},
		ACP: &agentspec.ACPSettings{
			Version:    agentspec.ACPVersion2,
			Transport:  agentspec.ACPTransportHTTP,
			Endpoint:   secretEndpoint,
			AllowFS:    false,
			AuthMethod: "oauth",
		},
	}
	cfgB.Agents["far-bot"] = agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		Model:    "far-v1",
		ACP: &agentspec.ACPSettings{
			Transport:     agentspec.ACPTransportHTTP,
			Endpoint:      remoteEndpoint,
			AllowFS:       false,
			AllowTerminal: false,
		},
	}
	cfgB.Agents["claude"] = agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		ACP: &agentspec.ACPSettings{
			Transport: agentspec.ACPTransportHTTP,
			Endpoint:  secretEndpoint,
		},
	}
	writeConfigJSON(t, cfgPathB, cfgB)
	b.FollowAgents(cfgPathB)
	b.pokeStatus()

	// Node A receives "remote-bot" and "far-bot" ACP shapes without endpoints or env,
	// and does NOT receive a command-less non-stdio built-in "claude" (Rule C).
	waitForWithin(t, 15*time.Second, "Node A receives sanitized ACP shapes", func() bool {
		agA := a.agents()
		rb, ok1 := agA["remote-bot"]
		fb, ok2 := agA["far-bot"]
		return ok1 && ok2 && rb.IsACP() && rb.ACP != nil && rb.ACP.Transport == agentspec.ACPTransportHTTP &&
			rb.ACP.Version == agentspec.ACPVersion2 && rb.ACP.AuthMethod == "oauth" && rb.ACP.Endpoint == "" &&
			fb.IsACP() && fb.ACP != nil && fb.ACP.Transport == agentspec.ACPTransportHTTP && fb.ACP.Endpoint == ""
	})
	if claudeA, ok := a.agents()["claude"]; ok && claudeA.IsACP() && len(claudeA.Command) == 0 {
		t.Fatalf("Rule C violated: built-in endpoint-only claude leaked to Node A: %+v", claudeA)
	}
	// Verify 0 bytes of Node B's endpoints or env leaked into Node A's disk files.
	for _, p := range []string{cfgPathA, filepath.Join(a.dir, "agent-sync.pb")} {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		for _, forbidden := range []string{secretEndpoint, remoteEndpoint, "ep-secret-only-on-b", "nonlocal-secret", "b-only-env"} {
			if bytes.Contains(data, []byte(forbidden)) {
				t.Fatalf("%s leaked %q", p, forbidden)
			}
		}
	}
	// Node B preserved its local endpoint and env.
	if rbB := b.agents()["remote-bot"]; rbB.ACP == nil || rbB.ACP.Endpoint != secretEndpoint || rbB.Env["LOCAL_TOKEN"] != "b-only-env" {
		t.Fatalf("Node B lost local endpoint/env on remote-bot: %+v", rbB)
	}

	// Node A edits remote-bot (model + AllowFS) and tries to raise AllowFS/AllowTerminal on far-bot.
	cfgA := cloneConfig(a.config())
	rbA := cfgA.Agents["remote-bot"]
	rbA.Model = "model-v2"
	rbA.ACP.AllowFS = true
	cfgA.Agents["remote-bot"] = rbA
	fbA := cfgA.Agents["far-bot"]
	fbA.Model = "far-v2"
	fbA.ACP.AllowFS = true
	fbA.ACP.AllowTerminal = true
	cfgA.Agents["far-bot"] = fbA
	// Also seed PTY "shared" on Node A to test protocol conflict.
	cfgA.Agents["shared"] = agentspec.Agent{Command: []string{"shared-pty"}, Model: "pty-model"}
	writeConfigJSON(t, cfgPathA, cfgA)
	a.FollowAgents(cfgPathA)
	a.pokeStatus()

	// Node B receives remote-bot's model-v2 + AllowFS=true while keeping local endpoint/env,
	// AND clamps far-bot's AllowFS/AllowTerminal to false while applying model=far-v2 + conflict.
	waitForWithin(t, 15*time.Second, "Node B reconciles remote-bot and clamps far-bot", func() bool {
		agB := b.agents()
		rb := agB["remote-bot"]
		fb := agB["far-bot"]
		_, hasFarConflict := b.agentSync.conflictFor("far-bot")
		return rb.Model == "model-v2" && rb.ACP != nil && rb.ACP.AllowFS && rb.ACP.Endpoint == secretEndpoint &&
			fb.Model == "far-v2" && fb.ACP != nil && !fb.ACP.AllowFS && !fb.ACP.AllowTerminal && fb.ACP.Endpoint == remoteEndpoint &&
			hasFarConflict
	})
	if c, ok := b.agentSync.conflictFor("far-bot"); !ok || c.Kind != syncstate.ConflictRemoteCapabilityBlocked {
		t.Fatalf("far-bot conflict = %+v (ok=%v), want remote_capability_blocked", c, ok)
	}

	// Now test protocol conflict + Rule B (conflicted local edit must not stamp CRDT) +
	// Rule A (cold-start must not stamp CRDT) + Rule E (local resolution clears conflict immediately).
	dConflict := newVisibilityDaemon(t, "conflict-node")
	cfgPathC := filepath.Join(dConflict.dir, "config.json")
	dConflict.agentSync.load(dConflict.dir, "conflict-node")

	// Seed CRDT with peer's PTY "shared".
	peerVal, err := syncstate.MarshalAgent(agentspec.Agent{Command: []string{"shared-pty"}, Model: "peer-pty"})
	if err != nil {
		t.Fatal(err)
	}
	peerClock := syncstate.FromHLC(crdt.NewClock("peer-a", true).Now(physNow()))
	dConflict.agentSync.merge("conflict-node", &protocol.AgentSyncState{
		Agents: map[string]*protocol.BytesReg{
			"shared": {Value: peerVal, Clock: peerClock},
		},
	})

	// Local config has endpoint-only ACP "shared".
	cfgC := cloneConfig(dConflict.config())
	cfgC.Workspace.SyncAgents = new(true)
	cfgC.Agents["shared"] = agentspec.Agent{
		Protocol: agentspec.ProtocolACP,
		Model:    "local-acp",
		ACP: &agentspec.ACPSettings{
			Transport: agentspec.ACPTransportHTTP,
			Endpoint:  secretEndpoint,
		},
	}
	writeConfigJSON(t, cfgPathC, cfgC)
	dConflict.FollowAgents(cfgPathC)

	// Rule A: cold-start capture must NOT stamp CRDT over peer's PTY register,
	// and must record the protocol conflict.
	if changed := dConflict.captureLocalAgentConfig(); changed {
		t.Fatal("Rule A violated: cold-start capture stamped conflicted agent into CRDT")
	}
	stAfterCold, _ := dConflict.agentSync.snapshot()
	if !bytes.Equal(stAfterCold.GetAgents()["shared"].GetValue(), peerVal) {
		t.Fatalf("Rule A violated: CRDT register overwritten on cold start: %s", stAfterCold.GetAgents()["shared"].GetValue())
	}
	c, ok := dConflict.agentSync.conflictFor("shared")
	if !ok || c.Kind != syncstate.ConflictProtocol {
		t.Fatalf("expected protocol conflict after cold start, got %+v (ok=%v)", c, ok)
	}
	if strings.Contains(c.Summary, secretEndpoint) || strings.Contains(c.Summary, "ep-secret") {
		t.Fatalf("conflict summary leaked endpoint: %q", c.Summary)
	}
	// Self() and agentInfo() expose conflict for local callers.
	selfLocal := dConflict.Self()
	if selfLocal.GetAgentSyncConflicts()["shared"] != c.Summary {
		t.Fatalf("Self().AgentSyncConflicts = %+v, want shared=%q", selfLocal.GetAgentSyncConflicts(), c.Summary)
	}
	foundAgentInfoConflict := false
	for _, ai := range selfLocal.GetAgents() {
		if ai.GetName() == "shared" && ai.GetSyncConflict() == c.Summary {
			foundAgentInfoConflict = true
		}
	}
	if !foundAgentInfoConflict {
		t.Fatalf("expected AgentInfo.SyncConflict for shared on local Self()")
	}

	// Rule B: local edit while conflicted must NOT stamp CRDT, and keeps conflict active.
	cfgC2 := cloneConfig(dConflict.config())
	sh2 := cfgC2.Agents["shared"]
	sh2.Model = "local-acp-edited"
	cfgC2.Agents["shared"] = sh2
	writeConfigJSON(t, cfgPathC, cfgC2)
	_ = dConflict.followed()
	stAfterEdit, _ := dConflict.agentSync.snapshot()
	if !bytes.Equal(stAfterEdit.GetAgents()["shared"].GetValue(), peerVal) {
		t.Fatalf("Rule B violated: conflicted local edit overwrote CRDT register: %s", stAfterEdit.GetAgents()["shared"].GetValue())
	}
	if _, ok := dConflict.agentSync.conflictFor("shared"); !ok {
		t.Fatal("expected conflict to remain active after incompatible local edit")
	}

	// Rule E: resolving conflict locally (switching shared to compatible PTY) immediately
	// clears the conflict and notifies watchers without waiting for peer re-sync.
	ch, unsub := dConflict.changes.watch()
	defer unsub()
	cfgC3 := cloneConfig(dConflict.config())
	cfgC3.Agents["shared"] = agentspec.Agent{Command: []string{"shared-pty"}, Model: "resolved-pty"}
	writeConfigJSON(t, cfgPathC, cfgC3)
	_ = dConflict.followed()
	if _, stillConflicted := dConflict.agentSync.conflictFor("shared"); stillConflicted {
		t.Fatal("Rule E violated: conflict did not clear immediately after resolving edit")
	}
	if len(dConflict.Self().GetAgentSyncConflicts()) != 0 {
		t.Fatalf("Self().AgentSyncConflicts not cleared: %+v", dConflict.Self().GetAgentSyncConflicts())
	}
	select {
	case ev := <-ch:
		if !ev.GetNodes() {
			t.Fatalf("expected nodes change notification on conflict resolution, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for change notification on conflict resolution")
	}
}

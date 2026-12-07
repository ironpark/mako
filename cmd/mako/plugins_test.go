package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"

	metaspec "github.com/ironpark/mako/internal/agent/metaprompt/spec"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestPluginsInspect(t *testing.T) {
	want := &protocol.PluginInspection{
		Plugin:        &protocol.PluginInfo{Id: "demo", State: protocol.PluginRunning, InstallId: 9007199254740993, AuthEpoch: 2},
		Mailbox:       &protocol.PluginMailboxStats{QueuedGuaranteed: 2, QueuedOrdered: 1, QueuedMerged: 3, BrokenHandlers: 1},
		Subscriptions: []*protocol.PluginSubscriptionInspection{{Id: "block:main\x000", Source: "block", Topics: []string{"git.changed"}, Enabled: true, Block: "main", InstanceKey: "main", Filter: &protocol.PluginSubscriptionFilter{Nodes: []string{"local"}}}},
		Watchers:      []*protocol.PluginWatcherInspection{{Kind: "git", Node: "local", Path: "/repo", InstanceKey: "main", StartedAtMs: 100000}},
		Jobs:          []*protocol.PluginJobInspection{{JobId: "sync", Kind: "agent-start", Status: "failed", Store: "history", ErrorCode: "rate-limited", ErrorMessage: "try later"}},
	}
	inspect := func(_ context.Context, id string) (*protocol.PluginInspection, error) {
		if id != "demo" {
			t.Fatalf("requested ID %q", id)
		}
		return want, nil
	}
	var out bytes.Buffer
	if err := inspectPlugin(t.Context(), protocol.RevisionPluginInspection, inspect, []string{"demo"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"Status", "demo", "running", "9007199254740993", "Subscriptions", `block:main\x000`, "git.changed", "enabled=true", "Mailbox Stats", "2 guaranteed, 1 ordered, 3 merged", "Active Watchers", "/repo", "Jobs", "sync", "agent-start", "failed", "history", "rate-limited: try later"} {
		if !strings.Contains(out.String(), field) {
			t.Errorf("missing %q in output:\n%s", field, out.String())
		}
	}
	if strings.Contains(out.String(), "demo \n") {
		t.Fatal("trailing space after plugin ID")
	}
	for _, args := range [][]string{{"demo", "--json"}, {"-json", "demo"}} {
		out.Reset()
		if err := inspectPlugin(t.Context(), protocol.RevisionPluginInspection, inspect, args, &out); err != nil {
			t.Fatal(err)
		}
		var got protocol.PluginInspection
		if err := protojson.Unmarshal(out.Bytes(), &got); err != nil || !proto.Equal(&got, want) {
			t.Fatalf("invalid inspection JSON: %v\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), `"queued_ordered"`) {
			t.Fatal("inspection JSON must use wire field names")
		}
	}

	for _, bad := range [][]string{nil, {"--json"}, {"--unknown"}, {"demo", "another"}, {"demo", "--unknown"}, {"demo", "--json", "-json"}} {
		if err := inspectPlugin(t.Context(), protocol.RevisionPluginInspection, nil, bad, io.Discard); err == nil {
			t.Fatalf("accepted invalid args %q", bad)
		}
	}
	for _, bad := range [][]string{{"-json", "--json"}, {"--json", "demo"}, {"--unknown"}} {
		if err := plugins(t.Context(), nil, "", bad); err == nil {
			t.Fatalf("accepted invalid list args %q", bad)
		}
	}
	err := inspectPlugin(t.Context(), protocol.RevisionPluginInspection-1, nil, []string{"demo"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "upgrade and restart makod") {
		t.Fatalf("old daemon: %v", err)
	}
}

func TestPluginsLegacyDiagnostic(t *testing.T) {
	info := &protocol.PluginInfo{Id: "old", State: "failed", LegacyApi: &protocol.PluginLegacyApi{Got: 1, Want: 2, MigrationHint: "See docs/plugins.md#migrating-from-api-v1-to-api-v2"}}
	list := &protocol.Plugins{Plugins: []*protocol.PluginInfo{info}}
	snapshot := &protocol.PluginInspection{Plugin: info, Mailbox: &protocol.PluginMailboxStats{}}
	for _, inspect := range []bool{false, true} {
		var out bytes.Buffer
		var err error
		if inspect {
			err = printPluginInspection(&out, snapshot)
		} else {
			err = printPlugins(&out, list, false)
		}
		if err != nil || !strings.Contains(out.String(), "Legacy API 1 (requires 2)") || !strings.Contains(out.String(), info.LegacyApi.MigrationHint) {
			t.Fatalf("legacy text: %v\n%s", err, out.String())
		}
		out.Reset()
		if inspect {
			err = printPluginJSON(&out, snapshot)
		} else {
			err = printPlugins(&out, list, true)
		}
		if err != nil {
			t.Fatal(err)
		}
		// Read the JSON as an agent would, independent of Go's protobuf parser.
		type status struct {
			Legacy struct {
				Got, Want int
				Hint      string `json:"migration_hint"`
			} `json:"legacy_api"`
		}
		var doc struct {
			Plugin  status
			Plugins []status
		}
		if err = json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		p := doc.Plugin
		if !inspect {
			if len(doc.Plugins) != 1 {
				t.Fatalf("listing: %s", out.String())
			}
			p = doc.Plugins[0]
		}
		if p.Legacy.Got != 1 || p.Legacy.Want != 2 || p.Legacy.Hint != info.LegacyApi.MigrationHint {
			t.Fatalf("legacy JSON: %s", out.String())
		}
	}
}

func TestPluginsMigrateListAndWithAgent(t *testing.T) {
	var (
		mu       sync.Mutex
		runReqs  []*protocol.RunMetaPrompt
		openReqs []*protocol.OpenSession
	)
	c := dialFakeDaemon(t, metaTestNode(), func(s *transport.Stream, env *protocol.Envelope) {
		switch env.Type() {
		case protocol.TypeMigrateMetaPrompts:
			req, _ := protocol.Body[*protocol.MigrateMetaPrompts](env)
			if !req.GetDryRun() {
				_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "expected dry_run=true"})
				return
			}
			_ = s.Send(protocol.TypeMetaPromptMigrationResult, env.GetId(), &protocol.MetaPromptMigrationResult{
				Items: []*protocol.MigrationItemInfo{
					{
						Kind:        "meta-prompt",
						Name:        "ignored-prompt",
						Path:        "/home/.mako/templates/ignored-prompt.md",
						Status:      "needs_agent",
						Diagnostics: []string{"template diagnostic"},
					},
					{
						Kind:        "plugin",
						Name:        "old-clock",
						Path:        "/home/.mako/plugins/old-clock/plugin.toml",
						Status:      "needs_agent",
						Diagnostics: []string{"api = 1 requires migration to api = 2"},
					},
					{
						Kind:        "plugin",
						Name:        "old-notes",
						Path:        "/home/.mako/plugins/old-notes/plugin.toml",
						Status:      "needs_agent",
						Diagnostics: []string{"api = 1 manifest"},
					},
				},
			})
		case protocol.TypeRunMetaPrompt:
			req, _ := protocol.Body[*protocol.RunMetaPrompt](env)
			mu.Lock()
			runReqs = append(runReqs, req)
			mu.Unlock()
			_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{
				Done:   true,
				Output: "Expanded migrate prompt for " + req.GetArgs(),
				Mode:   "prompt",
			})
		case protocol.TypeOpenSession:
			req, _ := protocol.Body[*protocol.OpenSession](env)
			mu.Lock()
			openReqs = append(openReqs, req)
			mu.Unlock()
			_ = s.Send(protocol.TypeSessionInfo, env.GetId(), &protocol.SessionInfo{
				Id:      "sess-" + req.GetName(),
				NodeId:  "local-node",
				Agent:   req.GetAgent(),
				Profile: req.GetProfile(),
				Project: req.GetProject(),
			})
		default:
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected " + string(env.Type())})
		}
	})

	// 1. Listing legacy plugins filters out meta-prompt items and prints diagnostics.
	var out, errBuf bytes.Buffer
	if err := migratePluginsCmd(t.Context(), c, "", nil, &out, &errBuf); err != nil {
		t.Fatalf("migratePluginsCmd list: %v", err)
	}
	text := out.String()
	for _, want := range []string{"PLUGIN", "old-clock", "old-notes", "api = 1 requires migration to api = 2", "--with-agent"} {
		if !strings.Contains(text, want) {
			t.Errorf("plugins migrate output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "ignored-prompt") {
		t.Errorf("plugins migrate output unexpectedly included meta-prompt item:\n%s", text)
	}

	// 2. Targeted --with-agent expands built-in //migrate via Source (no ProjectDir hijack)
	// and launches session with expanded prompt.
	out.Reset()
	errBuf.Reset()
	if err := migratePluginsCmd(t.Context(), c, "", []string{"old-clock", "--with-agent", "claude:fast", "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("migratePluginsCmd --with-agent: %v", err)
	}
	var report pluginMigrateReportJSON
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal plugins migrate JSON: %v\n%s", err, out.String())
	}
	if len(report.Items) != 1 || report.Items[0].Name != "old-clock" {
		t.Fatalf("unexpected items: %+v", report.Items)
	}
	if len(report.Sessions) != 1 || report.Sessions[0].Plugin != "old-clock" || report.Sessions[0].Agent != "claude:fast" || report.Sessions[0].Command != "//migrate kind=plugin target=old-clock" {
		t.Fatalf("unexpected sessions: %+v", report.Sessions)
	}
	wantBuiltinSrc := metaspec.BuiltinSource(metaspec.MigrateName)
	mu.Lock()
	if len(runReqs) != 1 || runReqs[0].GetName() != "migrate" || runReqs[0].GetArgs() != "kind=plugin target=old-clock" || runReqs[0].GetProjectDir() != "" || !bytes.Equal(runReqs[0].GetSource(), wantBuiltinSrc) {
		mu.Unlock()
		t.Fatalf("unexpected RunMetaPrompt req: name=%q args=%q project_dir=%q has_builtin_src=%v",
			runReqs[0].GetName(), runReqs[0].GetArgs(), runReqs[0].GetProjectDir(), bytes.Equal(runReqs[0].GetSource(), wantBuiltinSrc))
	}
	if len(openReqs) != 1 || openReqs[0].GetAgent() != "claude" || openReqs[0].GetProfile() != "fast" || openReqs[0].GetProject() != "/home/.mako/plugins/old-clock" || !strings.Contains(openReqs[0].GetPrompt(), "kind=plugin target=old-clock") {
		mu.Unlock()
		t.Fatalf("unexpected OpenSession req: %+v", openReqs)
	}
	mu.Unlock()

	// 3. Unknown plugin ID returns an error.
	if err := migratePluginsCmd(t.Context(), c, "", []string{"nonexistent"}, &out, &errBuf); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found error for unknown plugin, got %v", err)
	}

	// 4. Revision gate rejects old daemons.
	oldNode := &protocol.Node{Id: "old", Name: "old-box", Revision: protocol.RevisionMetaPrompts - 1}
	oldClient := dialFakeDaemon(t, oldNode, func(s *transport.Stream, env *protocol.Envelope) {
		t.Errorf("unexpected RPC %s sent to old daemon", env.Type())
		_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected"})
	})
	if err := migratePluginsCmd(t.Context(), oldClient, "", nil, &out, &errBuf); err == nil || !strings.Contains(err.Error(), "protocol revision") {
		t.Fatalf("old daemon err = %v, want revision gate error", err)
	}
}

func TestPluginsMigrateRemoteNodeEmptyPromptAndImmediateStreaming(t *testing.T) {
	var (
		mu             sync.Mutex
		migNodeID      string
		runNodeIDs     []string
		openNodeIDs    []string
		failSecondOpen bool
		emptyOutput    bool
	)
	c := dialFakeDaemon(t, metaTestNode(), func(s *transport.Stream, env *protocol.Envelope) {
		switch env.Type() {
		case protocol.TypeListNodes:
			_ = s.Send(protocol.TypeNodes, env.GetId(), &protocol.Nodes{
				Nodes: []*protocol.Node{
					metaTestNode(),
					{Id: "peer-remote", Name: "remote-box", Revision: protocol.RevisionMetaPrompts},
				},
			})
		case protocol.TypeMigrateMetaPrompts:
			req, _ := protocol.Body[*protocol.MigrateMetaPrompts](env)
			mu.Lock()
			migNodeID = req.GetNodeId()
			mu.Unlock()
			_ = s.Send(protocol.TypeMetaPromptMigrationResult, env.GetId(), &protocol.MetaPromptMigrationResult{
				Items: []*protocol.MigrationItemInfo{
					{Kind: "plugin", Name: "plug-a", Path: "/remote/plugins/plug-a/plugin.toml", Status: "needs_agent"},
					{Kind: "plugin", Name: "plug-b", Path: "/remote/plugins/plug-b/plugin.toml", Status: "needs_agent"},
				},
			})
		case protocol.TypeRunMetaPrompt:
			req, _ := protocol.Body[*protocol.RunMetaPrompt](env)
			mu.Lock()
			runNodeIDs = append(runNodeIDs, req.GetNodeId())
			isEmpty := emptyOutput
			mu.Unlock()
			if len(req.GetSource()) == 0 || req.GetProjectDir() != "" {
				_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "expected builtin Source with empty ProjectDir"})
				return
			}
			outText := "Migrate " + req.GetArgs()
			if isEmpty {
				outText = "   \n  "
			}
			_ = s.Send(protocol.TypeMetaPromptEvent, env.GetId(), &protocol.MetaPromptEvent{
				Done:   true,
				Output: outText,
				Mode:   "prompt",
			})
		case protocol.TypeOpenSession:
			req, _ := protocol.Body[*protocol.OpenSession](env)
			mu.Lock()
			openNodeIDs = append(openNodeIDs, req.GetNodeId())
			shouldFail := failSecondOpen && req.GetName() == "migrate-plugin-plug-b"
			mu.Unlock()
			if shouldFail {
				_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "agent quota exceeded"})
				return
			}
			_ = s.Send(protocol.TypeSessionInfo, env.GetId(), &protocol.SessionInfo{
				Id:      "sess-" + req.GetName(),
				NodeId:  req.GetNodeId(),
				Agent:   req.GetAgent(),
				Profile: req.GetProfile(),
				Project: req.GetProject(),
			})
		default:
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected " + string(env.Type())})
		}
	})

	// 1. -node forwarding + immediate streaming output when plugin 2 fails:
	// plugin 1's session ID and attach command are already printed to stdout before error returns.
	failSecondOpen = true
	var out, errBuf bytes.Buffer
	err := migratePluginsCmd(t.Context(), c, "peer-remote", []string{"--with-agent", "claude"}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "plug-b") {
		t.Fatalf("expected error on plug-b, got %v", err)
	}
	if !strings.Contains(out.String(), "Started migration session sess-migrate-plugin-plug-a") || !strings.Contains(out.String(), "mako attach sess-migrate-plugin-plug-a") {
		t.Fatalf("plugin 1 session was lost on plugin 2 failure:\n%s", out.String())
	}
	mu.Lock()
	if migNodeID != "peer-remote" || len(runNodeIDs) != 2 || runNodeIDs[0] != "peer-remote" || runNodeIDs[1] != "peer-remote" || len(openNodeIDs) != 2 || openNodeIDs[0] != "peer-remote" || openNodeIDs[1] != "peer-remote" {
		mu.Unlock()
		t.Fatalf("nodeID not forwarded everywhere: mig=%q run=%v open=%v", migNodeID, runNodeIDs, openNodeIDs)
	}
	// 2. Empty expanded prompt fails cleanly without opening any session.
	failSecondOpen = false
	emptyOutput = true
	openNodeIDs = nil
	mu.Unlock()

	out.Reset()
	errBuf.Reset()
	err = migratePluginsCmd(t.Context(), c, "peer-remote", []string{"plug-a", "--with-agent", "claude"}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "empty expanded prompt") {
		t.Fatalf("expected empty expanded prompt error, got %v", err)
	}
	mu.Lock()
	if len(openNodeIDs) != 0 {
		mu.Unlock()
		t.Fatalf("must not open session on empty prompt, got %d opens", len(openNodeIDs))
	}
	mu.Unlock()
}

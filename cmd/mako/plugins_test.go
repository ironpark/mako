package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestPluginsInspect(t *testing.T) {
	t.Parallel()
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
		if err := plugins(t.Context(), nil, bad); err == nil {
			t.Fatalf("accepted invalid list args %q", bad)
		}
	}
	err := inspectPlugin(t.Context(), protocol.RevisionPluginInspection-1, nil, []string{"demo"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "upgrade and restart makod") {
		t.Fatalf("old daemon: %v", err)
	}
}

func TestPluginsLegacyDiagnostic(t *testing.T) {
	t.Parallel()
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

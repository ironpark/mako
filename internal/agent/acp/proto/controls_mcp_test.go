package proto

import (
	jsonv2 "encoding/json/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"

	"github.com/ironpark/mako/internal/agent"
)

func TestControlsV1V2Parity(t *testing.T) {
	t.Parallel()

	// Flat and grouped options across v1 and v2 produce identical normalized ConfigOptions.
	var v1Opts []acp1.SessionConfigOption
	if err := jsonv2.Unmarshal([]byte(`[
		{"type":"select","id":"mode-id","category":"mode","currentValue":"plan","options":[{"value":"default","name":"Default"},{"value":"plan","name":"Plan"}]},
		{"type":"select","id":"model-id","category":"model","currentValue":"claude","options":[{"group":"g","name":"Anthropic","options":[{"value":"claude","name":"Claude"},{"value":"sonnet","name":"Sonnet"}]}]},
		{"type":"select","id":"reasoning_effort","currentValue":"high","options":[{"value":"low","name":"Low"},{"value":"high","name":"High"}]}
	]`), &v1Opts); err != nil {
		t.Fatal(err)
	}
	var v2Opts []acp2.SessionConfigOption
	if err := jsonv2.Unmarshal([]byte(`[
		{"type":"select","configId":"mode-id","category":"mode","currentValue":"plan","options":[{"value":"default","name":"Default"},{"value":"plan","name":"Plan"}]},
		{"type":"select","configId":"model-id","category":"model","currentValue":"claude","options":[{"group":"g","name":"Anthropic","options":[{"value":"claude","name":"Claude"},{"value":"sonnet","name":"Sonnet"}]}]},
		{"type":"select","configId":"reasoning_effort","currentValue":"high","options":[{"value":"low","name":"Low"},{"value":"high","name":"High"}]}
	]`), &v2Opts); err != nil {
		t.Fatal(err)
	}

	n1 := NormalizeV1ConfigOptions(v1Opts)
	n2 := NormalizeV2ConfigOptions(v2Opts)
	if !reflect.DeepEqual(n1, n2) {
		t.Fatalf("v1/v2 config options parity mismatch:\nv1: %#v\nv2: %#v", n1, n2)
	}

	var modeOpt, modelOpt, effortOpt ConfigChoice
	var currentMode string
	ApplyConfigOptions(n1, &modeOpt, &modelOpt, &effortOpt, &currentMode)

	if modeOpt.ConfigID != "mode-id" || currentMode != "plan" || !slices.Equal(modeOpt.Values, []string{"default", "plan"}) {
		t.Fatalf("modeOpt = %#v currentMode = %q", modeOpt, currentMode)
	}
	if modelOpt.ConfigID != "model-id" || modelOpt.Current != "claude" || !slices.Equal(modelOpt.Values, []string{"claude", "sonnet"}) {
		t.Fatalf("modelOpt = %#v", modelOpt)
	}
	if effortOpt.ConfigID != "reasoning_effort" || effortOpt.Current != "high" || !slices.Equal(effortOpt.Values, []string{"low", "high"}) {
		t.Fatalf("effortOpt = %#v", effortOpt)
	}

	// Fallback ID option must NOT overwrite an already-populated category choice.
	ApplyConfigOptions([]ConfigOption{{ID: "mode", Current: "other", Values: []string{"other"}}}, &modeOpt, &modelOpt, &effortOpt, &currentMode)
	if modeOpt.ConfigID != "mode-id" || currentMode != "plan" {
		t.Fatalf("fallback ID unexpectedly overwrote categorized mode: %#v %q", modeOpt, currentMode)
	}

	// BuildModelInfos attaches efforts and deduplicates.
	models := BuildModelInfos(modelOpt, effortOpt)
	wantModels := []agent.ModelInfo{
		{ID: "claude", Name: "Claude", Efforts: []string{"low", "high"}},
		{ID: "sonnet", Name: "Sonnet", Efforts: []string{"low", "high"}},
	}
	if !reflect.DeepEqual(models, wantModels) {
		t.Fatalf("BuildModelInfos = %#v, want %#v", models, wantModels)
	}

	// Legacy v1 modes.
	if _, _, ok := NormalizeV1Modes(nil); ok {
		t.Fatal("NormalizeV1Modes(nil) should return false")
	}
	ids, cur, ok := NormalizeV1Modes(&acp1.SessionModeState{
		CurrentModeID: "plan",
		AvailableModes: []acp1.SessionMode{
			{ID: "default"},
			{ID: ""},
			{ID: "plan"},
		},
	})
	if !ok || cur != "plan" || !slices.Equal(ids, []string{"default", "plan"}) {
		t.Fatalf("NormalizeV1Modes = (%v, %q, %v)", ids, cur, ok)
	}

	// Commands parity & ToProtocolCommands.
	c1 := NormalizeV1Commands([]acp1.AvailableCommand{
		{Name: "/help", Description: "Show help", Input: &acp1.AvailableCommandInput{Hint: "topic"}},
		{Name: "plain", Description: "No slash"},
		{Name: ""},
	})
	c2 := NormalizeV2Commands([]acp2.AvailableCommand{
		acp2.NewAvailableCommand(acp2.AvailableCommandCommand{
			Name:        "/help",
			Description: "Show help",
			Input:       acp2.NewAvailableCommandInput(acp2.AvailableCommandInputText{Hint: "topic"}),
		}),
		acp2.NewAvailableCommand(acp2.AvailableCommandCommand{Name: "plain", Description: "No slash"}),
		acp2.NewAvailableCommand(acp2.AvailableCommandCommand{Name: ""}),
	})
	if !reflect.DeepEqual(c1, c2) {
		t.Fatalf("v1/v2 commands parity mismatch:\nv1: %#v\nv2: %#v", c1, c2)
	}
	protoCmds := ToProtocolCommands(c1)
	if len(protoCmds) != 2 || protoCmds[0].GetName() != "help" || protoCmds[0].GetArgs() != "topic" || protoCmds[0].GetSource() != "acp" {
		t.Fatalf("ToProtocolCommands = %#v", protoCmds)
	}
}

func TestMCPServerTranslationV1V2Parity(t *testing.T) {
	t.Parallel()

	absCmd := os.Args[0]
	if !filepath.IsAbs(absCmd) {
		var err error
		absCmd, err = filepath.Abs(absCmd)
		if err != nil {
			t.Fatal(err)
		}
	}
	servers := []agent.Server{
		{ID: "", Command: absCmd}, // skipped: empty ID
		{ID: "stdio-1", Command: absCmd, Args: []string{"--flag"}, Env: map[string]string{"B": "2", "A": "1"}},
		{ID: "stdio-1", Command: absCmd, Args: []string{"dup"}},                // skipped: duplicate ID
		{ID: "rel-missing", Command: "definitely-not-a-real-binary-xyz-12345"}, // v1 keeps, v2 skips
		{ID: "http-1", URL: "http://127.0.0.1:9999/mcp", BearerToken: "secret-tok"},
	}

	httpTrue := true
	v1 := BuildV1MCPServers(servers, &acp1.MCPCapabilities{HTTP: &httpTrue})
	v2 := BuildV2MCPServers(servers, &acp2.MCPCapabilities{
		Stdio: &acp2.MCPStdioCapabilities{},
		HTTP:  &acp2.MCPHTTPCapabilities{},
	})

	if len(v1) != 3 {
		t.Fatalf("v1 len = %d, want 3 (stdio-1, rel-missing, http-1)", len(v1))
	}
	if len(v2) != 2 {
		t.Fatalf("v2 len = %d, want 2 (stdio-1, http-1; rel-missing skipped)", len(v2))
	}

	// Verify stdio-1 env sorting & fields parity.
	s1 := v1[0].Variant().(acp1.MCPServerStdio)
	s2 := v2[0].Variant().(acp2.MCPServerStdio)
	if s1.Name != "stdio-1" || s2.Name != "stdio-1" || s1.Command != absCmd || string(s2.Command) != absCmd || !slices.Equal(s1.Args, s2.Args) {
		t.Fatalf("stdio parity mismatch: v1=%#v v2=%#v", s1, s2)
	}
	if len(s1.Env) != 2 || s1.Env[0].Name != "A" || s1.Env[1].Name != "B" ||
		len(s2.Env) != 2 || s2.Env[0].Name != "A" || s2.Env[1].Name != "B" {
		t.Fatalf("env sorting mismatch: v1=%#v v2=%#v", s1.Env, s2.Env)
	}

	// Verify HTTP Authorization header parity.
	h1 := v1[2].Variant().(acp1.MCPServerHTTP)
	h2 := v2[1].Variant().(acp2.MCPServerHTTP)
	if h1.URL != h2.URL || len(h1.Headers) != 1 || len(h2.Headers) != 1 ||
		h1.Headers[0].Name != "Authorization" || h1.Headers[0].Value != "Bearer secret-tok" ||
		h2.Headers[0].Name != "Authorization" || h2.Headers[0].Value != "Bearer secret-tok" {
		t.Fatalf("http parity mismatch: v1=%#v v2=%#v", h1, h2)
	}

	// Capability gating: nil caps on v1 still allows stdio (not HTTP); nil caps on v2 returns nil.
	v1Nil := BuildV1MCPServers(servers, nil)
	if len(v1Nil) != 2 {
		t.Fatalf("v1 nil caps len = %d, want 2 stdio servers", len(v1Nil))
	}
	if v2Nil := BuildV2MCPServers(servers, nil); v2Nil != nil {
		t.Fatalf("v2 nil caps = %#v, want nil", v2Nil)
	}
	// v2 HTTP-only caps excludes stdio.
	v2HTTPOnly := BuildV2MCPServers(servers, &acp2.MCPCapabilities{HTTP: &acp2.MCPHTTPCapabilities{}})
	if len(v2HTTPOnly) != 1 {
		t.Fatalf("v2 HTTP-only len = %d, want 1", len(v2HTTPOnly))
	}
}

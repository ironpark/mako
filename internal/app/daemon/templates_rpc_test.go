package daemon

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestRunTemplateRPC(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	off := false
	on := true
	cfg := config.Default()
	cfg.P2P.Disabled = true
	cfg.Discovery = config.Discovery{}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cfg.Agents = map[string]agentspec.Agent{
		"claude": {
			Command:       []string{exe},
			Enabled:       &on,
			AllowTemplate: &off,
			Profiles: []agentspec.Profile{
				{Name: "manual-only", AllowTemplate: &off},
				{Name: "auto", AllowTemplate: &on},
			},
		},
	}

	d := New(cfg, slog.New(slog.DiscardHandler))
	dctx, dcancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(dctx) }()
	t.Cleanup(func() {
		dcancel()
		<-done
	})
	select {
	case <-d.Ready():
	case err := <-done:
		t.Fatalf("daemon exited before ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not become ready")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c, err := client.Dial(ctx, d.Socket())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()

	// 1. Scripted template with args and builtins.
	res, err := c.RunTemplate(ctx, &protocol.RunTemplate{
		Name:     "calc",
		Source:   []byte("---\nargs: [{name: n, type: integer}]\n---\n```js\n`${args.n * 3} apples for ${vars.agent}`\n```\n"),
		Args:     "7",
		Builtins: map[string]string{"agent": "claude"},
	})
	if err != nil {
		t.Fatalf("RunTemplate calc: %v", err)
	}
	if got, want := res.GetOutput(), "21 apples for claude"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}

	// 2. Host mako.agents() snapshot exposes agent & profile template flags.
	res, err = c.RunTemplate(ctx, &protocol.RunTemplate{
		Name: "agents-check",
		Source: []byte("```js\n" +
			"const cat = await mako.agents();\n" +
			"const cl = cat.agents.find(a => a.name === 'claude');\n" +
			"return `${cat.nodeId}:${cl.allowTemplate}:${cl.profiles.map(p => p.name + '=' + p.allowTemplate).join(',')}`;\n" +
			"```\n"),
	})
	if err != nil {
		t.Fatalf("RunTemplate agents-check: %v", err)
	}
	if want := cfg.NodeID + ":false:manual-only=false,auto=true"; res.GetOutput() != want {
		t.Fatalf("agents output = %q, want %q", res.GetOutput(), want)
	}

	// 3. Disallowed default/profile rejected for mako.spawn / mako.ask.
	_, err = c.RunTemplate(ctx, &protocol.RunTemplate{
		Name:   "blocked-spawn",
		Source: []byte("```js\nawait mako.spawn({ agent: 'claude', prompt: 'hi' });\n```\n"),
	})
	if err == nil || !strings.Contains(err.Error(), "not enabled for prompt templates") {
		t.Fatalf("expected disallowed default agent error, got: %v", err)
	}

	_, err = c.RunTemplate(ctx, &protocol.RunTemplate{
		Name:   "blocked-profile",
		Source: []byte("```js\nawait mako.ask({ agent: 'claude', profile: 'manual-only', prompt: 'hi' });\n```\n"),
	})
	if err == nil || !strings.Contains(err.Error(), "not enabled for prompt templates") {
		t.Fatalf("expected disallowed profile error, got: %v", err)
	}

	// 4. Broken JS surfaces syntax error cleanly.
	_, err = c.RunTemplate(ctx, &protocol.RunTemplate{
		Name:   "broken",
		Source: []byte("```js\nconst = ;\n```\n"),
	})
	if err == nil {
		t.Fatal("expected JS syntax error for broken template")
	}
}

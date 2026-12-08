package plugin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// An ask with a checkout runs in a temporary checkout of that commit of
// its folder's repository, taken away after; one whose commit cannot be
// checked out fails without asking the agent.
func TestAskRunsInACheckout(t *testing.T) {
	var mu sync.Mutex
	var made, removed []string
	saved := tempCheckout
	tempCheckout = func(_ context.Context, root, commit string) (string, func(), error) {
		if commit == "badc0de" {
			return "", nil, errors.New("no such commit")
		}
		dir := fmt.Sprintf("/tmp/checkout-of-%s-at-%s", strings.Trim(root, "/"), commit)
		mu.Lock()
		made = append(made, dir)
		mu.Unlock()
		return dir, func() {
			mu.Lock()
			removed = append(removed, dir)
			mu.Unlock()
		}, nil
	}
	t.Cleanup(func() { tempCheckout = saved })

	asksHost := &fakeAsks{
		choices: []AgentChoice{{Agent: "claude", Installed: true, Askable: true}},
		answer:  func(q AgentQuestion) (string, error) { return "in " + q.Root, nil },
	}
	r := startRig(t, Config{
		Limits: testLimits,
		Asks:   asksHost,
		Projects: func() []ProjectRoots {
			return []ProjectRoots{{ID: "p1", Name: "Alpha", Roots: []string{"/alpha"}}}
		},
		ResolveScope: func(scopeKey string) ScopeContext {
			return ScopeContext{Scope: "project", ScopeKey: scopeKey, ProjectID: "p1", ProjectName: "Alpha", Roots: []string{"/alpha"}}
		},
	})
	r.write("ask-co", map[string]string{
		ManifestName: manifest("ask-co", []string{"agents:ask", "storage"}, `
[[contributes.command]]
id = "bad"
title = "Bad"

[[contributes.command]]
id = "odd"
title = "Odd"
`),
		"main.js": `let mako;
async function note(line) {
  const kept = await mako.storage.getItem({ key: "seen" });
  await mako.storage.setItem({ key: "seen", value: (kept.found ? kept.value + ";" : "") + line });
}
export default {
  activate(m) {
    mako = m;
    m.blocks.register("ui", { state: {}, render: (s, ui) => ui.text("ok") });
    m.commands.register("go", (ctx) => ctx.agents.ask({ agent: "claude", project: "p1", prompt: "Guide it", tag: "go", checkout: "ABC1234" }));
    m.commands.register("bad", (ctx) => ctx.agents.ask({ agent: "claude", project: "p1", prompt: "Guide it", tag: "bad", checkout: "badc0de" }));
    m.commands.register("odd", async (ctx) => {
      try {
        await ctx.agents.ask({ agent: "claude", project: "p1", prompt: "Guide it", checkout: "--help" });
      } catch (e) {
        await note("refused");
      }
    });
    m.events.on("job.completed", async ({payload:ev}) => note("ans:" + ev.tag + ":" + ev.result.value.output));
    m.events.on("job.failed", async ({payload:ev}) => note("fail:" + ev.tag + ":" + (ev.error.reason || ev.error.code) + ":" + ev.error.message));
  },
};`,
	})
	r.state("ask-co", protocol.PluginWaiting)
	r.grant("ask-co")

	run := func(cmd string) {
		t.Helper()
		if _, err := r.act(&protocol.PluginAction{PluginId: "ask-co", Op: protocol.PluginRun, Command: cmd, Scope: "project:p1"}); err != nil {
			t.Fatal(err)
		}
	}
	run("go")
	ask := r.ask("ask-co")
	if _, err := r.act(&protocol.PluginAction{PluginId: "ask-co", Op: protocol.PluginAllowAgent, Key: ask.GetId(), Value: protocol.AgentAlways}); err != nil {
		t.Fatal(err)
	}
	r.waitSeen("ask-co", "ans:go:in /tmp/checkout-of-alpha-at-abc1234")
	mu.Lock()
	if len(made) != 1 || len(removed) != 1 || removed[0] != made[0] {
		t.Fatalf("made %v, removed %v", made, removed)
	}
	mu.Unlock()

	run("bad")
	r.waitSeenEnd("ask-co", "fail:bad:failed:cannot check out badc0de: no such commit")
	if n := len(asksHost.recordedAsks()); n != 1 {
		t.Fatalf("the agent was asked %d times, want once", n)
	}
	run("odd")
	r.waitSeenEnd("ask-co", "refused")
}

// An ask its host refuses, such as one of an agent that can't run in the
// sandbox of the folder asked about, makes no checkout of that folder:
// refused when asked, or, when the folder's floor rose while it waited to
// be allowed, as it runs. The floor is the folder's, not the checkout's.
func TestARefusedAskMakesNoCheckout(t *testing.T) {
	var made atomic.Int64
	saved := tempCheckout
	tempCheckout = func(context.Context, string, string) (string, func(), error) {
		made.Add(1)
		return "/tmp/checkout", func() {}, nil
	}
	t.Cleanup(func() { tempCheckout = saved })

	agents := &sandboxFloorFakeAgents{floors: map[string]string{"/alpha": agentspec.SandboxWorkspace}}
	asksHost := &fakeAsks{
		choices: []AgentChoice{{Agent: "remote", Installed: true, Askable: true}},
		check: func(q AgentQuestion) error {
			if q.MinSandbox != "" {
				return errors.New("cannot run sandboxed")
			}
			return nil
		},
	}
	r := startRig(t, Config{
		Limits: testLimits,
		Asks:   asksHost,
		Agents: agents,
		Projects: func() []ProjectRoots {
			return []ProjectRoots{{ID: "p1", Name: "Alpha", Roots: []string{"/alpha"}}}
		},
		ResolveScope: func(scopeKey string) ScopeContext {
			return ScopeContext{Scope: "project", ScopeKey: scopeKey, ProjectID: "p1", ProjectName: "Alpha", Roots: []string{"/alpha"}}
		},
	})
	r.write("ask-floor", map[string]string{
		ManifestName: manifest("ask-floor", []string{"agents:ask", "storage"}, ""),
		"main.js": `let mako;
async function note(line) {
  const kept = await mako.storage.getItem({ key: "seen" });
  await mako.storage.setItem({ key: "seen", value: (kept.found ? kept.value + ";" : "") + line });
}
export default {
  activate(m) {
    mako = m;
    m.blocks.register("ui", { state: {}, render: (s, ui) => ui.text("ok") });
    m.commands.register("go", async (ctx) => {
      try {
        await ctx.agents.ask({ agent: "remote", project: "p1", prompt: "Guide it", tag: "go", checkout: "abc1234" });
      } catch (e) {
        await note("refused");
      }
    });
    m.events.on("job.failed", async ({payload:ev}) => note("fail:" + ev.tag + ":" + ev.error.message));
  },
};`,
	})
	r.state("ask-floor", protocol.PluginWaiting)
	r.grant("ask-floor")
	run := func() {
		t.Helper()
		if _, err := r.act(&protocol.PluginAction{PluginId: "ask-floor", Op: protocol.PluginRun, Command: "go", Scope: "project:p1"}); err != nil {
			t.Fatal(err)
		}
	}

	run()
	r.waitSeenEnd("ask-floor", "refused")
	asksHost.mu.Lock()
	first := asksHost.checked[0]
	asksHost.mu.Unlock()
	if first.Root != "/alpha" || first.MinSandbox != agentspec.SandboxWorkspace {
		t.Fatalf("checked %+v, want the folder's root and floor", first)
	}

	agents.mu.Lock()
	delete(agents.floors, "/alpha")
	agents.mu.Unlock()
	run()
	ask := r.ask("ask-floor")
	agents.mu.Lock()
	agents.floors["/alpha"] = agentspec.SandboxWorkspace
	agents.mu.Unlock()
	if _, err := r.act(&protocol.PluginAction{PluginId: "ask-floor", Op: protocol.PluginAllowAgent, Key: ask.GetId(), Value: protocol.AgentAlways}); err != nil {
		t.Fatal(err)
	}
	r.waitSeenEnd("ask-floor", "fail:go:cannot run sandboxed")
	if n := made.Load(); n != 0 {
		t.Fatalf("refused asks made %d checkouts", n)
	}
	if n := len(asksHost.recordedAsks()); n != 0 {
		t.Fatalf("the agent was asked %d times", n)
	}
}

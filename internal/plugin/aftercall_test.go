package plugin

import (
	"context"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A handler's change shows before the load it asks for ends: the block is
// drawn as the handler left it, then again once loaded.
func TestEventShowsBeforeItsLoad(t *testing.T) {
	r := startRig(t, Config{Limits: testLimits})
	r.write("p", map[string]string{
		ManifestName: manifest("p", nil, ""),
		"main.js": `export default {
  activate(m) {
    m.blocks.register("ui", {
      state: { phase: "idle" },
      load(s) {
        if (s.phase !== "tapped") return;
        const until = Date.now() + 600;
        while (Date.now() < until) {}
        s.phase = "loaded";
      },
      render: (s, ui) => ui.column([ui.button("go", { key: "go", onTap: ["go"] }), ui.text(s.phase, { key: "phase" })]),
      on: { go(s) { s.phase = "tapped"; m.blocks.reload("ui"); } },
    });
  },
};`,
	})
	r.info("p", func(p *protocol.PluginInfo) bool {
		return p.GetState() == protocol.PluginReady || p.GetState() == protocol.PluginRunning
	})
	w := r.watch("plugin:p/ui")
	w.until("the idle block", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, "idle") })

	var wg sync.WaitGroup
	wg.Add(1)
	start := time.Now()
	var evErr error
	go func() {
		defer wg.Done()
		_, evErr = r.event("plugin:p/ui", "/go", protocol.UiTap, "")
	}()
	w.until("the tap", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, "tapped") })
	if d := time.Since(start); d > 400*time.Millisecond {
		t.Fatalf("the tap showed after %v, behind its load", d)
	}
	w.until("the load", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, "loaded") })
	wg.Wait()
	if evErr != nil {
		t.Fatal(evErr)
	}
}

// When load() transitions a block's refresh getter from 0 to >0, the Go host
// immediately updates the instance's refresh schedule after load() so tick()
// runs the next load without any external event; once load() clears refresh
// back to 0, subsequent ticks stop reloading.
func TestHostUpdatesRefreshScheduleAfterLoad(t *testing.T) {
	t.Parallel()
	r := startRig(t, Config{Limits: testLimits})
	r.write("p", map[string]string{
		ManifestName: manifest("p", nil, ""),
		"main.js": `export default {
  activate(m) {
    let pending = false;
    m.blocks.register("ui", {
      state: { loads: 0 },
      get refresh() { return pending ? 15 : 0; },
      load(s) {
        s.loads++;
        pending = s.loads === 1;
      },
      render: (s, ui) => ui.text("loads=" + s.loads, { key: "loads" }),
    });
  },
};`,
	})
	r.info("p", func(p *protocol.PluginInfo) bool {
		return p.GetState() == protocol.PluginReady || p.GetState() == protocol.PluginRunning
	})
	w := r.watch("plugin:p/ui")
	w.until("initial load", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, "loads=1") })

	if got := r.m.BlockRefresh("plugin:p/ui", ""); got != minRefresh {
		t.Fatalf("BlockRefresh after initial load = %v, want %v", got, minRefresh)
	}

	p, ok := r.m.plugin("p")
	if !ok {
		t.Fatal("plugin p not found")
	}
	// Simulate the refresh interval elapsing on the actor goroutine and run tick().
	if err := p.do(t.Context(), func() error {
		key := instanceKeyOf("ui", "", "")
		p.mu.Lock()
		in := p.inst[key]
		in.lastLoad = in.lastLoad.Add(-minRefresh - time.Second)
		p.mu.Unlock()
		p.tick()
		return nil
	}); err != nil {
		t.Fatalf("p.do tick: %v", err)
	}

	w.until("scheduled reload", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, "loads=2") })
	if got := r.m.BlockRefresh("plugin:p/ui", ""); got != 0 {
		t.Fatalf("BlockRefresh after checks complete = %v, want 0", got)
	}

	// A further tick after refresh returned to 0 must not trigger another load.
	if err := p.do(t.Context(), func() error {
		key := instanceKeyOf("ui", "", "")
		p.mu.Lock()
		in := p.inst[key]
		in.lastLoad = in.lastLoad.Add(-time.Hour)
		p.mu.Unlock()
		p.tick()
		return nil
	}); err != nil {
		t.Fatalf("p.do second tick: %v", err)
	}
	if got := r.m.BlockRefresh("plugin:p/ui", ""); got != 0 {
		t.Fatalf("BlockRefresh after idle tick = %v, want 0", got)
	}
	p.mu.Lock()
	in := p.inst[instanceKeyOf("ui", "", "")]
	tree := in.tree
	p.mu.Unlock()
	if tree == nil || !hasText(tree.Root, "loads=2") {
		t.Fatalf("expected loads to remain 2 after refresh cleared to 0")
	}
}

// A block goes on loading at its refresh interval through an outage longer than
// Limits.Failures loads, which neither ends its refreshes nor its plugin.
func TestRefreshGoesOnAfterFailedLoads(t *testing.T) {
	t.Parallel()
	r := newRig(t, testLimits, nil)
	r.write("p", map[string]string{
		ManifestName: manifest("p", nil, ""),
		"main.js": `let loads = 0;
export default {
  activate(m) {
    m.blocks.register("ui", {
      refresh: 15,
      async load() {
        loads++;
        if (loads > 1 && loads < 6) throw new Error("network down");
      },
      render: (s, ui) => ui.text("loads=" + loads),
    });
  },
};`,
	})
	w := r.watch("plugin:p/ui")
	w.until("the first load", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, "loads=1") })
	p, _ := r.m.plugin("p")
	tick := func(since time.Duration) {
		t.Helper()
		if err := p.do(t.Context(), func() error {
			p.mu.Lock()
			in := p.inst[instanceKeyOf("ui", "", "")]
			in.lastLoad = in.lastLoad.Add(-since)
			p.mu.Unlock()
			p.tick()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for range 5 {
		tick(minRefresh)
		tick(0) // a load that failed waits its interval too
	}
	w.until("the load after the outage", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, "loads=6") })
	if state, why := p.state(); state != protocol.PluginRunning {
		t.Fatalf("the plugin is %s: %s", state, why)
	}
}

func TestFirstRenderCanRequestReload(t *testing.T) {
	t.Parallel()
	r := newRig(t, testLimits, nil)
	r.write("initial", map[string]string{ManifestName: manifest("initial", nil, ""), "main.js": `export default {
	  activate(m) {
	    m.blocks.register("ui",{
	      state:{loads:0,requested:false},
	      load(s){s.loads++;},
	      render(s,ui,ctx){
	        if(!s.requested){s.requested=true;ctx.reload();}
	        return ui.text("loads="+s.loads);
	      }
	    });
	  }
	}`})
	r.watch("plugin:initial/ui").until("reload from first render", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, "loads=2") })
}

func TestRenderRejectsHostCalls(t *testing.T) {
	t.Parallel()
	r := newRig(t, testLimits, nil)
	r.write("draw", map[string]string{ManifestName: manifest("draw", nil, ""), "main.js": `export default {
	  activate(m) {
	    m.blocks.register("ui",{async render(s,ui){
	      try { await m.window.toast({message:"from render"}); }
	      catch(e) { return ui.text([e.name,e.code,e.reason,e.message].join("/")); }
	      return ui.text("render made a host call");
	    }});
	  }
	}`})
	r.watch("plugin:draw/ui").until("structured render error", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(n, "MakoError/invalid-argument/render_host_call/render may not call the Host API")
	})
}

func TestClosedMountDefersExplicitReload(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	key, _, _ := p.subscribe("panel", "project:x", "", View{})
	in := p.inst[key]
	in.loaded = true
	p.unsubscribe(key, View{})
	p.pendingReloads = []*hostapi.BlockInstance{{BlockId: "panel", Scope: "project:x"}}
	p.finishCall(func([]string) { t.Fatal("drew a closed block") }, nil)
	if in.loaded || len(p.pendingReloads) > 0 {
		t.Fatal("reload was not deferred until the next mount")
	}
}

type gitSubscriptionRuntime struct{}

func (gitSubscriptionRuntime) close() {}

func (gitSubscriptionRuntime) invoke(context.Context, string, ...any) (string, error) {
	return `{"output":{"kind":"text","text":"loaded"},"subscribes":[{"topic":"git.changed","target":"/repo"}]}`, nil
}

func TestUnmountDuringInitialLoad(t *testing.T) {
	t.Parallel()
	g := &delayedWatchPolicy{newFakeGitHost(), make(chan struct{}), make(chan struct{})}
	p := mailboxPlugin(t)
	p.m.cfg.Git = g
	p.rt = gitSubscriptionRuntime{}
	key, _, _ := p.subscribe("panel", "", "", View{})
	in := p.inst[key]
	done := make(chan struct{})
	go func() { defer close(done); p.load(in) }()
	<-g.checking
	p.unsubscribe(key, View{})
	close(g.proceed)
	<-done
	if in.loaded || in.err != "" || p.failures != 0 || p.busWanted("git.changed") {
		t.Fatalf("closed during load: loaded=%v error=%q failures=%d", in.loaded, in.err, p.failures)
	}
	g.fakeGitHost.allowed[GitTarget{Path: "/repo"}] = true
	p.m.cfg.Git = g.fakeGitHost
	p.subscribe("panel", "", "", View{})
	p.show(key)
	if !in.loaded || in.err != "" || !p.busWanted("git.changed") {
		t.Fatal("next mount did not acquire its subscription")
	}
}

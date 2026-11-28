package plugin

import (
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/protocol"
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

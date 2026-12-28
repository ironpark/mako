package plugin

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// hold keeps the plugin's actor busy until the function it gives is called.
func (r *rig) hold(id string) (*plugin, func()) {
	r.t.Helper()
	p, ok := r.m.plugin(id)
	if !ok {
		r.t.Fatalf("no plugin %s", id)
	}
	started, release := make(chan struct{}), make(chan struct{})
	if !p.post(func() { close(started); <-release }) {
		r.t.Fatal("the plugin's queue is full")
	}
	<-started
	return p, func() { close(release) }
}

// queued waits for n jobs to wait in the plugin's queue.
func (r *rig) queued(p *plugin, n int) {
	r.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); len(p.jobs) < n; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatalf("%d jobs queued, want %d", len(p.jobs), n)
		}
	}
}

// What the user or an agent was told failed does not happen later, when they
// may have asked for it again.
func TestCallsGivenUpWhileQueuedDoNotRun(t *testing.T) {
	t.Parallel()
	r := newRig(t, testLimits, nil)
	r.write("count", map[string]string{
		ManifestName: manifest("count", nil, "[[contributes.tool]]\nid = \"bump\"\ndescription = \"counts\"\n"),
		"main.js": `let n = 0; export default { activate(m) {
  m.blocks.register("ui", { on: { inc() { n++; } }, render: (s, ui) => ui.button("n=" + n, { key: "inc", onTap: ["inc"] }) });
  m.commands.register("go", () => { n++; });
  m.tools.register("bump", () => { n++; return String(n); });
} }`,
	})
	w := r.watch("plugin:count/ui")
	tree := w.until("n=0", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, "n=0") })
	node := find(tree, "n=0").GetId()
	calls := map[string]func(ctx context.Context) error{
		"event": func(ctx context.Context) error {
			_, err := r.m.Event(ctx, &protocol.BlockEvent{Block: "plugin:count/ui", Node: node, Kind: protocol.UiTap})
			return err
		},
		"command": func(ctx context.Context) error {
			_, err := r.m.Act(ctx, &protocol.PluginAction{PluginId: "count", Op: protocol.PluginRun, Command: "go"})
			return err
		},
		"tool": func(ctx context.Context) error {
			_, err := r.m.CallTool(ctx, "count", "bump", nil)
			return err
		},
	}
	p, release := r.hold("count")
	ctx, cancel := context.WithCancel(t.Context())
	res := make(chan error, len(calls))
	for _, call := range calls {
		go func() { res <- call(ctx) }()
	}
	r.queued(p, len(calls))
	cancel()
	for range calls {
		if err := <-res; !errors.Is(err, context.Canceled) {
			t.Fatalf("a call given up ended with %v", err)
		}
	}
	release()
	if out, err := r.m.CallTool(t.Context(), "count", "bump", nil); err != nil || out != `"1"` && out != "1" {
		t.Fatalf("the first call to run counted %s, %v", out, err)
	}
}

func TestFolderChangeIsReadHoweverFullTheQueue(t *testing.T) {
	t.Parallel()
	r := newRig(t, testLimits, nil)
	r.write("sat", map[string]string{ManifestName: manifest("sat", nil, ""), "main.js": block(``, `ui.text("v1")`)})
	w := r.watch("plugin:sat/ui")
	w.until("v1", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, "v1") })
	p, release := r.hold("sat")
	for p.post(func() {}) {
	}
	r.write("sat", map[string]string{"main.js": block(``, `ui.text("v2")`)})
	changed := fingerprint(r.dir, "sat")
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		p.mu.Lock()
		seen := p.folder == changed
		p.mu.Unlock()
		if seen {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the change was not seen")
		}
	}
	release()
	w.until("v2", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, "v2") })
}

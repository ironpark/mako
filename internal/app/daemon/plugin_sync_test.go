package daemon

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestPluginDBSyncAcrossMesh verifies end-to-end P2P SQLite CRDT sync between
// two mutually trusted daemons over IVNP: writing a synced row on node A
// propagates automatically to node B and updates node B's live watched block.
func TestPluginDBSyncAcrossMesh(t *testing.T) {
	a := meshDaemon(t, "a")
	b := meshDaemon(t, "b", p2pAddr(a))
	letIn(t, a, b)
	letIn(t, b, a)

	ca := dialDaemon(t, a)
	cb := dialDaemon(t, b)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	files := map[string]string{
		"plugin.toml": `id = "syncboard"
version = "0.1.0"
publisher = "test"
api = 2
entry = "main.js"
permissions = ["db", "db:sync"]

[[contributes.block]]
id = "board"
title = "Sync Board"
scope = "project"
`,
		"main.js": `async function listItems(ctx) {
  await ctx.db.syncEnable("cards");
  const q = await ctx.db.query("SELECT id, json_extract(doc, '$.title') AS title FROM cards WHERE deleted = 0 ORDER BY id");
  return q.rows;
}
export default {
  activate(m) {
    m.blocks.register("board", {
      state: { cards: [] },
      subscribes: [{ topic: "db.synced", reload: true }],
      async load(s, ctx) {
        s.cards = await listItems(ctx);
      },
      render: (s, ui) => ui.column([
        ui.button("Add", { key: "add", onTap: ["add"] }),
        ...s.cards.map((c) => ui.text(c.id + ":" + c.title, { key: c.id })),
      ]),
      on: {
        async add(s, ctx) {
          await ctx.db.syncEnable("cards");
          await ctx.db.syncPut("cards", "card-1", { title: "Synced over IVNP" });
          s.cards = await listItems(ctx);
        },
      },
    });
  },
};`,
	}

	writePlugin(t, a, "syncboard", files)
	writePlugin(t, b, "syncboard", files)

	for _, c := range []*struct {
		name string
		cli  interface {
			Plugins(context.Context) (*protocol.Plugins, error)
			PluginAction(context.Context, *protocol.PluginAction) (*protocol.PluginDone, error)
		}
	}{{"a", ca}, {"b", cb}} {
		waitFor(t, "plugin listed on "+c.name, func() bool {
			list, err := c.cli.Plugins(ctx)
			return err == nil && findPlugin(list.GetPlugins(), "syncboard") != nil
		})
		if _, err := c.cli.PluginAction(ctx, &protocol.PluginAction{PluginId: "syncboard", Op: protocol.PluginGrant}); err != nil {
			t.Fatal(err)
		}
	}

	scope := "project:repo:github.com/ironpark/mako"
	updatesA := make(chan *protocol.BlockUpdate, 16)
	updatesB := make(chan *protocol.BlockUpdate, 16)
	go func() {
		_ = ca.WatchBlockScoped(ctx, "plugin:syncboard/board", scope, func(u *protocol.BlockUpdate) { updatesA <- u })
	}()
	go func() {
		_ = cb.WatchBlockScoped(ctx, "plugin:syncboard/board", scope, func(u *protocol.BlockUpdate) { updatesB <- u })
	}()

	waitText := func(ch <-chan *protocol.BlockUpdate, tree **protocol.UiNode, want string) {
		t.Helper()
		if *tree != nil && uiHasText(*tree, want) {
			return
		}
		for {
			select {
			case u := <-ch:
				if u.GetTree() != nil {
					*tree = u.GetTree()
				} else if len(u.GetOps()) > 0 && *tree != nil {
					next, err := protocol.ApplyUi(*tree, u.GetOps())
					if err != nil {
						t.Fatal(err)
					}
					*tree = next
				}
				if *tree != nil && uiHasText(*tree, want) {
					return
				}
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %q; last tree = %v", want, *tree)
			}
		}
	}

	var treeA, treeB *protocol.UiNode
	waitText(updatesA, &treeA, "Add")
	waitText(updatesB, &treeB, "Add")

	// Tap Add on node A -> writes CRDT row to SQLite and replicates to node B!
	if _, err := ca.BlockEvent(ctx, &protocol.BlockEvent{
		Block: "plugin:syncboard/board",
		Scope: scope,
		Node:  "/add",
		Kind:  protocol.UiTap,
	}); err != nil {
		t.Fatal(err)
	}
	waitText(updatesA, &treeA, "card-1:Synced over IVNP")
	waitText(updatesB, &treeB, "card-1:Synced over IVNP")

	// Local front-end calling TypeSyncPluginDB directly must be refused.
	env, err := protocol.Encode(protocol.TypeSyncPluginDB, "1", &protocol.SyncPluginDB{})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.dispatch(ctx, nil, env, false); err == nil || !strings.Contains(err.Error(), "mutually trusted peer") {
		t.Fatalf("non-peer sync call: got %v, want peer-only refusal", err)
	}
}

// TestPluginDBSyncPagesAcrossMesh: two daemons whose union of synced rows
// exceeds one bucket chunk and one page converge over real IVNP streams,
// each exchange carrying several messages.
func TestPluginDBSyncPagesAcrossMesh(t *testing.T) {
	a := meshDaemon(t, "a")
	b := meshDaemon(t, "b", p2pAddr(a))
	letIn(t, a, b)
	letIn(t, b, a)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	files := map[string]string{
		"plugin.toml": `id = "bulk"
version = "0.1.0"
publisher = "test"
api = 2
entry = "main.js"
permissions = ["db", "db:sync"]
`,
		"main.js": `export default { activate(m) {} };`,
	}
	for _, d := range []*Daemon{a, b} {
		writePlugin(t, d, "bulk", files)
		c := dialDaemon(t, d)
		waitFor(t, "plugin listed", func() bool {
			list, err := c.Plugins(ctx)
			return err == nil && findPlugin(list.GetPlugins(), "bulk") != nil
		})
		if _, err := c.PluginAction(ctx, &protocol.PluginAction{PluginId: "bulk", Op: protocol.PluginGrant}); err != nil {
			t.Fatal(err)
		}
	}

	// Seed each node with 1,500 rows of its own, as if written by a third
	// node: 3,000 rows of ~1.5 KB, past one 2,000-row chunk and one page.
	scope := "project:repo:github.com/ironpark/mako"
	doc := `{"pad":"` + strings.Repeat("x", 1500) + `"}`
	for _, n := range []struct {
		d    *Daemon
		name string
	}{{a, "a"}, {b, "b"}} {
		for start := 0; start < 1500; start += 500 {
			bucket := &protocol.PluginSyncBucket{PluginId: "bulk", Scope: scope}
			for i := start; i < start+500; i++ {
				bucket.Rows = append(bucket.Rows, &protocol.PluginSyncRow{
					Table: "items", Id: fmt.Sprintf("%s-%04d", n.name, i), Doc: doc,
					Clock: &protocol.HLC{WallTime: time.Now().UnixMilli(), NodeId: "seed-" + n.name},
				})
			}
			if !n.d.plugins.MergeSyncBundle(&protocol.PluginSyncBundle{Buckets: []*protocol.PluginSyncBucket{bucket}}) {
				t.Fatalf("seeding %s merged nothing", n.name)
			}
		}
	}
	if bytes.Equal(a.plugins.SyncDigest(), b.plugins.SyncDigest()) {
		t.Fatal("seeded nodes already agree")
	}
	waitForWithin(t, 45*time.Second, "plugin DB digests to converge", func() bool {
		da := a.plugins.SyncDigest()
		return da != nil && bytes.Equal(da, b.plugins.SyncDigest())
	})
	for _, d := range []*Daemon{a, b} {
		var rows int
		for page, err := range d.plugins.SyncPages(nil) {
			if err != nil {
				t.Fatal(err)
			}
			for _, bk := range page.GetBuckets() {
				rows += len(bk.GetRows())
			}
		}
		if rows != 3000 {
			t.Fatalf("converged node holds %d rows, want 3000", rows)
		}
	}
}

func uiHasText(n *protocol.UiNode, want string) bool {
	if n == nil {
		return false
	}
	if strings.Contains(n.GetText(), want) {
		return true
	}
	for _, c := range n.GetChildren() {
		if uiHasText(c, want) {
			return true
		}
	}
	return false
}

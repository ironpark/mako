package plugin

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestDBSQLSandboxGuardrails(t *testing.T) {
	// Read-only Query must reject DML/DDL, multi-statement, PRAGMA, ATTACH.
	badQueries := []string{
		"",
		"INSERT INTO t VALUES (1)",
		"DELETE FROM t",
		"DROP TABLE t",
		"PRAGMA user_version",
		"ATTACH DATABASE '/tmp/evil.db' AS evil",
		"SELECT 1; DROP TABLE t",
		"WITH x AS (SELECT 1) DELETE FROM t",
		"SELECT load_extension('evil.so')",
		"SELECT 1 /* unterminated",
	}
	for _, sql := range badQueries {
		if err := checkSQL(sql, true); err == nil {
			t.Errorf("checkSQL(%q, readOnly=true) unexpectedly succeeded", sql)
		}
	}

	// Exec/Batch must reject ATTACH, PRAGMA, VACUUM, transactions, multi-stmt, and internal _mako_sync mutation.
	badExecs := []string{
		"",
		"ATTACH DATABASE '/tmp/evil.db' AS evil",
		"DETACH DATABASE evil",
		"PRAGMA trusted_schema = ON",
		"VACUUM",
		"REINDEX",
		"BEGIN TRANSACTION",
		"COMMIT",
		"CREATE TABLE a (id INT); CREATE TABLE b (id INT)",
		"DELETE FROM _mako_sync",
		"INSERT INTO _mako_sync_meta (k, v) VALUES ('a', 'b')",
		`UPDATE "_mako_sync_tables" SET name = 'x'`,
		"SELECT load_extension('x')",
	}
	for _, sql := range badExecs {
		if err := checkSQL(sql, false); err == nil {
			t.Errorf("checkSQL(%q, readOnly=false) unexpectedly succeeded", sql)
		}
	}

	// Valid queries & statements must pass, including semicolons inside string literals.
	goodQueries := []string{
		"SELECT 1",
		"SELECT 'a; DROP TABLE t' AS s",
		"WITH cte AS (SELECT id FROM items) SELECT * FROM cte -- comment",
		"SELECT id, json_extract(doc, '$.title') FROM cards WHERE deleted = 0;",
	}
	for _, sql := range goodQueries {
		if err := checkSQL(sql, true); err != nil {
			t.Errorf("checkSQL(%q, readOnly=true) failed: %v", sql, err)
		}
	}
	goodExecs := []string{
		"CREATE TABLE IF NOT EXISTS notes (id TEXT PRIMARY KEY, body TEXT)",
		"CREATE VIRTUAL TABLE IF NOT EXISTS notes_fts USING fts5(title, body)",
		"INSERT INTO notes VALUES (?, ?)",
	}
	for _, sql := range goodExecs {
		if err := checkSQL(sql, false); err != nil {
			t.Errorf("checkSQL(%q, readOnly=false) failed: %v", sql, err)
		}
	}
}

func TestDBQueryExecBatchFTS5AndScopeIsolation(t *testing.T) {
	ctx := context.Background()
	store := newDBStore(filepath.Join(t.TempDir(), "db"), defaultDBQuota, newSyncClock("node-a"), nil)
	defer store.closeAll()

	scopeA := "project:repo:github.com/ironpark/mako"
	scopeB := "project:repo:github.com/ironpark/ggui"

	// Create table + FTS5 index in scope A and insert via atomic Batch.
	if _, err := store.batch(ctx, scopeA, []*hostapi.DbStatement{
		{Sql: `CREATE TABLE notes (id TEXT PRIMARY KEY, title TEXT NOT NULL, score INTEGER NOT NULL)`},
		{Sql: `CREATE VIRTUAL TABLE notes_fts USING fts5(title)`},
		{Sql: `INSERT INTO notes VALUES (?, ?, ?)`, ParamsJson: []string{`"n1"`, `"SQLite P2P Sync"`, `10`}},
		{Sql: `INSERT INTO notes_fts VALUES (?)`, ParamsJson: []string{`"SQLite P2P Sync"`}},
		{Sql: `INSERT INTO notes VALUES (?, ?, ?)`, ParamsJson: []string{`"n2"`, `"Kanban Drag Drop"`, `20`}},
		{Sql: `INSERT INTO notes_fts VALUES (?)`, ParamsJson: []string{`"Kanban Drag Drop"`}},
	}); err != nil {
		t.Fatal(err)
	}

	// Verify atomic batch rollback when a later statement fails.
	if _, err := store.batch(ctx, scopeA, []*hostapi.DbStatement{
		{Sql: `INSERT INTO notes VALUES (?, ?, ?)`, ParamsJson: []string{`"n3"`, `"Should Rollback"`, `30`}},
		{Sql: `INSERT INTO notes VALUES (?, ?, ?)`, ParamsJson: []string{`"n1"`, `"Duplicate PK"`, `40`}},
	}); err == nil {
		t.Fatal("expected duplicate PK batch to fail")
	}

	// FTS5 query returns matching row; rolled-back n3 is absent.
	res, err := store.query(ctx, scopeA, `SELECT title FROM notes_fts WHERE notes_fts MATCH ?`, []string{`"SQLite"`})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.RowsJson) != 1 || !strings.Contains(res.RowsJson[0], "SQLite P2P Sync") {
		t.Fatalf("fts query = %+v", res)
	}
	cnt, err := store.query(ctx, scopeA, `SELECT COUNT(*) AS c FROM notes`, nil)
	if err != nil || len(cnt.RowsJson) != 1 || cnt.RowsJson[0] != "[2]" {
		t.Fatalf("count = %+v, err = %v", cnt, err)
	}

	// Scope B is an independent SQLite file (notes table doesn't exist there).
	if _, err := store.query(ctx, scopeB, `SELECT * FROM notes`, nil); err == nil {
		t.Fatal("expected scope B to be isolated from scope A")
	}
	if store.used() <= 0 {
		t.Fatalf("expected positive db usage, got %d", store.used())
	}
}

func TestDBSyncCRDTMergeAndLiveReload(t *testing.T) {
	pluginFiles := map[string]string{
		ManifestName: `id = "notes"
version = "0.1.0"
publisher = "test"
api = 2
entry = "main.js"
permissions = ["db", "db:sync"]

[[contributes.block]]
id = "list"
title = "Notes"
scope = "project"
`,
		"main.js": `let mako;
async function readAll(ctx) {
  await ctx.db.syncEnable("items");
  const q = await ctx.db.query("SELECT id, doc FROM items WHERE deleted = 0 ORDER BY id");
  return q.rows.map((r) => ({ id: r.id, ...JSON.parse(r.doc) }));
}
export default {
  activate(m) {
    mako = m;
    m.blocks.register("list", {
      subscribes: [{topic:"db.synced",reload:true}],
      onEvent(s,ctx,ev) { s.syncEvents += ev.payload.rows; },
      state: { items: [], syncEvents: 0 },
      async load(s, ctx) {
        s.items = await readAll(ctx);
      },
      render: (s, ui) => ui.column([
        ui.text("syncs=" + s.syncEvents, { key: "syncs" }),
        ...s.items.map((it) => ui.text(it.id + ":" + it.title, { key: it.id })),
        ui.button("Add", { key: "add", onTap: ["add"] }),
        ui.button("Del", { key: "del", onTap: ["del"] }),
      ]),
      on: {
        async add(s, ctx) {
          await ctx.db.syncEnable("items");
          const id = ctx.projectId + "-1";
          await ctx.db.syncPut("items", id, { title: "From " + ctx.nodeId + " " + s.items.length });
          s.items = await readAll(ctx);
        },
        async del(s, ctx) {
          await ctx.db.syncEnable("items");
          await ctx.db.syncDelete("items", "shared");
          s.items = await readAll(ctx);
        },
      },
    });
  },
};`,
	}

	makeNode := func(nodeID string) *rig {
		r := newRig(t, testLimits, nil)
		r.m.syncClock = newSyncClock(nodeID)
		r.write("notes", pluginFiles)
		r.state("notes", protocol.PluginWaiting)
		r.grant("notes")
		return r
	}

	ra := makeNode("node-a")
	rb := makeNode("node-b")
	scope := "project:repo:github.com/ironpark/mako"

	// Watch block on both nodes.
	wa := ra.watchScoped("plugin:notes/list", scope)
	wb := rb.watchScoped("plugin:notes/list", scope)
	wa.until("a ready", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, "syncs=0") })
	wb.until("b ready", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, "syncs=0") })

	// Put a shared row directly on node A via its dbStore (simulating offline edit).
	pa, ok := ra.m.plugin("notes")
	if !ok {
		t.Fatal("notes plugin missing on node A")
	}
	pb, ok := rb.m.plugin("notes")
	if !ok {
		t.Fatal("notes plugin missing on node B")
	}
	if err := pa.db.syncEnable(context.Background(), scope, "items"); err != nil {
		t.Fatal(err)
	}
	if _, err := pa.db.syncPut(context.Background(), scope, "items", "shared", `{"title":"Hello from A"}`); err != nil {
		t.Fatal(err)
	}
	if err := pb.db.syncEnable(context.Background(), scope, "items"); err != nil {
		t.Fatal(err)
	}
	if _, err := pb.db.syncPut(context.Background(), scope, "items", "b-only", `{"title":"Hello from B"}`); err != nil {
		t.Fatal(err)
	}

	// Exchange bundles bidirectionally.
	bundleA := ra.m.ExportSyncBundle()
	if len(bundleA.GetBuckets()) != 1 || len(bundleA.GetDigest()) != 32 {
		t.Fatalf("unexpected bundleA: %+v", bundleA)
	}
	if !rb.m.MergeSyncBundle(bundleA) {
		t.Fatal("expected node B to merge node A's row")
	}
	// Node B's watched block should reload live with A's row and on.dbSync fired!
	wb.until("b saw A's row", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(n, "shared:Hello from A") && hasText(n, "b-only:Hello from B") && hasText(n, "syncs=1")
	})

	// Merge B back into A -> digests converge!
	if !ra.m.MergeSyncBundle(rb.m.ExportSyncBundle()) {
		t.Fatal("expected node A to merge node B's row")
	}
	wa.until("a saw B's row", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(n, "shared:Hello from A") && hasText(n, "b-only:Hello from B")
	})
	if !bytes.Equal(ra.m.SyncDigest(), rb.m.SyncDigest()) {
		t.Fatalf("digests diverged after bidirectional merge: %x vs %x", ra.m.SyncDigest(), rb.m.SyncDigest())
	}

	// Delete "shared" on B and replicate tombstone to A.
	if _, err := rb.m.Event(context.Background(), &protocol.BlockEvent{
		Block: "plugin:notes/list",
		Scope: scope,
		Node:  "/del",
		Kind:  protocol.UiTap,
	}); err != nil {
		t.Fatal(err)
	}
	wb.until("b deleted shared", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return !hasText(n, "shared:Hello from A") && hasText(n, "b-only:Hello from B")
	})
	if !ra.m.MergeSyncBundle(rb.m.ExportSyncBundle()) {
		t.Fatal("expected node A to merge tombstone from B")
	}
	wa.until("a saw tombstone", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return !hasText(n, "shared:Hello from A") && hasText(n, "b-only:Hello from B")
	})
	if !bytes.Equal(ra.m.SyncDigest(), rb.m.SyncDigest()) {
		t.Fatalf("digests diverged after tombstone merge: %x vs %x", ra.m.SyncDigest(), rb.m.SyncDigest())
	}

	// Quarantined future HLC timestamp (> MaxClockDrift ahead) must be ignored.
	farFuture := &protocol.PluginSyncBundle{
		Buckets: []*protocol.PluginSyncBucket{{
			PluginId: "notes",
			Scope:    scope,
			Rows: []*protocol.PluginSyncRow{{
				Table: "items",
				Id:    "spoof",
				Doc:   `{"title":"From the year 2099"}`,
				Clock: &protocol.HLC{WallTime: time.Now().Add(time.Hour).UnixMilli(), NodeId: "evil"},
			}},
		}},
	}
	if ra.m.MergeSyncBundle(farFuture) {
		t.Fatal("quarantined future HLC row was accepted")
	}
}

func TestDeliverDBSyncCoalescedWhenQueueFull(t *testing.T) {
	r := newRig(t, testLimits, nil)
	r.write("dbsync", map[string]string{
		ManifestName: manifest("dbsync", []string{"db", "db:sync"}, ""),
		"main.js": `let mako;
export default {
  activate(m) {
    mako = m;
    mako.blocks.register("ui", {
      subscribes: [{topic:"db.synced",reload:true}],
      onEvent(s,ctx,ev) { s.events.push(ev.payload); },
      state: { events: [], reloadCount: 0 },
      load(s) { s.reloadCount++; },
      render: (s, ui) => ui.text(JSON.stringify(s)),
    });
  },
};`,
	})
	// Wait for manifest and grant db:sync, then load/render with mako.on.dbSync capturing events.
	r.state("dbsync", protocol.PluginWaiting)
	r.grant("dbsync")
	w := r.watch("plugin:dbsync/ui")
	w.until("loaded", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return hasText(n, `"reloadCount":1`) })

	p, ok := r.m.plugin("dbsync")
	if !ok {
		t.Fatal("plugin dbsync missing")
	}
	started := make(chan struct{})
	unblock := make(chan struct{})
	if !p.post(func() {
		close(started)
		<-unblock
	}) {
		t.Fatal("failed to queue blocker job")
	}
	<-started
	for p.post(func() {}) {
	}

	// Queue is now full; deliverDBSync must coalesce and never drop!
	p.deliverDBSync("", []string{"t1"}, 2)
	p.deliverDBSync("", []string{"t2", "t1"}, 3)
	close(unblock)

	w.until("coalesced sync delivered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(n, `"rows":5`) && hasText(n, `"reloadCount":2`)
	})
	tree := w.until("tables unioned", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(n, `"t1"`) && hasText(n, `"t2"`)
	})
	_ = tree
}

func TestDBQueryBoundsSingleRowAndRecycledConnAllocations(t *testing.T) {
	ctx := context.Background()
	store := newDBStore(filepath.Join(t.TempDir(), "db"), defaultDBQuota, newSyncClock("node-a"), nil)
	defer store.closeAll()

	scope := "project:repo:github.com/ironpark/mako"
	for _, sqlStr := range []string{
		"SELECT zeroblob(50000000)",
		"SELECT randomblob(50000000)",
		"SELECT printf('%.*c', 50000000, 'a')",
	} {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := store.query(ctx, scope, sqlStr, nil)
		runtime.ReadMemStats(&after)
		if err == nil {
			t.Fatalf("query(%q) unexpectedly succeeded without SQLITE_LIMIT_LENGTH rejection", sqlStr)
		}
		if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 4<<20 {
			t.Fatalf("query(%q) allocated %d bytes (> 4 MiB)", sqlStr, alloc)
		}
	}

	if _, err := store.exec(ctx, scope, `CREATE TABLE blobs (b BLOB)`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.exec(ctx, scope, `INSERT INTO blobs VALUES (zeroblob(50000000))`, nil); err == nil {
		t.Fatal("exec with 50 MB zeroblob unexpectedly succeeded")
	}

	// Queries with too many columns must be rejected by SQLITE_LIMIT_COLUMN.
	cols := make([]string, 65)
	for i := range cols {
		cols[i] = "1"
	}
	if _, err := store.query(ctx, scope, "SELECT "+strings.Join(cols, ","), nil); err == nil {
		t.Fatal("expected 65-column query to fail column limit")
	}

	// Wide row whose individual columns fit SQLITE_LIMIT_LENGTH but combined exceed maxDBResultBytes
	// must truncate cleanly before base64/JSON serialization exceeds maxDBResultBytes.
	res, err := store.query(ctx, scope, `SELECT x'ff' || zeroblob(399999), x'ff' || zeroblob(399999), x'ff' || zeroblob(399999)`, nil)
	if err != nil {
		t.Fatalf("wide row query failed: %v", err)
	}
	if !res.Truncated || len(res.RowsJson) != 0 {
		t.Fatalf("wide row query = %+v, want Truncated=true and 0 rows", res)
	}

	// Interrupt an active query so database/sql discards the interrupted physical connection,
	// then verify the replacement connection still enforces SQLITE_LIMIT_LENGTH.
	shortCtx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	_, _ = store.query(shortCtx, scope, `WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM cnt) SELECT sum(x) FROM cnt`, nil)
	cancel()

	if _, err := store.query(ctx, scope, "SELECT zeroblob(50000000)", nil); err == nil {
		t.Fatal("replacement connection after interrupted query lost SQLITE_LIMIT_LENGTH")
	}
}

func TestDBSyncDeleteQuotaPhantomTombstonesAndOver2000RowConvergence(t *testing.T) {
	ctx := context.Background()
	scope := "project:repo:github.com/ironpark/mako"

	// 1. Deleting non-existent rows must not create phantom tombstones or mark the store dirty,
	// and syncDelete must enforce quota.
	dirtyCalls := 0
	store := newDBStore(filepath.Join(t.TempDir(), "db"), defaultDBQuota, newSyncClock("node-a"), func() {
		dirtyCalls++
	})
	defer store.closeAll()

	if err := store.syncEnable(ctx, scope, "items"); err != nil {
		t.Fatal(err)
	}
	for i := range 2100 {
		deleted, err := store.syncDelete(ctx, scope, "items", fmt.Sprintf("missing-%d", i))
		if err != nil {
			t.Fatalf("syncDelete missing-%d: %v", i, err)
		}
		if deleted {
			t.Fatalf("syncDelete missing-%d reported deleted=true", i)
		}
	}
	if dirtyCalls != 0 {
		t.Fatalf("phantom syncDelete triggered %d dirty notifications, want 0", dirtyCalls)
	}
	if buckets := store.exportBuckets("notes"); len(buckets) != 0 {
		t.Fatalf("phantom syncDelete created %d exported buckets (%d rows), want 0", len(buckets), len(buckets[0].GetRows()))
	}

	// Inserting and deleting an actual row once writes 1 tombstone. A second syncDelete is a no-op.
	if _, err := store.syncPut(ctx, scope, "items", "k1", `{"v":1}`); err != nil {
		t.Fatal(err)
	}
	del, err := store.syncDelete(ctx, scope, "items", "k1")
	if err != nil || !del {
		t.Fatalf("syncDelete live k1 = (%v, %v), want (true, nil)", del, err)
	}
	dirtyBeforeRepeat := dirtyCalls
	del, err = store.syncDelete(ctx, scope, "items", "k1")
	if err != nil || del {
		t.Fatalf("repeated syncDelete k1 = (%v, %v), want (false, nil)", del, err)
	}
	if dirtyCalls != dirtyBeforeRepeat {
		t.Fatalf("repeated syncDelete on existing tombstone dirtied store")
	}

	// Quota enforcement on syncDelete.
	store.quota = 1
	if _, err := store.syncDelete(ctx, scope, "items", "k1"); err == nil || !strings.Contains(err.Error(), "quota") {
		t.Fatalf("expected quota error from syncDelete, got %v", err)
	}
	store.quota = defaultDBQuota

	// 2. Repeated create+delete cycles beyond 2,000 must compact tombstones and never brick syncPut.
	for i := range 2050 {
		id := fmt.Sprintf("ephemeral-%04d", i)
		if _, err := store.syncPut(ctx, scope, "items", id, `{"n":1}`); err != nil {
			t.Fatalf("syncPut cycle %d failed: %v", i, err)
		}
		if _, err := store.syncDelete(ctx, scope, "items", id); err != nil {
			t.Fatalf("syncDelete cycle %d failed: %v", i, err)
		}
	}
	if _, err := store.syncPut(ctx, scope, "items", "still-works", `{"ok":true}`); err != nil {
		t.Fatalf("syncPut bricked after >2000 tombstones: %v", err)
	}

	// 3. Two peers that each insert 1,200 disjoint live rows (2,400 > maxDBSyncRowsPerBucket combined)
	// must merge bidirectionally without wedging and converge on identical SyncDigest.
	makeNode := func(nodeID string) (*rig, *plugin) {
		r := newRig(t, testLimits, nil)
		r.m.syncClock = newSyncClock(nodeID)
		r.write("notes", map[string]string{
			ManifestName: manifest("notes", []string{"db", "db:sync"}, ""),
			"main.js":    `export default { activate() {} };`,
		})
		r.state("notes", protocol.PluginWaiting)
		r.grant("notes")
		p, ok := r.m.plugin("notes")
		if !ok {
			t.Fatalf("notes plugin missing on %s", nodeID)
		}
		if err := p.db.syncEnable(ctx, scope, "items"); err != nil {
			t.Fatal(err)
		}
		return r, p
	}

	ra, pa := makeNode("node-a")
	rb, pb := makeNode("node-b")
	for i := range 1200 {
		if _, err := pa.db.syncPut(ctx, scope, "items", fmt.Sprintf("a-%04d", i), `{"peer":"a"}`); err != nil {
			t.Fatalf("node-a syncPut %d: %v", i, err)
		}
		if _, err := pb.db.syncPut(ctx, scope, "items", fmt.Sprintf("b-%04d", i), `{"peer":"b"}`); err != nil {
			t.Fatalf("node-b syncPut %d: %v", i, err)
		}
	}

	if !rb.m.MergeSyncBundle(ra.m.ExportSyncBundle()) {
		t.Fatal("expected node B to merge node A's 1200 rows")
	}
	bundleB := rb.m.ExportSyncBundle()
	if !ra.m.MergeSyncBundle(bundleB) {
		t.Fatal("expected node A to merge node B's combined 2400-row bundle without wedging")
	}
	if !bytes.Equal(ra.m.SyncDigest(), rb.m.SyncDigest()) {
		t.Fatalf("digests diverged after 2400-row merge: %x vs %x", ra.m.SyncDigest(), rb.m.SyncDigest())
	}
	if !bytes.Equal(ra.m.SyncDigest(), ra.m.ExportSyncBundle().GetDigest()) {
		t.Fatal("SyncDigest did not match ExportSyncBundle().GetDigest()")
	}
	cntA, err := pa.db.query(ctx, scope, `SELECT COUNT(*) FROM items WHERE deleted = 0`, nil)
	if err != nil || len(cntA.RowsJson) != 1 || cntA.RowsJson[0] != "[2400]" {
		t.Fatalf("node A live row count = %+v, err = %v", cntA, err)
	}
}

func TestDBSyncTableScopeAndFrameBoundsAndIncrementalDigest(t *testing.T) {
	ctx := context.Background()
	scope := "project:repo:github.com/ironpark/mako"
	now := time.Now().UnixMilli()

	// 1. mergeBucket must enforce maxDBSyncTables (16) and roll back atomically.
	store := newDBStore(filepath.Join(t.TempDir(), "db"), defaultDBQuota, newSyncClock("node-a"), nil)
	defer store.closeAll()

	tooManyTableRows := make([]*protocol.PluginSyncRow, maxDBSyncTables+1)
	for i := range tooManyTableRows {
		tooManyTableRows[i] = &protocol.PluginSyncRow{
			Table: fmt.Sprintf("tbl_%02d", i),
			Id:    "r1",
			Doc:   `{"x":1}`,
			Clock: &protocol.HLC{WallTime: now, Logical: uint32(i + 1), NodeId: "peer"},
		}
	}
	if _, _, err := store.mergeBucket("notes", &protocol.PluginSyncBucket{
		PluginId: "notes",
		Scope:    scope,
		Rows:     tooManyTableRows,
	}); err == nil {
		t.Fatalf("expected mergeBucket with %d tables to fail maxDBSyncTables", len(tooManyTableRows))
	}
	st, err := store.stats(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.GetSyncTables()) != 0 {
		t.Fatalf("rejected mergeBucket left %d rogue sync tables: %v", len(st.GetSyncTables()), st.GetSyncTables())
	}

	// 2. mergeBucket must cap distinct synced scopes per plugin, and MergeSyncBundle must cap bucket count.
	for i := range 64 {
		sc := fmt.Sprintf("session:s-%03d", i)
		if _, _, err := store.mergeBucket("notes", &protocol.PluginSyncBucket{
			PluginId: "notes",
			Scope:    sc,
			Rows: []*protocol.PluginSyncRow{{
				Table: "items",
				Id:    "r1",
				Doc:   `{"x":1}`,
				Clock: &protocol.HLC{WallTime: now, Logical: 1, NodeId: "peer"},
			}},
		}); err != nil {
			t.Fatalf("mergeBucket scope %d failed: %v", i, err)
		}
	}
	if _, _, err := store.mergeBucket("notes", &protocol.PluginSyncBucket{
		PluginId: "notes",
		Scope:    "session:s-overflow",
		Rows: []*protocol.PluginSyncRow{{
			Table: "items",
			Id:    "r1",
			Doc:   `{"x":1}`,
			Clock: &protocol.HLC{WallTime: now, Logical: 1, NodeId: "peer"},
		}},
	}); err == nil {
		t.Fatal("expected 65th synced scope to be rejected by mergeBucket")
	}

	r := newRig(t, testLimits, nil)
	for _, pid := range []string{"p1", "p2", "p3"} {
		r.write(pid, map[string]string{
			ManifestName: manifest(pid, []string{"db", "db:sync"}, ""),
			"main.js":    `export default { activate() {} };`,
		})
		r.state(pid, protocol.PluginWaiting)
		r.grant(pid)
	}

	floodBuckets := make([]*protocol.PluginSyncBucket, 260)
	for i := range floodBuckets {
		floodBuckets[i] = &protocol.PluginSyncBucket{
			PluginId: "p1",
			Scope:    scope,
			Rows: []*protocol.PluginSyncRow{{
				Table: "items",
				Id:    fmt.Sprintf("r-%d", i),
				Doc:   `{"x":1}`,
				Clock: &protocol.HLC{WallTime: now, Logical: uint32(i + 1), NodeId: "peer"},
			}},
		}
	}
	if r.m.MergeSyncBundle(&protocol.PluginSyncBundle{Buckets: floodBuckets}) {
		t.Fatal("expected MergeSyncBundle to reject bundle exceeding max bucket count")
	}

	// 3. Incremental SyncDigest & protocol.MaxFrameSize frame ceiling across multiple db:sync plugins.
	bigDoc := `{"blob":"` + strings.Repeat("x", 200<<10) + `"}`
	for _, pid := range []string{"p1", "p2", "p3"} {
		p, ok := r.m.plugin(pid)
		if !ok {
			t.Fatalf("missing plugin %s", pid)
		}
		if err := p.db.syncEnable(ctx, scope, "items"); err != nil {
			t.Fatal(err)
		}
		// 16 rows * 200 KiB ~= 3.2 MiB per plugin -> ~9.6 MiB across 3 plugins (> 8 MiB MaxFrameSize).
		for i := range 16 {
			if _, err := p.db.syncPut(ctx, scope, "items", fmt.Sprintf("doc-%02d", i), bigDoc); err != nil {
				t.Fatal(err)
			}
		}
	}

	bundle := r.m.ExportSyncBundle()
	env, err := protocol.Encode(protocol.TypeSyncPluginDB, "req-1", &protocol.SyncPluginDB{Bundle: bundle})
	if err != nil {
		t.Fatal(err)
	}
	var wireBuf bytes.Buffer
	if err := protocol.WriteFrame(&wireBuf, env, false); err != nil {
		t.Fatalf("ExportSyncBundle exceeded protocol.MaxFrameSize: %v", err)
	}
	if !bytes.Equal(r.m.SyncDigest(), bundle.GetDigest()) {
		t.Fatal("SyncDigest did not match frame-bounded ExportSyncBundle digest")
	}

	// Touch a tiny second scope on p1 while ~9.6 MiB of other scopes stay clean.
	// SyncDigest() must recompute incrementally without serializing the multi-MiB scopes.
	p1, _ := r.m.plugin("p1")
	smallScope := "session:tiny"
	if err := p1.db.syncEnable(ctx, smallScope, "items"); err != nil {
		t.Fatal(err)
	}
	// Prime cached digests once so p1/p2/p3's large scopes are warm.
	_ = r.m.SyncDigest()
	if _, err := p1.db.syncPut(ctx, smallScope, "items", "tiny-1", `{"tiny":true}`); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	gotDigest := r.m.SyncDigest()
	runtime.ReadMemStats(&after)
	if len(gotDigest) != 32 {
		t.Fatalf("unexpected digest length %d", len(gotDigest))
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 512<<10 {
		t.Fatalf("SyncDigest allocated %d bytes (> 512 KiB); expected incremental per-scope digest without full ExportSyncBundle", alloc)
	}

	// Revoking and re-granting permissions must reflect immediately in SyncDigest().
	beforeDeny := r.m.SyncDigest()
	if _, err := r.m.Act(ctx, &protocol.PluginAction{PluginId: "p1", Op: protocol.PluginDeny}); err != nil {
		t.Fatal(err)
	}
	afterDeny := r.m.SyncDigest()
	if bytes.Equal(beforeDeny, afterDeny) {
		t.Fatal("SyncDigest did not change after revoking p1 permissions")
	}
	r.grant("p1")
	if !bytes.Equal(beforeDeny, r.m.SyncDigest()) {
		t.Fatal("SyncDigest did not restore after re-granting p1 permissions")
	}
}

func FuzzDBSyncStateTransitions(f *testing.F) {
	f.Add([]byte{128, 132, 136})
	f.Add([]byte{0, 1, 2, 3, 128, 1, 64, 2, 192, 0, 5, 65})
	f.Add([]byte{10, 20, 30, 140, 150, 160, 200, 210, 15, 25})

	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 96 {
			ops = ops[:96]
		}
		ctx := context.Background()
		scope := "project:repo:github.com/ironpark/mako"

		dirA := filepath.Join(t.TempDir(), "a")
		dirB := filepath.Join(t.TempDir(), "b")
		storeA := newDBStore(dirA, defaultDBQuota, newSyncClock("node-a"), nil)
		storeB := newDBStore(dirB, defaultDBQuota, newSyncClock("node-b"), nil)
		defer storeA.closeAll()
		defer storeB.closeAll()

		for _, s := range []*dbStore{storeA, storeB} {
			if err := s.syncEnable(ctx, scope, "t0"); err != nil {
				t.Fatal(err)
			}
			if err := s.syncEnable(ctx, scope, "t1"); err != nil {
				t.Fatal(err)
			}
		}

		everPut := map[string]bool{}
		for i, b := range ops {
			target := storeA
			if b&1 != 0 {
				target = storeB
			}
			tbl := "t0"
			if b&2 != 0 {
				tbl = "t1"
			}
			id := fmt.Sprintf("k%d", (b>>2)&0x0f)
			if b&0x80 == 0 {
				everPut[tbl+"\x00"+id] = true
				doc := fmt.Sprintf(`{"step":%d,"v":%d}`, i, b)
				if _, err := target.syncPut(ctx, scope, tbl, id, doc); err != nil {
					t.Fatalf("syncPut: %v", err)
				}
			} else {
				if _, err := target.syncDelete(ctx, scope, tbl, id); err != nil {
					t.Fatalf("syncDelete: %v", err)
				}
			}
		}

		for _, b := range storeA.exportBuckets("notes") {
			if _, _, err := storeB.mergeBucket("notes", b); err != nil {
				t.Fatalf("mergeBucket A->B: %v", err)
			}
		}
		for _, b := range storeB.exportBuckets("notes") {
			if proto.Size(b) >= protocol.MaxFrameSize {
				t.Fatalf("bucket exceeded MaxFrameSize: %d", proto.Size(b))
			}
			for _, r := range b.GetRows() {
				if !everPut[r.GetTable()+"\x00"+r.GetId()] {
					t.Fatalf("phantom tombstone exported for never-inserted key %s/%s", r.GetTable(), r.GetId())
				}
			}
			if _, _, err := storeA.mergeBucket("notes", b); err != nil {
				t.Fatalf("mergeBucket B->A: %v", err)
			}
		}

		digestA := syncBundleDigest(storeA.exportBuckets("notes"))
		digestB := syncBundleDigest(storeB.exportBuckets("notes"))
		if !bytes.Equal(digestA, digestB) {
			t.Fatalf("CRDT sync diverged: %x vs %x", digestA, digestB)
		}
	})
}

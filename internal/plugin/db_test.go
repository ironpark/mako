package plugin

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func newTestDBStore(t *testing.T, quota int) *dbStore {
	t.Helper()
	store := newDBStore("p", filepath.Join(t.TempDir(), "db"), quota, newSyncClock("n"), nil)
	store.timeout = time.Minute // a busy machine's
	t.Cleanup(store.closeAll)
	return store
}

func mustExec(t *testing.T, s *dbStore, scope string, stmts ...string) {
	t.Helper()
	for _, sql := range stmts {
		if _, err := s.exec(context.Background(), scope, sql, nil); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

func TestDBSQLSandboxGuardrails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newTestDBStore(t, defaultDBQuota)
	if err := store.syncEnable(ctx, "", "items"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.syncPut(ctx, "", "items", "a", `{"title":"x"}`); err != nil {
		t.Fatal(err)
	}
	mustExec(t, store, "",
		"CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)", "INSERT INTO t (v) VALUES ('x')",
		"CREATE VIRTUAL TABLE f USING fts5(v)", "INSERT INTO f VALUES ('hello')")
	outside := filepath.Join(t.TempDir(), "out.db")

	// state is all a refused statement could have changed.
	state := func() string {
		res, err := store.query(ctx, "", `SELECT (SELECT group_concat(type || name || coalesce(sql, '')) FROM sqlite_master),
			(SELECT group_concat(v) FROM t), (SELECT group_concat(v) FROM f), (SELECT group_concat(table_name || row_id || doc || hlc_wall || deleted) FROM _mako_sync),
			(SELECT group_concat(k || v) FROM _mako_sync_meta), (SELECT group_concat(name) FROM _mako_sync_tables), (SELECT count(*) FROM sqlite_temp_master)`, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.RowsJson[0]
	}
	before := state()
	refused := func(kind string, run func(string) error, stmts []string) {
		t.Helper()
		for _, sql := range stmts {
			if err := run(sql); err == nil {
				t.Errorf("%s(%q) succeeded", kind, sql)
			}
			if now := state(); now != before {
				t.Fatalf("%s(%q) changed the database:\n%s\n%s", kind, sql, before, now)
			}
		}
		if _, err := os.Stat(outside); err == nil {
			t.Errorf("%s wrote a file outside the plugin's", kind)
		}
	}
	query := func(sql string) error { _, err := store.query(ctx, "", sql, nil); return err }
	exec := func(sql string) error { _, err := store.exec(ctx, "", sql, nil); return err }
	batch := func(sql string) error {
		_, err := store.batch(ctx, "", []*hostapi.DbStatement{{Sql: "INSERT INTO t (v) VALUES ('y')"}, {Sql: sql}, {Sql: "INSERT INTO t (v) VALUES ('z')"}})
		return err
	}

	// A query may not write, whatever it begins with.
	refused("query", query, []string{
		"",
		"-- nothing",
		"INSERT INTO t (v) VALUES ('y')",
		"INSERT INTO t (v) VALUES ('y') RETURNING v",
		"REPLACE INTO t VALUES (1, 'y')",
		"DELETE FROM t",
		"DROP TABLE t",
		"WITH x AS (SELECT 1) DELETE FROM t",
		"INSERT INTO f (f) VALUES ('delete-all')",
		"PRAGMA user_version",
		"PRAGMA writable_schema = ON",
		"VACUUM",
		"ATTACH DATABASE '" + outside + "' AS evil",
		"SELECT 1; DROP TABLE t",
		"SELECT load_extension('evil.so')",
		"SELECT 1 /* unterminated",
		"SELECT 1\x00; DROP TABLE t",
	})
	both := []string{
		"",
		"ATTACH DATABASE '" + outside + "' AS evil",
		"ATTACH DATABASE '' AS evil",
		"DETACH DATABASE main",
		"PRAGMA trusted_schema = ON",
		"PRAGMA max_page_count = 1000000",
		"VACUUM INTO '" + outside + "'",
		"BEGIN TRANSACTION",
		"COMMIT",
		"ROLLBACK",
		"SAVEPOINT s",
		"CREATE TABLE a (id INT); CREATE TABLE b (id INT)",
		"SELECT load_extension('x')",
		// A database's rows as synced are mako's, by any way of naming them.
		"DELETE FROM _mako_sync",
		"DELETE FROM '_mako_sync'",
		"DELETE FROM main.[_MAKO_SYNC]",
		"INSERT INTO _mako_sync_meta (k, v) VALUES ('a', 'b')",
		`UPDATE "_mako_sync_tables" SET name = 'x'`,
		"UPDATE '_mako_sync' SET deleted = 1",
		"DROP TABLE '_mako_sync'",
		"ALTER TABLE '_mako_sync' ADD COLUMN x",
		"ALTER TABLE '_mako_sync' RENAME TO mine",
		"ALTER TABLE t RENAME TO '_mako_sync_mine'",
		"CREATE TABLE '_mako_sync_mine' (x)",
		"CREATE INDEX i ON '_mako_sync' (doc)",
		"CREATE TRIGGER tr AFTER INSERT ON '_mako_sync' BEGIN DELETE FROM t; END",
		"UPDATE sqlite_dbpage SET data = zeroblob(4096) WHERE pgno = 1",
		// What is temporary is outside the quota.
		"CREATE TEMP TABLE tt (x)",
		"CREATE TABLE temp.tt (x)",
		"CREATE TEMP TABLE tt AS SELECT * FROM t",
		"CREATE TEMP VIEW tt AS SELECT 1",
		"CREATE TEMP TRIGGER tt AFTER INSERT ON t BEGIN SELECT 1; END",
		"CREATE VIRTUAL TABLE temp.tt USING fts5(x)",
	}
	refused("exec", exec, both)
	refused("batch", batch, append(both, "VACUUM"))

	// What only looks like any of those runs.
	for _, sql := range []string{
		"SELECT 1",
		"VALUES (1)",
		"SELECT 'a; DROP TABLE t' AS s",
		"SELECT replace('a', 'a', 'b')",
		`SELECT v AS "delete", v AS [update], 'PRAGMA' FROM t`,
		"WITH cte AS (SELECT id FROM t) SELECT * FROM cte -- comment",
		"SELECT id, json_extract(doc, '$.title') FROM items WHERE deleted = 0;",
		"SELECT v FROM f WHERE f MATCH 'hello'",
		"SELECT name FROM pragma_table_info('t')",
		"SELECT row_id FROM _mako_sync",
		"EXPLAIN QUERY PLAN SELECT * FROM t",
	} {
		if err := query(sql); err != nil {
			t.Errorf("query(%q): %v", sql, err)
		}
	}
	for _, sql := range []string{
		"CREATE TABLE IF NOT EXISTS notes (id TEXT PRIMARY KEY, body TEXT)",
		"CREATE VIRTUAL TABLE IF NOT EXISTS notes_fts USING fts5(title, body)",
		"INSERT INTO notes VALUES ('pragma', '_mako_sync; commit')",
		"CREATE INDEX i ON notes (body)",
		"ALTER TABLE notes ADD COLUMN attach",
		"ALTER TABLE notes RENAME COLUMN attach TO detach",
		"ALTER TABLE notes RENAME TO notes2",
		"ALTER TABLE notes_fts RENAME TO notes_fts2",
		"REINDEX",
		"ANALYZE",
		"VACUUM",
		"DROP TABLE notes2",
		"DROP TABLE notes_fts2",
	} {
		if err := exec(sql); err != nil {
			t.Errorf("exec(%q): %v", sql, err)
		}
	}
}

// A statement over its time is interrupted, for which database/sql opens
// the database anew: what bounds the plugin holds on that connection too.
func TestDBBoundsOutliveAnInterruptedStatement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newTestDBStore(t, defaultDBQuota)
	mustExec(t, store, "", "CREATE TABLE t (v)")
	const settings = "SELECT (SELECT * FROM pragma_trusted_schema), (SELECT * FROM pragma_foreign_keys), (SELECT * FROM pragma_max_page_count) <= 4096"
	read := func() string {
		res, err := store.query(ctx, "", settings, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.RowsJson[0]
	}
	if got := read(); got != "[0,1,1]" {
		t.Fatalf("a new database: %s", got)
	}
	long := store.timeout
	store.timeout = 100 * time.Millisecond
	if _, err := store.query(ctx, "", "WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c) SELECT COUNT(*) FROM c", nil); err == nil {
		t.Fatal("an endless query ended")
	}
	store.timeout = long // to open the database anew takes a while on a busy machine
	if got := read(); got != "[0,1,1]" {
		t.Fatalf("after an interrupted query: %s", got)
	}
	if _, err := store.exec(ctx, "", "CREATE TEMP TABLE tt (v)", nil); err == nil {
		t.Fatal("after an interrupted query, the policy is gone")
	}
}

// fillDB inserts until the store refuses for its quota.
func fillDB(t *testing.T, s *dbStore, scope, insert string) {
	t.Helper()
	for range 10000 {
		if _, err := s.exec(context.Background(), scope, insert, nil); err != nil {
			if !strings.Contains(err.Error(), "quota") {
				t.Fatalf("filling: %v", err)
			}
			return
		}
		if used := s.used(); used > int64(s.quota) {
			t.Fatalf("%d bytes used, over the quota of %d", used, s.quota)
		}
	}
	t.Fatal("the quota was never reached")
}

// At its quota a plugin deletes and drops what it kept, of plain, full-text
// and synced tables, and has the space again, in that database and in its
// others, and never holds more than the quota.
func TestDBQuotaIsRecoveredByDeleting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const quota = 512 << 10
	big := "INSERT INTO t VALUES (hex(randomblob(4000)))"
	words := "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 300) INSERT INTO f SELECT group_concat(hex(randomblob(3)), ' ') FROM n"
	other := testSyncScope
	for name, c := range map[string]struct {
		setup []string
		fill  string
		free  func(*dbStore) error
	}{
		"delete": {nil, big, func(s *dbStore) error { _, err := s.exec(ctx, "", "DELETE FROM t", nil); return err }},
		"drop":   {nil, big, func(s *dbStore) error { _, err := s.exec(ctx, "", "DROP TABLE t", nil); return err }},
		"batch": {nil, big, func(s *dbStore) error {
			_, err := s.batch(ctx, "", []*hostapi.DbStatement{{Sql: "DELETE FROM t WHERE rowid % 2"}, {Sql: "DELETE FROM t"}})
			return err
		}},
		"full text": {[]string{"CREATE VIRTUAL TABLE f USING fts5(v)"}, words, func(s *dbStore) error { _, err := s.exec(ctx, "", "DELETE FROM f", nil); return err }},
		"full text by row": {[]string{"CREATE VIRTUAL TABLE f USING fts5(v)"}, words,
			func(s *dbStore) error {
				for {
					res, err := s.exec(ctx, "", "DELETE FROM f WHERE rowid = (SELECT min(rowid) FROM f)", nil)
					if err != nil || res.GetRowsAffected() == 0 {
						return err
					}
				}
			}},
		"vacuum": {[]string{"CREATE TABLE s (id INTEGER PRIMARY KEY, v)"}, "INSERT INTO s (v) SELECT hex(randomblob(400)) FROM (VALUES (1),(2),(3),(4),(5),(6),(7),(8))",
			func(s *dbStore) error {
				for _, sql := range []string{"DELETE FROM s WHERE id % 4", "VACUUM"} {
					if _, err := s.exec(ctx, "", sql, nil); err != nil {
						return fmt.Errorf("%s: %w", sql, err)
					}
				}
				return nil
			}},
	} {
		t.Run(name, func(t *testing.T) {
			store := newTestDBStore(t, quota)
			mustExec(t, store, "", "CREATE TABLE t (v)")
			mustExec(t, store, other, "CREATE TABLE t (v)")
			mustExec(t, store, "", c.setup...)
			fillDB(t, store, "", c.fill)
			if _, err := store.exec(ctx, other, "INSERT INTO t VALUES (zeroblob(100000))", nil); err == nil {
				t.Fatal("another database grew over the plugin's quota")
			}
			// Also once the daemon starts again.
			store.closeAll()
			if err := c.free(store); err != nil {
				t.Fatalf("at the quota: %v", err)
			}
			if used := store.used(); used > quota {
				t.Errorf("%d bytes used, over the quota of %d", used, quota)
			}
			mustExec(t, store, other, "INSERT INTO t VALUES (zeroblob(50000))")
			mustExec(t, store, "", "CREATE TABLE IF NOT EXISTS t (v)")
			fillDB(t, store, "", big)
			if used := store.used(); used > quota || used < quota/2 {
				t.Errorf("%d bytes used of a quota of %d filled anew", used, quota)
			}
		})
	}
}

// Neither a batch nor databases without number go over the quota.
func TestDBNoWriteGoesOverTheQuota(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const quota = 512 << 10
	store := newTestDBStore(t, quota)
	mustExec(t, store, "", "CREATE TABLE t (v)")
	if _, err := store.batch(ctx, "", []*hostapi.DbStatement{
		{Sql: "INSERT INTO t VALUES (zeroblob(200000))"}, {Sql: "INSERT INTO t VALUES (zeroblob(200000))"}, {Sql: "INSERT INTO t VALUES (zeroblob(200000))"},
	}); err == nil || !strings.Contains(err.Error(), "quota") {
		t.Errorf("a batch over the quota: %v", err)
	}
	if n := countRows(t, store, "", "SELECT COUNT(*) FROM t"); n != 0 {
		t.Errorf("%d rows are left of a batch that failed", n)
	}
	// Nor is a database for every scope there is.
	var err error
	for i := range 1000 {
		if _, err = store.query(ctx, fmt.Sprintf("space:s%d", i), "SELECT 1", nil); err != nil {
			break
		}
	}
	if err == nil || !strings.Contains(err.Error(), "quota") {
		t.Errorf("databases without end: %v", err)
	}
	if used := store.used(); used > quota {
		t.Errorf("%d bytes used, over the quota of %d", used, quota)
	}
}

// A database an older mako made, which keeps the pages it frees, gives
// them back once this one has opened it, with all it held.
func TestDBOfAnOlderMakoGivesItsPagesBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newTestDBStore(t, defaultDBQuota)
	path := filepath.Join(store.dir, dbFileName(""))
	if err := os.MkdirAll(store.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"PRAGMA journal_mode = WAL", "CREATE TABLE t (id INTEGER PRIMARY KEY, v)", "INSERT INTO t VALUES (1, 'kept')", "INSERT INTO t (v) VALUES (zeroblob(900000))"} {
		if _, err := old.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	mustExec(t, store, "", "DELETE FROM t WHERE id > 1")
	res, err := store.query(ctx, "", "SELECT v, (SELECT * FROM pragma_auto_vacuum), (SELECT * FROM pragma_page_count) < 10 FROM t", nil)
	if err != nil || len(res.RowsJson) != 1 || res.RowsJson[0] != `["kept",1,1]` {
		t.Fatalf("after: %v, %v", res, err)
	}
	store.closeAll()
	if fi, err := os.Stat(path); err != nil || fi.Size() > 10*dbPageSize {
		t.Fatalf("the file is of %d bytes, %v", fi.Size(), err)
	}
}

func TestDBQueryExecBatchFTS5AndScopeIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newDBStore("notes", filepath.Join(t.TempDir(), "db"), defaultDBQuota, newSyncClock("node-a"), nil)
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
	t.Parallel()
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
	if err := pa.stores.db.syncEnable(context.Background(), scope, "items"); err != nil {
		t.Fatal(err)
	}
	if _, err := pa.stores.db.syncPut(context.Background(), scope, "items", "shared", `{"title":"Hello from A"}`); err != nil {
		t.Fatal(err)
	}
	if err := pb.stores.db.syncEnable(context.Background(), scope, "items"); err != nil {
		t.Fatal(err)
	}
	if _, err := pb.stores.db.syncPut(context.Background(), scope, "items", "b-only", `{"title":"Hello from B"}`); err != nil {
		t.Fatal(err)
	}

	// Exchange bundles bidirectionally.
	summaryA := ra.m.SyncSummary()
	if len(summaryA.GetBuckets()) != 1 || len(summaryA.GetDigest()) != 32 || !isSyncSummary(summaryA) {
		t.Fatalf("unexpected summaryA: %+v", summaryA)
	}
	if !push(t, ra.m, rb.m) {
		t.Fatal("expected node B to merge node A's row")
	}
	// Node B's watched block should reload live with A's row and on.dbSync fired!
	wb.until("b saw A's row", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return hasText(n, "shared:Hello from A") && hasText(n, "b-only:Hello from B") && hasText(n, "syncs=1")
	})

	// Merge B back into A -> digests converge!
	if !push(t, rb.m, ra.m) {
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
	if !push(t, rb.m, ra.m) {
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
	t.Parallel()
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

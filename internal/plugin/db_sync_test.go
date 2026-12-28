package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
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

const testSyncScope = "project:repo:github.com/ironpark/mako"

// checkSyncMessage fails t unless b keeps the bounds every exchange message
// must: one frame, bounded chunks, bounded scopes per plugin.
func checkSyncMessage(t *testing.T, b *protocol.PluginSyncBundle) {
	t.Helper()
	if n := proto.Size(&protocol.SyncPluginDB{Bundle: b}); n > maxSyncPageBytes+64<<10 || n > protocol.MaxFrameSize {
		t.Fatalf("sync message of %d bytes exceeds a page", n)
	}
	scopes := map[string]map[string]bool{}
	for _, bk := range b.GetBuckets() {
		if len(bk.GetRows()) > maxDBSyncRowsPerBucket {
			t.Fatalf("bucket chunk of %d rows exceeds %d", len(bk.GetRows()), maxDBSyncRowsPerBucket)
		}
		if scopes[bk.GetPluginId()] == nil {
			scopes[bk.GetPluginId()] = map[string]bool{}
		}
		scopes[bk.GetPluginId()][bk.GetScope()] = true
		if len(scopes[bk.GetPluginId()]) > maxDBSyncScopes {
			t.Fatalf("plugin %s has more than %d scopes in one message", bk.GetPluginId(), maxDBSyncScopes)
		}
	}
}

// syncAsk delivers exchange messages to the Manager to, as its daemon would,
// collecting summaries it should push back on and the messages sent.
func syncAsk(t *testing.T, to *Manager, pushBacks *[]*protocol.PluginSyncBundle, sent *[]*protocol.PluginSyncBundle) SyncAsk {
	return func(b *protocol.PluginSyncBundle) (*protocol.PluginSyncBundle, error) {
		checkSyncMessage(t, b)
		if sent != nil {
			*sent = append(*sent, b)
		}
		reply, _, pushBack := to.HandleSyncRequest(b)
		checkSyncMessage(t, reply)
		if pushBack && pushBacks != nil {
			*pushBacks = append(*pushBacks, b)
		}
		return reply, nil
	}
}

// push sends from's rows that to lacks, and reports whether to changed.
func push(t *testing.T, from, to *Manager) bool {
	t.Helper()
	before := to.SyncDigest()
	if _, _, err := from.PushSync(to.SyncSummary(), syncAsk(t, to, nil, nil)); err != nil {
		t.Fatal(err)
	}
	return !bytes.Equal(before, to.SyncDigest())
}

// exchange runs one whole exchange a opens with b, b's push-back included,
// and returns the messages sent either way.
func exchange(t *testing.T, a, b *Manager, aName, bName string) []*protocol.PluginSyncBundle {
	t.Helper()
	var backs, sent []*protocol.PluginSyncBundle
	if _, err := a.SyncWithPeer(bName, syncAsk(t, b, &backs, &sent)); err != nil {
		t.Fatal(err)
	}
	for _, summary := range backs {
		if _, _, err := b.PushSync(summary, syncAsk(t, a, nil, &sent)); err != nil {
			t.Fatal(err)
		}
	}
	return sent
}

// syncNode is a Manager stamping rows as nodeID, with plugin "dbsync"
// granted db:sync.
func syncNode(t *testing.T, nodeID string) (*rig, *plugin) {
	t.Helper()
	r := newRig(t, testLimits, nil)
	r.m.syncClock = newSyncClock(nodeID)
	r.write("dbsync", map[string]string{
		ManifestName: manifest("dbsync", []string{"db", "db:sync"}, ""),
		"main.js": `export default {
  activate(m) { m.blocks.register("ui", { render: (s, ui) => ui.text("x") }); },
};`,
	})
	r.state("dbsync", protocol.PluginWaiting)
	r.grant("dbsync")
	p, ok := r.m.plugin("dbsync")
	if !ok {
		t.Fatal("plugin dbsync missing")
	}
	return r, p
}

// legacyBucketDigest is the digest of a whole bucket, computed as the
// protocol defined it when buckets were shipped whole.
func legacyBucketDigest(b *protocol.PluginSyncBucket) []byte {
	h := sha256.New()
	w := func(s string) {
		var n [4]byte
		binary.LittleEndian.PutUint32(n[:], uint32(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	w(b.GetPluginId())
	w(b.GetScope())
	for _, r := range b.GetRows() {
		w(r.GetTable())
		w(r.GetId())
		w(r.GetDoc())
		var buf [13]byte
		binary.LittleEndian.PutUint64(buf[0:8], uint64(r.GetClock().GetWallTime()))
		binary.LittleEndian.PutUint32(buf[8:12], r.GetClock().GetLogical())
		if r.GetDeleted() {
			buf[12] = 1
		}
		h.Write(buf[:])
		w(r.GetClock().GetNodeId())
	}
	return h.Sum(nil)
}

// fullExportDigest reads every synced row of m whole and digests it as the
// protocol did before summaries, for comparison with SyncDigest.
func fullExportDigest(t *testing.T, m *Manager) []byte {
	t.Helper()
	var buckets []*protocol.PluginSyncBucket
	for _, p := range m.syncPlugins() {
		for _, st := range p.stores.db.syncBuckets(time.Now()) {
			b := &protocol.PluginSyncBucket{PluginId: p.id, Scope: st.scope}
			var after syncKey
			for {
				rows, _, next, done, err := p.stores.db.exportChunk(st.scope, after, 1<<30, 1<<30)
				if err != nil {
					t.Fatal(err)
				}
				b.Rows = append(b.Rows, rows...)
				after = next
				if done {
					break
				}
			}
			b.Digest = legacyBucketDigest(b)
			buckets = append(buckets, b)
		}
	}
	return syncBundleDigest(buckets)
}

func countRows(t *testing.T, s *dbStore, scope, sqlStr string) int {
	t.Helper()
	res, err := s.query(context.Background(), scope, sqlStr, nil)
	if err != nil {
		t.Fatalf("%s: %v", sqlStr, err)
	}
	var n int
	if len(res.RowsJson) != 1 {
		t.Fatalf("%s: %v", sqlStr, res.RowsJson)
	}
	if _, err := fmt.Sscanf(res.RowsJson[0], "[%d]", &n); err != nil {
		t.Fatalf("%s: %v", res.RowsJson[0], err)
	}
	return n
}

// TestDBQueryOversizedValuesFailBeforeGoHeap: a value too large for any
// response fails inside SQLite, and a row too large for what is left of the
// response is never encoded.
func TestDBQueryOversizedValuesFailBeforeGoHeap(t *testing.T) {
	ctx := context.Background()
	store := newDBStore("p", filepath.Join(t.TempDir(), "db"), defaultDBQuota, newSyncClock("n"), nil)
	defer store.closeAll()

	wide := make([]string, 80)
	for i := range wide {
		wide[i] = fmt.Sprintf("c%d INTEGER", i)
	}
	if _, err := store.exec(ctx, "", "CREATE TABLE wide ("+strings.Join(wide, ", ")+")", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.exec(ctx, "", "INSERT INTO wide (c0, c79) VALUES (1, 2)", nil); err != nil {
		t.Fatal(err)
	}

	var ms runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms)
	before := ms.TotalAlloc
	for _, q := range []string{
		"SELECT zeroblob(500000000)",
		"SELECT randomblob(500000000)",
		"SELECT length(randomblob(500000000))",
		"SELECT printf('%.*c', 500000000, 'x')",
		"WITH RECURSIVE r(s) AS (SELECT 'x' UNION ALL SELECT s || s FROM r) SELECT length(s) FROM r",
		"SELECT * FROM wide",
		"SELECT " + strings.Repeat("zeroblob(1000000), ", 64) + "1",
	} {
		if res, err := store.query(ctx, "", q, nil); err == nil {
			t.Errorf("%.60s: succeeded with %d rows", q, len(res.RowsJson))
		}
	}
	// Each value fits SQLite's limit but the row does not fit a response:
	// it must be measured, not encoded.
	res, err := store.query(ctx, "", "SELECT zeroblob(1000000), zeroblob(1000000)", nil)
	if err != nil || !res.Truncated || len(res.RowsJson) != 0 {
		t.Fatalf("two 1 MB blobs = %+v, %v; want truncated with no rows", res, err)
	}
	runtime.ReadMemStats(&ms)
	if grew := ms.TotalAlloc - before; grew > 64<<20 {
		t.Fatalf("oversized queries allocated %d MiB on the Go heap", grew>>20)
	}

	// Within the limits, wide tables and blobs stay usable.
	if res, err := store.query(ctx, "", "SELECT c0, c79 FROM wide", nil); err != nil || len(res.RowsJson) != 1 || res.RowsJson[0] != "[1,2]" {
		t.Fatalf("narrow select of wide table = %+v, %v", res, err)
	}
	if res, err := store.query(ctx, "", "SELECT length(zeroblob(1000))", nil); err != nil || res.RowsJson[0] != "[1000]" {
		t.Fatalf("small blob = %+v, %v", res, err)
	}
	if _, err := store.exec(ctx, "", "CREATE TABLE big (b BLOB)", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.exec(ctx, "", "INSERT INTO big VALUES (zeroblob(2000000))", nil); err == nil {
		t.Fatal("a 2 MB blob was stored past SQLITE_LIMIT_LENGTH")
	}
}

func TestDBSyncDeleteNeedsARowAndQuota(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dirty := 0
	store := newDBStore("p", filepath.Join(t.TempDir(), "db"), defaultDBQuota, newSyncClock("n"), func() { dirty++ })
	defer store.closeAll()
	if err := store.syncEnable(ctx, testSyncScope, "items"); err != nil {
		t.Fatal(err)
	}
	tombstones := func() int {
		return countRows(t, store, testSyncScope, "SELECT COUNT(*) FROM _mako_sync WHERE deleted = 1")
	}

	for i := range 50 {
		if had, err := store.syncDelete(ctx, testSyncScope, "items", fmt.Sprintf("ghost-%d", i)); err != nil || had {
			t.Fatalf("delete of a row never written = %v, %v", had, err)
		}
	}
	if n := tombstones(); n != 0 || dirty != 0 {
		t.Fatalf("deleting absent rows wrote %d tombstones, dirtied %d times", n, dirty)
	}

	if _, err := store.syncPut(ctx, testSyncScope, "items", "a", `{"v":1}`); err != nil {
		t.Fatal(err)
	}
	if had, err := store.syncDelete(ctx, testSyncScope, "items", "a"); err != nil || !had {
		t.Fatalf("delete of a live row = %v, %v", had, err)
	}
	if had, err := store.syncDelete(ctx, testSyncScope, "items", "a"); err != nil || had {
		t.Fatalf("second delete = %v, %v", had, err)
	}
	if n := tombstones(); n != 1 {
		t.Fatalf("tombstones = %d, want 1", n)
	}

	if _, err := store.syncPut(ctx, testSyncScope, "items", "b", `{"v":2}`); err != nil {
		t.Fatal(err)
	}
	// At the quota no row is put, and rows are still deleted.
	store.quota = 1
	if _, err := store.syncPut(ctx, testSyncScope, "items", "c", `{"v":"`+strings.Repeat("x", 100_000)+`"}`); err == nil || !strings.Contains(err.Error(), "quota") {
		t.Fatalf("put over quota = %v, want quota error", err)
	}
	if had, err := store.syncDelete(ctx, testSyncScope, "items", "b"); err != nil || !had {
		t.Fatalf("delete over quota = %v, %v", had, err)
	}
	if n := tombstones(); n != 2 {
		t.Fatalf("tombstones = %d, want 2", n)
	}
}

// TestDBSyncConvergesPastBucketRowLimit: two peers whose union exceeds one
// bucket chunk and one frame converge in bounded messages, and a converged
// pair stops exchanging.
func TestDBSyncConvergesPastBucketRowLimit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ra, pa := syncNode(t, "node-a")
	rb, pb := syncNode(t, "node-b")
	doc := `{"pad":"` + strings.Repeat("x", 2000) + `"}`
	ops := 0
	for _, n := range []struct {
		p      *plugin
		prefix string
		dels   int
	}{{pa, "a", 300}, {pb, "b", 200}} {
		if err := n.p.stores.db.syncEnable(ctx, testSyncScope, "items"); err != nil {
			t.Fatal(err)
		}
		for i := range 1500 {
			if _, err := n.p.stores.db.syncPut(ctx, testSyncScope, "items", fmt.Sprintf("%s-%04d", n.prefix, i), doc); err != nil {
				t.Fatal(err)
			}
			ops++
		}
		for i := range n.dels {
			if _, err := n.p.stores.db.syncDelete(ctx, testSyncScope, "items", fmt.Sprintf("%s-%04d", n.prefix, i)); err != nil {
				t.Fatal(err)
			}
			ops++
		}
	}
	if ops <= 2500 {
		t.Fatalf("only %d ops", ops)
	}

	sent := exchange(t, ra.m, rb.m, "a", "b")
	chunks := 0
	for _, m := range sent {
		chunks += len(m.GetBuckets())
	}
	if len(sent) < 3 || chunks < 3 {
		t.Fatalf("a 3000-row bucket went in %d messages, %d chunks; want it paged", len(sent), chunks)
	}
	if !bytes.Equal(ra.m.SyncDigest(), rb.m.SyncDigest()) {
		t.Fatal("digests differ after one exchange")
	}
	for _, p := range []*plugin{pa, pb} {
		if live := countRows(t, p.stores.db, testSyncScope, "SELECT COUNT(*) FROM items WHERE deleted = 0"); live != 2500 {
			t.Fatalf("live rows = %d, want 2500", live)
		}
		if all := countRows(t, p.stores.db, testSyncScope, "SELECT COUNT(*) FROM _mako_sync"); all != 3000 {
			t.Fatalf("crdt rows = %d, want 3000", all)
		}
	}
	if ra.m.SyncWanted("b", rb.m.SyncDigest()) || rb.m.SyncWanted("a", ra.m.SyncDigest()) {
		t.Fatal("converged peers still want to sync")
	}

	// Edits after convergence still flow both ways.
	if _, err := pa.stores.db.syncDelete(ctx, testSyncScope, "items", "b-1000"); err != nil {
		t.Fatal(err)
	}
	if !rb.m.SyncWanted("a", ra.m.SyncDigest()) {
		t.Fatal("b does not want a's new edit")
	}
	exchange(t, rb.m, ra.m, "b", "a")
	if !bytes.Equal(ra.m.SyncDigest(), rb.m.SyncDigest()) {
		t.Fatal("digests differ after a pull")
	}
	if live := countRows(t, pb.stores.db, testSyncScope, "SELECT COUNT(*) FROM items WHERE deleted = 0"); live != 2499 {
		t.Fatalf("b live rows = %d, want 2499", live)
	}
}

// TestDBSyncNonConvergentPeersStopChasing: a plugin only one side has keeps
// digests apart; after one fruitless exchange they are not chased again.
func TestDBSyncNonConvergentPeersStopChasing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ra, pa := syncNode(t, "node-a")
	rb := newRig(t, testLimits, nil)
	if err := pa.stores.db.syncEnable(ctx, testSyncScope, "items"); err != nil {
		t.Fatal(err)
	}
	if _, err := pa.stores.db.syncPut(ctx, testSyncScope, "items", "x", `{}`); err != nil {
		t.Fatal(err)
	}
	if !ra.m.SyncWanted("b", rb.m.SyncDigest()) {
		t.Fatal("first exchange not wanted")
	}
	// An exchange that fails partway proves nothing.
	failing := func(b *protocol.PluginSyncBundle) (*protocol.PluginSyncBundle, error) {
		if isSyncSummary(b) {
			return rb.m.SyncSummary(), nil
		}
		return nil, errors.New("stream reset")
	}
	if _, err := ra.m.SyncWithPeer("b", failing); err == nil {
		t.Fatal("failing exchange succeeded")
	}
	if !ra.m.SyncWanted("b", rb.m.SyncDigest()) {
		t.Fatal("a failed exchange stopped the next one")
	}
	exchange(t, ra.m, rb.m, "a", "b")
	if ra.m.SyncWanted("b", rb.m.SyncDigest()) {
		t.Fatal("fruitless exchange wanted again")
	}
	ra.m.syncDigestMu.Lock()
	memo := ra.m.syncPeers["b"]
	memo.at = memo.at.Add(-syncPeerMemoTTL)
	ra.m.syncPeers["b"] = memo
	ra.m.syncDigestMu.Unlock()
	if !ra.m.SyncWanted("b", rb.m.SyncDigest()) {
		t.Fatal("a fruitless exchange held off the next one past its TTL")
	}
	exchange(t, ra.m, rb.m, "a", "b")
	if _, err := pa.stores.db.syncPut(ctx, testSyncScope, "items", "y", `{}`); err != nil {
		t.Fatal(err)
	}
	if !ra.m.SyncWanted("b", rb.m.SyncDigest()) {
		t.Fatal("a local change did not reopen the exchange")
	}
}

func TestDBSyncMergeCapsTablesScopesAndChunks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newDBStore("p", filepath.Join(t.TempDir(), "db"), defaultDBQuota, newSyncClock("n"), nil)
	defer store.closeAll()
	now := time.Now().UnixMilli()
	row := func(table, id string) *protocol.PluginSyncRow {
		return &protocol.PluginSyncRow{Table: table, Id: id, Doc: `{}`, Clock: &protocol.HLC{WallTime: now, NodeId: "peer"}}
	}

	var rows []*protocol.PluginSyncRow
	for i := range 20 {
		rows = append(rows, row(fmt.Sprintf("t%02d", i), "r"))
	}
	if _, n, err := store.mergeBucket(&protocol.PluginSyncBucket{PluginId: "p", Scope: testSyncScope, Rows: rows}); err != nil || n != maxDBSyncTables {
		t.Fatalf("merge of 20 tables = %d, %v; want %d rows", n, err, maxDBSyncTables)
	}
	if n := countRows(t, store, testSyncScope, "SELECT COUNT(*) FROM _mako_sync_tables"); n != maxDBSyncTables {
		t.Fatalf("synced tables = %d, want %d", n, maxDBSyncTables)
	}
	if err := store.syncEnable(ctx, testSyncScope, "t19"); err == nil {
		t.Fatal("syncEnable past the table cap succeeded")
	}

	big := make([]*protocol.PluginSyncRow, maxDBSyncRowsPerBucket+1)
	for i := range big {
		big[i] = row("t00", fmt.Sprintf("r%d", i))
	}
	if _, _, err := store.mergeBucket(&protocol.PluginSyncBucket{PluginId: "p", Scope: testSyncScope, Rows: big}); err == nil {
		t.Fatal("oversized chunk merged")
	}

	for i := 1; i < maxDBSyncScopes; i++ {
		if _, _, err := store.mergeBucket(&protocol.PluginSyncBucket{PluginId: "p", Scope: fmt.Sprintf("session:s%d", i), Rows: []*protocol.PluginSyncRow{row("t", "r")}}); err != nil {
			t.Fatalf("scope %d: %v", i, err)
		}
	}
	if _, _, err := store.mergeBucket(&protocol.PluginSyncBucket{PluginId: "p", Scope: "session:one-too-many", Rows: []*protocol.PluginSyncRow{row("t", "r")}}); err == nil {
		t.Fatal("merge past the scope cap succeeded")
	}
	if err := store.syncEnable(ctx, "session:one-too-many", "t"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.syncPut(ctx, "session:one-too-many", "t", "r", `{}`); err == nil || !strings.Contains(err.Error(), "scope") {
		t.Fatalf("syncPut past the scope cap = %v, want scope error", err)
	}
	if _, _, err := store.mergeBucket(&protocol.PluginSyncBucket{PluginId: "p", Scope: "session:s1", Rows: []*protocol.PluginSyncRow{row("t", "r2")}}); err != nil {
		t.Fatalf("merge into an existing scope at the cap: %v", err)
	}
	if n := len(store.syncBuckets(time.Now())); n != maxDBSyncScopes {
		t.Fatalf("synced scopes = %d, want %d", n, maxDBSyncScopes)
	}

	// MergeSyncBundle takes at most maxDBSyncScopes scopes of one plugin.
	_, p := syncNode(t, "node-a")
	bundle := &protocol.PluginSyncBundle{}
	for i := range maxDBSyncScopes + 6 {
		bundle.Buckets = append(bundle.Buckets, &protocol.PluginSyncBucket{PluginId: "dbsync", Scope: fmt.Sprintf("session:s%d", i), Rows: []*protocol.PluginSyncRow{row("t", "r")}})
	}
	if !p.m.MergeSyncBundle(bundle) {
		t.Fatal("bundle merged nothing")
	}
	if n := len(p.stores.db.syncBuckets(time.Now())); n != maxDBSyncScopes {
		t.Fatalf("synced scopes after bundle = %d, want %d", n, maxDBSyncScopes)
	}
}

// TestDBSyncDigestIsIncrementalAndMatchesFullExport: SyncDigest equals the
// digest of a whole export, follows every kind of change, and agrees between
// converged peers.
func TestDBSyncDigestIsIncrementalAndMatchesFullExport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ra, pa := syncNode(t, "node-a")
	rb, pb := syncNode(t, "node-b")
	check := func(m *Manager) {
		t.Helper()
		got, want := m.SyncDigest(), fullExportDigest(t, m)
		if !bytes.Equal(got, want) {
			t.Fatalf("SyncDigest %x != full export %x", got, want)
		}
	}
	if ra.m.SyncDigest() != nil {
		t.Fatal("digest without synced rows is not nil")
	}
	for i, scope := range []string{testSyncScope, "session:s1", ""} {
		if err := pa.stores.db.syncEnable(ctx, scope, "items"); err != nil {
			t.Fatal(err)
		}
		if _, err := pa.stores.db.syncPut(ctx, scope, "items", fmt.Sprintf("a%d", i), `{"n":1}`); err != nil {
			t.Fatal(err)
		}
		check(ra.m)
	}
	if err := pb.stores.db.syncEnable(ctx, testSyncScope, "notes"); err != nil {
		t.Fatal(err)
	}
	if _, err := pb.stores.db.syncPut(ctx, testSyncScope, "notes", "b", `{"n":2}`); err != nil {
		t.Fatal(err)
	}
	before := ra.m.SyncDigest()
	if _, err := pa.stores.db.syncDelete(ctx, testSyncScope, "items", "a0"); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(before, ra.m.SyncDigest()) {
		t.Fatal("digest missed a delete")
	}
	check(ra.m)
	exchange(t, rb.m, ra.m, "b", "a")
	check(ra.m)
	check(rb.m)
	if !bytes.Equal(ra.m.SyncDigest(), rb.m.SyncDigest()) {
		t.Fatal("converged peers disagree")
	}

	// Recomputing from scratch gives the cached digest.
	cached := ra.m.SyncDigest()
	pa.stores.db.mu.Lock()
	clear(pa.stores.db.buckets)
	pa.stores.db.mu.Unlock()
	ra.m.invalidateSyncDigest(false)
	if !bytes.Equal(cached, ra.m.SyncDigest()) {
		t.Fatal("recomputed digest differs from the cached one")
	}
}

// TestDBSyncTombstonesExpire: tombstones past syncTombstoneTTL are compacted
// with their projections, and an expired incoming one is not taken back in.
func TestDBSyncTombstonesExpire(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newDBStore("p", filepath.Join(t.TempDir(), "db"), defaultDBQuota, newSyncClock("n"), nil)
	defer store.closeAll()
	if err := store.syncEnable(ctx, testSyncScope, "items"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"old", "new"} {
		if _, err := store.syncPut(ctx, testSyncScope, "items", id, `{}`); err != nil {
			t.Fatal(err)
		}
		if _, err := store.syncDelete(ctx, testSyncScope, "items", id); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-syncTombstoneTTL - time.Hour).UnixMilli()
	store.mu.Lock()
	h, _ := store.openLocked(testSyncScope)
	if _, err := h.db.Exec(`UPDATE _mako_sync SET hlc_wall = ? WHERE row_id = 'old'`, old); err != nil {
		t.Fatal(err)
	}
	store.invalidateBucketLocked(testSyncScope)
	store.mu.Unlock()

	sts := store.syncBuckets(time.Now())
	if len(sts) != 1 || sts[0].rows != 1 {
		t.Fatalf("buckets after compaction = %+v", sts)
	}
	if n := countRows(t, store, testSyncScope, "SELECT COUNT(*) FROM items WHERE id = 'old'"); n != 0 {
		t.Fatal("expired tombstone's projection survived")
	}
	if _, n, err := store.mergeBucket(&protocol.PluginSyncBucket{PluginId: "p", Scope: testSyncScope, Rows: []*protocol.PluginSyncRow{
		{Table: "items", Id: "old", Doc: `{}`, Deleted: true, Clock: &protocol.HLC{WallTime: old, NodeId: "peer"}},
	}}); err != nil || n != 0 {
		t.Fatalf("expired incoming tombstone merged: %d, %v", n, err)
	}
}

// FuzzPluginDBSyncMerge drives two stores through random puts, deletes and
// chunked partial syncs, then checks that a full sync converges them, that
// re-merging a chunk changes nothing, and that caps hold.
func FuzzPluginDBSyncMerge(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	f.Add([]byte{0x10, 0x31, 0x52, 0x03, 0x74, 0x15, 0xf6, 0x27, 0x88, 0x99, 0xaa})
	f.Add(bytes.Repeat([]byte{0x40, 0x81, 0xc2}, 20))
	f.Fuzz(func(t *testing.T, script []byte) {
		if len(script) > 300 {
			script = script[:300]
		}
		ctx := context.Background()
		dir := t.TempDir()
		stores := [2]*dbStore{
			newDBStore("p", filepath.Join(dir, "a"), defaultDBQuota, newSyncClock("node-a"), nil),
			newDBStore("p", filepath.Join(dir, "b"), defaultDBQuota, newSyncClock("node-b"), nil),
		}
		defer stores[0].closeAll()
		defer stores[1].closeAll()
		scopes := []string{testSyncScope, "session:s1"}
		syncOne := func(from, to *dbStore, chunk int) {
			for _, st := range from.syncBuckets(time.Now()) {
				var after syncKey
				for {
					rows, _, next, done, err := from.exportChunk(st.scope, after, chunk, maxSyncPageBytes)
					if err != nil {
						t.Fatal(err)
					}
					if len(rows) > chunk {
						t.Fatalf("chunk of %d rows, asked for %d", len(rows), chunk)
					}
					b := &protocol.PluginSyncBucket{PluginId: "p", Scope: st.scope, Rows: rows}
					if _, _, err := to.mergeBucket(b); err != nil {
						t.Fatal(err)
					}
					if _, n, err := to.mergeBucket(b); err != nil || n != 0 {
						t.Fatalf("re-merging a chunk changed %d rows, %v", n, err)
					}
					after = next
					if done {
						break
					}
				}
			}
		}
		for i := 0; i+1 < len(script); i += 2 {
			op, arg := script[i], script[i+1]
			s := stores[op&1]
			scope := scopes[(op>>1)&1]
			table := fmt.Sprintf("t%d", arg%12) // a union within the table cap converges
			id := fmt.Sprintf("r%d", (arg>>3)%8)
			switch (op >> 2) % 4 {
			case 0, 1:
				if err := s.syncEnable(ctx, scope, table); err != nil {
					continue // past the table cap
				}
				if _, err := s.syncPut(ctx, scope, table, id, fmt.Sprintf(`{"v":%d}`, arg)); err != nil {
					t.Fatal(err)
				}
			case 2:
				if _, err := s.syncDelete(ctx, scope, table, id); err != nil && !strings.Contains(err.Error(), "not enabled") {
					t.Fatal(err)
				}
			case 3:
				syncOne(s, stores[1-op&1], 1+int(arg%5))
			}
		}
		syncOne(stores[0], stores[1], 3)
		syncOne(stores[1], stores[0], 3)
		a, b := stores[0].syncBuckets(time.Now()), stores[1].syncBuckets(time.Now())
		if len(a) != len(b) {
			t.Fatalf("bucket counts differ: %d vs %d", len(a), len(b))
		}
		for i := range a {
			if a[i].scope != b[i].scope || !bytes.Equal(a[i].digest, b[i].digest) {
				t.Fatalf("bucket %q diverged from %q", a[i].scope, b[i].scope)
			}
			for _, s := range stores {
				if n := countRows(t, s, a[i].scope, "SELECT COUNT(*) FROM _mako_sync_tables"); n > maxDBSyncTables {
					t.Fatalf("%d synced tables", n)
				}
			}
		}
	})
}

// FuzzPluginSQL: whatever a plugin runs, a query changes nothing, a write
// leaves the synced rows as they are, and nothing temporary is made.
func FuzzPluginSQL(f *testing.F) {
	for _, s := range []string{
		"SELECT 1", "SELECT * FROM t", "WITH x AS (SELECT 1) SELECT * FROM x", "EXPLAIN SELECT 1",
		"SELECT 'a;b'; DROP TABLE t", "SELECT 1 /* x */ ; -- y", `SELECT "t"."v" FROM [t]`,
		"WITH x AS (SELECT 1) INSERT INTO t VALUES (1)", "SELECT 1; ", "PRAGMA x", "select`a`",
		"DELETE FROM '_mako_sync'", "ALTER TABLE t RENAME TO _mako_sync2", "VACUUM; ATTACH '' AS x", "REINDEX;PRAGMA auto_vacuum=0",
		"CREATE TRIGGER x AFTER INSERT ON items BEGIN DELETE FROM [_mako_sync]; END", "CREATE TEMP TABLE x AS SELECT 1", "ROLLBACK",
	} {
		f.Add(s)
	}
	ctx := context.Background()
	f.Fuzz(func(t *testing.T, sqlStr string) {
		store := newTestDBStore(t, defaultDBQuota)
		store.timeout = 5 * time.Second // for what never ends
		mustExec(t, store, "", "CREATE TABLE t (v TEXT)", "INSERT INTO t VALUES ('x')")
		if err := store.syncEnable(ctx, "", "items"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.syncPut(ctx, "", "items", "a", "{}"); err != nil {
			t.Fatal(err)
		}
		state := func(sql string) string {
			res, err := store.query(ctx, "", sql, nil)
			if err != nil {
				t.Fatal(err)
			}
			return strings.Join(res.RowsJson, ",")
		}
		const all = "SELECT (SELECT group_concat(sql, '|') FROM sqlite_master) || '/' || (SELECT group_concat(v, '|') FROM t)"
		const synced = `SELECT (SELECT group_concat(table_name || row_id || doc || hlc_wall || hlc_node || deleted) FROM _mako_sync), (SELECT group_concat(name) FROM _mako_sync_tables),
			(SELECT group_concat(name) FROM sqlite_master WHERE name LIKE '#_mako%' ESCAPE '#'), (SELECT count(*) FROM sqlite_temp_master), (SELECT count(*) FROM pragma_database_list WHERE name NOT IN ('main', 'temp'))`
		before := state(all)
		_, _ = store.query(ctx, "", sqlStr, nil)
		if after := state(all); after != before {
			t.Fatalf("query %q changed the database: %s -> %s", sqlStr, before, after)
		}
		before = state(synced)
		_, _ = store.exec(ctx, "", sqlStr, nil)
		_, _ = store.batch(ctx, "", []*hostapi.DbStatement{{Sql: sqlStr}, {Sql: sqlStr}})
		if after := state(synced); after != before {
			t.Fatalf("exec %q changed what is mako's: %s -> %s", sqlStr, before, after)
		}
	})
}

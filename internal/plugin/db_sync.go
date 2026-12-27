package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
)

// Peer-to-peer exchange of db:sync CRDT rows.
//
// A node never ships its whole state in one message. An exchange starts with
// a summary: a PluginSyncBundle whose buckets carry only (plugin, scope,
// digest). Each side then sends, in pages, the rows of every bucket whose
// digest differs from the other side's summary. A page is a PluginSyncBundle
// of bucket chunks: at most maxDBSyncRowsPerBucket rows per chunk and
// maxSyncPageBytes per page, far below protocol.MaxFrameSize. Merging is a
// per-row last-writer-wins, so chunks merge in any order and any number of
// times, and a bucket of any size converges over several pages.

const (
	// syncTombstoneTTL is how long a tombstone is kept. Older ones are
	// compacted away on every node alike, and an incoming one that old is
	// dropped. A peer offline for longer that still holds the row live will
	// bring it back.
	syncTombstoneTTL = 30 * 24 * time.Hour
	// maxDBSyncScopes caps the synced scope databases of one plugin, which
	// is also the most buckets of one plugin a summary, page or merge holds.
	maxDBSyncScopes = 64
	// maxSyncPageBytes bounds the rows of one page, leaving the rest of
	// protocol.MaxFrameSize to framing.
	maxSyncPageBytes = protocol.MaxFrameSize / 2
	// maxSyncNodeIDBytes bounds the HLC node ID of an incoming row.
	maxSyncNodeIDBytes = 256
	// syncPeerMemoTTL is how long a fruitless exchange holds off the next
	// one at the same digests, in case what made it fruitless was passing.
	syncPeerMemoTTL = 10 * time.Minute
)

// syncBucketState summarizes the synced rows of one scope database.
type syncBucketState struct {
	scope      string
	digest     []byte
	rows       int
	oldestTomb int64 // HLC wall time of the oldest tombstone; 0 without any
}

// syncKey orders a bucket's rows, as its primary key does.
type syncKey struct{ table, id string }

func tombstoneCutoff(now time.Time) int64 { return now.Add(-syncTombstoneTTL).UnixMilli() }

func (st *syncBucketState) expiry() int64 {
	if st.oldestTomb == 0 {
		return 0
	}
	return st.oldestTomb + syncTombstoneTTL.Milliseconds()
}

func (s *dbStore) invalidateBucketLocked(scopeKey string) {
	delete(s.buckets, dbFileName(scopeKey))
}

// withFileLocked runs fn on the database file name, through its open handle
// if there is one.
func (s *dbStore) withFileLocked(name string, fn func(*sql.DB) error) error {
	path := filepath.Join(s.dir, name)
	for _, h := range s.handles {
		if h.path == path {
			return fn(h.db)
		}
	}
	db, _, err := openHardenedSQLite(path)
	if err != nil {
		return err
	}
	defer db.Close()
	return fn(db)
}

// syncBuckets returns the non-empty synced buckets of this store, sorted by
// scope, at most maxDBSyncScopes of them.
func (s *dbStore) syncBuckets(now time.Time) []*syncBucketState {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.syncBucketsLocked(now, "")
	return out[:min(len(out), maxDBSyncScopes)]
}

// syncBucketsLocked summarizes every scope database but the file exclude,
// rescanning one only after a write to it or once its oldest tombstone
// expired. The returned states are never mutated.
func (s *dbStore) syncBucketsLocked(now time.Time, exclude string) []*syncBucketState {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil
	}
	cutoff := tombstoneCutoff(now)
	present := map[string]bool{}
	var out []*syncBucketState
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".sqlite") || name == exclude {
			continue
		}
		present[name] = true
		st := s.buckets[name]
		if st == nil || (st.oldestTomb != 0 && st.oldestTomb < cutoff) {
			err := s.withFileLocked(name, func(db *sql.DB) error {
				var err error
				st, err = scanSyncBucket(db, s.pluginID, cutoff)
				return err
			})
			if err != nil {
				delete(s.buckets, name)
				continue
			}
			s.buckets[name] = st
		}
		if st.rows > 0 {
			out = append(out, st)
		}
	}
	for name := range s.buckets {
		if !present[name] && name != exclude {
			delete(s.buckets, name)
		}
	}
	slices.SortFunc(out, func(a, b *syncBucketState) int { return strings.Compare(a.scope, b.scope) })
	return out
}

// checkNewSyncScopeLocked refuses the first synced row of scopeKey once the
// plugin has maxDBSyncScopes other synced scopes.
func (s *dbStore) checkNewSyncScopeLocked(scopeKey string) error {
	if n := len(s.syncBucketsLocked(time.Now(), dbFileName(scopeKey))); n >= maxDBSyncScopes {
		return fmt.Errorf("at most %d synced scope databases per plugin are allowed", maxDBSyncScopes)
	}
	return nil
}

// scanSyncBucket compacts expired tombstones of db, then digests its synced
// rows in key order without holding them in memory.
func scanSyncBucket(db *sql.DB, pluginID string, cutoff int64) (*syncBucketState, error) {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('_mako_sync', '_mako_sync_meta')`).Scan(&n); err != nil {
		return nil, err
	}
	if n < 2 {
		return &syncBucketState{}, nil
	}
	var scope string
	err := db.QueryRow(`SELECT v FROM _mako_sync_meta WHERE k = 'scope_key'`).Scan(&scope)
	if errors.Is(err, sql.ErrNoRows) {
		return &syncBucketState{}, nil
	}
	if err != nil {
		return nil, err
	}
	if _, _, err := parseScopeKey(scope); err != nil {
		return &syncBucketState{}, nil
	}
	if err := compactTombstones(db, cutoff); err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT table_name, row_id, doc, hlc_wall, hlc_logical, hlc_node, deleted FROM _mako_sync ORDER BY table_name, row_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	st := &syncBucketState{scope: scope}
	h := newBucketHasher(pluginID, scope)
	for rows.Next() {
		r, err := scanSyncRow(rows)
		if err != nil {
			return nil, err
		}
		h.add(r)
		st.rows++
		if wall := r.GetClock().GetWallTime(); r.GetDeleted() && (st.oldestTomb == 0 || wall < st.oldestTomb) {
			st.oldestTomb = wall
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if st.rows > 0 {
		st.digest = h.sum()
	}
	return st, nil
}

func scanSyncRow(rows *sql.Rows) (*protocol.PluginSyncRow, error) {
	r := &protocol.PluginSyncRow{Clock: &protocol.HLC{}}
	var del int
	if err := rows.Scan(&r.Table, &r.Id, &r.Doc, &r.Clock.WallTime, &r.Clock.Logical, &r.Clock.NodeId, &del); err != nil {
		return nil, err
	}
	r.Deleted = del != 0
	return r, nil
}

// compactTombstones drops tombstones older than cutoff with their projected
// rows. Which ones go depends only on the rows and the cutoff, so peers
// holding the same rows compact them alike.
func compactTombstones(db *sql.DB, cutoff int64) error {
	tables, err := func() ([]string, error) {
		rows, err := db.Query(`SELECT DISTINCT table_name FROM _mako_sync WHERE deleted = 1 AND hlc_wall < ?`, cutoff)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var t string
			if err := rows.Scan(&t); err != nil {
				return nil, err
			}
			out = append(out, t)
		}
		return out, rows.Err()
	}()
	if err != nil || len(tables) == 0 {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, t := range tables {
		var projected int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, t).Scan(&projected); err != nil {
			return err
		}
		if checkSyncTableName(t) != nil || projected == 0 {
			continue
		}
		if _, err := tx.Exec(fmt.Sprintf(`DELETE FROM "%s" WHERE deleted = 1 AND id IN (SELECT row_id FROM _mako_sync WHERE table_name = ? AND deleted = 1 AND hlc_wall < ?)`, t), t, cutoff); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM _mako_sync WHERE deleted = 1 AND hlc_wall < ?`, cutoff); err != nil {
		return err
	}
	return tx.Commit()
}

// exportChunk reads the rows of scope's bucket after key, in key order, up to
// maxRows rows and maxBytes of encoded rows. done reports that no row follows.
func (s *dbStore) exportChunk(scope string, after syncKey, maxRows, maxBytes int) (rows []*protocol.PluginSyncRow, size int, next syncKey, done bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := os.Stat(filepath.Join(s.dir, dbFileName(scope))); err != nil {
		return nil, 0, after, true, nil
	}
	h, err := s.openLocked(scope)
	if err != nil {
		return nil, 0, after, false, err
	}
	q, err := h.db.Query(`SELECT table_name, row_id, doc, hlc_wall, hlc_logical, hlc_node, deleted FROM _mako_sync
		WHERE (table_name, row_id) > (?, ?) ORDER BY table_name, row_id LIMIT ?`, after.table, after.id, maxRows+1)
	if err != nil {
		return nil, 0, after, false, err
	}
	defer q.Close()
	next, done = after, true
	for q.Next() {
		r, err := scanSyncRow(q)
		if err != nil {
			return nil, 0, after, false, err
		}
		n := proto.Size(r) + 4 // field tag and length prefix
		if len(rows) == maxRows || size+n > maxBytes {
			done = false
			break
		}
		rows = append(rows, r)
		size += n
		next = syncKey{r.GetTable(), r.GetId()}
	}
	if err := q.Err(); err != nil {
		return nil, 0, after, false, err
	}
	return rows, size, next, done, nil
}

// mergeBucket applies one incoming bucket chunk to its scope database,
// returning which tables had winning remote edits and how many rows changed.
// Rows of a table past maxDBSyncTables are skipped, not the whole chunk.
func (s *dbStore) mergeBucket(bucket *protocol.PluginSyncBucket) (tables []string, changed int, err error) {
	if bucket == nil || len(bucket.GetRows()) == 0 {
		return nil, 0, nil
	}
	if len(bucket.GetRows()) > maxDBSyncRowsPerBucket {
		return nil, 0, fmt.Errorf("sync bucket chunk exceeds %d rows", maxDBSyncRowsPerBucket)
	}
	scopeKey := bucket.GetScope()
	if _, _, err := parseScopeKey(scopeKey); err != nil {
		return nil, 0, err
	}
	now := time.Now()
	nowMs, cutoff := now.UnixMilli(), tombstoneCutoff(now)

	s.mu.Lock()
	defer s.mu.Unlock()
	synced := s.syncBucketsLocked(now, "")
	if !slices.ContainsFunc(synced, func(st *syncBucketState) bool { return st.scope == scopeKey }) && len(synced) >= maxDBSyncScopes {
		return nil, 0, fmt.Errorf("at most %d synced scope databases per plugin are allowed", maxDBSyncScopes)
	}
	h, err := s.openLocked(scopeKey)
	if err != nil {
		return nil, 0, err
	}
	if err := s.boundLocked(h); err != nil {
		return nil, 0, err
	}
	defer s.settleLocked()
	defer func() { err = s.quotaErr(err) }()
	tx, err := h.db.Begin()
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := ensureSyncSchemaTx(tx, scopeKey); err != nil {
		return nil, 0, err
	}
	var tableCount int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM _mako_sync_tables`).Scan(&tableCount); err != nil {
		return nil, 0, err
	}

	usable := map[string]bool{} // table -> registered (true) or over the cap (false)
	touched := map[string]bool{}
	for _, r := range bucket.GetRows() {
		table, id := r.GetTable(), r.GetId()
		if checkSyncTableName(table) != nil || checkSyncRowID(id) != nil {
			continue
		}
		doc := r.GetDoc()
		if r.GetDeleted() && doc == "" {
			doc = "{}"
		}
		if _, err := checkSyncDocJSON(doc); err != nil {
			continue
		}
		inHLC := protoToHLC(r.GetClock())
		if inHLC.IsZero() || crdt.Quarantined(inHLC, nowMs) || !validSyncNodeID(inHLC.NodeID) {
			continue
		}
		if r.GetDeleted() && inHLC.WallTime < cutoff {
			continue // compacted here already; keeping it would only re-expire it
		}
		s.clock.observe(inHLC, nowMs)

		var cur crdt.HLC
		if err := tx.QueryRow(`SELECT hlc_wall, hlc_logical, hlc_node FROM _mako_sync WHERE table_name = ? AND row_id = ?`, table, id).Scan(&cur.WallTime, &cur.Logical, &cur.NodeID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, 0, err
		}
		tieKey := s.pluginID + "\x00" + scopeKey + "\x00" + table + "\x00" + id
		if !inHLC.After(cur, tieKey) {
			continue
		}
		ok, seen := usable[table]
		if !seen {
			var registered int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM _mako_sync_tables WHERE name = ?`, table).Scan(&registered); err != nil {
				return nil, 0, err
			}
			ok = registered > 0 || tableCount < maxDBSyncTables
			if ok {
				if registered == 0 {
					tableCount++
				}
				if err := ensureSyncTableTx(tx, table); err != nil {
					return nil, 0, err
				}
			}
			usable[table] = ok
		}
		if !ok {
			continue
		}
		if err := putSyncRowTx(context.Background(), tx, table, id, doc, inHLC, r.GetDeleted()); err != nil {
			return nil, 0, err
		}
		touched[table] = true
		changed++
	}
	if changed == 0 {
		return nil, 0, nil
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	s.invalidateBucketLocked(scopeKey)
	for t := range touched {
		tables = append(tables, t)
	}
	slices.Sort(tables)
	return tables, changed, nil
}

func validSyncNodeID(id string) bool {
	return id != "" && len(id) <= maxSyncNodeIDBytes && utf8.ValidString(id) && !strings.ContainsFunc(id, protocol.Spoofing)
}

func protoToHLC(h *protocol.HLC) crdt.HLC {
	if h == nil {
		return crdt.HLC{}
	}
	return crdt.HLC{
		WallTime: h.GetWallTime(),
		Logical:  h.GetLogical(),
		NodeID:   h.GetNodeId(),
	}
}

// bucketHasher digests a bucket's rows, fed in key order.
type bucketHasher struct{ h hash.Hash }

func newBucketHasher(pluginID, scope string) bucketHasher {
	h := sha256.New()
	writeLenStr(h, pluginID)
	writeLenStr(h, scope)
	return bucketHasher{h}
}

func (b bucketHasher) add(r *protocol.PluginSyncRow) {
	writeLenStr(b.h, r.GetTable())
	writeLenStr(b.h, r.GetId())
	writeLenStr(b.h, r.GetDoc())
	var buf [13]byte
	binary.LittleEndian.PutUint64(buf[0:8], uint64(r.GetClock().GetWallTime()))
	binary.LittleEndian.PutUint32(buf[8:12], r.GetClock().GetLogical())
	if r.GetDeleted() {
		buf[12] = 1
	}
	b.h.Write(buf[:])
	writeLenStr(b.h, r.GetClock().GetNodeId())
}

func (b bucketHasher) sum() []byte { return b.h.Sum(nil) }

func syncBundleDigest(buckets []*protocol.PluginSyncBucket) []byte {
	if len(buckets) == 0 {
		return nil
	}
	h := sha256.New()
	for _, b := range buckets {
		writeLenStr(h, b.GetPluginId())
		writeLenStr(h, b.GetScope())
		h.Write(b.GetDigest())
	}
	return h.Sum(nil)
}

func writeLenStr(h interface{ Write([]byte) (int, error) }, s string) {
	var lenBuf [4]byte
	binary.LittleEndian.PutUint32(lenBuf[:], uint32(len(s)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write([]byte(s))
}

// syncPlugins lists the plugins granted db:sync, sorted by ID.
func (m *Manager) syncPlugins() []*plugin {
	m.mu.Lock()
	ps := make([]*plugin, 0, len(m.plugins))
	for _, p := range m.plugins {
		ps = append(ps, p)
	}
	m.mu.Unlock()
	ps = slices.DeleteFunc(ps, func(p *plugin) bool { return !p.hasGrant(hostapi.PermDbSync) })
	slices.SortFunc(ps, func(a, b *plugin) int { return strings.Compare(a.id, b.id) })
	return ps
}

// SyncDigest returns the 32-byte digest of every P2P-synced plugin SQLite
// bucket on this node (nil when no plugin has synced rows). It is cached until
// a synced row changes or the oldest tombstone expires, and a recompute
// rescans only the scope databases written since.
func (m *Manager) SyncDigest() []byte {
	m.syncDigestMu.Lock()
	if m.syncDigestValid && (m.syncDigestExpires == 0 || time.Now().UnixMilli() < m.syncDigestExpires) {
		out := slices.Clone(m.syncDigest)
		m.syncDigestMu.Unlock()
		return out
	}
	m.syncDigestMu.Unlock()
	return m.SyncSummary().GetDigest()
}

func (m *Manager) invalidateSyncDigest(notify bool) {
	m.syncDigestMu.Lock()
	m.syncDigestGen++
	m.syncDigestValid = false
	m.syncDigest = nil
	clear(m.syncPeers)
	m.syncDigestMu.Unlock()
	if notify && m.cfg.SyncChanged != nil {
		m.cfg.SyncChanged()
	}
}

// SyncSummary returns this node's synced buckets without their rows: the
// opening message of an exchange, and the reply to every message of one.
func (m *Manager) SyncSummary() *protocol.PluginSyncBundle {
	m.syncDigestMu.Lock()
	gen := m.syncDigestGen
	m.syncDigestMu.Unlock()

	now := time.Now()
	var buckets []*protocol.PluginSyncBucket
	var expires int64
	for _, p := range m.syncPlugins() {
		for _, st := range p.stores.db.syncBuckets(now) {
			buckets = append(buckets, &protocol.PluginSyncBucket{PluginId: p.id, Scope: st.scope, Digest: st.digest})
			if e := st.expiry(); e != 0 && (expires == 0 || e < expires) {
				expires = e
			}
		}
	}
	digest := syncBundleDigest(buckets)

	m.syncDigestMu.Lock()
	if m.syncDigestGen == gen {
		m.syncDigest = slices.Clone(digest)
		m.syncDigestValid = true
		m.syncDigestExpires = expires
	}
	m.syncDigestMu.Unlock()
	return &protocol.PluginSyncBundle{Digest: digest, Buckets: buckets}
}

// isSyncSummary reports whether b carries no rows.
func isSyncSummary(b *protocol.PluginSyncBundle) bool {
	return !slices.ContainsFunc(b.GetBuckets(), func(bk *protocol.PluginSyncBucket) bool { return len(bk.GetRows()) > 0 })
}

// SyncPages yields this node's rows of every bucket whose digest differs from
// the one remote names, in pages bounded by maxSyncPageBytes and chunks of at
// most maxDBSyncRowsPerBucket rows. Rows are read page by page. A failure to
// read is yielded, and ends the pages.
func (m *Manager) SyncPages(remote *protocol.PluginSyncBundle) iter.Seq2[*protocol.PluginSyncBundle, error] {
	return func(yield func(*protocol.PluginSyncBundle, error) bool) {
		type bucketID struct{ plugin, scope string }
		theirs := map[bucketID][]byte{}
		for _, b := range remote.GetBuckets() {
			theirs[bucketID{b.GetPluginId(), b.GetScope()}] = b.GetDigest()
		}
		page, pageBytes := &protocol.PluginSyncBundle{}, 0
		flush := func() bool {
			if len(page.Buckets) == 0 {
				return true
			}
			out := page
			page, pageBytes = &protocol.PluginSyncBundle{}, 0
			return yield(out, nil)
		}
		for _, p := range m.syncPlugins() {
			for _, st := range p.stores.db.syncBuckets(time.Now()) {
				if d, ok := theirs[bucketID{p.id, st.scope}]; ok && bytes.Equal(d, st.digest) {
					continue
				}
				overhead := len(p.id) + len(st.scope) + len(st.digest) + 16
				var after syncKey
				for {
					rows, size, next, done, err := p.stores.db.exportChunk(st.scope, after, maxDBSyncRowsPerBucket, maxSyncPageBytes-pageBytes-overhead)
					if err != nil {
						yield(nil, fmt.Errorf("export %s %q: %w", p.id, st.scope, err))
						return
					}
					if len(rows) > 0 {
						page.Buckets = append(page.Buckets, &protocol.PluginSyncBucket{PluginId: p.id, Scope: st.scope, Digest: st.digest, Rows: rows})
						pageBytes += size + overhead
						after = next
					} else if !done && pageBytes == 0 {
						// Merge bounds every row far below a page, so a
						// row that fits no page was not written by it.
						yield(nil, fmt.Errorf("export %s %q: a row after %q/%q exceeds a page", p.id, st.scope, after.table, after.id))
						return
					}
					if done {
						break
					}
					if !flush() {
						return
					}
				}
			}
		}
		flush()
	}
}

// MergeSyncBundle merges remote CRDT-synced plugin SQLite rows received from
// a mutually trusted peer. Only plugins installed and granted db:sync on this
// node accept incoming rows, from at most maxDBSyncScopes scopes per plugin.
// Changes publish db.synced for matching subscriptions.
func (m *Manager) MergeSyncBundle(bundle *protocol.PluginSyncBundle) bool {
	anyChanged := false
	scopes := map[string]map[string]bool{} // plugin -> scopes merged
	for _, bucket := range bundle.GetBuckets() {
		if len(bucket.GetRows()) == 0 {
			continue
		}
		pid, scope := bucket.GetPluginId(), bucket.GetScope()
		if pid == "" || strings.ContainsFunc(pid, unicode.IsSpace) {
			continue
		}
		seen := scopes[pid]
		if seen == nil {
			seen = map[string]bool{}
			scopes[pid] = seen
		}
		if !seen[scope] {
			if len(seen) >= maxDBSyncScopes {
				m.cfg.Log.Warn("plugin db sync bundle exceeds scope limit", "plugin", pid, "limit", maxDBSyncScopes)
				continue
			}
			seen[scope] = true
		}
		p, ok := m.plugin(pid)
		if !ok || !p.hasGrant(hostapi.PermDbSync) {
			continue
		}
		ev := p.dbSyncEnvelope(scope)
		tables, count, err := p.stores.db.mergeBucket(bucket)
		if err != nil {
			m.cfg.Log.Warn("plugin db sync merge failed", "plugin", pid, "scope", scope, "err", err)
			continue
		}
		if count > 0 {
			anyChanged = true
			p.publishDBSync(ev, tables, count)
		}
	}
	if anyChanged {
		m.invalidateSyncDigest(true)
	}
	return anyChanged
}

// SyncAsk sends one message of an exchange to the peer and returns its reply.
type SyncAsk func(*protocol.PluginSyncBundle) (*protocol.PluginSyncBundle, error)

type syncPeerMemo struct {
	local, remote []byte
	at            time.Time
}

// SyncWanted reports whether to open an exchange with peer, which advertises
// remoteDigest. It is not wanted when the digests agree, nor when the last
// exchange at these same two digests, within syncPeerMemoTTL, changed neither
// side: digests that cannot converge, such as for a plugin only one side has,
// are not chased at every state broadcast.
func (m *Manager) SyncWanted(peer string, remoteDigest []byte) bool {
	local := m.SyncDigest()
	if bytes.Equal(local, remoteDigest) {
		return false
	}
	m.syncDigestMu.Lock()
	memo, ok := m.syncPeers[peer]
	m.syncDigestMu.Unlock()
	return !ok || time.Since(memo.at) >= syncPeerMemoTTL || !bytes.Equal(memo.local, local) || !bytes.Equal(memo.remote, remoteDigest)
}

// SyncWithPeer runs the opening side of an exchange: it sends the summary,
// merges the reply (rows, from a peer predating summaries), and pushes every
// bucket the peer's summary differs on. The peer pushes back its own. It
// reports whether local rows changed.
func (m *Manager) SyncWithPeer(peer string, ask SyncAsk) (bool, error) {
	forget := func() {
		m.syncDigestMu.Lock()
		delete(m.syncPeers, peer)
		m.syncDigestMu.Unlock()
	}
	localSummary := m.SyncSummary()
	reply, err := ask(localSummary)
	if err != nil {
		forget()
		return false, err
	}
	changed := m.MergeSyncBundle(reply)
	pushed, remoteAfter, err := m.PushSync(reply, ask)
	changed = changed || pushed
	if err != nil || changed || !bytes.Equal(reply.GetDigest(), remoteAfter) || m.expectsPeerPushBack(localSummary, reply) {
		forget()
		return changed, err
	}
	local := m.SyncDigest()
	m.syncDigestMu.Lock()
	defer m.syncDigestMu.Unlock()
	if m.syncPeers == nil {
		m.syncPeers = map[string]syncPeerMemo{}
	}
	m.syncPeers[peer] = syncPeerMemo{local: local, remote: slices.Clone(remoteAfter), at: time.Now()}
	return false, nil
}

// expectsPeerPushBack reports whether remoteSummary advertises a bucket for a
// locally db:sync-granted plugin whose digest differs from localSummary, in
// which case convergence depends on the peer's pushBack rather than being an
// un-convergeable digest mismatch.
func (m *Manager) expectsPeerPushBack(localSummary, remoteSummary *protocol.PluginSyncBundle) bool {
	if !isSyncSummary(remoteSummary) {
		return false
	}
	type bucketID struct{ plugin, scope string }
	ours := make(map[bucketID][]byte, len(localSummary.GetBuckets()))
	for _, b := range localSummary.GetBuckets() {
		ours[bucketID{b.GetPluginId(), b.GetScope()}] = b.GetDigest()
	}
	for _, b := range remoteSummary.GetBuckets() {
		p, ok := m.plugin(b.GetPluginId())
		if !ok || !p.hasGrant(hostapi.PermDbSync) {
			continue
		}
		if d, ok := ours[bucketID{b.GetPluginId(), b.GetScope()}]; !ok || !bytes.Equal(d, b.GetDigest()) {
			return true
		}
	}
	return false
}

// PushSync sends the pages of every bucket remote's summary differs on, and
// merges the acks. It reports whether local rows changed, and the peer's
// digest after the last ack.
func (m *Manager) PushSync(remote *protocol.PluginSyncBundle, ask SyncAsk) (changed bool, remoteDigest []byte, err error) {
	remoteDigest = remote.GetDigest()
	for page, err := range m.SyncPages(remote) {
		if err != nil {
			return changed, remoteDigest, err
		}
		ack, err := ask(page)
		if err != nil {
			return changed, remoteDigest, err
		}
		if m.MergeSyncBundle(ack) {
			changed = true
		}
		remoteDigest = ack.GetDigest()
	}
	return changed, remoteDigest, nil
}

// HandleSyncRequest answers one message of an exchange a peer opened: it
// merges the rows, and replies with this node's summary. pushBack reports
// that the message was the peer's summary and differs from this node's, so
// this node should push its differing buckets with PushSync(req, ...).
func (m *Manager) HandleSyncRequest(req *protocol.PluginSyncBundle) (reply *protocol.PluginSyncBundle, changed, pushBack bool) {
	changed = m.MergeSyncBundle(req)
	reply = m.SyncSummary()
	pushBack = isSyncSummary(req) && !bytes.Equal(req.GetDigest(), reply.GetDigest())
	return reply, changed, pushBack
}

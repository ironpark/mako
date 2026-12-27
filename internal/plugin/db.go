package plugin

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
)

// Sandboxed per-scope SQLite databases (permission "db") and row-level CRDT
// synced tables (permission "db:sync") replicated between mutually trusted
// peers over Mako's IVNP mesh.

const (
	dbOpsPerMinute   = 300
	defaultDBQuota   = 32 << 20 // 32 MiB total across all scopes of one plugin
	dbPageSize       = 4 << 10
	maxDBFilePages   = 4096 // 16 MiB per single SQLite file
	maxDBQueryRows   = 500
	maxDBResultBytes = 1 << 20 // 1 MiB per query response
	// maxDBValueBytes is SQLITE_LIMIT_LENGTH on every connection that runs
	// plugin SQL: no string, blob or stored row may exceed it, so a value
	// too large for a whole response fails inside SQLite instead of being
	// materialized and copied onto the Go heap.
	maxDBValueBytes = maxDBResultBytes
	// maxDBQueryColumns caps a query's result columns, checked before the
	// statement runs, so one row costs at most maxDBQueryColumns *
	// maxDBValueBytes. SQLITE_LIMIT_COLUMN cannot be used: it also applies
	// to the schema, and would make databases with wider tables unreadable.
	maxDBQueryColumns = 64
	maxDBQueryTimeout = 500 * time.Millisecond
	maxDBBatchStmts   = 64
	maxDBSQLBytes     = 64 << 10
	maxDBParams       = 64
	maxDBParamBytes   = 256 << 10
	maxDBDocBytes     = 256 << 10
	maxDBRowIDBytes   = 256
	maxDBSyncTables   = 16
	// maxDBSyncRowsPerBucket caps the live rows a plugin may write into one
	// synced scope database, and the rows of one bucket chunk on the wire.
	// Merges accept any number of chunks: a union of peers may exceed it.
	maxDBSyncRowsPerBucket = 2000
	maxDBOpenHandles       = 16
)

var syncTableNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// dbStore manages a single plugin's sandboxed SQLite files, one per scopeKey,
// under plugin-data/<plugin-id>/db/.
type dbStore struct {
	pluginID string
	dir      string
	quota    int
	timeout  time.Duration // of a statement; twice it of a batch
	clock    *syncClock
	onDirty  func()

	mu      sync.Mutex
	handles map[string]*dbHandle        // scopeKey -> open handle
	buckets map[string]*syncBucketState // file name -> synced-row summary, dropped on write
}

type dbHandle struct {
	db       *sql.DB
	policy   *sqlPolicy
	path     string
	scopeKey string
	lastUsed time.Time
	syncInit bool
}

// syncClock guards a Manager-wide crdt.Clock used to stamp plugin DB CRDT rows.
type syncClock struct {
	mu    sync.Mutex
	clock *crdt.Clock
}

func newSyncClock(nodeID string) *syncClock {
	if nodeID == "" {
		nodeID = "local"
	}
	return &syncClock{clock: crdt.NewClock(nodeID, true)}
}

func (c *syncClock) tick() crdt.HLC {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.clock.Now(time.Now().UnixMilli())
}

func (c *syncClock) observe(h crdt.HLC, now int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clock.Observe(h, now)
}

func newDBStore(pluginID, dir string, quota int, clock *syncClock, onDirty func()) *dbStore {
	if quota <= 0 {
		quota = defaultDBQuota
	}
	return &dbStore{
		pluginID: pluginID,
		dir:      dir,
		quota:    quota,
		timeout:  maxDBQueryTimeout,
		clock:    clock,
		onDirty:  onDirty,
		handles:  map[string]*dbHandle{},
		buckets:  map[string]*syncBucketState{},
	}
}

func dbFileName(scopeKey string) string {
	if scopeKey == "" {
		return "global.sqlite"
	}
	sum := sha256.Sum256([]byte(scopeKey))
	return "s-" + hex.EncodeToString(sum[:8]) + ".sqlite"
}

func (s *dbStore) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, h := range s.handles {
		_ = h.db.Close()
		delete(s.handles, k)
	}
}

// used is the bytes of the plugin's databases and their write-ahead logs. A
// log's index (-shm) is not the plugin's data, and goes as the log does.
func (s *dbStore) used() int64 {
	var total int64
	s.eachFile(func(_ string, size int64) { total += size })
	return total
}

func (s *dbStore) eachFile(fn func(name string, size int64)) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), "-shm") {
			continue
		}
		if fi, err := e.Info(); err == nil {
			fn(e.Name(), fi.Size())
		}
	}
}

// roomLocked is the pages h's database may grow to (its max_page_count) in
// what the quota leaves beside the plugin's others. Every database gives
// its free pages back as they come free (auto_vacuum), so that a page
// counted is a page used; the logs are not counted, but kept within the
// quota by settleLocked.
func (s *dbStore) roomLocked(h *dbHandle) (int64, error) {
	open := map[string]bool{}
	left := int64(s.quota)
	var own int64
	for _, o := range s.handles {
		open[filepath.Base(o.path)] = true
		var pages int64
		if err := o.db.QueryRow("PRAGMA page_count").Scan(&pages); err != nil {
			return 0, err
		}
		left -= pages * dbPageSize
		if o == h {
			own = pages
		}
	}
	s.eachFile(func(name string, size int64) {
		if !open[strings.TrimSuffix(name, "-wal")] {
			left -= size
		}
	})
	return min(maxDBFilePages, own+max(0, left/dbPageSize)), nil
}

// maxPages is the statement that bounds a database to n pages. SQLite
// refuses what would grow it past them, and takes one larger already as
// bounded to what it is.
func maxPages(n int64) string { return fmt.Sprintf("PRAGMA max_page_count = %d", n) }

// boundLocked bounds h's database for a write of mako's own.
func (s *dbStore) boundLocked(h *dbHandle) error {
	room, err := s.roomLocked(h)
	if err != nil {
		return err
	}
	_, err = h.db.Exec(maxPages(room))
	return err
}

// settleLocked empties the logs into their databases once both together are
// over the quota.
func (s *dbStore) settleLocked() {
	if s.used() <= int64(s.quota) {
		return
	}
	for _, h := range s.handles {
		_, _ = h.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	}
}

// errNoRoom is a deletion that would leave more than it found, past what
// the database may grow to.
var errNoRoom = errors.New("the deletion leaves more than there was")

// quotaErr says it was the quota, for a write there was no room for.
func (s *dbStore) quotaErr(err error) error {
	se, ok := errors.AsType[*sqlite.Error](err)
	if ok && se.Code()&0xff == sqlite3.SQLITE_FULL || errors.Is(err, errNoRoom) {
		return fmt.Errorf("plugin database quota reached, %d MiB in all and %d MiB for one database: %w", s.quota>>20, maxDBFilePages*dbPageSize>>20, err)
	}
	return err
}

func (s *dbStore) openLocked(scopeKey string) (*dbHandle, error) {
	if _, _, err := parseScopeKey(scopeKey); err != nil {
		return nil, err
	}
	if h, ok := s.handles[scopeKey]; ok {
		h.lastUsed = time.Now()
		return h, nil
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	// Evict least-recently-used handle if too many scope DBs are open at once.
	if len(s.handles) >= maxDBOpenHandles {
		var victimKey string
		var victimTime time.Time
		for k, h := range s.handles {
			if victimKey == "" || h.lastUsed.Before(victimTime) {
				victimKey, victimTime = k, h.lastUsed
			}
		}
		if victimKey != "" {
			_ = s.handles[victimKey].db.Close()
			delete(s.handles, victimKey)
		}
	}
	path := filepath.Join(s.dir, dbFileName(scopeKey))
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) && s.used()+dbPageSize > int64(s.quota) {
		return nil, fmt.Errorf("plugin database quota of %d MiB reached: no room for another database", s.quota>>20)
	}
	db, policy, err := openHardenedSQLite(path)
	if err != nil {
		return nil, err
	}
	h := &dbHandle{db: db, policy: policy, path: path, scopeKey: scopeKey, lastUsed: time.Now()}
	s.handles[scopeKey] = h
	return h, nil
}

// withSandboxConn runs fn on db's connection with the limits plugin SQL runs
// under. Limits are per connection and database/sql may replace a broken one,
// so they are set on every use rather than once at open.
func withSandboxConn(ctx context.Context, db *sql.DB, fn func(*sql.Conn) error) error {
	c, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := sqlite.Limit(c, sqlite3.SQLITE_LIMIT_LENGTH, maxDBValueBytes); err != nil {
		return err
	}
	return fn(c)
}

// queryColumnCount prepares query without running it and counts its result
// columns. The driver steps the first row inside QueryContext, so this is the
// last point where a too-wide row has not been computed yet.
func queryColumnCount(c *sql.Conn, query string) (int, error) {
	var n int
	err := c.Raw(func(dc any) error {
		ci, ok := dc.(interface {
			ColumnInfo(string) ([]sqlite.ColumnInfo, error)
		})
		if !ok {
			return fmt.Errorf("sqlite connection %T cannot describe columns", dc)
		}
		info, err := ci.ColumnInfo(query)
		n = len(info)
		return err
	})
	return n, err
}

func ensureSyncSchemaTx(tx *sql.Tx, scopeKey string) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS _mako_sync_meta (k TEXT PRIMARY KEY, v TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS _mako_sync_tables (name TEXT PRIMARY KEY)`,
		`CREATE TABLE IF NOT EXISTS _mako_sync (
			table_name TEXT NOT NULL,
			row_id TEXT NOT NULL,
			doc TEXT NOT NULL,
			hlc_wall INTEGER NOT NULL,
			hlc_logical INTEGER NOT NULL,
			hlc_node TEXT NOT NULL,
			deleted INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (table_name, row_id)
		)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	_, err := tx.Exec(`INSERT OR REPLACE INTO _mako_sync_meta (k, v) VALUES ('scope_key', ?)`, scopeKey)
	return err
}

func ensureSyncTableTx(tx *sql.Tx, table string) error {
	if err := checkSyncTableName(table); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO _mako_sync_tables (name) VALUES (?)`, table); err != nil {
		return err
	}
	ddl := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS "%s" (
		id TEXT PRIMARY KEY,
		doc TEXT NOT NULL,
		updated_at INTEGER NOT NULL,
		deleted INTEGER NOT NULL DEFAULT 0
	)`, table)
	_, err := tx.Exec(ddl)
	return err
}

func checkSyncTableName(table string) error {
	if !syncTableNameRe.MatchString(table) {
		return fmt.Errorf("sync table %q must be lowercase letters, digits and underscores, starting with a letter", table)
	}
	if strings.HasPrefix(table, "_mako_") || strings.HasPrefix(table, "sqlite_") {
		return fmt.Errorf("sync table %q uses a reserved prefix", table)
	}
	return nil
}

func checkSyncRowID(id string) error {
	if id == "" || len(id) > maxDBRowIDBytes || !utf8.ValidString(id) || strings.ContainsFunc(id, protocol.Spoofing) {
		return fmt.Errorf("row id must be valid UTF-8 of 1 to %d bytes without control characters", maxDBRowIDBytes)
	}
	return nil
}

func checkSyncDocJSON(doc string) (string, error) {
	if len(doc) == 0 || len(doc) > maxDBDocBytes || !utf8.ValidString(doc) {
		return "", fmt.Errorf("doc_json must be valid UTF-8 JSON of 1 to %d KiB", maxDBDocBytes>>10)
	}
	if !json.Valid([]byte(doc)) {
		return "", errors.New("doc_json is not valid JSON")
	}
	return doc, nil
}

// checkSQL validates that sqlStr is one SQL statement. What the statement
// may do is SQLite's to ask of the connection's sqlPolicy, which knows it
// from the statement as compiled, not from its words.
func checkSQL(sqlStr string) error {
	if len(sqlStr) == 0 || len(sqlStr) > maxDBSQLBytes || !utf8.ValidString(sqlStr) {
		return fmt.Errorf("sql must be valid UTF-8 of 1 to %d KiB", maxDBSQLBytes>>10)
	}
	if strings.IndexByte(sqlStr, 0) >= 0 {
		return errors.New("sql may not contain NUL, where SQLite would stop reading")
	}
	some, multi, err := scanSQL(sqlStr)
	switch {
	case err != nil:
		return err
	case multi:
		return errors.New("multiple SQL statements are not allowed; use batch for transactions")
	case !some:
		return errors.New("sql statement is empty")
	}
	return nil
}

// scanSQL reports whether src holds a statement, and whether anything
// follows the ';' that ends it, outside quotes and comments.
func scanSQL(src string) (some, multi bool, err error) {
	ended := false
	for i := 0; i < len(src); {
		rest := src[i:]
		switch c := src[i]; {
		case strings.IndexByte(" \t\n\r\f", c) >= 0:
			i++
			continue
		case strings.HasPrefix(rest, "--"):
			n := strings.IndexByte(rest, '\n')
			if n < 0 {
				return some, false, nil
			}
			i += n + 1
			continue
		case strings.HasPrefix(rest, "/*"):
			n := strings.Index(rest[2:], "*/")
			if n < 0 {
				return false, false, errors.New("unterminated SQL block comment")
			}
			i += n + 4
			continue
		case c == ';':
			ended = true
			i++
			continue
		}
		if ended {
			return some, true, nil
		}
		some = true
		quote := src[i]
		switch quote {
		case '[':
			quote = ']'
		case '\'', '"', '`':
		default:
			i++
			continue
		}
		// A doubled quote is read as the end of one quoted token and the
		// start of another, which ends where the whole does.
		n := strings.IndexByte(rest[1:], quote)
		if n < 0 {
			return false, false, errors.New("unterminated SQL string or identifier")
		}
		i += n + 2
	}
	return some, false, nil
}

func decodeSQLParams(raw []string) ([]any, error) {
	if len(raw) > maxDBParams {
		return nil, fmt.Errorf("at most %d SQL parameters are allowed", maxDBParams)
	}
	out := make([]any, len(raw))
	for i, s := range raw {
		if len(s) > maxDBParamBytes {
			return nil, fmt.Errorf("SQL parameter %d exceeds %d KiB", i, maxDBParamBytes>>10)
		}
		dec := json.NewDecoder(strings.NewReader(s))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			return nil, fmt.Errorf("SQL parameter %d is not valid JSON: %w", i, err)
		}
		switch x := v.(type) {
		case nil:
			out[i] = nil
		case bool:
			if x {
				out[i] = int64(1)
			} else {
				out[i] = int64(0)
			}
		case string:
			out[i] = x
		case json.Number:
			if iv, err := x.Int64(); err == nil {
				out[i] = iv
			} else if fv, err := x.Float64(); err == nil {
				out[i] = fv
			} else {
				return nil, fmt.Errorf("SQL parameter %d has invalid number %q", i, x)
			}
		default:
			return nil, fmt.Errorf("SQL parameter %d must be a scalar (null, boolean, number, or string)", i)
		}
	}
	return out, nil
}

func (s *dbStore) query(ctx context.Context, scopeKey, sqlStr string, rawParams []string) (*hostapi.QueryResponse, error) {
	if err := checkSQL(sqlStr); err != nil {
		return nil, err
	}
	params, err := decodeSQLParams(rawParams)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h, err := s.openLocked(scopeKey)
	if err != nil {
		return nil, err
	}
	qctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var out *hostapi.QueryResponse
	err = withSandboxConn(qctx, h.db, func(c *sql.Conn) error {
		h.policy.enter(sqlQuery)
		defer h.policy.leave()
		n, err := queryColumnCount(c, sqlStr)
		if err != nil {
			return h.policy.explain(err)
		}
		if !h.policy.asked {
			return errors.New("query requires SELECT, WITH, or EXPLAIN")
		}
		if n > maxDBQueryColumns {
			return fmt.Errorf("query returns %d columns; at most %d are allowed", n, maxDBQueryColumns)
		}
		h.policy.run()
		rows, err := c.QueryContext(qctx, sqlStr, params...)
		if err != nil {
			return err
		}
		defer rows.Close()
		out, err = collectQueryRows(rows)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// collectQueryRows encodes rows as JSON arrays within maxDBQueryRows and
// maxDBResultBytes. A row is measured before it is encoded, so a value that
// cannot fit is never base64- or JSON-encoded.
func collectQueryRows(rows *sql.Rows) (*hostapi.QueryResponse, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := &hostapi.QueryResponse{Columns: cols}
	totalBytes := 0
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if len(out.RowsJson) >= maxDBQueryRows {
			out.Truncated = true
			break
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		if totalBytes+encodedRowFloor(vals) > maxDBResultBytes {
			out.Truncated = true
			break
		}
		row := make([]any, len(cols))
		for i, v := range vals {
			switch b := v.(type) {
			case []byte:
				if utf8.Valid(b) {
					row[i] = string(b)
				} else {
					row[i] = base64.StdEncoding.EncodeToString(b)
				}
			default:
				row[i] = v
			}
		}
		enc, err := json.Marshal(row)
		if err != nil {
			return nil, err
		}
		if totalBytes+len(enc) > maxDBResultBytes {
			out.Truncated = true
			break
		}
		totalBytes += len(enc)
		out.RowsJson = append(out.RowsJson, string(enc))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// encodedRowFloor is a lower bound on the JSON encoding of a scanned row.
func encodedRowFloor(vals []any) int {
	n := 1 + len(vals) // brackets and commas
	for _, v := range vals {
		switch b := v.(type) {
		case []byte:
			if utf8.Valid(b) {
				n += len(b) + 2
			} else {
				n += base64.StdEncoding.EncodedLen(len(b)) + 2
			}
		case string:
			n += len(b) + 2
		default:
			n++
		}
	}
	return n
}

// writeLocked runs fn, which runs the plugin's statements through w, on h's
// database, within the quota.
func (s *dbStore) writeLocked(ctx context.Context, h *dbHandle, timeout time.Duration, fn func(ctx context.Context, w *sqlWriter) error) error {
	room, err := s.roomLocked(h)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	defer s.settleLocked()
	return s.quotaErr(withSandboxConn(ctx, h.db, func(c *sql.Conn) error {
		return fn(ctx, &sqlWriter{c: c, policy: h.policy, room: room})
	}))
}

func (s *dbStore) exec(ctx context.Context, scopeKey, sqlStr string, rawParams []string) (*hostapi.ExecResponse, error) {
	if err := checkSQL(sqlStr); err != nil {
		return nil, err
	}
	params, err := decodeSQLParams(rawParams)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h, err := s.openLocked(scopeKey)
	if err != nil {
		return nil, err
	}
	var out *hostapi.ExecResponse
	err = s.writeLocked(ctx, h, s.timeout, func(ctx context.Context, w *sqlWriter) error {
		var err error
		out, err = w.exec(ctx, sqlStr, params)
		return err
	})
	return out, err
}

func execResponse(res sql.Result) *hostapi.ExecResponse {
	aff, _ := res.RowsAffected()
	lastID, _ := res.LastInsertId()
	return &hostapi.ExecResponse{RowsAffected: int32(aff), LastInsertId: float64(lastID)}
}

func (s *dbStore) batch(ctx context.Context, scopeKey string, stmts []*hostapi.DbStatement) (*hostapi.BatchResponse, error) {
	if len(stmts) == 0 {
		return &hostapi.BatchResponse{}, nil
	}
	if len(stmts) > maxDBBatchStmts {
		return nil, fmt.Errorf("at most %d statements per batch are allowed", maxDBBatchStmts)
	}
	decoded := make([][]any, len(stmts))
	for i, st := range stmts {
		if err := checkSQL(st.GetSql()); err != nil {
			return nil, fmt.Errorf("statement %d: %w", i, err)
		}
		p, err := decodeSQLParams(st.GetParamsJson())
		if err != nil {
			return nil, fmt.Errorf("statement %d: %w", i, err)
		}
		decoded[i] = p
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h, err := s.openLocked(scopeKey)
	if err != nil {
		return nil, err
	}
	results := make([]*hostapi.ExecResponse, len(stmts))
	err = s.writeLocked(ctx, h, s.timeout*2, func(ctx context.Context, w *sqlWriter) error {
		// The statements end with ctx, and the transaction with this call:
		// ended by ctx too, it would be rolled back beside a statement,
		// under the policy of the plugin's SQL, which refuses it.
		tx, err := w.c.BeginTx(context.WithoutCancel(ctx), nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		for i, st := range stmts {
			if results[i], err = w.exec(ctx, st.GetSql(), decoded[i]); err != nil {
				return fmt.Errorf("statement %d: %w", i, err)
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return nil, err
	}
	return &hostapi.BatchResponse{Results: results}, nil
}

func (s *dbStore) stats(ctx context.Context, scopeKey string) (*hostapi.StatsResponse, error) {
	if _, _, err := parseScopeKey(scopeKey); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var syncTables []string
	path := filepath.Join(s.dir, dbFileName(scopeKey))
	if _, err := os.Stat(path); err == nil {
		h, err := s.openLocked(scopeKey)
		if err == nil {
			qctx, cancel := context.WithTimeout(ctx, s.timeout)
			rows, qerr := h.db.QueryContext(qctx, `SELECT name FROM _mako_sync_tables ORDER BY name`)
			if qerr == nil {
				for rows.Next() {
					var name string
					if rows.Scan(&name) == nil {
						syncTables = append(syncTables, name)
					}
				}
				_ = rows.Close()
			}
			cancel()
		}
	}
	return &hostapi.StatsResponse{
		UsedBytes:  uint32(s.used()),
		QuotaBytes: uint32(s.quota),
		SyncTables: syncTables,
	}, nil
}

func (s *dbStore) syncEnable(ctx context.Context, scopeKey, table string) (err error) {
	if err := checkSyncTableName(table); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h, err := s.openLocked(scopeKey)
	if err != nil {
		return err
	}
	if err := s.boundLocked(h); err != nil {
		return err
	}
	defer s.settleLocked()
	defer func() { err = s.quotaErr(err) }()
	qctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	tx, err := h.db.BeginTx(qctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := ensureSyncSchemaTx(tx, scopeKey); err != nil {
		return err
	}
	var count int
	if err := tx.QueryRowContext(qctx, `SELECT COUNT(*) FROM _mako_sync_tables WHERE name != ?`, table).Scan(&count); err != nil {
		return err
	}
	if count >= maxDBSyncTables {
		return fmt.Errorf("at most %d synced tables per scope database are allowed", maxDBSyncTables)
	}
	if err := ensureSyncTableTx(tx, table); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	h.syncInit = true
	return nil
}

func (s *dbStore) syncPut(ctx context.Context, scopeKey, table, id, docJSON string) (int64, error) {
	if err := checkSyncTableName(table); err != nil {
		return 0, err
	}
	if err := checkSyncRowID(id); err != nil {
		return 0, err
	}
	doc, err := checkSyncDocJSON(docJSON)
	if err != nil {
		return 0, err
	}
	wall, err := s.syncWrite(ctx, scopeKey, table, func(qctx context.Context, tx *sql.Tx) (int64, bool, error) {
		var live int
		if err := tx.QueryRowContext(qctx, `SELECT COUNT(*) FROM _mako_sync WHERE deleted = 0 AND NOT (table_name = ? AND row_id = ?)`, table, id).Scan(&live); err != nil {
			return 0, false, err
		}
		if live >= maxDBSyncRowsPerBucket {
			return 0, false, fmt.Errorf("synced bucket reached limit of %d live rows", maxDBSyncRowsPerBucket)
		}
		var hasRows int
		if err := tx.QueryRowContext(qctx, `SELECT EXISTS (SELECT 1 FROM _mako_sync)`).Scan(&hasRows); err != nil {
			return 0, false, err
		}
		if hasRows == 0 {
			if err := s.checkNewSyncScopeLocked(scopeKey); err != nil {
				return 0, false, err
			}
		}
		hlc := s.clock.tick()
		if err := putSyncRowTx(qctx, tx, table, id, doc, hlc, false); err != nil {
			return 0, false, err
		}
		return hlc.WallTime, true, nil
	})
	return wall, err
}

// syncDelete tombstones a synced row. Deleting a row that was never written,
// or is already deleted, writes nothing: a tombstone must stand for a row.
func (s *dbStore) syncDelete(ctx context.Context, scopeKey, table, id string) (bool, error) {
	if err := checkSyncTableName(table); err != nil {
		return false, err
	}
	if err := checkSyncRowID(id); err != nil {
		return false, err
	}
	_, err := s.syncWrite(ctx, scopeKey, table, func(qctx context.Context, tx *sql.Tx) (int64, bool, error) {
		var syncLive, projLive int
		if err := tx.QueryRowContext(qctx, `SELECT COUNT(*) FROM _mako_sync WHERE table_name = ? AND row_id = ? AND deleted = 0`, table, id).Scan(&syncLive); err != nil {
			return 0, false, err
		}
		if err := tx.QueryRowContext(qctx, fmt.Sprintf(`SELECT COUNT(*) FROM "%s" WHERE id = ? AND deleted = 0`, table), id).Scan(&projLive); err != nil {
			return 0, false, err
		}
		if syncLive == 0 && projLive == 0 {
			return 0, false, nil
		}
		hlc := s.clock.tick()
		if err := putSyncRowTx(qctx, tx, table, id, "{}", hlc, true); err != nil {
			return 0, false, err
		}
		return hlc.WallTime, true, nil
	})
	if errors.Is(err, errSyncNoop) {
		return false, nil
	}
	return err == nil, err
}

var errSyncNoop = errors.New("sync write changed nothing")

// syncWrite runs one local write to a synced table in a transaction, under the
// quota, and reports the change to the store's digest cache and onDirty. write
// returns whether it changed anything; a write that did not returns errSyncNoop.
func (s *dbStore) syncWrite(ctx context.Context, scopeKey, table string, write func(context.Context, *sql.Tx) (int64, bool, error)) (int64, error) {
	wall, err := func() (int64, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		h, err := s.openLocked(scopeKey)
		if err != nil {
			return 0, err
		}
		if err := s.boundLocked(h); err != nil {
			return 0, err
		}
		defer s.settleLocked()
		qctx, cancel := context.WithTimeout(ctx, s.timeout)
		defer cancel()
		tx, err := h.db.BeginTx(qctx, nil)
		if err != nil {
			return 0, err
		}
		defer func() { _ = tx.Rollback() }()
		if err := ensureSyncSchemaTx(tx, scopeKey); err != nil {
			return 0, err
		}
		var exists int
		if err := tx.QueryRowContext(qctx, `SELECT COUNT(*) FROM _mako_sync_tables WHERE name = ?`, table).Scan(&exists); err != nil {
			return 0, err
		}
		if exists == 0 {
			return 0, fmt.Errorf("table %q is not enabled for sync (call syncEnable first)", table)
		}
		wall, changed, err := write(qctx, tx)
		if err != nil {
			return 0, err
		}
		if !changed {
			return 0, errSyncNoop
		}
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		s.invalidateBucketLocked(scopeKey)
		return wall, nil
	}()
	if err != nil {
		return 0, s.quotaErr(err)
	}
	if s.onDirty != nil {
		s.onDirty()
	}
	return wall, nil
}

// putSyncRowTx writes one CRDT row and its projection.
func putSyncRowTx(ctx context.Context, tx *sql.Tx, table, id, doc string, hlc crdt.HLC, deleted bool) error {
	del := 0
	if deleted {
		del = 1
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT OR REPLACE INTO _mako_sync (table_name, row_id, doc, hlc_wall, hlc_logical, hlc_node, deleted) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		table, id, doc, hlc.WallTime, hlc.Logical, hlc.NodeID, del,
	); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT OR REPLACE INTO "%s" (id, doc, updated_at, deleted) VALUES (?, ?, ?, ?)`, table), id, doc, hlc.WallTime, del)
	return err
}

func (p *plugin) dbSyncEnvelope(scope string) BusEvent {
	return BusEvent{Topic: "db.synced", Scope: scope, Node: p.m.cfg.NodeID, InstallID: p.currentInstallID(), AuthEpoch: p.currentAuthEpoch()}
}

func (p *plugin) deliverDBSync(scope string, tables []string, count int) {
	p.publishDBSync(p.dbSyncEnvelope(scope), tables, count)
}

func (p *plugin) publishDBSync(ev BusEvent, tables []string, count int) {
	if count <= 0 {
		return
	}
	payload := &hostapi.DbSynced{Tables: slices.DeleteFunc(mergedStrings(nil, tables), func(table string) bool { return table == "" }), Rows: uint32(min(uint64(count), math.MaxUint32))}
	ev.Resync = uint64(count) > math.MaxUint32
	ev.Payload = payload
	if p.busWanted(ev.Topic) {
		p.publishBusEvent(ev)
	}
}

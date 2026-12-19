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
	maxDBFilePages   = 4096     // 16 MiB per single SQLite file (4 KiB pages)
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
	clock    *syncClock
	onDirty  func()

	mu      sync.Mutex
	handles map[string]*dbHandle        // scopeKey -> open handle
	buckets map[string]*syncBucketState // file name -> synced-row summary, dropped on write
}

type dbHandle struct {
	db       *sql.DB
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

func (s *dbStore) used() int64 {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0
	}
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if fi, err := e.Info(); err == nil {
			total += fi.Size()
		}
	}
	return total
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
	db, err := openHardenedSQLite(path)
	if err != nil {
		return nil, err
	}
	h := &dbHandle{db: db, path: path, scopeKey: scopeKey, lastUsed: time.Now()}
	s.handles[scopeKey] = h
	return h, nil
}

func openHardenedSQLite(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	pragmas := []string{
		"PRAGMA journal_mode = WAL",
		"PRAGMA busy_timeout = 2000",
		"PRAGMA foreign_keys = ON",
		"PRAGMA trusted_schema = OFF",
		"PRAGMA cell_size_check = ON",
		fmt.Sprintf("PRAGMA max_page_count = %d", maxDBFilePages),
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("sqlite init (%s): %w", p, err)
		}
	}
	return db, nil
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

// checkSQL validates that sqlStr is a single safe SQLite statement and enforces
// read-only queries, blocks dangerous statements (ATTACH/PRAGMA/etc.), and
// prevents plugins from mutating internal _mako_sync tables directly.
func checkSQL(sqlStr string, readOnly bool) error {
	if len(sqlStr) == 0 || len(sqlStr) > maxDBSQLBytes || !utf8.ValidString(sqlStr) {
		return fmt.Errorf("sql must be valid UTF-8 of 1 to %d KiB", maxDBSQLBytes>>10)
	}
	tokens, multi, err := scanSQLTokens(sqlStr)
	if err != nil {
		return err
	}
	if multi {
		return errors.New("multiple SQL statements are not allowed; use batch for transactions")
	}
	if len(tokens) == 0 {
		return errors.New("sql statement is empty")
	}
	first := strings.ToUpper(tokens[0])
	if readOnly {
		switch first {
		case "SELECT", "WITH", "EXPLAIN":
		default:
			return fmt.Errorf("query requires SELECT, WITH, or EXPLAIN (got %s)", first)
		}
	} else {
		switch first {
		case "ATTACH", "DETACH", "PRAGMA", "VACUUM", "REINDEX", "BEGIN", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE":
			return fmt.Errorf("SQL statement %s is not allowed", first)
		}
	}
	for _, tok := range tokens {
		upper := strings.ToUpper(tok)
		switch upper {
		case "ATTACH", "DETACH", "PRAGMA", "LOAD_EXTENSION":
			return fmt.Errorf("SQL keyword %s is not allowed", upper)
		}
		if readOnly {
			switch upper {
			case "INSERT", "UPDATE", "DELETE", "REPLACE", "CREATE", "DROP", "ALTER", "VACUUM", "REINDEX":
				return fmt.Errorf("query may not contain write keyword %s", upper)
			}
		} else {
			lower := strings.ToLower(tok)
			if lower == "_mako_sync" || lower == "_mako_sync_meta" || lower == "_mako_sync_tables" {
				return fmt.Errorf("table %s is managed by mako and cannot be modified directly", lower)
			}
		}
	}
	return nil
}

// scanSQLTokens extracts bare identifiers/keywords and detects multiple
// statements separated by ';' outside quotes and comments.
func scanSQLTokens(src string) (tokens []string, multi bool, err error) {
	n := len(src)
	i := 0
	sawSemi := false
	for i < n {
		c := src[i]
		// Whitespace
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' {
			i++
			continue
		}
		// Line comment -- ...
		if c == '-' && i+1 < n && src[i+1] == '-' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment /* ... */
		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			closed := false
			for i+1 < n {
				if src[i] == '*' && src[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, false, errors.New("unterminated SQL block comment")
			}
			continue
		}
		if sawSemi {
			return nil, true, nil
		}
		// Semicolon
		if c == ';' {
			sawSemi = true
			i++
			continue
		}
		// Single-quoted string literal
		if c == '\'' {
			i++
			closed := false
			for i < n {
				if src[i] == '\'' {
					if i+1 < n && src[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, false, errors.New("unterminated SQL string literal")
			}
			continue
		}
		// Quoted identifier: "...", `...`, [...]
		if c == '"' || c == '`' || c == '[' {
			endChar := c
			if c == '[' {
				endChar = ']'
			}
			i++
			start := i
			closed := false
			for i < n {
				if src[i] == endChar {
					if endChar != ']' && i+1 < n && src[i+1] == endChar {
						i += 2
						continue
					}
					ident := src[start:i]
					if ident != "" {
						tokens = append(tokens, ident)
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, false, errors.New("unterminated SQL identifier")
			}
			continue
		}
		// Bare word (keyword or identifier)
		if isSQLIdentStart(c) {
			start := i
			i++
			for i < n && isSQLIdentPart(src[i]) {
				i++
			}
			tokens = append(tokens, src[start:i])
			continue
		}
		i++
	}
	return tokens, false, nil
}

func isSQLIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isSQLIdentPart(c byte) bool {
	return isSQLIdentStart(c) || (c >= '0' && c <= '9') || c == '$'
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
	if err := checkSQL(sqlStr, true); err != nil {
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
	qctx, cancel := context.WithTimeout(ctx, maxDBQueryTimeout)
	defer cancel()
	var out *hostapi.QueryResponse
	err = withSandboxConn(qctx, h.db, func(c *sql.Conn) error {
		n, err := queryColumnCount(c, sqlStr)
		if err != nil {
			return err
		}
		if n > maxDBQueryColumns {
			return fmt.Errorf("query returns %d columns; at most %d are allowed", n, maxDBQueryColumns)
		}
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

func (s *dbStore) checkQuotaLocked() error {
	if s.used() >= int64(s.quota) {
		return fmt.Errorf("plugin database quota of %d MiB reached", s.quota>>20)
	}
	return nil
}

func (s *dbStore) exec(ctx context.Context, scopeKey, sqlStr string, rawParams []string) (*hostapi.ExecResponse, error) {
	if err := checkSQL(sqlStr, false); err != nil {
		return nil, err
	}
	params, err := decodeSQLParams(rawParams)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkQuotaLocked(); err != nil {
		return nil, err
	}
	h, err := s.openLocked(scopeKey)
	if err != nil {
		return nil, err
	}
	qctx, cancel := context.WithTimeout(ctx, maxDBQueryTimeout)
	defer cancel()
	var out *hostapi.ExecResponse
	err = withSandboxConn(qctx, h.db, func(c *sql.Conn) error {
		res, err := c.ExecContext(qctx, sqlStr, params...)
		if err != nil {
			return err
		}
		out = execResponse(res)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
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
		if err := checkSQL(st.GetSql(), false); err != nil {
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
	if err := s.checkQuotaLocked(); err != nil {
		return nil, err
	}
	h, err := s.openLocked(scopeKey)
	if err != nil {
		return nil, err
	}
	qctx, cancel := context.WithTimeout(ctx, maxDBQueryTimeout*2)
	defer cancel()
	results := make([]*hostapi.ExecResponse, len(stmts))
	err = withSandboxConn(qctx, h.db, func(c *sql.Conn) error {
		tx, err := c.BeginTx(qctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		for i, st := range stmts {
			res, err := tx.ExecContext(qctx, st.GetSql(), decoded[i]...)
			if err != nil {
				return fmt.Errorf("statement %d: %w", i, err)
			}
			results[i] = execResponse(res)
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
			qctx, cancel := context.WithTimeout(ctx, maxDBQueryTimeout)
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

func (s *dbStore) syncEnable(ctx context.Context, scopeKey, table string) error {
	if err := checkSyncTableName(table); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkQuotaLocked(); err != nil {
		return err
	}
	h, err := s.openLocked(scopeKey)
	if err != nil {
		return err
	}
	qctx, cancel := context.WithTimeout(ctx, maxDBQueryTimeout)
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
		if err := s.checkQuotaLocked(); err != nil {
			return 0, err
		}
		h, err := s.openLocked(scopeKey)
		if err != nil {
			return 0, err
		}
		qctx, cancel := context.WithTimeout(ctx, maxDBQueryTimeout)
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
		return 0, err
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

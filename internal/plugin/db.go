package plugin

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
)

// Sandboxed per-scope SQLite databases (permission "db") and row-level CRDT
// synced tables (permission "db:sync") replicated between mutually trusted
// peers over Mako's IVNP mesh.

const (
	dbOpsPerMinute               = 300
	defaultDBQuota               = 32 << 20 // 32 MiB total across all scopes of one plugin
	maxDBFilePages               = 4096     // 16 MiB per single SQLite file (4 KiB pages)
	maxDBQueryRows               = 500
	maxDBQueryColumns            = 64
	maxDBResultBytes             = 1 << 20 // 1 MiB per query response and per SQLite value
	maxDBQueryTimeout            = 500 * time.Millisecond
	maxDBBatchStmts              = 64
	maxDBSQLBytes                = 64 << 10
	maxDBParams                  = 64
	maxDBParamBytes              = 256 << 10
	maxDBDocBytes                = 256 << 10
	maxDBRowIDBytes              = 256
	maxDBSyncTables              = 16
	maxDBSyncScopesPerPlugin     = 64
	maxDBSyncBucketsPerBundle    = 256
	maxDBSyncRowsPerBucket       = 2000
	maxDBSyncWireRowsPerBucket   = 2 * maxDBSyncRowsPerBucket
	maxDBSyncMergedRowsPerScope  = 4 * maxDBSyncRowsPerBucket
	maxDBSyncTombstonesPerBucket = 1000
	maxDBSyncChunkBytes          = 2 << 20
	maxDBSyncBundleBytes         = protocol.MaxFrameSize - (64 << 10)
	maxDBOpenHandles             = 16
)

var syncTableNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// dbStore manages a single plugin's sandboxed SQLite files, one per scopeKey,
// under plugin-data/<plugin-id>/db/.
type dbStore struct {
	dir     string
	quota   int
	clock   *syncClock
	onDirty func()

	mu                 sync.Mutex
	handles            map[string]*dbHandle // scopeKey -> open handle
	syncedFiles        map[string]bool      // sqlite base name -> has _mako_sync_meta
	syncedScopesLoaded bool

	digestPluginID string
	scopeDigests   map[string]cachedScopeChunks // sqlite base name -> chunk digests
	dirtyFiles     map[string]bool              // sqlite base names modified since last digest scan
	digestsLoaded  bool
}

type dbHandle struct {
	db       *sql.DB
	path     string
	scopeKey string
	lastUsed time.Time
	syncInit bool
}

type syncChunkMeta struct {
	digest         []byte
	bundleEntryLen int
}

type cachedScopeChunks struct {
	scopeKey string
	chunks   []syncChunkMeta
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

func newDBStore(dir string, quota int, clock *syncClock, onDirty func()) *dbStore {
	if quota <= 0 {
		quota = defaultDBQuota
	}
	return &dbStore{
		dir:          dir,
		quota:        quota,
		clock:        clock,
		onDirty:      onDirty,
		handles:      map[string]*dbHandle{},
		syncedFiles:  map[string]bool{},
		scopeDigests: map[string]cachedScopeChunks{},
		dirtyFiles:   map[string]bool{},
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
	clear(s.syncedFiles)
	s.syncedScopesLoaded = false
	clear(s.scopeDigests)
	clear(s.dirtyFiles)
	s.digestsLoaded = false
}

func (s *dbStore) markScopeDirtyLocked(path string) {
	if s.digestsLoaded {
		base := filepath.Base(path)
		delete(s.scopeDigests, base)
		s.dirtyFiles[base] = true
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

type hardenedSQLiteConnector struct {
	base driver.Connector
}

type borrowedDriverConn struct {
	driver.Conn
}

func (b borrowedDriverConn) Unwrap() driver.Conn { return b.Conn }
func (borrowedDriverConn) Close() error          { return nil }

type singleConnConnector struct {
	conn driver.Conn
}

func (s singleConnConnector) Connect(context.Context) (driver.Conn, error) { return s.conn, nil }
func (s singleConnConnector) Driver() driver.Driver                        { return nil }

func (c hardenedSQLiteConnector) Driver() driver.Driver {
	return c.base.Driver()
}

func (c hardenedSQLiteConnector) Connect(ctx context.Context) (driver.Conn, error) {
	rawConn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if err := configureHardenedSQLiteConn(ctx, rawConn); err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	return rawConn, nil
}

func configureHardenedSQLiteConn(ctx context.Context, rawConn driver.Conn) error {
	tmpDB := sql.OpenDB(singleConnConnector{conn: borrowedDriverConn{Conn: rawConn}})
	sc, err := tmpDB.Conn(ctx)
	if err != nil {
		_ = tmpDB.Close()
		return err
	}
	limits := [][2]int{
		{sqlite3.SQLITE_LIMIT_LENGTH, maxDBResultBytes},
		{sqlite3.SQLITE_LIMIT_SQL_LENGTH, maxDBResultBytes},
		{sqlite3.SQLITE_LIMIT_COLUMN, maxDBQueryColumns},
		{sqlite3.SQLITE_LIMIT_ATTACHED, 0},
	}
	for _, lim := range limits {
		if _, err := sqlite.Limit(sc, lim[0], lim[1]); err != nil {
			_ = sc.Close()
			_ = tmpDB.Close()
			return fmt.Errorf("sqlite limit %d: %w", lim[0], err)
		}
		if got, err := sqlite.Limit(sc, lim[0], -1); err != nil || got != lim[1] {
			_ = sc.Close()
			_ = tmpDB.Close()
			return fmt.Errorf("sqlite limit %d = %d, want %d", lim[0], got, lim[1])
		}
	}
	_ = sc.Close()
	_ = tmpDB.Close()

	execer, ok := rawConn.(driver.ExecerContext)
	if !ok {
		return errors.New("sqlite connection lacks ExecerContext")
	}
	pragmas := []string{
		"PRAGMA journal_mode = WAL",
		"PRAGMA busy_timeout = 2000",
		"PRAGMA foreign_keys = ON",
		"PRAGMA trusted_schema = OFF",
		"PRAGMA cell_size_check = ON",
		fmt.Sprintf("PRAGMA max_page_count = %d", maxDBFilePages),
	}
	for _, p := range pragmas {
		if _, err := execer.ExecContext(ctx, p, nil); err != nil {
			return fmt.Errorf("sqlite init (%s): %w", p, err)
		}
	}
	return nil
}

func openHardenedSQLite(path string) (*sql.DB, error) {
	base, err := sqlite.NewConnector(path)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(hardenedSQLiteConnector{base: base})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func (s *dbStore) withFileDBLocked(fileName string, fn func(*sql.DB)) {
	path := filepath.Join(s.dir, fileName)
	for _, h := range s.handles {
		if h.path == path {
			fn(h.db)
			return
		}
	}
	db, err := openHardenedSQLite(path)
	if err != nil {
		return
	}
	defer db.Close()
	fn(db)
}

func (s *dbStore) ensureSyncedScopeAllowedLocked(scopeKey string) error {
	fileName := dbFileName(scopeKey)
	if h, ok := s.handles[scopeKey]; ok && h.syncInit {
		s.syncedFiles[fileName] = true
		return nil
	}
	if !s.syncedScopesLoaded {
		clear(s.syncedFiles)
		if entries, err := os.ReadDir(s.dir); err == nil {
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".sqlite") {
					continue
				}
				name := e.Name()
				s.withFileDBLocked(name, func(db *sql.DB) {
					var sk string
					if err := db.QueryRow(`SELECT v FROM _mako_sync_meta WHERE k = 'scope_key'`).Scan(&sk); err == nil {
						if _, _, err := parseScopeKey(sk); err == nil {
							s.syncedFiles[name] = true
						}
					}
				})
			}
		}
		s.syncedScopesLoaded = true
	}
	if s.syncedFiles[fileName] {
		return nil
	}
	if len(s.syncedFiles) >= maxDBSyncScopesPerPlugin {
		return fmt.Errorf("at most %d synced scopes per plugin are allowed", maxDBSyncScopesPerPlugin)
	}
	return nil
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

func compactSyncTombstonesTx(ctx context.Context, tx *sql.Tx) error {
	var tombstones int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM _mako_sync WHERE deleted != 0`).Scan(&tombstones); err != nil {
		return err
	}
	if tombstones <= maxDBSyncTombstonesPerBucket {
		return nil
	}
	excess := tombstones - maxDBSyncTombstonesPerBucket
	rows, err := tx.QueryContext(ctx,
		`SELECT table_name, row_id FROM _mako_sync WHERE deleted != 0 ORDER BY hlc_wall ASC, hlc_logical ASC, hlc_node ASC, table_name ASC, row_id ASC LIMIT ?`,
		excess,
	)
	if err != nil {
		return err
	}
	type rowRef struct {
		table string
		id    string
	}
	refs := make([]rowRef, 0, excess)
	for rows.Next() {
		var ref rowRef
		if err := rows.Scan(&ref.table, &ref.id); err != nil {
			_ = rows.Close()
			return err
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, ref := range refs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM _mako_sync WHERE table_name = ? AND row_id = ? AND deleted != 0`, ref.table, ref.id); err != nil {
			return err
		}
		if checkSyncTableName(ref.table) == nil {
			projDel := fmt.Sprintf(`DELETE FROM "%s" WHERE id = ? AND deleted != 0`, ref.table)
			_, _ = tx.ExecContext(ctx, projDel, ref.id)
		}
	}
	return nil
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
	rows, err := h.db.QueryContext(qctx, sqlStr, params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	if len(cols) > maxDBQueryColumns {
		return nil, fmt.Errorf("query exceeds %d columns", maxDBQueryColumns)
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
		row := make([]any, len(cols))
		estBytes := 2
		rowTooLarge := false
		for i, v := range vals {
			vals[i] = nil
			if i > 0 {
				estBytes++
			}
			switch b := v.(type) {
			case []byte:
				if utf8.Valid(b) {
					estBytes += len(b) + 2
					if totalBytes+estBytes > maxDBResultBytes {
						rowTooLarge = true
						break
					}
					row[i] = string(b)
				} else {
					estBytes += base64.StdEncoding.EncodedLen(len(b)) + 2
					if totalBytes+estBytes > maxDBResultBytes {
						rowTooLarge = true
						break
					}
					row[i] = base64.StdEncoding.EncodeToString(b)
				}
			case string:
				estBytes += len(b) + 2
				if totalBytes+estBytes > maxDBResultBytes {
					rowTooLarge = true
					break
				}
				row[i] = b
			default:
				row[i] = v
			}
		}
		if rowTooLarge {
			clear(vals)
			out.Truncated = true
			break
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
	res, err := h.db.ExecContext(qctx, sqlStr, params...)
	if err != nil {
		return nil, err
	}
	aff, _ := res.RowsAffected()
	lastID, _ := res.LastInsertId()
	return &hostapi.ExecResponse{RowsAffected: int32(aff), LastInsertId: float64(lastID)}, nil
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
	tx, err := h.db.BeginTx(qctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	results := make([]*hostapi.ExecResponse, len(stmts))
	for i, st := range stmts {
		res, err := tx.ExecContext(qctx, st.GetSql(), decoded[i]...)
		if err != nil {
			return nil, fmt.Errorf("statement %d: %w", i, err)
		}
		aff, _ := res.RowsAffected()
		lastID, _ := res.LastInsertId()
		results[i] = &hostapi.ExecResponse{RowsAffected: int32(aff), LastInsertId: float64(lastID)}
	}
	if err := tx.Commit(); err != nil {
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
	if _, _, err := parseScopeKey(scopeKey); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkQuotaLocked(); err != nil {
		return err
	}
	if err := s.ensureSyncedScopeAllowedLocked(scopeKey); err != nil {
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
	s.syncedFiles[dbFileName(scopeKey)] = true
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
	s.mu.Lock()
	if err := s.checkQuotaLocked(); err != nil {
		s.mu.Unlock()
		return 0, err
	}
	h, err := s.openLocked(scopeKey)
	if err != nil {
		s.mu.Unlock()
		return 0, err
	}
	qctx, cancel := context.WithTimeout(ctx, maxDBQueryTimeout)
	defer cancel()
	tx, err := h.db.BeginTx(qctx, nil)
	if err != nil {
		s.mu.Unlock()
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := ensureSyncSchemaTx(tx, scopeKey); err != nil {
		s.mu.Unlock()
		return 0, err
	}
	var exists int
	if err := tx.QueryRowContext(qctx, `SELECT COUNT(*) FROM _mako_sync_tables WHERE name = ?`, table).Scan(&exists); err != nil {
		s.mu.Unlock()
		return 0, err
	}
	if exists == 0 {
		s.mu.Unlock()
		return 0, fmt.Errorf("table %q is not enabled for sync (call syncEnable first)", table)
	}
	var liveCount int
	if err := tx.QueryRowContext(qctx, `SELECT COUNT(*) FROM _mako_sync WHERE deleted = 0 AND NOT (table_name = ? AND row_id = ?)`, table, id).Scan(&liveCount); err != nil {
		s.mu.Unlock()
		return 0, err
	}
	if liveCount >= maxDBSyncRowsPerBucket {
		s.mu.Unlock()
		return 0, fmt.Errorf("synced bucket reached limit of %d rows", maxDBSyncRowsPerBucket)
	}
	hlc := s.clock.tick()
	if _, err := tx.ExecContext(qctx,
		`INSERT OR REPLACE INTO _mako_sync (table_name, row_id, doc, hlc_wall, hlc_logical, hlc_node, deleted) VALUES (?, ?, ?, ?, ?, ?, 0)`,
		table, id, doc, hlc.WallTime, hlc.Logical, hlc.NodeID,
	); err != nil {
		s.mu.Unlock()
		return 0, err
	}
	projSQL := fmt.Sprintf(`INSERT OR REPLACE INTO "%s" (id, doc, updated_at, deleted) VALUES (?, ?, ?, 0)`, table)
	if _, err := tx.ExecContext(qctx, projSQL, id, doc, hlc.WallTime); err != nil {
		s.mu.Unlock()
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		s.mu.Unlock()
		return 0, err
	}
	h.syncInit = true
	s.syncedFiles[dbFileName(scopeKey)] = true
	s.markScopeDirtyLocked(h.path)
	s.mu.Unlock()
	if s.onDirty != nil {
		s.onDirty()
	}
	return hlc.WallTime, nil
}

func (s *dbStore) syncDelete(ctx context.Context, scopeKey, table, id string) (bool, error) {
	if err := checkSyncTableName(table); err != nil {
		return false, err
	}
	if err := checkSyncRowID(id); err != nil {
		return false, err
	}
	if _, _, err := parseScopeKey(scopeKey); err != nil {
		return false, err
	}
	s.mu.Lock()
	if err := s.checkQuotaLocked(); err != nil {
		s.mu.Unlock()
		return false, err
	}
	path := filepath.Join(s.dir, dbFileName(scopeKey))
	if _, ok := s.handles[scopeKey]; !ok {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			s.mu.Unlock()
			return false, fmt.Errorf("table %q is not enabled for sync (call syncEnable first)", table)
		}
	}
	h, err := s.openLocked(scopeKey)
	if err != nil {
		s.mu.Unlock()
		return false, err
	}
	qctx, cancel := context.WithTimeout(ctx, maxDBQueryTimeout)
	defer cancel()
	tx, err := h.db.BeginTx(qctx, nil)
	if err != nil {
		s.mu.Unlock()
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var schemaExists int
	if err := tx.QueryRowContext(qctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = '_mako_sync_tables'`).Scan(&schemaExists); err != nil {
		s.mu.Unlock()
		return false, err
	}
	if schemaExists == 0 {
		s.mu.Unlock()
		return false, fmt.Errorf("table %q is not enabled for sync (call syncEnable first)", table)
	}
	var exists int
	if err := tx.QueryRowContext(qctx, `SELECT COUNT(*) FROM _mako_sync_tables WHERE name = ?`, table).Scan(&exists); err != nil {
		s.mu.Unlock()
		return false, err
	}
	if exists == 0 {
		s.mu.Unlock()
		return false, fmt.Errorf("table %q is not enabled for sync (call syncEnable first)", table)
	}
	var prevDeleted int
	err = tx.QueryRowContext(qctx, `SELECT deleted FROM _mako_sync WHERE table_name = ? AND row_id = ?`, table, id).Scan(&prevDeleted)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && prevDeleted != 0) {
		s.mu.Unlock()
		return false, nil
	}
	if err != nil {
		s.mu.Unlock()
		return false, err
	}
	hlc := s.clock.tick()
	if _, err := tx.ExecContext(qctx,
		`INSERT OR REPLACE INTO _mako_sync (table_name, row_id, doc, hlc_wall, hlc_logical, hlc_node, deleted) VALUES (?, ?, '{}', ?, ?, ?, 1)`,
		table, id, hlc.WallTime, hlc.Logical, hlc.NodeID,
	); err != nil {
		s.mu.Unlock()
		return false, err
	}
	projSQL := fmt.Sprintf(`INSERT OR REPLACE INTO "%s" (id, doc, updated_at, deleted) VALUES (?, '{}', ?, 1)`, table)
	if _, err := tx.ExecContext(qctx, projSQL, id, hlc.WallTime); err != nil {
		s.mu.Unlock()
		return false, err
	}
	if err := compactSyncTombstonesTx(qctx, tx); err != nil {
		s.mu.Unlock()
		return false, err
	}
	if err := tx.Commit(); err != nil {
		s.mu.Unlock()
		return false, err
	}
	h.syncInit = true
	s.syncedFiles[dbFileName(scopeKey)] = true
	s.markScopeDirtyLocked(h.path)
	s.mu.Unlock()
	if s.onDirty != nil {
		s.onDirty()
	}
	return true, nil
}

func syncBucketHeaderWireSize(pluginID, scopeKey string) int {
	size := 1 + protowire.SizeBytes(32) // 32-byte Digest field
	if pluginID != "" {
		size += 1 + protowire.SizeBytes(len(pluginID))
	}
	if scopeKey != "" {
		size += 1 + protowire.SizeBytes(len(scopeKey))
	}
	return size
}

func syncRowEntryWireSize(table, id, doc string, wall int64, logical uint32, node string, deleted bool) int {
	hlcSize := 0
	if wall != 0 {
		hlcSize += 1 + protowire.SizeVarint(uint64(wall))
	}
	if logical != 0 {
		hlcSize += 1 + protowire.SizeVarint(uint64(logical))
	}
	if node != "" {
		hlcSize += 1 + protowire.SizeBytes(len(node))
	}
	rowSize := 1 + protowire.SizeBytes(hlcSize)
	if table != "" {
		rowSize += 1 + protowire.SizeBytes(len(table))
	}
	if id != "" {
		rowSize += 1 + protowire.SizeBytes(len(id))
	}
	if doc != "" {
		rowSize += 1 + protowire.SizeBytes(len(doc))
	}
	if deleted {
		rowSize += 2
	}
	return 1 + protowire.SizeBytes(rowSize)
}

func syncBucketBundleEntryWireSize(bucketBodySize int) int {
	return 1 + protowire.SizeBytes(bucketBodySize)
}

func writeSyncRowHash(h hash.Hash, table, id, doc string, wall int64, logical uint32, node string, deleted bool) {
	writeLenStr(h, table)
	writeLenStr(h, id)
	writeLenStr(h, doc)
	var buf [13]byte
	binary.LittleEndian.PutUint64(buf[0:8], uint64(wall))
	binary.LittleEndian.PutUint32(buf[8:12], logical)
	if deleted {
		buf[12] = 1
	}
	_, _ = h.Write(buf[:])
	writeLenStr(h, node)
}

// exportBuckets reads all synced CRDT rows across every scope DB of this plugin,
// chunking large scopes so each wire bucket stays within maxDBSyncRowsPerBucket
// and maxDBSyncChunkBytes.
func (s *dbStore) exportBuckets(pluginID string) []*protocol.PluginSyncBucket {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		s.digestPluginID = pluginID
		clear(s.scopeDigests)
		clear(s.dirtyFiles)
		s.digestsLoaded = true
		return nil
	}
	type scopedBuckets struct {
		scope   string
		buckets []*protocol.PluginSyncBucket
	}
	clear(s.scopeDigests)
	clear(s.dirtyFiles)
	s.digestPluginID = pluginID

	var grouped []scopedBuckets
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sqlite") {
			continue
		}
		name := e.Name()
		var buckets []*protocol.PluginSyncBucket
		var meta cachedScopeChunks
		s.withFileDBLocked(name, func(db *sql.DB) {
			buckets, meta = exportBucketsFromDB(db, pluginID)
		})
		if len(buckets) > 0 {
			s.scopeDigests[name] = meta
			grouped = append(grouped, scopedBuckets{scope: buckets[0].Scope, buckets: buckets})
		}
	}
	s.digestsLoaded = true
	slices.SortFunc(grouped, func(a, b scopedBuckets) int {
		return strings.Compare(a.scope, b.scope)
	})
	var out []*protocol.PluginSyncBucket
	for _, g := range grouped {
		out = append(out, g.buckets...)
	}
	return out
}

func exportBucketsFromDB(db *sql.DB, pluginID string) ([]*protocol.PluginSyncBucket, cachedScopeChunks) {
	var scopeKey string
	if err := db.QueryRow(`SELECT v FROM _mako_sync_meta WHERE k = 'scope_key'`).Scan(&scopeKey); err != nil {
		return nil, cachedScopeChunks{}
	}
	if _, _, err := parseScopeKey(scopeKey); err != nil {
		return nil, cachedScopeChunks{}
	}
	rows, err := db.Query(`SELECT table_name, row_id, doc, hlc_wall, hlc_logical, hlc_node, deleted FROM _mako_sync ORDER BY table_name, row_id`)
	if err != nil {
		return nil, cachedScopeChunks{}
	}
	defer rows.Close()

	headerSize := syncBucketHeaderWireSize(pluginID, scopeKey)
	var out []*protocol.PluginSyncBucket
	var chunks []syncChunkMeta
	var cur *protocol.PluginSyncBucket
	curBodySize := 0

	flushCur := func() {
		if cur != nil && len(cur.Rows) > 0 {
			cur.Digest = syncBucketDigest(cur)
			chunks = append(chunks, syncChunkMeta{
				digest:         slices.Clone(cur.Digest),
				bundleEntryLen: syncBucketBundleEntryWireSize(curBodySize),
			})
			out = append(out, cur)
			cur = nil
			curBodySize = 0
		}
	}

	for rows.Next() {
		var r protocol.PluginSyncRow
		var wall int64
		var logical uint32
		var node string
		var del int
		if err := rows.Scan(&r.Table, &r.Id, &r.Doc, &wall, &logical, &node, &del); err != nil {
			continue
		}
		deleted := del != 0
		r.Clock = &protocol.HLC{WallTime: wall, Logical: logical, NodeId: node}
		r.Deleted = deleted
		rowWire := syncRowEntryWireSize(r.Table, r.Id, r.Doc, wall, logical, node, deleted)
		if cur != nil && len(cur.Rows) > 0 && (len(cur.Rows) >= maxDBSyncRowsPerBucket || curBodySize+rowWire > maxDBSyncChunkBytes) {
			flushCur()
		}
		if cur == nil {
			cur = &protocol.PluginSyncBucket{PluginId: pluginID, Scope: scopeKey}
			curBodySize = headerSize
		}
		cur.Rows = append(cur.Rows, &r)
		curBodySize += rowWire
	}
	flushCur()
	return out, cachedScopeChunks{scopeKey: scopeKey, chunks: chunks}
}

func computeScopeChunksFromDB(db *sql.DB, pluginID string) (cachedScopeChunks, bool) {
	var scopeKey string
	if err := db.QueryRow(`SELECT v FROM _mako_sync_meta WHERE k = 'scope_key'`).Scan(&scopeKey); err != nil {
		return cachedScopeChunks{}, false
	}
	if _, _, err := parseScopeKey(scopeKey); err != nil {
		return cachedScopeChunks{}, false
	}
	rows, err := db.Query(`SELECT table_name, row_id, doc, hlc_wall, hlc_logical, hlc_node, deleted FROM _mako_sync ORDER BY table_name, row_id`)
	if err != nil {
		return cachedScopeChunks{}, false
	}
	defer rows.Close()

	headerSize := syncBucketHeaderWireSize(pluginID, scopeKey)
	var chunks []syncChunkMeta
	var h hash.Hash
	chunkRows := 0
	chunkBodySize := 0

	flushChunk := func() {
		if h != nil && chunkRows > 0 {
			chunks = append(chunks, syncChunkMeta{
				digest:         h.Sum(nil),
				bundleEntryLen: syncBucketBundleEntryWireSize(chunkBodySize),
			})
			h = nil
			chunkRows = 0
			chunkBodySize = 0
		}
	}

	var table, id, doc, node string
	var wall int64
	var logical uint32
	var del int
	for rows.Next() {
		if err := rows.Scan(&table, &id, &doc, &wall, &logical, &node, &del); err != nil {
			continue
		}
		deleted := del != 0
		rowWire := syncRowEntryWireSize(table, id, doc, wall, logical, node, deleted)
		if chunkRows > 0 && (chunkRows >= maxDBSyncRowsPerBucket || chunkBodySize+rowWire > maxDBSyncChunkBytes) {
			flushChunk()
		}
		if h == nil {
			h = sha256.New()
			writeLenStr(h, pluginID)
			writeLenStr(h, scopeKey)
			chunkBodySize = headerSize
		}
		writeSyncRowHash(h, table, id, doc, wall, logical, node, deleted)
		chunkRows++
		chunkBodySize += rowWire
	}
	flushChunk()
	if len(chunks) == 0 {
		return cachedScopeChunks{}, false
	}
	return cachedScopeChunks{scopeKey: scopeKey, chunks: chunks}, true
}

func (s *dbStore) cachedScopeChunks(pluginID string) []cachedScopeChunks {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.digestPluginID != pluginID {
		clear(s.scopeDigests)
		clear(s.dirtyFiles)
		s.digestsLoaded = false
		s.digestPluginID = pluginID
	}

	if !s.digestsLoaded {
		clear(s.scopeDigests)
		clear(s.dirtyFiles)
		entries, err := os.ReadDir(s.dir)
		if err != nil {
			s.digestsLoaded = true
			return nil
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".sqlite") {
				continue
			}
			name := e.Name()
			s.withFileDBLocked(name, func(db *sql.DB) {
				if entry, ok := computeScopeChunksFromDB(db, pluginID); ok {
					s.scopeDigests[name] = entry
				}
			})
		}
		s.digestsLoaded = true
	} else if len(s.dirtyFiles) > 0 {
		for name := range s.dirtyFiles {
			delete(s.scopeDigests, name)
			if _, err := os.Stat(filepath.Join(s.dir, name)); err != nil {
				continue
			}
			s.withFileDBLocked(name, func(db *sql.DB) {
				if entry, ok := computeScopeChunksFromDB(db, pluginID); ok {
					s.scopeDigests[name] = entry
				}
			})
		}
		clear(s.dirtyFiles)
	}

	if len(s.scopeDigests) == 0 {
		return nil
	}
	out := make([]cachedScopeChunks, 0, len(s.scopeDigests))
	for _, entry := range s.scopeDigests {
		out = append(out, entry)
	}
	slices.SortFunc(out, func(a, b cachedScopeChunks) int {
		return strings.Compare(a.scopeKey, b.scopeKey)
	})
	return out
}

// mergeBucket applies incoming CRDT rows for one (pluginID, scopeKey) database,
// returning which tables had winning remote edits and how many rows changed.
func (s *dbStore) mergeBucket(pluginID string, bucket *protocol.PluginSyncBucket) (tables []string, changed int, err error) {
	if bucket == nil || len(bucket.GetRows()) == 0 {
		return nil, 0, nil
	}
	if len(bucket.GetRows()) > maxDBSyncWireRowsPerBucket {
		return nil, 0, fmt.Errorf("sync bucket exceeds %d rows", maxDBSyncWireRowsPerBucket)
	}
	scopeKey := bucket.GetScope()
	if _, _, err := parseScopeKey(scopeKey); err != nil {
		return nil, 0, err
	}
	now := time.Now().UnixMilli()

	type candidateRow struct {
		table   string
		id      string
		doc     string
		hlc     crdt.HLC
		deleted bool
	}
	candidates := make([]candidateRow, 0, len(bucket.GetRows()))
	incomingTables := map[string]bool{}
	for _, r := range bucket.GetRows() {
		table := r.GetTable()
		id := r.GetId()
		if err := checkSyncTableName(table); err != nil {
			continue
		}
		if err := checkSyncRowID(id); err != nil {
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
		if inHLC.IsZero() || crdt.Quarantined(inHLC, now) {
			continue
		}
		incomingTables[table] = true
		candidates = append(candidates, candidateRow{
			table:   table,
			id:      id,
			doc:     doc,
			hlc:     inHLC,
			deleted: r.GetDeleted(),
		})
	}
	if len(incomingTables) > maxDBSyncTables {
		return nil, 0, fmt.Errorf("at most %d synced tables per scope database are allowed", maxDBSyncTables)
	}
	if len(candidates) == 0 {
		return nil, 0, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkQuotaLocked(); err != nil {
		return nil, 0, err
	}
	if err := s.ensureSyncedScopeAllowedLocked(scopeKey); err != nil {
		return nil, 0, err
	}
	h, err := s.openLocked(scopeKey)
	if err != nil {
		return nil, 0, err
	}
	tx, err := h.db.Begin()
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := ensureSyncSchemaTx(tx, scopeKey); err != nil {
		return nil, 0, err
	}

	knownTables := map[string]bool{}
	trows, err := tx.Query(`SELECT name FROM _mako_sync_tables`)
	if err != nil {
		return nil, 0, err
	}
	for trows.Next() {
		var name string
		if err := trows.Scan(&name); err != nil {
			_ = trows.Close()
			return nil, 0, err
		}
		knownTables[name] = true
	}
	if err := trows.Err(); err != nil {
		_ = trows.Close()
		return nil, 0, err
	}
	if err := trows.Close(); err != nil {
		return nil, 0, err
	}

	prospectiveTables := maps.Clone(knownTables)
	for t := range incomingTables {
		prospectiveTables[t] = true
	}
	if len(prospectiveTables) > maxDBSyncTables {
		return nil, 0, fmt.Errorf("at most %d synced tables per scope database are allowed", maxDBSyncTables)
	}

	var liveCount int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM _mako_sync WHERE deleted = 0`).Scan(&liveCount); err != nil {
		return nil, 0, err
	}

	ensured := map[string]bool{}
	touchedTables := map[string]bool{}
	for _, r := range candidates {
		var curWall int64
		var curLogical uint32
		var curNode string
		var curDeleted int
		var curHLC crdt.HLC
		hadRow := false
		if err := tx.QueryRow(`SELECT hlc_wall, hlc_logical, hlc_node, deleted FROM _mako_sync WHERE table_name = ? AND row_id = ?`, r.table, r.id).Scan(&curWall, &curLogical, &curNode, &curDeleted); err == nil {
			curHLC = crdt.HLC{WallTime: curWall, Logical: curLogical, NodeID: curNode}
			hadRow = true
		}
		wasLive := hadRow && curDeleted == 0
		if !r.deleted && !wasLive && liveCount >= maxDBSyncMergedRowsPerScope {
			return nil, 0, fmt.Errorf("synced scope exceeds %d live rows", maxDBSyncMergedRowsPerScope)
		}

		s.clock.observe(r.hlc, now)
		tieKey := pluginID + "\x00" + scopeKey + "\x00" + r.table + "\x00" + r.id
		if !r.hlc.After(curHLC, tieKey) {
			continue
		}
		if !ensured[r.table] {
			if err := ensureSyncTableTx(tx, r.table); err != nil {
				return nil, 0, err
			}
			ensured[r.table] = true
			knownTables[r.table] = true
		}
		delInt := 0
		if r.deleted {
			delInt = 1
		}
		if _, err := tx.Exec(
			`INSERT OR REPLACE INTO _mako_sync (table_name, row_id, doc, hlc_wall, hlc_logical, hlc_node, deleted) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			r.table, r.id, r.doc, r.hlc.WallTime, r.hlc.Logical, r.hlc.NodeID, delInt,
		); err != nil {
			return nil, 0, err
		}
		projSQL := fmt.Sprintf(`INSERT OR REPLACE INTO "%s" (id, doc, updated_at, deleted) VALUES (?, ?, ?, ?)`, r.table)
		if _, err := tx.Exec(projSQL, r.id, r.doc, r.hlc.WallTime, delInt); err != nil {
			return nil, 0, err
		}
		if wasLive && r.deleted {
			liveCount--
		} else if !wasLive && !r.deleted {
			liveCount++
		}
		touchedTables[r.table] = true
		changed++
	}
	if changed == 0 {
		return nil, 0, nil
	}
	if err := compactSyncTombstonesTx(context.Background(), tx); err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	h.syncInit = true
	s.syncedFiles[dbFileName(scopeKey)] = true
	s.markScopeDirtyLocked(h.path)
	for t := range touchedTables {
		tables = append(tables, t)
	}
	slices.Sort(tables)
	return tables, changed, nil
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

func syncBucketDigest(b *protocol.PluginSyncBucket) []byte {
	h := sha256.New()
	writeLenStr(h, b.GetPluginId())
	writeLenStr(h, b.GetScope())
	for _, r := range b.GetRows() {
		writeSyncRowHash(
			h,
			r.GetTable(),
			r.GetId(),
			r.GetDoc(),
			r.GetClock().GetWallTime(),
			r.GetClock().GetLogical(),
			r.GetClock().GetNodeId(),
			r.GetDeleted(),
		)
	}
	return h.Sum(nil)
}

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

func (m *Manager) sortedGrantedSyncPlugins() ([]*plugin, []string) {
	m.mu.Lock()
	all := make([]*plugin, 0, len(m.plugins))
	for _, p := range m.plugins {
		all = append(all, p)
	}
	m.mu.Unlock()
	slices.SortFunc(all, func(a, b *plugin) int { return strings.Compare(a.id, b.id) })
	ps := make([]*plugin, 0, len(all))
	ids := make([]string, 0, len(all))
	for _, p := range all {
		if p.hasGrant(hostapi.PermDbSync) {
			ps = append(ps, p)
			ids = append(ids, p.id)
		}
	}
	return ps, ids
}

// SyncDigest returns the 32-byte SHA-256 digest of all P2P-synced plugin
// SQLite buckets on this node (nil when no plugin has synced rows), using
// incremental per-scope cached digests without serializing full row bundles.
func (m *Manager) SyncDigest() []byte {
	ps, ids := m.sortedGrantedSyncPlugins()
	m.syncDigestMu.Lock()
	if m.syncDigestValid && slices.Equal(m.syncDigestPlugins, ids) {
		out := slices.Clone(m.syncDigest)
		m.syncDigestMu.Unlock()
		return out
	}
	m.syncDigestMu.Unlock()

	h := sha256.New()
	bucketCount := 0
	bundleWireBytes := 1 + protowire.SizeBytes(32)

	for _, p := range ps {
		for _, sc := range p.db.cachedScopeChunks(p.id) {
			for _, ch := range sc.chunks {
				if bucketCount >= maxDBSyncBucketsPerBundle || bundleWireBytes+ch.bundleEntryLen > maxDBSyncBundleBytes {
					digest := finalizeBundleHash(h, bucketCount)
					m.storeSyncDigest(digest, ids)
					return digest
				}
				writeLenStr(h, p.id)
				writeLenStr(h, sc.scopeKey)
				_, _ = h.Write(ch.digest)
				bucketCount++
				bundleWireBytes += ch.bundleEntryLen
			}
		}
	}
	digest := finalizeBundleHash(h, bucketCount)
	m.storeSyncDigest(digest, ids)
	return digest
}

func (m *Manager) storeSyncDigest(digest []byte, ids []string) {
	m.syncDigestMu.Lock()
	m.syncDigest = slices.Clone(digest)
	m.syncDigestPlugins = slices.Clone(ids)
	m.syncDigestValid = true
	m.syncDigestMu.Unlock()
}

func finalizeBundleHash(h hash.Hash, bucketCount int) []byte {
	if bucketCount == 0 {
		return nil
	}
	return h.Sum(nil)
}

func (m *Manager) invalidateSyncDigest(notify bool) {
	m.syncDigestMu.Lock()
	m.syncDigestValid = false
	m.syncDigest = nil
	m.syncDigestPlugins = nil
	m.syncDigestMu.Unlock()
	if notify && m.cfg.SyncChanged != nil {
		m.cfg.SyncChanged()
	}
}

// ExportSyncBundle gathers CRDT-synced SQLite buckets from every plugin
// granted db:sync on this node while staying within protocol.MaxFrameSize.
func (m *Manager) ExportSyncBundle() *protocol.PluginSyncBundle {
	ps, ids := m.sortedGrantedSyncPlugins()

	var buckets []*protocol.PluginSyncBucket
	bundleWireBytes := 1 + protowire.SizeBytes(32)
	truncated := false

	for _, p := range ps {
		for _, b := range p.db.exportBuckets(p.id) {
			bodySize := syncBucketHeaderWireSize(b.GetPluginId(), b.GetScope())
			for _, r := range b.GetRows() {
				bodySize += syncRowEntryWireSize(
					r.GetTable(),
					r.GetId(),
					r.GetDoc(),
					r.GetClock().GetWallTime(),
					r.GetClock().GetLogical(),
					r.GetClock().GetNodeId(),
					r.GetDeleted(),
				)
			}
			entryLen := syncBucketBundleEntryWireSize(bodySize)
			if len(buckets) >= maxDBSyncBucketsPerBundle || bundleWireBytes+entryLen > maxDBSyncBundleBytes {
				truncated = true
				break
			}
			buckets = append(buckets, b)
			bundleWireBytes += entryLen
		}
		if truncated {
			m.cfg.Log.Warn("plugin db sync bundle reached wire frame limit", "buckets", len(buckets), "bytes", bundleWireBytes)
			break
		}
	}
	digest := syncBundleDigest(buckets)
	m.storeSyncDigest(digest, ids)
	return &protocol.PluginSyncBundle{Digest: digest, Buckets: buckets}
}

// MergeSyncBundle merges remote CRDT-synced plugin SQLite buckets received from
// a mutually trusted peer. Only plugins installed and granted db:sync on this
// node accept incoming rows. Changes publish db.synced for matching subscriptions.
func (m *Manager) MergeSyncBundle(bundle *protocol.PluginSyncBundle) bool {
	if bundle == nil || len(bundle.GetBuckets()) == 0 {
		return false
	}
	if len(bundle.GetBuckets()) > maxDBSyncBucketsPerBundle {
		m.cfg.Log.Warn("plugin db sync bundle exceeds bucket limit", "buckets", len(bundle.GetBuckets()), "max", maxDBSyncBucketsPerBundle)
		return false
	}
	type scopeKey struct {
		pid   string
		scope string
	}
	type pendingEvent struct {
		p      *plugin
		ev     BusEvent
		tables []string
		count  int
	}
	pluginScopes := map[string]map[string]bool{}
	var order []scopeKey
	mergedEvents := map[scopeKey]*pendingEvent{}
	anyChanged := false

	for _, bucket := range bundle.GetBuckets() {
		pid := bucket.GetPluginId()
		if pid == "" || strings.ContainsFunc(pid, unicode.IsSpace) {
			continue
		}
		p, ok := m.plugin(pid)
		if !ok {
			continue
		}
		scope := bucket.GetScope()
		ev := p.dbSyncEnvelope(scope)
		if !p.hasGrant(hostapi.PermDbSync) {
			continue
		}
		scopes := pluginScopes[pid]
		if scopes == nil {
			scopes = map[string]bool{}
			pluginScopes[pid] = scopes
		}
		if !scopes[scope] && len(scopes) >= maxDBSyncScopesPerPlugin {
			m.cfg.Log.Warn("plugin db sync bundle exceeds scope limit", "plugin", pid, "max", maxDBSyncScopesPerPlugin)
			continue
		}
		scopes[scope] = true

		tables, count, err := p.db.mergeBucket(pid, bucket)
		if err != nil {
			m.cfg.Log.Warn("plugin db sync merge failed", "plugin", pid, "scope", scope, "err", err)
			continue
		}
		if count > 0 {
			anyChanged = true
			sk := scopeKey{pid: pid, scope: scope}
			pe, exists := mergedEvents[sk]
			if !exists {
				pe = &pendingEvent{p: p, ev: ev}
				mergedEvents[sk] = pe
				order = append(order, sk)
			}
			pe.tables = mergedStrings(pe.tables, tables)
			pe.count += count
		}
	}
	for _, sk := range order {
		pe := mergedEvents[sk]
		pe.p.publishDBSync(pe.ev, pe.tables, pe.count)
	}
	if anyChanged {
		m.invalidateSyncDigest(true)
	}
	return anyChanged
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

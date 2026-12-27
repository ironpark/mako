package plugin

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

	"modernc.org/sqlite"

	"github.com/ironpark/mako/internal/plugin/hostapi"
)

// What a plugin's SQL may do is decided by SQLite's authorizer: SQLite asks
// it of everything a statement does as it compiles it, by the names it
// resolved, whatever they were written like, and of what the statement's
// virtual tables run in their turn.

// sqlMode is whose statement a connection runs.
type sqlMode int

const (
	sqlHost  sqlMode = iota // mako's own
	sqlQuery                // a plugin's that may only read
	sqlExec                 // a plugin's that may write
)

// syncTablePrefix begins the names of the tables mako keeps a database's
// synced rows in.
const syncTablePrefix = "_mako_sync"

// sqlPolicy answers for one connection. It changes only while the
// connection is held, as the statement it answers for does.
type sqlPolicy struct {
	mode    sqlMode
	running bool // compiled, and stepped now: what is asked is asked for it
	vacuum  bool // it is a VACUUM

	asked  bool   // anything was asked as it was compiled
	grows  bool   // it writes, and does not only delete
	alters bool   // it alters a table
	reason string // why the first refused was
}

func (p *sqlPolicy) enter(mode sqlMode) { *p = sqlPolicy{mode: mode} }

func (p *sqlPolicy) leave() { *p = sqlPolicy{} }

// run says the statement compiled is stepped now. VACUUM is the one that
// does something and asks nothing until then.
func (p *sqlPolicy) run() { p.running, p.vacuum = true, p.mode == sqlExec && !p.asked }

// explain is err, or why the policy refused the statement that failed.
func (p *sqlPolicy) explain(err error) error {
	if err != nil && p.reason != "" {
		return errors.New(p.reason)
	}
	return err
}

func (p *sqlPolicy) authorize(action sqlite.AuthorizerActionCode, arg1, arg2, database, _ string) sqlite.AuthorizerReturnCode {
	if !p.running {
		p.note(action, arg1)
	}
	reason := p.refuse(action, arg1, arg2, database)
	if reason == "" {
		return sqlite.AuthorizerOK
	}
	if p.reason == "" {
		p.reason = reason
	}
	return sqlite.AuthorizerDeny
}

func (p *sqlPolicy) note(action sqlite.AuthorizerActionCode, arg1 string) {
	p.asked = true
	switch action {
	case sqlite.AuthAlterTable:
		p.alters, p.grows = true, true
	case sqlite.AuthInsert, sqlite.AuthUpdate:
		// The schema's rows are written by a DROP too; what creates says so.
		p.grows = p.grows || arg1 != "sqlite_master"
	case sqlite.AuthCreateTable, sqlite.AuthCreateVTable, sqlite.AuthCreateIndex, sqlite.AuthCreateView,
		sqlite.AuthReindex, sqlite.AuthAnalyze:
		p.grows = true
	}
}

// refuse is why the statement may not do action, or "".
func (p *sqlPolicy) refuse(action sqlite.AuthorizerActionCode, arg1, arg2, database string) string {
	if p.mode == sqlHost {
		return ""
	}
	switch action {
	case sqlite.AuthSelect, sqlite.AuthRead, sqlite.AuthRecursive:
		return ""
	case sqlite.AuthFunction:
		if strings.EqualFold(arg2, "load_extension") {
			return "SQL function load_extension is not allowed"
		}
		return ""
	case sqlite.AuthPragma:
		// The pragma_ functions, which only read, and FTS5 run some.
		if p.running {
			return ""
		}
		return "SQL statement PRAGMA is not allowed"
	case sqlite.AuthAttach:
		// VACUUM attaches a database of no name, to copy into; with INTO,
		// a file of the plugin's choosing.
		if p.vacuum && arg1 == "" {
			return ""
		}
		return "attaching a database is not allowed"
	case sqlite.AuthDetach:
		return "SQL statement DETACH is not allowed"
	case sqlite.AuthTransaction, sqlite.AuthSavepoint:
		if p.vacuum {
			return ""
		}
		return "transaction statements are not allowed; use batch"
	}
	switch {
	case p.mode == sqlQuery:
		return "query may only read: use exec or batch to write"
	case database == "temp" && action != sqlite.AuthUpdate: // ALTER TABLE looks for the table's TEMP triggers
		return "temporary tables, views and indexes are not allowed"
	case action == sqlite.AuthCreateTrigger:
		// It would run with mako's own writes to a synced table.
		return "SQL statement CREATE TRIGGER is not allowed"
	case p.vacuum, action == sqlite.AuthAnalyze, action == sqlite.AuthReindex:
		return ""
	case strings.EqualFold(arg1, "sqlite_dbpage"):
		return "table sqlite_dbpage may not be written"
	case isSyncTable(arg1):
		return managedTable(arg1)
	case isSyncTable(arg2) && action != sqlite.AuthUpdate: // an index's table, or the one altered; not a column
		return managedTable(arg2)
	}
	return ""
}

func isSyncTable(name string) bool {
	return len(name) >= len(syncTablePrefix) && strings.EqualFold(name[:len(syncTablePrefix)], syncTablePrefix)
}

func managedTable(name string) string {
	return fmt.Sprintf("table %s is managed by mako and cannot be modified directly", name)
}

// sandboxConnector opens the connections of one database of a plugin's.
// database/sql drops a connection whose statement was interrupted, as one
// over its time is, and opens another: what bounds the plugin's SQL is
// therefore set on each as it is opened.
type sandboxConnector struct {
	driver.Connector
	policy *sqlPolicy
}

var sandboxPragmas = []string{
	"PRAGMA busy_timeout = 2000",
	// Before the journal's, which writes the first page: a database with
	// pages keeps the mode it has until it is vacuumed.
	"PRAGMA auto_vacuum = FULL",
	"PRAGMA journal_mode = WAL",
	"PRAGMA foreign_keys = ON",
	"PRAGMA trusted_schema = OFF",
	"PRAGMA cell_size_check = ON",
	maxPages(maxDBFilePages),
}

func (c sandboxConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if err := c.harden(ctx, conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func (c sandboxConnector) harden(ctx context.Context, conn driver.Conn) error {
	ec, ok := conn.(driver.ExecerContext)
	if !ok {
		return fmt.Errorf("sqlite connection %T runs no statements", conn)
	}
	for _, p := range sandboxPragmas {
		if _, err := ec.ExecContext(ctx, p, nil); err != nil {
			return fmt.Errorf("sqlite init (%s): %w", p, err)
		}
	}
	ar, ok := conn.(sqlite.AuthorizerRegisterer)
	if !ok {
		return fmt.Errorf("sqlite connection %T takes no authorizer", conn)
	}
	return ar.RegisterAuthorizer(c.policy.authorize)
}

func openHardenedSQLite(path string) (*sql.DB, *sqlPolicy, error) {
	base, err := sqlite.NewConnector(path)
	if err != nil {
		return nil, nil, err
	}
	policy := &sqlPolicy{}
	db := sql.OpenDB(sandboxConnector{base, policy})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	var autoVacuum int
	if err := db.QueryRow("PRAGMA auto_vacuum").Scan(&autoVacuum); err != nil {
		_ = db.Close()
		return nil, nil, err
	}
	if autoVacuum == 0 {
		// Made by an older mako, it keeps the pages it frees until it is
		// written anew. Without the disk for that it is used as it is, and
		// tried again when next opened.
		_, _ = db.Exec("VACUUM")
	}
	return db, policy, nil
}

// sqlWriter runs a plugin's statements on a connection held for them.
type sqlWriter struct {
	c      *sql.Conn
	policy *sqlPolicy
	room   int64 // the pages the database may grow to
}

// exec runs one statement, within the room there is.
func (w *sqlWriter) exec(ctx context.Context, sqlStr string, params []any) (*hostapi.ExecResponse, error) {
	defer w.policy.leave()
	w.policy.enter(sqlExec)
	st, err := w.c.PrepareContext(ctx, sqlStr)
	if err != nil {
		return nil, w.policy.explain(err)
	}
	defer st.Close()
	compiled := *w.policy
	w.policy.leave()

	var out *hostapi.ExecResponse
	step := func() error {
		defer w.policy.leave()
		*w.policy = compiled
		w.policy.run()
		res, err := st.ExecContext(ctx, params...)
		if err != nil {
			return w.policy.explain(err)
		}
		out = execResponse(res)
		return nil
	}
	room := w.room
	if !compiled.grows {
		// What deletes may write before it frees, as a full-text table
		// does: it is bounded by what it leaves.
		room += maxDBFilePages
	}
	if _, err := w.c.ExecContext(ctx, maxPages(room)); err != nil {
		return nil, err
	}
	switch {
	case compiled.alters:
		err = w.checked(ctx, step, countSyncTables, func(before, after int64) error {
			if before != after {
				return fmt.Errorf("table names beginning with %s are mako's", syncTablePrefix)
			}
			return nil
		})
	case compiled.asked && !compiled.grows:
		err = w.checked(ctx, step, countUsedPages, func(before, after int64) error {
			if after > max(before, w.room) {
				return errNoRoom
			}
			return nil
		})
	default:
		err = step()
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

const (
	// Of an ALTER TABLE RENAME, SQLite asks the policy the old name alone.
	countSyncTables = "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name LIKE '#_mako#_sync%' ESCAPE '#'"
	countUsedPages  = "SELECT (SELECT * FROM pragma_page_count) - (SELECT * FROM pragma_freelist_count)"
)

// checked runs step, and undoes it unless check allows what count counts
// before it and after.
func (w *sqlWriter) checked(ctx context.Context, step func() error, count string, check func(before, after int64) error) error {
	var before, after int64
	if err := w.c.QueryRowContext(ctx, count).Scan(&before); err != nil {
		return err
	}
	if _, err := w.c.ExecContext(ctx, "SAVEPOINT mako"); err != nil {
		return err
	}
	err := step()
	if err == nil {
		err = w.c.QueryRowContext(ctx, count).Scan(&after)
	}
	if err == nil {
		err = check(before, after)
	}
	end := context.WithoutCancel(ctx)
	if err != nil {
		_, _ = w.c.ExecContext(end, "ROLLBACK TO mako")
	}
	if _, rerr := w.c.ExecContext(end, "RELEASE mako"); err == nil {
		err = rerr
	}
	return err
}

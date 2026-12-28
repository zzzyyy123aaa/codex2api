package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
)

// SQLite's direct Exec/Query paths prepare, execute and finalize every time.
// Keep a bounded set of idle prepared statements on the physical connection
// that owns them. No rows, results or permissions are cached. Other drivers
// retain their own statement caches (in particular pgx).
const quotaSQLiteStatements = 96

type quotaConnector struct {
	base driver.Driver
	dsn  string
}

func (c quotaConnector) Driver() driver.Driver { return c.base }

type sqliteConnAPI interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.SessionResetter
	driver.Validator
	driver.Pinger
}

type quotaPrepared interface {
	driver.Stmt
	driver.StmtExecContext
	driver.StmtQueryContext
}

type quotaSQLiteConn struct {
	sqliteConnAPI
	idle map[string]quotaPrepared
}

func (c quotaConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	api, ok := conn.(sqliteConnAPI)
	if !ok {
		return conn, nil
	}
	return &quotaSQLiteConn{sqliteConnAPI: api, idle: make(map[string]quotaPrepared)}, nil
}

// Do not change the name registered globally or the driver used by unrelated
// sqlite.Open callers. Retain the registered driver's connection hooks.
func openQuotaSQLite(conn *sql.DB, dsn string) *sql.DB {
	d := conn.Driver()
	_ = conn.Close() // sql.Open is lazy, no connection checked out yet.
	return sql.OpenDB(&quotaConnector{base: d, dsn: dsn})
}

func (c *quotaSQLiteConn) Close() error {
	for key, s := range c.idle {
		delete(c.idle, key)
		_ = s.Close()
	}
	return c.sqliteConnAPI.Close()
}

func cacheableQuotaSQL(query string, n int) bool {
	switch query {
	case "SAVEPOINT quota_operation", "RELEASE quota_operation", "ROLLBACK TO quota_operation":
		return true
	}
	if len(query) > 8192 || strings.Contains(query, ";") {
		return false
	}
	if strings.HasPrefix(query, "WITH requests(idx,source_key,at_ns) AS (VALUES ") ||
		strings.HasPrefix(query, "WITH finished(id,at_ns,outcome,raw) AS (VALUES ") ||
		strings.HasPrefix(query, "INSERT INTO quota_attempt") ||
		strings.HasPrefix(query, "INSERT INTO quota_demand(") {
		return n <= 6*QuotaShadowBatchLimit
	}
	if n > 64 {
		return false
	}
	if !strings.Contains(query, "quota_") &&
		!strings.HasPrefix(query, "SELECT credentials,platform,type,cooldown_until,") &&
		!strings.HasPrefix(query, "SELECT codex_plan_model_allowlists FROM system_settings ") &&
		!strings.HasPrefix(query, "SELECT generation,key_count FROM api_key_auth_cache_state ") {
		return false
	}
	switch {
	case strings.HasPrefix(query, "SELECT "), strings.HasPrefix(query, "UPDATE "), strings.HasPrefix(query, "INSERT "), strings.HasPrefix(query, "DELETE "):
		return true
	}
	return false
}

// database/sql serializes access to a driver connection. An open cursor may
// outlive its QueryContext call, even with a second query on the same tx.
// Remove its statement from the pool until the cursor has actually closed.
func (c *quotaSQLiteConn) acquire(ctx context.Context, q string, n int) (quotaPrepared, error) {
	if !cacheableQuotaSQL(q, n) {
		return nil, nil
	}
	if s := c.idle[q]; s != nil {
		delete(c.idle, q)
		return s, nil
	}
	raw, err := c.PrepareContext(ctx, q)
	if err != nil {
		return nil, err
	}
	if s, ok := raw.(quotaPrepared); ok {
		return s, nil
	}
	return nil, raw.Close()
}

func (c *quotaSQLiteConn) put(q string, s quotaPrepared, err error) {
	if err != nil || c.idle[q] != nil {
		_ = s.Close()
		return
	}
	if len(c.idle) >= quotaSQLiteStatements {
		for k, old := range c.idle {
			delete(c.idle, k)
			_ = old.Close()
			break
		}
	}
	c.idle[q] = s
}

func (c *quotaSQLiteConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	s, err := c.acquire(ctx, q, len(args))
	if err != nil {
		return nil, err
	}
	if s == nil {
		return c.sqliteConnAPI.ExecContext(ctx, q, args)
	}
	result, err := s.ExecContext(ctx, args)
	c.put(q, s, err)
	return result, err
}

type sqliteRowsAPI interface {
	driver.Rows
	driver.RowsColumnTypeDatabaseTypeName
	driver.RowsColumnTypeLength
	driver.RowsColumnTypeNullable
	driver.RowsColumnTypePrecisionScale
	driver.RowsColumnTypeScanType
}

type quotaCursor struct {
	sqliteRowsAPI
	c *quotaSQLiteConn
	q string
	s quotaPrepared
}

func (r *quotaCursor) Close() error {
	if r.s == nil {
		return nil
	}
	err := r.sqliteRowsAPI.Close()
	r.c.put(r.q, r.s, err)
	r.s = nil
	return err
}

func (c *quotaSQLiteConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	s, err := c.acquire(ctx, q, len(args))
	if err != nil {
		return nil, err
	}
	if s == nil {
		return c.sqliteConnAPI.QueryContext(ctx, q, args)
	}
	rows, err := s.QueryContext(ctx, args)
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	if api, ok := rows.(sqliteRowsAPI); ok {
		return &quotaCursor{sqliteRowsAPI: api, c: c, q: q, s: s}, nil
	}
	return &uncachedQuotaCursor{Rows: rows, s: s}, nil
}

type uncachedQuotaCursor struct {
	driver.Rows
	s quotaPrepared
}

func (r *uncachedQuotaCursor) Close() error {
	err := r.Rows.Close()
	_ = r.s.Close()
	return err
}

package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Only live permits need expiry scans. The dashboard reads by subject
// irrespective of state. None of these indexes carries a uniqueness or
// integrity constraint.
var quotaReservationIndexes = [...]struct{ name, definition, old, oldDefinition string }{
	{"quota_reserved_expiry", "(lease_until) WHERE state='reserved'", "quota_lease_recovery", "(state,lease_until)"},
	{"quota_sending_expiry", "(activity_until) WHERE state='sending'", "quota_activity_recovery", "(state,activity_until)"},
	{"quota_reservation_subject", "(subject)", "quota_subject_activity", "(subject,state)"},
}

var errQuotaIndexConflict = errors.New("conflicting quota reservation index")
var errQuotaSQLiteMaintenance = errors.New("保留旧额度索引，请在停止业务写入后的维护窗口用 CODEX_MIGRATE_ONLY=1 启动一次")

const quotaSQLiteOnlineIndexRows = 4096

// Only recognize definitions emitted by these migrations. In particular,
// never normalize case or remove whitespace inside a predicate literal.
func matchesQuotaReservationIndex(sqlite bool, name, ddl, definition string) bool {
	if sqlite {
		// SQLite stores the submitted SQL. Normalize keyword/identifier
		// case and spacing only before the first quoted text constant.
		prefix, literal, quoted := strings.Cut(strings.TrimSpace(ddl), "'")
		prefix = strings.ToLower(strings.Join(strings.Fields(prefix), ""))
		prefix = strings.Replace(prefix, "createindexifnotexists", "createindex", 1)
		if quoted {
			prefix += "'" + literal
		}
		return prefix == "createindex"+name+"onquota_reservation"+strings.Replace(definition, " WHERE ", "where", 1)
	}
	// pg_get_indexdef qualifies the relation and deparses text constants
	// with a cast. Ownership and uniqueness are checked in pg_index.
	_, actual, ok := strings.Cut(ddl, " USING btree ")
	if !ok || !strings.HasPrefix(ddl, "CREATE INDEX "+name+" ON ") {
		return false
	}
	columns, predicate, partial := strings.Cut(definition, " WHERE ")
	columns = strings.ReplaceAll(columns, ",", ", ")
	if !partial {
		return actual == columns
	}
	predicate = strings.Replace(predicate, "=", " = ", 1) + "::text"
	return actual == columns+" WHERE ("+predicate+")" || actual == columns+" WHERE "+predicate
}

func (db *DB) createQuotaReservationIndexes(ctx context.Context, tx *sql.Tx) error {
	if _, err := db.quotaReservationIndexState(ctx, tx); err != nil {
		return err
	}
	for _, index := range quotaReservationIndexes {
		if _, err := tx.ExecContext(ctx, "CREATE INDEX IF NOT EXISTS "+index.name+" ON quota_reservation"+index.definition); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) quotaReservationIndexState(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) (map[string]bool, error) {
	// Search the owning schema, not just this table: a collision on another
	// relation would otherwise cause IF NOT EXISTS to silently skip the DDL.
	query := `SELECT c.relname, i.indisvalid, i.indrelid='quota_reservation'::regclass
		AND NOT i.indisunique AND NOT i.indisexclusion, pg_get_indexdef(i.indexrelid)
		FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
		WHERE c.relnamespace=(SELECT relnamespace FROM pg_class WHERE oid='quota_reservation'::regclass)
		AND c.relname IN ($1,$2,$3,$4,$5,$6)`
	if db.isSQLite() {
		query = `SELECT lower(name),1,lower(tbl_name)='quota_reservation',COALESCE(sql,'') FROM main.sqlite_master
			WHERE type='index' AND lower(name) IN ($1,$2,$3,$4,$5,$6)`
	}
	definitions := make(map[string]string, 2*len(quotaReservationIndexes))
	args := make([]any, 0, 2*len(quotaReservationIndexes))
	for _, index := range quotaReservationIndexes {
		definitions[index.name], definitions[index.old] = index.definition, index.oldDefinition
		args = append(args, index.name, index.old)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	state := make(map[string]bool)
	for rows.Next() {
		var name, ddl string
		var valid, owned bool
		if err := rows.Scan(&name, &valid, &owned, &ddl); err != nil {
			return nil, err
		}
		if !owned || !matchesQuotaReservationIndex(db.isSQLite(), name, ddl, definitions[name]) {
			return nil, fmt.Errorf("%w: %s", errQuotaIndexConflict, name)
		}
		state[name] = valid
	}
	return state, rows.Err()
}

func (db *DB) ensureQuotaReservationIndexes(parent context.Context) error {
	err := db.upgradeQuotaReservationIndexes(parent, false)
	if db.isSQLite() && errors.Is(err, context.DeadlineExceeded) && parent.Err() == nil {
		return errQuotaSQLiteMaintenance
	}
	return err
}

// MigrateSQLiteQuotaReservationIndexes runs only in the explicit, offline
// migration entry point. It never authorizes an online rebuild of a large
// SQLite ledger, nor does it start a second PostgreSQL index builder.
func (db *DB) MigrateSQLiteQuotaReservationIndexes(ctx context.Context) error {
	if !db.isSQLite() {
		return nil
	}
	return db.upgradeQuotaReservationIndexes(ctx, true)
}

func (db *DB) upgradeQuotaReservationIndexes(parent context.Context, maintenance bool) error {
	timeout := time.Hour
	if db.isSQLite() && !maintenance {
		timeout = 250 * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	state, err := db.quotaReservationIndexState(ctx, db.conn)
	if err != nil {
		return err
	}
	ready := true
	for _, index := range quotaReservationIndexes {
		_, old := state[index.old]
		ready = ready && state[index.name] && !old
	}
	if ready {
		return nil
	}
	if db.isSQLite() {
		if !maintenance {
			// Probe a bounded prefix before acquiring the single writer.
			// Historical ledgers retain their working indexes until the
			// operator explicitly schedules an offline upgrade.
			var large bool
			if err := db.conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM quota_reservation LIMIT 1 OFFSET $1)`, quotaSQLiteOnlineIndexRows).Scan(&large); err != nil {
				return err
			}
			if large {
				return errQuotaSQLiteMaintenance
			}
		}
		// SQLite has a single writer. Upgrade all three indexes in one
		// transaction so readers see either the old set or the complete new set.
		return db.withWriteTx(ctx, func(tx *sql.Tx) error {
			if err := db.createQuotaReservationIndexes(ctx, tx); err != nil {
				return err
			}
			// IF NOT EXISTS can also match a custom index of the same
			// name on another table. Confirm ownership before retiring any.
			current, err := db.quotaReservationIndexState(ctx, tx)
			if err != nil {
				return err
			}
			for _, index := range quotaReservationIndexes {
				if !current[index.name] {
					return fmt.Errorf("missing quota_reservation index %s", index.name)
				}
				if _, exists := current[index.old]; exists {
					if _, err := tx.ExecContext(ctx, "DROP INDEX IF EXISTS main."+index.old); err != nil {
						return err
					}
				}
			}
			return nil
		})
	}

	// Pin the builder and its session lock to the schema owning the
	// ledger. Do not drop an identically named index elsewhere on search_path.
	conn, err := db.conn.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var schema string
	var locked bool
	err = conn.QueryRowContext(ctx, `SELECT n.nspname,pg_try_advisory_lock(hashtext('codex2api:quota-indexes'),hashtext(n.nspname))
		FROM pg_class t JOIN pg_namespace n ON n.oid=t.relnamespace WHERE t.oid='quota_reservation'::regclass`).Scan(&schema, &locked)
	if err != nil || !locked {
		return err
	}
	defer func() {
		unlock, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		if _, err := conn.ExecContext(unlock, `SELECT pg_advisory_unlock(hashtext('codex2api:quota-indexes'),hashtext($1))`, schema); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	state, err = db.quotaReservationIndexState(ctx, conn)
	if err != nil {
		return err
	}
	prefix := quotePostgresIdent(schema) + "."
	drop := func(name string) error {
		_, err := conn.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+prefix+name)
		return err
	}
	for _, index := range quotaReservationIndexes {
		if valid, exists := state[index.name]; exists {
			if valid {
				continue
			}
			// A cancelled concurrent build can leave an invalid index.
			if err := drop(index.name); err != nil {
				return err
			}
		}
		if _, err := conn.ExecContext(ctx, "CREATE INDEX CONCURRENTLY "+index.name+" ON "+prefix+"quota_reservation"+index.definition); err != nil {
			return err
		}
	}
	// The online builds can run for a long time. Recheck the definitions
	// after the builds before retiring any previous index.
	state, err = db.quotaReservationIndexState(ctx, conn)
	if err != nil {
		return err
	}
	for _, index := range quotaReservationIndexes {
		if !state[index.name] {
			return fmt.Errorf("missing quota_reservation index %s", index.name)
		}
	}
	for _, index := range quotaReservationIndexes {
		if _, exists := state[index.old]; exists {
			if err := drop(index.old); err != nil {
				return err
			}
		}
	}
	return nil
}

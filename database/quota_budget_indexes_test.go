package database

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestQuotaFormalRecoveryIndexes(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			if !db.DrainBackgroundTasks(30 * time.Second) {
				t.Fatal("startup tasks still running")
			}
			now := time.Now().UTC()
			db.quotaBudgetClock = func() time.Time { return now }
			b, r := quotaFormalFixture(t, db, now, "recovery-index", false)
			b.Windows[2].Target = 100
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
			p, err := db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			r.Attempt.ID = uuid.NewString()
			active, err := db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			quotaOK(t, db.BeginQuotaSend(ctx, active))

			// Recreate the previous index layout on a populated ledger.
			for _, index := range quotaReservationIndexes {
				_, err := db.conn.ExecContext(ctx, "DROP INDEX "+index.name)
				quotaOK(t, err)
			}
			for _, query := range []string{
				"CREATE INDEX quota_lease_recovery ON quota_reservation(state,lease_until)",
				"CREATE INDEX quota_activity_recovery ON quota_reservation(state,activity_until)",
				"CREATE INDEX quota_subject_activity ON quota_reservation(subject,state)",
				`WITH RECURSIVE samples(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM samples WHERE i<10000)
				INSERT INTO quota_reservation(attempt_id,lease,subject,logical_id,state,reserved_at,lease_until,request)
				SELECT 'historical-'||i,'lease-'||i,'example','logical-'||i,'unknown',1,2,'{}' FROM samples`,
			} {
				_, err := db.conn.ExecContext(ctx, query)
				quotaOK(t, err)
			}
			quotaOK(t, db.migrateQuotaBudget(ctx))
			old, err := db.quotaReservationIndexState(ctx, db.conn)
			quotaOK(t, err)
			for _, index := range quotaReservationIndexes {
				if !old[index.old] || old[index.name] {
					t.Fatalf("populated table rebuilt during startup: %v", old)
				}
			}
			if db.isSQLite() {
				// A large existing SQLite ledger must stay out of the writer
				// queue until maintenance is requested explicitly.
				quotaWant(t, db.ensureQuotaReservationIndexes(ctx), errQuotaSQLiteMaintenance)
				unchanged, err := db.quotaReservationIndexState(ctx, db.conn)
				quotaOK(t, err)
				for _, index := range quotaReservationIndexes {
					if !unchanged[index.old] || unchanged[index.name] {
						t.Fatalf("background migration changed large ledger: %v", unchanged)
					}
				}
				quotaOK(t, db.MigrateSQLiteQuotaReservationIndexes(ctx))
			}
			for range 2 {
				quotaOK(t, db.ensureQuotaReservationIndexes(ctx))
				current, err := db.quotaReservationIndexState(ctx, db.conn)
				quotaOK(t, err)
				for _, index := range quotaReservationIndexes {
					if current[index.old] || !current[index.name] {
						t.Fatalf("incomplete index upgrade: %v", current)
					}
				}
			}
			now = now.Add(QuotaActiveLifetime)
			_, err = db.conn.ExecContext(ctx, "ANALYZE quota_reservation")
			quotaOK(t, err)
			explain := "EXPLAIN (COSTS OFF) "
			if db.isSQLite() {
				explain = "EXPLAIN QUERY PLAN "
			}
			rows, err := db.conn.QueryContext(ctx, explain+quotaExpiryScan, quotaNanos(now), 100)
			quotaOK(t, err)
			defer rows.Close()
			var plan strings.Builder
			for rows.Next() {
				var line string
				if db.isSQLite() {
					var id, parent, unused int
					quotaOK(t, rows.Scan(&id, &parent, &unused, &line))
				} else {
					quotaOK(t, rows.Scan(&line))
				}
				plan.WriteString(line + "\n")
			}
			quotaOK(t, rows.Err())
			t.Logf("recovery plan\n%s", plan.String())
			for _, index := range quotaReservationIndexes[:2] {
				if !strings.Contains(plan.String(), index.name) {
					t.Fatalf("missing expiry index %s", index.name)
				}
			}
			quotaOK(t, db.RecoverQuota(ctx, 100))
			quotaRecoveryCount(t, db, 1, "SELECT COUNT(*) FROM quota_reservation WHERE attempt_id=$1 AND state='aborted'", p.AttemptID)
			quotaRecoveryCount(t, db, 1, "SELECT COUNT(*) FROM quota_reservation WHERE attempt_id=$1 AND state='isolated'", active.AttemptID)
			quotaRecoveryCount(t, db, 10000, "SELECT COUNT(*) FROM quota_reservation WHERE state='unknown'")
			quotaFormalState(t, db, b.Subject, 1, 10, 1)
		})
	}
}

func TestQuotaFormalIndexOwnership(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			if !db.DrainBackgroundTasks(30 * time.Second) {
				t.Fatal("startup tasks still running")
			}
			exec := func(t *testing.T, query string) {
				t.Helper()
				_, err := db.conn.ExecContext(ctx, query)
				quotaOK(t, err)
			}
			read := func(t *testing.T, name string) string {
				t.Helper()
				query := `SELECT pg_get_indexdef(to_regclass($1))`
				if db.isSQLite() {
					query = `SELECT sql FROM main.sqlite_master WHERE type='index' AND name=$1`
				}
				var ddl string
				quotaOK(t, db.conn.QueryRowContext(ctx, query, name).Scan(&ddl))
				return ddl
			}
			// Leave a genuine legacy index alongside the custom one. On a
			// conflict, even this otherwise eligible index must survive.
			exec(t, "CREATE INDEX quota_subject_activity ON quota_reservation(subject,state)")
			original := read(t, "quota_subject_activity")
			for _, tc := range []struct {
				label, name, ddl string
				replacement      bool
			}{
				{"legacy_unique", "quota_lease_recovery", "CREATE UNIQUE INDEX quota_lease_recovery ON quota_reservation(state,lease_until)", false},
				{"legacy_order", "quota_lease_recovery", "CREATE INDEX quota_lease_recovery ON quota_reservation(lease_until,state)", false},
				{"legacy_partial", "quota_lease_recovery", "CREATE INDEX quota_lease_recovery ON quota_reservation(state,lease_until) WHERE state='reserved'", false},
				{"legacy_table", "quota_lease_recovery", "CREATE INDEX quota_lease_recovery ON quota_subject_state(active)", false},
				{"replacement_unique", "quota_reserved_expiry", "CREATE UNIQUE INDEX quota_reserved_expiry ON quota_reservation(lease_until) WHERE state='reserved'", true},
				{"replacement_column", "quota_reserved_expiry", "CREATE INDEX quota_reserved_expiry ON quota_reservation(activity_until) WHERE state='reserved'", true},
				{"replacement_filter", "quota_reserved_expiry", "CREATE INDEX quota_reserved_expiry ON quota_reservation(lease_until) WHERE state='RESERVED'", true},
				{"replacement_unfiltered", "quota_reserved_expiry", "CREATE INDEX quota_reserved_expiry ON quota_reservation(lease_until)", true},
			} {
				t.Run(tc.label, func(t *testing.T) {
					if tc.replacement {
						exec(t, "DROP INDEX quota_reserved_expiry")
					}
					exec(t, tc.ddl)
					custom := read(t, tc.name)
					quotaWant(t, db.ensureQuotaReservationIndexes(ctx), errQuotaIndexConflict)
					quotaWant(t, db.migrateQuotaBudget(ctx), errQuotaIndexConflict)
					if db.isSQLite() {
						quotaWant(t, db.MigrateSQLiteQuotaReservationIndexes(ctx), errQuotaIndexConflict)
					}
					if read(t, tc.name) != custom || read(t, "quota_subject_activity") != original {
						t.Fatal("conflicting index or existing recovery index was changed")
					}
					exec(t, "DROP INDEX "+tc.name)
					if tc.replacement {
						exec(t, "CREATE INDEX quota_reserved_expiry ON quota_reservation(lease_until) WHERE state='reserved'")
					}
				})
			}
			// Legacy SQL may use mixed case and additional whitespace.
			exec(t, "create index quota_lease_recovery on QUOTA_RESERVATION ( STATE , lease_until )")
			quotaOK(t, db.ensureQuotaReservationIndexes(ctx))
			current, err := db.quotaReservationIndexState(ctx, db.conn)
			quotaOK(t, err)
			for _, index := range quotaReservationIndexes {
				if current[index.old] || !current[index.name] {
					t.Fatalf("compatible definitions rejected: %v", current)
				}
			}
		})
	}
}

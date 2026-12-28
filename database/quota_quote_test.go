package database

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

func TestQuotaQuoteSnapshot(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			for _, shared := range []bool{false, true} {
				subject := fmt.Sprintf("quote-%t", shared)
				now := time.Now().UTC()
				b, r := quotaFormalFixture(t, db, now, subject, shared)
				quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
				bind, err := db.QuotaBindingAt(ctx, r.SourceKey, now)
				quotaOK(t, err)
				check := func(n int) {
					t.Helper()
					live, e := db.QuotaBudget(ctx, subject)
					quotaOK(t, e)
					got, h, e := db.QuotaQuoteSnapshot(ctx, bind)
					quotaOK(t, e)
					if !reflect.DeepEqual(got, live.ForBinding(bind)) || len(h) != n {
						t.Fatalf("mismatched projection: %#v %#v %d", got, live, len(h))
					}
					if n > 0 {
						shadow, e := db.QuotaWindowState(ctx, subject, "5h")
						quotaOK(t, e)
						if !reflect.DeepEqual(h["5h"], shadow) {
							t.Fatal("stale estimator")
						}
					}
				}
				check(0)
				quotaOK(t, db.ReconcileWindow(ctx, quotaWindowFixture(subject, 1, 14), 0, nil))
				check(1)
				_, err = db.ReserveQuota(ctx, r)
				quotaOK(t, err)
				quotaOK(t, db.ReconcileWindow(ctx, quotaWindowFixture(subject, 2, 18), 1, nil))
				check(1)
				if driver == "sqlite" {
					tx, e := db.conn.BeginTx(ctx, nil)
					quotaOK(t, e)
					defer tx.Rollback()
					_, e = tx.ExecContext(ctx, "UPDATE quota_subject_state SET active=active+1 WHERE subject=$1", subject)
					quotaOK(t, e)
					rc, cancel := context.WithTimeout(ctx, time.Second)
					snapshot, e := db.QuotaBudget(rc, subject)
					cancel()
					quotaOK(t, e)
					if snapshot.Limits.Active != 1 {
						t.Fatal("uncommitted write visible")
					}
					quotaOK(t, tx.Rollback())
				}
			}
			_, err := db.conn.ExecContext(ctx, "UPDATE quota_policy SET version=version+1 WHERE id=1")
			quotaOK(t, err)
			if _, _, e := db.QuotaQuoteSnapshot(ctx, QuotaBinding{Subject: "quote-false"}); !errors.Is(e, ErrQuotaInvalid) {
				t.Fatalf("policy drift: %v", e)
			}
		})
	}
}

func TestQuotaSQLiteStatements(t *testing.T) {
	db := quotaTestDB(t, "sqlite")
	ctx := t.Context()
	c, err := db.conn.Conn(ctx)
	quotaOK(t, err)
	defer c.Close()
	const query = "SELECT $1 AS quota_test UNION ALL SELECT $2"
	inspect := func(idle bool) {
		t.Helper()
		quotaOK(t, c.Raw(func(v any) error {
			conn, ok := v.(*quotaSQLiteConn)
			if !ok || (conn.idle[query] != nil) != idle || len(conn.idle) > quotaSQLiteStatements {
				return fmt.Errorf("unexpected cache state %T, expected idle=%t", v, idle)
			}
			return nil
		}))
	}
	rows, err := c.QueryContext(ctx, query, "a", "b")
	quotaOK(t, err)
	defer rows.Close()
	inspect(false)
	var value string
	quotaOK(t, c.QueryRowContext(ctx, query, "c", "d").Scan(&value))
	if value != "c" {
		t.Fatal("rebound active cursor")
	}
	inspect(true)
	for _, want := range []string{"a", "b"} {
		if !rows.Next() {
			t.Fatal("missing row")
		}
		quotaOK(t, rows.Scan(&value))
		if value != want {
			t.Fatal("stale binding")
		}
	}
	quotaOK(t, rows.Close())
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := c.QueryRowContext(cancelled, query, "e", "f").Scan(&value); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	quotaOK(t, c.QueryRowContext(ctx, query, "g", "h").Scan(&value))
	if value != "g" {
		t.Fatal("stale result")
	}
	const insert = "INSERT INTO quota_cache_test VALUES($1)"
	_, err = c.ExecContext(ctx, "CREATE TEMP TABLE quota_cache_test(i INTEGER PRIMARY KEY)")
	quotaOK(t, err)
	tx, err := c.BeginTx(ctx, nil)
	quotaOK(t, err)
	_, err = tx.ExecContext(ctx, insert, 1)
	quotaOK(t, err)
	quotaOK(t, tx.Rollback())
	_, err = c.ExecContext(ctx, insert, 1)
	quotaOK(t, err)
	_, err = c.ExecContext(ctx, insert, 1)
	if err == nil {
		t.Fatal("missing duplicate error")
	}
	_, err = c.ExecContext(ctx, insert, 2)
	quotaOK(t, err)
	for i := 0; i < quotaSQLiteStatements+5; i++ {
		var got int
		quotaOK(t, c.QueryRowContext(ctx, fmt.Sprintf("SELECT $1 AS quota_%d", i), i).Scan(&got))
		if got != i {
			t.Fatal(got)
		}
	}
	quotaOK(t, c.QueryRowContext(ctx, query, "last", "row").Scan(&value))
	inspect(true)
	if value != "last" || cacheableQuotaSQL("SELECT 1; SELECT quota_x", 1) || cacheableQuotaSQL(query, 65) {
		t.Fatal("cache limit")
	}
}

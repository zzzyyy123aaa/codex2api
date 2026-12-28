package database

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"testing"
	"time"
)

func TestQuotaSQLiteCommit(t *testing.T) {
	db := quotaTestDB(t, "sqlite")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := db.conn.ExecContext(ctx, "CREATE TABLE quota_commit_fixture(id INTEGER PRIMARY KEY)")
	quotaOK(t, err)
	// Hold the first transaction to deterministically collect the next group.
	hold := make(chan struct{})
	ready := make(chan struct{})
	var seq int
	launch := func(c context.Context, f func(*sql.Tx) error) <-chan error {
		seq++
		id := strconv.Itoa(seq)
		done := make(chan error, 1)
		go func() { done <- db.permitWrite(c, id, func(_ context.Context, tx *sql.Tx) error { return f(tx) }) }()
		return done
	}
	take := func(c <-chan error) error {
		t.Helper()
		select {
		case err := <-c:
			return err
		case <-ctx.Done():
			t.Fatal("writer stuck")
			return ctx.Err()
		}
	}
	wait := func(n int) {
		t.Helper()
		for ctx.Err() == nil {
			db.quotaCommits.mu.Lock()
			l := len(db.quotaCommits.waiting)
			db.quotaCommits.mu.Unlock()
			if l == n {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("failed to assemble group")
	}
	first := launch(ctx, func(tx *sql.Tx) error {
		close(ready)
		select {
		case <-hold:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	insert := func(i int) func(*sql.Tx) error {
		return func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "INSERT INTO quota_commit_fixture VALUES($1)", i)
			return err
		}
	}
	c, stop := context.WithCancel(ctx)
	removed := launch(c, insert(0))
	wait(1)
	stop()
	if !errors.Is(take(removed), context.Canceled) {
		t.Fatal("canceled waiter")
	}
	wait(0)
	a := launch(ctx, insert(1))
	wait(1)
	rejected := launch(ctx, func(tx *sql.Tx) error {
		if err := insert(2)(tx); err != nil {
			return err
		}
		return ErrBudgetDenied
	})
	wait(2)
	c, stop = context.WithCancel(ctx)
	defer stop()
	interrupted := launch(c, func(tx *sql.Tx) error {
		err := insert(3)(tx)
		stop()
		return err
	})
	wait(3)
	inBatch := make(chan struct{})
	end := make(chan struct{})
	last := launch(ctx, func(tx *sql.Tx) error {
		close(inBatch)
		select {
		case <-end:
		case <-ctx.Done():
			return ctx.Err()
		}
		return insert(4)(tx)
	})
	wait(4)
	close(hold)
	quotaOK(t, take(first))
	select {
	case <-inBatch:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case <-a:
		t.Fatal("reported success before commit")
	default:
	}
	var count int
	quotaOK(t, db.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM quota_commit_fixture").Scan(&count))
	if count != 0 {
		t.Fatal("dirty read")
	}
	close(end)
	quotaOK(t, take(a))
	if !errors.Is(take(rejected), ErrBudgetDenied) || !errors.Is(take(interrupted), context.Canceled) {
		t.Fatal("lost failure")
	}
	quotaOK(t, take(last))
	quotaOK(t, db.permitWrite(ctx, "last", func(_ context.Context, tx *sql.Tx) error { return insert(5)(tx) }))
	var sum int
	quotaOK(t, db.conn.QueryRowContext(ctx, "SELECT COUNT(*),SUM(id) FROM quota_commit_fixture").Scan(&count, &sum))
	if count != 3 || sum != 10 {
		t.Fatalf("partial commit count=%d sum=%d", count, sum)
	}
	// A statement can invalidate the entire transaction, including the
	// savepoint. Every participant must fail and the next writer must run.
	_, err = db.conn.ExecContext(ctx, `CREATE TRIGGER reject_group BEFORE INSERT ON quota_commit_fixture
		WHEN NEW.id=7 BEGIN SELECT RAISE(ROLLBACK,'injected rollback'); END`)
	quotaOK(t, err)
	held, release := make(chan struct{}), make(chan struct{})
	stopper := launch(ctx, func(*sql.Tx) error {
		close(held)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	select {
	case <-held:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	firstAbort := launch(ctx, insert(6))
	wait(1)
	secondAbort := launch(ctx, insert(7))
	wait(2)
	close(release)
	quotaOK(t, take(stopper))
	if take(firstAbort) == nil || take(secondAbort) == nil {
		t.Fatal("reported success on transaction rollback")
	}
	quotaOK(t, take(launch(ctx, insert(6))))
}

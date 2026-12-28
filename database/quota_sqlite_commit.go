package database

import (
	"context"
	"database/sql"
	"sync"
	"time"
)

// SQLite admits a single writer. A burst of independent transactions would
// repeatedly journal the same index roots and synchronize the same WAL.
// Only the permit lifecycle joins this queue. No network calls, callbacks
// to external services, policy changes or retries take place inside it.
const quotaCommitLimit = 12

type quotaCommitQueue struct {
	mu      sync.Mutex
	running bool
	waiting []*quotaCommit
}

type quotaCommit struct {
	ctx     context.Context
	attempt string
	fn      func(context.Context, *sql.Tx) error
	ready   chan struct{}
	lead    bool
	err     error
}

// The leader is an existing caller, never a background worker. Waiting callers
// can leave before selection. Once selected they wait for the commit outcome,
// including on cancellation, so no callback can outlive its caller.
func (db *DB) permitWrite(ctx context.Context, attempt string, fn func(context.Context, *sql.Tx) error) error {
	if db == nil || db.conn == nil {
		return sql.ErrConnDone
	}
	if !db.isSQLite() || db.sqliteSingleConn {
		if slots := db.quotaPermitSlots; slots != nil {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return db.budgetWrite(ctx, func(tx *sql.Tx) error { return fn(ctx, tx) })
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	q := &db.quotaCommits
	job := &quotaCommit{ctx: ctx, fn: fn, attempt: attempt}
	q.mu.Lock()
	if !q.running {
		q.running = true
		job.lead = true
		q.mu.Unlock()
	} else if len(q.waiting) >= 256 {
		// Bound cancellation work and memory. Excess callers still use the
		// existing cancelable single-writer gate.
		q.mu.Unlock()
		return db.budgetWrite(ctx, func(tx *sql.Tx) error { return fn(ctx, tx) })
	} else {
		job.ready = make(chan struct{})
		q.waiting = append(q.waiting, job)
		q.mu.Unlock()
		select {
		case <-job.ready:
		case <-ctx.Done():
			q.mu.Lock()
			for i, other := range q.waiting {
				if other == job {
					copy(q.waiting[i:], q.waiting[i+1:])
					q.waiting[len(q.waiting)-1] = nil
					q.waiting = q.waiting[:len(q.waiting)-1]
					q.mu.Unlock()
					return ctx.Err()
				}
			}
			q.mu.Unlock()
			<-job.ready
		}
	}
	if job.lead {
		db.commitPermits(job)
	}
	return job.err
}

func (db *DB) commitPermits(first *quotaCommit) {
	q := &db.quotaCommits
	var jobs [quotaCommitLimit]*quotaCommit
	jobs[0] = first
	q.mu.Lock()
	n := 1
collect:
	for _, next := range q.waiting {
		if n == len(jobs) {
			break
		}
		for _, accepted := range jobs[:n] {
			if accepted.attempt == next.attempt {
				break collect
			}
		}
		jobs[n] = next
		n++
	}
	clear(q.waiting[:n-1])
	q.waiting = q.waiting[n-1:]
	q.mu.Unlock()
	// A panic also releases every follower with a closed gate. Allow the
	// original panic to propagate after the transaction has rolled back.
	var result error = ErrQuotaConflict
	defer func() {
		for _, j := range jobs[:n] {
			if result != nil {
				j.err = result
			}
			if j != first {
				close(j.ready)
			}
		}
		q.mu.Lock()
		defer q.mu.Unlock()
		if len(q.waiting) == 0 {
			q.running = false
			q.waiting = nil
			return
		}
		next := q.waiting[0]
		q.waiting[0] = nil
		q.waiting = q.waiting[1:]
		next.lead = true
		close(next.ready)
	}()
	if n == 1 {
		result = db.budgetWrite(first.ctx, func(tx *sql.Tx) error { return first.fn(first.ctx, tx) })
		return
	}
	// A single client's cancellation must never roll back another's grant.
	// SQLite can auto-rollback the outer transaction on interrupt. Check
	// cancellation around each short operation, never interrupt a shared SQL
	// statement. Cancellation after RELEASE is handled as a committed outcome:
	// the transport checks the caller and compensates before any confirmed non-send.
	ctx, cancel := context.WithTimeout(context.Background(), sqliteBusyTimeoutMillis*time.Millisecond)
	defer cancel()
	result = db.budgetWrite(ctx, func(tx *sql.Tx) error {
		for _, j := range jobs[:n] {
			if j.err = j.ctx.Err(); j.err != nil {
				continue
			}
			if _, err := tx.ExecContext(ctx, "SAVEPOINT quota_operation"); err != nil {
				return err
			}
			j.err = j.fn(ctx, tx)
			if j.err == nil {
				j.err = j.ctx.Err()
			}
			if j.err != nil {
				if _, err := tx.ExecContext(ctx, "ROLLBACK TO quota_operation"); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, "RELEASE quota_operation"); err != nil {
				return err
			}
		}
		return nil
	})
}

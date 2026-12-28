package database

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"time"
)

// QuotaDemandBucket groups turns by their arrival hour. A write on a later
// attempt or socket belongs to the same cohort, even across an hour boundary.
type QuotaDemandBucket struct {
	Pool, Model, Protocol, CostClass, Binding, Scope, Subject         string
	Hour                                                              time.Time
	Arrivals, FirstWrites, Writes, ExtraWrites, UnknownWrites, Unsent int64
	Rejected, Cancelled, Timeouts, ServiceMillis, Services            int64
	AffinityEligible, AffinityHits, InputTokens, CachedTokens         int64
	CacheKnown, CacheMissing, CacheConflicts, CacheEstimated          int64
}

// Ratios with no denominator are undefined. Do not turn a rejected turn into
// a smaller prediction or use the affinity rate as a token or money estimate.
func (b QuotaDemandBucket) AttemptMultiplier() (float64, bool) {
	return demandRate(b.Writes, b.FirstWrites)
}
func (b QuotaDemandBucket) WritesPerArrival() (float64, bool) {
	return demandRate(b.Writes, b.Arrivals)
}
func (b QuotaDemandBucket) AffinityRate() (float64, bool) {
	return demandRate(b.AffinityHits, b.AffinityEligible)
}
func (b QuotaDemandBucket) CacheRate() (float64, bool) {
	return demandRate(b.CachedTokens, b.InputTokens)
}
func demandRate(n, d int64) (float64, bool) {
	if d <= 0 {
		return 0, false
	}
	return float64(n) / float64(d), true
}

// QuotaDemandEvent is a small, immutable, server-generated contribution.
// Arrival owns all dimensions. ID is the attempt or selection ID. Neither
// token material, bodies nor session identifiers are accepted on this path.
type QuotaDemandEvent struct {
	Pool, Model, Protocol, CostClass, Binding, Scope, Subject string
	LogicalID, Kind, ID, Outcome, Cache                       string
	At                                                        time.Time
	Eligible, Hit                                             bool
	ServiceMillis, InputTokens, CachedTokens                  int64
}

func (db *DB) migrateQuotaDemandBuckets(ctx context.Context) error {
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		for _, statement := range []string{
			`CREATE TABLE IF NOT EXISTS quota_demand_bucket (
				pool TEXT NOT NULL, logical_ref TEXT NOT NULL, kind TEXT NOT NULL, event_ref TEXT NOT NULL,
				at_ns BIGINT NOT NULL, hour_ns BIGINT NOT NULL,
				model TEXT NOT NULL, protocol TEXT NOT NULL, cost_class TEXT NOT NULL,
				binding TEXT NOT NULL, scope TEXT NOT NULL, subject TEXT NOT NULL,
				outcome TEXT NOT NULL, eligible BIGINT NOT NULL, hits BIGINT NOT NULL,
				service_ms BIGINT NOT NULL, cache_state TEXT NOT NULL, input_tokens BIGINT NOT NULL, cached_tokens BIGINT NOT NULL,
				PRIMARY KEY (pool, logical_ref, kind, event_ref))`,
			`CREATE INDEX IF NOT EXISTS quota_demand_hours ON quota_demand_bucket(pool, hour_ns) WHERE kind='arrival'`,
			`CREATE INDEX IF NOT EXISTS quota_demand_retention ON quota_demand_bucket(at_ns)`,
		} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		return nil
	})
}

func demandRef(id string) string {
	if id == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

// QuotaPlanPersonalScope joins private demand to the one selected registration
// without storing the registration ID, owner, or host in demand history.
func QuotaPlanPersonalScope(id string) string {
	return "personal:" + demandRef(id)
}

// Store deduplicated deltas. A terminal callback can overtake both arrival
// and write confirmation. Keeping the evidence times also makes historical
// reads independent of outcomes that were not yet known at the cutoff.
func (db *DB) RecordQuotaDemandEvent(ctx context.Context, e QuotaDemandEvent) error {
	return db.RecordQuotaDemandEvents(ctx, []QuotaDemandEvent{e})
}

func (e QuotaDemandEvent) validate() error {
	if e.Pool == "" || e.LogicalID == "" || e.At.IsZero() ||
		!quotaText(e.Pool, e.LogicalID, e.ID, e.Model, e.Protocol, e.CostClass, e.Binding, e.Scope, e.Subject) ||
		e.ServiceMillis < 0 || e.InputTokens < 0 || e.CachedTokens < 0 || e.CachedTokens > e.InputTokens ||
		e.Hit && !e.Eligible || e.Kind != "selection" && e.Eligible ||
		e.Kind != "finish" && (e.ServiceMillis != 0 || e.Cache != "") ||
		e.Cache != "known" && e.InputTokens != 0 {
		return ErrQuotaInvalid
	}
	switch e.Kind {
	case "arrival":
		if e.ID != "" || e.Outcome != "" || e.Model == "" || e.Protocol == "" || e.Scope == "" || e.Binding == "" {
			return ErrQuotaInvalid
		}
	case "selection", "write":
		if e.ID == "" || e.Outcome != "" {
			return ErrQuotaInvalid
		}
	case "bound":
		if e.ID != "" || e.Outcome != "" || e.Binding != "strict" || e.Subject == "" {
			return ErrQuotaInvalid
		}
	case "finish":
		if e.ID == "" || (e.Outcome != "possible" && e.Outcome != "unsent") {
			return ErrQuotaInvalid
		}
		switch e.Cache {
		case "known", "missing", "conflict", "estimated":
		default:
			return ErrQuotaInvalid
		}
	case "end":
		if e.ID != "" {
			return ErrQuotaInvalid
		}
		switch e.Outcome {
		case "done", "rejected", "cancelled", "timeout":
		default:
			return ErrQuotaInvalid
		}
	default:
		return ErrQuotaInvalid
	}
	return nil
}

func (db *DB) RecordQuotaDemandEvents(ctx context.Context, events []QuotaDemandEvent) error {
	if len(events) == 0 {
		return nil
	}
	for _, e := range events {
		if err := e.validate(); err != nil {
			return err
		}
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		insert, err := tx.PrepareContext(ctx, `INSERT INTO quota_demand_bucket (
			pool, logical_ref, kind, event_ref, at_ns, hour_ns, model, protocol, cost_class, binding, scope, subject,
			outcome, eligible, hits, service_ms, cache_state, input_tokens, cached_tokens)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
			ON CONFLICT DO NOTHING`)
		if err != nil {
			return err
		}
		defer insert.Close()
		for _, e := range events {
			var eligible, hits int64
			if e.Eligible {
				eligible = 1
			}
			if e.Hit {
				hits = 1
			}
			_, err = insert.ExecContext(ctx, e.Pool, demandRef(e.LogicalID), e.Kind, demandRef(e.ID), quotaNanos(e.At),
				quotaNanos(e.At.UTC().Truncate(time.Hour)), e.Model, e.Protocol, e.CostClass, e.Binding, e.Scope,
				e.Subject, e.Outcome, eligible, hits, e.ServiceMillis, e.Cache, e.InputTokens, e.CachedTokens)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (db *DB) PruneQuotaDemand(ctx context.Context, before time.Time) error {
	if before.IsZero() {
		return ErrQuotaInvalid
	}
	return db.withSQLiteWriteLock(ctx, func() error {
		_, err := db.conn.ExecContext(ctx, `DELETE FROM quota_demand_bucket WHERE at_ns<$1`, quotaNanos(before))
		return err
	})
}

// QuotaDemandBuckets returns complete UTC hours [from,to). Group physical
// writes before rolling up logical turns. A finish without positive write
// evidence is unknown, never a retry, first write, or confirmed non-send.
func (db *DB) QuotaDemandBuckets(ctx context.Context, pool string, from, to time.Time) ([]QuotaDemandBucket, error) {
	if pool == "" || from.IsZero() || !from.Before(to) || !from.Equal(from.Truncate(time.Hour)) || !to.Equal(to.Truncate(time.Hour)) {
		return nil, ErrQuotaInvalid
	}
	rows, err := db.conn.QueryContext(ctx, `WITH turns AS (
		SELECT a.hour_ns, a.model, a.protocol, a.cost_class, COALESCE(l.binding,a.binding) AS binding,
			a.scope, COALESCE(l.subject,a.subject) AS subject, a.logical_ref,
			SUM(CASE WHEN e.kind='write' THEN 1 ELSE 0 END) AS writes,
			SUM(CASE WHEN e.kind='finish' AND e.outcome='possible' AND w.event_ref IS NULL THEN 1 ELSE 0 END) AS uncertain,
			MAX(CASE WHEN e.kind='end' THEN e.outcome ELSE '' END) AS result,
			SUM(e.eligible) AS eligible, SUM(e.hits) AS hits,
			SUM(CASE WHEN w.event_ref IS NOT NULL THEN e.service_ms ELSE 0 END) AS duration_ms,
			COUNT(w.event_ref) AS services,
			SUM(CASE WHEN w.event_ref IS NOT NULL THEN e.input_tokens ELSE 0 END) AS inputs,
			SUM(CASE WHEN w.event_ref IS NOT NULL THEN e.cached_tokens ELSE 0 END) AS cached,
			SUM(CASE WHEN w.event_ref IS NOT NULL AND e.cache_state='known' THEN 1 ELSE 0 END) AS exact_count,
			SUM(CASE WHEN w.event_ref IS NOT NULL AND e.cache_state='missing' THEN 1 ELSE 0 END) AS missing,
			SUM(CASE WHEN w.event_ref IS NOT NULL AND e.cache_state='conflict' THEN 1 ELSE 0 END) AS conflicts,
			SUM(CASE WHEN w.event_ref IS NOT NULL AND e.cache_state='estimated' THEN 1 ELSE 0 END) AS estimated
		FROM quota_demand_bucket a
		JOIN quota_demand_bucket e ON e.pool=a.pool AND e.logical_ref=a.logical_ref AND e.at_ns<$3
		LEFT JOIN quota_demand_bucket l ON a.binding='free' AND l.pool=a.pool AND l.logical_ref=a.logical_ref
			AND l.kind='bound' AND l.at_ns<$3
		LEFT JOIN quota_demand_bucket w ON e.kind='finish' AND w.pool=e.pool AND w.logical_ref=e.logical_ref
			AND w.event_ref=e.event_ref AND w.kind='write' AND w.at_ns<$3
		WHERE a.pool=$1 AND a.kind='arrival' AND a.hour_ns>=$2 AND a.hour_ns<$3
		GROUP BY a.hour_ns, a.model, a.protocol, a.cost_class, a.binding, a.scope, a.subject, l.binding, l.subject, a.logical_ref
	)
	SELECT hour_ns, model, protocol, cost_class, binding, scope, subject,
		COUNT(*), SUM(CASE WHEN writes>0 THEN 1 ELSE 0 END), SUM(writes),
		SUM(CASE WHEN result='done' AND writes=0 AND uncertain=0 THEN 1 ELSE uncertain END),
		SUM(CASE WHEN result IN ('rejected','cancelled','timeout') AND writes=0 AND uncertain=0 THEN 1 ELSE 0 END),
		SUM(CASE WHEN result='rejected' THEN 1 ELSE 0 END),
		SUM(CASE WHEN result='cancelled' THEN 1 ELSE 0 END),
		SUM(CASE WHEN result='timeout' THEN 1 ELSE 0 END),
		SUM(duration_ms), SUM(services), SUM(eligible), SUM(hits), SUM(inputs), SUM(cached),
		SUM(exact_count), SUM(missing), SUM(conflicts), SUM(estimated)
	FROM turns GROUP BY hour_ns, model, protocol, cost_class, binding, scope, subject
	ORDER BY hour_ns, model, protocol, cost_class, binding, scope, subject`,
		pool, quotaNanos(from), quotaNanos(to))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuotaDemandBucket
	for rows.Next() {
		var b QuotaDemandBucket
		var hour int64
		if err := rows.Scan(&hour, &b.Model, &b.Protocol, &b.CostClass, &b.Binding, &b.Scope, &b.Subject,
			&b.Arrivals, &b.FirstWrites, &b.Writes, &b.UnknownWrites, &b.Unsent, &b.Rejected, &b.Cancelled, &b.Timeouts,
			&b.ServiceMillis, &b.Services, &b.AffinityEligible, &b.AffinityHits, &b.InputTokens, &b.CachedTokens,
			&b.CacheKnown, &b.CacheMissing, &b.CacheConflicts, &b.CacheEstimated); err != nil {
			return nil, err
		}
		b.Hour, b.Pool, b.ExtraWrites = quotaTime(hour), pool, b.Writes-b.FirstWrites
		// The queue may have dropped a finish, or the stream may still be
		// running at the cutoff. Such writes lack any usable cache evidence.
		b.CacheMissing += b.Writes - b.Services
		out = append(out, b)
	}
	return out, rows.Err()
}

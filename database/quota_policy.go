package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
)

const QuotaCapability = 1
const QuotaInstanceTTL = 45 * time.Second

var ErrQuotaPolicyVersion = errors.New("quota policy version conflict")

// Numeric targets and reserve use fractions, including on the HTTP boundary.
// Subject policy versions are independent of this cluster-wide revision.
type QuotaPolicy struct {
	Version          int64    `json:"version"`
	Mode             string   `json:"quota_mode"`
	RefreshPreflight bool     `json:"refresh_preflight"`
	RefreshReplay    bool     `json:"refresh_replay"`
	ShortTarget      float64  `json:"short_target"`
	LongTarget       float64  `json:"long_target"`
	Reserve          float64  `json:"reserve"`
	Burst            int      `json:"burst"`
	SampleTTLSeconds int      `json:"sample_ttl_seconds"`
	QueueSeconds     int      `json:"queue_seconds"`
	PlannerEnabled   bool     `json:"planner_enabled"`
	HorizonHours     int      `json:"horizon_hours"`
	RecalcMinutes    int      `json:"recalc_minutes"`
	StressScenarios  []string `json:"stress_scenarios"`
	Fallback         string   `json:"fallback"`
	Subjects         []string `json:"subjects"`
}

func DefaultQuotaPolicy() QuotaPolicy {
	return QuotaPolicy{Mode: "off", ShortTarget: .90, LongTarget: .85, Burst: 2, SampleTTLSeconds: 300, QueueSeconds: 30, HorizonHours: 168, RecalcMinutes: 10,
		StressScenarios: []string{"traffic", "cost", "outage"}, Fallback: "early_reset", Subjects: []string{}}
}

func (s *SystemSettings) decodeQuotaPolicy(raw string, revision int64) error {
	var p QuotaPolicy
	if json.Unmarshal([]byte(raw), &p) != nil || p.Version != revision || revision < 0 {
		return ErrQuotaInvalid
	}
	if p.Version > 0 {
		if err := p.Validate(s.SchedulerMode); err != nil {
			return err
		}
	}
	s.QuotaPolicy = &p
	return nil
}

func (p QuotaPolicy) Clone() QuotaPolicy {
	p.StressScenarios = slices.Clone(p.StressScenarios)
	p.Subjects = slices.Clone(p.Subjects)
	return p
}

type QuotaPolicyError struct {
	Field  string
	Reason string
}

func (e *QuotaPolicyError) Error() string { return e.Field + " " + e.Reason }
func policyInvalid(field string) error    { return &QuotaPolicyError{field, "invalid"} }

func (p QuotaPolicy) Validate(scheduler string) error {
	if p.Version < 0 || p.Version >= 1<<53-1 {
		return policyInvalid("version")
	}
	switch p.Mode {
	case "off", "observe":
		if !slices.Contains([]string{"round_robin", "remaining_quota", "fill_first", "reset_5h_first"}, scheduler) {
			return policyInvalid("scheduler_mode")
		}
	case "enforce":
		if scheduler != "quota_paced" {
			return policyInvalid("scheduler_mode")
		}
		if len(p.Subjects) == 0 {
			return policyInvalid("subjects")
		}
	default:
		return policyInvalid("quota_mode")
	}
	if p.Mode == "off" && p.PlannerEnabled {
		return policyInvalid("planner_enabled")
	}
	if !(p.ShortTarget >= 1e-8 && p.ShortTarget <= 1) {
		return policyInvalid("short_target")
	}
	if !(p.LongTarget >= 1e-8 && p.LongTarget <= 1) {
		return policyInvalid("long_target")
	}
	if !(p.Reserve >= 0 && p.Reserve < min(p.ShortTarget, p.LongTarget)) {
		return policyInvalid("reserve")
	}
	if p.Burst < 1 || p.Burst > 100 {
		return policyInvalid("burst")
	}
	if p.SampleTTLSeconds < 1 || p.SampleTTLSeconds > 3600 {
		return policyInvalid("sample_ttl_seconds")
	}
	if p.QueueSeconds < 1 || p.QueueSeconds > 30 {
		return policyInvalid("queue_seconds")
	}
	if p.HorizonHours < 1 || p.HorizonHours > 168 {
		return policyInvalid("horizon_hours")
	}
	if p.RecalcMinutes < 1 || p.RecalcMinutes > 20 {
		return policyInvalid("recalc_minutes")
	}
	if p.Fallback != "early_reset" && p.Fallback != "weighted" {
		return policyInvalid("fallback")
	}
	if len(p.StressScenarios) < 1 || len(p.StressScenarios) > 3 {
		return policyInvalid("stress_scenarios")
	}
	for i, v := range p.StressScenarios {
		if !slices.Contains([]string{"traffic", "cost", "outage"}, v) || slices.Contains(p.StressScenarios[:i], v) {
			return policyInvalid("stress_scenarios")
		}
	}
	if len(p.Subjects) > 1000 {
		return policyInvalid("subjects")
	}
	seen := map[string]bool{}
	for _, v := range p.Subjects {
		if v == "" || !quotaText(v) || strings.TrimSpace(v) != v || seen[v] {
			return policyInvalid("subjects")
		}
		seen[v] = true
	}
	return nil
}

type QuotaInstanceStatus struct {
	InstanceID string    `json:"instance_id"`
	Version    int64     `json:"version"`
	Capability int       `json:"capability"`
	LastSeen   time.Time `json:"last_seen"`
}

func (db *DB) migrateQuotaPolicy(ctx context.Context) error {
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`CREATE TABLE IF NOT EXISTS quota_policy (id INTEGER PRIMARY KEY CHECK (id=1),version BIGINT NOT NULL,payload TEXT NOT NULL)`,
			`CREATE TABLE IF NOT EXISTS quota_instance_status(instance_id TEXT PRIMARY KEY,version BIGINT NOT NULL,capability INTEGER NOT NULL,last_seen BIGINT NOT NULL)`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		raw, _ := json.Marshal(DefaultQuotaPolicy())
		_, err := tx.ExecContext(ctx, `INSERT INTO quota_policy(id,version,payload) VALUES(1,0,$1) ON CONFLICT DO NOTHING`, string(raw))
		return err
	})
}

func readQuotaPolicy(ctx context.Context, q personalReader, suffix string) (QuotaPolicy, error) {
	var version int64
	var raw string
	if err := q.QueryRowContext(ctx, `SELECT version,payload FROM quota_policy WHERE id=1`+suffix).Scan(&version, &raw); err != nil {
		return QuotaPolicy{}, err
	}
	var p QuotaPolicy
	if json.Unmarshal([]byte(raw), &p) != nil || p.Version != version {
		return QuotaPolicy{}, ErrQuotaInvalid
	}
	return p, nil
}

func (db *DB) LegacyQuotaAllowed(ctx context.Context) bool {
	return db.LegacyQuotaAllowedAt(ctx, -1)
}

func (db *DB) LegacyQuotaAllowedAt(ctx context.Context, local int64) bool {
	// A peer not yet aware of an enforced revision must not send on the
	// legacy path. Missing rows and mixed revisions are not proof of "off".
	var mode string
	var revision int64
	var payload string
	// Known revisions are already validated by the runtime settings reader.
	// Do not transfer a potentially large subject list on each legacy send.
	if err := db.conn.QueryRowContext(ctx, `SELECT s.scheduler_mode,p.version,CASE WHEN p.version=$1 THEN '' ELSE p.payload END FROM system_settings s JOIN quota_policy p ON p.id=s.id WHERE s.id=1`, local).Scan(&mode, &revision, &payload); err != nil || mode == "quota_paced" || revision < 0 || revision < local {
		return false
	}
	if revision == local {
		return true
	}
	var guard struct {
		Version int64  `json:"version"`
		Mode    string `json:"quota_mode"`
	}
	return json.Unmarshal([]byte(payload), &guard) == nil && guard.Version == revision && (guard.Mode == "off" || guard.Mode == "observe")
}

func (db *DB) GetQuotaPolicy(ctx context.Context) (QuotaPolicy, error) {
	return readQuotaPolicy(ctx, db.conn, "")
}

func (db *DB) QuotaInstances(ctx context.Context) ([]QuotaInstanceStatus, error) {
	rows, err := db.conn.QueryContext(ctx, `SELECT instance_id,version,capability,last_seen FROM quota_instance_status ORDER BY last_seen DESC,instance_id LIMIT 1000`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []QuotaInstanceStatus{}
	for rows.Next() {
		var s QuotaInstanceStatus
		var seen int64
		if err := rows.Scan(&s.InstanceID, &s.Version, &s.Capability, &seen); err != nil {
			return nil, err
		}
		s.LastSeen = quotaTime(seen)
		result = append(result, s)
	}
	return result, rows.Err()
}

func (db *DB) HeartbeatQuotaInstance(ctx context.Context, id string, version int64) error {
	if !quotaText(id) || id == "" || version < 0 {
		return ErrQuotaInvalid
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		now, err := db.budgetTime(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO quota_instance_status(instance_id,version,capability,last_seen) VALUES($1,$2,$3,$4)
 ON CONFLICT(instance_id) DO UPDATE SET version=excluded.version, capability=excluded.capability,last_seen=excluded.last_seen
 WHERE quota_instance_status.version<=excluded.version`, id, version, QuotaCapability, quotaNanos(now))
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM quota_instance_status WHERE last_seen<$1`, quotaNanos(now.Add(-24*time.Hour)))
		return err
	})
}

// A newly managed cluster never enables enforcement on a partially updated
// fleet. The operator declares the expected replica count at startup.
func (db *DB) checkQuotaReadiness(ctx context.Context, tx *sql.Tx, p QuotaPolicy, expectedInstances int) error {
	now, err := db.budgetTime(ctx, tx)
	if err != nil {
		return err
	}
	var ready, incompatible int
	err = tx.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(CASE WHEN capability<>$1 OR version<>$2 THEN 1 END)
 FROM quota_instance_status WHERE last_seen>$3`, QuotaCapability, p.Version, quotaNanos(now.Add(-QuotaInstanceTTL))).Scan(&ready, &incompatible)
	if err != nil {
		return err
	}
	if incompatible != 0 || ready < max(1, expectedInstances) || (db.isSQLite() && ready != 1) {
		return &QuotaPolicyError{"instances", "not_ready"}
	}
	var bypass bool
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(ignore_usage_limit_status,FALSE) FROM system_settings WHERE id=1`).Scan(&bypass); err != nil {
		return err
	}
	if bypass {
		return &QuotaPolicyError{"ignore_usage_limit_status", "conflict"}
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM accounts WHERE enabled=TRUE AND deleted_at IS NULL AND (credit_enabled=TRUE OR credit_skip_usage_window=TRUE))`).Scan(&bypass); err != nil {
		return err
	}
	if bypass {
		return &QuotaPolicyError{"credit_enabled", "conflict"}
	}
	// Check only the override projection. Secrets from the credentials column
	// must never reach the policy writer.
	usageOverride := `credentials->>'ignore_usage_limit_status_override'`
	if db.isSQLite() {
		usageOverride = `CASE WHEN json_valid(credentials) THEN CAST(json_extract(credentials,'$.ignore_usage_limit_status_override') AS TEXT) END`
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM accounts WHERE enabled=TRUE AND deleted_at IS NULL AND LOWER(`+usageOverride+`) IN ('true','t','1'))`).Scan(&bypass); err != nil {
		return err
	}
	if bypass {
		return &QuotaPolicyError{"ignore_usage_limit_status_override", "conflict"}
	}
	for _, subject := range p.Subjects {
		var mapped bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM quota_subject_binding WHERE subject=$1 AND valid_from<=$2 AND (valid_until=0 OR valid_until>$2))`, subject, quotaNanos(now)).Scan(&mapped); err != nil {
			return err
		}
		if !mapped {
			return &QuotaPolicyError{"subjects", "unmapped"}
		}
		s, err := db.budgetSnapshot(ctx, tx, subject, false, nil)
		if errors.Is(err, sql.ErrNoRows) {
			return &QuotaPolicyError{"subjects", "missing_budget"}
		}
		if err != nil {
			return err
		}
		if s.Limits.Safe < 1 || s.PolicyVersion < 1 {
			return &QuotaPolicyError{"subjects", "missing_prior"}
		}
		p.limitBudget(&s)
		for _, w := range s.Windows {
			if w.Standard <= 0 && !w.HardOnly || w.Target <= 0 {
				return &QuotaPolicyError{"subjects", "missing_prior"}
			}
			if w.Last.After(now) || !w.Reset.After(now) || !w.FreshUntil.After(now) {
				return &QuotaPolicyError{"subjects", "stale_sample"}
			}
		}
	}
	return nil
}

func (db *DB) SaveQuotaPolicy(ctx context.Context, scheduler string, p QuotaPolicy, expectedInstances int) (QuotaPolicy, error) {
	if err := p.Validate(scheduler); err != nil {
		return QuotaPolicy{}, err
	}
	next := p.Clone()
	next.Version++
	if err := next.Validate(scheduler); err != nil {
		return QuotaPolicy{}, err
	}
	if next.Subjects == nil {
		next.Subjects = []string{}
	}
	slices.Sort(next.Subjects)
	data, err := json.Marshal(next)
	if err != nil {
		return QuotaPolicy{}, err
	}
	err = db.budgetWrite(ctx, func(tx *sql.Tx) error {
		if err := quotaChanged(tx.ExecContext(ctx, `UPDATE quota_policy SET version=$1,payload=$2 WHERE id=1 AND version=$3`, next.Version, string(data), p.Version)); err != nil {
			if errors.Is(err, ErrQuotaConflict) {
				return ErrQuotaPolicyVersion
			}
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO system_settings(id,scheduler_mode) VALUES(1,$1) ON CONFLICT(id) DO UPDATE SET scheduler_mode=excluded.scheduler_mode`, scheduler); err != nil {
			return err
		}
		if p.Mode == "enforce" {
			if err := db.checkQuotaReadiness(ctx, tx, p, expectedInstances); err != nil {
				return err
			}
		}
		// Prevent any in-flight publisher on the old policy from reviving its plan.
		if _, err := tx.ExecContext(ctx, `UPDATE quota_plan_lease SET published_term=0,owner='',lease_until=0,policy_version=$1 WHERE pool='default'`, next.Version); err != nil {
			return err
		}
		return insertSchedulerOutboxEventTx(ctx, tx, "settings", 1, "quota_policy")
	})
	if err != nil {
		return QuotaPolicy{}, err
	}
	return next, nil
}

func (db *DB) guardSchedulerWrite(ctx context.Context, tx *sql.Tx, s *SystemSettings) error {
	p, err := readQuotaPolicy(ctx, tx, db.budgetLock(true))
	if err != nil {
		return err
	}
	if p.Version == 0 {
		// Only a persisted pre-policy deployment may carry this mode in
		// an ordinary settings save. New activations require SaveQuotaPolicy.
		if s.SchedulerMode == "quota_paced" {
			var prior bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM system_settings WHERE id=1 AND scheduler_mode='quota_paced')`).Scan(&prior); err != nil {
				return err
			}
			if !prior {
				return &QuotaPolicyError{"quota_mode", "enforce_required"}
			}
		}
		return nil
	}
	var mode string
	if err := tx.QueryRowContext(ctx, `SELECT scheduler_mode FROM system_settings WHERE id=1`).Scan(&mode); err != nil {
		return err
	}
	if mode != s.SchedulerMode || s.QuotaPolicy != nil && s.QuotaPolicy.Version != p.Version {
		return ErrQuotaPolicyVersion
	}
	if p.Mode == "enforce" && s.IgnoreUsageLimitStatus {
		return &QuotaPolicyError{"ignore_usage_limit_status", "conflict"}
	}
	return nil
}

// Serialize enabling a bypass with the transition to enforcement. Disabling
// it remains possible, including while recovering imported account state.
func (db *DB) guardQuotaBypass(ctx context.Context, tx *sql.Tx, field string) error {
	p, err := readQuotaPolicy(ctx, tx, db.budgetLock(true))
	if err != nil {
		return err
	}
	if p.Mode == "enforce" {
		return &QuotaPolicyError{field, "conflict"}
	}
	return nil
}

func (p QuotaPolicy) AllowsSubject(subject string) bool {
	return p.Version == 0 || p.Mode != "enforce" && len(p.Subjects) == 0 || slices.Contains(p.Subjects, subject)
}

// Apply ceilings on a private snapshot. Never replace observed limits or
// reseed credit on a policy change. Restore the source metadata before save.
func (p QuotaPolicy) limitBudget(s *budgetSnapshot) {
	if p.Mode == "off" {
		return
	}
	for i := range s.Windows {
		w := s.Windows[i]
		s.Windows[i] = p.LimitWindow(w, quotaTime(s.rows[w.Dimension].observed))
	}
}
func (p QuotaPolicy) LimitWindow(w BudgetWindow, observed time.Time) BudgetWindow {
	if p.Mode == "off" || p.Burst < 1 || w.HardOnly || (w.Dimension != "5h" && w.Dimension != "long") {
		return w
	}
	t := p.ShortTarget
	if w.Dimension == "long" {
		t = p.LongTarget
	}
	w.Target = min(w.Target, int64(math.Round(t*float64(100*BudgetPP))))
	w.Reserve = max(w.Reserve, int64(math.Ceil(p.Reserve*float64(100*BudgetPP))))
	if w.Standard > 0 && w.Standard <= math.MaxInt64/int64(p.Burst) {
		w.Burst = min(w.Cap(), w.Standard*int64(p.Burst))
	}
	if at := observed.Add(time.Duration(p.SampleTTLSeconds) * time.Second); at.Before(w.FreshUntil) {
		w.FreshUntil = at
	}
	return w
}

func (db *DB) admissionPolicy(ctx context.Context, tx *sql.Tx, r QuotaReservation) (QuotaPolicy, error) {
	lock := ""
	if !db.isSQLite() {
		lock = " FOR SHARE"
	}
	p, err := readQuotaPolicy(ctx, tx, lock)
	if err != nil {
		return p, err
	}
	if p.Version != r.ClusterVersion || p.Version > 0 && (p.Mode != "enforce" || !p.AllowsSubject(r.Attempt.Subject)) {
		return p, ErrQuotaConflict
	}
	return p, nil
}

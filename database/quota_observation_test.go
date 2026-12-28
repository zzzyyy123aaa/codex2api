package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func quotaOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func quotaWant(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

// Test in a fresh SQLite file and an optional disposable PostgreSQL schema.
// No defaults, local account store, or existing schema are used.
func quotaTestDB(t *testing.T, driver string) *DB {
	t.Helper()
	dsn, schema := filepath.Join(t.TempDir(), "shadow.db"), ""
	if driver == "postgres" {
		raw := os.Getenv("QUOTA_TEST_POSTGRES")
		if raw == "" {
			t.Skip("requires isolated QUOTA_TEST_POSTGRES")
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
			t.Fatal("expected private PostgreSQL URL")
		}
		schema = "shadow_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		c, err := sql.Open("pgx", raw)
		quotaOK(t, err)
		t.Cleanup(func() { c.Close() })
		_, err = c.ExecContext(t.Context(), "CREATE SCHEMA "+quotePostgresIdent(schema))
		quotaOK(t, err)
		t.Cleanup(func() {
			_, err := c.Exec("DROP SCHEMA " + quotePostgresIdent(schema) + " CASCADE")
			quotaOK(t, err)
		})
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		dsn = u.String()
	}
	db, err := New(driver, dsn)
	quotaOK(t, err)
	t.Cleanup(func() { db.Close() })
	// Keep all forty concurrent callers while bounding the number of
	// physical sessions in the disposable PostgreSQL cluster.
	db.conn.SetMaxOpenConns(8)
	checkQuotaTestSchema(t, db, schema)
	return db
}

// The fixture creates its own schema and sets search_path on every connection
// in the DSN. Passing the optional deployment schema to New would reintroduce
// public on the migration connection. current_schema() alone cannot catch it.
func checkQuotaTestSchema(t *testing.T, db *DB, schema string) {
	t.Helper()
	if db.Driver() == "sqlite" {
		return
	}
	var current, path string
	var count int
	quotaOK(t, db.conn.QueryRowContext(t.Context(), `SELECT current_schema(), current_setting('search_path'),
		(SELECT count(*) FROM pg_catalog.pg_tables WHERE schemaname=current_schema()
		AND tablename IN ('accounts','api_keys','quota_subject_binding','quota_shadow_window','quota_demand',
		'quota_attempt','quota_attempt_window','quota_subject_state','quota_window_state','quota_reservation',
		'quota_reservation_dimension','quota_settlement'))`).Scan(&current, &path, &count))
	if schema == "" || schema == "public" || current != schema || path != schema || count != 12 {
		t.Fatalf("quota schema missing or not isolated: local tables=%d", count)
	}
}

func TestQuotaShadowStorage(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			before, err := db.SchedulerOutboxHighWatermark(ctx)
			quotaOK(t, err)
			quotaOK(t, db.migrateQuotaShadow(ctx))
			for _, tc := range []struct {
				name string
				run  func(*testing.T, *DB)
			}{
				{"binding", quotaTestBinding},
				{"reconcile", quotaTestReconcile},
				{"calibration", quotaTestCalibration},
				{"races", quotaTestRaces},
				{"usage", quotaTestUsage},
				{"priced_attempt", quotaTestPricedAttempt},
				{"billing", quotaTestBilling},
			} {
				t.Run(tc.name, func(t *testing.T) { tc.run(t, db) })
			}
			quotaOK(t, db.migrateQuotaShadow(ctx))
			after, err := db.SchedulerOutboxHighWatermark(ctx)
			quotaOK(t, err)
			if after != before {
				t.Fatal("shadow observations wrote scheduler outbox")
			}
		})
	}
}

var quotaEpoch = time.Date(2026, 4, 2, 3, 4, 5, 123456789, time.UTC)

func TestQuotaShadowAdvisories(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			now := quotaEpoch.Add(5 * time.Hour)
			age := 10 * time.Minute
			for _, subject := range []string{"both", "reset", "aged", "covered", "unsent", "young"} {
				w := quotaWindowFixture(subject, 1, 40)
				if subject != "both" && subject != "reset" {
					w.ResetAt = now.Add(time.Minute)
				}
				quotaOK(t, db.ReconcileWindow(ctx, w, 0, nil))
				if subject == "reset" {
					continue
				}
				start := now.Add(-age)
				if subject == "young" {
					start = start.Add(time.Nanosecond)
				}
				a := QuotaAttempt{ID: subject, Subject: subject, LogicalID: "same", StartedAt: start}
				windows := []QuotaPending{{Window: w.Window, Generation: w.Generation, EstimatedPP: 0.4}}
				if subject == "both" {
					long := w
					long.Window, long.Period = "long", 7*24*time.Hour
					quotaOK(t, db.ReconcileWindow(ctx, long, 0, nil))
					windows = append(windows, QuotaPending{Window: long.Window, Generation: 1, EstimatedPP: 0.1})
				}
				if subject == "aged" {
					windows[0].EstimatedPP = 0
				}
				quotaOK(t, db.StartQuotaAttempt(ctx, a, windows))
				switch subject {
				case "unsent":
					quotaOK(t, db.FinishQuotaAttempt(ctx, QuotaCompletion{ID: subject, Outcome: "unsent", FinishedAt: now}))
				case "covered":
					w.Version, w.Sequence, w.DedupKey, w.Coverage = 2, 2, "next", "explicit"
					w.ObservedAt, w.ReceivedAt = now, now
					quotaOK(t, db.ReconcileWindow(ctx, w, 1, []string{subject}))
				}
			}
			check := func(at time.Time, want ...QuotaAdvisory) {
				t.Helper()
				got, err := db.QuotaAdvisories(ctx, at, age)
				quotaOK(t, err)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("advisories %#v, want %#v", got, want)
				}
			}
			check(now.Add(-time.Nanosecond))
			aged := QuotaAdvisory{Subject: "aged", WouldPause: true}
			both := QuotaAdvisory{Subject: "both", ProbeDue: true, WouldPause: true}
			check(now, aged, both, QuotaAdvisory{Subject: "reset", ProbeDue: true})
			// Replacing the expired head removes only the due signal. History
			// remains persisted and must not trigger an extra probe later.
			next := quotaWindowFixture("reset", 2, 1)
			next.Generation = 2
			next.ObservedAt, next.ReceivedAt, next.ResetAt = now, now, now.Add(5*time.Hour)
			quotaOK(t, db.ReconcileWindow(ctx, next, 1, nil))
			check(now, aged, both)
			check(now.Add(time.Nanosecond), aged, both, QuotaAdvisory{Subject: "young", WouldPause: true})
			quotaAssertP(t, db, "both", "5h", 0.4, false)
			quotaAssertP(t, db, "both", "long", 0.1, false)
			_, err := db.QuotaAdvisories(ctx, now, 0)
			quotaWant(t, err, ErrQuotaInvalid)
		})
	}
}

func quotaTestBinding(t *testing.T, db *DB) {
	ctx, now := t.Context(), quotaEpoch
	b := QuotaBinding{SourceKey: "source", Source: "personal", Identity: "id", Workspace: "first", RegistrationID: "reg",
		Subject: "one", Basis: "admin", Scope: "subscription", AppScope: "app", Windows: []string{"5h", "long"}, ValidFrom: now}
	quotaOK(t, db.BindQuotaSubject(ctx, b, 0))
	b.Version = 1
	first, err := db.QuotaBindingAt(ctx, b.SourceKey, now)
	quotaOK(t, err)
	if !reflect.DeepEqual(first, b) {
		t.Fatalf("binding mismatch: %#v", first)
	}
	d := QuotaDemand{LogicalID: "one", Task: "code", Model: "requested", Effort: "medium", InputBucket: 2, ArrivedAt: now}
	a := QuotaAttempt{ID: "one", LogicalID: d.LogicalID, Subject: b.Subject, BindingVersion: 1, StartedAt: now}
	quotaOK(t, db.RecordQuotaDemand(ctx, d))
	quotaOK(t, db.RecordQuotaDemand(ctx, QuotaDemand{LogicalID: "one", Model: "wrong", ArrivedAt: now.Add(time.Second)}))
	got, err := db.QuotaDemandByID(ctx, d.LogicalID)
	quotaOK(t, err)
	if got != d {
		t.Fatal("duplicate demand overwritten")
	}
	quotaOK(t, db.StartQuotaAttempt(ctx, a, nil))
	next := b
	next.Version, next.Subject, next.Workspace = 2, "two", "second"
	next.ValidFrom = now.Add(time.Nanosecond)
	next.ValidUntil = now.Add(time.Hour)
	quotaOK(t, db.BindQuotaSubject(ctx, next, 1))
	quotaWant(t, db.BindQuotaSubject(ctx, next, 1), ErrQuotaConflict)
	for _, tc := range []struct {
		at      time.Time
		subject string
	}{{now, "one"}, {next.ValidFrom, "two"}, {next.ValidUntil, ""}, {now.Add(-1), ""}} {
		current, err := db.QuotaBindingAt(ctx, b.SourceKey, tc.at)
		if tc.subject == "" {
			quotaWant(t, err, sql.ErrNoRows)
			continue
		}
		if err != nil || current.Subject != tc.subject {
			t.Fatalf("mapping at %v: %v", tc.at, err)
		}
	}
	c := QuotaCompletion{ID: a.ID, Version: 1, Outcome: "billed", Model: "actual", InputTokens: 80, CachedTokens: 20, OutputTokens: 30, FinishedAt: now.Add(time.Minute)}
	quotaOK(t, db.FinishQuotaAttempt(ctx, c))
	dispatch, result, err := db.QuotaAttemptByID(ctx, a.ID)
	quotaOK(t, err)
	if dispatch != a || !reflect.DeepEqual(result, c) {
		t.Fatal("rebind retargeted a running request")
	}
	quotaOK(t, db.StartQuotaAttempt(ctx, QuotaAttempt{ID: "two", LogicalID: a.LogicalID, Subject: next.Subject, StartedAt: next.ValidFrom}, nil))
}

func quotaWindowFixture(subject string, version int64, used float64) QuotaWindow {
	at := quotaEpoch.Add(time.Duration(version) * time.Minute)
	return QuotaWindow{Subject: subject, Window: "5h", Source: "wham", Generation: 1, Version: version,
		ObservedAt: at, ReceivedAt: at, ResetAt: quotaEpoch.Add(5 * time.Hour), Period: 5 * time.Hour, DedupKey: fmt.Sprint(version), Sequence: version,
		UsedPP: used, Confidence: 1, StableSince: at, Estimator: []byte(`{"test":1}`)}
}

func quotaAssertP(t *testing.T, db *DB, id, window string, p float64, covered bool) {
	t.Helper()
	rows, err := db.QuotaAttemptWindows(t.Context(), id)
	quotaOK(t, err)
	for _, w := range rows {
		if w.Window == window {
			if w.Covered != covered || w.PendingPP != p {
				t.Fatalf("unexpected P %v, covered %v", w.PendingPP, w.Covered)
			}
			return
		}
	}
	t.Fatal("window row missing")
}

func quotaTestReconcile(t *testing.T, db *DB) {
	ctx := t.Context()
	for _, order := range []string{"finish-first", "sample-first"} {
		w := quotaWindowFixture(order, 1, 70)
		quotaOK(t, db.ReconcileWindow(ctx, w, 0, nil))
		a := QuotaAttempt{ID: order, LogicalID: "same-request", Subject: order, Plan: "plus", Model: "requested", StartedAt: w.ObservedAt}
		windows := []QuotaPending{{Window: "5h", Generation: 1, EstimatedPP: 0.5}, {Window: "long", Generation: 1, EstimatedPP: 0.2}}
		quotaOK(t, db.StartQuotaAttempt(ctx, a, windows))
		quotaAssertP(t, db, a.ID, "5h", 0.5, false)
		wrong := a
		wrong.Subject = "other"
		quotaWant(t, db.StartQuotaAttempt(ctx, wrong, windows), ErrQuotaConflict)
		next := quotaWindowFixture(order, 2, 70.7)
		next.Coverage = "explicit"
		next.Profiles = []QuotaProfile{{Class: a.Class(), MeanPP: 0.7, HighPP: 0.8, Confidence: 0.8, Samples: 10, UpdatedAt: next.ObservedAt}}
		c := QuotaCompletion{ID: a.ID, Version: 1, Outcome: "billed", Model: "actual", FinishedAt: next.ObservedAt, CostsPP: map[string]float64{"5h": 0.7}}
		complete := func() { quotaOK(t, db.FinishQuotaAttempt(ctx, c)) }
		observe := func() { quotaOK(t, db.ReconcileWindow(ctx, next, 1, []string{a.ID, a.ID, "unknown"})) }
		if order == "sample-first" {
			observe()
			complete()
		} else {
			complete()
			quotaAssertP(t, db, a.ID, "5h", 0.7, false)
			observe()
		}
		for range 10 {
			observe()
			complete()
			quotaOK(t, db.StartQuotaAttempt(ctx, a, windows))
		}
		c.Version = 2
		c.CostsPP["5h"] = 0.8
		quotaOK(t, db.FinishQuotaAttempt(ctx, c))
		quotaAssertP(t, db, a.ID, "5h", 0, true)
		quotaAssertP(t, db, a.ID, "long", 0.2, false)
		pending, err := db.QuotaPendingFor(ctx, a.Subject, "long")
		if err != nil || len(pending) != 1 || pending[0].Class.Model != "actual" || pending[0].Version != 2 {
			t.Fatal("missing actual model or version", err)
		}
		current, err := db.QuotaWindowState(ctx, a.Subject, "5h")
		if err != nil || current.UsedPP != 70.7 || current.Version != 2 || !reflect.DeepEqual(current.Profiles, next.Profiles) {
			t.Fatal("unexpected head", err)
		}
		quotaWant(t, db.ReconcileWindow(ctx, quotaWindowFixture(order, 3, 69), 2, nil), ErrQuotaConflict)
		early := quotaWindowFixture(order, 3, 0)
		early.Generation++
		early.ResetAt = early.ResetAt.Add(early.Period)
		quotaWant(t, db.ReconcileWindow(ctx, early, 2, nil), ErrQuotaConflict)
		early.ObservedAt, early.ReceivedAt = next.ResetAt, next.ResetAt
		early.ProbeStartedAt = next.ObservedAt
		quotaWant(t, db.ReconcileWindow(ctx, early, 2, nil), ErrQuotaConflict)
		bad := quotaWindowFixture(order, 3, 71)
		bad.Profiles = []QuotaProfile{{HighPP: -1}}
		quotaWant(t, db.ReconcileWindow(ctx, bad, 2, nil), ErrQuotaInvalid)
		var count int
		quotaOK(t, db.conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM quota_window_observation WHERE subject=$1`, order).Scan(&count))
		if count != 2 {
			t.Fatal("observation duplicates or partial commit", count)
		}
		quotaOK(t, db.conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM quota_cost_profile WHERE subject=$1 AND version=2 AND samples=10`, order).Scan(&count))
		if count != 1 {
			t.Fatal("profile not saved with observation")
		}
		// An interrupted attempt must not be cleared by the next generation.
		old := quotaWindowFixture(order, 1, 65)
		old.Period, old.Window, old.ResetAt = 30*24*time.Hour, "long", quotaEpoch.Add(30*24*time.Hour)
		quotaOK(t, db.ReconcileWindow(ctx, old, 0, nil))
		fresh := old
		fresh.Generation, fresh.Version, fresh.UsedPP, fresh.Coverage = 2, 2, 2, "explicit"
		fresh.ObservedAt, fresh.ReceivedAt, fresh.ResetAt = old.ResetAt, old.ResetAt, old.ResetAt.Add(old.Period)
		quotaOK(t, db.ReconcileWindow(ctx, fresh, 1, []string{a.ID}))
		quotaAssertP(t, db, a.ID, "long", 0.2, false)
	}
}

func quotaTestCalibration(t *testing.T, db *DB) {
	ctx := t.Context()
	w := quotaWindowFixture("calibrate", 1, 60)
	quotaOK(t, db.ReconcileWindow(ctx, w, 0, nil))
	pending := []QuotaPending{{Window: "5h", Generation: 1, EstimatedPP: 0.5}}
	for _, id := range []string{"slow", "cancel", "busy"} {
		quotaOK(t, db.StartQuotaAttempt(ctx, QuotaAttempt{ID: id, LogicalID: "L", Subject: w.Subject, StartedAt: quotaEpoch}, pending))
	}
	c := QuotaCompletion{ID: "slow", Outcome: "possible", FinishedAt: w.ObservedAt, Version: 1}
	quotaOK(t, db.FinishQuotaAttempt(ctx, c))
	stop := QuotaCompletion{ID: "cancel", Outcome: "unsent", FinishedAt: w.ObservedAt, Version: 1}
	quotaOK(t, db.FinishQuotaAttempt(ctx, stop))
	quotaAssertP(t, db, "cancel", "5h", 0, false)
	stop.Outcome, stop.Version = "possible", 2
	quotaWant(t, db.FinishQuotaAttempt(ctx, stop), ErrQuotaConflict)
	next := quotaWindowFixture(w.Subject, 2, 60)
	next.StableSince, next.Coverage = w.ObservedAt, "calibrated"
	ids := []string{"slow", "busy"}
	quotaWant(t, db.ReconcileWindow(ctx, next, 1, ids), ErrQuotaConflict)
	quotaAssertP(t, db, "slow", "5h", 0.5, false)
	done := QuotaCompletion{ID: "busy", Outcome: "billed", FinishedAt: w.ObservedAt.Add(1), Version: 1}
	quotaOK(t, db.FinishQuotaAttempt(ctx, done))
	quotaWant(t, db.ReconcileWindow(ctx, next, 1, ids), ErrQuotaConflict)
	next.Coverage = ""
	quotaOK(t, db.ReconcileWindow(ctx, next, 1, nil))
	quotaAssertP(t, db, "slow", "5h", 0.5, false)
	last := quotaWindowFixture(w.Subject, 3, 60)
	last.StableSince, last.Coverage = next.ObservedAt, "calibrated"
	quotaOK(t, db.ReconcileWindow(ctx, last, 2, ids))
	quotaAssertP(t, db, "slow", "5h", 0, true)
	c.Version, c.Outcome = 2, "unsent"
	quotaWant(t, db.FinishQuotaAttempt(ctx, c), ErrQuotaConflict)
}

func quotaTestRaces(t *testing.T, db *DB) {
	ctx := t.Context()
	w := quotaWindowFixture("concurrent", 1, 35)
	quotaOK(t, db.ReconcileWindow(ctx, w, 0, nil))
	a := QuotaAttempt{ID: w.Subject, LogicalID: "r", Subject: w.Subject, StartedAt: w.ObservedAt}
	quotaOK(t, db.StartQuotaAttempt(ctx, a, []QuotaPending{{Window: w.Window, Generation: 1, EstimatedPP: 0.5}}))
	next := quotaWindowFixture(w.Subject, 2, 35.7)
	next.Coverage = "explicit"
	c := QuotaCompletion{ID: a.ID, Outcome: "billed", FinishedAt: next.ObservedAt, Version: 1, CostsPP: map[string]float64{"5h": 0.7}}
	var group sync.WaitGroup
	for range 20 {
		group.Go(func() {
			if err := db.ReconcileWindow(ctx, next, 1, []string{a.ID}); err != nil {
				t.Error(err)
			}
		})
		group.Go(func() {
			if err := db.FinishQuotaAttempt(ctx, c); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	quotaAssertP(t, db, a.ID, "5h", 0, true)
	stale := next
	stale.UsedPP = 40
	quotaWant(t, db.ReconcileWindow(ctx, stale, 1, nil), ErrQuotaConflict)
	// An upstream event that predates a dispatch cannot clear its P, even
	// if an integration accidentally lists its ID among covered attempts.
	late := a
	late.ID, late.StartedAt = "later", next.ObservedAt.Add(time.Hour)
	quotaOK(t, db.StartQuotaAttempt(ctx, late, []QuotaPending{{Window: w.Window, Generation: 1, EstimatedPP: 0.4}}))
	quotaWant(t, db.FinishQuotaAttempt(ctx, QuotaCompletion{ID: late.ID, FinishedAt: next.ObservedAt, Outcome: "unsent"}), ErrQuotaInvalid)
	sample := quotaWindowFixture(w.Subject, 3, 35.7)
	sample.Coverage = "explicit"
	quotaOK(t, db.ReconcileWindow(ctx, sample, 2, []string{late.ID}))
	quotaAssertP(t, db, late.ID, w.Window, 0.4, false)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	quotaWant(t, db.ReconcileWindow(cancelled, stale, 1, nil), context.Canceled)
}

func quotaTestUsage(t *testing.T, db *DB) {
	ctx := t.Context()
	// A real old-format payload: upgrading must not turn its zeros into
	// verified counts, or change its encoding during a same-version replay.
	const legacy = `{"ID":"unknown-usage","Outcome":"possible","Model":"m","Result":"completed","Version":1,"InputTokens":1000,"CachedTokens":0,"OutputTokens":100,"ReasoningTokens":0,"FinishedAt":"2026-04-02T03:05:05.123456789Z","CostsPP":null}`
	a := QuotaAttempt{ID: "unknown-usage", LogicalID: "logical", Subject: "usage", StartedAt: quotaEpoch}
	quotaOK(t, db.StartQuotaAttempt(ctx, a, []QuotaPending{{Window: "5h", Generation: 1, EstimatedPP: .4}}))
	var c QuotaCompletion
	quotaOK(t, json.Unmarshal([]byte(legacy), &c))
	raw, err := json.Marshal(c)
	quotaOK(t, err)
	if string(raw) != legacy || c.Usage != nil {
		t.Fatal("legacy format was rewritten")
	}
	quotaOK(t, db.FinishQuotaAttempt(ctx, c))
	_, old, err := db.QuotaAttemptByID(ctx, a.ID)
	quotaOK(t, err)
	if old.Usage != nil {
		t.Fatal("legacy usage upgraded silently")
	}
	quotaOK(t, db.FinishQuotaAttempt(ctx, old))
	quotaOK(t, db.StartQuotaAttempt(ctx, a, nil))

	c.Version = 2
	c.Usage = &QuotaUsage{Schema: 1, Protocol: "responses", ModelReported: true,
		Input:     QuotaCount{Value: 1000, State: "known", Source: "input_tokens"},
		Cached:    QuotaCount{State: "missing"},
		Output:    QuotaCount{Value: 100, State: "known", Source: "output_tokens"},
		Reasoning: QuotaCount{State: "invalid", Source: "reasoning_tokens"},
		Total:     QuotaCount{State: "conflict", Source: "mixed"}}
	original := *c.Usage
	for _, change := range []func(*QuotaUsage){
		func(u *QuotaUsage) { u.Schema = 2 },
		func(u *QuotaUsage) { u.Protocol = "unknown-protocol" },
		func(u *QuotaUsage) { u.Input.Source = "content" },
		func(u *QuotaUsage) { u.Input.Source = "output_tokens" },
		func(u *QuotaUsage) { u.Output.State = "unrecognized" },
		func(u *QuotaUsage) { u.Cached = QuotaCount{State: "known", Value: -1, Source: "cached_tokens"} },
		func(u *QuotaUsage) { u.Cached = QuotaCount{State: "missing", Value: 1} },
		func(u *QuotaUsage) { u.Input.Value++ },
	} {
		change(c.Usage)
		quotaWant(t, db.FinishQuotaAttempt(ctx, c), ErrQuotaInvalid)
		*c.Usage = original
	}
	var group sync.WaitGroup
	for range 10 {
		group.Go(func() {
			if err := db.FinishQuotaAttempt(ctx, c); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	_, got, err := db.QuotaAttemptByID(ctx, a.ID)
	quotaOK(t, err)
	if !reflect.DeepEqual(got, c) {
		t.Fatal("field status was lost")
	}
	c.Usage.Cached = QuotaCount{State: "known", Source: "cached_tokens"}
	quotaWant(t, db.FinishQuotaAttempt(ctx, c), ErrQuotaConflict)
	quotaAssertP(t, db, a.ID, "5h", .4, false)
	w := quotaWindowFixture(a.Subject, 1, 70)
	w.Coverage = "explicit"
	w.CoverageVersions = map[string]int64{a.ID: 1}
	quotaWant(t, db.ReconcileWindow(ctx, w, 0, []string{a.ID}), ErrQuotaConflict)
	quotaAssertP(t, db, a.ID, "5h", .4, false)
	w.CoverageVersions[a.ID] = 2
	quotaOK(t, db.ReconcileWindow(ctx, w, 0, []string{a.ID}))
	c.Version = 3
	c.CostsPP = map[string]float64{"5h": .7}
	quotaOK(t, db.FinishQuotaAttempt(ctx, c))
	quotaOK(t, db.FinishQuotaAttempt(ctx, got))
	quotaAssertP(t, db, a.ID, "5h", 0, true)
	_, got, err = db.QuotaAttemptByID(ctx, a.ID)
	quotaOK(t, err)
	if !reflect.DeepEqual(got, c) {
		t.Fatal("late correction not preserved")
	}
}

func quotaTestPricedAttempt(t *testing.T, db *DB) {
	ctx := t.Context()
	a := QuotaAttempt{ID: "priced", LogicalID: "priced-logical", Subject: "priced-subject", StartedAt: quotaEpoch, Protocol: "chat", ResourceVersion: 4, RouteVersion: 5,
		Ref: QuotaRef{Source: "provider", Platform: "deepseek", Product: "api", BillingScope: "scope"}}
	quotaOK(t, db.StartQuotaAttempt(ctx, a, nil))
	u := QuotaUsage{Schema: 1, Protocol: "responses", ModelReported: true,
		Input:     QuotaCount{Value: 1000, State: "known", Source: "prompt_tokens"},
		Cached:    QuotaCount{State: "known", Source: "prompt_cache_hit_tokens"},
		Output:    QuotaCount{Value: 100, State: "known", Source: "completion_tokens"},
		Reasoning: QuotaCount{State: "missing"}, Total: QuotaCount{State: "missing"}}
	c := QuotaCompletion{ID: a.ID, Version: 1, Outcome: "billed", InputTokens: 1000, OutputTokens: 100, Model: "m",
		Usage: &u, FinishedAt: quotaEpoch.Add(time.Second)}
	quotaWant(t, db.FinishQuotaAttempt(ctx, c), ErrQuotaInvalid)
	u.Protocol = a.Protocol
	quotaOK(t, db.FinishQuotaAttempt(ctx, c))
	b := QuotaBill{ID: "line", Subject: a.Subject, Platform: a.Ref.Platform, Product: a.Ref.Product, BillingScope: a.Ref.BillingScope,
		Model: c.Model, Unit: "CNY", Scale: 1000000, Amount: 3, PriceVersion: "v1", Tier: "base", RouteVersion: a.RouteVersion,
		InputTokens: c.InputTokens, OutputTokens: c.OutputTokens, OccurredAt: c.FinishedAt, AttemptID: a.ID, CompletionVersion: c.Version, Usage: &u}
	// Reconciliation could have read v1 just before this write.
	c.Version++
	quotaOK(t, db.FinishQuotaAttempt(ctx, c))
	quotaWant(t, db.RecordQuotaBill(ctx, b), ErrQuotaConflict)
	b.CompletionVersion = c.Version
	other := b
	other.Platform = "other"
	quotaWant(t, db.RecordQuotaBill(ctx, other), ErrQuotaConflict)
	// Different provider IDs cannot each price the entire attempt.
	results := make(chan error, 10)
	for i := range cap(results) {
		go func() {
			line := b
			line.ID = fmt.Sprintf("id-%d", i)
			results <- db.RecordQuotaBill(ctx, line)
		}()
	}
	success := 0
	for range cap(results) {
		if err := <-results; err == nil {
			success++
		} else if !errors.Is(err, ErrQuotaConflict) {
			t.Error(err)
		}
	}
	lines, err := db.QuotaBills(ctx, a.Subject, b.Unit)
	quotaOK(t, err)
	if success != 1 || len(lines) != 1 {
		t.Fatalf("writes=%d lines=%d", success, len(lines))
	}
	quotaOK(t, db.RecordQuotaBill(ctx, lines[0]))
	// Upgrade scenario: pre-evidence JSON already had AttemptID.
	old := lines[0]
	old.Usage = nil
	old.CompletionVersion = 0
	raw, err := json.Marshal(old)
	quotaOK(t, err)
	_, err = db.conn.ExecContext(ctx, `UPDATE quota_bill SET details=$1 WHERE subject=$2 AND event_id=$3`, string(raw), a.Subject, old.ID)
	quotaOK(t, err)
	quotaWant(t, db.RecordQuotaBill(ctx, b), ErrQuotaConflict)
	old.External = true
	for _, id := range []string{"external-1", "external-2"} {
		old.ID = id
		quotaOK(t, db.RecordQuotaBill(ctx, old))
		quotaOK(t, db.RecordQuotaBill(ctx, old))
	}
	lines, err = db.QuotaBills(ctx, a.Subject, b.Unit)
	quotaOK(t, err)
	if len(lines) != 3 {
		t.Fatalf("external lines merged: %d", len(lines))
	}
}

func quotaTestBilling(t *testing.T, db *DB) {
	ctx := t.Context()
	rng := rand.New(rand.NewSource(17))
	const subject = "billing"
	for _, tc := range []struct{ platform, unit string }{
		{"codex", "pp"}, {"kilo", "credits"}, {"openai", "USD"}, {"deepseek", "CNY"}, {"bailian", "CNY"}, {"ark", "CNY"},
	} {
		for range 2 {
			for _, i := range rng.Perm(100) {
				b := QuotaBill{ID: fmt.Sprint(i), Subject: subject, Platform: tc.platform, Unit: tc.unit, Scale: 1000000, Amount: int64(i + 1),
					OccurredAt: quotaEpoch.Add(time.Duration(i) * time.Millisecond), InputTokens: 80, CachedTokens: 10, OutputTokens: 4,
					Model: "m", Tier: "low", PriceVersion: "p1", RouteVersion: 1}
				if tc.unit == "credits" {
					b.Batch = fmt.Sprint(i % 2)
					b.External = i%2 == 1
					b.ExpiresAt = quotaEpoch.Add(time.Hour)
				}
				quotaOK(t, db.RecordQuotaBill(ctx, b))
			}
		}
	}
	totals, err := db.QuotaBillTotals(ctx, subject)
	quotaOK(t, err)
	amounts := map[string]int64{}
	for _, total := range totals {
		if total.Scale != 1000000 {
			t.Fatal("unexpected fixed-point scale")
		}
		amounts[total.Unit] += total.Amount
		if total.Unit == "credits" && (total.External != (total.Batch == "1") || total.Batch == "") {
			t.Fatal("wallet batches mixed")
		}
	}
	expected := map[string]int64{"pp": 5050, "credits": 5050, "USD": 5050, "CNY": 15150}
	if len(totals) != 5 || !reflect.DeepEqual(amounts, expected) {
		t.Fatalf("totals %#v", totals)
	}
	lines, err := db.QuotaBills(ctx, subject, "credits")
	if err != nil || len(lines) != 100 || lines[0].ID != "0" || lines[99].ID != "99" || lines[99].ExpiresAt.IsZero() {
		t.Fatal("wallet events not ordered", err)
	}
	invalid := lines[0]
	invalid.Amount++
	quotaWant(t, db.RecordQuotaBill(ctx, invalid), ErrQuotaConflict)
	invalid.Unit = "other"
	quotaWant(t, db.RecordQuotaBill(ctx, invalid), ErrQuotaInvalid)
	valid := lines[0]
	valid.Subject = "overflow"
	valid.Amount = math.MaxInt64
	quotaOK(t, db.RecordQuotaBill(ctx, valid))
	valid.ID = "second"
	quotaOK(t, db.RecordQuotaBill(ctx, valid))
	_, err = db.QuotaBillTotals(ctx, valid.Subject)
	quotaWant(t, err, ErrQuotaInvalid)

	zero := int64(0)
	balance := QuotaBalance{Subject: subject, Unit: "credits", Batch: "0", Source: "provider", Scale: 1000000,
		Balance: &zero, At: quotaEpoch, ExpiresAt: quotaEpoch.Add(time.Hour)}
	unknown := balance
	unknown.At, unknown.Balance = quotaEpoch.Add(2*time.Minute), nil
	manual := balance
	manual.At, manual.Source = quotaEpoch.Add(time.Minute), "manual"
	for _, b := range []QuotaBalance{unknown, balance, manual, manual} {
		quotaOK(t, db.RecordQuotaBalance(ctx, b))
	}
	for _, want := range []QuotaBalance{balance, manual, unknown} {
		got, err := db.QuotaBalanceAt(ctx, subject, want.Unit, want.Batch, want.At)
		quotaOK(t, err)
		if !reflect.DeepEqual(got, want) || got.LiveAt(want.At, time.Minute) != (want.Balance != nil && want.Source == "provider") ||
			got.LiveAt(want.ExpiresAt, 2*time.Hour) {
			t.Fatal("balance trust or expiry incorrect")
		}
	}
}

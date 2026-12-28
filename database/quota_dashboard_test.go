package database

import (
	"encoding/json"
	"testing"
	"time"
)

func TestQuotaDashboardPostgresEmptyHeapIndexes(t *testing.T) {
	db := quotaTestDB(t, "postgres")
	for _, populated := range []bool{false, true} {
		ctx := t.Context()
		tx, err := db.conn.BeginTx(ctx, nil)
		quotaOK(t, err)
		defer tx.Rollback()
		_, err = tx.ExecContext(ctx, `CREATE TEMP TABLE usage_logs (
			account_id BIGINT, credential_generation BIGINT, created_at TIMESTAMPTZ,
			request_id TEXT, upstream_request_id TEXT) ON COMMIT DROP`)
		quotaOK(t, err)
		want := len(usageLogsDeferredIndexes)
		if populated {
			_, err = tx.ExecContext(ctx, "INSERT INTO pg_temp.usage_logs(account_id) VALUES (1)")
			quotaOK(t, err)
			want = 0
		}
		for range 2 {
			_, err = tx.ExecContext(ctx, usageLogsEmptyHeapIndexes())
			quotaOK(t, err)
			var got int
			quotaOK(t, tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_index
				WHERE indrelid='pg_temp.usage_logs'::regclass AND indisvalid`).Scan(&got))
			if got != want {
				t.Fatalf("populated=%t synchronous indexes=%d, want %d", populated, got, want)
			}
		}
		quotaOK(t, tx.Rollback())
	}
}

func TestQuotaDashboardGenerationAndIdentity(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			now := time.Now().UTC().Add(-time.Second)
			ref := QuotaRef{Source: "legacy", Platform: "codex", Identity: "self", Workspace: "team", AccountID: 5}
			b := QuotaBinding{SourceKey: "legacy-5", Source: ref.Source, Identity: ref.Identity, Workspace: ref.Workspace, Subject: "subscription", Windows: []string{"5h"}, ValidFrom: now.Add(-time.Hour)}
			quotaOK(t, db.BindQuotaSubject(ctx, b, 0))
			w := QuotaWindow{Subject: b.Subject, Window: "5h", Generation: 2, Version: 2, ObservedAt: now, ResetAt: now.Add(time.Hour)}
			raw, err := json.Marshal(w)
			quotaOK(t, err)
			_, err = db.conn.ExecContext(ctx, `INSERT INTO quota_shadow_window(subject,window_name,generation,version,snapshot) VALUES($1,'5h',2,2,$2)`, b.Subject, string(raw))
			quotaOK(t, err)
			for i, id := range []string{"old", "current"} {
				a := QuotaAttempt{ID: id, LogicalID: id, Subject: b.Subject, Ref: ref, StartedAt: now.Add(time.Duration(i-1) * time.Minute)}
				quotaOK(t, db.StartQuotaAttempt(ctx, a, []QuotaPending{{Window: "5h", EstimatedPP: float64(i + 1), Generation: int64(i + 1)}}))
			}
			rows, _, err := db.QuotaLiveRows(ctx, map[string]QuotaRef{b.SourceKey: ref}, 0)
			quotaOK(t, err)
			live := rows[5]
			if len(rows) != 1 || live.ShadowPending["5h"] != 2 || !live.Oldest.Equal(now) {
				t.Fatal("pending read mixed generations", live.ShadowPending, live.Oldest)
			}
			ref.Workspace = "other"
			rows, _, err = db.QuotaLiveRows(ctx, map[string]QuotaRef{b.SourceKey: ref}, 0)
			quotaOK(t, err)
			if len(rows) != 0 {
				t.Fatal("workspace mismatch exposed another identity")
			}
			pending, err := db.QuotaPendingFor(ctx, b.Subject, "5h")
			quotaOK(t, err)
			if len(pending) != 2 {
				t.Fatal("read modified pending ledger")
			}
		})
	}
}

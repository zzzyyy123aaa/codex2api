package database

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestSchedulerOutbox_TriggersOnQuotaAndEpochChange 覆盖 Spec §10.1 #33 的三组场景，
// SQLite 与 Postgres 各自执行一条触发器测试（PG 未配置隔离 DSN 时跳过）。
func TestSchedulerOutbox_TriggersOnQuotaAndEpochChange(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			dsn := filepath.Join(t.TempDir(), "outbox.db")
			if driver == "postgres" {
				dsn = os.Getenv("CODEX2API_TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("requires isolated CODEX2API_TEST_POSTGRES_DSN")
				}
			}
			db, err := New(driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx := context.Background()

			insert := func(name, creds string) int64 {
				t.Helper()
				var id int64
				if err := db.conn.QueryRowContext(ctx,
					`INSERT INTO accounts (name, platform, type, credentials, status, enabled, locked, credential_generation)
					 VALUES ($1, 'antigravity', 'oauth', $2, 'active', TRUE, FALSE, 1) RETURNING id`,
					name, creds).Scan(&id); err != nil {
					t.Fatalf("insert account failed: %v", err)
				}
				return id
			}
			// PostgreSQL 触发器写 lower(TG_OP)，SQLite 写过去式。只检查
			// INSERT 之后的事件，不能把建号通知误当作调度状态更新。
			wantUpdate := "updated"
			if driver == "postgres" {
				wantUpdate = "update"
			}
			baseline := func() int64 {
				watermark, err := db.SchedulerOutboxHighWatermark(ctx)
				if err != nil {
					t.Fatalf("read watermark failed: %v", err)
				}
				return watermark
			}
			accountEventsAfter := func(watermark int64) map[int64]string {
				events, err := db.ListSchedulerOutboxEventsAfter(ctx, watermark, 100)
				if err != nil {
					t.Fatalf("list events failed: %v", err)
				}
				out := map[int64]string{}
				for _, e := range events {
					if e.EntityType == SchedulerEntityAccount {
						out[e.EntityID] = e.EventType
					}
				}
				return out
			}

			// 场景 1：仅 antigravity_quota 变化。
			quotaID := insert("ag-quota", `{"upstream_type":"antigravity","antigravity_quota":"{}","antigravity_quota_epoch":1}`)
			base1 := baseline()
			if _, err := db.conn.ExecContext(ctx, `UPDATE accounts SET credentials = $1 WHERE id = $2`,
				`{"upstream_type":"antigravity","antigravity_quota":"{\"schema_version\":2}","antigravity_quota_epoch":1}`, quotaID); err != nil {
				t.Fatalf("update quota failed: %v", err)
			}
			if ev := accountEventsAfter(base1); ev[quotaID] != wantUpdate {
				t.Fatalf("expected outbox event on antigravity_quota change, got %v", ev)
			}

			// 场景 2：仅 credential_generation 变化而 token 未变（验证 AFTER UPDATE OF 列清单）。
			genID := insert("ag-gen", `{"upstream_type":"antigravity","antigravity_quota":"{}","antigravity_quota_epoch":1}`)
			base2 := baseline()
			if _, err := db.conn.ExecContext(ctx, `UPDATE accounts SET credential_generation = credential_generation + 1 WHERE id = $1`, genID); err != nil {
				t.Fatalf("bump generation failed: %v", err)
			}
			if ev := accountEventsAfter(base2); ev[genID] != wantUpdate {
				t.Fatalf("expected outbox event on credential_generation change, got %v", ev)
			}

			// 场景 3：仅 quota_epoch 变化而 quota 内容等价重写（clear 场景）。
			epochID := insert("ag-epoch", `{"upstream_type":"antigravity","antigravity_quota":"{}","antigravity_quota_epoch":1}`)
			base3 := baseline()
			if _, err := db.conn.ExecContext(ctx, `UPDATE accounts SET credentials = $1 WHERE id = $2`,
				`{"upstream_type":"antigravity","antigravity_quota":"{}","antigravity_quota_epoch":2}`, epochID); err != nil {
				t.Fatalf("bump epoch failed: %v", err)
			}
			if ev := accountEventsAfter(base3); ev[epochID] != wantUpdate {
				t.Fatalf("expected outbox event on antigravity_quota_epoch change, got %v", ev)
			}
		})
	}
}

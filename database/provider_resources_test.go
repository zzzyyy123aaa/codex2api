package database

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProviderResourceMigrations(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			dsn := filepath.Join(t.TempDir(), "providers.db")
			if driver == "postgres" {
				dsn = os.Getenv("CODEX2API_TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("requires isolated PostgreSQL")
				}
			}
			db, err := New(driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			seed := fmt.Sprint(time.Now().UnixNano())
			legacy, err := db.InsertOpenAIResponsesAccount(ctx, "legacy", map[string]interface{}{"api_key": "legacy-test", "base_url": "https://example.invalid", "upstream_type": "openai_responses"}, "")
			if err != nil {
				t.Fatal(err)
			}
			key, err := db.InsertAPIKey(ctx, "provider-test", "test-"+seed)
			if err != nil {
				t.Fatal(err)
			}
			// Simulate an older schema only inside the private per-test SQLite file.
			if driver == "sqlite" {
				for _, table := range []string{"provider_models", "provider_resources", "provider_routes"} {
					if _, err = db.conn.ExecContext(ctx, "DROP TABLE "+table); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err = db.migrateProviders(ctx); err != nil {
				t.Fatal(err)
			}
			start, err := db.SchedulerOutboxHighWatermark(ctx)
			if err != nil {
				t.Fatal(err)
			}
			p := ProviderResource{Platform: "openai", Product: "api", BillingScope: "billing", Region: "global", Protocol: "responses", Enabled: true, Models: []ProviderModel{{Model: "mini", Stream: true}}}
			p, err = db.SaveProviderResource(ctx, p, "test-credential-one")
			if err != nil {
				t.Fatal(err)
			}
			if p.Version != 1 || p.AccountID == legacy {
				t.Fatal("initial revision")
			}
			r := ProviderRoute{KeyID: key, Alias: "provider/openai/mini", Enabled: true, Mode: "manual", Targets: []ProviderTarget{{AccountID: p.AccountID, Model: "mini", Product: p.Product, Region: p.Region, Version: 1, PaidLimitMinor: 25, Currency: "USD"}}}
			r, err = db.SaveProviderRoute(ctx, r)
			if err != nil {
				t.Fatal(err)
			}
			if err = db.migrateProviders(ctx); err != nil {
				t.Fatal(err)
			}
			rows, err := db.ProviderRoutes(ctx, key, r.Alias)
			if err != nil || len(rows) != 1 || rows[0].Version != 1 || rows[0].Targets[0] != r.Targets[0] {
				t.Fatalf("reload: %v", err)
			}
			events, err := db.ListSchedulerOutboxEventsAfter(ctx, start, 100)
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, e := range events {
				if strings.HasPrefix(e.EntityType, "provider_") {
					n++
				}
			}
			if n != 2 {
				t.Fatalf("outbox: %d", n)
			}
			if err = db.CheckProviderRevision(ctx, key, r.Alias, r.Version, r.Targets[0], 1); err != nil {
				t.Fatal("consistent snapshot", err)
			}
			for _, mutate := range []func(*ProviderTarget){
				func(target *ProviderTarget) { target.Model = "other" },
				func(target *ProviderTarget) { target.PaidLimitMinor++ },
				func(target *ProviderTarget) { target.AllowPaidFallback = true },
				func(target *ProviderTarget) { target.AllowCrossPlatformFallback = true },
			} {
				bad := r.Targets[0]
				mutate(&bad)
				if db.CheckProviderRevision(ctx, key, r.Alias, r.Version, bad, 1) == nil {
					t.Error("snapshot accepted a target outside the authorized route")
				}
			}
			wallet, err := db.SaveProviderResource(ctx, ProviderResource{Platform: "kilo", Product: "pass", BillingScope: "personal/wallet", Region: "global", Protocol: "chat", Enabled: true, EntitlementVerified: true, Models: p.Models}, "test-initial")
			if err != nil {
				t.Fatal(err)
			}
			patchWallet := map[string]any{"api_key": "test-new"}
			if err := db.UpdateAccountSchedulerMetadata(ctx, wallet.AccountID, OptionalNullInt64{}, OptionalNullInt64{}, OptionalBool{}, OptionalInt64Slice{}, OptionalStringSlice{}, OptionalInt64Slice{}, OptionalString{}, patchWallet); !errors.Is(err, ErrProviderConflict) {
				t.Errorf("scheduler metadata bypassed wallet rotation: %v", err)
			}
			if _, err := db.BatchUpdateAccountMetadata(ctx, []int64{legacy, wallet.AccountID}, BatchAccountMetadataUpdate{CredentialUpdates: patchWallet}); !errors.Is(err, ErrProviderConflict) {
				t.Errorf("batch metadata bypassed wallet rotation: %v", err)
			}
			// Mixed batches roll back completely. Existing relays still accept
			// their own scheduler metadata through both legacy APIs.
			if err := db.UpdateAccountSchedulerMetadata(ctx, legacy, OptionalNullInt64{}, OptionalNullInt64{}, OptionalBool{}, OptionalInt64Slice{}, OptionalStringSlice{}, OptionalInt64Slice{}, OptionalString{}, map[string]any{"scheduler_priority": 2}); err != nil {
				t.Fatal("legacy metadata", err)
			}
			if _, err := db.BatchUpdateAccountMetadata(ctx, []int64{legacy}, BatchAccountMetadataUpdate{CredentialUpdates: map[string]any{"dispatch_count_limit": 5}}); err != nil {
				t.Fatal("legacy batch metadata", err)
			}
			if _, err := db.BatchUpdateAccountMetadata(ctx, []int64{wallet.AccountID}, BatchAccountMetadataUpdate{AllowedAPIKeyIDs: OptionalInt64Slice{Set: true, Values: []int64{key}}}); err != nil {
				t.Fatal("ACL update blocked", err)
			}
			walletRow, err := db.GetAccountByID(ctx, wallet.AccountID)
			if err != nil || walletRow.GetCredential("api_key") != "test-initial" || len(walletRow.GetCredentialInt64Slice("allowed_api_key_ids")) != 1 {
				t.Error("wallet key or ACL changed unexpectedly", err)
			}
			if err := db.CheckProviderRevision(ctx, key, r.Alias, r.Version, ProviderTarget{AccountID: wallet.AccountID, Version: wallet.Version, Region: wallet.Region, Product: wallet.Product, Model: "mini"}, 1); err == nil {
				t.Error("snapshot accepted an account belonging to another route")
			}
			for _, label := range []string{"test-credential-one", "test-" + seed} {
				bad := r
				bad.Mode = "auto"
				bad.Alias = "provider/auto/" + label
				bad.Version = 0
				if _, err = db.SaveProviderRoute(ctx, bad); !errors.Is(err, ErrProviderLabel) {
					t.Fatal("alias leak", err)
				}
			}
			leak := p
			leak.Models = []ProviderModel{{Model: "test-credential-one"}}
			if _, err = db.SaveProviderResource(ctx, leak, ""); !errors.Is(err, ErrProviderLabel) {
				t.Fatal("catalog leak", err)
			}
			patch := map[string]any{"api_key": "test-changed"}
			if err = db.UpdateCredentials(ctx, p.AccountID, patch); err == nil {
				t.Fatal("unversioned credential write")
			}
			if _, _, err = db.UpdateAccountCredentialsCAS(ctx, p.AccountID, 1, patch); err == nil {
				t.Fatal("foreign credential CAS")
			}
			if err = db.UpdateOAuthAccountCredentials(ctx, p.AccountID, patch, ""); err == nil {
				t.Fatal("converted to OAuth")
			}
			if err = db.UpdateOpenAIResponsesAccount(ctx, p.AccountID, "other", patch, ""); err == nil {
				t.Fatal("converted to relay")
			}
			foreign := p
			foreign.Version = 0
			foreign.AccountID = legacy
			foreign.Platform = "codex"
			if _, err = db.SaveProviderResource(ctx, foreign, ""); !errors.Is(err, ErrProviderConflict) {
				t.Fatal("relay accepted as Codex", err)
			}
			// Duplicate model fails after the resource and credential writes.
			dup := p
			dup.Models = append(dup.Models, p.Models[0])
			if _, err = db.SaveProviderResource(ctx, dup, "test-rollback"); err == nil {
				t.Fatal("duplicate model allowed")
			}
			before, err := db.GetAccountByID(ctx, p.AccountID)
			if err != nil || before.GetCredential("api_key") != "test-credential-one" {
				t.Fatal("credential rollback", err)
			}
			p2, err := db.SaveProviderResource(ctx, p, "test-credential-two")
			if err != nil {
				t.Fatal(err)
			}
			if err = db.CheckProviderRevision(ctx, key, r.Alias, r.Version, r.Targets[0], before.CredentialGeneration); err == nil {
				t.Fatal("stale send fence")
			}
			if _, err = db.SaveProviderResource(ctx, p, "stale"); !errors.Is(err, ErrProviderConflict) {
				t.Fatal("resource CAS", err)
			}
			if _, err = db.SaveProviderRoute(ctx, r); !errors.Is(err, ErrProviderConflict) {
				t.Fatal("stale target", err)
			}
			after, err := db.GetAccountByID(ctx, p.AccountID)
			if err != nil || after.CredentialGeneration != before.CredentialGeneration+1 || after.GetCredential("api_key") != "test-credential-two" {
				t.Fatal("rotation", err)
			}
			snapshot, err := db.ProviderResource(ctx, p.AccountID)
			if err != nil || snapshot.Version != 2 || p2.Version != 2 || len(snapshot.Models) != 1 {
				t.Fatal("model revision", err)
			}
			r.Enabled = false
			if _, err = db.SaveProviderRoute(ctx, r); err != nil {
				t.Fatal(err)
			}
			if _, err = db.SaveProviderRoute(ctx, r); !errors.Is(err, ErrProviderConflict) {
				t.Fatal("route CAS", err)
			}
			old, err := db.GetAccountByID(ctx, legacy)
			if err != nil || old.GetCredential("api_key") != "legacy-test" || old.GetCredential("scheduler_priority") != "2" || old.GetCredential("dispatch_count_limit") != "5" {
				t.Fatal("legacy read", err)
			}
			if _, err = db.ProviderResource(ctx, legacy); err == nil {
				t.Fatal("legacy automatically enrolled")
			}
		})
	}
}

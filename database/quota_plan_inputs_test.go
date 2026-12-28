package database

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

func quotaPlanTestStamp(t *testing.T, db *DB) string {
	t.Helper()
	got, err := db.QuotaPlanStamp(t.Context())
	quotaOK(t, err)
	if digest, err := hex.DecodeString(got); err != nil || len(digest) != sha256.Size {
		t.Fatal("invalid stamp")
	}
	return got
}

func TestQuotaPlanModelUsage(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			db := quotaTestDB(t, driver)
			now := quotaEpoch
			db.quotaBudgetClock = func() time.Time { return now }
			b, r := quotaFormalFixture(t, db, now, "model-usage", false)
			b.Windows[2].Target = 40
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
			rules := []APIKeyModelRequestLimit{
				{ID: "specific", Model: r.Attempt.Model, MaxRequests: 3, Timezone: "UTC"},
				{ID: "family", Model: "gpt-*", MaxRequests: 5, Timezone: "Asia/Shanghai"},
				{ID: "other", Model: "another", MaxRequests: 8},
			}
			key, err := db.InsertAPIKeyWithOptions(ctx, APIKeyInput{Name: "test", Key: "synthetic-" + uuid.NewString(), Limits: APIKeyLimits{ModelRequestLimits: rules}})
			quotaOK(t, err)
			r.KeyID = key
			reserve := func(logical string) QuotaPermit {
				t.Helper()
				r.Attempt.ID, r.Attempt.LogicalID = uuid.NewString(), logical
				p, err := db.ReserveQuota(ctx, r)
				quotaOK(t, err)
				return p
			}
			check := func(id int64, at time.Time, used ...int64) []APIKeyModelRequestUsage {
				t.Helper()
				got, err := db.QuotaPlanModelUsage(ctx, id, rules, at)
				quotaOK(t, err)
				if len(got) != len(used) {
					t.Fatalf("wrong number of rules: %d", len(got))
				}
				for i, n := range used {
					if got[i].RuleID != rules[i].ID || got[i].Used != n || got[i].Remaining != rules[i].MaxRequests-n {
						t.Fatalf("rule %d got %+v, want %d used", i, got[i], n)
					}
				}
				return got
			}
			a, bis := reserve("first"), reserve("first")
			check(key, now, 1, 1, 0)
			quotaOK(t, db.BeginQuotaSend(ctx, a))
			check(key, now, 1, 1, 0)
			quotaOK(t, db.AbortQuotaUnsent(ctx, bis))
			second, third := reserve("second"), reserve("third")
			got := check(key, now, 3, 3, 0)
			check(key+1, now, 0, 0, 0)
			// Monday in Shanghai arrives before Monday in UTC. Counters
			// and holds must both leave the corresponding week, independently.
			check(key, got[1].ResetAt, 3, 0, 0)
			check(key, got[0].ResetAt, 0, 0, 0)
			committed, err := db.GetAPIKeyModelRequestUsage(ctx, key, rules, now)
			quotaOK(t, err)
			if committed[0].Used != 1 || committed[1].Used != 1 {
				t.Fatal("planning changed the live counters")
			}
			quotaOK(t, db.AbortQuotaUnsent(ctx, second))
			check(key, now, 2, 2, 0)
			_, err = db.conn.ExecContext(ctx, `UPDATE api_key_model_request_counters SET used_requests=$1 WHERE api_key_id=$2 AND rule_id=$3`, int64(math.MaxInt64), key, rules[0].ID)
			quotaOK(t, err)
			_, err = db.QuotaPlanModelUsage(ctx, key, rules, now)
			quotaWant(t, err, ErrQuotaPlanInvalid)
			quotaOK(t, db.AbortQuotaUnsent(ctx, third))
			quotaOK(t, db.AbortQuotaUnsent(ctx, a))
			rules[0].ID = ""
			_, err = db.QuotaPlanModelUsage(ctx, key, rules, now)
			quotaWant(t, err, ErrQuotaPlanInvalid)
		})
	}
}

func TestQuotaPlanStamp(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			db := quotaTestDB(t, driver)
			peer := quotaFormalPeer(t, db, driver)
			now := quotaEpoch
			db.quotaBudgetClock = func() time.Time { return now }
			peer.quotaBudgetClock = db.quotaBudgetClock
			prev := quotaPlanTestStamp(t, db)
			check := func(changed bool) {
				t.Helper()
				next := quotaPlanTestStamp(t, peer)
				if next != quotaPlanTestStamp(t, db) || (next != prev) != changed {
					t.Fatalf("stamp changed=%v, expected %v", next != prev, changed)
				}
				prev = next
			}
			b, r := quotaFormalFixture(t, db, now, "subscription", true)
			check(true)
			_, err := db.conn.ExecContext(ctx, `INSERT INTO account_model_cooldowns(account_id,model,reset_at) VALUES ($1,$2,$3)`, r.Attempt.Ref.AccountID, r.Attempt.Model, db.timeArg(now.Add(time.Minute)))
			quotaOK(t, err)
			check(true)
			_, err = db.conn.ExecContext(ctx, `DELETE FROM account_model_cooldowns WHERE account_id=$1`, r.Attempt.Ref.AccountID)
			quotaOK(t, err)
			check(true)
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
			check(true)
			permit, err := db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			check(false)
			quotaOK(t, db.BeginQuotaSend(ctx, permit))
			quotaOK(t, db.AbortQuotaUnsent(ctx, permit))
			check(false)
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 1))
			check(true)
			binding, err := db.QuotaBindingAt(ctx, r.SourceKey, now)
			quotaOK(t, err)
			binding.Version++
			binding.ValidFrom = now
			binding.ValidUntil = now.Add(time.Minute)
			quotaOK(t, db.BindQuotaSubject(ctx, binding, 1))
			check(true)
			now = now.Add(time.Second)
			check(false)
			now = binding.ValidUntil
			check(true)
			key, err := db.InsertAPIKey(ctx, "sample", "sample-"+uuid.NewString())
			quotaOK(t, err)
			check(true)
			_, err = db.conn.ExecContext(ctx, `UPDATE api_keys SET quota_used=quota_used+1 WHERE id=$1`, key)
			quotaOK(t, err)
			check(false)
			quotaOK(t, db.UpdateAPIKeyLimits(ctx, key, APIKeyLimits{ModelAllow: []string{"demo"}}))
			check(true)
			res, err := db.SaveProviderResource(ctx, ProviderResource{Platform: "openai", Product: "api", Region: "global", Protocol: "responses", BillingScope: "test-project", Enabled: true, Models: []ProviderModel{{Model: "demo"}}}, "synthetic-provider")
			quotaOK(t, err)
			check(true)
			account, err := db.QuotaPlanAccount(ctx, res.AccountID)
			quotaOK(t, err)
			if account.Type != ProviderAccountType || account.GetCredential("api_key") != "" || account.Name != "" {
				t.Fatal("provider data escaped projection")
			}
			target := ProviderTarget{AccountID: res.AccountID, Model: "demo", Version: res.Version, Region: res.Region, Product: res.Product, PaidLimitMinor: 100, Currency: "USD"}
			route, err := db.SaveProviderRoute(ctx, ProviderRoute{KeyID: key, Mode: "manual", Alias: "provider/openai/demo", Enabled: true, Targets: []ProviderTarget{target}})
			quotaOK(t, err)
			check(true)
			route.Enabled = false
			_, err = db.SaveProviderRoute(ctx, route)
			quotaOK(t, err)
			check(true)
			_, err = db.conn.ExecContext(ctx, `UPDATE quota_window_state SET generation='next' WHERE scope='shared:project-a' AND current_window=TRUE`)
			quotaOK(t, err)
			check(true)
		})
	}
}

func TestQuotaPlanAccount(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			now := quotaEpoch
			db.quotaBudgetClock = func() time.Time { return now }
			expires := now.Add(time.Minute)
			id, err := db.InsertAccountWithCredentials(ctx, "private", map[string]any{
				"access_token": "synthetic-access", "refresh_token": "synthetic-refresh", "account_id": "demo",
				"expires_at": expires.Format(time.RFC3339Nano), "allowed_api_key_ids": []int64{7}, "models": []string{"gpt-demo"}, "plan_type": "plus",
			}, "")
			quotaOK(t, err)
			a, err := db.QuotaPlanAccount(ctx, id)
			quotaOK(t, err)
			if !a.Enabled || a.CredentialGeneration != 1 || a.Name != "" || a.GetCredential("quota_identity") != admissionDigest("legacy", "demo") ||
				a.GetCredential("quota_workspace") != admissionDigest("workspace", "demo") || a.GetCredential("plan_type") != "plus" ||
				!slices.Equal(a.GetCredentialInt64Slice("allowed_api_key_ids"), []int64{7}) || !slices.Equal(a.GetCredentialStringSlice("models"), []string{"gpt-demo"}) {
				t.Fatal("missing or invalid plan projection")
			}
			for _, s := range []string{"access_token", "refresh_token", "account_id", "custom_headers", "api_key"} {
				if _, ok := a.Credentials[s]; ok {
					t.Fatal("projected a secret or account identity")
				}
			}
			before := quotaPlanTestStamp(t, db)
			quotaOK(t, db.UpdateCredentials(ctx, id, map[string]any{"scheduler_priority": 2}))
			changed := quotaPlanTestStamp(t, db)
			if before == changed {
				t.Fatal("scheduler priority change missed")
			}
			before = changed
			quotaOK(t, db.UpdateCredentials(ctx, id, map[string]any{"custom_headers": map[string]string{"ChAtGPT-ACCOUNT-id": "workspace"}}))
			a, err = db.QuotaPlanAccount(ctx, id)
			quotaOK(t, err)
			if before == quotaPlanTestStamp(t, db) || a.GetCredential("quota_workspace") != admissionDigest("workspace", "workspace") {
				t.Fatal("unversioned workspace change missed")
			}
			now = expires
			_, err = db.QuotaPlanAccount(ctx, id)
			quotaWant(t, err, sql.ErrNoRows)
			now = quotaEpoch
			for _, secret := range []string{"invalid key", "enc:unavailable"} {
				resource, err := db.SaveProviderResource(ctx, ProviderResource{
					Platform: "openai", Product: "api", Region: "global", Protocol: "responses", BillingScope: "sample",
					Enabled: true, Models: []ProviderModel{{Model: "sample"}},
				}, secret)
				quotaOK(t, err)
				_, err = db.QuotaPlanAccount(ctx, resource.AccountID)
				quotaWant(t, err, sql.ErrNoRows)
			}
			for _, q := range []struct {
				sql  string
				args []any
			}{
				{`UPDATE accounts SET cooldown_until=$2 WHERE id=$1`, []any{id, expires}},
				{`UPDATE accounts SET cooldown_until=NULL,enabled=FALSE WHERE id=$1`, []any{id}},
				{`UPDATE accounts SET enabled=TRUE,status='error' WHERE id=$1`, []any{id}},
				{`UPDATE accounts SET status='active',credentials='{}' WHERE id=$1`, []any{id}},
			} {
				_, err = db.conn.ExecContext(ctx, q.sql, q.args...)
				quotaOK(t, err)
				_, err = db.QuotaPlanAccount(ctx, id)
				quotaWant(t, err, sql.ErrNoRows)
			}
		})
	}
}

func TestQuotaPlanPersonal(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			db := quotaTestDB(t, driver)
			now := quotaEpoch.Truncate(time.Millisecond)
			db.quotaBudgetClock = func() time.Time { return now }
			v, err := NewPersonalVault(ctx, db, "demo", "sandbox", uuid.New().URN(), personalTestKeys())
			quotaOK(t, err)
			v.now = db.quotaBudgetClock
			newRegistration := func(name string) PersonalSession {
				g := personalTestGrant(name)
				g.ExpiresAt = now.Add(time.Hour)
				s := personalTestImport(t, v, g)
				quotaOK(t, db.BindQuotaSubject(ctx, QuotaBinding{SourceKey: admissionDigest("personal", s.RegistrationID),
					Source: "personal", RegistrationID: s.RegistrationID, Subject: "subscription", Windows: []string{"long"}, ValidFrom: now}, 0))
				return s
			}
			a, b := newRegistration("a"), newRegistration("b")
			check := func(s *PersonalSession) {
				t.Helper()
				got, err := db.QuotaPlanPersonal(ctx)
				quotaOK(t, err)
				mapped, err := db.QuotaPlanPersonalBindings(ctx)
				quotaOK(t, err)
				if s == nil {
					if len(got) != 0 || len(mapped) != 0 {
						t.Fatal("unexpected personal capacity")
					}
					return
				}
				digest := sha256.Sum256([]byte(s.RegistrationID))
				key := "personal:" + hex.EncodeToString(digest[:])
				if !reflect.DeepEqual(got, map[string]time.Time{key: s.ExpiresAt}) {
					t.Fatal("wrong selection or expiration")
				}
				binding := mapped[key]
				if len(mapped) != 1 || binding.RegistrationID != "" || binding.Subject != "subscription" || binding.Version != 1 ||
					!binding.ValidUntil.Equal(s.ExpiresAt) || !slices.Equal(binding.Windows, []string{"long"}) {
					t.Fatal("invalid or leaking personal projection")
				}
			}
			check(nil)
			quotaOK(t, v.SelectRegistration(ctx, a.RegistrationID, a.Version, a.SelectionVersion))
			check(&a)
			first := quotaPlanTestStamp(t, db)
			quotaOK(t, v.SelectRegistration(ctx, b.RegistrationID, b.Version, 1))
			check(&b)
			quotaOK(t, v.SelectRegistration(ctx, a.RegistrationID, a.Version, 2))
			check(&a)
			if first == quotaPlanTestStamp(t, db) {
				t.Fatal("A-B-A switch did not change stamp")
			}
			active := quotaPlanTestStamp(t, db)
			for _, scope := range []string{"resource.invoke", "chatgpt.tokens.use.direct", "resource.invoke chatgpt.tokens.use.direct.extra"} {
				_, err = db.conn.ExecContext(ctx, `UPDATE personal_oauth_sessions SET scope=$1 WHERE registration_id=$2`, scope, a.RegistrationID)
				quotaOK(t, err)
				check(nil)
			}
			_, err = db.conn.ExecContext(ctx, `UPDATE personal_oauth_sessions SET scope=$1 WHERE registration_id=$2`, a.Scope, a.RegistrationID)
			quotaOK(t, err)
			check(&a)
			now = a.ExpiresAt
			check(nil)
			if active == quotaPlanTestStamp(t, db) {
				t.Fatal("expired session did not change stamp")
			}
			now = now.Add(-time.Minute)
			lease, err := v.BeginSelectedPersonalRefresh(ctx, a.RegistrationID, a.Generation, 3)
			quotaOK(t, err)
			check(nil)
			if active == quotaPlanTestStamp(t, db) {
				t.Fatal("refresh did not change stamp")
			}
			_, err = v.FinishPersonalRefresh(ctx, lease, PersonalGrant{}, PersonalUnknown)
			quotaOK(t, err)
			check(nil)
		})
	}
}

package database

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestQuotaFormalAuthorization(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			now := time.Now().UTC()
			db.quotaBudgetClock = func() time.Time { return now }
			ctx := t.Context()
			b, r := quotaFormalFixture(t, db, now, "fences", false)
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
			r.Pauses = map[string]int64{"5h": 19}
			_, err := db.ReserveQuota(ctx, r)
			quotaWant(t, err, ErrBudgetDenied)
			r.Pauses["5h"] = 20
			p, err := db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			if quotaFormalState(t, db, b.Subject, 1, 10, 1).Windows[0].Pause != 0 {
				t.Fatal("local threshold changed global policy")
			}
			now = now.Add(time.Millisecond)
			next := b.Windows[0]
			next.Last = now
			next.Used++
			quotaOK(t, db.ObserveQuotaWindow(ctx, b.Subject, next, nil))
			quotaWant(t, db.BeginQuotaSend(ctx, p), ErrBudgetDenied)
			quotaOK(t, db.AbortQuotaUnsent(ctx, p))
			r.Pauses = nil
			r.Attempt.ID = uuid.NewString()
			p, err = db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 1))
			quotaWant(t, db.BeginQuotaSend(ctx, p), ErrQuotaConflict)
			quotaOK(t, db.AbortQuotaUnsent(ctx, p))
			r.Attempt.ID, r.PolicyVersion = uuid.NewString(), 2
			p, err = db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			binding, err := db.QuotaBindingAt(ctx, r.SourceKey, now)
			quotaOK(t, err)
			binding.Version++
			binding.ValidFrom = now
			quotaOK(t, db.BindQuotaSubject(ctx, binding, binding.Version-1))
			quotaWant(t, db.BeginQuotaSend(ctx, p), ErrQuotaConflict)
			quotaOK(t, db.AbortQuotaUnsent(ctx, p))
			r.Attempt.ID, r.Attempt.BindingVersion = uuid.NewString(), binding.Version
			r.KeyID, err = db.InsertAPIKey(ctx, "test", "t-"+uuid.NewString())
			quotaOK(t, err)
			p, err = db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			_, err = db.conn.ExecContext(ctx, `UPDATE api_keys SET name='changed' WHERE id=$1`, r.KeyID)
			quotaOK(t, err)
			quotaWant(t, db.BeginQuotaSend(ctx, p), ErrQuotaConflict)
			quotaOK(t, db.AbortQuotaUnsent(ctx, p))
			quotaFormalState(t, db, b.Subject, 0, 0, 0)
			peer := quotaFormalPeer(t, db, driver)
			peer.quotaBudgetClock = db.quotaBudgetClock
			t.Run("personal", func(t *testing.T) { testQuotaFormalPersonal(t, db, peer, now) })
			t.Run("paid", func(t *testing.T) { testQuotaFormalPaid(t, db, peer, now, r.KeyID) })
		})
	}
}

func testQuotaFormalPersonal(t *testing.T, db, peer *DB, now time.Time) {
	ctx := t.Context()
	v, err := NewPersonalVault(ctx, db, "self", "sandbox", uuid.New().URN(), personalTestKeys())
	quotaOK(t, err)
	s := personalTestImport(t, v, personalTestGrant("formal"))
	quotaOK(t, v.SelectRegistration(ctx, s.RegistrationID, s.Version, s.SelectionVersion))
	s, err = v.Session(ctx, s.RegistrationID)
	quotaOK(t, err)
	b, r := quotaFormalFixture(t, db, now, "personal-subscription", false)
	b.Windows[0].Target, b.Windows[1].Target = 20, 20
	r.Attempt.Ref = QuotaRef{Source: "personal", Platform: "codex", Product: "chatgpt_direct", RegistrationID: s.RegistrationID, CredentialGeneration: s.Generation}
	r.PersonalOwner, r.PersonalVersion, r.SelectionVersion = s.Owner, s.Version, s.SelectionVersion
	r.PersonalHost = s.HostID
	r.SourceKey = admissionDigest("personal", s.RegistrationID)
	quotaOK(t, db.BindQuotaSubject(ctx, QuotaBinding{SourceKey: r.SourceKey, Source: "personal", RegistrationID: s.RegistrationID,
		Subject: b.Subject, Windows: []string{"5h", "long"}, ValidFrom: now.Add(-time.Minute)}, 0))
	quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
	other := r
	other.PersonalHost = uuid.NewString()
	_, err = db.ReserveQuota(ctx, other)
	quotaWant(t, err, ErrQuotaConflict)
	other = r
	other.KeyID = 1
	_, err = db.ReserveQuota(ctx, other)
	quotaWant(t, err, ErrQuotaConflict)
	last := quotaFormalWinner(t, db, peer, r)
	quotaFormalState(t, peer, b.Subject, 1, 10, 1)
	quotaOK(t, peer.BeginQuotaSend(ctx, last))
	quotaOK(t, db.AbortQuotaUnsent(ctx, last))
	p, err := db.ReserveQuota(ctx, r)
	quotaOK(t, err)
	quotaOK(t, v.DisableRegistration(ctx, s.RegistrationID, s.Version))
	quotaWant(t, db.BeginQuotaSend(ctx, p), ErrQuotaConflict)
	quotaOK(t, db.AbortQuotaUnsent(ctx, p))
	quotaFormalState(t, db, b.Subject, 0, 0, 0)
}

func testQuotaFormalPaid(t *testing.T, db, peer *DB, now time.Time, key int64) {
	ctx := t.Context()
	res, err := db.SaveProviderResource(ctx, ProviderResource{Platform: "openai", Product: "api", Region: "global", Protocol: "responses", BillingScope: "test-project", Enabled: true, Models: []ProviderModel{{Model: "demo"}}}, "test-key")
	quotaOK(t, err)
	target := ProviderTarget{AccountID: res.AccountID, Model: "demo", Version: res.Version, Region: res.Region, Product: res.Product, PaidLimitMinor: 100, Currency: "USD"}
	route, err := db.SaveProviderRoute(ctx, ProviderRoute{KeyID: key, Mode: "manual", Alias: "provider/openai/demo", Enabled: true, Targets: []ProviderTarget{target}})
	quotaOK(t, err)
	rules := []APIKeyModelRequestLimit{
		{ID: "alias", Model: route.Alias, MaxRequests: 1},
		{ID: "effective", Model: target.Model, MaxRequests: 10},
		{ID: "both", Model: "*demo", MaxRequests: 10},
	}
	quotaOK(t, db.UpdateAPIKeyLimits(ctx, key, APIKeyLimits{ModelRequestLimits: rules}))
	ref := QuotaRef{Source: "provider", Platform: res.Platform, Product: res.Product, BillingScope: res.BillingScope, AccountID: res.AccountID, CredentialGeneration: 1}
	source := admissionDigest("provider", ref.Platform, strconv.FormatInt(ref.AccountID, 10))
	subject := admissionDigest("project", ref.Platform, ref.Product, ref.BillingScope)
	quotaOK(t, db.BindQuotaSubject(ctx, QuotaBinding{SourceKey: source, Source: "provider", Subject: subject, Basis: "catalog", Scope: "project", ValidFrom: now.Add(-time.Hour)}, 0))
	b := QuotaBudget{Subject: subject, Limits: BudgetLimits{Safe: 2}}
	r := QuotaReservation{Attempt: QuotaAttempt{Ref: ref, ID: uuid.NewString(), LogicalID: uuid.NewString(), Model: target.Model, Subject: subject,
		RouteVersion: route.Version, ResourceVersion: res.Version, BindingVersion: 1}, Alias: route.Alias, KeyID: key, SourceKey: source, Target: target,
		PolicyVersion: 1, Costs: map[string]int64{}, Generations: map[string]string{}}
	for _, dim := range []string{"spend:USD:day", "spend:USD:month", "tpm", "concurrency:project"} {
		w := BudgetWindow{Generation: "now", HardOnly: true, Dimension: dim, Target: 20, Reset: now.Add(time.Hour), FreshUntil: now.Add(time.Minute)}
		r.Generations[dim] = w.Generation
		r.Costs[dim] = 20
		if dim == "concurrency:project" {
			w.Target = 1
			r.Costs[dim] = 1
		}
		b.Windows = append(b.Windows, w)
	}
	quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
	_, err = db.ReserveQuota(ctx, r)
	quotaWant(t, err, ErrBudgetDenied)
	r.PriceVersion = "verified"
	r.MaxChargeMinor = 20
	r.PriceUntil = now.Add(3 * time.Second)
	// Both route modes compete for the final monetary, token and activity
	// units. The automatic route gets an independent revision and grant.
	auto := r
	auto.Target.AllowPaidFallback = true
	autoRoute, err := db.SaveProviderRoute(ctx, ProviderRoute{KeyID: key, Mode: "auto", Alias: "provider/openai/auto-demo", Enabled: true, Targets: []ProviderTarget{auto.Target}})
	quotaOK(t, err)
	auto.Alias, auto.Attempt.RouteVersion = autoRoute.Alias, autoRoute.Version
	winner := quotaFormalWinner(t, db, peer, auto)
	quotaOK(t, peer.BeginQuotaSend(ctx, winner))
	quotaOK(t, db.AbortQuotaUnsent(ctx, winner))
	p := quotaFormalWinner(t, db, peer, r)
	winning, _, err := db.QuotaReservationByID(ctx, p.AttemptID)
	quotaOK(t, err)
	r.Attempt.LogicalID = winning.Attempt.LogicalID
	if !p.ExpiresAt.Equal(r.PriceUntil) {
		t.Fatal("price expiry not applied")
	}
	var held int
	quotaOK(t, db.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM quota_weekly_hold WHERE attempt_id=$1", p.AttemptID).Scan(&held))
	if held != len(rules) {
		t.Fatalf("weekly holds: got %d want %d", held, len(rules))
	}
	quotaOK(t, db.BeginQuotaSend(ctx, p))
	quotaOK(t, db.SettleQuota(ctx, p, "charge-unknown", nil))
	usage, err := db.GetAPIKeyModelRequestUsage(ctx, key, rules, now)
	quotaOK(t, err)
	for _, rule := range usage {
		want := int64(1)
		if rule.RuleID != "alias" {
			want++
		} // the automatic route also matched
		if rule.Used != want {
			t.Fatalf("weekly rule %s charged %d", rule.RuleID, rule.Used)
		}
	}
	// Increase the limit without erasing pending risk. The next logical
	// request must now be denied by the alias rule alone.
	for i, w := range b.Windows {
		if w.Dimension != "concurrency:project" {
			b.Windows[i].Target = 40
		}
	}
	quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 1))
	r.PolicyVersion = 2
	other := r
	other.Attempt.ID, other.Attempt.LogicalID = uuid.NewString(), uuid.NewString()
	_, err = db.ReserveQuota(ctx, other)
	var full *APIKeyModelRequestExhaustion
	if !errors.As(err, &full) || full.RuleID != "alias" {
		t.Fatalf("weekly alias bypass: %v", err)
	}
	status, err := db.QuotaBudget(ctx, subject)
	quotaOK(t, err)
	for _, w := range status.Windows {
		if w.Dimension == "concurrency:project" && w.Pending != 0 || w.Dimension != "concurrency:project" && w.Pending != 20 {
			t.Fatalf("%s retained %d", w.Dimension, w.Pending)
		}
	}
	r.Attempt.ID = uuid.NewString()
	p, err = db.ReserveQuota(ctx, r)
	quotaOK(t, err)
	route.Enabled = false
	_, err = db.SaveProviderRoute(ctx, route)
	quotaOK(t, err)
	if err = db.BeginQuotaSend(ctx, p); !errors.Is(err, ErrQuotaConflict) {
		t.Fatalf("revocation failed: %v", err)
	}
	quotaOK(t, db.AbortQuotaUnsent(ctx, p))
}

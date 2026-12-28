package proxy

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
)

func TestQuotaQuoteEffectiveSubscriptionModel(t *testing.T) {
	const spark = "gpt-5.3-codex-spark"
	q := newQuotaE2E(t, 10)
	ctx := t.Context()
	ledger := newQuotaLedger(q.h.store, ctx)
	a := database.QuotaAttempt{Ref: auth.QuotaAccountRef(q.a), Model: spark}
	if _, _, err := ledger.quote(ctx, a); !errors.Is(err, auth.ErrQuotaUnmapped) {
		t.Fatalf("unconfirmed Spark family: %v", err)
	}
	b, err := auth.AdmissionBinding(ctx, q.h.db, a.Ref, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	b.Windows = append(b.Windows, auth.QuotaSpark)
	b.ValidFrom = time.Now()
	b.Version++
	if err = q.h.db.BindQuotaSubject(ctx, b, b.Version-1); err != nil {
		t.Fatal(err)
	}
	budget, err := q.h.db.QuotaBudget(ctx, b.Subject)
	if err != nil {
		t.Fatal(err)
	}
	extra := budget.Windows[0]
	extra.Dimension, extra.Generation = auth.QuotaSpark, "separate"
	budget.Windows = append(budget.Windows, extra)
	if err = q.h.db.ConfigureQuotaBudget(ctx, budget, budget.PolicyVersion); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		alias, model string
		dims         []string
	}{
		{"ordinary", spark, []string{auth.QuotaSpark}},
		{spark, "gpt-5.5", []string{auth.QuotaShort, auth.QuotaLong}},
	} {
		// A downstream alias is never evidence of the chargeable model.
		details := quotaWireDetails{admissionTarget: admissionTarget{alias: tc.alias}}
		a.Model = tc.model
		result, preview, err := ledger.quote(context.WithValue(ctx, quotaDetailsKey{}, details), a)
		if err != nil || !preview.Ready || len(result.r.Costs) != len(tc.dims) || len(result.r.Generations) != len(tc.dims) {
			t.Fatalf("incorrect quote on %s: %s %v", tc.model, preview.Reason, err)
		}
		for _, d := range tc.dims {
			if result.r.Costs[d] <= 0 || result.r.Generations[d] == "" {
				t.Fatalf("missing %s charge on %s", d, tc.model)
			}
		}
	}
}

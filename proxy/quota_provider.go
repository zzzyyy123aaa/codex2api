package proxy

import (
	"context"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
)

// Hold the exact encoded provider quote before taking either sandbox slot.
// Re-authorization and final wire checks still run after acquisition.
func reserveProvider(ctx context.Context, q providerRequest, c auth.ProviderCandidate, d auth.ProviderDecision, body []byte) (auth.SelectionOptions, error) {
	var opts auth.SelectionOptions
	demand := quotaDemandFrom(ctx)
	if demand == nil || demand.flow == nil {
		return opts, nil
	}
	f := demand.flow
	f.release()
	if !time.Now().Before(f.deadline) {
		return opts, context.DeadlineExceeded
	}
	payload, err := providerPayload(body, q.chat, c.Resource, d.Target.Model)
	if err != nil {
		return opts, err
	}
	c.Account.Mu().RLock()
	w := CaptureQuotaWireLocked(ctx, c.Account)
	c.Account.Mu().RUnlock()
	w.ref.CredentialGeneration = c.Generation
	if d.Platform == "codex" {
		w.ref = auth.QuotaCredentialRef(c.CodexStamp)
	} else {
		w.ref.Source = "provider"
		w.ref.Platform = d.Platform
		w.ref.Product = c.Resource.Product
		w.ref.BillingScope = c.Resource.BillingScope
	}
	w.routeVersion, w.resourceVersion = d.Version, c.Resource.Version
	w.protocol = c.Resource.Protocol
	if w.protocol == "codex" {
		w.protocol = "responses"
	}
	a := w.attemptFields("provider_sim", payload)
	info := quotaWireDetails{admissionTarget{target: d.Target, alias: q.alias}, payload, a}
	ctx = context.WithValue(ctx, quotaDetailsKey{}, info)
	view := database.BudgetPreview{Ready: true, Weight: 1, Concurrency: 1}
	if ledger, ok := f.ctl.(*quotaLedger); ok {
		if ledger.key != q.keyID {
			return opts, auth.ErrProviderDenied
		}
		quote, v, e := ledger.quote(ctx, a)
		if e != nil {
			return opts, quotaDenial(e)
		}
		view = v
		if !view.Ready {
			demand.budgetDecision("rejected", v.Reason, "provider", v.Next, a, quote.r.PolicyVersion, quote.r.ClusterVersion, v.Dimension)
			return opts, auth.ErrProviderBudget
		}
	}
	abort, err := demand.hold(ctx, a)
	if err != nil {
		return opts, quotaDenial(err)
	}
	opts.Model = a.Model
	opts.Quota = &auth.QuotaSelection{Context: ctx,
		Preview: func(context.Context, *auth.Account) (database.BudgetPreview, error) { return view, nil },
		Reserve: func(context.Context, *auth.Account) (func(), error) { return abort, nil },
	}
	return opts, nil
}

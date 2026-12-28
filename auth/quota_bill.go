package auth

import (
	"context"
	"time"

	"github.com/codex2api/database"
)

// RecordPricedAttempt is for a trusted reconciler after billing confirmation.
// It never trusts a request-supplied subject, account, usage or model. Replaying
// the provider's immutable event ID is idempotent. This is not a gateway debit.
func (o *QuotaObserver) RecordPricedAttempt(ctx context.Context, attemptID, eventID, batch string, expiresAt time.Time, price QuotaPrice) error {
	if o == nil || o.db == nil || !providerLabel(eventID) || (batch != "" && !providerLabel(batch)) {
		return ErrQuotaPrice
	}
	a, c, err := o.db.QuotaAttemptByID(ctx, attemptID)
	if err != nil {
		return err
	}
	if a.Ref.Source != "provider" || a.Subject == "" || c.Outcome != "billed" || c.FinishedAt.IsZero() ||
		c.Usage == nil || !c.Usage.ModelReported || c.Model == "" || (a.Protocol != "" && a.Protocol != c.Usage.Protocol) {
		return ErrQuotaPrice
	}
	verified := o.VerifiedCacheAlias(a, c.Model, c.Usage.Cached.Source)
	b, err := priceQuotaBill(database.QuotaBill{ID: eventID, AttemptID: a.ID, Subject: a.Subject, Platform: a.Ref.Platform, Product: a.Ref.Product,
		BillingScope: a.Ref.BillingScope, RouteVersion: a.RouteVersion, Model: c.Model, InputTokens: c.InputTokens, CachedTokens: c.CachedTokens,
		Usage: c.Usage, CompletionVersion: c.Version,
		OutputTokens: c.OutputTokens, OccurredAt: c.FinishedAt, Batch: batch, ExpiresAt: expiresAt}, price, verified)
	if err != nil {
		return err
	}
	return o.db.RecordQuotaBill(ctx, b)
}

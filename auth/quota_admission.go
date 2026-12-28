package auth

import (
	"context"
	"math"
	"strconv"
	"time"

	"github.com/codex2api/database"
)

// QuotaLedger remains available even when diagnostic workers are stopped.
func (s *Store) QuotaLedger() *database.DB {
	if s == nil {
		return nil
	}
	return s.db
}

// AdmissionBinding is a pure lookup. Preview cannot create a catalog mapping
// or infer a subscription from a login, key or registration.
func AdmissionBinding(ctx context.Context, db *database.DB, r database.QuotaRef, at time.Time) (database.QuotaBinding, error) {
	k := quotaSourceKey(r)
	if db == nil || k == "" {
		return database.QuotaBinding{}, ErrQuotaUnmapped
	}
	b, err := db.QuotaBindingAt(ctx, k, at)
	if err != nil {
		return database.QuotaBinding{}, err
	}
	if b.Subject == "" || b.Source != r.Source || b.RegistrationID != r.RegistrationID || b.Identity != r.Identity ||
		((r.Source == "legacy" || r.Workspace != "") && b.Workspace != r.Workspace) {
		return database.QuotaBinding{}, ErrQuotaUnmapped
	}
	if r.Source == "provider" {
		want, e := ResolveQuotaSubject(r, QuotaEvidence{})
		if e != nil || want.Subject != b.Subject {
			return database.QuotaBinding{}, ErrQuotaUnmapped
		}
	}
	return b, nil
}

// ObserveQuotaProbe is independent of the diagnostic queue. Only a trusted
// dated WHAM probe for the active identity can refresh an existing window.
// A percentage snapshot alone is never evidence of covered attempt IDs.
func (s *Store) ObserveQuotaProbe(ctx context.Context, sample QuotaSample) error {
	at := sample.ProbeStartedAt
	if !s.QuotaPaced() || at.IsZero() || sample.Source != "wham" || !sample.valid() ||
		sample.Ref.Source != "legacy" || sample.Ref.Platform != "codex" || sample.Ref.CredentialGeneration <= 0 ||
		sample.ReceivedAt.Sub(at) >= 5*time.Minute {
		return ErrQuotaUnmapped
	}
	b, err := AdmissionBinding(ctx, s.db, sample.Ref, at)
	if err != nil {
		return err
	}
	budget, err := s.db.QuotaBudget(ctx, b.Subject)
	if err != nil {
		return err
	}
	current, err := AdmissionBinding(ctx, s.db, sample.Ref, time.Now())
	if err != nil {
		return err
	}
	a := s.FindByID(sample.Ref.AccountID)
	if b.Subject != current.Subject || b.Version != current.Version || a == nil || QuotaAccountRef(a) != sample.Ref {
		return database.ErrQuotaConflict
	}
	for _, w := range budget.ForBinding(b).Windows {
		if w.Dimension != sample.Window || w.HardOnly {
			continue
		}
		reset := !at.Before(w.Reset)
		if reset {
			w.Generation = "wham-" + strconv.FormatInt(sample.ResetAt.Unix(), 10)
			w.Reset = sample.ResetAt
		} else if sample.ResetAt.Sub(w.Reset).Abs() > quotaResetTolerance {
			return database.ErrQuotaConflict
		}
		w.Last, w.FreshUntil = at, at.Add(5*time.Minute)
		if w.FreshUntil.After(w.Reset) {
			w.FreshUntil = w.Reset
		}
		w.Used = int64(math.Ceil(sample.UsedPP * float64(database.BudgetPP)))
		err = s.db.ObserveQuotaWindow(ctx, b.Subject, w, nil)
		if err == nil && reset {
			s.InvalidateQuotaPlan("reset")
		}
		return err
	}
	return ErrQuotaUnmapped
}

// StartQuotaRecovery uses bounded sweeps. Lost active writes are isolated,
// never refunded on the strength of a timed-out lease.
func (s *Store) StartQuotaRecovery(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for {
			if s.QuotaPaced() && ctx.Err() == nil {
				run, cancel := context.WithTimeout(ctx, 3*time.Second)
				if err := s.db.RecoverQuota(run, 100); err != nil && ctx.Err() == nil {
					s.RecordQuotaDecision(QuotaDecision{Action: "rejected", Reason: "ledger_unavailable", Stage: "recovery"})
				}
				cancel()
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return done
}

package admin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
)

type quotaWindowView struct {
	Dimension       string   `json:"dimension"`
	Source          string   `json:"source"`
	ThresholdSource string   `json:"threshold_source"`
	Used            *float64 `json:"used"`
	Pending         *float64 `json:"pending"`
	Remaining       *float64 `json:"remaining"`
	Credit          *float64 `json:"credit"`
	Cost            *float64 `json:"cost"`
	Target          *float64 `json:"target"`
	Fast            *float64 `json:"fast"`
	Slow            *float64 `json:"slow"`
	Pace            *float64 `json:"pace"`
	Age             *int64   `json:"age_sec"`
	Reset           *string  `json:"reset"`
	Hit             *string  `json:"hit"`
	Early           *int64   `json:"early_minutes"`
	Residual        *float64 `json:"last_observed_residual"`
	Stale           bool     `json:"stale"`
	ValidUntil      *string  `json:"valid_until"`
}
type quotaLiveView struct {
	At         time.Time         `json:"as_of"`
	Version    int64             `json:"version"`
	Subject    string            `json:"subject,omitempty"`
	Reason     string            `json:"reason"`
	Bottleneck string            `json:"bottleneck"`
	Next       *string           `json:"next"`
	Weight     *float64          `json:"weight"`
	Limit      *int              `json:"concurrency"`
	Oldest     *int64            `json:"pending_age_sec"`
	Windows    []quotaWindowView `json:"windows"`
}

func quotaNumber(n float64) *float64 {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return nil
	}
	return &n
}
func quotaPP(n int64) *float64 { return quotaNumber(float64(n) / float64(auth.BudgetPP)) }
func quotaAge(now, at time.Time) *int64 {
	if at.IsZero() || now.Before(at) {
		return nil
	}
	a := int64(now.Sub(at) / time.Second)
	return &a
}

func quotaView(row database.QuotaLiveRow, u auth.AccountLiveUsageSnapshot, p database.QuotaPolicy, now time.Time, safe int) quotaLiveView {
	v := quotaLiveView{At: now, Version: p.Version, Reason: "budget_unknown", Windows: []quotaWindowView{}, Oldest: quotaAge(now, row.Oldest)}
	if row.Binding.Subject == "" {
		return v
	}
	v.Subject = row.Binding.Subject
	b := row.Budget
	b.Windows = slices.Clone(row.Budget.Windows)
	costs := map[string]int64{}
	for i, w := range b.Windows {
		w = p.LimitWindow(w, row.Observed[w.Dimension])
		fraction, source := u.Threshold5h, u.Threshold5hSource
		if w.Dimension == auth.QuotaLong {
			fraction, source = u.Threshold7d, u.Threshold7dSource
		}
		if (w.Dimension == auth.QuotaShort || w.Dimension == auth.QuotaLong) && fraction > 0 && source != "disabled" {
			pause := int64(min(1, fraction) * float64(100*auth.BudgetPP))
			if w.Pause == 0 || pause < w.Pause {
				w.Pause = pause
			}
		}
		b.Windows[i] = w
		costs[w.Dimension] = w.Standard
	}
	for _, dim := range row.Binding.Windows {
		if dim != "5h" && dim != "long" && dim != "spark" {
			continue
		}
		x := quotaWindowView{Dimension: dim, Source: "unknown", Stale: true, ThresholdSource: "none"}
		if dim == "5h" {
			x.ThresholdSource = u.Threshold5hSource
		} else if dim == "long" {
			x.ThresholdSource = u.Threshold7dSource
		}
		sample, known := row.Shadow[dim]
		var reset time.Time
		if known {
			x.Source = "shadow"
			x.Age = quotaAge(now, sample.ObservedAt)
			reset = sample.ResetAt
			x.Used = quotaNumber(sample.UsedPP)
			x.Pending = quotaNumber(row.ShadowPending[dim])
			until := sample.ObservedAt.Add(time.Duration(p.SampleTTLSeconds) * time.Second)
			if reset.Before(until) {
				until = reset
			}
			x.ValidUntil = optionalLiveTime(until)
			x.Stale = x.Age == nil || !now.Before(until)
		}
		for i, w := range b.Windows {
			if w.Dimension != dim {
				continue
			}
			x.Source = "ledger"
			reset = w.Reset
			x.Age = quotaAge(now, row.Observed[dim])
			until := w.FreshUntil
			if reset.Before(until) {
				until = reset
			}
			x.ValidUntil = optionalLiveTime(until)
			x.Stale = x.Age == nil || now.Before(w.Last) || !now.Before(w.FreshUntil) || !now.Before(w.Reset)
			if !x.Stale {
				w = auth.AdvanceWindow(w, now)
				// Reuse the result in Preview on the private clone.
				b.Windows[i] = w
			}
			target := w.Target
			for _, limit := range []int64{w.Pause, w.Limit} {
				if limit > 0 {
					target = min(target, limit)
				}
			}
			x.Used = quotaPP(w.Used)
			x.Pending = quotaPP(w.Pending)
			x.Target = quotaPP(target)
			if w.Standard > 0 {
				x.Cost = quotaPP(w.Standard)
			}
			if !x.Stale {
				x.Credit = quotaPP(w.Balance)
				x.Remaining = quotaPP(w.Remaining())
				x.Pace = quotaNumber(math.Max(0, *x.Remaining/reset.Sub(now).Hours()-float64(w.External)/float64(auth.BudgetPP)))
			}
			if last, ok := row.Previous[dim]; ok && last.Observed.Before(last.Reset) && last.Reset.Sub(last.Observed) <= time.Duration(p.SampleTTLSeconds)*time.Second {
				x.Residual = quotaNumber(math.Max(0, 100-last.Used))
			}
		}
		x.Reset = optionalLiveTime(reset)
		var est auth.QuotaEstimator
		if known && !x.Stale && sample.ResetAt.Equal(reset) && !sample.ObservedAt.After(now) &&
			now.Before(sample.ObservedAt.Add(time.Duration(p.SampleTTLSeconds)*time.Second)) &&
			json.Unmarshal(sample.Estimator, &est) == nil && est.HasRate && est.Generation == sample.Generation &&
			(est.Through.IsZero() || (!est.Through.After(now) && now.Sub(est.Through) < time.Duration(p.SampleTTLSeconds)*time.Second)) {
			x.Fast = quotaNumber(est.FastRate)
			x.Slow = quotaNumber(est.SlowRate)
			if x.Remaining != nil && x.Fast != nil {
				at := now
				if *x.Remaining > 0 {
					if *x.Fast > 0 && *x.Remaining / *x.Fast <= reset.Sub(now).Hours() {
						at = now.Add(time.Duration(*x.Remaining / *x.Fast * float64(time.Hour)))
					} else {
						at = time.Time{}
					}
				}
				if !at.IsZero() {
					x.Hit = optionalLiveTime(at)
					early := int64(reset.Sub(at) / time.Minute)
					x.Early = &early
				}
			}
		}
		v.Windows = append(v.Windows, x)
	}
	if !p.AllowsSubject(v.Subject) {
		v.Reason = "outside_scope"
		return v
	}
	if len(b.Windows) == 0 {
		return v
	}
	if safe <= 0 {
		v.Reason = "unavailable"
		return v
	}
	b.Limits.Safe = min(b.Limits.Safe, safe)
	result := auth.Preview(b.Windows, costs, b.Limits, now)
	v.Reason = quotaReason(result.Reason)
	v.Bottleneck = quotaDimension(result.Dimension)
	if result.Ready {
		v.Reason = "ready"
		v.Next = optionalLiveTime(now)
	} else {
		v.Next = optionalLiveTime(result.Next)
	}
	if result.Concurrency > 0 {
		v.Limit = &result.Concurrency
	}
	if result.Weight > 0 {
		v.Weight = quotaNumber(result.Weight)
	}
	if v.Reason == "credit_wait" && v.Bottleneck == "5h" {
		v.Reason = "short_credit"
	}
	if v.Reason == "budget_exhausted" && v.Bottleneck == "long" {
		v.Reason = "long_budget"
	}
	return v
}

// A page includes status-only rows and resources without budget mappings.
// Sharing by the mapped source keys alone would mix different visible pages.
type quotaPageIdentity struct {
	Ref   database.QuotaRef
	Usage bool
}

type quotaPage struct {
	accounts map[int64]*auth.Account
	data     []byte
}

func quotaPageKey(rows map[int64]quotaPageIdentity, version int64) string {
	// All fields are bounded scalars. JSON sorts the map keys.
	raw, _ := json.Marshal(struct {
		Version int64
		Rows    map[int64]quotaPageIdentity
	}{version, rows})
	sum := sha256.Sum256(raw)
	return string(sum[:])
}

func (h *Handler) quotaPageCurrent(accounts map[int64]*auth.Account, rows map[int64]quotaPageIdentity, version int64) bool {
	for id, row := range rows {
		a := accounts[id]
		if a == nil || a != h.store.FindByID(id) || auth.QuotaAccountRef(a) != row.Ref {
			return false
		}
	}
	return h.store.QuotaPolicyVersion() == version
}

// The leader owns its live map and serializes the projection once. No Gin
// context or response writer crosses the request boundary. Results are never
// cached. Individual readers can detach without cancelling the shared query.
func (h *Handler) readQuotaPage(ctx context.Context, live map[int64]accountLiveItem, snaps map[int64]auth.AccountLiveUsageSnapshot, accounts map[int64]*auth.Account) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := h.store.QuotaPolicy()
	identities := make(map[int64]quotaPageIdentity, len(accounts))
	for id, a := range accounts {
		if u, ok := snaps[id]; ok {
			identities[id] = quotaPageIdentity{Ref: u.QuotaRef, Usage: true}
		} else {
			identities[id] = quotaPageIdentity{Ref: auth.QuotaAccountRef(a)}
		}
	}
	result := h.quotaPageReads.DoChan(quotaPageKey(identities, p.Version), func() (any, error) {
		run, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		refs := make(map[string]database.QuotaRef, len(snaps))
		for _, u := range snaps {
			if key := u.LiveSourceKey(); key != "" {
				refs[key] = u.QuotaRef
			}
		}
		rows, at, err := h.db.QuotaLiveRows(run, refs, p.Version)
		if err != nil {
			return nil, err
		}
		for id, snap := range snaps {
			view := quotaView(rows[id], snap, p, at, h.store.QuotaSafeLimit(accounts[id]))
			item := live[id]
			item.Quota = &view
			live[id] = item
		}
		data, err := json.Marshal(map[string]any{
			"accounts":                    live,
			"session_slot_buffer_enabled": h.store.SessionSlotBufferEnabled(),
		})
		if err != nil {
			return nil, err
		}
		return quotaPage{accounts, data}, run.Err()
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-result:
		if r.Err != nil {
			return nil, r.Err
		}
		page := r.Val.(quotaPage)
		// Even an identically numbered replacement must not receive the
		// previous account's live state. Check the leader's pointers against
		// this caller's identities and the current store on every delivery.
		if !maps.Equal(page.accounts, accounts) || !h.quotaPageCurrent(page.accounts, identities, p.Version) {
			return nil, database.ErrQuotaPolicyVersion
		}
		return page.data, ctx.Err()
	}
}

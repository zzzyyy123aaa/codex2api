package auth

import (
	"context"
	"slices"
	"sync/atomic"
	"time"

	"github.com/codex2api/database"
)

// Re-read only the head after optional analytics. A GET may not trigger
// recomputation or take a planner lease.
func (s *Store) QuotaDashboardPlanCurrent(ctx context.Context, plan database.QuotaPlan) bool {
	if !s.QuotaPlanningEnabled() {
		return false
	}
	head, err := s.db.QuotaPlanHead(ctx, QuotaPlanPool)
	return err == nil && head.Version == plan.Version && head.Term == plan.Term && s.planMetadata(head, &PlanReport{}) == nil && ctx.Err() == nil
}

var codexTokenRequests atomic.Uint64

// Only the local singleflight queue contributes to this ratio. OAuth HTTP
// attempts include background refreshes and retries on this process.
func (s *Store) QuotaDiagnostics() (waits, workers, oauth uint64, waitP95MS *int64) {
	waits, workers, oauth = s.quotaDecisions.waits.Load(), s.quotaDecisions.workers.Load(), codexTokenRequests.Load()
	if m := s.schedulerMetrics; m != nil {
		b := m.waitDurationBucketsSnapshot()
		if n := b["inf"]; n > 0 {
			for i, bound := range schedulerWaitDurationBounds {
				if b[schedulerWaitDurationLabels[i]] >= n-n/20 {
					ms := bound.Milliseconds()
					waitP95MS = &ms
					break
				}
			}
		}
	}
	return
}
func (u AccountLiveUsageSnapshot) LiveSourceKey() string { return quotaSourceKey(u.QuotaRef) }

// Preserve actual reset boundaries independently of the segment's limiting
// dimension. Never ship a subject ID, grant or provider configuration with it.
type PlanReset struct {
	At     time.Time `json:"at"`
	Window string    `json:"window"`
}

func planResetTimes(in ReplayInput) []PlanReset {
	seen := map[PlanReset]bool{}
	var out []PlanReset
	for _, routes := range in.Routes {
		for _, r := range routes {
			if r.PersonalScope != "" {
				continue
			}
			for _, w := range r.Budget.Windows {
				if (w.Dimension != QuotaShort && w.Dimension != QuotaLong) || w.HardOnly || !w.Reset.After(in.At) {
					continue
				}
				end := in.At.Add(time.Duration(in.Hours) * time.Hour)
				if !r.Expires.IsZero() && r.Expires.Before(end) {
					end = r.Expires
				}
				for at := w.Reset.UTC(); at.Before(end); at = at.Add(projectionPeriod(w)) {
					k := PlanReset{at, w.Dimension}
					if !seen[k] {
						seen[k] = true
						out = append(out, k)
					}
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b PlanReset) int {
		if c := a.At.Compare(b.At); c != 0 {
			return c
		}
		if a.Window < b.Window {
			return -1
		}
		if a.Window > b.Window {
			return 1
		}
		return 0
	})
	return out
}

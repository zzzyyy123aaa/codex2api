package auth

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/codex2api/database"
)

var ErrQuotaSelectionUnavailable = errors.New("quota selection unavailable")

// QuotaSelection is request-scoped. Preview only describes a candidate. A
// successful Reserve returns a compensation function for a proven local
// failure. The caller retains the shared reservation on successful handoff
// and must either obtain a send permit or compensate before returning.
type QuotaSelection struct {
	Context      context.Context
	Preview      func(context.Context, *Account) (BudgetPreview, error)
	Reserve      func(context.Context, *Account) (abort func(), err error)
	Decide       func(account *Account, action, reason string, next time.Time)
	Affinity     func(eligible, hit bool)
	Bound        func(int64)
	PlanTurn     *QuotaPlanTurn
	implicitTurn QuotaPlanTurn

	mu   sync.Mutex
	err  error
	next time.Time
	// A queue wrapper keeps the request's original mode and strict owner.
	// Neither a wakeup nor a rebind can authorize migration mid-selection.
	parent    *QuotaSelection
	epoch     uint64
	strictKey string
	strictID  int64
}

// Direct Store callers have no proxy demand object. Queue wakeups must
// still share the same sequence, without mutating the installed defaults.
func (q *QuotaSelection) planTurn() *QuotaPlanTurn {
	if q.parent != nil {
		q = q.parent
	}
	if q.PlanTurn != nil {
		return q.PlanTurn
	}
	return &q.implicitTurn
}

func (q *QuotaSelection) matches(epoch uint64, key string, owner int64, strict bool) bool {
	if q.parent != nil {
		q = q.parent
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if epoch%2 == 0 || q.epoch != 0 && q.epoch != epoch {
		return false
	}
	q.epoch = epoch
	if q.strictID != 0 && q.strictKey == key {
		return strict && q.strictID == owner
	}
	if strict {
		q.strictKey, q.strictID = key, owner
	}
	return true
}

func (q *QuotaSelection) Err() error {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.err
}
func (q *QuotaSelection) Next() time.Time {
	if q == nil {
		return time.Time{}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.next
}
func (q *QuotaSelection) result(err error, next time.Time) {
	q.mu.Lock()
	q.err, q.next = err, next
	q.mu.Unlock()
}

// Wait is for a pinned request without a pool. Pool selection waits via
// the key-fair availabilityHub below instead of independently polling.
func (q *QuotaSelection) Wait(ctx context.Context) error {
	if q == nil {
		return ErrQuotaSelectionUnavailable
	}
	if err := q.Err(); err != nil {
		return err
	}
	delay := availabilityRecheckInterval
	if next := q.Next(); !next.IsZero() {
		delay = min(delay, max(time.Millisecond, time.Until(next)))
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

func (q *QuotaSelection) decide(a *Account, action, reason string, at time.Time) {
	if q.Decide != nil {
		q.Decide(a, action, reason, at)
	}
}

func (s *Store) QuotaPaced() bool {
	return s.QuotaModeEpoch()%2 != 0
}

// SetQuotaSelection installs immutable default callbacks for callers that
// do not have SelectionOptions. Never share the request's result fields.
func (s *Store) SetQuotaSelection(q *QuotaSelection) {
	s.quotaSelection.Store(q)
}

func (s *Store) quotaOptions(opts SelectionOptions) SelectionOptions {
	if opts.Quota == nil {
		if q := s.quotaSelection.Load(); q != nil {
			opts.Quota = &QuotaSelection{Context: q.Context, Preview: q.Preview, Reserve: q.Reserve, Decide: q.Decide, Affinity: q.Affinity, Bound: q.Bound}
		}
	}
	return opts
}

type pacedCandidate struct {
	account  *Account
	priority int64
	tier     int
	limit    int64
	weight   QuotaWeight
}

// Do not apply legacy smart-pacing or a usage-limit bypass to a quota
// dispatch. Existing credential, health, group and critical-band limits
// still apply, including to a pinned account or a reclaimed session slot.
func (s *Store) pacedCapacity(a *Account, policy DispatchPolicy) (int, int64) {
	if accountDispatchBlocked(a) || a.dispatchCountExhausted(time.Now()) || s.accountHasCachedCooldown(a) {
		return 0, 0
	}
	return s.pacedLocalCapacity(a, policy)
}

// QuotaSafeLimit is the account/group and health ceiling to pass to the
// shared reservation. It performs no cache or database lookups.
func (s *Store) QuotaSafeLimit(a *Account) int {
	if s == nil || accountDispatchBlocked(a) {
		return 0
	}
	_, limit := s.pacedLocalCapacity(a, DispatchPolicyStandard)
	return int(min(int64(math.MaxInt), limit))
}

// QuotaPauses rounds the effective threshold down in the same fixed-point
// units as the ledger. A disabled line never raises the shared policy cap.
func QuotaPauses(a *Account) map[string]int64 {
	if a == nil {
		return nil
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	limits := make(map[string]int64, 2)
	if !a.AutoPause5hDisabled && a.effectiveAutoPause5h > 0 {
		limits[QuotaShort] = int64(min(1, a.effectiveAutoPause5h) * float64(100*BudgetPP))
	}
	if !a.AutoPause7dDisabled && a.effectiveAutoPause7d > 0 {
		limits[QuotaLong] = int64(min(1, a.effectiveAutoPause7d) * float64(100*BudgetPP))
	}
	return limits
}

func invalidPacedThreshold(threshold float64, disabled bool) bool {
	return !disabled && threshold != 0 && !(threshold*float64(100*BudgetPP) >= 1)
}

func (s *Store) pacedLocalCapacity(a *Account, policy DispatchPolicy) (int, int64) {
	now := time.Now()
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.isAvailableLocked(now) || policy == DispatchPolicySpark && !a.sparkDispatchEligibleLocked(now) ||
		a.rawUsageExhaustedLocked() || a.rawPremium5hRateLimitedLocked(now) || a.rawUsageWindow7dExhaustedLocked(now) ||
		a.rawQuotaAutoPauseWindowLocked(now) != "" ||
		invalidPacedThreshold(a.effectiveAutoPause5h, a.AutoPause5hDisabled) ||
		invalidPacedThreshold(a.effectiveAutoPause7d, a.AutoPause7dDisabled) {
		return 0, 0
	}
	tier := a.healthTierLocked()
	base := a.effectiveBaseConcurrencyLocked(s.maxConcurrency.Load())
	limit := a.rawAutoPause5hGuardLocked(a.tierConcurrencyLimitLocked(base, tier), now)
	return tierPriority(tier), limit
}

func (s *Store) hasPacedSlot(a *Account, session string, limit int64) bool {
	if limit <= 0 || a.ActiveRequests.Load() >= limit {
		return false
	}
	if accountOccupiedRequests(a) < limit {
		return true
	}
	if session == "" || !s.SessionSlotBufferEnabled() {
		return false
	}
	s.sessionMu.RLock()
	ok := len(s.sessionSlotReservations[a][session]) > 0
	s.sessionMu.RUnlock()
	return ok
}

func (s *Store) pacedBinding(ctx context.Context, key string, preserve bool) (sessionAffinity, bool, error) {
	if key == "" {
		return sessionAffinity{}, false, nil
	}
	s.sessionMu.RLock()
	b, ok := s.sessionBindings[key]
	s.sessionMu.RUnlock()
	if !ok {
		var err error
		b, ok, err = s.cachedSessionAffinity(ctx, key)
		if err != nil && (preserve || s.GetAffinityMode() == AffinityModeStrict) {
			return sessionAffinity{}, false, ErrQuotaSelectionUnavailable
		}
	}
	if !ok {
		return sessionAffinity{}, false, nil
	}
	mode := s.GetAffinityMode()
	if override := s.resolveGrokAffinityOverride(b.accountID); override != "" {
		mode = override
	}
	if !preserve {
		if mode == AffinityModeOff || !b.expiresAt.After(time.Now()) {
			return sessionAffinity{}, false, nil
		}
		if mode == AffinityModeBounded && (!s.affinityAccountStillHealthy(b.accountID) ||
			!b.lastUsedAt.IsZero() && time.Since(b.lastUsedAt) >= sessionAffinityIdleEscape()) {
			return sessionAffinity{}, false, nil
		}
	}
	strict := preserve || mode == AffinityModeStrict
	if !s.affinityProxyStillValid(b.accountID, b.proxyURL) {
		if !strict {
			return sessionAffinity{}, false, nil
		}
		b.proxyURL = ""
	}
	return b, strict, nil
}

// A common path for legacy, indexed, shadow and lazy engines. Fast index
// ranking, prefix limits and shadow sampling cannot represent a request's
// current quote. Snapshot the candidate set first; all callbacks, cache
// reads and database accesses happen without holding a scheduler lock.
func (s *Store) nextPaced(key string, keyID int64, exclude map[int64]bool, filter AccountFilter, preserve bool, pinned int64, opts SelectionOptions) (*Account, string, SessionAffinityGuard) {
	q := s.quotaOptions(opts).Quota
	var guard SessionAffinityGuard
	if q == nil {
		return nil, "", guard
	}
	if q.Preview == nil || q.Reserve == nil {
		q.result(ErrQuotaSelectionUnavailable, time.Time{})
		return nil, "", guard
	}
	ctx := q.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		q.result(err, time.Time{})
		return nil, "", guard
	}
	key = strings.TrimSpace(key)
	epoch := s.QuotaModeEpoch()
	binding, strict, err := s.pacedBinding(ctx, key, preserve)
	if err != nil || !q.matches(epoch, key, binding.accountID, strict) {
		q.decide(nil, "rejected", "policy_changed", time.Time{})
		q.result(ErrQuotaSelectionUnavailable, time.Time{})
		return nil, "", guard
	}
	if preserve && binding.accountID == 0 && pinned <= 0 {
		q.decide(nil, "rejected", "binding_missing", time.Time{})
		q.result(ErrQuotaSelectionUnavailable, time.Time{})
		return nil, "", guard
	}
	if strict {
		if q.Bound != nil && binding.accountID > 0 {
			q.Bound(binding.accountID)
		}
		if pinned > 0 && pinned != binding.accountID {
			q.result(ErrQuotaSelectionUnavailable, time.Time{})
			return nil, "", guard
		}
		pinned = binding.accountID
	}
	accounts := s.accountSnapshotAccounts()
	if pinned > 0 {
		accounts = []*Account{s.FindByID(pinned)}
	}
	filter = s.withUsableEgressFilter(withAntigravityModelQuotaFilter(filter, opts.Model))
	var earliest time.Time
	var candidates []pacedCandidate
	var observations map[int64]BudgetPreview
	if s.QuotaPlanningEnabled() {
		observations = make(map[int64]BudgetPreview)
	}
	keepBinding := false
	for _, a := range accounts {
		if ctx.Err() != nil {
			q.result(ctx.Err(), time.Time{})
			return nil, "", guard
		}
		if a == nil || a.DBID <= 0 || exclude[a.DBID] || !s.accountAllowedForAPIKey(a, keyID) ||
			filter != nil && !filter(a) {
			continue
		}
		if s.GetLazyMode() && s.lazyNeedsDispatchRefresh(a) {
			s.triggerLazyRefreshAsync(a)
			q.decide(a, "excluded", "credential_refreshing", time.Time{})
			continue
		}
		tier, safe := s.pacedCapacity(a, opts.Policy)
		if safe <= 0 {
			q.decide(a, "excluded", "unavailable", time.Time{})
			continue
		}
		view, err := q.Preview(ctx, a)
		if errors.Is(err, database.ErrBudgetDenied) || errors.Is(err, database.ErrQuotaConflict) {
			q.decide(a, "excluded", "usage_conflict", time.Time{})
			if a.DBID == binding.accountID {
				keepBinding = true
			}
			continue
		}
		if err != nil {
			q.decide(a, "rejected", "ledger_unavailable", time.Time{})
			q.result(err, time.Time{})
			return nil, "", guard
		}
		safe = min(safe, int64(view.Concurrency))
		if !view.Ready || !(view.Weight > 0) || math.IsInf(view.Weight, 0) || !s.hasPacedSlot(a, key, safe) {
			reason := view.Reason
			if view.Ready {
				reason = "capacity"
			}
			if a.DBID == binding.accountID {
				keepBinding = true
			}
			if !view.Next.IsZero() && (earliest.IsZero() || view.Next.Before(earliest)) {
				earliest = view.Next
			}
			q.decide(a, "wait", reason, view.Next)
			continue
		}
		weight := QuotaWeight{ID: a.DBID, Weight: view.Weight}
		if key != "" {
			weight.Tie = affinityKeyHash(key + ":" + strconv.FormatInt(a.DBID, 10))
		}
		candidates = append(candidates, pacedCandidate{a, a.schedulerPriority(), tier, safe, weight})
		if observations != nil {
			observations[a.DBID] = view
		}
	}
	var order *planOrder
	var planCtx context.Context
	if observations != nil && pinned == 0 {
		var cancel context.CancelFunc
		planCtx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		order = s.readPlanOrder(planCtx, observations, q.planTurn())
	}
	var reusable int64
	recheck := false
	for len(candidates) > 0 && ctx.Err() == nil {
		// A failed reservation may span invalidation, expiry or replacement.
		// Revalidate within the original lookup deadline and never reissue n.
		if recheck && order != nil && order.version != 0 {
			order = s.readPlanOrder(planCtx, observations, q.planTurn())
		}
		recheck = true
		best := candidates[0]
		for _, c := range candidates[1:] {
			if c.priority > best.priority || c.priority == best.priority && c.tier > best.tier {
				best = c
			}
		}
		layer := make([]QuotaWeight, 0, len(candidates))
		for _, c := range candidates {
			if c.priority == best.priority && c.tier == best.tier {
				layer = append(layer, c.weight)
			}
		}
		pref := binding.accountID
		hadPreference := pref != 0 && !strict && pinned == 0 && hasQuotaMember(layer, pref)
		if hadPreference && reusable == 0 {
			reusable = pref
		}
		early := order.earliest(layer)
		id, finish := early, func(bool) {}
		if early == 0 || hadPreference {
			id, finish = s.quotaPacer.propose(layer, pref)
		}
		if id == 0 {
			q.result(ErrQuotaSelectionUnavailable, time.Time{})
			return nil, "", guard
		}
		var selected pacedCandidate
		for i, c := range candidates {
			if c.account.DBID == id {
				selected = c
				candidates = append(candidates[:i], candidates[i+1:]...)
				break
			}
		}
		a := selected.account
		if s.QuotaModeEpoch() != epoch {
			finish(false)
			q.result(ErrQuotaSelectionUnavailable, time.Time{})
			return nil, "", guard
		}
		abort, err := q.Reserve(ctx, a)
		if err != nil || abort == nil {
			finish(false)
			if err == nil {
				err = ErrQuotaSelectionUnavailable
			}
			if abort != nil {
				abort()
			}
			if errors.Is(err, database.ErrBudgetDenied) || errors.Is(err, database.ErrQuotaConflict) {
				q.decide(a, "excluded", "usage_conflict", time.Time{})
				if id == binding.accountID {
					keepBinding = true
				}
				continue
			}
			q.decide(a, "rejected", "reservation_failed", time.Time{})
			q.result(err, time.Time{})
			return nil, "", guard
		}
		// Check the original object is still current. Scope and cooldown
		// may change while the shared transaction is in flight.
		tier, safe := s.pacedCapacity(a, opts.Policy)
		limit := min(safe, selected.limit)
		canAcquire := ctx.Err() == nil && s.QuotaModeEpoch() == epoch && s.FindByID(id) == a && tier == selected.tier &&
			a.schedulerPriority() == selected.priority && s.accountAllowedForAPIKey(a, keyID) &&
			(filter == nil || filter(a)) && s.hasPacedSlot(a, key, limit)
		if canAcquire && key != "" {
			current, locked, lookupErr := s.pacedBinding(ctx, key, preserve)
			if lookupErr != nil || !q.matches(epoch, key, current.accountID, locked) || locked && current.accountID != id {
				finish(false)
				abort()
				q.decide(a, "rejected", "binding_changed", time.Time{})
				q.result(ErrQuotaSelectionUnavailable, time.Time{})
				return nil, "", guard
			}
			binding = current
		}
		acquired := false
		if canAcquire && ctx.Err() == nil && s.QuotaModeEpoch() == epoch {
			acquired = s.tryReclaimSessionSlotLimit(a, key, true, limit)
			if !acquired {
				acquired, _ = s.acquireLocalAccountSlot(a, limit, true)
			}
		}
		if !acquired || ctx.Err() != nil || s.QuotaModeEpoch() != epoch {
			if acquired {
				s.Release(a)
			}
			finish(false)
			abort()
			if s.QuotaModeEpoch() != epoch {
				q.decide(a, "rejected", "policy_changed", time.Time{})
				q.result(ErrQuotaSelectionUnavailable, time.Time{})
				return nil, "", guard
			}
			q.decide(a, "excluded", "reservation_conflict", time.Time{})
			if id == binding.accountID {
				keepBinding = true
			}
			continue
		}
		finish(true)
		if q.Affinity != nil {
			q.Affinity(reusable != 0, reusable == id)
		}
		order.record(id, early != 0 && id == early && id != binding.accountID)
		q.result(nil, time.Time{})
		q.decide(a, "selected", "ready", time.Time{})
		if id == binding.accountID {
			s.sessionMu.Lock()
			if s.sessionBindings == nil {
				s.sessionBindings = make(map[string]sessionAffinity)
			}
			if current, ok := s.sessionBindings[key]; !ok || current.accountID == id {
				if !ok {
					current = binding
				}
				current.requestCount++
				current.lastUsedAt = time.Now()
				s.sessionBindings[key] = current
			}
			s.sessionMu.Unlock()
			return a, binding.proxyURL, guard
		}
		if keepBinding {
			guard.preserveAccountID = binding.accountID
		}
		return a, "", guard
	}
	if s.QuotaModeEpoch() != epoch {
		q.result(ErrQuotaSelectionUnavailable, time.Time{})
	} else {
		q.result(ctx.Err(), earliest)
	}
	return nil, "", guard
}

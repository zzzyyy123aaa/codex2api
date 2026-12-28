package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"github.com/codex2api/database"
	"golang.org/x/sync/singleflight"
)

type codexHTTPRefresh struct {
	preflight, replay bool
	group             singleflight.Group
}

func (s *Store) CodexHTTPRefreshEnabled() bool {
	return s.CodexPreflightEnabled() || s.CodexHTTPReplayEnabled()
}
func (s *Store) CodexHTTPReplayEnabled() bool {
	if p := s.activeQuotaPolicy(); p != nil {
		return p.RefreshReplay
	}
	return s.codexHTTP.replay
}
func (s *Store) CodexPreflightEnabled() bool {
	if p := s.activeQuotaPolicy(); p != nil {
		return p.RefreshPreflight
	}
	return s.codexHTTP.preflight
}

// CodexCredential is short-lived. Never log the bearer or use it as a metric.
type CodexCredential struct {
	Stamp      database.CodexBearer
	Bearer     string
	Expiry     time.Time
	CanRefresh bool
}

func (a *Account) CodexCredential() CodexCredential {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.codexCredentialLocked()
}

func (a *Account) codexCredentialLocked() CodexCredential {
	if !a.isNativeCodexBearerLocked() || (strings.TrimSpace(a.RefreshToken) == "" && strings.TrimSpace(a.SessionToken) != "") {
		return CodexCredential{}
	}
	at, rt := strings.TrimSpace(a.AccessToken), strings.TrimSpace(a.RefreshToken)
	return CodexCredential{Stamp: database.CodexBearer{ID: a.DBID, Generation: a.CredentialGeneration,
		AccountID: strings.TrimSpace(a.AccountID), Email: strings.ToLower(strings.TrimSpace(a.Email)), Workspace: a.effectiveAccountIDLocked(),
		AT: sha256.Sum256([]byte(at)), RT: sha256.Sum256([]byte(rt))}, Bearer: at, Expiry: a.ExpiresAt, CanRefresh: rt != ""}
}

func (c CodexCredential) Known() bool {
	return c.Stamp.ID > 0 && c.Stamp.AccountID != "" && c.Stamp.Workspace != ""
}
func (c CodexCredential) sameIdentity(other CodexCredential) bool {
	x, y := c.Stamp, other.Stamp
	return c.Known() && x.ID == y.ID && x.AccountID == y.AccountID && x.Workspace == y.Workspace && x.Email == y.Email
}
func (c CodexCredential) replaces(old CodexCredential) bool {
	return c.sameIdentity(old) && c.Stamp.Generation >= old.Stamp.Generation && c.Bearer != "" && c.Stamp.AT != old.Stamp.AT && (c.Expiry.IsZero() || time.Until(c.Expiry) > 30*time.Second)
}
func (s *Store) NeedsCodexWait(a *Account, c CodexCredential) bool {
	if !c.Known() {
		return false
	}
	a.mu.RLock()
	rejected := a.codexRejected == c.Stamp
	a.mu.RUnlock()
	return rejected || (s.CodexPreflightEnabled() && c.CanRefresh && (c.Bearer == "" || (!c.Expiry.IsZero() && time.Until(c.Expiry) <= 30*time.Second)))
}

// CodexWarmCandidate is used only before HTTP selection. Do not relax
// IsAvailable for cold credentials or reserve capacity while waiting.
func (s *Store) CodexWarmCandidate(key, target int64, filter AccountFilter) *Account {
	candidates := s.accountSnapshotAccounts()
	if target != 0 {
		candidates = []*Account{s.FindByID(target)}
	}
	var cold *Account
	for _, a := range candidates {
		if !s.accountLazySelectable(a) || !s.accountAllowedForAPIKey(a, key) || !s.accountHasUsableEgress(a) || (filter != nil && !filter(a)) {
			continue
		}
		c := a.CodexCredential()
		if c.Known() && c.CanRefresh && (c.Bearer == "" || s.GetLazyMode() && a.NeedsRefresh()) {
			if cold == nil && !s.accountHasCachedCooldown(a) {
				cold = a
			}
			continue
		}
		if a.IsAvailable() {
			return nil
		}
	}
	return cold
}

var ErrCodexWait = errors.New("Codex credential recovery unavailable")

// WaitForFreshCodex owns only a waiter's deadline. The shared worker belongs
// to the store, and rotation/persistence retain the original critical context.
func (s *Store) WaitForFreshCodex(ctx context.Context, a *Account, old CodexCredential) (CodexCredential, error) {
	if !old.Known() || s.FindByID(old.Stamp.ID) != a {
		return CodexCredential{}, ErrCodexWait
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return CodexCredential{}, err
	}
	a.mu.Lock()
	now := a.codexCredentialLocked()
	if now.Stamp == old.Stamp && old.CanRefresh {
		a.codexRejected = old.Stamp
	}
	a.mu.Unlock()
	if now.replaces(old) {
		return now, nil
	}
	if now.Stamp != old.Stamp {
		return CodexCredential{}, database.ErrCodexCredentialsChanged
	}
	key := fmt.Sprintf("%d:%d:%x", old.Stamp.ID, old.Stamp.Generation, old.Stamp.AT)
	s.quotaDecisions.waits.Add(1)
	ch := s.codexHTTP.group.DoChan(key, func() (any, error) {
		s.quotaDecisions.workers.Add(1)
		done := make(chan error, 1)
		if !s.startDBBackgroundTask(func(parent context.Context) {
			work, stop := context.WithTimeout(parent, 30*time.Second)
			defer stop()
			unlink := context.AfterFunc(s.backgroundCtx, stop)
			defer unlink()
			if s.backgroundCtx.Err() != nil || s.FindByID(old.Stamp.ID) != a {
				done <- ErrCodexWait
				return
			}
			done <- s.refreshCodexExpected(work, a, true, &old)
		}) {
			return nil, ErrCodexWait
		}
		return nil, <-done
	})
	select {
	case <-ctx.Done():
		return CodexCredential{}, ctx.Err()
	case r := <-ch:
		if ctx.Err() != nil {
			return CodexCredential{}, ctx.Err()
		}
		if r.Err != nil {
			return CodexCredential{}, r.Err
		}
		next := a.CodexCredential()
		if !next.replaces(old) {
			return CodexCredential{}, database.ErrCodexCredentialsChanged
		}
		return next, nil
	}
}

// Revalidate without counting the slot already held by this request.
func (s *Store) CodexCanResume(ctx context.Context, a *Account, c CodexCredential, key int64, filter AccountFilter) bool {
	if ctx.Err() != nil || s.FindByID(c.Stamp.ID) != a || !a.IsAvailable() || !s.accountAllowedForAPIKey(a, key) || !s.accountHasUsableEgress(a) || s.accountHasCachedCooldown(a) || (filter != nil && !filter(a)) {
		return false
	}
	if s.db != nil {
		row, err := s.db.GetAccountByID(ctx, c.Stamp.ID)
		if err != nil || row == nil || !row.Enabled || row.Status != "active" || !c.Stamp.Matches(row) || row.CooldownUntil.Valid && row.CooldownUntil.Time.After(time.Now()) {
			return false
		}
	}
	return a.CodexCredential().Stamp == c.Stamp
}

// RecordCodexUnauthorizedIfCurrent commits the durable fence before changing
// the local scheduler. A late 401 cannot disable a replacement credential.
func (s *Store) RecordCodexUnauthorizedIfCurrent(a *Account, c CodexCredential) bool {
	if !c.Known() || s.FindByID(c.Stamp.ID) != a {
		return false
	}
	// A removal must not race an outbox reload of the same ID. Match
	// probeCodexAuthorization's mutation -> persistence -> account order.
	remove := s.GetAutoCleanUnauthorized()
	if remove {
		s.accountMutationMu.Lock()
		defer s.accountMutationMu.Unlock()
		if s.FindByID(c.Stamp.ID) != a {
			return false
		}
	}
	a.usageCooldownPersistMu.Lock()
	defer a.usageCooldownPersistMu.Unlock()
	a.mu.RLock()
	last := a.LastUnauthorizedAt
	current := a.codexCredentialLocked().Stamp == c.Stamp
	cooling := a.hasCodexAuthorizationCooldownLocked()
	a.mu.RUnlock()
	if !current || cooling {
		return current
	}
	detail := "Codex HTTP 401"
	s.InvalidateQuotaPlan("unauthorized")
	now := time.Now()
	until := now.Add(6 * time.Hour)
	if now.Sub(last) < 24*time.Hour {
		until = now.Add(24 * time.Hour)
	}
	if s.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		ok, err := s.db.RejectCodexBearer(ctx, c.Stamp, until, remove)
		if err != nil {
			log.Printf("[账号 %d] 保存 HTTP 401 状态失败", c.Stamp.ID)
			return false
		}
		if !ok {
			// A different instance may have won. Mirror only its exact credential.
			row, err := s.db.GetAccountByID(ctx, c.Stamp.ID)
			if err != nil || row == nil || !c.Stamp.Matches(row) || row.CooldownReason != "unauthorized" || !row.CooldownUntil.Valid {
				return false
			}
			detail = row.ErrorMessage
			until, remove = row.CooldownUntil.Time, false
		}
	}
	a.mu.Lock()
	current = a.codexCredentialLocked().Stamp == c.Stamp
	if !current || a.hasCodexAuthorizationCooldownLocked() {
		a.mu.Unlock()
		return current
	}
	atomic.StoreInt32(&a.Disabled, 1)
	a.LastUnauthorizedAt = now
	a.LastFailureAt = now
	a.LastFailureKind = "unauthorized"
	a.FailureStreak++
	a.SuccessStreak = 0
	a.recordResultLocked(false)
	a.HealthTier = HealthTierBanned
	a.ErrorMsg = detail
	a.setCooldownUntilLocked(until, "unauthorized")
	a.recomputeSchedulerLocked(s.maxConcurrency.Load())
	a.mu.Unlock()
	if remove {
		if s.db != nil {
			s.db.InsertAccountEventAsync(c.Stamp.ID, "deleted", "auto_clean_401")
		}
		s.removeAccountLocked(c.Stamp.ID)
	} else {
		s.fastSchedulerUpdate(a)
	}
	return true
}

// A failing exchange can finish after an administrative replacement. Never
// follow this conditional write with the legacy unversioned persistence path.
func (s *Store) recordCodexExchangeFailure(a *Account, sent CodexCredential, message string, permanent bool) {
	a.usageCooldownPersistMu.Lock()
	defer a.usageCooldownPersistMu.Unlock()
	a.mu.RLock()
	failures, last := a.PermanentRefreshFailures, a.LastUnauthorizedAt
	a.mu.RUnlock()
	now := time.Now()
	var until time.Time
	if permanent && failures+1 < permanentRefreshFailureTerminalLimit {
		until = now.Add(6 * time.Hour)
		if now.Sub(last) < 24*time.Hour {
			until = now.Add(24 * time.Hour)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	applied, err := s.db.SetCodexRefreshError(ctx, sent.Stamp, message, until)
	if err != nil {
		log.Printf("[账号 %d] 保存刷新错误状态失败", sent.Stamp.ID)
		return
	}
	if !applied || s.FindByID(sent.Stamp.ID) != a {
		return
	}
	a.mu.Lock()
	if a.codexCredentialLocked().Stamp != sent.Stamp {
		a.mu.Unlock()
		return
	}
	if permanent {
		a.PermanentRefreshFailures++
	}
	a.ErrorMsg = message
	a.LastFailureAt = now
	a.SuccessStreak = 0
	a.FailureStreak++
	if until.IsZero() {
		a.Status, a.HealthTier = StatusError, HealthTierRisky
		a.CooldownUtil, a.CooldownReason = time.Time{}, ""
	} else {
		a.LastUnauthorizedAt = now
		a.HealthTier = HealthTierBanned
		a.setCooldownUntilLocked(until, "unauthorized")
	}
	a.recomputeSchedulerLocked(s.maxConcurrency.Load())
	a.mu.Unlock()
	s.fastSchedulerUpdate(a)
}

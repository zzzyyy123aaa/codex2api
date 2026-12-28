package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/codex2api/cache"
	"github.com/codex2api/database"
	"github.com/google/uuid"
)

// No account pool, provider route, legacy refresh or token cache can supply
// this value. The vault binds each instance to exactly one owner and host.
type PersonalExchanger interface {
	Refresh(context.Context, database.PersonalGrant) (database.PersonalGrant, error)
	Revoke(context.Context, string, string) error
}

type personalFlightKey struct {
	selection  int64
	id         string
	generation int64
}
type personalFlight struct {
	done    chan struct{}
	err     error
	waiters int
}

type PersonalSessions struct {
	vault   *database.PersonalVault
	leases  cache.TokenCache
	issuer  PersonalExchanger
	enabled bool
	now     func() time.Time
	life    context.Context
	mu      sync.Mutex
	flights map[personalFlightKey]*personalFlight
}

func NewPersonalSessions(life context.Context, v *database.PersonalVault, tc cache.TokenCache, issuer PersonalExchanger, enabled bool) (*PersonalSessions, error) {
	if v == nil || tc == nil || issuer == nil || life == nil || (v.Shared() && !tc.SharedAcrossInstances()) {
		return nil, database.ErrPersonalInactive
	}
	return &PersonalSessions{life: life, vault: v, leases: tc, issuer: issuer, enabled: enabled, now: time.Now, flights: make(map[personalFlightKey]*personalFlight)}, nil
}

func (p *PersonalSessions) available() bool { return p != nil && p.enabled && p.life.Err() == nil }

func personalPause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WaitForPersonalRefresh shares completion only. Readers reload their own
// selection and generation afterwards. No waiter ever receives a refresh token.
func (p *PersonalSessions) WaitForPersonalRefresh(ctx context.Context, id string, generation int64) error {
	return p.wait(ctx, personalFlightKey{id: id, generation: generation})
}

func (p *PersonalSessions) waitSelected(ctx context.Context, s database.PersonalSession) error {
	if !s.Selected || s.SelectionVersion < 1 {
		return database.ErrPersonalConflict
	}
	return p.wait(ctx, personalFlightKey{id: s.RegistrationID, generation: s.Generation, selection: s.SelectionVersion})
}

func (p *PersonalSessions) wait(ctx context.Context, k personalFlightKey) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !p.available() || k.id == "" || k.generation < 1 {
		return database.ErrPersonalInactive
	}
	p.mu.Lock()
	// Synchronize admission with the renewal loop's shutdown snapshot.
	if !p.available() {
		p.mu.Unlock()
		return database.ErrPersonalInactive
	}
	f := p.flights[k]
	if f == nil {
		f = &personalFlight{done: make(chan struct{})}
		p.flights[k] = f
		go p.work(k, f)
	}
	f.waiters++
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		f.waiters--
		p.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.done:
		if err := ctx.Err(); err != nil {
			return err
		}
		return f.err
	}
}

func (p *PersonalSessions) work(k personalFlightKey, f *personalFlight) {
	ctx, cancel := context.WithTimeout(p.life, 55*time.Second)
	defer cancel()
	err := p.coordinate(ctx, k)
	p.mu.Lock()
	f.err = err
	delete(p.flights, k)
	close(f.done)
	p.mu.Unlock()
}

const personalRefreshNS = "personal-oauth-v1"

func (p *PersonalSessions) leaseKey(k personalFlightKey) string {
	sum := sha256.Sum256([]byte(p.vault.Owner() + "\x00" + p.vault.HostID() + "\x00" + k.id + "\x00" + strconv.FormatInt(k.generation, 10)))
	return hex.EncodeToString(sum[:])
}

func (p *PersonalSessions) release(key, owner string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = p.leases.ReleaseLease(ctx, personalRefreshNS, key, owner)
}

func personalStateError(s database.PersonalSession) error {
	switch s.State {
	case database.PersonalActive:
		return nil
	case database.PersonalInvalidGrant:
		return ErrPersonalInvalidGrant
	case database.PersonalInvalidClient:
		return ErrPersonalInvalidClient
	case database.PersonalUnknown:
		return ErrPersonalUncertain
	default:
		return database.ErrPersonalInactive
	}
}

// A crashed process can leave a committed consumption intent. Never turn
// the expiration of a Redis lease into permission to spend that RT again.
func (p *PersonalSessions) abandon(ctx context.Context, s database.PersonalSession) bool {
	if !s.Refreshing || p.now().Before(s.RefreshStartedAt.Add(2*time.Minute)) {
		return false
	}
	current, err := p.vault.Session(ctx, s.RegistrationID)
	if err != nil || !current.Refreshing || current.Round != s.Round || current.Generation != s.Generation {
		return false
	}
	_, err = p.vault.FinishPersonalRefresh(ctx, current, database.PersonalGrant{}, database.PersonalUnknown)
	return err == nil
}

func (p *PersonalSessions) coordinate(ctx context.Context, k personalFlightKey) error {
	key, holder := p.leaseKey(k), uuid.NewString()
	for {
		s, err := p.vault.Session(ctx, k.id)
		if err != nil {
			return err
		}
		if err = personalStateError(s); err != nil {
			return err
		}
		if k.selection > 0 && (!s.Selected || s.SelectionVersion != k.selection) {
			return database.ErrPersonalConflict
		}
		if s.Generation > k.generation {
			return nil
		}
		if s.Generation != k.generation {
			return database.ErrPersonalConflict
		}
		if s.Refreshing {
			if p.abandon(ctx, s) {
				return ErrPersonalUncertain
			}
		} else {
			ok, err := p.leases.AcquireLease(ctx, personalRefreshNS, key, holder, 60*time.Second)
			if err != nil {
				return database.ErrPersonalStorage
			}
			if ok {
				var lease database.PersonalSession
				if k.selection > 0 {
					lease, err = p.vault.BeginSelectedPersonalRefresh(ctx, k.id, k.generation, k.selection)
				} else {
					lease, err = p.vault.BeginPersonalRefresh(ctx, k.id, k.generation)
				}
				if err == nil {
					defer p.release(key, holder)
					return p.exchange(ctx, lease, k.selection)
				}
				p.release(key, holder)
				if !errors.Is(err, database.ErrPersonalConflict) && !errors.Is(err, database.ErrPersonalBusy) {
					return err
				}
			}
		}
		if err := personalPause(ctx, 25*time.Millisecond); err != nil {
			return err
		}
	}
}

func (p *PersonalSessions) exchange(ctx context.Context, lease database.PersonalSession, selection int64) error {
	var grant database.PersonalGrant
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			err = ErrPersonalNotSent
			break
		}
		grant, err = p.issuer.Refresh(ctx, lease.PersonalGrant)
		if !errors.Is(err, ErrPersonalNotSent) || attempt > 0 {
			break
		}
		if personalPause(ctx, 150*time.Millisecond) != nil {
			break
		}
		current, readErr := p.vault.Session(ctx, lease.RegistrationID)
		if readErr != nil || !current.Refreshing || current.Round != lease.Round || current.Generation != lease.Generation || current.State != database.PersonalActive || (selection > 0 && (!current.Selected || current.SelectionVersion != selection)) {
			break
		}
	}
	outcome := database.PersonalSuccess
	switch {
	case err == nil:
	case errors.Is(err, ErrPersonalNotSent):
		outcome = database.PersonalUnsent
	case errors.Is(err, ErrPersonalInvalidGrant):
		outcome = database.PersonalInvalidGrant
	case errors.Is(err, ErrPersonalInvalidClient):
		outcome = database.PersonalInvalidClient
	default:
		outcome = database.PersonalUnknown
		err = ErrPersonalUncertain
	}
	// Even if all requests have gone away or the service is shutting down,
	// publish a terminal result with a bounded, independent database deadline.
	finish, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var s database.PersonalSession
	for attempt := 0; ; attempt++ {
		var writeErr error
		s, writeErr = p.vault.FinishPersonalRefresh(finish, lease, grant, outcome)
		if writeErr == nil {
			break
		}
		// Lost acknowledgement: read the durable result before retrying only
		// the write. Never exchange the same RT again to recover a commit.
		current, readErr := p.vault.Session(finish, lease.RegistrationID)
		if readErr != nil || current.Round != lease.Round {
			return ErrPersonalUncertain
		}
		if !current.Refreshing {
			if current.Generation != lease.Generation+1 || current.Version != lease.Version {
				return ErrPersonalUncertain
			}
			s = current
			break
		}
		if current.Generation != lease.Generation {
			return ErrPersonalUncertain
		}
		if attempt == 0 && errors.Is(writeErr, database.ErrPersonalStorage) {
			continue
		}
		// For example, a conflicting replacement RT must neither displace
		// the other account nor leave an apparently live refresh in progress.
		_, _ = p.vault.FinishPersonalRefresh(finish, lease, database.PersonalGrant{}, database.PersonalUnknown)
		return ErrPersonalUncertain
	}
	if err != nil {
		return err
	}
	return personalStateError(s)
}

// SelectedPersonalSession is the sole projection used by the simulated
// Responses adapter. A concurrent switch cannot retarget a waiting request.
func (p *PersonalSessions) SelectedPersonalSession(ctx context.Context) (database.PersonalSession, error) {
	var empty database.PersonalSession
	if !p.available() {
		return empty, database.ErrPersonalInactive
	}
	rows, err := p.vault.List(ctx)
	if err != nil {
		return empty, err
	}
	for _, row := range rows {
		if !row.Selected || row.State != database.PersonalActive {
			continue
		}
		if row.Refreshing || !p.now().Before(row.ExpiresAt) {
			if err = p.waitSelected(ctx, row); err != nil {
				return empty, err
			}
		}
		s, err := p.vault.Session(ctx, row.RegistrationID)
		if err != nil {
			return empty, err
		}
		if !s.Selected || s.State != database.PersonalActive || s.SelectionVersion != row.SelectionVersion || s.Refreshing ||
			s.Version != row.Version || !s.ExpiresAt.After(p.now()) || s.AccessToken == "" || !p.available() {
			return empty, database.ErrPersonalInactive
		}
		s.RefreshToken, s.IDToken, s.Subject, s.ClientID = "", "", "", ""
		return s, nil
	}
	return empty, database.ErrPersonalInactive
}

// Only the explicitly selected registration is proactively refreshed.
// A different account can be selected only by an owner operation.
func (p *PersonalSessions) RunPersonalRenewals() {
	if p == nil || !p.enabled {
		return
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-p.life.Done():
			// A cancelled waiter can return before a detached worker has
			// published its terminal outcome. Keep the DB and leases alive
			// until these bounded writes and releases have completed.
			p.mu.Lock()
			pending := make([]<-chan struct{}, 0, len(p.flights))
			for _, f := range p.flights {
				pending = append(pending, f.done)
			}
			p.mu.Unlock()
			for _, done := range pending {
				<-done
			}
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(p.life, 60*time.Second)
			p.renewDue(ctx)
			cancel()
		}
	}
}

func (p *PersonalSessions) renewDue(ctx context.Context) {
	rows, err := p.vault.List(ctx)
	if err != nil {
		return
	}
	for _, s := range rows {
		if s.Refreshing {
			p.abandon(ctx, s)
			continue
		}
		if s.Selected && s.State == database.PersonalActive && !p.now().Before(s.EarliestRefreshAt) &&
			!p.now().Add(time.Minute).Before(s.ExpiresAt) {
			_ = p.waitSelected(ctx, s)
		}
	}
}

// SignOutRegistration is available in cleanup mode. A false result means
// local deletion only, not confirmation that the upstream session was revoked.
func (p *PersonalSessions) SignOutRegistration(ctx context.Context, id string, version int64) (bool, error) {
	if p == nil {
		return false, database.ErrPersonalInactive
	}
	// First bar the account durably. If lease coordination is unavailable
	// the owner can resume cleanup with the new version, but no new token
	// may be sent or renewed while the account is signing out.
	barred, err := p.vault.BeginSignOut(ctx, id, version)
	if err != nil {
		return false, err
	}
	end, cancel := context.WithTimeout(context.Background(), 155*time.Second)
	defer cancel()
	key := "logout-" + p.leaseKey(personalFlightKey{id: id})
	holder := uuid.NewString()
	ok, err := p.leases.AcquireLease(end, personalRefreshNS, key, holder, 3*time.Minute)
	if err != nil || !ok {
		return false, database.ErrPersonalBusy
	}
	defer p.release(key, holder)
	var s database.PersonalSession
	for {
		if s, err = p.vault.Session(end, id); err != nil {
			return false, err
		}
		if s.State != database.PersonalSigningOut || s.Version != barred.Version {
			return false, database.ErrPersonalConflict
		}
		if !s.Refreshing {
			break
		}
		p.abandon(end, s)
		if err = personalPause(end, 30*time.Millisecond); err != nil {
			return false, err
		}
	}
	revoke, stop := context.WithTimeout(end, 20*time.Second)
	confirmed := s.RefreshToken != "" && p.issuer.Revoke(revoke, s.ClientID, s.RefreshToken) == nil && !s.Uncertain
	stop()
	if err = p.vault.FinishSignOut(end, id, s.Version); err != nil {
		return false, err
	}
	return confirmed, nil
}

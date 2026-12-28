package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/cache"
	"github.com/codex2api/database"
	"github.com/google/uuid"
)

type personalMockExchange struct {
	n       atomic.Int64
	refresh func(context.Context, database.PersonalGrant) (database.PersonalGrant, error)
	revoke  func(context.Context, string, string) error
}

func (m *personalMockExchange) Refresh(ctx context.Context, g database.PersonalGrant) (database.PersonalGrant, error) {
	m.n.Add(1)
	return m.refresh(ctx, g)
}
func (m *personalMockExchange) Revoke(ctx context.Context, id, rt string) error {
	if m.revoke != nil {
		return m.revoke(ctx, id, rt)
	}
	return ErrPersonalRevocation
}
func personalReplacement(g database.PersonalGrant) database.PersonalGrant {
	g.AccessToken = uuid.NewString()
	g.RefreshToken = uuid.NewString()
	g.ExpiresAt = time.Now().Add(3 * time.Minute)
	g.IDToken = ""
	return g
}
func personalEnroll(t *testing.T, v *database.PersonalVault, label string) database.PersonalSession {
	t.Helper()
	ctx := t.Context()
	ticket, err := v.BeginTransfer(ctx, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	grant := database.PersonalGrant{Issuer: personalIssuer, ClientID: uuid.NewString(), Subject: "mock-subject", AccessToken: uuid.NewString(), RefreshToken: uuid.NewString(), IDToken: uuid.NewString(), Scope: personalScopes, ExpiresAt: time.Now().Add(15 * time.Second)}
	receipt, err := v.CommitTransfer(ctx, ticket, label, grant)
	if err != nil {
		t.Fatal(err)
	}
	s, err := v.Session(ctx, receipt.RegistrationID)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func personalTestStores(t *testing.T, shared bool, m *personalMockExchange) []*PersonalSessions {
	t.Helper()
	var result []*PersonalSessions
	host := uuid.New().URN()
	keys := database.PersonalKeys{Current: "k1", Keys: map[string][]byte{"k1": []byte(strings.Repeat("a", 32))}, Fingerprint: []byte(strings.Repeat("b", 32))}
	driver, dsn, schema := "sqlite", filepath.Join(t.TempDir(), "test.db"), ""
	count := 1
	if shared {
		driver, dsn, schema, count = "postgres", os.Getenv("PERSONAL_TEST_POSTGRES"), "personal_refresh_"+strings.ReplaceAll(uuid.NewString(), "-", ""), 2
		if dsn == "" || os.Getenv("PERSONAL_TEST_REDIS") == "" {
			t.Skip("isolated PostgreSQL and Redis required")
		}
		u, err := url.Parse(dsn)
		if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
			t.Fatal("isolated postgres URL required")
		}
		conn, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal("test driver")
		}
		t.Cleanup(func() { conn.Close() })
		if _, err := conn.ExecContext(t.Context(), "CREATE SCHEMA "+schema); err != nil {
			t.Fatal("test schema", err)
		}
		t.Cleanup(func() {
			if _, err := conn.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
				t.Error(err)
			}
		})
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		dsn = u.String()
	}
	for range count {
		db, err := database.New(driver, dsn, schema)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		// Let the existing asynchronous usage_logs index build finish before
		// starting another full schema migration. Both pools remain live.
		if shared && !db.DrainBackgroundTasks(30*time.Second) {
			t.Fatal("background schema setup did not finish")
		}
		v, err := database.NewPersonalVault(t.Context(), db, "private", "one", host, keys)
		if err != nil {
			t.Fatal(err)
		}
		var tc cache.TokenCache
		if shared {
			tc, err = cache.NewRedis(os.Getenv("PERSONAL_TEST_REDIS"), "", 0, 4)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			tc = cache.NewMemory(4)
		}
		t.Cleanup(func() { tc.Close() })
		p, err := NewPersonalSessions(t.Context(), v, tc, m, true)
		if err != nil {
			t.Fatal(err)
		}
		result = append(result, p)
	}
	return result
}

func TestPersonalOAuthSharedPostgresRedis(t *testing.T) {
	personalContention(t, true, 100)
}

type switchBeforeClaim struct {
	cache.TokenCache
	switchNow func() error
}

func (s switchBeforeClaim) AcquireLease(ctx context.Context, ns, key, owner string, ttl time.Duration) (bool, error) {
	if err := s.switchNow(); err != nil {
		return false, err
	}
	return s.TokenCache.AcquireLease(ctx, ns, key, owner, ttl)
}

func TestPersonalOAuthSwitchDuringLease(t *testing.T) {
	ctx := t.Context()
	m := &personalMockExchange{refresh: func(_ context.Context, g database.PersonalGrant) (database.PersonalGrant, error) {
		return personalReplacement(g), nil
	}}
	p := personalTestStores(t, false, m)[0]
	v := p.vault
	a, b := personalEnroll(t, v, "first"), personalEnroll(t, v, "second")
	if err := v.SelectRegistration(ctx, a.RegistrationID, 1, 0); err != nil {
		t.Fatal(err)
	}
	ticket, err := v.BeginTransfer(ctx, a.RegistrationID, 1)
	if err != nil {
		t.Fatal(err)
	}
	var switched atomic.Bool
	p.leases = switchBeforeClaim{p.leases, func() error {
		if !switched.CompareAndSwap(false, true) {
			return database.ErrPersonalConflict
		}
		if err := v.SelectRegistration(ctx, b.RegistrationID, 1, 1); err != nil {
			return err
		}
		return v.SelectRegistration(ctx, a.RegistrationID, 1, 2)
	}}
	p.renewDue(ctx)
	active, err := v.Session(ctx, a.RegistrationID)
	if err != nil || active.SelectionVersion != 3 || active.Round != 0 || m.n.Load() != 0 {
		t.Fatal("stale renewal admitted", err)
	}
	if receipt, err := v.VerifyTransfer(ctx, ticket); err != nil || receipt.Status != "pending" {
		t.Fatal("stale renewal invalidated pending authorization")
	}
}

func TestPersonalOAuthUnknownCannotConfirmNewTokenRevoked(t *testing.T) {
	ctx := t.Context()
	m := &personalMockExchange{revoke: func(context.Context, string, string) error { return nil }}
	p := personalTestStores(t, false, m)[0]
	v := p.vault
	a := personalEnroll(t, v, "A")
	if _, err := v.BeginPersonalRefresh(ctx, a.RegistrationID, a.Generation); err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return time.Now().Add(3 * time.Minute) }
	p.renewDue(ctx)
	s, err := v.Session(ctx, a.RegistrationID)
	if err != nil || s.State != database.PersonalUnknown || !s.Uncertain || s.Refreshing {
		t.Fatal("unresolved abandoned intent", err)
	}
	if confirmed, err := p.SignOutRegistration(ctx, s.RegistrationID, s.Version); confirmed || err != nil {
		t.Fatal("old credential did not prove revocation", err)
	}
}

func TestPersonalOAuthConflictingRotationIsQuarantined(t *testing.T) {
	ctx := t.Context()
	m := new(personalMockExchange)
	p := personalTestStores(t, false, m)[0]
	v := p.vault
	a, b := personalEnroll(t, v, "first"), personalEnroll(t, v, "second")
	if err := v.SelectRegistration(ctx, a.RegistrationID, a.Version, 0); err != nil {
		t.Fatal(err)
	}
	m.refresh = func(_ context.Context, g database.PersonalGrant) (database.PersonalGrant, error) {
		next := personalReplacement(g)
		next.RefreshToken = b.RefreshToken
		return next, nil
	}
	for range 2 {
		if err := p.WaitForPersonalRefresh(ctx, a.RegistrationID, a.Generation); !errors.Is(err, ErrPersonalUncertain) {
			t.Fatal("conflict was not reported as uncertain", err)
		}
	}
	current, err := v.Session(ctx, a.RegistrationID)
	if err != nil || current.Selected || current.Refreshing || !current.Uncertain || current.State != database.PersonalUnknown || m.n.Load() != 1 {
		t.Fatal("conflicting RT left a live intent or retried a consumed RT", err)
	}
	other, err := v.Session(ctx, b.RegistrationID)
	if err != nil || other.PersonalGrant != b.PersonalGrant || other.State != database.PersonalActive {
		t.Fatal("rotation overwrote another account", err)
	}
}

func TestPersonalOAuthSignOutFencesBeforeLease(t *testing.T) {
	ctx := t.Context()
	m := new(personalMockExchange)
	p := personalTestStores(t, false, m)[0]
	v := p.vault
	a := personalEnroll(t, v, "cleanup")
	if err := v.SelectRegistration(ctx, a.RegistrationID, a.Version, 0); err != nil {
		t.Fatal(err)
	}
	original := p.leases
	p.leases = switchBeforeClaim{original, func() error {
		if _, err := p.SelectedPersonalSession(ctx); !errors.Is(err, database.ErrPersonalInactive) {
			t.Fatal("a new request could obtain credentials after logout began", err)
		}
		return errors.New("lease unavailable")
	}}
	if ok, err := p.SignOutRegistration(ctx, a.RegistrationID, a.Version); ok || !errors.Is(err, database.ErrPersonalBusy) {
		t.Fatal("reported revocation without coordination", err)
	}
	barred, err := v.Session(ctx, a.RegistrationID)
	if err != nil || barred.State != database.PersonalSigningOut || barred.Selected || barred.RefreshToken != a.RefreshToken {
		t.Fatal("failure did not preserve a barred account for cleanup", err)
	}
	if err := p.WaitForPersonalRefresh(ctx, a.RegistrationID, a.Generation); !errors.Is(err, database.ErrPersonalInactive) {
		t.Fatal("barred account admitted renewal", err)
	}
	p.leases = original
	m.revoke = func(_ context.Context, client, rt string) error {
		if client != a.ClientID || rt != a.RefreshToken {
			t.Fatal("wrong token revoked")
		}
		return nil
	}
	if ok, err := p.SignOutRegistration(ctx, a.RegistrationID, barred.Version); !ok || err != nil {
		t.Fatal("retry did not finish cleanup", err)
	}
}

func TestPersonalOAuthShutdownDrainsDetachedRefresh(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	m := new(personalMockExchange)
	p := personalTestStores(t, false, m)[0]
	a := personalEnroll(t, p.vault, "shutdown")
	life, shutdown := context.WithCancel(ctx)
	defer shutdown()
	p.life = life
	started, release := make(chan struct{}), make(chan struct{})
	m.refresh = func(ctx context.Context, g database.PersonalGrant) (database.PersonalGrant, error) {
		close(started)
		<-ctx.Done()
		select {
		case <-release:
			return personalReplacement(g), nil
		case <-time.After(5 * time.Second):
			return database.PersonalGrant{}, ctx.Err()
		}
	}
	waiter, stop := context.WithCancel(ctx)
	defer stop()
	result := make(chan error, 1)
	go func() { result <- p.WaitForPersonalRefresh(waiter, a.RegistrationID, a.Generation) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stop()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	shutdown()
	done := make(chan struct{})
	go func() {
		p.RunPersonalRenewals()
		close(done)
	}()
	select {
	case <-done:
		close(release)
		t.Fatal("shutdown returned while a detached rotation was still pending")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	current, err := p.vault.Session(ctx, a.RegistrationID)
	if err != nil || current.Refreshing || current.Generation != a.Generation+1 || current.RefreshToken == a.RefreshToken {
		t.Fatal("worker did not publish final rotation on shutdown", err)
	}
}

func TestPersonalOAuthCancelAndJoin(t *testing.T) {
	personalContention(t, false, 3)
}
func personalContention(t *testing.T, shared bool, rounds int) {
	m := new(personalMockExchange)
	gate := make(chan chan struct{})
	m.refresh = func(ctx context.Context, g database.PersonalGrant) (database.PersonalGrant, error) {
		done := make(chan struct{})
		select {
		case gate <- done:
		case <-ctx.Done():
			return database.PersonalGrant{}, ctx.Err()
		}
		select {
		case <-done:
			return personalReplacement(g), nil
		case <-ctx.Done():
			return database.PersonalGrant{}, ctx.Err()
		}
	}
	stores := personalTestStores(t, shared, m)
	v := stores[0].vault
	s := personalEnroll(t, v, "shared")
	for n := range rounds {
		k := personalFlightKey{id: s.RegistrationID, generation: s.Generation}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		short, stop := context.WithCancel(ctx)
		results := make(chan error, 100)
		for i := range 100 {
			c := ctx
			if i < 20 {
				c = short
			}
			go func(p *PersonalSessions) { results <- p.WaitForPersonalRefresh(c, k.id, k.generation) }(stores[i%len(stores)])
		}
		var release chan struct{}
		select {
		case release = <-gate:
		case <-ctx.Done():
			stop()
			cancel()
			t.Fatal("no refresh admitted")
		}
		for {
			joined := 0
			for _, p := range stores {
				p.mu.Lock()
				if f := p.flights[k]; f != nil {
					joined += f.waiters
				}
				p.mu.Unlock()
			}
			if joined == 100 {
				break
			}
			if ctx.Err() != nil {
				stop()
				cancel()
				t.Fatal("join timeout", joined)
			}
			time.Sleep(time.Millisecond)
		}
		stop()
		for range 20 {
			select {
			case err := <-results:
				if !errors.Is(err, context.Canceled) {
					t.Fatal("waiter", err)
				}
			case <-ctx.Done():
				cancel()
				t.Fatal("cancel timeout")
			}
		}
		close(release)
		for range 80 {
			select {
			case err := <-results:
				if err != nil {
					t.Fatal("joining", n, err)
				}
			case <-ctx.Done():
				cancel()
				t.Fatal("result timeout")
			}
		}
		cancel()
		fresh, err := v.Session(t.Context(), k.id)
		if err != nil || fresh.Generation != s.Generation+1 || fresh.IDToken != s.IDToken || fresh.RefreshToken == s.RefreshToken || m.n.Load() != int64(n+1) {
			t.Fatal("rotation", n, err, m.n.Load())
		}
		s = fresh
	}
	t.Logf("%d rounds: %d successes, %d cancelled, %d exchanges", rounds, rounds*80, rounds*20, m.n.Load())
}

func TestPersonalOAuthSelectedIsolation(t *testing.T) {
	m := new(personalMockExchange)
	m.refresh = func(_ context.Context, g database.PersonalGrant) (database.PersonalGrant, error) {
		return personalReplacement(g), nil
	}
	p := personalTestStores(t, false, m)[0]
	v := p.vault
	ctx := t.Context()
	accounts := []database.PersonalSession{personalEnroll(t, v, "A"), personalEnroll(t, v, "B"), personalEnroll(t, v, "C")}
	for i := range 300 {
		s := accounts[i%3]
		if err := v.SelectRegistration(ctx, s.RegistrationID, s.Version, int64(i)); err != nil {
			t.Fatal(i, err)
		}
		got, err := p.SelectedPersonalSession(ctx)
		if err != nil || got.AccessToken != s.AccessToken || got.RefreshToken != "" || got.IDToken != "" || got.SelectionVersion != int64(i+1) {
			t.Fatal("selection", i, err)
		}
	}
	p.renewDue(ctx)
	if m.n.Load() != 1 {
		t.Fatal("only the selected expiring session may renew")
	}
	off, err := NewPersonalSessions(ctx, v, p.leases, m, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = off.SelectedPersonalSession(ctx); err == nil {
		t.Fatal("disabled")
	}
	if err = off.WaitForPersonalRefresh(ctx, accounts[0].RegistrationID, 1); err == nil {
		t.Fatal("disabled refresh")
	}
	ok, err := off.SignOutRegistration(ctx, accounts[0].RegistrationID, 1)
	if err != nil || ok {
		t.Fatal("unconfirmed remote sign out", err)
	}
	s, err := v.Session(ctx, accounts[0].RegistrationID)
	if err != nil || s.AccessToken != "" || s.RefreshToken != "" || s.IDToken != "" || s.ClientID != accounts[0].ClientID {
		t.Fatal("cleanup", err)
	}
}

func TestPersonalOAuthOutcomes(t *testing.T) {
	for _, tt := range []struct {
		err      error
		state    string
		attempts int64
	}{
		{ErrPersonalUncertain, database.PersonalUnknown, 1}, {ErrPersonalInvalidGrant, database.PersonalInvalidGrant, 1},
		{ErrPersonalInvalidClient, database.PersonalInvalidClient, 1}, {ErrPersonalNotSent, database.PersonalActive, 2},
	} {
		t.Run(tt.state, func(t *testing.T) {
			m := new(personalMockExchange)
			m.refresh = func(_ context.Context, g database.PersonalGrant) (database.PersonalGrant, error) {
				return database.PersonalGrant{}, tt.err
			}
			p := personalTestStores(t, false, m)[0]
			ctx := t.Context()
			s := personalEnroll(t, p.vault, "one")
			if err := p.WaitForPersonalRefresh(ctx, s.RegistrationID, 1); !errors.Is(err, tt.err) {
				t.Fatal(err)
			}
			got, err := p.vault.Session(ctx, s.RegistrationID)
			if err != nil || got.State != tt.state || got.Refreshing {
				t.Fatal(got.State, err)
			}
			if tt.state == database.PersonalActive {
				// A second independent coordinator must honor the first one's
				// backoff after both proven non-delivery attempts.
				other, err := NewPersonalSessions(ctx, p.vault, p.leases, m, true)
				if err != nil {
					t.Fatal(err)
				}
				if err := other.WaitForPersonalRefresh(ctx, s.RegistrationID, 1); !errors.Is(err, database.ErrPersonalTooEarly) {
					t.Fatal("lost shared non-delivery backoff", err)
				}
			} else {
				_ = p.WaitForPersonalRefresh(ctx, s.RegistrationID, 1)
			}
			if m.n.Load() != tt.attempts {
				t.Fatal("unexpected repeat", m.n.Load())
			}
		})
	}
}

func TestPersonalOAuthLeaseLossAndLateRotation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	m := new(personalMockExchange)
	p := personalTestStores(t, false, m)[0]
	v := p.vault
	a, b := personalEnroll(t, v, "A"), personalEnroll(t, v, "B")
	entered, release := make(chan struct{}), make(chan struct{})
	late := personalReplacement(a.PersonalGrant)
	m.refresh = func(ctx context.Context, g database.PersonalGrant) (database.PersonalGrant, error) {
		if g.ClientID == a.ClientID {
			close(entered)
			select {
			case <-release:
				return late, nil
			case <-ctx.Done():
				return database.PersonalGrant{}, ctx.Err()
			}
		}
		return personalReplacement(g), nil
	}
	var revoked atomic.Bool
	m.revoke = func(_ context.Context, client, rt string) error {
		revoked.Store(client == a.ClientID && rt == late.RefreshToken)
		return nil
	}
	result := make(chan error, 1)
	go func() { result <- p.WaitForPersonalRefresh(ctx, a.RegistrationID, 1) }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := p.WaitForPersonalRefresh(ctx, b.RegistrationID, 1); err != nil {
		t.Fatal("independent account", err)
	}
	// Simulate a different process acquiring a new Redis lease mid-flight.
	if _, err := v.BeginPersonalRefresh(ctx, a.RegistrationID, 1); !errors.Is(err, database.ErrPersonalBusy) {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		ok, err := p.SignOutRegistration(ctx, a.RegistrationID, 1)
		if !ok || err != nil {
			t.Errorf("late revoke: %v", err)
		}
	})
	for {
		current, err := v.Session(ctx, a.RegistrationID)
		if err != nil {
			t.Fatal(err)
		}
		if current.State == database.PersonalSigningOut {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()
	if err := <-result; err == nil || !revoked.Load() {
		t.Fatal("late success published")
	}
	if cur, err := v.Session(ctx, b.RegistrationID); err != nil || cur.State != database.PersonalActive || cur.Generation != 2 {
		t.Fatal("affected other user", err)
	}
	c := personalEnroll(t, v, "stale")
	if _, err := v.BeginPersonalRefresh(ctx, c.RegistrationID, 1); err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return time.Now().Add(3 * time.Minute) }
	if err := p.WaitForPersonalRefresh(ctx, c.RegistrationID, 1); !errors.Is(err, ErrPersonalUncertain) || m.n.Load() != 2 {
		t.Fatal(fmt.Sprint("abandoned round ", err))
	}
}

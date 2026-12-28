package auth

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/cache"
	"github.com/codex2api/database"
)

type failedCodexPublication struct {
	cache.TokenCache
	writes atomic.Int32
}

func (f *failedCodexPublication) SetAccessToken(context.Context, int64, string, time.Duration) error {
	f.writes.Add(1)
	return errors.New("fixture cache unavailable")
}

func waitFixture(t *testing.T, handler http.HandlerFunc) (*Store, *Account, *database.DB) {
	t.Helper()
	t.Setenv("CODEX_HTTP_AUTH_REPLAY", "true")
	s, db, id, _ := codexRefreshFixture(t, handler)
	if err := db.UpdateCredentials(t.Context(), id, map[string]any{"account_id": "workspace"}); err != nil {
		t.Fatal(err)
	}
	if err := s.publishCodexRefresh(t.Context(), s.FindByID(id)); err != nil {
		t.Fatal(err)
	}
	a := s.FindByID(id)
	if !a.CodexCredential().Known() {
		t.Fatal("missing identity")
	}
	return s, a, db
}

func TestCodexRefreshWaitLeaderCancellation(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	s, a, _ := waitFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
		// No new RT is returned.
		w.Write([]byte(`{"access_token":"replacement","expires_in":3600}`))
	})
	failed := &failedCodexPublication{TokenCache: s.tokenCache}
	s.tokenCache = failed
	old := a.CodexCredential()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := s.WaitForFreshCodex(ctx, a, old); done <- err }()
	select {
	case <-entered:
	case err := <-done:
		close(release)
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("worker not started")
	}
	cancel()
	err := <-done
	short, stop := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer stop()
	_, timeout := s.WaitForFreshCodex(short, a, old)
	close(release)
	next, e := s.WaitForFreshCodex(t.Context(), a, old)
	if !errors.Is(err, context.Canceled) || !errors.Is(timeout, context.DeadlineExceeded) || e != nil || calls.Load() != 1 || failed.writes.Load() == 0 || next.Stamp.RT != old.Stamp.RT || !next.replaces(old) {
		t.Fatalf("leader=%v timeout=%v follower=%v calls=%d writes=%d", err, timeout, e, calls.Load(), failed.writes.Load())
	}
}

func TestCodexRefreshWaitIdentity(t *testing.T) {
	s, a, db := waitFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected exchange") })
	old := a.CodexCredential()
	if err := db.UpdateCredentials(t.Context(), a.ID(), map[string]any{"access_token": "admin", "account_id": "other"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WaitForFreshCodex(t.Context(), a, old); err == nil {
		t.Fatal("cross-account result")
	}
	s.RecordCodexUnauthorizedIfCurrent(a, old)
	row, err := db.GetAccountByID(t.Context(), a.ID())
	if err != nil || row.CooldownReason != "" || !row.Enabled {
		t.Fatal("late 401 changed replacement")
	}
	next := old
	next.Stamp.Generation++
	if next.replaces(old) {
		t.Fatal("generation alone accepted")
	}
}

func TestCodexRefreshWaitRetryLimit(t *testing.T) {
	var calls atomic.Int32
	s, a, _ := waitFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(429)
		w.Write([]byte(`{"error":"temporarily_unavailable"}`))
	})
	old := a.CodexCredential()
	if _, err := s.WaitForFreshCodex(t.Context(), a, old); err == nil {
		t.Fatal("unexpected success")
	}
	_, err := s.WaitForFreshCodex(t.Context(), a, old)
	if !errors.Is(err, database.ErrCodexRefreshBackoff) || calls.Load() != 3 {
		t.Fatalf("calls=%d err=%v", calls.Load(), err)
	}
}

func TestCodexRefreshWaitATOnly(t *testing.T) {
	s, a, db := waitFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("AT only attempted OAuth") })
	ctx := t.Context()
	if err := db.UpdateCredentials(ctx, a.ID(), map[string]any{"refresh_token": ""}); err != nil {
		t.Fatal(err)
	}
	if err := s.publishCodexRefresh(ctx, a); err != nil {
		t.Fatal(err)
	}
	old := a.CodexCredential()
	if old.CanRefresh {
		t.Fatal("fixture retained RT")
	}
	if _, err := s.WaitForFreshCodex(ctx, a, old); err == nil {
		t.Fatal("reused rejected AT")
	}
	if err := db.UpdateCredentials(ctx, a.ID(), map[string]any{"access_token": "new", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	next, err := s.WaitForFreshCodex(ctx, a, old)
	if err != nil || !s.CodexCanResume(ctx, a, next, 0, nil) {
		t.Fatal("replacement unavailable", err)
	}
	if err = db.SetAccountEnabled(ctx, a.ID(), false); err != nil {
		t.Fatal(err)
	}
	if s.CodexCanResume(ctx, a, next, 0, nil) {
		t.Fatal("disabled account resumed")
	}
}

func TestCodexRefreshWaitSessionExcluded(t *testing.T) {
	a := &Account{DBID: 1, AccountID: "fixture", AccessToken: "old", SessionToken: "session"}
	if a.CodexCredential().Known() {
		t.Fatal("session route opted into recovery")
	}
}

func TestCodexRefreshWaitReplacementDuringFailure(t *testing.T) {
	for _, kind := range []string{"permanent", "uncertain"} {
		t.Run(kind, func(t *testing.T) {
			var db *database.DB
			var a *Account
			started := make(chan struct{})
			store, account, handle := waitFixture(t, func(w http.ResponseWriter, r *http.Request) {
				<-started
				if err := db.UpdateCredentials(t.Context(), a.ID(), map[string]any{"access_token": "replacement", "refresh_token": "replacement-rt", "expires_at": time.Now().Add(time.Second).Format(time.RFC3339)}); err != nil {
					t.Error(err)
				}
				if kind == "permanent" {
					w.WriteHeader(400)
					w.Write([]byte(`{"error":"invalid_grant"}`))
					return
				}
				w.Write([]byte(`{}`))
			})
			db, a = handle, account
			close(started)
			_, err := store.WaitForFreshCodex(t.Context(), a, a.CodexCredential())
			if err == nil {
				t.Fatal("unsafe replacement accepted")
			}
			row, err := db.GetAccountByID(t.Context(), a.ID())
			if err != nil || row.Status != "active" || row.CooldownReason != "" || row.GetCredential("access_token") != "replacement" || !a.IsAvailable() {
				t.Fatal("stale failure penalized replacement")
			}
		})
	}
}

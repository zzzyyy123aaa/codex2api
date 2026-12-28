package database

import (
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCodexRefreshOutcomeRestart(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			dsn := filepath.Join(t.TempDir(), "outcomes.db")
			if driver == "postgres" {
				dsn = os.Getenv("CODEX2API_TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("requires disposable PostgreSQL")
				}
			}
			open := func() *DB {
				db, err := New(driver, dsn)
				if err != nil {
					t.Fatal(err)
				}
				return db
			}
			ctx := t.Context()
			db := open()
			defer func() { db.Close() }()
			rt := uuid.NewString()
			var ids []int64
			for range 2 {
				id, err := db.InsertAccountWithCredentials(ctx, "fixture", map[string]any{"access_token": "old", "refresh_token": rt}, "")
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, id)
			}
			row, err := db.GetAccountByID(ctx, ids[0])
			if err != nil {
				t.Fatal(err)
			}
			gen := row.CredentialGeneration
			for _, ttl := range []time.Duration{-time.Second, time.Minute} {
				attempt, err := db.BeginCodexRefresh(ctx, row.ID, gen, rt)
				if err != nil {
					t.Fatal(err)
				}
				if err = db.FailCodexRefresh(ctx, attempt, "temporary", false, ttl); err != nil {
					t.Fatal(err)
				}
				db.Close()
				db = open()
				for _, id := range ids {
					err = db.CheckCodexRefreshBackoff(ctx, id, gen, "old")
					if ttl < 0 && err != nil || ttl > 0 && !errors.Is(err, ErrCodexRefreshBackoff) {
						t.Fatalf("ttl %v: %v", ttl, err)
					}
					if err = db.CheckCodexRefreshBackoff(ctx, id, gen, "replacement"); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

func TestCodexRefreshStaleFailure(t *testing.T) {
	db, err := New("sqlite", filepath.Join(t.TempDir(), "late.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	id, err := db.InsertAccountWithCredentials(ctx, "fixture", map[string]any{"refresh_token": "fixture-rt", "access_token": "a"}, "")
	if err != nil {
		t.Fatal(err)
	}
	row, err := db.GetAccountByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	begin := func() *CodexRefreshAttempt {
		a, e := db.BeginCodexRefresh(ctx, id, row.CredentialGeneration, "fixture-rt")
		if e != nil {
			t.Fatal(e)
		}
		return a
	}
	first := begin()
	if err = db.FailCodexRefresh(ctx, first, "first", false, -time.Second); err != nil {
		t.Fatal(err)
	}
	second := begin()
	_ = db.FailCodexRefresh(ctx, first, "late", false, time.Hour)
	if err = db.CheckCodexRefreshBackoff(ctx, id, row.CredentialGeneration, "a"); err != nil {
		t.Fatal("late failure corrupted new round", err)
	}
	if _, err = db.FinishCodexRefresh(ctx, second, map[string]any{"access_token": "b"}); err != nil {
		t.Fatal(err)
	}
}

func TestCodexRefreshAdmissionFence(t *testing.T) {
	db, err := New("sqlite", filepath.Join(t.TempDir(), "admission.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	id, err := db.InsertAccountWithCredentials(ctx, "fixture", map[string]any{"account_id": "primary", "refresh_token": "fixture-rt", "access_token": "a"}, "")
	if err != nil {
		t.Fatal(err)
	}
	row, err := db.GetAccountByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	b := CodexBearer{ID: id, Generation: row.CredentialGeneration, AccountID: "primary", Workspace: "primary", AT: sha256.Sum256([]byte("a")), RT: sha256.Sum256([]byte("fixture-rt"))}
	if err = db.SetAccountEnabled(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	begin := func() (*CodexRefreshAttempt, error) { return db.BeginCheckedCodexRefresh(ctx, b, "fixture-rt", true) }
	if _, err = begin(); !errors.Is(err, ErrCodexCredentialsChanged) {
		t.Fatalf("disabled: %v", err)
	}
	if err = db.SetAccountEnabled(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	b.Workspace = "wrong"
	if _, err = begin(); !errors.Is(err, ErrCodexCredentialsChanged) {
		t.Fatalf("workspace: %v", err)
	}
	b.Workspace = "primary"
	attempt, err := begin()
	if err != nil {
		t.Fatal(err)
	}
	if err = db.FailCodexRefresh(ctx, attempt, "temporary", false, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err = begin(); !errors.Is(err, ErrCodexRefreshBackoff) {
		t.Fatalf("backoff: %v", err)
	}
}

func TestCodexRefreshCannotRestoreAutoCleanedAccount(t *testing.T) {
	db, err := New("sqlite", filepath.Join(t.TempDir(), "removed.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	id, err := db.InsertAccountWithCredentials(ctx, "fixture", map[string]any{"refresh_token": "fixture-rt", "access_token": "a"}, "")
	if err != nil {
		t.Fatal(err)
	}
	row, err := db.GetAccountByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := db.BeginCodexRefresh(ctx, id, row.CredentialGeneration, "fixture-rt")
	if err != nil {
		t.Fatal(err)
	}
	if err = db.SetError(ctx, id, "deleted"); err != nil {
		t.Fatal(err)
	}
	published, err := db.FinishCodexRefresh(ctx, attempt, map[string]any{"access_token": "b"})
	if err != nil || len(published) != 0 {
		t.Fatalf("published removed route: %v %v", published, err)
	}
	row, err = db.GetAccountByIDIncludingDeleted(ctx, id)
	if err != nil || row.ErrorMessage != "deleted" || row.GetCredential("access_token") != "a" {
		t.Fatal("removed account resurrected")
	}
}

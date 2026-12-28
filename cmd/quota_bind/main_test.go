package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
)

func TestQuotaBindOperator(t *testing.T) {
	const input = `{"attempt_id":"dispatch","account_id":12,"expected_version":0,"workspace":"team","subscription_id":"shared","windows":["5h","long"]}`
	for _, raw := range []string{input + input, input + strings.Repeat(" ", 8192), strings.Replace(input, "expected_version", "unknown", 1), strings.Replace(input, "0,", "null,", 1), strings.Replace(input, "12,", "12,\"registration_id\":\"ambiguous\",", 1)} {
		if _, err := readMapping(strings.NewReader(raw)); err == nil {
			t.Fatal("invalid mapping accepted")
		}
	}
	m, err := readMapping(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	db, err := database.New("sqlite", filepath.Join(t.TempDir(), "bind.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	ref := auth.QuotaCredentialRef(database.CodexBearer{ID: 12, AccountID: "owner", Workspace: "team"})
	before := time.Now().Add(-time.Minute)
	if err = db.StartQuotaAttempt(ctx, database.QuotaAttempt{ID: "dispatch", LogicalID: "logical", Ref: ref, StartedAt: before}, nil); err != nil {
		t.Fatal(err)
	}
	bad := m
	bad.AccountID = 11
	if bind(ctx, db, bad) == nil {
		t.Fatal("different account")
	}
	bad = m
	bad.Workspace = "elsewhere"
	if bind(ctx, db, bad) == nil {
		t.Fatal("different workspace")
	}
	if err = bind(ctx, db, m); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(bind(ctx, db, m), database.ErrQuotaConflict) {
		t.Fatal("stale update")
	}
	want, err := auth.ResolveQuotaSubject(ref, auth.QuotaEvidence{Basis: "admin", SubscriptionID: "shared", Workspace: "team"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := db.QuotaBindingAt(ctx, want.SourceKey, time.Now())
	if err != nil || b.Version != 1 || b.Subject != want.Subject || len(b.Windows) != 2 || !b.ValidFrom.After(before) {
		t.Fatalf("binding mismatch %v", err)
	}
	if _, err = db.QuotaBindingAt(ctx, want.SourceKey, before); err == nil {
		t.Fatal("retroactive attribution")
	}
}

package database

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func personalCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func personalWant(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func personalTestKeys() PersonalKeys {
	return PersonalKeys{Current: "one", Keys: map[string][]byte{"one": bytes.Repeat([]byte{1}, 32)}, Fingerprint: bytes.Repeat([]byte{3}, 32)}
}

func personalTestGrant(id string) PersonalGrant {
	return PersonalGrant{
		Issuer: "https://auth.openai.com", ClientID: "client-" + id, Subject: "same-subject",
		AccessToken: "synthetic-access-" + id, RefreshToken: "synthetic-refresh-" + id, IDToken: "synthetic-id-" + id,
		Scope: "openid resource.invoke chatgpt.tokens.use.direct", ExpiresAt: time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond),
	}
}

func personalTestDB(t *testing.T, driver string) *DB {
	t.Helper()
	dsn, schema := filepath.Join(t.TempDir(), "private.db"), ""
	if driver == "postgres" {
		raw := os.Getenv("PERSONAL_TEST_POSTGRES")
		if raw == "" {
			t.Skip("requires isolated PERSONAL_TEST_POSTGRES")
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
			t.Fatal("expected private PostgreSQL URL")
		}
		schema = "personal_db_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		conn, err := sql.Open("pgx", raw)
		personalCheck(t, err)
		t.Cleanup(func() { conn.Close() })
		// Never target pre-existing schemas. Always qualify destructive DDL
		// with the exact random schema this test just created.
		_, err = conn.ExecContext(t.Context(), "CREATE SCHEMA "+quotePostgresIdent(schema))
		personalCheck(t, err)
		t.Cleanup(func() {
			_, err := conn.Exec("DROP SCHEMA " + quotePostgresIdent(schema) + " CASCADE")
			personalCheck(t, err)
		})
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		dsn = u.String()
	}
	db, err := New(driver, dsn, schema)
	personalCheck(t, err)
	t.Cleanup(func() { db.Close() })
	db.conn.SetMaxOpenConns(8)
	return db
}

func TestPersonalOAuthVault(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := personalTestDB(t, driver)
			ctx := t.Context()
			// Preserve a heterogeneous old catalog while applying the
			// incremental migration twice. The fixture belongs to this test.
			var old []*AccountRow
			for _, pair := range [][2]string{{"openai", "oauth"}, {"openai", "at"}, {"openai", "rt"}, {"openai", "session"}, {"openai", "agent_identity"}, {"openai", "api"}, {"deepseek", "provider_api"}} {
				id, err := db.InsertAccountWithUpstream(ctx, "old", pair[0], pair[1], map[string]interface{}{"test": "old-" + pair[1]}, "")
				personalCheck(t, err)
				row, err := db.GetAccountByID(ctx, id)
				personalCheck(t, err)
				old = append(old, row)
			}
			prefix := ""
			if driver == "postgres" {
				var schema string
				personalCheck(t, db.conn.QueryRowContext(ctx, "SELECT current_schema()").Scan(&schema))
				if !strings.HasPrefix(schema, "personal_db_") {
					t.Fatal("not a private schema")
				}
				prefix = quotePostgresIdent(schema) + "."
			}
			for _, table := range []string{"personal_oauth_sessions", "personal_oauth_registrations", "personal_oauth_transfers", "personal_oauth_hosts"} {
				_, err := db.conn.ExecContext(ctx, "DROP TABLE "+prefix+table)
				personalCheck(t, err)
			}
			personalCheck(t, db.migratePersonalOAuth(ctx))
			personalCheck(t, db.migratePersonalOAuth(ctx))
			before, err := db.SchedulerOutboxHighWatermark(ctx)
			personalCheck(t, err)
			for _, tc := range []struct {
				name string
				run  func(*testing.T, *PersonalVault)
			}{
				{"transfer", personalTestTransfer}, {"selection", personalTestSelection}, {"keys", personalTestEncryption}, {"refresh", personalTestRefresh},
				{"binding", personalTestBinding}, {"reauthorization", personalTestReauthorization},
			} {
				t.Run(tc.name, func(t *testing.T) {
					v, err := NewPersonalVault(t.Context(), db, tc.name, "main", uuid.New().URN(), personalTestKeys())
					personalCheck(t, err)
					if v.Shared() != (driver == "postgres") {
						t.Fatal("driver mismatch")
					}
					tc.run(t, v)
				})
			}
			personalCheck(t, db.migratePersonalOAuth(ctx))
			after, err := db.SchedulerOutboxHighWatermark(ctx)
			personalCheck(t, err)
			if after != before {
				t.Fatal("personal session published to old outbox")
			}
			for _, before := range old {
				after, err := db.GetAccountByID(ctx, before.ID)
				personalCheck(t, err)
				if !reflect.DeepEqual(before, after) {
					t.Fatal("legacy account changed")
				}
			}
			var rows, providers int
			personalCheck(t, db.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM accounts").Scan(&rows))
			personalCheck(t, db.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM provider_resources").Scan(&providers))
			if rows != len(old) || providers != 0 {
				t.Fatal("legacy catalog contamination")
			}
		})
	}
}

func personalTestImport(t *testing.T, v *PersonalVault, g PersonalGrant) PersonalSession {
	t.Helper()
	ctx := t.Context()
	ticket, err := v.BeginTransfer(ctx, "", 0)
	personalCheck(t, err)
	r, err := v.CommitTransfer(ctx, ticket, "demo", g)
	personalCheck(t, err)
	s, err := v.Session(ctx, r.RegistrationID)
	personalCheck(t, err)
	return s
}

func personalTestBinding(t *testing.T, v *PersonalVault) {
	ctx := t.Context()
	a := personalTestImport(t, v, personalTestGrant("binding-a"))
	b := personalTestImport(t, v, personalTestGrant("binding-b"))
	open := func() (*PersonalVault, error) {
		return NewPersonalVault(ctx, v.db, v.owner, v.environment, v.hostID, personalTestKeys())
	}
	personalCheck(t, v.SelectRegistration(ctx, a.RegistrationID, a.Version, 0))
	// A change to the shared selection must not redirect the next request
	// to B, whose own ciphertext is entirely authentic.
	_, err := v.db.conn.ExecContext(ctx, `UPDATE personal_oauth_hosts SET selected_id=$1 WHERE owner=$2`, b.RegistrationID, v.owner)
	personalCheck(t, err)
	_, err = v.List(ctx)
	personalWant(t, err, ErrPersonalKey)
	_, err = v.Session(ctx, b.RegistrationID)
	personalWant(t, err, ErrPersonalKey)
	_, err = v.BeginTransfer(ctx, "", 0)
	personalWant(t, err, ErrPersonalKey)
	_, err = open()
	personalWant(t, err, ErrPersonalKey)
	// Before this review, 1.8 only bound the stable host identity. Upgrade
	// that format by invalidating the old selection. Do not re-sign B.
	legacy := v.digest("host", v.owner, v.environment, v.hostID)
	_, err = v.db.conn.ExecContext(ctx, `UPDATE personal_oauth_hosts SET key_check=$1 WHERE owner=$2`, legacy, v.owner)
	personalCheck(t, err)
	v, err = open()
	personalCheck(t, err)
	for _, old := range []PersonalSession{a, b} {
		cur, err := v.Session(ctx, old.RegistrationID)
		personalCheck(t, err)
		if cur.Selected || cur.SelectionVersion != 2 || old.PersonalGrant != cur.PersonalGrant || old.Generation != cur.Generation {
			t.Fatal("upgrading an unsigned selection changed a credential or selected an account")
		}
	}
	personalWant(t, v.SelectRegistration(ctx, a.RegistrationID, a.Version, 1), ErrPersonalConflict)
	personalCheck(t, v.SelectRegistration(ctx, a.RegistrationID, a.Version, 2))
	v, err = open()
	personalCheck(t, err)
	selected, err := v.Session(ctx, a.RegistrationID)
	personalCheck(t, err)
	if !selected.Selected || selected.SelectionVersion != 3 {
		t.Fatal("authenticated selection did not survive restart")
	}
	out, err := v.BeginSignOut(ctx, a.RegistrationID, a.Version)
	personalCheck(t, err)
	personalCheck(t, v.FinishSignOut(ctx, a.RegistrationID, out.Version))
	gone, err := v.Session(ctx, a.RegistrationID)
	personalCheck(t, err)
	if gone.State != PersonalSignedOut || gone.ClientID != a.ClientID || gone.Subject != a.Subject {
		t.Fatal("verified registration not retained")
	}
	relog, err := v.BeginTransfer(ctx, gone.RegistrationID, gone.Version)
	personalCheck(t, err)
	wrong := a.PersonalGrant
	wrong.Subject = "other-identity"
	_, err = v.db.conn.ExecContext(ctx, `UPDATE personal_oauth_registrations SET subject=$1 WHERE registration_id=$2`, wrong.Subject, gone.RegistrationID)
	personalCheck(t, err)
	_, err = v.CommitTransfer(ctx, relog, "ignored", wrong)
	personalWant(t, err, ErrPersonalKey)
	// A pre-review, unsigned signed-out identity cannot be trusted either.
	_, err = v.db.conn.ExecContext(ctx, `UPDATE personal_oauth_sessions SET key_id='' WHERE registration_id=$1`, gone.RegistrationID)
	personalCheck(t, err)
	_, err = open()
	personalCheck(t, err)
	_, err = v.BeginTransfer(ctx, gone.RegistrationID, gone.Version)
	personalWant(t, err, ErrPersonalKey)
	_, err = v.Session(ctx, b.RegistrationID)
	personalCheck(t, err)
}

func personalTestReauthorization(t *testing.T, v *PersonalVault) {
	ctx := t.Context()
	a := personalTestImport(t, v, personalTestGrant("unresolved"))
	lease, err := v.BeginPersonalRefresh(ctx, a.RegistrationID, a.Generation)
	personalCheck(t, err)
	_, err = v.FinishPersonalRefresh(ctx, lease, PersonalGrant{}, PersonalUnknown)
	personalCheck(t, err)
	ticket, err := v.BeginTransfer(ctx, a.RegistrationID, a.Version)
	personalCheck(t, err)
	_, err = v.CommitTransfer(ctx, ticket, "ignored", a.PersonalGrant)
	personalWant(t, err, ErrPersonalConflict)
	blocked, err := v.Session(ctx, a.RegistrationID)
	personalCheck(t, err)
	if !blocked.Uncertain || blocked.State != PersonalUnknown {
		t.Fatal("replaying an ambiguous RT reactivated the account")
	}
	personalCheck(t, v.DisableRegistration(ctx, blocked.RegistrationID, blocked.Version))
	stopped, err := v.Session(ctx, a.RegistrationID)
	personalCheck(t, err)
	ticket, err = v.BeginTransfer(ctx, stopped.RegistrationID, stopped.Version)
	personalCheck(t, err)
	personalCheck(t, v.DisableRegistration(ctx, stopped.RegistrationID, stopped.Version))
	g := a.PersonalGrant
	g.RefreshToken = "synthetic-new-authorization"
	_, err = v.CommitTransfer(ctx, ticket, "ignored", g)
	personalWant(t, err, ErrPersonalTicket)
	ticket, err = v.BeginTransfer(ctx, stopped.RegistrationID, stopped.Version)
	personalCheck(t, err)
	_, err = v.CommitTransfer(ctx, ticket, "ignored", g)
	personalCheck(t, err)
	s, err := v.Session(ctx, a.RegistrationID)
	personalCheck(t, err)
	if s.Uncertain || s.State != PersonalActive || s.Selected || s.RefreshToken != g.RefreshToken {
		t.Fatal("verified reauthorization did not replace disabled session")
	}
}

func personalTestTransfer(t *testing.T, v *PersonalVault) {
	ctx := t.Context()
	clock := time.Now()
	v.now = func() time.Time { return clock }
	grant := personalTestGrant("transfer")
	ticket, err := v.BeginTransfer(ctx, "", 0)
	personalCheck(t, err)
	foreign, err := NewPersonalVault(ctx, v.db, "other", "main", uuid.New().URN(), personalTestKeys())
	personalCheck(t, err)
	_, err = foreign.CommitTransfer(ctx, ticket, "demo", grant)
	personalWant(t, err, ErrPersonalTicket)
	for _, change := range []func(*PersonalTicket){
		func(t *PersonalTicket) { t.Owner = "other" },
		func(t *PersonalTicket) { t.HostID = uuid.New().URN() },
		func(t *PersonalTicket) { t.Version++ },
		func(t *PersonalTicket) { t.Secret = "not-the-secret" },
		func(t *PersonalTicket) { t.ExpiresAt = t.ExpiresAt.Add(time.Minute) },
	} {
		bad := ticket
		change(&bad)
		_, err = v.VerifyTransfer(ctx, bad)
		personalWant(t, err, ErrPersonalTicket)
		_, err = v.CommitTransfer(ctx, bad, "demo", grant)
		personalWant(t, err, ErrPersonalTicket)
	}
	clock = clock.Add(5 * time.Minute)
	_, err = v.CommitTransfer(ctx, ticket, "demo", grant)
	personalWant(t, err, ErrPersonalTicket)
	r, err := v.TransferStatus(ctx, ticket.ID)
	personalCheck(t, err)
	if r.Status != "expired" {
		t.Fatal("expired ticket reactivated")
	}
	ticket, err = v.BeginTransfer(ctx, "", 0)
	personalCheck(t, err)
	r, err = v.CancelTransfer(ctx, ticket.ID)
	personalCheck(t, err)
	if r.Status != "cancelled" {
		t.Fatal("cancellation failed")
	}
	_, err = v.CommitTransfer(ctx, ticket, "demo", grant)
	personalWant(t, err, ErrPersonalTicket)
	ticket, err = v.BeginTransfer(ctx, "", 0)
	personalCheck(t, err)
	_, err = v.CommitTransfer(ctx, ticket, grant.RefreshToken, grant)
	personalWant(t, err, ErrPersonalConflict)
	r, err = v.TransferStatus(ctx, ticket.ID)
	personalCheck(t, err)
	if r.Status != "pending" {
		t.Fatal("failed commit consumed transfer")
	}
	var wg sync.WaitGroup
	receipts := make([]PersonalReceipt, 100)
	for i := range receipts {
		wg.Go(func() {
			var err error
			receipts[i], err = v.CommitTransfer(ctx, ticket, "demo", grant)
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	r, err = v.TransferStatus(ctx, ticket.ID)
	personalCheck(t, err)
	if r.Status != "committed" || r.Version != 1 {
		t.Fatal("lost receipt")
	}
	if got, err := v.VerifyTransfer(ctx, ticket); err != nil || got != r {
		t.Fatal("idempotency lost on preflight")
	}
	for _, receipt := range receipts {
		if receipt != r {
			t.Fatal("replay produced another receipt")
		}
	}
	list, err := v.List(ctx)
	personalCheck(t, err)
	if len(list) != 1 || list[0].Generation != 1 || list[0].Selected || list[0].AccessToken != "" || list[0].Subject != "" {
		t.Fatal("transfer not isolated")
	}
	_, err = foreign.Session(ctx, r.RegistrationID)
	personalWant(t, err, ErrPersonalInactive)
	personalWant(t, foreign.DisableRegistration(ctx, r.RegistrationID, 1), ErrPersonalInactive)
	_, err = foreign.TransferStatus(ctx, ticket.ID)
	personalWant(t, err, ErrPersonalTicket)
	replay, err := v.CancelTransfer(ctx, ticket.ID)
	personalCheck(t, err)
	if replay != r {
		t.Fatal("committed transfer cancelled")
	}
	clock = clock.Add(time.Hour)
	replay, err = v.CommitTransfer(ctx, ticket, "ignored", PersonalGrant{})
	personalCheck(t, err)
	if replay != r {
		t.Fatal("committed transfer replay mutated state")
	}
}

func personalTestSelection(t *testing.T, v *PersonalVault) {
	ctx := t.Context()
	var sessions []PersonalSession
	for _, id := range []string{"a", "b", "c"} {
		g := personalTestGrant(id)
		if id == "c" {
			g.Subject = "another-subject"
		}
		sessions = append(sessions, personalTestImport(t, v, g))
	}
	var selection int64
	for range 100 {
		for _, s := range sessions {
			personalCheck(t, v.SelectRegistration(ctx, s.RegistrationID, s.Version, selection))
			selection++
			got, err := v.Session(ctx, s.RegistrationID)
			personalCheck(t, err)
			if !got.Selected || got.SelectionVersion != selection || got.PersonalGrant != s.PersonalGrant {
				t.Fatal("wrong account selected")
			}
		}
	}
	s := sessions[2]
	personalWant(t, v.SelectRegistration(ctx, s.RegistrationID, s.Version, selection-1), ErrPersonalConflict)
	ticket, err := v.BeginTransfer(ctx, s.RegistrationID, s.Version)
	personalCheck(t, err)
	for _, mutate := range []func(*PersonalGrant){
		func(g *PersonalGrant) { g.Subject = "unrelated" },
		func(g *PersonalGrant) { g.ClientID = "different" },
		func(g *PersonalGrant) { g.Issuer = "https://untrusted.invalid" },
		func(g *PersonalGrant) { g.ClientID = "dynamic_agent_client" },
		func(g *PersonalGrant) { g.RefreshToken = sessions[0].RefreshToken },
	} {
		bad := s.PersonalGrant
		mutate(&bad)
		_, err := v.CommitTransfer(ctx, ticket, "test", bad)
		personalWant(t, err, ErrPersonalConflict)
	}
	got, err := v.Session(ctx, s.RegistrationID)
	personalCheck(t, err)
	if got.PersonalGrant != s.PersonalGrant || !got.Selected || got.Version != 1 {
		t.Fatal("bad grant replaced active session")
	}
	newGrant := s.PersonalGrant
	newGrant.RefreshToken = "synthetic-rotated"
	r, err := v.CommitTransfer(ctx, ticket, "ignored", newGrant)
	personalCheck(t, err)
	got, err = v.Session(ctx, s.RegistrationID)
	personalCheck(t, err)
	if r.Version != 2 || got.Selected || got.Generation != 2 || got.SelectionVersion != selection+1 || got.Label != s.Label || got.PersonalGrant != newGrant {
		t.Fatal("reauthorization")
	}
	dup, err := v.BeginTransfer(ctx, "", 0)
	personalCheck(t, err)
	_, err = v.CommitTransfer(ctx, dup, "duplicate", newGrant)
	personalWant(t, err, ErrPersonalConflict)
	restricted := personalTestGrant("restricted")
	restricted.Scope = "openid profile"
	limited := personalTestImport(t, v, restricted)
	if limited.State != PersonalRestricted {
		t.Fatal("missing scope granted access")
	}
	personalWant(t, v.SelectRegistration(ctx, limited.RegistrationID, limited.Version, limited.SelectionVersion), ErrPersonalInactive)
	_, err = v.BeginPersonalRefresh(ctx, limited.RegistrationID, limited.Generation)
	personalWant(t, err, ErrPersonalInactive)
	personalCheck(t, v.SelectRegistration(ctx, got.RegistrationID, got.Version, got.SelectionVersion))
	personalCheck(t, v.DisableRegistration(ctx, got.RegistrationID, got.Version))
	stopped, err := v.Session(ctx, got.RegistrationID)
	personalCheck(t, err)
	if stopped.State != PersonalDisabled || stopped.Selected {
		t.Fatal("disable failed")
	}
	personalWant(t, v.SelectRegistration(ctx, stopped.RegistrationID, stopped.Version, stopped.SelectionVersion), ErrPersonalInactive)
}

func personalTestEncryption(t *testing.T, v *PersonalVault) {
	ctx := t.Context()
	s := personalTestImport(t, v, personalTestGrant("keys"))
	other := personalTestImport(t, v, personalTestGrant("other-keys"))
	open := func(keys PersonalKeys) (*PersonalVault, error) {
		return NewPersonalVault(ctx, v.db, v.owner, v.environment, v.hostID, keys)
	}
	_, err := open(PersonalKeys{})
	personalWant(t, err, ErrPersonalKey)
	bad := personalTestKeys()
	bad.Fingerprint = bytes.Repeat([]byte{4}, 32)
	_, err = open(bad)
	personalWant(t, err, ErrPersonalKey)
	_, err = NewPersonalVault(ctx, v.db, v.owner, v.environment, uuid.New().URN(), personalTestKeys())
	personalWant(t, err, ErrPersonalConflict)
	otherHost, err := NewPersonalVault(ctx, v.db, v.owner, "other", uuid.New().URN(), personalTestKeys())
	personalCheck(t, err)
	_, err = otherHost.Session(ctx, s.RegistrationID)
	personalWant(t, err, ErrPersonalInactive)
	keyring := personalTestKeys()
	keyring.Keys["two"] = bytes.Repeat([]byte{2}, 32)
	keyring.Current = "two"
	rotated, err := open(keyring)
	personalCheck(t, err)
	personalCheck(t, rotated.Rewrap(ctx, s.RegistrationID, s.Version))
	_, err = v.Session(ctx, s.RegistrationID)
	personalWant(t, err, ErrPersonalKey)
	delete(keyring.Keys, "one")
	current, err := open(keyring)
	personalCheck(t, err)
	got, err := current.Session(ctx, s.RegistrationID)
	personalCheck(t, err)
	if got != s {
		t.Fatal("key rotation changed authorization")
	}
	_, err = current.Session(ctx, other.RegistrationID)
	personalWant(t, err, ErrPersonalKey)
	personalCheck(t, rotated.Rewrap(ctx, other.RegistrationID, other.Version))
	ticket, err := current.BeginTransfer(ctx, "", 0)
	personalCheck(t, err)
	var at, rt, id, fp, digest string
	personalCheck(t, v.db.conn.QueryRowContext(ctx, `SELECT encrypted_at,encrypted_rt,encrypted_id,rt_fingerprint FROM personal_oauth_sessions
        WHERE registration_id=$1`, s.RegistrationID).Scan(&at, &rt, &id, &fp))
	personalCheck(t, v.db.conn.QueryRowContext(ctx, `SELECT ticket_digest FROM personal_oauth_transfers
        WHERE transfer_id=$1`, ticket.ID).Scan(&digest))
	public, err := json.Marshal(s)
	personalCheck(t, err)
	scan := strings.Join([]string{at, rt, id, fp, digest, string(public), fmt.Sprintf("%v %#v %+v %#v", s, s, ticket, ticket)}, " ")
	for _, secret := range []string{s.AccessToken, s.RefreshToken, s.IDToken, ticket.Secret} {
		if strings.Contains(scan, secret) {
			t.Fatal("plaintext disclosure")
		}
	}
	for _, query := range []string{
		`UPDATE personal_oauth_sessions SET encrypted_rt=encrypted_at WHERE registration_id=$1`,
		`UPDATE personal_oauth_sessions SET encrypted_at=(SELECT encrypted_at FROM personal_oauth_sessions WHERE registration_id=$1) WHERE registration_id=$2`,
		`UPDATE personal_oauth_sessions SET generation=generation+1 WHERE registration_id=$1`,
		`UPDATE personal_oauth_sessions SET scope='unauthorized' WHERE registration_id=$1`,
		`UPDATE personal_oauth_sessions SET encrypted_id='' WHERE registration_id=$1`,
		`UPDATE personal_oauth_sessions SET rt_fingerprint=NULL WHERE registration_id=$1`,
	} {
		err := v.db.withWriteTx(ctx, func(tx *sql.Tx) error {
			args := []any{s.RegistrationID}
			if strings.Contains(query, "$2") {
				args = []any{other.RegistrationID, s.RegistrationID}
			}
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				return err
			}
			_, err := current.session(ctx, tx, s.RegistrationID)
			return err
		})
		personalWant(t, err, ErrPersonalKey)
	}
}

func personalTestRefresh(t *testing.T, v *PersonalVault) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	v.now = func() time.Time { return now }
	g := personalTestGrant("refresh")
	g.EarliestRefreshAt = now.Add(time.Minute + time.Nanosecond)
	s := personalTestImport(t, v, g)
	id := s.RegistrationID
	_, err := v.BeginPersonalRefresh(ctx, id, s.Generation)
	personalWant(t, err, ErrPersonalTooEarly)
	now = g.EarliestRefreshAt.Truncate(time.Millisecond)
	_, err = v.BeginPersonalRefresh(ctx, id, s.Generation)
	personalWant(t, err, ErrPersonalTooEarly)
	now = now.Add(time.Millisecond)
	ticket, err := v.BeginTransfer(ctx, id, s.Version)
	personalCheck(t, err)
	lease, err := v.BeginPersonalRefresh(ctx, id, s.Generation)
	personalCheck(t, err)
	_, err = v.BeginPersonalRefresh(ctx, id, s.Generation)
	personalWant(t, err, ErrPersonalBusy)
	_, err = v.FinishPersonalRefresh(ctx, lease, PersonalGrant{}, PersonalUnsent)
	personalCheck(t, err)
	_, err = v.BeginPersonalRefresh(ctx, id, s.Generation)
	personalWant(t, err, ErrPersonalTooEarly)
	now = now.Add(2 * time.Second)
	second, err := v.BeginPersonalRefresh(ctx, id, s.Generation)
	personalCheck(t, err)
	if second.Round <= lease.Round {
		t.Fatal("round reused")
	}
	_, err = v.FinishPersonalRefresh(ctx, lease, g, PersonalSuccess)
	personalWant(t, err, ErrPersonalConflict)
	g.RefreshToken = "synthetic-last-rt"
	g.IDToken = ""
	updated, err := v.FinishPersonalRefresh(ctx, second, g, PersonalSuccess)
	personalCheck(t, err)
	if updated.IDToken != s.IDToken || updated.Generation != s.Generation+1 {
		t.Fatal("bad rotation")
	}
	_, err = v.CommitTransfer(ctx, ticket, "ignored", s.PersonalGrant)
	personalWant(t, err, ErrPersonalTicket)
	lease, err = v.BeginPersonalRefresh(ctx, id, updated.Generation)
	personalCheck(t, err)
	out, err := v.BeginSignOut(ctx, id, updated.Version)
	personalCheck(t, err)
	personalWant(t, v.FinishSignOut(ctx, id, out.Version), ErrPersonalBusy)
	g.RefreshToken = "synthetic-for-revocation"
	late, err := v.FinishPersonalRefresh(ctx, lease, g, PersonalSuccess)
	personalCheck(t, err)
	if late.State != PersonalSigningOut || late.RefreshToken != g.RefreshToken || late.Refreshing {
		t.Fatal("late refresh restored session")
	}
	personalCheck(t, v.FinishSignOut(ctx, id, out.Version))
	gone, err := v.Session(ctx, id)
	personalCheck(t, err)
	if gone.ClientID != s.ClientID || gone.State != PersonalSignedOut || gone.AccessToken != "" || gone.RefreshToken != "" || gone.IDToken != "" {
		t.Fatal("local sign out not complete")
	}
	_, err = v.FinishPersonalRefresh(ctx, lease, g, PersonalSuccess)
	personalWant(t, err, ErrPersonalConflict)
	for _, result := range []string{PersonalInvalidGrant, PersonalUnknown, PersonalInvalidClient, "wrong_subject"} {
		gr := personalTestGrant("refresh-" + result)
		s := personalTestImport(t, v, gr)
		lease, err := v.BeginPersonalRefresh(ctx, s.RegistrationID, s.Generation)
		personalCheck(t, err)
		if result == "wrong_subject" {
			gr.Subject = "unexpected"
			_, err = v.FinishPersonalRefresh(ctx, lease, gr, PersonalSuccess)
			personalWant(t, err, ErrPersonalConflict)
			result = PersonalUnknown
		} else {
			_, err = v.FinishPersonalRefresh(ctx, lease, PersonalGrant{}, result)
			personalCheck(t, err)
		}
		blocked, err := v.Session(ctx, s.RegistrationID)
		personalCheck(t, err)
		if blocked.State != result || blocked.Refreshing || blocked.Uncertain != (result == PersonalUnknown) || (result == PersonalInvalidGrant && blocked.RefreshToken != "") {
			t.Fatal("bad failed grant handling")
		}
		_, err = v.BeginPersonalRefresh(ctx, s.RegistrationID, blocked.Generation)
		personalWant(t, err, ErrPersonalInactive)
	}
}

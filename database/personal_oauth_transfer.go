package database

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

func (v *PersonalVault) ticketDigest(t PersonalTicket) string {
	return v.digest("transfer", t.ID, t.Owner, t.HostID, t.RegistrationID, strconv.FormatInt(t.Version, 10),
		strconv.FormatInt(personalTime(t.ExpiresAt), 10), t.Secret)
}

// Empty registration ID and version zero explicitly mean "new registration".
// No ticket can authorize overwriting by email, subject, or display label.
func (v *PersonalVault) BeginTransfer(ctx context.Context, id string, version int64) (PersonalTicket, error) {
	if (id == "") != (version == 0) || version < 0 {
		return PersonalTicket{}, ErrPersonalConflict
	}
	random := make([]byte, 32)
	rand.Read(random)
	t := PersonalTicket{ID: uuid.NewString(), Owner: v.owner, HostID: v.hostID, RegistrationID: id, Version: version,
		Secret: base64.RawURLEncoding.EncodeToString(random)}
	err := v.write(ctx, func(tx *sql.Tx) error {
		if id != "" {
			if _, err := v.reauthTarget(ctx, tx, id, version); err != nil {
				return err
			}
		}
		t.ExpiresAt = v.now().UTC().Add(5 * time.Minute).Truncate(time.Millisecond)
		_, err := tx.ExecContext(ctx, `INSERT INTO personal_oauth_transfers
            (transfer_id,owner,host_id,ticket_digest,target_id,expected_version,expires_at,status)
            VALUES ($1,$2,$3,$4,$5,$6,$7,'pending')`, t.ID, t.Owner, t.HostID, v.ticketDigest(t), id, version, personalTime(t.ExpiresAt))
		return err
	})
	if err != nil {
		return PersonalTicket{}, err
	}
	return t, nil
}

func (v *PersonalVault) reauthTarget(ctx context.Context, tx *sql.Tx, id string, version int64) (PersonalSession, error) {
	s, err := v.session(ctx, tx, id)
	if err != nil {
		return PersonalSession{}, err
	}
	if s.Version != version || s.State == PersonalSigningOut {
		return PersonalSession{}, ErrPersonalConflict
	}
	if s.Refreshing {
		return PersonalSession{}, ErrPersonalBusy
	}
	return s, nil
}

// Resolve expiry under the same host lock as commit. A status lookup that
// reports "expired" or "cancelled" fences even a concurrent in-flight import.
func (v *PersonalVault) receipt(ctx context.Context, tx *sql.Tx, id string, ticket *PersonalTicket, cancel bool) (PersonalReceipt, error) {
	r := PersonalReceipt{ID: id}
	var digest, target string
	var expires, expected int64
	err := tx.QueryRowContext(ctx, `SELECT ticket_digest,target_id,expected_version,expires_at,status,result_id,result_version
        FROM personal_oauth_transfers WHERE transfer_id=$1 AND owner=$2 AND host_id=$3`,
		id, v.owner, v.hostID).Scan(&digest, &target, &expected, &expires, &r.Status, &r.RegistrationID, &r.Version)
	if err == sql.ErrNoRows {
		return PersonalReceipt{}, ErrPersonalTicket
	}
	if err != nil {
		return PersonalReceipt{}, err
	}
	if ticket != nil && (ticket.Owner != v.owner || ticket.HostID != v.hostID || ticket.RegistrationID != target ||
		ticket.Version != expected || !ticket.ExpiresAt.Equal(fromPersonalTime(expires)) || !hmac.Equal([]byte(digest), []byte(v.ticketDigest(*ticket)))) {
		return PersonalReceipt{}, ErrPersonalTicket
	}
	if r.Status == "pending" && (cancel || !v.now().Before(fromPersonalTime(expires))) {
		r.Status = "expired"
		if cancel {
			r.Status = "cancelled"
		}
		err = personalUpdated(tx.ExecContext(ctx, `UPDATE personal_oauth_transfers SET status=$1
            WHERE transfer_id=$2 AND owner=$3 AND host_id=$4 AND status='pending'`, r.Status, id, v.owner, v.hostID))
	}
	return r, err
}

func (v *PersonalVault) lookup(ctx context.Context, id string, ticket *PersonalTicket, cancel bool) (PersonalReceipt, error) {
	var r PersonalReceipt
	err := v.write(ctx, func(tx *sql.Tx) error {
		var err error
		r, err = v.receipt(ctx, tx, id, ticket, cancel)
		return err
	})
	if err != nil {
		return PersonalReceipt{}, err
	}
	return r, nil
}

// VerifyTransfer checks the capability before the importer's remote OIDC
// verification. A committed receipt short-circuits work after loss of an ACK.
// CommitTransfer repeats every check under the write lock.
func (v *PersonalVault) VerifyTransfer(ctx context.Context, t PersonalTicket) (PersonalReceipt, error) {
	r, err := v.lookup(ctx, t.ID, &t, false)
	if err == nil && r.Status != "pending" && r.Status != "committed" {
		return r, ErrPersonalTicket
	}
	return r, err
}

func (v *PersonalVault) TransferStatus(ctx context.Context, id string) (PersonalReceipt, error) {
	return v.lookup(ctx, id, nil, false)
}
func (v *PersonalVault) CancelTransfer(ctx context.Context, id string) (PersonalReceipt, error) {
	return v.lookup(ctx, id, nil, true)
}

func personalGrantState(g PersonalGrant, now time.Time) string {
	scopes := strings.Fields(g.Scope)
	if g.AccessToken == "" || g.IDToken == "" || g.RefreshToken == "" || !g.ExpiresAt.After(now) ||
		!slices.Contains(scopes, "resource.invoke") || !slices.Contains(scopes, "chatgpt.tokens.use.direct") {
		return PersonalRestricted
	}
	return PersonalActive
}

func validPersonalGrant(g PersonalGrant) bool {
	if g.Issuer != "https://auth.openai.com" || g.ClientID == "dynamic_agent_client" || !personalText(g.ClientID, 512) ||
		!personalText(g.Subject, 1024) || !personalText(g.IDToken, 1<<18) || (g.Scope != "" && !personalText(g.Scope, 4096)) {
		return false
	}
	for _, s := range []string{g.AccessToken, g.RefreshToken, g.IDToken} {
		if s != "" && (!personalText(s, 1<<18) || strings.ContainsAny(s, " \t")) {
			return false
		}
		if s != "" && (personalContains(g.Scope, s) || personalContains(g.ClientID, s) || personalContains(g.Subject, s)) {
			return false
		}
	}
	return true
}

func personalContains(field, secret string) bool {
	return field == secret || (len(secret) >= 6 && strings.Contains(field, secret))
}

// CommitTransfer accepts only an already OIDC-verified grant from the private
// importer. The validated identity, metadata and protected tokens are committed
// in the very same transaction as the immutable replay receipt.
func (v *PersonalVault) CommitTransfer(ctx context.Context, t PersonalTicket, label string, g PersonalGrant) (PersonalReceipt, error) {
	var r PersonalReceipt
	err := v.write(ctx, func(tx *sql.Tx) error {
		var err error
		r, err = v.receipt(ctx, tx, t.ID, &t, false)
		if err != nil || r.Status != "pending" {
			return err
		}
		if !validPersonalGrant(g) {
			return ErrPersonalConflict
		}
		var s PersonalSession
		if t.RegistrationID == "" {
			if label == "" {
				label = "ChatGPT"
			}
			if !personalText(label, 128) {
				return ErrPersonalConflict
			}
			s = PersonalSession{Owner: v.owner, HostID: v.hostID, Label: label, RegistrationID: uuid.NewString(), Version: 1}
			err = personalUpdated(tx.ExecContext(ctx, `INSERT INTO personal_oauth_registrations
                (registration_id,owner,issuer,client_id,subject,label,version)
                VALUES ($1,$2,$3,$4,$5,$6,1) ON CONFLICT DO NOTHING`, s.RegistrationID, v.owner, g.Issuer, g.ClientID, g.Subject, label))
			if err != nil {
				return err
			}
		} else {
			s, err = v.reauthTarget(ctx, tx, t.RegistrationID, t.Version)
			if err != nil {
				return err
			}
			// In particular, do not clear an ambiguous rotation by re-importing
			// the very RT whose delivery the previous worker could not resolve.
			if g.Issuer != s.Issuer || g.ClientID != s.ClientID || g.Subject != s.Subject ||
				(g.RefreshToken != "" && g.RefreshToken == s.RefreshToken) {
				return ErrPersonalConflict
			}
			if err = v.invalidate(ctx, tx, &s); err != nil {
				return err
			}
			if err = v.bumpVersion(ctx, tx, &s, t.ID); err != nil {
				return err
			}
		}
		for _, secret := range []string{t.Secret, g.AccessToken, g.RefreshToken, g.IDToken} {
			if secret != "" && personalContains(s.Label, secret) {
				return ErrPersonalConflict
			}
		}
		g.normalizeTimes()
		s.PersonalGrant = g
		s.Uncertain = false
		s.State = personalGrantState(g, v.now())
		s.Generation++
		if err = v.save(ctx, tx, s); err != nil {
			return err
		}
		if !v.now().Before(t.ExpiresAt) {
			return ErrPersonalTicket
		}
		r.RegistrationID, r.Version, r.Status = s.RegistrationID, s.Version, "committed"
		return personalUpdated(tx.ExecContext(ctx, `UPDATE personal_oauth_transfers
            SET status='committed', result_id=$1,result_version=$2
            WHERE transfer_id=$3 AND owner=$4 AND host_id=$5 AND status='pending'`, r.RegistrationID, r.Version, r.ID, v.owner, v.hostID))
	})
	if err != nil {
		return PersonalReceipt{}, err
	}
	if r.Status != "committed" {
		return r, ErrPersonalTicket
	}
	return r, nil
}

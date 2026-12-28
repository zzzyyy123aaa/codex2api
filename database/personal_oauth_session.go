package database

import (
	"context"
	"database/sql"
	"time"
)

func (v *PersonalVault) fenceTickets(ctx context.Context, tx *sql.Tx, id, except string) error {
	_, err := tx.ExecContext(ctx, `UPDATE personal_oauth_transfers SET status='cancelled'
			WHERE owner=$1 AND host_id=$2 AND target_id=$3 AND status='pending' AND transfer_id<>$4`,
		v.owner, v.hostID, id, except)
	return err
}

func (v *PersonalVault) bumpVersion(ctx context.Context, tx *sql.Tx, s *PersonalSession, except string) error {
	if err := personalUpdated(tx.ExecContext(ctx, `UPDATE personal_oauth_registrations
        SET version=version+1 WHERE owner=$1 AND registration_id=$2 AND version=$3`,
		v.owner, s.RegistrationID, s.Version)); err != nil {
		return err
	}
	s.Version++
	return v.fenceTickets(ctx, tx, s.RegistrationID, except)
}

func (v *PersonalVault) setSelection(ctx context.Context, tx *sql.Tx, id string, version int64) error {
	return personalUpdated(tx.ExecContext(ctx, `UPDATE personal_oauth_hosts SET selected_id=$1,
        selection_version=selection_version+1,key_check=$2 WHERE owner=$3 AND host_id=$4 AND selection_version=$5`,
		id, v.selectionCheck(id, version+1), v.owner, v.hostID, version))
}

func (v *PersonalVault) invalidate(ctx context.Context, tx *sql.Tx, s *PersonalSession) error {
	if !s.Selected {
		return nil
	}
	if err := v.setSelection(ctx, tx, "", s.SelectionVersion); err != nil {
		return err
	}
	s.Selected = false
	s.SelectionVersion++
	return nil
}

func (v *PersonalVault) SelectRegistration(ctx context.Context, id string, version, selectionVersion int64) error {
	return v.write(ctx, func(tx *sql.Tx) error {
		s, err := v.session(ctx, tx, id)
		if err != nil {
			return err
		}
		if s.Version != version || s.SelectionVersion != selectionVersion {
			return ErrPersonalConflict
		}
		if s.State != PersonalActive {
			return ErrPersonalInactive
		}
		if s.Refreshing {
			return ErrPersonalBusy
		}
		return v.setSelection(ctx, tx, id, selectionVersion)
	})
}

func (v *PersonalVault) DisableRegistration(ctx context.Context, id string, version int64) error {
	_, err := v.stop(ctx, id, version, PersonalDisabled)
	return err
}

// Stop new work before revoking. A refresh that has already been admitted
// retains its round so its rotated token can be revoked rather than lost.
func (v *PersonalVault) stop(ctx context.Context, id string, version int64, state string) (PersonalSession, error) {
	var s PersonalSession
	err := v.write(ctx, func(tx *sql.Tx) error {
		var err error
		s, err = v.session(ctx, tx, id)
		if err != nil {
			return err
		}
		if s.Version != version {
			return ErrPersonalConflict
		}
		if s.State == PersonalSignedOut {
			return ErrPersonalInactive
		}
		if s.State == state {
			// A fresh reauthorization may have started after the first disable.
			// A repeated disable must cancel it too.
			return v.fenceTickets(ctx, tx, id, "")
		}
		if s.State == PersonalSigningOut {
			return ErrPersonalConflict
		}
		if err = v.invalidate(ctx, tx, &s); err != nil {
			return err
		}
		if err = v.bumpVersion(ctx, tx, &s, ""); err != nil {
			return err
		}
		s.State = state
		return v.save(ctx, tx, s)
	})
	if err != nil {
		return PersonalSession{}, err
	}
	return s, nil
}

func (v *PersonalVault) BeginSignOut(ctx context.Context, id string, version int64) (PersonalSession, error) {
	return v.stop(ctx, id, version, PersonalSigningOut)
}

func (v *PersonalVault) FinishSignOut(ctx context.Context, id string, version int64) error {
	return v.write(ctx, func(tx *sql.Tx) error {
		s, err := v.session(ctx, tx, id)
		if err != nil {
			return err
		}
		if s.Version != version || s.State != PersonalSigningOut {
			return ErrPersonalConflict
		}
		if s.Refreshing {
			return ErrPersonalBusy
		}
		if err = v.bumpVersion(ctx, tx, &s, ""); err != nil {
			return err
		}
		s.State = PersonalSignedOut
		s.Generation++
		s.PersonalGrant = PersonalGrant{Issuer: s.Issuer, ClientID: s.ClientID, Subject: s.Subject}
		return v.save(ctx, tx, s)
	})
}

// BeginPersonalRefresh commits the consumption intent before any external
// request. Lease expiration alone never reopens an outstanding round.
func (v *PersonalVault) BeginPersonalRefresh(ctx context.Context, id string, generation int64) (PersonalSession, error) {
	return v.beginRefresh(ctx, id, generation, 0)
}

// BeginSelectedPersonalRefresh fences the selection at the same point that
// the renewable credential is claimed, including an A -> B -> A switch.
func (v *PersonalVault) BeginSelectedPersonalRefresh(ctx context.Context, id string, generation, selection int64) (PersonalSession, error) {
	if selection <= 0 {
		return PersonalSession{}, ErrPersonalConflict
	}
	return v.beginRefresh(ctx, id, generation, selection)
}

func (v *PersonalVault) beginRefresh(ctx context.Context, id string, generation, selection int64) (PersonalSession, error) {
	var s PersonalSession
	err := v.write(ctx, func(tx *sql.Tx) error {
		var err error
		s, err = v.session(ctx, tx, id)
		if err != nil {
			return err
		}
		if s.Generation != generation || (selection > 0 && (!s.Selected || s.SelectionVersion != selection)) {
			return ErrPersonalConflict
		}
		if s.State != PersonalActive || s.RefreshToken == "" {
			return ErrPersonalInactive
		}
		if s.Refreshing {
			return ErrPersonalBusy
		}
		now := v.now().UTC()
		if now.Before(s.EarliestRefreshAt) {
			return ErrPersonalTooEarly
		}
		s.Round++
		s.RefreshStartedAt = now
		s.Refreshing = true
		// Fence reauthorization tickets for the previous credential round.
		// Even a lost response may have advanced the token at the issuer.
		if err = v.fenceTickets(ctx, tx, id, ""); err != nil {
			return err
		}
		return v.save(ctx, tx, s)
	})
	if err != nil {
		return PersonalSession{}, err
	}
	return s, nil
}

// FinishPersonalRefresh fences both generation and round. If the registration
// was concurrently disabled or signed out, a late grant can only replace the
// secrets for cleanup, not restore the previous active state or selection.
func (v *PersonalVault) FinishPersonalRefresh(ctx context.Context, lease PersonalSession, g PersonalGrant, outcome string) (PersonalSession, error) {
	var s PersonalSession
	invalidResult := false
	err := v.write(ctx, func(tx *sql.Tx) error {
		if lease.Owner != v.owner || lease.HostID != v.hostID {
			return ErrPersonalConflict
		}
		var err error
		s, err = v.session(ctx, tx, lease.RegistrationID)
		if err != nil {
			return err
		}
		if !s.Refreshing || s.Generation != lease.Generation || s.Round != lease.Round ||
			s.ClientID != lease.ClientID || s.Subject != lease.Subject || s.Issuer != lease.Issuer {
			return ErrPersonalConflict
		}
		if outcome == PersonalSuccess {
			if g.IDToken == "" {
				g.IDToken = s.IDToken
			}
			if !validPersonalGrant(g) || g.Issuer != s.Issuer || g.ClientID != s.ClientID || g.Subject != s.Subject ||
				g.RefreshToken == "" || g.RefreshToken == s.RefreshToken || g.AccessToken == "" {
				// An invalid response might still have consumed this RT.
				outcome = PersonalUnknown
				invalidResult = true
			}
		}
		s.Refreshing = false
		s.RefreshStartedAt = time.Time{}
		next := s.State
		switch outcome {
		case PersonalSuccess:
			g.normalizeTimes()
			s.PersonalGrant = g
			s.Generation++
			next = personalGrantState(g, v.now())
		case PersonalInvalidGrant:
			s.PersonalGrant = PersonalGrant{Issuer: s.Issuer, ClientID: s.ClientID, Subject: s.Subject}
			s.Generation++
			next = PersonalInvalidGrant
		case PersonalInvalidClient, PersonalUnknown:
			next = outcome
			// Revoking an old RT cannot prove revocation of an unknown successor.
			s.Uncertain = outcome == PersonalUnknown
		case PersonalUnsent:
			// Non-delivery is the only safe retry. Publish the backoff under
			// the same lock so other instances cannot each start another
			// two-attempt exchange as soon as this worker releases its lease.
			retry := personalRefreshLowerBound(v.now().Add(2 * time.Second))
			if retry.After(s.EarliestRefreshAt) {
				s.EarliestRefreshAt = retry
			}
		default:
			return ErrPersonalConflict
		}
		if s.State == PersonalActive {
			s.State = next
		}
		if s.State != PersonalActive {
			if err = v.invalidate(ctx, tx, &s); err != nil {
				return err
			}
		}
		return v.save(ctx, tx, s)
	})
	if err != nil {
		return PersonalSession{}, err
	}
	if invalidResult {
		return PersonalSession{}, ErrPersonalConflict
	}
	return s, nil
}

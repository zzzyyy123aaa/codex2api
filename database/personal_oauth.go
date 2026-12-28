package database

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Nothing here references accounts, provider resources, or the scheduler outbox.
// All host-local mutations take the host lock first. A single registration
// cannot be activated on another host by copying or rebinding a session row.
func (db *DB) migratePersonalOAuth(ctx context.Context) error {
	for _, ddl := range []string{
		`CREATE TABLE IF NOT EXISTS personal_oauth_hosts (
            owner TEXT NOT NULL, environment TEXT NOT NULL, host_id TEXT NOT NULL,
            key_check TEXT NOT NULL, selected_id TEXT NOT NULL DEFAULT '',
            selection_version BIGINT NOT NULL DEFAULT 0,
            PRIMARY KEY(owner,environment), UNIQUE(owner,host_id))`,
		`CREATE TABLE IF NOT EXISTS personal_oauth_registrations (
            registration_id TEXT PRIMARY KEY, owner TEXT NOT NULL,
            issuer TEXT NOT NULL, client_id TEXT NOT NULL, subject TEXT NOT NULL,
            label TEXT NOT NULL, version BIGINT NOT NULL,
            UNIQUE(owner,issuer,client_id), UNIQUE(owner,registration_id))`,
		`CREATE TABLE IF NOT EXISTS personal_oauth_sessions (
            registration_id TEXT PRIMARY KEY, owner TEXT NOT NULL, host_id TEXT NOT NULL,
            generation BIGINT NOT NULL, refresh_round BIGINT NOT NULL,
            refresh_started BIGINT NOT NULL, uncertain BOOLEAN NOT NULL, state TEXT NOT NULL, scope TEXT NOT NULL,
            expires_at BIGINT NOT NULL, earliest_refresh_at BIGINT NOT NULL,
            key_id TEXT NOT NULL, encrypted_at TEXT NOT NULL, encrypted_rt TEXT NOT NULL,
            encrypted_id TEXT NOT NULL, rt_fingerprint TEXT UNIQUE,
            FOREIGN KEY(owner,host_id) REFERENCES personal_oauth_hosts(owner,host_id),
            FOREIGN KEY(owner,registration_id) REFERENCES personal_oauth_registrations(owner,registration_id))`,
		`CREATE TABLE IF NOT EXISTS personal_oauth_transfers (
            transfer_id TEXT PRIMARY KEY, owner TEXT NOT NULL, host_id TEXT NOT NULL,
            ticket_digest TEXT NOT NULL, target_id TEXT NOT NULL, expected_version BIGINT NOT NULL,
            expires_at BIGINT NOT NULL, status TEXT NOT NULL, result_id TEXT NOT NULL DEFAULT '',
            result_version BIGINT NOT NULL DEFAULT 0,
            FOREIGN KEY(owner,host_id) REFERENCES personal_oauth_hosts(owner,host_id))`,
		`CREATE INDEX IF NOT EXISTS personal_oauth_pending ON personal_oauth_transfers
			(owner,host_id,target_id) WHERE status='pending'`,
	} {
		if _, err := db.conn.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	return nil
}

func personalText(s string, limit int) bool {
	return s != "" && len(s) <= limit && utf8.ValidString(s) && strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0
}

// NewPersonalVault pins a previously provisioned host ID and fingerprint key.
// A restored database cannot silently adopt the caller's replacement host ID.
func NewPersonalVault(ctx context.Context, db *DB, owner, environment, hostID string, keys PersonalKeys) (*PersonalVault, error) {
	host, err := uuid.Parse(hostID)
	if db == nil || !personalText(owner, 256) || !personalText(environment, 256) || err != nil ||
		host.Version() != 4 || host.Variant() != uuid.RFC4122 || host.URN() != hostID {
		return nil, ErrPersonalConflict
	}
	keys, err = copyPersonalKeys(keys)
	if err != nil {
		return nil, err
	}
	v := &PersonalVault{db: db, owner: owner, environment: environment, hostID: hostID, keys: keys, now: time.Now}
	err = db.withWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO personal_oauth_hosts(owner,environment,host_id,key_check)
            VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, owner, environment, hostID, v.selectionCheck("", 0)); err != nil {
			return err
		}
		var bound, saved, selected string
		var version int64
		q := `SELECT host_id,key_check,selected_id,selection_version FROM personal_oauth_hosts
            WHERE owner=$1 AND environment=$2`
		if !db.isSQLite() {
			q += " FOR UPDATE"
		}
		err := tx.QueryRowContext(ctx, q, owner, environment).Scan(&bound, &saved, &selected, &version)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && bound != hostID) {
			return ErrPersonalConflict
		}
		if err != nil {
			return err
		}
		if v.validSelection(selected, version, saved) {
			return nil
		}
		// The first 1.8 format authenticated the host but not the selection.
		// Never sign an unverified selection on upgrade. Invalidate it and
		// require the owner to select again, leaving all credentials intact.
		legacy := v.digest("host", owner, environment, hostID)
		if subtle.ConstantTimeCompare([]byte(legacy), []byte(saved)) != 1 || version < 0 || version >= math.MaxInt64-1 {
			return ErrPersonalKey
		}
		return v.setSelection(ctx, tx, "", version)
	})
	if err != nil {
		return nil, personalError(err)
	}
	return v, nil
}

func (v *PersonalVault) selectionCheck(id string, version int64) string {
	return v.digest("selection", v.owner, v.environment, v.hostID, id, strconv.FormatInt(version, 10))
}

func (v *PersonalVault) validSelection(id string, version int64, saved string) bool {
	return subtle.ConstantTimeCompare([]byte(v.selectionCheck(id, version)), []byte(saved)) == 1
}

// Do not let DB error details (notably PostgreSQL unique violation values)
// escape to logs, error responses, or audit records.
func personalError(err error) error {
	switch err {
	case nil, context.Canceled, context.DeadlineExceeded, ErrPersonalConflict, ErrPersonalInactive,
		ErrPersonalTooEarly, ErrPersonalBusy, ErrPersonalKey, ErrPersonalTicket:
		return err
	case sql.ErrNoRows:
		return ErrPersonalInactive
	}
	return ErrPersonalStorage
}

func (v *PersonalVault) write(ctx context.Context, fn func(*sql.Tx) error) error {
	err := v.db.withWriteTx(ctx, func(tx *sql.Tx) error {
		// SQLite uses the shared writer gate and immediate transactions.
		q := `SELECT selected_id,selection_version,key_check FROM personal_oauth_hosts WHERE owner=$1 AND host_id=$2 AND environment=$3`
		if !v.db.isSQLite() {
			q += " FOR UPDATE"
		}
		var version int64
		var selected, saved string
		if err := tx.QueryRowContext(ctx, q, v.owner, v.hostID, v.environment).Scan(&selected, &version, &saved); err != nil {
			return err
		}
		if !v.validSelection(selected, version, saved) {
			return ErrPersonalKey
		}
		return fn(tx)
	})
	return personalError(err)
}

func personalTime(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromPersonalTime(t int64) time.Time {
	if t == 0 {
		return time.Time{}
	}
	return time.UnixMilli(t).UTC()
}

// The database has millisecond precision. A fractional lower bound must
// never be rounded down into a time when the issuer still forbids refresh.
func personalRefreshLowerBound(t time.Time) time.Time {
	rounded := t.UTC().Truncate(time.Millisecond)
	if rounded.Before(t) {
		return rounded.Add(time.Millisecond)
	}
	return rounded
}

func (g *PersonalGrant) normalizeTimes() {
	g.ExpiresAt = g.ExpiresAt.UTC().Truncate(time.Millisecond)
	g.EarliestRefreshAt = personalRefreshLowerBound(g.EarliestRefreshAt)
}

const personalFields = `SELECT r.registration_id,r.label,r.version,s.state,s.generation,s.refresh_round,
    s.refresh_started,s.scope,s.expires_at,s.earliest_refresh_at,h.selected_id,h.selection_version,h.key_check,s.uncertain`

const personalFrom = ` FROM personal_oauth_sessions s
    JOIN personal_oauth_registrations r ON r.owner=s.owner AND r.registration_id=s.registration_id
    JOIN personal_oauth_hosts h ON h.owner=s.owner AND h.host_id=s.host_id
    WHERE s.owner=$1 AND s.host_id=$2 AND h.environment=$3`

type personalReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (v *PersonalVault) read(row interface{ Scan(...any) error }, secrets bool) (PersonalSession, error) {
	s := PersonalSession{Owner: v.owner, HostID: v.hostID}
	var started, expires, earliest int64
	var selected, saved string
	var sealed personalSealed
	args := []any{&s.RegistrationID, &s.Label, &s.Version, &s.State, &s.Generation, &s.Round,
		&started, &s.Scope, &expires, &earliest, &selected, &s.SelectionVersion, &saved, &s.Uncertain}
	if secrets {
		args = append(args, &s.Issuer, &s.ClientID, &s.Subject, &sealed.key, &sealed.at, &sealed.rt, &sealed.id, &sealed.fingerprint)
	}
	if err := row.Scan(args...); err != nil {
		return PersonalSession{}, personalError(err)
	}
	if !v.validSelection(selected, s.SelectionVersion, saved) {
		return PersonalSession{}, ErrPersonalKey
	}
	s.RefreshStartedAt, s.Refreshing = fromPersonalTime(started), started != 0
	s.ExpiresAt, s.EarliestRefreshAt = fromPersonalTime(expires), fromPersonalTime(earliest)
	s.Selected = selected == s.RegistrationID
	if secrets {
		if err := v.open(&s, sealed); err != nil {
			return PersonalSession{}, err
		}
	}
	return s, nil
}

func (v *PersonalVault) session(ctx context.Context, db personalReader, id string) (PersonalSession, error) {
	row := db.QueryRowContext(ctx, personalFields+`,r.issuer,r.client_id,r.subject,s.key_id,s.encrypted_at,
        s.encrypted_rt,s.encrypted_id,s.rt_fingerprint`+personalFrom+` AND s.registration_id=$4`, v.owner, v.hostID, v.environment, id)
	return v.read(row, true)
}

func (v *PersonalVault) Session(ctx context.Context, id string) (PersonalSession, error) {
	return v.session(ctx, v.db.conn, id)
}

// List never fetches tokens or subjects, even when listing inactive sessions.
func (v *PersonalVault) List(ctx context.Context) ([]PersonalSession, error) {
	rows, err := v.db.conn.QueryContext(ctx, personalFields+personalFrom+` ORDER BY r.registration_id`, v.owner, v.hostID, v.environment)
	if err != nil {
		return nil, personalError(err)
	}
	defer rows.Close()
	sessions := []PersonalSession{}
	for rows.Next() {
		s, err := v.read(rows, false)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, s)
	}
	return sessions, personalError(rows.Err())
}

// All credential writes happen under the host row lock, after checking the
// relevant registration version, generation and/or outstanding refresh round.
func (v *PersonalVault) save(ctx context.Context, tx *sql.Tx, s PersonalSession) error {
	sealed, err := v.seal(s)
	if err != nil {
		return err
	}
	if sealed.fingerprint.Valid {
		var other string
		err = tx.QueryRowContext(ctx, `SELECT registration_id FROM personal_oauth_sessions
            WHERE rt_fingerprint=$1 AND registration_id<>$2`, sealed.fingerprint, s.RegistrationID).Scan(&other)
		if err == nil {
			return ErrPersonalConflict
		}
		if err != sql.ErrNoRows {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO personal_oauth_sessions
        (registration_id,owner,host_id,generation,refresh_round,refresh_started,state,scope,
        expires_at,earliest_refresh_at,key_id,encrypted_at,encrypted_rt,encrypted_id,rt_fingerprint,uncertain)
        VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
        ON CONFLICT(registration_id) DO UPDATE SET
        generation=excluded.generation, refresh_round=excluded.refresh_round,
        refresh_started=excluded.refresh_started, state=excluded.state, scope=excluded.scope,
        expires_at=excluded.expires_at, earliest_refresh_at=excluded.earliest_refresh_at,
        key_id=excluded.key_id, encrypted_at=excluded.encrypted_at, encrypted_rt=excluded.encrypted_rt,
        encrypted_id=excluded.encrypted_id, rt_fingerprint=excluded.rt_fingerprint, uncertain=excluded.uncertain
        WHERE personal_oauth_sessions.owner=excluded.owner AND personal_oauth_sessions.host_id=excluded.host_id`,
		s.RegistrationID, v.owner, v.hostID, s.Generation, s.Round, personalTime(s.RefreshStartedAt), s.State, s.Scope,
		personalTime(s.ExpiresAt), personalTime(s.EarliestRefreshAt), sealed.key, sealed.at, sealed.rt, sealed.id, sealed.fingerprint, s.Uncertain)
	return personalUpdated(result, err)
}

func personalUpdated(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrPersonalConflict
	}
	return nil
}

// Rewrap reseals one registration using the current encryption key without
// advancing its credential generation or changing its keyed RT fingerprint.
func (v *PersonalVault) Rewrap(ctx context.Context, id string, version int64) error {
	return v.write(ctx, func(tx *sql.Tx) error {
		s, err := v.session(ctx, tx, id)
		if err != nil {
			return err
		}
		if s.Version != version {
			return ErrPersonalConflict
		}
		if s.Refreshing {
			return ErrPersonalBusy
		}
		return v.save(ctx, tx, s)
	})
}

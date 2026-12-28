package database

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/codex2api/internal/openaiidentity"
)

// Only the latest round per credential can block an exchange. A credential
// rotation makes the previous round unreachable, even if the RT is reused.
var ErrCodexRefreshBackoff = errors.New("Codex refresh is in backoff")

func (db *DB) ensureCodexOutcomes(ctx context.Context) error {
	_, err := db.conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS codex_refresh_outcomes (
 account_id BIGINT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
 generation BIGINT NOT NULL, bearer_hash TEXT NOT NULL,
 attempt_id TEXT NOT NULL, failure_class TEXT NOT NULL, retry_after BIGINT NOT NULL,
 handled_at BIGINT NOT NULL, PRIMARY KEY(account_id,generation,bearer_hash))`)
	return err
}

func bearerHash(at string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.TrimSpace(at))))
}

func (db *DB) CheckCodexRefreshBackoff(ctx context.Context, id, gen int64, at string) error {
	return checkCodexRefreshBackoff(ctx, db.conn, id, gen, at)
}

func checkCodexRefreshBackoff(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id, gen int64, at string) error {
	var retry int64
	err := q.QueryRowContext(ctx, `SELECT retry_after FROM codex_refresh_outcomes WHERE account_id=$1 AND generation=$2 AND bearer_hash=$3`, id, gen, bearerHash(at)).Scan(&retry)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if time.Now().UnixMilli() < retry {
		return ErrCodexRefreshBackoff
	}
	return nil
}

func saveCodexOutcome(ctx context.Context, tx *sql.Tx, row AccountRow, round, class string, until time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO codex_refresh_outcomes(account_id,generation,bearer_hash,attempt_id,failure_class,retry_after,handled_at)
 VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(account_id,generation,bearer_hash) DO UPDATE SET
 attempt_id=excluded.attempt_id,failure_class=excluded.failure_class,retry_after=excluded.retry_after,handled_at=excluded.handled_at`,
		row.ID, row.CredentialGeneration, bearerHash(row.GetCredential("access_token")), round, class, until.UnixMilli(), time.Now().UnixMilli())
	return err
}

// CodexBearer identifies the actual outbound identity without holding a token.
type CodexBearer struct {
	ID, Generation              int64
	AccountID, Email, Workspace string
	AT, RT                      [32]byte
}

func (b CodexBearer) Matches(row *AccountRow) bool {
	workspace := openaiidentity.WorkspaceOverrideFromHeaders(row.GetCredentialStringMap("custom_headers"))
	if workspace == "" {
		workspace = strings.TrimSpace(row.GetCredential("account_id"))
	}
	upstream := row.GetCredential("upstream_type")
	return row.ID == b.ID && row.CredentialGeneration == b.Generation &&
		(upstream == "" || strings.EqualFold(upstream, "codex")) && !strings.EqualFold(row.GetCredential("auth_mode"), "agentIdentity") &&
		strings.TrimSpace(row.GetCredential("account_id")) == b.AccountID && strings.EqualFold(strings.TrimSpace(row.GetCredential("email")), b.Email) && workspace == b.Workspace &&
		sha256.Sum256([]byte(strings.TrimSpace(row.GetCredential("access_token")))) == b.AT &&
		sha256.Sum256([]byte(strings.TrimSpace(row.GetCredential("refresh_token")))) == b.RT
}

// RejectCodexBearer fences the actual state change, not merely an earlier
// eligibility read. The cooldown itself deduplicates concurrent rejections.
func (db *DB) RejectCodexBearer(ctx context.Context, b CodexBearer, until time.Time, remove bool) (bool, error) {
	applied := false
	err := db.withWriteTx(ctx, func(tx *sql.Tx) error {
		query := `SELECT credentials FROM accounts WHERE id=$1 AND credential_generation=$2 AND status='active' AND enabled=TRUE AND COALESCE(cooldown_reason,'')<>'unauthorized'`
		if !db.isSQLite() {
			query += " FOR UPDATE"
		}
		var raw any
		err := tx.QueryRowContext(ctx, query, b.ID, b.Generation).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		row := AccountRow{ID: b.ID, CredentialGeneration: b.Generation, Credentials: decodeCredentials(raw)}
		if !b.Matches(&row) {
			return nil
		}
		if remove {
			_, err = tx.ExecContext(ctx, `UPDATE accounts SET status='error',error_message='deleted',cooldown_reason='',cooldown_until=NULL,updated_at=CURRENT_TIMESTAMP WHERE id=$1`, b.ID)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE accounts SET cooldown_reason='unauthorized',cooldown_until=$2,error_message='Codex HTTP 401',updated_at=CURRENT_TIMESTAMP WHERE id=$1`, b.ID, until)
		}
		if err != nil {
			return err
		}
		applied = true
		return saveCodexOutcome(ctx, tx, row, fmt.Sprintf("401-%d", time.Now().UnixNano()), "unauthorized", until)
	})
	return applied && err == nil, err
}

// SetCodexRefreshError publishes a failure only to the credential that was
// exchanged. Zero until denotes a terminal error, not a retryable cooldown.
func (db *DB) SetCodexRefreshError(ctx context.Context, b CodexBearer, detail string, until time.Time) (bool, error) {
	var applied bool
	err := db.withWriteTx(ctx, func(tx *sql.Tx) error {
		query := "SELECT credentials FROM accounts WHERE id=$1 AND credential_generation=$2 AND enabled=TRUE AND status='active'"
		if !db.isSQLite() {
			query += " FOR UPDATE"
		}
		var raw any
		err := tx.QueryRowContext(ctx, query, b.ID, b.Generation).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !b.Matches(&AccountRow{ID: b.ID, CredentialGeneration: b.Generation, Credentials: decodeCredentials(raw)}) {
			return nil
		}
		if until.IsZero() {
			_, err = tx.ExecContext(ctx, "UPDATE accounts SET status='error',error_message=$2,cooldown_reason='',cooldown_until=NULL,updated_at=CURRENT_TIMESTAMP WHERE id=$1", b.ID, detail)
		} else {
			_, err = tx.ExecContext(ctx, "UPDATE accounts SET cooldown_reason='unauthorized',cooldown_until=$2,error_message=$3,updated_at=CURRENT_TIMESTAMP WHERE id=$1", b.ID, until, detail)
		}
		applied = err == nil
		return err
	})
	return applied && err == nil, err
}

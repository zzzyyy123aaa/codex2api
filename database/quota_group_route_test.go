package database

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestQuotaFormalGroupRoute(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			for _, tc := range []struct {
				name                   string
				route                  QuotaGroupRoute
				allowed, before, after []int64
			}{
				{"ordinary-to-split", QuotaGroupOriginal, []int64{11}, []int64{11}, []int64{22}},
				{"split-to-ordinary", QuotaGroupNoAffinity, []int64{11}, []int64{22}, []int64{11}},
				{"ungrouped-to-split", QuotaGroupOriginal, nil, nil, []int64{22}},
				{"new-split-membership", QuotaGroupOriginal, nil, []int64{11}, []int64{11, 22}},
				{"split-to-ungrouped", QuotaGroupNoAffinity, nil, []int64{22}, nil},
			} {
				t.Run(tc.name, func(t *testing.T) {
					b, r := quotaFormalFixture(t, db, time.Now().UTC(), tc.name, false)
					quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
					id, err := db.InsertAPIKeyWithOptions(ctx, APIKeyInput{Key: "test-" + uuid.NewString(), Name: tc.name,
						AllowedGroupIDs: tc.allowed, Limits: APIKeyLimits{NoAffinityGroupIDs: []int64{22}}})
					quotaOK(t, err)
					r.KeyID = id
					quotaOK(t, db.SetAccountGroups(ctx, r.Attempt.Ref.AccountID, tc.before))
					if driver == "postgres" && tc.route == QuotaGroupOriginal && len(tc.before) == 0 {
						checkQuotaExclusionLock(t, db, r)
					}
					// Missing split classification (including an old writer's
					// persisted request) cannot grant a new permit.
					_, err = db.ReserveQuota(ctx, r)
					quotaWant(t, err, ErrBudgetDenied)
					r.GroupRoute = tc.route
					p, err := db.ReserveQuota(ctx, r)
					quotaOK(t, err)
					quotaOK(t, db.BeginQuotaSend(ctx, p))
					quotaOK(t, db.AbortQuotaUnsent(ctx, p))
					r.Attempt.ID = uuid.NewString()
					p, err = db.ReserveQuota(ctx, r)
					quotaOK(t, err)
					quotaOK(t, db.SetAccountGroups(ctx, r.Attempt.Ref.AccountID, tc.after))
					quotaWant(t, db.BeginQuotaSend(ctx, p), ErrBudgetDenied)
					quotaOK(t, db.AbortQuotaUnsent(ctx, p))
					r.Attempt.ID = uuid.NewString()
					_, err = db.ReserveQuota(ctx, r)
					quotaWant(t, err, ErrBudgetDenied)
					quotaFormalState(t, db, b.Subject, 0, 0, 0)
				})
			}
		})
	}
}

func checkQuotaExclusionLock(t *testing.T, db *DB, r QuotaReservation) {
	t.Helper()
	ctx := t.Context()
	tx, err := db.conn.BeginTx(ctx, nil)
	quotaOK(t, err)
	defer tx.Rollback()
	r.GroupRoute, r.KeyModel = QuotaGroupOriginal, r.Attempt.Model
	_, err = db.authorizeQuota(ctx, tx, &r)
	quotaOK(t, err)
	// An INSERT takes ROW EXCLUSIVE. Even a membership that did not
	// exist at the time of authorization must wait until commit.
	peer, err := db.conn.BeginTx(ctx, nil)
	quotaOK(t, err)
	defer peer.Rollback()
	_, err = peer.ExecContext(ctx, "LOCK TABLE account_group_members IN ROW EXCLUSIVE MODE NOWAIT")
	var pg interface{ SQLState() string }
	if !errors.As(err, &pg) || pg.SQLState() != "55P03" {
		t.Fatalf("concurrent group addition not fenced: %v", err)
	}
}

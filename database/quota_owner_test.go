package database

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

// Each management view submits the same selection revision. Even an owner
// who knows the exact host and registration IDs cannot see another owner's
// records. These sessions contain only synthetic, locally encrypted grants.
func TestQuotaOwnerConcurrentSelection(t *testing.T) {
	db := personalTestDB(t, "sqlite")
	ctx := t.Context()
	host := uuid.New().URN()
	open := func(owner string) *PersonalVault {
		v, err := NewPersonalVault(ctx, db, owner, "local", host, personalTestKeys())
		personalCheck(t, err)
		return v
	}
	views := []*PersonalVault{open("alice"), open("alice")}
	other := open("bob")
	a, b := personalTestGrant("first"), personalTestGrant("second")
	b.Subject = "second-subject"
	sessions := []PersonalSession{personalTestImport(t, views[0], a), personalTestImport(t, views[1], b)}
	type attempt struct {
		index int
		err   error
	}
	for rev := range int64(100) {
		start := make(chan struct{})
		results := make(chan attempt, 2)
		for i, v := range views {
			go func() {
				<-start
				s := sessions[i]
				results <- attempt{i, v.SelectRegistration(ctx, s.RegistrationID, s.Version, rev)}
			}()
		}
		close(start)
		first, second := <-results, <-results
		if second.err == nil {
			first, second = second, first
		}
		if first.err != nil || !errors.Is(second.err, ErrPersonalConflict) {
			t.Fatalf("round %d requires one winner and one conflict: %v %v", rev, first.err, second.err)
		}
		for _, v := range views {
			list, err := v.List(ctx)
			personalCheck(t, err)
			if len(list) != 2 {
				t.Fatalf("round %d saw %d registrations", rev, len(list))
			}
			selected := 0
			for _, s := range list {
				if s.SelectionVersion != rev+1 || s.AccessToken != "" || s.RefreshToken != "" || s.IDToken != "" || s.Subject != "" {
					t.Fatalf("round %d returned a stale or sensitive projection", rev)
				}
				if s.Selected {
					selected++
					if s.RegistrationID != sessions[first.index].RegistrationID {
						t.Fatalf("round %d published the loser", rev)
					}
				}
			}
			if selected != 1 {
				t.Fatalf("round %d selected %d records", rev, selected)
			}
		}
		list, err := other.List(ctx)
		personalCheck(t, err)
		if len(list) != 0 {
			t.Fatalf("round %d cross-owner list was nonempty", rev)
		}
		if _, err := other.Session(ctx, sessions[first.index].RegistrationID); !errors.Is(err, ErrPersonalInactive) {
			t.Fatalf("round %d direct cross-owner read did not fail closed: %v", rev, err)
		}
	}
	for i, s := range sessions {
		got, err := views[1-i].Session(ctx, s.RegistrationID)
		personalCheck(t, err)
		if got.PersonalGrant != s.PersonalGrant || got.Generation != s.Generation {
			t.Fatal("selection rewrote credentials")
		}
	}
}

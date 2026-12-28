package database

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestPostgresSchemaBatchRollback(t *testing.T) {
	deadlock := fmt.Errorf("initial DDL: %w", &pgconn.PgError{Code: "40P01"})
	syntax := &pgconn.PgError{Code: "42601"}
	connection := &pgconn.PgError{Code: "08006"}
	unknown := errors.New("40P01")
	for _, tc := range []struct {
		name      string
		failure   error
		failCount int
		wantCalls int
		wantErr   error
	}{
		{"success", nil, 0, 1, nil},
		{"confirmed rollback", deadlock, 2, 3, nil},
		{"bounded", deadlock, 5, 4, deadlock},
		{"syntax", syntax, 1, 1, syntax},
		{"ambiguous outcome", connection, 1, 1, connection},
		{"untyped message", unknown, 1, 1, unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := runPostgresSchemaBatch(t.Context(), func() error {
				calls++
				if calls <= tc.failCount {
					return tc.failure
				}
				return nil
			})
			if calls != tc.wantCalls || err != tc.wantErr {
				t.Fatalf("calls=%d err=%v, want %d and %v", calls, err, tc.wantCalls, tc.wantErr)
			}
		})
	}
	t.Run("cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := 0
		err := runPostgresSchemaBatch(ctx, func() error {
			calls++
			cancel()
			return deadlock
		})
		if calls != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
	})
}

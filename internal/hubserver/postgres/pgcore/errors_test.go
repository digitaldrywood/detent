package pgcore

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
)

func TestMapError(t *testing.T) {
	for _, tc := range []struct {
		state    string
		domain   error
		conflict bool
	}{
		{"57P01", corestore.ErrStorageUnavailable, false},
		{"57P02", corestore.ErrStorageUnavailable, false},
		{"57P03", corestore.ErrStorageUnavailable, false},
		{"53200", corestore.ErrStorageUnavailable, false},
		{"08000", corestore.ErrStorageUnavailable, false},
		{"08003", corestore.ErrStorageUnavailable, false},
		{"08006", corestore.ErrStorageUnavailable, false},
		{"08007", corestore.ErrStorageUnavailable, false},
		{"23505", corestore.ErrUniqueViolation, false},
		{"40001", corestore.ErrSerializationFailure, true},
		{"40P01", corestore.ErrSerializationFailure, true},
		{"57014", context.Canceled, false},
		{"25P03", context.DeadlineExceeded, false},
		{"25P04", context.DeadlineExceeded, false},
	} {
		t.Run(tc.state, func(t *testing.T) {
			raw := &pgconn.PgError{Code: tc.state, Message: "private-query-content"}
			mapped := MapError(t.Context(), raw)
			if !errors.Is(mapped, tc.domain) || !errors.Is(mapped, raw) {
				t.Fatalf("MapError = %v, want domain %v and original SQLSTATE", mapped, tc.domain)
			}
			if RetryableConflict(mapped) != tc.conflict {
				t.Fatalf("RetryableConflict = %v, want %v", RetryableConflict(mapped), tc.conflict)
			}
			if strings.Contains(mapped.Error(), raw.Message) {
				t.Fatal("mapped error contains private query content")
			}
		})
	}
}

func TestMapCommitError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"termination", &pgconn.PgError{Code: "57P01"}, corestore.ErrCommitUncertain},
		{"lost reply", io.EOF, corestore.ErrCommitUncertain},
		{"serialization", &pgconn.PgError{Code: "40001"}, corestore.ErrSerializationFailure},
		{"cancellation", &pgconn.PgError{Code: "57014"}, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := MapCommitError(t.Context(), tc.err)
			if !errors.Is(err, tc.want) {
				t.Fatalf("MapCommitError = %v, want %v", err, tc.want)
			}
			if errors.Is(err, corestore.ErrStorageUnavailable) {
				t.Fatal("commit result classified as a retryable outage")
			}
		})
	}
}

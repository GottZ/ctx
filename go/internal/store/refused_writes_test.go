package store

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// Only what the store refused is booked. A batch cut off at its third item
// carries the same *BatchItemError as a refused one, and nothing of it is
// stored.
func TestRefusedWritesCountsRefusalsOnly(t *testing.T) {
	at := func(err error) error { return &BatchItemError{Index: 2, Err: err, wrote: 2} }
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"written", nil, 0},
		{"a refusal before the item's statement", at(ErrBlockChanged), 2},
		{"a refusal by the item's statement", at(&BlockIdentityTakenError{}), 3},
		{"the client left at the item", at(context.Canceled), 0},
		{"the request's deadline at the item", at(context.DeadlineExceeded), 0},
		{"the connection broke at the item", at(io.ErrUnexpectedEOF), 0},
		{"the server failed the item", at(&pgconn.PgError{Code: "40P01"}), 0},
		{"the client left outside any item", context.Canceled, 0},
		{"a single write's refusal", ErrIssueMilestone, 1},
		{"an unknown end", errors.New("x"), 0},
	} {
		if got := refusedWrites(tc.err); got != tc.want {
			t.Errorf("%s: %d writes booked, want %d", tc.name, got, tc.want)
		}
	}
}

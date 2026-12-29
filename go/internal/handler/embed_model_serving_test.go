package handler

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/events"
)

// The end of the wait for the rounds and guard batches reads as the naming's
// own refusal (400) and keeps the lock wait, by which the answer names the
// session; the wait itself, 30 s, is tested with the confirm
// (events.TestSwapWaitsForTheEmbedArmRounds).
func TestNamingArmsBusy(t *testing.T) {
	timeout := &pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout"}
	got := namingArmsBusy(fmt.Errorf("%w (waited 30s): %w", events.ErrCutoverArmsBusy, embedmigration.RoundLockWait(timeout)))
	var wait *embedmigration.LockWaitError
	if !errors.Is(got, errNameServingArmsBusy) || !errors.As(got, &wait) || strings.Contains(got.Error(), "the migration keeps its status") {
		t.Errorf("namingArmsBusy = %v, want the naming's own refusal with the lock wait in it", got)
	}
	if other := errors.New("something else"); !errors.Is(namingArmsBusy(other), other) || errors.Is(namingArmsBusy(other), errNameServingArmsBusy) {
		t.Error("namingArmsBusy changed another error")
	}
}

//go:build integration

package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// A stage is held by the transaction of its write, which may wait for a lock
// as long as its client stays. Beside it the eviction drops the chunk that is
// due, and the stage of another payload is made, looked up and consumed.
func TestAWritingConfirmKeepsNoOtherStageWaiting(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(testdb.HangGuard(t), time.Minute)
	defer cancel()
	key, _, err := store.CreateApiKey(ctx, pool, "pw-spend", "private", nil, store.DefaultTenantID)
	if err != nil {
		t.Fatal(err)
	}
	stage := func(hash string) *store.PendingWrite {
		t.Helper()
		pw, err := store.StagePendingWrite(ctx, pool, key.ID, "private", "store", "mcp", []byte(`{"op":"store"}`), hash, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return pw
	}
	if _, err := pool.Exec(ctx, `INSERT INTO context_pending_writes (api_key_id, scope, op, origin, payload, payload_hash, created_at)
		VALUES ($1, 'private', 'store', 'mcp', '{}', 'due', now() - interval '9 days')`, key.ID); err != nil {
		t.Fatal(err)
	}
	card := stage("held")
	writing, end, over := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		over <- pgxdb.Write(store.SpendPendingWrite(ctx, card, "private"), pool, pgxdb.At("probe"), func(pgx.Tx) error {
			close(writing)
			<-end
			return nil
		})
	}()
	<-writing
	beside, done := context.WithTimeout(ctx, 5*time.Second)
	defer done()
	if n, err := store.EvictPendingWrites(beside, pool, 7*24*time.Hour); err != nil || n != 1 {
		t.Errorf("the eviction beside a confirm that is writing: %d chunks, %v; want the one that is due", n, err)
	}
	stage("other")
	if _, err := store.ConsumePendingWrite(beside, pool, key.ID, "other", "private"); err != nil {
		t.Errorf("another confirm beside it: %v", err)
	}
	close(end)
	if err := <-over; err != nil {
		t.Fatal(err)
	}
	if _, err := store.LookupPendingWrite(ctx, pool, key.ID, "held"); !errors.Is(err, store.ErrPendingWriteNotFound) {
		t.Errorf("a lookup of the executed stage: %v", err)
	}
}

// The state of a refused stage: not open, not consumed, and the same payload
// stages anew. A refusal that comes after another confirm executed the stage
// takes nothing back.
func TestRefusePendingWrite(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := testdb.HangGuard(t)
	key, _, err := store.CreateApiKey(ctx, pool, "pw-refuse", "private", nil, store.DefaultTenantID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ttl := range []time.Duration{0, time.Hour} {
		stage := func() *store.PendingWrite {
			t.Helper()
			pw, err := store.StagePendingWrite(ctx, pool, key.ID, "private", "store", "mcp", []byte(`{"op":"store"}`), "refused "+ttl.String(), ttl)
			if err != nil {
				t.Fatal(err)
			}
			return pw
		}
		first := stage()
		if err := store.RefusePendingWrite(ctx, pool, first, "private"); err != nil {
			t.Fatal(err)
		}
		var lapsed *store.PendingWriteLapsedError
		for name, err := range map[string]error{
			"lookup": func() error { _, err := store.LookupPendingWrite(ctx, pool, key.ID, first.PayloadHash); return err }(),
			"write": pgxdb.Write(store.SpendPendingWrite(ctx, first, "private"), pool, pgxdb.At("probe"), func(pgx.Tx) error {
				t.Error("a refused stage got its write")
				return nil
			}),
		} {
			if !errors.As(err, &lapsed) || !lapsed.Refused || !errors.Is(err, store.ErrPendingWriteNotFound) {
				t.Errorf("ttl %v: %s of a refused stage: %v, want a refused *PendingWriteLapsedError", ttl, name, err)
			}
		}
		again := stage()
		if again.ID == first.ID {
			t.Errorf("ttl %v: the stage after the refusal re-armed the refused one", ttl)
		}
		if _, err := store.ConsumePendingWrite(ctx, pool, key.ID, first.PayloadHash, "private"); err != nil {
			t.Errorf("ttl %v: a confirm after staging anew: %v", ttl, err)
		}
		if err := store.RefusePendingWrite(ctx, pool, again, "private"); err != nil {
			t.Fatal(err)
		}
		if n := pwCount(t, pool, "id = $1 AND consumed_at IS NOT NULL AND (expires_at IS NULL OR expires_at > created_at)", again.ID); n != 1 {
			t.Errorf("ttl %v: a late refusal changed the executed stage", ttl)
		}
	}
}

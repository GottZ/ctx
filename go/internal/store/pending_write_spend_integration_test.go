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
// as long as its client stays. Beside it, and beside a new stage of the same
// payload that waits for it, the eviction drops the chunk that is due, and the
// stage of another payload is made, looked up and consumed.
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
	again := make(chan error, 1)
	go func() {
		_, err := store.StagePendingWrite(ctx, pool, key.ID, "private", "store", "mcp", []byte(`{"op":"store"}`), "held", time.Hour)
		again <- err
	}()
	for waits := 0; waits == 0; time.Sleep(5 * time.Millisecond) {
		waits = countRows(t, pool, `SELECT count(*)::int FROM pg_stat_activity WHERE datname = current_database() AND cardinality(pg_blocking_pids(pid)) > 0`)
	}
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
	if err := errors.Join(<-over, <-again); err != nil {
		t.Fatal(err)
	}
	if err := store.PendingWriteMissed(ctx, pool, card); err != store.ErrPendingWriteNotFound { //nolint:errorlint // the bare one: executed
		t.Errorf("the executed stage: %v", err)
	}
	if pw, err := store.LookupPendingWrite(ctx, pool, key.ID, "held"); err != nil || pw.ID == card.ID {
		t.Errorf("the stage made while the first was executed: %+v, %v; want an open one of its own", pw, err)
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
		// The refused stage is still there; the executed one speaks for the payload.
		if _, err := store.LookupPendingWrite(ctx, pool, key.ID, first.PayloadHash); errors.As(err, &lapsed) || !errors.Is(err, store.ErrPendingWriteNotFound) {
			t.Errorf("ttl %v: a lookup after the stage made anew was executed: %v, want the bare ErrPendingWriteNotFound", ttl, err)
		}
	}
}

// A stage of the same payload that is being made while its open one is
// confirmed, refused or staged by another call. An update of the stage
// hypertable that waited for another one of its row changes nothing, so a
// confirm that waited for a re-arm consumed nothing; and two first stages each
// saw no open one and left two, of which a client that confirms twice would
// have executed both.
func TestAStageBesideAnotherOfItsPayload(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(testdb.HangGuard(t), time.Minute)
	defer cancel()
	key, _, err := store.CreateApiKey(ctx, pool, "pw-beside", "private", nil, store.DefaultTenantID)
	if err != nil {
		t.Fatal(err)
	}
	stageTx := func(tx pgx.Tx, hash string) error {
		_, err := store.StagePendingWriteTx(ctx, tx, key.ID, "private", "store", "mcp", []byte(`{"op":"store"}`), hash, time.Hour)
		return err
	}
	stage := func(hash string) error {
		return pgxdb.Write(ctx, pool, pgxdb.At("stage"), func(tx pgx.Tx) error { return stageTx(tx, hash) })
	}
	for _, c := range []struct {
		name         string
		first        bool // there is an open stage before the one that is held
		beside       func(hash string) error
		open, closed int // stages after both: open, and refused or executed
	}{
		{"a confirm", true, func(hash string) error {
			_, err := store.ConsumePendingWrite(ctx, pool, key.ID, hash, "private")
			return err
		}, 0, 1},
		{"a refusal", true, func(hash string) error {
			pw, err := store.LookupPendingWrite(ctx, pool, key.ID, hash)
			if err != nil {
				return err
			}
			return store.RefusePendingWrite(ctx, pool, pw, "private")
		}, 0, 1},
		{"a stage, one open", true, stage, 1, 0},
		{"a stage, none open", false, stage, 1, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.first {
				if err := stage(c.name); err != nil {
					t.Fatal(err)
				}
			}
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			var pid uint32
			if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			if err := stageTx(tx, c.name); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			var besideErr error
			go func() { defer close(done); besideErr = c.beside(c.name) }()
			testdb.WaitBlockedBy(t, pool, pid, done, c.name, "")
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			<-done
			if besideErr != nil {
				t.Errorf("%s beside the stage: %v", c.name, besideErr)
			}
			const open = "consumed_at IS NULL AND expires_at > now()"
			if n := pwCount(t, pool, "payload_hash = $1 AND "+open, c.name); n != c.open {
				t.Errorf("%d open stages, want %d", n, c.open)
			}
			if n := pwCount(t, pool, "payload_hash = $1 AND NOT ("+open+")", c.name); n != c.closed {
				t.Errorf("%d ended stages, want %d", n, c.closed)
			}
		})
	}
}

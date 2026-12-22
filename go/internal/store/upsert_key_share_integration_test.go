//go:build integration

package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// afterPreRead calls probe when the statement behind the upsert's pre-read
// starts, whichever form the write has: the transaction holds the lock of its
// pre-read and nothing more.
type afterPreRead struct {
	probe func()
	held  bool // the last statement was the pre-read
	ran   int
}

func (a *afterPreRead) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if a.held {
		a.ran++
		a.probe()
	}
	sql := strings.TrimSpace(d.SQL)
	a.held = strings.HasPrefix(sql, "SELECT id::text FROM context_blocks") && strings.HasSuffix(sql, "UPDATE")
	return ctx
}

func (*afterPreRead) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestUpsertPreReadLetsAKeyShareThrough (review of #544): a single upsert over
// a standing block locks its row before its statement FOR NO KEY UPDATE, which
// lets the key-share lock of a foreign key through: the audit row a guard run
// inserts about the block, a dream link to it. Under FOR UPDATE both would
// wait for the upsert's commit. A block batch and a declaration have the same
// pin of their own.
func TestUpsertPreReadLetsAKeyShareThrough(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := context.Background()
	upsert := func(pool *pgxpool.Pool, content string) *store.Block {
		t.Helper()
		b, err := store.UpsertBlock(ctx, pool, "learnings", "key share", content, nil, nil, "private", true, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	id := upsert(pool, "one").ID
	locks := func(strength string) error {
		_, err := pool.Exec(ctx, `SELECT 1 FROM context_blocks WHERE id = $1::uuid `+strength+` NOWAIT`, id)
		return err
	}
	at := &afterPreRead{probe: func() {
		if err := locks("FOR KEY SHARE"); err != nil {
			t.Errorf("a foreign key's lock beside the upsert's pre-read: %v, want it through", err)
		}
		if err := locks("FOR NO KEY UPDATE"); err == nil {
			t.Error("another writer's lock beside the upsert's pre-read went through: the pre-read holds nothing, the probe shows nothing")
		}
	}}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = at
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()
	if b := upsert(traced, "two"); b.ID != id {
		t.Fatalf("the second upsert wrote block %s, want %s", b.ID, id)
	}
	if at.ran != 1 {
		t.Fatalf("the probe ran %d times, want once", at.ran)
	}
}

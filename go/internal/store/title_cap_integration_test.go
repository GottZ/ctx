//go:build integration

// Issue #536: a title longer than what the index of a block's identity takes is
// refused by the store before the index does, and a start that builds the index
// over such a title names the block.
//
//	go test -tags=integration ./internal/store/ -run 'TestTitleCap|TestStoreRefusesATitle|TestMigrateNamesTheBlock' -count=1 -v
package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestTitleCapIsTheIndexs: beside the longest scope, category and type a title of
// store.MaxTitleBytes that does not compress fits the index of the identity, and
// one that is longer by the paddings the limit counts does not.
func TestTitleCapIsTheIndexs(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	insert := func(n int) error {
		// Four bytes a character, none of which repeat: nothing compresses.
		wide := func(n int) string {
			var b strings.Builder
			for i := range n {
				b.WriteRune(rune(0x20000 + i*37))
			}
			return b.String()
		}
		_, err := pool.Exec(context.Background(), `INSERT INTO context_blocks (scope, category, title, content, type_name) VALUES ($1, $2, $3, 'x', $4)`,
			wide(50), wide(100), tagCapHex(n), strings.Repeat("t", 50))
		return err
	}
	if err := insert(store.MaxTitleBytes); err != nil {
		t.Errorf("a title at the cap: %v", err)
	}
	var pgErr *pgconn.PgError
	const over = store.MaxTitleBytes + 3 + 3 + 3 + 7 + 1 // one byte more than fits without any padding
	if err := insert(over); !errors.As(err, &pgErr) || pgErr.Code != "54000" || pgErr.ConstraintName != "uq_blocks_identity" {
		t.Errorf("a title of %d bytes: %v, want 54000 of uq_blocks_identity: the cap counts more than the index", over, err)
	}
}

func TestStoreRefusesATitleOverTheCap(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const scope = "private"
	src := i236Source(t, pool, scope)
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	types := reg.Snapshot()
	seed, err := store.UpsertBlock(ctx, pool, "learnings", "titlecap seed", "seed", nil, nil, scope, false, store.SensitivityWrite{}, "")
	if err != nil {
		t.Fatal(err)
	}
	batch := func(items ...store.BatchUpsert) error {
		_, err := store.UpsertBlocks(ctx, pool, items, "", types, nil)
		return err
	}
	for _, long := range []string{tagCapHex(4 * store.MaxTitleBytes), strings.Repeat("a", store.MaxTitleBytes+1)} {
		update := store.UpdateBlockData{Title: &long}
		for fn, write := range map[string]func() error{
			"UpsertBlock": func() error {
				_, err := store.UpsertBlock(ctx, pool, "learnings", long, "x", nil, nil, scope, false, store.SensitivityWrite{}, "")
				return err
			},
			"UpdateBlock": func() error {
				_, _, err := store.UpdateBlock(ctx, pool, seed.ID, update, []string{scope})
				return err
			},
			"InsertChunk": func() error {
				_, err := store.InsertChunk(ctx, pool, src, 0, "learnings", long, "x", nil, nil, scope)
				return err
			},
			"UpsertBlocks, a store item": func() error {
				return batch(store.BatchUpsert{Category: "learnings", Title: "titlecap first", Content: "x", Scope: scope},
					store.BatchUpsert{Category: "learnings", Title: long, Content: "x", Scope: scope})
			},
			"UpsertBlocks, an update item": func() error {
				return batch(store.BatchUpsert{Category: "learnings", Title: "titlecap first", Content: "x", Scope: scope},
					store.BatchUpsert{Update: &store.BatchUpdate{ID: seed.ID, Data: update, WriteScopes: []string{scope}}})
			},
		} {
			if err := write(); !errors.Is(err, store.ErrTitleOverCap) {
				t.Errorf("%s with a title of %d bytes: %.200v, want ErrTitleOverCap", fn, len(long), err)
			}
		}
	}
	var blocks int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks WHERE title <> 'titlecap seed'`).Scan(&blocks); err != nil || blocks != 0 {
		t.Errorf("%d blocks written by the refused writes (%v)", blocks, err)
	}
	if _, err := store.UpsertBlock(ctx, pool, "learnings", tagCapHex(store.MaxTitleBytes), "x", nil, nil, scope, false, store.SensitivityWrite{}, ""); err != nil {
		t.Errorf("a title at the cap: %v", err)
	}
}

// TestALongTitleThatOutgrowsTheIndexIsRefused: a title from before the cap that
// still fits is written without being sent, by a longer category or by the guard's
// keep of a block that was archived. The answer is the cap's, not a server error.
func TestALongTitleThatOutgrowsTheIndexIsRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	insert := func(title string, archived bool) (id string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `INSERT INTO context_blocks (scope, category, title, content, is_archived, guard_status)
			VALUES ('s', 'c', $1, 'x', $2, CASE WHEN $2 THEN $3 END) RETURNING id::text`, title, archived, store.GuardStatusArchivedVerdict).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	category := strings.Repeat("category ", 11)
	if _, _, err := store.UpdateBlock(ctx, pool, insert(tagCapHex(2640), false), store.UpdateBlockData{Category: &category}, []string{"s"}); !errors.Is(err, store.ErrTitleOverCap) {
		t.Errorf("a longer category: %v, want ErrTitleOverCap", err)
	}
	if _, err := store.GuardResolve(ctx, pool, insert(tagCapHex(2690), true), "keep", []string{"s"}); !errors.Is(err, store.ErrTitleOverCap) {
		t.Errorf("the keep of an archived block: %v, want ErrTitleOverCap", err)
	}
}

// TestMigrateNamesTheBlockWithTheLongTitle: the identity before migration 210 took
// a title the one of 210 does not. The start fails with the block's id, and goes
// through once its title is shorter.
func TestMigrateNamesTheBlockWithTheLongTitle(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDBUpTo(t, 209)
	var id string
	if err := pool.QueryRow(ctx, `INSERT INTO context_blocks (scope, category, title, content) VALUES ('s', 'c', $1, 'x'), ('s', 'c', 'short', 'x') RETURNING id::text`,
		tagCapHex(2680)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	err := store.RunMigrations(ctx, pool)
	if err == nil || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), "2680 bytes") {
		t.Fatalf("start over a title too long for the index: %v, want an error naming block %s", err, id)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET title = left(title, 500) WHERE id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	if err := store.RunMigrations(ctx, pool); err != nil {
		t.Errorf("start after the title was shortened: %v", err)
	}
}

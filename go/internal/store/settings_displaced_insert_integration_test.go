//go:build integration

package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestStampedSettingWriteNamesAValueInsertedBesideIt (issue #660, point 4): a
// cosine-scale settings write reads the serving model, then the row it
// replaces, then upserts. With no row there, the read locked nothing: a write
// under another model that inserted the row after that read and committed
// was replaced by the upsert, and the answer named no displaced value — the
// other model's value left the row unnamed. The value the write replaces now
// comes from the upsert itself.
//
// The other model's write is the swap's own transaction here (the swap to
// dx-b and a write under dx-b, not yet committed): to the write under test
// that is the state of the issue — it read the pointer at dx-a, and the row
// it meets was written under dx-b after its read.
func TestStampedSettingWriteNamesAValueInsertedBesideIt(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	for _, m := range []string{"dx-a", "dx-b"} {
		if _, err := embedmigration.RegisterModel(ctx, pool, embedmigration.ModelParams{
			ModelKey: m, Family: "test", NativeDims: 1024, StoredDims: 1024}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return embedmigration.SwitchServing(ctx, tx, "dx-a") }); err != nil {
		t.Fatal(err)
	}
	const key = "query.semantic_floor"

	other, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(ctx) }()
	if err := embedmigration.SwitchServing(ctx, other, "dx-b"); err != nil {
		t.Fatal(err)
	}
	if d, err := store.UpsertSettingStampedDisplacing(ctx, other, key, store.GlobalScope, json.RawMessage(`0.5`), nil); err != nil || d != nil {
		t.Fatalf("the write under dx-b: displaced %+v, %v; want none (no row before it)", d, err)
	}

	type result struct {
		d   *store.DisplacedSetting
		err error
	}
	done := make(chan result, 1)
	go func() {
		var r result
		r.err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			var err error
			r.d, err = store.UpsertSettingStampedDisplacing(ctx, tx, key, store.GlobalScope, json.RawMessage(`0.4`), nil)
			return err
		})
		done <- r
	}()
	if !waitLockWaiters(pool, 1) {
		t.Fatal("the write under dx-a does not wait for the row of the write under dx-b")
	}
	if err := other.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var r result
	select {
	case r = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the write under dx-a did not end")
	}
	if r.err != nil {
		t.Fatal(r.err)
	}
	if r.d == nil || r.d.Model != "dx-b" || string(r.d.Value) != "0.5" {
		t.Fatalf("the write that replaced dx-b's 0.5 names %+v; want value 0.5 written under dx-b", r.d)
	}
	var value, stamp string
	if err := pool.QueryRow(ctx, `SELECT value::text, metadata->>'embed_model' FROM context_settings WHERE key = $1 AND scope = '_global'`, key).Scan(&value, &stamp); err != nil {
		t.Fatal(err)
	}
	if value != "0.4" || stamp != "dx-a" {
		t.Errorf("row after both writes: %s under %s; want 0.4 under dx-a (the write that committed last)", value, stamp)
	}
}

// TestStampedSettingWriteNamesOnlyAnotherModelsValue pins the answers the
// upsert's own report keeps: no row before (none), a row of the same model
// (none), an unstamped row (none), a row of another model (named), and no
// serving model (none, the stamp stays).
func TestStampedSettingWriteNamesOnlyAnotherModelsValue(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	write := func(t *testing.T, key, value string) *store.DisplacedSetting {
		t.Helper()
		var d *store.DisplacedSetting
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			var err error
			d, err = store.UpsertSettingStampedDisplacing(ctx, tx, key, store.GlobalScope, json.RawMessage(value), nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return d
	}
	serve := func(m string) {
		t.Helper()
		if _, err := embedmigration.RegisterModel(ctx, pool, embedmigration.ModelParams{
			ModelKey: m, Family: "test", NativeDims: 1024, StoredDims: 1024}, nil); err != nil {
			t.Fatal(err)
		}
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return embedmigration.SwitchServing(ctx, tx, m) }); err != nil {
			t.Fatal(err)
		}
	}
	const floor, eps = "query.semantic_floor", "recall_check.epsilon"

	if d := write(t, floor, `0.3`); d != nil {
		t.Errorf("no model serves: displaced %+v, want none", d)
	}
	serve("dn-a")
	if d := write(t, floor, `0.31`); d != nil {
		t.Errorf("an unstamped row: displaced %+v, want none", d)
	}
	if d := write(t, floor, `0.32`); d != nil {
		t.Errorf("a row of the same model: displaced %+v, want none", d)
	}
	if d := write(t, eps, `0.01`); d != nil {
		t.Errorf("no row before: displaced %+v, want none", d)
	}
	serve("dn-b")
	if d := write(t, floor, `0.4`); d == nil || d.Model != "dn-a" || string(d.Value) != "0.32" {
		t.Errorf("a row of another model: displaced %+v, want 0.32 under dn-a", d)
	}
}

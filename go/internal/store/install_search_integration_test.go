//go:build integration

// Issue #342, migration 218: context_install.leave_out_never_ranked_default is
// true exactly on a database whose first migration run had migration 218, and
// it stays what it is: over a second run, and through a dump. What the
// database holds does not count, only whether it had a migration history. Every
// case runs the production runner (store.RunMigrations) on the history it
// names (go test -tags=integration -p 1 -run TestSearchInstallDefault
// ./internal/store/). TestDreamInstallDefault has the cases of the marker
// itself (a history of one row, a first boot that stopped halfway); here are
// the ones 218 adds:
//
//   - new: no history — true, again after a second run and in a restored dump;
//   - upgraded: a database a release at 217 installed, without a single block.
//     Its dream_default is true and stays so; the search default is false,
//     again after a second run and in a restored dump;
//   - old_dump_into_an_empty_database: the dump is of 217, the target has no
//     table — false;
//   - old_dump_over_a_new_installation: the history lacks 218 while the row
//     says true — false;
//   - chosen: settings rows and their audit rows are the same after the upgrade.
package store_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestSearchInstallDefault(t *testing.T) {
	ctx := context.Background()
	migrate := func(t *testing.T, pool *pgxpool.Pool) {
		t.Helper()
		if err := store.RunMigrations(ctx, pool); err != nil {
			t.Fatalf("RunMigrations: %v", err)
		}
	}
	want := func(t *testing.T, pool *pgxpool.Pool, when string, wantOn bool) {
		t.Helper()
		on, err := store.LoadSearchInstallDefault(ctx, pool)
		if err != nil {
			t.Fatalf("%s: LoadSearchInstallDefault: %v", when, err)
		}
		if on != wantOn {
			t.Errorf("%s: leave_out_never_ranked_default = %v, want %v", when, on, wantOn)
		}
	}

	t.Run("new", func(t *testing.T) {
		pool, dsn := testdb.SetupTestDBUpToWithDSN(t, 0)
		migrate(t, pool)
		want(t, pool, "first run", true)
		migrate(t, pool)
		want(t, pool, "second run", true)
		restored := testdb.RestoreIntoFreshDB(t, pool, dsn, "sdef_new_restored")
		migrate(t, restored)
		want(t, restored, "restored from its dump", true)
	})

	t.Run("upgraded", func(t *testing.T) {
		pool, dsn := testdb.SetupTestDBUpToWithDSN(t, 217)
		var blocks int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks`).Scan(&blocks); err != nil || blocks != 0 {
			t.Fatalf("fixture: %d blocks (%v), want an installation without one", blocks, err)
		}
		migrate(t, pool)
		want(t, pool, "upgrade", false)
		if dream, err := store.LoadDreamInstallDefault(ctx, pool); err != nil || !dream {
			t.Errorf("dream_default after 218 = %v (%v), want the true 192 recorded", dream, err)
		}
		migrate(t, pool)
		want(t, pool, "second run", false)
		restored := testdb.RestoreIntoFreshDB(t, pool, dsn, "sdef_upgraded_restored")
		migrate(t, restored)
		want(t, restored, "restored from its dump", false)
	})

	t.Run("old_dump_into_an_empty_database", func(t *testing.T) {
		pool, dsn := testdb.SetupTestDBUpToWithDSN(t, 217)
		restored := testdb.RestoreIntoFreshDB(t, pool, dsn, "sdef_old_dump")
		migrate(t, restored)
		want(t, restored, "a dump of 217 in an empty database", false)
	})

	t.Run("old_dump_over_a_new_installation", func(t *testing.T) {
		pool := testdb.SetupTestDBUpTo(t, 0)
		migrate(t, pool)
		want(t, pool, "fixture", true)
		if _, err := pool.Exec(ctx, `DELETE FROM _migrations WHERE version = 218`); err != nil {
			t.Fatalf("drop 218 from the history: %v", err)
		}
		migrate(t, pool)
		want(t, pool, "a history without 218", false)
	})

	t.Run("chosen", func(t *testing.T) {
		const key = "search.leave_out_never_ranked"
		pool := testdb.SetupTestDBUpTo(t, 217)
		// Chosen, changed and taken back: rows and history of every kind.
		for _, w := range []struct{ scope, value string }{
			{store.GlobalScope, `true`}, {store.GlobalScope, `false`}, {"private", `true`}, {"shared", `true`}, {"shared", ``},
		} {
			if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				if w.value == "" {
					_, err := store.DeleteSetting(ctx, tx, key, w.scope, nil)
					return err
				}
				return store.UpsertSetting(ctx, tx, key, w.scope, json.RawMessage(w.value), nil)
			}); err != nil {
				t.Fatalf("set %s at %s to %q: %v", key, w.scope, w.value, err)
			}
		}
		state := func() (rows, audit string) {
			t.Helper()
			if err := pool.QueryRow(ctx, `SELECT
				(SELECT jsonb_agg(to_jsonb(s) ORDER BY s.key, s.scope)::text FROM context_settings s),
				(SELECT jsonb_agg(to_jsonb(a) ORDER BY a.id)::text FROM context_settings_audit a)`).Scan(&rows, &audit); err != nil {
				t.Fatalf("read the settings: %v", err)
			}
			return rows, audit
		}
		rows, audit := state()
		// This file alone: a later one that ships a block type (219) writes
		// that row's history, which is not a change to what was chosen here.
		if err := store.RunMigrationsUpTo(ctx, pool, 218); err != nil {
			t.Fatalf("RunMigrationsUpTo 218: %v", err)
		}
		if gotRows, gotAudit := state(); gotRows != rows || gotAudit != audit {
			t.Errorf("the upgrade changed what an operator chose:\nrows  %s\nwant  %s\naudit %s\nwant  %s", gotRows, rows, gotAudit, audit)
		}
	})

	t.Run("no_row", func(t *testing.T) {
		pool := testdb.SetupTestDB(t)
		if _, err := pool.Exec(ctx, `DELETE FROM context_install`); err != nil {
			t.Fatalf("delete the row: %v", err)
		}
		want(t, pool, "without the row", false)
	})
}

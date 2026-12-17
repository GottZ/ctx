//go:build integration

package settings_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestReloadsOfOneStorePublishInTheOrderTheyRead (issue #651, point 13): a
// reload reads the override rows bound to the serving model, builds and
// publishes. One that read before a swap moved the pointer and published
// after the reload the swap's NOTIFY started brought the other model's
// cosine value back until the next reload. The reloads of one config store
// read, build and publish one after the other: the later one reads after the
// earlier one published.
func TestReloadsOfOneStorePublishInTheOrderTheyRead(t *testing.T) {
	resetEnvIT(t)
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	for _, m := range []string{"rs-a", "rs-b"} {
		if _, err := embedmigration.RegisterModel(ctx, pool, embedmigration.ModelParams{
			ModelKey: m, Family: "test", NativeDims: 1024, StoredDims: 1024}, nil); err != nil {
			t.Fatal(err)
		}
	}
	serve := func(m string) {
		t.Helper()
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return embedmigration.SwitchServing(ctx, tx, m) }); err != nil {
			t.Fatal(err)
		}
	}
	serve("rs-a")
	upsertIT(t, pool, "query.semantic_floor", `0.4`)
	if _, err := pool.Exec(ctx, `UPDATE context_settings SET metadata = '{"embed_model":"rs-a"}' WHERE key = 'query.semantic_floor'`); err != nil {
		t.Fatal(err)
	}
	envCfg, _ := config.FromEnv()
	st := config.NewStore(envCfg)
	if err := settings.Reload(ctx, pool, st); err != nil {
		t.Fatal(err)
	}
	if f := st.Snapshot().Query.SemanticFloor; f != 0.4 {
		t.Fatalf("fixture: semantic_floor under rs-a = %v, want 0.4", f)
	}

	// The first reload reads under rs-a and stops before its build.
	loaded, release := make(chan struct{}), make(chan struct{})
	calls := 0
	defer settings.SetReloadAfterLoadHookForTest(func() {
		calls++
		if calls == 1 {
			close(loaded)
			<-release
		}
	})()
	first := make(chan error, 1)
	go func() { first <- settings.Reload(ctx, pool, st) }()
	<-loaded

	// The swap moves the pointer; its NOTIFY starts the second reload.
	serve("rs-b")
	second := make(chan error, 1)
	go func() { second <- settings.Reload(ctx, pool, st) }()
	secondDone := false
	select {
	case err := <-second:
		if err != nil {
			t.Fatal(err)
		}
		secondDone = true // not serialized: it published while the first one held its rows
	case <-time.After(300 * time.Millisecond):
		// Serialized: it waits for the first one.
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if !secondDone {
		select {
		case err := <-second:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the second reload did not end")
		}
	}
	if f := st.Snapshot().Query.SemanticFloor; f != 0 {
		t.Errorf("semantic_floor after both reloads = %v, want 0: the row was written under rs-a, rs-b serves", f)
	}
}

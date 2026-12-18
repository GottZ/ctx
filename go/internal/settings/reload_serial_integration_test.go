//go:build integration

package settings_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/testdb"
)

// holdFirstReload installs the after-load hook so that the first reload that
// reaches it stops there, holding the store's reload lock, until release is
// called. release is idempotent and runs again at the end of the test, before
// the hook is removed: a test that ends early (a failed step, t.Fatal) leaves
// no reload behind on the hook (issue #660, point 10).
func holdFirstReload(t *testing.T) (loaded <-chan struct{}, release func()) {
	t.Helper()
	l, r := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(r) }) }
	var calls atomic.Int32
	restore := settings.SetReloadAfterLoadHookForTest(func() {
		if calls.Add(1) == 1 {
			close(l)
			<-r
		}
	})
	t.Cleanup(func() {
		release()
		restore()
	})
	return l, release
}

// awaitReload waits for a reload's result, bounded: a reload that never ends
// fails the test with what instead of holding it until the package timeout.
func awaitReload(t *testing.T, done <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not end within 10 s", what)
		return nil
	}
}

// awaitLoaded waits until the first reload holds its rows at the hook; a
// first reload that failed before (its read of the rows) reports its error
// instead of leaving the wait open (issue #660, point 10).
func awaitLoaded(t *testing.T, loaded <-chan struct{}, first <-chan error) {
	t.Helper()
	select {
	case <-loaded:
	case err := <-first:
		t.Fatalf("the first reload ended before its build: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the first reload did not reach its build within 10 s")
	}
}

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
	loaded, release := holdFirstReload(t)
	first := make(chan error, 1)
	go func() { first <- settings.Reload(ctx, pool, st) }()
	awaitLoaded(t, loaded, first)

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
	release()
	if err := awaitReload(t, first, "the first reload"); err != nil {
		t.Fatal(err)
	}
	if !secondDone {
		if err := awaitReload(t, second, "the second reload"); err != nil {
			t.Fatal(err)
		}
	}
	if f := st.Snapshot().Query.SemanticFloor; f != 0 {
		t.Errorf("semantic_floor after both reloads = %v, want 0: the row was written under rs-a, rs-b serves", f)
	}
}

// TestAReloadWaitingForAnotherEndsWithItsContext (issue #660, point 5): the
// reloads of one store wait for each other (point 13 of #651), and the wait
// did not watch the waiting caller's context. A settings write's follow-up
// reload carries a bound of 10 s (handler followUpContext, inside the
// shutdown's drain); behind a reload that hung — the listener's, whose
// context lives as long as the process, its read of the rows held by a table
// lock — it waited past that bound. It ends with its context now.
func TestAReloadWaitingForAnotherEndsWithItsContext(t *testing.T) {
	resetEnvIT(t)
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	envCfg, _ := config.FromEnv()
	st := config.NewStore(envCfg)

	loaded, release := holdFirstReload(t)
	first := make(chan error, 1)
	go func() { first <- settings.Reload(ctx, pool, st) }()
	awaitLoaded(t, loaded, first)

	const bound = 200 * time.Millisecond
	wctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	second := make(chan error, 1)
	start := time.Now()
	go func() { second <- settings.Reload(wctx, pool, st) }()
	var err error
	select {
	case err = <-second:
	case <-time.After(3 * time.Second):
		release() // the wait ignored the context: let it end to report
		err = awaitReload(t, second, "the waiting reload")
	}
	took := time.Since(start)
	if took > 2*time.Second {
		t.Errorf("the waiting reload returned after %s, its context ended after %s: it waited for the other reload past its context", took.Round(time.Millisecond), bound)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the waiting reload = %v, want its context's end (context.DeadlineExceeded)", err)
	}
	release()
	if err := awaitReload(t, first, "the first reload"); err != nil {
		t.Fatal(err)
	}
}

//go:build integration

// The backoff of a failed sync is about the token it had (issue #839, point 5),
// also where the new one is written while the failure is recorded.
//
//	go test -tags=integration ./internal/store/ -run TestAFailedSyncSetsNoBackoffOnAnotherToken -count=1 -v
package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestAFailedSyncSetsNoBackoffOnAnotherToken(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	tn, err := store.CreateTenant(ctx, pool, "fstok", "fstok")
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := store.CreateProject(ctx, pool, store.CreateProjectParams{
		TenantID: tn.ID, ScopeName: "fstok:repo", Identity: "github:o/r", Forge: json.RawMessage(`{"kind":"github","owner":"o","repo":"r"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	fail := func(token string) (bool, error) {
		ran := store.SyncRunWith{Forge: p.Forge, TokenRead: token != "unread"}
		if token != "" && ran.TokenRead {
			ran.Token = []byte(token)
		}
		return store.FailProjectSync(ctx, pool, p.ID, ran, "rate limited", time.Now().Add(time.Hour), 1)
	}
	waits := func() bool {
		t.Helper()
		row, err := store.GetProjectByID(ctx, pool, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		return row.BackoffUntil != nil
	}
	// set writes a token as forge.SyncManager.SetToken does, and runs meanwhile
	// with its transaction open.
	set := func(seal string, meanwhile func()) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		name := store.ForgeTokenSecretName(p.ID)
		if err := store.LockForgeTarget(ctx, tx, p.ID, p.Forge); err != nil {
			t.Fatal(err)
		}
		if _, err := store.PutSecret(ctx, tx, name, p.Scope, []byte(seal), []byte("sealed"), 1, nil); err != nil {
			t.Fatal(err)
		}
		if err := store.SetProjectToken(ctx, tx, p.ID, name); err != nil {
			t.Fatal(err)
		}
		meanwhile()
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}

	if held, err := fail(""); err != nil || !held || !waits() {
		t.Errorf("a run without a token, the project without one: held %v, %v", held, err)
	}
	set("first", func() {})
	if held, err := fail(""); err != nil || held || waits() {
		t.Errorf("a run without a token, the project with one by now: held %v, %v", held, err)
	}
	for _, token := range []string{"first", "unread"} {
		set("first", func() {}) // ends the wait
		if held, err := fail(token); err != nil || !held || !waits() {
			t.Errorf("a run with the project's token (%s): held %v, %v", token, held, err)
		}
	}

	type answer struct {
		held bool
		err  error
	}
	done := make(chan answer, 1)
	watch := testdb.NewLockWatcher(t, pool)
	set("second", func() {
		go func() {
			held, err := fail("first")
			done <- answer{held, err}
		}()
		watch.Wait(t, 1) // for the project row, which the token's writer has
	})
	if a := <-done; a.err != nil || a.held || waits() {
		t.Errorf("THE OLD TOKEN'S WAIT: a run with the token replaced while its failure was recorded: held %v, %v", a.held, a.err)
	}
}

//go:build integration

// The token writer holds the project row from its target check to its ref
// write (LockForgeTarget, review of this change): a PATCH of the forge that
// comes in between waits, then finds the token and drops it. Without the
// row lock the PATCH saw no token, wrote the new target, and the token set
// for the old one landed on it.
//
//	go test -tags=integration ./internal/store/ -run TestATokenSetHoldsTheProjectAgainstAPatchOfItsTarget -count=1 -v
package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestATokenSetHoldsTheProjectAgainstAPatchOfItsTarget(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	tn, err := store.CreateTenant(ctx, pool, "tklock", "tklock")
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := store.CreateProject(ctx, pool, store.CreateProjectParams{
		TenantID: tn.ID, ScopeName: "tklock:repo", Identity: "github:o/r",
		Forge: json.RawMessage(`{"kind":"github","owner":"o","repo":"r","api_base":"https://a.example.com/api/v3"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	// The token writer's transaction as forge.SyncManager.SetToken runs it
	// (gate and target check, secret row, ref), held open after the secret.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	name := "forge.token." + p.ID
	if err := store.LockForgeTarget(ctx, tx, p.ID, p.Forge); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutSecret(ctx, tx, name, p.Scope, []byte("nonce"), []byte("sealed"), 1, nil); err != nil {
		t.Fatal(err)
	}

	type result struct {
		dropped bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		_, dropped, err := store.UpdateProject(ctx, pool, p.ID, nil,
			json.RawMessage(`{"kind":"github","owner":"o","repo":"r","api_base":"https://b.example.com/api/v3"}`), "")
		done <- result{dropped, err}
	}()
	waited := false
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && !waited; time.Sleep(10 * time.Millisecond) {
		select {
		case r := <-done:
			t.Fatalf("the PATCH finished while the token set held the project (dropped %v, %v), want it to wait", r.dropped, r.err)
		default:
		}
		// Three connections of the pool at most (the token set, the PATCH,
		// this probe), and a deadline on the probe all the same.
		var n int
		qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := pool.QueryRow(qctx, `SELECT count(*) FROM pg_stat_activity
			  WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		waited = n > 0
	}
	if !waited {
		t.Fatal("the PATCH neither finished nor waited for a lock")
	}
	if err := store.SetProjectToken(ctx, tx, p.ID, name); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var r result
	select {
	case r = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the PATCH did not finish within 30 s after the token set")
	}
	if r.err != nil || !r.dropped {
		t.Fatalf("the PATCH after the token set: dropped %v, %v — want the token dropped", r.dropped, r.err)
	}
	var ref *string
	var secrets int
	if err := pool.QueryRow(ctx, `SELECT token_secret, (SELECT count(*) FROM context_secrets WHERE name = $2)
		  FROM context_projects WHERE id = $1::uuid`, p.ID, name).Scan(&ref, &secrets); err != nil {
		t.Fatal(err)
	}
	if ref != nil || secrets != 0 {
		t.Errorf("after the PATCH: token ref %v, %d sealed secret(s) — want none", ref, secrets)
	}
}

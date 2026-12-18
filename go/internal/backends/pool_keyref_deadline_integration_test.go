//go:build integration

// Review bot on #657: a reload whose own context ends while it resolves a
// row's secret publishes nothing — the previous snapshot stays, with its
// keys — and returns the context's error, so a caller with a deadline (the
// reload drain of events.ReloadAfterSpaceMoved) knows to try again. A secret
// that does not resolve for another reason keeps the row keyless, as before
// (a 401 at call time triggers the reload self-heal).
//
//	go test -tags=integration ./internal/backends/ -run TestReload_KeyLookupPastTheDeadline -count=1 -v
package backends_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestReload_KeyLookupPastTheDeadline(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_backends (name, base_url, scope, api_key_ref) VALUES ('keyed', 'https://keyed.example.com/v1', $1, 'the-ref')`,
		backends.GlobalScope); err != nil {
		t.Fatalf("seed backend: %v", err)
	}
	keyOf := func(p *backends.Pool) (string, bool) {
		for _, b := range p.Snapshot() {
			if b.Name == "keyed" {
				return b.APIKey, true
			}
		}
		return "", false
	}

	mode := "answer"
	resolver := func(ctx context.Context, _, _, _ string) (string, error) {
		switch mode {
		case "stall":
			<-ctx.Done()
			return "", ctx.Err()
		case "refuse":
			return "", errors.New("secret not found")
		}
		return "the-key", nil
	}
	p := backends.NewPool(pool, resolver)
	if err := p.Reload(ctx); err != nil {
		t.Fatalf("first reload: %v", err)
	}
	if key, _ := keyOf(p); key != "the-key" {
		t.Fatalf("fixture: key %q after the first reload", key)
	}

	// The lookup outlasts the reload's deadline: an error, and the previous
	// snapshot with its key stays.
	mode = "stall"
	dctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	err := p.Reload(dctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("reload past its deadline returned %v, want the deadline", err)
	}
	if key, ok := keyOf(p); !ok || key != "the-key" {
		t.Fatalf("after a reload cut by its deadline the row has key %q (in snapshot %v) — want the previous snapshot's key", key, ok)
	}

	// Any other refusal keeps the row, keyless, as before.
	mode = "refuse"
	if err := p.Reload(ctx); err != nil {
		t.Fatalf("reload with a refused secret: %v, want nil (the row stays keyless)", err)
	}
	if key, ok := keyOf(p); !ok || key != "" {
		t.Fatalf("after a refused secret the row has key %q (in snapshot %v), want it keyless", key, ok)
	}
}

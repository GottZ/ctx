//go:build integration

package llm_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
)

//	go test -tags=integration ./internal/llm/ -run TestArchivePurgeOfABlocklessHomeScope -count=1 -v

// archPurgeAll is manage purge without a filter (store.PurgeScope, the dry
// run, then the run with the confirmed count) and returns what it deleted.
func archPurgeAll(t *testing.T, pool *pgxpool.Pool, scope string) *store.PurgeDeleted {
	t.Helper()
	ctx := context.Background()
	dry, err := store.PurgeScope(ctx, pool, store.PurgeQuery{Scope: scope, AllTenants: true})
	if err != nil {
		t.Fatal(err)
	}
	n := dry.Counted.Blocks
	res, err := store.PurgeScope(ctx, pool, store.PurgeQuery{Scope: scope, AllTenants: true, ConfirmBlocks: &n})
	if err != nil {
		t.Fatal(err)
	}
	return res.Deleted
}

// TestArchivePurgeOfABlocklessHomeScopeTakesTheQueryRows (#716 round 2, P1;
// the reviewer's M-1): a caller whose home scope holds no block (a key that
// reads other scopes) leaves a translation row under its home scope. An
// unfiltered purge of that scope takes it, although the scope has no block
// and no blob to delete.
func TestArchivePurgeOfABlocklessHomeScopeTakesTheQueryRows(t *testing.T) {
	f := newArchFix(t)
	answer := `{"choices":[{"index":0,"message":{"role":"assistant","content":"{\"dates\":[]}"},"finish_reason":"stop"}]}`
	b := newWireBackend(t, func(*http.Request) []byte { return []byte(answer) }, nil)
	p := seedPool(backends.Backend{ID: "w", Name: "w", Host: b.srv.URL, Protocol: backends.ProtocolOpenAI, Model: "m",
		Trust: backends.TrustFull, Enabled: true, Roles: []string{backends.RoleTranslate}})
	// al-a2 is a scope of the listed tenant A without a block.
	if _, err := llm.TranslateQuery(owner(f.a, "al-a2"), f.pool, p, nil, "al-a2", backends.SensPersonal,
		"Wie lautet das Passwort von Alice?", "", 0, integrationAdmission(t)); err != nil {
		t.Fatalf("TranslateQuery: %v", err)
	}
	f.settle(t)
	if n := len(f.rows(t, "query-translate")); n != 1 {
		t.Fatalf("%d translation rows, want 1", n)
	}
	del := archPurgeAll(t, f.pool, "al-a2")
	if n := len(f.rows(t, "query-translate")); n != 0 {
		t.Errorf("unfiltered purge of the caller's home scope (deleted %+v) left %d translation row(s) without block_ids that predate it", del, n)
	}
}

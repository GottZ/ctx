//go:build integration

// Harrier wave 1: the equivalence probe embeds the unsaved candidate under
// the prefixes its model has in the register the pool holds — the vectors
// the row would serve once saved. A candidate built from a spec has no pool
// snapshot of its own; without the pool's register it embedded every model
// with the built-in prefixes.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedEquivUnsavedCandidateCarriesTheRegister -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestEmbedEquivUnsavedCandidateCarriesTheRegister(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims, query_prefix, document_prefix)
		 VALUES ('card', 'test', 1024, 1024, 'Q> ', '')`); err != nil {
		t.Fatalf("register: %v", err)
	}
	h := emcHandler(pool)
	if err := h.backendPool.Reload(ctx); err != nil {
		t.Fatalf("pool reload: %v", err)
	}
	url := "http://10.0.0.9:8081"
	spec := &backendSpec{BaseURL: &url, ModelMap: json.RawMessage(`{"embed":"card"}`)}
	cand, failure := h.equivCandidate(ctx, manageRequest{}, spec)
	if failure != "" {
		t.Fatalf("equivCandidate: %s", failure)
	}
	if got := embed.PrefixFor(cand, cand.Model, embed.PrefixQuery); got != "Q> " {
		t.Errorf("unsaved candidate's query prefix = %q, want the register's \"Q> \"", got)
	}
	if got := embed.PrefixFor(cand, cand.Model, embed.PrefixDocument); got != "" {
		t.Errorf("unsaved candidate's document prefix = %q, want none", got)
	}
}

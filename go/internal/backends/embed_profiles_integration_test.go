//go:build integration

// Migration 200: Pool.Reload reads the embedding model register in the same
// reload as the rows and hands it to every row of the snapshot, so the model
// a role resolves to and the prefixes it embeds under come from one read.
// NULL stays nil (the built-in prefix), an empty string stays "" (no prefix).
//
//	go test -tags=integration ./internal/backends/ -run TestPoolReloadCarriesTheEmbedRegister -count=1 -v
package backends_test

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestPoolReloadCarriesTheEmbedRegister(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	insertBackend(t, pool, "reg-a", "http://127.0.0.1:11434", backends.GlobalScope)
	insertBackend(t, pool, "reg-b", "http://127.0.0.1:11435", backends.GlobalScope)
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims, query_prefix, document_prefix)
		 VALUES ('card', 'test', 1024, 1024, 'Q> ', '')`); err != nil {
		t.Fatalf("register: %v", err)
	}

	p := backends.NewPool(pool, nil)
	if err := p.Reload(ctx); err != nil {
		t.Fatalf("reload: %v", err)
	}
	snap := p.Snapshot()
	if len(snap) != 2 {
		t.Fatalf("snapshot rows = %d, want 2", len(snap))
	}
	for _, b := range snap {
		card, ok := b.EmbedProfile("card")
		if !ok || card.QueryPrefix == nil || *card.QueryPrefix != "Q> " || card.DocumentPrefix == nil || *card.DocumentPrefix != "" {
			t.Errorf("%s: register row 'card' = %+v ok=%v, want query 'Q> ', document ''", b.Name, card, ok)
		}
		eightB, ok := b.EmbedProfile("qwen3-embedding-8b")
		if !ok || eightB.QueryPrefix != nil || eightB.DocumentPrefix != nil {
			t.Errorf("%s: 114's row = %+v ok=%v, want registered with both prefixes NULL", b.Name, eightB, ok)
		}
		if _, ok := b.EmbedProfile("unregistered"); ok {
			t.Errorf("%s: an unregistered model reads as registered", b.Name)
		}
	}
	if _, ok := p.EmbedProfiles()["card"]; !ok {
		t.Error("Pool.EmbedProfiles misses the row the rows carry")
	}
}

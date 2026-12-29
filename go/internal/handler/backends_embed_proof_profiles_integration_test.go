//go:build integration

// PR #638 review (CodeRabbit, backends_embed_space.go): an equivalence proof
// holds for the prefixes both models were probed under. A proof carries the
// digest of each side's effective prefixes; one without them (every proof
// made before migration 200, when no model had prefixes of its own) counts
// as made under ctx's built-in pair. A proof whose model was registered with
// other prefixes after the probe no longer lets a row into the column's
// space, and the live proofs of rows on built-in prefixes stay valid.
//
//	go test -tags=integration ./internal/handler/ -run TestBackendEmbedProofProfiles -count=1 -v
package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestBackendEmbedProofProfiles(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool) // both models registered without prefixes: the built-in pair
	if _, err := pool.Exec(ctx, `INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status, finished_at)
		VALUES ($1, $2, 'x', 'done', now())`, emcFromModel, emcToModel); err != nil {
		t.Fatalf("seed done migration: %v", err)
	}
	proofFor := func(model string) map[string]any {
		return map[string]any{"embed_equivalence_verified": true, "embed_equivalence_proof": map[string]any{
			"ref_model": emcToModel, "model": model, "min_cosine": 0.999, "reference": "x", "samples": 6, "checked_at": "2026-12-16T00:00:00Z"}}
	}
	create := func(name, model string) int {
		t.Helper()
		rec := manageAdminNoKey(t, h, map[string]any{"action": "backend-create", "data": map[string]any{
			"name": name, "base_url": "http://10.0.0.7:8081", "protocol": "openai", "locality": "lan",
			"roles": []string{"embed"}, "model_map": map[string]any{"default": model}, "metadata": proofFor(model)}})
		return rec.Code
	}

	// A proof without digests, both models on the built-in pair: valid (the
	// live proofs of rows on an unregistered alias are of this kind).
	if code := create("legacy-proof-builtin", "alias-unregistered"); code != http.StatusOK {
		t.Errorf("legacy proof, both sides on the built-in pair = %d, want 200", code)
	}
	// The same proof after its model was registered with prefixes of its
	// own: the probe never compared those.
	if _, err := pool.Exec(ctx, `INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims, query_prefix, document_prefix)
		VALUES ('alias-reprefixed', 'emc', 1024, 1024, 'Query: ', '')`); err != nil {
		t.Fatal(err)
	}
	if code := create("legacy-proof-reprefixed", "alias-reprefixed"); code != http.StatusUnprocessableEntity {
		t.Errorf("proof made before its model got prefixes of its own = %d, want 422", code)
	}
}

// TestEmbedProofRecordsPrefixDigests: the probe's proof names the digest of
// the prefixes each side was probed under — here both on the built-in pair.
func TestEmbedProofRecordsPrefixDigests(t *testing.T) {
	ref := backends.Backend{Model: "m-ref"}
	q, d := "Query: ", ""
	reg := backends.EmbedProfiles{"m-cand": {QueryPrefix: &q, DocumentPrefix: &d}}
	cand := backends.Backend{Model: "m-cand", EmbedProfiles: reg}
	if got, want := prefixDigestOf(&ref, ref.Model), embedmigration.PrefixDigest(backends.EmbedProfile{}); got != want {
		t.Errorf("unregistered reference digest = %s, want the built-in pair's %s", got, want)
	}
	if prefixDigestOf(&cand, cand.Model) == embedmigration.PrefixDigest(backends.EmbedProfile{}) {
		t.Error("a model with prefixes of its own has the built-in pair's digest")
	}
}

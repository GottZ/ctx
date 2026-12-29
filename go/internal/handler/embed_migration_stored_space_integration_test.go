//go:build integration

// Harrier wave 1c, review finding M3 (c): the endpoint probe tells two models
// apart on one endpoint, it does not tell whether a row answers in the space
// of the vectors the migration already stored. A row moved, during the run,
// to an endpoint that routes by name but serves another model under
// to_model's name passed every probe at the confirm, and the swap made a
// column of two spaces serving. The confirm now also embeds a stored block on
// every row that supplies the migration's vectors, as the arm embeds it, and
// refuses a row whose vector is not the stored one's space.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedMigrationConfirmHoldsTheStoredSpace -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// spaceEndpoint routes by name: emcFromModel answers seed 1, emcToModel
// toSeed, any other name 404.
func spaceEndpoint(t *testing.T, toSeed int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		seed := 0
		switch req.Model {
		case emcFromModel:
			seed = 1
		case emcToModel:
			seed = toSeed
		default:
			http.Error(w, `{"error":"model not found"}`, http.StatusNotFound)
			return
		}
		vec := make([]float64, 1024)
		for i := range vec {
			vec[i] = float64((i*seed*7919)%13) - 6
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestEmbedMigrationConfirmHoldsTheStoredSpace(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	good := spaceEndpoint(t, 2)
	emcSeedBackendAt(t, pool, good)
	emcNextIndexes(t, pool)
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-create",
		"data": map[string]any{"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}}))

	// The arm's work, through the production write paths: one block, its old
	// vector, and the vector the row answered for it under to_model.
	b, err := store.UpsertBlock(ctx, pool, "learnings", "stored space", "a block the migration stored", nil, nil, "private", true, store.SensitivityWrite{}, "knowledge")
	if err != nil {
		t.Fatal(err)
	}
	old := make([]float32, 1024)
	old[0] = 1
	if err := store.StoreEmbedding(ctx, pool, b.ID, emcFromModel, old); err != nil {
		t.Fatal(err)
	}
	if err := h.backendPool.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	var row backends.Backend
	for _, r := range h.backendPool.Snapshot() {
		if r.Name == emcBackendName {
			row = r
		}
	}
	row.Model = emcToModel
	next, _, err := embed.Embed(ctx, row, "stored space\n\na block the migration stored", embed.PrefixDocument)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.StoreEmbeddingNext(ctx, pool, b.ID, emcToModel, next); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET status = 'verifying', verify_started_at = now(), migrated_count = 1, referenced_count = 1,
		verify_report = '{"result":"green","completeness":{"result":"green","visibility_loss":0}}'::jsonb`); err != nil {
		t.Fatal(err)
	}

	// The row moves to an endpoint that routes by name, with another model
	// under to_model's name.
	if _, err := pool.Exec(ctx, `UPDATE context_backends SET base_url = $1, updated_at = now() WHERE name = $2`, spaceEndpoint(t, 5), emcBackendName); err != nil {
		t.Fatal(err)
	}
	rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "in another space") || !strings.Contains(rec.Body.String(), b.ID) {
		t.Fatalf("confirm with a row in another space than the stored vectors = %d %s, want 400 naming the block", rec.Code, rec.Body.String())
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM context_embed_migrations`).Scan(&status); err != nil || status != "verifying" {
		t.Errorf("status = %q (%v), want verifying", status, err)
	}

	// Back on the endpoint that stored the vectors: the confirm goes through
	// and shows the check.
	if _, err := pool.Exec(ctx, `UPDATE context_backends SET base_url = $1, updated_at = now() WHERE name = $2`, good, emcBackendName); err != nil {
		t.Fatal(err)
	}
	m := mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"}))
	p, _ := m["endpoint_probe"].(map[string]any)
	if c, _ := p["stored_cosine"].(float64); c < 0.999 || p["stored_block"] != b.ID {
		t.Errorf("confirm endpoint_probe = %v, want the stored block at cosine 1", p)
	}
}

// Review of this wave (finding 1): a row of restricted trust may see only the
// blocks it stored itself; the confirm compared it with its own vector and
// let a second space through. Every row other than to_backend is compared
// with to_backend's vector of the same block as well (target_cosine) when
// to_backend may see it.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedMigrationConfirmHoldsRowsToToBackend -count=1 -v
func TestEmbedMigrationConfirmHoldsRowsToToBackend(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	emcSeedBackendAt(t, pool, spaceEndpoint(t, 2))
	emcNextIndexes(t, pool)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := store.CreateBackend(ctx, tx, &backends.Backend{
		Name: "restricted-row", Host: spaceEndpoint(t, 5), Protocol: backends.ProtocolOllama,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustPublic, Locality: backends.LocalityLocal,
		Roles: []string{backends.RoleEmbed}, Priority: 200,
		ModelMap: map[string]backends.ModelSpec{"default": {Model: emcFromModel}, "embed": {Model: emcFromModel}, "embed_next": {Model: emcToModel}},
		Enabled: true, Scope: backends.GlobalScope,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-create",
		"data": map[string]any{"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}}))
	if err := h.backendPool.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	rowNamed := func(name string) backends.Backend {
		for _, r := range h.backendPool.Snapshot() {
			if r.Name == name {
				r.Model = emcToModel
				return r
			}
		}
		t.Fatalf("no row %s", name)
		return backends.Backend{}
	}
	// What the arm stored: an internal block from to_backend, a public one
	// from the restricted row — in another space.
	for _, c := range []struct {
		title, row string
		sens       store.SensitivityWrite
	}{
		{"internal block", emcBackendName, store.SensitivityWrite{}},
		{"public block", "restricted-row", store.SensitivityWrite{Value: backends.SensPublic, Manual: true}},
	} {
		b, err := store.UpsertBlock(ctx, pool, "learnings", c.title, "text of "+c.title, nil, nil, "private", true, c.sens, "knowledge")
		if err != nil {
			t.Fatal(err)
		}
		old := make([]float32, 1024)
		old[0] = 1
		if err := store.StoreEmbedding(ctx, pool, b.ID, emcFromModel, old); err != nil {
			t.Fatal(err)
		}
		next, _, err := embed.Embed(ctx, rowNamed(c.row), c.title+"\n\ntext of "+c.title, embed.PrefixDocument)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.StoreEmbeddingNext(ctx, pool, b.ID, emcToModel, next); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET status = 'verifying', verify_started_at = now(), migrated_count = 2, referenced_count = 2,
		verify_report = '{"result":"green","completeness":{"result":"green","visibility_loss":0}}'::jsonb`); err != nil {
		t.Fatal(err)
	}
	rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "restricted-row") || !strings.Contains(rec.Body.String(), "to_backend's vector") {
		t.Fatalf("confirm with a restricted row in another space = %d %s, want 400 naming it against to_backend's vector", rec.Code, rec.Body.String())
	}
}

// Issue #650 point 3: a row whose oldest stored block it may see is one
// to_backend may not see — a block the row stored itself — was compared with
// that vector only, which can be its own, and target_cosine stayed unset: a
// full-trust row in another space passed the confirm beside a public-only
// to_backend. Such a row and to_backend now also embed the fixed text of the
// space check, and must agree.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedMigrationConfirmHoldsARowToToBackendOnTheFixedText -count=1 -v
func TestEmbedMigrationConfirmHoldsARowToToBackendOnTheFixedText(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	emcSeedBackendAt(t, pool, spaceEndpoint(t, 2))
	if _, err := pool.Exec(ctx, `UPDATE context_backends SET trust = $1 WHERE name = $2`, string(backends.TrustPublic), emcBackendName); err != nil {
		t.Fatal(err)
	}
	emcNextIndexes(t, pool)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := store.CreateBackend(ctx, tx, &backends.Backend{
		Name: "full-row", Host: spaceEndpoint(t, 5), Protocol: backends.ProtocolOllama,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull, Locality: backends.LocalityLocal,
		Roles: []string{backends.RoleEmbed}, Priority: 200,
		ModelMap: map[string]backends.ModelSpec{"default": {Model: emcFromModel}, "embed": {Model: emcFromModel}, "embed_next": {Model: emcToModel}},
		Enabled: true, Scope: backends.GlobalScope,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-create",
		"data": map[string]any{"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}}))
	if err := h.backendPool.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	rowNamed := func(name string) backends.Backend {
		for _, r := range h.backendPool.Snapshot() {
			if r.Name == name {
				r.Model = emcToModel
				return r
			}
		}
		t.Fatalf("no row %s", name)
		return backends.Backend{}
	}
	// What the arm stored: the oldest block, internal, from the full-trust
	// row — in its own space; a public block from to_backend.
	for _, c := range []struct {
		title, row string
		sens       store.SensitivityWrite
	}{
		{"internal block", "full-row", store.SensitivityWrite{}},
		{"public block", emcBackendName, store.SensitivityWrite{Value: backends.SensPublic, Manual: true}},
	} {
		b, err := store.UpsertBlock(ctx, pool, "learnings", c.title, "text of "+c.title, nil, nil, "private", true, c.sens, "knowledge")
		if err != nil {
			t.Fatal(err)
		}
		old := make([]float32, 1024)
		old[0] = 1
		if err := store.StoreEmbedding(ctx, pool, b.ID, emcFromModel, old); err != nil {
			t.Fatal(err)
		}
		next, _, err := embed.Embed(ctx, rowNamed(c.row), c.title+"\n\ntext of "+c.title, embed.PrefixDocument)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.StoreEmbeddingNext(ctx, pool, b.ID, emcToModel, next); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET status = 'verifying', verify_started_at = now(), migrated_count = 2, referenced_count = 2,
		verify_report = '{"result":"green","completeness":{"result":"green","visibility_loss":0}}'::jsonb`); err != nil {
		t.Fatal(err)
	}
	rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "full-row") || !strings.Contains(rec.Body.String(), "to_backend's vector") {
		t.Fatalf("confirm with a full-trust row in another space beside a public-only to_backend = %d %s, want 400 naming it against to_backend's vector", rec.Code, rec.Body.String())
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM context_embed_migrations`).Scan(&status); err != nil || status != "verifying" {
		t.Errorf("status = %q (%v), want verifying", status, err)
	}
}

// Review of #644 (CodeRabbit T9): a row whose trust admits none of the
// stored blocks got no comparison at all at the confirm — no stored_cosine,
// no target_cosine — and its two distinct names passed the probe. The
// confirm flipped it, and after the swap it embeds the blocks its trust
// admits into the serving column under to_model with nothing that held its
// space to the stored one. Without a stored block it may see, such a row and
// to_backend embed a fixed text that carries no block's content, and must
// agree.
//
//	go test -tags=integration ./internal/handler/ -run TestEmbedMigrationConfirmHoldsARowThatSeesNoStoredBlock -count=1 -v
func TestEmbedMigrationConfirmHoldsARowThatSeesNoStoredBlock(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	emcSeedBackendAt(t, pool, spaceEndpoint(t, 2))
	emcNextIndexes(t, pool)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := store.CreateBackend(ctx, tx, &backends.Backend{
		Name: "public-row", Host: spaceEndpoint(t, 5), Protocol: backends.ProtocolOllama,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustPublic, Locality: backends.LocalityLocal,
		Roles: []string{backends.RoleEmbed}, Priority: 200,
		ModelMap: map[string]backends.ModelSpec{"default": {Model: emcFromModel}, "embed": {Model: emcFromModel}, "embed_next": {Model: emcToModel}},
		Enabled: true, Scope: backends.GlobalScope,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-create",
		"data": map[string]any{"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}}))
	if err := h.backendPool.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	var target backends.Backend
	for _, r := range h.backendPool.Snapshot() {
		if r.Name == emcBackendName {
			target = r
		}
	}
	target.Model = emcToModel
	// What the arm stored: one internal block, from to_backend. The public
	// row's trust admits none of the stored blocks.
	b, err := store.UpsertBlock(ctx, pool, "learnings", "internal block", "text of internal block", nil, nil, "private", true, store.SensitivityWrite{}, "knowledge")
	if err != nil {
		t.Fatal(err)
	}
	old := make([]float32, 1024)
	old[0] = 1
	if err := store.StoreEmbedding(ctx, pool, b.ID, emcFromModel, old); err != nil {
		t.Fatal(err)
	}
	next, _, err := embed.Embed(ctx, target, "internal block\n\ntext of internal block", embed.PrefixDocument)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.StoreEmbeddingNext(ctx, pool, b.ID, emcToModel, next); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET status = 'verifying', verify_started_at = now(), migrated_count = 1, referenced_count = 1,
		verify_report = '{"result":"green","completeness":{"result":"green","visibility_loss":0}}'::jsonb`); err != nil {
		t.Fatal(err)
	}
	rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "public-row") || !strings.Contains(rec.Body.String(), "to_backend's vector") {
		t.Fatalf("confirm with a row in another space that sees no stored block = %d %s, want 400 naming it against to_backend's vector", rec.Code, rec.Body.String())
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM context_embed_migrations`).Scan(&status); err != nil || status != "verifying" {
		t.Errorf("status = %q (%v), want verifying", status, err)
	}

	// The row on an endpoint in to_backend's space: the confirm goes through
	// and shows the comparison.
	if _, err := pool.Exec(ctx, `UPDATE context_backends SET base_url = $1, updated_at = now() WHERE name = 'public-row'`, spaceEndpoint(t, 2)); err != nil {
		t.Fatal(err)
	}
	m := mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"}))
	ps, _ := m["endpoint_probes"].([]any)
	for _, raw := range ps {
		p, _ := raw.(map[string]any)
		if p["target_backend"] != "public-row" {
			continue
		}
		if c, _ := p["target_cosine"].(float64); c < 0.999 || p["stored_block"] != nil {
			t.Errorf("public-row probe = %v, want target_cosine 1 and no stored_block", p)
		}
		return
	}
	t.Errorf("endpoint_probes = %v, want an entry for public-row", ps)
}

// TestEmbedMigrationConfirmHoldsToBackendToTheReference (issue #536): to_backend
// is the only row and may see no stored block (the one there is is longer than the
// checks send), so nothing compared its answers of today with the space the
// migration was created in. The confirm embeds the text of the space reference on
// it and compares with the vector stored at the create.
func TestEmbedMigrationConfirmHoldsToBackendToTheReference(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	good := spaceEndpoint(t, 2)
	emcSeedBackendAt(t, pool, good)
	emcNextIndexes(t, pool)
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-create",
		"data": map[string]any{"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}}))
	b, err := store.UpsertBlock(ctx, pool, "learnings", "a long block", strings.Repeat("too long for the checks ", 500), nil, nil, "private", true, store.SensitivityWrite{}, "knowledge")
	if err != nil {
		t.Fatal(err)
	}
	vec := make([]float32, 1024)
	vec[0] = 1
	if err := store.StoreEmbedding(ctx, pool, b.ID, emcFromModel, vec); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreEmbeddingNext(ctx, pool, b.ID, emcToModel, vec); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_embed_migrations SET status = 'verifying', verify_started_at = now(), migrated_count = 1, referenced_count = 1,
		verify_report = '{"result":"green","completeness":{"result":"green","visibility_loss":0}}'::jsonb`); err != nil {
		t.Fatal(err)
	}
	move := func(url string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE context_backends SET base_url = $1, updated_at = now() WHERE name = $2`, url, emcBackendName); err != nil {
			t.Fatal(err)
		}
	}
	move(spaceEndpoint(t, 5))
	rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "space reference") || !strings.Contains(rec.Body.String(), emcBackendName) {
		t.Fatalf("confirm with to_backend in another space than the reference = %d %s, want 400 naming the row", rec.Code, rec.Body.String())
	}
	move(good)
	m := mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"}))
	p, _ := m["endpoint_probe"].(map[string]any)
	if c, _ := p["reference_cosine"].(float64); c < 0.999 || p["stored_block"] != nil {
		t.Errorf("confirm endpoint_probe = %v, want the reference at cosine 1 and no stored block", p)
	}
}

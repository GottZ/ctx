//go:build integration

// Issue #653, points 5 and 2.
//
// Point 5: a vector write that looked for the column's model before the
// create of the store's first migration committed, and commits after the
// create read the labels, stores another model's vector unseen by either
// check. After an abort that vector stayed, and the next create refused
// from_model for it, with no command to embed the block again. The abort
// clears it.
//
// Point 2: an external row whose two embed roles name the model differently
// (the proven alias, and the serving model itself) has one proof for two
// names. The way out is one name for both, in one write.
//
//	go test -tags=integration ./internal/handler/ -run 'TestAbortClears|TestTwoNameEmbedRow' -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestAbortClearsTheVectorOfAWriteBesideTheFirstCreate(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	emcSeedBackend(t, pool)
	const edited, tenantModel = "emc-edited-away", "emc-tenant"
	for _, m := range []string{edited, tenantModel} {
		if _, err := pool.Exec(ctx, `INSERT INTO context_embed_models (model_key, family, native_dims, stored_dims) VALUES ($1, 'emc', 1024, 1024)`, m); err != nil {
			t.Fatal(err)
		}
	}
	// A tenant with an embed row of its own writes its scope's vectors under
	// its model, a migration or not.
	if _, err := pool.Exec(ctx, `INSERT INTO context_backends (name, base_url, protocol, provider_class, scope, trust, locality, roles, model_map)
		VALUES ('tenant-embed', 'https://embed.example.com', 'openai', 'generic', 'acme', 'full-trust', 'external', '{embed}', jsonb_build_object('default', $1::text))`, tenantModel); err != nil {
		t.Fatal(err)
	}
	vec := make([]float32, 1024)
	vec[0] = 1
	block := func(title, scope, label string) string {
		t.Helper()
		var id string
		var v any
		var l *string
		if label != "" {
			v, l = pgvec.NewVector(vec), &label
		}
		if err := pool.QueryRow(ctx, `INSERT INTO context_blocks (category, title, content, scope, sensitivity, embedding, embed_model)
			VALUES ('learnings', $1, 'c', $2, 'internal', $3, $4) RETURNING id::text`, title, scope, v, l).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	label := func(id string) string {
		t.Helper()
		var l *string
		if err := pool.QueryRow(ctx, `SELECT embed_model FROM context_blocks WHERE id = $1`, id).Scan(&l); err != nil {
			t.Fatal(err)
		}
		if l == nil {
			return ""
		}
		return *l
	}
	own, alias, beside := block("own", "shared", emcFromModel), block("alias", "shared", "an-alias"), block("beside", "shared", "")
	if _, err := pool.Exec(ctx, `INSERT INTO context_embed_failures (block_id, attempts, last_error, last_class, next_attempt_at, first_seen)
		VALUES ($1, 3, 'e', 'transport', 'infinity', now())`, beside); err != nil {
		t.Fatal(err)
	}

	create := func() map[string]any {
		t.Helper()
		rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-create", "data": map[string]any{
			"from_model": emcFromModel, "to_model": emcToModel, "to_backend": emcBackendName}})
		var m map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
		}
		m["code"] = rec.Code
		return m
	}
	abort := func() map[string]any {
		t.Helper()
		return mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-abort", "data": map[string]any{"reason": "test"}}))
	}

	// The production write, open over the whole create: its check has read
	// "no migration" when the create runs, its vector is not committed when
	// the create reads the labels.
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := store.StoreEmbedding(ctx, tx, beside, edited, vec); err != nil {
		t.Fatalf("the write before the first migration: %v", err)
	}
	if m := create(); m["success"] != true {
		t.Fatalf("create beside the open write: %v", m)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := label(beside); got != edited {
		t.Fatalf("fixture: the block carries %q, want the vector of %q beside the migration", got, edited)
	}
	tenant := block("tenant", "acme", tenantModel)
	archived := block("archived", "shared", edited)
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET is_archived = true WHERE id = $1`, archived); err != nil {
		t.Fatal(err)
	}

	m := abort()
	if got, _ := m["unchecked_cleared"].(float64); got != 1 {
		t.Errorf("abort answered %v, want unchecked_cleared 1", m)
	}
	for id, want := range map[string]string{beside: "", own: emcFromModel, alias: "an-alias", tenant: tenantModel, archived: edited} {
		if got := label(id); got != want {
			t.Errorf("block %s carries %q after the abort, want %q", id, got, want)
		}
	}
	var memos int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_embed_failures WHERE block_id = $1`, beside).Scan(&memos); err != nil || memos != 0 {
		t.Errorf("%d backfill memos (%v) of the cleared block, want 0: it is pending again", memos, err)
	}

	// The abort named by its id again looks again, for a write that was still
	// open the first time.
	again := func() map[string]any {
		t.Helper()
		return mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-abort", "id": m["id"], "data": map[string]any{"reason": "test"}}))
	}
	open := block("still open", "shared", edited)
	if m := again(); m["unchecked_cleared"] != float64(1) || label(open) != "" || label(tenant) != tenantModel {
		t.Errorf("the second look: %v, labels %q and %q — want the one vector cleared", m, label(open), label(tenant))
	}
	if m := again(); m["unchecked_cleared"] != nil || m["status"] != "aborted" {
		t.Errorf("a look that finds nothing: %v, want aborted and no count", m)
	}
	// With the serving model named, every write was held to it: no look.
	if _, err := pool.Exec(ctx, `UPDATE context_embed_models SET serving = true WHERE model_key = $1`, emcFromModel); err != nil {
		t.Fatal(err)
	}
	named := block("named", "shared", edited)
	if m := again(); m["unchecked_cleared"] != nil || label(named) != edited {
		t.Errorf("with a named serving model: %v, label %q — want nothing cleared", m, label(named))
	}
	if _, err := pool.Exec(ctx, `UPDATE context_embed_models SET serving = false`); err != nil {
		t.Fatal(err)
	}
	if m := again(); m["unchecked_cleared"] != float64(1) {
		t.Errorf("without it again: %v, want the vector cleared", m)
	}

	// The tenant's vector is one the create refuses, as before.
	if m := create(); m["success"] == true || !strings.Contains(toJSON(m), tenantModel) || strings.Contains(toJSON(m), edited) {
		t.Errorf("create beside a tenant's vector: %v, want the refusal to name %q alone", m, tenantModel)
	}
	// The look that fails is a warning, and the migration stays aborted.
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE context_backends SET model_map = '[]' WHERE name = 'tenant-embed'`)
	if m := again(); m["status"] != "aborted" || m["unchecked_cleared"] != nil || !strings.Contains(toJSON(m["warnings"]), "failed at its first look") || !strings.Contains(toJSON(m["warnings"]), "abort the same migration again") || label(tenant) != tenantModel {
		t.Errorf("a look that fails: %v, want aborted with a warning that names the way", m)
	}
	// Once the tenant's embed row is switched off, its model is another one's
	// vector like any other: the block is embedded by the _global rows now.
	exec(`UPDATE context_backends SET model_map = jsonb_build_object('default', '` + tenantModel + `'), enabled = false WHERE name = 'tenant-embed'`)
	if m := again(); m["unchecked_cleared"] != float64(1) || label(tenant) != "" {
		t.Errorf("with the tenant's row off: %v, label %q — want its vector cleared", m, label(tenant))
	}
	if m := create(); m["success"] != true {
		t.Fatalf("the create after the abort: %v, want it taken", m)
	}
	// A later migration: writes were held to a model since the first one, so
	// a foreign label is not this window's and its abort touches none.
	late := block("late", "shared", edited)
	if m := again(); m["unchecked_cleared"] != nil || label(late) != edited {
		t.Errorf("the first abort repeated beside a later migration: %v, label %q — want nothing cleared", m, label(late))
	}
	if m := abort(); m["unchecked_cleared"] != nil || label(late) != edited {
		t.Errorf("the abort of a later migration: %v, label %q — want nothing cleared", m, label(late))
	}
}

func TestTwoNameEmbedRowIsWrittenWithOneName(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	if _, err := pool.Exec(ctx, `INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status, finished_at)
		VALUES ($1, $2, 'x', 'done', now())`, emcFromModel, emcToModel); err != nil {
		t.Fatal(err)
	}
	// As a release before #652 stored it: the flag alone let it through.
	var id string
	if err := pool.QueryRow(ctx, `INSERT INTO context_backends (name, base_url, protocol, provider_class, scope, trust, locality, roles, model_map, metadata)
		VALUES ('two-names', 'https://embed.example.com', 'openai', 'generic', '_global', 'full-trust', 'external', '{embed,dream-embed}',
		        jsonb_build_object('embed', 'alias-of-new', 'dream-embed', $1::text),
		        jsonb_build_object('embed_equivalence_verified', true, 'embed_equivalence_proof', jsonb_build_object('model', 'alias-of-new', 'ref_model', $1::text)))
		RETURNING id::text`, emcToModel).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := h.backendPool.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	update := func(data map[string]any) (int, string) {
		t.Helper()
		rec := manageAdminNoKey(t, h, map[string]any{"action": "backend-update", "id": id, "data": data})
		return rec.Code, rec.Body.String()
	}
	if code, body := update(map[string]any{"priority": 7}); code != http.StatusUnprocessableEntity ||
		!strings.Contains(body, `serve \"alias-of-new\" under this role`) {
		t.Fatalf("an ordinary edit = %d %s, want 422 naming the name to use", code, body)
	}
	if code, body := update(map[string]any{"model_map": map[string]any{"embed": "alias-of-new", "dream-embed": "alias-of-new"}}); code != http.StatusOK {
		t.Fatalf("the proven name under both roles = %d %s, want 200 with the proof the row has", code, body)
	}
	for _, data := range []map[string]any{{"priority": 7}, {"enabled": false}, {"enabled": true}} {
		if code, body := update(data); code != http.StatusOK {
			t.Errorf("after it, the edit %v = %d %s, want 200", data, code, body)
		}
	}
}

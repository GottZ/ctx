//go:build integration

// Issue #666, from the rehearsal of a model switch on a copy of a production
// store (2026-12-17), on the manage surface:
//
//   - point 1: pause in verifying answered "CAS lost the race (status changed
//     concurrently, or id not found)"; it names the status the migration is
//     in.
//   - point 2: rollback after a confirm answered "no active migration and no
//     id given"; rollback and cleanup take the newest confirmed migration.
//   - point 7: the register row of qwen3-embedding-8b says Q4_K_M (seeded by
//     migration 114); register corrects the quantization and notes of a
//     registered model named with its identity.
//
//	go test -tags=integration ./internal/handler/ -run 'TestEmbedMigrationRehearsal' -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

// emcSeedVerifying inserts a verifying migration with a green report.
func emcSeedVerifying(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO context_embed_migrations (from_model, to_model, to_backend, status,
		        total_blocks, verify_started_at, verify_report, reference_text, reference_vector)
		 VALUES ($1, $2, $3, 'verifying', 0, now(), $4::jsonb, 'text', array_fill(1::real, ARRAY[1024])::vector) RETURNING id::text`,
		emcFromModel, emcToModel, emcBackendName,
		`{"result":"green","to_model":"`+emcToModel+`","completeness":{"result":"green","visibility_loss":0}}`,
	).Scan(&id); err != nil {
		t.Fatalf("seed verifying migration: %v", err)
	}
	return id
}

func emcMigrationStatus(t *testing.T, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(context.Background(), `SELECT status FROM context_embed_migrations WHERE id = $1::uuid`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func decodeAnswer(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("answer %s: %v", body, err)
	}
	return m
}

func TestEmbedMigrationRehearsalPauseNamesTheStatus(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	emcSeedBackend(t, pool)
	emcNextIndexes(t, pool)
	id := emcSeedVerifying(t, pool)

	rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-pause"})
	body := rec.Body.String()
	if rec.Code != http.StatusBadRequest || !strings.Contains(body, "status verifying") || strings.Contains(body, "lost the race") ||
		!strings.Contains(body, "confirm without a pause") {
		t.Errorf("pause in verifying: %d %s; want 400 naming status verifying and the confirm without a pause, not a lost race", rec.Code, body)
	}
	if s := emcMigrationStatus(t, pool, id); s != "verifying" {
		t.Errorf("status after the refused pause = %s, want verifying", s)
	}

	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"}))
	rec = manageAdmin(t, h, map[string]any{"action": "embed-migration-pause", "id": id})
	if body := rec.Body.String(); rec.Code != http.StatusBadRequest || !strings.Contains(body, "status done") || strings.Contains(body, "lost the race") {
		t.Errorf("pause of a confirmed migration: %d %s; want 400 naming status done", rec.Code, body)
	}
}

func TestEmbedMigrationRehearsalRollbackAndCleanupWithoutID(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	emcSeedModels(t, pool)
	emcSeedBackend(t, pool)
	emcNextIndexes(t, pool)

	// Nothing confirmed yet: no id to take.
	rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-rollback", "data": map[string]any{"reason": "r"}})
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "no confirmed one") {
		t.Errorf("rollback without id and without a confirmed migration: %d %s; want 404 naming the missing confirmed one", rec.Code, rec.Body.String())
	}

	first := emcSeedVerifying(t, pool)
	cm := mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"}))
	if cm["id"] != first {
		t.Fatalf("confirm id %v, want %s", cm["id"], first)
	}
	rb := mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-rollback", "data": map[string]any{"reason": "rehearsal"}}))
	if rb["id"] != first || emcMigrationStatus(t, pool, first) != "rolled_back" {
		t.Errorf("rollback without id after the confirm: id %v, status %s; want %s rolled_back", rb["id"], emcMigrationStatus(t, pool, first), first)
	}

	second := emcSeedVerifying(t, pool)
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-confirm"}))
	cl := mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-cleanup"}))
	if cl["id"] != second {
		t.Errorf("cleanup without id: id %v, want the newest confirmed migration %s", cl["id"], second)
	}

	// The newest confirmed migration has no anchor any more: the refusal
	// names the migration it took.
	rec = manageAdmin(t, h, map[string]any{"action": "embed-migration-rollback", "data": map[string]any{"reason": "r"}})
	m := decodeAnswer(t, rec.Body.Bytes())
	if msg, _ := m["error"].(string); rec.Code != http.StatusBadRequest || !strings.Contains(msg, second) ||
		!strings.Contains(msg, "newest confirmed") || !strings.Contains(msg, "_old resources missing") {
		t.Errorf("rollback without id after the cleanup: %d %s; want 400 naming %s and the missing anchor", rec.Code, rec.Body.String(), second)
	}
}

func TestEmbedMigrationRehearsalRegisterCorrectsQuantization(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	h := emcHandler(pool)
	register := func(data map[string]any) (int, map[string]any) {
		rec := manageAdmin(t, h, map[string]any{"action": "embed-migration-register", "data": data})
		return rec.Code, decodeAnswer(t, rec.Body.Bytes())
	}
	row := func() (q, notes *string) {
		if err := pool.QueryRow(ctx, `SELECT quantization, notes FROM context_embed_models WHERE model_key = 'qwen3-embedding-8b'`).Scan(&q, &notes); err != nil {
			t.Fatal(err)
		}
		return q, notes
	}
	q, before := row()
	if q == nil || *q != "Q4_K_M" || before == nil || *before == "" {
		t.Fatalf("seed row of migration 114: quantization %v, notes %v; want Q4_K_M and a note", q, before)
	}
	identity := map[string]any{"model_key": "qwen3-embedding-8b", "family": "qwen3-embedding", "native_dims": 4096, "stored_dims": 1024, "matryoshka": true}
	with := func(extra map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range identity {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}

	code, m := register(with(map[string]any{"quantization": "Q8_0"}))
	if code != http.StatusOK || m["corrected"] != true {
		t.Fatalf("register of the registered row with its identity and Q8_0: %d %v; want 200 corrected", code, m)
	}
	q, notes := row()
	if q == nil || *q != "Q8_0" || notes == nil || *notes != *before {
		t.Errorf("row after the correction: quantization %v, notes %v; want Q8_0 and the notes kept", q, notes)
	}

	// Another identity corrects nothing: a family, a flag, a prefix.
	for _, other := range []map[string]any{
		{"family": "other", "quantization": "Q6_K"},
		{"matryoshka": false, "quantization": "Q6_K"},
		{"document_prefix": "", "quantization": "Q6_K"},
	} {
		if code, m := register(with(other)); code != http.StatusConflict {
			t.Errorf("register with %v: %d %v; want 409, nothing corrected", other, code, m)
		}
	}
	// Nothing that differs: the register refuses as before.
	if code, m := register(with(map[string]any{"quantization": "Q8_0"})); code != http.StatusConflict {
		t.Errorf("register that changes nothing: %d %v; want 409", code, m)
	}
	if q, _ := row(); q == nil || *q != "Q8_0" {
		t.Errorf("row after the refusals: quantization %v, want Q8_0", q)
	}
}

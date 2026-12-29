//go:build integration

// Migration 202, end to end through the swap transactions: the first confirm
// binds the values in effect until then to the model it leaves (whatever its
// name: here test-embed, not qwen3-embedding-8b) — the shipped thresholds as
// its calibration, its stamp on every type row with its own thresholds — and
// the guard then decides with the calibration of the model confirmed onto; a
// rollback restores exactly the thresholds of before, type rows included,
// without a write.
//
// Fixtures on the production writers: the type rows through
// store.CreateBlockType, the calibration through embedmigration.SetCalibration,
// the pointer only through ConfirmEmbedMigration / RollbackEmbedMigration.
//
//	go test -tags=integration ./internal/events/ -run TestEmbedCutoverBindsTheValuesOfTheFirstSwitch -count=1 -v
package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// fsThresholds resolves the thresholds of names as the guard batch does:
// the registry as loaded, bound to the serving model.
func fsThresholds(t *testing.T, pool *pgxpool.Pool, reg *blocktype.Registry, names ...string) map[string][2]float64 {
	t.Helper()
	ctx := context.Background()
	if err := reg.Reload(ctx, pool); err != nil {
		t.Fatal(err)
	}
	set, err := guard.BindServing(ctx, pool, reg.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][2]float64{}
	for _, n := range names {
		d, r := set.GuardThresholds(n)
		out[n] = [2]float64{d, r}
	}
	return out
}

// fsPair writes an older, checked knowledge block and a newer one at cosine
// 0.99 to it into the serving column on two fresh axes, labelled with the
// model serving now as the store's vector write labels them (issue #651,
// point 1), and returns the newer one's id.
func fsPair(t *testing.T, pool *pgxpool.Pool, axis int) string {
	t.Helper()
	ctx := context.Background()
	model, err := embedmigration.ReadServingModel(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	unit := make([]float32, 1024)
	unit[axis] = 1
	near := make([]float32, 1024)
	near[axis], near[axis+1] = 0.99, float32(math.Sqrt(1-0.99*0.99))
	t0 := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC).Add(time.Duration(axis) * time.Hour)
	var older, newer string
	for i, v := range [][]float32{unit, near} {
		id := &older
		meta := `{"guard_status":"clean","guard_checked_at":"2026-12-01T00:00:00Z"}`
		if i == 1 {
			id, meta = &newer, `{}`
		}
		if err := pool.QueryRow(ctx,
			`INSERT INTO context_blocks (category, title, content, scope, sensitivity, embedding, embed_model, lifecycle_state, type_name, metadata, created_at, updated_at)
			 VALUES ('learnings', $1, 'body', 'private', 'internal', $2, NULLIF($5, ''), 'knowledge', 'knowledge', $3::jsonb, $4, $4) RETURNING id::text`,
			fmt.Sprintf("fs-%d-%d", axis, i), pgvec.NewVector(v), meta, t0.Add(time.Duration(i)*time.Minute), model).Scan(id); err != nil {
			t.Fatalf("insert pair %d: %v", axis, err)
		}
	}
	return newer
}

func fsVerdict(t *testing.T, pool *pgxpool.Pool, reg *blocktype.Registry, id string) (archived bool, status string) {
	t.Helper()
	ctx := context.Background()
	if err := reg.Reload(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := guard.RunGuardBatch(ctx, pool, reg.Snapshot(), 50, guard.Search{EfSearch: 800, ExactMaxCandidates: 400}); err != nil {
		t.Fatalf("guard batch: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT is_archived, COALESCE(metadata->>'guard_status', '') FROM context_blocks WHERE id = $1::uuid`, id).
		Scan(&archived, &status); err != nil {
		t.Fatal(err)
	}
	return archived, status
}

func TestEmbedCutoverBindsTheValuesOfTheFirstSwitch(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	newBPool := func() *backends.Pool { return backends.NewPool(pool, nil) }
	defer resetCutoverFixture(t, pool)

	migID := seedConfirmReady(t, pool, 0)
	if err := embedmigration.SetCalibration(ctx, pool, migToModel, &embedmigration.Calibration{
		Guard: &embedmigration.GuardCalibration{ThresholdDuplicate: 0.995, ThresholdReview: 0.935}, Source: "test"}); err != nil {
		t.Fatal(err)
	}
	if cal, err := embedmigration.ReadCalibration(ctx, pool, migFromModel); err != nil || cal != nil {
		t.Fatalf("fixture: %s has calibration %+v (%v), want none", migFromModel, cal, err)
	}
	// A type with its own thresholds, globally and in a tenant's scope,
	// written while no model is named: no stamp.
	for _, scope := range []string{store.GlobalScope, "fs-tenant"} {
		if _, err := store.CreateBlockType(ctx, pool, store.BlockTypeWrite{Name: "fs-tuned", Scope: scope,
			Config:               json.RawMessage(`{"v":1,"guard":{"threshold_duplicate":0.985,"threshold_review":0.95}}`),
			StampGuardThresholds: true}, nil, ""); err != nil {
			t.Fatalf("create fs-tuned in %s: %v", scope, err)
		}
	}
	stamps := func() map[string]string {
		rows, err := pool.Query(ctx, `SELECT name || '@' || scope, COALESCE(metadata->>'embed_model', '') FROM context_block_types
			WHERE (name = 'fs-tuned' OR name = 'issue' OR name = 'knowledge')`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var k, v string
			if err := rows.Scan(&k, &v); err != nil {
				t.Fatal(err)
			}
			out[k] = v
		}
		return out
	}
	reg := blocktype.NewRegistry()
	names := []string{"knowledge", "issue", "fs-tuned"}
	before := fsThresholds(t, pool, reg, names...)
	want := map[string][2]float64{"knowledge": {0.98, 0.92}, "issue": {0.97, 0.90}, "fs-tuned": {0.985, 0.95}}
	for n, w := range want {
		if before[n] != w {
			t.Fatalf("fixture: %s before the first confirm = %v, want %v", n, before[n], w)
		}
	}

	if _, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	t.Run("the confirm binds the values of before to the model it leaves", func(t *testing.T) {
		cal, err := embedmigration.ReadCalibration(ctx, pool, migFromModel)
		if err != nil {
			t.Fatal(err)
		}
		if cal == nil || !sameGuardCalibration(cal.Guard, blocktype.ShippedGuardCalibration()) || cal.Source != firstSwitchSource {
			t.Errorf("calibration of %s after the first confirm = %+v, want the shipped values with the first switch's source", migFromModel, cal)
		}
		for k, v := range map[string]string{"fs-tuned@_global": migFromModel, "fs-tuned@fs-tenant": migFromModel, "issue@_global": migFromModel, "knowledge@_global": ""} {
			if got := stamps()[k]; got != v {
				t.Errorf("stamp of %s = %q, want %q", k, got, v)
			}
		}
	})
	t.Run("after the confirm: the thresholds of the model confirmed onto", func(t *testing.T) {
		got := fsThresholds(t, pool, reg, names...)
		for _, n := range names {
			if got[n] != [2]float64{0.995, 0.935} {
				t.Errorf("%s = %v, want 0.995 / 0.935", n, got[n])
			}
		}
		if archived, status := fsVerdict(t, pool, reg, fsPair(t, pool, 10)); archived || status != "needs_review" {
			t.Errorf("a 0.99 pair after the confirm: archived %v, status %q; want needs_review under 0.995", archived, status)
		}
	})

	if _, err := RollbackEmbedMigration(ctx, pool, newBPool(), migID, "first switch test"); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	t.Run("after the rollback: exactly the thresholds of before", func(t *testing.T) {
		got := fsThresholds(t, pool, reg, names...)
		for _, n := range names {
			if got[n] != before[n] {
				t.Errorf("%s = %v, want %v as before the confirm", n, got[n], before[n])
			}
		}
		if archived, status := fsVerdict(t, pool, reg, fsPair(t, pool, 20)); !archived || status != "near_duplicate" {
			t.Errorf("a 0.99 pair after the rollback: archived %v, status %q; want archived under 0.98", archived, status)
		}
	})
}

// A confirm onto a model without calibration is refused before any write,
// with the way to calibrate it in the message; the pointer and the space stay.
// Once a calibration is written the same migration confirms.
func TestEmbedConfirmRefusesAModelWithoutCalibration(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	newBPool := func() *backends.Pool { return backends.NewPool(pool, nil) }
	defer resetCutoverFixture(t, pool)

	migID := seedConfirmReady(t, pool, 0)
	// Registered without calibration: the state a model is in after
	// register and before calibrate (the fixture calibrates migToModel).
	if _, err := pool.Exec(ctx, `UPDATE context_embed_models SET calibration = NULL WHERE model_key = $1`, migToModel); err != nil {
		t.Fatal(err)
	}
	_, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID)
	if !errors.Is(err, ErrConfirmModelNotCalibrated) || !strings.Contains(err.Error(), migToModel) ||
		!strings.Contains(err.Error(), "ctx admin embed-migration calibrate") {
		t.Fatalf("confirm onto an uncalibrated model: %v, want ErrConfirmModelNotCalibrated naming the model and the command", err)
	}
	// A calibration written past SetCalibration that does not validate is
	// none either (review B2).
	if _, err := pool.Exec(ctx, `UPDATE context_embed_models SET calibration = '{"guard":{"threshold_duplicate":0.5,"threshold_review":0.9}}'::jsonb
		WHERE model_key = $1`, migToModel); err != nil {
		t.Fatal(err)
	}
	if _, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID); !errors.Is(err, ErrConfirmModelNotCalibrated) || !strings.Contains(err.Error(), "does not read") {
		t.Fatalf("confirm onto a model with an unreadable calibration: %v, want ErrConfirmModelNotCalibrated saying it does not read", err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM context_embed_migrations WHERE id = $1::uuid`, migID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "verifying" || pointerOf(t, pool) != "" || columnExistsT(t, pool, "embedding_old") {
		t.Fatalf("after the refusal: status %q, pointer %q; want verifying, no pointer, the space unswapped", status, pointerOf(t, pool))
	}
	if err := embedmigration.SetCalibration(ctx, pool, migToModel, &embedmigration.Calibration{
		Guard: &embedmigration.GuardCalibration{ThresholdDuplicate: 0.995, ThresholdReview: 0.935}}); err != nil {
		t.Fatal(err)
	}
	if _, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID); err != nil {
		t.Fatalf("confirm after the calibration: %v", err)
	}
	if p := pointerOf(t, pool); p != migToModel {
		t.Errorf("pointer after the confirm = %q, want %q", p, migToModel)
	}
}

// The cosine-scale settings (query.semantic_floor, recall_check.epsilon) move
// with the space like the guard thresholds: rows written before any model is
// named are bound to the model the first confirm leaves; after the confirm
// they do not apply (the defaults do), a value written under the new model
// applies to it alone, and after the rollback the values of before apply
// again, the tenant's own included. The config snapshot follows through the
// register's notification (the listener's reload).
func TestEmbedCutoverBindsTheCosineSettings(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	for _, v := range config.EnvVars() { // a clean env base: the build withdraws every override over an env error
		t.Setenv(v, "")
	}
	t.Setenv(settings.EnvDisable, "")
	t.Setenv("CONTEXT_DB_PASSWORD", "test") // required by the env build
	newBPool := func() *backends.Pool { return backends.NewPool(pool, nil) }
	defer resetCutoverFixture(t, pool)

	write := func(t *testing.T, key, scope, value string) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := store.UpsertSettingStampedDisplacing(ctx, tx, key, scope, json.RawMessage(value), nil); err != nil {
			t.Fatalf("write %s@%s: %v", key, scope, err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	st := config.NewStore(&config.Config{})
	st.SetOverlay(settings.TenantOverlay(pool))
	h := NewSettingsWriteHandler(pool, st, newBPool(), nil)
	notify := func(t *testing.T) {
		t.Helper()
		payload, _ := json.Marshal(map[string]string{"entity": "context_embed_models", "op": "UPDATE"})
		if err := h.HandleNotification(ctx, &pgconn.Notification{Channel: channelSettingsWrite, Payload: string(payload)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	type view struct{ floor, tenantFloor, otherFloor, epsilon float64 }
	read := func(t *testing.T) view {
		t.Helper()
		return view{st.Snapshot().Query.SemanticFloor, st.SnapshotForTenant(ctx, "fs-tenant").Query.SemanticFloor,
			st.SnapshotForTenant(ctx, "fs-other").Query.SemanticFloor, st.Snapshot().RecallCheck.Epsilon}
	}

	migID := seedConfirmReady(t, pool, 0)
	write(t, "query.semantic_floor", store.GlobalScope, `0.42`)
	write(t, "query.semantic_floor", "fs-tenant", `0.4`)
	write(t, "recall_check.epsilon", store.GlobalScope, `0.01`)
	if err := settings.Reload(ctx, pool, st); err != nil {
		t.Fatal(err)
	}
	before := read(t)
	if before != (view{0.42, 0.4, 0.42, 0.01}) {
		t.Fatalf("fixture: before the confirm %+v", before)
	}

	if _, err := ConfirmEmbedMigration(ctx, pool, newBPool(), migID); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	notify(t)
	t.Run("after the confirm: the values of the model left do not apply", func(t *testing.T) {
		if got := read(t); got != (view{}) {
			t.Errorf("after the confirm %+v, want the defaults (0) everywhere", got)
		}
		var stamped int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_settings WHERE metadata->>'embed_model' = $1`, migFromModel).Scan(&stamped); err != nil {
			t.Fatal(err)
		}
		if stamped != 3 {
			t.Errorf("rows stamped with %s by the first confirm = %d, want 3", migFromModel, stamped)
		}
		// The audit rows the stamps left are of a kind of their own and say
		// what wrote them and for which model (issue #651, point 8): the
		// value is unchanged. The type rows with thresholds of their own
		// (the shipped issue row) are stamped in the same transaction.
		rows, err := pool.Query(ctx, `SELECT entity_type || ' ' || action || ' ' || COALESCE(metadata->>'via', '') || ' ' || COALESCE(metadata->>'embed_model', ''), count(*)
			FROM context_settings_audit WHERE entity_type IN ('setting', 'block_type') AND old_value = new_value GROUP BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		kinds := map[string]int{}
		var kind string
		var n int
		if _, err := pgx.ForEachRow(rows, []any{&kind, &n}, func() error { kinds[kind] = n; return nil }); err != nil {
			t.Fatal(err)
		}
		if want := map[string]int{"setting stamp cutover " + migFromModel: 3, "block_type stamp cutover " + migFromModel: 1}; !maps.Equal(kinds, want) {
			t.Errorf("audit rows with an unchanged value after the first confirm = %v, want %v", kinds, want)
		}
	})
	t.Run("a value written under the new model applies to it", func(t *testing.T) {
		write(t, "query.semantic_floor", "fs-other", `0.485`)
		st.InvalidateTenant("fs-other")
		if got := read(t); got != (view{0, 0, 0.485, 0}) {
			t.Errorf("after a write under %s: %+v, want only fs-other at 0.485", migToModel, got)
		}
	})

	if _, err := RollbackEmbedMigration(ctx, pool, newBPool(), migID, "cosine settings test"); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	notify(t)
	t.Run("after the rollback: exactly the values of before", func(t *testing.T) {
		if got := read(t); got != before {
			t.Errorf("after the rollback %+v, want %+v", got, before)
		}
	})
}

// An environment value of a cosine-scale key is bound to no model: the
// confirm refuses while one is set on its instance, naming the variable.
func TestEmbedConfirmRefusesACosineEnvironmentValue(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	defer resetCutoverFixture(t, pool)
	migID := seedConfirmReady(t, pool, 0)
	t.Setenv("CTX_SEMANTIC_FLOOR", "0.42")
	_, err := ConfirmEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID)
	if !errors.Is(err, ErrConfirmCosineEnv) || !strings.Contains(err.Error(), "CTX_SEMANTIC_FLOOR") {
		t.Fatalf("confirm with CTX_SEMANTIC_FLOOR set: %v, want ErrConfirmCosineEnv naming it", err)
	}
	if p := pointerOf(t, pool); p != "" {
		t.Errorf("pointer after the refusal = %q, want none", p)
	}
	t.Setenv("CTX_SEMANTIC_FLOOR", "0")
	if _, err := ConfirmEmbedMigration(ctx, pool, backends.NewPool(pool, nil), migID); err != nil {
		t.Fatalf("confirm with the default in the environment: %v", err)
	}
}

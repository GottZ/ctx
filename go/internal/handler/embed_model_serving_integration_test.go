//go:build integration

// Issue #669: a new installation that embeds with another model than
// qwen3-embedding-8b names its serving model before any vector is stored
// (manage embed-migration-serving, `ctx admin embed-migration serving`), so
// the guard and every other decision on an absolute cosine read that model's
// calibration from the first vector on. Without it the pointer was set only
// by a confirm or a rollback, and until then the guard decided with the
// values ctx ships for the 8B. A vector of another model, anywhere, is
// refused with the reason (a store whose vectors are all the model's is
// named as well, issue #702: embed_model_serving_own_integration_test.go);
// the checks and the write hold against a vector write, a second naming and
// a swap at the same time.
//
//	go test -tags=integration ./internal/handler/ -run 'TestEmbedMigrationServing' -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	servModel = "serv-harrier" // registered and calibrated, 1024 native
	servOther = "serv-other"   // registered and calibrated, 1024 native
)

// servSetup registers and calibrates servModel and servOther through the
// manage surface, as an operator does before naming one of them.
func servSetup(t *testing.T) (*pgxpool.Pool, *ManageHandler) {
	t.Helper()
	pool := testdb.SetupTestDB(t)
	h := emcHandler(pool)
	for _, m := range []string{servModel, servOther} {
		servRegister(t, h, m, 1024, false)
		servCalibrate(t, h, m)
	}
	return pool, h
}

func servRegister(t *testing.T, h *ManageHandler, model string, native int, matryoshka bool) {
	t.Helper()
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-register", "data": map[string]any{
		"model_key": model, "family": "serv", "native_dims": native, "stored_dims": 1024, "matryoshka": matryoshka,
		"query_prefix": "Query: ", "document_prefix": ""}}))
}

func servCalibrate(t *testing.T, h *ManageHandler, model string) {
	t.Helper()
	mustSuccess(t, manageAdmin(t, h, map[string]any{"action": "embed-migration-calibrate", "data": map[string]any{
		"model_key": model, "calibration": map[string]any{
			"guard": map[string]any{"threshold_duplicate": 0.995, "threshold_review": 0.935,
				"types": map[string]any{"issue": map[string]any{"threshold_duplicate": 0.99, "threshold_review": 0.925}}},
			"source": "test fixture of " + model}}}))
}

func servName(t *testing.T, h *ManageHandler, model string) *httptest.ResponseRecorder {
	t.Helper()
	return manageAdmin(t, h, map[string]any{"action": "embed-migration-serving", "data": map[string]any{"model_key": model}})
}

func servPointer(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	m, err := embedmigration.ReadServingModel(context.Background(), pool)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// servBlock writes a block without a vector through the store's upsert.
func servBlock(t *testing.T, pool *pgxpool.Pool, title, scope string) string {
	t.Helper()
	b, err := store.UpsertBlock(context.Background(), pool, "learnings", title, "text of "+title, nil, nil, scope, true, store.SensitivityWrite{}, "knowledge")
	if err != nil {
		t.Fatal(err)
	}
	return b.ID
}

func servVec(i int) []float32 {
	v := make([]float32, 1024)
	v[i%1024] = 1
	return v
}

// servThresholds is what the guard batch would decide a type with: the Set
// bound to the serving model in a fresh read, as each batch binds it.
func servThresholds(t *testing.T, pool *pgxpool.Pool, typeName string) [2]float64 {
	t.Helper()
	ctx := context.Background()
	reg := blocktype.NewRegistry()
	if err := reg.Reload(ctx, pool); err != nil {
		t.Fatal(err)
	}
	set, err := guard.BindServing(ctx, pool, reg.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	d, r := set.GuardThresholds(typeName)
	return [2]float64{d, r}
}

func servWriteSetting(t *testing.T, pool *pgxpool.Pool, key, scope, value string) {
	t.Helper()
	ctx := context.Background()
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

func TestEmbedMigrationServingNamesTheModelOfAFreshStore(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool, h := servSetup(t)
	ctx := context.Background()
	// A store with blocks and no vector — live, archived, of a tenant's scope.
	servBlock(t, pool, "live", "private")
	archived := servBlock(t, pool, "archived", "private")
	if _, err := store.DeleteBlock(ctx, pool, archived, []string{"private"}); err != nil {
		t.Fatal(err)
	}
	servBlock(t, pool, "tenant", "lm-acme:main")
	servWriteSetting(t, pool, "query.semantic_floor", "_global", `0.42`)

	if got, want := servThresholds(t, pool, "knowledge"), [2]float64{0.98, 0.92}; got != want {
		t.Fatalf("fixture: knowledge before the naming = %v, want the shipped %v", got, want)
	}
	if got, want := servThresholds(t, pool, "issue"), [2]float64{0.97, 0.90}; got != want {
		t.Fatalf("fixture: issue before the naming = %v, want its row's %v", got, want)
	}

	m := mustSuccess(t, servName(t, h, servModel))
	if m["model"] != servModel || m["changed"] != true {
		t.Fatalf("naming = %v, want model %q changed", m, servModel)
	}
	if p := servPointer(t, pool); p != servModel {
		t.Fatalf("pointer after the naming = %q, want %q", p, servModel)
	}
	t.Run("the answer names the thresholds that decide now", func(t *testing.T) {
		g := m["calibration"].(map[string]any)["guard"].(map[string]any)
		if g["threshold_duplicate"] != 0.995 || g["threshold_review"] != 0.935 {
			t.Errorf("calibration in the answer = %v, want 0.995 / 0.935", g)
		}
		types := toJSON(m["type_thresholds"])
		if !strings.Contains(types, `"name":"issue"`) || !strings.Contains(types, `"threshold_duplicate":0.97`) ||
			!strings.Contains(types, `"written_under":""`) || !strings.Contains(types, `"applies":false`) {
			t.Errorf("type_thresholds = %s, want the issue row's 0.97 written while no model was named, not counting", types)
		}
		sets := toJSON(m["cosine_settings"])
		if !strings.Contains(sets, `"key":"query.semantic_floor"`) || !strings.Contains(sets, `"applies":false`) {
			t.Errorf("cosine_settings = %s, want query.semantic_floor@_global, not counting", sets)
		}
		if p, _ := m["probed_backends"].([]any); len(p) != 0 {
			t.Errorf("probed_backends = %v, want none (no row embeds with the model)", p)
		}
	})
	t.Run("the guard reads the model's calibration at its next batch", func(t *testing.T) {
		if got, want := servThresholds(t, pool, "knowledge"), [2]float64{0.995, 0.935}; got != want {
			t.Errorf("knowledge after the naming = %v, want the calibration's %v", got, want)
		}
		if got, want := servThresholds(t, pool, "issue"), [2]float64{0.99, 0.925}; got != want {
			t.Errorf("issue after the naming = %v, want the calibration's %v (its row's 0.97 was written while no model was named)", got, want)
		}
	})
	t.Run("a second naming only shows: no probe, no lock, no write", func(t *testing.T) {
		// A row on the model whose endpoint is gone, and a round of the embed
		// arms in flight: a write would probe the row and wait for the round.
		servSeedRow(t, pool, "row-gone", servDeadEndpoint(t), servModel)
		round := servRoundInFlight(t, pool)
		defer func() { _ = round.Rollback(ctx) }()
		start := time.Now()
		again := mustSuccess(t, servName(t, h, servModel))
		if again["changed"] != false || servPointer(t, pool) != servModel {
			t.Errorf("second naming = %v, want changed false and the pointer kept", again)
		}
		if _, probed := again["probed_backends"]; probed {
			t.Errorf("second naming answered probed_backends %v, want none (nothing probed)", again["probed_backends"])
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("second naming took %v beside a round in flight, want no wait for it", d)
		}
	})
	t.Run("writes are held to the model", func(t *testing.T) {
		id := servBlock(t, pool, "after the naming", "private")
		if err := store.StoreEmbedding(ctx, pool, id, servOther, servVec(1)); !errors.Is(err, store.ErrServingSpaceMoved) {
			t.Errorf("a vector of %s after the naming = %v, want ErrServingSpaceMoved", servOther, err)
		}
		if err := store.StoreEmbedding(ctx, pool, id, servModel, servVec(1)); err != nil {
			t.Errorf("a vector of %s after the naming = %v, want stored", servModel, err)
		}
		rec := manageAdminNoKey(t, h, map[string]any{"action": "backend-create", "data": map[string]any{
			"name": "other-row", "base_url": "http://10.0.0.7:8081", "protocol": "openai", "locality": "lan",
			"roles": []string{"embed"}, "model_map": map[string]any{"default": servOther}}})
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), servModel) {
			t.Errorf("an embed row on %s after the naming = %d %s, want 422 naming %q", servOther, rec.Code, rec.Body.String(), servModel)
		}
	})
}

// Every refusal names its reason and writes nothing.
func TestEmbedMigrationServingRefusals(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	refused := func(t *testing.T, pool *pgxpool.Pool, h *ManageHandler, model string, code int, want ...string) {
		t.Helper()
		rec := servName(t, h, model)
		if rec.Code != code {
			t.Fatalf("naming %s = %d %s, want %d", model, rec.Code, rec.Body.String(), code)
		}
		for _, w := range want {
			if !strings.Contains(rec.Body.String(), w) {
				t.Errorf("refusal %s lacks %q", rec.Body.String(), w)
			}
		}
		if p := servPointer(t, pool); p != "" {
			t.Errorf("pointer after the refusal = %q, want none", p)
		}
	}
	t.Run("an unregistered model", func(t *testing.T) {
		pool, h := servSetup(t)
		// A row on the name whose endpoint is gone: the check comes first.
		servSeedRow(t, pool, "row-gone", servDeadEndpoint(t), "nobody-registered-this")
		refused(t, pool, h, "nobody-registered-this", http.StatusNotFound, "not registered")
	})
	t.Run("a model without calibration", func(t *testing.T) {
		pool, h := servSetup(t)
		servRegister(t, h, "serv-uncalibrated", 1024, false)
		refused(t, pool, h, "serv-uncalibrated", http.StatusBadRequest, "has no calibration that reads", "calibrate")
	})
	t.Run("a calibration that does not read", func(t *testing.T) {
		pool, h := servSetup(t)
		if _, err := pool.Exec(ctx, `UPDATE context_embed_models SET calibration = '{"guard": {"threshold_duplicate": 0.5, "threshold_review": 0.9}}' WHERE model_key = $1`, servModel); err != nil {
			t.Fatal(err)
		}
		refused(t, pool, h, servModel, http.StatusBadRequest, "has no calibration that reads", "does not read")
	})
	t.Run("a cosine environment value", func(t *testing.T) {
		pool, h := servSetup(t)
		t.Setenv("CTX_SEMANTIC_FLOOR", "0.42")
		refused(t, pool, h, servModel, http.StatusBadRequest, "an environment variable sets a cosine", "CTX_SEMANTIC_FLOOR")
	})
	t.Run("another model is named", func(t *testing.T) {
		pool, h := servSetup(t)
		mustSuccess(t, servName(t, h, servOther))
		rec := servName(t, h, servModel)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "names another model the serving one") ||
			!strings.Contains(rec.Body.String(), servOther) || servPointer(t, pool) != servOther {
			t.Errorf("naming %s while %s serves = %d %s (pointer %q), want 400 naming %s", servModel, servOther, rec.Code, rec.Body.String(), servPointer(t, pool), servOther)
		}
	})
	t.Run("an archived block's vector in a tenant's scope", func(t *testing.T) {
		pool, h := servSetup(t)
		id := servBlock(t, pool, "tenant vector", "lm-acme:main")
		if err := store.StoreEmbedding(ctx, pool, id, servOther, servVec(2)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.DeleteBlock(ctx, pool, id, []string{"lm-acme:main"}); err != nil {
			t.Fatal(err)
		}
		// A row on the model whose endpoint is gone: the stored vector is
		// the reason, before any wire call.
		servSeedRow(t, pool, "row-gone", servDeadEndpoint(t), servModel)
		refused(t, pool, h, servModel, http.StatusBadRequest, "holds vectors of another model or without a model label",
			`context_blocks.embedding holds 1 vector(s) of \"serv-other\"`, `every vector is \"serv-other\"'s`, "create --from serv-other --to serv-harrier")
	})
	t.Run("a vector in embedding_next", func(t *testing.T) {
		pool, h := servSetup(t)
		id := servBlock(t, pool, "next vector", "private")
		if err := store.StoreEmbeddingNext(ctx, pool, id, servOther, servVec(3)); err != nil {
			t.Fatal(err)
		}
		refused(t, pool, h, servModel, http.StatusBadRequest, "the columns of a re-embed migration hold vectors", "embedding_next 1", "embed-migration purge")
	})
	t.Run("a vector in embedding_old", func(t *testing.T) {
		pool, h := servSetup(t)
		id := servBlock(t, pool, "old vector", "private")
		// The anchor columns of a confirm before its cleanup; no production
		// path stands them up without moving the pointer.
		if _, err := pool.Exec(ctx, `ALTER TABLE context_blocks ADD COLUMN embedding_old vector(1024), ADD COLUMN embed_model_old TEXT`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding_old = $2, embed_model_old = $3 WHERE id = $1`,
			id, "["+strings.TrimSuffix(strings.Repeat("0.03,", 1024), ",")+"]", servOther); err != nil {
			t.Fatal(err)
		}
		refused(t, pool, h, servModel, http.StatusBadRequest, "the columns of a re-embed migration hold vectors", "embedding_old 1", "embed-migration cleanup")
	})
	t.Run("a centroid", func(t *testing.T) {
		pool, h := servSetup(t)
		if _, err := pool.Exec(ctx,
			`WITH t AS (INSERT INTO graph_cluster_topic (scope) VALUES ('shared') RETURNING topic_id)
			 INSERT INTO graph_cluster_centroid (topic_id, scope, cluster_id, centroid, member_n, embedded_n, member_hash)
			 SELECT t.topic_id, 'shared', uuidv7(), ('[' || array_to_string(array_fill(0.03::real, ARRAY[1024]), ',') || ']')::halfvec(1024),
			        3, 3, '\x00'::bytea FROM t`); err != nil {
			t.Fatal(err)
		}
		refused(t, pool, h, servModel, http.StatusBadRequest, "graph_cluster_centroid holds centroids while no vector is stored", "1 centroid(s)")
	})
	t.Run("an active migration", func(t *testing.T) {
		pool, h := servSetup(t)
		// No vector, so no create probe would stand one up here either way:
		// the row is written as create writes it.
		if _, err := pool.Exec(ctx, `INSERT INTO context_embed_migrations (from_model, to_model, to_backend, total_blocks) VALUES ($1, $2, 'x', 0)`, servModel, servOther); err != nil {
			t.Fatal(err)
		}
		refused(t, pool, h, servModel, http.StatusBadRequest, "a re-embed migration is active")
	})
	t.Run("the newest migration names another model", func(t *testing.T) {
		pool, h := servSetup(t)
		if _, err := pool.Exec(ctx, `INSERT INTO context_embed_migrations (from_model, to_model, to_backend, total_blocks, status) VALUES ($1, $2, 'x', 0, 'aborted')`, servOther, servModel); err != nil {
			t.Fatal(err)
		}
		refused(t, pool, h, servModel, http.StatusBadRequest, "the newest re-embed migration names another model", servOther)
		mustSuccess(t, servName(t, h, servOther))
	})
	t.Run("an enabled row embeds with another model", func(t *testing.T) {
		pool, h := servSetup(t)
		createFromSeedRow(t, pool, "row-on-other", servOther)
		refused(t, pool, h, servModel, http.StatusBadRequest, "embeds with another model", "row-on-other")
	})
	t.Run("a row answers with another length than the register row", func(t *testing.T) {
		pool, h := servSetup(t)
		servRegister(t, h, "serv-8b-like", 4096, true)
		servCalibrate(t, h, "serv-8b-like")
		servSeedRow(t, pool, "row-one-model", emcEmbedEndpoint(t, false).URL, "serv-8b-like")
		refused(t, pool, h, "serv-8b-like", http.StatusBadRequest, "does not answer it as its register row says", "row-one-model", "1024 components")
	})
	t.Run("a row that does not answer", func(t *testing.T) {
		pool, h := servSetup(t)
		servSeedRow(t, pool, "row-gone", servDeadEndpoint(t), servModel)
		refused(t, pool, h, servModel, http.StatusBadRequest, "does not answer it as its register row says", "row-gone")
	})
	t.Run("a row that answers is probed", func(t *testing.T) {
		pool, h := servSetup(t)
		servSeedRow(t, pool, "row-answers", emcEmbedEndpoint(t, false).URL, servModel)
		m := mustSuccess(t, servName(t, h, servModel))
		if got := toJSON(m["probed_backends"]); got != `["row-answers"]` {
			t.Errorf("probed_backends = %s, want [\"row-answers\"]", got)
		}
	})
}

// servSeedRow writes an enabled _global embed row on model at host.
func servSeedRow(t *testing.T, pool *pgxpool.Pool, name, host, model string) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := store.CreateBackend(ctx, tx, &backends.Backend{
		Name: name, Host: host, Protocol: backends.ProtocolOllama,
		ProviderClass: backends.ProviderGeneric, Trust: backends.TrustFull, Locality: backends.LocalityLocal,
		Roles: []string{backends.RoleEmbed}, ModelMap: map[string]backends.ModelSpec{"default": {Model: model}},
		Enabled: true, Scope: backends.GlobalScope,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// servDeadEndpoint is the address of an embed endpoint that is gone.
func servDeadEndpoint(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	return url
}

// servRoundInFlight opens a transaction that holds the embed arms' round lock
// shared, as a round of the arms does over its wire call.
func servRoundInFlight(t *testing.T, pool *pgxpool.Pool) pgx.Tx {
	t.Helper()
	ctx := context.Background()
	round, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var may bool
	if err := round.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock_shared(hashtext('ctx:embed_arm_round'), hashtext('context_blocks'))`).Scan(&may); err != nil || !may {
		_ = round.Rollback(ctx)
		t.Fatalf("round lock = %v (%v)", may, err)
	}
	return round
}

// servAsync runs a naming in the background.
func servAsync(t *testing.T, h *ManageHandler, model string) <-chan *httptest.ResponseRecorder {
	t.Helper()
	out := make(chan *httptest.ResponseRecorder, 1)
	go func() { out <- servName(t, h, model) }()
	return out
}

// servHold makes the next naming stop with every lock held, after its
// checks, until release is called; held is closed when it stopped there.
func servHold(t *testing.T) (held <-chan struct{}, release func()) {
	t.Helper()
	h, r := make(chan struct{}), make(chan struct{})
	var once sync.Once
	servingBeforeWriteHook = func() {
		once.Do(func() {
			close(h)
			<-r
		})
	}
	var rOnce sync.Once
	release = func() { rOnce.Do(func() { close(r) }) }
	t.Cleanup(func() { release(); servingBeforeWriteHook = nil })
	return h, release
}

const servQuiet = 700 * time.Millisecond

// servAwaitHeld waits until the naming stopped at servHold's seam; a naming
// that answers before it got there fails the test at once.
func servAwaitHeld(t *testing.T, held <-chan struct{}, res <-chan *httptest.ResponseRecorder) {
	t.Helper()
	select {
	case <-held:
	case rec := <-res:
		t.Fatalf("the naming answered %d %s before it held its locks", rec.Code, rec.Body.String())
	}
}

// The naming and the writes of a vector, a second naming and a swap at the
// same time. Run under two cores as well (CI's runner).
func TestEmbedMigrationServingHoldsAgainstConcurrentWrites(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()

	t.Run("a vector write in flight is waited for and seen", func(t *testing.T) {
		pool, h := servSetup(t)
		id := servBlock(t, pool, "in flight", "private")
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := store.StoreEmbedding(ctx, tx, id, servOther, servVec(4)); err != nil {
			t.Fatal(err)
		}
		res := servAsync(t, h, servModel)
		select {
		case rec := <-res:
			t.Fatalf("the naming answered %d %s beside an uncommitted vector write, want it to wait", rec.Code, rec.Body.String())
		case <-time.After(servQuiet):
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		rec := <-res
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `holds 1 vector(s) of \"serv-other\"`) {
			t.Errorf("naming after the vector write committed = %d %s, want 400 naming the vector of %s", rec.Code, rec.Body.String(), servOther)
		}
		if p := servPointer(t, pool); p != "" {
			t.Errorf("pointer = %q beside a vector of %s, want none", p, servOther)
		}
	})

	t.Run("a vector write during the naming waits and is refused", func(t *testing.T) {
		pool, h := servSetup(t)
		id := servBlock(t, pool, "during", "private")
		held, release := servHold(t)
		res := servAsync(t, h, servModel)
		servAwaitHeld(t, held, res)
		wrote := make(chan error, 1)
		go func() { wrote <- store.StoreEmbedding(ctx, pool, id, servOther, servVec(5)) }()
		select {
		case err := <-wrote:
			t.Fatalf("a vector write ended (%v) while the naming held its locks, want it to wait", err)
		case <-time.After(servQuiet):
		}
		release()
		if rec := <-res; rec.Code != http.StatusOK {
			t.Fatalf("naming = %d %s, want 200", rec.Code, rec.Body.String())
		}
		if err := <-wrote; !errors.Is(err, store.ErrServingSpaceMoved) {
			t.Errorf("the vector of %s after the naming committed = %v, want ErrServingSpaceMoved", servOther, err)
		}
		var stored bool
		if err := pool.QueryRow(ctx, `SELECT embedding IS NOT NULL FROM context_blocks WHERE id = $1`, id).Scan(&stored); err != nil || stored {
			t.Errorf("block holds a vector = %v (%v), want none", stored, err)
		}
	})

	t.Run("a second naming waits and is refused", func(t *testing.T) {
		pool, h := servSetup(t)
		held, release := servHold(t)
		first := servAsync(t, h, servModel)
		servAwaitHeld(t, held, first)
		second := servAsync(t, h, servOther)
		select {
		case rec := <-second:
			t.Fatalf("a second naming answered %d %s while the first held, want it to wait", rec.Code, rec.Body.String())
		case <-time.After(servQuiet):
		}
		release()
		if rec := <-first; rec.Code != http.StatusOK {
			t.Fatalf("first naming = %d %s, want 200", rec.Code, rec.Body.String())
		}
		rec := <-second
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "names another model the serving one") {
			t.Errorf("second naming = %d %s, want 400 naming %s", rec.Code, rec.Body.String(), servModel)
		}
		if p := servPointer(t, pool); p != servModel {
			t.Errorf("pointer = %q, want %q", p, servModel)
		}
	})

	t.Run("a swap's first lock waits for the naming", func(t *testing.T) {
		pool, h := servSetup(t)
		held, release := servHold(t)
		res := servAsync(t, h, servModel)
		servAwaitHeld(t, held, res)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		got := make(chan error, 1)
		go func() { got <- events.HoldEmbedArmRounds(ctx, tx) }()
		select {
		case err := <-got:
			t.Fatalf("the swap's lock was granted (%v) while the naming held, want it to wait", err)
		case <-time.After(servQuiet):
		}
		release()
		if rec := <-res; rec.Code != http.StatusOK {
			t.Fatalf("naming = %d %s, want 200", rec.Code, rec.Body.String())
		}
		if err := <-got; err != nil {
			t.Errorf("the swap's lock after the naming = %v, want granted", err)
		}
	})

	t.Run("an embed arm round in flight is waited for, block writers go on", func(t *testing.T) {
		pool, h := servSetup(t)
		mid := servBlock(t, pool, "round", "private")
		other := servBlock(t, pool, "writer", "private")
		// A round as the arms run it: the round lock shared and tried first,
		// a vector written, the transaction still open (its next wire call).
		round := servRoundInFlight(t, pool)
		defer func() { _ = round.Rollback(ctx) }()
		if err := store.StoreEmbedding(ctx, round, mid, servOther, servVec(6)); err != nil {
			t.Fatal(err)
		}
		res := servAsync(t, h, servModel)
		time.Sleep(servQuiet)
		// A block write beside them: it must not queue behind the naming.
		err := pgxWriteWithin(ctx, pool, time.Second, `UPDATE context_blocks SET content = content || ' edited' WHERE id = $1`, other)
		if err != nil {
			t.Errorf("a block write while the naming waited for a round = %v, want it to go through", err)
		}
		select {
		case rec := <-res:
			t.Fatalf("the naming answered %d %s while a round was in flight, want it to wait", rec.Code, rec.Body.String())
		default:
		}
		if err := round.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if rec := <-res; rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `holds 1 vector(s) of \"serv-other\"`) {
			t.Errorf("naming after the round committed its vector = %d %s, want 400 naming the vector of %s", rec.Code, rec.Body.String(), servOther)
		}
	})

	t.Run("a backend write during the naming waits and is held to the model", func(t *testing.T) {
		_, h := servSetup(t)
		held, release := servHold(t)
		res := servAsync(t, h, servModel)
		servAwaitHeld(t, held, res)
		wrote := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			wrote <- manageAdminNoKey(t, h, map[string]any{"action": "backend-create", "data": map[string]any{
				"name": "late-row", "base_url": "http://10.0.0.7:8081", "protocol": "openai", "locality": "lan",
				"roles": []string{"embed"}, "model_map": map[string]any{"default": servOther}}})
		}()
		select {
		case rec := <-wrote:
			t.Fatalf("a backend write answered %d %s while the naming held, want it to wait", rec.Code, rec.Body.String())
		case <-time.After(servQuiet):
		}
		release()
		if rec := <-res; rec.Code != http.StatusOK {
			t.Fatalf("naming = %d %s, want 200", rec.Code, rec.Body.String())
		}
		if rec := <-wrote; rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), servModel) {
			t.Errorf("the backend write after the naming = %d %s, want 422 naming %s", rec.Code, rec.Body.String(), servModel)
		}
	})

	t.Run("a calibration of the model during the naming waits", func(t *testing.T) {
		pool, h := servSetup(t)
		held, release := servHold(t)
		res := servAsync(t, h, servModel)
		servAwaitHeld(t, held, res)
		cal := make(chan error, 1)
		go func() {
			cal <- embedmigration.SetCalibration(ctx, pool, servModel, &embedmigration.Calibration{
				Guard: &embedmigration.GuardCalibration{ThresholdDuplicate: 0.997, ThresholdReview: 0.94}, Source: "later"})
		}()
		select {
		case err := <-cal:
			t.Fatalf("a calibration ended (%v) while the naming held the model's row, want it to wait", err)
		case <-time.After(servQuiet):
		}
		release()
		rec := <-res
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"threshold_duplicate":0.995`) {
			t.Errorf("naming = %d %s, want 200 with the calibration it read (0.995)", rec.Code, rec.Body.String())
		}
		if err := <-cal; err != nil {
			t.Errorf("the calibration after the naming = %v", err)
		}
	})

	t.Run("a centroid write in flight is waited for and seen", func(t *testing.T) {
		pool, h := servSetup(t)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx,
			`WITH t AS (INSERT INTO graph_cluster_topic (scope) VALUES ('shared') RETURNING topic_id)
			 INSERT INTO graph_cluster_centroid (topic_id, scope, cluster_id, centroid, member_n, embedded_n, member_hash)
			 SELECT t.topic_id, 'shared', uuidv7(), ('[' || array_to_string(array_fill(0.03::real, ARRAY[1024]), ',') || ']')::halfvec(1024),
			        3, 3, '\x00'::bytea FROM t`); err != nil {
			t.Fatal(err)
		}
		res := servAsync(t, h, servModel)
		select {
		case rec := <-res:
			t.Fatalf("the naming answered %d %s beside an uncommitted centroid write, want it to wait", rec.Code, rec.Body.String())
		case <-time.After(servQuiet):
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if rec := <-res; rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "graph_cluster_centroid holds centroids while no vector is stored") {
			t.Errorf("naming after the centroid committed = %d %s, want 400 naming graph_cluster_centroid", rec.Code, rec.Body.String())
		}
	})

	t.Run("a guard batch bound before the naming is waited for", func(t *testing.T) {
		pool, h := servSetup(t)
		// A real batch, stopped after its bind lock and its binding (no model
		// yet), before its pick: had the naming not waited for it, it would
		// pick the first vectors of the named model after the commit and
		// compare them with the shipped thresholds (issue #706: the bind lock
		// is the one the batch's writes take, which SHARE conflicts with).
		// What such a batch decides is checked on a store of the model's
		// vectors (embed_model_serving_own_integration_test.go).
		pp := servPause(t, pool, "SAVEPOINT ")
		batch := servBatchAsync(t, pool, pp)
		servAwaitPaused(t, pp, batch)
		res := servAsync(t, h, servModel)
		select {
		case rec := <-res:
			t.Fatalf("the naming answered %d %s while a batch bound to no model ran, want it to wait", rec.Code, rec.Body.String())
		case <-time.After(servQuiet):
		}
		servAwaitLockWait(t, pool, "ShareLock")
		pp.resume()
		if err := <-batch; err != nil {
			t.Fatalf("the batch bound before the naming = %v", err)
		}
		if rec := <-res; rec.Code != http.StatusOK {
			t.Errorf("naming after the batch = %d %s, want 200", rec.Code, rec.Body.String())
		}
	})

	t.Run("a writer that read context_blocks before the naming and writes during it goes through", func(t *testing.T) {
		pool, h := servSetup(t)
		id := servBlock(t, pool, "read first", "private")
		// The shape of a write that reads its block first in its own
		// transaction (ACCESS SHARE to its end) and writes it while the
		// naming holds the writes: an exclusive lock of the naming would
		// wait for the read while the write waits for the naming's SHARE.
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		var title string
		if err := tx.QueryRow(ctx, `SELECT title FROM context_blocks WHERE id = $1`, id).Scan(&title); err != nil {
			t.Fatal(err)
		}
		held, release := servHold(t)
		res := servAsync(t, h, servModel)
		servAwaitHeld(t, held, res)
		wrote := make(chan error, 1)
		go func() {
			_, err := tx.Exec(ctx, `UPDATE context_blocks SET tags = tags WHERE id = $1`, id)
			wrote <- err
		}()
		servAwaitLockWait(t, pool, "RowExclusiveLock")
		select {
		case err := <-wrote:
			t.Fatalf("the write ended (%v) while the naming held the writes, want it to wait", err)
		default:
		}
		release()
		if rec := <-res; rec.Code != http.StatusOK {
			t.Errorf("naming beside a writer that read before it = %d %s, want 200", rec.Code, rec.Body.String())
		}
		if err := <-wrote; err != nil {
			t.Errorf("the write after the naming = %v, want it through", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Errorf("the writer's commit = %v", err)
		}
		if p := servPointer(t, pool); p != servModel {
			t.Errorf("pointer = %q, want %q", p, servModel)
		}
	})
}

// pgxWriteWithin runs one statement in a transaction whose lock waits end
// after d (55P03).
func pgxWriteWithin(ctx context.Context, pool *pgxpool.Pool, d time.Duration, sql string, args ...any) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout', $1, true)`, d.String()); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Every running instance reads the new pointer without a restart: the guard
// and the writes read it in their own transaction (above); the settings of
// each instance follow the register's NOTIFY, which the naming's write sends
// — received here on two LISTENing connections, each handed to its own
// instance's listener.
func TestEmbedMigrationServingReachesEveryInstance(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool, h := servSetup(t)
	ctx := context.Background()
	for _, v := range config.EnvVars() {
		t.Setenv(v, "")
	}
	t.Setenv(settings.EnvDisable, "")
	t.Setenv("CONTEXT_DB_PASSWORD", "test")
	servWriteSetting(t, pool, "query.semantic_floor", "_global", `0.42`)

	type instance struct {
		st     *config.Store
		lh     *events.SettingsWriteHandler
		listen *pgxpool.Conn
	}
	var insts []instance
	for i := 0; i < 2; i++ {
		st := config.NewStore(&config.Config{})
		st.SetOverlay(settings.TenantOverlay(pool))
		if err := settings.Reload(ctx, pool, st); err != nil {
			t.Fatal(err)
		}
		if got := st.Snapshot().Query.SemanticFloor; got != 0.42 {
			t.Fatalf("instance %d before the naming: floor %v, want 0.42 (no model named: every row counts)", i, got)
		}
		lc, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer lc.Release()
		if _, err := lc.Exec(ctx, "LISTEN ctx_settings_write"); err != nil {
			t.Fatal(err)
		}
		insts = append(insts, instance{st: st, lh: events.NewSettingsWriteHandler(pool, st, backends.NewPool(pool, nil), nil), listen: lc})
	}

	mustSuccess(t, servName(t, h, servModel))

	for i, in := range insts {
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		var n *pgconn.Notification
		for {
			var err error
			if n, err = in.listen.Conn().WaitForNotification(wctx); err != nil {
				cancel()
				t.Fatalf("instance %d: no notification of the naming: %v", i, err)
			}
			var p struct{ Entity string }
			if json.Unmarshal([]byte(n.Payload), &p) == nil && p.Entity == "context_embed_models" {
				break
			}
		}
		cancel()
		if err := in.lh.HandleNotification(ctx, n, nil); err != nil {
			t.Fatal(err)
		}
		if got := in.st.Snapshot().Query.SemanticFloor; got != 0 {
			t.Errorf("instance %d after the naming: floor %v, want the default 0 (the row was written while no model was named)", i, got)
		}
	}
	// A value written now is the model's and counts on every instance.
	servWriteSetting(t, pool, "query.semantic_floor", "_global", `0.485`)
	for i, in := range insts {
		if err := settings.Reload(ctx, pool, in.st); err != nil {
			t.Fatal(err)
		}
		if got := in.st.Snapshot().Query.SemanticFloor; got != 0.485 {
			t.Errorf("instance %d: a floor written under %s = %v, want 0.485", i, servModel, got)
		}
	}
}

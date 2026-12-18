//go:build integration

// Issue #702: an installation that stored a block before it named its
// serving model holds vectors, every one of them labelled with the model
// that made it (context_blocks.embed_model, written with each vector). Until
// then embed-migration-serving refused every store with a vector and pointed
// at the first confirm of a re-embed migration, which create refuses for a
// column that already holds the model (from_model and to_model identical);
// the guard decided the model's vectors with the 8B's values until an
// operator set the pointer by hand. Now the naming takes a store whose
// vectors all carry the model's label — archived blocks, every scope and
// tenant included, embedding_next and embedding_old empty — and refuses a
// vector of another model or without a label, with the labels it found and
// the way there is. The naming moves no vector, keeps the centroids and what
// the guard decided before, and answers both.
//
//	go test -tags=integration ./internal/handler/ -run 'TestEmbedMigrationServing.*Own' -count=1 -v
package handler

import (
	"context"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/store"
)

// servOwnVec is a unit vector on axis, at cosine cos to the axis vector
// (the rest on other); other < 0 is the axis vector itself.
func servOwnVec(axis, other int, cos float64) []float32 {
	v := make([]float32, 1024)
	v[axis] = float32(cos)
	if other >= 0 {
		v[other] = float32(math.Sqrt(1 - cos*cos))
	}
	return v
}

// servOwnBlock writes a block through the store's upsert and its vector of
// model through the vector write every embed arm goes through
// (store.writeServingVectors, a _global row's source).
func servOwnBlock(t *testing.T, pool *pgxpool.Pool, title, scope, model string, vec []float32) string {
	t.Helper()
	id := servBlock(t, pool, title, scope)
	if err := store.StoreEmbedding(context.Background(), pool, id, model, vec); err != nil {
		t.Fatalf("vector of %s for %s: %v", model, title, err)
	}
	return id
}

// servTenantVector writes a vector of model the way a tenant's embed row
// writes its tenant's blocks: a source of a row of a tenant scope, which no
// pointer holds back (store.checkServingSpace).
func servTenantVector(t *testing.T, pool *pgxpool.Pool, id, model string, vec []float32) {
	t.Helper()
	row := &backends.Backend{Name: "acme-embed", Scope: "lm-acme", Roles: []string{backends.RoleEmbed},
		ModelMap: map[string]backends.ModelSpec{"default": {Model: model}}, Enabled: true}
	if err := store.StoreEmbeddingFrom(context.Background(), pool, id, store.EmbeddingSourceOf(row, backends.RoleEmbed), vec); err != nil {
		t.Fatalf("a tenant row's vector of %s: %v", model, err)
	}
}

// servCentroid writes one centroid of the cluster arm, as a centroid build
// writes its row.
func servCentroid(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`WITH t AS (INSERT INTO graph_cluster_topic (scope) VALUES ('shared') RETURNING topic_id)
		 INSERT INTO graph_cluster_centroid (topic_id, scope, cluster_id, centroid, member_n, embedded_n, member_hash)
		 SELECT t.topic_id, 'shared', uuidv7(), ('[' || array_to_string(array_fill(0.03::real, ARRAY[1024]), ',') || ']')::halfvec(1024),
		        3, 3, '\x00'::bytea FROM t`); err != nil {
		t.Fatal(err)
	}
}

func servCentroids(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM graph_cluster_centroid`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// servGuardRun runs one guard batch as the scheduler runs it.
func servGuardRun(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	reg := blocktype.NewRegistry()
	if err := reg.Reload(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := guard.RunGuardBatch(ctx, pool, reg.Snapshot(), 50, config.Defaults().GuardSearch()); err != nil {
		t.Fatal(err)
	}
}

type servGuardState struct {
	archived  bool
	status    string
	duplicate float64 // the duplicate threshold the decision recorded (0: none)
}

func servGuardOf(t *testing.T, pool *pgxpool.Pool, id string) servGuardState {
	t.Helper()
	var s servGuardState
	if err := pool.QueryRow(context.Background(), `SELECT is_archived, COALESCE(guard_status, ''),
		       COALESCE((metadata->>'guard_threshold_duplicate')::float8, 0) FROM context_blocks WHERE id = $1`, id).
		Scan(&s.archived, &s.status, &s.duplicate); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEmbedMigrationServingNamesAStoreOfItsOwnVectors(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool, h := servSetup(t)
	ctx := context.Background()
	// The store of the rehearsal: the model's vectors, decided by the guard
	// with the shipped values before any model was named.
	a := servOwnBlock(t, pool, "a", "private", servModel, servOwnVec(0, -1, 1))
	servGuardRun(t, pool)
	c := servOwnBlock(t, pool, "c at 0.99 to a", "private", servModel, servOwnVec(0, 1, 0.99))
	servGuardRun(t, pool)
	d := servOwnBlock(t, pool, "d at 0.95 to a", "private", servModel, servOwnVec(0, 2, 0.95))
	servGuardRun(t, pool)
	if s := servGuardOf(t, pool, c); !s.archived || s.status != "archived_dup" {
		t.Fatalf("fixture: c at 0.99 before the naming = %+v, want archived by the shipped 0.98", s)
	}
	if s := servGuardOf(t, pool, d); s.archived || s.status != "needs_review" || s.duplicate != 0.98 {
		t.Fatalf("fixture: d at 0.95 before the naming = %+v, want needs_review under 0.98", s)
	}
	// A tenant's block, its vector written by the tenant's embed row on the
	// model, and an archived block with a vector of the model.
	tenant := servBlock(t, pool, "tenant", "lm-acme:main")
	servTenantVector(t, pool, tenant, servModel, servOwnVec(100, -1, 1))
	x := servOwnBlock(t, pool, "archived", "private", servModel, servOwnVec(200, -1, 1))
	if _, err := store.DeleteBlock(ctx, pool, x, []string{"private"}); err != nil {
		t.Fatal(err)
	}
	// Three more decisions of before, in statuses the fixture's batches do
	// not reach (the LLM verdict's archive, flag mode, a flagged block a
	// person archived), set by hand on checked blocks: they tell the
	// counters' predicates apart (guard-stats' archived_dups, guard-list's
	// flagged).
	for _, f := range []struct {
		title, status string
		archived      bool
		axis          int
	}{
		{"verdict archive", "archived_verdict", true, 300},
		{"flag mode", "possible_duplicate", false, 301},
		{"flagged, archived by a person", "needs_review", true, 302},
	} {
		id := servOwnBlock(t, pool, f.title, "private", servModel, servOwnVec(f.axis, -1, 1))
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET guard_status = $2::text, is_archived = $3,
			       metadata = metadata || jsonb_build_object('guard_status', $2::text, 'guard_checked_at', now()::text) WHERE id = $1`,
			id, f.status, f.archived); err != nil {
			t.Fatal(err)
		}
	}
	servCentroid(t, pool)
	servWriteSetting(t, pool, "query.semantic_floor", "_global", `0.42`)
	if got, want := servThresholds(t, pool, "knowledge"), [2]float64{0.98, 0.92}; got != want {
		t.Fatalf("fixture: knowledge before the naming = %v, want the shipped %v", got, want)
	}

	m := mustSuccess(t, servName(t, h, servModel))
	if m["model"] != servModel || m["changed"] != true || servPointer(t, pool) != servModel {
		t.Fatalf("naming a store of the model's vectors = %v (pointer %q), want %q named", m, servPointer(t, pool), servModel)
	}
	t.Run("the answer counts the vectors and what the guard decided before", func(t *testing.T) {
		if m["stored_vectors"] != float64(8) {
			t.Errorf("stored_vectors = %v, want 8 (a, c, d, the tenant's, the archived one, the three set by hand)", m["stored_vectors"])
		}
		if got := toJSON(m["guard_decisions_kept"]); got != `{"archived_dups":2,"flagged":2}` {
			t.Errorf("guard_decisions_kept = %s, want archived: c and the verdict's archive; flagged: d and the flag-mode block, not the archived one", got)
		}
		if types := toJSON(m["type_thresholds"]); !strings.Contains(types, `"name":"issue"`) || !strings.Contains(types, `"applies":false`) {
			t.Errorf("type_thresholds = %s, want the issue row written while no model was named, not counting", types)
		}
		if sets := toJSON(m["cosine_settings"]); !strings.Contains(sets, `"key":"query.semantic_floor"`) || !strings.Contains(sets, `"applies":false`) {
			t.Errorf("cosine_settings = %s, want query.semantic_floor@_global, not counting", sets)
		}
	})
	t.Run("the guard decides with the model's calibration from its next batch", func(t *testing.T) {
		if got, want := servThresholds(t, pool, "knowledge"), [2]float64{0.995, 0.935}; got != want {
			t.Errorf("knowledge after the naming = %v, want the calibration's %v", got, want)
		}
		if got, want := servThresholds(t, pool, "issue"), [2]float64{0.99, 0.925}; got != want {
			t.Errorf("issue after the naming = %v, want the calibration's %v", got, want)
		}
		b := servOwnBlock(t, pool, "b at 0.99 to a", "private", servModel, servOwnVec(0, 3, 0.99))
		servGuardRun(t, pool)
		if s := servGuardOf(t, pool, b); s.archived || s.status != "needs_review" || s.duplicate != 0.995 {
			t.Errorf("b at 0.99 to a after the naming = %+v, want needs_review under 0.995 (archived by 0.98 before)", s)
		}
	})
	t.Run("what was decided before stays, the vectors and the centroids stay", func(t *testing.T) {
		if s := servGuardOf(t, pool, c); !s.archived || s.status != "archived_dup" {
			t.Errorf("c after the naming = %+v, want archived as before", s)
		}
		if s := servGuardOf(t, pool, d); s.status != "needs_review" || s.duplicate != 0.98 {
			t.Errorf("d after the naming = %+v, want flagged as before, under 0.98", s)
		}
		if s := servGuardOf(t, pool, a); s.archived {
			t.Errorf("a after the naming = %+v, want live", s)
		}
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks WHERE embedding IS NOT NULL AND embed_model = $1`, servModel).Scan(&n); err != nil || n != 9 {
			t.Errorf("vectors of %s after the naming = %d (%v), want the 8 of before and b", servModel, n, err)
		}
		if n := servCentroids(t, pool); n != 1 {
			t.Errorf("centroids after the naming = %d, want the one of before", n)
		}
	})
	t.Run("writes are held to the model", func(t *testing.T) {
		id := servBlock(t, pool, "after the naming", "private")
		if err := store.StoreEmbedding(ctx, pool, id, servOther, servVec(7)); err == nil || !strings.Contains(err.Error(), "holds another model's space") {
			t.Errorf("a vector of %s after the naming = %v, want ErrServingSpaceMoved", servOther, err)
		}
	})
}

// servOwnStore is a store with one live block whose vector is servModel's.
func servOwnStore(t *testing.T) (*pgxpool.Pool, *ManageHandler) {
	t.Helper()
	pool, h := servSetup(t)
	servOwnBlock(t, pool, "own", "private", servModel, servOwnVec(10, -1, 1))
	return pool, h
}

// Beside the model's own vectors every vector of another model or without a
// label is refused, with the labels counted, and so is a vector in the
// columns of a migration; each names the way there is.
func TestEmbedMigrationServingRefusesWhatIsNotOwnBesideOwnVectors(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	refused := func(t *testing.T, pool *pgxpool.Pool, h *ManageHandler, want ...string) {
		t.Helper()
		rec := servName(t, h, servModel)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("naming %s = %d %s, want 400", servModel, rec.Code, rec.Body.String())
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
	const other = "holds vectors of another model or without a model label"
	const mixed = "no command names a serving model over vectors of more than one label"
	t.Run("a vector without a label, and one with an empty label", func(t *testing.T) {
		pool, h := servOwnStore(t)
		// No writer of this tree stores a vector without its label; one of a
		// binary before the label (or written by hand) has none.
		id := servOwnBlock(t, pool, "unlabelled", "private", servModel, servOwnVec(11, -1, 1))
		empty := servOwnBlock(t, pool, "empty label", "private", servModel, servOwnVec(19, -1, 1))
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embed_model = CASE WHEN id = $1 THEN NULL ELSE '' END WHERE id IN ($1, $2)`, id, empty); err != nil {
			t.Fatal(err)
		}
		refused(t, pool, h, other, "2 vector(s) without a model label", `1 vector(s) of \"serv-harrier\"`, mixed)
	})
	t.Run("a vector of another model", func(t *testing.T) {
		pool, h := servOwnStore(t)
		servOwnBlock(t, pool, "other", "private", servOther, servOwnVec(12, -1, 1))
		refused(t, pool, h, other, `1 vector(s) of \"serv-other\", 1 vector(s) of \"serv-harrier\"`, mixed)
	})
	t.Run("an archived vector of another model in a tenant's scope", func(t *testing.T) {
		pool, h := servOwnStore(t)
		id := servBlock(t, pool, "tenant other", "lm-acme:main")
		servTenantVector(t, pool, id, servOther, servOwnVec(13, -1, 1))
		if _, err := store.DeleteBlock(ctx, pool, id, []string{"lm-acme:main"}); err != nil {
			t.Fatal(err)
		}
		refused(t, pool, h, other, `1 vector(s) of \"serv-other\"`, mixed)
	})
	t.Run("only vectors of another model", func(t *testing.T) {
		pool, h := servSetup(t)
		servOwnBlock(t, pool, "other", "private", servOther, servOwnVec(14, -1, 1))
		servOwnBlock(t, pool, "other 2", "private", servOther, servOwnVec(15, -1, 1))
		refused(t, pool, h, other, `2 vector(s) of \"serv-other\"`, `every vector is \"serv-other\"'s`,
			"name that model", "create --from serv-other --to serv-harrier", `whose confirm names \"serv-harrier\"`)
	})
	t.Run("a vector in embedding_next", func(t *testing.T) {
		pool, h := servOwnStore(t)
		id := servOwnBlock(t, pool, "next", "private", servModel, servOwnVec(16, -1, 1))
		if err := store.StoreEmbeddingNext(ctx, pool, id, servOther, servOwnVec(17, -1, 1)); err != nil {
			t.Fatal(err)
		}
		refused(t, pool, h, "the columns of a re-embed migration hold vectors", "embedding_next 1", "embed-migration purge")
	})
	t.Run("a vector in embedding_old", func(t *testing.T) {
		pool, h := servOwnStore(t)
		id := servOwnBlock(t, pool, "old", "private", servModel, servOwnVec(18, -1, 1))
		// The anchor columns of a confirm before its cleanup; no production
		// path stands them up without moving the pointer.
		if _, err := pool.Exec(ctx, `ALTER TABLE context_blocks ADD COLUMN embedding_old vector(1024), ADD COLUMN embed_model_old TEXT`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding_old = embedding, embed_model_old = $2 WHERE id = $1`, id, servOther); err != nil {
			t.Fatal(err)
		}
		refused(t, pool, h, "the columns of a re-embed migration hold vectors", "embedding_old 1", "embed-migration cleanup")
	})
	t.Run("an active migration", func(t *testing.T) {
		pool, h := servOwnStore(t)
		if _, err := pool.Exec(ctx, `INSERT INTO context_embed_migrations (from_model, to_model, to_backend, total_blocks) VALUES ($1, $2, 'x', 1)`, servModel, servOther); err != nil {
			t.Fatal(err)
		}
		refused(t, pool, h, "a re-embed migration is active")
	})
	t.Run("the newest migration names another model", func(t *testing.T) {
		pool, h := servOwnStore(t)
		if _, err := pool.Exec(ctx, `INSERT INTO context_embed_migrations (from_model, to_model, to_backend, total_blocks, status) VALUES ($1, $2, 'x', 0, 'aborted')`, servOther, servModel); err != nil {
			t.Fatal(err)
		}
		refused(t, pool, h, "the newest re-embed migration names another model", servOther)
	})
	t.Run("another model serves", func(t *testing.T) {
		pool, h := servOwnStore(t)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := embedmigration.SwitchServing(ctx, tx, servOther); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		rec := servName(t, h, servModel)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "names another model the serving one") || servPointer(t, pool) != servOther {
			t.Errorf("naming %s while %s serves = %d %s (pointer %q), want 400 and the pointer kept", servModel, servOther, rec.Code, rec.Body.String(), servPointer(t, pool))
		}
	})
	t.Run("centroids beside the model's vectors are kept", func(t *testing.T) {
		pool, h := servOwnStore(t)
		servCentroid(t, pool)
		m := mustSuccess(t, servName(t, h, servModel))
		if m["stored_vectors"] != float64(1) || servPointer(t, pool) != servModel || servCentroids(t, pool) != 1 {
			t.Errorf("naming beside a centroid = %v (pointer %q, centroids %d), want named, the centroid kept", m, servPointer(t, pool), servCentroids(t, pool))
		}
	})
}

// The naming of a store of the model's vectors and the writes beside it.
// Run under two cores as well (CI's runner).
func TestEmbedMigrationServingOwnVectorsHoldAgainstConcurrentWrites(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()

	t.Run("a vector of another model during the naming waits and is refused", func(t *testing.T) {
		pool, h := servOwnStore(t)
		id := servBlock(t, pool, "during", "private")
		held, release := servHold(t)
		res := servAsync(t, h, servModel)
		servAwaitHeld(t, held, res)
		wrote := make(chan error, 1)
		go func() { wrote <- store.StoreEmbedding(ctx, pool, id, servOther, servOwnVec(20, -1, 1)) }()
		select {
		case err := <-wrote:
			t.Fatalf("a vector write ended (%v) while the naming held its locks, want it to wait", err)
		case <-time.After(servQuiet):
		}
		release()
		if rec := <-res; rec.Code != http.StatusOK {
			t.Fatalf("naming = %d %s, want 200", rec.Code, rec.Body.String())
		}
		if err := <-wrote; err == nil || !strings.Contains(err.Error(), "holds another model's space") {
			t.Errorf("the vector of %s after the naming committed = %v, want ErrServingSpaceMoved", servOther, err)
		}
	})

	t.Run("a vector of the model during the naming waits and is stored", func(t *testing.T) {
		pool, h := servOwnStore(t)
		id := servBlock(t, pool, "during", "private")
		held, release := servHold(t)
		res := servAsync(t, h, servModel)
		servAwaitHeld(t, held, res)
		wrote := make(chan error, 1)
		go func() { wrote <- store.StoreEmbedding(ctx, pool, id, servModel, servOwnVec(21, -1, 1)) }()
		select {
		case err := <-wrote:
			t.Fatalf("a vector write ended (%v) while the naming held its locks, want it to wait", err)
		case <-time.After(servQuiet):
		}
		release()
		if rec := <-res; rec.Code != http.StatusOK {
			t.Fatalf("naming = %d %s, want 200", rec.Code, rec.Body.String())
		}
		if err := <-wrote; err != nil {
			t.Errorf("the vector of %s after the naming committed = %v, want stored", servModel, err)
		}
	})

	t.Run("an uncommitted vector of another model is waited for and seen", func(t *testing.T) {
		pool, h := servOwnStore(t)
		id := servBlock(t, pool, "in flight", "private")
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := store.StoreEmbedding(ctx, tx, id, servOther, servOwnVec(22, -1, 1)); err != nil {
			t.Fatal(err)
		}
		// The pre-check reads the committed vectors only; the naming's own
		// check waits for the write.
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
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `1 vector(s) of \"serv-other\"`) {
			t.Errorf("naming after the vector of %s committed = %d %s, want 400 naming it", servOther, rec.Code, rec.Body.String())
		}
		if p := servPointer(t, pool); p != "" {
			t.Errorf("pointer = %q beside a vector of %s, want none", p, servOther)
		}
	})

	t.Run("a vector of the model committed after the unlocked check is named under the lock", func(t *testing.T) {
		// The unlocked check sees no vector (the round's is not committed);
		// the naming waits for the round, and its own check under the locks
		// finds the model's vector and names the store of its own vectors.
		pool, h := servSetup(t)
		id := servBlock(t, pool, "round", "private")
		round := servRoundInFlight(t, pool)
		defer func() { _ = round.Rollback(ctx) }()
		if err := store.StoreEmbedding(ctx, round, id, servModel, servOwnVec(24, -1, 1)); err != nil {
			t.Fatal(err)
		}
		res := servAsync(t, h, servModel)
		select {
		case rec := <-res:
			t.Fatalf("the naming answered %d %s while a round was in flight, want it to wait", rec.Code, rec.Body.String())
		case <-time.After(servQuiet):
		}
		if err := round.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		rec := <-res
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"stored_vectors":1`) || servPointer(t, pool) != servModel {
			t.Errorf("naming after the round committed a vector of %s = %d %s (pointer %q), want 200 with stored_vectors 1", servModel, rec.Code, rec.Body.String(), servPointer(t, pool))
		}
	})

	t.Run("a second naming of the model waits and only shows it", func(t *testing.T) {
		pool, h := servOwnStore(t)
		held, release := servHold(t)
		first := servAsync(t, h, servModel)
		servAwaitHeld(t, held, first)
		// The second names servModel as well: it waits, then finds it served.
		second := servAsync(t, h, servModel)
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
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"changed":false`) {
			t.Errorf("second naming of the same model = %d %s, want 200 changed false", rec.Code, rec.Body.String())
		}
		if p := servPointer(t, pool); p != servModel {
			t.Errorf("pointer = %q, want %q", p, servModel)
		}
	})

	t.Run("a guard batch bound before the naming writes after it and the naming ends", func(t *testing.T) {
		pool, h := servOwnStore(t)
		target := servOwnBlock(t, pool, "decided by the batch", "private", servModel, servOwnVec(23, -1, 1))
		// A guard batch's first statements — the lock every read takes, the
		// binding (no model yet) — then its verdict's write while the naming
		// holds the writes of context_blocks: the write waits for the naming.
		batch, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = batch.Rollback(ctx) }()
		if _, err := batch.Exec(ctx, `LOCK TABLE context_blocks IN ACCESS SHARE MODE`); err != nil {
			t.Fatal(err)
		}
		set, err := guard.BindServing(ctx, batch, blocktype.NewRegistry().Snapshot())
		if err != nil || set.GuardServingModel() != "" {
			t.Fatalf("batch binding = %q (%v), want no model", set.GuardServingModel(), err)
		}
		held, release := servHold(t)
		res := servAsync(t, h, servModel)
		servAwaitHeld(t, held, res)
		wrote := make(chan error, 1)
		go func() {
			_, err := batch.Exec(ctx, `UPDATE context_blocks SET guard_status = 'clean' WHERE id = $1`, target)
			wrote <- err
		}()
		select {
		case err := <-wrote:
			t.Fatalf("the batch's write ended (%v) while the naming held the writes, want it to wait", err)
		case <-time.After(servQuiet):
		}
		// Released, the naming writes the pointer and commits — an exclusive
		// lock here would wait for the batch's ACCESS SHARE while the batch
		// waits for the naming's SHARE: a deadlock the naming loses.
		release()
		if rec := <-res; rec.Code != http.StatusOK {
			t.Fatalf("naming beside a batch bound before it = %d %s, want 200", rec.Code, rec.Body.String())
		}
		if err := <-wrote; err != nil {
			t.Errorf("the batch's write after the naming = %v, want it through", err)
		}
		if err := batch.Commit(ctx); err != nil {
			t.Errorf("the batch's commit = %v", err)
		}
		if got, want := servThresholds(t, pool, "knowledge"), [2]float64{0.995, 0.935}; got != want {
			t.Errorf("the next batch binds %v, want the calibration's %v", got, want)
		}
	})
}

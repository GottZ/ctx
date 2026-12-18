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
	"errors"
	"fmt"
	"math"
	"net/http"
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

// servBatchPool is the pool surface guard.RunGuardBatch takes.
type servBatchPool interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// servBatchAsync runs one guard batch as the scheduler runs it (its batch
// limit, the shipped search) on p, in the background.
func servBatchAsync(t *testing.T, pool *pgxpool.Pool, p servBatchPool) <-chan error {
	t.Helper()
	ctx := context.Background()
	reg := blocktype.NewRegistry()
	if err := reg.Reload(ctx, pool); err != nil {
		t.Fatal(err)
	}
	set := reg.Snapshot()
	out := make(chan error, 1)
	go func() {
		_, err := guard.RunGuardBatch(ctx, p, set, 100, config.Defaults().GuardSearch())
		out <- err
	}()
	return out
}

// servPausedPool hands a guard batch a transaction that stops before its
// first statement that begins with at, until resume: with "SAVEPOINT " a
// batch that holds its bind lock and its binding and has picked nothing yet
// (the pick's savepoint comes first, then each block's).
type servPausedPool struct {
	*pgxpool.Pool
	at       string
	once     sync.Once
	paused   chan struct{}
	release  chan struct{}
	released sync.Once
}

func servPause(t *testing.T, pool *pgxpool.Pool, at string) *servPausedPool {
	t.Helper()
	p := &servPausedPool{Pool: pool, at: at, paused: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(p.resume)
	return p
}

func (p *servPausedPool) resume() { p.released.Do(func() { close(p.release) }) }

func (p *servPausedPool) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := p.Pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &servPausedTx{Tx: tx, p: p}, nil
}

type servPausedTx struct {
	pgx.Tx
	p *servPausedPool
}

func (t *servPausedTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.HasPrefix(sql, t.p.at) {
		t.p.once.Do(func() {
			close(t.p.paused)
			<-t.p.release
		})
	}
	return t.Tx.Exec(ctx, sql, args...)
}

// servAwaitPaused waits until the batch stopped at its pause; a batch that
// ends before it got there fails the test at once.
func servAwaitPaused(t *testing.T, p *servPausedPool, batch <-chan error) {
	t.Helper()
	select {
	case <-p.paused:
	case err := <-batch:
		t.Fatalf("the guard batch ended (%v) before it reached %q", err, p.at)
	}
}

// servAwaitLockWait waits until a transaction of this database waits for a
// lock on context_blocks in mode (pg_locks: "RowExclusiveLock" for a guard
// batch's bind lock or a write, "ShareLock" for a naming's check), so the
// test releases what it holds only once the other side is queued behind it.
// No such wait within 10 s fails the test.
func servAwaitLockWait(t *testing.T, pool *pgxpool.Pool, mode string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks
			WHERE locktype = 'relation' AND NOT granted AND mode = $1
			  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			  AND relation = 'context_blocks'::regclass`, mode).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no transaction waits for %s on context_blocks after 10 s", mode)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// servNearStore is a store of the model's vectors in which three blocks wait
// for the guard at cosine 0.99 to three checked ones: the shipped 0.98
// archives them, the model's calibration (0.995) sends them to review.
func servNearStore(t *testing.T) (*pgxpool.Pool, *ManageHandler, []string) {
	t.Helper()
	pool, h := servSetup(t)
	for i := 0; i < 3; i++ {
		servOwnBlock(t, pool, fmt.Sprintf("anchor %d", i), "private", servModel, servOwnVec(30+2*i, -1, 1))
	}
	servGuardRun(t, pool)
	near := make([]string, 3)
	for i := range near {
		near[i] = servOwnBlock(t, pool, fmt.Sprintf("near %d", i), "private", servModel, servOwnVec(30+2*i, 31+2*i, 0.99))
	}
	return pool, h, near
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
	t.Run("a label that only differs in case or a space is another model's", func(t *testing.T) {
		pool, h := servOwnStore(t)
		// The labels are compared as written: the register, the guard
		// (embed_model = ANY of the serving model's labels) and create do
		// so, and a writer that labels its vectors with another spelling of
		// the name is another model to all of them.
		for i, label := range []string{"Serv-Harrier", "serv-harrier "} {
			servOwnBlock(t, pool, "spelt "+label, "private", label, servOwnVec(25+i, -1, 1))
		}
		refused(t, pool, h, other, `1 vector(s) of \"Serv-Harrier\"`, `1 vector(s) of \"serv-harrier \"`, `1 vector(s) of \"serv-harrier\"`, mixed)
	})
	t.Run("an enabled _global embed row on another model", func(t *testing.T) {
		pool, h := servOwnStore(t)
		// Every vector is the model's; the row would write the next ones with
		// another model, which the named pointer then refuses.
		createFromSeedRow(t, pool, "row-on-other", servOther)
		refused(t, pool, h, "embeds with another model", "row-on-other", "move the row to the model or disable it first")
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

	// Issue #706: a guard batch binds the serving model after the lock its
	// writes take (ROW EXCLUSIVE, guard.guardBindLockSQL), which the naming's
	// SHARE lock conflicts with. Before, it bound after ACCESS SHARE, which
	// SHARE does not wait for: a batch that bound itself to no model before
	// the commit decided its blocks with the values of before and wrote them
	// after the commit, uncounted by the answer.
	t.Run("a guard batch bound before the naming is waited for, and what it decided is counted", func(t *testing.T) {
		pool, h, near := servNearStore(t)
		// A real batch, stopped after its bind lock and its binding (no model
		// yet), before its pick.
		pp := servPause(t, pool, "SAVEPOINT ")
		batch := servBatchAsync(t, pool, pp)
		servAwaitPaused(t, pp, batch)
		held, release := servHold(t)
		res := servAsync(t, h, servModel)
		select {
		case <-held:
			t.Fatal("the naming took its locks while a guard batch bound to no model ran, want it to wait for the batch")
		case rec := <-res:
			t.Fatalf("the naming answered %d %s while a guard batch bound to no model ran, want it to wait for the batch", rec.Code, rec.Body.String())
		case <-time.After(servQuiet):
		}
		servAwaitLockWait(t, pool, "ShareLock")
		pp.resume()
		if err := <-batch; err != nil {
			t.Fatalf("the batch bound before the naming = %v", err)
		}
		servAwaitHeld(t, held, res)
		release()
		rec := <-res
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"guard_decisions_kept":{"archived_dups":3,"flagged":0}`) {
			t.Fatalf("naming after a batch bound before it = %d %s, want 200 counting the batch's three archives", rec.Code, rec.Body.String())
		}
		// Decided before the naming, with the values in effect then.
		for _, id := range near {
			if s := servGuardOf(t, pool, id); !s.archived || s.status != "archived_dup" {
				t.Errorf("a block at 0.99 the batch bound before the naming decided = %+v, want archived by the shipped 0.98 before the commit", s)
			}
		}
		if got, want := servThresholds(t, pool, "knowledge"), [2]float64{0.995, 0.935}; got != want {
			t.Errorf("the next batch binds %v, want the calibration's %v", got, want)
		}
	})

	t.Run("a guard batch that holds the writes past the lock timeout is named in the answer", func(t *testing.T) {
		pool, h, near := servNearStore(t)
		pp := servPause(t, pool, "SAVEPOINT ")
		batch := servBatchAsync(t, pool, pp)
		servAwaitPaused(t, pp, batch)
		// The naming's lock_timeout is 5 s; the batch holds its bind lock past it.
		rec := <-servAsync(t, h, servModel)
		pp.resume()
		if err := <-batch; err != nil {
			t.Fatalf("the batch = %v", err)
		}
		body := rec.Body.String()
		if rec.Code != http.StatusInternalServerError || !strings.Contains(body, "the writes were not free within the lock timeout, nothing was written (context_blocks)") ||
			!strings.Contains(body, "a guard batch holds them from its first statement to its commit") || !strings.Contains(body, "55P03") {
			t.Errorf("naming behind a guard batch past the lock timeout = %d %s, want 500 naming the guard batch", rec.Code, body)
		}
		if p := servPointer(t, pool); p != "" {
			t.Errorf("pointer after the lock timeout = %q, want none", p)
		}
		for _, id := range near {
			if s := servGuardOf(t, pool, id); !s.archived || s.status != "archived_dup" {
				t.Errorf("a block the batch decided while no model was named = %+v, want archived by the shipped 0.98", s)
			}
		}
	})

	t.Run("a guard batch that starts during the naming waits and decides with the model's calibration", func(t *testing.T) {
		pool, h, near := servNearStore(t)
		held, release := servHold(t)
		res := servAsync(t, h, servModel)
		servAwaitHeld(t, held, res)
		batch := servBatchAsync(t, pool, pool)
		servAwaitLockWait(t, pool, "RowExclusiveLock")
		select {
		case err := <-batch:
			t.Fatalf("a guard batch ended (%v) while the naming held its locks, want it to wait", err)
		default:
		}
		release()
		rec := <-res
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"guard_decisions_kept":{"archived_dups":0,"flagged":0}`) {
			t.Fatalf("naming = %d %s, want 200 with nothing decided before it", rec.Code, rec.Body.String())
		}
		if err := <-batch; err != nil {
			t.Fatalf("the batch that waited for the naming = %v", err)
		}
		for _, id := range near {
			if s := servGuardOf(t, pool, id); s.archived || s.status != "needs_review" || s.duplicate != 0.995 {
				t.Errorf("a block at 0.99 decided by the batch that started during the naming = %+v, want needs_review under the model's 0.995 (the shipped 0.98 archives it)", s)
			}
		}
	})

	t.Run("a verdict planned before the naming and written during it writes nothing", func(t *testing.T) {
		pool, h := servSetup(t)
		a := servOwnBlock(t, pool, "a", "private", servModel, servOwnVec(40, -1, 1))
		servGuardRun(t, pool)
		n := servOwnBlock(t, pool, "n at 0.95 to a", "private", servModel, servOwnVec(40, 41, 0.95))
		servGuardRun(t, pool)
		if s := servGuardOf(t, pool, n); s.archived || s.status != "needs_review" {
			t.Fatalf("fixture: n at 0.95 = %+v, want needs_review", s)
		}
		// The pass bound itself to no model and judged n the same as a.
		bound, err := guard.BindServing(ctx, pool, blocktype.NewRegistry().Snapshot())
		if err != nil || bound.GuardServingModel() != "" {
			t.Fatalf("verdict binding = %q (%v), want no model", bound.GuardServingModel(), err)
		}
		bl, err := guard.LoadVerdictBlocks(ctx, pool, []string{n, a})
		if err != nil {
			t.Fatal(err)
		}
		plan := guard.VerdictPlan{BlockID: n, Block: bl[n].State(), ContentHash: bl[n].ContentHash, Archive: 0, Model: bound.GuardServingModel(),
			Pairs: []guard.PairVerdict{{CandidateID: a, Candidate: bl[a].State(), Similarity: 0.95, Verdict: guard.VerdictSame,
				Action: guard.VerdictActionArchive, Source: guard.VerdictSourceLLM, Detail: map[string]any{}}}}
		held, release := servHold(t)
		res := servAsync(t, h, servModel)
		servAwaitHeld(t, held, res)
		wrote := make(chan error, 1)
		go func() {
			_, err := guard.ApplyVerdict(ctx, pool, bound, plan)
			wrote <- err
		}()
		servAwaitLockWait(t, pool, "RowExclusiveLock")
		select {
		case err := <-wrote:
			t.Fatalf("the verdict's write ended (%v) while the naming held its locks, want it to wait", err)
		default:
		}
		release()
		if rec := <-res; rec.Code != http.StatusOK {
			t.Fatalf("naming = %d %s, want 200", rec.Code, rec.Body.String())
		}
		if err := <-wrote; !errors.Is(err, guard.ErrVerdictStale) {
			t.Errorf("the verdict planned with no model, written after the naming = %v, want ErrVerdictStale", err)
		}
		if s := servGuardOf(t, pool, n); s.archived || s.status != "needs_review" {
			t.Errorf("n after the stale verdict = %+v, want needs_review as before", s)
		}
	})
}

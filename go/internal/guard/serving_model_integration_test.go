//go:build integration

// Issue #651, point 1: while a serving pointer is set (migration 202), the
// guard decides only on blocks whose vector is of the pointed model
// (embed_model), and only such blocks are candidates — on both routes of the
// check (ctx_guard_check through the HNSW index, the exact statement of a
// small circle). A block with another model's vector waits, visibly
// (PendingOtherModel); a cosine between vectors of two models means nothing,
// and the thresholds belong to the serving model only. Without a pointer the
// labels play no part, as before.
//
// The serving column holds vectors of two models (a) while a tenant keeps an
// embed row on the model a confirm left (#644, confirm_tenant_embed_rows),
// (b) briefly from an instance whose pool has not reloaded after the swap,
// (c) from an older binary.
//
//	go test -tags=integration ./internal/guard/ -run TestGuardBatchKeepsToTheServingModel -count=1 -v
package guard_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// emInsert writes a block with a vector labelled label (embed_model), as the
// store's vector write labels it; checked marks it decided clean before.
func emInsert(t *testing.T, pool *pgxpool.Pool, id, label string, emb []float32, at time.Time, checked bool) {
	t.Helper()
	meta := `{}`
	status := "active"
	if checked {
		meta, status = `{"guard_status":"clean","guard_checked_at":"2026-12-01T00:00:00Z"}`, "clean"
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO context_blocks
			(id, category, title, content, scope, embedding, embed_model, lifecycle_state, type_name, created_at, updated_at, metadata, guard_status)
		 VALUES ($1::uuid, 'learnings', $1, 'body', 'private', $2, NULLIF($3, ''), 'knowledge', 'knowledge', $4, $4, $5::jsonb, $6)`,
		id, pgvec.NewVector(emb), label, at, meta, status); err != nil {
		t.Fatalf("insert %s: %v", id, err)
	}
}

// emBlock is a block's guard state after a batch.
type emBlock struct {
	checked, archived bool
	status, matched   string
}

func emRead(t *testing.T, pool *pgxpool.Pool, id string) emBlock {
	t.Helper()
	var b emBlock
	if err := pool.QueryRow(context.Background(),
		`SELECT metadata ? 'guard_checked_at', is_archived, COALESCE(metadata->>'guard_status', ''), COALESCE(metadata->>'guard_matched_id', '')
		   FROM context_blocks WHERE id = $1::uuid`, id).Scan(&b.checked, &b.archived, &b.status, &b.matched); err != nil {
		t.Fatal(err)
	}
	return b
}

// emScene is one round's blocks on fresh axes: q (label left) at 0.99 to its
// checked anchor p (label left) — a pair of another model's space —; x (label
// serving) at 0.99 to y (label left, checked) and at 0.9405 to z (label
// serving, checked).
type emScene struct{ p, q, x, y, z string }

func emSeed(t *testing.T, pool *pgxpool.Pool, round int, left, serving string) emScene {
	t.Helper()
	a := 10 * round
	at := time.Date(2026, 12, 17, 6, 0, 0, 0, time.UTC).Add(time.Duration(round) * time.Hour)
	id := func(n int) string {
		return "019f3651-0000-7000-9000-" + string(rune('0'+round)) + "000000000" + string(rune('0'+n)) + "0"
	}
	s := emScene{p: id(1), q: id(2), x: id(3), y: id(4), z: id(5)}
	emInsert(t, pool, s.p, left, unitVec1024(a, 1), at, true)
	emInsert(t, pool, s.q, left, blendedVec1024(a, a+1, 0.99, float32(math.Sqrt(1-0.99*0.99))), at.Add(time.Minute), false)
	emInsert(t, pool, s.y, left, unitVec1024(a+2, 1), at, true)
	emInsert(t, pool, s.z, serving, blendedVec1024(a+2, a+3, 0.95, float32(math.Sqrt(1-0.95*0.95))), at, true)
	emInsert(t, pool, s.x, serving, blendedVec1024(a+2, a+4, 0.99, float32(math.Sqrt(1-0.99*0.99))), at.Add(time.Minute), false)
	return s
}

func TestGuardBatchKeepsToTheServingModel(t *testing.T) {
	for _, route := range []struct {
		name   string
		search guard.Search
	}{{"index", guard.SearchIndexForTest}, {"exact", guard.SearchDefaultForTest}} {
		t.Run(route.name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			ctx := context.Background()
			shipped := &embedmigration.Calibration{Guard: blocktype.ShippedGuardCalibration(), Source: "test"}
			servingRegister(t, pool, "em-left", shipped)
			servingRegister(t, pool, "em-serving", shipped)
			set := blocktype.NewRegistry().Snapshot()
			run := func(t *testing.T) {
				t.Helper()
				for i := 0; i < 2; i++ {
					if _, _, err := guard.RunGuardBatchDeferring(ctx, pool, set, 50, route.search); err != nil {
						t.Fatalf("guard batch: %v", err)
					}
				}
			}

			t.Run("no pointer: the labels play no part, as before", func(t *testing.T) {
				s := emSeed(t, pool, 1, "em-left", "em-serving")
				run(t)
				if b := emRead(t, pool, s.q); !b.archived || b.status != "near_duplicate" || b.matched != s.p {
					t.Errorf("q without a pointer: %+v, want archived near_duplicate against p", b)
				}
				if b := emRead(t, pool, s.x); !b.archived || b.matched != s.y {
					t.Errorf("x without a pointer: %+v, want archived against y (the nearest, 0.99)", b)
				}
			})

			servingSwitch(t, pool, "em-serving")
			s := emSeed(t, pool, 2, "em-left", "em-serving")
			run(t)
			t.Run("a block with another model's vector waits", func(t *testing.T) {
				if b := emRead(t, pool, s.q); b.checked || b.archived {
					t.Errorf("q (vector of em-left) decided under the serving model em-serving: %+v, want waiting", b)
				}
			})
			t.Run("a block of another model is no candidate", func(t *testing.T) {
				if b := emRead(t, pool, s.x); b.archived || b.status != "needs_review" || b.matched != s.z {
					t.Errorf("x: %+v, want needs_review against z (0.9405, em-serving), never y (em-left)", b)
				}
			})
			t.Run("the waiting block is counted", func(t *testing.T) {
				n, model, err := guard.PendingOtherModel(ctx, pool, []string{"private"}, set.GuardCheckTypes())
				if err != nil || n != 1 || model != "em-serving" {
					t.Errorf("PendingOtherModel = %d, %q, %v; want 1 (q), em-serving", n, model, err)
				}
			})
		})
	}
}

// TestVerdictKeepsToTheServingModel: the LLM verdict pass reads in the
// serving model's space only (issue #651, point 1) — it picks the waiting
// blocks whose vector is of that model, judges them against candidates of
// that model and shows neighbours of it; a block of another model is stale
// for the pass.
func TestVerdictKeepsToTheServingModel(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	shipped := &embedmigration.Calibration{Guard: blocktype.ShippedGuardCalibration(), Source: "test"}
	servingRegister(t, pool, "em-left", shipped)
	servingRegister(t, pool, "em-serving", shipped)
	servingSwitch(t, pool, "em-serving")
	at := time.Date(2026, 12, 17, 6, 0, 0, 0, time.UTC)
	const (
		n  = "019f3651-0000-7000-9000-a00000000001"
		c1 = "019f3651-0000-7000-9000-a00000000002"
		c2 = "019f3651-0000-7000-9000-a00000000003"
		m  = "019f3651-0000-7000-9000-a00000000004"
	)
	emInsert(t, pool, c1, "em-left", unitVec1024(500, 1), at, true)
	emInsert(t, pool, c2, "em-serving", blendedVec1024(500, 501, 0.95, float32(math.Sqrt(1-0.95*0.95))), at, true)
	emInsert(t, pool, n, "em-serving", blendedVec1024(500, 502, 0.99, float32(math.Sqrt(1-0.99*0.99))), at.Add(time.Minute), false)
	emInsert(t, pool, m, "em-left", blendedVec1024(500, 503, 0.99, float32(math.Sqrt(1-0.99*0.99))), at.Add(time.Minute), false)
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET guard_status = 'needs_review',
		metadata = metadata || '{"guard_status":"needs_review","guard_checked_at":"2026-12-17T06:30:00Z"}' WHERE id = ANY($1::uuid[])`,
		[]string{n, m}); err != nil {
		t.Fatal(err)
	}
	set, err := guard.BindServing(ctx, pool, blocktype.NewRegistry().Snapshot())
	if err != nil {
		t.Fatal(err)
	}

	ids, err := guard.PickVerdictPending(ctx, pool, []string{"private"}, set, 10)
	if err != nil || len(ids) != 1 || ids[0] != n {
		t.Errorf("PickVerdictPending = %v, %v; want [n] (m's vector is of em-left)", ids, err)
	}
	for _, exactMax := range []int{0, 400} {
		cands, err := guard.VerdictCandidates(ctx, pool, set, n, 5, 800, exactMax, 0.92, nil)
		if err != nil || len(cands) != 1 || cands[0].ID != c2 {
			t.Errorf("VerdictCandidates (exact limit %d) = %+v, %v; want c2 only (c1 is of em-left)", exactMax, cands, err)
		}
	}
	near, err := guard.VerdictNeighbours(ctx, pool, set, n, 5, 800)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range near {
		if v.ID == c1 || v.ID == m {
			t.Errorf("VerdictNeighbours shows %s, a block of em-left", v.ID)
		}
	}
	if _, err := guard.VerdictCandidates(ctx, pool, set, m, 5, 800, 400, 0.92, nil); !errors.Is(err, guard.ErrVerdictStale) {
		t.Errorf("VerdictCandidates of m (vector of em-left) = %v, want ErrVerdictStale", err)
	}
}

// TestGuardServingLabelsTakeTheProvenAliases: a model an equivalence proof
// on a _global backend row measured against the serving model writes into
// the serving column under its own name (store.EmbeddingSourceOf), and its
// vectors lie in the serving space: the guard checks them and takes them as
// candidates. A proof on a tenant's row, an unverified one and one measured
// against another model do not count (ServingLabels).
func TestGuardServingLabelsTakeTheProvenAliases(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	shipped := &embedmigration.Calibration{Guard: blocktype.ShippedGuardCalibration(), Source: "test"}
	servingRegister(t, pool, "em-serving", shipped)
	servingSwitch(t, pool, "em-serving")
	for _, r := range []struct{ name, scope, meta string }{
		{"alias-row", "_global", `{"embed_equivalence_verified": true, "embed_equivalence_proof": {"model": "em-alias", "ref_model": "em-serving"}}`},
		{"tenant-row", "private", `{"embed_equivalence_verified": true, "embed_equivalence_proof": {"model": "em-tenant", "ref_model": "em-serving"}}`},
		{"unverified-row", "_global", `{"embed_equivalence_verified": false, "embed_equivalence_proof": {"model": "em-unverified", "ref_model": "em-serving"}}`},
		{"other-ref-row", "_global", `{"embed_equivalence_verified": true, "embed_equivalence_proof": {"model": "em-otherref", "ref_model": "em-left"}}`},
		{"disabled-row", "_global", `{"embed_equivalence_verified": true, "embed_equivalence_proof": {"model": "em-disabled", "ref_model": "em-serving"}}`},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO context_backends (name, base_url, scope, roles, model_map, metadata, enabled)
			VALUES ($1, 'http://127.0.0.1:9', $2, '{embed}', '{"embed": "x"}'::jsonb, $3::jsonb, $1 <> 'disabled-row')`, r.name, r.scope, r.meta); err != nil {
			t.Fatalf("backend row %s: %v", r.name, err)
		}
	}
	labels, err := guard.ServingLabels(ctx, pool, "em-serving")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"em-serving", "em-alias", "em-disabled"}; strings.Join(labels, ",") != strings.Join(want, ",") {
		t.Errorf("ServingLabels = %v, want %v", labels, want)
	}

	s := emSeed(t, pool, 3, "em-tenant", "em-serving")
	at := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	const (
		anchor = "019f3651-0000-7000-9000-b00000000001"
		alias  = "019f3651-0000-7000-9000-b00000000002"
	)
	emInsert(t, pool, anchor, "em-serving", unitVec1024(700, 1), at, true)
	emInsert(t, pool, alias, "em-alias", blendedVec1024(700, 701, 0.99, float32(math.Sqrt(1-0.99*0.99))), at.Add(time.Minute), false)
	set := blocktype.NewRegistry().Snapshot()
	for i := 0; i < 2; i++ {
		if _, _, err := guard.RunGuardBatchDeferring(ctx, pool, set, 50, guard.SearchIndexForTest); err != nil {
			t.Fatal(err)
		}
	}
	if b := emRead(t, pool, alias); !b.archived || b.matched != anchor {
		t.Errorf("block of a proven alias: %+v, want archived against the anchor of the serving model", b)
	}
	if b := emRead(t, pool, s.q); b.checked {
		t.Errorf("block of a model a tenant row's proof names: %+v, want waiting", b)
	}
	if b := emRead(t, pool, s.x); b.status != "needs_review" || b.matched != s.z {
		t.Errorf("x: %+v, want needs_review against z, never y (em-tenant)", b)
	}
	n, _, err := guard.PendingOtherModel(ctx, pool, []string{"private"}, set.GuardCheckTypes())
	if err != nil || n != 1 {
		t.Errorf("PendingOtherModel = %d, %v; want 1 (q)", n, err)
	}
}

// TestGuardBatchRefusesATypeSetOfAnotherStamp (issue #651, point 11): the
// batch's type set is a registry snapshot loaded before the batch; a swap
// that stamps the type rows (the first confirm, bindFirstSwitch) changes
// which thresholds count, and until the snapshot reloads it shows a row
// unstamped. Read with a fresh pointer, its own threshold was passed over and
// the model's default archived a pair the row would only send to review. The
// batch reads the stamps with the binding and decides nothing while the
// snapshot differs from them; once reloaded it decides with the row's own.
func TestGuardBatchRefusesATypeSetOfAnotherStamp(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	shipped := &embedmigration.Calibration{Guard: blocktype.ShippedGuardCalibration(), Source: "test"}
	servingRegister(t, pool, "em-left", shipped)
	if _, err := store.CreateBlockType(ctx, pool, store.BlockTypeWrite{Name: "em-tuned", Scope: store.GlobalScope,
		Config:               json.RawMessage(`{"v":1,"guard":{"check":true,"candidate":true,"threshold_duplicate":0.99,"threshold_review":0.95}}`),
		StampGuardThresholds: true}, nil, ""); err != nil {
		t.Fatal(err)
	}
	reg := blocktype.NewRegistry()
	if err := reg.Reload(ctx, pool); err != nil {
		t.Fatal(err)
	}
	stale := reg.Snapshot() // the row unstamped

	// What the first swap writes: the stamp of the model it leaves on every
	// unstamped row with thresholds (events.bindFirstSwitch), and the pointer
	// — here straight onto that model, as after a confirm and its rollback.
	if _, err := pool.Exec(ctx, `UPDATE context_block_types SET metadata = metadata || '{"embed_model":"em-left"}'::jsonb
		WHERE name = 'em-tuned' AND scope = '_global'`); err != nil {
		t.Fatal(err)
	}
	servingSwitch(t, pool, "em-left")
	block := servingPair(t, pool, "em-tuned", 900, time.Date(2026, 12, 17, 13, 0, 0, 0, time.UTC))
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding = $2 WHERE id = $1::uuid`, block,
		pgvec.NewVector(blendedVec1024(900, 901, 0.985, float32(math.Sqrt(1-0.985*0.985))))); err != nil {
		t.Fatal(err)
	}

	processed, waiting, err := guard.RunGuardBatchDeferring(ctx, pool, stale, 50, guard.SearchIndexForTest)
	if err != nil {
		t.Fatal(err)
	}
	if o := servingRead(t, pool, block); o.checked || processed != 0 || waiting == 0 {
		t.Errorf("batch on a snapshot of another stamp: processed %d, waiting %d, block %+v; want nothing decided, the block waiting", processed, waiting, o)
	}
	if err := reg.Reload(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, _, err := guard.RunGuardBatchDeferring(ctx, pool, reg.Snapshot(), 50, guard.SearchIndexForTest); err != nil {
		t.Fatal(err)
	}
	if o := servingRead(t, pool, block); !o.checked || o.archived || o.status != "needs_review" || o.dup != 0.99 {
		t.Errorf("batch on the reloaded snapshot: %+v, want needs_review under the row's own 0.99 / 0.95", o)
	}
}

// TestVerdictRefusesAPlanOfAnotherBinding (issue #651, points 6 and 12): the
// verdict pass binds the serving model before a block and reads the
// candidates and writes the verdict in transactions of their own; a swap in
// between applied the old floor to cosines of the new space and wrote a plan
// made in it. The candidate read and the write check the pointer against the
// binding the pass made, in their own transaction after the lock a swap
// waits for, and are stale when it moved.
func TestVerdictRefusesAPlanOfAnotherBinding(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	shipped := &embedmigration.Calibration{Guard: blocktype.ShippedGuardCalibration(), Source: "test"}
	servingRegister(t, pool, "em-left", shipped)
	servingRegister(t, pool, "em-serving", shipped)
	servingSwitch(t, pool, "em-left")
	at := time.Date(2026, 12, 17, 14, 0, 0, 0, time.UTC)
	const (
		n = "019f3651-0000-7000-9000-c00000000001"
		c = "019f3651-0000-7000-9000-c00000000002"
	)
	emInsert(t, pool, c, "em-left", unitVec1024(800, 1), at, true)
	emInsert(t, pool, n, "em-left", blendedVec1024(800, 801, 0.95, float32(math.Sqrt(1-0.95*0.95))), at.Add(time.Minute), false)
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET guard_status = 'needs_review',
		metadata = metadata || '{"guard_status":"needs_review","guard_checked_at":"2026-12-17T14:30:00Z"}' WHERE id = $1::uuid`, n); err != nil {
		t.Fatal(err)
	}
	bound, err := guard.BindServing(ctx, pool, blocktype.NewRegistry().Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	blocks, err := guard.LoadVerdictBlocks(ctx, pool, []string{n})
	if err != nil {
		t.Fatal(err)
	}
	plan := guard.VerdictPlan{BlockID: n, Block: blocks[n].State(), ContentHash: blocks[n].ContentHash, Archive: -1, Model: bound.GuardServingModel()}

	// The swap commits after the pass bound em-left.
	servingSwitch(t, pool, "em-serving")
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embed_model = 'em-serving' WHERE id = ANY($1::uuid[])`, []string{n, c}); err != nil {
		t.Fatal(err)
	}
	if cands, err := guard.VerdictCandidates(ctx, pool, bound, n, 5, 800, 400, 0.92, nil); !errors.Is(err, guard.ErrVerdictStale) {
		t.Errorf("candidates read with the binding of before the swap = %+v, %v; want ErrVerdictStale", cands, err)
	}
	if _, err := guard.ApplyVerdict(ctx, pool, bound, plan); !errors.Is(err, guard.ErrVerdictStale) {
		t.Errorf("a plan made under em-left written under em-serving: %v, want ErrVerdictStale", err)
	}
	if b := emRead(t, pool, n); b.status != "needs_review" {
		t.Errorf("n after the refused write: %+v, want still waiting", b)
	}
}

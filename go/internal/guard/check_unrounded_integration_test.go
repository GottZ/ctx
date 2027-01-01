//go:build integration

// Issue #764, point 7, the rest (migration 207): ctx_guard_check, both forms,
// and its exact twin compare the full cosine with each threshold cast to
// numeric, and round the cosine to four decimals only for the value they
// return — the value the block's metadata and the audit row record. Before,
// they rounded first and compared numeric with real, which PostgreSQL
// evaluates as float8 >= float4: 0.935::real is 0.9350000023841858 as a
// float8, so round(0.935, 4) >= 0.935::real is false, and a cosine in
// [t, t + 0.00005) landed below every threshold t whose real lies above its
// decimal (the defaults 0.98/0.92 and the live calibration 0.995/0.935).
// A threshold whose real lies below its decimal (0.90, 0.95) moved the other
// way: rounding lifted [t - 0.00005, t) above it.
//
// Three pins:
//   - the batch over the production path decides each band by the full
//     cosine, through the index and exactly, without and with a serving
//     model, with guard.verdict off (archive mode: the duplicate band is
//     archived; an issue in flag mode is flagged) and llm (the batch
//     archives nothing), and records the cosine rounded to four decimals;
//   - the function, both forms, and its exact twin answer alike in every
//     column at both sides of thresholds whose real lies above and below
//     their decimal, and between a threshold and its real, and the answer
//     is the one of the full cosine against the threshold as numeric; a
//     zero-norm block stays clean;
//   - migration 207 replaces both forms in place beside an open guard
//     transaction, keeps their oids, signatures, default and privileges,
//     and the statements prepared before get the new answer.
//
// The cosines are the ones the guard computes (halfvec(1024)), measured for
// each fixture vector before it is written and again from the stored rows;
// the fixtures go through the production write path (store.UpsertBlock,
// store.StoreEmbedding, store.CreateTenant, store.AssignTenantScope).
//
//	go test -tags=integration ./internal/guard/ -run 'TestGuardCheckComparesTheUnroundedCosine|TestGuardCheckAndItsTwinDecideAlikeAtTheThresholds|TestMigration207ReplacesBothFormsInPlace' -count=1 -v
package guard_test

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"strconv"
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

// migrationGuardUnrounded is the number of the migration that compares the
// full cosine; the one place the tests name it.
const migrationGuardUnrounded = 207

// gcWrite stores a block of typeName in scope with its vector of model.
func gcWrite(t *testing.T, pool *pgxpool.Pool, scope, typeName, model, title string, vec []float32) string {
	t.Helper()
	ctx := context.Background()
	b, err := store.UpsertBlock(ctx, pool, "gc764", title, "body of "+title, nil, nil,
		scope, true, store.SensitivityWrite{}, typeName)
	if err != nil {
		t.Fatalf("upsert %q: %v", title, err)
	}
	if err := store.StoreEmbedding(ctx, pool, b.ID, model, vec); err != nil {
		t.Fatalf("embed %q: %v", title, err)
	}
	return b.ID
}

// gcStored reads the full cosine of two stored blocks and its four-decimal
// rounding as text, as the guard's statements compute them.
func gcStored(t *testing.T, pool *pgxpool.Pool, a, b string) (raw float64, rounded string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(),
		`SELECT s, round(s::numeric, 4)::text FROM (
		   SELECT 1 - (x.embedding::halfvec(1024) <=> y.embedding::halfvec(1024)) AS s
		     FROM context_blocks x, context_blocks y WHERE x.id = $1::uuid AND y.id = $2::uuid) q`,
		a, b).Scan(&raw, &rounded); err != nil {
		t.Fatal(err)
	}
	return raw, rounded
}

// gcRealAbove reports whether a threshold's real, widened to float8, lies
// above its decimal: the thresholds whose band [t, t + 0.00005) the rounding
// put below them.
func gcRealAbove(thr float64) bool { return float64(float32(thr)) > thr }

// gcBand is a candidate's band of cosines around a threshold.
type gcBand struct {
	name   string
	lo, hi float64
}

// gcBands are the two bands next to a threshold t that rounding to four
// decimals moved: [t, t + 0.00005) and [t - 0.00005, t), each with a margin.
func gcBands(thr float64) []gcBand {
	return []gcBand{
		{"at", thr + 0.000005, thr + 0.000045},
		{"below", thr - 0.000045, thr - 0.000005},
	}
}

// gcLogged is what the batch left on a checked block: the audit row's
// decision, similarity (a real) and match, the similarity in the block's
// metadata (a JSON number), the block's guard_status and archive flag.
type gcLogged struct {
	decision, matched, status string
	auditSim                  float32
	metaSim                   string
	archived                  bool
}

func gcLoggedOf(t *testing.T, pool *pgxpool.Pool, id string) gcLogged {
	t.Helper()
	var v gcLogged
	if err := pool.QueryRow(context.Background(),
		`SELECT wl.decision, coalesce(wl.matched_block_id::text, ''), coalesce(cb.guard_status, ''),
		        wl.similarity, coalesce(cb.metadata->>'guard_similarity', ''), cb.is_archived
		   FROM context_blocks cb JOIN context_write_log wl ON wl.block_id = cb.id
		  WHERE cb.id = $1::uuid`, id).Scan(&v.decision, &v.matched, &v.status, &v.auditSim, &v.metaSim, &v.archived); err != nil {
		t.Fatalf("verdict of %s: %v", id, err)
	}
	return v
}

// TestGuardCheckComparesTheUnroundedCosine: one guard batch over the
// production path per route (the HNSW index through ctx_guard_check, exact
// for a small circle) and verdict mode (off: a near duplicate of a type in
// archive mode is archived; llm: the batch checks with no duplicate
// threshold), without a serving model (the defaults 0.98/0.92 and the
// statements without labels) and with one (calibrated 0.995/0.935, the live
// values, and the statements among its labels). Per case a tenant of its own
// holds five anchors, checked first, then one block per band next to each
// anchor: at and below the review threshold, at and below the duplicate
// threshold, and an issue (flag mode) at its duplicate threshold. A block at
// a threshold meets it, and both values recorded are the cosine rounded to
// four decimals.
func TestGuardCheckComparesTheUnroundedCosine(t *testing.T) {
	const model = "gc764-model"
	for _, serving := range []bool{false, true} {
		name := "no serving model"
		if serving {
			name = "serving model"
		}
		t.Run(name, func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			ctx := context.Background()
			rng := rand.New(rand.NewSource(7642))
			set := blocktype.NewRegistry().Snapshot()
			if serving {
				servingRegister(t, pool, model, &embedmigration.Calibration{Guard: &embedmigration.GuardCalibration{
					ThresholdDuplicate: 0.995, ThresholdReview: 0.935}, Source: "test"})
				servingSwitch(t, pool, model)
				bound, err := guard.BindServing(ctx, pool, set)
				if err != nil {
					t.Fatal(err)
				}
				set = bound
			}
			dup, rev := set.GuardThresholds("knowledge")
			if want := map[bool][2]float64{false: {0.98, 0.92}, true: {0.995, 0.935}}[serving]; dup != want[0] || rev != want[1] {
				t.Fatalf("thresholds %v/%v, want %v", dup, rev, want)
			}
			issueDup, _ := set.GuardThresholds("issue")
			for _, thr := range []float64{dup, rev, issueDup} {
				if !gcRealAbove(thr) {
					t.Fatalf("fixture: the real of %v lies at or below its decimal; its band [t, t + 0.00005) was never moved", thr)
				}
			}
			plain := epOwnPool(t, pool, nil)

			for _, route := range []string{"index", "exact"} {
				for _, verdict := range []string{"off", "llm"} {
					scope := "gc-" + route + "-" + verdict
					if serving {
						scope += "-s"
					}
					epTenant(t, pool, scope, scope)
					search := guard.SearchDefaultForTest
					if route == "index" {
						search = guard.SearchIndexForTest
					}
					search.LLMVerdict = verdict == "llm"
					llm := search.LLMVerdict

					type bandCase struct {
						name     string
						typeName string
						band     gcBand
						decision string // the audit row's decision
						status   string // guard_status
						archived bool
					}
					review, below := gcBands(rev)[0], gcBands(rev)[1]
					dupAt, dupBelow := gcBands(dup)[0], gcBands(dup)[1]
					issueAt := gcBands(issueDup)[0]
					cases := []bandCase{
						{"at the review threshold", "knowledge", review, "needs_review", "needs_review", false},
						{"below the review threshold", "knowledge", below, "clean", "clean", false},
						{"below the duplicate threshold", "knowledge", dupBelow, "needs_review", "needs_review", false},
					}
					if llm {
						// No duplicate threshold under guard.verdict = llm: the
						// block waits for the verdict pass, archived by none.
						cases = append(cases,
							bandCase{"at the duplicate threshold", "knowledge", dupAt, "needs_review", "needs_review", false},
							bandCase{"an issue at its duplicate threshold", "issue", issueAt, "needs_review", "needs_review", false})
					} else {
						// Archive mode archives; an issue (flag mode) is flagged.
						cases = append(cases,
							bandCase{"at the duplicate threshold", "knowledge", dupAt, "near_duplicate", "archived_dup", true},
							bandCase{"an issue at its duplicate threshold", "issue", issueAt, "near_duplicate", "possible_duplicate", false})
					}

					anchors := make([]string, len(cases))
					vecs := make([][]float32, len(cases))
					for i, c := range cases {
						vecs[i] = epVec(rng)
						anchors[i] = gcWrite(t, pool, scope, c.typeName, model, fmt.Sprintf("%s anchor %d (%s)", scope, i, c.name), vecs[i])
					}
					if _, n := epRun(t, plain, set, 10, search); n != len(cases) {
						t.Fatalf("%s: anchor batch processed %d, want %d", scope, n, len(cases))
					}
					for i, a := range anchors {
						if got := gcLoggedOf(t, pool, a); got.decision != "clean" {
							t.Fatalf("%s: anchor %d decided %+v, want clean (alone in its band)", scope, i, got)
						}
					}

					ids := make([]string, len(cases))
					for i, c := range cases {
						ids[i] = gcWrite(t, pool, scope, c.typeName, model, fmt.Sprintf("%s %s", scope, c.name), vfNear(t, pool, rng, vecs[i], c.band.lo, c.band.hi))
					}
					p, n := epRun(t, plain, set, 10, search)
					if n != len(cases) {
						t.Fatalf("%s: batch processed %d, want %d", scope, n, len(cases))
					}
					if route == "exact" && (p.exactChecks != n || p.indexChecks != 0) || route == "index" && (p.indexChecks != n || p.exactChecks != 0) {
						t.Fatalf("%s: %d exact and %d index checks, want the %s route", scope, p.exactChecks, p.indexChecks, route)
					}
					for i, c := range cases {
						raw, rounded := gcStored(t, pool, anchors[i], ids[i])
						if raw < c.band.lo || raw >= c.band.hi {
							t.Fatalf("%s %s: fixture cosine %v, want in [%v, %v)", scope, c.name, raw, c.band.lo, c.band.hi)
						}
						got := gcLoggedOf(t, pool, ids[i])
						t.Logf("%s %s: cosine %.7f, %+v", scope, c.name, raw, got)
						if got.decision != c.decision || got.status != c.status || got.archived != c.archived || got.matched != anchors[i] {
							t.Errorf("%s %s (cosine %.7f, thresholds %v/%v): decision %q, status %q, archived %v, match %s; want %q, %q, %v against its anchor %s",
								scope, c.name, raw, dup, rev, got.decision, got.status, got.archived, got.matched, c.decision, c.status, c.archived, anchors[i])
						}
						// The values recorded stay the cosine rounded to four
						// decimals, as stored: a real in the audit row, a JSON
						// number in the metadata.
						want, err := strconv.ParseFloat(rounded, 64)
						if err != nil {
							t.Fatal(err)
						}
						if got.auditSim != float32(want) {
							t.Errorf("%s %s: audit similarity %v, want %s (four decimals)", scope, c.name, got.auditSim, rounded)
						}
						if meta, err := strconv.ParseFloat(got.metaSim, 64); err != nil || meta != want {
							t.Errorf("%s %s: metadata guard_similarity %q, want %s (four decimals)", scope, c.name, got.metaSim, rounded)
						}
					}
				}
			}
		})
	}
}

// gcBetween finds an anchor and a vector whose cosine c, as the guard
// computes it, lies between a threshold t of six decimals and t's real:
// t <= c < float32(t). Compared with the real (float8 >= float4) c misses t;
// compared with the threshold cast to numeric, the decimal t, it meets it.
// About one cosine in a hundred has such a t below it.
func gcBetween(t *testing.T, pool *pgxpool.Pool, rng *rand.Rand) (anchor, near []float32, thr float64) {
	t.Helper()
	ctx := context.Background()
	anchor = epVec(rng)
	for i := 0; i < 20000; i++ {
		w := epNear(rng, anchor, 0.93+0.04*rng.Float64())
		var c float64
		if err := pool.QueryRow(ctx, vfCosineSQL, pgvec.NewVector(anchor), pgvec.NewVector(w)).Scan(&c); err != nil {
			t.Fatal(err)
		}
		tv, err := strconv.ParseFloat(strconv.FormatFloat(math.Floor(c*1e6)/1e6, 'f', 6, 64), 64)
		if err != nil {
			t.Fatal(err)
		}
		if c-tv > 1e-12 && float64(float32(tv))-c > 1e-12 {
			return anchor, w, tv
		}
	}
	t.Fatal("no cosine between a threshold of six decimals and its real found")
	return nil, nil, 0
}

// TestGuardCheckAndItsTwinDecideAlikeAtTheThresholds: next to thresholds
// whose real lies above their decimal (0.92, 0.935, 0.98, 0.995, and 0.93452
// of five decimals) and below it (0.90, 0.95), a candidate at the threshold
// and one just below it, each the nearest of its own anchor — and one
// candidate between a threshold of six decimals and its real, which meets the
// threshold only when it is compared as numeric (gcBetween); each checked as
// the review threshold and as the duplicate threshold by the function, both
// forms, computed exactly (its index dropped inside the transaction), and by
// the exact twin, both forms. All four answer alike in every column, decide
// by the full cosine and return it rounded to four decimals; a block of zero
// norm stays clean, similarity 0, no match.
func TestGuardCheckAndItsTwinDecideAlikeAtTheThresholds(t *testing.T) {
	const model = "gc764-twin"
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(7643))
	set := blocktype.NewRegistry().Snapshot()
	cand := set.GuardCandidateTypes()

	type pair struct {
		thr        float64
		band       string
		anchor, id string
		raw        float64
		rounded    string
	}
	var pairs []pair
	above := map[bool]int{}
	asDecimal := func(thr float64) {
		t.Helper()
		var asNumeric string
		if err := pool.QueryRow(ctx, `SELECT $1::real::numeric::text`, thr).Scan(&asNumeric); err != nil {
			t.Fatal(err)
		}
		if asNumeric != strconv.FormatFloat(thr, 'f', -1, 64) {
			t.Fatalf("%v::real::numeric = %s, want the decimal", thr, asNumeric)
		}
	}
	for _, thr := range []float64{0.92, 0.935, 0.98, 0.995, 0.93452, 0.90, 0.95} {
		// The threshold compares as the decimal it was written as: a real
		// cast to numeric keeps six significant digits.
		asDecimal(thr)
		above[gcRealAbove(thr)]++
		bands := gcBands(thr)
		if thr == 0.93452 {
			// [t, t + 0.00003): rounds to 0.9345, below the threshold.
			bands[0].hi = thr + 0.000025
		}
		for _, b := range bands {
			v := epVec(rng)
			a := gcWrite(t, pool, "private", "knowledge", model, fmt.Sprintf("twin anchor %v %s", thr, b.name), v)
			id := gcWrite(t, pool, "private", "knowledge", model, fmt.Sprintf("twin %v %s", thr, b.name), vfNear(t, pool, rng, v, b.lo, b.hi))
			raw, rounded := gcStored(t, pool, a, id)
			if raw < b.lo || raw >= b.hi {
				t.Fatalf("fixture %v %s: cosine %v, want in [%v, %v)", thr, b.name, raw, b.lo, b.hi)
			}
			pairs = append(pairs, pair{thr, b.name, a, id, raw, rounded})
		}
	}
	{
		v, w, thr := gcBetween(t, pool, rng)
		asDecimal(thr)
		a := gcWrite(t, pool, "private", "knowledge", model, fmt.Sprintf("twin anchor %v between", thr), v)
		id := gcWrite(t, pool, "private", "knowledge", model, fmt.Sprintf("twin %v between", thr), w)
		raw, rounded := gcStored(t, pool, a, id)
		if raw < thr || raw >= float64(float32(thr)) {
			t.Fatalf("fixture between: cosine %v, want in [%v, %v)", raw, thr, float64(float32(thr)))
		}
		t.Logf("between: threshold %v, cosine %.12f, real %.12f", thr, raw, float64(float32(thr)))
		pairs = append(pairs, pair{thr, "between the threshold and its real", a, id, raw, rounded})
	}
	if above[true] == 0 || above[false] == 0 {
		t.Fatalf("fixture: %d thresholds whose real lies above the decimal, %d below; want both", above[true], above[false])
	}
	zero := gcWrite(t, pool, "private", "knowledge", model, "twin zero norm", epZeroNormForms[0].vec)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// ctx_guard_check computed exactly: without its index.
	if _, err := tx.Exec(ctx, `DROP INDEX idx_embedding_hnsw`); err != nil {
		t.Fatal(err)
	}
	sources := []struct {
		name   string
		source string
		more   []any
	}{
		{"function", `ctx_guard_check($1::uuid, $2::real, $3::real, $4::text[], $5::boolean)`, nil},
		{"exact", guard.GuardCheckSourceExactForTest, nil},
		{"function, model", `ctx_guard_check($1::uuid, $2::real, $3::real, $4::text[], $5::boolean, $6::text[])`, []any{[]string{model}}},
		{"exact, model", guard.GuardCheckSourceExactModelForTest, []any{[]string{model}}},
	}
	answers := func(id string, dup, rev float64) []epRow {
		out := make([]epRow, len(sources))
		for i, s := range sources {
			out[i] = epCheck(ctx, tx, s.source, id, dup, rev, cand, false, s.more...)
		}
		for i := 1; i < len(out); i++ {
			if out[i].String() != out[0].String() {
				t.Errorf("block %s thresholds %v/%v:\n %-15s %s\n %-15s %s", id[:8], dup, rev, sources[0].name, out[0], sources[i].name, out[i])
			}
		}
		return out
	}
	for _, p := range pairs {
		for _, role := range []struct {
			name           string
			dup, rev       float64
			above, belowIt string
		}{
			{"review", 1, p.thr, "needs_review", "clean"},
			{"duplicate", p.thr, p.thr - 0.05, "near_duplicate", "needs_review"},
		} {
			want := role.belowIt
			if p.raw >= p.thr {
				want = role.above
			}
			for i, a := range answers(p.id, role.dup, role.rev) {
				if a.err != "" || a.decision != want || a.sim != p.rounded || a.matched == nil || *a.matched != p.anchor {
					t.Errorf("%v %s (real above its decimal: %v), cosine %.7f, as the %s threshold, %s: %s; want %s, similarity %s, against its anchor",
						p.thr, p.band, gcRealAbove(p.thr), p.raw, role.name, sources[i].name, a, want, p.rounded)
				}
			}
		}
	}
	for i, a := range answers(zero, 0.98, 0.92) {
		if a.err != "" || a.decision != "clean" || a.sim != "0" || a.matched != nil {
			t.Errorf("zero norm, %s: %s; want clean, similarity 0, no match", sources[i].name, a)
		}
	}
}

// gcProc is the catalog row of one form of ctx_guard_check.
type gcProc struct {
	oid, owner, acl, args, result, body string
	defaults                            int
}

func gcProcs(t *testing.T, pool *pgxpool.Pool) []gcProc {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT p.oid::text, p.proowner::regrole::text, coalesce(p.proacl::text, ''),
		        pg_get_function_arguments(p.oid), pg_get_function_result(p.oid), md5(p.prosrc), p.pronargdefaults
		   FROM pg_proc p WHERE p.proname = 'ctx_guard_check' ORDER BY p.pronargs`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []gcProc
	for rows.Next() {
		var p gcProc
		if err := rows.Scan(&p.oid, &p.owner, &p.acl, &p.args, &p.result, &p.body, &p.defaults); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 {
		t.Fatalf("%d forms of ctx_guard_check, want 2", len(out))
	}
	return out
}

// TestMigration207ReplacesBothFormsInPlace: on a database at 206, a block n at
// a cosine in [0.935, 0.93505) to its anchor, checked with the live
// thresholds 0.995/0.935 through the index by both forms (five parameters,
// and six with its model) on one connection: clean, rounded below the
// threshold. Beside an open guard transaction on that connection that has
// run both calls and holds a block row as a verdict does, the migration
// finishes within its lock_timeout; the next transaction on that connection
// runs the same prepared calls and gets needs_review, the similarity still
// rounded to four decimals. Both forms keep their oid, owner, privileges,
// arguments, result and default; their bodies change.
func TestMigration207ReplacesBothFormsInPlace(t *testing.T) {
	pool := testdb.SetupTestDBUpTo(t, migrationGuardUnrounded-1)
	testdb.StoreColumns(t, pool)
	ctx := context.Background()
	set := blocktype.NewRegistry().Snapshot()
	rng := rand.New(rand.NewSource(2071))
	const (
		model    = "m207-model"
		dup, rev = 0.995, 0.935
	)
	epTenant(t, pool, "m207", "m207")
	v := epVec(rng)
	a := gcWrite(t, pool, "m207", "knowledge", model, "m207-a", v)
	n := gcWrite(t, pool, "m207", "knowledge", model, "m207-n", vfNear(t, pool, rng, v, rev+0.000005, rev+0.000045))
	raw, rounded := gcStored(t, pool, a, n)
	if raw < rev || raw >= rev+0.00005 || rounded != "0.9350" {
		t.Fatalf("fixture: cosine %v (rounded %s), want in [0.935, 0.93505)", raw, rounded)
	}
	before := gcProcs(t, pool)

	own := epOwnPool(t, pool, nil)
	conn, err := own.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	cand := set.GuardCandidateTypes()
	check := func(t *testing.T, when, want string) {
		t.Helper()
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		for _, labels := range [][]string{nil, {model}} {
			r, err := guard.CheckBlockOfForTest(ctx, tx, n, dup, rev, cand, false, false, labels)
			if err != nil {
				t.Fatalf("check %s, labels %v: %v", when, labels, err)
			}
			if r.Decision != want || r.Similarity != 0.935 || r.MatchedID == nil || *r.MatchedID != a {
				t.Errorf("%s, labels %v: %s at %v against %v, want %s at 0.935 against the anchor", when, labels, r.Decision, r.Similarity, r.MatchedID, want)
			}
		}
	}
	check(t, "on 206", "clean")

	// The guard transaction before the migration, left open with a block
	// row held.
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, labels := range [][]string{nil, {model}} {
		if _, err := guard.CheckBlockOfForTest(ctx, tx, n, dup, rev, cand, false, false, labels); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE context_blocks SET guard_status = 'clean' WHERE id = $1`, n); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = store.RunMigrationsUpTo(ctx, pool, migrationGuardUnrounded)
	took := time.Since(start)
	if err != nil {
		t.Fatalf("migration %d next to an open guard transaction: %v (after %s)", migrationGuardUnrounded, err, took)
	}
	t.Logf("migration %d next to an open guard transaction: %s", migrationGuardUnrounded, took)
	if took > 2*time.Second {
		t.Errorf("migration %d took %s next to an open guard transaction, want no wait", migrationGuardUnrounded, took)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	check(t, "after the migration, same connection and prepared calls", "needs_review")

	after := gcProcs(t, pool)
	for i := range before {
		b, a := before[i], after[i]
		if b.oid != a.oid || b.owner != a.owner || b.acl != a.acl || b.args != a.args || b.result != a.result || b.defaults != a.defaults {
			t.Errorf("form %d changed beyond its body:\n before %+v\n after  %+v", i, b, a)
		}
		if b.body == a.body {
			t.Errorf("form %d (%s): body unchanged by migration %d", i, a.args, migrationGuardUnrounded)
		}
	}
}

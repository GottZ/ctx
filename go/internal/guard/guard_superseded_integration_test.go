//go:build integration

// Migration 201: a block another block supersedes is no candidate of the
// duplicate guard. C says port 8080, D replaces C with 9090, N says 8080
// again: before 201 the guard archived N against C (its twin, similarity 1),
// and the only live statement left was D's; at a lower similarity it flagged
// N for nothing but C. Superseded means the pointer superseded_by is set, or
// a supersedes link points at the block at raw confidence 0.7 or more, or
// pinned, from a live block of its scope — what the query hides it for
// (dream.SupersedesMap, filterSuperseded) — also where the weighted
// confidence leaves the pointer unset. A block the checked block supersedes
// itself stays its candidate (issue #197: the pair is recorded clean) —
// through a pinned link also when another block supersedes it as well.
//
// Pinned here, on both routes of the batch (ctx_guard_check through its HNSW
// index, and the exact check of a small circle) and statement by statement
// (the function with and without its index, the exact statement):
//
//   - TestGuardSupersededRoutesAnswerAlike: the cases above, the live
//     duplicate behind a superseded twin, a weak guess (no supersede), an
//     archived superseder, flag mode, the LLM verdict's batch, the own
//     predecessor — alone, superseded by another block's guess as well,
//     with the pointer on another superseder — and the edge of that
//     exception (an unpinned own guess keeps no predecessor another block
//     supersedes);
//   - TestGuardSupersededCrowd: a live duplicate behind more superseded
//     blocks than the search window holds is found through the index.
//
// The archive's claim against a neighbour superseded after the check is
// pinned in guard_superseded_claim_integration_test.go.
//
// Every block goes through store.UpsertBlock / UpsertBlockSupersedes and
// store.StoreEmbedding, every guess through dream.WriteLinks, every confirm
// through store.DreamLinkResolve, every verdict through guard.RunGuardBatch.
//
//	go test -tags=integration -p 1 ./internal/guard/ -run 'TestGuardSuperseded|TestGuardSupersedeAfter' -count=1 -v
package guard_test

import (
	"context"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// sp201Fixture is one database with a scope of its own tenant and the
// booted block-type registry; roles names the blocks in the answers.
type sp201Fixture struct {
	t     *testing.T
	pool  *pgxpool.Pool
	dsn   string
	set   *blocktype.Set
	scope string
	roles map[string]string
	rng   *rand.Rand
}

func newSP201Fixture(t *testing.T, scope string, seed int64) *sp201Fixture {
	t.Helper()
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	f := &sp201Fixture{t: t, pool: pool, dsn: dsn, set: stateLockSet(t, pool), scope: scope,
		roles: map[string]string{}, rng: rand.New(rand.NewSource(seed))}
	// A second scope of the same tenant: the candidate circle spans both.
	epTenant(t, pool, scope, scope, scope+"-b")
	return f
}

// sp201Title is the title of the block of a role: one stem for all, so a
// guess passes dream's title-similarity gate for supersedes (pg_trgm ≥ 0.25).
func sp201Title(role string) string { return "sp201 note on the service port " + role }

// write stores a block of type typ for role, and its vector.
func (f *sp201Fixture) write(role, typ string, vec []float32) string {
	f.t.Helper()
	id := epWrite(f.t, f.pool, f.scope, typ, sp201Title(role), vec)
	f.roles[id] = role
	return id
}

// declare stores a block titled role that declares it supersedes target,
// and its vector.
func (f *sp201Fixture) declare(pool *pgxpool.Pool, role, typ, target string, vec []float32) (string, error) {
	ctx := context.Background()
	b, err := store.UpsertBlockSupersedes(ctx, pool, "ep381", sp201Title(role), "body of "+role, nil, nil, f.scope, true,
		store.SensitivityWrite{}, typ, store.SupersedesDeclaration{TargetID: target, APIKeyID: "sp201", Types: f.set})
	if err != nil {
		return "", err
	}
	f.roles[b.ID] = role
	if vec != nil {
		if err := store.StoreEmbedding(ctx, f.pool, b.ID, "ep381-model", vec); err != nil {
			return "", err
		}
	}
	return b.ID, nil
}

func (f *sp201Fixture) mustDeclare(role, typ, target string, vec []float32) string {
	f.t.Helper()
	id, err := f.declare(f.pool, role, typ, target, vec)
	if err != nil {
		f.t.Fatalf("declare %s: %v", role, err)
	}
	return id
}

// guess writes dream's supersedes guess src → target at raw confidence raw
// from a source of quality q (weighted = raw × q × the target's quality 1).
func (f *sp201Fixture) guess(pool *pgxpool.Pool, src, target string, raw, q float64) error {
	n, err := dream.WriteLinks(context.Background(), pool, f.set, src, f.scope, q,
		[]dream.Link{{TargetID: target, Relationship: "supersedes", Confidence: raw}})
	if err == nil && n != 1 {
		err = fmt.Errorf("wrote %d links, want 1", n)
	}
	return err
}

func (f *sp201Fixture) mustGuess(src, target string, raw, q float64) {
	f.t.Helper()
	if err := f.guess(f.pool, src, target, raw, q); err != nil {
		f.t.Fatalf("guess: %v", err)
	}
}

func (f *sp201Fixture) confirm(pool *pgxpool.Pool, src, target string) error {
	r, err := store.DreamLinkResolve(context.Background(), pool, src, target, "supersedes", "confirm", "", []string{f.scope})
	if err == nil && (r == nil || !r.Pinned) {
		err = fmt.Errorf("confirm answered %+v", r)
	}
	return err
}

// pointer reads a block's superseded_by and lifecycle.
func (f *sp201Fixture) pointer(id string) (string, string) {
	f.t.Helper()
	var p, life string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT COALESCE(superseded_by::text, ''), lifecycle_state FROM context_blocks WHERE id = $1::uuid`, id).Scan(&p, &life); err != nil {
		f.t.Fatal(err)
	}
	return p, life
}

// run checks the pending blocks through one fresh connection and returns
// how many it processed and how many took the exact route.
func (f *sp201Fixture) run(search guard.Search) (processed, exact int) {
	f.t.Helper()
	p, n := epRun(f.t, epOwnPool(f.t, f.pool, nil), f.set, 50, search)
	return n, p.exactChecks
}

// sp201Want is the verdict every route must leave on the checked block: the
// audit row's decision and match (by role), the block's guard_status and
// archive flag.
type sp201Want struct {
	decision, match, status string
	archived                bool
}

func (w sp201Want) String() string {
	return fmt.Sprintf("%s vs %q, status %s, archived %v", w.decision, w.match, w.status, w.archived)
}

// sp201Case builds its blocks on a fixture and returns the checked block,
// written last and the only one pending.
type sp201Case struct {
	name  string
	typ   string // the type of every block of the case
	llm   bool   // the batch of guard.verdict = llm
	pair  bool   // the match is the other end of a pinned supersedes link (issue #197)
	build func(f *sp201Fixture, typ string) string
	want  sp201Want
}

func sp201Cases() []sp201Case {
	far := func(f *sp201Fixture) []float32 { return epVec(f.rng) }
	clean := func(match string) sp201Want { return sp201Want{"clean", match, "clean", false} }
	archived := func(match string) sp201Want { return sp201Want{"near_duplicate", match, "archived_dup", true} }
	twin := func(f *sp201Fixture, typ string, supersede func(c string) string) string {
		v := epVec(f.rng)
		c := f.write("C", typ, v)
		f.run(guard.SearchDefaultForTest)
		supersede(c)
		f.run(guard.SearchDefaultForTest)
		return f.write("N", typ, v)
	}
	declared := func(f *sp201Fixture, typ string) string {
		return twin(f, typ, func(c string) string { return f.mustDeclare("D", typ, c, far(f)) })
	}
	return []sp201Case{
		{
			name: "declared twin", typ: "knowledge", build: declared,
			want: clean("D"),
		},
		{
			name: "live duplicate behind a declared twin", typ: "knowledge",
			build: func(f *sp201Fixture, typ string) string {
				v := epVec(f.rng)
				c := f.write("C", typ, v)
				f.run(guard.SearchDefaultForTest)
				f.mustDeclare("D", typ, c, far(f))
				f.run(guard.SearchDefaultForTest)
				f.write("V", typ, epNear(f.rng, v, 0.99))
				f.run(guard.SearchDefaultForTest)
				return f.write("N", typ, v)
			},
			want: archived("V"),
		},
		{
			name: "declared twin at review distance", typ: "knowledge",
			build: func(f *sp201Fixture, typ string) string {
				v := epVec(f.rng)
				c := f.write("C", typ, v)
				f.run(guard.SearchDefaultForTest)
				f.mustDeclare("D", typ, c, far(f))
				f.run(guard.SearchDefaultForTest)
				return f.write("N", typ, epNear(f.rng, v, 0.95))
			},
			want: clean("D"),
		},
		{
			name: "guess at raw 0.9 below the weighted snapshot confidence", typ: "knowledge",
			build: func(f *sp201Fixture, typ string) string {
				return twin(f, typ, func(c string) string {
					d := f.write("D", typ, far(f))
					f.mustGuess(d, c, 0.9, 0.75)
					if p, _ := f.pointer(c); p != "" {
						f.t.Fatalf("fixture: the guess at weighted 0.675 set the pointer %s", p)
					}
					return d
				})
			},
			want: clean("D"),
		},
		{
			name: "weak guess an operator confirmed", typ: "knowledge",
			build: func(f *sp201Fixture, typ string) string {
				return twin(f, typ, func(c string) string {
					d := f.write("D", typ, far(f))
					f.mustGuess(d, c, 0.5, 1)
					if err := f.confirm(f.pool, d, c); err != nil {
						f.t.Fatalf("confirm: %v", err)
					}
					if p, _ := f.pointer(c); p != "" {
						f.t.Fatalf("fixture: the confirmed weak guess set the pointer %s", p)
					}
					return d
				})
			},
			want: clean("D"),
		},
		{
			// The boundary: an unconfirmed guess below raw 0.7 hides nothing on
			// the query side, so C stays a candidate.
			name: "weak guess, not confirmed", typ: "knowledge",
			build: func(f *sp201Fixture, typ string) string {
				return twin(f, typ, func(c string) string {
					d := f.write("D", typ, far(f))
					f.mustGuess(d, c, 0.5, 1)
					return d
				})
			},
			want: archived("C"),
		},
		{
			// The boundary: an archived superseder supersedes nothing; its
			// pinned link stays, the pointer is gone.
			name: "superseder archived", typ: "knowledge",
			build: func(f *sp201Fixture, typ string) string {
				return twin(f, typ, func(c string) string {
					d := f.mustDeclare("D", typ, c, far(f))
					if _, err := store.DeleteBlock(context.Background(), f.pool, d, []string{f.scope}); err != nil {
						f.t.Fatalf("archive D: %v", err)
					}
					if p, life := f.pointer(c); p != "" || life != "knowledge" {
						f.t.Fatalf("fixture: C after its superseder was archived: pointer %q, %s", p, life)
					}
					return d
				})
			},
			want: archived("C"),
		},
		{
			name: "declared twin, issue in flag mode", typ: "issue", build: declared,
			want: clean("D"),
		},
		{
			name: "declared twin, batch of the LLM verdict", typ: "knowledge", llm: true, build: declared,
			want: clean("D"),
		},
		{
			// The own predecessor stays a candidate: the pinned pair is
			// recorded clean (issue #197), as before migration 201.
			name: "the checked block's own predecessor", typ: "knowledge", pair: true,
			build: func(f *sp201Fixture, typ string) string {
				v := epVec(f.rng)
				c := f.write("C", typ, v)
				f.run(guard.SearchDefaultForTest)
				return f.mustDeclare("N", typ, c, epNear(f.rng, v, 0.995))
			},
			want: clean("C"),
		},
		{
			// The own predecessor another block supersedes as well: D's guess
			// at raw 0.9 hides C on the query side and does not refuse N's
			// declaration (only a settled superseder does), which moves the
			// pointer to N. The pinned link N → C keeps C N's candidate, and
			// the pair is recorded clean — not N archived against the live
			// duplicate V behind C.
			name: "own predecessor another block's guess supersedes as well", typ: "knowledge", pair: true,
			build: func(f *sp201Fixture, typ string) string {
				v := epVec(f.rng)
				c := f.write("C", typ, v)
				f.run(guard.SearchDefaultForTest)
				d := f.write("D", typ, far(f))
				f.mustGuess(d, c, 0.9, 0.75)
				f.run(guard.SearchDefaultForTest)
				f.write("V", typ, epNear(f.rng, v, 0.99))
				f.run(guard.SearchDefaultForTest)
				n := f.mustDeclare("N", typ, c, v)
				if p, _ := f.pointer(c); p != n {
					f.t.Fatalf("fixture: C's pointer %q after N's declaration, want N", p)
				}
				return n
			},
			want: clean("C"),
		},
		{
			// The pointer stays with the first superseder (the reconcile's
			// stay arm): D's guess at weighted 0.9 set it, N's guess confirmed
			// later leaves it on D. The pinned link N → C keeps C N's
			// candidate all the same.
			name: "own predecessor whose pointer names another superseder", typ: "knowledge", pair: true,
			build: func(f *sp201Fixture, typ string) string {
				v := epVec(f.rng)
				c := f.write("C", typ, v)
				f.run(guard.SearchDefaultForTest)
				d := f.write("D", typ, far(f))
				f.mustGuess(d, c, 0.9, 1)
				f.run(guard.SearchDefaultForTest)
				f.write("V", typ, epNear(f.rng, v, 0.99))
				f.run(guard.SearchDefaultForTest)
				n := f.write("N", typ, v)
				f.mustGuess(n, c, 0.9, 1)
				if err := f.confirm(f.pool, n, c); err != nil {
					f.t.Fatalf("confirm: %v", err)
				}
				if p, _ := f.pointer(c); p != d {
					f.t.Fatalf("fixture: C's pointer %q after N's confirmed guess, want D", p)
				}
				return n
			},
			want: clean("C"),
		},
		{
			// The boundary of the exception: an unpinned guess N → C is no
			// pair the guard records clean, even where it carries C's pointer.
			// C, which D supersedes as well, stays out, and N is checked
			// against the live duplicate behind it — taking C would answer N
			// near_duplicate against a block another block supersedes.
			name: "own unpinned guess, another block's guess supersedes as well", typ: "knowledge",
			build: func(f *sp201Fixture, typ string) string {
				v := epVec(f.rng)
				c := f.write("C", typ, v)
				f.run(guard.SearchDefaultForTest)
				d := f.write("D", typ, far(f))
				f.mustGuess(d, c, 0.9, 0.75)
				f.run(guard.SearchDefaultForTest)
				f.write("V", typ, epNear(f.rng, v, 0.99))
				f.run(guard.SearchDefaultForTest)
				n := f.write("N", typ, v)
				f.mustGuess(n, c, 0.9, 1)
				if p, _ := f.pointer(c); p != n {
					f.t.Fatalf("fixture: C's pointer %q after N's guess at weighted 0.9, want N", p)
				}
				return n
			},
			want: archived("V"),
		},
	}
}

// sp201Statements answers the check of id on the three statement routes in
// one rolled-back transaction, as p396Statements does.
func (f *sp201Fixture) statements(id, typ string, llm bool) map[string]string {
	f.t.Helper()
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT set_config('hnsw.ef_search', '800', true), set_config('jit', 'off', true)`); err != nil {
		f.t.Fatal(err)
	}
	dup, rev := f.set.GuardThresholds(typ)
	if llm {
		dup = 2 // verdictNoArchive: the batch of guard.verdict = llm
	}
	run := func(exact bool) string {
		r, err := guard.CheckBlockForTest(ctx, tx, id, dup, rev, f.set.GuardCandidateTypes(), f.set.GuardSameScopeOnly(typ), exact)
		if err != nil {
			f.t.Fatalf("check (exact %v): %v", exact, err)
		}
		m := ""
		if r.MatchedID != nil {
			m = f.roles[*r.MatchedID]
		}
		return fmt.Sprintf("%s vs %q pair=%v", r.Decision, m, r.SupersedesPair)
	}
	out := map[string]string{"index": run(false), "exact": run(true)}
	if _, err := tx.Exec(ctx, `DROP INDEX idx_embedding_hnsw`); err != nil {
		f.t.Fatal(err)
	}
	out["function without index"] = run(false)
	return out
}

// verdict reads the guard's audit row of id (the one row with the thresholds
// in its metadata — a block that guessed a supersede carries dream's rows as
// well) and the block's guard_status and archive flag.
func (f *sp201Fixture) verdict(id string) sp201Want {
	f.t.Helper()
	var (
		v    sp201Want
		m    string
		rows int
	)
	if err := f.pool.QueryRow(context.Background(),
		`SELECT coalesce(max(wl.decision), ''), coalesce(max(wl.matched_block_id::text), ''), count(wl.*)::int,
		        coalesce(cb.guard_status, ''), cb.is_archived
		   FROM context_blocks cb
		   LEFT JOIN context_write_log wl ON wl.block_id = cb.id AND wl.metadata ? 'threshold_duplicate'
		  WHERE cb.id = $1::uuid
		  GROUP BY cb.id`, id).Scan(&v.decision, &m, &rows, &v.status, &v.archived); err != nil {
		f.t.Fatalf("verdict of %s: %v", id, err)
	}
	if rows != 1 {
		f.t.Fatalf("verdict of %s: %d audit rows of the guard, want 1", f.roles[id], rows)
	}
	v.match = f.roles[m]
	return v
}

// TestGuardSupersededRoutesAnswerAlike: per case, on a database of its own
// for each batch route, every statement route and the batch give the case's
// answer.
func TestGuardSupersededRoutesAnswerAlike(t *testing.T) {
	for ci, c := range sp201Cases() {
		t.Run(c.name, func(t *testing.T) {
			// The statements answer the decision; flag mode and the verdict's
			// batch change only what the batch persists.
			wantStmt := fmt.Sprintf("%s vs %q pair=%v", c.want.decision, c.want.match, c.pair)
			for _, route := range []struct {
				name   string
				search guard.Search
			}{{"index", guard.SearchIndexForTest}, {"exact", guard.SearchDefaultForTest}} {
				f := newSP201Fixture(t, "sp201-"+route.name, int64(2010+ci))
				n := c.build(f, c.typ)
				for r, got := range f.statements(n, c.typ, c.llm) {
					if got != wantStmt {
						t.Errorf("%s fixture, statement route %s: got %s, want %s", route.name, r, got, wantStmt)
					}
				}
				search := route.search
				search.LLMVerdict = c.llm
				processed, exact := f.run(search)
				if processed != 1 {
					t.Fatalf("%s: the batch over the checked block processed %d, want 1", route.name, processed)
				}
				if (route.name == "exact") != (exact == 1) {
					t.Fatalf("%s: %d exact checks", route.name, exact)
				}
				if got := f.verdict(n); got != c.want {
					t.Errorf("%s batch route: %s, want %s", route.name, got, c.want)
				}
			}
		})
	}
}

// TestGuardSupersededCrowd: k superseded blocks lie closer to N than its live
// duplicate V — more than the HNSW search window holds at ef_search 40, half
// of them superseded by a declaration (the pointer), half by a guess below
// the weighted snapshot confidence (the link only). Through the index at
// ef_search 40 and 800, and exactly, N is answered near_duplicate against V,
// and the batch through the index archives it against V.
func TestGuardSupersededCrowd(t *testing.T) {
	const k = 240
	ctx := context.Background()
	f := newSP201Fixture(t, "sp201-crowd", 2019)
	v := epVec(f.rng)
	crowd := make([]string, k)
	for i := range crowd {
		crowd[i] = f.write(fmt.Sprintf("C%03d", i), "knowledge", epNear(f.rng, v, 0.997))
	}
	for i, c := range crowd {
		if i%2 == 0 {
			f.mustDeclare(fmt.Sprintf("D%03d", i), "knowledge", c, epVec(f.rng))
			continue
		}
		d := f.write(fmt.Sprintf("D%03d", i), "knowledge", epVec(f.rng))
		f.mustGuess(d, c, 0.9, 0.75)
	}
	drain := func() {
		for i := 0; ; i++ {
			if n, _ := f.run(guard.SearchDefaultForTest); n == 0 {
				return
			}
			if i > 40 {
				t.Fatal("the fixture's blocks never left the queue")
			}
		}
	}
	// The crowd leaves the queue before V is written. A crowd block with a
	// link only stays knowledge and pending; checked with V already embedded,
	// it was archived during the drain (all 120 of them before issue #648,
	// point 3), and the probe below passed over it as archived.
	// V, checked after the crowd, finds every crowd block superseded and the
	// superseders far away: clean.
	drain()
	f.write("V", "knowledge", epNear(f.rng, v, 0.985))
	drain()
	// Before N is written: every crowd block is live and superseded, half by
	// the pointer, half by a link alone that hides it (store.SupersededSQL),
	// so the probe passes over it as superseded, not as archived (issue #648,
	// point 3).
	var archived, pointers, links int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE cb.is_archived)::int,
		       count(*) FILTER (WHERE NOT cb.is_archived AND cb.superseded_by IS NOT NULL)::int,
		       count(*) FILTER (WHERE NOT cb.is_archived AND cb.superseded_by IS NULL AND `+store.SupersededSQL("cb")+`)::int
		  FROM context_blocks cb WHERE cb.id = ANY($1::uuid[])`, crowd).Scan(&archived, &pointers, &links); err != nil {
		t.Fatal(err)
	}
	if archived != 0 || pointers != k/2 || links != k/2 {
		t.Fatalf("fixture: %d crowd blocks archived, %d live with a pointer, %d live with a hiding link only; want 0, %d, %d",
			archived, pointers, links, k/2, k/2)
	}
	n := f.write("N", "knowledge", v)

	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// A probe that fails ends the test before the rollback below; the
	// connection must not stay held, or the database's cleanup waits for it.
	defer tx.Rollback(ctx) //nolint:errcheck
	dup, rev := f.set.GuardThresholds("knowledge")
	for _, route := range []struct {
		name  string
		ef    string
		exact bool
	}{{"index, ef_search 40", "40", false}, {"index, ef_search 800", "800", false}, {"exact", "800", true}} {
		if _, err := tx.Exec(ctx, `SELECT set_config('hnsw.ef_search', $1, true)`, route.ef); err != nil {
			t.Fatal(err)
		}
		var h0, h1 int64
		if err := tx.QueryRow(ctx, epHNSWBlocksSQL).Scan(&h0); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		r, err := guard.CheckBlockForTest(ctx, tx, n, dup, rev, f.set.GuardCandidateTypes(), false, route.exact)
		took := time.Since(start)
		if err != nil {
			t.Fatalf("%s: %v", route.name, err)
		}
		if err := tx.QueryRow(ctx, epHNSWBlocksSQL).Scan(&h1); err != nil {
			t.Fatal(err)
		}
		m := ""
		if r.MatchedID != nil {
			m = f.roles[*r.MatchedID]
		}
		t.Logf("%s: %s vs %s (%.4f), %d HNSW blocks, %s", route.name, r.Decision, m, r.Similarity, h1-h0, took)
		if r.Decision != "near_duplicate" || m != "V" {
			t.Errorf("%s: %s vs %q, want near_duplicate vs V behind %d superseded blocks", route.name, r.Decision, m, k)
		}
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	processed, exact := f.run(guard.Search{EfSearch: guard.EfSearchMin, ExactMaxCandidates: 0})
	if processed != 1 || exact != 0 {
		t.Fatalf("batch: processed %d, %d exact, want 1 through the index", processed, exact)
	}
	if got, want := f.verdict(n), (sp201Want{"near_duplicate", "V", "archived_dup", true}); got != want {
		t.Errorf("batch at ef_search %d: %s, want %s", guard.EfSearchMin, got, want)
	}
}

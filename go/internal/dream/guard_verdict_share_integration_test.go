//go:build integration

package dream

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/testdb"
)

// The share a verdict pick holds for deferred blocks (a quarter, verdict_db.go;
// follow-up of #645): in one order, fewest tries first, every fresh block went
// before every deferred one, and under a steady inflow of fresh blocks a
// deferred block whose pause had ended was never picked again.
//
//	go test -tags=integration ./internal/dream/ -run TestGuardVerdictShare -count=1 -v

// gvShareID is the id of the i-th block of group g (one hex digit).
func gvShareID(g string, i int) string {
	return fmt.Sprintf("019f0000-0000-7000-8000-00000%s%06d", g, i)
}

// gvShareFlagged writes n waiting blocks of group g, flagged one second apart
// from at on, as the guard batch leaves a block under guard.verdict=llm. tries
// > 0 makes them deferred blocks whose pause ended a minute ago — attempts
// and waits together make the tries, so half of an odd count are waits;
// pausedFor > 0 puts the end of the pause that far ahead instead.
func gvShareFlagged(t *testing.T, pool *pgxpool.Pool, g string, n int, at time.Time, tries int, pausedFor time.Duration) []string {
	t.Helper()
	ctx := context.Background()
	ids := make([]string, n)
	for i := range ids {
		ids[i] = gvShareID(g, i)
		gvInsert(t, pool, ids[i], "private", fmt.Sprintf("Lauf %s %03d", g, i), fmt.Sprintf("Protokoll %s, Lauf %d.", g, i), gvVec(0), at.Add(time.Duration(i)*time.Second))
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET guard_status = 'needs_review',
			metadata = jsonb_build_object('guard_status', 'needs_review', 'guard_checked_at', to_char($2::timestamptz AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'))
			WHERE id = $1::uuid`, ids[i], at.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
		if tries == 0 {
			continue
		}
		retry := -time.Minute
		if pausedFor > 0 {
			retry = pausedFor
		}
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata || jsonb_build_object(
				'guard_verdict_attempts', $2::int, 'guard_verdict_waits', $3::int, 'guard_verdict_deferred', 'backend',
				'guard_verdict_retry_at', to_char((now() + $4::interval) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'))
			WHERE id = $1::uuid`, ids[i], tries-tries/2, tries/2, retry.String()); err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

// TestGuardVerdictShare_SteadyInflowLeavesTheDeferredItsTurn: N was deferred
// once (the model was down) and its pause has ended. Before every pass a
// batch of fresh blocks is flagged. The pass must judge N in the first of
// them — in one order by tries it never did, however many passes ran — and
// still judge fresh blocks with the rest of its batch.
func TestGuardVerdictShare_SteadyInflowLeavesTheDeferredItsTurn(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	gvSeed(t, pool)
	gvSeam(t, nil) // the model is down
	gvRun(t, pool)
	if w := gvR2Waiting(t, pool, gvNew); w.attempts != 1 || w.retry == "" {
		t.Fatalf("setup: wait %+v, want N deferred once and paused", w)
	}
	gvR2Due(t, pool, gvNew)
	gvR2Seam(t, func(int, string) (*llm.ChatResponse, error) { return gvLetter("F"), nil })
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	for round := 0; round < 4; round++ {
		// A batch of fresh blocks (gvRun's batch is 10), every round.
		gvShareFlagged(t, pool, fmt.Sprintf("%x", 10+round), 10, t0.Add(time.Duration(round)*time.Hour), 0, 0)
		st := gvRun(t, pool)
		if st.Picked != 10 {
			t.Fatalf("round %d: the pass took %d blocks, want its batch of 10 (%+v)", round, st.Picked, st)
		}
		if n := gvRead(t, pool, gvNew); n.status != "clean" {
			t.Fatalf("round %d: the deferred block still waits (%+v, %+v) while every pass takes a batch of fresh blocks", round, n, gvR2Waiting(t, pool, gvNew))
		}
		var waiting int
		if err := pool.QueryRow(context.Background(), `SELECT count(*)::int FROM context_blocks WHERE guard_status = 'needs_review' AND NOT is_archived
			AND NOT (COALESCE(metadata, '{}'::jsonb) ? 'guard_resolution')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		// Round 0 gave one of its ten places to N; from then on the inflow
		// equals the batch, so the one block left over is all that waits.
		if waiting != 1 {
			t.Fatalf("round %d: %d blocks wait after the pass, want 1 (the fresh block N's place cost in round 0)", round, waiting)
		}
	}
}

// TestGuardVerdictShare_ThePick: the share binds only while both groups
// compete, a paused block is in neither, a block that keeps being deferred
// never heads the pick, and the pick of a pass bound to a serving model holds
// the same share.
func TestGuardVerdictShare_ThePick(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	for _, bound := range []bool{false, true} {
		t.Run(fmt.Sprintf("bound to a serving model=%v", bound), func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			// Deferred blocks flagged long before the fresh ones: by flag
			// time alone they would all come first.
			few := gvShareFlagged(t, pool, "d", 3, t0.Add(-48*time.Hour), 1, 0)
			many := gvShareFlagged(t, pool, "e", 3, t0.Add(-72*time.Hour), 5, 0)
			paused := gvShareFlagged(t, pool, "f", 2, t0.Add(-96*time.Hour), 1, time.Hour)
			fresh := gvShareFlagged(t, pool, "a", 12, t0, 0, 0)
			set := blocktype.NewRegistry().Snapshot()
			if bound {
				gvServe(t, pool, "share-model", nil)
				// One block of each group keeps a vector of another model:
				// it is stale for the bound pass and in no pick.
				other := []string{fresh[0], few[0]}
				if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embed_model = 'another-model' WHERE id = ANY($1::uuid[])`, other); err != nil {
					t.Fatal(err)
				}
				fresh, few = fresh[1:], few[1:]
				var err error
				if set, err = guard.BindServing(ctx, pool, set); err != nil {
					t.Fatal(err)
				}
			}
			deferred := append(slices.Clone(few), many...) // fewest tries first, then oldest flag
			pick := func(limit int) []string {
				t.Helper()
				ids, err := guard.PickVerdictPending(ctx, pool, []string{"private"}, set, limit)
				if err != nil {
					t.Fatal(err)
				}
				for _, id := range ids {
					if slices.Contains(paused, id) {
						t.Fatalf("pick of %d holds %s, a block inside its pause", limit, id)
					}
				}
				return ids
			}
			want := func(limit, nFresh, nDeferred int) {
				t.Helper()
				exp := append(slices.Clone(fresh[:nFresh]), deferred[:nDeferred]...)
				if got := pick(limit); !slices.Equal(got, exp) {
					t.Errorf("pick of %d = %v\nwant %d fresh, then %d deferred: %v", limit, got, nFresh, nDeferred, exp)
				}
			}
			// Both groups compete: a quarter for the deferred, at least one
			// from a pick of two on, the fresh first.
			want(8, 6, 2)
			want(4, 3, 1)
			want(2, 1, 1)
			want(1, 1, 0)
			// More places than fresh blocks: the deferred fill up, past
			// their share.
			want(len(fresh)+4, len(fresh), 4)
			want(100, len(fresh), len(deferred))

			// Fewer deferred blocks than their share: the fresh fill up.
			if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata || '{"guard_resolution":"keep"}' WHERE id = ANY($1::uuid[])`, deferred[1:]); err != nil {
				t.Fatal(err)
			}
			deferred = deferred[:1]
			want(8, 7, 1)
			// No fresh block waits: the deferred have the pick.
			if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata || '{"guard_resolution":"keep"}' WHERE id = ANY($1::uuid[])`, fresh); err != nil {
				t.Fatal(err)
			}
			fresh = nil
			want(8, 0, 1)
		})
	}
}

// TestGuardVerdictShare_TiedBlocksArePickedInOneOrder: the flag time is cut to
// the second and a batch store gives its blocks one created_at, so blocks tie
// in both groups. Each order ends at the id: the pick of unchanged data is
// the same on every call — it changed with the statement's plan, from the
// sixth call on — and takes the tied blocks by id.
func TestGuardVerdictShare_TiedBlocksArePickedInOneOrder(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	fresh := gvShareFlagged(t, pool, "a", 40, t0, 0, 0)
	deferred := gvShareFlagged(t, pool, "d", 40, t0, 1, 0)
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET created_at = $2, updated_at = $2,
		metadata = metadata || jsonb_build_object('guard_checked_at', to_char($2::timestamptz AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
			'guard_verdict_retry_at', CASE WHEN metadata ? 'guard_verdict_retry_at' THEN to_jsonb('2026-12-01T00:00:00Z'::text) END)
		WHERE id = ANY($1::uuid[])`, append(slices.Clone(fresh), deferred...), t0); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata - 'guard_verdict_retry_at' WHERE metadata->'guard_verdict_retry_at' = 'null'::jsonb`); err != nil {
		t.Fatal(err)
	}
	// gvShareFlagged writes its ids in ascending order.
	want := append(slices.Clone(fresh[:6]), deferred[:2]...)
	set := blocktype.NewRegistry().Snapshot()
	for call := 1; call <= 20; call++ {
		got, err := guard.PickVerdictPending(ctx, pool, []string{"private"}, set, 8)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("call %d: pick of 8 among tied blocks = %v\nwant the lowest ids of each group: %v", call, got, want)
		}
	}
}

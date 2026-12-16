//go:build integration

package dream

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// Round 3 of the review of #635 (C1–C6): each test drives the verdict pass
// on the production path and fails on the state the review found.
//
//	go test -tags=integration ./internal/dream/ -run TestGuardVerdictR3 -count=1 -v

// TestGuardVerdictR3_C1_NeverArchivedAgainstASupersededBlock: C says port
// 8080, D (declared by a writer) replaces C with 9090, and N, written later,
// says 8080 again. The model calls N and C the same — true for the text — but
// N is a return to the earlier state and the only current statement of it:
// N must stand. A superseded block is no candidate of the verdict; one
// superseded while the model is asked bars the archive at the write.
func TestGuardVerdictR3_C1_NeverArchivedAgainstASupersededBlock(t *testing.T) {
	for _, during := range []bool{false, true} {
		t.Run(fmt.Sprintf("superseded during the call=%v", during), func(t *testing.T) {
			pool := testdb.SetupTestDB(t)
			ctx := context.Background()
			set := blocktype.NewRegistry().Snapshot()
			t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
			gvInsert(t, pool, gvOld, "private", "Port des Dienstes", "Der Dienst lauscht auf Port 8080.", gvVec(0), t0)
			supersede := func() {
				d, err := store.UpsertBlockSupersedes(ctx, pool, "learnings", "Port des Dienstes geändert", "Der Dienst lauscht auf Port 9090.", nil, nil, "private", true,
					store.SensitivityWrite{Value: "internal", Manual: true}, "knowledge", store.SupersedesDeclaration{TargetID: gvOld, Types: set})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := pool.Exec(ctx, `UPDATE context_blocks SET embedding = $2, created_at = $3 WHERE id = $1::uuid`, d.ID, pgvec.NewVector(gvVec(7)), t0.Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
			}
			if !during {
				supersede()
			}
			gvInsert(t, pool, gvNew, "private", "Port zurückgestellt", "Port des Dienstes: 8080.", gvVec(0), t0.Add(48*time.Hour))
			gvR2Batch(t, pool)
			gvR2Keep(t, pool, gvOld)
			calls := gvR2Seam(t, func(i int, _ string) (*llm.ChatResponse, error) {
				if i == 1 && during {
					supersede()
				}
				return gvLetter("A"), nil
			})
			st := gvRun(t, pool)
			n, c := gvRead(t, pool, gvNew), gvRead(t, pool, gvOld)
			if n.archived {
				t.Fatalf("N archived against a superseded block (C %+v, stats %+v, %d calls): the return to 8080 is lost", c, st, *calls)
			}
			if c.lifecycle != "snapshot" {
				t.Fatalf("setup: C %+v, want superseded (snapshot)", c)
			}
			if !during && *calls != 0 {
				t.Errorf("a superseded block was judged as a candidate: %d calls", *calls)
			}
			if during {
				var why string
				if err := pool.QueryRow(ctx, `SELECT COALESCE(string_agg(metadata->>'not_archived', ','), '') FROM context_write_log
					WHERE block_id = $1::uuid AND decision LIKE 'verdict_%'`, gvNew).Scan(&why); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(why, "candidate_superseded") {
					t.Errorf("write log not_archived = %q, want candidate_superseded", why)
				}
			}
		})
	}
}

//go:build integration

package guard_test

import (
	"context"
	"fmt"
	"math/rand"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/guard"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestGuardKeepOutlivesATextChange (issue #481): a person keeps a flagged
// block, then its text changes and becomes a near duplicate, cosine 1.0. The
// guard checks the new text and puts the block up for review; it does not
// archive it, and an issue is not flagged possible_duplicate either. A block
// of the same history without the keep is still archived (an issue flagged):
// the fixture is a duplicate in the mode it tests. Every write runs through
// its store function: the text changes by an update of the content or the
// title, by an upsert of the block's identity, by the issue update.
//
//	go test -tags=integration ./internal/guard/ -run TestGuardKeepOutlivesATextChange -count=1 -v
func TestGuardKeepOutlivesATextChange(t *testing.T) {
	const scope = "private"
	ctx := context.Background()
	writable := []string{scope}
	str := func(s string) *string { return &s }
	upsert := func(t *testing.T, pool *pgxpool.Pool, title, content string) string {
		t.Helper()
		b, err := store.UpsertBlock(ctx, pool, "learnings", title, content, nil, nil, scope, true, store.SensitivityWrite{}, "knowledge")
		if err != nil {
			t.Fatal(err)
		}
		return b.ID
	}
	issue := func(t *testing.T, pool *pgxpool.Pool, title, content string) string {
		t.Helper()
		var id string
		i452Tx(t, pool, func(tx pgx.Tx) error {
			b, err := store.InsertIssueBlock(ctx, tx, store.IssueFields{Scope: scope, Title: title, Content: content}, writable)
			if b != nil {
				id = b.ID
			}
			return err
		})
		return id
	}
	embed := func(t *testing.T, pool *pgxpool.Pool, id string, vec []float32) {
		t.Helper()
		if err := store.StoreEmbedding(ctx, pool, id, "test-embed", vec); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name      string
		create    func(t *testing.T, pool *pgxpool.Pool, title, content string) string
		change    func(t *testing.T, pool *pgxpool.Pool, id string)
		duplicate string // guard_status of the block without a keep
	}{
		{"content update", upsert, func(t *testing.T, pool *pgxpool.Pool, id string) {
			if _, _, err := store.UpdateBlock(ctx, pool, id, store.UpdateBlockData{Content: str("the harbour opens at eight")}, writable); err != nil {
				t.Fatal(err)
			}
		}, "archived_dup"},
		{"rename", upsert, func(t *testing.T, pool *pgxpool.Pool, id string) {
			if _, _, err := store.UpdateBlock(ctx, pool, id, store.UpdateBlockData{Title: str("i481 harbour hours, renamed")}, writable); err != nil {
				t.Fatal(err)
			}
		}, "archived_dup"},
		{"upsert of the identity", upsert, func(t *testing.T, pool *pgxpool.Pool, id string) {
			if got := upsert(t, pool, "i481 harbour hours", "the harbour opens at eight"); got != id {
				t.Fatalf("the upsert wrote %s, want the kept block %s", got, id)
			}
		}, "archived_dup"},
		{"issue body", issue, func(t *testing.T, pool *pgxpool.Pool, id string) {
			i452Tx(t, pool, func(tx pgx.Tx) error {
				_, err := store.UpdateIssueBlock(ctx, tx, id, store.IssueUpdate{Content: str("the harbour opens at eight")}, nil, writable)
				return err
			})
		}, "possible_duplicate"},
	} {
		for _, path := range []struct {
			name   string
			search guard.Search
		}{
			{"index", guard.Search{EfSearch: 800}},
			{"exact", guard.Search{EfSearch: 800, ExactMaxCandidates: 400}},
		} {
			for _, keep := range []bool{true, false} {
				name := tc.name + ", " + path.name + ", kept"
				if !keep {
					name = tc.name + ", " + path.name + ", not kept"
				}
				t.Run(name, func(t *testing.T) {
					pool := testdb.SetupTestDB(t)
					batch := func(want int) {
						t.Helper()
						if n, err := guard.RunGuardBatch(ctx, pool, gitSet(), 10, path.search); err != nil || n != want {
							t.Fatalf("guard batch: %d blocks, err %v; want %d", n, err, want)
						}
					}
					other := tc.create(t, pool, "i481 harbour", "the harbour opens at eight o'clock")
					embed(t, pool, other, unitVec1024(0, 1))
					batch(1)
					id := tc.create(t, pool, "i481 harbour hours", "the ferry leaves at nine")
					embed(t, pool, id, blendedVec1024(0, 1, 0.95, 0.3122))
					batch(1)
					if s := readGuardState(t, pool, id); s.GuardStatus != "needs_review" || s.MetaMatchedID != other {
						t.Fatalf("fixture: %+v, want needs_review against %s", s, other)
					}
					if keep {
						if b, err := store.GuardResolve(ctx, pool, id, "keep", writable); err != nil || b == nil {
							t.Fatalf("guard-resolve keep: %v %v", b, err)
						}
					}

					tc.change(t, pool, id)
					embed(t, pool, id, unitVec1024(0, 1))
					batch(1)

					s := readGuardState(t, pool, id)
					if !keep {
						if s.GuardStatus != tc.duplicate || s.IsArchived != (tc.duplicate == "archived_dup") {
							t.Fatalf("without the keep: %+v, want %s", s, tc.duplicate)
						}
						return
					}
					if s.IsArchived || s.GuardStatus != "needs_review" || s.MetaStatus != "needs_review" {
						t.Fatalf("after the change: %+v, want live and needs_review", s)
					}
					if s.MetaMatchedID != other || s.MetaSimilarity != 1 {
						t.Errorf("the review names %s at %v, want %s at 1", s.MetaMatchedID, s.MetaSimilarity, other)
					}
				})
			}
		}
	}
}

// TestGuardKeepHoldsAgainstTheSecondSource: the keep holds against a
// duplicate only the second candidate source finds (issue #783) as it does
// against the graph's. The original has no element in the graph, so the check
// through the index alone answers clean before and after the change of text;
// the batch flags the block for the original, a person keeps it, its text
// changes to cosine 0.995 under a close title or to the original's content:
// needs_review against the original, live. Without the keep the same block is
// archived.
func TestGuardKeepHoldsAgainstTheSecondSource(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(4811))
	set := blocktype.NewRegistry().Snapshot()
	own := epOwnPool(t, pool, nil)
	epTenant(t, pool, "i481-second", "i481-second")
	ssCircle(t, pool, rng, "i481-second", ssSearch.ExactMaxCandidates+10)
	ssSettle(t, own, set, ssSearch)
	writable := []string{"i481-second"}

	// A title of its own per case: the rows of a shared one, their old
	// versions included, would outgrow what a probe reads at this budget.
	for _, c := range []struct {
		name, title string
		same, keep  bool // the new text is the original's content; a person kept the block
	}{
		{"a close title, kept", "Maintenance of the cooling plant", false, true},
		{"a close title, not kept", "Rota of the night porters", false, false},
		{"the same content, kept", "Inventory of all winter tyres", true, true},
		{"the same content, not kept", "Minutes from our garden committee", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			content := c.title + ": everything was replaced on Monday."
			v := epVec(rng)
			ssGraphTakes(t, pool, false)
			original := ssWrite(t, pool, ssBlock{scope: "i481-second", title: c.title, content: content, vec: v})
			ssSettle(t, own, set, ssSearch)
			ssGraphTakes(t, pool, true)
			// batch checks id through the index, whose graph does not
			// know the original.
			batch := func(id string) {
				t.Helper()
				if r := ssIndexAnswer(t, pool, set, id, "knowledge"); r.Decision != "clean" {
					t.Fatalf("fixture: the graph alone answers %+v, want clean", r)
				}
				if p, n := epRun(t, own, set, 10, ssSearch); n != 1 || p.indexChecks != 1 {
					t.Fatalf("processed %d blocks, %d of them through the index, want 1 and 1", n, p.indexChecks)
				}
			}

			id := ssWrite(t, pool, ssBlock{scope: "i481-second", title: c.title + " (copy)", content: "Nothing was replaced. " + c.title, vec: epNear(rng, v, 0.95)})
			batch(id)
			if s := readGuardState(t, pool, id); s.GuardStatus != "needs_review" || s.MetaMatchedID != original {
				t.Fatalf("fixture: %+v, want needs_review against %s", s, original)
			}
			if c.keep {
				if b, err := store.GuardResolve(ctx, pool, id, "keep", writable); err != nil || b == nil {
					t.Fatalf("guard-resolve keep: %v %v", b, err)
				}
			}

			change := store.UpdateBlockData{}
			if c.same {
				other := fmt.Sprintf("Notizen %v", c.keep)
				change.Title, change.Content = &other, &content
			} else {
				text := "Monday saw the exchange of it all. " + c.title
				change.Content = &text
			}
			if _, changed, err := store.UpdateBlock(ctx, pool, id, change, writable); err != nil || !changed {
				t.Fatalf("update: changed %v, err %v", changed, err)
			}
			if err := store.StoreEmbedding(ctx, pool, id, "ss783-model", epNear(rng, v, 0.995)); err != nil {
				t.Fatal(err)
			}
			batch(id)

			s := readGuardState(t, pool, id)
			if s.MetaMatchedID != original || s.MetaSimilarity < 0.99 {
				t.Errorf("the verdict names %s at %v, want %s at 0.995", s.MetaMatchedID, s.MetaSimilarity, original)
			}
			want := "archived_dup"
			if c.keep {
				want = "needs_review"
			}
			if s.GuardStatus != want || s.IsArchived == c.keep {
				t.Errorf("after the change: %+v, want %s", s, want)
			}
		})
	}
}

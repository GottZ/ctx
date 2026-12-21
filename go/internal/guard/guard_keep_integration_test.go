//go:build integration

package guard_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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

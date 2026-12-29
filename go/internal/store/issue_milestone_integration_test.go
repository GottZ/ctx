//go:build integration

package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestIssueMilestoneIsTheForges (issue #508): the pull writes an issue's
// milestone and the push never sends it, so a local change of it was accepted
// and undone by the next remote edit. Every local writer that reaches an
// issue's metadata refuses a write that would set, change or remove it, and
// writes nothing; a write that leaves it as it is goes through — the document
// sent back as it was read, a merge of another key, a title —, and so does the
// pull itself. A block of another type may carry the key.
//
//	go test -tags=integration ./internal/store/ -run TestIssueMilestoneIsTheForges -count=1 -v
func TestIssueMilestoneIsTheForges(t *testing.T) {
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const scope = "private"
	writable := []string{scope}
	str := func(s string) *string { return &s }
	inTx := func(fn func(tx pgx.Tx) error) error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	pulled := store.ForgeIssueContent{Number: 41, Title: "Crane", Body: "forge body", ForgeState: "open", Milestone: "v1", Labels: []string{"bug"}}
	var id string
	if err := inTx(func(tx pgx.Tx) error {
		b, err := store.PullCreateIssueBlock(ctx, tx, scope, pulled)
		if b != nil {
			id = b.ID
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	row := func() (doc string, md map[string]any, blocks int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT (to_jsonb(b) - 'embedding')::text, b.metadata, (SELECT count(*)::int FROM context_blocks)
			FROM context_blocks b WHERE id = $1::uuid`, id).Scan(&doc, &md, &blocks); err != nil {
			t.Fatal(err)
		}
		return doc, md, blocks
	}
	_, stored, _ := row()
	with := func(milestone any) map[string]any {
		md := map[string]any{}
		for k, v := range stored {
			md[k] = v
		}
		if milestone == nil {
			delete(md, "milestone")
		} else {
			md["milestone"] = milestone
		}
		return md
	}
	issueUpdate := func(u store.IssueUpdate) func() error {
		return func() error {
			return inTx(func(tx pgx.Tx) error { _, err := store.UpdateIssueBlock(ctx, tx, id, u, nil, writable); return err })
		}
	}
	issueCreate := func(md map[string]any) func() error {
		return func() error {
			return inTx(func(tx pgx.Tx) error {
				_, err := store.InsertIssueBlock(ctx, tx, store.IssueFields{Scope: scope, Title: "local", Content: "c", Metadata: md}, writable)
				return err
			})
		}
	}
	update := func(d store.UpdateBlockData) func() error {
		return func() error { _, _, err := store.UpdateBlock(ctx, pool, id, d, writable); return err }
	}
	upsert := func(title, content, typeName string, md map[string]any) func() error {
		return func() error {
			_, err := store.UpsertBlock(ctx, pool, store.IssueTypeName, title, content, nil, md, scope, true, store.SensitivityWrite{}, typeName)
			return err
		}
	}
	batch := func(items ...store.BatchUpsert) func() error {
		return func() error { _, err := store.UpsertBlocks(ctx, pool, items, "", nil, nil); return err }
	}

	for _, tc := range []struct {
		name  string
		write func() error
	}{
		{"issue update sets another", issueUpdate(store.IssueUpdate{Metadata: map[string]any{"milestone": "v2"}})},
		{"issue update empties it", issueUpdate(store.IssueUpdate{Metadata: map[string]any{"milestone": ""}})},
		{"issue update nulls it", issueUpdate(store.IssueUpdate{Metadata: map[string]any{"milestone": nil}})},
		{"issue update sets a number", issueUpdate(store.IssueUpdate{Metadata: map[string]any{"milestone": 7}})},
		{"issue update beside a title", issueUpdate(store.IssueUpdate{Title: str("renamed"), Metadata: map[string]any{"milestone": "v2"}})},
		{"issue create with one", issueCreate(map[string]any{"milestone": "v1"})},
		{"block update replaces the metadata with another", update(store.UpdateBlockData{Metadata: with("v2")})},
		{"block update replaces the metadata without it", update(store.UpdateBlockData{Metadata: with(nil)})},
		{"block update merges another", update(store.UpdateBlockData{MetadataMerge: map[string]any{"milestone": "v2"}})},
		{"block update merges the stored digits as a number", func() error {
			if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata || '{"milestone": "5"}' WHERE id = $1::uuid`, id); err != nil {
				return err
			}
			defer func() {
				if _, err := pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata || '{"milestone": "v1"}' WHERE id = $1::uuid`, id); err != nil {
					t.Fatal(err)
				}
			}()
			return update(store.UpdateBlockData{MetadataMerge: map[string]any{"milestone": 5}})()
		}},
		{"block update merges a removal", update(store.UpdateBlockData{MetadataMerge: map[string]any{"milestone": nil}})},
		{"upsert of the identity without it", upsert("#41 Crane", "local body", "", map[string]any{"source": "local"})},
		{"upsert of the identity with another", upsert("#41 Crane", "forge body", "", map[string]any{"milestone": "v2"})},
		{"upsert of a new issue with one", upsert("#L9 new", "c", store.IssueTypeName, map[string]any{"milestone": "v1"})},
		{"batch update item", batch(store.BatchUpsert{Update: &store.BatchUpdate{ID: id,
			Data: store.UpdateBlockData{MetadataMerge: map[string]any{"milestone": "v2"}}, WriteScopes: writable}})},
		{"batch store item", batch(
			store.BatchUpsert{Category: "learnings", Title: "i508 beside", Content: "c", Scope: scope},
			store.BatchUpsert{Category: store.IssueTypeName, Title: "#41 Crane", Content: "local body", Scope: scope})},
	} {
		t.Run("refused: "+tc.name, func(t *testing.T) {
			before, _, blocks := row()
			if err := tc.write(); !errors.Is(err, store.ErrIssueMilestone) {
				t.Errorf("err = %v, want ErrIssueMilestone", err)
			}
			after, _, now := row()
			if after != before || now != blocks {
				t.Errorf("the refused write changed the store: %d blocks (before %d)\n got %s\nwant %s", now, blocks, after, before)
			}
		})
	}

	for _, tc := range []struct {
		name  string
		write func() error
	}{
		{"the document sent back", update(store.UpdateBlockData{Metadata: with("v1")})},
		{"a merge of another key", update(store.UpdateBlockData{MetadataMerge: map[string]any{"note": "x"}})},
		{"a title", update(store.UpdateBlockData{Title: str("#41 Crane, renamed")})},
		{"issue update with the stored value", issueUpdate(store.IssueUpdate{Metadata: map[string]any{"milestone": "v1", "labels": []string{"x"}}})},
		{"issue create without one", issueCreate(map[string]any{"milestone": ""})},
		{"a block of another type", upsert("i508 note", "c", "knowledge", map[string]any{"milestone": "v7"})},
	} {
		t.Run("passes: "+tc.name, func(t *testing.T) {
			if err := tc.write(); err != nil {
				t.Errorf("err = %v", err)
			}
		})
	}

	pulled.Milestone = "v2"
	if err := inTx(func(tx pgx.Tx) error { _, err := store.PullUpdateIssueBlock(ctx, tx, id, pulled); return err }); err != nil {
		t.Fatalf("pull update: %v", err)
	}
	if _, md, _ := row(); md["milestone"] != "v2" {
		t.Errorf("milestone after the pull = %v, want v2", md["milestone"])
	}
}

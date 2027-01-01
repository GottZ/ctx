//go:build integration

// A block an import holds from a pack as untrusted, on the write surfaces
// (migration 219): every one answers pack_protected and leaves the block as it
// was, a key that stages its writes gets the refusal before a card is
// written, and a block of a pack imported as trusted is written like any
// block and keeps its mark. The query path's second framing anchor reads the
// level and frames everything when it cannot read.
//
// Nothing writes the mark yet, so the fixtures write it with SQL as the import
// will (ctx.pack_writer); they move to the import when it lands.
//
//	go test -tags=integration ./internal/handler/ -run 'TestPackProtected|TestSourcesHeld' -count=1 -v
package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/rrf"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// packMarked writes a block of the scope private with a mark of the given
// level, naming typeName, and returns its id.
func packMarked(t *testing.T, pool *pgxpool.Pool, title, typeName, trust string) string {
	t.Helper()
	ctx := context.Background()
	var id string
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('ctx.pack_writer', 'on', true)`); err != nil {
			return err
		}
		return tx.QueryRow(ctx,
			`INSERT INTO context_blocks (category, title, content, scope, type_name, sensitivity, pack)
			 VALUES ('test', $1, $2, 'private', $3, 'internal',
			         jsonb_build_object('id', '5b0c3f0e-6d2a-5c1b-9b43-1f2a3c4d5e6f', 'name', 'runbooks', 'version', 1, 'trust', $4::text))
			 RETURNING id::text`,
			title, "imported text of "+title, typeName, trust).Scan(&id)
	})
	if err != nil {
		t.Fatalf("pack block %q: %v", title, err)
	}
	return id
}

type packRow struct {
	content, typeName, trust string
	archived                 bool
}

func readPackRow(t *testing.T, pool *pgxpool.Pool, id string) packRow {
	t.Helper()
	var r packRow
	if err := pool.QueryRow(context.Background(),
		`SELECT content, type_name, COALESCE(pack->>'trust', ''), is_archived FROM context_blocks WHERE id = $1::uuid`, id,
	).Scan(&r.content, &r.typeName, &r.trust, &r.archived); err != nil {
		t.Fatalf("read block %s: %v", id, err)
	}
	return r
}

func TestPackProtected_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newI201Fixture(t)
	held := packMarked(t, f.pool, "pack: held", "knowledge", store.PackUntrusted)
	before := readPackRow(t, f.pool, held)
	if before.typeName != "pack" {
		t.Fatalf("the held block is of type %s", before.typeName)
	}

	writes := map[string]struct {
		tool string
		args map[string]any
	}{
		"archive":           {"archive", map[string]any{"id": held}},
		"update":            {"update", map[string]any{"id": held, "content": "a client's text"}},
		"update with edits": {"update", map[string]any{"id": held, "edits": []map[string]any{{"old": "imported", "new": "edited"}}}},
		"re-type":           {"update", map[string]any{"id": held, "type": "knowledge"}},
	}
	for name, w := range writes {
		for key, c := range map[string]context.Context{"direct": f.direct, "flagged": f.flagged} {
			t.Run(name+", "+key, func(t *testing.T) {
				open := f.pending(t)
				a := f.call(t, c, w.tool, w.args)
				if !a.IsError || a.Code != "pack_protected" || strings.Contains(a.Text, "STAGED") {
					t.Errorf("answer = %+v, want the pack_protected refusal", a)
				}
				if got := readPackRow(t, f.pool, held); got != before {
					t.Errorf("the refused write changed the block: %+v, was %+v", got, before)
				}
				if got := f.pending(t); got != open {
					t.Errorf("the refused write left a staged card (open %d, then %d)", open, got)
				}
			})
		}
	}

	t.Run("store onto its identity", func(t *testing.T) {
		a := f.call(t, f.direct, "store", map[string]any{
			"category": "test", "title": "pack: held", "content": "a client's text", "sensitivity": "internal"})
		if !a.IsError || a.Code != "pack_protected" {
			t.Errorf("answer = %+v, want the pack_protected refusal", a)
		}
		if got := readPackRow(t, f.pool, held); got != before {
			t.Errorf("the refused store changed the block: %+v, was %+v", got, before)
		}
	})

	t.Run("a client cannot name the type", func(t *testing.T) {
		a := f.call(t, f.direct, "store", map[string]any{
			"category": "test", "title": "pack: claimed", "content": "a client's text", "sensitivity": "internal", "type": "pack"})
		if !a.IsError || a.Code != "reserved_type" {
			t.Errorf("answer = %+v, want the reserved_type refusal", a)
		}
	})

	t.Run("a get shows the mark and frames the block", func(t *testing.T) {
		a := f.call(t, f.direct, "get", map[string]any{"id": held})
		if a.IsError || !strings.Contains(a.Text, "imported text of pack: held") {
			t.Fatalf("get = %+v", a)
		}
		b, err := store.GetBlock(context.Background(), f.pool, f.cfg.Blocktypes.Snapshot(), held, []string{"private"}, nil)
		if err != nil || b == nil || !b.Untrusted || !b.Pack.Held() {
			t.Errorf("the block reads %+v, %v", b, err)
		}
	})

	t.Run("a trusted block is written like any block and keeps its mark", func(t *testing.T) {
		id := packMarked(t, f.pool, "pack: trusted", "reference", store.PackTrusted)
		a := f.call(t, f.direct, "update", map[string]any{"id": id, "content": "edited here"})
		if a.IsError {
			t.Fatalf("update = %+v", a)
		}
		if got := readPackRow(t, f.pool, id); got.content != "edited here" || got.typeName != "reference" || got.trust != store.PackTrusted {
			t.Errorf("after the update: %+v", got)
		}
		a = f.call(t, f.direct, "store", map[string]any{
			"category": "test", "title": "pack: trusted", "content": "stored over", "sensitivity": "internal"})
		if a.IsError {
			t.Fatalf("store = %+v", a)
		}
		if got := readPackRow(t, f.pool, id); got.content != "stored over" || got.trust != store.PackTrusted {
			t.Errorf("after the store: %+v", got)
		}
		a = f.call(t, f.flagged, "archive", map[string]any{"id": id})
		if a.Code == "pack_protected" || !strings.Contains(a.Text, "STAGED") {
			t.Errorf("a staged archive of a trusted block = %+v, want a card", a)
		}
	})
}

// TestSourcesHeld_Integration: the second anchor of the query's framing.
func TestSourcesHeld_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	held := packMarked(t, pool, "sources: held", "knowledge", store.PackUntrusted)
	trusted := packMarked(t, pool, "sources: trusted", "knowledge", store.PackTrusted)
	results := []rrf.SearchResult{{ID: held}, {ID: trusted}}

	h := &QueryHandler{pool: pool}
	got := h.sourcesHeld(context.Background(), results, "req")
	if !got[held] || got[trusted] {
		t.Errorf("held = %v, want only the held block", got)
	}
	types := v11Registry(t, pool).Snapshot()
	if !sourceUntrusted(types, "knowledge", got[held]) || sourceUntrusted(types, "knowledge", got[trusted]) {
		t.Errorf("the framing of a knowledge-typed source: held %v, trusted %v",
			sourceUntrusted(types, "knowledge", got[held]), sourceUntrusted(types, "knowledge", got[trusted]))
	}

	// A read that fails frames every source.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got = h.sourcesHeld(ctx, results, "req")
	if !got[held] || !got[trusted] {
		t.Errorf("after a failed read held = %v, want every source", got)
	}
}

// TestPackProtectedIsA403 pins the class the surfaces answer.
func TestPackProtectedIsA403(t *testing.T) {
	rej := provenanceRejectOr(store.ErrPackProtected, nil)
	if rej == nil || rej.Status != http.StatusForbidden || rej.Code != "pack_protected" {
		t.Errorf("reject = %+v, want 403 pack_protected", rej)
	}
}

//go:build integration

// The pack mark on the paths the first tests of migration 219 left out: a
// chunk write (InsertChunk), the rows of search and recent and the source
// facts of the derived layer, which framed a block by its type alone, and the
// confirm of a supersedes guess onto a held block.
// The fixtures write the mark with SQL, as in pack_mark_integration_test.go.
//
//	go test -tags=integration ./internal/store/ -run 'TestPackMark(Chunk|Frames|Confirm)' -count=1 -v
package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestPackMarkChunkWrite_Integration: a chunk an import took over and holds
// as untrusted is not rewritten by a chunk write of its slot, within and over
// the request's bounds, and the refusal has its own name. A chunk of a trusted
// pack is rewritten and keeps its mark.
func TestPackMarkChunkWrite_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	var src string
	if err := pool.QueryRow(ctx,
		`INSERT INTO context_sources (file_path, file_hash, scope) VALUES ('pm.md', 'pm', $1) RETURNING id::text`, pmScope).Scan(&src); err != nil {
		t.Fatalf("source: %v", err)
	}
	write := func(ctx context.Context, index int, content string, md map[string]any) (*store.Block, error) {
		return store.InsertChunk(ctx, pool, src, index, pmCategory, "pm.md #"+string(rune('0'+index)), content, nil, md, pmScope)
	}
	seed := func(index int) string {
		b, err := write(ctx, index, "chunk text as ingested", nil)
		if err != nil {
			t.Fatalf("seed chunk %d: %v", index, err)
		}
		return b.ID
	}
	mark := func(id, trust, typeName string) {
		if err := pmAsImport(t, pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE context_blocks SET pack = $2::jsonb, type_name = $3 WHERE id = $1::uuid`, id, pmMark(trust), typeName)
			return err
		}); err != nil {
			t.Fatalf("mark chunk %s as %s: %v", id, trust, err)
		}
	}

	held := seed(0)
	mark(held, store.PackUntrusted, "pack")
	before := pmRead(t, pool, held)
	unchanged := func(t *testing.T) {
		t.Helper()
		if got := pmRead(t, pool, held); got.content != before.content || got.typeName != "pack" || pmTrust(got) != store.PackUntrusted {
			t.Errorf("held chunk after the write: type %q, level %s, content %q", got.typeName, pmTrust(got), got.content)
		}
	}
	t.Run("a_rewrite_of_the_slot", func(t *testing.T) {
		if b, err := write(ctx, 0, "text a client sent", nil); !errors.Is(err, store.ErrPackProtected) {
			t.Errorf("chunk write onto a held chunk: block %v, err %v, want ErrPackProtected", b, err)
		}
		unchanged(t)
	})
	t.Run("the_same_text_again", func(t *testing.T) {
		if _, err := write(ctx, 0, before.content, map[string]any{"k": "v"}); !errors.Is(err, store.ErrPackProtected) {
			t.Errorf("chunk write of the stored text with new metadata: %v, want ErrPackProtected", err)
		}
		unchanged(t)
	})
	t.Run("over_the_bounds_of_the_request", func(t *testing.T) {
		bounded := store.WithBlockBounds(ctx, store.BlockBounds{TagsBytes: 1000, MetadataBytes: 100})
		if _, err := write(bounded, 0, "text a client sent", map[string]any{"a": strings.Repeat("m", 900)}); !errors.Is(err, store.ErrPackProtected) {
			t.Errorf("chunk write over the bound onto a held chunk: %v, want ErrPackProtected", err)
		}
		unchanged(t)
		// The bound still answers for a chunk nothing holds.
		free := seed(1)
		var bound *store.BlockBoundError
		if _, err := write(bounded, 1, "text a client sent", map[string]any{"a": strings.Repeat("m", 900)}); !errors.As(err, &bound) {
			t.Errorf("chunk write over the bound onto a free chunk: %v, want a *BlockBoundError", err)
		}
		if got := pmRead(t, pool, free); got.content != "chunk text as ingested" {
			t.Errorf("free chunk after the refused write: %q", got.content)
		}
	})
	t.Run("a_source_id_that_is_no_uuid_over_the_bounds", func(t *testing.T) {
		// The bound's own answer, as before the gate: the gate's read must
		// not run first and abort the transaction (25P02 on the next one).
		bounded := store.WithBlockBounds(ctx, store.BlockBounds{TagsBytes: 1000, MetadataBytes: 100})
		var bound *store.BlockBoundError
		_, err := store.InsertChunk(bounded, pool, "not-a-uuid", 0, pmCategory, "pm.md #0", "x", nil,
			map[string]any{"a": strings.Repeat("m", 900)}, pmScope)
		if !errors.As(err, &bound) {
			t.Errorf("chunk write over the bound with a malformed source id: %v, want a *BlockBoundError", err)
		}
		if _, err := store.InsertChunk(ctx, pool, "not-a-uuid", 0, pmCategory, "pm.md #0", "x", nil, nil, pmScope); !errors.Is(err, store.ErrChunkNotWritable) {
			t.Errorf("chunk write within the bound with a malformed source id: %v, want ErrChunkNotWritable", err)
		}
	})
	t.Run("a_slot_nothing_holds_is_written", func(t *testing.T) {
		b, err := write(ctx, 2, "first", nil)
		if err != nil {
			t.Fatalf("new chunk: %v", err)
		}
		if again, err := write(ctx, 2, "second", nil); err != nil || again.ID != b.ID || again.Content != "second" {
			t.Errorf("rewrite of a free chunk: %+v, %v", again, err)
		}
	})
	t.Run("a_trusted_chunk_is_an_ordinary_chunk", func(t *testing.T) {
		id := seed(3)
		mark(id, store.PackTrusted, "knowledge")
		if b, err := write(ctx, 3, "edited here", nil); err != nil || b.ID != id {
			t.Fatalf("chunk write onto a trusted chunk: %+v, %v", b, err)
		}
		if got := pmRead(t, pool, id); got.content != "edited here" || pmTrust(got) != store.PackTrusted {
			t.Errorf("trusted chunk after the write: level %s, content %q", pmTrust(got), got.content)
		}
	})
	t.Run("a_source_of_another_scope_keeps_its_one_answer", func(t *testing.T) {
		if _, err := store.InsertChunk(ctx, pool, src, 0, pmCategory, "pm.md #0", "x", nil, nil, "elsewhere"); !errors.Is(err, store.ErrChunkNotWritable) {
			t.Errorf("chunk write of another scope onto the held slot: %v, want ErrChunkNotWritable", err)
		}
		unchanged(t)
	})
}

// TestPackMarkFramesListRows_Integration: the rows of search and recent and
// the source facts of the derived layer frame a held block by its mark. The
// registry here holds a row named pack that lacks retrieval.untrusted, as an
// operator's own row from before the upgrade can, so the type says nothing.
func TestPackMarkFramesListRows_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`UPDATE context_block_types SET config = config #- '{retrieval,untrusted}' WHERE name = 'pack'`); err != nil {
		t.Fatalf("own pack row: %v", err)
	}
	reg := blocktype.NewRegistry()
	if err := reg.Reload(ctx, pool); err != nil {
		t.Fatalf("load types: %v", err)
	}
	set := reg.Snapshot()
	if set.IsUntrusted("pack") {
		t.Fatalf("fixture premise broken: the type pack is still retrieval.untrusted in this registry")
	}

	held := pmBlock(t, pool, "frames: held", "knowledge", store.PackUntrusted)
	trusted := pmBlock(t, pool, "frames: trusted", "knowledge", store.PackTrusted)
	plain := pmClient(t, pool, "frames: plain").ID
	want := map[string]bool{held: true, trusted: false, plain: false}
	scopes := []string{pmScope}
	check := func(t *testing.T, rows []store.BlockPreview, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		seen := 0
		for _, r := range rows {
			untrusted, ok := want[r.ID]
			if !ok {
				continue
			}
			seen++
			if r.Untrusted != untrusted {
				t.Errorf("%q: untrusted = %v, want %v", r.Title, r.Untrusted, untrusted)
			}
		}
		if seen != len(want) {
			t.Errorf("the answer holds %d of the %d blocks", seen, len(want))
		}
	}
	for _, compact := range []bool{true, false} {
		name := "full"
		if compact {
			name = "compact"
		}
		t.Run("browse_"+name, func(t *testing.T) {
			rows, err := store.SearchBlocks(ctx, pool, set, "", scopes, "", nil, 50, compact, nil, nil, nil, nil, nil)
			check(t, rows, err)
		})
		t.Run("text_search_"+name, func(t *testing.T) {
			rows, err := store.SearchBlocks(ctx, pool, set, "frames", scopes, "", nil, 50, compact, nil, nil, nil, nil, nil)
			check(t, rows, err)
		})
	}
	t.Run("recent", func(t *testing.T) {
		rows, err := store.RecentBlocks(ctx, pool, set, scopes, "", 50, nil, nil, nil)
		check(t, rows, err)
	})
	t.Run("source_facts", func(t *testing.T) {
		got, err := store.ResolveSources(ctx, pool, set, rsFloor(nil), []string{held, trusted, plain}, pmScope)
		if err != nil {
			t.Fatalf("ResolveSources: %v", err)
		}
		if n := got.UntrustedCount(); n != 1 {
			t.Errorf("untrusted sources = %d, want 1 (the held block)", n)
		}
		facts := got.Facts()
		for id, untrusted := range want {
			if is, ok := facts.IsUntrusted(id); !ok || is != untrusted {
				t.Errorf("source %s: untrusted = %v (known %v), want %v", id, is, ok, untrusted)
			}
		}
	})
}

// TestPackMarkConfirmOfAGuess_Integration: a supersedes guess from before an
// import took its target over is not confirmed onto the held block, which the
// confirm would settle. The link stays a guess and can be deleted; a link of
// another kind, and a guess onto a block of a trusted pack, are confirmed.
func TestPackMarkConfirmOfAGuess_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	scopes := []string{pmScope}
	lower := func(id, trust, typeName string) {
		if err := pmAsImport(t, pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE context_blocks SET pack = $2::jsonb, type_name = $3 WHERE id = $1::uuid`, id, pmMark(trust), typeName)
			return err
		}); err != nil {
			t.Fatalf("mark %s as %s: %v", id, trust, err)
		}
	}
	src := seedDreamBlock(t, pool, "confirm: newer", pmScope)
	held := seedDreamBlock(t, pool, "confirm: held", pmScope)
	trusted := seedDreamBlock(t, pool, "confirm: trusted", pmScope)
	other := seedDreamBlock(t, pool, "confirm: other source", pmScope)
	seedDreamLink(t, pool, src, held, "supersedes", pmScope)
	seedDreamLink(t, pool, other, held, "topical", pmScope)
	seedDreamLink(t, pool, src, trusted, "supersedes", pmScope)
	lower(held, store.PackUntrusted, "pack")
	lower(trusted, store.PackTrusted, "knowledge")

	res, err := store.DreamLinkResolve(ctx, pool, src, held, "supersedes", "confirm", "", scopes)
	if !errors.Is(err, store.ErrPackProtected) {
		t.Errorf("confirm of a supersedes guess onto a held block: %+v, %v, want ErrPackProtected", res, err)
	}
	if exists, pinned, _ := readLinkState(t, pool, src, held); !exists || pinned {
		t.Errorf("the refused guess: exists %v, pinned %v", exists, pinned)
	}
	if res, err := store.DreamLinkResolve(ctx, pool, other, held, "topical", "confirm", "", scopes); err != nil || res == nil || !res.Pinned {
		t.Errorf("confirm of a topical link onto a held block: %+v, %v", res, err)
	}
	if res, err := store.DreamLinkResolve(ctx, pool, src, trusted, "supersedes", "confirm", "", scopes); err != nil || res == nil || !res.Pinned {
		t.Errorf("confirm of a supersedes guess onto a trusted block: %+v, %v", res, err)
	}
	if res, err := store.DreamLinkResolve(ctx, pool, src, held, "supersedes", "delete", "", scopes); err != nil || res == nil {
		t.Errorf("delete of the guess onto a held block: %+v, %v", res, err)
	}
}

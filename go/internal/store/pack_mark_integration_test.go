//go:build integration

// The mark of a block that came out of a pack (context_blocks.pack, migration
// 219): the trigger that keeps the column the server's and a held block of
// the type pack, and what the store's client writes do with a block of each
// of the two levels.
//
// Nothing in this release writes the mark, so the fixtures here write it with
// SQL, in a transaction that sets ctx.pack_writer as the import will. When the
// import lands, these fixtures move to it.
//
//	go test -tags=integration ./internal/store/ -run 'TestPackMark' -count=1 -v
package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	pmScope    = "pm"
	pmCategory = "runbooks"
	pmPackID   = "5b0c3f0e-6d2a-5c1b-9b43-1f2a3c4d5e6f"
)

// pmMark is a mark of the given level, as the import will write it.
func pmMark(trust string) string {
	return `{"id":"` + pmPackID + `","name":"runbooks","version":1,"source":"0a1b2c3d-0000-5000-8000-000000000001",` +
		`"manifest_sha256":"` + pmHash("m") + `","trust":"` + trust + `","block_sha256":"` + pmHash("b") + `","row_sha256":"` + pmHash("r") + `"}`
}

func pmHash(seed string) string {
	out := ""
	for len(out) < 64 {
		out += seed + "0"
	}
	return out[:64]
}

// pmAsImport runs f in a transaction that says it is the import.
func pmAsImport(t *testing.T, pool *pgxpool.Pool, f func(tx pgx.Tx) error) error {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('ctx.pack_writer', 'on', true)`); err != nil {
		t.Fatalf("set ctx.pack_writer: %v", err)
	}
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// pmBlock writes a block with a mark of the given level, naming typeName, and
// returns its id.
func pmBlock(t *testing.T, pool *pgxpool.Pool, title, typeName, trust string) string {
	t.Helper()
	var id string
	if err := pmAsImport(t, pool, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(),
			`INSERT INTO context_blocks (category, title, content, scope, type_name, metadata, pack)
			 VALUES ($1, $2, $3, $4, $5, '{"source":"pack"}'::jsonb, $6::jsonb) RETURNING id::text`,
			pmCategory, title, "imported text of "+title, pmScope, typeName, pmMark(trust)).Scan(&id)
	}); err != nil {
		t.Fatalf("pack block %q: %v", title, err)
	}
	return id
}

// pmRow is what the tests read of a block.
type pmRow struct {
	typeName, content string
	trust             *string
	archived          bool
	parent            *string
}

func pmRead(t *testing.T, pool *pgxpool.Pool, id string) pmRow {
	t.Helper()
	var r pmRow
	if err := pool.QueryRow(context.Background(),
		`SELECT type_name, content, pack->>'trust', is_archived, parent_id::text FROM context_blocks WHERE id = $1::uuid`, id,
	).Scan(&r.typeName, &r.content, &r.trust, &r.archived, &r.parent); err != nil {
		t.Fatalf("read block %s: %v", id, err)
	}
	return r
}

func pmTrust(r pmRow) string {
	if r.trust == nil {
		return "<no mark>"
	}
	return *r.trust
}

func pmClient(t *testing.T, pool *pgxpool.Pool, title string) *store.Block {
	t.Helper()
	b, err := store.UpsertBlock(context.Background(), pool, pmCategory, title, "written here: "+title, nil, nil,
		pmScope, true, store.SensitivityWrite{}, "")
	if err != nil {
		t.Fatalf("client block %q: %v", title, err)
	}
	return b
}

// TestPackMarkTrigger_Integration: the column is the server's, its shape is
// checked, and a block held as untrusted is of the type pack.
func TestPackMarkTrigger_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	t.Run("an insert that is not the import's carries no mark", func(t *testing.T) {
		var id string
		if err := pool.QueryRow(ctx,
			`INSERT INTO context_blocks (category, title, content, scope, pack)
			 VALUES ($1, 'planted', 'x', $2, $3::jsonb) RETURNING id::text`,
			pmCategory, pmScope, pmMark(store.PackUntrusted)).Scan(&id); err != nil {
			t.Fatalf("insert: %v", err)
		}
		if got := pmRead(t, pool, id); got.trust != nil || got.typeName == "pack" {
			t.Errorf("a statement outside the import planted a mark: trust %s, type %s", pmTrust(got), got.typeName)
		}
	})

	t.Run("an update that is not the import's leaves the mark as it is", func(t *testing.T) {
		held := pmBlock(t, pool, "held, then tampered", "knowledge", store.PackUntrusted)
		plain := pmClient(t, pool, "plain, then tampered")
		for name, stmt := range map[string]string{
			"dropped":  `UPDATE context_blocks SET pack = NULL WHERE id = $1::uuid`,
			"promoted": `UPDATE context_blocks SET pack = jsonb_set(pack, '{trust}', '"trusted"') WHERE id = $1::uuid`,
		} {
			if _, err := pool.Exec(ctx, stmt, held); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if got := pmRead(t, pool, held); pmTrust(got) != store.PackUntrusted || got.typeName != "pack" {
				t.Errorf("%s: the held block now reads trust %s, type %s", name, pmTrust(got), got.typeName)
			}
		}
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET pack = $2::jsonb WHERE id = $1::uuid`,
			plain.ID, pmMark(store.PackTrusted)); err != nil {
			t.Fatalf("mark a plain block: %v", err)
		}
		if got := pmRead(t, pool, plain.ID); got.trust != nil {
			t.Errorf("a statement outside the import marked a block: trust %s", pmTrust(got))
		}
	})

	t.Run("a held block is of the type pack, whatever a statement names", func(t *testing.T) {
		// checkpoint is a type 176 marks embed_excluded, which the premise
		// below reads from a row without a mark.
		var premise bool
		if err := pool.QueryRow(ctx,
			`INSERT INTO context_blocks (category, title, content, scope, type_name)
			 VALUES ($1, 'a checkpoint', 'x', $2, 'checkpoint') RETURNING embed_excluded`, pmCategory, pmScope).Scan(&premise); err != nil || !premise {
			t.Fatalf("a checkpoint is not embed_excluded (%v): the order check below says nothing", err)
		}
		id := pmBlock(t, pool, "held", "checkpoint", store.PackUntrusted)
		if got := pmRead(t, pool, id); got.typeName != "pack" {
			t.Fatalf("inserted as checkpoint, the held block is of type %s", got.typeName)
		}
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET type_name = 'knowledge', type_source = 'manual' WHERE id = $1::uuid`, id); err != nil {
			t.Fatalf("re-type: %v", err)
		}
		if got := pmRead(t, pool, id); got.typeName != "pack" {
			t.Errorf("a re-type took the held block to %s", got.typeName)
		}
		var origin *string
		var embedExcluded bool
		if err := pool.QueryRow(ctx, `SELECT untrusted_origin, embed_excluded FROM context_blocks WHERE id = $1::uuid`, id).Scan(&origin, &embedExcluded); err != nil {
			t.Fatalf("read origin: %v", err)
		}
		// trg_block_embed_excluded (176) runs after the type is forced: a
		// block of the type pack is embedded.
		if embedExcluded {
			t.Error("the held block is marked embed_excluded: 176 did not see the forced type")
		}
		if origin != nil {
			t.Errorf("the forced type recorded untrusted_origin %q: the block never left its type", *origin)
		}
	})

	t.Run("a trusted block keeps the type it came with and can be re-typed", func(t *testing.T) {
		id := pmBlock(t, pool, "trusted", "reference", store.PackTrusted)
		if got := pmRead(t, pool, id); got.typeName != "reference" || pmTrust(got) != store.PackTrusted {
			t.Fatalf("trusted block: type %s, trust %s", got.typeName, pmTrust(got))
		}
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET type_name = 'knowledge' WHERE id = $1::uuid`, id); err != nil {
			t.Fatalf("re-type: %v", err)
		}
		if got := pmRead(t, pool, id); got.typeName != "knowledge" || pmTrust(got) != store.PackTrusted {
			t.Errorf("after a re-type: type %s, trust %s", got.typeName, pmTrust(got))
		}
	})

	t.Run("the import changes a mark, and a level it lowers takes the type with it", func(t *testing.T) {
		// From a type that is never embedded: the lowered block is a 'pack',
		// which is, and the flag has to follow the type.
		id := pmBlock(t, pool, "trusted, then held", "checkpoint", store.PackTrusted)
		excluded := func() (x bool) {
			t.Helper()
			if err := pool.QueryRow(ctx, `SELECT embed_excluded FROM context_blocks WHERE id = $1::uuid`, id).Scan(&x); err != nil {
				t.Fatal(err)
			}
			return x
		}
		if !excluded() {
			t.Fatal("premise: a checkpoint is not kept out of the embedding")
		}
		// An UPDATE that names only the mark would leave the triggers on
		// type_name unrun: the import has to name the type.
		err := pmAsImport(t, pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE context_blocks SET pack = $2::jsonb WHERE id = $1::uuid`, id, pmMark(store.PackUntrusted))
			return err
		})
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "ck_context_blocks_pack_type" {
			t.Fatalf("lowering without the type = %v, want 23514 ck_context_blocks_pack_type", err)
		}
		if got := pmRead(t, pool, id); got.typeName != "checkpoint" || pmTrust(got) != store.PackTrusted {
			t.Fatalf("the refused statement changed the block: type %s, trust %s", got.typeName, pmTrust(got))
		}
		if err := pmAsImport(t, pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE context_blocks SET pack = $2::jsonb, type_name = 'pack' WHERE id = $1::uuid`, id, pmMark(store.PackUntrusted))
			return err
		}); err != nil {
			t.Fatalf("lower the level: %v", err)
		}
		if got := pmRead(t, pool, id); got.typeName != "pack" || pmTrust(got) != store.PackUntrusted {
			t.Errorf("after the import lowered the level: type %s, trust %s", got.typeName, pmTrust(got))
		}
		if excluded() {
			t.Error("the lowered block is a pack and still kept out of the embedding")
		}
		// A mark rewritten on a block that is a pack already names no type.
		if err := pmAsImport(t, pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE context_blocks SET pack = jsonb_set(pack, '{version}', '2') WHERE id = $1::uuid`, id)
			return err
		}); err != nil {
			t.Errorf("a new version on a held block: %v", err)
		}
		if err := pmAsImport(t, pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE context_blocks SET pack = NULL WHERE id = $1::uuid`, id)
			return err
		}); err != nil {
			t.Fatalf("take the mark off: %v", err)
		}
		if got := pmRead(t, pool, id); got.trust != nil {
			t.Errorf("the import could not take a mark off: trust %s", pmTrust(got))
		}
	})

	t.Run("a mark of another shape is refused", func(t *testing.T) {
		for name, mark := range map[string]string{
			"no object":       `"untrusted"`,
			"no id":           `{"trust":"untrusted"}`,
			"an empty id":     `{"id":"","trust":"untrusted"}`,
			"a number as id":  `{"id":7,"trust":"untrusted"}`,
			"no trust":        `{"id":"` + pmPackID + `"}`,
			"another level":   `{"id":"` + pmPackID + `","trust":"Trusted"}`,
			"a level as bool": `{"id":"` + pmPackID + `","trust":true}`,
		} {
			err := pmAsImport(t, pool, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx,
					`INSERT INTO context_blocks (category, title, content, scope, pack) VALUES ($1, $2, 'x', $3, $4::jsonb)`,
					pmCategory, "bad mark: "+name, pmScope, mark)
				return err
			})
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "ck_context_blocks_pack_mark" {
				t.Errorf("%s: insert = %v, want 23514 ck_context_blocks_pack_mark", name, err)
			}
		}
	})

	t.Run("the setting ends with its transaction", func(t *testing.T) {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}
		defer conn.Release()
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('ctx.pack_writer', 'on', true)`); err != nil {
			t.Fatalf("set: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit: %v", err)
		}
		var id string
		if err := conn.QueryRow(ctx,
			`INSERT INTO context_blocks (category, title, content, scope, pack)
			 VALUES ($1, 'after the import', 'x', $2, $3::jsonb) RETURNING id::text`,
			pmCategory, pmScope, pmMark(store.PackTrusted)).Scan(&id); err != nil {
			t.Fatalf("insert on the same connection: %v", err)
		}
		if got := pmRead(t, pool, id); got.trust != nil {
			t.Errorf("the connection kept the import's setting: the next statement marked a block (%s)", pmTrust(got))
		}
	})
}

// TestPackMarkHeldBlockIsNotClientWritable_Integration: every client write of
// the store that reaches a block held as untrusted is refused with
// ErrPackProtected, or for a parent with the answer of an id the write cannot
// name, and leaves the block as it was.
func TestPackMarkHeldBlockIsNotClientWritable_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	scopes := []string{pmScope}
	strptr := func(s string) *string { return &s }
	reg := blocktype.NewRegistry()
	if err := reg.Reload(ctx, pool); err != nil {
		t.Fatalf("load types: %v", err)
	}
	types := reg.Snapshot()

	held := pmBlock(t, pool, "held block", "knowledge", store.PackUntrusted)
	before := pmRead(t, pool, held)
	refused := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, store.ErrPackProtected) {
			t.Errorf("err = %v, want ErrPackProtected", err)
		}
		if got := pmRead(t, pool, held); got.typeName != before.typeName || got.content != before.content ||
			got.archived != before.archived || pmTrust(got) != pmTrust(before) {
			t.Errorf("the refused write changed the block: %+v, was %+v", got, before)
		}
	}

	t.Run("upsert onto its identity", func(t *testing.T) {
		_, err := store.UpsertBlock(ctx, pool, pmCategory, "held block", "a client's text", nil, nil, pmScope, true, store.SensitivityWrite{}, "")
		refused(t, err)
	})
	t.Run("upsert with the stored content", func(t *testing.T) {
		_, err := store.UpsertBlock(ctx, pool, pmCategory, "held block", before.content, []string{"tag"}, nil, pmScope, true, store.SensitivityWrite{}, "")
		refused(t, err)
	})
	t.Run("update by id", func(t *testing.T) {
		_, _, err := store.UpdateBlock(ctx, pool, held, store.UpdateBlockData{Content: strptr("a client's text")}, scopes)
		refused(t, err)
	})
	t.Run("update by id with edits", func(t *testing.T) {
		_, _, err := store.UpdateBlock(ctx, pool, held, store.UpdateBlockData{
			Edits: []store.ContentEdit{{Old: "imported", New: strptr("edited")}}}, scopes)
		refused(t, err)
	})
	t.Run("update by id with an edit that matches nothing", func(t *testing.T) {
		// The refusal is about the block, not about the edit: no match is
		// counted over text the caller may not write.
		_, _, err := store.UpdateBlock(ctx, pool, held, store.UpdateBlockData{
			Edits: []store.ContentEdit{{Old: "no such text", New: strptr("edited")}}}, scopes)
		refused(t, err)
	})
	t.Run("update in a batch", func(t *testing.T) {
		_, err := store.UpsertBlocks(ctx, pool, []store.BatchUpsert{{Update: &store.BatchUpdate{
			ID: held, Data: store.UpdateBlockData{Content: strptr("a client's text")}, WriteScopes: scopes}}}, "pm", types, nil)
		refused(t, err)
	})
	t.Run("update in a batch with edits", func(t *testing.T) {
		_, err := store.UpsertBlocks(ctx, pool, []store.BatchUpsert{{Update: &store.BatchUpdate{
			ID: held, Data: store.UpdateBlockData{Edits: []store.ContentEdit{{Old: "imported", New: strptr("edited")}}},
			WriteScopes: scopes}}}, "pm", types, nil)
		refused(t, err)
	})
	t.Run("upsert in a batch", func(t *testing.T) {
		_, err := store.UpsertBlocks(ctx, pool, []store.BatchUpsert{{
			Category: pmCategory, Title: "held block", Content: "a client's text", Scope: pmScope, ScopeExplicit: true}}, "pm", types, nil)
		refused(t, err)
	})
	t.Run("archive", func(t *testing.T) {
		_, err := store.DeleteBlock(ctx, pool, held, scopes)
		refused(t, err)
	})
	t.Run("guard resolve archive", func(t *testing.T) {
		_, err := store.GuardResolve(ctx, pool, held, "archive", scopes)
		refused(t, err)
	})
	t.Run("guard resolve keep", func(t *testing.T) {
		_, err := store.GuardResolve(ctx, pool, held, "keep", scopes)
		refused(t, err)
	})
	t.Run("guard resolve keep does not bring back one the verdict archived", func(t *testing.T) {
		gone := pmBlock(t, pool, "held, archived by the verdict", "knowledge", store.PackUntrusted)
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET is_archived = true, guard_status = $2 WHERE id = $1::uuid`,
			gone, store.GuardStatusArchivedVerdict); err != nil {
			t.Fatal(err)
		}
		if b, err := store.GuardResolve(ctx, pool, gone, "keep", scopes); b != nil || err != nil {
			t.Errorf("keep = %+v, %v; want the miss of an id that is not live", b, err)
		}
		if _, skipped, err := store.GuardResolveBatch(ctx, pool, []string{gone}, "keep", scopes); err != nil || len(skipped) != 1 || skipped[0].Reason != "pack_protected" {
			t.Errorf("keep of a list: skipped %v, %v", skipped, err)
		}
		if got := pmRead(t, pool, gone); !got.archived {
			t.Error("keep brought back a block held from a pack")
		}
	})
	t.Run("guard resolve retry", func(t *testing.T) {
		_, err := store.GuardResolve(ctx, pool, held, store.GuardResolutionRetry, scopes)
		refused(t, err)
	})
	t.Run("guard resolve of a list, flagged from before the pack's level was lowered", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET guard_status = 'needs_review' WHERE id = $1::uuid`, held); err != nil {
			t.Fatal(err)
		}
		for _, resolution := range []string{"archive", "keep", store.GuardResolutionRetry} {
			resolved, skipped, err := store.GuardResolveBatch(ctx, pool, []string{held}, resolution, scopes)
			if err != nil || len(resolved) != 0 || len(skipped) != 1 || skipped[0].Reason != "pack_protected" {
				t.Errorf("%s: resolved %v, skipped %v, %v; want the id skipped as pack_protected", resolution, resolved, skipped, err)
			}
		}
		var status string
		var archived bool
		if err := pool.QueryRow(ctx, `SELECT guard_status, is_archived FROM context_blocks WHERE id = $1::uuid`, held).Scan(&status, &archived); err != nil || status != "needs_review" || archived {
			t.Errorf("after the list: status %q, archived %v, %v", status, archived, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE context_blocks SET guard_status = NULL WHERE id = $1::uuid`, held); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("supersedes", func(t *testing.T) {
		_, err := store.UpsertBlockSupersedes(ctx, pool, pmCategory, "replaces the held block", "text", nil, nil, pmScope, true,
			store.SensitivityWrite{}, "", store.SupersedesDeclaration{TargetID: held, APIKeyID: "pm", Types: types})
		refused(t, err)
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks WHERE title = 'replaces the held block'`).Scan(&n); err != nil || n != 0 {
			t.Errorf("the refused declaration left its block behind (%d rows, %v)", n, err)
		}
	})
	t.Run("as a parent", func(t *testing.T) {
		if err := store.ParentLinkable(ctx, pool, held, pmScope, pmCategory, "a child"); !errors.Is(err, store.ErrLinkScopeViolation) {
			t.Errorf("ParentLinkable = %v, want ErrLinkScopeViolation", err)
		}
		child := pmClient(t, pool, "a child")
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			return store.PutBlockParent(ctx, tx, child.ID, held, scopes)
		})
		if !errors.Is(err, store.ErrLinkScopeViolation) {
			t.Errorf("PutBlockParent under the held block = %v, want ErrLinkScopeViolation", err)
		}
		if got := pmRead(t, pool, child.ID); got.parent != nil {
			t.Errorf("the child hangs under %s", *got.parent)
		}
	})
	t.Run("as a child", func(t *testing.T) {
		parent := pmClient(t, pool, "a parent")
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			return store.PutBlockParent(ctx, tx, held, parent.ID, scopes)
		})
		if !errors.Is(err, store.ErrLinkScopeViolation) {
			t.Errorf("PutBlockParent of the held block = %v, want ErrLinkScopeViolation", err)
		}
		if got := pmRead(t, pool, held); got.parent != nil {
			t.Errorf("the held block hangs under %s", *got.parent)
		}
	})

	t.Run("the reads say what it is", func(t *testing.T) {
		b, err := store.GetBlock(ctx, pool, types, held, scopes, nil)
		if err != nil || b == nil {
			t.Fatalf("GetBlock = %v, %v", b, err)
		}
		if !b.Pack.Held() || b.Pack.ID != pmPackID || b.Pack.Name != "runbooks" || b.Pack.Version != 1 ||
			b.Pack.BlockSHA256 != pmHash("b") || b.Pack.RowSHA256 != pmHash("r") || b.Pack.ManifestSHA256 != pmHash("m") {
			t.Errorf("GetBlock's mark = %+v", b.Pack)
		}
		if !b.Untrusted || b.TypeName != "pack" {
			t.Errorf("GetBlock: untrusted %v, type %s", b.Untrusted, b.TypeName)
		}
		// Without a registry the type says nothing; the mark still does.
		if b, err = store.GetBlock(ctx, pool, nil, held, scopes, nil); err != nil || b == nil || !b.Untrusted {
			t.Errorf("GetBlock without a registry: %+v, %v", b, err)
		}
	})
}

// TestPackMarkTrustedBlockIsAnOrdinaryBlock_Integration: a block of a pack
// imported as trusted keeps its type, is written like any block, and keeps
// its mark through every one of those writes.
func TestPackMarkTrustedBlockIsAnOrdinaryBlock_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	scopes := []string{pmScope}
	strptr := func(s string) *string { return &s }
	reg := blocktype.NewRegistry()
	if err := reg.Reload(ctx, pool); err != nil {
		t.Fatalf("load types: %v", err)
	}
	types := reg.Snapshot()

	id := pmBlock(t, pool, "trusted block", "reference", store.PackTrusted)
	marked := func(t *testing.T, wantType, wantContent string) {
		t.Helper()
		got := pmRead(t, pool, id)
		if pmTrust(got) != store.PackTrusted {
			t.Errorf("the write took the mark: trust %s", pmTrust(got))
		}
		if got.typeName != wantType || got.content != wantContent {
			t.Errorf("type %s, content %q; want %s, %q", got.typeName, got.content, wantType, wantContent)
		}
		var mark string
		if err := pool.QueryRow(ctx, `SELECT pack::text FROM context_blocks WHERE id = $1::uuid`, id).Scan(&mark); err != nil {
			t.Fatalf("read mark: %v", err)
		}
		var want string
		if err := pool.QueryRow(ctx, `SELECT $1::jsonb::text`, pmMark(store.PackTrusted)).Scan(&want); err != nil {
			t.Fatalf("normalise mark: %v", err)
		}
		if mark != want {
			t.Errorf("the mark changed:\n got %s\nwant %s", mark, want)
		}
	}

	t.Run("upsert that replaces content and metadata", func(t *testing.T) {
		b, err := store.UpsertBlock(ctx, pool, pmCategory, "trusted block", "edited here", []string{"local"},
			map[string]any{"note": "mine"}, pmScope, true, store.SensitivityWrite{}, "")
		if err != nil || b.ID != id {
			t.Fatalf("upsert = %+v, %v", b, err)
		}
		marked(t, "reference", "edited here")
	})
	t.Run("update by id", func(t *testing.T) {
		if _, _, err := store.UpdateBlock(ctx, pool, id, store.UpdateBlockData{
			Content: strptr("edited by id"), Metadata: map[string]any{"note": "again"}}, scopes); err != nil {
			t.Fatalf("update: %v", err)
		}
		marked(t, "reference", "edited by id")
	})
	t.Run("update in a batch", func(t *testing.T) {
		if _, err := store.UpsertBlocks(ctx, pool, []store.BatchUpsert{{Update: &store.BatchUpdate{
			ID: id, Data: store.UpdateBlockData{Content: strptr("edited in a batch")}, WriteScopes: scopes}}}, "pm", types, nil); err != nil {
			t.Fatalf("batch: %v", err)
		}
		marked(t, "reference", "edited in a batch")
	})
	t.Run("as a parent", func(t *testing.T) {
		if err := store.ParentLinkable(ctx, pool, id, pmScope, pmCategory, "a child of the trusted block"); err != nil {
			t.Errorf("ParentLinkable = %v", err)
		}
	})
	t.Run("the reads say what it is", func(t *testing.T) {
		b, err := store.GetBlock(ctx, pool, types, id, scopes, nil)
		if err != nil || b == nil {
			t.Fatalf("GetBlock = %v, %v", b, err)
		}
		if b.Pack == nil || b.Pack.Held() || b.Pack.Trust != store.PackTrusted || b.Untrusted {
			t.Errorf("GetBlock: mark %+v, untrusted %v", b.Pack, b.Untrusted)
		}
		plain := pmClient(t, pool, "no pack block")
		if b, err = store.GetBlock(ctx, pool, types, plain.ID, scopes, nil); err != nil || b == nil || b.Pack != nil {
			t.Errorf("GetBlock of a block without a mark: %+v, %v", b, err)
		}
	})
	t.Run("archive", func(t *testing.T) {
		if _, err := store.DeleteBlock(ctx, pool, id, scopes); err != nil {
			t.Fatalf("archive: %v", err)
		}
		if got := pmRead(t, pool, id); !got.archived || pmTrust(got) != store.PackTrusted {
			t.Errorf("after the archive: archived %v, trust %s", got.archived, pmTrust(got))
		}
	})
}

// TestPackHeldIDs_Integration: the second anchor of the query's framing reads
// the level, not the mark.
func TestPackHeldIDs_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	held := pmBlock(t, pool, "ids: held", "knowledge", store.PackUntrusted)
	trusted := pmBlock(t, pool, "ids: trusted", "knowledge", store.PackTrusted)
	plain := pmClient(t, pool, "ids: plain")
	// A mark written past the trigger, with a level nobody defined: read closed.
	var odd string
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `ALTER TABLE context_blocks DISABLE TRIGGER trg_block_a_pack`); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx,
			`INSERT INTO context_blocks (category, title, content, scope, pack)
			 VALUES ($1, 'ids: odd', 'x', $2, '{"id":"x","trust":"semi"}'::jsonb) RETURNING id::text`,
			pmCategory, pmScope).Scan(&odd); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `ALTER TABLE context_blocks ENABLE TRIGGER trg_block_a_pack`)
		return err
	}); err != nil {
		t.Fatalf("odd mark: %v", err)
	}

	got, err := store.PackHeldIDs(ctx, pool, []string{held, trusted, plain.ID, odd})
	if err != nil {
		t.Fatalf("PackHeldIDs: %v", err)
	}
	if len(got) != 2 || !got[held] || !got[odd] {
		t.Errorf("held ids = %v, want the held block and the one with an unknown level", got)
	}
	if got, err := store.PackHeldIDs(ctx, pool, nil); err != nil || len(got) != 0 {
		t.Errorf("no ids = %v, %v", got, err)
	}
	b, err := store.GetBlock(ctx, pool, nil, odd, []string{pmScope}, nil)
	if err != nil || b == nil || !b.Pack.Held() || !b.Untrusted {
		t.Errorf("GetBlock of the block with an unknown level: %+v, %v", b, err)
	}
}

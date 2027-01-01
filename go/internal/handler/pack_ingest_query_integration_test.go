//go:build integration

// The pack mark on two more surfaces (migration 219): POST /api/ingest in
// both modes refuses a held block with the refusal's own words and without an
// ERROR line, POST /api/query frames a source by its mark where the
// registry's row of the type pack does not, and manage dream-link-resolve
// answers the confirm of a supersedes guess onto a held block 403.
//
//	go test -tags=integration ./internal/handler/ -run 'TestPackProtectedIngest|TestPackProtectedConfirm|TestQueryFramesAHeldSource' -count=1 -v
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// packLower puts a mark of the level untrusted on an existing block, as an
// import that takes the block over will: the mark and the type in one UPDATE.
func packLower(t *testing.T, pool *pgxpool.Pool, id string) {
	t.Helper()
	ctx := context.Background()
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('ctx.pack_writer', 'on', true)`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`UPDATE context_blocks
			    SET type_name = 'pack',
			        pack = jsonb_build_object('id', '5b0c3f0e-6d2a-5c1b-9b43-1f2a3c4d5e6f', 'name', 'runbooks', 'version', 1, 'trust', $2::text)
			  WHERE id = $1::uuid`, id, store.PackUntrusted)
		return err
	}); err != nil {
		t.Fatalf("lower block %s: %v", id, err)
	}
}

func TestPackProtectedIngest_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newI201Fixture(t)
	ctx := context.Background()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	ingest := func(t *testing.T, chunk IngestChunk) IngestResult {
		t.Helper()
		logs.Reset()
		raw, _ := json.Marshal(IngestRequest{Source: "pack.md", Chunks: []IngestChunk{chunk}})
		req := httptest.NewRequest(http.MethodPost, "/api/ingest", bytes.NewReader(raw)).WithContext(f.direct)
		rec := httptest.NewRecorder()
		NewIngestHandler(f.pool, nil, f.cfg.Blocktypes).HandleIngest(rec, req)
		var resp IngestResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Results) != 1 {
			t.Fatalf("POST /api/ingest: status %d, body %s (%v)", rec.Code, rec.Body.String(), err)
		}
		return resp.Results[0]
	}
	refused := func(t *testing.T, got IngestResult, id string, before packRow) {
		t.Helper()
		if got.Status != "failed" || got.Error != packProtectedMsg {
			t.Errorf("result = %+v, want failed with the pack refusal", got)
		}
		if strings.Contains(logs.String(), "level=ERROR") {
			t.Errorf("the refusal logged an ERROR line:\n%s", logs.String())
		}
		if now := readPackRow(t, f.pool, id); now != before {
			t.Errorf("the refused chunk changed the block: %+v, was %+v", now, before)
		}
	}

	t.Run("block mode", func(t *testing.T) {
		held := packMarked(t, f.pool, "ingest: held", "knowledge", store.PackUntrusted)
		before := readPackRow(t, f.pool, held)
		refused(t, ingest(t, IngestChunk{Category: "test", Title: "ingest: held", Content: "a client's text"}), held, before)
	})

	t.Run("store_batch onto its identity", func(t *testing.T) {
		held := packMarked(t, f.pool, "batch: held", "knowledge", store.PackUntrusted)
		before := readPackRow(t, f.pool, held)
		a := f.call(t, f.direct, "store_batch", map[string]any{"items": []map[string]any{
			{"category": "test", "title": "batch: free", "content": "written before it", "sensitivity": "internal"},
			{"category": "test", "title": "batch: held", "content": "a client's text", "sensitivity": "internal"}}})
		if !a.IsError || a.Code != "pack_protected" {
			t.Errorf("answer = %+v, want the pack_protected refusal", a)
		}
		if now := readPackRow(t, f.pool, held); now != before {
			t.Errorf("the refused batch changed the block: %+v, was %+v", now, before)
		}
		var n int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks WHERE title = 'batch: free'`).Scan(&n); err != nil || n != 0 {
			t.Errorf("the item before the refused one: %d rows (%v), want the transaction rolled back", n, err)
		}
	})

	t.Run("chunk mode", func(t *testing.T) {
		var src string
		if err := f.pool.QueryRow(ctx,
			`INSERT INTO context_sources (file_path, file_hash, scope) VALUES ('pack.md', 'p', 'private') RETURNING id::text`).Scan(&src); err != nil {
			t.Fatalf("source: %v", err)
		}
		chunk := IngestChunk{Category: "test", Title: "pack.md #0", Content: "as first ingested", SourceID: src}
		first := ingest(t, chunk)
		if first.Status != "inserted" || first.ID == "" {
			t.Fatalf("first ingest of the chunk = %+v", first)
		}
		packLower(t, f.pool, first.ID)
		before := readPackRow(t, f.pool, first.ID)
		if before.typeName != "pack" || before.trust != store.PackUntrusted {
			t.Fatalf("the lowered chunk: %+v", before)
		}
		chunk.Content = "a client's text"
		refused(t, ingest(t, chunk), first.ID, before)
	})
}

// TestQueryFramesAHeldSource: HandleQuery hands the marks it read to the
// framing of each source. The registry's row of the type pack is one without
// retrieval.untrusted here, as an operator's own row can be, so the type says
// nothing and only the mark frames the source.
func TestQueryFramesAHeldSource(t *testing.T) {
	f := pfSetup(t, false)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx,
		`UPDATE context_block_types SET config = config #- '{retrieval,untrusted}' WHERE name = 'pack'`); err != nil {
		t.Fatalf("own pack row: %v", err)
	}
	if err := f.reg.Reload(ctx, f.pool); err != nil {
		t.Fatalf("registry reload: %v", err)
	}
	if f.reg.Snapshot().IsUntrusted("pack") {
		t.Fatalf("premise: the type pack is still retrieval.untrusted")
	}
	packLower(t, f.pool, f.ids[pfSeed])

	got := f.stSources(t, noBackfill)
	held, ok := got[pfSeed]
	if !ok {
		t.Fatalf("%q missing from %v — the held block is no source, the probe proves nothing", pfSeed, got)
	}
	if !held.Untrusted {
		t.Errorf("a source held from a pack as untrusted answered untrusted=false")
	}
	if other, ok := got[pfOpenBeta]; !ok || other.Untrusted {
		t.Errorf("a source without a mark: present %v, untrusted %v", ok, other.Untrusted)
	}
}

// TestPackProtectedConfirm_Integration: the confirm of a supersedes guess onto
// a block an import has since taken over answers 403 pack_protected, and the
// guess stays unpinned.
func TestPackProtectedConfirm_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	mk := func(title string) string {
		b, err := store.UpsertBlock(ctx, pool, "test", title, title+" content", nil, nil, "private", true, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatalf("seed %s: %v", title, err)
		}
		return b.ID
	}
	src, tgt := mk("confirm: newer"), mk("confirm: older")
	if _, err := pool.Exec(ctx,
		`INSERT INTO context_dream_links (source_block_id, target_block_id, relationship, confidence, raw_confidence, scope)
		 VALUES ($1::uuid, $2::uuid, 'supersedes', 0.9, 0.9, 'private')`, src, tgt); err != nil {
		t.Fatalf("guess: %v", err)
	}
	packLower(t, pool, tgt)

	ar := &auth.AuthResult{IsValid: true, HomeScope: "private", ReadScopes: []string{"private"}, TenantID: store.DefaultTenantID}
	status, resp := callManage(t, NewManageHandler(pool, nil, nil, nil, nil, nil, nil, nil), ar, "dream-link-resolve", "",
		map[string]any{"source_id": src, "target_id": tgt, "relationship": "supersedes", "resolution": "confirm"})
	if status != http.StatusForbidden || resp["code"] != "pack_protected" || resp["error"] != packProtectedMsg {
		t.Errorf("confirm onto a held block = %d %v, want 403 pack_protected", status, resp)
	}
	var pinned bool
	if err := pool.QueryRow(ctx,
		`SELECT pinned FROM context_dream_links WHERE source_block_id = $1::uuid AND target_block_id = $2::uuid`, src, tgt).Scan(&pinned); err != nil {
		t.Fatalf("read guess: %v", err)
	}
	if pinned {
		t.Errorf("the refused guess is pinned")
	}
}

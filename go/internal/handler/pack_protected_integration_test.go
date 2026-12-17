//go:build integration

// The trust model of an imported foreign block.
//
// A pack block carries a server-written mark in its metadata (pack_name,
// pack_uuid, …) and the type `pack` (migration 204, write.internal_only). The
// mark is what makes the block untouchable for a client: the block is foreign
// text that an operator imported, so no client write may replace its content,
// its metadata or its type — on ANY surface, not only on the one the first
// draft guarded.
//
// Every subtest below carries the promise it probes:
//
//	a_UpsertMarkedBlock   client upsert onto the same (category,title,scope)
//	                      ⇒ 403 pack_protected, content + mark + type
//	                      byte-identical afterwards.
//	b_ClientMarkDropped   client metadata carrying pack_name/pack_uuid ⇒ the
//	                      keys are dropped at the write, the stored mark of
//	                      another block is untouched.
//	c_ClientClaimsType    client `type:"pack"` ⇒ 422 reserved_type
//	                      (write.internal_only, migration 204).
//	d_ManageReType        manage update with type:"knowledge" on a marked
//	                      block ⇒ 403 pack_protected, type stays `pack`.
//	e_ManageUpdate        manage update of the content ⇒ 403, content stays.
//	f_Delete              manage delete of a marked block ⇒ 403, still live.
//	g_Supersedes          /api/store supersedes a marked block ⇒ 403.
//	h_TriggerType         a raw SQL UPDATE that leaves `pack` is forced back
//	                      by trg_block_a_pack_type (the DB half, so manage/MCP/
//	                      confirm/psql are covered, not only the REST gate);
//	                      an INSERT carrying the mark is stored as `pack` too.
//	i_RenameOntoArchivedPackSlot  rename onto an archived pack identity ⇒
//	                      403 pack_protected (guardIdentityMove's pack probe).
//	j_ScopeMoveOntoArchivedPackSlot  scope move onto an archived pack block's
//	                      identity ⇒ 403 pack_protected, scope unchanged.
//	k_IngestOntoArchivedPackSlot  ingest block and chunk mode onto the slot
//	                      ⇒ 403 pack_protected before a write (pre-flight +
//	                      InsertChunk's guard); no live block at the identity.
//	l_ParentPackBlock     parent_id naming a marked pack block ⇒ 422
//	                      unknown_parent (parent_id is ON DELETE CASCADE: a
//	                      pack purge must not carry a client block with it).
//	m_TriggerOrder        raw re-type of a marked block to a never-embedded
//	                      type leaves type=pack AND embed_excluded=false
//	                      (trg_block_a_pack_type sorts before 176's trigger).
//	n_GuardResolveProtectsPackMark  guard-resolve keep, and batch keep and
//	                      archive, skip a marked block (not_found) untouched.
//
// Previously: (a) 200 and content + metadata replaced; (b) the mark
// stored as sent and the block typed pack; (c) 200, block stored; (d) 200,
// type re-typed to knowledge; (e) 200, content replaced; (f) 200, archived;
// (g) 422 unknown_supersedes (the earlier subtest had archived the target);
// (h) the raw UPDATE re-typed the row.
//
// RED before the store write-path fix: (i)/(j) 200 and the client block took
// the archived pack slot's identity; (k) block mode 200 with a failed chunk
// and chunk mode inserted a live chunk into the archived pack slot's
// identity; (l) 200, the client block was stored under the marked parent;
// (m) embed_excluded=true; (n) keep resolved the marked block (and the batch
// resolved it / reported not_flagged).
//
//	go test -tags=integration ./internal/handler/ -run TestPackProtected -count=1 -v
package handler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestPackProtected(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	if reg.Health() != blocktype.HealthOK {
		t.Fatalf("registry boot degraded: %s", reg.Health())
	}
	// Premise of the whole file, asserted rather than assumed: the type exists
	// and it is write.internal_only. Without migration 204 the 422 of (c) would
	// fire for the wrong reason (unknown type) and prove nothing.
	pol, ok := reg.Snapshot().Resolve("pack")
	if !ok {
		t.Fatalf("registry does not carry %q — migration 204 is the premise of the import path", "pack")
	}
	if !pol.Write.InternalOnly {
		t.Fatalf("pack policy = %+v, want write.internal_only=true", pol.Write)
	}

	const (
		category   = "pack-runbooks"
		tenantSlug = "acme"
		scope      = tenantSlug + ":pack-fixture"
		workScope  = tenantSlug + ":work"
		packName   = "infra-runbooks"
		packUUID   = "019a0000-0000-7000-8000-0000000000a1"
		packBody   = "imported body: restart pve-01"
	)

	// The pack mark lives only in a convention scope (<tenant-slug>:pack-<name>)
	// — PackClaimed skips every other scope on the strength of that invariant,
	// and a client write (rename, scope move, ingest) onto an archived pack
	// block's identity must be refused there.
	var tenantID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO context_tenants (slug, display_name) VALUES ($1::varchar(50), $2::varchar(100)) RETURNING id::text`,
		tenantSlug, "Acme").Scan(&tenantID); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	for _, sc := range []string{scope, workScope} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO context_tenant_scopes (scope, tenant_id) VALUES ($1, $2::uuid)`, sc, tenantID); err != nil {
			t.Fatalf("seed tenant scope %s: %v", sc, err)
		}
	}

	cfg := staticConfigStore{cfg: &config.Config{
		Query: config.QueryConfig{RateLimitWrite: 0},
		Pool:  config.PoolConfig{DefaultBlockSensitivity: backends.SensPublic},
		Writes: config.WritesConfig{
			BatchMaxItems: 100,
			ConfirmTTL:    10 * time.Minute,
		},
	}}

	mkKey := func(label string) context.Context {
		t.Helper()
		_, plain, err := store.CreateApiKey(ctx, pool, label, scope, nil, store.DefaultTenantID)
		if err != nil {
			t.Fatalf("create key %s: %v", label, err)
		}
		ar, err := auth.Authenticate(ctx, pool, plain)
		if err != nil || !ar.IsValid {
			t.Fatalf("authenticate %s: %v", label, err)
		}
		return context.WithValue(ctx, authResultKey, ar)
	}

	restStore := func(keyCtx context.Context, body map[string]any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/store", strings.NewReader(string(raw))).WithContext(keyCtx)
		rec := httptest.NewRecorder()
		NewStoreHandler(pool, cfg, reg).HandleStore(rec, req)
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode /api/store body %s: %v", rec.Body.String(), err)
		}
		return rec.Code, resp
	}
	restManage := func(keyCtx context.Context, body map[string]any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/manage", strings.NewReader(string(raw))).WithContext(keyCtx)
		rec := httptest.NewRecorder()
		NewManageHandler(pool, cfg, nil, nil, nil, nil, nil, reg).HandleManage(rec, req)
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode /api/manage body %s: %v", rec.Body.String(), err)
		}
		return rec.Code, resp
	}
	restCode := func(resp map[string]any) string {
		c, _ := resp["code"].(string)
		return c
	}
	keyCtxFor := func(label, home string, allowed, write []string) context.Context {
		t.Helper()
		_, plain, err := store.MintKeyWithQuota(ctx, pool, label, home, allowed, write,
			store.DefaultTenantID, "member", "optional", nil, store.AuditStamp{})
		if err != nil {
			t.Fatalf("mint key %s: %v", label, err)
		}
		ar, err := auth.Authenticate(ctx, pool, plain)
		if err != nil || !ar.IsValid {
			t.Fatalf("authenticate %s: %v", label, err)
		}
		return context.WithValue(ctx, authResultKey, ar)
	}
	restIngest := func(keyCtx context.Context, body map[string]any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/ingest", strings.NewReader(string(raw))).WithContext(keyCtx)
		rec := httptest.NewRecorder()
		NewIngestHandler(pool, cfg, reg).HandleIngest(rec, req)
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode /api/ingest body %s: %v", rec.Body.String(), err)
		}
		return rec.Code, resp
	}

	// stateOf reads what the mark protects, straight out of the table.
	stateOf := func(id string) (content, typeName string, meta map[string]any, archived bool) {
		t.Helper()
		var raw []byte
		if err := pool.QueryRow(ctx,
			`SELECT content, type_name, COALESCE(metadata, '{}'::jsonb), is_archived FROM context_blocks WHERE id = $1`,
			id).Scan(&content, &typeName, &raw, &archived); err != nil {
			t.Fatalf("read state of %s: %v", id, err)
		}
		if err := json.Unmarshal(raw, &meta); err != nil {
			t.Fatalf("decode metadata of %s: %v", id, err)
		}
		return
	}

	mark := map[string]any{
		"pack_name":    packName,
		"pack_uuid":    packUUID,
		"pack_version": float64(1),
		"pack_id":      "restart-pve",
		"pack_sha256":  strings.Repeat("a", 64),
	}

	// freshMarkedAt writes one block through the real import path (begin +
	// window): the store writes the mark and type_name='pack' — no client path
	// can carry them (stripPackKeys). Each fixture has its own pack identity so
	// a later archive (pack remove) touches only that fixture's block.
	// Every subtest that mutates gets its own block, so the subtests do not
	// depend on each other's outcome.
	fixtureSeq := 0
	var lastMark map[string]any
	var lastUUID string
	sensPublic := store.SensitivityWrite{Value: backends.SensPublic, Manual: true}
	freshMarkedAt := func(t *testing.T, sc, title string) string {
		t.Helper()
		fixtureSeq++
		name := fmt.Sprintf("fixture-%02d", fixtureSeq)
		contentSHA := fmt.Sprintf("%x", sha256.Sum256([]byte(packBody)))
		entries := []packfmt.ManifestEntry{{File: "blocks/0001-restart-pve.md", SHA256: contentSHA}}
		manifestSHA := fmt.Sprintf("%x", sha256.Sum256([]byte(name+":"+contentSHA)))
		begin, err := store.BeginPackImport(ctx, pool, store.PackBeginInput{
			Scope: sc, Name: name, Version: 1, ManifestSHA256: manifestSHA, Manifest: entries,
			WindowsTotal: 1, BlocksExpected: 1, Sensitivity: "public",
		})
		if err != nil || begin.Refusal != nil || begin.UUID == "" {
			t.Fatalf("begin pack fixture %q: %+v err=%v", title, begin, err)
		}
		lastUUID = begin.UUID
		res, err := store.ImportBlocks(ctx, pool,
			store.PackMark{Name: name, UUID: begin.UUID, Version: 1, ManifestSHA256: manifestSHA},
			sensPublic,
			[]store.ImportBlock{{
				File: entries[0].File, SHA256: contentSHA, PackID: "restart-pve",
				Category: category, Title: title, Content: packBody, Scope: sc,
			}}, entries, nil)
		if err != nil || len(res) != 1 || res[0].Action != store.ImportCreated || res[0].Block == nil {
			t.Fatalf("import pack fixture %q: results=%+v err=%v", title, res, err)
		}
		lastMark = res[0].Block.Metadata
		return res[0].Block.ID
	}
	freshMarked := func(t *testing.T, title string) string {
		return freshMarkedAt(t, scope, title)
	}
	freshArchivedMarked := func(t *testing.T, sc, title string) string {
		t.Helper()
		id := freshMarkedAt(t, sc, title)
		// The real archive path: pack remove archives the fixture's own pack.
		if _, err := store.RemovePack(ctx, pool, sc, lastUUID, false, store.AuditStamp{}); err != nil {
			t.Fatalf("archive pack fixture %q: %v", title, err)
		}
		return id
	}

	keyCtx := mkKey("packmark-pack")

	t.Run("a_UpsertMarkedBlock", func(t *testing.T) {
		id := freshMarked(t, "packmark upsert onto a marked block")
		_, beforeType, beforeMeta, _ := stateOf(id)
		if beforeType != "pack" || beforeMeta["pack_name"] != lastMark["pack_name"] || beforeMeta["pack_uuid"] != lastMark["pack_uuid"] {
			t.Fatalf("seeded pack fixture: type=%q meta=%v", beforeType, beforeMeta)
		}
		status, resp := restStore(keyCtx, map[string]any{
			"category": category, "title": "packmark upsert onto a marked block", "content": "client body, foreign text",
			"metadata": map[string]any{"note": "client"},
		})
		if status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body %v)", status, resp)
		}
		if got := restCode(resp); got != "pack_protected" {
			t.Errorf("code = %q, want pack_protected (body %v)", got, resp)
		}
		content, typeName, meta, _ := stateOf(id)
		if content != packBody || typeName != "pack" {
			t.Errorf("after the refused upsert: content=%q type=%q, want %q and pack", content, typeName, packBody)
		}
		if !reflect.DeepEqual(meta, beforeMeta) {
			t.Errorf("after the refused upsert the mark changed: before=%v after=%v (mark must stay byte-identical)", beforeMeta, meta)
		}
		if _, ok := meta["note"]; ok {
			t.Errorf("the refused write landed its metadata: %v", meta)
		}
	})

	t.Run("b_ClientMarkDropped", func(t *testing.T) {
		const title = "packmark client tries to mark its own block"
		status, resp := restStore(keyCtx, map[string]any{
			"category": category, "title": title, "content": "client body",
			"metadata": map[string]any{
				"pack_name": "evil-pack", "pack_uuid": packUUID, "pack_version": float64(9),
				"pack_manifest_sha256": strings.Repeat("c", 64),
				"pack_size":            float64(42), "pack_manager": "npm", "package": "not-a-mark",
				"note": "kept",
			},
		})
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %v)", status, resp)
		}
		blk, _ := resp["block"].(map[string]any)
		blkID, _ := blk["id"].(string)
		if blkID == "" {
			t.Fatalf("no block id in %v", resp)
		}
		_, typeName, meta, _ := stateOf(blkID)
		for k := range mark {
			if v, ok := meta[k]; ok {
				t.Errorf("client metadata %q was stored as %v — the six mark keys are the server's", k, v)
			}
		}
		if _, ok := meta["pack_manifest_sha256"]; ok {
			t.Errorf("client metadata pack_manifest_sha256 was stored: %v", meta)
		}
		// Only the six mark keys are reserved; a client's own
		// pack_-prefixed metadata must survive the write.
		for k, want := range map[string]any{
			"pack_size": float64(42), "pack_manager": "npm", "package": "not-a-mark", "note": "kept",
		} {
			if meta[k] != want {
				t.Errorf("client metadata %q = %v, want %v", k, meta[k], want)
			}
		}
		if typeName == "pack" {
			t.Errorf("the client write became a pack block: type=%q", typeName)
		}
		// The stored mark of a real pack block is untouched by that write.
		id := freshMarked(t, "packmark marked block beside the client's")
		if _, _, seeded, _ := stateOf(id); seeded["pack_name"] != lastMark["pack_name"] || seeded["pack_uuid"] != lastMark["pack_uuid"] {
			t.Errorf("the stored mark moved: %v", seeded)
		}
	})

	t.Run("c_ClientClaimsType", func(t *testing.T) {
		const title = "packmark client claims the pack type"
		status, resp := restStore(keyCtx, map[string]any{
			"category": category, "title": title, "content": "client body", "type": "pack",
		})
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422 (body %v)", status, resp)
		}
		if got := restCode(resp); got != "reserved_type" {
			t.Errorf("code = %q, want reserved_type (body %v)", got, resp)
		}
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM context_blocks WHERE title = $1`, title).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		if n != 0 {
			t.Errorf("the refused write stored %d block(s), want 0", n)
		}
	})

	t.Run("d_ManageReType", func(t *testing.T) {
		id := freshMarked(t, "packmark manage re-types a marked block")
		status, resp := restManage(keyCtx, map[string]any{
			"action": "update", "id": id, "data": map[string]any{"type": "knowledge"},
		})
		if status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body %v)", status, resp)
		}
		if got := restCode(resp); got != "pack_protected" {
			t.Errorf("code = %q, want pack_protected (body %v)", got, resp)
		}
		if _, typeName, _, _ := stateOf(id); typeName != "pack" {
			t.Errorf("type after the refused re-type = %q, want pack", typeName)
		}
	})

	t.Run("e_ManageUpdate", func(t *testing.T) {
		id := freshMarked(t, "packmark manage updates a marked block")
		status, resp := restManage(keyCtx, map[string]any{
			"action": "update", "id": id, "data": map[string]any{"content": "client body, foreign text"},
		})
		if status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body %v)", status, resp)
		}
		if got := restCode(resp); got != "pack_protected" {
			t.Errorf("code = %q, want pack_protected (body %v)", got, resp)
		}
		if content, _, _, _ := stateOf(id); content != packBody {
			t.Errorf("content after the refused update = %q, want %q", content, packBody)
		}
	})

	t.Run("f_Delete", func(t *testing.T) {
		id := freshMarked(t, "packmark deletes a marked block")
		status, resp := restManage(keyCtx, map[string]any{"action": "delete", "id": id})
		if status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body %v)", status, resp)
		}
		if got := restCode(resp); got != "pack_protected" {
			t.Errorf("code = %q, want pack_protected (body %v)", got, resp)
		}
		if _, _, _, archived := stateOf(id); archived {
			t.Errorf("the refused delete archived the block")
		}
	})

	t.Run("g_Supersedes", func(t *testing.T) {
		id := freshMarked(t, "packmark client supersedes a pack block")
		status, resp := restStore(keyCtx, map[string]any{
			"category": category, "title": "packmark the declaring client block",
			"content": "client body", "supersedes": id,
		})
		if status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body %v)", status, resp)
		}
		if got := restCode(resp); got != "pack_protected" {
			t.Errorf("code = %q, want pack_protected (body %v)", got, resp)
		}
		if _, typeName, _, archived := stateOf(id); typeName != "pack" || archived {
			t.Errorf("the target after the refused declaration: type=%q archived=%v", typeName, archived)
		}
	})

	t.Run("h_TriggerType", func(t *testing.T) {
		id := freshMarked(t, "packmark raw re-type of a marked block")
		// The DB half: the handler gate is the client path, the trigger is every
		// path (manage, MCP, confirm, psql). Raw SQL by necessity: the client
		// write path strips the mark keys and refuses the pack type
		// (stripPackKeys, write.internal_only), so only a direct SQL writer can
		// exercise trg_block_a_pack_type.
		if _, err := pool.Exec(ctx,
			`UPDATE context_blocks SET type_name = 'knowledge', type_source = 'manual' WHERE id = $1`, id); err != nil {
			t.Fatalf("raw re-type: %v", err)
		}
		if _, typeName, _, _ := stateOf(id); typeName != "pack" {
			t.Errorf("a raw UPDATE left the type as %q, want pack (trg_block_a_pack_type)", typeName)
		}

		// Raw INSERT by necessity: a client write carrying pack_name drops the
		// mark (stripPackKeys) at any type, so this plays the direct SQL writer
		// the trigger must force to type 'pack'.
		raw, _ := json.Marshal(mark)
		var inserted string
		if err := pool.QueryRow(ctx,
			`INSERT INTO context_blocks (category, title, content, scope, metadata, type_name, type_source)
			 VALUES ($1, $2, $3, $4, $5::jsonb, 'knowledge', 'manual')
			 RETURNING type_name`,
			category, "packmark raw insert carrying the mark", "raw insert body", scope, raw).Scan(&inserted); err != nil {
			t.Fatalf("raw insert: %v", err)
		}
		if inserted != "pack" {
			t.Errorf("an INSERT carrying pack_name stored type %q, want pack (trg_block_a_pack_type)", inserted)
		}
	})

	// The archived half of the pack gate on the two by-id identity moves
	// (manage rename, manage scope move) and on ingest, whose pre-flight only
	// asked ProvenanceClaimed. A client write must not take an archived pack
	// block's (category, title, scope).
	t.Run("i_RenameOntoArchivedPackSlot", func(t *testing.T) {
		const archivedTitle = "packmark archived pack slot for rename"
		archivedID := freshArchivedMarked(t, scope, archivedTitle)
		client, err := store.UpsertBlock(ctx, pool, category, "packmark rename client block", "client body", nil, nil, scope, false, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatalf("seed client block: %v", err)
		}
		status, resp := restManage(keyCtx, map[string]any{
			"action": "update", "id": client.ID, "data": map[string]any{"title": archivedTitle},
		})
		if status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 pack_protected on rename onto an archived pack slot (body %v)", status, resp)
		}
		if got := restCode(resp); got != "pack_protected" {
			t.Errorf("code = %q, want pack_protected (body %v)", got, resp)
		}
		var gotTitle string
		if err := pool.QueryRow(ctx, `SELECT title FROM context_blocks WHERE id = $1`, client.ID).Scan(&gotTitle); err != nil {
			t.Fatalf("read client: %v", err)
		}
		if gotTitle == archivedTitle {
			t.Errorf("the rename took the archived pack block's title")
		}
		if _, _, _, archived := stateOf(archivedID); !archived {
			t.Errorf("the archived pack block changed state")
		}
	})

	t.Run("j_ScopeMoveOntoArchivedPackSlot", func(t *testing.T) {
		const archivedTitle = "packmark archived pack slot for scope move"
		archivedID := freshArchivedMarked(t, scope, archivedTitle)
		// Same (category, title) as the archived pack block, but in another
		// scope: the move takes exactly the archived pack block's identity.
		client, err := store.UpsertBlock(ctx, pool, category, archivedTitle, "client body", nil, nil, workScope, false, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatalf("seed client block: %v", err)
		}
		moveKey := keyCtxFor("packmark-pack-move", workScope, []string{scope}, []string{scope})
		status, resp := restManage(moveKey, map[string]any{
			"action": "update", "id": client.ID, "data": map[string]any{"scope": scope},
		})
		if status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 pack_protected on a scope move onto an archived pack slot (body %v)", status, resp)
		}
		if got := restCode(resp); got != "pack_protected" {
			t.Errorf("code = %q, want pack_protected (body %v)", got, resp)
		}
		var gotScope string
		if err := pool.QueryRow(ctx, `SELECT scope FROM context_blocks WHERE id = $1`, client.ID).Scan(&gotScope); err != nil {
			t.Fatalf("read client: %v", err)
		}
		if gotScope != workScope {
			t.Errorf("the client block moved to scope %q, want %q", gotScope, workScope)
		}
		if _, _, _, archived := stateOf(archivedID); !archived {
			t.Errorf("the archived pack block changed state")
		}
	})

	t.Run("k_IngestOntoArchivedPackSlot", func(t *testing.T) {
		const archivedTitle = "packmark archived pack slot for ingest"
		archivedID := freshArchivedMarked(t, scope, archivedTitle)
		// Block mode: the claim sweep must refuse the whole batch with 403
		// pack_protected (as it does for a provenance claim), before the write.
		status, resp := restIngest(keyCtx, map[string]any{
			"chunks": []map[string]any{{
				"category": category, "title": archivedTitle, "content": "client ingest body",
			}},
		})
		if status != http.StatusForbidden {
			t.Fatalf("block mode: status = %d, want 403 pack_protected (body %v)", status, resp)
		}
		if got := restCode(resp); got != "pack_protected" {
			t.Errorf("block mode: code = %q, want pack_protected (body %v)", got, resp)
		}
		// Chunk mode: InsertChunk has no ON CONFLICT against the archived
		// row's identity (the unique index is partial on NOT is_archived), so
		// without the store's INSERT-half guard it would plant a chunk there.
		var sourceID string
		if err := pool.QueryRow(ctx,
			`INSERT INTO context_sources (file_path, file_hash, scope) VALUES ($1, 'packmark-ingest', $2) RETURNING id::text`,
			"/packmark/ingest.md", scope).Scan(&sourceID); err != nil {
			t.Fatalf("seed source: %v", err)
		}
		status, resp = restIngest(keyCtx, map[string]any{
			"chunks": []map[string]any{{
				"category": category, "title": archivedTitle, "content": "client chunk body",
				"source_id": sourceID, "chunk_index": 0,
			}},
		})
		if status != http.StatusForbidden {
			t.Fatalf("chunk mode: status = %d, want 403 pack_protected (body %v)", status, resp)
		}
		if got := restCode(resp); got != "pack_protected" {
			t.Errorf("chunk mode: code = %q, want pack_protected (body %v)", got, resp)
		}
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*)::int FROM context_blocks WHERE category = $1 AND title = $2 AND scope = $3 AND NOT is_archived`,
			category, archivedTitle, scope).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		if n != 0 {
			t.Errorf("the refused ingest stored %d live block(s) at the archived pack identity, want 0", n)
		}
		if _, _, _, archived := stateOf(archivedID); !archived {
			t.Errorf("the archived pack block changed state")
		}
	})

	// parent_id is ON DELETE CASCADE. A client write must not hang itself
	// under a marked pack block — a purge of the pack scope would cascade the
	// client's block away with the foreign text. The uniform unknown_parent
	// answer keeps the mark from becoming an existence oracle.
	t.Run("l_ParentPackBlock", func(t *testing.T) {
		id := freshMarked(t, "packmark marked block as parent")
		const childTitle = "packmark client block under a marked parent"
		status, resp := restStore(keyCtx, map[string]any{
			"category": category, "title": childTitle, "content": "client body",
			"parent_id": id,
		})
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422 unknown_parent (body %v)", status, resp)
		}
		if got := restCode(resp); got != "unknown_parent" {
			t.Errorf("code = %q, want unknown_parent (body %v)", got, resp)
		}
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*)::int FROM context_blocks WHERE title = $1 AND NOT is_archived`, childTitle).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		if n != 0 {
			t.Errorf("the refused parent_id write stored %d block(s), want 0", n)
		}
		var parentNull bool
		if err := pool.QueryRow(ctx,
			`SELECT parent_id IS NULL FROM context_blocks WHERE id = $1`, id).Scan(&parentNull); err != nil {
			t.Fatalf("read parent: %v", err)
		}
		if !parentNull {
			t.Errorf("the marked block's parent_id changed")
		}
	})

	// Trigger order (migration 204): trg_block_embed_excluded (migration 176)
	// must compute its marker on the type the pack trigger forces, not on the
	// type the raw statement named. A re-type of a marked block to a
	// never-embedded type must leave type=pack AND embed_excluded=false —
	// pack is damped, not excluded, and a marker would keep the block out of
	// the embed backfill.
	t.Run("m_TriggerOrder", func(t *testing.T) {
		id := freshMarked(t, "packmark raw re-type to a never-embedded type")
		var excluded bool
		if err := pool.QueryRow(ctx, `SELECT embed_excluded FROM context_blocks WHERE id = $1`, id).Scan(&excluded); err != nil {
			t.Fatalf("read marker: %v", err)
		}
		if excluded {
			t.Fatalf("fresh pack block starts embed_excluded=true; pack is damped, not excluded")
		}
		// Raw UPDATE by necessity: plays the direct SQL re-type (psql/older
		// binary) that the trigger order must normalise to type=pack without
		// letting trg_block_embed_excluded fire on the named type.
		if _, err := pool.Exec(ctx,
			`UPDATE context_blocks SET type_name = 'checkpoint', type_source = 'manual' WHERE id = $1`, id); err != nil {
			t.Fatalf("raw re-type: %v", err)
		}
		var typeName string
		if err := pool.QueryRow(ctx,
			`SELECT type_name, embed_excluded FROM context_blocks WHERE id = $1`, id).Scan(&typeName, &excluded); err != nil {
			t.Fatalf("read back: %v", err)
		}
		if typeName != "pack" {
			t.Errorf("type after raw re-type = %q, want pack", typeName)
		}
		if excluded {
			t.Errorf("embed_excluded = true after trg_block_a_pack_type forced type back to pack — trg_block_embed_excluded fired on the raw type (trigger order)")
		}
	})

	// Defense in depth: a marked block reached by guard-resolve keep or
	// the batch resolve must be refused like the other by-id writes, not
	// resolved.
	t.Run("n_GuardResolveProtectsPackMark", func(t *testing.T) {
		flag := func(id string) {
			t.Helper()
			// guard_status is stamped directly: the pack type has
			// guard.check=false, so no guard writer ever flags a pack block;
			// the flagged state is the premise of the defensive resolve probe.
			if _, err := pool.Exec(ctx, `UPDATE context_blocks SET guard_status = 'needs_review' WHERE id = $1`, id); err != nil {
				t.Fatalf("flag marked block: %v", err)
			}
		}
		read := func(id string) (status string, archived bool, resolution *string) {
			t.Helper()
			if err := pool.QueryRow(ctx,
				`SELECT guard_status, is_archived, metadata->>'guard_resolution' FROM context_blocks WHERE id = $1`,
				id).Scan(&status, &archived, &resolution); err != nil {
				t.Fatalf("read back: %v", err)
			}
			return
		}

		keepID := freshMarked(t, "packmark guard resolve keep on marked block")
		flag(keepID)
		if _, err := store.GuardResolve(ctx, pool, keepID, "keep", []string{scope}); !errors.Is(err, store.ErrPackProtected) {
			t.Errorf("GuardResolve keep: err = %v, want ErrPackProtected", err)
		}
		if status, archived, resolution := read(keepID); status != "needs_review" || archived || resolution != nil {
			t.Errorf("marked block touched by GuardResolve keep: status=%q archived=%v resolution=%v", status, archived, resolution)
		}

		for _, resolution := range []string{"keep", "archive"} {
			id := freshMarked(t, "packmark guard batch "+resolution+" on marked block")
			flag(id)
			resolved, skipped, err := store.GuardResolveBatch(ctx, pool, []string{id}, resolution, []string{scope})
			if err != nil {
				t.Fatalf("GuardResolveBatch %s: %v", resolution, err)
			}
			if len(resolved) != 0 {
				t.Errorf("GuardResolveBatch %s resolved %d marked block(s), want 0", resolution, len(resolved))
			}
			if len(skipped) != 1 || skipped[0].ID != id || skipped[0].Reason != "not_found" {
				t.Errorf("GuardResolveBatch %s skipped = %+v, want one not_found (every id accounted for)", resolution, skipped)
			}
			if status, archived, resolutionMeta := read(id); status != "needs_review" || archived || resolutionMeta != nil {
				t.Errorf("marked block touched by batch %s: status=%q archived=%v resolution=%v", resolution, status, archived, resolutionMeta)
			}
		}
	})
}

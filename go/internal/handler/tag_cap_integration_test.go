//go:build integration

// Issue #569: a tag longer than the GIN index's entry limit (idx_context_tags,
// idx_blobs_tags: about 2 700 bytes after compression) failed the write in
// PostgreSQL with 54000 and answered 500 internal — the class reserved for
// server faults, which a client retries and the server logs at ERROR. A tag
// over store.MaxTagBytes is refused before the statement on every path that
// writes tags, as a size cap; a tag at the cap is stored.
//
//	go test -tags=integration ./internal/handler/ -run TestTagOverTheCap -count=1 -v
package handler

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/store"
)

// incompressibleTag is a tag of n bytes that PostgreSQL cannot compress below
// the index entry limit (hex of pseudo-random bytes), so a tag over the cap
// reaches the limit the way a real one does.
func incompressibleTag(n int) string {
	r := rand.New(rand.NewPCG(569, 569))
	b := make([]byte, n/2+1)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return hex.EncodeToString(b)[:n]
}

func TestTagOverTheCapIsRefusedOnEveryWritePath(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newSBFixture(t)
	k := f.key(t, false)
	long := incompressibleTag(8 * store.MaxTagBytes)
	atCap := incompressibleTag(store.MaxTagBytes)
	const want = "Tag exceeds 2000 bytes"

	restStore := func(body map[string]any) (int, map[string]any) {
		return f.restStoreNoFatal(k, body)
	}
	sizeCap := func(t *testing.T, surface string, status int, m map[string]any, wantStatus int) {
		t.Helper()
		msg, _ := m["error"].(string)
		if status != wantStatus || !strings.Contains(msg, want) {
			t.Errorf("%s: status %d, error %q — want %d with %q", surface, status, msg, wantStatus, want)
		}
	}

	t.Run("rest_store", func(t *testing.T) {
		status, m := restStore(sbItem("tagcap-rest", "x", "tags", []string{"ok", long}))
		sizeCap(t, "POST /api/store", status, m, http.StatusRequestEntityTooLarge)
		if code, _ := m["code"].(string); code != "size_cap" {
			t.Errorf("POST /api/store: code %q, want size_cap", code)
		}
		if status, m := restStore(sbItem("tagcap-rest-at-cap", "x", "tags", []string{atCap})); status != http.StatusOK {
			t.Errorf("a tag of %d bytes: status %d (%v), want it stored", len(atCap), status, m)
		}
	})
	t.Run("mcp_store", func(t *testing.T) {
		a := f.mcpCall(t, k, "store", sbItem("tagcap-mcp", "x", "tags", []string{long}))
		if !a.IsError || a.Code != "size_cap" || !strings.Contains(a.Text, want) {
			t.Errorf("MCP store: %+v, want a size_cap refusal with %q", a, want)
		}
	})
	t.Run("mcp_store_batch", func(t *testing.T) {
		a := f.mcpCall(t, k, "store_batch", map[string]any{"items": []any{sbItem("tagcap-mcp-batch", "x", "tags", []string{long})}})
		if !a.IsError || a.Code != "size_cap" || !strings.Contains(a.Text, "items[0]: "+want) {
			t.Errorf("MCP store_batch: %+v, want a size_cap refusal with %q", a, "items[0]: "+want)
		}
	})
	t.Run("mcp_blob_store", func(t *testing.T) {
		a := f.mcpCall(t, k, "blob_store", map[string]any{"category": "reference", "title": "tagcap-mcp-blob",
			"filename": "tag.txt", "mime_type": "text/plain", "text": "blob", "tags": []string{long}})
		if !a.IsError || a.Code != "size_cap" || !strings.Contains(a.Text, want) {
			t.Errorf("MCP blob_store: %+v, want a size_cap refusal with %q", a, want)
		}
	})
	// A key with confirm_writes stages its MCP writes as cards: each tool
	// refuses the tag before its card is written, so nothing is left to
	// confirm (the closing check counts the cards as well).
	t.Run("staged_arms", func(t *testing.T) {
		kc := f.key(t, true)
		staged := f.seed(t, "tagcap-staged-seed", "seed")
		var before, after int
		countCards := func(n *int) {
			t.Helper()
			if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_pending_writes WHERE api_key_id = $1`, kc.id).Scan(n); err != nil {
				t.Fatalf("count cards: %v", err)
			}
		}
		countCards(&before)
		for _, c := range []struct {
			tool string
			args map[string]any
			code string
		}{
			{"store", sbItem("tagcap-staged", "x", "tags", []string{long}), "size_cap"},
			{"store_batch", map[string]any{"items": []any{sbItem("tagcap-staged-batch", "x", "tags", []string{long})}}, "size_cap"},
			{"blob_store", map[string]any{"category": "reference", "title": "tagcap-staged-blob",
				"filename": "tag.txt", "mime_type": "text/plain", "text": "blob", "tags": []string{long}}, "size_cap"},
			// The update tool answers its caps without a code (errcode.go).
			{"update", map[string]any{"id": staged, "tags": []string{long}}, ""},
		} {
			a := f.mcpCall(t, kc, c.tool, c.args)
			if !a.IsError || a.Code != c.code || !strings.Contains(a.Text, want) {
				t.Errorf("MCP %s on a confirm_writes key: %+v, want a refusal with code %q and %q", c.tool, a, c.code, want)
			}
		}
		countCards(&after)
		if after != before {
			t.Errorf("cards of the confirm_writes key: %d before, %d after — want no card for a refused write", before, after)
		}
	})
	// The cap counts bytes, not characters: "ä" is two bytes of UTF-8.
	t.Run("multibyte_edge", func(t *testing.T) {
		km := f.key(t, false)
		if status, m := f.restStoreNoFatal(km, sbItem("tagcap-mb-at-cap", "x", "tags", []string{strings.Repeat("ä", store.MaxTagBytes/2)})); status != http.StatusOK {
			t.Errorf("a tag of %d × ä (%d bytes): status %d (%v), want it stored", store.MaxTagBytes/2, store.MaxTagBytes, status, m)
		}
		status, m := f.restStoreNoFatal(km, sbItem("tagcap-mb-over", "x", "tags", []string{strings.Repeat("ä", store.MaxTagBytes/2+1)}))
		sizeCap(t, "POST /api/store (multi-byte tag)", status, m, http.StatusRequestEntityTooLarge)
		if code, _ := m["code"].(string); code != "size_cap" {
			t.Errorf("POST /api/store (multi-byte tag): code %q, want size_cap", code)
		}
	})
	t.Run("rest_batch_store_item", func(t *testing.T) {
		status, m := f.rest(t, k, sbItems(sbItem("tagcap-batch", "x", "tags", []string{long})))
		sizeCap(t, "POST /api/store/batch (store item)", status, m, http.StatusRequestEntityTooLarge)
	})
	id := f.seed(t, "tagcap-seed", "seed")
	t.Run("rest_batch_update_item", func(t *testing.T) {
		status, m := f.rest(t, k, sbItems(map[string]any{"id": id, "tags": []string{long}}))
		sizeCap(t, "POST /api/store/batch (update item)", status, m, http.StatusRequestEntityTooLarge)
	})
	t.Run("mcp_update", func(t *testing.T) {
		a := f.mcpCall(t, k, "update", map[string]any{"id": id, "tags": []string{long}})
		if !a.IsError || !strings.Contains(a.Text, want) {
			t.Errorf("MCP update: %+v, want a refusal with %q", a, want)
		}
	})
	manage := func(t *testing.T, body map[string]any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/manage", bytes.NewReader(raw)).WithContext(k.ctx)
		rec := httptest.NewRecorder()
		NewManageHandler(f.pool, f.cfg, nil, nil, nil, nil, nil, f.reg).HandleManage(rec, req)
		var m map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatalf("decode /api/manage answer %q: %v", rec.Body.String(), err)
		}
		return rec.Code, m
	}
	t.Run("manage_update", func(t *testing.T) {
		status, m := manage(t, map[string]any{"action": "update", "id": id, "data": map[string]any{"tags": []string{long}}})
		sizeCap(t, "manage update", status, m, http.StatusRequestEntityTooLarge)
	})
	t.Run("ingest", func(t *testing.T) {
		raw, _ := json.Marshal(map[string]any{"chunks": []map[string]any{{
			"category": "learnings", "title": "tagcap-ingest", "content": "x", "tags": []string{long},
		}}})
		req := httptest.NewRequest(http.MethodPost, "/api/ingest", bytes.NewReader(raw)).WithContext(k.ctx)
		rec := httptest.NewRecorder()
		NewIngestHandler(f.pool, f.cfg, f.reg).HandleIngest(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		if msg, _ := m["error"].(string); rec.Code != http.StatusBadRequest || !strings.Contains(msg, "chunk[0]: tag exceeds 2000 bytes") {
			t.Errorf("ingest: status %d, error %q — want 400 naming the chunk's tag", rec.Code, msg)
		}
	})
	t.Run("blob_store", func(t *testing.T) {
		body := blobPayload("reference", "tagcap-blob", "tag.bin", "application/octet-stream", []byte("blob"))
		body["tags"] = []string{long}
		status, m := postBlobStore(t, NewBlobHandler(f.pool, f.cfg), blobAR(k.id, "private"), body)
		sizeCap(t, "POST /api/blob/store", status, m, http.StatusRequestEntityTooLarge)
	})
	// The issue writers enforce the tag cap themselves: 422 on manage and
	// an error reply on MCP.
	t.Run("issue_create", func(t *testing.T) {
		status, m := manage(t, map[string]any{"action": "issue-create", "data": map[string]any{"title": "tagcap-issue", "content": "x", "tags": []string{long}}})
		sizeCap(t, "manage issue-create", status, m, http.StatusUnprocessableEntity)
		a := f.mcpCall(t, k, "issue_create", map[string]any{"title": "tagcap-issue-mcp", "content": "x", "tags": []string{long}})
		if !a.IsError || !strings.Contains(a.Text, want) {
			t.Errorf("MCP issue_create: %+v, want a refusal with %q", a, want)
		}
	})
	t.Run("issue_update", func(t *testing.T) {
		status, m := manage(t, map[string]any{"action": "issue-create", "data": map[string]any{"title": "tagcap-issue-seed", "content": "x"}})
		if status != http.StatusOK {
			t.Fatalf("seed issue: %d %v", status, m)
		}
		issue, _ := m["issue"].(map[string]any)
		issueID, _ := issue["id"].(string)
		if issueID == "" {
			t.Fatalf("seed issue answer carries no issue.id: %v", m)
		}
		status, m = manage(t, map[string]any{"action": "issue-update", "id": issueID, "data": map[string]any{"tags": []string{long}}})
		sizeCap(t, "manage issue-update", status, m, http.StatusUnprocessableEntity)
	})

	// A tag that compresses under the index's entry limit was stored before
	// the cap: the cap holds whatever a tag compresses to.
	t.Run("compressible", func(t *testing.T) {
		flat := strings.Repeat("a", 4*store.MaxTagBytes)
		status, m := restStore(sbItem("tagcap-compressible", "x", "tags", []string{flat}))
		sizeCap(t, "POST /api/store (compressible tag)", status, m, http.StatusRequestEntityTooLarge)
		if a := f.mcpCall(t, k, "update", map[string]any{"id": id, "tags": []string{flat}}); !a.IsError || !strings.Contains(a.Text, want) {
			t.Errorf("MCP update (compressible tag): %+v, want a refusal with %q", a, want)
		}
		body := blobPayload("reference", "tagcap-blob-compressible", "tag.bin", "application/octet-stream", []byte("blob"))
		body["tags"] = []string{flat}
		status, m = postBlobStore(t, NewBlobHandler(f.pool, f.cfg), blobAR(k.id, "private"), body)
		sizeCap(t, "POST /api/blob/store (compressible tag)", status, m, http.StatusRequestEntityTooLarge)
	})

	// What the refused writes carried is nowhere: no block or blob holds a
	// tag over the cap, and no card waits to write one.
	var blocks, blobs, cards int
	if err := f.pool.QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM context_blocks WHERE EXISTS (SELECT 1 FROM unnest(tags) t WHERE octet_length(t) > $1)),
		(SELECT count(*) FROM context_blobs WHERE EXISTS (SELECT 1 FROM unnest(tags) t WHERE octet_length(t) > $1)),
		(SELECT count(*) FROM context_pending_writes p
		  WHERE EXISTS (SELECT 1 FROM jsonb_array_elements_text(COALESCE(p.payload->'tags', '[]'::jsonb)) t WHERE octet_length(t) > $1)
		     OR EXISTS (SELECT 1 FROM jsonb_array_elements(COALESCE(p.payload->'items', '[]'::jsonb)) i,
		                              jsonb_array_elements_text(COALESCE(i->'tags', '[]'::jsonb)) t WHERE octet_length(t) > $1))`,
		store.MaxTagBytes).Scan(&blocks, &blobs, &cards); err != nil {
		t.Fatalf("count: %v", err)
	}
	if blocks+blobs+cards != 0 {
		t.Errorf("a tag over the cap is stored or staged: %d block(s), %d blob(s), %d card(s)", blocks, blobs, cards)
	}
}

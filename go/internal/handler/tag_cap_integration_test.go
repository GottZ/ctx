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

	// Neither table should contain a tag over the byte cap.
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM context_blocks WHERE EXISTS (SELECT 1 FROM unnest(tags) t WHERE octet_length(t) > $1)) +
		(SELECT count(*) FROM context_blobs WHERE EXISTS (SELECT 1 FROM unnest(tags) t WHERE octet_length(t) > $1))`,
		store.MaxTagBytes).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Errorf("%d block(s) or blob(s) carry a tag over the cap", n)
	}
}

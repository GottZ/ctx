//go:build integration

// Issue #569, the confirm of a card staged before the tag cap (see
// tag_cap_integration_test.go for the cap on the write paths themselves).
//
//	go test -tags=integration ./internal/handler/ -run TestTagOverTheCapOnACardStagedBeforeTheCap -count=1 -v
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// TestTagOverTheCapOnACardStagedBeforeTheCap: a card with a tag over the cap
// could be staged before the cap existed, and a card lives for
// writes.confirm_ttl — 600 s by default, for ever at 0. Its confirm runs no
// size gate; the store refuses the write (store.ErrTagOverCap), and both
// confirm surfaces answer the size cap behind the prefix that says the stage
// token is spent, instead of the 500 the tags' index answered (54000).
//
// The cards are written straight into context_pending_writes through
// store.StagePendingWrite, past the stage gates: a stage call refuses such a
// card since the cap, so the test lays down the card a client still holds
// when the cap deploys. The confirm after it runs the production path.
func TestTagOverTheCapOnACardStagedBeforeTheCap(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newSBFixture(t)
	k := f.key(t, true)
	ctx := context.Background()
	long := incompressibleTag(8 * store.MaxTagBytes)
	const spent, want = "the stage token is consumed: ", "Tag exceeds 2000 bytes"

	stage := func(t *testing.T, cw store.CanonicalWrite) string {
		t.Helper()
		hash, canonical, err := cw.PayloadHash()
		if err != nil {
			t.Fatalf("canonicalize: %v", err)
		}
		if _, err := store.StagePendingWrite(ctx, f.pool, k.id, cw.Scope, cw.Op, "mcp", canonical, hash, time.Hour); err != nil {
			t.Fatalf("stage: %v", err)
		}
		return hash
	}
	confirms := map[string]func(t *testing.T, hash string){
		"rest": func(t *testing.T, hash string) {
			raw, _ := json.Marshal(map[string]any{"payload_hash": hash})
			req := httptest.NewRequest(http.MethodPost, "/api/confirm", bytes.NewReader(raw)).WithContext(k.ctx)
			rec := httptest.NewRecorder()
			NewConfirmHandler(f.pool, f.reg).HandleConfirm(rec, req)
			var m map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &m)
			msg, _ := m["error"].(string)
			if code, _ := m["code"].(string); rec.Code != http.StatusRequestEntityTooLarge || code != "size_cap" ||
				!strings.Contains(msg, spent) || !strings.Contains(msg, want) {
				t.Errorf("POST /api/confirm: status %d, code %q, error %q — want 413 size_cap with %q and %q", rec.Code, code, msg, spent, want)
			}
		},
		"mcp": func(t *testing.T, hash string) {
			a := f.mcpCall(t, k, "confirm", map[string]any{"payload_hash": hash})
			if !a.IsError || a.Code != "size_cap" || !strings.Contains(a.Text, spent) || !strings.Contains(a.Text, want) {
				t.Errorf("MCP confirm: %+v, want a size_cap refusal with %q and %q", a, spent, want)
			}
		},
	}
	for surface, confirm := range confirms {
		seed := f.seed(t, "tagcap-card-seed-"+surface, "seed")
		var base time.Time
		if err := f.pool.QueryRow(ctx, `SELECT updated_at FROM context_blocks WHERE id = $1`, seed).Scan(&base); err != nil {
			t.Fatalf("seed updated_at: %v", err)
		}
		cards := map[string]store.CanonicalWrite{
			"store": {Op: "store", Scope: "private", Category: "learnings", Title: "tagcap-card-store-" + surface,
				Content: "x", Tags: []string{long}},
			"update": {Op: "update", ID: seed, Scope: "private", Tags: []string{long}, UpdateFields: []string{"tags"},
				BaseUpdatedAt: base.UTC().Format(time.RFC3339Nano)},
			store.OpBlobStore: {Op: store.OpBlobStore, Scope: "private", Category: "reference", Title: "tagcap-card-blob-" + surface,
				Filename: "tag.bin", MimeType: "application/octet-stream", Data: []byte("blob"), Tags: []string{long}},
			store.OpStoreBatch: {Op: store.OpStoreBatch, Scope: "private", Items: []store.CanonicalWrite{
				{Op: "store", Scope: "private", Category: "learnings", Title: "tagcap-card-batch-ok-" + surface, Content: "x"},
				{Op: "store", Scope: "private", Category: "learnings", Title: "tagcap-card-batch-" + surface, Content: "x", Tags: []string{long}},
			}},
		}
		for op, cw := range cards {
			t.Run(surface+"_"+op, func(t *testing.T) {
				hash := stage(t, cw)
				confirm(t, hash)
				var open int
				if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM context_pending_writes WHERE payload_hash = $1 AND consumed_at IS NULL AND (expires_at IS NULL OR expires_at > now())`, hash).Scan(&open); err != nil {
					t.Fatalf("card: %v", err)
				}
				if open != 0 {
					t.Errorf("the card is still open — the store refused it, the token is spent")
				}
			})
		}
	}

	// Nothing of the cards is written: no block or blob of theirs, and the
	// seeds keep their tags.
	var written, over int
	if err := f.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM context_blocks WHERE title LIKE 'tagcap-card-%' AND title NOT LIKE 'tagcap-card-seed-%') +
		(SELECT count(*) FROM context_blobs WHERE title LIKE 'tagcap-card-%'),
		(SELECT count(*) FROM context_blocks WHERE EXISTS (SELECT 1 FROM unnest(tags) t WHERE octet_length(t) > $1))`,
		store.MaxTagBytes).Scan(&written, &over); err != nil {
		t.Fatalf("count: %v", err)
	}
	if written != 0 || over != 0 {
		t.Errorf("%d block(s) or blob(s) of the cards written, %d block(s) with a tag over the cap — want 0 and 0", written, over)
	}
}

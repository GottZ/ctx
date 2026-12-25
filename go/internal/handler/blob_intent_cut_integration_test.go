//go:build integration

package handler

import (
	"context"
	"encoding/base64"
	"testing"
)

// A blob write whose COMMIT was sent and whose answer was lost may be stored,
// so its intent stays booked: taken back, it left a blob nobody paid for. The
// database is in reach again as soon as the connection is cut, so a take-back
// would succeed; the last case, cut before its COMMIT, shows that it does.
//
//	go test -tags=integration ./internal/handler/ -run TestBlobIntentOfACutWrite -count=1 -v
func TestBlobIntentOfACutWrite(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newCutFixture(t)
	f.proxy.inReach = true
	staging := f.confirmWritesAR(t)
	count := func(t *testing.T, sql string, args ...any) (n int) {
		t.Helper()
		if err := f.direct.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}
	const (
		intents = `SELECT count(*)::int FROM context_access_log WHERE action = 'blob-write'`
		stored  = `SELECT count(*)::int FROM context_blobs WHERE title = $1`
		linked  = `SELECT count(*)::int FROM context_blobs WHERE title = $1 AND context_block_id IS NOT NULL`
		staged  = `SELECT count(*)::int FROM context_pending_writes WHERE op = $1`
	)
	link := func(t *testing.T, title string) map[string]any {
		t.Helper()
		return map[string]any{"id": f.seedBlob(t, title), "context_block_id": f.seedBlock(t, title+" block")}
	}
	for _, tc := range []struct {
		name, landed, arg string
		cut               func(t *testing.T, title string)
	}{
		{"REST store", stored, "", func(t *testing.T, title string) {
			f.cutREST(t, NewBlobHandler(f.pool, f.cfg.Cfg).HandleBlobStore, f.plain, "context_blobs", "/api/blob/store",
				`{"category":"i483","title":"`+title+`","filename":"f","mime_type":"text/plain","file":"`+base64.StdEncoding.EncodeToString([]byte("x"))+`"}`,
				"blob-store: upsert error")
		}},
		{"blob_store", stored, "", func(t *testing.T, title string) {
			f.cutTool(t, nil, "context_blobs", "blob_store", blobArgs(title))
		}},
		{"blob_link", linked, "", func(t *testing.T, title string) {
			f.cutTool(t, nil, "context_blobs", "blob_link", link(t, title))
		}},
		{"staged blob_store", staged, "blob_store", func(t *testing.T, title string) {
			f.cutTool(t, staging, "context_pending_writes", "blob_store", blobArgs(title))
		}},
		{"staged blob_link", staged, "blob_link", func(t *testing.T, title string) {
			f.cutTool(t, staging, "context_pending_writes", "blob_link", link(t, title))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title := "intent cut " + tc.name
			if tc.arg == "" {
				tc.arg = title
			}
			before := count(t, intents)
			tc.cut(t, title)
			f.waitLanded(t, tc.landed, tc.arg)
			if n := count(t, intents) - before; n != 1 {
				t.Errorf("%d intents booked for a write that is stored, want 1", n)
			}
		})
	}
	t.Run("cut before its COMMIT", func(t *testing.T) {
		if _, err := f.direct.Exec(context.Background(), `CREATE TRIGGER i483_in_statement AFTER INSERT ON context_blobs
			FOR EACH ROW EXECUTE FUNCTION i483_hold('context_blobs')`); err != nil {
			t.Fatal(err)
		}
		before := count(t, intents)
		f.cutTool(t, nil, "context_blobs", "blob_store", blobArgs("intent cut early"))
		if n := count(t, stored, "intent cut early"); n != 0 {
			t.Errorf("%d blobs stored by a write cut in its statement", n)
		}
		if n := count(t, intents) - before; n != 0 {
			t.Errorf("%d intents left by a write that stored nothing", n)
		}
	})
}

//go:build integration

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
)

// batchReads counts the first read of the store's batch (its update items'
// blocks), which runs only for a batch the handler let through.
type batchReads struct{ n atomic.Int64 }

func (b *batchReads) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(d.SQL, "SELECT id::text, scope, category, title FROM context_blocks") && strings.Contains(d.SQL, "id = ANY(") {
		b.n.Add(1)
	}
	return ctx
}

func (*batchReads) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestStoreBatchUpdateRefusesAForeignBlockWhereItIsRead (review of #550): an
// update item names its block by an id or by a prefix. The handler's gate
// resolves a prefix within the key's writable scopes and refuses one that
// names a foreign block, before the store is asked; a whole id it hands on, and
// the store's first read refuses that one. The answers are the same, so the
// statements tell which of the two refused.
func TestStoreBatchUpdateRefusesAForeignBlockWhereItIsRead(t *testing.T) {
	f := newSBFixture(t)
	k := f.key(t, false)
	own, foreign := f.seed(t, "gate-own", "own body"), f.seedIn(t, "gate-foreign", "gate-foreign-block", "foreign body")
	reads := &batchReads{}
	pool := wcPool(t, f.pool, reads)
	post := func(id string) (int, string) {
		t.Helper()
		raw, err := json.Marshal(sbItems(sbuUpdate(id, "content", "changed")))
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		NewStoreHandler(pool, f.cfg, f.reg).HandleStoreBatch(rec, httptest.NewRequest("POST", "/api/store/batch", bytes.NewReader(raw)).WithContext(k.ctx))
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		code, _ := m["code"].(string)
		return rec.Code, code
	}
	for _, c := range []struct {
		name, id string
		status   int
		code     string
		reads    int64
	}{
		{"a prefix of a foreign block", foreign[:35], 422, "unknown_block", 0},
		{"the id of a foreign block", foreign, 422, "unknown_block", 1},
		{"a prefix of an own block", own[:35], 200, "", 1},
	} {
		reads.n.Store(0)
		if status, code := post(c.id); status != c.status || code != c.code || reads.n.Load() != c.reads {
			t.Errorf("%s: %d %q after %d reads of the store, want %d %q after %d", c.name, status, code, reads.n.Load(), c.status, c.code, c.reads)
		}
	}
}

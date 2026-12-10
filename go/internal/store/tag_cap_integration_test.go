//go:build integration

// Issue #569: every store function that writes tags refuses a tag over
// store.MaxTagBytes before its statement (store.ErrTagOverCap) and writes
// nothing. The handlers gate the client paths first; this is what a write past
// them meets — a confirm card staged before the cap existed, or a caller added
// later. A tag the tags' GIN index would refuse (incompressible) and one it
// would take (compressible) are refused alike, and a tag at the cap is stored.
//
//	go test -tags=integration -p 1 ./internal/store/ -run TestStoreRefusesATagOverTheCap -count=1 -v
package store_test

import (
	"context"
	"encoding/hex"
	"errors"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/jackc/pgx/v5"
)

// tagCapHex is a tag of n bytes PostgreSQL cannot compress (hex of
// pseudo-random bytes).
func tagCapHex(n int) string {
	r := rand.New(rand.NewPCG(569, 608))
	b := make([]byte, n/2+1)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return hex.EncodeToString(b)[:n]
}

func TestStoreRefusesATagOverTheCap(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const scope = "private"
	scopes := []string{scope}
	src := i236Source(t, pool, scope)
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	types := reg.Snapshot()
	seed, err := store.UpsertBlock(ctx, pool, "learnings", "tagcap-store-seed", "seed", []string{"short"}, nil, scope, false, store.SensitivityWrite{}, "")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	var issue string
	if err := i236Tx(t, pool, func(tx pgx.Tx) error {
		b, err := store.InsertIssueBlock(ctx, tx, store.IssueFields{Scope: scope, Title: "tagcap-issue-seed", Content: "body"}, scopes)
		if err == nil {
			issue = b.ID
		}
		return err
	}); err != nil {
		t.Fatalf("issue seed: %v", err)
	}

	for name, long := range map[string]string{
		"incompressible": tagCapHex(8 * store.MaxTagBytes),
		"compressible":   strings.Repeat("a", store.MaxTagBytes+1),
	} {
		tags := []string{"short", long}
		writes := []struct {
			fn    string
			write func() error
		}{
			{"UpsertBlock", func() error {
				_, err := store.UpsertBlock(ctx, pool, "learnings", "tagcap-upsert-"+name, "x", tags, nil, scope, false, store.SensitivityWrite{}, "")
				return err
			}},
			{"UpsertBlockSupersedes", func() error {
				_, err := store.UpsertBlockSupersedes(ctx, pool, "learnings", "tagcap-supersedes-"+name, "x", tags, nil, scope, false,
					store.SensitivityWrite{}, "", store.SupersedesDeclaration{TargetID: seed.ID, APIKeyID: "tagcap", Types: types})
				return err
			}},
			// The valid item sorts first (batchLockOrder): a refusal inside
			// the transaction would come after its write.
			{"UpsertBlocks, store item", func() error {
				_, err := store.UpsertBlocks(ctx, pool, []store.BatchUpsert{
					{Category: "learnings", Title: "tagcap-batch-a-ok-" + name, Content: "x", Scope: scope},
					{Category: "learnings", Title: "tagcap-batch-" + name, Content: "x", Tags: tags, Scope: scope},
				}, "", nil, nil)
				return err
			}},
			{"UpsertBlocks, update item", func() error {
				_, err := store.UpsertBlocks(ctx, pool, []store.BatchUpsert{
					{Update: &store.BatchUpdate{ID: seed.ID, Data: store.UpdateBlockData{Tags: tags}, WriteScopes: scopes}},
				}, "", nil, nil)
				return err
			}},
			{"UpdateBlock", func() error {
				_, _, err := store.UpdateBlock(ctx, pool, seed.ID, store.UpdateBlockData{Tags: tags}, scopes)
				return err
			}},
			{"InsertChunk", func() error {
				_, err := store.InsertChunk(ctx, pool, src, 0, "ingest", "tagcap-chunk-"+name, "x", tags, nil, scope)
				return err
			}},
			{"UpsertBlob", func() error {
				_, err := store.UpsertBlob(ctx, pool, "reference", "tagcap-blob-"+name, "t.bin", "application/octet-stream", scope, []byte("blob"), tags, nil, "")
				return err
			}},
			{"InsertIssueBlock", func() error {
				return i236Tx(t, pool, func(tx pgx.Tx) error {
					_, err := store.InsertIssueBlock(ctx, tx, store.IssueFields{Scope: scope, Title: "tagcap-issue-" + name, Content: "x", Tags: tags}, scopes)
					return err
				})
			}},
			{"UpdateIssueBlock", func() error {
				return i236Tx(t, pool, func(tx pgx.Tx) error {
					_, err := store.UpdateIssueBlock(ctx, tx, issue, store.IssueUpdate{Tags: tags}, nil, scopes)
					return err
				})
			}},
		}
		for _, w := range writes {
			if err := w.write(); !errors.Is(err, store.ErrTagOverCap) {
				t.Errorf("%s, %s tag of %d bytes: err %v, want store.ErrTagOverCap", w.fn, name, len(long), err)
			}
		}
	}

	// Nothing of the refused writes is stored, the valid item ahead of the
	// refused one in the batch neither.
	var over, written, ahead int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM context_blocks WHERE EXISTS (SELECT 1 FROM unnest(tags) t WHERE octet_length(t) > $1)) +
		(SELECT count(*) FROM context_blobs WHERE EXISTS (SELECT 1 FROM unnest(tags) t WHERE octet_length(t) > $1)),
		(SELECT count(*) FROM context_blocks WHERE title LIKE '%tagcap-%' AND id <> ALL($2::uuid[])) +
		(SELECT count(*) FROM context_blobs WHERE title LIKE 'tagcap-%'),
		(SELECT count(*) FROM context_blocks WHERE title LIKE 'tagcap-batch-a-ok-%')`,
		store.MaxTagBytes, []string{seed.ID, issue}).Scan(&over, &written, &ahead); err != nil {
		t.Fatalf("count: %v", err)
	}
	if over != 0 || written != 0 || ahead != 0 {
		t.Errorf("%d row(s) carry a tag over the cap, %d row(s) of the refused writes exist, %d of them the batch's valid item — want 0, 0 and 0",
			over, written, ahead)
	}

	// A tag at the cap is stored on each of them.
	atCap := []string{tagCapHex(store.MaxTagBytes)}
	if _, err := store.UpsertBlock(ctx, pool, "learnings", "at-cap-upsert", "x", atCap, nil, scope, false, store.SensitivityWrite{}, ""); err != nil {
		t.Errorf("UpsertBlock at the cap: %v", err)
	}
	if _, _, err := store.UpdateBlock(ctx, pool, seed.ID, store.UpdateBlockData{Tags: atCap}, scopes); err != nil {
		t.Errorf("UpdateBlock at the cap: %v", err)
	}
	if _, err := store.InsertChunk(ctx, pool, src, 1, "ingest", "at-cap-chunk", "x", atCap, nil, scope); err != nil {
		t.Errorf("InsertChunk at the cap: %v", err)
	}
	if _, err := store.UpsertBlob(ctx, pool, "reference", "at-cap-blob", "t.bin", "application/octet-stream", scope, []byte("blob"), atCap, nil, ""); err != nil {
		t.Errorf("UpsertBlob at the cap: %v", err)
	}
	if err := i236Tx(t, pool, func(tx pgx.Tx) error {
		_, err := store.InsertIssueBlock(ctx, tx, store.IssueFields{Scope: scope, Title: "at-cap-issue", Content: "x", Tags: atCap}, scopes)
		return err
	}); err != nil {
		t.Errorf("InsertIssueBlock at the cap: %v", err)
	}
	if err := i236Tx(t, pool, func(tx pgx.Tx) error {
		_, err := store.UpdateIssueBlock(ctx, tx, issue, store.IssueUpdate{Tags: atCap}, nil, scopes)
		return err
	}); err != nil {
		t.Errorf("UpdateIssueBlock at the cap: %v", err)
	}
	var atBlocks, atBlobs int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM context_blocks WHERE EXISTS (SELECT 1 FROM unnest(tags) t WHERE octet_length(t) = $1)),
		(SELECT count(*) FROM context_blobs WHERE EXISTS (SELECT 1 FROM unnest(tags) t WHERE octet_length(t) = $1))`,
		store.MaxTagBytes).Scan(&atBlocks, &atBlobs); err != nil {
		t.Fatalf("count at the cap: %v", err)
	}
	if atBlocks != 5 || atBlobs != 1 {
		t.Errorf("%d block(s) and %d blob(s) carry a tag of %d bytes — want 5 (upsert, update, chunk, issue insert, issue update) and 1",
			atBlocks, atBlobs, store.MaxTagBytes)
	}
}

// TestStoreBatchRefusesATagOverTheCapBeforeItsTransaction: a store item of a
// batch with a tag over the cap is refused before the batch's transaction, as
// an update item is (prepareBatch). The pool sends no statement, so the valid
// items ahead of it in the batch's order are neither written nor rolled back.
func TestStoreBatchRefusesATagOverTheCapBeforeItsTransaction(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := context.Background()
	const scope = "private"
	seed, err := store.UpsertBlock(ctx, pool, "learnings", "tagcap-tx-seed", "seed", nil, nil, scope, false, store.SensitivityWrite{}, "")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	var counter ubCounter
	actor := ubActor(t, dsn, "tagcap-batch-tx", &counter)
	long := []string{tagCapHex(8 * store.MaxTagBytes)}
	valid := func(title string) store.BatchUpsert {
		return store.BatchUpsert{Category: "learnings", Title: title, Content: "x", Scope: scope}
	}
	for _, c := range []struct {
		name string
		last store.BatchUpsert
	}{
		{"store item", store.BatchUpsert{Category: "learnings", Title: "tagcap-tx-c", Content: "x", Tags: long, Scope: scope}},
		{"update item", store.BatchUpsert{Update: &store.BatchUpdate{ID: seed.ID, Data: store.UpdateBlockData{Tags: long}, WriteScopes: []string{scope}}}},
	} {
		before := counter.n.Load()
		_, err := store.UpsertBlocks(ctx, actor, []store.BatchUpsert{valid("tagcap-tx-a"), valid("tagcap-tx-b"), c.last}, "", nil, nil)
		var itemErr *store.BatchItemError
		if !errors.As(err, &itemErr) || itemErr.Index != 2 || !errors.Is(err, store.ErrTagOverCap) {
			t.Errorf("%s over the cap: err %v, want store.ErrTagOverCap at items[2]", c.name, err)
		}
		if sent := counter.n.Load() - before; sent != 0 {
			t.Errorf("%s over the cap: %d statement(s) sent before the refusal, want none", c.name, sent)
		}
	}
	var written int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks WHERE title IN ('tagcap-tx-a', 'tagcap-tx-b', 'tagcap-tx-c')`).Scan(&written); err != nil {
		t.Fatalf("count: %v", err)
	}
	if written != 0 {
		t.Errorf("%d block(s) of the refused batches exist, want 0", written)
	}
}

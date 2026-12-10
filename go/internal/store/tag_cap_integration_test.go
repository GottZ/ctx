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
			{"UpsertBlocks, store item", func() error {
				_, err := store.UpsertBlocks(ctx, pool, []store.BatchUpsert{
					{Category: "learnings", Title: "tagcap-batch-ok-" + name, Content: "x", Scope: scope},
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
		}
		for _, w := range writes {
			if err := w.write(); !errors.Is(err, store.ErrTagOverCap) {
				t.Errorf("%s, %s tag of %d bytes: err %v, want store.ErrTagOverCap", w.fn, name, len(long), err)
			}
		}
	}

	// Nothing of the refused writes is stored: the batch's other item neither.
	var over, written int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM context_blocks WHERE EXISTS (SELECT 1 FROM unnest(tags) t WHERE octet_length(t) > $1)) +
		(SELECT count(*) FROM context_blobs WHERE EXISTS (SELECT 1 FROM unnest(tags) t WHERE octet_length(t) > $1)),
		(SELECT count(*) FROM context_blocks WHERE title LIKE 'tagcap-%' AND id <> $2) +
		(SELECT count(*) FROM context_blobs WHERE title LIKE 'tagcap-%')`,
		store.MaxTagBytes, seed.ID).Scan(&over, &written); err != nil {
		t.Fatalf("count: %v", err)
	}
	if over != 0 || written != 0 {
		t.Errorf("%d row(s) carry a tag over the cap, %d row(s) of the refused writes exist — want 0 and 0", over, written)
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
}

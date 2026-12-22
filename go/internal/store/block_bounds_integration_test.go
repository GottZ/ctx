//go:build integration

// Issue #569: the bound on a block's metadata is decided on the document the
// write's statement merged into, so writers of one block that run at the same
// time cannot pass it together — each merge alone would fit what it read.
//
//	go test -tags=integration -p 1 ./internal/store/ -run TestBlockMetadataBoundHoldsBesideOtherWriters -count=1 -v
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestBlockMetadataBoundHoldsBesideOtherWriters(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	const maxBytes, writers = 4096, 16
	ctx := store.WithBlockBounds(context.Background(), store.BlockBounds{MetadataBytes: maxBytes})
	pad := strings.Repeat("m", 1000) // four such keys fit, a fifth does not
	upsert := func(ctx context.Context, title string, md map[string]any) error {
		_, err := store.UpsertBlock(ctx, pool, "learnings", title, "the same content", nil, md, "private", false, store.SensitivityWrite{}, "")
		return err
	}
	for name, write := range map[string]func(title, id string, md map[string]any) error{
		// The identity does not exist: every writer may be its first create.
		"first stores": func(title, _ string, md map[string]any) error { return upsert(ctx, title, md) },
		"updates": func(_, id string, md map[string]any) error {
			_, _, err := store.UpdateBlock(ctx, pool, id, store.UpdateBlockData{MetadataMerge: md}, []string{"private"})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			title, id := "bounds beside "+name, ""
			if name == "updates" {
				if err := upsert(ctx, title, nil); err != nil {
					t.Fatalf("seed: %v", err)
				}
				if err := pool.QueryRow(ctx, `SELECT id::text FROM context_blocks WHERE title = $1`, title).Scan(&id); err != nil {
					t.Fatalf("seed id: %v", err)
				}
			}
			start := make(chan struct{})
			errs := make([]error, writers)
			var wg sync.WaitGroup
			for i := range writers {
				wg.Go(func() {
					<-start
					errs[i] = write(title, id, map[string]any{fmt.Sprintf("k%02d", i): pad})
				})
			}
			close(start)
			wg.Wait()
			stored := 0
			for i, err := range errs {
				var bound *store.BlockBoundError
				switch {
				case err == nil:
					stored++
				case !errors.As(err, &bound) || bound.Field != "metadata" || bound.Max != maxBytes || bound.Bytes <= maxBytes:
					t.Errorf("writer %d: %v, want nil or the metadata bound's refusal", i, err)
				}
			}
			var md map[string]any
			if err := pool.QueryRow(ctx, `SELECT metadata FROM context_blocks WHERE title = $1`, title).Scan(&md); err != nil {
				t.Fatalf("read: %v", err)
			}
			raw, _ := json.Marshal(md)
			if len(raw) > maxBytes || len(md) != 4 || stored != 4 {
				t.Errorf("%d writes stored, the block holds %d keys in %d bytes — want the 4 that fit %d", stored, len(md), len(raw), maxBytes)
			}
		})
	}
}

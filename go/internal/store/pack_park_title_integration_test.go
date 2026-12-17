//go:build integration

// The old park title ("pack-import-park-<row uuid>") was
// predictable from a readable block id, so a client block in the same scope
// and category could occupy it and make every swap/chain window roll back on
// uq_context_category_title_scope. The park title now carries a random nonce
// per row/transaction, so the client block is just another unrelated row.
package store_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func r32SHA(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

func r32Manifest(t *testing.T, entries []packfmt.ManifestEntry) string {
	t.Helper()
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestPackParkTitleCarriesRandomNonce_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const (
		scope = "acme:pack-r32park"
		name  = "r32park"
	)
	shaA1, shaB1 := r32SHA("a v1"), r32SHA("b v1")
	shaA2, shaB2 := r32SHA("a v2"), r32SHA("b v2")
	entries1 := []packfmt.ManifestEntry{
		{File: "blocks/0001-a.md", SHA256: shaA1},
		{File: "blocks/0002-b.md", SHA256: shaB1},
	}
	entries2 := []packfmt.ManifestEntry{
		{File: "blocks/0001-a.md", SHA256: shaA2},
		{File: "blocks/0002-b.md", SHA256: shaB2},
	}
	begin1, err := store.BeginPackImport(ctx, pool, store.PackBeginInput{
		Scope: scope, Name: name, Version: 1, ManifestSHA256: r32Manifest(t, entries1),
		Manifest: entries1, WindowsTotal: 1, BlocksExpected: 2, Sensitivity: "internal",
	})
	if err != nil || begin1.Refusal != nil || begin1.UUID == "" {
		t.Fatalf("begin open pack import: %+v err=%v", begin1, err)
	}
	uuid := begin1.UUID
	sens := store.SensitivityWrite{Value: backends.SensInternal, Manual: true}
	mark1 := store.PackMark{Name: name, UUID: uuid, Version: 1, ManifestSHA256: r32Manifest(t, entries1)}
	a1 := store.ImportBlock{File: "blocks/0001-a.md", SHA256: shaA1, PackID: "a",
		Category: "reference", Title: "Alpha", Content: "alpha v1", Scope: scope}
	b1 := store.ImportBlock{File: "blocks/0002-b.md", SHA256: shaB1, PackID: "b",
		Category: "reference", Title: "Beta", Content: "beta v1", Scope: scope}
	res, err := store.ImportBlocks(ctx, pool, mark1, sens, []store.ImportBlock{a1, b1}, entries1, nil)
	if err != nil {
		t.Fatalf("v1 import: %v", err)
	}
	if len(res) != 2 || res[0].Action != store.ImportCreated || res[1].Action != store.ImportCreated {
		t.Fatalf("v1 results = %+v, want created x2", res)
	}

	// Remember b's row uuid (the old park title used it) and plant a client
	// block on that exact title in the same category and scope.
	var bRowID string
	if err := pool.QueryRow(ctx,
		`SELECT id::text FROM context_blocks
		  WHERE scope = $1 AND NOT is_archived AND metadata->>'pack_uuid' = $2
		    AND metadata->>'pack_id' = 'b'`, scope, uuid).Scan(&bRowID); err != nil {
		t.Fatalf("read b row id: %v", err)
	}
	oldParkTitle := "pack-import-park-" + bRowID
	if _, err := store.UpsertBlock(ctx, pool, "reference", oldParkTitle, "client occupant", nil, nil, scope, true,
		store.SensitivityWrite{}, "knowledge"); err != nil {
		t.Fatalf("seed client block on old park title: %v", err)
	}

	// Version 2 swaps the two titles inside ONE window (the park path): the
	// real begin writer advances the import row.
	begin2, err := store.BeginPackImport(ctx, pool, store.PackBeginInput{
		Scope: scope, Name: name, Version: 2, ManifestSHA256: r32Manifest(t, entries2),
		Manifest: entries2, WindowsTotal: 1, BlocksExpected: 2, Sensitivity: "internal",
	})
	if err != nil || begin2.Refusal != nil || begin2.UUID != uuid {
		t.Fatalf("advance import row to v2: %+v err=%v, want uuid %s", begin2, err, uuid)
	}
	mark2 := store.PackMark{Name: name, UUID: uuid, Version: 2, ManifestSHA256: r32Manifest(t, entries2)}
	a2 := store.ImportBlock{File: "blocks/0001-a.md", SHA256: shaA2, PackID: "a",
		Category: "reference", Title: "Beta", Content: "alpha v2", Scope: scope}
	b2 := store.ImportBlock{File: "blocks/0002-b.md", SHA256: shaB2, PackID: "b",
		Category: "reference", Title: "Alpha", Content: "beta v2", Scope: scope}
	res, err = store.ImportBlocks(ctx, pool, mark2, sens, []store.ImportBlock{a2, b2}, entries2, nil)
	if err != nil {
		t.Fatalf("v2 swap: %v (a predictable park title must not collide with a client block)", err)
	}
	if len(res) != 2 || res[0].Action != store.ImportUpdated || res[1].Action != store.ImportUpdated {
		t.Fatalf("v2 results = %+v, want updated x2", res)
	}

	rows, err := pool.Query(ctx,
		`SELECT COALESCE(metadata->>'pack_id', ''), title
		   FROM context_blocks WHERE scope = $1 AND NOT is_archived`, scope)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	live := 0
	for rows.Next() {
		var id, title string
		if err := rows.Scan(&id, &title); err != nil {
			t.Fatal(err)
		}
		live++
		if id != "" {
			got[id] = title
		} else if title != oldParkTitle {
			t.Fatalf("client block title = %q, want %q untouched", title, oldParkTitle)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if live != 3 {
		t.Fatalf("live rows = %d, want 3 (two pack rows + client occupant)", live)
	}
	if got["a"] != "Beta" || got["b"] != "Alpha" {
		t.Fatalf("pack titles = %v, want a=Beta b=Alpha", got)
	}
}

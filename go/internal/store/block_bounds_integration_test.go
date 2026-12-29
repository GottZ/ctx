//go:build integration

// Issue #569: the bound on a block's metadata is decided on the document the
// write's statement merged into, so writers of one block that run at the same
// time cannot pass it together — each merge alone would fit what it read.
//
//	go test -tags=integration -p 1 ./internal/store/ -run TestBlockMetadataBoundHoldsBesideOtherWriters -count=1 -v
package store_test

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/derived"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestBlockBoundsCountAsPostgreSQL: Go counts a document before a statement
// (a new block, a card), PostgreSQL inside it (a write over a row). Both count
// the text jsonb prints, less the keys ctx writes itself — a number with a
// large exponent takes its digits, which made 4 KB of JSON 180 KB of text
// (review of PR #804).
func TestBlockBoundsCountAsPostgreSQL(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	var number func() float64
	rnd := rand.New(rand.NewPCG(804, 569)) //nolint:gosec // a fixed sequence of test documents
	number = func() float64 {
		switch v := math.Float64frombits(rnd.Uint64()); {
		case math.IsNaN(v) || math.IsInf(v, 0):
			return number()
		case rnd.IntN(2) == 0:
			return math.Round(v)
		default:
			return v
		}
	}
	docs := []map[string]any{
		nil, {}, {"": nil}, {"a": map[string]any{}, "b": []any{}},
		{"a": 1e308, "b": -1e308, "c": 1e-300, "d": 5e-324, "e": 1.5e21, "f": -2.5e-7},
		{"a": 0.0, "b": math.Copysign(0, -1), "c": 0.05, "d": -0.1, "e": 120.0, "f": 12.5, "g": 1e20, "h": 1e21},
		{"a": "<>&\"\\/ \b\f\n\r\t\x01\x1f\x7f ä€😀 \u2028\u2029 \ufffd \\u2028", "ü": "1e308", "x,y:z": []any{true, false, nil, "a,b:c"}},
		{"a": int64(math.MaxInt64), "b": int64(math.MinInt64), "c": map[string]any{"d": []any{map[string]any{"e": []any{1.0, 2.0}}}}},
		{"guard_status": "clean", "guard_verdict": map[string]any{"a": 1.0}, "a": "b"},
		{"sensitivity_detector": map[string]any{"kind": "jwt", "reason": "r"}, "sensitivity_audit": map[string]any{"by": ""}, "local_seq": 7.0, "author": "anon"},
		{"sensitivity_detector": strings.Repeat("x", 400), "sensitivity_audit": strings.Repeat("x", 400), "local_seq": 1e30, "author": "anne"},
		{"labels": []any{"bug"}, "assignees": []any{}, "milestone": "v1", "forge": map[string]any{"number": 5.0}, "forge_state": "open", "truncated": false, "truncated_fields": []any{"labels"}, "x": "local"},
	}
	for range 200 {
		doc := map[string]any{}
		for i := range 1 + rnd.IntN(6) {
			doc[fmt.Sprint("k", i)] = []any{number(), fmt.Sprint(number()), string(rune(rnd.IntN(0xd7ff) + 1))}
		}
		docs = append(docs, doc)
	}
	for _, doc := range docs {
		tags := []string{}
		for k := range doc {
			tags = append(tags, k)
		}
		var got [3]int
		if err := pool.QueryRow(context.Background(), store.BlockSizesSQL("$1::text[]", "$2::jsonb"), tags, doc).Scan(&got[0], &got[1], &got[2]); err != nil {
			t.Fatalf("%v: %v", doc, err)
		}
		if want := store.BlockSizesOf(tags, doc); got != want {
			t.Errorf("tags, metadata and its local part: Go counts %v bytes, PostgreSQL %v: %v", want, got, doc)
		}
	}
}

// TestRefusedOverABoundWritesNothing: a write over a bound is refused before
// a row version is written, on every statement that can meet one — decided
// after the write and rolled back, 30 refusals of 1 MB had cost 67 MB of WAL
// and 62 MB of table, booked on no budget (review of PR #804). The relation
// is measured, whose pages a rolled back version keeps.
func TestRefusedOverABoundWritesNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	noise := func(n int) string { // does not compress: what TOAST stores is what the value takes
		raw := make([]byte, n/2)
		_, _ = crand.Read(raw)
		return hex.EncodeToString(raw)
	}
	const half = 200_000
	bounded := store.WithBlockBounds(ctx, store.BlockBounds{TagsBytes: 1000, MetadataBytes: 2*half - 1000})
	seed := func(title, content string) *store.Block {
		b, err := store.UpsertBlock(ctx, pool, "learnings", title, content, nil, map[string]any{"a": noise(half)}, "private", false, store.SensitivityWrite{}, "")
		if err != nil {
			t.Fatalf("seed %s: %v", title, err)
		}
		return b
	}
	block := seed("refused block", "the same content")
	var src, chunkID string
	if err := pool.QueryRow(ctx, `INSERT INTO context_sources (file_path, file_hash, scope) VALUES ('r.md', 'r', 'private') RETURNING id::text`).Scan(&src); err != nil {
		t.Fatalf("source: %v", err)
	}
	chunk := func(ctx context.Context, md map[string]any) error {
		b, err := store.InsertChunk(ctx, pool, src, 0, "learnings", "refused chunk", "chunk", nil, md, "private")
		if err == nil {
			chunkID = b.ID
		}
		return err
	}
	if err := chunk(ctx, map[string]any{"a": noise(half)}); err != nil {
		t.Fatalf("seed chunk: %v", err)
	}
	inTx := func(fn func(tx pgx.Tx) error) error { return pgx.BeginFunc(ctx, pool, fn) }
	var issue *store.Block
	if err := inTx(func(tx pgx.Tx) (err error) {
		issue, err = store.InsertIssueBlock(ctx, tx, store.IssueFields{Title: "refused issue", Content: "x", Scope: "private", Metadata: map[string]any{"a": noise(half)}}, []string{"private"})
		return err
	}); err != nil {
		t.Fatalf("seed issue: %v", err)
	}
	private := []string{"private"}
	writes := map[string]func(md map[string]any) error{
		"upsert, merged": func(md map[string]any) error {
			_, err := store.UpsertBlock(bounded, pool, "learnings", block.Title, block.Content, nil, md, "private", false, store.SensitivityWrite{}, "")
			return err
		},
		"upsert declaring a supersedes": func(md map[string]any) error {
			_, err := store.UpsertBlockSupersedes(bounded, pool, "learnings", block.Title, block.Content, nil, md, "private", false, store.SensitivityWrite{}, "",
				store.SupersedesDeclaration{TargetID: seedTarget(t, pool), Types: rsRegistry(t, pool)})
			return err
		},
		"batch, both forms": func(md map[string]any) error {
			_, err := store.UpsertBlocks(bounded, pool, []store.BatchUpsert{{Update: &store.BatchUpdate{ID: block.ID, WriteScopes: private,
				Data: store.UpdateBlockData{MetadataMerge: md}}}}, "", nil, nil)
			if err == nil {
				return nil
			}
			_, err = store.UpsertBlocks(bounded, pool, []store.BatchUpsert{{Category: "learnings", Title: block.Title, Content: block.Content, Scope: "private", Metadata: md}}, "", nil, nil)
			return err
		},
		"update, merged": func(md map[string]any) error {
			_, _, err := store.UpdateBlock(bounded, pool, block.ID, store.UpdateBlockData{MetadataMerge: md}, private)
			return err
		},
		"issue update": func(md map[string]any) error {
			return inTx(func(tx pgx.Tx) error {
				_, err := store.UpdateIssueBlock(bounded, tx, issue.ID, store.IssueUpdate{Metadata: md}, nil, private)
				return err
			})
		},
		"chunk": func(md map[string]any) error {
			return chunk(bounded, map[string]any{"b": md["b"], "c": noise(half)})
		},
	}
	size := func() (n int64) {
		if err := pool.QueryRow(ctx, `SELECT pg_total_relation_size('context_blocks')`).Scan(&n); err != nil {
			t.Fatalf("size: %v", err)
		}
		return n
	}
	for name, write := range writes {
		before := size()
		for range 5 {
			var bound *store.BlockBoundError
			if err := write(map[string]any{"b": noise(half)}); !errors.As(err, &bound) || bound.Field != "metadata" || bound.Bytes < 2*half {
				t.Fatalf("%s: %v, want the refusal of the metadata", name, err)
			}
		}
		if grown := size() - before; grown > half {
			t.Errorf("%s: 5 refused writes of %d bytes grew the relation by %d", name, half, grown)
		}
	}
	// What the refusals left: every row as it was, and a write that fits passes.
	for id, keys := range map[string]int{block.ID: 1, issue.ID: 2, chunkID: 1} {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM context_blocks, jsonb_object_keys(metadata) WHERE id = $1`, id).Scan(&n); err != nil || n != keys {
			t.Errorf("block %s holds %d keys (%v), want %d", id, n, err, keys)
		}
	}
	for name, write := range writes {
		if err := write(map[string]any{"b": "small"}); name != "chunk" && err != nil {
			t.Errorf("%s of a small value: %v", name, err)
		}
	}
	// A row the caller may not write is a miss, whatever its size.
	if _, _, err := store.UpdateBlock(bounded, pool, block.ID, store.UpdateBlockData{MetadataMerge: map[string]any{"z": noise(2 * half)}}, []string{"elsewhere"}); err != nil {
		t.Errorf("an update outside the write scopes: %v, want the miss (nil, nil)", err)
	}
}

// TestBoundsBesideTheOtherAnswers: a derivative's row answers as one whatever
// the write would make of its size, and a chunk that holds more than the bound
// is ingested again as it is, not with more.
func TestBoundsBesideTheOtherAnswers(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	bounded := store.WithBlockBounds(ctx, store.BlockBounds{MetadataBytes: 1000})
	large := map[string]any{"a": strings.Repeat("m", 900)}
	if _, err := store.UpsertBlock(ctx, pool, "learnings", "a derivative", "derived body", nil, map[string]any{derived.MetadataKey: map[string]any{
		"v": derived.ContractVersion, "stratum": int(derived.StratumDerived), "arm": "bba"}, "b": strings.Repeat("m", 900)},
		"private", true, store.SensitivityWrite{Value: backends.SensInternal, Derived: true}, derived.TypeCatalog); err != nil {
		t.Fatalf("derivative: %v", err)
	}
	if _, err := store.UpsertBlock(bounded, pool, "learnings", "a derivative", "derived body", nil, large, "private", false, store.SensitivityWrite{}, ""); !errors.Is(err, store.ErrProvenanceProtected) {
		t.Errorf("a write over the bound onto a derivative: %v, want ErrProvenanceProtected", err)
	}

	var src string
	if err := pool.QueryRow(ctx, `INSERT INTO context_sources (file_path, file_hash, scope) VALUES ('b.md', 'b', 'private') RETURNING id::text`).Scan(&src); err != nil {
		t.Fatalf("source: %v", err)
	}
	chunk := func(ctx context.Context, n int) error {
		_, err := store.InsertChunk(ctx, pool, src, 0, "learnings", "a chunk", "text", nil, map[string]any{"a": strings.Repeat("m", n)}, "private")
		return err
	}
	if err := chunk(ctx, 2000); err != nil {
		t.Fatalf("chunk: %v", err)
	}
	if err := chunk(bounded, 2000); err != nil {
		t.Errorf("the same chunk again, over the bound: %v", err)
	}
	var bound *store.BlockBoundError
	if err := chunk(bounded, 2001); !errors.As(err, &bound) {
		t.Errorf("a larger one: %v, want the bound's refusal", err)
	}
}

func seedTarget(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	b, err := store.UpsertBlock(context.Background(), pool, "learnings", "refused target", "superseded", nil, nil, "private", false, store.SensitivityWrite{}, "")
	if err != nil {
		t.Fatalf("seed target: %v", err)
	}
	return b.ID
}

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

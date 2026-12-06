//go:build integration

// Achse 02, cluster C-4, the probes beyond the S1 tests
// (manage_get_ids_c4_integration_test.go): refusals before any lookup, the
// entry of a found block is byte for byte the block of a single get, prefixes
// and misses, no existence oracle in the entries or in the read record, and
// one statement reads every block of the request.
//
//	go test -tags=integration -p 1 -count=1 -run '^TestC4' ./cmd/ctxd/
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/handler"
	"github.com/GottZ/ctx/internal/store"
)

// c4Raw decodes an answer into its raw parts.
type c4Raw struct {
	Block  json.RawMessage   `json:"block"`
	Blocks []json.RawMessage `json:"blocks"`
	Code   string            `json:"code"`
}

func c4RawOf(t *testing.T, r c4Resp) c4Raw {
	t.Helper()
	var out c4Raw
	if err := json.Unmarshal([]byte(r.raw), &out); err != nil {
		t.Fatalf("decode %s: %v", r.raw, err)
	}
	return out
}

// c4Reads is the read record of manage get: block id → rows, after every
// queued record has been written.
func (c *c4World) c4Reads(t *testing.T) map[string]int {
	t.Helper()
	ctx := context.Background()
	if err := store.SettleBlockReads(ctx, c.pool); err != nil {
		t.Fatal(err)
	}
	rows, err := c.pool.Query(ctx, `SELECT block_id::text FROM context_access_log WHERE action = $1`, store.ActionManageGet)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out[id]++
	}
	return out
}

// TestC4GetIdsRefusesBeforeAnyLookup: a malformed get with ids is a 400 with
// code invalid_body that books nothing; ids sent as null is no list, and the
// get reads its id exactly as without the key.
func TestC4GetIdsRefusesBeforeAnyLookup(t *testing.T) {
	c := c4Setup(t)
	w1 := c.blocks["work1"]
	for _, tc := range []struct {
		name string
		body map[string]any
		want string
	}{
		{"id beside ids", map[string]any{"action": "get", "id": w1, "ids": []string{w1}}, "exclude each other"},
		{"empty list", map[string]any{"action": "get", "ids": []string{}}, "1 to 16"},
		{"a string", map[string]any{"action": "get", "ids": w1}, "list of block ids"},
		{"a number in the list", map[string]any{"action": "get", "ids": []any{w1, 7}}, "list of block ids"},
		{"include_archived", map[string]any{"action": "get", "ids": []string{w1}, "include_archived": true}, "include_archived"},
		{"unknown field", map[string]any{"action": "get", "ids": []string{w1}, "fields": []string{"nope"}}, "nope"},
		{"window without content", map[string]any{"action": "get", "ids": []string{w1}, "fields": []string{"title"}, "content_limit": 3}, "content"},
	} {
		r := c.do(t, c.w, nil, tc.body)
		if r.status != http.StatusBadRequest || r.body["success"] != false || r.body["code"] != "invalid_body" || !strings.Contains(r.raw, tc.want) {
			t.Errorf("%s: HTTP %d %s, want 400 invalid_body naming %q", tc.name, r.status, r.raw, tc.want)
		}
	}
	if got := c.c4Reads(t); len(got) != 0 {
		t.Errorf("refusals booked reads %v, want none", got)
	}

	plain := c.do(t, c.w, nil, map[string]any{"action": "get", "id": w1})
	withNull := c.do(t, c.w, nil, map[string]any{"action": "get", "id": w1, "ids": nil})
	if plain.status != http.StatusOK || withNull.status != plain.status || withNull.raw != plain.raw {
		t.Errorf("ids null beside id: HTTP %d %s, want the single get's bytes HTTP %d %s", withNull.status, withNull.raw, plain.status, plain.raw)
	}
	if r := c.do(t, c.w, nil, map[string]any{"action": "get", "ids": nil}); r.status != http.StatusBadRequest || !strings.Contains(r.raw, "Missing required field: id") {
		t.Errorf("ids null alone: HTTP %d %s, want the single get's missing-id refusal", r.status, r.raw)
	}
}

// TestC4GetIdsEntryIsTheSingleGetsBlock: a found entry is byte for byte the
// "block" a single get answers for the id — with the whole block, and with
// fields and a content window, which apply to every entry. The guard's
// guard_matched_id is redacted when it names a block the reader does not see
// (work1 → private) and kept when it does (work2 → work1), as on every raw
// read path; the guard writes the key, a client cannot, so it is set here
// directly.
func TestC4GetIdsEntryIsTheSingleGetsBlock(t *testing.T) {
	c := c4Setup(t)
	for name, matched := range map[string]string{"work1": "private", "work2": "work1"} {
		if _, err := c.pool.Exec(context.Background(),
			`UPDATE context_blocks SET metadata = coalesce(metadata, '{}'::jsonb) || jsonb_build_object('guard_matched_id', $2::text) WHERE id = $1`,
			c.blocks[name], c.blocks[matched]); err != nil {
			t.Fatal(err)
		}
	}
	for _, opts := range []map[string]any{
		{},
		{"fields": []string{"title", "content"}, "content_offset": 1, "content_limit": 4},
		{"fields": []string{"scope", "metadata"}},
	} {
		multi := map[string]any{"action": "get", "ids": []string{c.blocks["work1"], c4Missing, c.blocks["granted"], c.blocks["work2"]}}
		for k, v := range opts {
			multi[k] = v
		}
		m := c4RawOf(t, c.do(t, c.w, nil, multi).must(t, "multi get"))
		if len(m.Blocks) != 4 {
			t.Fatalf("opts %v: %d entries, want 4", opts, len(m.Blocks))
		}
		if fields, named := opts["fields"].([]string); !named || slices.Contains(fields, "metadata") {
			if strings.Contains(string(m.Blocks[0]), "guard_matched_id") || !strings.Contains(string(m.Blocks[3]), `"guard_matched_id":"`+c.blocks["work1"]+`"`) {
				t.Errorf("opts %v: guard_matched_id of work1 %s (names private: want redacted), of work2 %s (names work1: want kept)", opts, m.Blocks[0], m.Blocks[3])
			}
		}
		for i, name := range map[int]string{0: "work1", 2: "granted", 3: "work2"} {
			single := map[string]any{"action": "get", "id": c.blocks[name]}
			for k, v := range opts {
				single[k] = v
			}
			s := c4RawOf(t, c.do(t, c.w, nil, single).must(t, "single get"))
			if !bytes.Equal(m.Blocks[i], s.Block) {
				t.Errorf("opts %v: entry %d = %s, want the single get's block %s", opts, i, m.Blocks[i], s.Block)
			}
		}
	}
}

// TestC4GetIdsPrefixesAndMisses: each id resolves as a single get's id does —
// a unique prefix and an id in upper case find the block, a short prefix is
// an invalid_id entry, a prefix of two visible blocks an ambiguous_id entry
// with its matches; text of an id's shape that is no uuid, an archived block,
// a block the key may not read and an id no block has answer the same
// not_found entry. An id asked twice is answered twice and recorded once.
func TestC4GetIdsPrefixesAndMisses(t *testing.T) {
	c := c4Setup(t)
	w1, w2 := c.blocks["work1"], c.blocks["work2"]
	c.do(t, c.kw, nil, map[string]any{"action": "delete", "id": c.blocks["k"]}).must(t, "archive k")
	bad := "zzzzzzzz-zzzz-zzzz-zzzz-zzzzzzzzzzzz"
	asked := []string{w1[:35], strings.ToUpper(w1), "abc", bad, c.blocks["k"], c.blocks["private"], c4Missing, w1}
	r := c.do(t, c.w, nil, map[string]any{"action": "get", "ids": asked}).must(t, "multi get")
	e := c4Entries(t, r)
	if len(e) != len(asked) {
		t.Fatalf("%d entries, want %d", len(e), len(asked))
	}
	for _, i := range []int{0, 1, 7} {
		if e[i].id != w1 || e[i].code != "" {
			t.Errorf("entry %d (%s): %+v, want block %s", i, asked[i], e[i], w1)
		}
	}
	if e[2].id != "abc" || e[2].code != "invalid_id" || !strings.Contains(e[2].err, "at least") {
		t.Errorf("short prefix: %+v, want an invalid_id entry", e[2])
	}
	for _, i := range []int{3, 4, 5, 6} {
		if e[i].id != asked[i] || e[i].code != "not_found" || e[i].err != e[6].err {
			t.Errorf("entry %d (%s): %+v, want the not_found entry of a missing id %+v", i, asked[i], e[i], e[6])
		}
	}
	if got := c.c4Reads(t); len(got) != 1 || got[w1] != 1 {
		t.Errorf("read record %v, want one row for %s", got, w1)
	}

	// Two blocks stored moments apart share the time prefix of their UUIDv7.
	common := 0
	for common < len(w1) && w1[common] == w2[common] {
		common++
	}
	if common < store.MinIDPrefixLen {
		t.Skipf("work1 %s and work2 %s share %d characters, fewer than a prefix needs", w1, w2, common)
	}
	r = c.do(t, c.w, nil, map[string]any{"action": "get", "ids": []string{w1[:common], w2}}).must(t, "ambiguous")
	var amb struct {
		Blocks []struct {
			ID      string `json:"id"`
			Code    string `json:"code"`
			Matches []struct {
				ID string `json:"id"`
			} `json:"matches"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal([]byte(r.raw), &amb); err != nil || len(amb.Blocks) != 2 {
		t.Fatalf("ambiguous answer %s: %v", r.raw, err)
	}
	var got []string
	for _, m := range amb.Blocks[0].Matches {
		got = append(got, m.ID)
	}
	sort.Strings(got)
	// The matches are every live block w sees whose id starts with the
	// prefix — work1 and work2 at least; shared and granted when they were
	// stored within the same time prefix. Never private (w does not read it)
	// nor k (archived above).
	var want []string
	for _, name := range []string{"work1", "work2", "shared", "granted"} {
		if strings.HasPrefix(c.blocks[name], w1[:common]) {
			want = append(want, c.blocks[name])
		}
	}
	sort.Strings(want)
	if amb.Blocks[0].Code != "ambiguous_id" || amb.Blocks[0].ID != w1[:common] || strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("ambiguous prefix: %s, want an ambiguous_id entry matching %v", r.raw, want)
	}
	if amb.Blocks[1].ID != w2 || amb.Blocks[1].Code != "" {
		t.Errorf("entry after the ambiguous one: %s", r.raw)
	}
}

// TestC4NarrowedMissIsTheMissOfAMissingId: under a narrowing, a block of a
// scope the key reads but the narrowing does not name and a granted block
// answer exactly the entry of an id no block has, and only the delivered
// block is recorded.
func TestC4NarrowedMissIsTheMissOfAMissingId(t *testing.T) {
	c := c4Setup(t)
	h := http.Header{}
	h.Set(handler.HeaderReadScopes, "work")
	asked := []string{c.blocks["k"], c.blocks["granted"], c4Missing, c.blocks["work1"], c.blocks["k"][:35], c.blocks["work1"][:35]}
	e := c4Entries(t, c.do(t, c.w, h, map[string]any{"action": "get", "ids": asked}).must(t, "narrowed"))
	if len(e) != len(asked) {
		t.Fatalf("%d entries, want %d", len(e), len(asked))
	}
	for _, i := range []int{0, 1, 2, 4} {
		if e[i].id != asked[i] || e[i].code != e[2].code || e[i].err != e[2].err || e[i].code != "not_found" {
			t.Errorf("entry %d %+v, want the missing id's entry %+v", i, e[i], e[2])
		}
	}
	for _, i := range []int{3, 5} {
		if e[i].id != c.blocks["work1"] || e[i].code != "" {
			t.Errorf("entry %d (%s) %+v, want block work1", i, asked[i], e[i])
		}
	}
	if got := c.c4Reads(t); len(got) != 1 || got[c.blocks["work1"]] != 1 {
		t.Errorf("read record %v, want one row for work1 only", got)
	}
}

// c4Tracer records the SQL text of every statement of the router's pool.
type c4Tracer struct {
	mu  sync.Mutex
	sql []string
}

func (tr *c4Tracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	tr.mu.Lock()
	tr.sql = append(tr.sql, d.SQL)
	tr.mu.Unlock()
	return ctx
}

func (tr *c4Tracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// take returns the statements since the last call that read blocks and that
// read the block-grant set (the read record's insert, which joins blocks, is
// not a read of the request).
func (tr *c4Tracer) take() (blockReads, grantReads []string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for _, s := range tr.sql {
		switch {
		case strings.HasPrefix(strings.TrimSpace(s), "INSERT"):
		case strings.Contains(s, "FROM context_blocks"):
			blockReads = append(blockReads, s)
		case strings.Contains(s, "FROM context_block_grants"):
			grantReads = append(grantReads, s)
		}
	}
	tr.sql = nil
	return blockReads, grantReads
}

// TestC4GetIdsReadsAllBlocksWithOneStatement: 16 full ids — found, missing,
// foreign and granted — cost one statement that reads blocks, besides the
// block-grant set (none under a narrowing); a single get costs one per id.
func TestC4GetIdsReadsAllBlocksWithOneStatement(t *testing.T) {
	tr := &c4Tracer{}
	c := c4SetupTraced(t, tr)
	ids := []string{c.blocks["work1"], c.blocks["shared"], c.blocks["k"], c.blocks["granted"], c.blocks["private"], c.blocks["work2"]}
	for len(ids) < maxIDsForTest {
		ids = append(ids, c4Missing)
	}
	for _, tc := range []struct {
		name   string
		header string
		grants int
	}{
		{"unnarrowed", "", 1},
		{"narrowed", "work,shared,default:k", 0},
	} {
		h := http.Header{}
		if tc.header != "" {
			h.Set(handler.HeaderReadScopes, tc.header)
		}
		_ = store.SettleBlockReads(context.Background(), c.pool)
		tr.take()
		c.do(t, c.w, h, map[string]any{"action": "get", "ids": ids}).must(t, tc.name)
		blocks, grants := tr.take()
		if len(blocks) != 1 || len(grants) != tc.grants {
			t.Errorf("%s: %d block reads, %d grant reads, want 1 and %d:\n%s", tc.name, len(blocks), len(grants), tc.grants, strings.Join(blocks, "\n---\n"))
		}
	}
	c.do(t, c.w, nil, map[string]any{"action": "get", "id": c.blocks["work1"]}).must(t, "single")
	c.do(t, c.w, nil, map[string]any{"action": "get", "id": c.blocks["work2"]}).must(t, "single")
	if blocks, _ := tr.take(); len(blocks) != 2 {
		t.Errorf("two single gets: %d block reads, want 2 (control)", len(blocks))
	}
}

// maxIDsForTest is the bound of the API (16), written out: the test pins the
// wire, not the constant.
const maxIDsForTest = 16

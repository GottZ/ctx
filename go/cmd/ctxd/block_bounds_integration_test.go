//go:build integration

// Issue #569, section 2: nothing bounded what one block may hold in its tags
// and its metadata. A store of the content a block already holds merges its
// metadata into the stored document, and so do metadata_merge and an issue
// update, so the block grew by up to a request per write, and every reader of
// it paid. TestBlockBoundsOnEveryWritePath drives the write paths through the
// PRODUCTION router: tags and metadata over writes.block_tags_max_bytes and
// writes.block_metadata_max_bytes are refused with size_cap and store nothing.
//
//	go test -tags=integration ./cmd/ctxd/ -run 'TestBlock(Bounds|Metadata|Stored)' -count=1 -v
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
)

const (
	bbTagsMax = 1024
	bbMetaMax = 4096
)

type blockBoundsFixture struct{ updateBudgetFixture }

func newBlockBoundsFixture(t *testing.T) blockBoundsFixture {
	t.Helper()
	return blockBoundsFixture{updateBudgetFixture{nulSweepRouter(t, map[string]string{
		"CTX_WRITES_BLOCK_TAGS_MAX_BYTES":     fmt.Sprint(bbTagsMax),
		"CTX_WRITES_BLOCK_METADATA_MAX_BYTES": fmt.Sprint(bbMetaMax),
		"CTX_RATE_LIMIT_WRITE":                "0",
	}), t}}
}

func (f blockBoundsFixture) post(k, url string, body any) nulSweepResult {
	return f.do(f.t, nulSweepCase{method: http.MethodPost, url: url, cred: k, body: nulSweepJSON(body)}, false)
}

func (f blockBoundsFixture) mcp(k, tool string, args map[string]any) nulSweepResult {
	return f.do(f.t, nulSweepCase{method: http.MethodPost, url: "/mcp", cred: k, mcp: true, body: nulSweepMCP(tool, args)}, false)
}

func (f blockBoundsFixture) manage(k, action, id string, data map[string]any) nulSweepResult {
	body := map[string]any{"action": action, "data": data}
	if id != "" {
		body["id"] = id
	}
	return f.post(k, "/api/manage", body)
}

// block is what the one live block of the title (its end) holds.
func (f blockBoundsFixture) block(t *testing.T, title string) (id string, tags []string, metadata map[string]any) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(),
		`SELECT id::text, tags, metadata FROM context_blocks WHERE title LIKE '%' || $1 AND NOT is_archived`, title).Scan(&id, &tags, &metadata); err != nil {
		t.Fatalf("block %q: %v", title, err)
	}
	return id, tags, metadata
}

// size is what the bounds count: the JSON text PostgreSQL stores.
func (f blockBoundsFixture) size(t *testing.T, v any) (n int) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("size: %v", err)
	}
	if err := f.pool.QueryRow(context.Background(), `SELECT octet_length($1::jsonb::text)`, string(raw)).Scan(&n); err != nil {
		t.Fatalf("size: %v", err)
	}
	return n
}

func bbItem(title string, extra ...any) map[string]any {
	m := map[string]any{"category": "learnings", "title": title, "content": "body of " + title}
	for i := 0; i+1 < len(extra); i += 2 {
		m[extra[i].(string)] = extra[i+1]
	}
	return m
}

func bbItems(items ...any) map[string]any { return map[string]any{"items": items} }

func bbPad(n int) string { return strings.Repeat("m", n) }

// bbNotRefused says why r is not the size refusal a write surface owes, "" when it
// is: 413 size_cap (REST), an error with that code (MCP), 422 with it on the
// issue verbs, the chunk's own failure on ingest.
func bbNotRefused(r nulSweepResult, setting string) string {
	want := http.StatusRequestEntityTooLarge
	switch {
	case strings.Contains(r.c.body, `"action":"issue-`):
		want = http.StatusUnprocessableEntity
	case r.c.url == "/api/ingest":
		if r.status != http.StatusOK || !strings.Contains(r.answer, `"status":"failed"`) || !strings.Contains(r.answer, setting) || bbErrorLine(r) {
			return "the chunk did not fail with the bound: " + strings.Join(r.lines, "; ")
		}
		return ""
	}
	switch {
	case !strings.Contains(r.answer, setting):
		return "the answer names no " + setting
	case r.code != "size_cap":
		return "code " + r.code
	case r.c.mcp && !r.isError:
		return "no tool error"
	case !r.c.mcp && r.status != want:
		return fmt.Sprintf("status %d", r.status)
	case bbErrorLine(r):
		return "an ERROR line: " + strings.Join(r.lines, "; ")
	}
	return ""
}

// bbErrorLine: a refusal is the caller's input, no server fault. The store
// route writes its throttled WARN "write rejected" (issue #66).
func bbErrorLine(r nulSweepResult) bool {
	return strings.Contains(strings.Join(r.lines, "\n"), "ERROR ")
}

func bbOK(r nulSweepResult) bool {
	return !r.isError && r.status == http.StatusOK && (r.c.mcp || strings.Contains(r.answer, `"success":true`))
}

func bbShort(s string) string {
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

var bbHash = regexp.MustCompile(`payload_hash: ([0-9a-f]+)`)

func TestBlockBoundsOnEveryWritePath(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newBlockBoundsFixture(t)
	k, kc := f.key("bb-direct", false), f.key("bb-confirm", true)
	const tagsKey, metaKey = "writes.block_tags_max_bytes", "writes.block_metadata_max_bytes"

	// A write that sends its tags or its metadata whole.
	t.Run("whole", func(t *testing.T) {
		target := f.seed("bb whole target")
		issue := f.manage(k, "issue-create", "", map[string]any{"title": "bb whole issue", "content": "x"})
		if !bbOK(issue) {
			t.Fatalf("seed issue: %d %s", issue.status, issue.answer)
		}
		issueID, _, _ := f.block(t, "bb whole issue")
		var src string
		if err := f.pool.QueryRow(context.Background(),
			`INSERT INTO context_sources (file_path, file_hash, scope) VALUES ('bb.md', 'bb', 'private') RETURNING id::text`).Scan(&src); err != nil {
			t.Fatalf("source: %v", err)
		}
		var cards int
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_pending_writes`).Scan(&cards); err != nil {
			t.Fatalf("cards: %v", err)
		}
		type write func(field string, value any) nulSweepResult
		paths := map[string]write{
			"POST /api/store": func(fl string, v any) nulSweepResult { return f.post(k, "/api/store", bbItem("bb whole rest", fl, v)) },
			"POST /api/store with a parent": func(fl string, v any) nulSweepResult {
				return f.post(k, "/api/store", bbItem("bb whole parent", fl, v, "parent_id", target))
			},
			"POST /api/store with supersedes": func(fl string, v any) nulSweepResult {
				return f.post(k, "/api/store", bbItem("bb whole supersedes", fl, v, "supersedes", target))
			},
			"POST /api/store/batch, store item": func(fl string, v any) nulSweepResult {
				return f.post(k, "/api/store/batch", bbItems(bbItem("bb whole batch ok"), bbItem("bb whole batch", fl, v)))
			},
			"POST /api/store/batch, update item": func(fl string, v any) nulSweepResult {
				return f.post(k, "/api/store/batch", bbItems(bbItem("bb whole batch ok"), map[string]any{"id": target, fl: v}))
			},
			"manage update": func(fl string, v any) nulSweepResult { return f.restUpdate(k, target, map[string]any{fl: v}) },
			"MCP store":     func(fl string, v any) nulSweepResult { return f.mcp(k, "store", bbItem("bb whole mcp", fl, v)) },
			"MCP update":    func(fl string, v any) nulSweepResult { return f.mcpUpdate(k, target, map[string]any{fl: v}) },
			"MCP store_batch": func(fl string, v any) nulSweepResult {
				return f.mcp(k, "store_batch", bbItems(bbItem("bb whole mcp batch", fl, v)))
			},
			"MCP store, staged": func(fl string, v any) nulSweepResult { return f.mcp(kc, "store", bbItem("bb whole staged", fl, v)) },
			"MCP update, staged": func(fl string, v any) nulSweepResult {
				return f.mcpUpdate(kc, target, map[string]any{fl: v})
			},
			"MCP store_batch, staged": func(fl string, v any) nulSweepResult {
				return f.mcp(kc, "store_batch", bbItems(bbItem("bb whole staged batch", fl, v), map[string]any{"id": target, fl: v}))
			},
			"POST /api/ingest, block mode": func(fl string, v any) nulSweepResult {
				return f.post(k, "/api/ingest", map[string]any{"chunks": []any{bbItem("bb beside a refused chunk"), bbItem("bb whole ingest", fl, v)}})
			},
			"POST /api/ingest, chunk mode": func(fl string, v any) nulSweepResult {
				return f.post(k, "/api/ingest", map[string]any{"chunks": []any{bbItem("bb whole chunk", fl, v, "source_id", src, "chunk_index", 0)}})
			},
			"manage issue-create": func(fl string, v any) nulSweepResult {
				return f.manage(k, "issue-create", "", map[string]any{"title": "bb whole new issue", "content": "x", fl: v})
			},
			"manage issue-update": func(fl string, v any) nulSweepResult {
				return f.manage(k, "issue-update", issueID, map[string]any{fl: v})
			},
			"MCP issue_create": func(fl string, v any) nulSweepResult {
				return f.mcp(k, "issue_create", map[string]any{"title": "bb whole mcp issue", "content": "x", fl: v})
			},
		}
		for name, w := range paths {
			if r := w("tags", []string{bbPad(bbTagsMax / 2), bbPad(bbTagsMax/2 + 1)}); bbNotRefused(r, tagsKey) != "" {
				t.Errorf("%s, tags over the bound: %s — %d %s", name, bbNotRefused(r, tagsKey), r.status, bbShort(r.answer))
			}
			if r := w("metadata", map[string]any{"a": bbPad(bbMetaMax / 2), "b": bbPad(bbMetaMax / 2)}); bbNotRefused(r, metaKey) != "" {
				t.Errorf("%s, metadata over the bound: %s — %d %s", name, bbNotRefused(r, metaKey), r.status, bbShort(r.answer))
			}
		}
		// An issue comment takes metadata, no tags.
		// Its author is stored in the metadata as well.
		over := map[string]any{"a": bbPad(bbMetaMax)}
		if r := f.manage(k, "issue-comment-create", "", map[string]any{"parent_id": issueID, "content": "bb whole comment", "author": bbPad(1500), "metadata": map[string]any{"a": bbPad(bbMetaMax - 1500)}}); bbNotRefused(r, metaKey) != "" {
			t.Errorf("manage issue-comment-create, an author that takes the metadata over the bound: %s — %d %s", bbNotRefused(r, metaKey), r.status, bbShort(r.answer))
		}
		if r := f.manage(k, "issue-comment-create", "", map[string]any{"parent_id": issueID, "content": "bb whole comment", "metadata": over}); bbNotRefused(r, metaKey) != "" {
			t.Errorf("manage issue-comment-create: %s — %d %s", bbNotRefused(r, metaKey), r.status, bbShort(r.answer))
		}
		if r := f.mcp(k, "issue_comment", map[string]any{"issue_id": issueID, "content": "bb whole comment", "metadata": over}); bbNotRefused(r, metaKey) != "" {
			t.Errorf("MCP issue_comment: %s — %s", bbNotRefused(r, metaKey), bbShort(r.answer))
		}

		// Nothing of a refused write is stored: no block but the two seeds,
		// which hold nothing, and no card.
		var written, after int
		if err := f.pool.QueryRow(context.Background(), `SELECT
			(SELECT count(*) FROM context_blocks WHERE (title LIKE '%bb whole%' OR content LIKE 'bb whole%')
			    AND (id <> ALL($1::uuid[]) OR tags <> '{}' OR metadata ?| '{a,b}')),
			(SELECT count(*) FROM context_pending_writes)`, []string{target, issueID}).Scan(&written, &after); err != nil {
			t.Fatalf("count: %v", err)
		}
		if written != 0 || after != cards {
			t.Errorf("%d block(s) and %d card(s) of the refused writes exist, want none", written, after-cards)
		}
	})

	// A write that merges metadata into what the block holds: every write is
	// small, the block grows until the bound refuses one.
	t.Run("merged", func(t *testing.T) {
		confirmed := func(k string, r nulSweepResult, confirm func(hash string) nulSweepResult) nulSweepResult {
			m := bbHash.FindStringSubmatch(r.answer)
			if m == nil {
				return r // refused at the stage
			}
			return confirm(m[1])
		}
		viaREST := func(h string) nulSweepResult { return f.post(kc, "/api/confirm", map[string]any{"payload_hash": h}) }
		viaMCP := func(h string) nulSweepResult { return f.mcp(kc, "confirm", map[string]any{"payload_hash": h}) }
		id := func(title string) string { i, _, _ := f.block(t, title); return i }
		paths := map[string]func(title string, md map[string]any) nulSweepResult{
			"rest store": func(ti string, md map[string]any) nulSweepResult {
				return f.post(k, "/api/store", bbItem(ti, "metadata", md))
			},
			"rest batch store item": func(ti string, md map[string]any) nulSweepResult {
				return f.post(k, "/api/store/batch", bbItems(bbItem(ti, "metadata", md)))
			},
			"rest batch update item": func(ti string, md map[string]any) nulSweepResult {
				return f.post(k, "/api/store/batch", bbItems(map[string]any{"id": id(ti), "metadata_merge": md}))
			},
			"manage update": func(ti string, md map[string]any) nulSweepResult {
				return f.restUpdate(k, id(ti), map[string]any{"metadata_merge": md})
			},
			"mcp store": func(ti string, md map[string]any) nulSweepResult {
				return f.mcp(k, "store", bbItem(ti, "metadata", md))
			},
			"mcp store_batch": func(ti string, md map[string]any) nulSweepResult {
				return f.mcp(k, "store_batch", bbItems(bbItem(ti, "metadata", md)))
			},
			"mcp update": func(ti string, md map[string]any) nulSweepResult {
				return f.mcpUpdate(k, id(ti), map[string]any{"metadata_merge": md})
			},
			"mcp store staged, confirmed over REST": func(ti string, md map[string]any) nulSweepResult {
				return confirmed(kc, f.mcp(kc, "store", bbItem(ti, "metadata", md)), viaREST)
			},
			"mcp store staged, confirmed over MCP": func(ti string, md map[string]any) nulSweepResult {
				return confirmed(kc, f.mcp(kc, "store", bbItem(ti, "metadata", md)), viaMCP)
			},
			"mcp store_batch staged": func(ti string, md map[string]any) nulSweepResult {
				return confirmed(kc, f.mcp(kc, "store_batch", bbItems(bbItem(ti, "metadata", md))), viaMCP)
			},
			"mcp update staged": func(ti string, md map[string]any) nulSweepResult {
				return confirmed(kc, f.mcpUpdate(kc, id(ti), map[string]any{"metadata_merge": md}), viaREST)
			},
		}
		for name, merge := range paths {
			title := "bb merged " + name
			f.seed(title)
			// Four keys of 1000 bytes fit 4096, the fifth does not.
			for i := range 5 {
				r := merge(title, map[string]any{fmt.Sprintf("k%d", i): bbPad(1000)})
				if i < 4 && !bbOK(r) {
					t.Fatalf("%s, merge %d: %d %s", name, i, r.status, bbShort(r.answer))
				}
				if why := bbNotRefused(r, metaKey); i == 4 && why != "" {
					t.Errorf("%s, merge %d over the bound: %s — %d %s", name, i, why, r.status, bbShort(r.answer))
				}
			}
			_, _, md := f.block(t, title)
			if n := f.size(t, md); len(md) != 4 || n > bbMetaMax {
				t.Errorf("%s: the block holds %d keys, %d bytes of metadata — want the 4 keys that fit %d", name, len(md), n, bbMetaMax)
			}
			// What the bound refuses is a larger document, not the write.
			if r := merge(title, map[string]any{"k0": "short"}); !bbOK(r) {
				t.Errorf("%s, a merge that shrinks the document: %d %s", name, r.status, bbShort(r.answer))
			}
		}

		// A staged update is decided at its stage, on the block the card pins:
		// the refused merge has no card.
		var cards int
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_pending_writes WHERE payload->>'op' = 'update'`).Scan(&cards); err != nil {
			t.Fatalf("cards: %v", err)
		}
		if cards != 5 {
			t.Errorf("%d cards of staged updates, want the 4 merges that fit and the one that shrinks", cards)
		}

		// Ingest answers per chunk: the one fails, the one beside it is written.
		const title = "bb merged ingest"
		f.seed(title)
		for i := range 5 {
			r := f.post(k, "/api/ingest", map[string]any{"chunks": []any{bbItem(title, "metadata", map[string]any{fmt.Sprintf("k%d", i): bbPad(1000)}), bbItem(fmt.Sprint("bb merged ingest beside ", i))}})
			if refused := bbNotRefused(r, metaKey) == ""; refused != (i == 4) || refused == bbOK(r) || !strings.Contains(r.answer, `"status":"updated"`) {
				t.Errorf("ingest, merge %d: %d %s %v", i, r.status, bbShort(r.answer), r.lines)
			}
		}
		// The issue verbs merge as well.
		if r := f.manage(k, "issue-create", "", map[string]any{"title": "bb merged issue", "content": "x"}); !bbOK(r) {
			t.Fatalf("seed issue: %d %s", r.status, r.answer)
		}
		issueID := id("bb merged issue")
		for i := range 5 {
			r := f.manage(k, "issue-update", issueID, map[string]any{"metadata": map[string]any{fmt.Sprintf("k%d", i): bbPad(1000)}})
			if i < 4 && !bbOK(r) || i == 4 && bbNotRefused(r, metaKey) != "" {
				t.Errorf("issue-update, merge %d: %d %s", i, r.status, bbShort(r.answer))
			}
		}
	})

	t.Run("at the bound", func(t *testing.T) {
		tags, md := []string{bbPad(bbTagsMax - 4)}, map[string]any{"a": bbPad(bbMetaMax - 9)}
		if f.size(t, tags) != bbTagsMax || f.size(t, md) != bbMetaMax {
			t.Fatalf("fixture: %d bytes of tags, %d of metadata", f.size(t, tags), f.size(t, md))
		}
		if r := f.post(k, "/api/store", bbItem("bb at the bound", "tags", tags, "metadata", md)); !bbOK(r) {
			t.Errorf("tags and metadata at their bounds: %d %s", r.status, bbShort(r.answer))
		}
		if r := f.post(k, "/api/store", bbItem("bb over by one", "tags", []string{bbPad(bbTagsMax - 3)})); bbNotRefused(r, tagsKey) != "" {
			t.Errorf("tags one byte over: %d %s", r.status, bbShort(r.answer))
		}
		if r := f.post(k, "/api/store", bbItem("bb over by one", "metadata", map[string]any{"a": bbPad(bbMetaMax - 8)})); bbNotRefused(r, metaKey) != "" {
			t.Errorf("metadata one byte over: %d %s", r.status, bbShort(r.answer))
		}
		// The keys ctx adds itself do not count: the credentials detector's on
		// a write whose metadata stands at the bound, an issue's number, a
		// comment's number and default author.
		var src string
		if err := f.pool.QueryRow(context.Background(),
			`INSERT INTO context_sources (file_path, file_hash, scope) VALUES ('bb2.md', 'bb2', 'private') RETURNING id::text`).Scan(&src); err != nil {
			t.Fatalf("source: %v", err)
		}
		secret := "key AKIA" + strings.Repeat("Z", 16)
		block := map[string]any{"category": "learnings", "title": "bb detector", "content": secret, "metadata": md}
		chunk := map[string]any{"category": "learnings", "title": "bb detector chunk", "content": secret, "metadata": md, "source_id": src, "chunk_index": 0}
		for what, r := range map[string]nulSweepResult{
			"store":               f.post(k, "/api/store", block),
			"ingest, block mode":  f.post(k, "/api/ingest", map[string]any{"chunks": []any{block}}),
			"ingest, chunk mode":  f.post(k, "/api/ingest", map[string]any{"chunks": []any{chunk}}),
			"manage issue-create": f.manage(k, "issue-create", "", map[string]any{"title": "bb full issue", "content": "x", "metadata": md}),
		} {
			if !bbOK(r) || strings.Contains(r.answer, `"status":"failed"`) {
				t.Errorf("%s with the metadata at the bound: %d %s", what, r.status, bbShort(r.answer))
			}
		}
		issueID, _, _ := f.block(t, "bb full issue")
		if r := f.manage(k, "issue-comment-create", "", map[string]any{"parent_id": issueID, "content": "bb full comment", "metadata": md}); !bbOK(r) {
			t.Errorf("a comment with the metadata at the bound: %d %s", r.status, bbShort(r.answer))
		}
		for title, key := range map[string]string{"bb detector": "sensitivity_detector", "bb detector chunk": "sensitivity_detector", "bb full issue": "local_seq"} {
			if _, _, md := f.block(t, title); md[key] == nil {
				t.Errorf("%s holds no %s: the case proves nothing", title, key)
			}
		}
	})
}

// TestBlockStoredOverItsBounds: a block that holds more than the bounds — one
// written before they existed, or before they were lowered — stays readable
// and writable, stored again as it is (a second run of an ingest, a repeated
// save) included; only a write that would make its tags or its metadata larger
// is refused, at the stage of a card as at the write.
func TestBlockStoredOverItsBounds(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newBlockBoundsFixture(t)
	k, kc := f.key("bb-over", false), f.key("bb-over-confirm", true)
	const tagsKey, metaKey = "writes.block_tags_max_bytes", "writes.block_metadata_max_bytes"
	const title = "bb stored over"
	md := map[string]any{}
	for i := range 8 {
		md[fmt.Sprintf("k%d", i)] = bbPad(1000)
	}
	// Without a request's context: the write as the binary before made it.
	big := []string{bbPad(900), bbPad(901)}
	b, err := store.UpsertBlock(context.Background(), f.pool, "learnings", title, "body of "+title,
		big, md, "private", true, store.SensitivityWrite{}, "")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	ok := func(what string, r nulSweepResult) {
		t.Helper()
		if !bbOK(r) {
			t.Errorf("%s: %d %s", what, r.status, bbShort(r.answer))
		}
	}
	keys := func(want int) {
		t.Helper()
		if _, _, md := f.block(t, title); len(md) != want {
			t.Errorf("the block holds %d metadata keys, want %d", len(md), want)
		}
	}
	ok("get", f.manage(k, "get", b.ID, nil))
	same := bbItem(title, "tags", big, "metadata", md)
	if r := f.post(k, "/api/store", same); !bbOK(r) || !strings.Contains(r.answer, `"action":"noop"`) {
		t.Errorf("the same store again: %d %s", r.status, bbShort(r.answer))
	}
	if r := f.post(k, "/api/ingest", map[string]any{"chunks": []any{same}}); !bbOK(r) || !strings.Contains(r.answer, `"status":"skipped"`) {
		t.Errorf("the same ingest again: %d %s", r.status, bbShort(r.answer))
	}
	larger := []string{bbPad(900), bbPad(902)}
	for what, r := range map[string]nulSweepResult{
		"store":           f.post(k, "/api/store", bbItem(title, "tags", larger)),
		"update":          f.restUpdate(k, b.ID, map[string]any{"tags": larger}),
		"a staged store":  f.mcp(kc, "store", bbItem(title, "tags", larger)),
		"a staged update": f.mcpUpdate(kc, b.ID, map[string]any{"tags": larger}),
	} {
		if why := bbNotRefused(r, tagsKey); why != "" {
			t.Errorf("%s with larger tags: %s — %d %s", what, why, r.status, bbShort(r.answer))
		}
	}
	for what, r := range map[string]nulSweepResult{
		"store":  f.mcp(kc, "store", bbItem(title, "tags", big[1:], "metadata", md)),
		"update": f.mcpUpdate(kc, b.ID, map[string]any{"tags": []string{bbPad(900), bbPad(900)}, "metadata": md}),
	} {
		if !bbHash.MatchString(r.answer) {
			t.Errorf("a staged %s that grows nothing has no card: %s", what, bbShort(r.answer))
		}
	}
	ok("a tag shorter, still over", f.restUpdate(k, b.ID, map[string]any{"tags": []string{bbPad(900), bbPad(900)}}))
	ok("tags beside a confirmed downgrade", f.restUpdate(k, b.ID, map[string]any{"tags": []string{bbPad(900), bbPad(899)}, "sensitivity": "personal", "confirm_sensitivity_downgrade": true}))
	ok("a merge that takes its audit entry off", f.restUpdate(k, b.ID, map[string]any{"metadata_merge": map[string]any{"sensitivity_audit": nil}}))
	ok("a confirmed downgrade adds its audit entry", f.restUpdate(k, b.ID, map[string]any{"sensitivity": "internal", "confirm_sensitivity_downgrade": true}))
	ok("metadata of the same size beside a confirmed downgrade", func() nulSweepResult {
		f.restUpdate(k, b.ID, map[string]any{"sensitivity": "credentials"})
		return f.restUpdate(k, b.ID, map[string]any{"metadata_merge": map[string]any{"k0": bbPad(1000)}, "sensitivity": "internal", "confirm_sensitivity_downgrade": true})
	}())
	ok("a merge that takes it off", f.restUpdate(k, b.ID, map[string]any{"metadata_merge": map[string]any{"sensitivity_audit": nil}}))
	withSecret := bbItem(title, "tags", big[:1], "metadata", md)
	withSecret["content"] = "key AKIA" + strings.Repeat("Z", 16)
	ok("the same metadata with a content the detector marks", f.post(k, "/api/store", withSecret))
	if _, _, md := f.block(t, title); md["sensitivity_detector"] == nil {
		t.Errorf("the detector left no key: %d keys", len(md))
	}
	ok("the detector's key off", f.restUpdate(k, b.ID, map[string]any{"metadata_merge": map[string]any{"sensitivity_detector": nil}}))
	ok("a new content", f.restUpdate(k, b.ID, map[string]any{"content": "body of " + title + "."}))
	ok("the content back", f.restUpdate(k, b.ID, map[string]any{"content": "body of " + title}))
	ok("a store that names no metadata", f.post(k, "/api/store", bbItem(title, "tags", []string{"small"})))
	keys(8)
	for i := range 3 {
		ok("one key less, still over", f.restUpdate(k, b.ID, map[string]any{"metadata_merge": map[string]any{fmt.Sprintf("k%d", i): nil}}))
	}
	keys(5)
	ok("a smaller value, still over", f.post(k, "/api/store", bbItem(title, "metadata", map[string]any{"k3": bbPad(900)}, "tags", []string{"small"})))
	if r := f.restUpdate(k, b.ID, map[string]any{"metadata_merge": map[string]any{"k9": "x"}}); bbNotRefused(r, metaKey) != "" {
		t.Errorf("a new key over the bound: %d %s", r.status, bbShort(r.answer))
	}
	keys(5)
	ok("a new key for a larger one", f.restUpdate(k, b.ID, map[string]any{"metadata_merge": map[string]any{"k9": "x", "k4": nil}}))
	ok("a small document whole", f.restUpdate(k, b.ID, map[string]any{"metadata": map[string]any{"a": 1}}))
	keys(1)

	// A run a request starts writes ctx's own document, whatever the bounds.
	f.t.Setenv("CTX_WRITES_BLOCK_METADATA_MAX_BYTES", "10")
	f.router = nulSweepInstance(t, context.Background(), f.pool)
	if r := f.post("admin", "/api/digest", map[string]any{}); !bbOK(r) {
		t.Errorf("POST /api/digest under a bound its document passes: %d %s %v", r.status, bbShort(r.answer), r.lines)
	}
}

// TestBlockBoundsLoweredWhileACardWaits: a card outlives the bounds it was
// staged under — the operator lowers one, or the card is from before they
// existed. No gate checks it again; the store refuses its write, and the
// confirm answers size_cap with the stage token spent.
func TestBlockBoundsLoweredWhileACardWaits(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := blockBoundsFixture{updateBudgetFixture{nulSweepRouter(t, nil), t}}
	kc := f.key("bb-card", true)
	target := f.seed("bb card target")
	tags, md := []string{bbPad(bbTagsMax)}, map[string]any{"a": bbPad(bbMetaMax)}
	hashes := map[string]string{}
	for name, r := range map[string]nulSweepResult{
		"store, tags":      f.mcp(kc, "store", bbItem("bb card tags", "tags", tags)),
		"store, metadata":  f.mcp(kc, "store", bbItem("bb card metadata", "metadata", md)),
		"batch, metadata":  f.mcp(kc, "store_batch", bbItems(bbItem("bb card batch ok"), bbItem("bb card batch", "metadata", md))),
		"update, tags":     f.mcpUpdate(kc, target, map[string]any{"tags": tags}),
		"update, metadata": f.mcpUpdate(kc, target, map[string]any{"metadata": md}),
		"update, merge":    f.mcpUpdate(kc, target, map[string]any{"metadata_merge": md}),
	} {
		m := bbHash.FindStringSubmatch(r.answer)
		if m == nil {
			t.Fatalf("%s: no card: %s", name, bbShort(r.answer))
		}
		hashes[name] = m[1]
	}

	t.Setenv("CTX_WRITES_BLOCK_TAGS_MAX_BYTES", fmt.Sprint(bbTagsMax))
	t.Setenv("CTX_WRITES_BLOCK_METADATA_MAX_BYTES", fmt.Sprint(bbMetaMax))
	f.router = nulSweepInstance(t, context.Background(), f.pool)
	for name, h := range hashes {
		setting := "writes.block_metadata_max_bytes"
		if strings.HasSuffix(name, "tags") {
			setting = "writes.block_tags_max_bytes"
		}
		r := f.post(kc, "/api/confirm", map[string]any{"payload_hash": h})
		if why := bbNotRefused(r, setting); why != "" || !strings.Contains(r.answer, "the stage token is consumed: ") {
			t.Errorf("%s: %s — %d %s", name, why, r.status, bbShort(r.answer))
		}
	}
	var written int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM context_blocks WHERE title LIKE 'bb card%' AND (id <> $1 OR tags <> '{}' OR metadata ? 'a')`, target).Scan(&written); err != nil {
		t.Fatalf("count: %v", err)
	}
	if written != 0 {
		t.Errorf("%d block(s) of the refused cards written, want none", written)
	}
}

// TestBlockMetadataDefaultIsTheRequestCap holds the derivation of the default
// (config.WritesConfig): writes.block_metadata_max_bytes is the body cap of the
// JSON write routes, so a full request is stored and what merges pile up
// beyond it is refused — the case of issue #569, on the defaults: before, each
// repeat of the store added its request to the block.
func TestBlockMetadataDefaultIsTheRequestCap(t *testing.T) {
	if got := config.Defaults().Writes.BlockMetadataMaxBytes; got != DefaultMaxBodySize {
		t.Fatalf("writes.block_metadata_max_bytes defaults to %d, the body cap of the write routes is %d", got, DefaultMaxBodySize)
	}
	if testing.Short() {
		t.Skip("integration test")
	}
	f := blockBoundsFixture{updateBudgetFixture{nulSweepRouter(t, nil), t}}
	k := f.key("bb-default", false)
	const title = "bb default"
	// As large as a request lets it be: the body is the metadata and a rest
	// of less than 200 bytes.
	fill := func(key string) map[string]any { return map[string]any{key: bbPad(DefaultMaxBodySize - 200)} }
	if r := f.post(k, "/api/store", bbItem(title, "metadata", fill("a"))); !bbOK(r) {
		t.Fatalf("the metadata of one full request: %d %s", r.status, bbShort(r.answer))
	}
	for _, key := range []string{"b", "c"} {
		if r := f.post(k, "/api/store", bbItem(title, "metadata", fill(key))); bbNotRefused(r, "writes.block_metadata_max_bytes") != "" {
			t.Errorf("the same content with one more full request of metadata: %d %s", r.status, bbShort(r.answer))
		}
	}
	if _, _, md := f.block(t, title); len(md) != 1 {
		t.Errorf("the block holds %d keys, want the first request's", len(md))
	}
}

//go:build integration

// Review of PR #804: a write refused after its statement had written cost its
// pages and its WAL, but nothing of the key's write budget
// (query.rate_limit_write), so a key repeated it past the budget. A refusal
// falls before the statement wherever the row the transaction holds decides it
// — a block's bounds, a title another block has — and costs nothing. One only
// the written row can give, or an item of a batch after others were written,
// is booked as the writes it rolled back.
//
//	go test -tags=integration ./cmd/ctxd/ -run 'TestRefusedWrites|TestBlockBoundBeforeTheMilestone' -count=1 -v
package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/store"
)

// pulledIssue is an issue of the keys' home scope as the forge pull writes it.
func (f updateBudgetFixture) pulledIssue(number int64) *store.Block {
	f.t.Helper()
	var b *store.Block
	if err := pgx.BeginFunc(context.Background(), f.pool, func(tx pgx.Tx) (err error) {
		b, err = store.PullCreateIssueBlock(context.Background(), tx, "private",
			store.ForgeIssueContent{Number: number, Title: "Crane", Body: "forge body", ForgeState: "open", Milestone: "v1"})
		return err
	}); err != nil {
		f.t.Fatalf("pulled issue: %v", err)
	}
	return b
}

func TestRefusedWritesDoNotPassTheBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	const limit = 5
	f := blockBoundsFixture{updateBudgetFixture{nulSweepRouter(t, map[string]string{
		"CTX_RATE_LIMIT_WRITE":                fmt.Sprint(limit),
		"CTX_WRITES_BLOCK_METADATA_MAX_BYTES": fmt.Sprint(bbMetaMax),
	}), t}}
	issue := f.pulledIssue(41)
	milestone := map[string]any{"milestone": "v2"}
	a, b := f.seed("rw a"), f.seed("rw b")
	f.restUpdate("admin", b, map[string]any{"metadata": map[string]any{"a": bbPad(bbMetaMax / 2)}})
	over := map[string]any{"b": bbPad(bbMetaMax / 2)}
	var project string
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO context_projects (tenant_id, scope, identity)
		VALUES ($1::uuid, 'private', 'manual:rw') RETURNING id::text`, store.DefaultTenantID).Scan(&project); err != nil {
		t.Fatal(err)
	}
	// A target another block supersedes already: the declaration's gate reads
	// it after the upsert.
	target := f.seed("rw superseded")
	if r := f.post("admin", "/api/store", bbItem("rw head", "supersedes", target)); !bbOK(r) {
		t.Fatalf("seed supersedes: %d %s", r.status, r.answer)
	}
	// 3 items that write, then the one that is refused: identities in this order.
	var batch []any
	for i := range 3 {
		batch = append(batch, map[string]any{"id": f.seed(fmt.Sprint("rw 0 batch ", i)), "metadata_merge": map[string]any{"x": "y"}})
	}
	refusedLast := bbItems(append(batch, map[string]any{"id": b, "metadata_merge": over})...)

	for _, c := range []struct {
		name string
		do   func(k string) nulSweepResult
		code string
		cost int // writes one refusal books
	}{
		{"store over a bound", func(k string) nulSweepResult {
			return f.post(k, "/api/store", bbItem("rw b", "metadata", over))
		}, "size_cap", 0},
		{"update over a bound", func(k string) nulSweepResult {
			return f.restUpdate(k, b, map[string]any{"metadata_merge": over})
		}, "size_cap", 0},
		{"MCP update over a bound", func(k string) nulSweepResult {
			return f.mcpUpdate(k, b, map[string]any{"metadata_merge": over})
		}, "size_cap", 0},
		{"update onto a taken title", func(k string) nulSweepResult {
			return f.restUpdate(k, a, map[string]any{"title": "rw b"})
		}, "constraint", 0},
		{"MCP update onto a taken title", func(k string) nulSweepResult {
			return f.mcpUpdate(k, a, map[string]any{"title": "rw b"})
		}, "constraint", 0},
		{"update of a milestone", func(k string) nulSweepResult {
			return f.restUpdate(k, issue.ID, map[string]any{"metadata_merge": milestone})
		}, "reserved_metadata", 1},
		{"store of a milestone", func(k string) nulSweepResult {
			return f.post(k, "/api/store", map[string]any{"category": "issue", "title": issue.Title, "content": "forge body", "metadata": milestone})
		}, "reserved_metadata", 1},
		{"MCP store of a milestone", func(k string) nulSweepResult {
			return f.mcp(k, "store", map[string]any{"category": "issue", "title": issue.Title, "content": "forge body", "metadata": milestone})
		}, "reserved_metadata", 1},
		{"project issue PATCH of a milestone", func(k string) nulSweepResult {
			return f.do(t, nulSweepCase{method: http.MethodPatch, url: "/api/project/" + project + "/issues/" + issue.ID, cred: k,
				body: nulSweepJSON(map[string]any{"metadata": milestone})}, false)
		}, "reserved_metadata", 1},
		{"store superseding a superseded block", func(k string) nulSweepResult {
			return f.post(k, "/api/store", bbItem("rw second head", "supersedes", target))
		}, "supersedes_conflict", 1},
		{"batch refused at its last item", func(k string) nulSweepResult {
			return f.post(k, "/api/store/batch", refusedLast)
		}, "size_cap", 3},
		{"staged batch refused at its last item", func(k string) nulSweepResult {
			return f.mcp(k, "store_batch", refusedLast)
		}, "size_cap", 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			k := f.key("rw "+c.name, strings.HasPrefix(c.name, "staged"))
			refused := 0
			for range 2 * limit {
				r := c.do(k)
				if r.status == http.StatusTooManyRequests || r.code == "rate_limit" {
					break
				}
				if r.code != c.code || bbErrorLine(r) {
					t.Fatalf("refusal %d: %d %s %v, want %s", refused, r.status, bbShort(r.answer), r.lines, c.code)
				}
				refused++
			}
			want := 2 * limit
			switch c.cost {
			case 1:
				want = limit
			case 3: // the batch writes 4 blocks, and 2 of the 5 are left after one refusal
				want = 1
			}
			if refused != want {
				t.Errorf("%d refusals passed, want %d of %d at a budget of %d", refused, want, 2*limit, limit)
			}
			if all, withBlock := f.bookings(k); all != refused*c.cost || withBlock != 0 {
				t.Errorf("%d bookings (%d naming a block), want %d and none", all, withBlock, refused*c.cost)
			}
		})
	}
	// Nothing of it is stored.
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM context_blocks
		WHERE metadata ?| '{b,x}' OR metadata->>'milestone' = 'v2' OR title = 'rw second head' OR id = $1 AND title <> 'rw a'`, a).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d blocks hold what was refused (%v)", n, err)
	}
}

// TestBlockBoundBeforeTheMilestone: one write that is over a bound and would
// change an issue's milestone as well is refused for its size, 413 (422 on the
// issue verbs), on every path: the bound is decided on the row before the
// statement writes, the milestone on what it wrote. Made smaller, it meets the
// milestone's refusal.
func TestBlockBoundBeforeTheMilestone(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newBlockBoundsFixture(t)
	k := f.key("bb-milestone", false)
	issue := f.pulledIssue(42)
	const metaKey = "writes.block_metadata_max_bytes"
	for name, write := range map[string]func(md map[string]any) nulSweepResult{
		"POST /api/store": func(md map[string]any) nulSweepResult {
			return f.post(k, "/api/store", map[string]any{"category": "issue", "title": issue.Title, "content": "forge body", "metadata": md})
		},
		"manage update, merged":   func(md map[string]any) nulSweepResult { return f.restUpdate(k, issue.ID, map[string]any{"metadata_merge": md}) },
		"manage update, replaced": func(md map[string]any) nulSweepResult { return f.restUpdate(k, issue.ID, map[string]any{"metadata": md}) },
		"MCP update":              func(md map[string]any) nulSweepResult { return f.mcpUpdate(k, issue.ID, map[string]any{"metadata_merge": md}) },
		"POST /api/store/batch": func(md map[string]any) nulSweepResult {
			return f.post(k, "/api/store/batch", bbItems(map[string]any{"id": issue.ID, "metadata_merge": md}))
		},
		"manage issue-update": func(md map[string]any) nulSweepResult { return f.manage(k, "issue-update", issue.ID, map[string]any{"metadata": md}) },
		"manage issue-create": func(md map[string]any) nulSweepResult {
			return f.manage(k, "issue-create", "", map[string]any{"title": "bb milestone", "content": "x", "metadata": md})
		},
	} {
		if r := write(map[string]any{"milestone": "v2", "a": bbPad(bbMetaMax)}); bbNotRefused(r, metaKey) != "" {
			t.Errorf("%s, both: %s — %d %s", name, bbNotRefused(r, metaKey), r.status, bbShort(r.answer))
		}
		if r := write(map[string]any{"milestone": "v2"}); r.code != "reserved_metadata" || !r.c.mcp && r.status != http.StatusUnprocessableEntity {
			t.Errorf("%s, the milestone alone: %d %s", name, r.status, bbShort(r.answer))
		}
	}
	if _, _, md := f.block(t, issue.Title); md["milestone"] != "v1" || md["a"] != nil {
		t.Errorf("the issue holds %v", md)
	}
}

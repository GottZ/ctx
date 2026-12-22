//go:build integration

// Review of PR #804: a write refused after its statement had written cost its
// pages and its WAL, but nothing of the key's write budget
// (query.rate_limit_write), so a key repeated it past the budget. A block's
// bounds are decided before the write now and cost nothing. What only the
// written row can give — a title another block has, an issue's milestone —, and
// an item of a batch after others were written, is booked as the writes it
// rolled back.
//
//	go test -tags=integration ./cmd/ctxd/ -run 'TestRefused|TestAStagedBatch|TestIssueTitle|TestBlockBoundBeforeTheMilestone|TestForgePullIsWired' -count=1 -v
package main

import (
	"context"
	crand "crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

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

// arrives runs create while another transaction has written the block
// (category, title) and not committed it; it commits once create waits for it,
// or has answered without.
func (f updateBudgetFixture) arrives(category, title string, create func() nulSweepResult) nulSweepResult {
	f.t.Helper()
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var holder int32
	if err := tx.QueryRow(ctx, `INSERT INTO context_blocks (category, title, content, scope) VALUES ($1, $2, 'x', 'private') RETURNING pg_backend_pid()`,
		category, title).Scan(&holder); err != nil {
		f.t.Fatal(err)
	}
	done := make(chan nulSweepResult, 1)
	go func() { done <- create() }()
	for {
		select {
		case r := <-done:
			return r
		case <-time.After(5 * time.Millisecond):
		}
		var waits bool
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND $1::int = ANY(pg_blocking_pids(pid)))`, holder).Scan(&waits); err != nil {
			f.t.Fatal(err)
		}
		if waits {
			break
		}
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	return <-done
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
	// An archived derivative holds an identity nothing live does.
	derived := f.seed("rw derivative")
	if _, err := f.pool.Exec(context.Background(), `UPDATE context_blocks SET is_archived = true, metadata = '{"provenance":{"v":1,"arm":"rw","stratum":2}}' WHERE id = $1`, derived); err != nil {
		t.Fatal(err)
	}
	// p's child is c: p under c closes a cycle.
	p := f.seed("rw parent")
	if r := f.post("admin", "/api/store", bbItem("rw child", "parent_id", p)); !bbOK(r) {
		t.Fatalf("seed parent: %d %s", r.status, r.answer)
	}
	child, _, _ := f.block(t, "rw child")
	projectIssues := "/api/project/" + project + "/issues"
	comments := 0 // the numbers taken on the issue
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
		}, "constraint", 1},
		{"MCP update onto a taken title", func(k string) nulSweepResult {
			return f.mcpUpdate(k, a, map[string]any{"title": "rw b"})
		}, "constraint", 1},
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
			return f.do(t, nulSweepCase{method: http.MethodPatch, url: projectIssues + "/" + issue.ID, cred: k,
				body: nulSweepJSON(map[string]any{"metadata": milestone})}, false)
		}, "reserved_metadata", 1},
		{"project issue POST of a milestone", func(k string) nulSweepResult {
			return f.post(k, projectIssues, map[string]any{"title": "rw issue", "content": "x", "metadata": milestone})
		}, "reserved_metadata", 1},
		{"project comment POST onto a title that arrives", func(k string) nulSweepResult {
			// A create passes over a title that is taken: this one is not yet.
			comments++
			return f.arrives("comment", fmt.Sprintf("#41.cL%d anon", comments), func() nulSweepResult {
				return f.post(k, projectIssues+"/"+issue.ID+"/comments", map[string]any{"content": "rw comment"})
			})
		}, "constraint", 1},
		{"update onto an archived derivative's identity", func(k string) nulSweepResult {
			return f.restUpdate(k, a, map[string]any{"title": "rw derivative"})
		}, "provenance_protected", 1},
		{"store under a parent that closes a cycle", func(k string) nulSweepResult {
			return f.post(k, "/api/store", bbItem("rw parent", "parent_id", child))
		}, "unknown_parent", 1},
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
		"manage update, merged": func(md map[string]any) nulSweepResult {
			return f.restUpdate(k, issue.ID, map[string]any{"metadata_merge": md})
		},
		"manage update, replaced": func(md map[string]any) nulSweepResult {
			return f.restUpdate(k, issue.ID, map[string]any{"metadata": md})
		},
		"MCP update": func(md map[string]any) nulSweepResult {
			return f.mcpUpdate(k, issue.ID, map[string]any{"metadata_merge": md})
		},
		"POST /api/store/batch": func(md map[string]any) nulSweepResult {
			return f.post(k, "/api/store/batch", bbItems(map[string]any{"id": issue.ID, "metadata_merge": md}))
		},
		"manage issue-update": func(md map[string]any) nulSweepResult {
			return f.manage(k, "issue-update", issue.ID, map[string]any{"metadata": md})
		},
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

// TestAStagedBatchAsksItsBudgetFirst: the check of a staged batch writes the
// batch and rolls it back, so a card its key could not pay is refused ahead of
// it — counted as the card is, the items that would change nothing included.
func TestAStagedBatchAsksItsBudgetFirst(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := blockBoundsFixture{updateBudgetFixture{nulSweepRouter(t, map[string]string{"CTX_RATE_LIMIT_WRITE": "5"}), t}}
	k := f.key("staged budget", true)
	var items []any
	for i := range 6 {
		it := map[string]any{"id": f.seed(fmt.Sprint("sbf ", i)), "tags": []string{}}
		if i < 3 {
			it = map[string]any{"id": it["id"], "metadata": map[string]any{"a": noise(100_000)}}
		}
		items = append(items, it)
	}
	size := func() (n int64) {
		if err := f.pool.QueryRow(context.Background(), `SELECT pg_total_relation_size('context_blocks')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := size()
	for range 5 {
		if r := f.mcp(k, "store_batch", bbItems(items...)); r.code != "rate_limit" {
			t.Fatalf("a batch of 6 at a budget of 5: %s", bbShort(r.answer))
		}
	}
	if grown := size() - before; grown > 200_000 {
		t.Errorf("5 refused stages grew the relation by %d", grown)
	}
	if all, _ := f.bookings(k); all != 0 {
		t.Errorf("%d bookings", all)
	}
}

// noise does not compress: what TOAST stores is what the value takes.
func noise(n int) string {
	raw := make([]byte, n*3/4)
	_, _ = crand.Read(raw)
	return base64.StdEncoding.EncodeToString(raw)
}

// TestIssueTitleHasACap: the unique index on the title refused an issue's title
// or a comment's author of some KB after the row was written, and the caller
// was answered 500.
func TestIssueTitleHasACap(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newBlockBoundsFixture(t)
	k := f.key("itc", false)
	issue := f.pulledIssue(43)
	long, fits := noise(store.MaxTagBytes+4), noise(store.MaxTagBytes)[:store.MaxTagBytes]
	for name, write := range map[string]func(text string) nulSweepResult{
		"create": func(s string) nulSweepResult {
			return f.manage(k, "issue-create", "", map[string]any{"title": s, "content": "x"})
		},
		"update": func(s string) nulSweepResult {
			return f.manage(k, "issue-update", issue.ID, map[string]any{"title": s})
		},
		"comment": func(s string) nulSweepResult {
			return f.manage(k, "issue-comment-create", "", map[string]any{"parent_id": issue.ID, "content": "x", "author": s})
		},
		"MCP create": func(s string) nulSweepResult {
			return f.mcp(k, "issue_create", map[string]any{"title": s, "content": "x"})
		},
	} {
		if r := write(long); !strings.Contains(r.answer, "title or author exceeds 2000 bytes") || !r.c.mcp && r.status != http.StatusUnprocessableEntity || r.c.mcp && !r.isError || bbErrorLine(r) {
			t.Errorf("%s over the cap: %d %s %v", name, r.status, bbShort(r.answer), r.lines)
		}
		if r := write(fits); !bbOK(r) {
			t.Errorf("%s at the cap: %d %s", name, r.status, bbShort(r.answer))
		}
	}
}

// TestForgePullIsWiredToTheBound: the router builds the pull with the setting.
// The forge client dials no address of this machine (ssrfguard), so no test
// here can run one; what the pull does with the value is tested in
// internal/forge.
func TestForgePullIsWiredToTheBound(t *testing.T) {
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	const want = `forge.NewApplier(pool, blocktypeReg.SnapshotForTenant, func() int { return handler.BlockBoundsOf(cfgStore).MetadataBytes })`
	if got := strings.Join(strings.Fields(string(src)), " "); strings.Count(got, "forge.NewApplier(") != 1 || !strings.Contains(got, want) {
		t.Errorf("server.go does not build the forge pull with %s", want)
	}
}

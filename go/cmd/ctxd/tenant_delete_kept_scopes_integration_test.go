//go:build integration

// Issue #593, points 2 and 3, over the PRODUCTION router: a key of another
// tenant that names the scope of a tenant being deleted. A request of it that
// authenticated before the delete and stands while the delete runs goes on
// afterwards — into the key's own home it writes, into the lost scope it is
// refused, a staged write and its confirm included.
package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/store"
)

// besideADelete sends one request of key, holds it at the first statement
// after its authentication that at accepts (nil: the first), deletes the
// tenant meanwhile and lets the request go on.
func besideADelete(t *testing.T, f *inflightFixture, tenantID, key, method, path, body string, mcp bool, at func(string) bool, reqID string) inflightAnswer {
	t.Helper()
	hold := newInflightHold()
	hold.match = at
	done := make(chan inflightAnswer, 1)
	go func() { done <- f.send(t, key, method, path, body, mcp, hold, reqID) }()
	select {
	case <-hold.held:
	case a := <-done:
		t.Fatalf("the request ended before the statement it is held at: %d %s", a.status, a.body)
	case <-time.After(20 * time.Second):
		t.Fatal("the request did not reach the statement it is held at")
	}
	err := store.PruneTenant(context.Background(), f.pool, tenantID, store.AuditStamp{})
	close(hold.release)
	a := <-done
	if err != nil {
		t.Fatalf("tenant-delete beside the request: %v", err)
	}
	for _, l := range a.linesAbove {
		if strings.HasPrefix(l, "ERROR") {
			t.Errorf("an ERROR line for the request: %v", a.linesAbove)
			break
		}
	}
	return a
}

func TestARequestOfAnotherTenantsKeyBesideATenantDelete(t *testing.T) {
	f := newInflightFixture(t)
	ctx := context.Background()
	js := nulSweepJSON
	item := func(title, scope string) map[string]any {
		m := map[string]any{"category": "learnings", "title": title, "content": "beside the delete"}
		if scope != "" {
			m["scope"] = scope
		}
		return m
	}
	ok := func(a inflightAnswer) bool { return a.status == http.StatusOK && !a.isError }
	staged := func(a inflightAnswer) bool {
		return a.isError && a.code == "" && strings.Contains(a.text, "STAGED")
	}
	chunks := make([]any, 6)
	for i := range chunks {
		chunks[i] = item(fmt.Sprintf("kept chunk %d", i), "")
	}
	for i, c := range []struct {
		name    string
		confirm bool // a confirm_writes key: its MCP writes are staged
		path    string
		body    func(lost string) string
		mcp     bool
		want    func(inflightAnswer) bool
		blocks  int // written into the key's home
	}{
		{"REST store into its home", false, "/api/store", func(string) string { return js(item("kept store", "")) }, false, ok, 1},
		{"REST store batch into its home", false, "/api/store/batch", func(string) string {
			return js(map[string]any{"items": []any{item("kept a", ""), item("kept b", "")}})
		}, false, ok, 2},
		{"REST ingest of six chunks into its home", false, "/api/ingest", func(string) string { return js(map[string]any{"chunks": chunks}) }, false, ok, 6},
		{"MCP store into its home", false, "/mcp", func(string) string { return nulSweepMCP("store", item("kept mcp", "")) }, true, ok, 1},
		{"REST store into the lost scope", false, "/api/store", func(lost string) string { return js(item("lost store", lost)) }, false, restUnauthorized, 0},
		{"REST store batch with an item in the lost scope", false, "/api/store/batch", func(lost string) string {
			return js(map[string]any{"items": []any{item("lost a", ""), item("lost b", lost)}})
		}, false, restUnauthorized, 0},
		{"MCP store staged into its home", true, "/mcp", func(string) string { return nulSweepMCP("store", item("kept card", "")) }, true, staged, 0},
		{"MCP store staged into the lost scope", true, "/mcp", func(lost string) string { return nulSweepMCP("store", item("lost card", lost)) }, true, mcpUnauthorized, 0},
		{"MCP store_batch staged with an item in the lost scope", true, "/mcp", func(lost string) string {
			return nulSweepMCP("store_batch", map[string]any{"items": []any{item("lost card a", ""), item("lost card b", lost)}})
		}, true, mcpUnauthorized, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			// A staged batch's row binds the first of its items' scopes by
			// name: the lost one comes after the home here.
			tenantID, lost, _ := f.tenant(t, fmt.Sprintf("lostgone%02d", i))
			_, home, _ := f.tenant(t, fmt.Sprintf("kepthome%02d", i))
			key := listingRouterKey(t, f, home, lost, c.confirm)
			a := besideADelete(t, f, tenantID, key, http.MethodPost, c.path, c.body(lost), c.mcp, nil, fmt.Sprintf("0593-%02x", i))
			if !c.want(a) {
				t.Errorf("answer %d isError=%v code=%q text=%.200q body=%.300q", a.status, a.isError, a.code, a.text, a.body)
			}
			if n := rowsIn(t, f.pool, home)["context_blocks"]; n != c.blocks {
				t.Errorf("%d block(s) in the key's home, want %d (answer %d %.300q)", n, c.blocks, a.status, a.body)
			}
			var cards int
			if err := f.pool.QueryRow(ctx, `SELECT count(*)::int FROM context_pending_writes WHERE scope = $1 OR payload::text LIKE '%' || $1 || '%'`, lost).Scan(&cards); err != nil {
				t.Fatal(err)
			}
			if left := rowsIn(t, f.pool, lost); len(left) != 0 || cards != 0 {
				t.Errorf("left in the deleted tenant's scope: %v, %d staged write(s) that name it", left, cards)
			}
		})
	}
}

// A confirm of a card in the lost scope that has read its card and stands
// before the consume while the delete runs: the consume is refused with the
// house's 401, not answered with a 500, and the card goes with the delete.
func TestAConfirmInALostScopeBesideATenantDelete(t *testing.T) {
	f := newInflightFixture(t)
	for i, c := range []struct {
		name  string
		mcp   bool
		batch bool // a staged batch: its row names the key's home, an item the lost scope
		want  func(inflightAnswer) bool
	}{
		{"REST confirm", false, false, restUnauthorized},
		{"MCP confirm", true, false, mcpUnauthorized},
		{"REST confirm of a batch", false, true, restUnauthorized},
	} {
		t.Run(c.name, func(t *testing.T) {
			// The lost scope comes after the home by name, as above.
			tenantID, lost, _ := f.tenant(t, fmt.Sprintf("cnflost%02d", i))
			_, home, _ := f.tenant(t, fmt.Sprintf("cnfhome%02d", i))
			key := listingRouterKey(t, f, home, lost, true)
			item := map[string]any{"category": "learnings", "title": "card", "content": "staged", "scope": lost}
			tool, args := "store", item
			if c.batch {
				tool, args = "store_batch", map[string]any{"items": []any{item, map[string]any{"category": "learnings", "title": "own card", "content": "staged"}}}
			}
			card := f.send(t, key, http.MethodPost, "/mcp", nulSweepMCP(tool, args), true, nil, fmt.Sprintf("0593-c%x-a", i))
			_, rest, found := strings.Cut(card.text, "payload_hash: ")
			if !found {
				t.Fatalf("no card: %q", card.text)
			}
			hash := strings.Fields(rest)[0]
			path, body := "/api/confirm", nulSweepJSON(map[string]any{"payload_hash": hash})
			if c.mcp {
				path, body = "/mcp", nulSweepMCP("confirm", map[string]any{"payload_hash": hash})
			}
			// The consume opens the confirm's first transaction.
			begin := func(sql string) bool { return strings.HasPrefix(strings.ToLower(sql), "begin") }
			a := besideADelete(t, f, tenantID, key, http.MethodPost, path, body, c.mcp, begin, fmt.Sprintf("0593-c%x-b", i))
			if !c.want(a) {
				t.Errorf("answer %d isError=%v code=%q text=%.200q body=%.300q, want the refusal of a key that lost the scope", a.status, a.isError, a.code, a.text, a.body)
			}
			var cards int
			if err := f.pool.QueryRow(context.Background(), `SELECT count(*)::int FROM context_pending_writes WHERE scope = $1 OR payload::text LIKE '%' || $1 || '%'`, lost).Scan(&cards); err != nil {
				t.Fatal(err)
			}
			if n := rowsIn(t, f.pool, home)["context_blocks"]; n != 0 {
				t.Errorf("%d block(s) written into the key's home by a refused confirm", n)
			}
			if left := rowsIn(t, f.pool, lost); len(left) != 0 || cards != 0 {
				t.Errorf("left in the deleted tenant's scope: %v, %d staged write(s)", left, cards)
			}
		})
	}
}

// listingRouterKey mints a key with its home in home that may write lost as
// well; confirm makes it a confirm_writes key (set out of band, as an
// operator does).
func listingRouterKey(t *testing.T, f *inflightFixture, home, lost string, confirm bool) string {
	t.Helper()
	ctx := context.Background()
	var tenant string
	if err := f.pool.QueryRow(ctx, `SELECT tenant_id::text FROM context_tenant_scopes WHERE scope = $1`, home).Scan(&tenant); err != nil {
		t.Fatal(err)
	}
	k, raw, err := store.MintKeyWithQuota(ctx, f.pool, "listing "+home, home, []string{home, lost}, []string{lost}, tenant, "member", "optional", nil, store.AuditStamp{})
	if err != nil {
		t.Fatal(err)
	}
	if confirm {
		if _, err := f.pool.Exec(ctx, `UPDATE context_api_keys SET confirm_writes = true WHERE id = $1::uuid`, k.ID); err != nil {
			t.Fatal(err)
		}
	}
	return raw
}

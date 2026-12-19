//go:build integration

// The optional `sensitivity`
// ceiling on POST /api/search, applied SERVER-SIDE in the search statement
// together with the scope floor (pool.scope_sensitivity_floor).
//
// ORDER (derived from backends/trust.go, not guessed): public 0, internal 1,
// personal 2, credentials 3 — a HIGHER rank is the STRICTER level. The filter
// is a CEILING, so `sensitivity: "internal"` answers ranks 0 and 1 (public,
// internal) and refuses personal/credentials. That is the direction the only
// consumer needs (`ctx pack export --sensitivity public`: "Default: public,
// härter geht nicht"), and it is fail-closed: a caller asking for public can
// never be handed an internal block.
//
// RED before the change: the floored fixture — a `public` block in a scope
// whose floor is `internal` — is returned by `sensitivity: "public"`. The
// effective level is max(block.sensitivity, floor[scope]) (config.ScopeFloor.
// Apply), and only the SQL that carries the floor can drop it.
//
// Run with:
//
//	go test -tags=integration ./internal/handler/ -run TestSearchSensitivityFilter -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

// seedSensitivityBlock seeds one block of category "sensceil" in scope through
// the store write path, with the sensitivity under test explicitly classified
// as manual, and gives it a distinct updated_at so the keyset order is
// deterministic across pages.
func seedSensitivityBlock(t *testing.T, pool *pgxpool.Pool, scope, title, sens string, ageMinutes int) string {
	t.Helper()
	ctx := context.Background()
	b, err := store.UpsertBlock(ctx, pool, "sensceil", title, title+" sensceilneedle", nil, nil, scope, true,
		store.SensitivityWrite{Value: backends.Sensitivity(sens), Manual: true}, "")
	if err != nil {
		t.Fatalf("seed %s: %v", title, err)
	}
	// updated_at has no write-path hook: the fixture backdates it directly so
	// the keyset order across pages is deterministic.
	if _, err := pool.Exec(ctx,
		`UPDATE context_blocks SET updated_at = now() - make_interval(mins => $2) WHERE id = $1`,
		b.ID, ageMinutes); err != nil {
		t.Fatalf("stamp %s: %v", title, err)
	}
	return b.ID
}

func TestSearchSensitivityFilter_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)

	// Two read scopes: one without a floor, one with floor `internal`.
	const (
		plainScope   = "sensceil-plain"
		flooredScope = "sensceil-floored"
	)
	seedSensitivityBlock(t, pool, plainScope, "sensceil-plain-public", "public", 4)
	seedSensitivityBlock(t, pool, plainScope, "sensceil-plain-internal", "internal", 3)
	seedSensitivityBlock(t, pool, plainScope, "sensceil-plain-credentials", "credentials", 2)
	// Block level public, scope floor internal ⇒ effective internal.
	seedSensitivityBlock(t, pool, flooredScope, "sensceil-floored-public", "public", 1)

	ar := &auth.AuthResult{IsValid: true, ApiKeyID: "00000000-0000-7000-8000-000000000000",
		HomeScope: plainScope, ReadScopes: []string{plainScope, flooredScope}}
	h := NewSearchHandler(pool, staticConfigStore{cfg: &config.Config{
		Pool: config.PoolConfig{ScopeSensitivityFloor: config.ScopeFloor{flooredScope: backends.SensInternal}},
	}}, nil)

	search := func(t *testing.T, body map[string]any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/search", strings.NewReader(string(raw)))
		req = req.WithContext(context.WithValue(req.Context(), authResultKey, ar))
		rec := httptest.NewRecorder()
		h.HandleSearch(rec, req)
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode (status %d): %v — body %s", rec.Code, err, rec.Body.String())
		}
		return rec.Code, resp
	}
	titles := func(resp map[string]any) []string {
		t.Helper()
		var out []string
		for _, x := range resp["results"].([]any) {
			out = append(out, x.(map[string]any)["title"].(string))
		}
		return out
	}
	has := func(list []string, want string) bool {
		for _, s := range list {
			if s == want {
				return true
			}
		}
		return false
	}

	t.Run("without_the_field_the_answer_is_unchanged", func(t *testing.T) {
		code, resp := search(t, map[string]any{"category": "sensceil", "limit": 50})
		if code != http.StatusOK {
			t.Fatalf("status = %d", code)
		}
		got := titles(resp)
		if len(got) != 4 {
			t.Fatalf("unfiltered rows = %d (%v), want all 4 — no filter must change nothing", len(got), got)
		}
		if f := resp["filters"].(map[string]any); f["sensitivity"] != nil {
			t.Errorf("filters.sensitivity = %v on an unfiltered request, want absent", f["sensitivity"])
		}
	})

	t.Run("floor_raises_a_public_block_out_of_a_public_ceiling", func(t *testing.T) {
		// THE red case: block level public, scope floor internal, ceiling
		// public. Effective level internal > public ⇒ the block must NOT be in
		// the answer. Without the floor in the SQL it is.
		code, resp := search(t, map[string]any{"category": "sensceil", "limit": 50, "sensitivity": "public"})
		if code != http.StatusOK {
			t.Fatalf("status = %d", code)
		}
		got := titles(resp)
		if has(got, "sensceil-floored-public") {
			t.Errorf("floored public block in a sensitivity=public answer: %v", got)
		}
		if !has(got, "sensceil-plain-public") || len(got) != 1 {
			t.Errorf("sensitivity=public → %v, want exactly [sensceil-plain-public]", got)
		}
	})

	t.Run("order_is_a_ceiling_rank_le_filter", func(t *testing.T) {
		// Ceiling `internal` = ranks 0..1 (public, internal). The floored
		// public block ranks internal through its floor, so it stays; the
		// credentials block (rank 3) goes.
		code, resp := search(t, map[string]any{"category": "sensceil", "limit": 50, "sensitivity": "internal"})
		if code != http.StatusOK {
			t.Fatalf("status = %d", code)
		}
		got := titles(resp)
		if has(got, "sensceil-plain-credentials") {
			t.Errorf("credentials block in a sensitivity=internal answer: %v", got)
		}
		for _, want := range []string{"sensceil-plain-public", "sensceil-plain-internal", "sensceil-floored-public"} {
			if !has(got, want) {
				t.Errorf("sensitivity=internal misses %s: %v", want, got)
			}
		}
		if len(got) != 3 {
			t.Errorf("sensitivity=internal rows = %d (%v), want 3", len(got), got)
		}
		if f := resp["filters"].(map[string]any); f["sensitivity"] != "internal" {
			t.Errorf("filters.sensitivity = %v, want \"internal\" (the filter that ran)", f["sensitivity"])
		}
	})

	t.Run("keyset_and_compact_page_under_the_filter", func(t *testing.T) {
		// Three admissible rows at limit 2 ⇒ two pages; no page may carry the
		// credentials row, and the cursor must neither skip nor repeat a row.
		var seen []string
		body := map[string]any{"category": "sensceil", "limit": 2, "compact": true, "sensitivity": "internal"}
		for page := 0; page < 3; page++ {
			code, resp := search(t, body)
			if code != http.StatusOK {
				t.Fatalf("page %d: status = %d", page, code)
			}
			got := titles(resp)
			if has(got, "sensceil-plain-credentials") {
				t.Fatalf("page %d leaked the credentials row: %v", page, got)
			}
			seen = append(seen, got...)
			next := resp["next_after"]
			if next == nil {
				break
			}
			body["after"] = next
		}
		if len(seen) != 3 {
			t.Fatalf("paged rows = %d (%v), want 3 (no skip, no repeat)", len(seen), seen)
		}
		uniq := map[string]bool{}
		for _, s := range seen {
			uniq[s] = true
		}
		if len(uniq) != 3 {
			t.Fatalf("paged rows repeat: %v", seen)
		}
	})

	t.Run("fulltext_path_applies_the_same_ceiling", func(t *testing.T) {
		code, resp := search(t, map[string]any{"query": "sensceilneedle", "limit": 50, "sensitivity": "internal"})
		if code != http.StatusOK {
			t.Fatalf("status = %d", code)
		}
		got := titles(resp)
		if has(got, "sensceil-plain-credentials") || len(got) != 3 {
			t.Errorf("FTS sensitivity=internal → %v, want 3 rows without credentials", got)
		}
	})

	t.Run("unknown_level_is_a_caller_error", func(t *testing.T) {
		code, resp := search(t, map[string]any{"category": "sensceil", "sensitivity": "secret"})
		if code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", code)
		}
		if resp["success"] != false {
			t.Errorf("body = %v, want success:false", resp)
		}
	})
}

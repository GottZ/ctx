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
// Apply), and only a statement that carries the floor can drop it. The floor
// of this first test is the caller's own; TestSearchSensitivityCeilingOwnerFloor
// below is about the floor a scope's owner sets.
//
// Run with:
//
//	go test -tags=integration ./internal/handler/ -run TestSearchSensitivityFilter -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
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

// ceilSearch runs POST /api/search through h under keyCtx and returns the
// status and the titles of the answer's rows.
func ceilSearch(t *testing.T, h *SearchHandler, keyCtx context.Context, body map[string]any) (int, []string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/search", strings.NewReader(string(raw))).WithContext(keyCtx)
	rec := httptest.NewRecorder()
	h.HandleSearch(rec, req)
	var resp struct {
		Results []struct {
			Title string `json:"title"`
		} `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode (status %d): %v — body %s", rec.Code, err, rec.Body.String())
	}
	titles := make([]string, 0, len(resp.Results))
	for _, r := range resp.Results {
		titles = append(titles, r.Title)
	}
	return rec.Code, titles
}

// TestSearchSensitivityCeilingOwnerFloor: the floor the ceiling judges a
// block with is the scope OWNER's as well as the caller's.
// pool.scope_sensitivity_floor is tenant-overridable, and a caller reads
// scopes its own configuration says nothing about — one another tenant
// granted, or one of its own tenant when its home scope resolves another
// configuration. A floor only the owner set was not applied: a `public`
// ceiling answered a block the owner had raised to `internal`.
//
// The fixture is the one of the query path's owner-floor fold
// (TestQueryBackfillOwnerFloor): a caller of the default tenant that was
// granted read on a scope a second tenant owns, the production config.Store
// with the production tenant overlay, and the floor written as a settings row
// at the owner's configuration scope.
//
//	go test -tags=integration ./internal/handler/ -run TestSearchSensitivityCeilingOwnerFloor -count=1 -v
func TestSearchSensitivityCeilingOwnerFloor(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	// The tenant overlay builds a tenant's generation from the environment
	// and its rows, and the environment has to carry what the build requires.
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")

	const (
		foreignPublic = "sensceil-foreign-public"
		ownPublic     = "sensceil-own-public"
	)
	// requestFloor is the floor of the request's snapshot, the caller's
	// configuration as the handler reads it; nil in every case but the one
	// that pins it.
	var requestFloor config.ScopeFloor
	setup := func(t *testing.T, ownerFloor map[string]string, overlay func(*bfsFixture, *config.Store) config.TenantOverlay) (*SearchHandler, context.Context) {
		t.Helper()
		f := bfsSetup(t)
		if ownerFloor != nil {
			ownfSetFloor(t, f, bfsForeignScope, ownerFloor)
		}
		seedSensitivityBlock(t, f.pool, bfsForeignScope, foreignPublic, "public", 2)
		seedSensitivityBlock(t, f.pool, "private", ownPublic, "public", 1)
		keyCtx := ownfGrantedCaller(t, f)
		base := bw2Config()
		cs := config.NewStore(base)
		cs.SetOverlay(overlay(f, cs))
		// The caller's own configuration (the base: it is a key of the
		// default tenant) sets no floor unless the case sets requestFloor.
		request := *base
		request.Pool.ScopeSensitivityFloor = requestFloor
		return NewSearchHandler(f.pool, ownfConfigStore{Store: cs, request: &request}, f.reg), keyCtx
	}
	production := func(f *bfsFixture, _ *config.Store) config.TenantOverlay { return settings.TenantOverlay(f.pool) }
	body := func() map[string]any {
		return map[string]any{"category": "sensceil", "limit": 50, "sensitivity": "public"}
	}

	// Premise: without a floor the granted scope's public block is answered.
	t.Run("control_no_floor", func(t *testing.T) {
		h, keyCtx := setup(t, nil, production)
		code, got := ceilSearch(t, h, keyCtx, body())
		if code != http.StatusOK || !contains(got, foreignPublic) || !contains(got, ownPublic) {
			t.Fatalf("status %d, rows %v: want both public blocks without any floor", code, got)
		}
	})

	t.Run("owner_floor_takes_the_block_out", func(t *testing.T) {
		h, keyCtx := setup(t, map[string]string{bfsForeignScope: string(backends.SensInternal)}, production)
		code, got := ceilSearch(t, h, keyCtx, body())
		if code != http.StatusOK {
			t.Fatalf("status %d", code)
		}
		if contains(got, foreignPublic) {
			t.Errorf("a public ceiling answered a block whose owner floors its scope to internal: %v", got)
		}
		if !contains(got, ownPublic) {
			t.Errorf("the caller's own public block is missing: %v", got)
		}
		// At the floor's own level the block is back.
		b := body()
		b["sensitivity"] = "internal"
		if _, got := ceilSearch(t, h, keyCtx, b); !contains(got, foreignPublic) {
			t.Errorf("an internal ceiling does not answer the block floored to internal: %v", got)
		}
		// Without the field nothing is resolved and nothing changes.
		b = body()
		delete(b, "sensitivity")
		if _, got := ceilSearch(t, h, keyCtx, b); !contains(got, foreignPublic) || !contains(got, ownPublic) {
			t.Errorf("a search without the ceiling lost a row: %v", got)
		}
	})

	// An owner's configuration that does not build leaves no floor to judge
	// with: the search with a ceiling answers no page, never the base's floor.
	t.Run("owner_config_unreadable_fails_closed", func(t *testing.T) {
		failing := func(*bfsFixture, *config.Store) config.TenantOverlay {
			return func(context.Context, *config.Config, string) (*config.Config, error) {
				return nil, errors.New("overlay build failed")
			}
		}
		h, keyCtx := setup(t, map[string]string{bfsForeignScope: string(backends.SensInternal)}, failing)
		code, got := ceilSearch(t, h, keyCtx, body())
		if code != http.StatusInternalServerError || len(got) != 0 {
			t.Fatalf("status %d, rows %v: want 500 and no row when the owner's floor cannot be read", code, got)
		}
		b := body()
		delete(b, "sensitivity")
		if code, _ := ceilSearch(t, h, keyCtx, b); code != http.StatusOK {
			t.Errorf("a search without the ceiling answers %d: it reads no floor", code)
		}
	})

	// Under `credentials` no floor can take a scope out, so none is read: an
	// owner's configuration that does not build fails the ceilings below it
	// and not this one.
	t.Run("credentials_reads_no_floor", func(t *testing.T) {
		failing := func(*bfsFixture, *config.Store) config.TenantOverlay {
			return func(context.Context, *config.Config, string) (*config.Config, error) {
				return nil, errors.New("overlay build failed")
			}
		}
		h, keyCtx := setup(t, map[string]string{bfsForeignScope: string(backends.SensInternal)}, failing)
		b := body()
		b["sensitivity"] = "credentials"
		code, got := ceilSearch(t, h, keyCtx, b)
		if code != http.StatusOK || !contains(got, foreignPublic) || !contains(got, ownPublic) {
			t.Errorf("status %d, rows %v: want 200 and both blocks under credentials, whatever the owner's configuration does", code, got)
		}
		b["sensitivity"] = "personal"
		if code, got := ceilSearch(t, h, keyCtx, b); code != http.StatusInternalServerError || len(got) != 0 {
			t.Errorf("status %d, rows %v: want 500 and no row under personal", code, got)
		}
	})

	// A floor only the request's SNAPSHOT sets: the caller's configuration
	// floors the granted scope, and the scope's owner has a floor row of its
	// own that does not name it. The owners' fold reads nothing for the
	// scope, so only the snapshot's floor keeps the block out.
	t.Run("snapshot_floor_only", func(t *testing.T) {
		requestFloor = config.ScopeFloor{bfsForeignScope: backends.SensInternal}
		defer func() { requestFloor = nil }()
		h, keyCtx := setup(t, map[string]string{"sensceil-another-scope": string(backends.SensPersonal)}, production)
		code, got := ceilSearch(t, h, keyCtx, body())
		if code != http.StatusOK {
			t.Fatalf("status %d", code)
		}
		if contains(got, foreignPublic) {
			t.Errorf("a public ceiling answered a block the caller's snapshot floors to internal: %v", got)
		}
		if !contains(got, ownPublic) {
			t.Errorf("the caller's own public block is missing: %v", got)
		}
		b := body()
		b["sensitivity"] = "internal"
		if _, got := ceilSearch(t, h, keyCtx, b); !contains(got, foreignPublic) {
			t.Errorf("an internal ceiling does not answer the block floored to internal: %v", got)
		}
	})

	// A floor only the CALLER's configuration sets (a row at its home scope;
	// the owner of that scope, the default tenant, resolves _global) is not
	// in the owners' fold, and the request's snapshot is the base whenever
	// the caller's generation did not build. The ceiling reads the caller's
	// floor from a generation that says it was resolved.
	callerFloorRow := func(t *testing.T, h *SearchHandler) {
		t.Helper()
		pool := h.pool
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(),
				`DELETE FROM context_settings WHERE key = $1 AND scope = 'private'`, settings.ScopeFloorKey)
		})
	}
	t.Run("caller_floor_applies_from_the_resolved_generation", func(t *testing.T) {
		h, keyCtx := setup(t, nil, production)
		callerFloorRow(t, h)
		ownfSetFloor(t, &bfsFixture{pool: h.pool}, "private", map[string]string{"private": string(backends.SensInternal)})
		code, got := ceilSearch(t, h, keyCtx, body())
		if code != http.StatusOK {
			t.Fatalf("status %d", code)
		}
		if contains(got, ownPublic) {
			t.Errorf("a public ceiling answered a block the caller's own configuration floors to internal: %v", got)
		}
		if !contains(got, foreignPublic) {
			t.Errorf("the granted scope's public block is missing: %v", got)
		}
	})
	// A stored floor row the build cannot parse (one invalid level; the
	// settings API refuses such a value, a row written past it or by another
	// release can hold one) is dropped as a whole, and the generation is
	// built without it. The ceiling does not take that generation for the
	// caller's floor: the row names private as internal.
	t.Run("caller_floor_row_that_does_not_build_fails_closed", func(t *testing.T) {
		h, keyCtx := setup(t, nil, production)
		callerFloorRow(t, h)
		ownfSetFloor(t, &bfsFixture{pool: h.pool}, "private", map[string]string{"private": string(backends.SensInternal), "other": "secret"})
		code, got := ceilSearch(t, h, keyCtx, body())
		if code != http.StatusInternalServerError || len(got) != 0 {
			t.Fatalf("status %d, rows %v: want 500 and no row when the caller's floor row did not build", code, got)
		}
		b := body()
		b["sensitivity"] = "credentials"
		if code, _ := ceilSearch(t, h, keyCtx, b); code != http.StatusOK {
			t.Errorf("a credentials ceiling answers %d: it reads no floor", code)
		}
	})
	t.Run("caller_config_unreadable_fails_closed", func(t *testing.T) {
		failing := func(*bfsFixture, *config.Store) config.TenantOverlay {
			return func(context.Context, *config.Config, string) (*config.Config, error) {
				return nil, errors.New("overlay build failed")
			}
		}
		h, keyCtx := setup(t, nil, failing)
		callerFloorRow(t, h)
		ownfSetFloor(t, &bfsFixture{pool: h.pool}, "private", map[string]string{"private": string(backends.SensInternal)})
		code, got := ceilSearch(t, h, keyCtx, body())
		if code != http.StatusInternalServerError || len(got) != 0 {
			t.Fatalf("status %d, rows %v: want 500 and no row when the caller's floor cannot be read", code, got)
		}
		b := body()
		delete(b, "sensitivity")
		if code, _ := ceilSearch(t, h, keyCtx, b); code != http.StatusOK {
			t.Errorf("a search without the ceiling answers %d: it reads no floor", code)
		}
	})
}

// TestSearchSensitivityCeilingLeavesOutGrantOnlyBlocks: a block the caller
// reaches through a block grant only lies in a scope outside its read scopes,
// whose floor the ceiling did not resolve. A search with a ceiling does not
// answer it; the same search without the ceiling does.
func TestSearchSensitivityCeilingLeavesOutGrantOnlyBlocks(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := bfsSetup(t)
	const granted = "sensceil-granted-public"
	id := seedSensitivityBlock(t, f.pool, bfsForeignScope, granted, "public", 1)
	ctx := context.Background()
	if _, err := store.CreateBlockGrant(ctx, f.pool, id, store.DefaultTenantID, ""); err != nil {
		t.Fatalf("block grant: %v", err)
	}
	h := NewSearchHandler(f.pool, staticConfigStore{cfg: &config.Config{}}, f.reg)
	if _, got := ceilSearch(t, h, f.callerCtx, map[string]any{"category": "sensceil", "limit": 50}); !contains(got, granted) {
		t.Fatalf("premise: the granted block is not in the search without a ceiling: %v", got)
	}
	code, got := ceilSearch(t, h, f.callerCtx, map[string]any{"category": "sensceil", "limit": 50, "sensitivity": "credentials"})
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if contains(got, granted) {
		t.Errorf("a search with a ceiling answered a block outside the read scopes: %v", got)
	}
}

// TestSearchSensitivityCeilingTenantRowAwayFromTheFirstScope: a floor row a
// tenant keeps at another of its scopes than its first (a tenant admin's
// write lands at its key's home scope) holds under a ceiling for every
// reader of the tenant's scopes, not only for the keys whose home scope
// holds the row. The layout is the one of the first review of #744: the
// tenant owns three scopes, the floor of the third sits at the second, and
// the public block of the third is searched with `sensitivity: "public"` by
// a key of each home scope and by a key of another tenant that reads the
// scope through a grant, with a category and without one. The same in the default tenant, whose row sits at
// `private` and not at `_global`. Before #747 the key with the row's home
// scope got no rows and every other reader got the floored block.
//
// The fixture is #747's (TestTenantFloorHoldsForEveryKey): the floor is
// written through PUT /api/settings as the tenant admin, and the store is
// the production config.Store with the production tenant overlay.
//
//	go test -tags=integration ./internal/handler/ -run TestSearchSensitivityCeilingTenantRowAwayFromTheFirstScope -count=1 -v
func TestSearchSensitivityCeilingTenantRowAwayFromTheFirstScope(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	internal := string(backends.SensInternal)
	type reader struct {
		name string
		ar   *auth.AuthResult
	}
	check := func(t *testing.T, f *tfrFixture, scope, title string, readers []reader) {
		t.Helper()
		h := NewSearchHandler(f.pool, f.configStore(true), f.reg)
		for _, r := range readers {
			if !contains(r.ar.ReadScopes, scope) {
				t.Fatalf("premise: %s reads %v, want %s among them", r.name, r.ar.ReadScopes, scope)
			}
			keyCtx := context.WithValue(context.Background(), authResultKey, r.ar)
			// With the fixture's category the browse reads the second index
			// of migration 206, without one the first.
			for _, category := range []string{"tfr", ""} {
				name := r.name + ", category " + strconv.Quote(category)
				body := map[string]any{"limit": 50}
				if category != "" {
					body["category"] = category
				}
				if code, got := ceilSearch(t, h, keyCtx, body); code != http.StatusOK || !contains(got, title) {
					t.Fatalf("premise, %s: status %d, rows %v: the search without a ceiling does not answer %q", name, code, got, title)
				}
				body["sensitivity"] = "public"
				code, got := ceilSearch(t, h, keyCtx, body)
				if code != http.StatusOK {
					t.Fatalf("%s: status %d under a public ceiling", name, code)
				}
				if contains(got, title) {
					t.Errorf("%s: a public ceiling answered the block of %s, which its tenant floors to internal: %v", name, scope, got)
				}
				body["sensitivity"] = internal
				if _, got := ceilSearch(t, h, keyCtx, body); !contains(got, title) {
					t.Errorf("%s: an internal ceiling does not answer the block floored to internal: %v", name, got)
				}
			}
		}
	}

	t.Run("tenant_row_not_at_the_first_scope", func(t *testing.T) {
		f := tfrSetup(t)
		f.setFloor(t, f.admin, map[string]string{tfrFloored: internal}, tfrHome)
		granted := f.grantedReader(t, tfrFloored)
		check(t, f, tfrFloored, tfrTitle, []reader{
			{"key_with_the_rows_home_scope", f.key(t, "tfr-m", tfrHome, []string{tfrFloored}, f.tenant, auth.RoleMember)},
			{"other_key_same_tenant", f.key(t, "tfr-x", tfrFloored, nil, f.tenant, auth.RoleMember)},
			{"first_scope_key", f.key(t, "tfr-a", tfrFirst, []string{tfrFloored}, f.tenant, auth.RoleMember)},
			{"granted_other_tenant", granted},
		})
	})

	t.Run("default_tenant_row_not_at_global", func(t *testing.T) {
		f := tfrSetup(t)
		f.setFloor(t, f.defAdm, map[string]string{"private": internal}, "private")
		granted := f.grantedReader(t, "private")
		check(t, f, "private", tfrPrivate, []reader{
			{"key_with_the_rows_home_scope", f.key(t, "def-private", "private", nil, store.DefaultTenantID, auth.RoleMember)},
			{"other_key_same_tenant", f.key(t, "def-shared", "shared", []string{"private"}, store.DefaultTenantID, auth.RoleMember)},
			{"granted_other_tenant", granted},
		})
	})
}

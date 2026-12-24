//go:build integration

// The search by exact title (issue #343) shows a key nothing the search before
// it did not show that key.
//
// Two forms reach it: the `title` filter (REST and MCP) and a full-text search
// whose `types` names only never-ranked types and whose text is the exact
// title of a block, which is what the Hermes plugins send for a chain's head.
// The matrix below holds both, for every key, filter and ceiling, against two
// oracles that do not run the new statement:
//
//   - the ranked search itself: the same request with the words of the title in
//     another order. It matches the same rows by full text and is no exact
//     title, so it runs the statement as it was. Its rows with the title are
//     what the key was shown; the answer by title must be exactly those rows,
//     every key of every row included (the guard redaction of the metadata,
//     the untrusted marks).
//
//   - the fixture: which blocks the key may see is computed from the read
//     scopes its authentication resolves, the block grants, the archived flag,
//     the effective sensitivity (max(level, floor of the scope)) and the tags.
//
//     go test -tags=integration -p 1 ./internal/handler/ -run 'TestSearchExactTitle' -count=1 -v
package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	i343Title = "Compaction checkpoint head r343"
	// i343Words is i343Title with its words in another order: the same full-text
	// match, and no block has it as its title.
	i343Words = "r343 head checkpoint Compaction"
)

// i343Block is one block of the fixture and what decides who sees it.
type i343Block struct {
	id, title, category, scope, typeName string
	level                                backends.Sensitivity
	tags                                 []string
	archived                             bool
	grantedTo                            string // tenant id of a block grant
}

// i343Seed writes a block through the store's write path, and archives it
// through the store's archive when the fixture wants it so.
func i343Seed(t *testing.T, pool *pgxpool.Pool, b i343Block) i343Block {
	t.Helper()
	ctx := context.Background()
	got, err := store.UpsertBlock(ctx, pool, b.category, b.title,
		fmt.Sprintf("%s in %s %s (archived %v)", b.title, b.scope, b.category, b.archived), b.tags,
		map[string]any{"root_session_id": "r343"}, b.scope, true,
		store.SensitivityWrite{Value: b.level, Manual: true}, b.typeName)
	if err != nil {
		t.Fatalf("seed %+v: %v", b, err)
	}
	b.id = got.ID
	if b.archived {
		if gone, err := store.DeleteBlock(ctx, pool, b.id, []string{b.scope}); err != nil || gone == nil {
			t.Fatalf("archive %+v: %v (%v)", b, err, gone)
		}
	}
	return b
}

// i343Rows are the rows of an answer by id, each as its raw keys.
func i343Rows(t *testing.T, raw json.RawMessage) map[string]map[string]any {
	t.Helper()
	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("rows %s: %v", raw, err)
	}
	out := map[string]map[string]any{}
	for _, r := range rows {
		id := r["id"].(string)
		if _, twice := out[id]; twice {
			t.Fatalf("block %s twice in one answer", id)
		}
		out[id] = r
	}
	return out
}

// i343Titled keeps the rows titled exactly i343Title.
func i343Titled(rows map[string]map[string]any) map[string]map[string]any {
	out := maps.Clone(rows)
	maps.DeleteFunc(out, func(_ string, r map[string]any) bool { return r["title"] != i343Title })
	return out
}

func i343IDs(rows map[string]map[string]any) []string { return slices.Sorted(maps.Keys(rows)) }

func TestSearchExactTitleShowsOnlyWhatTheSearchShowed_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	// Tenant A owns three scopes; the last one no member key of A reads. Tenant
	// B owns one scope granted to A as a scope, and one of which A was granted
	// single blocks.
	const aHome, aSecond, aClosed, bShared, bHome = "i343-a-home", "i343-a-second", "i343-a-closed", "i343-b-shared", "i343-b-home"
	tenantA, tenantB := bgTenant(t, pool, "i343-a"), bgTenant(t, pool, "i343-b")
	for scope, tenant := range map[string]string{aHome: tenantA, aSecond: tenantA, aClosed: tenantA, bShared: tenantB, bHome: tenantB} {
		bgMapScope(t, pool, scope, tenant)
	}
	if _, err := store.CreateTenantGrant(ctx, pool, tenantA, bShared, ""); err != nil {
		t.Fatalf("scope grant: %v", err)
	}
	// The scope a-second is floored to internal: its public blocks count as
	// internal under a ceiling.
	floor := config.ScopeFloor{aSecond: backends.SensInternal}

	var blocks []i343Block
	secret := i343Seed(t, pool, i343Block{title: "i343 match", category: "i343-other", scope: bHome, typeName: "knowledge", level: backends.SensPublic})
	blocks = append(blocks, secret)
	for _, scope := range []string{aHome, aSecond, aClosed, bShared, bHome} {
		for i, level := range backends.SensitivityLevels {
			b := i343Block{title: i343Title, category: "i343-" + string(level), scope: scope, typeName: "checkpoint", level: level}
			if i%2 == 0 {
				b.tags = []string{"checkpoint-head", "ctx"}
			} else {
				b.tags = []string{"ctx"}
			}
			// The archived twin first: the identity is free again after it.
			twin := b
			twin.archived = true
			blocks = append(blocks, i343Seed(t, pool, twin), i343Seed(t, pool, b))
		}
		blocks = append(blocks,
			// The same title in a ranked type, and a title that only holds the words.
			i343Seed(t, pool, i343Block{title: i343Title, category: "i343-ranked", scope: scope, typeName: "knowledge", level: backends.SensPublic, tags: []string{"checkpoint-head"}}),
			i343Seed(t, pool, i343Block{title: i343Title + " part 001 of 034", category: "i343-public", scope: scope, typeName: "checkpoint", level: backends.SensPublic, tags: []string{"checkpoint-head", "ctx"}}))
	}
	// Block grants to A: every second titled block of b-home, archived ones and
	// active ones, and one of its own blocks (granted and readable at once).
	n := 0
	for i := range blocks {
		b := &blocks[i]
		if b.title != i343Title || (b.scope != bHome && b.scope != aHome) {
			continue
		}
		if n++; b.scope == bHome && n%2 == 0 || b.scope == aHome && b.category == "i343-public" {
			bgGrant(t, pool, b.id, tenantA)
			b.grantedTo = tenantA
		}
	}
	// A guard verdict that names a block of b-home: redacted for a key that does
	// not read b-home, in full for one that does.
	if _, err := pool.Exec(ctx, `UPDATE context_blocks
		SET metadata = metadata || jsonb_build_object('guard_matched_id', $1::text, 'guard_similarity', 0.97, 'guard_is_cross_scope', true)
		WHERE title = $2 AND category = 'i343-public'`, secret.id, i343Title); err != nil {
		t.Fatalf("guard verdict: %v", err)
	}

	reg := vw6Cfg(t, pool).Blocktypes
	cfg := staticConfigStore{cfg: &config.Config{Pool: config.PoolConfig{ScopeSensitivityFloor: floor}}}
	rest := NewSearchHandler(pool, cfg, reg)
	tool := mcpSearchHandler(MCPConfig{Pool: pool, Blocktypes: reg, Cfg: cfg})

	mint := func(home string, allowed []string, tenant, role string, admin bool) *auth.AuthResult {
		t.Helper()
		key, plain, err := store.MintKeyWithQuota(ctx, pool, "i343-"+home+"-"+role+fmt.Sprint(admin, len(allowed)), home, allowed, nil, tenant, role, auth.ScopeNarrowingOptional, nil, store.AuditStamp{})
		if err != nil {
			t.Fatalf("mint %s: %v", home, err)
		}
		if admin {
			if _, err := pool.Exec(ctx, `UPDATE context_api_keys SET is_admin = true WHERE id = $1::uuid`, key.ID); err != nil {
				t.Fatalf("admin: %v", err)
			}
		}
		ar, err := auth.Authenticate(ctx, pool, plain)
		if err != nil || !ar.IsValid || ar.IsAdmin != admin {
			t.Fatalf("authenticate %s: %v (%+v)", home, err, ar)
		}
		return ar
	}
	narrowed := *mint(aHome, []string{aSecond}, tenantA, "member", false)
	narrowed.ReadScopes, narrowed.Narrowed = []string{aSecond}, &auth.Narrowing{Read: []string{aSecond}}
	keys := []struct {
		name string
		ar   *auth.AuthResult
	}{
		{"A member of one scope", mint(aHome, nil, tenantA, "member", false)},
		{"A member of two scopes", mint(aHome, []string{aSecond}, tenantA, "member", false)},
		{"A tenant admin", mint(aSecond, nil, tenantA, "admin", false)},
		{"A server admin", mint(aHome, nil, tenantA, "owner", true)},
		{"A narrowed to one scope", &narrowed},
		{"B member", mint(bHome, nil, tenantB, "member", false)},
	}

	search := func(t *testing.T, ar *auth.AuthResult, body map[string]any) (map[string]map[string]any, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/search", strings.NewReader(string(raw)))
		req = req.WithContext(context.WithValue(ctx, authResultKey, ar))
		rec := httptest.NewRecorder()
		rest.HandleSearch(rec, req)
		var resp struct {
			Filters map[string]any  `json:"filters"`
			Results json.RawMessage `json:"results"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("REST %s: status %d, %v — %s", raw, rec.Code, err, rec.Body.String())
		}
		return i343Rows(t, resp.Results), resp.Filters
	}
	mcpSearch := func(t *testing.T, ar *auth.AuthResult, args map[string]any) map[string]map[string]any {
		t.Helper()
		raw, _ := json.Marshal(args)
		var in searchInput
		if err := json.Unmarshal(raw, &in); err != nil {
			t.Fatalf("tool arguments %s: %v", raw, err)
		}
		res, _, err := tool(context.WithValue(ctx, authResultKey, ar), nil, in)
		if err != nil || res.IsError {
			t.Fatalf("MCP %s: %v %s", raw, err, mcpTextOf(res))
		}
		var page struct {
			Results json.RawMessage `json:"results"`
		}
		if err := json.Unmarshal([]byte(mcpTextOf(res)), &page); err != nil {
			t.Fatalf("MCP %s: %v", raw, err)
		}
		return i343Rows(t, page.Results)
	}
	with := func(base map[string]any, more map[string]any) map[string]any {
		out := maps.Clone(base)
		maps.Copy(out, more)
		return out
	}

	requests, shown, granted, none := 0, 0, 0, 0
	for _, key := range keys {
		// visible is the fixture's own answer to a request with these filters.
		visible := func(typeName, category string, anyOf, allOf []string, ceiling string) []string {
			var ids []string
			for _, b := range blocks {
				inScope := slices.Contains(key.ar.ReadScopes, b.scope)
				byGrant := b.grantedTo != "" && b.grantedTo == key.ar.TenantID && key.ar.Narrowed == nil && ceiling == ""
				level := b.level
				if floor[b.scope].Rank() > level.Rank() && floor[b.scope] != "" {
					level = floor[b.scope]
				}
				if b.title != i343Title || b.archived || !inScope && !byGrant ||
					typeName != "" && b.typeName != typeName ||
					category != "" && b.category != category ||
					len(anyOf) > 0 && !slices.ContainsFunc(anyOf, func(s string) bool { return slices.Contains(b.tags, s) }) ||
					slices.ContainsFunc(allOf, func(s string) bool { return !slices.Contains(b.tags, s) }) ||
					ceiling != "" && level.Rank() > backends.Sensitivity(ceiling).Rank() {
					continue
				}
				if !inScope {
					granted++
				}
				ids = append(ids, b.id)
			}
			slices.Sort(ids)
			return ids
		}
		for _, category := range []string{"", "i343-public", "i343-personal", "i343-nowhere"} {
			for _, tags := range []struct{ anyOf, allOf []string }{{nil, nil}, {[]string{"checkpoint-head"}, nil}, {nil, []string{"checkpoint-head", "ctx"}}, {[]string{"i343-no-tag"}, nil}} {
				for _, ceiling := range []string{"", "public", "internal", "personal", "credentials"} {
					base := map[string]any{"limit": 50, "compact": false}
					if category != "" {
						base["category"] = category
					}
					if tags.anyOf != nil {
						base["tags"] = tags.anyOf
					}
					if tags.allOf != nil {
						base["tags_all"] = tags.allOf
					}
					if ceiling != "" {
						base["sensitivity"] = ceiling
					}
					name := fmt.Sprintf("%s, category %q, tags %v / %v, ceiling %q", key.name, category, tags.anyOf, tags.allOf, ceiling)
					heads := map[string]any{"types": []string{"checkpoint"}}
					requests++

					// What the key was shown: the ranked search as it was.
					ranked, _ := search(t, key.ar, with(with(base, heads), map[string]any{"query": i343Words}))
					before := i343Titled(ranked)
					want := visible("checkpoint", category, tags.anyOf, tags.allOf, ceiling)
					if got := i343IDs(before); !slices.Equal(got, want) {
						t.Fatalf("%s: premise: the ranked search shows %v, the fixture says %v", name, got, want)
					}
					shown += len(want)

					byText, _ := search(t, key.ar, with(with(base, heads), map[string]any{"query": i343Title}))
					if len(want) == 0 {
						// No block of that title for this key: the answer is the ranked one.
						none++
						if !reflect.DeepEqual(byText, ranked) {
							t.Errorf("%s: no titled block, the text search answers %v, the ranked search %v", name, i343IDs(byText), i343IDs(ranked))
						}
					} else if !reflect.DeepEqual(byText, before) {
						t.Errorf("%s: the title as text answers %v, the key was shown %v\n%v\n%v", name, i343IDs(byText), want, byText, before)
					}
					byTitle, filters := search(t, key.ar, with(with(base, heads), map[string]any{"title": i343Title}))
					if !reflect.DeepEqual(byTitle, before) {
						t.Errorf("%s: title with types answers %v, the key was shown %v", name, i343IDs(byTitle), want)
					}
					if filters["title"] != i343Title {
						t.Errorf("%s: filters.title = %v, want the title that was applied", name, filters["title"])
					}
					// Without types the filter names blocks of every type; the listing
					// is what showed those before.
					listed, _ := search(t, key.ar, base)
					anyType, _ := search(t, key.ar, with(base, map[string]any{"title": i343Title}))
					if wantAny := visible("", category, tags.anyOf, tags.allOf, ceiling); !reflect.DeepEqual(anyType, i343Titled(listed)) || !slices.Equal(i343IDs(anyType), wantAny) {
						t.Errorf("%s: title answers %v, the listing shows %v, the fixture says %v", name, i343IDs(anyType), i343IDs(i343Titled(listed)), wantAny)
					}
					if ceiling != "" {
						continue // the tool has no ceiling
					}
					args := with(with(base, heads), map[string]any{"include_content": true})
					delete(args, "compact")
					if got := mcpSearch(t, key.ar, with(args, map[string]any{"query": i343Title})); !reflect.DeepEqual(got, byText) {
						t.Errorf("%s: MCP answers %v to the title as text, REST %v", name, i343IDs(got), i343IDs(byText))
					}
					if got := mcpSearch(t, key.ar, with(args, map[string]any{"title": i343Title})); !reflect.DeepEqual(got, byTitle) {
						t.Errorf("%s: MCP answers %v to title, REST %v", name, i343IDs(got), i343IDs(byTitle))
					}
				}
			}
		}
	}
	// The matrix holds what it is about: requests that show blocks, blocks seen
	// through a grant only, and requests without a titled block.
	t.Logf("%d requests, %d blocks shown, %d through a block grant only, %d without a titled block", requests, shown, granted, none)
	if requests != len(keys)*4*4*5 || shown == 0 || granted == 0 || none == 0 {
		t.Errorf("premise: %d requests, %d blocks shown, %d by grant, %d empty", requests, shown, granted, none)
	}
	// The guard verdict of a titled block is in full for a key that reads the
	// matched block's scope, and absent for one that does not.
	for _, tc := range []struct {
		key  int
		want bool
	}{{0, false}, {5, true}} {
		rows, _ := search(t, keys[tc.key].ar, map[string]any{"title": i343Title, "category": "i343-public", "compact": false})
		if len(rows) == 0 {
			t.Errorf("%s: no titled public block", keys[tc.key].name)
		}
		for id, r := range rows {
			if _, got := r["metadata"].(map[string]any)["guard_matched_id"]; got != tc.want {
				t.Errorf("%s: block %s answers guard_matched_id %v, want %v", keys[tc.key].name, id, got, tc.want)
			}
		}
	}
	if ar := keys[1].ar; !slices.Contains(ar.ReadScopes, bShared) || slices.Contains(ar.ReadScopes, aClosed) || slices.Contains(ar.ReadScopes, bHome) {
		t.Errorf("premise: %s reads %v, want the granted scope and neither closed one", keys[1].name, ar.ReadScopes)
	}
}

// TestSearchExactTitleOfSeveralBlocks: one title in four categories of three
// scopes. All twelve blocks are the answer, newest first; the `title` filter
// pages through them like a listing, the title as text answers the newest up to
// its limit. And what the filter does next to a query and to
// search.leave_out_never_ranked.
func TestSearchExactTitleOfSeveralBlocks_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	scopes := []string{"i343-x", "i343-y", "i343-z"}
	var ids []string // oldest first
	for _, category := range []string{"k1", "k2", "k3", "k4"} {
		for _, scope := range scopes {
			ids = append(ids, i343Seed(t, pool, i343Block{title: i343Title, category: category, scope: scope, typeName: "checkpoint", level: backends.SensPublic}).id)
		}
	}
	i343Seed(t, pool, i343Block{title: i343Title + "!", category: "k1", scope: scopes[0], typeName: "checkpoint", level: backends.SensPublic})
	// Two more in a ranked type, outside the scopes this test's key reads by
	// default: they are what a search over a ranked type still ranks.
	const rankedScope = "i343-ranked"
	for _, title := range []string{i343Title, i343Title + " explained"} {
		i343Seed(t, pool, i343Block{title: title, category: "k1", scope: rankedScope, typeName: "knowledge", level: backends.SensPublic})
	}
	slices.Reverse(ids)
	reg := vw6Cfg(t, pool).Blocktypes
	ar := &auth.AuthResult{IsValid: true, TenantRole: auth.RoleMember, HomeScope: scopes[0], ReadScopes: scopes}
	search := func(body string) (got []string, next json.RawMessage, filters map[string]any) {
		t.Helper()
		h := NewSearchHandler(pool, staticConfigStore{cfg: &config.Config{Search: config.SearchConfig{LeaveOutNeverRanked: true}}}, reg)
		req := httptest.NewRequest(http.MethodPost, "/api/search", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), authResultKey, ar))
		rec := httptest.NewRecorder()
		h.HandleSearch(rec, req)
		var resp struct {
			Results []struct {
				ID string `json:"id"`
			} `json:"results"`
			Next    json.RawMessage `json:"next_after"`
			Filters map[string]any  `json:"filters"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d, %v (%s)", body, rec.Code, err, rec.Body.String())
		}
		for _, r := range resp.Results {
			got = append(got, r.ID)
		}
		return got, resp.Next, resp.Filters
	}

	// Paging the filter: 5, 5 and 2 blocks, no cursor after the last.
	var paged []string
	after := ""
	for _, want := range []int{5, 5, 2} {
		got, next, _ := search(fmt.Sprintf(`{"title":%q,"limit":5%s}`, i343Title, after))
		if len(got) != want || (string(next) == "null") != (want == 2) {
			t.Fatalf("page after %q: %d blocks, next_after %s", after, len(got), next)
		}
		paged = append(paged, got...)
		after = `,"after":` + string(next)
	}
	if !slices.Equal(paged, ids) {
		t.Errorf("the title pages through %v, want all twelve newest first %v", paged, ids)
	}
	if got, next, _ := search(fmt.Sprintf(`{"title":%q,"limit":12}`, i343Title)); !slices.Equal(got, ids) || string(next) != "null" {
		t.Errorf("a full last page: %v, next_after %s; want all twelve and no cursor", got, next)
	}
	// Of blocks written at one moment the id decides, on every page.
	if _, err := pool.Exec(context.Background(), `UPDATE context_blocks SET updated_at = '2026-11-01T00:00:00Z' WHERE title = $1`, i343Title); err != nil {
		t.Fatalf("one moment: %v", err)
	}
	slices.Sort(ids)
	slices.Reverse(ids)
	paged, after = nil, ""
	for range 3 {
		got, next, _ := search(fmt.Sprintf(`{"title":%q,"limit":5%s}`, i343Title, after))
		paged, after = append(paged, got...), `,"after":`+string(next)
	}
	if !slices.Equal(paged, ids) {
		t.Errorf("blocks of one updated_at page as %v, want by id %v", paged, ids)
	}
	// The title as text: the newest up to the limit, top matches without a cursor.
	if got, next, _ := search(fmt.Sprintf(`{"query":%q,"types":["checkpoint"],"limit":5}`, i343Title)); !slices.Equal(got, ids[:5]) || string(next) != "null" {
		t.Errorf("the title as text: %v, next_after %s; want the five newest %v", got, next, ids[:5])
	}
	// The filter leaves no type out, with and without a query, and a query has
	// to match as well.
	for body, want := range map[string]int{
		`{"title":"` + i343Title + `","limit":50}`:                             12,
		`{"title":"` + i343Title + `","query":"` + i343Words + `","limit":50}`: 12,
		`{"title":"` + i343Title + `","query":"quarzkopf","limit":50}`:         0,
		`{"title":"` + i343Title + `","types":["knowledge"],"limit":50}`:       0,
		`{"title":"` + i343Title + `","types_exclude":["checkpoint"]}`:         0,
		`{"title":"` + strings.ToLower(i343Title) + `","limit":50}`:            0,
		`{"title":"","query":"` + i343Words + `","limit":50}`:                  0, // no filter: the setting leaves checkpoint out
	} {
		got, _, filters := search(body)
		if len(got) != want {
			t.Errorf("%s: %d blocks, want %d", body, len(got), want)
		}
		if _, echoed := filters["title"]; echoed == strings.Contains(body, `"title":""`) {
			t.Errorf("%s: filters %v", body, filters)
		}
	}
	// The title as text is a lookup only when every named type is never ranked.
	// Over a ranked type, alone or beside one, the search ranks as it did.
	ar.ReadScopes = append(slices.Clone(scopes), rankedScope)
	for body, want := range map[string]int{
		`{"query":"` + i343Title + `","types":["knowledge"],"limit":50}`:                                 2,
		`{"query":"` + i343Title + `","types":["checkpoint","knowledge"],"limit":50}`:                    15,
		`{"query":"` + i343Title + `","types":["checkpoint"],"limit":50}`:                                12,
		`{"query":"` + i343Title + `","types":["checkpoint"],"types_exclude":["checkpoint"],"limit":50}`: 0,
		`{"query":"` + i343Title + `","types":["checkpoint","system-meta"],"category":"k1","limit":50}`:  3,
		`{"query":"` + i343Title + `","types":["checkpoint","no-such-type"],"category":"k1","limit":50}`: 4,
	} {
		if got, _, _ := search(body); len(got) != want {
			t.Errorf("%s: %d blocks, want %d", body, len(got), want)
		}
	}
}

// TestSearchExactTitleKeepsTheClusterFacet: the facet narrows a search by title
// as it narrows a listing, and a foreign topic adds nothing to it.
func TestSearchExactTitleKeepsTheClusterFacet_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	c6Seed(t, pool)
	bgBlock(t, pool, "private", "in no topic")
	// The title as text needs a never-ranked type and the registry that says so.
	reg := vw6Cfg(t, pool).Blocktypes
	if _, err := pool.Exec(context.Background(), `UPDATE context_blocks SET type_name = 'checkpoint'`); err != nil {
		t.Fatalf("type: %v", err)
	}
	const member, foreign = "blk-019e7000-0000-7000-9000-0000000000a1", "blk-019e7000-0000-7000-9000-0000000000a2"
	for _, tc := range []struct {
		name  string
		facet bool
		body  map[string]any
		count int
	}{
		{"a member of the topic", true, map[string]any{"title": member, "cluster": c6TopicPrivate}, 1},
		{"a block in no topic", true, map[string]any{"title": "in no topic", "cluster": c6TopicPrivate}, 0},
		{"a block in no topic, the facet off", false, map[string]any{"title": "in no topic", "cluster": c6TopicPrivate}, 1},
		{"a member of another scope", true, map[string]any{"title": foreign, "cluster": c6TopicWork}, 0},
		{"a member asked for in a foreign topic", true, map[string]any{"title": member, "cluster": c6TopicWork}, 0},
		{"a foreign title without the facet", true, map[string]any{"title": foreign}, 0},
		{"as text, a member of the topic", true, map[string]any{"query": member, "types": []string{"checkpoint"}, "cluster": c6TopicPrivate}, 1},
		{"as text, a block in no topic", true, map[string]any{"query": "in no topic", "types": []string{"checkpoint"}, "cluster": c6TopicPrivate}, 0},
		{"as text, a block in no topic, the facet off", false, map[string]any{"query": "in no topic", "types": []string{"checkpoint"}, "cluster": c6TopicPrivate}, 1},
	} {
		h := NewSearchHandler(pool, staticConfigStore{cfg: &config.Config{ClusterOps: config.ClusterOpsConfig{FacetEnabled: tc.facet}}}, reg)
		code, body := c6Do(t, h, tc.body)
		if code != http.StatusOK || !strings.Contains(body, fmt.Sprintf(`"count":%d,`, tc.count)) {
			t.Errorf("%s: status %d, want %d blocks: %s", tc.name, code, tc.count, body)
		}
	}
}

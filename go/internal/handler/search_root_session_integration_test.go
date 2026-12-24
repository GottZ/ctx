//go:build integration

// The search inside one root session (issue #343) shows a key nothing the
// search before it did not show that key, leaves nothing of the session out,
// and ranks it the same.
//
// The oracle is the search as it was: the same request, for the same key,
// without root_session, runs the statement over the stored vectors. Its rows
// that belong to the session, in its order, every key of every row included,
// are what the search with root_session has to answer. Which rows belong to
// the session is the fixture's own knowledge: the ones that name it, and the
// ones a manifest of the session lists that the key may read.
//
//	go test -tags=integration -p 1 ./internal/handler/ -run 'TestSearchRootSession' -count=1 -v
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
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

const (
	rsRoot  = "20261224_070000_root"
	rsOther = "20261224_070000_other"
	rsWord  = "quasar"
)

// rsBlock is one block of the fixture and what decides whether it is of the
// session and who sees it.
type rsBlock struct {
	id, title, category, scope, typeName string
	text                                 string
	level                                backends.Sensitivity
	tags                                 []string
	root                                 string   // metadata.root_session_id
	lists                                any      // metadata.source_block_ids as it is written
	listed                               []string // the ids in lists that name blocks
	archived                             bool
	grantedTo                            string
}

func rsSeed(t *testing.T, pool *pgxpool.Pool, b rsBlock) rsBlock {
	t.Helper()
	ctx := context.Background()
	if b.typeName == "" {
		b.typeName = "checkpoint"
	}
	metadata := map[string]any{"platform": "cli"}
	if b.root != "" {
		metadata["root_session_id"] = b.root
	}
	if b.lists != nil {
		metadata["source_block_ids"] = b.lists
	}
	got, err := store.UpsertBlock(ctx, pool, b.category, b.title, b.text, b.tags, metadata, b.scope, true,
		store.SensitivityWrite{Value: b.level, Manual: true}, b.typeName)
	if err != nil {
		t.Fatalf("seed %+v: %v", b, err)
	}
	b.id = got.ID
	return b
}

// rsRows are the rows of an answer in their order, each as its raw keys.
func rsRows(t *testing.T, raw json.RawMessage) []map[string]any {
	t.Helper()
	rows := []map[string]any{}
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("rows %s: %v", raw, err)
	}
	return rows
}

func TestSearchRootSessionShowsOnlyWhatTheSearchShowed_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()

	// Tenant A owns three scopes; no member key of A reads the last one. Tenant
	// B owns one scope granted to A as a scope, and one of which A was granted
	// single blocks.
	const aHome, aSecond, aClosed, bShared, bHome = "rs-a-home", "rs-a-second", "rs-a-closed", "rs-b-shared", "rs-b-home"
	tenantA, tenantB := bgTenant(t, pool, "rs-a"), bgTenant(t, pool, "rs-b")
	for scope, tenant := range map[string]string{aHome: tenantA, aSecond: tenantA, aClosed: tenantA, bShared: tenantB, bHome: tenantB} {
		bgMapScope(t, pool, scope, tenant)
	}
	if _, err := store.CreateTenantGrant(ctx, pool, tenantA, bShared, ""); err != nil {
		t.Fatalf("scope grant: %v", err)
	}
	floor := config.ScopeFloor{aSecond: backends.SensInternal}

	blocks := map[string]*rsBlock{}
	const shared = "a part titled like others" // one title in many categories and scopes
	n := 0
	add := func(b rsBlock) *rsBlock {
		n++
		if b.title == "" {
			b.title = fmt.Sprintf("saved part %02d", n)
		}
		if b.text == "" {
			// Ranks that differ, and pairs that share one.
			b.text = strings.Repeat("Die Sitzungen sprachen über einen "+rsWord+". ", 1+n/2%4) + "The sessions talked about lines."
		}
		b = rsSeed(t, pool, b)
		blocks[b.id] = &b
		return &b
	}
	secret := add(rsBlock{title: "guard match", category: "rs-other", scope: bHome, typeName: "knowledge", level: backends.SensPublic, text: "nothing"})
	for _, scope := range []string{aHome, aSecond, aClosed, bShared, bHome} {
		// Parts that name the session, and parts only the manifest of the scope lists.
		add(rsBlock{category: "rs-public", scope: scope, level: backends.SensPublic, root: rsRoot, tags: []string{"part", "ctx"}})
		add(rsBlock{title: shared, category: "rs-personal", scope: scope, level: backends.SensPersonal, root: rsRoot, tags: []string{"part"}})
		var ids []string
		for _, level := range []backends.Sensitivity{backends.SensPublic, backends.SensInternal, backends.SensCredentials} {
			part := rsBlock{category: "rs-" + string(level), scope: scope, level: level, tags: []string{"part", "ctx"}}
			if level != backends.SensPublic {
				part.title = shared
			}
			ids = append(ids, add(part).id)
		}
		// The manifest lies above every ceiling but one, and repeats an entry.
		add(rsBlock{title: "manifest of " + scope, category: "rs-public", scope: scope, level: backends.SensCredentials, root: rsRoot,
			lists: append(ids, ids[0]), listed: ids, tags: []string{"manifest", "ctx"}, text: "A manifest. " + rsWord})
		// A part of another session, in the same category and with the same words.
		add(rsBlock{category: "rs-public", scope: scope, level: backends.SensPublic, root: rsOther, tags: []string{"part", "ctx"}})
	}
	// Parts of a-home that only a manifest of another scope lists: of a scope no
	// member of A reads, and of one whose manifest was granted to A.
	byClosed := add(rsBlock{title: "listed by a manifest of a-closed", category: "rs-public", scope: aHome, level: backends.SensPublic, tags: []string{"part"}})
	add(rsBlock{title: "manifest in a-closed", category: "rs-public", scope: aClosed, level: backends.SensPublic, root: rsRoot, lists: []string{byClosed.id}, listed: []string{byClosed.id}, text: "A manifest."})
	byGrant := add(rsBlock{title: "listed by a granted manifest", category: "rs-public", scope: aHome, level: backends.SensPublic, tags: []string{"part"}})
	grantedManifest := add(rsBlock{title: "manifest granted to A", category: "rs-public", scope: bHome, level: backends.SensPublic, root: rsRoot, lists: []string{byGrant.id}, listed: []string{byGrant.id}, text: "A manifest."})
	// And one that only a manifest of a-second lists, a scope whose floor puts it
	// above the ceiling public; the part stands below it.
	byFloored := add(rsBlock{title: "listed by a manifest of a-second", category: "rs-public", scope: aHome, level: backends.SensPublic, tags: []string{"part"}})
	add(rsBlock{title: "manifest in a-second", category: "rs-public", scope: aSecond, level: backends.SensPublic, root: rsRoot, lists: []string{byFloored.id}, listed: []string{byFloored.id}, text: "A manifest."})
	// A manifest of A that lists a block of b-home: the list opens nothing.
	foreign := add(rsBlock{title: "part of b-home", category: "rs-public", scope: bHome, level: backends.SensPublic, tags: []string{"part"}})
	add(rsBlock{title: "manifest that lists a foreign block", category: "rs-public", scope: aHome, level: backends.SensPublic, root: rsRoot, lists: []string{foreign.id}, listed: []string{foreign.id}, text: "A manifest."})
	// What no session answer holds: a block only an archived manifest lists, one
	// only a block of another type lists, an archived part, listed blocks of
	// another type; and lists that are none.
	byArchived := add(rsBlock{title: "listed by an archived manifest", category: "rs-public", scope: aHome, level: backends.SensPublic})
	gone := add(rsBlock{title: "archived manifest", category: "rs-public", scope: aHome, level: backends.SensPublic, root: rsRoot, lists: []string{byArchived.id}, listed: []string{byArchived.id}, text: "A manifest."})
	byInsight := add(rsBlock{title: "source of an insight", category: "rs-public", scope: aHome, level: backends.SensPublic})
	add(rsBlock{title: "insight", category: "rs-public", scope: aHome, typeName: "insight", level: backends.SensPublic, root: rsRoot, lists: []string{byInsight.id}, listed: []string{byInsight.id}})
	oldPart := add(rsBlock{title: "archived part", category: "rs-public", scope: aHome, level: backends.SensPublic, root: rsRoot})
	note := add(rsBlock{title: "a note", category: "rs-public", scope: aHome, typeName: "knowledge", level: backends.SensPublic})
	add(rsBlock{title: "manifest with a list of anything", category: "rs-public", scope: aHome, level: backends.SensPublic, root: rsRoot, text: "A manifest.",
		lists: []any{"no uuid", 5, nil, map[string]any{"id": note.id}, "", "019a0000-0000-7000-8000-00000000dead", note.id, oldPart.id}, listed: []string{note.id, oldPart.id}})
	add(rsBlock{title: "manifest with a word for a list", category: "rs-public", scope: aHome, level: backends.SensPublic, root: rsRoot, text: "A manifest.", lists: byArchived.id})
	for _, b := range []*rsBlock{gone, oldPart} {
		if dead, err := store.DeleteBlock(ctx, pool, b.id, []string{b.scope}); err != nil || dead == nil {
			t.Fatalf("archive %s: %v (%v)", b.title, err, dead)
		}
		b.archived = true
	}
	// Block grants to A: the manifest above, half of the blocks of b-home that
	// are of the session, and a block A reads anyway.
	bgGrant(t, pool, grantedManifest.id, tenantA)
	grantedManifest.grantedTo = tenantA
	n = 0
	for _, id := range slices.Sorted(maps.Keys(blocks)) {
		b := blocks[id]
		if b.grantedTo == "" && b.typeName == "checkpoint" && b.id != foreign.id && (b.scope == bHome && b.lists == nil || b.id == byGrant.id) {
			if n++; n%2 == 0 || b.id == byGrant.id {
				bgGrant(t, pool, b.id, tenantA)
				b.grantedTo = tenantA
			}
		}
	}
	// A guard verdict that names a block of b-home: redacted for a key that does
	// not read b-home, in full for one that does.
	if _, err := pool.Exec(ctx, `UPDATE context_blocks
		SET metadata = metadata || jsonb_build_object('guard_matched_id', $1::text, 'guard_similarity', 0.97, 'guard_is_cross_scope', true)
		WHERE category = 'rs-personal'`, secret.id); err != nil {
		t.Fatalf("guard verdict: %v", err)
	}

	reg := vw6Cfg(t, pool).Blocktypes
	cfg := staticConfigStore{cfg: &config.Config{Pool: config.PoolConfig{ScopeSensitivityFloor: floor}}}
	rest := NewSearchHandler(pool, cfg, reg)
	tool := mcpSearchHandler(MCPConfig{Pool: pool, Blocktypes: reg, Cfg: cfg})
	mint := func(home string, allowed []string, tenant, role string, admin bool) *auth.AuthResult {
		t.Helper()
		key, plain, err := store.MintKeyWithQuota(ctx, pool, "rs-"+home+"-"+role+fmt.Sprint(admin, len(allowed)), home, allowed, nil, tenant, role, auth.ScopeNarrowingOptional, nil, store.AuditStamp{})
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
	reads := func(scopes ...string) *auth.AuthResult {
		ar := *mint(aHome, nil, tenantA, "admin", false)
		ar.ReadScopes = scopes
		return &ar
	}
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
		{"a reader of a-home and a-closed", reads(aHome, aClosed)},
		{"a reader of a-home and b-home", reads(aHome, bHome)},
	}

	search := func(t *testing.T, ar *auth.AuthResult, body map[string]any) (rows []map[string]any, filters map[string]any, next any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/search", strings.NewReader(string(raw)))
		req = req.WithContext(context.WithValue(ctx, authResultKey, ar))
		rec := httptest.NewRecorder()
		rest.HandleSearch(rec, req)
		var resp struct {
			Filters map[string]any  `json:"filters"`
			Results json.RawMessage `json:"results"`
			Next    any             `json:"next_after"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("REST %s: status %d, %v — %s", raw, rec.Code, err, rec.Body.String())
		}
		return rsRows(t, resp.Results), resp.Filters, resp.Next
	}
	mcpSearch := func(t *testing.T, ar *auth.AuthResult, args map[string]any) []map[string]any {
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
		return rsRows(t, page.Results)
	}
	with := func(base map[string]any, more map[string]any) map[string]any {
		out := maps.Clone(base)
		maps.Copy(out, more)
		return out
	}

	requests, shown, listedOnly, granted, none := 0, 0, 0, 0, 0
	seen := map[string]bool{}
	for _, key := range keys {
		// ofSession is the fixture's answer: the blocks of the session for this
		// key, whatever the filters, and which of them name it themselves.
		ofSession := func(ceiling bool) map[string]bool {
			member := map[string]bool{}
			for _, b := range blocks {
				readable := slices.Contains(key.ar.ReadScopes, b.scope) ||
					b.grantedTo != "" && b.grantedTo == key.ar.TenantID && key.ar.Narrowed == nil && !ceiling
				if b.root != rsRoot || b.typeName != "checkpoint" || b.archived || !readable {
					continue
				}
				member[b.id] = true
				for _, id := range b.listed {
					member[id] = true
				}
			}
			return member
		}
		for _, category := range []string{"", "rs-public", "rs-nowhere"} {
			for _, more := range []map[string]any{{}, {"tags": []string{"part"}}, {"tags_all": []string{"part", "ctx"}}, {"tags": []string{"no-tag"}}, {"types_exclude": []string{"checkpoint"}}, {"title": shared}} {
				for _, query := range []string{"", rsWord, "Sitzung über Quasare", "session line", "nowhere"} {
					for _, ceiling := range []string{"", "public", "internal", "personal", "credentials"} {
						base := with(more, map[string]any{"limit": 50, "types": []string{"checkpoint"}})
						if category != "" {
							base["category"] = category
						}
						if query != "" {
							base["query"] = query
						}
						if ceiling != "" {
							base["sensitivity"] = ceiling
						}
						compact := requests%2 == 0
						base["compact"] = compact
						requests++
						name := fmt.Sprintf("%s, category %q, %v, query %q, ceiling %q", key.name, category, more, query, ceiling)

						before, _, _ := search(t, key.ar, base)
						if len(before) >= 50 {
							t.Fatalf("%s: premise: the search over every session is cut at its limit", name)
						}
						member := ofSession(ceiling != "")
						want := []map[string]any{}
						for _, r := range before {
							if id := r["id"].(string); member[id] {
								want = append(want, r)
								seen[id] = true
								if blocks[id].root == "" {
									listedOnly++
								}
								if !slices.Contains(key.ar.ReadScopes, blocks[id].scope) {
									granted++
								}
							}
						}
						shown += len(want)
						if len(want) == 0 {
							none++
						}
						got, filters, _ := search(t, key.ar, with(base, map[string]any{"root_session": rsRoot}))
						if !reflect.DeepEqual(got, want) {
							t.Errorf("%s: the session answers\n%v\nthe search showed of it\n%v", name, rsTitles(got), rsTitles(want))
							for i := range got {
								if i < len(want) && !reflect.DeepEqual(got[i], want[i]) {
									t.Errorf("row %d:\n%v\n%v", i, got[i], want[i])
									break
								}
							}
						}
						if filters["root_session"] != rsRoot {
							t.Errorf("%s: filters.root_session = %v, want the session that was searched", name, filters["root_session"])
						}
						if ceiling != "" || compact {
							continue // the tool has no ceiling, and answers its own compact form
						}
						args := with(base, map[string]any{"include_content": true, "root_session": rsRoot})
						delete(args, "compact")
						if tool := mcpSearch(t, key.ar, args); !reflect.DeepEqual(tool, got) {
							t.Errorf("%s: MCP answers %v, REST %v", name, rsTitles(tool), rsTitles(got))
						}
					}
				}
			}
		}
		// The listing pages through the same blocks, and says when it ends.
		whole, _, next := search(t, key.ar, map[string]any{"types": []string{"checkpoint"}, "root_session": rsRoot, "limit": 50, "compact": false})
		if next != nil {
			t.Errorf("%s: a listing that ends names a next page %v", key.name, next)
		}
		paged := []map[string]any{}
		var after any
		for page := 0; page < 40; page++ {
			body := map[string]any{"types": []string{"checkpoint"}, "root_session": rsRoot, "limit": 3, "compact": false}
			if after != nil {
				body["after"] = after
			}
			rows, _, next := search(t, key.ar, body)
			paged = append(paged, rows...)
			if after = next; after == nil {
				break
			}
		}
		if !reflect.DeepEqual(paged, whole) {
			t.Errorf("%s: the pages hold %v, the listing %v", key.name, rsTitles(paged), rsTitles(whole))
		}
	}
	t.Logf("%d requests, %d blocks shown, %d of them by a manifest's list alone, %d through a block grant, %d requests without a block", requests, shown, listedOnly, granted, none)
	if shown == 0 || listedOnly == 0 || granted == 0 || none == 0 {
		t.Errorf("premise: %d blocks shown, %d by list, %d by grant, %d empty", shown, listedOnly, granted, none)
	}
	// Who sees the parts another scope's manifest lists, and what nobody sees.
	for title, want := range map[string]bool{byClosed.title: true, byGrant.title: true, foreign.title: true,
		byArchived.title: false, byInsight.title: false, oldPart.title: false, note.title: false, "insight": false} {
		got := false
		for id := range seen {
			got = got || blocks[id].title == title
		}
		if got != want {
			t.Errorf("%q in an answer of the session: %v, want %v", title, got, want)
		}
	}
	for _, tc := range []struct {
		key   int
		title string
		want  bool
	}{
		{0, byClosed.title, false}, {6, byClosed.title, true},
		{0, byGrant.title, true}, {4, byGrant.title, false},
		{0, foreign.title, false}, {5, foreign.title, false}, {7, foreign.title, true},
	} {
		rows, _, _ := search(t, keys[tc.key].ar, map[string]any{"types": []string{"checkpoint"}, "root_session": rsRoot, "limit": 50})
		if got := slices.Contains(rsTitles(rows), tc.title); got != tc.want {
			t.Errorf("%s: %q in the session %v, want %v (reads %v)", keys[tc.key].name, tc.title, got, tc.want, keys[tc.key].ar.ReadScopes)
		}
	}
}

func rsTitles(rows []map[string]any) []string {
	titles := make([]string, len(rows))
	for i, r := range rows {
		titles[i], _ = r["title"].(string)
	}
	return titles
}

// TestSearchRootSessionNeedsTheCheckpointType: root_session without types
// ["checkpoint"] is the caller's error on both transports and the chat tool,
// before anything is read, and the answer of a search without the field names no such filter.
func TestSearchRootSessionNeedsTheCheckpointType_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	reg := vw6Cfg(t, pool).Blocktypes
	cfg := staticConfigStore{cfg: &config.Config{}}
	rest := NewSearchHandler(pool, cfg, reg)
	assistant := NewChatHandler(pool, cfg, nil, nil, nil, reg, nil)
	tool := mcpSearchHandler(MCPConfig{Pool: pool, Blocktypes: reg, Cfg: cfg})
	ctx := context.WithValue(context.Background(), authResultKey, &auth.AuthResult{IsValid: true, TenantRole: auth.RoleMember, HomeScope: "rs-x", ReadScopes: []string{"rs-x"}})
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{`{"root_session":"r"}`, false},
		{`{"root_session":"r","query":"q"}`, false},
		{`{"root_session":"r","types":[]}`, false},
		{`{"root_session":"r","types":["knowledge"]}`, false},
		{`{"root_session":"r","types":["checkpoint","insight"]}`, false},
		{`{"root_session":"r","types":["checkpoint"]}`, true},
		{`{"root_session":"","types":["knowledge"]}`, true},
		{`{"types":["checkpoint"]}`, true},
	} {
		rec := httptest.NewRecorder()
		rest.HandleSearch(rec, httptest.NewRequest(http.MethodPost, "/api/search", strings.NewReader(tc.body)).WithContext(ctx))
		var resp struct {
			Error   string         `json:"error"`
			Filters map[string]any `json:"filters"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s: %v", tc.body, err)
		}
		if want := map[bool]int{true: http.StatusOK, false: http.StatusBadRequest}[tc.ok]; rec.Code != want {
			t.Errorf("REST %s: status %d, want %d", tc.body, rec.Code, want)
		}
		if !tc.ok && resp.Error != store.ErrRootSessionTypes.Error() {
			t.Errorf("REST %s: %q, want the rule", tc.body, resp.Error)
		}
		if _, echoed := resp.Filters["root_session"]; echoed != strings.Contains(tc.body, `"r"`) && tc.ok {
			t.Errorf("REST %s: filters %v", tc.body, resp.Filters)
		}
		var in searchInput
		if err := json.Unmarshal([]byte(tc.body), &in); err != nil {
			t.Fatal(err)
		}
		res, _, err := tool(ctx, nil, in)
		if err != nil || res.IsError == tc.ok || !tc.ok && !strings.Contains(mcpTextOf(res), store.ErrRootSessionTypes.Error()) {
			t.Errorf("MCP %s: %v %s", tc.body, err, mcpTextOf(res))
		}
		out := assistant.turnExecutor(ctx, cfg.cfg).Run(ctx, "rs-x", []string{"rs-x"}, "", llm.ToolCall{Function: llm.ToolCallFunction{Name: "ctx_search", Arguments: json.RawMessage(tc.body)}})
		if out.OK != tc.ok || !tc.ok && !strings.Contains(out.Content, "root_session searches the checkpoint blocks of one session") {
			t.Errorf("chat %s: ok %v, %s", tc.body, out.OK, out.Content)
		}
	}
}

// TestSearchRootSessionOnTheChatTool: the web chat's ctx_search answers the
// blocks of the session REST answers, in its scopes and up to its own limit.
func TestSearchRootSessionOnTheChatTool_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	part := rsSeed(t, pool, rsBlock{title: "a shared part", category: "k", scope: "rs-x", level: backends.SensPublic, text: rsWord})
	rsSeed(t, pool, rsBlock{title: "a manifest", category: "k", scope: "rs-x", level: backends.SensPublic, text: "A manifest.", root: rsRoot, lists: []string{part.id}})
	rsSeed(t, pool, rsBlock{title: "an old part", category: "k", scope: "rs-x", level: backends.SensPublic, text: rsWord + " " + rsWord, root: rsRoot})
	rsSeed(t, pool, rsBlock{title: "another session", category: "k", scope: "rs-x", level: backends.SensPublic, text: rsWord, root: rsOther})
	rsSeed(t, pool, rsBlock{title: "another scope", category: "k", scope: "rs-y", level: backends.SensPublic, text: rsWord, root: rsRoot})
	ar := &auth.AuthResult{IsValid: true, TenantRole: auth.RoleMember, HomeScope: "rs-x", ReadScopes: []string{"rs-x"}}
	s := i342cWire(t, pool, vw6Cfg(t, pool).Blocktypes, ar, true)
	for _, tc := range []struct {
		args string
		want []string
	}{
		{`{"root_session":"` + rsRoot + `","types":["checkpoint"],"query":"` + rsWord + `"}`, []string{"an old part", "a shared part"}},
		{`{"root_session":"` + rsRoot + `","types":["checkpoint"],"query":"` + rsWord + `","limit":1}`, []string{"an old part"}},
		{`{"root_session":"` + rsRoot + `","types":["checkpoint"]}`, []string{"an old part", "a manifest", "a shared part"}},
		{`{"root_session":"nobody","types":["checkpoint"],"query":"` + rsWord + `"}`, []string{}},
	} {
		var resp struct {
			Blocks []struct {
				Title string `json:"title"`
			} `json:"blocks"`
		}
		if err := json.Unmarshal([]byte(s.chatRaw(t, tc.args)), &resp); err != nil {
			t.Fatal(err)
		}
		got := []string{}
		for _, b := range resp.Blocks {
			got = append(got, b.Title)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("chat %s: %v, want %v", tc.args, got, tc.want)
		}
	}
}

// TestSearchRootSessionKeepsTheClusterFacet: next to root_session the topic
// facet keeps the blocks it keeps without it. Every block of the fixture is of
// the session, so the two answers are the same.
func TestSearchRootSessionKeepsTheClusterFacet_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	c6Seed(t, pool)
	bgBlock(t, pool, "private", "in no topic")
	if _, err := pool.Exec(context.Background(), `UPDATE context_blocks SET type_name = 'checkpoint', metadata = metadata || jsonb_build_object('root_session_id', $1::text)`, rsRoot); err != nil {
		t.Fatal(err)
	}
	h := NewSearchHandler(pool, staticConfigStore{cfg: &config.Config{ClusterOps: config.ClusterOpsConfig{FacetEnabled: true}}}, vw6Cfg(t, pool).Blocktypes)
	for cluster, want := range map[string]bool{"": true, c6TopicPrivate: true, c6TopicWork: false} {
		var answers [2]struct {
			Results []map[string]any `json:"results"`
		}
		for i, root := range []string{"", rsRoot} {
			code, body := c6Do(t, h, map[string]any{"types": []string{"checkpoint"}, "cluster": cluster, "root_session": root})
			if err := json.Unmarshal([]byte(body), &answers[i]); err != nil || code != http.StatusOK {
				t.Fatalf("cluster %q, root_session %q: status %d, %v: %s", cluster, root, code, err, body)
			}
		}
		if !reflect.DeepEqual(answers[1], answers[0]) || len(answers[0].Results) > 0 != want {
			t.Errorf("cluster %q: the session answers %v, the search %v", cluster, rsTitles(answers[1].Results), rsTitles(answers[0].Results))
		}
	}
}

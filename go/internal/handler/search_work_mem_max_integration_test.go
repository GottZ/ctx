//go:build integration

package handler

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestSearchWorkMemMaxReachesEverySurface_Integration: search.work_mem_max
// bounds the work_mem of a full-text search over the ranked types on REST, in
// the MCP tool and in the web chat's tool alike: as shipped it is raised to
// what the bitmap of the table takes, off leaves the server's value, and a
// size is the most it is raised to.
//
//	go test -tags=integration -p 1 ./internal/handler/ -run TestSearchWorkMemMax -count=1 -v
func TestSearchWorkMemMaxReachesEverySurface_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	ctx := context.Background()
	db := testdb.SetupTestDB(t)
	// One block a page, 1 100 pages: their bitmap takes 69 kB, and 64 kB is the
	// smallest work_mem there is.
	if _, err := db.Exec(ctx, `ALTER TABLE context_blocks ALTER COLUMN content SET STORAGE PLAIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO context_blocks (category, title, content, scope) SELECT 'wmem', 'block ' || g, 'quarzkopf ' || repeat('x ', 2500), 'private' FROM generate_series(1, 1100) g`); err != nil {
		t.Fatal(err)
	}
	small := testdb.WithSessionSettings(t, db, map[string]string{"work_mem": "64kB"})
	t.Cleanup(small.Close)
	pool, watch := testdb.WatchSetting(t, small, 1, "work_mem", func(sql string) bool { return strings.Contains(sql, "plainto_tsquery") })
	reg := blocktype.NewRegistry()
	reg.Boot(ctx, pool)
	ar := &auth.AuthResult{IsValid: true, TenantRole: auth.RoleMember, ApiKeyID: "00000000-0000-7000-8000-000000000342",
		HomeScope: "private", ReadScopes: []string{"private"}}
	for value, want := range map[string]string{"auto": "69kB", "off": "64kB", "66kB": "66kB", "1GB": "69kB"} {
		cfg := staticConfigStore{cfg: &config.Config{Search: config.SearchConfig{WorkMemMax: value}}}
		s := i342cSurfaces{
			rest: NewSearchHandler(pool, cfg, reg),
			mcp:  MCPConfig{Pool: pool, Blocktypes: reg, Cfg: cfg},
			chat: NewChatHandler(pool, cfg, nil, nil, nil, reg, nil).turnExecutor(context.WithValue(ctx, authResultKey, ar), cfg.cfg),
			ar:   ar,
		}
		for name, search := range map[string]func(){
			"REST": func() { s.restRaw(t, `{"query":"quarzkopf","types":["knowledge"]}`) },
			"MCP":  func() { s.mcpRaw(t, `{"query":"quarzkopf","types":["knowledge"]}`) },
			"chat": func() { s.chatRaw(t, `{"query":"quarzkopf","types":["knowledge"]}`) },
		} {
			watch.Take()
			search()
			if got := watch.Take(); !slices.Equal(got, []string{want}) {
				t.Errorf("search.work_mem_max=%s, %s: work_mem %v, want one search at %s", value, name, got, want)
			}
		}
	}
}

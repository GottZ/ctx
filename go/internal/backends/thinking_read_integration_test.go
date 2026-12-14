//go:build integration

// A model_map whose thinking object has the wrong JSON type — written with
// psql, past the API's validation — must not fail the pool's Reload: the
// first scan error ends it, so a boot would start with an empty pool (every
// role off) and every later reload would fail. origin/root, which knew no
// thinking field, ignored the same value; the read drops it with a warning
// and keeps the row (ReadModelMap).
//
//	go test -tags=integration ./internal/backends/ -run TestReloadDropsATypeWrongThinking -count=1 -v
package backends_test

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestReloadDropsATypeWrongThinking(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	for _, row := range []struct{ name, modelMap string }{
		{"bad-thinking", `{"default":{"model":"m","params":{"think":false},"thinking":"low"}}`},
		{"good-thinking", `{"default":{"model":"n","thinking":{"levels":{"off":{},"low":{"reasoning_effort":"low"}},"callers":{"web-chat":"low"}}}}`},
	} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO context_backends (name, base_url, scope, roles, model_map) VALUES ($1, $2, $3, '{chat}', $4::jsonb)`,
			row.name, "http://"+row.name+".example.com", backends.GlobalScope, row.modelMap); err != nil {
			t.Fatalf("insert %s: %v", row.name, err)
		}
	}
	p := backends.NewPool(pool, nil)
	if err := p.Reload(ctx); err != nil {
		t.Fatalf("reload fails on a type-wrong thinking: %v", err)
	}
	got := map[string]backends.Backend{}
	for _, b := range p.Snapshot() {
		got[b.Name] = b
	}
	bad, okBad := got["bad-thinking"]
	good, okGood := got["good-thinking"]
	if !okBad || !okGood {
		t.Fatalf("snapshot rows %v, want both", got)
	}
	if d := bad.ModelFor("chat"); d.Model != "m" || d.Params["think"] != false || d.Thinking != nil {
		t.Errorf("bad-thinking reads %+v, want model and params without thinking", d)
	}
	if d := good.ModelFor("chat"); d.Thinking == nil || d.Thinking.Callers["web-chat"] != "low" {
		t.Errorf("good-thinking reads %+v, want its thinking", d)
	}
}

//go:build integration

// A model_map whose prompts object has the wrong JSON type — written with
// psql, past the API's validation — must not fail the pool's Reload: the
// first scan error ends it, so a boot would start with an empty pool (every
// role off), and in operation every later reload would fail and keep the old
// snapshot, the way back ({"enabled":false} on the row) included. The read
// drops the field with a warning and keeps the row (ReadModelMap); the row
// is then sent the body.
//
//	go test -tags=integration ./internal/backends/ -run TestReloadDropsATypeWrongPrompts -count=1 -v
package backends_test

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestReloadDropsATypeWrongPrompts(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	for _, row := range []struct{ name, modelMap string }{
		{"bad-prompts", `{"default":{"model":"m","params":{"think":false},"prompts":"none-by-default"}}`},
		{"good-row", `{"default":{"model":"n"}}`},
	} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO context_backends (name, base_url, scope, roles, model_map) VALUES ($1, $2, $3, '{chat}', $4::jsonb)`,
			row.name, "http://"+row.name+".example.com", backends.GlobalScope, row.modelMap); err != nil {
			t.Fatalf("insert %s: %v", row.name, err)
		}
	}
	p := backends.NewPool(pool, nil)
	if err := p.Reload(ctx); err != nil {
		t.Fatalf("reload fails on a type-wrong prompts: %v", err)
	}
	got := map[string]backends.Backend{}
	for _, b := range p.Snapshot() {
		got[b.Name] = b
	}
	bad, okBad := got["bad-prompts"]
	if _, okGood := got["good-row"]; !okBad || !okGood {
		t.Fatalf("snapshot rows %v, want both", got)
	}
	if d := bad.ModelFor("chat"); d.Model != "m" || d.Params["think"] != false || d.Prompts != nil {
		t.Errorf("bad-prompts reads %+v, want model and params without prompts", d)
	}
}

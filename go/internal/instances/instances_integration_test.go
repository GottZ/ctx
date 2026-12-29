//go:build integration

package instances_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/instances"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestReadOthersUnderAnotherRole reads as a role without pg_read_all_stats: a
// session under another role shows it the name alone, no address, start or
// statement. A named ctxd is seen all the same, one of an older release is
// not (docs/operations.md, "Other instances at a confirm, a rollback and a
// naming").
func TestReadOthersUnderAnotherRole(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx := context.Background()
	const role = "instances_reader"
	if _, err := pool.Exec(ctx, `DROP ROLE IF EXISTS `+role+`; CREATE ROLE `+role+` LOGIN PASSWORD 'x'`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DROP ROLE `+role) })
	connect := func(name, user string) *pgx.Conn {
		t.Helper()
		cfg := pool.Config().ConnConfig.Copy()
		cfg.RuntimeParams["application_name"] = name
		if user != "" {
			cfg.User, cfg.Password = user, "x"
		}
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close(ctx) })
		return conn
	}
	named := connect("ctxd AAAA2222 v209 env=SEMANTIC_FLOOR", "")
	if _, err := connect("", "").Exec(ctx, `listen "ctx_block_write"`); err != nil {
		t.Fatal(err)
	}
	reader := connect("", role)
	defer func() { _ = reader.Close(ctx) }() // before the role goes
	o, err := instances.ReadOthers(ctx, reader)
	want := fmt.Sprintf("CTX_SEMANTIC_FLOOR in the environment of ctxd AAAA2222 (pid %d)", named.PgConn().PID())
	if err != nil || len(o.CosineEnv) != 1 || o.CosineEnv[0] != want || len(o.Older) != 0 {
		t.Errorf("read as another role = %+v (%v), want %q and no older one", o, err, want)
	}
	o, err = instances.ReadOthers(ctx, pool)
	if err != nil || len(o.CosineEnv) != 1 || !strings.Contains(o.CosineEnv[0], ", connected since 20") || len(o.Older) != 1 {
		t.Errorf("read as the owner = %+v (%v), want both", o, err)
	}
	// Of the named ones, those from before the space reference.
	connect("ctxd BBBB3333 v211 env=", "")
	o, err = instances.ReadOthers(ctx, pool)
	if err != nil || len(o.BeforeReference) != 1 || !strings.HasPrefix(o.BeforeReference[0], "ctxd AAAA2222 of schema 209 (pid ") {
		t.Errorf("from before the reference = %q (%v), want the one of schema 209 alone", o.BeforeReference, err)
	}
}

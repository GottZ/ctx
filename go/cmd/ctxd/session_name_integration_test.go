//go:build integration

package main

import (
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/testdb"
)

// TestSessionsSayWhatTheInstanceIs boots ctxd with every cosine-scale
// variable and a directory for the call archive's files set, and reads its
// sessions as another instance does (package instances, issue #651, points 5 and
// 7, and #698): the pool's and the listener's carry one id, the schema, the
// variables and the word about the directory, uncut.
func TestSessionsSayWhatTheInstanceIs(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	ctx := context.Background()
	c := startDreamBootChild(t, dsn, map[string]string{"CTX_SEMANTIC_FLOOR": "0.42", "CTX_RECALL_CHECK_EPSILON": "0.01", "CTX_ARCHIVE_COLD_DIR": "/nowhere/ctx"})
	if keys := config.CosineScaleKeys(); len(keys) != 2 {
		t.Errorf("cosine-scale keys = %v: set the variable of each here", keys)
	}
	want := regexp.MustCompile(`^ctxd [A-Z2-7]{8} v[0-9]+ env=SEMANTIC_FLOOR,RECALL_CHECK_EPSILON dir$`)
	var names map[string]int
	var listens int
	for deadline := time.Now().Add(30 * time.Second); listens == 0 && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		names, listens = map[string]int{}, 0
		rows, err := pool.Query(ctx, `SELECT application_name, query LIKE 'listen "ctx\_%' FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid() AND application_name LIKE 'ctxd%'`)
		if err != nil {
			t.Fatal(err)
		}
		var name string
		var listener bool
		if _, err := pgx.ForEachRow(rows, []any{&name, &listener}, func() error {
			names[name]++
			if listener {
				listens++
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if listens != 1 || len(names) != 1 {
		t.Fatalf("sessions of ctxd = %v, %d of them the listener's; want one name and the listener under it; output:\n%s", names, listens, c.out.String())
	}
	for name, n := range names {
		if !want.MatchString(name) || n < 3 {
			t.Errorf("%d sessions named %q, want at least the pool's two and the listener's named %s", n, name, want)
		}
	}
	c.stop(t)
}

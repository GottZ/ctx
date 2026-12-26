//go:build integration

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive/cold"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/internal/testtree"
)

// TestCallArchivePackProcess drives what `manage call-archive-offload` starts
// (#698): the server's own binary in its packing mode, configured by the
// environment alone, against a database and a directory.
func TestCallArchivePackProcess(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	password, _ := u.User.Password()
	argv, err := json.Marshal([]string{cold.WorkerCommand})
	if err != nil {
		t.Fatal(err)
	}
	dir := testtree.Scratch(t)
	for k, v := range map[string]string{
		"CONTEXT_DB_HOST": u.Hostname(), "CONTEXT_DB_PORT": u.Port(), "CONTEXT_DB": strings.TrimPrefix(u.Path, "/"),
		"CONTEXT_DB_USER": u.User.Username(), "CONTEXT_DB_PASSWORD": password, "CONTEXT_DB_SSLMODE": "disable",
		"CTX_ARCHIVE_COLD_DIR": dir, argsHelperEnv: "1", argsHelperArgvEnv: string(argv),
	} {
		t.Setenv(k, v)
	}
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(context.Background(), `INSERT INTO context_call_archive (created_at, pipeline, scopes) SELECT $1::timestamptz + make_interval(mins => i), 'pk', '{private}' FROM generate_series(1, 20) i`, day); err != nil {
		t.Fatal(err)
	}
	w := &cold.Worker{Argv: []string{os.Args[0], "-test.run=^TestArgsHelperProcess$"}, Life: t.Context()}
	res, err := w.Pack(context.Background(), day)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rows != 20 || res.AlreadyPacked || res.Place != dir {
		t.Errorf("%+v", res)
	}
	if _, err := os.Stat(filepath.Join(dir, res.File)); err != nil {
		t.Error(err)
	}
	var state string
	if err := pool.QueryRow(context.Background(), `SELECT state FROM context_call_archive_cold WHERE id = $1::uuid`, res.ID).Scan(&state); err != nil || state != "packed" {
		t.Errorf("the catalog says %q (%v)", state, err)
	}
	var no *cold.Refusal
	if _, err := w.Pack(context.Background(), day.AddDate(0, 0, 1)); !errors.As(err, &no) || !strings.Contains(no.Reason, "no rows of 2026-12-11") {
		t.Errorf("a day without rows: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `WITH o AS (INSERT INTO context_call_archive_erasures (deletion_id, reason, covers, scopes, as_of) VALUES (gen_random_uuid(), 'clear', 'scopes', '{private}', $1) RETURNING id)
	  INSERT INTO context_call_archive_erasure_targets (erasure_id, archive_id) SELECT id, $2::uuid FROM o`, day.Add(5*time.Minute), res.ID); err != nil {
		t.Fatal(err)
	}
	applied, err := w.Apply(context.Background(), cold.ApplyRequest{Day: &day})
	if err != nil || len(applied.Files) != 1 || applied.Files[0].RowsRemoved != 5 || applied.Files[0].Generation != 2 || applied.Files[0].Refused != "" {
		t.Fatalf("applied: %+v %v", applied, err)
	}
	dropped, err := w.Drop(context.Background(), day)
	if err != nil {
		t.Fatal(err)
	}
	var left int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM context_call_archive`).Scan(&left); err != nil || left != 5 || dropped.State != "cold" || dropped.ID != res.ID || dropped.Drop == nil {
		t.Errorf("dropped: %+v, %d rows are left (%v)", dropped, left, err)
	}
	if _, err := w.Drop(context.Background(), day.AddDate(0, 0, 1)); !errors.As(err, &no) || no.Busy {
		t.Errorf("a day without a file: %v", err)
	}
	holder, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	if _, err := holder.Exec(context.Background(), `SELECT pg_advisory_lock(hashtext('ctx:archive-cold-run'), 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Drop(context.Background(), day); !errors.Is(err, record.ErrBusy) {
		t.Errorf("beside another run: %v", err)
	}
	t.Setenv("CTX_ARCHIVE_COLD_DIR", "cold")
	if _, err := w.Pack(context.Background(), day); err == nil || !strings.Contains(err.Error(), "archive.cold_dir") {
		t.Errorf("a relative directory: %v", err)
	}
}

// TestStoppedPackingGoesAtTheStart (review of #911, M1): what a packing run that
// was killed left in archive.cold_dir is removed when ctxd starts, by the
// janitor's first run, unless the table has no row of its day: then it can be the
// only copy (H1 of the review of #917). Without the setting ctxd does not touch the
// directory.
func TestStoppedPackingGoesAtTheStart(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	dir := testtree.Scratch(t)
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes) VALUES ($1, 'pk', '{private}')`, day); err != nil {
		t.Fatal(err)
	}
	if _, err := cold.Pack(ctx, cold.Options{Pool: pool, Dir: dir}, day); err != nil {
		t.Fatal(err)
	}
	attempt := "01a2b067-06d4-72f3-a7fc-1097ee4cfff9"
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive_cold (id, range_start, range_end, state, attempt) VALUES (gen_random_uuid(), $1::timestamptz, $1::timestamptz + interval '1 day', 'packing', $2::uuid)`, day.AddDate(0, 0, -1), attempt); err != nil {
		t.Fatal(err)
	}
	left := filepath.Join(dir, "2026-12-09.p1.g1."+attempt+".ctxarc")
	if err := os.WriteFile(left, []byte("a whole file"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		setting   string
		row, gone bool
	}{{"", true, false}, {dir, false, false}, {dir, true, true}} {
		t.Setenv("CTX_ARCHIVE_COLD_DIR", c.setting)
		if _, err := pool.Exec(ctx, `DELETE FROM context_call_archive WHERE created_at < $1`, day); err != nil {
			t.Fatal(err)
		}
		if c.row {
			if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes) VALUES ($1, 'pk', '{private}')`, day.Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		var rec *record.Recorder
		func() {
			run, stop := context.WithCancel(ctx)
			defer stop()
			startCallArchive(run, pool, config.NewStore(archiveConfig(t, nil)))
			rec = record.Installed()
			defer record.Install(nil)
			for end := time.Now().Add(30 * time.Second); rec.Stats().LastJanitor == nil && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			}
		}()
		if _, err := os.Stat(left); os.IsNotExist(err) != c.gone {
			t.Errorf("CTX_ARCHIVE_COLD_DIR=%q, a row in the table %v: %v", c.setting, c.row, err)
		}
	}
	if _, err := cold.Drop(ctx, cold.Options{Pool: pool, Dir: dir}, day); err != nil {
		t.Errorf("the packed day beside it: %v", err)
	}
}

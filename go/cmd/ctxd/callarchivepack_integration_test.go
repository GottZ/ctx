//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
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

// workerEnv is the environment of a child that works on the database of dsn.
func workerEnv(t *testing.T, dsn string) {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	password, _ := u.User.Password()
	for k, v := range map[string]string{
		"CONTEXT_DB_HOST": u.Hostname(), "CONTEXT_DB_PORT": u.Port(), "CONTEXT_DB": strings.TrimPrefix(u.Path, "/"),
		"CONTEXT_DB_USER": u.User.Username(), "CONTEXT_DB_PASSWORD": password, "CONTEXT_DB_SSLMODE": "disable",
	} {
		t.Setenv(k, v)
	}
}

// TestCallArchivePackProcess drives what `manage call-archive-offload` starts
// (#698): the server's own binary in its packing mode, configured by the
// environment alone, against a database and a directory.
func TestCallArchivePackProcess(t *testing.T) {
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	argv, err := json.Marshal([]string{cold.WorkerCommand})
	if err != nil {
		t.Fatal(err)
	}
	dir := testtree.Scratch(t)
	workerEnv(t, dsn)
	for k, v := range map[string]string{"CTX_ARCHIVE_COLD_DIR": dir, argsHelperEnv: "1", argsHelperArgvEnv: string(argv)} {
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

// The test binary is the server's child when the server's own code starts it as that
// (callArchiveWorker takes the binary that runs).
func init() {
	if len(os.Args) == 2 && os.Args[1] == cold.WorkerCommand {
		os.Exit(callArchivePackMode())
	}
}

// TestStoppedPackingGoesAtTheStart (review of #911, M1): what a packing run that
// was killed left in archive.cold_dir is removed when ctxd starts, by the
// janitor's first run, if the table has every row of its file. One of them is not
// enough: the file has the others alone, and it stays (R1 of the review of #917).
// Without the setting ctxd does not touch the directory, starts no process for it, and
// says from the catalog that the day waits.
func TestStoppedPackingGoesAtTheStart(t *testing.T) {
	ctx := context.Background()
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	dir := testtree.Scratch(t)
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes) SELECT $1::timestamptz + make_interval(mins => i), 'pk', '{private}' FROM generate_series(1, 3) i`, day); err != nil {
		t.Fatal(err)
	}
	res, err := cold.Pack(ctx, cold.Options{Pool: pool, Dir: dir}, day)
	if err != nil {
		t.Fatal(err)
	}
	// The catalog as a run leaves it that is killed before it publishes the file.
	left, attempt := filepath.Join(dir, res.File), strings.Split(res.File, ".")[3]
	for _, sql := range []string{
		`DELETE FROM context_call_archive_copies`,
		`UPDATE context_call_archive_cold SET state = 'packing', generation = 0, attempt = '` + attempt + `'`,
		`CREATE TABLE kept AS SELECT * FROM context_call_archive`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		setting string
		rows    int
		gone    bool
	}{{"", 3, false}, {dir, 0, false}, {dir, 1, false}, {dir, 3, true}} {
		t.Setenv("CTX_ARCHIVE_COLD_DIR", c.setting)
		if _, err := pool.Exec(ctx, `DELETE FROM context_call_archive`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive SELECT * FROM kept ORDER BY id LIMIT $1`, c.rows); err != nil {
			t.Fatal(err)
		}
		cfg := archiveConfig(t, nil)
		workerEnv(t, dsn) // archiveConfig has set another database's
		var log bytes.Buffer
		before := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
		var rec *record.Recorder
		func() {
			run, stop := context.WithCancel(ctx)
			defer stop()
			startCallArchive(run, pool, config.NewStore(cfg))
			rec = record.Installed()
			defer record.Install(nil)
			for end := time.Now().Add(60 * time.Second); rec.Stats().LastJanitor == nil && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			}
		}()
		slog.SetDefault(before)
		// The file is read by the child, not in the server.
		child, named := strings.Index(log.String(), "the packing process"), strings.Index(log.String(), attempt)
		if c.setting == "" && (child >= 0 || named < 0 || !strings.Contains(log.String(), "this instance has no archive.cold_dir")) || c.setting != "" && (child < 0 || named < child) {
			t.Errorf("CTX_ARCHIVE_COLD_DIR=%q: the log:\n%s", c.setting, log.String())
		}
		var attempts int
		if err := pool.QueryRow(ctx, `SELECT count(attempt) FROM context_call_archive_cold`).Scan(&attempts); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(left); rec.Stats().LastJanitor == nil || os.IsNotExist(err) != c.gone || (attempts == 0) != c.gone {
			t.Errorf("CTX_ARCHIVE_COLD_DIR=%q, %d of 3 rows in the table: the file: %v, attempts in the catalog: %d", c.setting, c.rows, err, attempts)
		}
	}
	if again, err := cold.Pack(ctx, cold.Options{Pool: pool, Dir: dir}, day); err != nil || again.Rows != 3 {
		t.Errorf("the day is packed anew: %+v %v", again, err)
	}
}

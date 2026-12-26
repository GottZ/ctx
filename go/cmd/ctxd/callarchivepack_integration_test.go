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
	t.Setenv("CTX_ARCHIVE_COLD_DIR", "cold")
	if _, err := w.Pack(context.Background(), day); err == nil || !strings.Contains(err.Error(), "archive.cold_dir") {
		t.Errorf("a relative directory: %v", err)
	}
}

//go:build integration

package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/cold"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/testdb"
	"github.com/GottZ/ctx/internal/testtree"
)

// TestEveryKeptFileIsNamed (F3 of the review of #922): the finished files of eight
// stopped runs stay, because the first row of each day is gone. The child has far more
// to say about them than its last few thousand bytes, and the server's log has each of
// its warnings, as one of its own; the report gets name, reason and numbers of each.
func TestEveryKeptFileIsNamed(t *testing.T) {
	const days = 8
	ctx := context.Background()
	pool, dsn := testdb.SetupTestDBWithDSN(t)
	dir := testtree.Scratch(t)
	first := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	files := map[string]string{} // by attempt
	for i := range days {
		day := first.AddDate(0, 0, i)
		if _, err := pool.Exec(ctx, `INSERT INTO context_call_archive (created_at, pipeline, scopes) SELECT $1::timestamptz + make_interval(mins => i), 'pk', '{private}' FROM generate_series(1, 3) i`, day); err != nil {
			t.Fatal(err)
		}
		res, err := cold.Pack(ctx, cold.Options{Pool: pool, Dir: dir}, day)
		if err != nil {
			t.Fatal(err)
		}
		files[strings.Split(res.File, ".")[3]] = res.File
	}
	// The catalog as runs leave it that are killed before they publish.
	for _, sql := range []string{
		`UPDATE context_call_archive_cold c SET state = 'packing', generation = 0, attempt = split_part(p.file_name, '.', 4)::uuid FROM context_call_archive_copies p WHERE p.archive_id = c.id`,
		`DELETE FROM context_call_archive_copies`,
		`DELETE FROM context_call_archive WHERE created_at = date_trunc('day', created_at AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' + interval '1 minute'`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CTX_ARCHIVE_COLD_DIR", dir)
	cfg := archiveConfig(t, nil)
	workerEnv(t, dsn) // archiveConfig has set another database's
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	var kept map[string]callarchive.KeptFile
	func() {
		run, stop := context.WithCancel(ctx)
		defer stop()
		startCallArchive(run, pool, config.NewStore(cfg))
		rec := record.Installed()
		defer record.Install(nil)
		for end := time.Now().Add(60 * time.Second); rec.Stats().LastJanitor == nil && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		}
		kept = record.KeptFiles()
	}()
	slog.SetDefault(before)
	lines := strings.Split(log.String(), "\n")
	for attempt, file := range files {
		n := 0
		for _, line := range lines {
			if strings.Contains(line, "level=WARN") && strings.Contains(line, file) && strings.Contains(line, "rows_only_here=1") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%d warnings name the file of attempt %s, want one of its own", n, attempt)
		}
		if k := kept[attempt]; k.File != file || k.Reason == "" || k.Rows == nil || *k.Rows != 3 || k.RowsOnlyHere == nil || *k.RowsOnlyHere != 1 {
			t.Errorf("the report can say of attempt %s: %+v", attempt, k)
		}
	}
	if t.Failed() {
		t.Log(fmt.Sprintf("%d bytes of log:\n", log.Len()) + log.String())
	}
}

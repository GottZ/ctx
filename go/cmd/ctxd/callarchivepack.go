package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/cold"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/handler"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/toolboot"
)

// archiveWatch has the run over the call archive's files that is silent: the command and
// the janitor each have a Worker, and both work in the one directory of the process.
var archiveWatch cold.Watch

// callArchiveWorker is what packs days of the call archive and drops packed
// ones, and the directory it does it in (archive.cold_dir); nil: the operator
// set none. Without a directory nothing is written or read, and a packed day
// stays in the table. A directory without a worker is one that nothing can be packed into.
func callArchiveWorker(ctx context.Context, pool *pgxpool.Pool, cfg *config.Store) (w *cold.Worker, dir string) {
	if dir = cfg.Snapshot().Archive.ColdDir; dir == "" { //nolint:forbidigo // MT 06 BLIND: boot-time read of the restart-only, global-only archive.cold_dir; a directory of the container belongs to no tenant.
		return nil, ""
	}
	exe, err := os.Executable()
	if err != nil {
		slog.Warn("call archive: packing is off, the own executable cannot be found", "error", err)
		return nil, dir
	}
	return &cold.Worker{Argv: []string{exe, cold.WorkerCommand}, Pool: pool, Life: ctx, Every: record.DefaultJanitorEvery, Watch: &archiveWatch, Dir: dir}, dir
}

// wireCallArchivePacker gives `manage call-archive-offload` its packer.
func wireCallArchivePacker(ctx context.Context, pool *pgxpool.Pool, h *handler.ManageHandler, cfg *config.Store) {
	if w, dir := callArchiveWorker(ctx, pool, cfg); w != nil {
		h.SetCallArchivePacker(w)
		slog.Info("call archive: a day can be packed on command (manage call-archive-offload)", "archive.cold_dir", dir)
	}
}

// coldOptions gives the archive's janitor the directory, without which no day leaves the
// table by way of a file and with which none leaves it otherwise, and its four uses of it: it
// clears what a stopped packing run left, the first time at the start, it
// drops a packed day that is due only through the check of its file, it has one
// file a run checked again, and it copies the erasure orders there. All read
// files whole, and that is the child's work.
//
// Before anything else the catalog gets the directory: what becomes of this process, of the
// setting or of the directory changes nothing then about the days that stay
// (store.IntendArchiveStore). ctxd does not serve before that. Where it fails, each run of the
// janitor tries again.
func coldOptions(ctx context.Context, o record.Options, cfg *config.Store) record.Options {
	var w *cold.Worker
	w, o.Directory = callArchiveWorker(ctx, o.Pool, cfg)
	if o.Directory != "" {
		if err := store.IntendArchiveStore(ctx, o.Pool, o.Directory); err != nil {
			slog.Warn("call archive: archive.cold_dir could not be entered in the catalog, so another instance keeps the days that no file has only while this one runs; the next run of the janitor tries again", "archive.cold_dir", o.Directory, "error", err)
		}
	}
	if w != nil {
		w.Every = cmp.Or(o.JanitorEvery, w.Every)
		o.Tidy = func(ctx context.Context) (map[string]callarchive.KeptFile, error) { return w.Tidy(ctx, o.Pool) }
		o.DropPacked = func(ctx context.Context, day time.Time) error {
			_, err := w.Drop(ctx, day)
			return err
		}
		o.Silent = archiveWatch.Silent
		o.Check = (&cold.Checker{Pool: o.Pool, Ask: w.Check}).Check
		o.CopyOrders = func(ctx context.Context) (record.CopiedOrders, error) {
			c, err := w.CopyOrders(ctx, o.Pool)
			if c == nil {
				return record.CopiedOrders{}, err
			}
			return record.CopiedOrders{Orders: c.Orders, Incomplete: c.Incomplete, Error: c.Error}, err
		}
	}
	return o
}

// callArchivePackMode is the process entry of `ctxd call-archive-pack-worker`,
// the child that packs or drops one day, writes files anew or clears what stopped
// runs left (internal/callarchive/cold). It steps behind the
// server as the overview worker does (overviewworker.go): lowest priority, the
// first to die when the container's memory is out, and then a memory limit of
// its own. The order of the last two matters: should the container run out while
// the limit is set, the kill already finds the child.
func callArchivePackMode() int {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	// A server that is gone does not read the pulses: that is no reason to end in the
	// middle of the work.
	signal.Ignore(syscall.SIGPIPE)
	if niceErr, ioErr := deprioritizeSelf(); niceErr != nil || ioErr != nil {
		slog.Warn("call archive: packing at the server's priority", "nice_error", niceErr, "ioprio_error", ioErr)
	}
	if err := preferSelfForOOMKill(); err != nil {
		slog.Warn("call archive: out of memory, the container may lose the server instead of the packing process", "error", err)
	}
	return runCallArchivePack(os.Stdin, os.Stdout, os.Stderr, cold.LimitMemory())
}

// runCallArchivePack reads the request before it opens the database, and does
// not migrate: the server that started it has.
func runCallArchivePack(stdin io.Reader, stdout, stderr io.Writer, memory int64) int {
	fail := func(what string, err error) int {
		_, _ = fmt.Fprintf(stderr, "%s: %s: %v\n", cold.WorkerCommand, what, err)
		return 1
	}
	q, err := cold.ReadRequest(stdin)
	if err != nil {
		return fail("options", err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	sess, ok := toolboot.Open(ctx, func(issues []config.Issue, aborting bool) {
		for _, is := range issues {
			if aborting && is.Severity == config.SeverityError {
				fail("config", fmt.Errorf("%s: %s", is.Field, is.Msg))
			}
		}
	}, func(err error) { fail("db pool", err) })
	if !ok {
		return 1
	}
	defer sess.Stop()
	if err := cold.RunWorker(ctx, cold.Options{Pool: sess.Pool, Dir: sess.Cfg.Archive.ColdDir, Memory: memory}, q, stdout); err != nil {
		return fail("pack", err)
	}
	return 0
}

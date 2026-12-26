package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/GottZ/ctx/internal/callarchive/cold"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/handler"
	"github.com/GottZ/ctx/internal/toolboot"
)

// wireCallArchivePacker gives `manage call-archive-offload` its packer when
// the operator set a directory for it (archive.cold_dir). Nothing else reads
// the setting: without the command nothing is written.
func wireCallArchivePacker(ctx context.Context, h *handler.ManageHandler, cfg *config.Store) {
	dir := cfg.Snapshot().Archive.ColdDir //nolint:forbidigo // MT 06 BLIND: boot-time read of the restart-only, global-only archive.cold_dir; a directory of the container belongs to no tenant.
	if dir == "" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		slog.Warn("call archive: packing is off, the own executable cannot be found", "error", err)
		return
	}
	h.SetCallArchivePacker(&cold.Worker{Argv: []string{exe, cold.WorkerCommand}, Life: ctx})
	slog.Info("call archive: a day can be packed on command (manage call-archive-offload)", "archive.cold_dir", dir)
}

// callArchivePackMode is the process entry of `ctxd call-archive-pack-worker`,
// the child that packs one day (internal/callarchive/cold). It steps behind the
// server as the overview worker does (overviewworker.go): lowest priority, the
// first to die when the container's memory is out, and then a memory limit of
// its own. The order of the last two matters: should the container run out while
// the limit is set, the kill already finds the child.
func callArchivePackMode() int {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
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

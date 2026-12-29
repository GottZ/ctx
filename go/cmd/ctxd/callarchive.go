package main

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/provenance"
)

// startCallArchive installs the call archive's recorder (issue #677) as the
// tap of every model call (httpx.DoRetryOnce) and starts its janitor. It is
// installed before any wire call — the scheduler and the router come after
// it — and records nothing until a server-admin turns archive.record on and
// lists a tenant in archive.tenants. The policy is read per call from the
// hot _global generation: every archive.* key the recorder reads here is
// global-only; archive.opt_out, the one a tenant writes, the recorder reads
// per row from the database, under the tenant's run gate.
func startCallArchive(ctx context.Context, pool *pgxpool.Pool, cfg *config.Store) {
	pol := archivePolicySource(cfg)
	callarchive.SetEnabled(func() bool { return pol().Record })
	callarchive.SetAdmits(func(pipeline, tenant, sensitivity string) bool { return pol().Admits(pipeline, tenant, sensitivity) })
	rec := record.New(coldOptions(ctx, record.Options{
		Pool:    pool,
		Policy:  pol,
		Version: provenance.BuildVersion(),
	}, cfg))
	record.Install(rec)
	go rec.Run(ctx)
}

// archivePolicySource returns the recorder's policy, built once per config
// generation: a call reads two atomic pointers and compares them, no lock.
func archivePolicySource(cfg *config.Store) func() record.Policy {
	type built struct {
		gen *config.Config
		pol record.Policy
	}
	var cache atomic.Pointer[built]
	return func() record.Policy {
		c := cfg.Snapshot() //nolint:forbidigo // MT 06 BLIND: the archive.* keys read here are global-only (one process-wide writer, one server-wide table); the tenant's own archive.opt_out is read per row from the database.
		if b := cache.Load(); b != nil && b.gen == c {
			return b.pol
		}
		b := &built{gen: c, pol: record.Policy{
			Record:         c.Archive.Record,
			Tenants:        c.ArchiveTenants(),
			Pipelines:      c.ArchivePipelines(),
			MaxSensitivity: string(c.Archive.MaxSensitivity),
			MaxBytes:       int64(c.Archive.MaxBytes),
			PipelineShare:  c.Archive.PipelineShare,
			RowsPerMinute:  c.Archive.RowsPerMinute,
			RetentionDays:  c.Archive.RetentionDays,
			Headers:        c.Archive.Headers,
		}}
		cache.Store(b)
		return b.pol
	}
}

// settleCallArchive waits up to timeout for the recorder's queued rows (the
// shutdown's last step beside the second llmlog settle).
func settleCallArchive(rec *record.Recorder, timeout time.Duration) {
	if rec == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := rec.Settle(ctx); err != nil {
		s := rec.Stats()
		slog.Warn("call archive: settle at shutdown incomplete, pending rows are lost",
			"error", err, "recorded_total", s.Recorded, "failed_total", s.Failed)
	}
}

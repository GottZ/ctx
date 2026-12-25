package main

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/schemacontract"
	"github.com/GottZ/ctx/internal/store"
)

// defaultContractRecheckPollWhileOff is the polling cadence
// startContractRecheckTicker uses while contract.recheck_interval resolves
// to 0 (off, design/03 §4.5): the loop keeps waking on this fixed cadence
// so a later hot flip to a positive interval is picked up without a
// restart, without running a check while genuinely off. Matches the
// registry default (contract.recheck_interval's own default is 60s) so
// "off, then flipped back to the default" behaves identically to "always
// on at the default".
//
// A variable for the test of that flip.
var defaultContractRecheckPollWhileOff = 60 * time.Second

// schemaContractBoot runs the boot-time schema-contract check
// (Evokoa-Clean-Room design/03 §4.5), wired after settings.Bootstrap /
// cfgStore construction (main.go, right after the "config: effective" log)
// and before cfgStore.SetOverlay / the scheduler / the router start:
//
//   - AFTER settings.Bootstrap: the effective contract.mode (subject to the
//     §4.4 special precedence) needs the DB override layer to exist —
//     though note the resolution itself does NOT read cfgStore (see below).
//   - BEFORE the scheduler/router: an enforce+breaking boot must exit
//     before the process accepts a request or starts a background arm on a
//     schema it does not trust.
//
// contract.mode is deliberately NOT read from cfgStore.Snapshot().Contract.Mode
// — internal/config's ContractConfig.Mode doc explains why in full: that
// field exists only so the key is a registered, visible/writable settings
// entry, and using its registry-merged (DB>env>default) value here would
// silently reinstate the exact precedence bug design/03 §4.4 documents.
// schemacontract.RunCheckSingleFlight resolves the real, env-dominant
// effective mode itself, independent of cfgStore. RecheckInterval has no
// such exception — startContractRecheckTicker reads it from cfgStore.
//
// A missing index that a migration left out at its row threshold is the
// daemon's to build (contract.build_indexes, issue #536), and a retired one the
// start could not drop is its to drop: in the background, since the statements
// that read a missing one have a form without it, except in mode enforce, which
// would refuse the start for it.
func schemaContractBoot(ctx context.Context, pool *pgxpool.Pool, cfgStore *config.Store) {
	report, err := schemacontract.RunCheckSingleFlight(ctx, pool)
	build := cfgStore.Snapshot().Contract.BuildIndexes //nolint:forbidigo // MT 06 BLIND: the indexes are the database's, one schema for every tenant.
	if build && report.Mode == schemacontract.ModeEnforce && len(breakingDrifts(report)) > 0 {
		if _, serr := store.SettleIndexes(ctx, pool, build, enforceSettleWait); serr != nil {
			slog.Error("contract: the schema's indexes could not all be built", "error", serr)
		}
		report, err = schemacontract.RunCheckSingleFlight(ctx, pool)
	}
	go settleIndexes(ctx, pool, build)
	if err != nil {
		slog.Error("contract: check failed on boot", "error", err)
	}
	logInvalidContractModeEnv()
	slog.Info("contract mode=" + report.Mode + " source=" + report.ModeSource)
	logContractNotes(report)

	breaking := breakingDrifts(report)
	switch report.Mode {
	case schemacontract.ModeEnforce:
		logContractParamDrifts(report) // before the exit: a finding can be why the check could not run (text_encoding)
		if report.Status == schemacontract.StatusUnchecked || len(breaking) > 0 {
			logContractBreakingDrifts(breaking, report.Status)
			slog.Error("contract: enforce mode — refusing to start",
				"escape_hatch_env", schemacontract.EnvContractMode+"=off",
				"escape_hatch_kill_switch", "CTX_SETTINGS_DISABLE=1")
			os.Exit(1)
		}
	case schemacontract.ModeWarn:
		if build {
			breaking = logIndexesBuiltNow(breaking)
		}
		logContractBreakingDrifts(breaking, report.Status)
		logContractParamDrifts(report)
	case schemacontract.ModeOff:
		// The check ran and is stored (visible later via /api/contract,
		// W03-4) — off only disables boot-abort and health degradation
		// (design/03 §4.4/§4.6), never the check itself or its visibility.
	}

	startContractRecheckTicker(ctx, pool, cfgStore)
}

// enforceSettleWait is how long a start in mode enforce waits for another
// instance that builds the missing indexes. The bound of a wait for another
// instance's migration (store.migrationLockWait) is the same.
const enforceSettleWait = time.Hour

// The pauses between two attempts at what store.SettleIndexes left to do: an
// open transaction or another instance's build in the way is gone in minutes, a
// name that something else holds stays until somebody sees to it.
const (
	settleRetryFirst = time.Minute
	settleRetryMax   = time.Hour
)

// settleIndexes runs store.SettleIndexes until nothing is left to do, and has
// the contract checked again after each attempt that changed an index. Before
// it, the marks of the parked blocks (store.SettleEmbedParked), which the
// indexes of the backfill's pick are built on, and once more behind a change of
// an index: a mark without a park is looked for on idx_blocks_embed_parked alone.
// The marks of the forge mappings (store.SettleSyncMapAhead) come first of all,
// so idx_sync_map_ahead is built over what is left to push. (In mode enforce it
// stands by then, over every mapping, and they leave it.)
func settleIndexes(ctx context.Context, pool *pgxpool.Pool, build bool) {
	mark := func() error {
		marked, err := store.SettleEmbedParked(ctx, pool)
		if marked > 0 {
			slog.Info("embed_parked settled", "blocks", marked)
		}
		return err
	}
	aheadSettled := false
	for pause := settleRetryFirst; ; pause = min(2*pause, settleRetryMax) {
		if !aheadSettled {
			marked, err := store.SettleSyncMapAhead(ctx, pool)
			if marked > 0 {
				slog.Info("the marks of the forge mappings settled", "mappings", marked)
			}
			if aheadSettled = err == nil; !aheadSettled && ctx.Err() == nil {
				slog.Warn("the marks of the forge mappings are not settled; a push reads a mapping in sync that says it is ahead, and sends none that wrongly says it is not", "error", err, "retry_in", pause.String())
			}
		}
		merr := mark()
		changed, err := store.SettleIndexes(ctx, pool, build, 0)
		if changed > 0 {
			merr = mark()
		}
		if ctx.Err() != nil {
			return
		}
		if changed > 0 {
			if _, err := schemacontract.RunCheckSingleFlight(ctx, pool); err != nil {
				slog.Error("contract: re-check after an index change failed", "error", err)
			}
		}
		if err == nil && merr == nil && aheadSettled {
			return
		}
		if merr != nil {
			slog.Warn("embed_parked is not settled; the backfill reads a parked block without its mark, and none marked without a park", "error", merr, "retry_in", pause.String())
		}
		if err != nil {
			slog.Warn("the schema's indexes are not all as this release reads them; a statement without its index runs in its form without it, at its cost",
				"error", err, "retry_in", pause.String())
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

// logIndexesBuiltNow logs the missing indexes of breaking that settleIndexes,
// just started, builds, and returns the rest: the first start on a release whose
// migration leaves an index to the daemon is no error. Should a build not come
// about, settleIndexes warns and tries again, and /health reads degraded for as
// long.
func logIndexesBuiltNow(breaking []schemacontract.Drift) (rest []schemacontract.Drift) {
	for _, d := range breaking {
		name, index := strings.CutPrefix(d.Object, "index:")
		if d.Class != schemacontract.ClassMissingObject || !index || !store.SettlesIndex(name) {
			rest = append(rest, d)
			continue
		}
		slog.Info("contract: an index is missing and is built now, beside the running readers and writers", "index", name)
	}
	return rest
}

// breakingDrifts filters report.Drifts down to SeverityBreaking entries —
// the ones an enforce boot must act on (design/03 §4.4).
func breakingDrifts(report schemacontract.Report) []schemacontract.Drift {
	var out []schemacontract.Drift
	for _, d := range report.Drifts {
		if d.Severity == schemacontract.SeverityBreaking {
			out = append(out, d)
		}
	}
	return out
}

// logContractBreakingDrifts logs one ERROR line per breaking drift, plus a
// distinct line when the check itself could not run (design/03 §4.4's last
// row: "Check selbst nicht ausführbar" is its OWN enforce/warn trigger,
// independent of any Drift entry existing).
func logContractBreakingDrifts(breaking []schemacontract.Drift, status string) {
	if status == schemacontract.StatusUnchecked {
		slog.Error("contract: check itself could not run — fail-closed, not implying ok")
	}
	for _, d := range breaking {
		slog.Error("contract: breaking drift", "class", d.Class, "object", d.Object, "detail", d.Detail)
	}
}

// logContractParamDrifts logs one WARN line per param-severity drift
// (design/03 §4.4: param drifts are loud in every mode, never boot-fatal).
func logContractParamDrifts(report schemacontract.Report) {
	for _, d := range report.Drifts {
		if d.Severity == schemacontract.SeverityParam {
			slog.Warn("contract: param drift", "class", d.Class, "object", d.Object, "detail", d.Detail)
		}
	}
}

// logContractNotes logs one INFO line per note, in every mode: a note changes
// no verdict, so without the line only a look at the report would show it.
func logContractNotes(report schemacontract.Report) {
	for _, n := range report.Notes {
		slog.Info("contract: note", "class", n.Class, "object", n.Object, "detail", n.Detail)
	}
}

// logInvalidContractModeEnv logs the ONE diagnostic ResolveMode's pure
// signature has no room for: a SET but unrecognized CTX_CONTRACT_MODE value
// is worth its own ERROR line (design/03 §4.4), distinct from "unset" —
// silently falling back to warn/default would hide a broken break-glass
// attempt from the operator who just typed it.
func logInvalidContractModeEnv() {
	v := os.Getenv(schemacontract.EnvContractMode)
	if v == "" || schemacontract.ValidModeValue(v) {
		return
	}
	slog.Error("contract: invalid "+schemacontract.EnvContractMode+" value — falling back to warn/default",
		"value", v)
}

// startContractRecheckTicker runs the periodic re-check goroutine
// (design/03 §4.5): it re-reads contract.recheck_interval from the
// effective config EVERY cycle (a hot settings flip takes effect on the
// NEXT tick, no restart needed) and calls the SAME single-flight entry
// point boot used. It NEVER enforces — no os.Exit runs on this path, ever;
// stop-semantics are boot-exclusive (§4.5's last bullet). Follows the
// scheduler's own hot-interval ticker idiom (internal/events/scheduler.go's
// GraphOverview.RebuildInterval loop: read Snapshot() fresh, select on
// ctx.Done()/time.After(interval)) rather than time.NewTicker, because a
// plain Ticker cannot change its period without being stopped and
// recreated — the read-fresh-then-sleep loop is how this codebase already
// solves "hot cadence, no restart" (design/03 §4.5 asks to look at exactly
// this neighbor). ended is closed once ctx has ended the goroutine.
func startContractRecheckTicker(ctx context.Context, pool *pgxpool.Pool, cfgStore *config.Store) (ended <-chan struct{}) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer schemacontract.RecheckingEvery(0)
		for {
			interval := cfgStore.Snapshot().Contract.RecheckInterval //nolint:forbidigo // MT 06 BLIND: the contract re-check cadence is server-global process telemetry (one shared schema, no tenant dimension), not tenant-scoped.
			wait := interval
			if wait <= 0 {
				// 0 = off (design/03 §4.5): no re-check runs, but keep
				// polling on the default cadence so a later hot flip to a
				// positive interval is picked up without a restart.
				wait = defaultContractRecheckPollWhileOff
			}
			schemacontract.RecheckingEvery(max(0, interval))
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			// Re-read AFTER waking: the interval may have changed hot
			// during the sleep (including a flip TO off), so the decision
			// to actually run reflects the current setting, not the one
			// that was in effect when the sleep started.
			interval = cfgStore.Snapshot().Contract.RecheckInterval //nolint:forbidigo // MT 06 BLIND: see above.
			if interval <= 0 {
				continue
			}
			schemacontract.RecheckingEvery(interval) // the check that begins now may be the one that does not end
			if _, err := schemacontract.RunCheckSingleFlight(ctx, pool); err != nil {
				slog.Error("contract: re-check failed", "error", err)
			}
		}
	}()
	return done
}

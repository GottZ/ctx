package events

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GottZ/ctx/internal/config"
)

// digestHold is what the background digest remembers of each tenant's last run.
//
// A run that is done with settles its tenant at the write generation it
// started from (Scheduler.writeGen): the tenant does not run again until a
// block is written. A tenant whose run failed in a way the next tick may
// repeat is not settled, so the retry of the one is no run of the others.
//
// Two kinds of failure (issue #518). One the database refused a value with
// cannot heal (cannotHeal): the same statement over the same corpus fails the
// same way on the next tick, and before, every tick ran the whole digest (the
// corpus scan and the map's write) into the same error, with an ERROR line
// each time. It settles the tenant, held: its digest runs again when a block is
// written, or when the tenant's configuration generation changes (release).
// The failure is reported once: an ERROR when the tenant starts failing this
// way, an INFO when its digest succeeds again; a run in between that fails the
// same way logs at DEBUG, also after a failure of the other kind. Every other
// failure (the database or a connection gone, a timeout, a lock, an error that
// is not the database's) can go differently on the next tick: it is retried.
//
// The process's own state: each ctxd instance keeps and logs its own. A tenant
// that leaves the background register is forgotten (retain).
type digestHold struct {
	mu      sync.Mutex
	tenants map[string]digestState // tenant scope → what its last run left
	gap     bool                   // the last run's tenant list missed one, reported (missed)
}

// digestState is what a tenant's last run left.
type digestState struct {
	settled  bool           // done with: no run until gen or, for a held one, cfg moves
	id       string         // the tenant it ran as, "" for the tenant-less fallback
	gen      uint64         // the write generation the run started from
	reported bool           // the runs since the last success failed on a value (the ERROR stands)
	cfg      *config.Config // the configuration generation the run used
	tried    time.Time      // when release last failed to build the tenant's generation
}

// held reports whether the last run failed for good.
func (e digestState) held() bool { return e.settled && e.reported }

// cannotHeal returns the SQLSTATE of a failure that cannot heal by itself —
// the database refused a value: data exceptions (class 22, such as a byte
// sequence that is not UTF-8) and exceeded program limits (class 54, such as
// a tsvector over 1 MB, the failure of issue #518) — and "" for any other.
func cannotHeal(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && len(pgErr.Code) == 5 && (pgErr.Code[:2] == "22" || pgErr.Code[:2] == "54") {
		return pgErr.Code
	}
	return ""
}

// settledAt reports whether bt's last run is done with and started from the
// write generation gen: nothing was written since that it has not read. A run
// of the tenant-less fallback does not settle the default tenant: it read the
// raw read_scopes, not the ones the tenant owns, so the first list that names
// the tenant again runs it over its own window.
func (h *digestHold) settledAt(bt backgroundTenant, gen uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.tenants[bt.scope]
	return e.settled && e.gen == gen && e.id == bt.id
}

// settle records the outcome of bt's run, started at write generation gen
// over configuration cfg, logs a change of state, and reports whether the run
// is done with: true for a success and for a failure that cannot heal, false
// for a failure the next tick retries.
func (h *digestHold) settle(bt backgroundTenant, homeScope string, gen uint64, cfg *config.Config, err error) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.tenants == nil {
		h.tenants = make(map[string]digestState)
	}
	e := h.tenants[bt.scope]
	reported := e.reported
	code := cannotHeal(err)
	switch {
	case err == nil:
		e = digestState{settled: true, id: bt.id, gen: gen}
		if reported {
			slog.Info("scheduler: digest writes the topic map again", "scope", homeScope)
		}
	case code != "":
		e = digestState{settled: true, id: bt.id, gen: gen, reported: true, cfg: cfg}
		if reported {
			slog.Debug("scheduler: digest failed again on a value the database cannot store", "scope", homeScope,
				"sqlstate", code, "error", err)
		} else {
			slog.Error("scheduler: digest failed on a value the database cannot store — not retried until a block is "+
				"written or a setting changes; this line repeats only after the digest succeeded in between",
				"scope", homeScope, "sqlstate", code, "error", err)
		}
	default:
		e.settled = false // retried; the report of an earlier failure stands until a success
		slog.Error("scheduler: digest error", "error", err)
	}
	h.tenants[bt.scope] = e
	return e.settled
}

// retain forgets the tenants that are not among tenants (a tenant suspended or
// gone since): their state would otherwise outlive them. A list with a gap
// (listGap) says nothing about who left, and forgets nobody: a register that
// could not be read once made every held tenant start over, its ERROR included
// (issue #525).
func (h *digestHold) retain(tenants []backgroundTenant) {
	if listGap(tenants) {
		return
	}
	listed := make(map[string]struct{}, len(tenants))
	for _, bt := range tenants {
		listed[bt.scope] = struct{}{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for scope := range h.tenants {
		if _, ok := listed[scope]; !ok {
			delete(h.tenants, scope)
		}
	}
}

// missed records whether the run's tenant list had a gap, and logs when that
// starts.
func (h *digestHold) missed(gap bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if gap && !h.gap {
		slog.Warn("scheduler: digest ran without every tenant's scopes — the tenant register could not be read; it stays " +
			"pending for the rest, and this line repeats only after a whole read in between")
	}
	h.gap = gap
}

// release lifts the hold of every tenant whose configuration generation moved
// since its run failed, and reports whether there was one. A tenant that is
// not held needs no look, so a setting starts the digest of the tenant it
// belongs to and of no other.
//
// It asks on every tick, so it builds a generation only when there is none to
// compare with: the store answers with the current one as long as nothing
// invalidated it. A build that fails is no new configuration (the store
// answers with the base in its place), and is tried again after a debounce:
// before, a held tenant whose generation could not be built had it built on
// every tick (issue #525).
func (h *digestHold) release(ctx context.Context, store *config.Store, now time.Time) bool {
	h.mu.Lock()
	held := make(map[string]digestState)
	for scope, e := range h.tenants {
		if e.held() {
			held[scope] = e
		}
	}
	h.mu.Unlock()

	released := false
	for scope, e := range held {
		cfg, current := store.CurrentForTenant(scope)
		if !current {
			if now.Sub(e.tried) < digestDebounce {
				continue
			}
			var resolved bool
			if cfg, resolved = store.SnapshotForTenantResolved(ctx, scope); !resolved {
				e.tried = now
				h.put(scope, e)
				continue
			}
		}
		if cfg != e.cfg {
			e.settled = false
			h.put(scope, e)
			released = true
		}
	}
	return released
}

func (h *digestHold) put(tenant string, e digestState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.tenants[tenant] = e
}

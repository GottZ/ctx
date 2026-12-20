package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5"
)

// The batched backfill (embed-parallel, part B): a pick of the embed backfill
// takes as many pending blocks as it holds units on its target
// (acquireBackfillUnits: one by the blocking door before the transaction, more
// by the non-blocking door on the same target, at most its slots) and embeds
// them in ONE wire call; a failed list goes again block by block under the
// same units. A single block — the everyday case of a new block — is the pick
// it always was: nothing waits for a list to fill. The dedicated arm runs as
// many workers as the rows of the embed chain's head group keep busy
// (armWorkers), sharing the tenants' pacing.

// backfillHeld is the set of blocks a backfill pick of this process holds
// under its transaction: a peek leaves them out (pending pick's skip list),
// so a parallel worker does not plan its round on a block it cannot lock.
type backfillHeld struct {
	mu  sync.Mutex
	ids map[string]struct{}
}

func (h *backfillHeld) list() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.ids))
	for id := range h.ids {
		out = append(out, id)
	}
	return out
}

func (h *backfillHeld) add(ids []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ids == nil {
		h.ids = map[string]struct{}{}
	}
	for _, id := range ids {
		h.ids[id] = struct{}{}
	}
}

func (h *backfillHeld) drop(ids []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, id := range ids {
		delete(h.ids, id)
	}
}

// backfillRow is one block a backfill pick locked under its transaction.
type backfillRow struct {
	id, title, content, sens, scope string
	outcome                         backfillOutcome
	written                         bool // a vector or a memo was written for it
	logDone                         func()
}

func (r *backfillRow) text() string { return r.title + "\n\n" + r.content }

// lockBackfillPicks locks up to n blocks under the backfill tx: the pick of
// lockBackfillPick, again without the blocks it locked before, until n are
// locked or nothing is left.
func lockBackfillPicks(ctx context.Context, tx pgx.Tx, cl store.PendingClasses, n int, held []string) ([]backfillRow, error) {
	var rows []backfillRow
	skip := append([]string{}, held...)
	for len(rows) < n {
		var r backfillRow
		var err error
		r.id, r.title, r.content, r.sens, r.scope, err = lockBackfillPick(ctx, tx, cl, skip)
		if errors.Is(err, pgx.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		rows = append(rows, r)
		skip = append(skip, r.id)
	}
	if len(rows) == 0 {
		return nil, pgx.ErrNoRows
	}
	return rows, nil
}

// backfillUnitsWanted is how many units a backfill pick on chain asks for: the
// slots of the target the head group's first member stands on, at most the
// largest slot count of the group (armWorkers); 1 without slots.
func (s *Scheduler) backfillUnitsWanted(chain []backends.Backend, role string, adm dispatch.Admitter) int {
	_, maxItems := groupWorkers(chain, role, adm)
	return maxItems
}

// backfillRoundTx is the backfill pick's transaction after the units are
// held: lock up to limit blocks of classes, settle the ones the oversize gate
// parks, embed the others — one list on the units' row for the blocks that
// share the first one's chain and fit the token budget, the single path for
// one — and store. Returns the outcome of the pick for the arm's pacing.
func (s *Scheduler) backfillRoundTx(ctx context.Context, router *dream.Router, cfg *config.Config, classes store.PendingClasses,
	limit int, guarded embedcache.Admission, units *batchUnits) (backfillOutcome, error) {
	var tail txTail
	var rows []backfillRow
	var refused spaceRefusal
	held := s.bfHeld.list()
	var locked []string
	defer func() { s.bfHeld.drop(locked) }()
	err := pgxdb.Write(ctx, s.pool, pgxdb.Stages{Begin: "backfill: begin tx"}, func(tx pgx.Tx) error {
		// A swap holds the arms' rounds back (issue #666, point 1): no pick
		// while one waits for them or runs.
		may, err := armRoundMayPick(ctx, tx)
		if err != nil {
			return err
		}
		if !may {
			return errPickReleased
		}
		rows, err = lockBackfillPicks(ctx, tx, classes, limit, held)
		if errors.Is(err, pgx.ErrNoRows) {
			// Another worker took the peeked block during the admission wait.
			return errPickReleased
		}
		if err != nil {
			return err
		}
		for i := range rows {
			locked = append(locked, rows[i].id)
		}
		s.bfHeld.add(locked)
		if err := s.backfillRows(ctx, tx, router, cfg, rows, guarded, units, &refused); err != nil {
			return err
		}
		wrote := false
		for i := range rows {
			wrote = wrote || rows[i].written
		}
		if !wrote {
			return errPickReleased
		}
		return tail.end("backfill: commit", func() {
			for i := range rows {
				if rows[i].logDone != nil {
					rows[i].logDone()
				}
			}
		})
	})
	if errors.Is(err, errPickReleased) {
		// A vector the serving space check refused rolled the whole pick
		// back (no memo: the blocks are not at fault); the pool reloads so
		// that the next pick embeds with the rows' model (harrier W1d).
		refused.reload(ctx, router.Pool)
		return backfillIdle, nil
	}
	if err != nil {
		return backfillIdle, tail.wrap(err)
	}
	tail.done()
	return backfillPickOutcome(rows), nil
}

// backfillPickOutcome folds the blocks' outcomes into the pick's, for the
// arm's pacing (backfillArmPace.record): a wire failure holds the tenant (on
// a shared row the whole arm) even beside blocks that embedded — the backend
// is suspect; else a block embedded keeps the tenant due, as does a parked
// one; nothing written is idle.
func backfillPickOutcome(rows []backfillRow) backfillOutcome {
	out := backfillIdle
	rank := map[backfillOutcome]int{backfillIdle: 0, backfillParked: 1, backfillEmbedded: 2, backfillFailed: 3, backfillFailedShared: 4}
	for i := range rows {
		if rows[i].written && rank[rows[i].outcome] > rank[out] {
			out = rows[i].outcome
		}
	}
	return out
}

// backfillRows decides every locked block of a backfill pick under its
// transaction (the per-block steps of backfillStep before part B): chain
// re-resolve per block, the oversize gate, then one list or the single path.
func (s *Scheduler) backfillRows(ctx context.Context, tx pgx.Tx, router *dream.Router, cfg *config.Config, rows []backfillRow,
	guarded embedcache.Admission, units *batchUnits, refused *spaceRefusal) error {
	var list []int
	var listReq backends.Sensitivity
	var listChain []backends.Backend
	var listRole string
	listTokens := 0
	budget := cfg.EmbedBackfill.MaxTokens
	for i := range rows {
		r := &rows[i]
		slog.Info("scheduler: backfilling embedding", "block_id", r.id, "title", r.title)
		// Re-resolve for THE picked block (it may differ from the peeked one):
		// the gate table (design 03, embed-backfill row) binds the chain to the
		// block's floor-adjusted sensitivity, never the peek's.
		required := router.FloorSens(backends.Sensitivity(r.sens), r.scope)
		chain, role, err := router.EmbedChain(required)
		if err != nil {
			slog.Warn("scheduler: backfill has no eligible embed backend — block stays unembedded",
				"block_id", r.id, "error", err)
			continue // nothing written: the block goes back to the queue
		}
		// Oversize-Gate (Achse 04 W04-2, design/04 §4.4): a conservative
		// pre-wire token estimate skips a block that cannot fit the backend's
		// slot window WITHOUT spending a wire call — memoized with
		// next_attempt_at='infinity' (permanently parked, never a blind
		// 24h-in-slow-motion retry; see store.RecordEmbedFailure). MaxTokens<=0
		// disables the check (explicit opt-out, same convention as SyncCap).
		est := estimateTokens(len(r.text()))
		if budget > 0 && est > budget {
			msg := store.NormalizeEmbedError(store.EmbedFailureOversize, store.OversizeEstimateMessage(est, budget))
			slog.Warn("scheduler: backfill oversize pre-check — skipped, memoized",
				"block_id", r.id, "estimated_tokens", est, "max_tokens", budget)
			if ferr := store.RecordEmbedFailure(ctx, tx, r.id, store.EmbedFailureOversize, msg,
				cfg.EmbedBackfill.BackoffBase, cfg.EmbedBackfill.BackoffCap); ferr != nil {
				return fmt.Errorf("backfill: oversize memo: %w", ferr)
			}
			r.outcome, r.written = backfillParked, true
			continue
		}
		switch {
		case len(list) == 0:
			list, listReq, listChain, listRole, listTokens = []int{i}, required, chain, role, est
		case required == listReq && role == listRole && (budget <= 0 || listTokens+est <= budget):
			list = append(list, i)
			listTokens += est
		}
		// Another chain or past the budget: nothing written, a later pick.
	}
	if len(list) == 0 {
		units.trim(0)
		return nil
	}
	member := unitsMember(listChain, listRole, units)
	if len(list) > 1 && member < 0 {
		list = list[:1] // the units stand elsewhere: the first block alone, the guard tries its targets
	}
	units.trim(len(list))
	if len(list) == 1 {
		return s.backfillSingle(ctx, tx, router, cfg, &rows[list[0]], listReq, listChain, listRole, guarded, refused)
	}
	return s.backfillList(ctx, tx, router, cfg, rows, list, listReq, listChain, listRole, member, guarded, units, refused)
}

// backfillList embeds the blocks rows[list] in ONE wire call on chain[member]
// under the pick's units and stores every vector; a failed list goes again
// block by block (backfillSingle) under the same units, an abort of a unit
// leaves the blocks to a later pick.
func (s *Scheduler) backfillList(ctx context.Context, tx pgx.Tx, router *dream.Router, cfg *config.Config, rows []backfillRow, list []int,
	required backends.Sensitivity, chain []backends.Backend, role string, member int, guarded embedcache.Admission, units *batchUnits,
	refused *spaceRefusal) error {
	texts := make([]string, len(list))
	ids := make([]string, len(list))
	scopes := make([]string, len(list))
	for k, i := range list {
		texts[k], ids[k], scopes[k] = rows[i].text(), rows[i].id, rows[i].scope
	}
	served := &chain[member]
	listCtx, callID := callarchive.WithSite(ctx, "embed-backfill", documentEmbedSite(required, texts, ids, scopes))
	vecs, att, err := embedcache.EmbedBatchOn(listCtx, served, role, texts, embed.PrefixDocument,
		embedcache.ReportFunc(router.Report), units.leases, units.runCtxs)
	logServed := served
	if err != nil {
		logServed = nil
	}
	// "" → NULL: scheduler backfill is background, no request-bound caller
	// (T35b); one row for the one wire call, every block id attached.
	llm.LogEmbedWire(s.pool, "embed-backfill", role, required, logServed, []embedcache.WireAttempt{att}, ids, err, "", guarded.Class, callID)
	if err != nil {
		if att.Class == "preempted" || att.Class == "reaped" || att.Class == backends.ClassBusy.String() || ctx.Err() != nil {
			// A unit was taken away (interactive work), a ctx peer answered
			// busy (a capacity answer, F-W10 — no failure of the blocks), or
			// the arm stops: the blocks wait for a later pick, nothing is
			// memoized.
			slog.Info("scheduler: backfill list aborted — its blocks wait for a later pick", "blocks", len(ids), "class", att.Class, "error", err)
			return nil //nolint:nilerr // an abort is no failure of the blocks: nothing is written for them, a later pick takes them
		}
		for _, i := range list {
			if err := s.backfillSingle(ctx, tx, router, cfg, &rows[i], required, chain, role, guarded, refused); err != nil {
				return err
			}
			if o := rows[i].outcome; o == backfillFailed || o == backfillFailedShared {
				// The endpoint that failed the whole list failed this block
				// alone as well (a wire-class failure): it is down — the
				// other blocks wait for a later pick instead of each earning
				// a failure memo (review of part B, finding 8).
				break
			}
		}
		return nil
	}
	src := store.EmbeddingSourceOf(served, role)
	for k, i := range list {
		// The source is the ACTUALLY SERVING backend's role model (served,
		// not the configured/requested one — W04-1 provenance), as this
		// instance's snapshot names it; a write the serving space check
		// refuses rolls the whole pick back (spaceRefusal, harrier W1d).
		if err := refused.write(ctx, tx, rows[i].id, src, vecs[k]); err != nil {
			return err
		}
		id, title := rows[i].id, rows[i].title
		rows[i].outcome, rows[i].written = backfillEmbedded, true
		rows[i].logDone = func() {
			slog.Info("scheduler: embedding backfilled", "block_id", id, "title", title, "list", len(list))
		}
	}
	return nil
}

// backfillSingle is one block of a backfill pick on the single path (the
// backfill before part B, per block): EmbedChain with the pick's guard, the
// memo of a failed walk, or the vector.
func (s *Scheduler) backfillSingle(ctx context.Context, tx pgx.Tx, router *dream.Router, cfg *config.Config, r *backfillRow,
	required backends.Sensitivity, chain []backends.Backend, role string, guarded embedcache.Admission, refused *spaceRefusal) error {
	// pool=nil: document embeddings land in the block row, not the cache.
	// MW5: background admission per attempt (design/01 §4.6 N3) — the
	// scheduler backfill waits AT THE TARGET and any interactive embed
	// enqueued meanwhile overtakes it between two blocks (fresh seq per
	// acquire, E-U5(a) structural relief). MW9: the wait happens in
	// acquireBackfillUnits; under the tx the guard hands the held units
	// through and answers follow-ups non-blocking (Q-I3). MW11: the
	// telemetry rows below take their class from the SAME guarded admission.
	text := r.text()
	callCtx, callID := callarchive.WithSite(ctx, "embed-backfill", documentEmbedSite(required, []string{text}, []string{r.id}, []string{r.scope}))
	vec, served, attempts, wired, err := embedcache.EmbedChain(
		callCtx, nil, chain, role, text, embed.PrefixDocument,
		embedcache.ReportFunc(router.Report), guarded)
	if wired {
		// "" → NULL: scheduler backfill is background, no request-bound caller (T35b).
		// MW11: duration/queue_wait derive from the attempts (§4.4a).
		llm.LogEmbedWire(s.pool, "embed-backfill", role, required, served, attempts,
			[]string{r.id}, err, "", guarded.Class, callID)
	} else if err != nil {
		// K9 rejection line (MW11, design/05 §3.2): a never-admitted
		// background acquire (queue_full/acquire_expired) persists its
		// futile wait — without it, backfill starvation under permanent
		// interactive demand would produce exactly zero rows. Every other
		// no-wire failure is filtered inside RecordRejection (doctrine §4.3).
		llm.RecordRejection(s.pool, "embed-backfill", err, guarded.Class)
	}
	if err != nil {
		if why := deferredEmbed(err); why != "" {
			// Not a failure of the block (deferredEmbed: a follow-up target
			// busy under the held tx, Q-I3, or every peer the walk may ask
			// answered busy, F-W10): nothing is written for it, a later pick
			// (or the query-path backfill) retries it.
			slog.Info("scheduler: backfill deferred — "+why, "block_id", r.id)
			return nil //nolint:nilerr // a deferral is no failure of the block: nothing is written, a later pick takes it
		}
		if taken := unitTaken(attempts); taken != "" {
			// The dispatcher took the unit, in flight or while it waited for
			// a retry after a failed list (issue #661): no failure of the
			// block either, as for a list whose unit was taken.
			slog.Info("scheduler: backfill deferred — the dispatcher took the unit", "block_id", r.id, "class", taken)
			return nil //nolint:nilerr // a taken unit is no failure of the block: nothing is written, a later pick takes it
		}
		// Fehler-Memo statt Blind-Retry (Achse 04 W04-2, design/04 §4.3/§4.4):
		// the memo is written IN THE SAME tx that holds the row lock (so no
		// other worker can grab the row between the failed attempt and the
		// memo commit) and the pick ends on a COMMIT — never on a rollback
		// — so the memo persists even though the embed itself failed.
		class, normalized := store.ClassifyEmbedError(err)
		if ferr := store.RecordEmbedFailure(ctx, tx, r.id, class, normalized,
			cfg.EmbedBackfill.BackoffBase, cfg.EmbedBackfill.BackoffCap); ferr != nil {
			return fmt.Errorf("backfill: embed: %w (memo write also failed: %w)", err, ferr)
		}
		// An HTTP 400 exceed_context_size is block-specific (parked, the
		// arm goes on); every other class is a backend suspect (m3).
		switch {
		case class == store.EmbedFailureOversize:
			r.outcome = backfillParked
		case wireFailedOnShared(chain, attempts):
			r.outcome = backfillFailedShared
		default:
			r.outcome = backfillFailed
		}
		r.written = true
		id, wireErr := r.id, err
		r.logDone = func() {
			slog.Warn("scheduler: backfill embed failed — memoized", "block_id", id, "class", class, "error", wireErr)
		}
		return nil
	}

	// StoreEmbeddingFrom within tx (pgxdb.Execer: pgx.Tx satisfies it too).
	// Atomic with the FOR NO KEY UPDATE SKIP LOCKED pick: lock holds until commit.
	// Model is the ACTUALLY SERVING backend's role model (served, not the
	// configured/requested one — W04-1 provenance), as this instance's
	// snapshot names it. A confirm or rollback that committed before the
	// pick, its NOTIFY not yet seen here, moved the serving column to
	// another model (harrier W1d): the write is refused, the pick rolls
	// back without a memo (the block is not at fault), and the pool is
	// reloaded after the rollback (backfillRoundTx) so that the next pick
	// embeds with the rows' model.
	if err := refused.write(ctx, tx, r.id, store.EmbeddingSourceOf(served, role), vec); err != nil {
		return err
	}
	r.outcome, r.written = backfillEmbedded, true
	id, title := r.id, r.title
	r.logDone = func() { slog.Info("scheduler: embedding backfilled", "block_id", id, "title", title) }
	return nil
}

// backfillArmWorkers is the dedicated arm's parallelism (armWorkers over the
// embed chain of the base tenant's router at the broadest sensitivity).
func (s *Scheduler) backfillArmWorkers(ctx context.Context) int {
	cfg := s.cfg.SnapshotForTenant(ctx, store.GlobalScope)
	router := s.newRouter(cfg, store.GlobalScope)
	required := router.FloorSens(backends.SensPublic, store.GlobalScope)
	if router.EmbedCeiling() < required.Rank() {
		// No embed chain resolves (the ceilings answer what Chain would,
		// without its WARN per empty chain — the arm's workers read this
		// every few seconds; review of #657, round 2, finding 7).
		return 1
	}
	chain, role, err := router.EmbedChain(required)
	if err != nil {
		return 1
	}
	w, _ := s.armWorkers("backfill", chain, role, router.EmbedAdmit().Admitter)
	return w
}

// backfillWorkerIdle is how long a worker past the arm's current parallelism
// waits before it looks again.
var backfillWorkerIdle = 5 * time.Second

package events

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/dream"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedcache"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5"
)

// The arm's side of the space check (embedmigration/anchor.go; harrier wave
// 1c, review finding M3 (c)). Every row that can supply the migration's
// vectors stores a vector only in a configuration (row, base_url, protocol,
// model, key reference, context size) this instance has checked: it embeds a
// block the migration stored from ANOTHER configuration — as the arm embeds
// it — and must land in the stored vector's space; when no such block is one
// its trust admits, it and a checked configuration embed the same block and
// must agree. A configuration that serves a block before its check is
// checked at the next cycle while the block waits; one that fails pauses the
// migration. The first vectors come from the migration's to_backend alone
// (create probed it under the operator's declaration): it is admitted before
// anything is stored, and it is the reference while nothing stored by
// another configuration is one it may see. A check that cannot be made for
// migrationRowMisses cycles pauses the migration with the reason instead of
// holding the arm without a word. The confirm checks every row that supplies
// vectors once more, against the stored vectors and against to_backend
// (handler endpointProbes).

// migrationRowMisses is how many cycles a due check may stay unmade (no
// block to compare on, an embed that fails), and rows may wait for
// to_backend's first vector, before the migration pauses: 20 cycles of
// embedMigrateInterval are five minutes — longer than a row's cooldowns, short
// enough that a hold does not go unnoticed.
const migrationRowMisses = 20

// migrationRowOwnCap bounds the blocks to_backend stores before its check
// (accepts): the record keeps every one of them, so its check never takes
// its own vector for an anchor — a record cut short did, after a first batch
// larger than it (review of #644).
const migrationRowOwnCap = 64

// migrationRowChecks is that record, per process and migration.
type migrationRowChecks struct {
	mu        sync.Mutex
	migID     string
	toBackend string
	rows      map[string]*migrationRowCheck
	// anchors: this instance has seen that the migration stored a vector.
	anchors bool
	// none: this cycle's read established that the migration stored no
	// vector — the one state in which to_backend stores before its check
	// (issue #650: a read that failed left the cycle to go on as if none were
	// stored, and to_backend stored unchecked beside the vectors that exist).
	none bool
	// rootMisses counts cycles in which rows waited while to_backend, the
	// only row that may store first, was not among this instance's rows.
	rootMisses int
}

// migrationRowCheck is one configuration's state.
type migrationRowCheck struct {
	checked bool
	wanted  bool     // served a block before its check
	own     []string // blocks it stored before its check (never its own anchor)
	// parked: how many of own are archived (keepLiveOwn) — their vectors
	// stand and stay excluded as anchors, but no lookup takes them, so they
	// do not count toward the cap of accepts.
	parked int
	misses int
}

// migrationRowKey is a configuration: the row by id with what decides which
// model answers it and how.
func migrationRowKey(b *backends.Backend, model string) string {
	return b.ID + "\x00" + b.Host + "\x00" + string(b.Protocol) + "\x00" + model + "\x00" + b.APIKeyRef + "\x00" + strconv.Itoa(b.NumCtx)
}

// forMigration resets the record for another migration. Caller holds mu.
func (c *migrationRowChecks) forMigration(id string) {
	if c.migID != id {
		c.migID, c.toBackend, c.rows, c.anchors, c.none, c.rootMisses = id, "", map[string]*migrationRowCheck{}, false, false, 0
	}
}

// row is the configuration's record, created on first use. Caller holds mu.
func (c *migrationRowChecks) row(b *backends.Backend, model string) *migrationRowCheck {
	k := migrationRowKey(b, model)
	r := c.rows[k]
	if r == nil {
		r = &migrationRowCheck{}
		c.rows[k] = r
	}
	return r
}

// accepts reports whether the arm may store a vector served by b under
// model: a checked configuration may, and to_backend's while this cycle's
// read established that the migration has stored nothing, up to
// migrationRowOwnCap blocks; otherwise the configuration is wanted for the
// next cycle's check and the block waits.
func (c *migrationRowChecks) accepts(migID string, b *backends.Backend, model string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forMigration(migID)
	r := c.row(b, model)
	if r.checked || (c.none && b.Name == c.toBackend && len(r.own)-r.parked < migrationRowOwnCap) {
		return true
	}
	r.wanted = true
	return false
}

// stored records a vector the arm stored for blockID, served by b under
// model: every one an unchecked configuration stored, until its check.
func (c *migrationRowChecks) stored(migID string, b *backends.Backend, model, blockID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forMigration(migID)
	if r := c.row(b, model); !r.checked {
		r.own = append(r.own, blockID)
	}
}

// storeMigrated stores the vector served by b under model for blockID in the
// pick's transaction — when the configuration may store (accepts); otherwise
// errPickReleased, and the block waits for the next cycle.
func (s *Scheduler) storeMigrated(ctx context.Context, tx pgx.Tx, mig *embedmigration.Migration, blockID string, b *backends.Backend, model string, vec []float32) error {
	if !s.migRows.accepts(mig.ID, b, model) {
		slog.Info("scheduler: embed migration block waits — its row is checked against the stored vectors first",
			"block_id", blockID, "backend", b.Name)
		return errPickReleased
	}
	if err := store.StoreEmbeddingNext(ctx, tx, blockID, model, vec); err != nil {
		return fmt.Errorf("embed-migrate: store: %w", err)
	}
	s.migRows.stored(mig.ID, b, model, blockID)
	return nil
}

// rowSpaceVerdict is the outcome of one configuration's check.
type rowSpaceVerdict int

const (
	rowSpaceUnmade rowSpaceVerdict = iota // no comparison could be made this cycle
	rowSpaceSame
	rowSpaceOther
)

// checkMigrationRows runs once per cycle, before the batch: it learns
// whether the migration has stored a vector, and checks the configurations
// that are due — the ones that stored before their check, and the ones that
// served a block before it. A failed check, or one unmade for
// migrationRowMisses cycles, returns the pause message.
func (s *Scheduler) checkMigrationRows(ctx context.Context, router *dream.Router, mig *embedmigration.Migration) (string, bool) {
	c := &s.migRows
	// Nothing stores before its check until a read below has established
	// that the migration stored no vector; a read that fails leaves it so
	// for the cycle — the checked configurations go on (issue #650).
	c.mu.Lock()
	c.forMigration(mig.ID)
	c.none = false
	c.mu.Unlock()
	var toBackend string
	if err := s.pool.QueryRow(ctx, `SELECT to_backend FROM context_embed_migrations WHERE id = $1::uuid`, mig.ID).
		Scan(&toBackend); err != nil {
		slog.Warn("scheduler: embed migration row check: read the migration", "migration_id", mig.ID, "error", err)
		return "", true
	}
	rows := embedmigration.MigrationVectorRows(router.Pool.Snapshot(), mig.ToModel)
	c.mu.Lock()
	c.toBackend = toBackend
	anchors := c.anchors
	c.mu.Unlock()
	if !anchors {
		// The whole table when the oldest blocks hold none: a migration that
		// counted nothing yet (a reused abort, a cycle whose count was not
		// written) can hold vectors past them, and only a read that saw none
		// anywhere lets to_backend store unchecked (review of #650). It costs
		// a scan in the cycles in which nothing is stored at all.
		exist, err := embedmigration.AnchorsExist(ctx, s.pool, mig.ToModel, true)
		if err != nil {
			slog.Warn("scheduler: embed migration row check: anchors — nothing stores before its check this cycle", "migration_id", mig.ID, "error", err)
			return "", true
		}
		if !exist {
			c.keepLiveOwn(ctx, s.pool, mig.ToModel)
			c.mu.Lock()
			c.none = true
			c.mu.Unlock()
			return s.rootPresent(rows)
		}
		c.mu.Lock()
		c.anchors = true
		c.mu.Unlock()
	}

	for i := range rows {
		b := rows[i]
		model := b.ModelFor(embedmigration.ModelMapKeyEmbedNext).Model
		c.mu.Lock()
		r := c.rows[migrationRowKey(&b, model)]
		due := r != nil && !r.checked && (r.wanted || len(r.own) > 0)
		var own []string
		if due {
			own = append(own, r.own...)
		}
		c.mu.Unlock()
		if !due {
			continue
		}
		verdict, detail := s.checkMigrationRow(ctx, router, mig, rows, b, model, own, toBackend)
		c.mu.Lock()
		switch verdict {
		case rowSpaceSame:
			r.checked, r.wanted, r.own, r.misses = true, false, nil, 0
		case rowSpaceUnmade:
			r.misses++
		}
		misses := r.misses
		c.mu.Unlock()
		switch {
		case verdict == rowSpaceOther:
			c.mu.Lock()
			c.resetWaits()
			c.mu.Unlock()
			return detail, false
		case verdict == rowSpaceUnmade && misses >= migrationRowMisses:
			c.mu.Lock()
			c.resetWaits()
			c.mu.Unlock()
			return fmt.Sprintf("model guard: backend %s could not be checked against the vectors this migration stored for %d cycles (%s) — "+
				"its blocks wait; give it a block it may see stored by another row (its trust), fix what fails, or disarm it, then resume", b.Name, misses, detail), false
		case verdict == rowSpaceSame:
			slog.Info("scheduler: embed migration row checked against the stored vectors", "migration_id", mig.ID, "backend", b.Name, "detail", detail)
		default:
			slog.Warn("scheduler: embed migration row check not made — its blocks wait", "migration_id", mig.ID, "backend", b.Name, "detail", detail)
		}
	}
	return "", true
}

// keepLiveOwn reconciles the records of the stores before a check with the
// stored vectors: a block that no longer carries a vector of toModel (an
// edit cleared it) leaves the record, a block that does stays in it — so a
// row is still never its own anchor —, and an archived one, which no lookup
// takes for an anchor while it is archived, stays without counting toward
// the cap of accepts (issue #650: edits or archives took all of to_backend's
// first vectors, no check ran without a stored vector, and the full record
// refused every store, also after a resume). A read that fails keeps the
// records as they are.
func (c *migrationRowChecks) keepLiveOwn(ctx context.Context, q embedmigration.Querier, toModel string) {
	c.mu.Lock()
	var ids []string
	asked := map[string]bool{}
	for _, r := range c.rows {
		ids = append(ids, r.own...)
		for _, id := range r.own {
			asked[id] = true
		}
	}
	c.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	rows, err := q.Query(ctx, `SELECT id::text, is_archived FROM context_blocks
		 WHERE id = ANY($1::uuid[]) AND embedding_next IS NOT NULL AND embed_model_next = $2`, ids, toModel)
	if err != nil {
		slog.Warn("scheduler: embed migration row check: read the first vectors", "error", err)
		return
	}
	live := map[string]bool{} // id → archived
	for rows.Next() {
		var id string
		var archived bool
		if err := rows.Scan(&id, &archived); err != nil {
			rows.Close()
			slog.Warn("scheduler: embed migration row check: read the first vectors", "error", err)
			return
		}
		live[id] = archived
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		slog.Warn("scheduler: embed migration row check: read the first vectors", "error", err)
		return
	}
	// A block recorded after the read above (a store beside this check) was
	// not asked about and stays.
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.rows {
		kept, parked := r.own[:0], 0
		for _, id := range r.own {
			archived, ok := live[id]
			if ok || !asked[id] {
				kept = append(kept, id)
			}
			if ok && archived {
				parked++
			}
		}
		r.own, r.parked = kept, parked
	}
}

// resetWaits starts the counts over: called with a pause, so that a resume
// gives the rows their full time again (review of harrier wave 1c: the
// counts stayed, and a resume paused again at once). Caller holds mu.
func (c *migrationRowChecks) resetWaits() {
	c.rootMisses = 0
	for _, r := range c.rows {
		r.wanted, r.misses = false, 0
	}
}

// rootPresent is the check before anything is stored: rows other than
// to_backend wait for its first vectors. While some waited in the last
// cycle, the cycles without a stored vector are counted, and after
// migrationRowMisses the migration pauses with the reason — to_backend is
// none of this instance's rows that supply vectors, or it is one but does
// not serve. The marks of the waiting rows are read and cleared each cycle.
func (s *Scheduler) rootPresent(rows []backends.Backend) (string, bool) {
	c := &s.migRows
	c.mu.Lock()
	defer c.mu.Unlock()
	waiting := false
	for _, r := range c.rows {
		waiting = waiting || r.wanted
		r.wanted = false
	}
	if !waiting {
		c.rootMisses = 0
		return "", true
	}
	if c.rootMisses++; c.rootMisses < migrationRowMisses {
		return "", true
	}
	misses := c.rootMisses
	c.resetWaits()
	for i := range rows {
		if rows[i].Name == c.toBackend {
			return fmt.Sprintf("model guard: the first vectors of the migration come from its to_backend %s, which has supplied none for %d cycles while other rows wait "+
				"(a lower priority than the rows that serve, its trust, a disable profile, a cooldown or a failing endpoint keeps it from the blocks) — "+
				"the other rows are checked against what it stored; let it serve the first blocks, then resume",
				c.toBackend, misses), false
		}
	}
	return fmt.Sprintf("model guard: the first vectors of the migration come from its to_backend %s, which supplies none among this instance's rows "+
		"(disabled, disarmed or renamed) — the other rows are checked against what it stored; enable or arm it, then resume", c.toBackend), false
}

// checkMigrationRow checks one configuration: against a block another
// configuration stored that it may see (its own provisional stores never
// count); without one, to_backend is the reference by itself, and any other
// row and a checked configuration embed one block both may see and must
// agree.
func (s *Scheduler) checkMigrationRow(ctx context.Context, router *dream.Router, mig *embedmigration.Migration,
	rows []backends.Backend, b backends.Backend, model string, own []string, toBackend string) (rowSpaceVerdict, string) {
	if verdict, detail, ok := s.checkMigrationRowOnAnchor(ctx, router, mig, b, model, own, toBackend); ok {
		return verdict, detail
	}
	return s.checkMigrationRowBeside(ctx, router, mig, rows, b, model, toBackend)
}

// checkMigrationRowOnAnchor is the check against a block another
// configuration stored that b may see, and to_backend's verdict as the
// reference while there is none; ok is false for another row without such a
// block — its check is the one beside a checked row.
func (s *Scheduler) checkMigrationRowOnAnchor(ctx context.Context, router *dream.Router, mig *embedmigration.Migration,
	b backends.Backend, model string, own []string, toBackend string) (rowSpaceVerdict, string, bool) {
	a, err := embedmigration.FindAnchor(ctx, s.pool, mig.ToModel, true, &b, router.FloorSens, own)
	if err != nil {
		return rowSpaceUnmade, "anchor: " + err.Error(), true
	}
	if a != nil {
		vec, err := s.embedOn(ctx, router, b, a.BlockID, a.Scope, a.Required, a.Text)
		if err != nil {
			return rowSpaceUnmade, "embed: " + err.Error(), true
		}
		if cos := embedmigration.SpaceCosine(a, vec); !embedmigration.SameSpace(cos) {
			return rowSpaceOther, fmt.Sprintf("model guard: backend %s embeds block %s under %q at cosine %.5f against the vector this migration stored for it from another configuration "+
				"(from %.3f on is one space): one of the two answers in another space — check this row and the row that stored the block, fix or disarm the wrong one and resume; "+
				"if the wrong one stored vectors, abort the migration, purge and create it again",
				b.Name, a.BlockID, model, cos, backends.EmbedEquivalenceThreshold), true
		}
		return rowSpaceSame, "block " + a.BlockID, true
	}
	if b.Name == toBackend {
		return rowSpaceSame, "to_backend, the reference: no block it may see was stored by another configuration", true
	}
	return rowSpaceUnmade, "", false
}

// checkMigrationRowBeside is the check of a row no stored block of another
// configuration is admitted to: it and a checked configuration embed the
// oldest live block both may see, and the two vectors must agree. A row of
// the instance that is not checked yet — after a restart the record is
// empty, and to_backend, which stored everything before it, serves nothing
// a restricted row cannot (review of #644) — is checked on its anchor first
// and, passing, serves as the checked one. A reference whose embed of the
// shared block fails on the wire, or whose own check cannot be made, leaves
// the check to the next one; the check is unmade, with the last such
// failure, only when none completes it.
func (s *Scheduler) checkMigrationRowBeside(ctx context.Context, router *dream.Router, mig *embedmigration.Migration,
	rows []backends.Backend, b backends.Backend, model, toBackend string) (rowSpaceVerdict, string) {
	c := &s.migRows
	self := migrationRowKey(&b, model)
	wireErr := ""
	for i := range rows {
		q := rows[i]
		qModel := q.ModelFor(embedmigration.ModelMapKeyEmbedNext).Model
		qKey := migrationRowKey(&q, qModel)
		if qKey == self {
			continue
		}
		c.mu.Lock()
		qr := c.rows[qKey]
		checked := qr != nil && qr.checked
		var qOwn []string
		if qr != nil {
			qOwn = append(qOwn, qr.own...)
		}
		c.mu.Unlock()
		if !checked {
			verdict, detail, ok := s.checkMigrationRowOnAnchor(ctx, router, mig, q, qModel, qOwn, toBackend)
			if verdict == rowSpaceOther {
				return verdict, detail
			}
			if !ok || verdict != rowSpaceSame {
				if ok && detail != "" {
					wireErr = q.Name + ": " + detail
				}
				continue
			}
			c.mu.Lock()
			qr = c.row(&q, qModel)
			qr.checked, qr.wanted, qr.own, qr.misses = true, false, nil, 0
			c.mu.Unlock()
			slog.Info("scheduler: embed migration row checked against the stored vectors", "migration_id", mig.ID, "backend", q.Name, "detail", detail)
		}
		blk, err := embedmigration.FindSharedBlock(ctx, s.pool, &b, &q, router.FloorSens)
		if err != nil {
			return rowSpaceUnmade, "shared block: " + err.Error()
		}
		if blk == nil {
			continue
		}
		// The reference first: one that fails on the wire leaves the check to
		// the next checked row (issue #650), the row under check is asked
		// only beside a reference that answered.
		vq, err := s.embedOn(ctx, router, q, blk.BlockID, blk.Scope, blk.Required, blk.Text)
		if err != nil {
			wireErr = "embed on " + q.Name + ": " + err.Error()
			continue
		}
		vb, err := s.embedOn(ctx, router, b, blk.BlockID, blk.Scope, blk.Required, blk.Text)
		if err != nil {
			return rowSpaceUnmade, "embed: " + err.Error()
		}
		if cos := embedmigration.SpaceCosine(&embedmigration.Anchor{Vec: vq}, vb); !embedmigration.SameSpace(cos) {
			return rowSpaceOther, fmt.Sprintf("model guard: backend %s and the checked backend %s embed block %s under the new model at cosine %.5f (from %.3f on is one space): "+
				"they answer in two spaces — check both rows, fix or disarm the wrong one and resume; if the wrong one stored vectors, abort the migration, purge and create it again",
				b.Name, q.Name, blk.BlockID, cos, backends.EmbedEquivalenceThreshold)
		}
		return rowSpaceSame, "beside " + q.Name + " on block " + blk.BlockID
	}
	if wireErr != "" {
		return rowSpaceUnmade, wireErr
	}
	return rowSpaceUnmade, "no block it may see was stored by another configuration, and no checked row may see a block it may see"
}

// embedOn embeds text on b alone, as the arm embeds a block (the embed_next
// key, the document prefix of the model the row resolves for it, no query
// cache), under the router's background admission — no transaction is open.
// text is block blockID's of scope: the call archive's row names both (#680
// layer 3).
func (s *Scheduler) embedOn(ctx context.Context, router *dream.Router, b backends.Backend, blockID, scope string, required backends.Sensitivity, text string) ([]float32, error) {
	adm := router.EmbedAdmit()
	callCtx, callID := callarchive.WithSite(ctx, "embed-migrate", documentEmbedSite(required, []string{text}, []string{blockID}, []string{scope}))
	vec, served, attempts, wired, err := embedcache.EmbedChain(callCtx, nil, []backends.Backend{b},
		embedmigration.ModelMapKeyEmbedNext, text, embed.PrefixDocument, embedcache.ReportFunc(router.Report), adm)
	if wired {
		llm.LogEmbedWire(s.pool, "embed-migrate", embedmigration.ModelMapKeyEmbedNext, required, served, attempts,
			[]string{blockID}, err, "", adm.Class, callID)
	}
	return vec, err
}

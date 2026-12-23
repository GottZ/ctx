package events

import (
	"context"
	"errors"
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

// The arm's side of the space check (embedmigration/reference.go and
// anchor.go; harrier wave 1c, review finding M3 (c), issue #650 point 1).
// Every row that can supply the migration's vectors stores a vector only in a
// configuration (row, base_url, protocol, model, key reference, context size)
// this instance has checked: it embeds the text of the migration's space
// reference as the arm embeds a block and must land on the reference — the
// vector to_backend gave at the create, in the migration's row and the same
// for every instance —, and, where the migration stored a block it may see, it
// must land on that block's vector too. to_backend is no exception: an
// instance may have loaded it at another address than the create.
//
// A configuration is checked in the first cycle that sees it. A check that
// could not be made is made again once the configuration has served a block,
// which waits meanwhile; one that fails pauses the migration, and so does one
// that cannot be made for migrationRowMisses cycles, with the reason, instead
// of holding the arm without a word. A migration whose vectors are not all
// known to be held to its reference (embedmigration.ReadReference) is paused
// before anything is stored. The confirm asks the same of the row and checks
// every row that supplies vectors once more, against the stored vectors and
// against to_backend (handler endpointProbes).

// migrationRowMisses is how many cycles a due check may stay unmade (an embed
// that fails) before the migration pauses: 20 cycles of embedMigrateInterval
// are five minutes — longer than a row's cooldowns, short enough that a hold
// does not go unnoticed.
const migrationRowMisses = 20

// migrationRowChecks is the record of the checks, per process and migration.
// It needs no more than that: a process that starts again checks again, and
// nothing was stored in between that a check would have to look for.
type migrationRowChecks struct {
	mu    sync.Mutex
	migID string
	rows  map[string]*migrationRowCheck
}

// migrationRowCheck is one configuration's state.
type migrationRowCheck struct {
	checked bool
	wanted  bool // served a block before its check
	misses  int  // cycles its check was wanted and not made
}

// migrationRowKey is a configuration: the row by id with what decides which
// model answers it and how.
func migrationRowKey(b *backends.Backend, model string) string {
	return b.ID + "\x00" + b.Host + "\x00" + string(b.Protocol) + "\x00" + model + "\x00" + b.APIKeyRef + "\x00" + strconv.Itoa(b.NumCtx)
}

// forMigration resets the record for another migration. Caller holds mu.
func (c *migrationRowChecks) forMigration(id string) {
	if c.migID != id {
		c.migID, c.rows = id, map[string]*migrationRowCheck{}
	}
}

// accepts reports whether the arm may store a vector served by b under
// model: a checked configuration may; another one is wanted for the next
// cycle's check, and the block waits.
func (c *migrationRowChecks) accepts(migID string, b *backends.Backend, model string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forMigration(migID)
	k := migrationRowKey(b, model)
	r := c.rows[k]
	if r == nil {
		r = &migrationRowCheck{}
		c.rows[k] = r
	}
	r.wanted = !r.checked
	return r.checked
}

// due reports whether b under model is to be checked in this cycle: the first
// one that sees it, and every one after it has served a block unchecked.
func (c *migrationRowChecks) due(migID string, b *backends.Backend, model string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forMigration(migID)
	k := migrationRowKey(b, model)
	r := c.rows[k]
	if r == nil {
		c.rows[k] = &migrationRowCheck{}
		return true
	}
	return r.wanted
}

// made records the outcome of a check of b under model that found no other
// space, and returns the cycles in a row it was wanted and not made.
func (c *migrationRowChecks) made(b *backends.Backend, model string, verdict rowSpaceVerdict) (misses int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.rows[migrationRowKey(b, model)]
	switch {
	case verdict == rowSpaceSame:
		*r = migrationRowCheck{checked: true}
	case r.wanted:
		r.misses++
	}
	return r.misses
}

// forgetUnchecked drops what is not checked, called with a pause: after a
// resume those configurations are checked at once and have their full time
// again (review of harrier wave 1c: the counts stayed, and a resume paused
// again at once).
func (c *migrationRowChecks) forgetUnchecked() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, r := range c.rows {
		if !r.checked {
			delete(c.rows, k)
		}
	}
}

// storeMigrated stores the vector served by b under model for blockID in the
// pick's transaction — when the configuration may store (accepts); otherwise
// errPickReleased, and the block waits for the next cycle.
func (s *Scheduler) storeMigrated(ctx context.Context, tx pgx.Tx, mig *embedmigration.Migration, blockID string, b *backends.Backend, model string, vec []float32) error {
	if !s.migRows.accepts(mig.ID, b, model) {
		slog.Info("scheduler: embed migration block waits — its row is checked against the migration's space first",
			"block_id", blockID, "backend", b.Name)
		return errPickReleased
	}
	if err := store.StoreEmbeddingNext(ctx, tx, blockID, model, vec); err != nil {
		return fmt.Errorf("embed-migrate: store: %w", err)
	}
	return nil
}

// rowSpaceVerdict is the outcome of one configuration's check.
type rowSpaceVerdict int

const (
	rowSpaceUnmade rowSpaceVerdict = iota // no comparison could be made this cycle
	rowSpaceSame
	rowSpaceOther
)

// migrationReferenceWayOut ends the pause and the confirm's refusal of a
// migration whose vectors are not all known to be held to its reference (err).
// The release that stored vectors beside one is no way out: it would confirm
// them without a look.
func migrationReferenceWayOut(err error) string {
	if errors.Is(err, embedmigration.ErrVectorsBesideReference) {
		return " — stop that ctxd, then abort the migration, purge and create it again (docs/operations.md, \"Migration 211\")"
	}
	return " — finish it on the release that created it (docs/operations.md, \"Migration 211\"), or abort it, purge and create it again"
}

// checkMigrationRows runs once per cycle, before the batch: it reads the
// migration's reference and checks the configurations that are due. A failed
// check, one unmade for migrationRowMisses cycles, or a migration whose
// vectors were not all held to a reference returns the pause message. A
// reference that cannot be read leaves the cycle to the configurations checked
// before it.
func (s *Scheduler) checkMigrationRows(ctx context.Context, router *dream.Router, mig *embedmigration.Migration) (string, bool) {
	c := &s.migRows
	ref, err := embedmigration.ReadReference(ctx, s.pool, mig.ID)
	switch {
	case errors.Is(err, embedmigration.ErrNoReference), errors.Is(err, embedmigration.ErrVectorsBesideReference):
		return "model guard: " + err.Error() + migrationReferenceWayOut(err), false
	case err != nil:
		slog.Warn("scheduler: embed migration row check not made — no row is checked this cycle", "migration_id", mig.ID, "error", err)
		return "", true
	}
	// The rows of the arm's chain at the weakest sensitivity, the broadest one:
	// a row an active disable-profile takes out gets no request of the check
	// either.
	chain, _, err := router.EmbedChain(backends.SensPublic)
	if err != nil {
		return "", true // no row to store from
	}
	rows := embedmigration.MigrationVectorRows(chain, mig.ToModel)
	for i := range rows {
		b := &rows[i]
		model := b.ModelFor(embedmigration.ModelMapKeyEmbedNext).Model
		if !c.due(mig.ID, b, model) {
			continue
		}
		verdict, detail := s.checkMigrationRow(ctx, router, mig, ref, b, model)
		if verdict == rowSpaceOther {
			c.forgetUnchecked()
			return detail, false
		}
		misses := c.made(b, model, verdict)
		switch {
		case verdict == rowSpaceSame:
			slog.Info("scheduler: embed migration row checked against the migration's space", "migration_id", mig.ID, "backend", b.Name, "detail", detail)
		case misses >= migrationRowMisses:
			c.forgetUnchecked()
			return fmt.Sprintf("model guard: backend %s could not be checked against the migration's space for %d cycles (%s) — "+
				"its blocks wait; fix what fails, or disarm it, then resume", b.Name, misses, detail), false
		default:
			slog.Warn("scheduler: embed migration row check not made — its blocks wait", "migration_id", mig.ID, "backend", b.Name, "detail", detail)
		}
	}
	return "", true
}

// checkMigrationRow checks one configuration: against the migration's
// reference, then against the oldest stored block it may see among the
// oldest blocks — a document of the store's own, longer than the reference's
// text. Without such a block the reference alone decides.
func (s *Scheduler) checkMigrationRow(ctx context.Context, router *dream.Router, mig *embedmigration.Migration,
	ref *embedmigration.Reference, b *backends.Backend, model string) (rowSpaceVerdict, string) {
	vec, err := s.embedOn(ctx, router, *b, nil, nil, backends.SensPublic, ref.Text)
	if err != nil {
		return rowSpaceUnmade, "embed the space reference: " + err.Error()
	}
	if cos := ref.Cosine(vec); !embedmigration.SameSpace(cos) {
		return rowSpaceOther, fmt.Sprintf("model guard: backend %s answers %q in another space than the migration's: cosine %.5f against the space reference its to_backend gave at the create "+
			"(from %.3f on is one space) — fix or disarm the row and resume; if to_backend itself has changed since the create, abort the migration, purge and create it again",
			b.Name, model, cos, backends.EmbedEquivalenceThreshold)
	}
	a, err := embedmigration.FindAnchor(ctx, s.pool, mig.ToModel, false, b, router.FloorSens)
	if err != nil {
		return rowSpaceUnmade, "stored block: " + err.Error()
	}
	if a == nil {
		return rowSpaceSame, "the space reference"
	}
	if vec, err = s.embedOn(ctx, router, *b, []string{a.BlockID}, []string{a.Scope}, a.Required, a.Text); err != nil {
		return rowSpaceUnmade, "embed: " + err.Error()
	}
	if cos := embedmigration.SpaceCosine(a, vec); !embedmigration.SameSpace(cos) {
		return rowSpaceOther, fmt.Sprintf("model guard: backend %s embeds block %s under %q at cosine %.5f against the vector this migration stored for it "+
			"(from %.3f on is one space): one of the two answers in another space — check this row and the row that stored the block, fix or disarm the wrong one and resume; "+
			"if the wrong one stored vectors, abort the migration, purge and create it again",
			b.Name, a.BlockID, model, cos, backends.EmbedEquivalenceThreshold)
	}
	return rowSpaceSame, "the space reference and block " + a.BlockID
}

// embedOn embeds text on b alone, as the arm embeds a block (the embed_next
// key, the document prefix of the model the row resolves for it, no query
// cache), under the router's background admission — no transaction is open.
// blockIDs and scopes name the block the text is of: the call archive's row
// carries both (#680 layer 3); nil for the text of a space reference.
func (s *Scheduler) embedOn(ctx context.Context, router *dream.Router, b backends.Backend, blockIDs, scopes []string, required backends.Sensitivity, text string) ([]float32, error) {
	adm := router.EmbedAdmit()
	callCtx, callID := callarchive.WithSite(ctx, "embed-migrate", documentEmbedSite(required, []string{text}, blockIDs, scopes))
	vec, served, attempts, wired, err := embedcache.EmbedChain(callCtx, nil, []backends.Backend{b},
		embedmigration.ModelMapKeyEmbedNext, text, embed.PrefixDocument, embedcache.ReportFunc(router.Report), adm)
	if wired {
		llm.LogEmbedWire(s.pool, "embed-migrate", embedmigration.ModelMapKeyEmbedNext, required, served, attempts,
			blockIDs, err, "", adm.Class, callID)
	}
	return vec, err
}

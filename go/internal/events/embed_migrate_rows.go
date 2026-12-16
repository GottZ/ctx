package events

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/GottZ/ctx/internal/backends"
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
// vectors — several at once when rows of equal priority share the load —
// stores a vector only in a configuration (row, base_url, protocol, model)
// this instance has checked against a vector the migration already stored:
// a row added during the run, or one whose address changed, waits until its
// own check passed; one that fails it pauses the migration. Before the
// migration stored any vector there is nothing to check against: the rows
// that store then are admitted provisionally and checked once one is stored
// — the first stored vector becomes the anchor, and two rows that started in
// two spaces (two instances, two chain heads) meet at that check. The
// confirm checks every row that supplies vectors against the stored ones
// again, beside the endpoint probe (handler endpointProbes).

// migrationRowChecks is that record, per process and migration.
type migrationRowChecks struct {
	mu    sync.Mutex
	migID string
	rows  map[string]*migrationRowCheck
	// anchors: this instance has seen that the migration stored a vector
	// (its count, one of its own stores, or an anchor in the window).
	anchors bool
}

// migrationRowCheck is one configuration's state.
type migrationRowCheck struct {
	checked bool // passed the check against a stored vector
	wanted  bool // served a block before its check: checked at the next cycle
	// firstStored is the first block this configuration stored while it was
	// admitted provisionally — its own vector, which it need not be
	// embedded against again.
	firstStored string
}

// migrationRowKey is a configuration: the row by id with what decides which
// model answers it.
func migrationRowKey(b *backends.Backend, model string) string {
	return b.ID + "\x00" + b.Host + "\x00" + string(b.Protocol) + "\x00" + model
}

// forMigration resets the record for another migration. Caller holds mu.
func (c *migrationRowChecks) forMigration(id string) {
	if c.migID != id {
		c.migID, c.rows, c.anchors = id, map[string]*migrationRowCheck{}, false
	}
}

// accepts reports whether the arm may store a vector served by b under
// model: a checked configuration may, and any while the migration has no
// stored vector (provisionally — it is checked once one is); otherwise the
// configuration is wanted for the next cycle's check and the block waits.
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
	if r.checked || !c.anchors {
		return true
	}
	r.wanted = true
	return false
}

// stored records a vector the arm stored for blockID, served by b under
// model.
func (c *migrationRowChecks) stored(migID string, b *backends.Backend, model, blockID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forMigration(migID)
	k := migrationRowKey(b, model)
	r := c.rows[k]
	if r == nil {
		r = &migrationRowCheck{}
		c.rows[k] = r
	}
	if !r.checked && r.firstStored == "" {
		r.firstStored = blockID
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

// checkMigrationRows runs once per cycle, before the batch: it learns
// whether the migration has stored a vector, and checks the configurations
// that are due — the ones that stored provisionally, and the ones that
// served a block before their check — against the oldest stored vector
// their trust admits. A failed check returns the pause message. When the
// stored vectors are gone again (content changes null embedding_next), the
// rows are admitted provisionally as at the start.
func (s *Scheduler) checkMigrationRows(ctx context.Context, router *dream.Router, mig *embedmigration.Migration) (string, bool) {
	c := &s.migRows
	c.mu.Lock()
	c.forMigration(mig.ID)
	anchors := c.anchors
	c.mu.Unlock()
	if !anchors {
		var migrated int64
		if err := s.pool.QueryRow(ctx, `SELECT migrated_count FROM context_embed_migrations WHERE id = $1::uuid`, mig.ID).Scan(&migrated); err != nil {
			slog.Warn("scheduler: embed migration row check: read the migration", "migration_id", mig.ID, "error", err)
			return "", true
		}
		exist, err := embedmigration.AnchorsExist(ctx, s.pool, mig.ToModel, migrated > 0)
		if err != nil {
			slog.Warn("scheduler: embed migration row check: anchors", "migration_id", mig.ID, "error", err)
			return "", true
		}
		if !exist {
			return "", true // nothing stored yet: rows are admitted provisionally
		}
		c.mu.Lock()
		c.anchors = true
		c.mu.Unlock()
	}

	for _, b := range embedmigration.MigrationVectorRows(router.Pool.Snapshot(), mig.ToModel) {
		model := b.ModelFor(embedmigration.ModelMapKeyEmbedNext).Model
		k := migrationRowKey(&b, model)
		c.mu.Lock()
		r := c.rows[k]
		due := r != nil && !r.checked && (r.wanted || r.firstStored != "")
		first := ""
		if r != nil {
			first = r.firstStored
		}
		c.mu.Unlock()
		if !due {
			continue
		}
		a, err := embedmigration.FindAnchor(ctx, s.pool, mig.ToModel, true, &b, router.FloorSens)
		if err != nil {
			slog.Warn("scheduler: embed migration row check: anchor", "migration_id", mig.ID, "backend", b.Name, "error", err)
			return "", true
		}
		if a == nil {
			if exist, err := embedmigration.AnchorsExist(ctx, s.pool, mig.ToModel, true); err == nil && !exist {
				c.mu.Lock()
				c.anchors = false
				c.mu.Unlock()
				return "", true
			}
			slog.Warn("scheduler: embed migration row check: no stored vector of a block the row may see — its blocks wait",
				"migration_id", mig.ID, "backend", b.Name)
			continue
		}
		if a.BlockID != first {
			vec, err := s.embedAnchorOn(ctx, router, b, a)
			if err != nil {
				slog.Warn("scheduler: embed migration row check: embed", "migration_id", mig.ID, "backend", b.Name, "error", err)
				continue
			}
			if cos := embedmigration.SpaceCosine(a, vec); !embedmigration.SameSpace(cos) {
				return fmt.Sprintf("model guard: backend %s embeds block %s under %q at cosine %.5f against the vector this migration stored for it "+
					"(from %.3f on is one space): it answers in another space than the vectors already stored — fix or disarm the row and resume; "+
					"if it stored vectors before this check (it was admitted before the first vector was stored), abort the migration, purge and create it again",
					b.Name, a.BlockID, model, cos, backends.EmbedEquivalenceThreshold), false
			}
		}
		c.mu.Lock()
		r.checked, r.wanted = true, false
		c.mu.Unlock()
		slog.Info("scheduler: embed migration row checked against the stored vectors", "migration_id", mig.ID, "backend", b.Name, "block_id", a.BlockID)
	}
	return "", true
}

// embedAnchorOn embeds the anchor's text on b alone, as the arm embeds a
// block (the embed_next key, the document prefix of the model the row
// resolves for it, no query cache), under the router's background admission
// — no transaction is open.
func (s *Scheduler) embedAnchorOn(ctx context.Context, router *dream.Router, b backends.Backend, a *embedmigration.Anchor) ([]float32, error) {
	adm := router.EmbedAdmit()
	vec, served, attempts, wired, err := embedcache.EmbedChain(ctx, nil, []backends.Backend{b},
		embedmigration.ModelMapKeyEmbedNext, a.Text, embed.PrefixDocument, embedcache.ReportFunc(router.Report), adm)
	if wired {
		llm.LogEmbedWire(s.pool, "embed-migrate", embedmigration.ModelMapKeyEmbedNext, a.Required, served, attempts,
			[]string{a.BlockID}, err, "", adm.Class)
	}
	return vec, err
}

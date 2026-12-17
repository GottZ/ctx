// The model space of the serving vector column (harrier W1d). Since a re-embed
// migration exists, context_blocks.embedding holds the vectors of one model:
// from_model until the confirm's swap, to_model after it, from_model again
// after a rollback (embedmigration.ServingModel). A vector write chooses its
// model earlier — from the pool snapshot of its instance, before the embed
// call — and a swap can commit in between: on the same instance during the
// call, on another one before its NOTIFY reload. The vector of the model of
// before then landed in the swapped column after the one-shot sweep of the
// swapping instance had run: same length, no error, a wrong neighbour for
// good. Every write of the column checks the model in its own transaction.
package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// ErrServingSpaceMoved refuses a vector whose model is not the one the
// serving vector column holds — the swap of a confirm or a rollback committed
// after the caller chose its backend. Nothing is written; the block is not at
// fault (no memo). The caller's pool snapshot is older than the swap: it
// reloads it, and the next attempt embeds with the model the rows name now.
var ErrServingSpaceMoved = errors.New("store: store embedding: the serving vector column holds another model's space than the vector's")

// EmbeddingSource is the model a vector was made with, as the backend row
// that answered names it in the snapshot the caller chose it from — never as
// the row reads in the database now: the swap rewrites the rows' model_map in
// its transaction, and a vector embedded before it stays the model of before.
// Its fields are unexported, so a caller outside this package gets one only
// from a row (EmbeddingSourceOf) and cannot name a proof or a tenant by hand;
// the zero value has no model and is refused before any statement.
type EmbeddingSource struct {
	// model is the model the row's role resolved to; the vector is stored
	// under it (embed_model).
	model string
	// provenAs is the model the row's equivalence proof measured model
	// against (ref_model) — only when the proof is verified and names model
	// itself (backends.Backend.EquivalenceProvenAs). An alias of the serving
	// model (the same weights under another name, e.g. a provider's own
	// model string) writes into the column under it.
	provenAs string
	// tenant marks a tenant's row (scope other than _global,
	// backends.Backend.EgressGuarded). Such a row is not checked: the swap
	// does not rewrite it (its model is the same before and after), and a
	// confirm with tenant rows on another model needs the operator's
	// statement that their tenants' blocks keep that model
	// (events.WithTenantEmbedRowsConfirmed); a check would take every
	// confirmed tenant's backfill away. The backend write leaves them out
	// alike (handler embedSpaceRefusals).
	tenant bool
}

// EmbeddingSourceOf is the source of a vector the row b answered for role.
func EmbeddingSourceOf(b *backends.Backend, role string) EmbeddingSource {
	src := EmbeddingSource{model: b.ModelFor(role).Model, tenant: b.EgressGuarded()}
	src.provenAs, _ = b.EquivalenceProvenAs(src.model)
	return src
}

// storeEmbeddingSet is the SET list of a vector write: the vector, the model
// that produced it, and the end of a stale window (issue #198, part B: the
// vector now stands for the block's current text). Only writeServingVectors
// uses it (TestServingVectorWritesCensus).
const storeEmbeddingSet = `embedding = $2, embed_model = $3, embedding_stale = false`

// servingVector is one vector of a write. text, when set, binds the write to
// the title and content the vector was made from (StoreEmbeddingIfUnchanged).
type servingVector struct {
	blockID string
	vec     []float32
	text    *blockText
}

type blockText struct{ title, content string }

// writeServingVectors is the one way a vector reaches context_blocks.embedding
// (TestServingVectorWritesCensus): it checks src against the column's model
// (checkServingSpace) and writes vs, all in one transaction — q's when q is a
// pgx.Tx, else one it opens. The check runs once for all of vs, so a write of
// many vectors from one answering row pays it once. stored[i] reports whether
// vs[i] landed (a text-bound write whose block changed meanwhile did not).
func writeServingVectors(ctx context.Context, q pgxdb.Execer, src EmbeddingSource, vs []servingVector) (stored []bool, err error) {
	stored = make([]bool, len(vs))
	err = inWriteTx(ctx, q, func(tx pgx.Tx) error {
		if err := checkServingSpace(ctx, tx, src); err != nil {
			return err
		}
		for i, v := range vs {
			sql, args := `UPDATE context_blocks SET `+storeEmbeddingSet+` WHERE id = $1`, []any{v.blockID, pgvec.NewVector(v.vec), src.model}
			if v.text != nil {
				sql += ` AND title = $4 AND content = $5`
				args = append(args, v.text.title, v.text.content)
			}
			tag, err := tx.Exec(ctx, sql, args...)
			if err != nil {
				return fmt.Errorf("store: store embedding: %w", err)
			}
			stored[i] = tag.RowsAffected() == 1
		}
		return nil
	})
	if err != nil {
		return make([]bool, len(vs)), err
	}
	return stored, nil
}

// inWriteTx runs fn in q when q is a transaction, else in one it opens on q
// (pgxdb.Write: READ COMMITTED). LOCK TABLE needs a transaction block.
func inWriteTx(ctx context.Context, q pgxdb.Execer, fn func(pgx.Tx) error) error {
	if tx, ok := q.(pgx.Tx); ok {
		return fn(tx)
	}
	b, ok := q.(pgxdb.Beginner)
	if !ok {
		return fmt.Errorf("store: store embedding: %T neither is a transaction nor opens one — the serving space check runs in the write's transaction", q)
	}
	return pgxdb.Write(ctx, b, pgxdb.At("store: store embedding"), fn)
}

// servingSpaceLockSQL takes the lock the UPDATE of the vector takes anyway,
// before the read of the column's model. The swap of a confirm and of a
// rollback renames the columns under ACCESS EXCLUSIVE on context_blocks and
// moves what ServingModel reads in the same transaction. A swap that holds
// its lock makes this statement wait for its commit, and the read after it —
// a statement of its own, so a snapshot of its own under READ COMMITTED —
// sees the swap. A swap that comes later waits for this transaction: the
// vector lands in the column of before and moves with it. The read of
// transaction_isolation in the same round trip fails a transaction whose one
// snapshot could predate the swap.
const servingSpaceLockSQL = `LOCK TABLE context_blocks IN ROW EXCLUSIVE MODE`

// checkServingSpace refuses src unless the serving column holds its model:
// src's model or the model its equivalence proof names is the one
// embedmigration.ServingModel reads, under servingSpaceLockSQL. Without a
// migration (ServingModel not known) and for a tenant's row nothing is
// refused — what the column holds then is whatever the embed rows name, as
// before W1d — with one exception that no writer of this tree meets (both
// open READ COMMITTED): a transaction with one snapshot for its whole length
// (REPEATABLE READ, SERIALIZABLE) is refused before the read, migration or
// not, since that snapshot could predate a swap or the first migration that
// committed since (review of W1d, F3 against N2).
func checkServingSpace(ctx context.Context, tx pgx.Tx, src EmbeddingSource) error {
	if src.tenant {
		return nil
	}
	batch := &pgx.Batch{}
	batch.Queue(servingSpaceLockSQL)
	batch.Queue(`SELECT current_setting('transaction_isolation')`)
	br := tx.SendBatch(ctx, batch)
	var iso string
	_, err := br.Exec()
	if err == nil {
		err = br.QueryRow().Scan(&iso)
	}
	if cerr := br.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("store: store embedding: lock context_blocks: %w", err)
	}
	if iso != "read committed" && iso != "read uncommitted" {
		return fmt.Errorf("store: store embedding: the serving space check needs a READ COMMITTED transaction, this one is %s — its snapshot could predate a swap, or the first migration, that committed since", iso)
	}
	serving, known, err := embedmigration.ServingModel(ctx, tx)
	if err != nil {
		return fmt.Errorf("store: store embedding: %w", err)
	}
	if !known || src.model == serving || src.provenAs == serving {
		return nil
	}
	if src.provenAs != "" {
		return fmt.Errorf("%w (vector of %q, proven equivalent to %q; the column holds %q)", ErrServingSpaceMoved, src.model, src.provenAs, serving)
	}
	return fmt.Errorf("%w (vector of %q; the column holds %q)", ErrServingSpaceMoved, src.model, serving)
}

package embedmigration

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Naming the serving model of a store that holds no vector (issue #669).
//
// The serving pointer moves with the vectors: the swap of a confirm or a
// rollback writes it (SwitchServing). Before the first confirm an
// installation has none, and every decision on an absolute cosine resolves
// with the values ctx ships, measured on qwen3-embedding-8b — also on an
// installation that embeds with another model from the start. NameServing
// names the model while the store holds no vector at all: the serving column
// holds no space yet, so naming it moves no vector and binds nothing that
// was in effect for one (events.bindFirstSwitch binds the values of before to
// the model whose vectors the column held; with no vector there is none).
// From the commit on the model's calibration decides, a backend write and a
// vector write are held to the model (ServingModel), and a store that holds
// vectors is refused: its pointer moves only with a swap.
//
// The caller holds, before it calls NameServing in its transaction, the
// embed arms' rounds (events.HoldEmbedArmRounds: no round of the migration
// arm, the backfill arm or the dream loop's backfill is in flight or starts
// until the commit, and a swap of a confirm, a rollback or a cleanup waits,
// or is waited for, there) and context_backends in SHARE ROW EXCLUSIVE mode
// (the lock of the swap, of a migration's create and of the register's
// writes; it conflicts with every backend write, whose embed space check
// then reads the pointer this names). NameServing takes the rest itself.

// Refusals of NameServing, each surfaced verbatim (400; an unregistered model
// is ErrServingModelNotRegistered, 404).
var (
	// ErrNameServingNotCalibrated refuses a model without a calibration that
	// reads: as the serving model it would decide nothing (the guard's blocks
	// wait), and a confirm onto it is refused for the same reason
	// (events.ErrConfirmModelNotCalibrated).
	ErrNameServingNotCalibrated = errors.New("embedmigration: serving: the model has no calibration that reads — as the serving model it would decide nothing; " +
		"write its measured values first (ctx admin embed-migration calibrate <model> --file <calibration.json>; docs/operations.md, migration 202), then name it")
	// ErrNameServingOtherNamed refuses while the register names another
	// model: the pointer stands for the vectors of that model's space and
	// moves only with them.
	ErrNameServingOtherNamed = errors.New("embedmigration: serving: the register names another model the serving one — the serving model moves only with the vectors, by the confirm or the rollback of a re-embed migration")
	// ErrNameServingMigrationActive refuses while a re-embed migration is
	// active: its confirm names the serving model, and the values in effect
	// until then are bound to its from_model by that first swap.
	ErrNameServingMigrationActive = errors.New("embedmigration: serving: a re-embed migration is active — its confirm names the serving model")
	// ErrNameServingMigrationNames refuses another model than the one the
	// newest migration row names for the column (ServingModel without a
	// pointer): backend and vector writes are held to that model today.
	ErrNameServingMigrationNames = errors.New("embedmigration: serving: the newest re-embed migration names another model as the one the vector column holds — " +
		"backend and vector writes are held to it; the serving model moves by the confirm or the rollback of a re-embed migration")
	// ErrNameServingVectorsStored refuses while any vector is stored: the
	// column then holds a space, and the values of before were in effect for
	// it. Such a store keeps them until a confirm names its model.
	ErrNameServingVectorsStored = errors.New("embedmigration: serving: vectors are stored — a model is named the serving one this way only while the store holds no vector; " +
		"a store with vectors keeps the values of before until the first confirm of a re-embed migration names the serving model (docs/operations.md, migration 202)")
)

// NamedServing is what NameServing did, or what CheckNameServing found.
type NamedServing struct {
	// Model is the serving model.
	Model string
	// Changed is false when the register named Model already: nothing was
	// (or would be) written.
	Changed bool
	// Calibration is Model's calibration; nil only when the register named
	// it already without one that reads (Unreadable says why, when one is
	// stored).
	Calibration *Calibration
	Unreadable  error
}

// CheckNameServing runs NameServing's checks on q without its locks and
// without writing: the caller's early answer before its wire calls, and the
// whole answer for a model that serves already (Changed false: nothing to
// probe, to lock or to write). Its verdict holds until something writes;
// NameServing checks again under its locks.
func CheckNameServing(ctx context.Context, q Querier, model string) (*NamedServing, error) {
	return nameServingChecks(ctx, q, model, false)
}

// NameServing names model the serving one in tx when the store holds no
// vector (see the head of this file for the locks the caller holds first).
// It refuses, before it writes and in this order: a model the register does
// not hold (ErrServingModelNotRegistered); a register that names another
// model (ErrNameServingOtherNamed; one that names model already answers
// Changed false and writes nothing); a model without a calibration that
// reads (ErrNameServingNotCalibrated); an active migration
// (ErrNameServingMigrationActive); a newest migration row that names another
// model for the column (ErrNameServingMigrationNames); a stored vector or
// centroid (ErrNameServingVectorsStored, naming where and of which model).
// underLock, when set, runs after these checks with every lock held and may
// refuse (the caller's check of the embed rows). Then it takes
// context_blocks in ACCESS EXCLUSIVE mode, as a swap's renames do, and
// writes the pointer (SwitchServing); the register's NOTIFY reloads every
// instance's settings on commit.
//
// The vector check holds graph_cluster_centroid and context_blocks in SHARE
// mode from before its read to the commit: every vector write takes ROW
// EXCLUSIVE first (store.writeServingVectors, the migration arm's
// embedding_next write, a centroid build's write), so a write that holds its
// lock is waited for and its vector seen, and a write that comes later waits
// for the commit and then reads the pointer this writes. Readers go on. Cost:
// one scan of context_blocks that stops at the first vector; without one it
// reads the whole heap (about 13 GB at 10 million blocks of today's row
// width) while writes of blocks wait. A store without vectors is a new one,
// or one that never had an embed backend.
//
// The exclusive lock before the write is held only for the write and the
// commit. A guard batch binds itself to the pointer after a lock every read
// of context_blocks takes (ACCESS SHARE, guard.guardBindLockSQL) and keeps
// that binding for the whole batch; SHARE does not wait for it, so a batch
// bound to no model could otherwise pick the first vectors of the named one
// and compare them with the shipped thresholds. The exclusive lock waits for
// such a batch, as a swap does; a batch that starts later binds to the model.
func NameServing(ctx context.Context, tx pgx.Tx, model string, underLock func(pgx.Tx) error) (*NamedServing, error) {
	res, err := nameServingChecks(ctx, tx, model, true)
	if err != nil || !res.Changed {
		return res, err
	}
	if underLock != nil {
		if err := underLock(tx); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE context_blocks IN ACCESS EXCLUSIVE MODE`); err != nil {
		return nil, fmt.Errorf("embedmigration: serving: hold context_blocks for the write: %w", err)
	}
	if err := SwitchServing(ctx, tx, model); err != nil {
		return nil, err
	}
	return res, nil
}

// nameServingChecks is the refusals of NameServing, in its order; locked
// takes its locks (the register row FOR UPDATE, the SHARE locks of the vector
// check) and needs q to be a transaction. A model that serves already is
// Changed false; one that may be named is Changed true.
func nameServingChecks(ctx context.Context, q Querier, model string, locked bool) (*NamedServing, error) {
	rowSQL := `SELECT calibration FROM context_embed_models WHERE model_key = $1`
	if locked {
		rowSQL += ` FOR UPDATE`
	}
	var raw []byte
	err := q.QueryRow(ctx, rowSQL, model).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w (%q)", ErrServingModelNotRegistered, model)
	}
	if err != nil {
		return nil, fmt.Errorf("embedmigration: serving: read the model's row: %w", err)
	}
	cal, calErr := decodeCalibration(model, raw)
	named, err := ReadServingModel(ctx, q)
	if err != nil {
		return nil, err
	}
	switch {
	case named == model:
		res := &NamedServing{Model: model, Calibration: cal}
		if calErr != nil {
			res.Calibration, res.Unreadable = nil, calErr
		}
		return res, nil
	case named != "":
		return nil, fmt.Errorf("%w (%q)", ErrNameServingOtherNamed, named)
	}
	if calErr != nil {
		return nil, fmt.Errorf("%w: %w", ErrNameServingNotCalibrated, calErr)
	}
	if cal == nil {
		return nil, fmt.Errorf("%w (%q)", ErrNameServingNotCalibrated, model)
	}
	if err := noMigrationNamesAnother(ctx, q, model); err != nil {
		return nil, err
	}
	if err := noVectorStored(ctx, q, locked); err != nil {
		return nil, err
	}
	return &NamedServing{Model: model, Changed: true, Calibration: cal}, nil
}

// noMigrationNamesAnother refuses an active migration, and a newest
// migration row that names another model for the column than model
// (ServingModel without a pointer: to_model of a done row, from_model of any
// other). A migration is created under the lock on context_backends the
// caller holds, so none appears before the commit.
func noMigrationNamesAnother(ctx context.Context, q Querier, model string) error {
	var id, status string
	err := q.QueryRow(ctx, `SELECT id::text, status FROM context_embed_migrations
		WHERE status IN ('pending', 'running', 'paused', 'verifying') LIMIT 1`).Scan(&id, &status)
	switch {
	case err == nil:
		return fmt.Errorf("%w (%s, %s)", ErrNameServingMigrationActive, id, status)
	case !errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("embedmigration: serving: read the active migration: %w", err)
	}
	column, known, err := ServingModel(ctx, q)
	if err != nil {
		return err
	}
	if known && column != model {
		return fmt.Errorf("%w (%q)", ErrNameServingMigrationNames, column)
	}
	return nil
}

// noVectorStored refuses while a centroid or a block's vector is stored —
// in the serving column, in embedding_next, or in embedding_old while that
// column exists (between a confirm and its cleanup); every block counts,
// archived or not, of every scope and tenant. locked takes the SHARE locks
// first, the centroids before the blocks as the swap takes them; one scan of
// context_blocks for the three columns.
func noVectorStored(ctx context.Context, q Querier, locked bool) error {
	if locked {
		for _, table := range []string{"graph_cluster_centroid", "context_blocks"} {
			if _, err := q.Exec(ctx, `LOCK TABLE `+table+` IN SHARE MODE`); err != nil {
				return fmt.Errorf("embedmigration: serving: hold the writes of %s: %w", table, err)
			}
		}
	}
	var centroids bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM graph_cluster_centroid)`).Scan(&centroids); err != nil {
		return fmt.Errorf("embedmigration: serving: read the centroids: %w", err)
	}
	if centroids {
		return fmt.Errorf("%w (graph_cluster_centroid holds centroids, means of the vectors of a space)", ErrNameServingVectorsStored)
	}
	var hasOld bool
	if err := q.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'context_blocks'::regclass
		   AND attname = 'embed_model_old' AND attnum > 0 AND NOT attisdropped)`).Scan(&hasOld); err != nil {
		return fmt.Errorf("embedmigration: serving: column probe: %w", err)
	}
	// The column comes back as its place in storedVectorColumns: the name of
	// the serving column as SQL data is what the serving vector census
	// (store.TestServingVectorWritesCensus) refuses.
	column := `CASE WHEN embedding IS NOT NULL THEN 0 ELSE 1 END`
	label := `CASE WHEN embedding IS NOT NULL THEN embed_model ELSE embed_model_next END`
	where := `embedding IS NOT NULL OR embedding_next IS NOT NULL`
	if hasOld {
		column = `CASE WHEN embedding IS NOT NULL THEN 0 WHEN embedding_next IS NOT NULL THEN 1 ELSE 2 END`
		label = `CASE WHEN embedding IS NOT NULL THEN embed_model WHEN embedding_next IS NOT NULL THEN embed_model_next ELSE embed_model_old END`
		where += ` OR embedding_old IS NOT NULL`
	}
	var col int
	var model *string
	err := q.QueryRow(ctx, `SELECT `+column+`, `+label+` FROM context_blocks WHERE `+where+` LIMIT 1`).Scan(&col, &model)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("embedmigration: serving: read the stored vectors: %w", err)
	}
	of := "without a model label"
	if model != nil {
		of = fmt.Sprintf("of %q", *model)
	}
	return fmt.Errorf("%w (%s holds a vector %s)", ErrNameServingVectorsStored, storedVectorColumns[col], of)
}

// storedVectorColumns names the columns noVectorStored reads, in the order
// of its CASE.
var storedVectorColumns = [...]string{
	"the serving column, context_blocks.embedding",
	"context_blocks.embedding_next",
	"context_blocks.embedding_old",
}

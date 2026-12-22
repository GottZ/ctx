package embedmigration

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Naming the serving model of a store (issues #669 and #702).
//
// The serving pointer moves with the vectors: the swap of a confirm or a
// rollback writes it (SwitchServing). Before the first confirm an
// installation has none, and every decision on an absolute cosine resolves
// with the values ctx ships, measured on qwen3-embedding-8b — also on an
// installation that embeds with another model from the start. NameServing
// names the model while the serving column holds no space but the model's:
// while the store holds no vector at all (#669, a new installation), or
// while every vector in the serving column carries the model's label (#702,
// an installation that stored a block before it named its model). Every
// vector write records the model that made it (context_blocks.embed_model,
// written by store.writeServingVectors; the guard compares by it since
// migration 203), so the labels are what the column holds. A vector of
// another model or without a label is a space of another or of unknown
// origin, and stays refused: its pointer moves only with a swap. The one
// exception is what a tenant's embed row wrote into its tenant's scopes with
// the tenant's own model, as it may after the naming too: with the operator's
// statement such vectors stay, and the guard, which compares only the serving
// model's vectors, leaves their blocks waiting (issue #706; a confirm asks for
// the same statement, events.ErrConfirmTenantEmbedRows).
//
// Naming the model moves no vector and binds nothing that was in effect
// before it (events.bindFirstSwitch binds the values of before to the model
// a first swap leaves): a type row's own threshold or a cosine-scale setting
// written while no model was named was written for no model — on a new
// installation the shipped issue row holds the 8B's 0.97 / 0.90 — and does
// not count once the model serves; the caller's answer lists them. From the
// commit on a backend write and a _global row's vector write are held to the
// model (ServingModel), and the guard decides with the model's calibration
// from its next batch (a tenant's embed row writes its tenant's blocks with
// its own model, as after a confirm: store.checkServingSpace).
//
// The caller holds, before it calls NameServing in its transaction, the
// round lock (events.HoldEmbedArmRounds: no round of the migration arm, the
// backfill arm or the dream loop's backfill and no guard batch is in flight
// or starts until the commit, and a swap of a confirm, a rollback or a
// cleanup waits, or is waited for, there), the stamp gate (HoldStamps: a type
// or settings write that stamps its row with the serving model has committed,
// and is in the caller's answer, or reads the pointer this names) and
// context_backends in SHARE ROW EXCLUSIVE mode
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
	// ErrNameServingVectorsOfAnother refuses a serving column that holds a
	// vector of another model or one without a model label, archived blocks
	// and every scope and tenant included: the column then holds another
	// model's space beside or instead of the model's, or a vector whose model
	// nothing records, and the guard would compare it under the model's
	// values. The refusal counts the vectors per label and names the way
	// there is for such a store.
	ErrNameServingVectorsOfAnother = errors.New("embedmigration: serving: the serving column holds vectors of another model or without a model label — " +
		"a store with vectors is named this way only while every vector in it carries the model's label")
	// ErrNameServingMigrationColumns refuses while embedding_next or
	// embedding_old holds a vector, whatever the serving column holds: the
	// columns of a re-embed migration that did not end, or the rollback
	// anchor of a confirmed one before its cleanup.
	ErrNameServingMigrationColumns = errors.New("embedmigration: serving: the columns of a re-embed migration hold vectors — " +
		"a model is named this way only while embedding_next and embedding_old hold none")
	// ErrNameServingTenantVectors refuses vectors of another label that a
	// tenant's own embed row wrote (tenantLabels), without the operator's
	// statement that they may stay. They are the tenant's by right, before the naming and after it (store.checkServingSpace), but
	// the guard stops checking their blocks once the model serves (issue
	// #706). The statement is the one way: a row that moves to the model
	// first leaves its old vectors to no row, and those refuse the naming with
	// the statement too (ErrNameServingVectorsOfAnother, review of #819).
	ErrNameServingTenantVectors = errors.New("embedmigration: serving: tenants' own embed rows wrote vectors of another model into their tenant's scopes — " +
		"once the model serves the guard compares only its vectors, and the tenant's blocks wait unchecked (guard-stats, pending_other_model) until a vector of the model replaces theirs; " +
		"name it with confirm_tenant_embed_rows if they may stay, and have the tenant's row moved to the model only after that — " +
		"the statement covers a vector while an embed row of the tenant writes its label, so a row that has moved leaves vectors that refuse the naming with the statement too")
	// ErrNameServingWritesHeld: a transaction that writes context_blocks or
	// graph_cluster_centroid held its lock past the naming's lock_timeout
	// (55P03); nothing was written. It wraps a LockWaitError, by which the
	// caller names the holder once the transaction has ended
	// (NameLockHolders). A 500, as before.
	ErrNameServingWritesHeld = errors.New("embedmigration: serving: the writes were not free within the lock timeout, nothing was written")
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
	// Vectors is the number of Model's vectors in the serving column that the
	// check found (0: a store without vectors of it), TenantVectors what
	// tenants' own rows wrote there under another model. Read only when
	// Changed.
	Vectors       int64
	TenantVectors []TenantVectors
	// CentroidsCleared is the number of centroids of the cluster arm the
	// naming deleted. 0 in what CheckNameServing found.
	CentroidsCleared int64
}

// TenantVectors counts the vectors of Model, another than the serving one,
// that a tenant's embed row wrote into Scope, a scope of its tenant.
type TenantVectors struct {
	Scope   string `json:"scope"`
	Model   string `json:"model"`
	Vectors int64  `json:"vectors"`
}

// CheckNameServing runs NameServing's checks on q without its locks and
// without writing: the caller's early answer before its wire calls, and the
// whole answer for a model that serves already (Changed false: nothing to
// probe, to lock or to write). Its verdict holds until something writes;
// NameServing checks again under its locks. tenantRows is the operator's
// statement that vectors of tenants' own rows may stay
// (ErrNameServingTenantVectors).
func CheckNameServing(ctx context.Context, q Querier, model string, tenantRows bool) (*NamedServing, error) {
	return nameServingChecks(ctx, q, model, tenantRows, false)
}

// NameServing names model the serving one in tx while the serving column
// holds no space but model's (see the head of this file for the locks the
// caller holds first). It refuses, before it writes and in this order: a
// model the register does not hold (ErrServingModelNotRegistered); a
// register that names another model (ErrNameServingOtherNamed; one that
// names model already answers Changed false and writes nothing); a model
// without a calibration that reads (ErrNameServingNotCalibrated); an active
// migration (ErrNameServingMigrationActive); a newest migration row that
// names another model for the column (ErrNameServingMigrationNames); a
// vector of another model or without a label in the serving column
// (ErrNameServingVectorsOfAnother), one a tenant's own row wrote, without
// tenantRows (ErrNameServingTenantVectors), and a vector in embedding_next or
// embedding_old (ErrNameServingMigrationColumns), each naming what it found;
// a lock of the vector check not free within the caller's lock_timeout is
// ErrNameServingWritesHeld.
// underLock, when set, runs after these checks with every lock held and may
// refuse (the caller's check of the embed rows). Then it empties
// graph_cluster_centroid and writes the pointer (SwitchServing); the
// register's NOTIFY reloads every instance's settings on commit.
//
// The centroids go because nothing records whose vectors one averages (issue
// #706): of a store whose embed rows moved to the model without a migration,
// a centroid built before is a mean of the other model's vectors until its
// partition changes, and of a store whose vectors are gone, of vectors nobody
// can name. A swap empties the table for the same reason
// (events.dropSpaceCentroids); the overview rebuild builds every partition's
// again from the vectors stored then. Their table is held in SHARE ROW
// EXCLUSIVE mode from the start, which keeps out the plain CREATE INDEX of
// the cluster arm as well: the delete then waits for nothing while the
// naming holds the writes of context_blocks.
//
// The vector check holds context_blocks in SHARE mode from before its read to
// the commit: every vector write takes ROW EXCLUSIVE first (store.writeServingVectors before it reads the pointer, a
// tenant row's or an older binary's write with its UPDATE, the migration
// arm's embedding_next write, a centroid build's write), so a write that
// holds its lock is waited for and its vector seen, and a write that comes
// later waits for the commit — a _global row's then reads the pointer this
// writes and is held to the model; a tenant row's is not checked
// (store.checkServingSpace), as after a confirm. Readers go on. Cost: one scan of context_blocks that reads every
// row, while writes of blocks wait — the labels of a store with vectors are
// proven only by reading all of them, and no index carries embed_model
// (docs/operations.md, "A new installation names its serving model", has
// the time measured per million blocks).
//
// A guard batch holds the round lock from its first statement to its commit
// (RoundMayStart), which the caller has waited for: what a batch in flight
// decided with the values of before is committed and counted by the caller's
// answer, none starts until the commit, and the next one reads the pointer
// this writes. A verdict's write (guard.ApplyVerdict) is one short
// transaction and does not take that lock; it reads the pointer after it
// takes context_blocks in ROW EXCLUSIVE mode, which SHARE waits for and which
// waits for SHARE (issue #706). So does the batch of a release that has the
// bind lock and not the round lock. No lock beyond SHARE is taken for the
// write: an exclusive one would gain nothing over it, and it would meet every
// transaction that read context_blocks before the SHARE lock and writes
// during it, each waiting for the other — a deadlock (40P01) PostgreSQL ends
// at once, for the naming when the other's write waits already (#669 took it
// on a store without vectors, #702 left it out beside the model's vectors for
// that reason).
func NameServing(ctx context.Context, tx pgx.Tx, model string, tenantRows bool, underLock func(pgx.Tx) error) (*NamedServing, error) {
	res, err := nameServingChecks(ctx, tx, model, tenantRows, true)
	if err != nil || !res.Changed {
		return res, err
	}
	if underLock != nil {
		if err := underLock(tx); err != nil {
			return nil, err
		}
	}
	tag, err := tx.Exec(ctx, `DELETE FROM graph_cluster_centroid`)
	if err != nil {
		return nil, fmt.Errorf("embedmigration: serving: empty the centroids: %w", err)
	}
	res.CentroidsCleared = tag.RowsAffected()
	if err := SwitchServing(ctx, tx, model); err != nil {
		return nil, err
	}
	return res, nil
}

// nameServingChecks is the refusals of NameServing, in its order; locked
// takes its locks (the register row FOR UPDATE, those of the vector check) and
// needs q to be a transaction. A model that serves already is
// Changed false; one that may be named is Changed true.
func nameServingChecks(ctx context.Context, q Querier, model string, tenantRows, locked bool) (*NamedServing, error) {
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
	space, err := readStoredSpace(ctx, q, model, locked)
	if err != nil {
		return nil, err
	}
	if err := space.refusal(model, tenantRows); err != nil {
		return nil, err
	}
	return &NamedServing{Model: model, Changed: true, Calibration: cal, Vectors: space.own, TenantVectors: space.tenants}, nil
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

// storedSpace is what the vector columns of context_blocks hold, read by
// readStoredSpace.
type storedSpace struct {
	// own counts the vectors in the serving column labelled with the model;
	// tenants those of another label that an embed row of the block's own
	// tenant writes there (tenantLabels), per scope and label in order; other the
	// vectors of each other label; unlabelled the vectors without one.
	own        int64
	tenants    []TenantVectors
	other      map[string]int64
	unlabelled int64
	// next and old count the vectors in embedding_next and in embedding_old
	// (0 while that column does not exist).
	next, old int64
}

// lockStoredSpace takes the locks of the vector check: the centroids, which
// the naming empties, before the blocks, as the swap takes them.
func lockStoredSpace(ctx context.Context, q Querier) error {
	for _, l := range []struct{ table, sql, mode string }{
		{"graph_cluster_centroid", "SHARE ROW EXCLUSIVE", ModeShareRowExclusive},
		{"context_blocks", "SHARE", ModeShare},
	} {
		_, err := q.Exec(ctx, `LOCK TABLE `+l.table+` IN `+l.sql+` MODE`)
		var wait *LockWaitError
		switch err = LockWait(l.table, l.mode, err); {
		case errors.As(err, &wait):
			return fmt.Errorf("%w (%s): %w", ErrNameServingWritesHeld, l.table, err)
		case err != nil:
			return fmt.Errorf("embedmigration: serving: hold the writes of %s: %w", l.table, err)
		}
	}
	return nil
}

// readStoredSpace reads, in one scan of context_blocks, the vectors of the
// serving column per label and the vectors of embedding_next and
// embedding_old (while that column exists, between a confirm and its
// cleanup); every block counts, archived or not, of every scope and tenant.
// locked takes the locks of the check first (lockStoredSpace). The scan reads
// every row that holds a vector: whether all of them carry the model's label
// is told by no shorter read, since no index carries embed_model.
func readStoredSpace(ctx context.Context, q Querier, model string, locked bool) (storedSpace, error) {
	s := storedSpace{other: map[string]int64{}}
	if locked {
		if err := lockStoredSpace(ctx, q); err != nil {
			return s, err
		}
	}
	var hasOld bool
	if err := q.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'context_blocks'::regclass
		   AND attname = 'embed_model_old' AND attnum > 0 AND NOT attisdropped)`).Scan(&hasOld); err != nil {
		return s, fmt.Errorf("embedmigration: serving: column probe: %w", err)
	}
	old := `0::bigint`
	where := `embedding IS NOT NULL OR embedding_next IS NOT NULL`
	if hasOld {
		old = `count(*) FILTER (WHERE embedding_old IS NOT NULL)`
		where += ` OR embedding_old IS NOT NULL`
	}
	rows, err := q.Query(ctx, `SELECT scope, embed_model, count(*) FILTER (WHERE embedding IS NOT NULL),
		       count(*) FILTER (WHERE embedding_next IS NOT NULL), `+old+`
		  FROM context_blocks WHERE `+where+` GROUP BY scope, embed_model ORDER BY scope, embed_model`)
	if err != nil {
		return s, fmt.Errorf("embedmigration: serving: read the stored vectors: %w", err)
	}
	var others []TenantVectors
	var scope string
	var label *string
	var n, next, oldN int64
	if _, err := pgx.ForEachRow(rows, []any{&scope, &label, &n, &next, &oldN}, func() error {
		s.next += next
		s.old += oldN
		switch {
		case n == 0:
		case label == nil || *label == "":
			// An empty label names no model either (create reads it as
			// none, checkColumnModel).
			s.unlabelled += n
		case *label == model:
			s.own += n
		default:
			others = append(others, TenantVectors{Scope: scope, Model: *label, Vectors: n})
		}
		return nil
	}); err != nil {
		return s, fmt.Errorf("embedmigration: serving: read the stored vectors: %w", err)
	}
	return s, s.takeOthers(ctx, q, model, others)
}

// takeOthers books the vectors of other labels than model's: a tenant's own
// where an embed row of the block's tenant writes the label, else another's.
// The rows are read only when there is such a vector.
func (s *storedSpace) takeOthers(ctx context.Context, q Querier, model string, others []TenantVectors) error {
	if len(others) == 0 {
		return nil
	}
	rows, err := readEmbedRows(ctx, q)
	if err != nil {
		return err
	}
	proven, err := provenLabels(ctx, q, rows, model)
	if err != nil {
		return err
	}
	scopes, labels, err := spaceLabels{rows: rows, proven: proven}.tenantLabels(ctx, q)
	if err != nil {
		return err
	}
	own := map[[2]string]bool{}
	for i := range scopes {
		own[[2]string{scopes[i], labels[i]}] = true
	}
	for _, o := range others {
		if own[[2]string{o.Scope, o.Model}] {
			s.tenants = append(s.tenants, o)
		} else {
			s.other[o.Model] += o.Vectors
		}
	}
	return nil
}

// refusal is the refusal s calls for when model is named, nil when it may be:
// a vector of another label or without one first, then a tenant's own without
// the operator's statement (tenantRows), then the columns of a migration.
func (s storedSpace) refusal(model string, tenantRows bool) error {
	switch {
	case len(s.other) > 0 || s.unlabelled > 0:
		return fmt.Errorf("%w (context_blocks.embedding holds %s) — %s", ErrNameServingVectorsOfAnother, s.labels(model), s.wayOfAnother(model))
	case len(s.tenants) > 0 && !tenantRows:
		return fmt.Errorf("%w (context_blocks.embedding holds %s)", ErrNameServingTenantVectors, s.labels(model))
	case s.next > 0 || s.old > 0:
		var held, ways []string
		if s.next > 0 {
			held = append(held, fmt.Sprintf("embedding_next %d", s.next))
			ways = append(ways, "embedding_next is what a migration that did not end left: ctx admin embed-migration purge nulls it")
		}
		if s.old > 0 {
			held = append(held, fmt.Sprintf("embedding_old %d", s.old))
			ways = append(ways, "embedding_old is the rollback anchor of a confirmed migration: ctx admin embed-migration cleanup drops it")
		}
		return fmt.Errorf("%w (vectors in %s) — %s; then name the model", ErrNameServingMigrationColumns, strings.Join(held, ", "), strings.Join(ways, "; "))
	}
	return nil
}

// labels counts the vectors of the serving column per label: the other
// labels in order, those without a label, the tenants' own per scope, the
// model's.
func (s storedSpace) labels(model string) string {
	keys := make([]string, 0, len(s.other))
	for k := range s.other {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys)+2)
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%d vector(s) of %q", s.other[k], k))
	}
	if s.unlabelled > 0 {
		parts = append(parts, fmt.Sprintf("%d vector(s) without a model label", s.unlabelled))
	}
	for _, t := range s.tenants {
		parts = append(parts, fmt.Sprintf("%d vector(s) of %q in %s, written by the tenant's own row", t.Vectors, t.Model, t.Scope))
	}
	if s.own > 0 {
		parts = append(parts, fmt.Sprintf("%d vector(s) of %q", s.own, model))
	}
	return strings.Join(parts, ", ")
}

// wayOfAnother names the way there is for a column that holds a vector of
// another label or without one. A column of one other model is that model's
// space: it is named, or moved to model by a re-embed migration whose
// confirm names model (create holds from_model against the labels of the
// live blocks, ErrFromModelNotStored). A column of several labels, or with a
// vector whose model is not recorded, is named by no command, and a re-embed
// migration does not take a column whose live blocks hold vectors of two
// registered models either.
func (s storedSpace) wayOfAnother(model string) string {
	if s.own == 0 && s.unlabelled == 0 && len(s.tenants) == 0 && len(s.other) == 1 {
		for other := range s.other {
			return fmt.Sprintf("every vector is %q's: name that model (once registered and calibrated), or move the column to %q by a re-embed migration from it "+
				"(ctx admin embed-migration create --from %s --to %s --backend <row>), whose confirm names %q (docs/operations.md, migration 202)", other, model, other, model, model)
		}
	}
	return "no command names a serving model over vectors of more than one label (but those a tenant's own embed row writes), " +
		"or over a vector whose model is not recorded, and a re-embed migration " +
		"refuses a column whose live blocks hold vectors of two registered models; a live block is embedded again by the embed rows when its title or " +
		"content changes, an archived one keeps its vector until a purge removes the block (docs/operations.md, \"A new installation names its serving model\")"
}

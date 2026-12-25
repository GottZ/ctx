package embedmigration

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/pgxdb"
)

// CreateParams is the caller-supplied intent for a new re-embed migration
// (design §3.2b / §4.2 / §4.10). Mode is always "dual" in v1 (E-04-1) — the
// column exists in the migration but Create never needs to pass it.
type CreateParams struct {
	FromModel string
	ToModel   string
	// ToBackend is a context_backends.name — the create-validation anchor
	// (§4.2): must exist, be Locality "local" or "lan" (never "external"),
	// be global-scoped, and carry the model_map key "embed_next" resolving to
	// ToModel.
	ToBackend string
	// ReuseExisting allows Create to proceed despite leftover
	// embedding_next data from a PRIOR migration, provided that data's
	// embed_model_next matches ToModel and the prior migration did not end
	// rolled_back (§4.10 — rollback data is "aktenkundig verdächtig", never
	// silently reused).
	ReuseExisting bool
	// Probe, when set, runs after the backend validation and before any
	// write: the endpoint probe of the operator surface (ProbeEndpoint,
	// review finding H1b). An error refuses the create.
	Probe func(ctx context.Context) error
	// Reference embeds text on to_backend as the arm embeds a block, on the row
	// the Probe tested: the migration's space reference (reference.go), without
	// which none is created. It runs after the checks of the leftover data.
	Reference func(ctx context.Context, text string) ([]float32, error)
	// UnderLock, when set, runs in the insert's transaction after LOCK
	// TABLE context_backends IN SHARE ROW EXCLUSIVE MODE and before the
	// INSERT: the operator surface's checks of the backend rows that must
	// still hold when the row is written — the enabled embed rows against
	// from_model (ErrFromModelNotServed) and the rows the probe tested. An
	// error refuses the create; no backend write lands until the commit.
	UnderLock func(ctx context.Context, tx pgx.Tx) error
}

// CreateDB is what Create runs on: reads, and the transaction of the insert
// (*pgxpool.Pool).
type CreateDB interface {
	Querier
	pgxdb.Beginner
}

// Validation errors — each names the exact §-anchored rule it enforces so a
// caller (CLI/API, W04-7) can render a precise rejection instead of a bare
// "create failed".
var (
	ErrModelsIdentical         = errors.New("embedmigration: create: from_model and to_model are identical")
	ErrFromModelUnknown        = errors.New("embedmigration: create: from_model is not registered in context_embed_models")
	ErrToModelUnknown          = errors.New("embedmigration: create: to_model is not registered in context_embed_models")
	ErrDimsMismatch            = errors.New("embedmigration: create: from_model and to_model have different stored_dims (dimension-change migrations are out of scope for v1, design §6.4/E-04-6)")
	ErrBackendNotFound         = errors.New("embedmigration: create: to_backend does not exist")
	ErrBackendExternal         = errors.New("embedmigration: create: to_backend locality is \"external\" — a migration target must be \"local\" or \"lan\"")
	ErrBackendNotGlobalScoped  = errors.New("embedmigration: create: to_backend is tenant-scoped, not global — invisible to the scheduler router (VisibleTo)")
	ErrBackendMissingEmbedNext = errors.New("embedmigration: create: to_backend's model_map has no \"embed_next\" entry resolving to to_model")
	// ErrBackendDisabled refuses a to_backend with enabled = false (issue
	// #650): the row the operator names as the migration's target supplies the
	// space reference, and the arm's rows leave a disabled row out.
	ErrBackendDisabled       = errors.New("embedmigration: create: to_backend is disabled — the migration's space reference comes from it; enable it, or create the migration for an enabled row")
	ErrRestEmbeddingNextData = errors.New("embedmigration: create: context_blocks has leftover embedding_next data from a prior migration — pass ReuseExisting or purge it first")
	ErrReuseModelMismatch    = errors.New("embedmigration: create: ReuseExisting set but leftover embedding_next data's embed_model_next does not match to_model")
	ErrReuseAfterRollback    = errors.New("embedmigration: create: ReuseExisting set but the last migration ended rolled_back — rollback data is never silently reused (§4.10)")
	ErrReuseRequiresAborted  = errors.New("embedmigration: create: ReuseExisting set but the last migration did not end aborted — only abort leftovers are unsuspicious partial work (§4.10); anything else is of unknown provenance and must be purged instead")
	// ErrReuseUnreferenced and ErrReuseOtherSpace refuse to take over leftover
	// vectors that are not known to be in one space with what this migration
	// would store (issue #650, reference.go).
	ErrReuseUnreferenced = errors.New("embedmigration: create: ReuseExisting set but nothing shows that the vectors the aborted migration left are in one space — purge them first")
	ErrReuseOtherSpace   = errors.New("embedmigration: create: ReuseExisting set but to_backend answers in another space than the vectors the aborted migration left — purge them first, or create the migration for the row that stored them")
	// ErrReferenceNotWired: the caller supplied no way to embed the reference.
	ErrReferenceNotWired = errors.New("embedmigration: create: no way to embed the migration's space reference (CreateParams.Reference)")
	// ErrMigrationSinceChecks: another migration ended, or an older release
	// counted vectors of the last one, after this one's checks read the
	// leftover vectors: those are not what is there now.
	ErrMigrationSinceChecks  = errors.New("embedmigration: create: another migration ended while this one was checked — create again")
	ErrActiveMigrationExists = errors.New("embedmigration: create: another migration is already active (idx_embed_migration_single_active)")
	ErrDiskCheckFailed       = errors.New("embedmigration: create: disk pre-flight check itself failed — fail-closed, refusing to start blind")
	ErrDiskInsufficient      = errors.New("embedmigration: create: disk pre-flight estimate exceeds free space")
	// ErrFromModelNotStored refuses a from_model the stored vectors do not
	// name as the column's model (PR #638 review): ServingModel takes the
	// migration's from_model for the model the vector column holds — from
	// the create on, through an abort, until the next migration — and every
	// backend write is judged by it. A column that holds vectors carries
	// from_model's label on at least one of them and no label of another
	// space (judgeLabels): a registered model that no equivalence proof
	// names as from_model's alias. Labels of unregistered models (such an
	// alias before its registration, a vector from before the label) stay.
	ErrFromModelNotStored = errors.New("embedmigration: create: the stored vectors do not name from_model as the model of the vector column")
	// ErrFromModelNotServed refuses a from_model the enabled _global embed
	// rows do not embed with: a row whose embed or dream-embed role resolves
	// to another model without an equivalence proof that names from_model
	// would be refused by every write once the migration records from_model
	// — and it writes another space into the column today. The operator
	// surface checks it under the lock of the insert (CreateParams.UnderLock).
	ErrFromModelNotServed = errors.New("embedmigration: create: an enabled _global embed row embeds with another model than from_model, without an equivalence proof that names from_model")
)

// DiskEstimate is the Fehler payload for ErrDiskInsufficient — a caller can
// errors.As into it to render the actual numbers instead of a bare message.
type DiskEstimate struct {
	NeededBytes uint64
	FreeBytes   uint64
}

func (e *DiskEstimate) Error() string {
	return fmt.Sprintf("%v: needed ~%d bytes, free %d bytes", ErrDiskInsufficient, e.NeededBytes, e.FreeBytes)
}

func (e *DiskEstimate) Unwrap() error { return ErrDiskInsufficient }

// Per-vector cost constants, measured (design §6.1, Inventur 01 §6.3):
// 4.1 kB fp32 TOAST + 2.8 kB halfvec-HNSW graph entry per migrated vector.
// diskSafetyMarginPct pads the raw estimate for WAL/checkpoint overhead the
// per-vector numbers don't themselves account for (§6.1's WAL-volume line).
const (
	bytesPerVectorFP32  uint64 = 4100
	bytesPerVectorHNSW  uint64 = 2800
	diskSafetyMarginPct uint64 = 20
)

// EstimateDiskBytes is the Pre-Flight-Disk-Check formula (§6.1): total
// eligible blocks × measured per-vector cost, padded by the safety margin.
func EstimateDiskBytes(totalBlocks int64) uint64 {
	if totalBlocks <= 0 {
		return 0
	}
	perVector := bytesPerVectorFP32 + bytesPerVectorHNSW
	raw := uint64(totalBlocks) * perVector
	return raw + raw*diskSafetyMarginPct/100
}

// DiskChecker reports free bytes at the volume the migration's temporary
// data (embedding_next + its HNSW build) would land on. Production wires
// StatfsChecker against a real mount; tests inject a stub so the fail-closed
// negative path is reachable without actually filling a disk (design §6.1:
// "realer statfs … reicht als Positiv-Pfad, der Negativ-Pfad braucht
// Injektion").
type DiskChecker func() (freeBytes uint64, err error)

// StatfsChecker returns a DiskChecker backed by a real statfs(2) call
// against path. Bavail (blocks available to an unprivileged user) times
// Bsize, matching `df`'s "available" column rather than raw free (Bfree
// includes the root-reserved slice, which this fail-closed check should not
// count as usable headroom).
func StatfsChecker(path string) DiskChecker {
	return func() (uint64, error) {
		return statfsAvailableBytes(path)
	}
}

// Querier, declared in state.go, covers Exec/Query/QueryRow for both
// *pgxpool.Pool and pgx.Tx.

// Create validates the requested migration against the full v1 rule set and,
// if every check passes, inserts the context_embed_migrations row. Returns
// the new row's id on success.
//
// Validation order (all checks run before ANY write — fail-closed, cheapest
// checks first):
//  1. from_model != to_model (params + DB CHECK both enforce this; the Go
//     check exists so the caller gets a named error instead of parsing a
//     constraint-violation message).
//  2. both models registered in context_embed_models.
//  3. stored_dims equal (§6.4/E-04-6: v1 rejects dimension changes).
//  4. to_backend exists, is enabled, Locality local or lan (not external),
//     globally scoped, carries model_map["embed_next"].Model == to_model
//     (§4.2).
//  5. no leftover embedding_next data unless ReuseExisting — and if reused,
//     the leftover data's embed_model_next matches to_model AND the prior
//     migration did not end rolled_back (§4.10).
//     The leftover vectors come with the space reference of the migration
//     that left them; it becomes this one's.
//     5a. the space reference (createReference): to_backend embeds the
//     reference's text.
//  6. the stored vectors name from_model as the column's model
//     (ErrFromModelNotStored) — read in the same scan that counts the
//     eligible blocks for total_blocks.
//  7. disk pre-flight (§6.1): estimated temp+index bytes for the eligible
//     block count against disk's free bytes. A disk-check ERROR is
//     fail-closed (ErrDiskCheckFailed), not silently skipped.
//  8. one transaction: LOCK TABLE context_backends IN SHARE ROW EXCLUSIVE
//     MODE (the swap's lock: no backend write lands until the commit, and
//     a backend write that holds its lock is waited for and seen), to_backend
//     again, CreateParams.UnderLock (the embed rows against from_model, the
//     probed rows), no arm of an older release (ErrOlderArm), the newest
//     migration row again (ErrMigrationSinceChecks),
//     then the INSERT — a backend write's embed space check
//     reads ServingModel after its own lock, so it sees either no migration
//     or this one with a from_model checked against the rows it ran beside.
//     A concurrent second active migration surfaces as
//     ErrActiveMigrationExists (the single-active partial-unique index is
//     the actual race-proof gate; steps 1-7 are advisory/fast-fail).
func Create(ctx context.Context, db CreateDB, p CreateParams, disk DiskChecker) (id string, err error) {
	q := Querier(db)
	if p.FromModel == p.ToModel {
		return "", ErrModelsIdentical
	}

	fromDims, err := storedDims(ctx, q, p.FromModel)
	if err != nil {
		return "", err
	}
	if fromDims < 0 {
		return "", ErrFromModelUnknown
	}
	toDims, err := storedDims(ctx, q, p.ToModel)
	if err != nil {
		return "", err
	}
	if toDims < 0 {
		return "", ErrToModelUnknown
	}
	if fromDims != toDims {
		return "", ErrDimsMismatch
	}

	if err := validateToBackend(ctx, q, p.ToBackend, p.ToModel); err != nil {
		return "", err
	}
	if p.Probe != nil {
		if err := p.Probe(ctx); err != nil {
			return "", err
		}
	}

	newest, ref, err := leftoversAndReference(ctx, q, p)
	if err != nil {
		return "", err
	}

	labels, totalBlocks, err := eligibleBlockLabels(ctx, q)
	if err != nil {
		return "", fmt.Errorf("embedmigration: create: count eligible blocks: %w", err)
	}
	if err := checkColumnModel(ctx, q, p.FromModel, labels); err != nil {
		return "", err
	}
	if disk != nil {
		free, derr := disk()
		if derr != nil {
			return "", fmt.Errorf("%w: %w", ErrDiskCheckFailed, derr)
		}
		needed := EstimateDiskBytes(totalBlocks)
		if free < needed {
			return "", &DiskEstimate{NeededBytes: needed, FreeBytes: free}
		}
	}

	err = pgxdb.Write(ctx, db, pgxdb.Stages{Begin: "embedmigration: create: begin", Commit: "embedmigration: create: commit"}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
			return fmt.Errorf("embedmigration: create: set lock_timeout: %w", err)
		}
		if _, err := tx.Exec(ctx, `LOCK TABLE context_backends IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return fmt.Errorf("embedmigration: create: lock context_backends: %w", err)
		}
		if err := validateToBackend(ctx, tx, p.ToBackend, p.ToModel); err != nil {
			return err
		}
		if p.UnderLock != nil {
			if err := p.UnderLock(ctx, tx); err != nil {
				return err
			}
		}
		if err := newestUnchanged(ctx, tx, newest); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx,
			`INSERT INTO context_embed_migrations (from_model, to_model, to_backend, total_blocks, reference_text, reference_vector)
			 VALUES ($1, $2, $3, $4, $5, $6) RETURNING id::text`,
			p.FromModel, p.ToModel, p.ToBackend, totalBlocks, ref.Text, pgvector.NewVector(ref.Vec),
		).Scan(&id); err != nil {
			if pgxdb.UniqueViolation(err) {
				return ErrActiveMigrationExists
			}
			return fmt.Errorf("embedmigration: create: insert: %w", err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// storedDims returns the model's registered stored_dims, or -1 if the model
// is not registered (a sentinel rather than a second error return so callers
// stay terse — the caller already knows which of the two lookups produced
// -1 from which variable it inspects).
func storedDims(ctx context.Context, q Querier, modelKey string) (int, error) {
	var dims int
	err := q.QueryRow(ctx,
		`SELECT stored_dims FROM context_embed_models WHERE model_key = $1`, modelKey,
	).Scan(&dims)
	if errors.Is(err, pgx.ErrNoRows) {
		return -1, nil
	}
	if err != nil {
		return 0, fmt.Errorf("embedmigration: create: lookup model %q: %w", modelKey, err)
	}
	return dims, nil
}

// validateToBackend enforces §4.2's create-time anchor: existence, enabled
// (the space reference comes from it; create checks it again under the
// insert's lock, so a disable after the probe refuses too — issue #650), a
// locality other than external, global scope (VisibleTo — tenant-private
// backends are invisible to the scheduler router), and a
// model_map["embed_next"] entry resolving to toModel.
//
// Why not external (design/04 §4.2, "Externes Ziel-Backend"): an embed role on
// an external row is admitted only with metadata.embed_equivalence_verified
// (backends/validate.go), the proof that the row embeds in the space of the
// stored corpus. A migration target by definition does not — the operator
// would have to set a false flag. That gate is the external locality's alone:
// a "lan" row carries embed roles without the flag, like a "local" one, and is
// the operator's own host on the private network (a host on a private address,
// validate.go DeriveLocality). The other reasons for a migration target hold
// for both by the remaining checks: global scope (the scheduler sees the row),
// the embed_next key, and the per-block sensitivity gate of the chain (trust
// stays binding for every block, design §5 Bruchpfad 3).
func validateToBackend(ctx context.Context, q Querier, backendName, toModel string) error {
	var locality, scope string
	var enabled bool
	var modelMapRaw []byte
	err := q.QueryRow(ctx,
		`SELECT locality, scope, enabled, model_map FROM context_backends WHERE name = $1`, backendName,
	).Scan(&locality, &scope, &enabled, &modelMapRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrBackendNotFound
	}
	if err != nil {
		return fmt.Errorf("embedmigration: create: lookup backend %q: %w", backendName, err)
	}
	if !enabled {
		return ErrBackendDisabled
	}
	if locality != backends.LocalityLocal && locality != backends.LocalityLAN {
		return ErrBackendExternal
	}
	if scope != backends.GlobalScope {
		return ErrBackendNotGlobalScoped
	}
	modelMap, err := backends.ReadModelMap(backendName, modelMapRaw)
	if err != nil {
		return fmt.Errorf("embedmigration: create: parse backend %q model_map: %w", backendName, err)
	}
	spec, ok := modelMap[ModelMapKeyEmbedNext]
	if !ok || spec.Model != toModel {
		return ErrBackendMissingEmbedNext
	}
	return nil
}

// migrationRow is a migration's id, its status and the vectors counted beside
// its space reference; the zero value for none.
type migrationRow struct {
	id, status string
	beside     int64
}

func (m migrationRow) ended() bool {
	return m.status == string(StatusDone) || m.status == string(StatusAborted) || m.status == string(StatusRolledBack)
}

// newestMigrationSQL reads the migration created last.
const newestMigrationSQL = `SELECT id::text, status, migrated_count - referenced_count FROM context_embed_migrations ORDER BY created_at DESC LIMIT 1`

// newestMigration reads the migration created last by sql: newestMigrationSQL,
// with FOR SHARE behind it in the insert's transaction (newestUnchanged).
func newestMigration(ctx context.Context, q Querier, sql string) (m migrationRow, err error) {
	err = q.QueryRow(ctx, sql).Scan(&m.id, &m.status, &m.beside)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return m, fmt.Errorf("embedmigration: create: read the last migration: %w", err)
	}
	return m, nil
}

// newestUnchanged holds what the checks read of the leftover vectors until the
// insert: no arm of an older release is connected (ErrOlderArm), and the
// newest migration is still the one they read, in the status they read and
// with no vector counted beside its reference since — otherwise it may have
// left some (ErrMigrationSinceChecks). An active one is the unique index's to
// refuse. The row is read FOR SHARE: a plain read answers "active" beside an
// abort that is written and not committed, and once that committed the unique
// index let the insert through (issue #536). An abort in flight is waited for,
// and a later one waits for the insert, which the index then refuses.
func newestUnchanged(ctx context.Context, tx pgx.Tx, read migrationRow) error {
	if err := refuseOlderArms(ctx, tx); err != nil {
		return err
	}
	now, err := newestMigration(ctx, tx, newestMigrationSQL+` FOR SHARE`)
	if err == nil && now != read && now.ended() {
		return ErrMigrationSinceChecks
	}
	return err
}

// leftoversAndReference are the steps 5 and 5a of Create, with the newest
// migration they were judged by.
func leftoversAndReference(ctx context.Context, q Querier, p CreateParams) (newest migrationRow, ref *Reference, err error) {
	if newest, err = newestMigration(ctx, q, newestMigrationSQL); err != nil {
		return newest, nil, err
	}
	left, err := validateNoLeftoverNextData(ctx, q, p, newest)
	if err != nil {
		return newest, nil, err
	}
	ref, err = createReference(ctx, p, left)
	return newest, ref, err
}

// validateNoLeftoverNextData enforces §4.10's create-vs-rest-data rule; last is
// the newest migration. It returns the space reference of the vectors the new
// migration takes over, nil when there are none.
func validateNoLeftoverNextData(ctx context.Context, q Querier, p CreateParams, last migrationRow) (*Reference, error) {
	var hasLeftover bool
	if err := q.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM context_blocks WHERE embedding_next IS NOT NULL)`,
	).Scan(&hasLeftover); err != nil {
		return nil, fmt.Errorf("embedmigration: create: leftover embedding_next probe: %w", err)
	}
	if !hasLeftover {
		return nil, nil
	}
	if !p.ReuseExisting {
		return nil, ErrRestEmbeddingNextData
	}

	var mismatch bool
	if err := q.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM context_blocks WHERE embedding_next IS NOT NULL AND embed_model_next IS DISTINCT FROM $1)`,
		p.ToModel,
	).Scan(&mismatch); err != nil {
		return nil, fmt.Errorf("embedmigration: create: leftover model-match probe: %w", err)
	}
	if mismatch {
		return nil, ErrReuseModelMismatch
	}

	if last.status == string(StatusRolledBack) {
		return nil, ErrReuseAfterRollback
	}
	// W04-6 tightening (design §4.10 point 1): reuse is only legitimate on
	// top of ABORT leftovers — an abort is unsuspicious partial work of a
	// known migration. Any other last status (done, or no migration row at
	// all despite leftover data) means the _next data's provenance is
	// unknown; refusing here forces the operator through purge instead of
	// silently adopting vectors nobody can attribute. The rolled_back case
	// keeps its own, more specific error above (Rot-4 gate wording).
	if last.status != string(StatusAborted) {
		return nil, ErrReuseRequiresAborted
	}
	left, err := ReadReference(ctx, q, last.id)
	if errors.Is(err, ErrNoReference) || errors.Is(err, ErrVectorsBesideReference) {
		return nil, fmt.Errorf("%w (%w)", ErrReuseUnreferenced, err)
	}
	return left, err
}

// eligibleBlockLabels mirrors the migration-backfill pending universe's base
// set (§3.3, before subtracting already-migrated rows — Create wants the
// TOTAL denominator for total_blocks, not the current pending count): live,
// non-archived blocks that currently carry a from-space vector — counted per
// label (embed_model, "" for a vector without one) in the one scan, which
// is the stored side's witness of the column's model (checkColumnModel).
// Without an index on the labels this reads the heap, as the count alone
// did before.
func eligibleBlockLabels(ctx context.Context, q Querier) (map[string]int64, int64, error) {
	rows, err := q.Query(ctx,
		`SELECT COALESCE(embed_model, ''), count(*) FROM context_blocks
		 WHERE embedding IS NOT NULL AND NOT is_archived GROUP BY 1`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	labels := map[string]int64{}
	var total int64
	for rows.Next() {
		var label string
		var n int64
		if err := rows.Scan(&label, &n); err != nil {
			return nil, 0, err
		}
		labels[label] = n
		total += n
	}
	return labels, total, rows.Err()
}

// checkColumnModel holds from_model against the labels of the stored vectors
// (ErrFromModelNotStored): a column without vectors says nothing; one with
// vectors must carry from_model's label on one of them and no label of
// another space (judgeLabels; to_model's among them: a row that already
// embeds with it).
func checkColumnModel(ctx context.Context, q Querier, fromModel string, labels map[string]int64) error {
	if len(labels) == 0 {
		return nil
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	l, err := judgeLabels(ctx, q, fromModel, keys)
	if err != nil {
		return err
	}
	foreign, registered := l.foreign, l.registered
	if labels[fromModel] > 0 && len(foreign) == 0 {
		return nil
	}
	held := make([]string, 0, len(keys))
	for _, k := range keys {
		name := fmt.Sprintf("%q", k)
		if k == "" {
			name = "(no label)"
		}
		if registered[k] {
			name += " registered"
		}
		held = append(held, fmt.Sprintf("%s: %d", name, labels[k]))
	}
	why := "no stored vector carries it"
	if len(foreign) > 0 {
		why = "vectors of another registered model are stored (" + strings.Join(foreign, ", ") + ")"
	}
	return fmt.Errorf("%w (%q: %s; the column holds %s) — create the migration from the model the column holds; "+
		"vectors of another registered model in the column are a mixed space already: re-embed them first", ErrFromModelNotStored, fromModel, why, strings.Join(held, ", "))
}

// spaceLabels is the labels of stored vectors held against fromModel
// (judgeLabels).
type spaceLabels struct {
	// foreign is the labels that name another space than fromModel's, in the
	// order of the keys judged; registered the ones that have a register row.
	foreign    []string
	registered map[string]bool
	// rows is the backend rows the labels were judged by, proven their
	// equivalence proofs (provenLabels): read only where a registered model
	// beside fromModel is among the labels.
	rows   []embedRow
	proven map[string]map[string]bool
}

// judgeLabels says which of keys, labels of stored vectors, name another space
// than fromModel's: every registered model beside it, unless a _global row's
// equivalence proof says it is fromModel under another name (provenLabels). An
// unregistered label stays — an alias of the column's model on a row the
// equivalence probe proved (lonius-style rows), which the migration re-embeds
// like every other block. It is the one definition of what the create refuses
// and the abort clears (ClearUncheckedVectors): a label one of them took for
// another space alone would be cleared without need, or stand in the way of
// every later create.
func judgeLabels(ctx context.Context, q Querier, fromModel string, keys []string) (spaceLabels, error) {
	l := spaceLabels{registered: map[string]bool{}}
	rows, err := q.Query(ctx, `SELECT model_key FROM context_embed_models WHERE model_key = ANY($1)`, keys)
	if err != nil {
		return l, fmt.Errorf("embedmigration: read the register: %w", err)
	}
	var key string
	if _, err := pgx.ForEachRow(rows, []any{&key}, func() error { l.registered[key] = true; return nil }); err != nil {
		return l, fmt.Errorf("embedmigration: read the register: %w", err)
	}
	for _, k := range keys {
		if k != fromModel && l.registered[k] {
			l.foreign = append(l.foreign, k)
		}
	}
	if len(l.foreign) == 0 {
		return l, nil
	}
	if l.rows, err = readEmbedRows(ctx, q); err != nil {
		return l, err
	}
	if l.proven, err = provenLabels(ctx, q, l.rows, fromModel); err != nil {
		return l, err
	}
	l.foreign = slices.DeleteFunc(l.foreign, func(k string) bool { return l.proven[backends.GlobalScope][k] })
	return l, nil
}

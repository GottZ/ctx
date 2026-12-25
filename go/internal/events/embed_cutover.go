package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Achse 04 W04-6 (design/04-reembed-migration.md §4.8/§4.9/§4.10): the
// cutover MECHANICS — confirm (verifying → done), rollback (done →
// rolled_back) and cleanup — as callable functions. The HTTP/CLI surface
// on top (operator confirm per E-04-2) is W04-7; nothing here is wired to
// a route or a scheduler tick, these are explicit operator actions.
//
// Choreography contract (§4.8, review-critical): the confirm executes the
// model_map flip ITSELF as a data write inside the swap tx and reloads the
// backend pool synchronously right after commit — the residual mixed-space
// window is the sub-second reload latency, and the Nachlauf-Sweep over the
// M109 provenance column (embed_model != to_model) is the net under it.
// ctx_rrf / ctx_guard_check are never touched: expression indexes and
// function bodies bind to column ATTNUMS, so the column RENAME re-points
// them to the new space with zero function generations (the e2e gate pins
// pg_proc before/after).

// cutoverLockTimeout bounds the ACCESS-EXCLUSIVE wait of the swap tx's
// RENAMEs (§4.8): the cutover must never queue behind a long reader and
// thereby block every follow-up query — on timeout the WHOLE tx aborts, the
// statemachine stays `verifying`, and a retry is simply a new confirm call.
const cutoverLockTimeout = "5s"

// cutoverArmsWait bounds how long a swap (confirm, rollback, cleanup) waits
// for the rounds of the embed arms and the guard batches in flight before it
// takes its locks
// (holdEmbedArmRounds, issue #666 point 1). A round holds the row locks of
// its blocks over its wire call, and a wire call can outlast the 5 s of
// cutoverLockTimeout; the swap waits for it on an advisory lock instead,
// which holds no lock on context_blocks — readers and writers go on. On a
// GPU target a round ends within seconds (a list of the 24 000-token budget
// at 17 000 tokens/s, measured 2026-12-17); a round that takes longer ends
// the swap with ErrCutoverArmsBusy, nothing written, and while the swap
// waits no new round starts, so a second attempt finds fewer in flight. A
// guard batch ends with the block it checks (embedmigration.RoundWaitedFor,
// issue #706). A var for tests.
var cutoverArmsWait = "30s"

// sqlstateLockNotAvailable is lock_not_available, the SQLSTATE of a lock
// wait that reached lock_timeout.
const sqlstateLockNotAvailable = "55P03"

// holdEmbedArmRounds is a swap transaction's first wait: the round lock, which
// every round of the migration arm, the backfill arm and the dream loop's
// backfill and every guard batch holds shared (embedmigration.RoundTrySQL),
// exclusively, under its own lock_timeout of cutoverArmsWait, then the
// swap's cutoverLockTimeout again for everything after it. Taken before the
// swap locks context_backends, graph_cluster_centroid or context_blocks, so
// nothing waits behind the swap while it waits for the rounds. A wait that
// reaches its timeout is ErrCutoverArmsBusy.
func holdEmbedArmRounds(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '`+cutoverArmsWait+`'`); err != nil {
		return fmt.Errorf("embed-cutover: set lock_timeout for the embed arms' rounds: %w", err)
	}
	if _, err := tx.Exec(ctx, embedmigration.RoundHoldSQL); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == sqlstateLockNotAvailable {
			return fmt.Errorf("%w (waited %s): %w", ErrCutoverArmsBusy, cutoverArmsWait, embedmigration.RoundLockWait(err))
		}
		return fmt.Errorf("embed-cutover: hold the embed arms' rounds: %w", err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '`+cutoverLockTimeout+`'`); err != nil {
		return fmt.Errorf("embed-cutover: set lock_timeout: %w", err)
	}
	return nil
}

// HoldEmbedArmRounds is holdEmbedArmRounds for the one transaction outside
// the swaps that holds the writes of context_blocks: the naming of the
// serving model (embedmigration.NameServing, issue #669). It waits for the
// rounds and guard batches in flight on the advisory lock, so its SHARE lock
// on context_blocks does not queue behind a round's wire call or a batch's
// checks with every writer behind it, and
// it runs one at a time with a swap. ErrCutoverArmsBusy when a round outlasts
// the wait; lock_timeout is 5 s for the statements after it.
func HoldEmbedArmRounds(ctx context.Context, tx pgx.Tx) error { return holdEmbedArmRounds(ctx, tx) }

// armRoundMayPick is a round's first statement under its transaction: the
// round lock, shared and tried (embedmigration.RoundMayStart). false while a
// swap holds it or waits for it — the round picks nothing and its arm waits
// its interval.
func armRoundMayPick(ctx context.Context, tx pgx.Tx) (bool, error) {
	ok, err := embedmigration.RoundMayStart(ctx, tx)
	if err != nil {
		return false, fmt.Errorf("embed arm: %w", err)
	}
	return ok, nil
}

// Named refusal errors — each is a §-anchored fail-closed gate, surfaced
// verbatim by the W04-7 operator surface.
var (
	ErrCutoverMigrationNotFound   = errors.New("embed-cutover: migration id not found")
	ErrConfirmNotVerifying        = errors.New("embed-cutover: confirm: migration is not in status verifying")
	ErrConfirmVerifyReportMissing = errors.New("embed-cutover: confirm: no verify_report stored — run the verify gate first (§4.7)")
	ErrConfirmVerifyNotGreen      = errors.New("embed-cutover: confirm: verify_report result is not green")
	ErrConfirmWatermarkMissing    = errors.New("embed-cutover: confirm: verify_started_at watermark missing")
	// ErrConfirmUnreferenced: not every vector of the migration is known to
	// have been held to one space reference (embedmigration.ReadReference,
	// issue #650) — the swap could put a column of two spaces into service.
	ErrConfirmUnreferenced = errors.New("embed-cutover: confirm: nothing shows that the migration's vectors are in one space")
	// ErrConfirmNoFlipTarget: no RoleEmbed backend carries the embed_next
	// model_map key — there is no intended target configuration to flip to
	// (§4.8: "Confirm prüft die INTENDIERTE Ziel-Konfiguration").
	ErrConfirmNoFlipTarget = errors.New("embed-cutover: confirm: no RoleEmbed backend carries an embed_next model_map key — nothing to flip")
	// ErrConfirmEmbedKeyNotFlippable: a flip-target backend has no explicit
	// 'embed' model_map row (it resolves via the default fallback) or the
	// row is not a parseable string/object — not "auffindbar und eindeutig
	// updatebar" (§4.8), so the confirm refuses instead of inventing one.
	ErrConfirmEmbedKeyNotFlippable = errors.New("embed-cutover: confirm: a flip-target backend's 'embed' model_map row is not findable/uniquely updatable")
	// ErrConfirmEmbedNextForeign: a flip-target's embed_next resolves to a
	// model other than to_model — flipping it would relabel a foreign space
	// as the serving space (§4.2 model-guard class, at confirm time).
	ErrConfirmEmbedNextForeign = errors.New("embed-cutover: confirm: a RoleEmbed backend's embed_next key resolves to a foreign model")
	// ErrConfirmTenantEmbedRows: enabled tenant rows carry an embed role on
	// another model than to_model. The arm re-embedded the tenant's blocks
	// with to_model, the row would keep embedding the tenant's queries and new
	// blocks with its own: the tenant's space is mixed after the swap. Not the
	// operator's rows to arm — the tenant moves them, or the operator states
	// that they may stay (WithTenantEmbedRowsConfirmed).
	ErrConfirmTenantEmbedRows = errors.New("embed-cutover: confirm: enabled tenant rows embed with another model than to_model — after the swap they would mix their tenant's space; " +
		"have them moved to to_model (or disabled), or confirm with confirm_tenant_embed_rows")
	// ErrConfirmEmbedRowNotArmed: an enabled _global row carries an embed
	// role (embed or dream-embed), is no flip target (no embed_next key) and
	// resolves that role to a model other than to_model — after the swap it
	// would keep embedding blocks and queries with the old model into the new
	// serving space. Arm it with embed_next (it becomes a flip target) or
	// disable it.
	ErrConfirmEmbedRowNotArmed  = errors.New("embed-cutover: confirm: an enabled embed row is not armed for the cutover — after the swap it would embed with a model other than to_model into the new space; arm it with embed_next or disable it")
	ErrConfirmNextIndexNotReady = errors.New("embed-cutover: confirm: a _next index is missing, INVALID or of another definition than the verify gate builds — the verify gate builds them (§4.7 Stufe 3)")
	// ErrConfirmIncomplete: the in-tx completeness re-check (IDENTICAL
	// watermark+memo predicate as §4.7 Stufe 1 — §5 Bruchpfad 4) found
	// pending blocks. The tx rolled back, the row stays verifying.
	ErrConfirmIncomplete = errors.New("embed-cutover: confirm: completeness re-check found pending blocks before the watermark — tx rolled back, migration stays verifying")
	// ErrConfirmRuntimeIndexBusy: another session runs runtime index DDL on
	// context_blocks (a _next index of the verify gate or its repair, the
	// pending index of the migration cycle, or its drop) — issue #370. The tx
	// rolled back before any write; confirm again once the build ends.
	ErrConfirmRuntimeIndexBusy = errors.New("embed-cutover: confirm: another session is building or dropping a runtime index on context_blocks — tx rolled back, migration stays verifying; confirm again once it ends")
	// ErrCutoverArmsBusy: a round of the embed arms, or one check of a guard
	// batch, held its blocks longer than the swap waits for it
	// (holdEmbedArmRounds, cutoverArmsWait). The swap's transaction rolled
	// back before it locked or wrote anything.
	ErrCutoverArmsBusy = errors.New("embed-cutover: a round of the embed arms (migration arm, backfill arm, the dream loop's backfill) or a guard batch still held its blocks " +
		"when the swap's wait for them ended — tx rolled back before it locked or wrote anything, the migration keeps its status; " +
		"no new round started while the swap waited, run it again")
	// ErrCutoverNotNewestConfirmed: a rollback or a cleanup of a confirmed
	// migration that is not the newest confirmed one (review of issue #666).
	// The _old anchor, when it stands, is the newest confirmed migration's —
	// a confirm fails while embedding_old exists — so a rollback of an older
	// one would put that anchor into the serving column under the older
	// migration's model names, and a cleanup would drop it.
	ErrCutoverNotNewestConfirmed = errors.New("embed-cutover: the migration is not the newest confirmed one — the _old anchor, when it stands, belongs to the newest confirmed migration; " +
		"a rollback or a cleanup of another would swap back or drop that migration's anchor")

	ErrRollbackReasonRequired = errors.New("embed-cutover: rollback: rollback_reason is required (§4.10) — refused before any write")
	ErrRollbackNotDone        = errors.New("embed-cutover: rollback: migration is not in status done")
	// ErrRollbackActiveMigration: a later, non-terminal migration exists —
	// rolling back underneath it would collide with its embedding_next use.
	ErrRollbackActiveMigration     = errors.New("embed-cutover: rollback: another non-terminal migration exists")
	ErrRollbackOldResourcesMissing = errors.New("embed-cutover: rollback: _old resources missing — no rollback anchor (after cleanup the way back is a new migration in the opposite direction, §4.10)")
	// ErrRollbackAnchorChanged: an object under a name the rollback puts back
	// is not the one the confirm left (schemacontract.RollbackAnchorFlaws). Put
	// back all the same, the serving column would lack the vectors of before or
	// one of its indexes.
	ErrRollbackAnchorChanged = errors.New("embed-cutover: rollback: the _old resources are not what the confirm left — refused before any write")
	// ErrRollbackNextDataPresent: the post-confirm fresh embedding_next pair
	// carries data (a follow-up migration wrote into it) — dropping it for
	// the inverse rename would silently destroy that work.
	ErrRollbackNextDataPresent = errors.New("embed-cutover: rollback: the fresh embedding_next pair carries data — purge or abort that work first")

	ErrCleanupNotDone              = errors.New("embed-cutover: cleanup: migration is not in status done")
	ErrCleanupOldResourcesMissing  = errors.New("embed-cutover: cleanup: _old resources missing (already cleaned up, or dropped out-of-band)")
	ErrCutoverBackendPoolRequired  = errors.New("embed-cutover: backend pool is required — the synchronous post-commit reload is part of the mechanics, not optional")
	ErrConfirmFlipRowCountMismatch = errors.New("embed-cutover: confirm: model_map flip touched another number of backends than validated — tx rolled back")
	// ErrRollbackEmbedRowOffModel is the rollback's mirror of
	// ErrConfirmEmbedRowNotArmed (review finding M1).
	ErrRollbackEmbedRowOffModel = errors.New("embed-cutover: rollback: an enabled embed row would not embed with from_model after the un-flip — " +
		"it would embed queries against the restored column and write new-space vectors into it; give it an explicit 'embed'/'dream-embed' row (the un-flip writes from_model into rows that serve to_model) or disable it")
	// ErrRollbackTargetsChanged is the rollback's mirror of
	// ErrConfirmTargetsChanged (N7).
	ErrRollbackTargetsChanged = errors.New("embed-cutover: rollback: the embed rows changed between the preflight and the swap — tx rolled back, migration stays done; rollback again")
	// ErrRollbackUnflipRowCountMismatch: the rollback's un-flip touched
	// another number of rows than its preflight named — tx rolled back.
	ErrRollbackUnflipRowCountMismatch = errors.New("embed-cutover: rollback: model_map un-flip touched another number of backends than validated — tx rolled back")
	// ErrConfirmTargetsChanged: the flip targets read again under the lock of
	// the swap tx are not the ones the preflight validated (a backend write
	// between the two) — tx rolled back, confirm again.
	ErrConfirmTargetsChanged = errors.New("embed-cutover: confirm: the embed rows changed between the preflight and the swap — tx rolled back, migration stays verifying; confirm again")
	// ErrConfirmEndpointProbe: the endpoint probe (embedmigration.ProbeEndpoint)
	// could not be made — the confirm does not swap without it.
	ErrConfirmEndpointProbe = errors.New("embed-cutover: confirm: the endpoint probe failed — without it the confirm cannot tell that the target serves the new model under its name")
)

// EmbedCutoverResult is the confirm's operator payload (§4.8: "Rückgabewert
// des Confirm: visibility_loss + Nach-Watermark-Transiente + Sweep-Count";
// W04-7 renders it).
type EmbedCutoverResult struct {
	MigrationID string
	FromModel   string
	ToModel     string
	// VisibilityLoss is the §4.7-Stufe-1 number out of the green
	// verify_report: blocks that lost their serving vector at the swap
	// (skips with an old-space vector + archived rows with a vector). A
	// DECLARED permanent loss, shown, never silently absorbed.
	VisibilityLoss int64
	// PostWatermarkPending counts blocks whose serving column is NULL after
	// the swap and that carry no infinity park — the transient the regular
	// backfill (capped Pfad A, Pfad B) converges (§4.8 Restmengen). Blocks of
	// a type the backfill never embeds (embed_excluded) are not in it
	// (countPostSwapPending).
	PostWatermarkPending int64
	// CentroidsCleared counts the cluster centroids the swap deleted
	// (dropSpaceCentroids); NextSteps names what rebuilds them when it is
	// not zero (issue #666, point 4).
	CentroidsCleared int64
	NextSteps        []string
	// SweepCleared counts rows the Nachlauf-Sweep nulled (serving vector
	// labeled != to_model — reload-latency window writes; expected 0..single
	// digits).
	SweepCleared int64
	// MemosCopied counts infinity migration memos re-homed as backfill
	// memos (migration_id NULL, next_attempt_at infinity) so parked blocks
	// never enter a post-swap wire-retry loop (§4.8).
	MemosCopied int64
	// FlippedBackends names the context_backends rows whose model_map was
	// flipped in the swap tx (audit trail for the operator output).
	FlippedBackends []string
	// EndpointProbes are the probes the confirm ran (WithEndpointProbes), one
	// per row that can supply the migration's vectors, to_backend first; nil
	// without them.
	EndpointProbes []*embedmigration.EndpointProbe
	// GatewayAliases are the model API's embedding aliases on a moved role
	// with their consumers' calls of the last 30 days (GatewayEmbedAliases):
	// after the swap they serve the new space under the same alias names.
	GatewayAliases []GatewayEmbedAlias
	// TenantEmbedRows names the enabled tenant embed rows on another model
	// ("name@scope (role → model)") the operator confirmed
	// (WithTenantEmbedRowsConfirmed).
	TenantEmbedRows []string
}

// ConfirmOption is one input of the confirm beyond the migration id.
type ConfirmOption func(*confirmOptions)

type confirmOptions struct {
	probe                     func(ctx context.Context) ([]*embedmigration.EndpointProbe, error)
	sameWeights               bool
	gatewayConsumersConfirmed bool
	tenantEmbedRowsConfirmed  bool
}

// WithTenantEmbedRowsConfirmed is the operator's statement that the tenant
// rows the confirm names (enabled embed rows of a tenant scope on another
// model than to_model) may keep embedding their tenant's queries and new
// blocks with that model after the swap (manage confirm_tenant_embed_rows,
// CLI --confirm-tenant-embed-rows). Without it the confirm refuses
// (ErrConfirmTenantEmbedRows, review finding M3).
func WithTenantEmbedRowsConfirmed() ConfirmOption {
	return func(o *confirmOptions) { o.tenantEmbedRowsConfirmed = true }
}

// WithGatewayConsumersConfirmed is the operator's statement that the
// consumers of the model API's embedding aliases on a moved role know that
// their alias serves the new space after the swap (manage
// confirm_gateway_consumers, CLI --confirm-gateway-consumers). Without it a
// confirm refuses while such an alias was called in the last 30 days
// (ErrConfirmGatewayConsumers).
func WithGatewayConsumersConfirmed() ConfirmOption {
	return func(o *confirmOptions) { o.gatewayConsumersConfirmed = true }
}

// WithEndpointProbes makes the confirm run the endpoint probe after its
// preflight (review finding H1b) on every row that can supply the
// migration's vectors (embedmigration.MigrationVectorRows, review finding M3
// (c)): a row that answers the new model's name with the old model's vector
// refuses with embedmigration.ErrEndpointServesOneModel, a probe that cannot
// be made with ErrConfirmEndpointProbe, and under the swap's lock the rows in
// the database must be the probed ones in the probed form
// (embedmigration.ProbedRowsChanged, ErrConfirmTargetsChanged). The caller
// supplies it because the probe's wire calls need the caller's dispatch
// admission; the operator surface always does (handler
// embed-migration-confirm).
func WithEndpointProbes(probe func(ctx context.Context) ([]*embedmigration.EndpointProbe, error)) ConfirmOption {
	return func(o *confirmOptions) { o.probe = probe }
}

// WithSameWeights is the operator's declaration that to_model is from_model's
// weights under a new name (other prefixes): the endpoint probe then requires
// one model under both names and refuses two
// (embedmigration.EndpointProbe.Refuse, review finding M4).
func WithSameWeights() ConfirmOption {
	return func(o *confirmOptions) { o.sameWeights = true }
}

// cutoverTarget is one row the flip or un-flip writes: addressed by id —
// names are unique per scope only, and a tenant row of the same name must
// neither be written nor be able to block the swap (review finding N1).
type cutoverTarget struct {
	ID   string
	Name string
}

func targetIDs(ts []cutoverTarget) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.ID
	}
	return out
}

func targetNames(ts []cutoverTarget) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.Name
	}
	return out
}

// confirmBeforeSwapHook runs between the preflight and the swap tx — a test
// seam for a backend write in that window (N5); nil in production.
var confirmBeforeSwapHook func()

// rollbackBeforeSwapHook is the same seam for the rollback (review finding
// N7); nil in production.
var rollbackBeforeSwapHook func()

// EmbedRollbackResult mirrors EmbedCutoverResult for the §4.10 mirror tx.
type EmbedRollbackResult struct {
	MigrationID string
	FromModel   string
	ToModel     string
	// SweepCleared counts rows the INVERSE sweep nulled (serving vector
	// labeled != from_model after the rename back).
	SweepCleared    int64
	FlippedBackends []string
	// Warnings name what the rollback could not set right and the operator
	// has to (issue #651, point 15): from_model, the model that serves now,
	// without a calibration that reads — the guard batch and the verdict pass
	// decide nothing until one is written.
	Warnings []string
	// CentroidsCleared and NextSteps as in EmbedCutoverResult (issue #666,
	// point 4).
	CentroidsCleared int64
	NextSteps        []string
}

// cutoverColumnRenames is the §4.8 (3) column choreography IN ORDER (the
// serving column must vacate its name before _next can take it). The
// inverse (rollback §4.10) walks it backwards with sides swapped.
var cutoverColumnRenames = [][2]string{
	{"embedding", "embedding_old"},
	{"embedding_next", "embedding"},
	{"embed_model", "embed_model_old"},
	{"embed_model_next", "embed_model"},
}

// cutoverIndexRenames is §4.8 (3)+(3b): the HNSW pair plus the seven
// partial-index pairs of the Attnum class (two of them since migration 171,
// one since migration 182, one since migration 193, and the pair of the
// recall probe's covering index of migration 111 since issue #527; the pair
// of idx_guard_pending left with migration 183, which drops that index).
// Without (3b) the old exemplars'
// predicates would silently follow embedding_old while the Go queries mean
// the new column by NAME — backfill peek, dream queue scan, guard pending
// scan and embed-excluded mark would all read past their range at 10M (the
// e2e gate pins the EXPLAINs).
var cutoverIndexRenames = [][2]string{
	{"idx_embedding_hnsw", "idx_embedding_hnsw_old"},
	{verifyNextHNSWIndexName, "idx_embedding_hnsw"},
	{"idx_embedding_pending", "idx_embedding_pending_old"},
	{"idx_embedding_pending_next", "idx_embedding_pending"},
	{"idx_embedding_pending_scope_sens", "idx_embedding_pending_scope_sens_old"},
	{"idx_embedding_pending_scope_sens_next", "idx_embedding_pending_scope_sens"},
	{"idx_embedding_pending_sens", "idx_embedding_pending_sens_old"},
	{"idx_embedding_pending_sens_next", "idx_embedding_pending_sens"},
	{"idx_embedding_pending_type_scope", "idx_embedding_pending_type_scope_old"},
	{"idx_embedding_pending_type_scope_next", "idx_embedding_pending_type_scope"},
	{"idx_dream_pending", "idx_dream_pending_old"},
	{"idx_dream_pending_next", "idx_dream_pending"},
	{"idx_blocks_stratify_covering", "idx_blocks_stratify_covering_old"},
	{"idx_blocks_stratify_covering_next", "idx_blocks_stratify_covering"},
	{"idx_guard_pending_type", "idx_guard_pending_type_old"},
	{"idx_guard_pending_type_next", "idx_guard_pending_type"},
}

// cutoverOldIndexNames / cutoverOldColumnNames are the rollback anchor
// (§4.8 "Alt-Bestand") — the exact objects `cleanup` drops BY NAME and the
// rollback preflight requires to exist (fail-closed).
// cutoverOptionalIndexes are the canonical and _old names of the two
// backfill pick indexes of migration 171 (issue #239), of the guard pick
// index of migration 182 (issue #360), of the embed-excluded mark's index
// of migration 193 (issue #527), and of the recall probe's covering index of
// migration 111, which joined the list with issue #527. Migrations 171, 182
// and 193 build inline below 500 000 rows only, and a swap done before them
// — or, for the covering index, before issue #527 — left no _old anchors, so
// their absence before the swap, at a rollback or at a cleanup is not a
// missing rollback anchor: the swap renames such a canonical index only when
// it exists, and the _next twin, which the preflight requires, becomes the
// canonical one either way.
var cutoverOptionalIndexes = map[string]bool{
	"idx_embedding_pending_scope_sens": true, "idx_embedding_pending_scope_sens_old": true,
	"idx_embedding_pending_sens": true, "idx_embedding_pending_sens_old": true,
	"idx_guard_pending_type": true, "idx_guard_pending_type_old": true,
	"idx_embedding_pending_type_scope": true, "idx_embedding_pending_type_scope_old": true,
	"idx_blocks_stratify_covering": true, "idx_blocks_stratify_covering_old": true,
}

// renameIndexIfPresent runs ALTER INDEX from RENAME TO to; an optional
// index (cutoverOptionalIndexes) that does not exist is skipped, which the
// first result says.
func renameIndexIfPresent(ctx context.Context, tx pgx.Tx, from, to string) (bool, error) {
	if cutoverOptionalIndexes[from] {
		_, exists, err := indexValidity(ctx, tx, from)
		if err != nil {
			return false, err
		}
		if !exists {
			return false, nil
		}
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf(`ALTER INDEX %s RENAME TO %s`, from, to)); err != nil {
		return false, fmt.Errorf("embed-cutover: rename index %s -> %s: %w", from, to, err)
	}
	return true, nil
}

// renameIndexesAtConfirm runs cutoverIndexRenames in the confirm's direction
// and returns the renames that put an index onto the rollback anchor.
func renameIndexesAtConfirm(ctx context.Context, tx pgx.Tx) ([][2]string, error) {
	var left [][2]string
	for _, r := range cutoverIndexRenames {
		renamed, err := renameIndexIfPresent(ctx, tx, r[0], r[1])
		if err != nil {
			return nil, err
		}
		if renamed && isAnchorName(r[1]) {
			left = append(left, r)
		}
	}
	return left, nil
}

var (
	cutoverOldIndexNames = []string{"idx_embedding_hnsw_old", "idx_embedding_pending_old",
		"idx_embedding_pending_scope_sens_old", "idx_embedding_pending_sens_old", "idx_dream_pending_old",
		"idx_guard_pending_type_old", "idx_embedding_pending_type_scope_old", "idx_blocks_stratify_covering_old"}
	cutoverOldColumnNames = []string{"embedding_old", "embed_model_old"}
)

// cutoverRow is the migration row slice the three operator actions need.
type cutoverRow struct {
	status         embedmigration.Status
	fromModel      string
	toModel        string
	watermark      *time.Time
	verifyResult   *string
	visibilityLoss int64
}

func loadCutoverRow(ctx context.Context, q embedmigration.Querier, migrationID string) (*cutoverRow, error) {
	r := &cutoverRow{}
	var status string
	err := q.QueryRow(ctx,
		`SELECT status, from_model, to_model, verify_started_at,
		        verify_report->>'result',
		        COALESCE((verify_report->'completeness'->>'visibility_loss')::bigint, 0)
		 FROM context_embed_migrations WHERE id = $1::uuid`, migrationID).
		Scan(&status, &r.fromModel, &r.toModel, &r.watermark, &r.verifyResult, &r.visibilityLoss)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrCutoverMigrationNotFound, migrationID)
	}
	if err != nil {
		return nil, fmt.Errorf("embed-cutover: load migration %s: %w", migrationID, err)
	}
	r.status = embedmigration.Status(status)
	return r, nil
}

// cutoverEmbedRoles are the roles whose model the cutover moves: both write
// into the serving column — embed (the query path and its backfill) and
// dream-embed (the background chain: the scheduler backfill and the dream
// keyword embeds run on it as soon as a row carries it,
// dream.Router.EmbedChain). A cutover that moved only embed left the
// background chain embedding into the new space with the old model.
var cutoverEmbedRoles = []string{backends.RoleEmbed, backends.RoleDreamEmbed}

// embedFlipTargets returns every _global backend (id and name) that carries
// an embed role (embed or dream-embed) and an embed_next model_map key — a
// tenant row is not the operator's to flip and is never read here (N1) —, after
// validating that each is flippable: the embed_next value resolves to
// toModel AND an explicit row exists for every embed role the backend
// carries (string or object — the only shapes ParseModelMap admits). The
// §4.8 precondition in code: refuse when the intended target configuration
// is not findable/uniquely updatable, instead of demanding it be
// pre-flipped — a role that resolves through 'default' has no row to flip
// in place, and flipping 'default' would move every other role of the row.
func embedFlipTargets(ctx context.Context, q embedmigration.Querier, toModel string) ([]cutoverTarget, error) {
	rows, err := q.Query(ctx,
		`SELECT id::text, name, roles, model_map FROM context_backends
		 WHERE roles && $1::text[] AND model_map ? $2 AND scope = $3
		 ORDER BY name`,
		cutoverEmbedRoles, embedmigration.ModelMapKeyEmbedNext, backends.GlobalScope)
	if err != nil {
		return nil, fmt.Errorf("embed-cutover: flip target scan: %w", err)
	}
	defer rows.Close()

	var targets []cutoverTarget
	for rows.Next() {
		var id, name string
		var roles []string
		var raw []byte
		if err := rows.Scan(&id, &name, &roles, &raw); err != nil {
			return nil, fmt.Errorf("embed-cutover: flip target row: %w", err)
		}
		mm, err := backends.ReadModelMap(name, raw)
		if err != nil {
			return nil, fmt.Errorf("%w: backend %q: %w", ErrConfirmEmbedKeyNotFlippable, name, err)
		}
		if spec := mm[embedmigration.ModelMapKeyEmbedNext]; spec.Model != toModel {
			return nil, fmt.Errorf("%w: backend %q resolves %q, expected %q",
				ErrConfirmEmbedNextForeign, name, spec.Model, toModel)
		}
		b := backends.Backend{Roles: roles}
		for _, role := range cutoverEmbedRoles {
			if _, ok := mm[role]; b.HasRole(role) && !ok {
				return nil, fmt.Errorf("%w: backend %q carries the %s role but has no explicit '%s' row (default-fallback rows cannot be flipped in place)",
					ErrConfirmEmbedKeyNotFlippable, name, role, role)
			}
		}
		targets = append(targets, cutoverTarget{ID: id, Name: name})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("embed-cutover: flip target iterate: %w", err)
	}
	return targets, nil
}

// embedRowsNotArmed returns the enabled _global rows that carry an embed role,
// are no flip target, and resolve one of their embed roles to a model other
// than toModel — each as "name (role → model)". After the swap such a row
// would embed with that model into the new serving space: a fallback of the
// query chain (its queries against the new space) or of the background chain
// (blocks backfilled into the serving column, labeled with the old model, and
// after the confirm's one sweep nothing clears them). A row that resolves
// every embed role to toModel already, or is disabled, passes. Tenant rows
// are not the operator's to arm and stay out (they embed their own tenant's
// blocks, as before the cutover).
func embedRowsNotArmed(ctx context.Context, q embedmigration.Querier, toModel string, targets []cutoverTarget) ([]string, error) {
	rows, err := q.Query(ctx,
		`SELECT name, roles, model_map FROM context_backends
		 WHERE roles && $1::text[] AND enabled AND scope = $2 AND NOT (id::text = ANY(COALESCE($3::text[], '{}')))
		 ORDER BY name`,
		cutoverEmbedRoles, backends.GlobalScope, targetIDs(targets))
	if err != nil {
		return nil, fmt.Errorf("embed-cutover: unarmed row scan: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		var roles []string
		var raw []byte
		if err := rows.Scan(&name, &roles, &raw); err != nil {
			return nil, fmt.Errorf("embed-cutover: unarmed row: %w", err)
		}
		mm, err := backends.ReadModelMap(name, raw)
		if err != nil {
			out = append(out, fmt.Sprintf("%s (model_map unreadable: %v)", name, err))
			continue
		}
		b := backends.Backend{Roles: roles, ModelMap: mm}
		for _, role := range cutoverEmbedRoles {
			if !b.HasRole(role) {
				continue
			}
			if m := b.ModelFor(role).Model; m != toModel {
				out = append(out, fmt.Sprintf("%s (%s → %q)", name, role, m))
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("embed-cutover: unarmed row iterate: %w", err)
	}
	return out, nil
}

// tenantEmbedRowsOffModel names the enabled rows of a tenant scope that carry
// an embed role resolving to another model than toModel, each as
// "name@scope (role → model)" (review finding M3).
func tenantEmbedRowsOffModel(ctx context.Context, q embedmigration.Querier, toModel string) ([]string, error) {
	rows, err := q.Query(ctx,
		`SELECT name, scope, roles, model_map FROM context_backends
		 WHERE roles && $1::text[] AND enabled AND scope <> $2
		 ORDER BY scope, name`,
		cutoverEmbedRoles, backends.GlobalScope)
	if err != nil {
		return nil, fmt.Errorf("embed-cutover: tenant row scan: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name, scope string
		var roles []string
		var raw []byte
		if err := rows.Scan(&name, &scope, &roles, &raw); err != nil {
			return nil, fmt.Errorf("embed-cutover: tenant row: %w", err)
		}
		mm, err := backends.ReadModelMap(name, raw)
		if err != nil {
			out = append(out, fmt.Sprintf("%s@%s (model_map unreadable: %v)", name, scope, err))
			continue
		}
		b := backends.Backend{Roles: roles, ModelMap: mm}
		for _, role := range cutoverEmbedRoles {
			if m := b.ModelFor(role).Model; b.HasRole(role) && m != toModel {
				out = append(out, fmt.Sprintf("%s@%s (%s → %q)", name, scope, role, m))
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("embed-cutover: tenant row iterate: %w", err)
	}
	return out, nil
}

// flipEmbedModelMapSQL rewrites model_map on the validated targets inside
// the swap tx (§4.8 (4)): 'embed' and 'dream-embed' → to_model where the row
// has them (preserving an object row's params; the preflight made sure every
// embed role a target carries has its row), 'embed_next' removed. The
// string/object CASE mirrors ParseModelMap's two admitted shapes. The UPDATE
// also fires the trg_backends_notify trigger at commit — the listener reload
// is the second net under the synchronous in-process Reload.
const flipEmbedModelMapSQL = `
	UPDATE context_backends
	   SET model_map = (model_map - 'embed_next')
	           || CASE WHEN model_map ? 'embed' THEN jsonb_build_object('embed',
	                  CASE WHEN jsonb_typeof(model_map->'embed') = 'object'
	                       THEN jsonb_set(model_map->'embed', '{model}', to_jsonb($2::text))
	                       ELSE to_jsonb($2::text) END)
	              ELSE '{}'::jsonb END
	           || CASE WHEN model_map ? 'dream-embed' THEN jsonb_build_object('dream-embed',
	                  CASE WHEN jsonb_typeof(model_map->'dream-embed') = 'object'
	                       THEN jsonb_set(model_map->'dream-embed', '{model}', to_jsonb($2::text))
	                       ELSE to_jsonb($2::text) END)
	              ELSE '{}'::jsonb END,
	       updated_at = now()
	 WHERE id = ANY($1::uuid[])`

// unflipEmbedModelMapSQL is the §4.10 mirror: every 'embed' and
// 'dream-embed' row that serves to_model ($3) → from_model ($2), 'embed_next'
// re-armed with to_model. A row that named the old space under another model
// string (an alias) before the confirm gets from_model back, not its alias:
// the confirm keeps no copy of the rows it flipped.
const unflipEmbedModelMapSQL = `
	UPDATE context_backends
	   SET model_map = model_map
	           || CASE WHEN (CASE WHEN jsonb_typeof(model_map->'embed') = 'object'
	                              THEN model_map->'embed'->>'model' ELSE model_map->>'embed' END) = $3
	              THEN jsonb_build_object('embed',
	                  CASE WHEN jsonb_typeof(model_map->'embed') = 'object'
	                       THEN jsonb_set(model_map->'embed', '{model}', to_jsonb($2::text))
	                       ELSE to_jsonb($2::text) END)
	              ELSE '{}'::jsonb END
	           || CASE WHEN (CASE WHEN jsonb_typeof(model_map->'dream-embed') = 'object'
	                              THEN model_map->'dream-embed'->>'model' ELSE model_map->>'dream-embed' END) = $3
	              THEN jsonb_build_object('dream-embed',
	                  CASE WHEN jsonb_typeof(model_map->'dream-embed') = 'object'
	                       THEN jsonb_set(model_map->'dream-embed', '{model}', to_jsonb($2::text))
	                       ELSE to_jsonb($2::text) END)
	              ELSE '{}'::jsonb END
	           || jsonb_build_object('embed_next', jsonb_build_object('model', $3::text)),
	       updated_at = now()
	 WHERE id = ANY($1::uuid[])`

// ConfirmEmbedMigration is the operator cutover (`verifying → done`,
// E-04-2): ONE transaction per the §4.8 choreography — lock_timeout, cache
// flush FIRST (DELETE, not TRUNCATE: row deletes keep the cache MVCC-
// readable and the later ACCESS-EXCLUSIVE window stays pure catalog writes,
// §4.9), completeness re-check under the lock with the IDENTICAL
// watermark+memo predicate as the verify gate (§5 Bruchpfad 4), the column/
// index RENAMEs including the (3b) partial-index class, the model_map flip
// as a data write, and the status CAS. After commit, synchronously:
// backend-pool reload (in-process — ctxd is a monolith), Nachlauf-Sweep
// over the provenance column, and the infinity-memo re-homing.
//
// The swap tx additionally re-adds a FRESH, empty embedding_next/
// embed_model_next pair (documented deviation from the §4.8 SQL sketch,
// with reason): the RENAME consumes the _next names, but InvalidateEmbeddingTx —
// on the hot content-update path — and the create/purge validation address
// embedding_next BY NAME; without the re-add every `manage update` after
// the cutover would 42703. The §3.2b invariant ("Dual-Spalten-Paar
// permanent angelegt") therefore holds at every instant; catalog-only ADD
// COLUMN of a NULL column costs no table rewrite. The rollback drops the
// fresh pair again (after proving it empty) before the inverse renames.
//
// On lock_timeout the whole tx aborts, status stays verifying, and a retry
// is a new ConfirmEmbedMigration call.
func ConfirmEmbedMigration(ctx context.Context, db *pgxpool.Pool, bpool *backends.Pool, migrationID string, opts ...ConfirmOption) (*EmbedCutoverResult, error) {
	if bpool == nil {
		return nil, ErrCutoverBackendPoolRequired
	}
	var o confirmOptions
	for _, opt := range opts {
		opt(&o)
	}
	row, targets, err := confirmPreflight(ctx, db, migrationID)
	if err != nil {
		return nil, err
	}
	// The model API's consumers (read-only, before the swap): an embedding
	// alias on a moved role that was called in the last 30 days refuses
	// unless the operator confirmed that its consumers know.
	aliases, err := GatewayEmbedAliases(ctx, db)
	if err != nil {
		return nil, err
	}
	if active := describeActiveGatewayAliases(aliases); active != "" && !o.gatewayConsumersConfirmed {
		return nil, fmt.Errorf("%w: %s", ErrConfirmGatewayConsumers, active)
	}
	tenantRows, err := tenantEmbedRowsOffModel(ctx, db, row.toModel)
	if err != nil {
		return nil, err
	}
	if len(tenantRows) > 0 && !o.tenantEmbedRowsConfirmed {
		return nil, fmt.Errorf("%w: %s", ErrConfirmTenantEmbedRows, strings.Join(tenantRows, ", "))
	}
	var probes []*embedmigration.EndpointProbe
	if o.probe != nil {
		if probes, err = o.probe(ctx); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrConfirmEndpointProbe, err)
		}
		for _, p := range probes {
			if err := p.Refuse(o.sameWeights); err != nil {
				return nil, err
			}
		}
	}
	if confirmBeforeSwapHook != nil {
		confirmBeforeSwapHook()
	}
	swapAliases, centroids, err := runConfirmSwapTx(ctx, db, migrationID, row, targets, tenantRows, o.tenantEmbedRowsConfirmed, o.probe != nil, probes,
		aliases, o.gatewayConsumersConfirmed)
	if err != nil {
		return nil, embedmigration.NameLockHolders(ctx, db, err)
	}

	res := &EmbedCutoverResult{
		MigrationID: migrationID, FromModel: row.fromModel, ToModel: row.toModel,
		VisibilityLoss: row.visibilityLoss, FlippedBackends: targetNames(targets), EndpointProbes: probes,
		GatewayAliases: swapAliases, TenantEmbedRows: tenantRows,
		CentroidsCleared: centroids, NextSteps: CentroidNextSteps("the swap", centroids),
	}
	// (6) Post-commit, synchronous, each independent (a failure in one
	// never skips the others — they are separate convergence nets; errors
	// are joined and surfaced, the cutover itself is already committed).
	postErr := confirmPostCommit(ctx, db, bpool, migrationID, row, res)
	recheckSchemaContract(ctx, db, migrationID)
	slog.Info("embed-cutover: CONFIRMED — serving space swapped",
		"migration_id", migrationID, "to_model", row.toModel,
		"visibility_loss", res.VisibilityLoss, "post_watermark_pending", res.PostWatermarkPending,
		"sweep_cleared", res.SweepCleared, "memos_copied", res.MemosCopied,
		"flipped_backends", strings.Join(res.FlippedBackends, ","))
	return res, postErr
}

// confirmPreflight runs every §4.8 precondition BEFORE the swap tx opens:
// statemachine position, green verify_report, watermark, flippable target
// configuration, _next index readiness. Read-only — a refusal here has
// touched nothing.
func confirmPreflight(ctx context.Context, db *pgxpool.Pool, migrationID string) (*cutoverRow, []cutoverTarget, error) {
	row, err := loadCutoverRow(ctx, db, migrationID)
	if err != nil {
		return nil, nil, err
	}
	if row.status != embedmigration.StatusVerifying {
		return nil, nil, fmt.Errorf("%w (status %q)", ErrConfirmNotVerifying, row.status)
	}
	if row.verifyResult == nil {
		return nil, nil, ErrConfirmVerifyReportMissing
	}
	if *row.verifyResult != verifyGreen {
		return nil, nil, fmt.Errorf("%w (result %q)", ErrConfirmVerifyNotGreen, *row.verifyResult)
	}
	if row.watermark == nil {
		return nil, nil, ErrConfirmWatermarkMissing
	}
	if err := confirmReferenced(ctx, db, migrationID); err != nil {
		return nil, nil, err
	}
	if err := confirmPreflightBinding(ctx, db, row.toModel); err != nil {
		return nil, nil, err
	}

	targets, err := confirmEmbedRows(ctx, db, row.toModel)
	if err != nil {
		return nil, nil, err
	}

	if err := confirmNextIndexesReady(ctx, db); err != nil {
		return nil, nil, err
	}
	return row, targets, nil
}

// confirmReferenced refuses the confirm of a migration whose vectors were not
// all held to its space reference: what an arm stores without one, no probe
// of the confirm finds — each looks at one stored block.
func confirmReferenced(ctx context.Context, q embedmigration.Querier, migrationID string) error {
	_, err := embedmigration.ReadReference(ctx, q, migrationID)
	if errors.Is(err, embedmigration.ErrNoReference) || errors.Is(err, embedmigration.ErrVectorsBesideReference) {
		return fmt.Errorf("%w: %w%s", ErrConfirmUnreferenced, err, migrationReferenceWayOut(err))
	}
	return err
}

// confirmVectorsAndInstances asks again under the swap's locks what the
// preflight asked and an instance of an older release changes meanwhile: that
// none is connected, and that none has counted vectors beside the reference.
func confirmVectorsAndInstances(ctx context.Context, tx pgx.Tx, migrationID string) error {
	if err := confirmOtherInstances(ctx, tx); err != nil {
		return err
	}
	return confirmReferenced(ctx, tx, migrationID)
}

// confirmEmbedRows is the confirm's check of the embed rows: the flip targets
// (at least one), and no enabled _global embed row left unarmed. The
// preflight runs it, and the swap tx again under its lock on
// context_backends (N5).
func confirmEmbedRows(ctx context.Context, q embedmigration.Querier, toModel string) ([]cutoverTarget, error) {
	targets, err := embedFlipTargets(ctx, q, toModel)
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, ErrConfirmNoFlipTarget
	}
	unarmed, err := embedRowsNotArmed(ctx, q, toModel, targets)
	if err != nil {
		return nil, err
	}
	if len(unarmed) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrConfirmEmbedRowNotArmed, strings.Join(unarmed, ", "))
	}
	return targets, nil
}

// confirmIndexWayOut ends the refusal of a _next index that does not stand.
// The preflight reaches it only on a green verdict, and on one the migration
// cycle rebuilds such an index alone (issue #333, embed_index_repair.go).
const confirmIndexWayOut = " — the migration cycle rebuilds it in the background without running the verify gate again " +
	"(index stage only; the green verdict of this watermark stands, verify_report.index_repairs records the rebuild): " +
	"confirm again once it is ready"

// confirmNextIndexesReady requires every _next index (the HNSW twin and the
// sister indexes) to exist VALID, with the definition the verify gate
// builds, before its canonical rename — renaming an INVALID CIC leftover
// into the canonical name would be a silent planner hole behind a
// green-looking cutover, and renaming an index of an older definition would
// put that definition on the serving name (issue #312: a verify that went
// green on an older release does not run again, so the confirm is the last
// point before the rename). A comparison that cannot be made refuses too.
func confirmNextIndexesReady(ctx context.Context, db *pgxpool.Pool) error {
	for _, ix := range verifyNextIndexes() {
		st, err := readRuntimeIndex(ctx, db, ix.name)
		if err != nil {
			return fmt.Errorf("embed-cutover: index probe (%s): %w", ix.name, err)
		}
		if !st.exists || !st.valid {
			return fmt.Errorf("%w: %s (exists=%t, valid=%t)%s", ErrConfirmNextIndexNotReady, ix.name, st.exists, st.valid, confirmIndexWayOut)
		}
		live, expected, same, err := runtimeIndexMatches(ctx, db, ix.name, ix.ddl, st.def)
		if err != nil {
			return fmt.Errorf("embed-cutover: confirm: %s: %w", ix.name, err)
		}
		if !same {
			return fmt.Errorf("%w: %s has the definition %q, the verify gate builds %q%s",
				ErrConfirmNextIndexNotReady, ix.name, live, expected, confirmIndexWayOut)
		}
	}
	return nil
}

// runConfirmSwapTx is the ONE §4.8 transaction (steps 1-5 of the sketch).
// tenantRows are the tenant embed rows the preflight named, tenantConfirmed
// the operator's statement about them (WithTenantEmbedRowsConfirmed); probed
// says the confirm ran the endpoint probes, probes are theirs; aliases are
// the gateway aliases the confirm read first, gatewayConfirmed the
// operator's statement about their consumers (WithGatewayConsumersConfirmed).
// It returns the gateway aliases it read under its lock.
func runConfirmSwapTx(ctx context.Context, db *pgxpool.Pool, migrationID string, row *cutoverRow, targets []cutoverTarget,
	tenantRows []string, tenantConfirmed, probed bool, probes []*embedmigration.EndpointProbe,
	aliases []GatewayEmbedAlias, gatewayConfirmed bool) ([]GatewayEmbedAlias, int64, error) {
	var swapAliases []GatewayEmbedAlias
	var centroids int64
	err := pgxdb.Write(ctx, db, pgxdb.Stages{
		Begin:  "embed-cutover: begin swap tx",
		Commit: "embed-cutover: commit swap tx",
	}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '`+cutoverLockTimeout+`'`); err != nil {
			return fmt.Errorf("embed-cutover: set lock_timeout: %w", err)
		}
		if err := confirmSwapAdvisoryLocks(ctx, tx); err != nil {
			return err
		}
		// (0b) The embed rows again, under a lock that keeps them as read
		// until the commit (N5): a backend write between the preflight and
		// here — an unarmed row enabled, a target re-armed — is seen, and a
		// write after this waits for the commit. SHARE ROW EXCLUSIVE conflicts
		// with every row write and with itself, not with reads; the pool's
		// reloads go on. lock_timeout bounds the wait like the renames'.
		if err := lockSwapTables(ctx, tx); err != nil {
			return err
		}
		if err := confirmVectorsAndInstances(ctx, tx, migrationID); err != nil {
			return err
		}
		again, err := confirmEmbedRows(ctx, tx, row.toModel)
		if err != nil {
			return err
		}
		if !slices.Equal(targetIDs(again), targetIDs(targets)) {
			return fmt.Errorf("%w (validated %s, now %s)", ErrConfirmTargetsChanged,
				strings.Join(targetNames(targets), ","), strings.Join(targetNames(again), ","))
		}
		if err := tenantEmbedRowsUnchanged(ctx, tx, row.toModel, tenantRows, tenantConfirmed); err != nil {
			return err
		}
		if swapAliases, err = gatewayAliasesUnchanged(ctx, tx, aliases, gatewayConfirmed); err != nil {
			return err
		}
		if err := probedRowsUnchanged(ctx, tx, probed, probes, row); err != nil {
			return err
		}
		// (0c) The first move of the serving pointer binds the values in
		// effect until now to from_model (migration 202). Before the swap
		// touches context_blocks (issue #651, point 3): a type delete locks
		// its type row and then reads context_blocks
		// (store.DeleteBlockType), so the swap waits for the row while it
		// holds nothing on context_blocks, and the delete goes through.
		if err := bindFirstSwitch(ctx, tx, row.fromModel); err != nil {
			return err
		}
		// (1) Cache flush FIRST (§4.9): the up-to-50k row deletes must not run
		// under the later ACCESS-EXCLUSIVE lock on context_blocks — locks are
		// taken at first touch, so ordering IS the lock-window control.
		if _, err := tx.Exec(ctx, `DELETE FROM context_embed_cache`); err != nil {
			return fmt.Errorf("embed-cutover: cache flush: %w", err)
		}
		// (2) Completeness re-check under the tx — the IDENTICAL predicate as
		// §4.7 Stufe 1 (watermark scoping keeps this reachable under write
		// traffic — no livelock; the memo exception keeps declared skips from
		// blocking forever). >0 → the deferred rollback undoes the flush too.
		var pending int64
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM context_blocks WHERE `+verifyCompletenessWhere(true),
			migrationID, *row.watermark).Scan(&pending); err != nil {
			return fmt.Errorf("embed-cutover: completeness re-check: %w", err)
		}
		if pending > 0 {
			return fmt.Errorf("%w (%d pending)", ErrConfirmIncomplete, pending)
		}
		// (3)+(3b) Catalog swap.
		for _, r := range cutoverColumnRenames {
			if _, err := tx.Exec(ctx, fmt.Sprintf(
				`ALTER TABLE context_blocks RENAME COLUMN %s TO %s`, r[0], r[1])); err != nil {
				return fmt.Errorf("embed-cutover: rename column %s -> %s: %w", r[0], r[1], blocksLockWait(err))
			}
		}
		left, err := renameIndexesAtConfirm(ctx, tx)
		if err != nil {
			return err
		}
		if err := dropPendingIndexAtConfirm(ctx, tx); err != nil {
			return err
		}
		// Fresh dual pair (documented deviation, see function comment).
		if _, err := tx.Exec(ctx,
			`ALTER TABLE context_blocks ADD COLUMN embedding_next vector(1024),
			                            ADD COLUMN embed_model_next TEXT`); err != nil {
			return fmt.Errorf("embed-cutover: re-add fresh _next pair: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`ALTER TABLE context_blocks ALTER COLUMN embedding_next SET STORAGE EXTERNAL`); err != nil {
			return fmt.Errorf("embed-cutover: fresh _next storage: %w", err)
		}
		// (3c) The cluster centroids are means of old-space vectors
		// (migration 202): gone with the space, rebuilt from the new one.
		if centroids, err = dropSpaceCentroids(ctx, tx); err != nil {
			return err
		}
		// (4) model_map flip as a data write IN the tx (§4.8 choreography
		// decision — no operator-paced mixed-space window).
		tag, err := tx.Exec(ctx, flipEmbedModelMapSQL, targetIDs(targets), row.toModel)
		if err != nil {
			return fmt.Errorf("embed-cutover: model_map flip: %w", err)
		}
		if tag.RowsAffected() != int64(len(targets)) {
			return fmt.Errorf("%w (%d of %d)", ErrConfirmFlipRowCountMismatch, tag.RowsAffected(), len(targets))
		}
		// (4b) The serving pointer with the space (migration 202); the
		// values of before were bound in (0c).
		if err := embedmigration.SwitchServing(ctx, tx, row.toModel); err != nil {
			return fmt.Errorf("embed-cutover: %w", err)
		}
		// (5) Statemachine CAS — 0 rows = a concurrent transition won; the
		// deferred rollback aborts the whole cutover (§4.8). Bound to the
		// watermark the preflight read with the green report and the
		// re-check above used (issue #332): a row that re-entered verifying
		// since (resume, drain, verifying again) is another verify run,
		// whose verdict is not in yet.
		if err := embedmigration.Transition(ctx, tx, migrationID,
			embedmigration.StatusVerifying, embedmigration.StatusDone,
			embedmigration.WithFinishedAt(), embedmigration.OnWatermark(*row.watermark)); err != nil {
			return fmt.Errorf("embed-cutover: confirm CAS (verifying at watermark %s): %w",
				row.watermark.UTC().Format(time.RFC3339Nano), err)
		}
		// (5b) What the swap left for the rollback, for the schema contract
		// (issue #693).
		return recordRollbackAnchor(ctx, tx, migrationID, left)
	})
	return swapAliases, centroids, err
}

// confirmSwapAdvisoryLocks is the confirm swap's first two steps, before any
// table lock.
//
// (0) The runtime index lock, transaction-level and tried (issue #370): no
// runtime index DDL runs beside the swap, and none starts until the commit;
// a builder that then takes the lock asks under it whether the row still
// waits for its index and finds it done. Tried first, before any statement
// that holds a snapshot or a table lock: a builder's CREATE INDEX
// CONCURRENTLY waits for older snapshots, so a confirm waiting for the
// builder's lock would close a deadlock (40P01). Once it is held no builder
// of ctx runs, so the wait of step (0a) closes no such cycle.
//
// (0a) The embed arms' rounds in flight end first (issue #666, point 1): a
// round holds the row locks of its blocks over its wire call, and the
// renames would wait for it under the 5 s lock timeout (holdEmbedArmRounds).
func confirmSwapAdvisoryLocks(ctx context.Context, tx pgx.Tx) error {
	var locked bool
	if err := tx.QueryRow(ctx, runtimeIndexXactTrySQL).Scan(&locked); err != nil {
		return fmt.Errorf("embed-cutover: runtime index lock: %w", err)
	}
	if !locked {
		return ErrConfirmRuntimeIndexBusy
	}
	return holdEmbedArmRounds(ctx, tx)
}

// tenantEmbedRowsUnchanged reads the tenant embed rows on another model again
// under the swap's lock on context_backends, like confirmEmbedRows the _global
// ones: a tenant row enabled between the preflight and here would otherwise
// mix its tenant's space unseen. Without the operator's statement any such row
// refuses (ErrConfirmTenantEmbedRows); with it the rows must be the ones the
// preflight named — the statement covered those, not a row written since
// (ErrConfirmTargetsChanged, confirm again and see the new list).
func tenantEmbedRowsUnchanged(ctx context.Context, tx pgx.Tx, toModel string, named []string, confirmed bool) error {
	again, err := tenantEmbedRowsOffModel(ctx, tx, toModel)
	if err != nil {
		return err
	}
	if slices.Equal(again, named) {
		return nil
	}
	if !confirmed {
		return fmt.Errorf("%w: %s", ErrConfirmTenantEmbedRows, strings.Join(again, ", "))
	}
	return fmt.Errorf("%w (tenant embed rows: confirmed %s, now %s)", ErrConfirmTargetsChanged,
		orNone(named), orNone(again))
}

// orNone joins names for a refusal, "none" for an empty list.
func orNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// probedRowsUnchanged holds the rows the endpoint probes tested against the
// database, under the swap's lock on context_backends: the swap goes ahead
// only while every row that can supply the migration's vectors is one the
// probes tested, with the base_url, protocol and model names they saw (PR
// #638 review: a host change on another instance, its NOTIFY not seen, left
// the probe on the snapshot's old host; a row armed or enabled after the
// probe supplied vectors nobody had probed). A confirm without
// WithEndpointProbes checks nothing.
func probedRowsUnchanged(ctx context.Context, tx pgx.Tx, probed bool, probes []*embedmigration.EndpointProbe, row *cutoverRow) error {
	if !probed {
		return nil
	}
	current, err := embedmigration.ReadVectorRows(ctx, tx, row.toModel)
	if err != nil {
		return err
	}
	if why := embedmigration.ProbedRowsChanged(current, probes, row.fromModel); why != "" {
		return fmt.Errorf("%w (the rows that supply the migration's vectors changed since the endpoint probe: %s — this instance probed the rows it had loaded; confirm again)",
			ErrConfirmTargetsChanged, why)
	}
	return nil
}

// confirmPostCommit runs the §4.8 step-(6) convergence nets after the swap
// tx committed: synchronous in-process pool reload, Nachlauf-Sweep,
// infinity-memo re-homing and the post-swap transient count. Each step is
// independent — errors are joined, never short-circuited: the cutover is
// already committed and every remaining net still narrows the window.
func confirmPostCommit(ctx context.Context, db *pgxpool.Pool, bpool *backends.Pool, migrationID string, row *cutoverRow, res *EmbedCutoverResult) error {
	var postErrs []error
	var err error
	if err = bpool.Reload(ctx); err != nil {
		postErrs = append(postErrs, fmt.Errorf("embed-cutover: post-commit pool reload (listener NOTIFY is the fallback net): %w", err))
	}
	if res.SweepCleared, err = sweepForeignServingVectors(ctx, db, row.toModel); err != nil {
		postErrs = append(postErrs, err)
	}
	if res.MemosCopied, err = copyInfinityMemosToBackfill(ctx, db, migrationID); err != nil {
		postErrs = append(postErrs, err)
	}
	if res.PostWatermarkPending, err = countPostSwapPending(ctx, db); err != nil {
		postErrs = append(postErrs, err)
	}
	return errors.Join(postErrs...)
}

// RollbackEmbedMigration is the §4.10 mirror tx (`done → rolled_back`, the
// ONE documented terminal exception): fail-closed preflight on every _old
// resource (it stands, and it is what the confirm left) and on the embed rows
// (none enabled may stay off from_model after the un-flip, review finding
// M1), then ONE tx — the embed rows again under
// the confirm's lock on context_backends (N7), cache flush, fresh-_next-pair
// drop, inverse renames (columns, HNSW, partial class), model_map un-flip,
// CAS with the MANDATORY rollback_reason — then synchronous reload + inverse
// sweep (serving vectors labeled != from_model are cleared).
func RollbackEmbedMigration(ctx context.Context, db *pgxpool.Pool, bpool *backends.Pool, migrationID, reason string) (*EmbedRollbackResult, error) {
	if bpool == nil {
		return nil, ErrCutoverBackendPoolRequired
	}
	// Reason gate BEFORE any read or write (§4.10: "leerer Grund = Fehler
	// vor jedem Write") — the Transition CAS would also enforce it, but by
	// then the cache flush would already sit in the tx.
	if strings.TrimSpace(reason) == "" {
		return nil, ErrRollbackReasonRequired
	}
	row, targets, err := rollbackPreflight(ctx, db, migrationID)
	if err != nil {
		return nil, err
	}
	if rollbackBeforeSwapHook != nil {
		rollbackBeforeSwapHook()
	}
	centroids, err := runRollbackSwapTx(ctx, db, migrationID, reason, row, targets)
	if err != nil {
		return nil, embedmigration.NameLockHolders(ctx, db, err)
	}

	res := &EmbedRollbackResult{
		MigrationID: migrationID, FromModel: row.fromModel, ToModel: row.toModel,
		FlippedBackends:  targetNames(targets),
		CentroidsCleared: centroids, NextSteps: CentroidNextSteps("the swap", centroids),
	}
	var postErrs []error
	if err := bpool.Reload(ctx); err != nil {
		postErrs = append(postErrs, fmt.Errorf("embed-cutover: post-rollback pool reload (listener NOTIFY is the fallback net): %w", err))
	}
	if res.SweepCleared, err = sweepForeignServingVectors(ctx, db, row.fromModel); err != nil {
		postErrs = append(postErrs, err)
	}
	warns, err := rollbackInstanceWarnings(ctx, db, row.fromModel)
	if err != nil {
		postErrs = append(postErrs, err)
	}
	if len(warns) > 0 {
		res.Warnings = append(res.Warnings, warns...)
		slog.Warn("embed-cutover: rollback beside values bound to no model", "migration_id", migrationID, "warnings", warns)
	}
	if w, err := rollbackCalibrationWarning(ctx, db, row.fromModel); err != nil {
		postErrs = append(postErrs, err)
	} else if w != "" {
		res.Warnings = append(res.Warnings, w)
		slog.Warn("embed-cutover: rollback onto a model without calibration — the guard decides nothing until one is written",
			"migration_id", migrationID, "from_model", row.fromModel, "warning", w)
	}
	slog.Warn("embed-cutover: ROLLED BACK — serving space restored",
		"migration_id", migrationID, "from_model", row.fromModel,
		"reason", reason, "sweep_cleared", res.SweepCleared)
	recheckSchemaContract(ctx, db, migrationID)
	return res, errors.Join(postErrs...)
}

// NewestConfirmedMigration is the id of the newest confirmed migration
// (status done, latest finished_at), "" when there is none. The _old anchor,
// when it stands, is its: a confirm renames the serving column onto
// embedding_old and fails while that column exists, so no confirm succeeds
// until a cleanup or a rollback removed the anchor before it. Rollback and
// cleanup act on it alone (requireNewestConfirmed), and take it when no id is
// given (handler, issue #666 point 2).
func NewestConfirmedMigration(ctx context.Context, q embedmigration.Querier) (string, error) {
	var id string
	err := q.QueryRow(ctx,
		`SELECT id::text FROM context_embed_migrations WHERE status = 'done'
		 ORDER BY finished_at DESC NULLS LAST, created_at DESC LIMIT 1`).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("embed-cutover: newest confirmed migration: %w", err)
	}
	return id, nil
}

// requireNewestConfirmed refuses a rollback or a cleanup of a done migration
// that is not the newest confirmed one (ErrCutoverNotNewestConfirmed).
func requireNewestConfirmed(ctx context.Context, q embedmigration.Querier, migrationID string) error {
	newest, err := NewestConfirmedMigration(ctx, q)
	if err != nil {
		return err
	}
	if newest != migrationID {
		return fmt.Errorf("%w (newest confirmed: %s)", ErrCutoverNotNewestConfirmed, newest)
	}
	return nil
}

// rollbackCalibrationWarning names a from_model without a calibration that
// reads, after the rollback made it the serving model (issue #651, point 15):
// the guard batch and the verdict pass decide nothing until one is written. A
// rollback is the way back and is not refused for it — a model confirmed
// onto by a binary before 202, or one whose calibration was removed by hand,
// has none. "" when it has one.
func rollbackCalibrationWarning(ctx context.Context, q embedmigration.Querier, fromModel string) (string, error) {
	cal, err := embedmigration.ReadCalibration(ctx, q, fromModel)
	switch {
	case errors.Is(err, embedmigration.ErrCalibrationUnreadable):
		return fmt.Sprintf("%s serves again, and its calibration does not read (%v): the guard decides nothing until it is written again "+
			"(ctx admin embed-migration calibrate %s --file <calibration.json>; docs/operations.md, migration 202)", fromModel, err, fromModel), nil
	case err != nil:
		return "", fmt.Errorf("embed-cutover: rollback: calibration of from_model: %w", err)
	case cal == nil:
		return fmt.Sprintf("%s serves again and has no calibration: the guard decides nothing until one is written "+
			"(ctx admin embed-migration calibrate %s --file <calibration.json>; docs/operations.md, migration 202)", fromModel, fromModel), nil
	}
	return "", nil
}

// noActiveMigration refuses the rollback beside a migration that is not at its
// end (ErrRollbackActiveMigration): the swap drops the _next columns it writes.
// The preflight asks it, and the swap again under its lock on context_backends,
// which a create takes before its insert (issue #536).
func noActiveMigration(ctx context.Context, q embedmigration.Querier) error {
	active, err := embedmigration.Active(ctx, q)
	if err == nil && active != nil {
		err = fmt.Errorf("%w (id %s, status %s)", ErrRollbackActiveMigration, active.ID, active.Status)
	}
	return err
}

// rollbackPreflight runs every §4.10 fail-closed precondition read-only:
// statemachine position, no concurrent non-terminal migration, ALL _old
// anchor resources present and what the confirm left, the fresh _next pair
// empty, and the un-flip target set. A refusal here has touched nothing.
func rollbackPreflight(ctx context.Context, db *pgxpool.Pool, migrationID string) (*cutoverRow, []cutoverTarget, error) {
	row, err := loadCutoverRow(ctx, db, migrationID)
	if err != nil {
		return nil, nil, err
	}
	if row.status != embedmigration.StatusDone {
		return nil, nil, fmt.Errorf("%w (status %q)", ErrRollbackNotDone, row.status)
	}
	if err := requireNewestConfirmed(ctx, db, migrationID); err != nil {
		return nil, nil, err
	}
	if err := noActiveMigration(ctx, db); err != nil {
		return nil, nil, err
	}
	missing, err := missingOldResources(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	if len(missing) > 0 {
		return nil, nil, fmt.Errorf("%w: %s", ErrRollbackOldResourcesMissing, strings.Join(missing, ", "))
	}
	if err := rollbackAnchorUnchanged(ctx, db); err != nil {
		return nil, nil, err
	}
	// The fresh _next pair the confirm re-added must be EMPTY — data in it
	// belongs to someone (a follow-up migration) and is never silently
	// destroyed by the drop in the swap tx.
	nextExists, err := columnExists(ctx, db, "embedding_next")
	if err != nil {
		return nil, nil, err
	}
	if nextExists {
		var hasData bool
		if err := db.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM context_blocks WHERE embedding_next IS NOT NULL OR embed_model_next IS NOT NULL)`,
		).Scan(&hasData); err != nil {
			return nil, nil, fmt.Errorf("embed-cutover: fresh _next data probe: %w", err)
		}
		if hasData {
			return nil, nil, ErrRollbackNextDataPresent
		}
	}
	// Un-flip targets: _global embed rows whose explicit 'embed' or
	// 'dream-embed' row serves to_model (the post-confirm state). May
	// legitimately be empty — the operator may have re-pointed backends since.
	// What the rollback does hold the config side to is the mirror of the
	// confirm's unarmed-row check (review finding M1): no enabled _global
	// embed row may resolve an embed role to another model than from_model
	// once the un-flip ran.
	targets, err := rollbackEmbedRows(ctx, db, row.fromModel, row.toModel)
	if err != nil {
		return nil, nil, err
	}
	return row, targets, nil
}

// rollbackEmbedRows is the rollback's check of the embed rows, the mirror of
// confirmEmbedRows (review finding M1): the un-flip targets, and no enabled
// _global embed row left on another model than fromModel after the un-flip.
// The preflight runs it, and the swap tx again under its lock on
// context_backends (N7).
func rollbackEmbedRows(ctx context.Context, q embedmigration.Querier, fromModel, toModel string) ([]cutoverTarget, error) {
	targets, err := embedUnflipTargets(ctx, q, toModel)
	if err != nil {
		return nil, err
	}
	off, err := embedRowsOffModelAfterUnflip(ctx, q, fromModel, toModel)
	if err != nil {
		return nil, err
	}
	if len(off) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrRollbackEmbedRowOffModel, strings.Join(off, ", "))
	}
	return targets, nil
}

// embedRowsOffModelAfterUnflip returns the enabled _global rows that carry an
// embed role and, with the un-flip applied (an explicit 'embed' or
// 'dream-embed' row on toModel goes to fromModel), still resolve one of their
// embed roles to another model than fromModel — each as "name (role →
// model)". After the rollback such a row would embed with that model against
// the restored column: a query of the new space against the old corpus, or a
// backfilled block with a new-space vector, which the rollback's one sweep
// does not catch afterwards. The typical one is a row written after the
// confirm that names to_model only through 'default', which the un-flip does
// not rewrite. A disabled row passes, as in the confirm; tenant rows stay out.
func embedRowsOffModelAfterUnflip(ctx context.Context, q embedmigration.Querier, fromModel, toModel string) ([]string, error) {
	rows, err := q.Query(ctx,
		`SELECT name, roles, model_map FROM context_backends
		 WHERE roles && $1::text[] AND enabled AND scope = $2
		 ORDER BY name`,
		cutoverEmbedRoles, backends.GlobalScope)
	if err != nil {
		return nil, fmt.Errorf("embed-cutover: rollback row scan: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		var roles []string
		var raw []byte
		if err := rows.Scan(&name, &roles, &raw); err != nil {
			return nil, fmt.Errorf("embed-cutover: rollback row: %w", err)
		}
		mm, err := backends.ReadModelMap(name, raw)
		if err != nil {
			out = append(out, fmt.Sprintf("%s (model_map unreadable: %v)", name, err))
			continue
		}
		for _, role := range cutoverEmbedRoles {
			if spec, ok := mm[role]; ok && spec.Model == toModel {
				spec.Model = fromModel
				mm[role] = spec
			}
		}
		b := backends.Backend{Roles: roles, ModelMap: mm}
		for _, role := range cutoverEmbedRoles {
			if !b.HasRole(role) {
				continue
			}
			if m := b.ModelFor(role).Model; m != fromModel {
				out = append(out, fmt.Sprintf("%s (%s → %q)", name, role, m))
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("embed-cutover: rollback row iterate: %w", err)
	}
	return out, nil
}

// lockSwapTables takes a swap transaction's locks before it touches
// context_blocks: the stamp gate (embedmigration.HoldStamps — a type or
// settings write that stamps its row with the serving model it read has
// committed when bindFirstSwitch reads the rows, issue #651, point 10), then
// context_backends (the embed rows are read again under it,
// N5/N7) and graph_cluster_centroid (lockSpaceCentroids).
func lockSwapTables(ctx context.Context, tx pgx.Tx) error {
	if err := embedmigration.HoldStamps(ctx, tx); err != nil {
		return fmt.Errorf("embed-cutover: %w", err)
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE context_backends IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return fmt.Errorf("embed-cutover: lock context_backends: %w", embedmigration.LockWait("context_backends", embedmigration.ModeShareRowExclusive, err))
	}
	return lockSpaceCentroids(ctx, tx)
}

// blocksLockWait marks the error of a swap's first statement that takes
// context_blocks exclusively, so the answer names who holds it
// (embedmigration.NameLockHolders, issue #706).
func blocksLockWait(err error) error {
	return embedmigration.LockWait("context_blocks", embedmigration.ModeAccessExclusive, err)
}

// lockSpaceCentroids takes, at the start of a swap transaction beside its
// lock on context_backends, the lock dropSpaceCentroids' DELETE takes on
// graph_cluster_centroid (issue #651, point 4). The centroid arm builds the
// table's HNSW index with a plain CREATE INDEX, which holds SHARE and keeps
// writers out; taken only at the DELETE, after the column renames, the swap
// waited for such a build while it held context_blocks exclusively, and every
// reader of context_blocks waited behind it up to the lock timeout. Taken
// here, the swap waits before it holds context_blocks, within the same
// lock_timeout, and a build that keeps the lock longer fails the swap with
// 55P03 before it touched anything; confirm again.
func lockSpaceCentroids(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `LOCK TABLE graph_cluster_centroid IN ROW EXCLUSIVE MODE`); err != nil {
		return fmt.Errorf("embed-cutover: lock graph_cluster_centroid: %w", embedmigration.LockWait("graph_cluster_centroid", embedmigration.ModeRowExclusive, err))
	}
	return nil
}

// dropSpaceCentroids empties graph_cluster_centroid inside a swap
// (migration 202): every centroid is a mean of vectors of the space the swap
// leaves, and the cluster arm would compare queries of the new space with it.
// After the column renames, under their lock on context_blocks: a centroid
// build reads context_blocks in its upsert, so one in flight has committed
// before and one after reads the new space. An empty table is "no arm" to the
// reader (rrf cluster probe), and the next build computes every partition
// again (a partition without a row is in its work list). The table's lock is
// held since the start of the swap (lockSpaceCentroids).
func dropSpaceCentroids(ctx context.Context, tx pgx.Tx) (int64, error) {
	tag, err := tx.Exec(ctx, `DELETE FROM graph_cluster_centroid`)
	if err != nil {
		return 0, fmt.Errorf("embed-cutover: drop the old space's centroids: %w", err)
	}
	return tag.RowsAffected(), nil
}

// CentroidNextSteps is what a confirm, a rollback or a naming of the serving
// model (who) that emptied graph_cluster_centroid names as the next step
// (issue #666, point 4; issue #706). The
// cluster arm reads an empty table as "no centroid arm" (rrf.fuseShares: the
// seed shares stand, as with cluster.centroid_build off) until the overview
// rebuild of a tenant builds its partitions' centroids again; that rebuild
// runs every graph_overview.rebuild_interval (6 h by default) for the next
// tenant of its rotation, and overview-rebuild-start runs it at once. Neither
// starts it: a rebuild is the whole overview job of one tenant
// (clustering included), and the operator chooses when it runs. nil when
// no centroid was deleted.
func CentroidNextSteps(who string, cleared int64) []string {
	if cleared == 0 {
		return nil
	}
	return []string{fmt.Sprintf("%s emptied graph_cluster_centroid (%d centroid(s) of vectors stored before it): "+
		"until a tenant's next overview rebuild the cluster arm ranks its queries on the seed shares alone, without centroids — "+
		"run ctx manage overview-rebuild-start once per tenant, each after the run before it has ended (each run rebuilds the next tenant of the rotation, "+
		"a kick while one is pending is merged into it, graph_overview_run shows the runs; otherwise one tenant every graph_overview.rebuild_interval, 6 h by default)", who, cleared)}
}

// runRollbackSwapTx is the §4.10 mirror transaction of runConfirmSwapTx.
func runRollbackSwapTx(ctx context.Context, db *pgxpool.Pool, migrationID, reason string, row *cutoverRow, targets []cutoverTarget) (int64, error) {
	var centroids int64
	err := pgxdb.Write(ctx, db, pgxdb.Stages{
		Begin:  "embed-cutover: begin rollback tx",
		Commit: "embed-cutover: commit rollback tx",
	}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '`+cutoverLockTimeout+`'`); err != nil {
			return fmt.Errorf("embed-cutover: set lock_timeout: %w", err)
		}
		// The embed arms' rounds in flight end first, as in the confirm
		// (issue #666, point 1): after a confirm the backfill arm and the
		// dream loop's backfill embed the blocks the swap left without a
		// serving vector, and their rounds hold row locks over the wire.
		if err := holdEmbedArmRounds(ctx, tx); err != nil {
			return err
		}
		// The embed rows again, under the confirm's lock (N7): a backend
		// write between the preflight and here is seen, a write after this
		// waits for the commit. Taken before the cache flush and the catalog
		// writes on context_blocks, in the confirm's order.
		if err := lockSwapTables(ctx, tx); err != nil {
			return err
		}
		if err := noActiveMigration(ctx, tx); err != nil {
			return err
		}
		again, err := rollbackEmbedRows(ctx, tx, row.fromModel, row.toModel)
		if err != nil {
			return err
		}
		if !slices.Equal(targetIDs(again), targetIDs(targets)) {
			return fmt.Errorf("%w (validated %s, now %s)", ErrRollbackTargetsChanged,
				strings.Join(targetNames(targets), ","), strings.Join(targetNames(again), ","))
		}
		// What stands under the _old names again too: the wait for the arms'
		// rounds is long enough to build an index by hand.
		if err := rollbackAnchorUnchanged(ctx, tx); err != nil {
			return err
		}
		// A rollback that is the first move of the pointer (a confirm by a
		// binary before 202) binds the values of before to to_model, before
		// the swap touches context_blocks (issue #651, point 3; the
		// confirm's step 0c).
		if err := bindFirstSwitch(ctx, tx, row.toModel); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM context_embed_cache`); err != nil {
			return fmt.Errorf("embed-cutover: rollback cache flush: %w", err)
		}
		// Vacate the _next names for the inverse renames (pair proven empty).
		if _, err := tx.Exec(ctx,
			`ALTER TABLE context_blocks DROP COLUMN IF EXISTS embedding_next,
			                            DROP COLUMN IF EXISTS embed_model_next`); err != nil {
			return fmt.Errorf("embed-cutover: drop fresh _next pair: %w", blocksLockWait(err))
		}
		for i := len(cutoverColumnRenames) - 1; i >= 0; i-- {
			r := cutoverColumnRenames[i]
			if _, err := tx.Exec(ctx, fmt.Sprintf(
				`ALTER TABLE context_blocks RENAME COLUMN %s TO %s`, r[1], r[0])); err != nil {
				return fmt.Errorf("embed-cutover: rename column %s -> %s: %w", r[1], r[0], err)
			}
		}
		for i := len(cutoverIndexRenames) - 1; i >= 0; i-- {
			r := cutoverIndexRenames[i]
			if cutoverOptionalIndexes[r[1]] && !strings.HasSuffix(r[1], "_old") {
				// An optional canonical index goes back onto its twin's name
				// only when it is the twin: on the column that is
				// embedding_next again. A swap by a release before the index
				// joined the class renamed nothing of it and left it on the
				// old column, which is embedding again now: it keeps its
				// name (issue #527).
				twin, err := indexDependsOn(ctx, tx, r[1], "embedding_next")
				if err != nil {
					return err
				}
				if !twin {
					continue
				}
			}
			if _, err := renameIndexIfPresent(ctx, tx, r[1], r[0]); err != nil {
				return err
			}
		}
		if centroids, err = dropSpaceCentroids(ctx, tx); err != nil {
			return err
		}
		if len(targets) > 0 {
			tag, err := tx.Exec(ctx, unflipEmbedModelMapSQL, targetIDs(targets), row.fromModel, row.toModel)
			if err != nil {
				return fmt.Errorf("embed-cutover: model_map un-flip: %w", err)
			}
			if tag.RowsAffected() != int64(len(targets)) {
				return fmt.Errorf("%w (%d of %d)", ErrRollbackUnflipRowCountMismatch, tag.RowsAffected(), len(targets))
			}
		}
		if err := embedmigration.SwitchServing(ctx, tx, row.fromModel); err != nil {
			return fmt.Errorf("embed-cutover: rollback: %w", err)
		}
		if err := embedmigration.Transition(ctx, tx, migrationID,
			embedmigration.StatusDone, embedmigration.StatusRolledBack,
			embedmigration.WithRollbackReason(reason)); err != nil {
			return fmt.Errorf("embed-cutover: rollback CAS: %w", err)
		}
		return nil
	})
	return centroids, err
}

// CleanupEmbedMigration drops the rollback anchor (§4.8 Alt-Bestand): the
// _old indexes BY NAME (those of migrations 111, 171, 182 and 193 when present), then the two _old columns. Operator-explicit,
// only from status done (E-04-2: cleanup destroys the instant-rollback
// path — after this, RollbackEmbedMigration refuses via its _old preflight
// and the only way back is a NEW migration in the opposite direction,
// §4.10). It stamps the confirm's record of the anchor in the same
// transaction (endRollbackAnchor), and drops nothing when there is no record
// left to stamp; with the anchor gone already it only stamps. Storage returns via vacuum. The fresh embedding_next pair the
// confirm re-added stays — it IS the §3.2b permanent dual pair for the
// next migration.
func CleanupEmbedMigration(ctx context.Context, db *pgxpool.Pool, migrationID string) error {
	row, err := loadCutoverRow(ctx, db, migrationID)
	if err != nil {
		return err
	}
	if row.status != embedmigration.StatusDone {
		return fmt.Errorf("%w (status %q)", ErrCleanupNotDone, row.status)
	}
	if err := requireNewestConfirmed(ctx, db, migrationID); err != nil {
		return err
	}
	missing, err := missingOldResources(ctx, db)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		// Nothing left to drop and the record of the anchor still open: this
		// cleanup closes it. A partial anchor is refused.
		ended, err := endLostAnchor(ctx, db, migrationID)
		if err == nil && !ended {
			return fmt.Errorf("%w: %s", ErrCleanupOldResourcesMissing, strings.Join(missing, ", "))
		}
		return err
	}

	if err := pgxdb.Write(ctx, db, pgxdb.Stages{
		Begin:  "embed-cutover: begin cleanup tx",
		Commit: "embed-cutover: commit cleanup tx",
	}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '`+cutoverLockTimeout+`'`); err != nil {
			return fmt.Errorf("embed-cutover: set lock_timeout: %w", err)
		}
		// The drops take context_blocks exclusively like the renames of a
		// swap: the embed arms' rounds in flight end first (issue #666,
		// point 1).
		if err := holdEmbedArmRounds(ctx, tx); err != nil {
			return err
		}
		// Named drops first (documented, never the silent DROP-COLUMN cascade
		// — §4.8: "die _old-Exemplare fallen DOKUMENTIERT, nicht still").
		for _, name := range cutoverOldIndexNames {
			drop := `DROP INDEX `
			if cutoverOptionalIndexes[name] {
				drop = `DROP INDEX IF EXISTS `
			}
			if _, err := tx.Exec(ctx, drop+name); err != nil {
				return fmt.Errorf("embed-cutover: drop index %s: %w", name, blocksLockWait(err))
			}
		}
		if _, err := tx.Exec(ctx,
			`ALTER TABLE context_blocks DROP COLUMN embedding_old, DROP COLUMN embed_model_old`); err != nil {
			return fmt.Errorf("embed-cutover: drop _old columns: %w", err)
		}
		// No record to stamp: the migration was cleaned up before, maybe by
		// another operator while this call waited, and what the drops found
		// under the names is not its anchor. The transaction puts it back.
		ended, err := endRollbackAnchor(ctx, tx, migrationID)
		if err == nil && !ended {
			return fmt.Errorf("%w: the anchor of migration %s was cleaned up before, what stands under its names now is not its own and was left",
				ErrCleanupOldResourcesMissing, migrationID)
		}
		return err
	}); err != nil {
		return embedmigration.NameLockHolders(ctx, db, err)
	}
	slog.Info("embed-cutover: cleanup done — rollback anchor dropped, storage returns via vacuum",
		"migration_id", migrationID,
		"dropped_indexes", strings.Join(cutoverOldIndexNames, ","),
		"dropped_columns", strings.Join(cutoverOldColumnNames, ","))
	recheckSchemaContract(ctx, db, migrationID)
	return nil
}

// sweepForeignServingVectors is the Nachlauf-Sweep (§4.8 / §5 Bruchpfad 6):
// clear every live serving vector whose M109 provenance label is not
// wantModel — reload-latency window writes and in-flight straddlers that
// materialized as writes. The content-change invalidation as it was before
// issue #198 part B (InvalidateEmbeddingTx without the stale-pick indexes),
// set-based (both pairs nulled + the backfill memos of the cleared blocks
// deleted) so the sweep stays one statement even in a pathological window.
func sweepForeignServingVectors(ctx context.Context, db *pgxpool.Pool, wantModel string) (int64, error) {
	rows, err := db.Query(ctx,
		`UPDATE context_blocks
		 SET embedding = NULL, embed_model = NULL,
		     embedding_next = NULL, embed_model_next = NULL
		 WHERE embedding IS NOT NULL AND embed_model IS DISTINCT FROM $1 AND NOT is_archived
		 RETURNING id::text`, wantModel)
	if err != nil {
		return 0, fmt.Errorf("embed-cutover: sweep: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return 0, fmt.Errorf("embed-cutover: sweep row: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("embed-cutover: sweep iterate: %w", err)
	}
	if len(ids) > 0 {
		// The blocks' rows before their memos: the delete of a parked one
		// writes the block (migration 212).
		if _, err := db.Exec(ctx,
			`WITH held AS MATERIALIZED (
			   SELECT id FROM context_blocks WHERE id = ANY($1::text[]::uuid[]) ORDER BY id FOR NO KEY UPDATE)
			 DELETE FROM context_embed_failures f USING held WHERE f.migration_id IS NULL AND f.block_id = held.id`,
			ids); err != nil {
			return int64(len(ids)), fmt.Errorf("embed-cutover: sweep memo delete: %w", err)
		}
		slog.Info("embed-cutover: sweep cleared foreign-labeled serving vectors",
			"count", len(ids), "want_model", wantModel)
	}
	return int64(len(ids)), nil
}

// copyInfinityMemosToBackfill re-homes this migration's infinity memos
// (oversize / sensitivity_ineligible parks) as backfill memos —
// migration_id NULL, next_attempt_at infinity (§4.8 Restmengen): after the
// swap those blocks match the regular pending predicate (serving column
// NULL), and WITHOUT a backfill-scoped park Pfad A/B would wire-retry them
// forever against the same structural limit. COPY, not move: the
// migration-scoped originals stay as that migration's bookkeeping until the
// block's text changes (store.InvalidateEmbeddingTx; §5
// Bruchpfad 10 keeps the copied rows deliberately persistent + visible).
//
// Page by page, each a transaction: a park writes the block's row as well
// (embed_parked, migration 212), and the page takes its rows first, in id
// order, before the memos. A block the arm embeds is waited for.
func copyInfinityMemosToBackfill(ctx context.Context, db *pgxpool.Pool, migrationID string) (copied int64, err error) {
	last := uuid.Nil
	for {
		rows, err := db.Query(ctx,
			`SELECT block_id FROM context_embed_failures
			  WHERE migration_id = $1::uuid AND next_attempt_at = 'infinity' AND block_id > $2
			  ORDER BY block_id LIMIT $3`,
			migrationID, last, memoCopyPage)
		if err != nil {
			return copied, fmt.Errorf("embed-cutover: memo copy: %w", err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return copied, fmt.Errorf("embed-cutover: memo copy: %w", err)
		}
		if len(ids) == 0 {
			return copied, nil
		}
		last = ids[len(ids)-1]
		var parked int64
		err = pgxdb.Write(ctx, db, pgxdb.Stages{}, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM context_blocks WHERE id = ANY($1) ORDER BY id FOR NO KEY UPDATE`, ids); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx,
				`INSERT INTO context_embed_failures
				     (block_id, migration_id, attempts, last_error, last_class, next_attempt_at, first_seen)
				 SELECT block_id, NULL, attempts, last_error, last_class, 'infinity', first_seen
				   FROM context_embed_failures
				  WHERE migration_id = $1::uuid AND next_attempt_at = 'infinity' AND block_id = ANY($2)
				 ON CONFLICT (block_id) WHERE migration_id IS NULL
				 DO UPDATE SET last_error      = EXCLUDED.last_error,
				               last_class      = EXCLUDED.last_class,
				               next_attempt_at = 'infinity'`,
				migrationID, ids)
			parked = tag.RowsAffected()
			return err
		})
		if err != nil {
			return copied, fmt.Errorf("embed-cutover: memo copy: %w", err)
		}
		copied += parked
	}
}

// memoCopyPage is the number of blocks one transaction of the memo copy holds.
// A fixed bound, not a policy, like store.BackfillReleaseMaxLimit.
const memoCopyPage = 1000

// countPostSwapPending quantifies the Nach-Watermark-Transiente (§4.8
// Restmengen): live blocks whose serving column is NULL after the swap and
// that are not permanently parked — exactly the set the regular backfill
// (capped Pfad A + Pfad B) converges with to_model. The backfill's own
// unembedded predicate (store.UnembeddedPendingPredicate) bounds it: a block
// of a type the backfill never embeds (embed_excluded — retrieval policy
// excluded, e.g. checkpoint, system-meta) has no vector before the swap and
// gets none after it; before issue #666 (point 3) they were counted, 8 283 of
// 8 283 in the rehearsal of 2026-12-17.
func countPostSwapPending(ctx context.Context, db *pgxpool.Pool) (int64, error) {
	var n int64
	err := db.QueryRow(ctx,
		`SELECT count(*) FROM context_blocks cb
		 WHERE `+store.UnembeddedPendingPredicate+` AND NOT cb.is_archived
		   AND NOT EXISTS (SELECT 1 FROM context_embed_failures f
		                   WHERE f.block_id = cb.id AND f.migration_id IS NULL
		                     AND f.next_attempt_at = 'infinity')`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("embed-cutover: post-swap pending count: %w", err)
	}
	return n, nil
}

// embedUnflipTargets selects the rollback's model_map targets: _global
// backends (id and name — a tenant row of the same name is never written,
// N1) carrying an embed role whose EXPLICIT 'embed' or 'dream-embed' row serves
// toModel (the post-confirm state). Backends resolving toModel only via the
// default fallback carry no updatable row and are deliberately left alone
// (mirror of the confirm's "eindeutig updatebar" rule).
func embedUnflipTargets(ctx context.Context, q embedmigration.Querier, toModel string) ([]cutoverTarget, error) {
	rows, err := q.Query(ctx,
		`SELECT id::text, name, model_map FROM context_backends
		 WHERE roles && $1::text[] AND (model_map ? 'embed' OR model_map ? 'dream-embed') AND scope = $2
		 ORDER BY name`,
		cutoverEmbedRoles, backends.GlobalScope)
	if err != nil {
		return nil, fmt.Errorf("embed-cutover: un-flip target scan: %w", err)
	}
	defer rows.Close()
	var targets []cutoverTarget
	for rows.Next() {
		var id, name string
		var raw []byte
		if err := rows.Scan(&id, &name, &raw); err != nil {
			return nil, fmt.Errorf("embed-cutover: un-flip target row: %w", err)
		}
		mm, err := backends.ReadModelMap(name, raw)
		if err != nil {
			// Unparseable model_map on the way BACK: skip, never block the
			// rollback of the data side on a config row the confirm did not
			// write (the operator edited it since; W22: the hard gate is
			// the _old resources, not the config mirror).
			slog.Warn("embed-cutover: un-flip skipping unparseable model_map", "backend", name, "error", err)
			continue
		}
		for _, role := range cutoverEmbedRoles {
			if spec, ok := mm[role]; ok && spec.Model == toModel {
				targets = append(targets, cutoverTarget{ID: id, Name: name})
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("embed-cutover: un-flip target iterate: %w", err)
	}
	return targets, nil
}

// missingOldResources reports which rollback-anchor objects are absent —
// shared preflight of rollback (refuse: no anchor) and cleanup (refuse:
// nothing/partial to drop; a partial state is operator territory, never a
// best-effort drop).
func missingOldResources(ctx context.Context, q embedmigration.Querier) ([]string, error) {
	var missing []string
	for _, col := range cutoverOldColumnNames {
		ok, err := columnExists(ctx, q, col)
		if err != nil {
			return nil, err
		}
		if !ok {
			missing = append(missing, "column "+col)
		}
	}
	for _, idx := range cutoverOldIndexNames {
		if cutoverOptionalIndexes[idx] {
			continue
		}
		_, exists, err := indexValidity(ctx, q, idx)
		if err != nil {
			return nil, err
		}
		if !exists {
			missing = append(missing, "index "+idx)
		}
	}
	return missing, nil
}

// columnExists probes a live (non-dropped) context_blocks column.
func columnExists(ctx context.Context, q embedmigration.Querier, column string) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM pg_attribute
		 WHERE attrelid = 'context_blocks'::regclass AND attname = $1
		   AND attnum > 0 AND NOT attisdropped)`, column).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("embed-cutover: column probe (%s): %w", column, err)
	}
	return ok, nil
}

// indexDependsOn reports whether the index name exists and depends on
// column of context_blocks: a key column, an expression or the predicate
// names it (pg_depend).
func indexDependsOn(ctx context.Context, q embedmigration.Querier, name, column string) (bool, error) {
	var on bool
	if err := q.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_depend d
		   JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
		  WHERE d.classid = 'pg_class'::regclass AND d.objid = to_regclass('public.' || $1)
		    AND d.refclassid = 'pg_class'::regclass AND d.refobjid = 'context_blocks'::regclass
		    AND a.attname = $2 AND NOT a.attisdropped)`, name, column).Scan(&on); err != nil {
		return false, fmt.Errorf("embed-cutover: index column probe (%s on %s): %w", name, column, err)
	}
	return on, nil
}

// indexValidity reports existence and pg_index.indisvalid for an index name.
func indexValidity(ctx context.Context, q embedmigration.Querier, name string) (valid, exists bool, err error) {
	err = q.QueryRow(ctx,
		`SELECT i.indisvalid FROM pg_index i
		 JOIN pg_class c ON c.oid = i.indexrelid
		 WHERE c.relname = $1`, name).Scan(&valid)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("embed-cutover: index probe (%s): %w", name, err)
	}
	return valid, true, nil
}

// Evokoa-Clean-Room design/04 §7 W04-7: the server-admin control surface of the
// re-embed migration statemachine. All actions ride /api/manage as the
// embed-migration-* family (tierServerAdmin, S9-pinned) and are thin transports
// over the already-built mechanics: embedmigration.Create/Transition/Purge
// (statemachine + create validation, W04-3) and events.Confirm/Rollback/Cleanup
// EmbedMigration (cutover/rollback/cleanup transactions, W04-6). The arm itself
// (migrateOneEmbedding, W04-4) and the verify gate (W04-5) run on their own — the
// operator only steers status transitions here.
//
// Metadaten-Seite (§5 Bruchpfad 9): the RICH status view — verify_report WITH
// block-IDs over ALL scopes, both infinity sets, and the on-demand exact index
// count — is reachable ONLY through this admin-gated endpoint, NEVER through
// /api/status (whose embed_migration field is the slim, block-ID-free frame,
// status.go). context_embed_failures is likewise server-admin-only (§5 Bruchpfad
// 10): the embed-migration-failures action is the only read path.
//
// Mechanik-Fehler werden 1:1 als benannter Fehlertext durchgereicht: a
// fail-closed refusal (ErrActiveMigrationExists, ErrConfirmIncomplete, the model
// guard, …) is operator information, not an internal error to be masked.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/events"
	"github.com/jackc/pgx/v5"
)

// createBeforeLockHook runs in a create after the endpoint probe, before the
// insert's transaction takes its lock — a test seam for a backend write in
// that window; nil in production.
var createBeforeLockHook func()

// embedMigrationDiskCheckPath is the volume the create pre-flight disk check
// statfs's (design §6.1). ctxd runs as its own container that does NOT bind-mount
// the DB data volume (docker-compose.yml: only the service `db` mounts ./db), so a
// truthful cross-container reading of the exact PGDATA free space is not
// available from this process. On the single-host RAID-0 deployment the ctx
// container's own root filesystem sits on the SAME physical array as the DB bind
// mount, so "/" is a real, same-order lower-bound guard — exactly what this
// fail-closed "refuse to start blind" pre-flight needs (it is a safety floor, not
// exact accounting). The cross-container caveat is documented in the operator
// runbook (docs/operations.md).
const embedMigrationDiskCheckPath = "/"

// embedMigrationData is the req.Data payload shared by the embed-migration-*
// actions (only the fields an action reads are populated). Kept as one struct so
// the dispatcher parses once; unknown fields are ignored (forward-compatible).
type embedMigrationData struct {
	FromModel     string `json:"from_model"`
	ToModel       string `json:"to_model"`
	ToBackend     string `json:"to_backend"`
	ReuseExisting bool   `json:"reuse_existing"`
	Reason        string `json:"reason"`
	Exact         bool   `json:"exact"`
	Limit         int    `json:"limit"`
	// Probe asks status to run the endpoint probe (review finding N5: three
	// wire calls on the target endpoint, so not on every read).
	Probe bool `json:"probe"`
	// SameWeights is the operator's declaration (create, confirm) that
	// to_model is from_model's weights under a new name: the endpoint probe
	// then requires one model under both names (review finding M4).
	SameWeights bool `json:"same_weights"`
	// ConfirmGatewayConsumers is the confirm's statement that the consumers
	// of the model API's embedding aliases on a moved role know
	// (events.WithGatewayConsumersConfirmed).
	ConfirmGatewayConsumers bool `json:"confirm_gateway_consumers"`
	// ConfirmTenantEmbedRows is the confirm's statement that the tenant
	// embed rows on another model may stay (events.WithTenantEmbedRowsConfirmed).
	ConfirmTenantEmbedRows bool `json:"confirm_tenant_embed_rows"`
}

// embedMigrationView is the RICH status wire shape (manage-only). It carries
// verify_report VERBATIM (block-IDs over all scopes, §5 Bruchpfad 9) and both
// infinity sets — the block-ID-free slim frame is the /api/status embed_migration
// field (status.go). pending is the §6.3 arithmetic (total − migrated − failed −
// skipped, NEVER a count(*) on context_blocks); pending_exact is the on-demand
// index count (§6.3 "--exact"), null unless requested.
type embedMigrationView struct {
	ID                string          `json:"id"`
	Status            string          `json:"status"`
	FromModel         string          `json:"from_model"`
	ToModel           string          `json:"to_model"`
	ToBackend         string          `json:"to_backend"`
	Mode              string          `json:"mode"`
	TotalBlocks       int64           `json:"total_blocks"`
	MigratedCount     int64           `json:"migrated_count"`
	FailedCount       int64           `json:"failed_count"`
	SkippedCount      int64           `json:"skipped_count"`
	Pending           int64           `json:"pending"`
	PendingExact      *int64          `json:"pending_exact"`
	InfinityMigration int64           `json:"infinity_migration"`
	InfinityBackfill  int64           `json:"infinity_backfill"`
	CursorCreatedAt   *time.Time      `json:"cursor_created_at"`
	VerifyStartedAt   *time.Time      `json:"verify_started_at"`
	VerifyReport      json.RawMessage `json:"verify_report"`
	LastError         *string         `json:"last_error"`
	AbortReason       *string         `json:"abort_reason"`
	RollbackReason    *string         `json:"rollback_reason"`
	CreatedAt         time.Time       `json:"created_at"`
	StartedAt         *time.Time      `json:"started_at"`
	FinishedAt        *time.Time      `json:"finished_at"`
	// EndpointProbe is the endpoint probe run for this status read while the
	// migration is active and the read asked for it (data.probe;
	// embedmigration.ProbeEndpoint): whether the target tells the new model
	// from the old one by name, and the warning when it answers a name nobody
	// serves. EndpointProbeError when it could not run; both null without it.
	EndpointProbe      *embedmigration.EndpointProbe `json:"endpoint_probe"`
	EndpointProbeError *string                       `json:"endpoint_probe_error"`
	// EndpointProbes is the probe of every row that can supply the
	// migration's vectors, to_backend first (endpoint_probe is that first
	// one); null without the probe.
	EndpointProbes []*embedmigration.EndpointProbe `json:"endpoint_probes"`
	// GatewayAliases: the model API's embedding aliases on a role the
	// cutover moves, with their consumers' calls of the last 30 days — the
	// callers that get the new space under the same alias at the confirm.
	GatewayAliases []events.GatewayEmbedAlias `json:"gateway_aliases"`
}

// embedFailureRow is one context_embed_failures row in the admin-only failures
// list (§5 Bruchpfad 10). last_error is ALREADY normalized in the worker
// (store.NormalizeEmbedError — class + HTTP status + ≤500 chars, never embed
// text), so surfacing it here leaks no content; the table stays admin-only for
// the block-ID/topology dimension.
type embedFailureRow struct {
	BlockID     string  `json:"block_id"`
	MigrationID *string `json:"migration_id"`
	Attempts    int     `json:"attempts"`
	LastError   string  `json:"last_error"`
	LastClass   string  `json:"last_class"`
	// NextAttemptAt is rendered as text (::text in SQL): the parked-forever
	// memos carry the literal 'infinity', which pgx cannot scan into time.Time
	// — a string keeps both the timestamp and the 'infinity' sentinel readable.
	NextAttemptAt string    `json:"next_attempt_at"`
	FirstSeen     time.Time `json:"first_seen"`
}

// parseEmbedMigrationData unmarshals req.Data into embedMigrationData (empty on
// absent data — every field is optional per action).
func parseEmbedMigrationData(req manageRequest) embedMigrationData {
	var d embedMigrationData
	if len(req.Data) > 0 {
		_ = json.Unmarshal(req.Data, &d)
	}
	return d
}

// embedMigrationMechErr maps a mechanics-layer error onto an HTTP status and
// surfaces its text VERBATIM (design §7: "Fehler der Mechanik-Schicht 1:1 als
// benannte Fehlertexte durchreichen"). Validation/precondition refusals are 400,
// the single-active race is 409 (conflict), not-found is 404; anything else is a
// genuine 500. errors.As on *embedmigration.DiskEstimate keeps the actual byte
// numbers in the returned text. A 500 goes into action's line with outcome,
// what the write left behind (adminWriteFailed, issue #483); a refusal it
// answers 4xx is the caller's and writes none.
func embedMigrationMechErr(w http.ResponseWriter, r *http.Request, action string, err error, outcome string) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, embedmigration.ErrActiveMigrationExists):
		status = http.StatusConflict
	case errors.Is(err, events.ErrCutoverMigrationNotFound):
		status = http.StatusNotFound
	case errors.Is(err, embedmigration.ErrModelsIdentical),
		errors.Is(err, embedmigration.ErrFromModelNotStored),
		errors.Is(err, embedmigration.ErrFromModelNotServed),
		errors.Is(err, embedmigration.ErrFromModelUnknown),
		errors.Is(err, embedmigration.ErrToModelUnknown),
		errors.Is(err, embedmigration.ErrDimsMismatch),
		errors.Is(err, embedmigration.ErrBackendNotFound),
		errors.Is(err, embedmigration.ErrBackendExternal),
		errors.Is(err, embedmigration.ErrBackendNotGlobalScoped),
		errors.Is(err, embedmigration.ErrBackendMissingEmbedNext),
		errors.Is(err, embedmigration.ErrBackendDisabled),
		errors.Is(err, embedmigration.ErrRestEmbeddingNextData),
		errors.Is(err, embedmigration.ErrReuseModelMismatch),
		errors.Is(err, embedmigration.ErrReuseAfterRollback),
		errors.Is(err, embedmigration.ErrReuseRequiresAborted),
		errors.Is(err, embedmigration.ErrReuseUnreferenced),
		errors.Is(err, embedmigration.ErrReuseOtherSpace),
		errors.Is(err, embedmigration.ErrMigrationSinceChecks),
		errors.Is(err, embedmigration.ErrOlderArm),
		errors.Is(err, embedmigration.ErrDiskCheckFailed),
		errors.Is(err, embedmigration.ErrDiskInsufficient),
		errors.Is(err, embedmigration.ErrTransitionNotAllowed),
		errors.Is(err, embedmigration.ErrReasonRequired),
		errors.Is(err, embedmigration.ErrTransitionRaceLost),
		errors.Is(err, embedmigration.ErrPurgeActiveMigration),
		errors.Is(err, events.ErrConfirmNotVerifying),
		errors.Is(err, events.ErrConfirmVerifyReportMissing),
		errors.Is(err, events.ErrConfirmVerifyNotGreen),
		errors.Is(err, events.ErrConfirmWatermarkMissing),
		errors.Is(err, events.ErrConfirmUnreferenced),
		errors.Is(err, events.ErrConfirmNoFlipTarget),
		errors.Is(err, events.ErrConfirmEmbedKeyNotFlippable),
		errors.Is(err, events.ErrConfirmEmbedNextForeign),
		errors.Is(err, events.ErrConfirmEmbedRowNotArmed),
		errors.Is(err, events.ErrConfirmTargetsChanged),
		errors.Is(err, events.ErrConfirmEndpointProbe),
		errors.Is(err, events.ErrRollbackUnflipRowCountMismatch),
		errors.Is(err, events.ErrRollbackEmbedRowOffModel),
		errors.Is(err, events.ErrRollbackTargetsChanged),
		errors.Is(err, embedmigration.ErrEndpointServesOneModel),
		errors.Is(err, embedmigration.ErrEndpointNotSameWeights),
		errors.Is(err, embedmigration.ErrEndpointNotStoredSpace),
		errors.Is(err, embedmigration.ErrEndpointOffReference),
		errors.Is(err, embedmigration.ErrEndpointProbeFailed),
		errors.Is(err, embedmigration.ErrProbedRowsChanged),
		errors.Is(err, events.ErrConfirmGatewayConsumers),
		errors.Is(err, events.ErrConfirmTenantEmbedRows),
		errors.Is(err, events.ErrConfirmOlderInstance),
		errors.Is(err, events.ErrConfirmNextIndexNotReady),
		errors.Is(err, events.ErrConfirmIncomplete),
		errors.Is(err, events.ErrConfirmRuntimeIndexBusy),
		errors.Is(err, events.ErrCutoverArmsBusy),
		errors.Is(err, events.ErrCutoverNotNewestConfirmed),
		errors.Is(err, events.ErrConfirmFlipRowCountMismatch),
		errors.Is(err, events.ErrRollbackReasonRequired),
		errors.Is(err, events.ErrRollbackNotDone),
		errors.Is(err, events.ErrRollbackActiveMigration),
		errors.Is(err, events.ErrRollbackOldResourcesMissing),
		errors.Is(err, events.ErrRollbackAnchorChanged),
		errors.Is(err, events.ErrRollbackNextDataPresent),
		errors.Is(err, events.ErrCleanupNotDone),
		errors.Is(err, events.ErrCleanupOldResourcesMissing),
		errors.Is(err, events.ErrConfirmModelNotCalibrated),
		errors.Is(err, events.ErrConfirmCosineEnv),
		errors.Is(err, events.ErrCutoverBackendPoolRequired):
		status = http.StatusBadRequest
	}
	if status == http.StatusInternalServerError {
		adminWriteFailed(r, "manage: "+action+" failed", err, outcome)
	}
	writeJSON(w, status, map[string]any{"success": false, "error": err.Error()})
}

// cutoverOutcome is the write_outcome of a failed confirm or rollback: the
// swap is one labeled bracket after read-only checks (writeOutcome), and a
// result that came back with the error says the swap committed and a step
// after it failed.
func cutoverOutcome(swapped bool, err error) string {
	if swapped {
		return writeCommitted
	}
	return writeOutcome(err)
}

// handleEmbedMigrationCreate validates + inserts a new migration row
// (embedmigration.Create) with a REAL statfs disk pre-flight. On success it
// returns the new id; every validation refusal is surfaced verbatim.
func (h *ManageHandler) handleEmbedMigrationCreate(w http.ResponseWriter, r *http.Request, req manageRequest) {
	d := parseEmbedMigrationData(req)
	var probes []*embedmigration.EndpointProbe
	id, err := embedmigration.Create(r.Context(), h.pool, embedmigration.CreateParams{
		FromModel:     d.FromModel,
		ToModel:       d.ToModel,
		ToBackend:     d.ToBackend,
		ReuseExisting: d.ReuseExisting,
		// The endpoint probe (H1b) after the backend validation, before the
		// row is written.
		Probe: func(ctx context.Context) error {
			var perr error
			probes, perr = h.endpointProbes(ctx, d.ToBackend, d.FromModel, d.ToModel, storedWindow, nil)
			if err := probeRefusal(probes, perr, d.SameWeights); err != nil {
				return err
			}
			if createBeforeLockHook != nil {
				createBeforeLockHook()
			}
			return nil
		},
		// The space reference every row is held to before it stores (issue
		// #650), from the row the probe tested.
		Reference: func(ctx context.Context, text string) ([]float32, error) {
			return h.referenceEmbed(ctx, d.ToBackend, d.FromModel, firstProbe(probes), text)
		},
		// Under the insert's lock on context_backends (PR #638 review): the
		// enabled _global embed rows embed with from_model, or prove their
		// model equivalent to it — the rows the migration's ServingModel
		// will judge every backend write by from now on.
		UnderLock: func(ctx context.Context, tx pgx.Tx) error {
			off, err := embedRowsOffSpace(ctx, tx, d.FromModel)
			if err != nil {
				return err
			}
			if len(off) > 0 {
				return fmt.Errorf("%w (%q): %s — create the migration from the model the rows embed with, or prove such a row equivalent to %q (backend-test probe embed-equivalence) or disable it",
					embedmigration.ErrFromModelNotServed, d.FromModel, strings.Join(off, ", "), d.FromModel)
			}
			// The probes hold for the rows in the database (PR #638
			// review): a row armed, enabled or moved to another host after
			// this instance probed refuses the create.
			current, err := embedmigration.ReadVectorRows(ctx, tx, d.ToModel)
			if err != nil {
				return err
			}
			if why := embedmigration.ProbedRowsChanged(current, probes, d.FromModel); why != "" {
				return fmt.Errorf("%w (%s)", embedmigration.ErrProbedRowsChanged, why)
			}
			return nil
		},
	}, embedmigration.StatfsChecker(embedMigrationDiskCheckPath))
	if err != nil {
		// A model or backend name the database cannot store (a NUL
		// character) is the caller's mistake: 400 without a line (issue
		// #505).
		if writeCallerDataError(w, http.StatusBadRequest, err) {
			return
		}
		// The write is the one INSERT at the end; a read before it that
		// was cut off says unknown as well, the safe side.
		embedMigrationMechErr(w, r, req.Action, err, statementOutcome(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "id": id, "endpoint_probe": firstProbe(probes),
		"endpoint_probes": probes, "gateway_aliases": h.gatewayEmbedAliases(r.Context())})
}

// gatewayEmbedAliases is the informational list create and status show: the
// model API's embedding aliases a cutover moves, with their consumers' calls
// of the last 30 days. A failed read shows none and is logged; the confirm
// reads it again and refuses on its own error.
func (h *ManageHandler) gatewayEmbedAliases(ctx context.Context) []events.GatewayEmbedAlias {
	aliases, err := events.GatewayEmbedAliases(ctx, h.pool)
	if err != nil {
		logRequestError(ctx, "embed-migration: gateway alias read failed", "error", err)
		return []events.GatewayEmbedAlias{}
	}
	return aliases
}

// resolveMigrationID returns req.ID when set, else the single active migration's
// id (idx_embed_migration_single_active guarantees at most one). ok=false with a
// 404 already written when neither is available — the caller returns. A failed
// read is answered 500 and goes into the action's line: nothing was written.
// An id that is no uuid names no migration: the 404 of an unknown id, before
// the database refuses the cast with the input in its error (issue #483).
func (h *ManageHandler) resolveMigrationID(w http.ResponseWriter, r *http.Request, req manageRequest) (string, bool) {
	if req.ID != "" {
		if !uuidRe.MatchString(req.ID) {
			writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "embed-migration: migration id not found"})
			return "", false
		}
		return req.ID, true
	}
	m, err := embedmigration.Active(r.Context(), h.pool)
	if err != nil {
		adminWriteFailed(r, "manage: "+req.Action+" failed", err, writeRolledBack)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": err.Error()})
		return "", false
	}
	if m == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"success": false, "error": "embed-migration: no active migration and no id given",
		})
		return "", false
	}
	return m.ID, true
}

// resolveConfirmedMigrationID is resolveMigrationID for the actions on a
// confirmed migration, rollback and cleanup (issue #666, point 2): with no id
// and no active migration it takes the newest confirmed one
// (events.NewestConfirmedMigration). That is the only migration the rollback
// anchor can belong to: a confirm renames the serving column onto
// embedding_old and fails while that column exists, so no later confirm
// succeeds before a cleanup or a rollback took the anchor away; the mechanics
// refuse any other (ErrCutoverNotNewestConfirmed). Every precondition of the
// action still holds for it (status done, no active migration, the _old
// anchor, the empty _next pair). defaulted reports that the id was not given:
// the action's answer names it. An active migration is still taken first —
// the action refuses it with its status, as before.
func (h *ManageHandler) resolveConfirmedMigrationID(w http.ResponseWriter, r *http.Request, req manageRequest) (id string, defaulted, ok bool) {
	if req.ID != "" {
		id, ok = h.resolveMigrationID(w, r, req)
		return id, false, ok
	}
	m, err := embedmigration.Active(r.Context(), h.pool)
	if err != nil {
		adminWriteFailed(r, "manage: "+req.Action+" failed", err, writeRolledBack)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": err.Error()})
		return "", false, false
	}
	if m != nil {
		return m.ID, false, true
	}
	id, err = events.NewestConfirmedMigration(r.Context(), h.pool)
	if err != nil {
		adminWriteFailed(r, "manage: "+req.Action+" failed", err, writeRolledBack)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": err.Error()})
		return "", false, false
	}
	if id == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"success": false, "error": "embed-migration: no active migration, no confirmed one, and no id given",
		})
		return "", false, false
	}
	return id, true, true
}

// defaultedIDError names the migration an action without an id took in its
// refusal (resolveConfirmedMigrationID); errors.Is still sees the mechanics'
// error.
func defaultedIDError(err error, id string, defaulted bool) error {
	if !defaulted {
		return err
	}
	return fmt.Errorf("migration %s (the newest confirmed one; no id given): %w", id, err)
}

// handleEmbedMigrationStatus reads the target row (req.ID, else the active one)
// and renders the rich view: arithmetic pending (§6.3), both infinity sets,
// verify_report WITH block-IDs, and — only on data.exact — the true index count.
// With no id and no active migration it returns {migration:null} (not an error:
// "there is nothing running" is a valid, queryable state).
func (h *ManageHandler) handleEmbedMigrationStatus(w http.ResponseWriter, r *http.Request, req manageRequest) {
	ctx := r.Context()
	d := parseEmbedMigrationData(req)

	id := req.ID
	if id == "" {
		m, err := embedmigration.Active(ctx, h.pool)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": err.Error()})
			return
		}
		if m == nil {
			writeJSON(w, http.StatusOK, map[string]any{"success": true, "migration": nil})
			return
		}
		id = m.ID
	}

	v, err := h.loadEmbedMigrationView(ctx, id, d.Exact, d.Probe)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"success": false, "error": "embed-migration: migration id not found",
		})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "migration": v})
}

// loadEmbedMigrationView reads one context_embed_migrations row into the rich
// view. pending is derived arithmetically (§6.3, clamped at 0 — the re-pending
// drift of a title or content change, which nulls the _next pair through
// InvalidateEmbeddingTx, can only push it low, never below zero on the display); the
// exact index count runs ONLY when requested (a scan the Verify gate normally
// owns), and so does the endpoint probe of an active migration (probe; three
// wire calls on the target endpoint beside the arm and the live queries,
// review finding N5). The infinity counts are two indexed count(*) over
// context_embed_failures.
func (h *ManageHandler) loadEmbedMigrationView(ctx context.Context, id string, exact, probe bool) (*embedMigrationView, error) {
	v := &embedMigrationView{}
	err := h.pool.QueryRow(ctx,
		`SELECT id::text, status, from_model, to_model, to_backend, mode,
		        total_blocks, migrated_count, failed_count, skipped_count,
		        cursor_created_at, verify_started_at, verify_report,
		        last_error, abort_reason, rollback_reason,
		        created_at, started_at, finished_at
		 FROM context_embed_migrations WHERE id = $1::uuid`, id,
	).Scan(&v.ID, &v.Status, &v.FromModel, &v.ToModel, &v.ToBackend, &v.Mode,
		&v.TotalBlocks, &v.MigratedCount, &v.FailedCount, &v.SkippedCount,
		&v.CursorCreatedAt, &v.VerifyStartedAt, &v.VerifyReport,
		&v.LastError, &v.AbortReason, &v.RollbackReason,
		&v.CreatedAt, &v.StartedAt, &v.FinishedAt)
	if err != nil {
		return nil, err
	}
	v.Pending = arithmeticPending(v.TotalBlocks, v.MigratedCount, v.FailedCount, v.SkippedCount)
	switch embedmigration.Status(v.Status) {
	case embedmigration.StatusPending, embedmigration.StatusRunning, embedmigration.StatusPaused, embedmigration.StatusVerifying:
		if !probe {
			break
		}
		look := storedWindow
		if v.MigratedCount > 0 {
			look = storedWhole
		}
		// A migration the confirm refuses for its reference (none, or vectors
		// beside it) is probed without one.
		ref, perr := embedmigration.ReadReference(ctx, h.pool, id)
		if errors.Is(perr, embedmigration.ErrNoReference) || errors.Is(perr, embedmigration.ErrVectorsBesideReference) {
			perr = nil
		}
		var ps []*embedmigration.EndpointProbe
		if perr == nil {
			ps, perr = h.endpointProbes(ctx, v.ToBackend, v.FromModel, v.ToModel, look, ref)
		}
		if perr != nil {
			msg := perr.Error()
			v.EndpointProbeError = &msg
		} else {
			v.EndpointProbe, v.EndpointProbes = firstProbe(ps), ps
		}
	}
	v.GatewayAliases = h.gatewayEmbedAliases(ctx)

	// Both infinity sets (§4.4): the migration-scoped parked set and the
	// backfill-scoped one (Pfad A/B oversize memos live independently of any
	// migration). Two single-index count(*) — cheap enough for a manual read.
	_ = h.pool.QueryRow(ctx,
		`SELECT count(*) FROM context_embed_failures
		 WHERE migration_id = $1::uuid AND next_attempt_at = 'infinity'`, id,
	).Scan(&v.InfinityMigration)
	_ = h.pool.QueryRow(ctx,
		`SELECT count(*) FROM context_embed_failures
		 WHERE migration_id IS NULL AND next_attempt_at = 'infinity'`,
	).Scan(&v.InfinityBackfill)

	if exact {
		var n int64
		if err := h.pool.QueryRow(ctx,
			`SELECT count(*) FROM context_blocks cb
			 WHERE cb.embedding IS NOT NULL AND cb.embedding_next IS NULL AND NOT cb.is_archived
			   AND NOT EXISTS (SELECT 1 FROM context_embed_failures f
			                   WHERE f.block_id = cb.id AND f.migration_id = $1::uuid
			                     AND f.next_attempt_at = 'infinity')`, id,
		).Scan(&n); err == nil {
			v.PendingExact = &n
		}
	}
	return v, nil
}

// arithmeticPending is the §6.3 hot-row-free pending: total − migrated − failed −
// skipped, floored at 0. NEVER a count(*) on context_blocks — the whole point of
// §6.3 is that the status surface must not scan the pending partial index (which
// holds ~10M entries for most of a migration).
func arithmeticPending(total, migrated, failed, skipped int64) int64 {
	p := total - migrated - failed - skipped
	if p < 0 {
		return 0
	}
	return p
}

// handleEmbedMigrationTransition drives the fixed-from CAS transition pause
// (running→paused). A migration in another status is refused with the status
// it is in (issue #666, point 1): the CAS alone answered "lost the race",
// which reads like a transient error, also for a migration in verifying that
// no retry would pause. A race the CAS does lose is answered the same way,
// with the status read after it; fail-closed, no silent no-op.
func (h *ManageHandler) handleEmbedMigrationTransition(w http.ResponseWriter, r *http.Request, req manageRequest, from, to embedmigration.Status) {
	ctx := r.Context()
	id, ok := h.resolveMigrationID(w, r, req)
	if !ok {
		return
	}
	cur, ok := h.loadMigrationStatus(w, r, req.Action, id)
	if !ok {
		return
	}
	if cur == from {
		err := embedmigration.Transition(ctx, h.pool, id, from, to)
		if errors.Is(err, embedmigration.ErrTransitionRaceLost) {
			if cur, ok = h.loadMigrationStatus(w, r, req.Action, id); !ok {
				return
			}
		}
		if err != nil && cur == from {
			// Transition is one UPDATE.
			embedMigrationMechErr(w, r, req.Action, err, statementOutcome(err))
			return
		}
		if err == nil {
			writeJSON(w, http.StatusOK, map[string]any{"success": true, "id": id, "status": string(to)})
			return
		}
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "id": id, "status": string(cur),
		"error": transitionStatusRefusal(req.Action, cur, from, to)})
}

// transitionStatusRefusal is the refusal of a fixed-from transition (pause)
// on a migration in another status: the status, the one transition the
// action makes, and for verifying and done what the operator asked the pause
// for (issue #666, point 1) — the confirm and the rollback hold the embed
// arms' rounds back themselves.
func transitionStatusRefusal(action string, cur, from, to embedmigration.Status) string {
	msg := fmt.Sprintf("%s: the migration is in status %s; %s takes a migration in status %s (%s → %s)",
		action, cur, strings.TrimPrefix(action, "embed-migration-"), from, from, to)
	switch cur {
	case embedmigration.StatusVerifying:
		msg += " — in verifying the arm drains the writes after the watermark until the confirm, and the confirm holds the embed arms' rounds back itself before its swap: confirm without a pause"
	case embedmigration.StatusDone:
		msg += " — a confirmed migration has no arm to pause; the rollback holds the embed arms' rounds back itself before its swap"
	}
	return msg
}

// handleEmbedMigrationResume transitions the active migration to running from
// its CURRENT status — the start (pending→running) and the resume
// (paused→running) share one action. Reads current, then CAS current→running;
// IsAllowedTransition rejects any other current status verbatim
// (ErrTransitionNotAllowed). started_at is stamped on the pending→running edge.
func (h *ManageHandler) handleEmbedMigrationResume(w http.ResponseWriter, r *http.Request, req manageRequest) {
	ctx := r.Context()
	id, ok := h.resolveMigrationID(w, r, req)
	if !ok {
		return
	}
	cur, ok := h.loadMigrationStatus(w, r, req.Action, id)
	if !ok {
		return
	}
	var opts []embedmigration.TransitionOption
	if cur == embedmigration.StatusPending {
		opts = append(opts, embedmigration.WithStartedAt())
	}
	if err := embedmigration.Transition(ctx, h.pool, id, cur, embedmigration.StatusRunning, opts...); err != nil {
		embedMigrationMechErr(w, r, req.Action, err, statementOutcome(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "id": id, "status": string(embedmigration.StatusRunning)})
}

// loadMigrationStatus reads one migration row's current status. ok=false with the
// HTTP error already written when the row is missing or the read fails; a
// failed read goes into action's line: nothing was written.
func (h *ManageHandler) loadMigrationStatus(w http.ResponseWriter, r *http.Request, action, id string) (embedmigration.Status, bool) {
	var cur string
	if err := h.pool.QueryRow(r.Context(),
		`SELECT status FROM context_embed_migrations WHERE id = $1::uuid`, id,
	).Scan(&cur); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "embed-migration: migration id not found"})
			return "", false
		}
		adminWriteFailed(r, "manage: "+action+" failed", err, writeRolledBack)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": err.Error()})
		return "", false
	}
	return embedmigration.Status(cur), true
}

// handleEmbedMigrationAbort transitions the active migration to aborted from its
// CURRENT status (allowed from pending/running/paused/verifying). abort_reason is
// mandatory (WithAbortReason → ErrReasonRequired when empty, surfaced verbatim).
// After the abort of the store's first migration it clears the vectors of
// another space than from_model's that a write beside the create left in the
// serving column (embedmigration.ClearUncheckedVectors); the answer counts
// them as unchecked_cleared, per model in unchecked_cleared_models, and those
// it did not get to as unchecked_left with a warning, as a failure of the step
// is one: the migration is aborted either way. An aborted migration named by
// its id repeats the step alone — the reason is not written again — and goes
// on where the last one stopped.
//
// The step runs to its end whatever the client does, as a confirmed purge
// does, and its answer goes out through the keepalive (query_keepalive.go):
// http.Server's WriteTimeout (120 s) is fixed when the request was read, a
// reverse proxy gives up on a silent answer sooner, and a column with vectors
// of two models at the target scale takes minutes. The keepalive bytes commit
// a 200 after its first interval, which is this answer's status from here on.
func (h *ManageHandler) handleEmbedMigrationAbort(w http.ResponseWriter, r *http.Request, req manageRequest) {
	ctx := r.Context()
	d := parseEmbedMigrationData(req)
	id, ok := h.resolveMigrationID(w, r, req)
	if !ok {
		return
	}
	cur, ok := h.loadMigrationStatus(w, r, req.Action, id)
	if !ok {
		return
	}
	if cur != embedmigration.StatusAborted {
		if err := embedmigration.Transition(ctx, h.pool, id, cur, embedmigration.StatusAborted,
			embedmigration.WithAbortReason(d.Reason)); err != nil {
			// A reason the database cannot store is the caller's mistake (issue
			// #505); the transition is one statement and wrote nothing.
			if writeCallerDataError(w, http.StatusBadRequest, err) {
				return
			}
			embedMigrationMechErr(w, r, req.Action, err, statementOutcome(err))
			return
		}
	}
	ka := armQueryKeepalive(ctx, w, true)
	defer ka.close()
	resp := map[string]any{"success": true, "id": id, "status": string(embedmigration.StatusAborted)}
	u, err := embedmigration.ClearUncheckedVectors(context.WithoutCancel(ctx), h.pool, id, h.abortSlice(ctx))
	if n := u.Total(); n > 0 {
		slog.Warn("manage: embed-migration-abort: vectors of another model than from_model cleared, their blocks are embedded again",
			"migration_id", id, "count", n, "models", u.Cleared, "left", u.Left)
		resp["unchecked_cleared"], resp["unchecked_cleared_models"] = n, u.Cleared
	}
	if u.Left > 0 {
		resp["unchecked_left"] = u.Left
	}
	repeat := " — repeat it: abort the same migration again by its id (" + id + ")"
	switch {
	case err != nil:
		how := "failed at its first look"
		if u.Found > 0 {
			how = fmt.Sprintf("failed after %d of %d", u.Total(), u.Found)
		}
		logRequestError(ctx, "manage: embed-migration-abort: the vectors a write beside the create may have left were not all looked for", "migration_id", id,
			"cleared", u.Total(), "found", u.Found, "error", err)
		resp["warnings"] = []string{"the migration is aborted; the step after it, which clears vectors of another model than from_model from the serving column, " +
			how + " (the server log has the error)" + repeat}
	case u.Left > 0:
		resp["warnings"] = []string{fmt.Sprintf("the migration is aborted; %d vector(s) of another model than from_model are still in the serving column: another write held their blocks, or wrote them meanwhile", u.Left) + repeat}
	}
	writeJSON(ka, http.StatusOK, resp)
}

// abortSlice is the number of blocks one transaction of the abort's clearing
// takes: the default of the migration's own bound for the blocks of one step
// (embed_migration.batch_per_cycle), or the setting where it is lower. A
// higher setting lets the embed calls of one cycle go on for longer; here it
// would only hold the backend writes back for longer, and the create, the swap
// and the register give up on that lock after 5 s: a cleared block costs a
// millisecond or more, as every index of the table takes the new row version.
func (h *ManageHandler) abortSlice(ctx context.Context) int {
	n := config.Defaults().EmbedMigration.BatchPerCycle
	if h.cfg != nil {
		if set := h.cfg.SnapshotForTenant(ctx, backends.GlobalScope).EmbedMigration.BatchPerCycle; set > 0 {
			n = min(n, set)
		}
	}
	return n
}

// handleEmbedMigrationConfirm runs the cutover (events.ConfirmEmbedMigration) and
// returns the operator payload: visibility_loss, post-watermark transient, sweep
// count, memos re-homed, flipped backends (§4.8 Restmengen).
func (h *ManageHandler) handleEmbedMigrationConfirm(w http.ResponseWriter, r *http.Request, req manageRequest) {
	ctx := r.Context()
	id, ok := h.resolveMigrationID(w, r, req)
	if !ok {
		return
	}
	// The endpoint probe again, right before the swap (H1b): the target and
	// model of the migration row, read when the confirm's preflight passed.
	probe := events.WithEndpointProbes(func(ctx context.Context) ([]*embedmigration.EndpointProbe, error) {
		var toBackend, fromModel, toModel string
		if err := h.pool.QueryRow(ctx,
			`SELECT to_backend, from_model, to_model FROM context_embed_migrations WHERE id = $1::uuid`, id,
		).Scan(&toBackend, &fromModel, &toModel); err != nil {
			return nil, err
		}
		ref, err := embedmigration.ReadReference(ctx, h.pool, id)
		if err != nil {
			return nil, err
		}
		return h.endpointProbes(ctx, toBackend, fromModel, toModel, storedWhole, ref)
	})
	opts := []events.ConfirmOption{probe}
	d := parseEmbedMigrationData(req)
	if d.SameWeights {
		opts = append(opts, events.WithSameWeights())
	}
	if d.ConfirmGatewayConsumers {
		opts = append(opts, events.WithGatewayConsumersConfirmed())
	}
	if d.ConfirmTenantEmbedRows {
		opts = append(opts, events.WithTenantEmbedRowsConfirmed())
	}
	res, err := events.ConfirmEmbedMigration(ctx, h.pool, h.backendPool, id, opts...)
	if err != nil {
		embedMigrationMechErr(w, r, req.Action, err, cutoverOutcome(res != nil, err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":                true,
		"id":                     res.MigrationID,
		"from_model":             res.FromModel,
		"to_model":               res.ToModel,
		"visibility_loss":        res.VisibilityLoss,
		"post_watermark_pending": res.PostWatermarkPending,
		"sweep_cleared":          res.SweepCleared,
		"memos_copied":           res.MemosCopied,
		"flipped_backends":       res.FlippedBackends,
		"endpoint_probe":         firstProbe(res.EndpointProbes),
		"endpoint_probes":        res.EndpointProbes,
		"gateway_aliases":        res.GatewayAliases,
		"tenant_embed_rows":      res.TenantEmbedRows,
		"centroids_cleared":      res.CentroidsCleared,
		"next_steps":             nonNilSteps(res.NextSteps),
	})
}

// handleEmbedMigrationRollback runs the post-cutover rollback
// (events.RollbackEmbedMigration) — rollback_reason mandatory, surfaced verbatim
// when absent (ErrRollbackReasonRequired, refused before any write).
func (h *ManageHandler) handleEmbedMigrationRollback(w http.ResponseWriter, r *http.Request, req manageRequest) {
	ctx := r.Context()
	d := parseEmbedMigrationData(req)
	id, defaulted, ok := h.resolveConfirmedMigrationID(w, r, req)
	if !ok {
		return
	}
	res, err := events.RollbackEmbedMigration(ctx, h.pool, h.backendPool, id, d.Reason)
	if err != nil {
		embedMigrationMechErr(w, r, req.Action, defaultedIDError(err, id, defaulted), cutoverOutcome(res != nil, err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":           true,
		"id":                res.MigrationID,
		"from_model":        res.FromModel,
		"to_model":          res.ToModel,
		"sweep_cleared":     res.SweepCleared,
		"flipped_backends":  res.FlippedBackends,
		"warnings":          res.Warnings,
		"centroids_cleared": res.CentroidsCleared,
		"next_steps":        nonNilSteps(res.NextSteps),
	})
}

// nonNilSteps renders an absent next step as [] on the wire, never null.
func nonNilSteps(steps []string) []string {
	if steps == nil {
		return []string{}
	}
	return steps
}

// handleEmbedMigrationCleanup drops the _old rollback anchor
// (events.CleanupEmbedMigration) — operator-explicit, after which the way back is
// a new migration in the opposite direction (§4.10).
func (h *ManageHandler) handleEmbedMigrationCleanup(w http.ResponseWriter, r *http.Request, req manageRequest) {
	ctx := r.Context()
	id, defaulted, ok := h.resolveConfirmedMigrationID(w, r, req)
	if !ok {
		return
	}
	if err := events.CleanupEmbedMigration(ctx, h.pool, id); err != nil {
		// One labeled bracket after read-only checks.
		embedMigrationMechErr(w, r, req.Action, defaultedIDError(err, id, defaulted), writeOutcome(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "id": id, "cleaned": true})
}

// handleEmbedMigrationPurge nulls leftover embedding_next data
// (embedmigration.Purge) — fail-closed while any non-terminal migration exists.
func (h *ManageHandler) handleEmbedMigrationPurge(w http.ResponseWriter, r *http.Request) {
	cleared, err := embedmigration.Purge(r.Context(), h.pool, 0)
	if err != nil {
		// Each batch is one UPDATE that commits on its own: cleared counts
		// what earlier batches wrote (a cut-off read before the first one
		// says unknown, the safe side).
		outcome := statementOutcome(err)
		if cleared > 0 {
			outcome = writeCommitted
		}
		embedMigrationMechErr(w, r, "embed-migration-purge", err, outcome)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "cleared": cleared})
}

// embedFailuresDefaultLimit / embedFailuresMaxLimit bound the admin-only failures
// list read (§5 Bruchpfad 10).
const (
	embedFailuresDefaultLimit = 50
	embedFailuresMaxLimit     = 500
)

// handleEmbedMigrationFailures reads context_embed_failures (server-admin-only,
// §5 Bruchpfad 10) newest-parked-first. last_error is already normalized in the
// worker, so no content leaks; the table stays admin-only for its block-ID
// dimension. Optional data.migration_id-free — the list spans both regimes.
func (h *ManageHandler) handleEmbedMigrationFailures(w http.ResponseWriter, r *http.Request, req manageRequest) {
	d := parseEmbedMigrationData(req)
	limit := d.Limit
	if limit <= 0 {
		limit = embedFailuresDefaultLimit
	}
	if limit > embedFailuresMaxLimit {
		limit = embedFailuresMaxLimit
	}
	rows, err := h.pool.Query(r.Context(),
		`SELECT block_id::text, migration_id::text, attempts, last_error, last_class,
		        next_attempt_at::text, first_seen
		 FROM context_embed_failures
		 ORDER BY next_attempt_at DESC, first_seen DESC
		 LIMIT $1`, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": err.Error()})
		return
	}
	defer rows.Close()

	out := []embedFailureRow{}
	for rows.Next() {
		var fr embedFailureRow
		if err := rows.Scan(&fr.BlockID, &fr.MigrationID, &fr.Attempts, &fr.LastError,
			&fr.LastClass, &fr.NextAttemptAt, &fr.FirstSeen); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": err.Error()})
			return
		}
		out = append(out, fr)
	}
	if rows.Err() != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": rows.Err().Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "failures": out, "count": len(out)})
}

// The serving model of a store on the manage surface (issues #669 and #702):
// embed-migration-serving names a registered, calibrated model the serving
// one while no vector is stored, or while every stored vector carries the
// model's label or is a tenant's own (embedmigration.NameServing), so an installation on another
// model than qwen3-embedding-8b decides with its own values, not with the
// ones ctx ships — from the first vector on, or from the naming on when a
// block came first. Server-admin like the rest of the embed-migration family:
// the pointer decides for the whole vector space, every tenant's blocks
// included.
package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/instances"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/store"
)

// embedModelServingData is the req.Data of embed-migration-serving.
type embedModelServingData struct {
	ModelKey string `json:"model_key"`
	// ConfirmTenantEmbedRows is the operator's statement that vectors of
	// another model that tenants' own embed rows wrote may stay
	// (embedmigration.ErrNameServingTenantVectors), as on the confirm.
	ConfirmTenantEmbedRows bool `json:"confirm_tenant_embed_rows"`
}

// errNameServingRowsOff refuses a model an enabled _global embed row does
// not embed with: from the commit on every vector the row stores would be
// refused (store.ErrServingSpaceMoved), and the row could not be written
// again as it is (embedSpaceRefusals). The rows are read under the lock on
// context_backends (embedRowsOffSpace, the create's check of from_model).
var errNameServingRowsOff = errors.New("embed-migration-serving: an enabled _global embed row embeds with another model, without an equivalence proof that names this one — " +
	"once it serves, every vector the row stores would be refused; move the row to the model or disable it first")

// errNameServingProbe refuses a model a row that embeds with it does not
// answer as the model's register row says (embed.ErrRegisterDimensions: the
// endpoint serves another model under the name), or does not answer.
var errNameServingProbe = errors.New("embed-migration-serving: a row that embeds with the model does not answer it as its register row says")

// errNameServingCosineEnv refuses a naming while an environment variable of
// this instance (config.CosineEnvOverrides) or of another one connected to
// the database (package instances) sets a cosine-scale key, as the confirm
// does (events.ErrConfirmCosineEnv): such a value is bound to no
// model, and once one is named a value of its space belongs in a settings row
// stamped with it.
var errNameServingCosineEnv = errors.New("embed-migration-serving: an environment variable sets a cosine of the embedding model's space, bound to no model — " +
	"write the value as a setting (ctx settings set <key> <value>: it is bound to the serving model) and remove the variable on every instance, then name the model")

// errNameServingOlderInstance refuses a naming beside a ctxd of a release that
// does not say what it is (package instances, issues #706 and #651), as the
// confirm does (events.ErrConfirmOlderInstance): its guard batch does not take
// the round lock, and one of a release before the serving model decides with
// the values of before on the vectors of the model named here.
var errNameServingOlderInstance = errors.New("embed-migration-serving: another ctxd of an older release is connected to this database — " +
	"its guard may decide with the values of before the naming; stop it, then name the model (a session a lost host left behind ends with SELECT pg_terminate_backend(<pid>))")

// errNameServingArmsBusy is events.ErrCutoverArmsBusy in the naming's words.
var errNameServingArmsBusy = errors.New("embed-migration-serving: a round of the embed arms or a guard batch still held its blocks when the wait for it ended — nothing was written and no new round started meanwhile; run it again")

// servingProbeText is what the naming embeds on each row that embeds with
// the model: a fixed document that carries no block's content.
const servingProbeText = "ctx serving model probe: one fixed document, embedded as a block is embedded, must answer with the register row's length."

// servingBeforeWriteHook runs in a naming with every lock held, after the
// checks and before the pointer is written — a test seam; nil in production.
var servingBeforeWriteHook func()

// embedServingTypeRow is a block-type row that sets its own guard threshold:
// it counts while the model serves only when the row was written under it
// (blocktype.Set.GuardThresholds); otherwise the model's calibration answers
// for the type.
type embedServingTypeRow struct {
	Scope              string   `json:"scope"`
	Name               string   `json:"name"`
	ThresholdDuplicate *float64 `json:"threshold_duplicate"`
	ThresholdReview    *float64 `json:"threshold_review"`
	WrittenUnder       string   `json:"written_under"`
	Applies            bool     `json:"applies"`
}

// embedServingSettingRow is a settings row of a cosine-scale key
// (config.CosineScaleKeys): it counts while the model serves only when it
// was written under it (settings.bindCosineRows); otherwise the key falls
// back to the next scope's row written under it, else to its environment
// value or default.
type embedServingSettingRow struct {
	Key          string `json:"key"`
	Scope        string `json:"scope"`
	WrittenUnder string `json:"written_under"`
	Applies      bool   `json:"applies"`
}

// embedServingGuardKept is what the guard decided while no model was named,
// with the values then in effect, and keeps after the naming (issue #702):
// the blocks archived as duplicates (archived_dup, the LLM verdict's
// archived_verdict; a person's archive of a flagged block is archived_dup as
// well) and the live blocks flagged for review (the statuses guard-list
// shows). The naming decides none of them again. Read from the block
// counters (migration 170), as guard-stats reads them: no row of
// context_blocks is read, however many blocks are archived.
type embedServingGuardKept struct {
	ArchivedDups int64 `json:"archived_dups"`
	Flagged      int64 `json:"flagged"`
}

// servingGuardKeptSQL counts embedServingGuardKept over every scope.
const servingGuardKeptSQL = `SELECT
		COALESCE(sum(c.n) FILTER (WHERE c.guard_status IN ('archived_dup', '` + store.GuardStatusArchivedVerdict + `')), 0)::bigint,
		COALESCE(sum(c.n) FILTER (WHERE NOT c.is_archived AND c.guard_status IN ('needs_review', 'near_duplicate', 'possible_duplicate')), 0)::bigint
	  FROM ` + store.BlockCountRowsSQL + ` c`

// handleEmbedMigrationServing names the serving model of a store without
// vectors, or of one whose vectors all carry the model's label (or are a
// tenant's own, with confirm_tenant_embed_rows). It checks
// first without a lock (embedmigration.CheckNameServing), so a refusal comes
// with its own reason before any wire call; a model that serves already is
// only shown — nothing is probed, locked or written. Then it refuses an
// environment value of a cosine-scale key and an instance of an older release
// (servingInstancesFit), probes every enabled _global row
// that embeds with the model (servingProbes), and runs
// embedmigration.NameServing in one transaction after the locks it wants held
// (holdForNaming), with the embed rows checked under them. It answers the values that decide while
// the model serves: its calibration and every type and settings row that
// sets a cosine, with whether it counts; and, when it wrote, the vectors of
// the model it found (stored_vectors), those tenants' rows wrote under
// another (tenant_vectors), the centroids it deleted (centroids_cleared, with
// next_steps) and what the guard decided before with the values then in
// effect (guard_decisions_kept). The register's NOTIFY
// reloads the settings of every instance; the guard and every write read the
// pointer in their own transaction.
func (h *ManageHandler) handleEmbedMigrationServing(w http.ResponseWriter, r *http.Request, req manageRequest) {
	ctx := r.Context()
	var d embedModelServingData
	if msg := decodeStrict(req.Data, &d); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "embed-migration-serving: " + msg})
		return
	}
	if d.ModelKey == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "embed-migration-serving: model_key is required"})
		return
	}
	res, err := embedmigration.CheckNameServing(ctx, h.pool, d.ModelKey, d.ConfirmTenantEmbedRows)
	var probed []string
	var types []embedServingTypeRow
	var sets []embedServingSettingRow
	var kept embedServingGuardKept
	switch {
	case err != nil:
	case !res.Changed:
		types, sets, err = servingValuesRead(ctx, h.pool, d.ModelKey)
	default:
		if err = servingInstancesFit(ctx, h.pool); err != nil {
			break
		}
		if probed, err = h.servingProbes(ctx, d.ModelKey); err != nil {
			break
		}
		err = pgxdb.Write(ctx, h.pool, pgxdb.Stages{Begin: "embed serving: begin", Commit: "embed serving: commit"}, func(tx pgx.Tx) error {
			err := holdForNaming(ctx, tx)
			if err != nil {
				return err
			}
			if res, err = embedmigration.NameServing(ctx, tx, d.ModelKey, d.ConfirmTenantEmbedRows, func(tx pgx.Tx) error {
				off, err := embedRowsOffSpace(ctx, tx, d.ModelKey)
				if err != nil {
					return err
				}
				if len(off) > 0 {
					return fmt.Errorf("%w: %s", errNameServingRowsOff, strings.Join(off, "; "))
				}
				if servingBeforeWriteHook != nil {
					servingBeforeWriteHook()
				}
				return nil
			}); err != nil {
				return err
			}
			if types, sets, err = servingValuesRead(ctx, tx, d.ModelKey); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, servingGuardKeptSQL).Scan(&kept.ArchivedDups, &kept.Flagged); err != nil {
				return fmt.Errorf("embed serving: read the guard's decisions of before: %w", err)
			}
			return nil
		})
		err = embedmigration.NameLockHolders(ctx, h.pool, err)
	}
	if err != nil {
		switch {
		case errors.Is(err, embedmigration.ErrServingModelNotRegistered):
			writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": err.Error()})
		case errors.Is(err, embedmigration.ErrNameServingNotCalibrated),
			errors.Is(err, embedmigration.ErrNameServingOtherNamed),
			errors.Is(err, embedmigration.ErrNameServingMigrationActive),
			errors.Is(err, embedmigration.ErrNameServingMigrationNames),
			errors.Is(err, embedmigration.ErrNameServingVectorsOfAnother),
			errors.Is(err, embedmigration.ErrNameServingMigrationColumns),
			errors.Is(err, embedmigration.ErrNameServingTenantVectors),
			errors.Is(err, errNameServingArmsBusy),
			errors.Is(err, errNameServingCosineEnv),
			errors.Is(err, errNameServingOlderInstance),
			errors.Is(err, errNameServingRowsOff),
			errors.Is(err, errNameServingProbe):
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
		default:
			writeAdminFailure(w, r, "manage: "+req.Action+" failed", err, statementOutcome(err), err.Error())
		}
		return
	}
	if types == nil {
		types = []embedServingTypeRow{}
	}
	if sets == nil {
		sets = []embedServingSettingRow{}
	}
	resp := map[string]any{"success": true, "model": res.Model, "changed": res.Changed,
		"calibration": res.Calibration, "type_thresholds": types, "cosine_settings": sets}
	if res.Changed {
		resp["probed_backends"] = probed
		resp["stored_vectors"] = res.Vectors
		if len(res.TenantVectors) > 0 {
			resp["tenant_vectors"] = res.TenantVectors
		}
		resp["centroids_cleared"] = res.CentroidsCleared
		resp["next_steps"] = nonNilSteps(events.CentroidNextSteps("the naming", res.CentroidsCleared))
		resp["guard_decisions_kept"] = kept
	}
	if res.Unreadable != nil {
		resp["calibration_unreadable"] = res.Unreadable.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

// holdForNaming takes what embedmigration.NameServing wants held before it: the
// rounds and guard batches in flight ended, the stamp gate, the backend rows;
// then it looks at the other instances once more, since the probes and the
// wait leave time for one to start.
func holdForNaming(ctx context.Context, tx pgx.Tx) error {
	if err := events.HoldEmbedArmRounds(ctx, tx); err != nil {
		return namingArmsBusy(err)
	}
	if err := embedmigration.HoldStamps(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE context_backends IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return fmt.Errorf("embed serving: lock context_backends: %w", embedmigration.LockWait("context_backends", embedmigration.ModeShareRowExclusive, err))
	}
	return servingInstancesFit(ctx, tx)
}

// namingArmsBusy puts events.ErrCutoverArmsBusy into the naming's words and
// keeps the lock wait in it, by which the answer names the holder.
func namingArmsBusy(err error) error {
	var wait *embedmigration.LockWaitError
	if errors.Is(err, events.ErrCutoverArmsBusy) && errors.As(err, &wait) {
		return fmt.Errorf("%w: %w", errNameServingArmsBusy, wait)
	}
	return err
}

// servingInstancesFit refuses a naming while a value of a cosine-scale key
// comes from the environment of this instance or of another one connected to
// the database, and beside an instance of an older release.
func servingInstancesFit(ctx context.Context, q pgxdb.Querier) error {
	if vars := config.CosineEnvOverrides(); len(vars) > 0 {
		return fmt.Errorf("%w (%s)", errNameServingCosineEnv, strings.Join(vars, ", "))
	}
	o, err := instances.ReadOthers(ctx, q)
	switch {
	case err != nil:
		return fmt.Errorf("embed-migration-serving: %w", err)
	case len(o.CosineEnv) > 0:
		return fmt.Errorf("%w (%s)", errNameServingCosineEnv, strings.Join(o.CosineEnv, "; "))
	case len(o.Older) > 0:
		return fmt.Errorf("%w (%s)", errNameServingOlderInstance, strings.Join(o.Older, "; "))
	}
	return nil
}

// servingProbes embeds servingProbeText on every enabled _global row whose
// embed or dream-embed role resolves to model, as a block is embedded
// (admittedDocumentEmbed: the model's document prefix, the answer held
// against the register row's length, cut, normalized, quality-gated), after
// a pool reload so the register row and a row written on another instance a
// moment ago are in the snapshot. It names the rows probed, none when no row
// embeds with the model yet. An early answer, not the gate: every embed call
// holds its answer against the register row the same way, so a row written
// after the probe stores no vector of another length either; which weights
// answer under the name, no probe tells without a vector to compare with
// (the confirm's probe compares two names on one endpoint).
func (h *ManageHandler) servingProbes(ctx context.Context, model string) ([]string, error) {
	if h.backendPool == nil {
		return nil, errors.New("embed-migration-serving: no backend pool")
	}
	if err := h.backendPool.Reload(ctx); err != nil {
		return nil, fmt.Errorf("embed-migration-serving: pool reload: %w", err)
	}
	probed := []string{}
	for _, b := range h.backendPool.Snapshot() {
		if !b.Enabled || (b.Scope != backends.GlobalScope && b.Scope != "") {
			continue
		}
		if _, models := embedRolesOf(&b); !slices.Contains(models, model) {
			continue
		}
		pctx, cancel := context.WithTimeout(ctx, endpointProbeTimeout)
		b.Model = model
		_, err := h.admittedDocumentEmbed(pctx, b, servingProbeText)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("%w (%s: %w)", errNameServingProbe, b.Name, err)
		}
		probed = append(probed, b.Name)
	}
	return probed, nil
}

// servingValuesRead reads, in the naming's transaction (or on the pool for a
// model that serves already), every type row that sets a guard threshold and
// every settings row of a cosine-scale key, each with the model it was
// written under and whether it counts while model serves.
func servingValuesRead(ctx context.Context, q embedmigration.Querier, model string) ([]embedServingTypeRow, []embedServingSettingRow, error) {
	rows, err := q.Query(ctx, `SELECT scope, name,
		       (config->'guard'->>'threshold_duplicate')::float8, (config->'guard'->>'threshold_review')::float8,
		       COALESCE(metadata->>'embed_model', '')
		  FROM context_block_types
		 WHERE config->'guard' ? 'threshold_duplicate' OR config->'guard' ? 'threshold_review'
		 ORDER BY scope, name`)
	if err != nil {
		return nil, nil, fmt.Errorf("embed serving: read the type thresholds: %w", err)
	}
	var types []embedServingTypeRow
	for rows.Next() {
		var t embedServingTypeRow
		if err := rows.Scan(&t.Scope, &t.Name, &t.ThresholdDuplicate, &t.ThresholdReview, &t.WrittenUnder); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("embed serving: read the type thresholds: %w", err)
		}
		t.Applies = t.WrittenUnder == model
		types = append(types, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("embed serving: read the type thresholds: %w", err)
	}
	rows, err = q.Query(ctx, `SELECT key, scope, COALESCE(metadata->>'embed_model', '') FROM context_settings
		 WHERE key = ANY($1::text[]) ORDER BY key, scope`, config.CosineScaleKeys())
	if err != nil {
		return nil, nil, fmt.Errorf("embed serving: read the cosine-scale settings: %w", err)
	}
	defer rows.Close()
	var sets []embedServingSettingRow
	for rows.Next() {
		var s embedServingSettingRow
		if err := rows.Scan(&s.Key, &s.Scope, &s.WrittenUnder); err != nil {
			return nil, nil, fmt.Errorf("embed serving: read the cosine-scale settings: %w", err)
		}
		s.Applies = s.WrittenUnder == model
		sets = append(sets, s)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("embed serving: read the cosine-scale settings: %w", err)
	}
	return types, sets, nil
}

package guard

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/store"
)

// The guard's thresholds and the serving embedding model (migration 202).
//
// A duplicate threshold is a cosine of one model's space. The guard batch,
// the LLM verdict pass and the verify gate's guard stage bind the block-type
// Set to the model whose vectors the serving column holds before they
// resolve a threshold (blocktype.Set.BindGuard): its calibration answers,
// and a type's own threshold counts only for the model its row was stamped
// with. A model without calibration decides nothing: the blocks wait until
// an operator writes one.

// BindServing reads the serving pointer and its model's calibration
// (embedmigration.ReadServing, one statement on q) and returns set bound to
// them, with the labels of the vectors in the model's space
// (ServingLabels). Without a pointer the Set resolves as before migration
// 202, and the labels play no part.
func BindServing(ctx context.Context, q embedmigration.Querier, set *blocktype.Set) (*blocktype.Set, error) {
	s, err := embedmigration.ReadServing(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("guard: serving model: %w", err)
	}
	if s.Unreadable != nil {
		warnUnreadable(s.Model, s.Unreadable)
	}
	b := blocktype.GuardBinding{Model: s.Model}
	if s.Calibration != nil {
		b.Calibration = s.Calibration.Guard
	}
	if s.Model != "" {
		if b.Labels, err = ServingLabels(ctx, q, s.Model); err != nil {
			return nil, err
		}
	}
	return set.BindGuard(b), nil
}

// servingAliasesSQL names the models whose vectors lie in the space of the
// model $1 by an equivalence proof on a _global backend row ($2): the
// probe's metadata.embed_equivalence_proof measured model against ref_model
// $1, behind embed_equivalence_verified — backends.Backend.EquivalenceProvenAs
// read in SQL. A row with such a proof writes into the serving column under
// its own model name (store.EmbeddingSourceOf, checkServingSpace), so those
// names label vectors of the serving space. Enabled or not: a proof is about
// the vectors the row wrote, which stay when it is disabled. A tenant's row
// is left out: its tenant's writes are not held to the serving space
// (store.EmbeddingSource.tenant), and one tenant's rows do not decide which
// labels count for every scope. Only a server-admin's equivalence probe
// writes the proof (handler checkEmbedEquivalenceClaim).
const servingAliasesSQL = `SELECT DISTINCT metadata->'embed_equivalence_proof'->>'model' FROM context_backends
	WHERE scope = $2
	  AND metadata->'embed_equivalence_verified' = 'true'::jsonb
	  AND metadata->'embed_equivalence_proof'->>'ref_model' = $1
	  AND COALESCE(metadata->'embed_equivalence_proof'->>'model', '') NOT IN ('', $1)
	ORDER BY 1`

// ServingLabels returns the embed_model labels whose vectors lie in model's
// space: model first, then the models a _global row's equivalence proof
// measured against it (servingAliasesSQL), sorted. The guard compares only
// vectors carrying one of them while model serves (issue #651, point 1).
func ServingLabels(ctx context.Context, q embedmigration.Querier, model string) ([]string, error) {
	rows, err := q.Query(ctx, servingAliasesSQL, model, store.GlobalScope)
	if err != nil {
		return nil, fmt.Errorf("guard: serving labels: %w", err)
	}
	defer rows.Close()
	labels := []string{model}
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			return nil, fmt.Errorf("guard: serving labels: %w", err)
		}
		labels = append(labels, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("guard: serving labels: %w", err)
	}
	return labels, nil
}

// BindingLog logs one consumer's binding when it changes — once per model and
// state, not once per batch: a pause for a missing calibration lasts until an
// operator writes one, and the guard comes back every tick.
type BindingLog struct {
	last atomic.Pointer[string]
}

// batchBindingLog is the guard batch's.
var batchBindingLog BindingLog

// Note logs the binding of set for consumer when it differs from the last one
// noted: a WARN for a model without calibration, an INFO naming the types
// whose own thresholds were set under another model and do not count. Nothing
// for a Set no model is bound to (as before 202).
func (l *BindingLog) Note(consumer string, set *blocktype.Set) {
	model := set.GuardServingModel()
	state := model
	if !set.GuardCalibrated() {
		state += "\x00uncalibrated"
	}
	if prev := l.last.Swap(&state); prev != nil && *prev == state {
		return
	}
	switch {
	case !set.GuardCalibrated():
		slog.Warn("guard: the serving embedding model has no calibration — no verdict and no archive until one is written; the blocks wait",
			"consumer", consumer, "model", model,
			"remedy", "ctx admin embed-migration calibrate <model> --file <calibration.json> (docs/operations.md, migration 202)")
	case model != "":
		slog.Info("guard: thresholds bound to the serving embedding model",
			"consumer", consumer, "model", model,
			"types_with_thresholds_of_another_model", set.GuardUnboundTypes())
	}
}

// unreadableSeen holds the last unreadable calibration warned about, per
// process: the batch and the verdict pass bind every tick.
var unreadableSeen atomic.Pointer[string]

// warnUnreadable logs a serving model's calibration that does not read, once
// per model and reason: the model counts as uncalibrated, nothing is decided.
func warnUnreadable(model string, err error) {
	key := model + "\x00" + err.Error()
	if prev := unreadableSeen.Swap(&key); prev != nil && *prev == key {
		return
	}
	slog.Warn("guard: the serving embedding model's calibration does not read — the model counts as uncalibrated, nothing is decided until it is written again",
		"model", model, "error", err,
		"remedy", "ctx admin embed-migration calibrate <model> --file <calibration.json> (docs/operations.md, migration 202)")
}

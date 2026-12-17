package guard

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/embedmigration"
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
// them. Without a pointer the Set resolves as before migration 202.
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
	return set.BindGuard(b), nil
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

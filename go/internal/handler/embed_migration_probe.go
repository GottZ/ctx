// The endpoint probe of the re-embed migration (review finding H1b) on the
// operator surface: create runs it before it writes the migration row,
// status shows it while a migration is active, confirm runs it again right
// before the swap (events.WithEndpointProbe). Its wire calls go through this
// handler's dispatch admission, like the equivalence probe's.
package handler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/embedmigration"
)

// endpointProbeTimeout bounds one probe (three wire calls of one short text).
const endpointProbeTimeout = 60 * time.Second

// endpointProbe runs embedmigration.ProbeEndpoint for a migration to toModel
// on the _global row toBackend: the new name and the old name, both on that
// row — the old name is the model the row resolves for its embed role, the
// one its endpoint serves for the query path (fromModel when it resolves
// none). The head of the embed chain may be another endpoint (review finding
// M3): its refusal of the old name, or another quantization of the old model
// there, said nothing about the target. The row comes from this instance's
// pool snapshot; a target the snapshot does not hold yet (a row written a
// moment ago, its NOTIFY not seen) reloads the pool once.
func (h *ManageHandler) endpointProbe(ctx context.Context, toBackend, fromModel, toModel string) (*embedmigration.EndpointProbe, error) {
	if h.backendPool == nil {
		return nil, errors.New("embed-migration: endpoint probe: no backend pool")
	}
	target := globalRowNamed(h.backendPool.Snapshot(), toBackend)
	if target == nil {
		if err := h.backendPool.Reload(ctx); err != nil {
			return nil, fmt.Errorf("embed-migration: endpoint probe: pool reload: %w", err)
		}
		if target = globalRowNamed(h.backendPool.Snapshot(), toBackend); target == nil {
			return nil, fmt.Errorf("embed-migration: endpoint probe: backend %q is not a _global row of the pool", toBackend)
		}
	}
	targetModel := target.ModelFor(embedmigration.ModelMapKeyEmbedNext).Model
	if targetModel == "" {
		targetModel = toModel
	}
	refModel := target.ModelFor(backends.RoleEmbed).Model
	if refModel == "" {
		refModel = fromModel
	}
	pctx, cancel := context.WithTimeout(ctx, endpointProbeTimeout)
	defer cancel()
	return embedmigration.ProbeEndpoint(pctx, *target, targetModel, *target, refModel, h.admittedRawEmbed)
}

// globalRowNamed is the _global (or unscoped) row of the snapshot named name.
func globalRowNamed(rows []backends.Backend, name string) *backends.Backend {
	for i := range rows {
		if rows[i].Name == name && (rows[i].Scope == backends.GlobalScope || rows[i].Scope == "") {
			b := rows[i]
			return &b
		}
	}
	return nil
}

// admittedRawEmbed is one raw embed call (no prefix, no cut) under this
// handler's admission — the probe's wire call.
func (h *ManageHandler) admittedRawEmbed(ctx context.Context, b backends.Backend, model, text string) ([]float32, error) {
	if h.admitter == nil {
		return nil, errAdmitterNotWired
	}
	lease, runCtx, err := h.admitter.Acquire(ctx, dispatch.Request{
		Target:     dispatch.Target{Origin: b.Host},
		Class:      dispatch.ClassInteractive,
		Role:       backends.RoleEmbed,
		DeadlineIn: endpointProbeTimeout,
	})
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	vecs, _, err := embed.EmbedRaw(runCtx, b, model, []string{text}, 0, 0)
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

// probeRefusal turns a probe result into create's refusal: an error of the
// probe itself, or an endpoint that answers both names with one model.
func probeRefusal(p *embedmigration.EndpointProbe, err error) error {
	if err != nil {
		return fmt.Errorf("%w: %w", embedmigration.ErrEndpointProbeFailed, err)
	}
	if !p.Distinct {
		return fmt.Errorf("%w (%s: %s)", embedmigration.ErrEndpointServesOneModel, p.Target, p.Verdict)
	}
	return nil
}

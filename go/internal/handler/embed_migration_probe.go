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
// row — the old name is the model the row resolves for the first embed role
// it carries (embed, else dream-embed: the one its endpoint serves today;
// ModelFor(embed) on a dream-embed-only row falls back to 'default', PR #638
// review), fromModel for a row with neither. The head of the embed chain may be another endpoint (review finding
// M3): its refusal of the old name, or another quantization of the old model
// there, said nothing about the target. The row comes from this instance's
// pool snapshot, and the new name is its explicit embed_next row (review
// finding N3: ModelFor falls back to 'default', the old model, and the probe
// compared the old model with itself). A target the snapshot does not hold
// yet, or holds without its arming to toModel (a write a moment ago, its
// NOTIFY not seen), reloads the pool once; still missing, the probe refuses
// with the way out — create checked the row by name, and the confirm probes
// it by that name (to_backend).
func (h *ManageHandler) endpointProbe(ctx context.Context, toBackend, fromModel, toModel string) (*embedmigration.EndpointProbe, error) {
	if h.backendPool == nil {
		return nil, errors.New("embed-migration: endpoint probe: no backend pool")
	}
	target := globalRowNamed(h.backendPool.Snapshot(), toBackend)
	if target == nil || target.ModelMap[embedmigration.ModelMapKeyEmbedNext].Model != toModel {
		if err := h.backendPool.Reload(ctx); err != nil {
			return nil, fmt.Errorf("embed-migration: endpoint probe: pool reload: %w", err)
		}
		target = globalRowNamed(h.backendPool.Snapshot(), toBackend)
	}
	if target == nil {
		return nil, fmt.Errorf("embed-migration: endpoint probe: the migration's to_backend %q is not a _global row of the pool — "+
			"the probe tests the target by that name: rename the row back, or abort the migration and create it again for the row's new name", toBackend)
	}
	targetModel := target.ModelMap[embedmigration.ModelMapKeyEmbedNext].Model
	if targetModel != toModel {
		return nil, fmt.Errorf("embed-migration: endpoint probe: the migration's to_backend %q arms embed_next with %q, not with %q — "+
			"the probe tests the new model on that row: arm it again (\"embed_next\": {\"model\": %q}), or abort the migration and create it again for the row that carries the arming",
			toBackend, targetModel, toModel, toModel)
	}
	refModel := embedmigration.ProbeReferenceModel(target, fromModel)
	pctx, cancel := context.WithTimeout(ctx, endpointProbeTimeout)
	defer cancel()
	p, err := embedmigration.ProbeEndpoint(pctx, *target, targetModel, *target, refModel, h.admittedRawEmbed)
	if err != nil {
		return nil, err
	}
	p.TargetID, p.TargetHost, p.TargetProtocol = target.ID, target.Host, string(target.Protocol)
	return p, nil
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
// probe itself, or an endpoint that does not answer as the migration expects
// (EndpointProbe.Refuse: two models, or one under sameWeights).
func probeRefusal(p *embedmigration.EndpointProbe, err error, sameWeights bool) error {
	if err != nil {
		return fmt.Errorf("%w: %w", embedmigration.ErrEndpointProbeFailed, err)
	}
	return p.Refuse(sameWeights)
}

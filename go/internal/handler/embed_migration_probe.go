// The endpoint probe of the re-embed migration (review finding H1b) on the
// operator surface: create runs it before it writes the migration row,
// status shows it while a migration is active, confirm runs it again right
// before the swap (events.WithEndpointProbes). Its wire calls go through this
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

// endpointProbes runs embedmigration.ProbeEndpoint on every row that can
// supply the migration's vectors (embedmigration.MigrationVectorRows, PR #638
// review and review finding M3 (c)): the head of the arm's chain is whichever
// of them has the highest priority and is not cooled down, not necessarily
// to_backend, and a row that answers to_model's name with the old model's
// vector put old-space vectors under the new label wherever it was not
// probed. Each row is probed on itself: the new name and the old name — the
// model the row resolves for the first embed role it carries (embed, else
// dream-embed: the one its endpoint serves today; ModelFor(embed) on a
// dream-embed-only row falls back to 'default', PR #638 review), fromModel
// for a row with neither. The pool is reloaded first, so a row written on
// another instance a moment ago is probed too; the result is bound to the
// rows in the database under the lock of create's insert and of the
// confirm's swap (embedmigration.ProbedRowsChanged). to_backend comes first
// and must be among them, armed with toModel by its explicit embed_next row
// (review finding N3: ModelFor falls back to 'default', the old model, and
// the probe compared the old model with itself); otherwise the probe refuses
// with the way out — create checked the row by name, and the confirm probes
// it by that name (to_backend).
func (h *ManageHandler) endpointProbes(ctx context.Context, toBackend, fromModel, toModel string) ([]*embedmigration.EndpointProbe, error) {
	if h.backendPool == nil {
		return nil, errors.New("embed-migration: endpoint probe: no backend pool")
	}
	if err := h.backendPool.Reload(ctx); err != nil {
		return nil, fmt.Errorf("embed-migration: endpoint probe: pool reload: %w", err)
	}
	snap := h.backendPool.Snapshot()
	target := globalRowNamed(snap, toBackend)
	if target == nil {
		return nil, fmt.Errorf("embed-migration: endpoint probe: the migration's to_backend %q is not a _global row of the pool — "+
			"the probe tests the target by that name: rename the row back, or abort the migration and create it again for the row's new name", toBackend)
	}
	if targetModel := target.ModelMap[embedmigration.ModelMapKeyEmbedNext].Model; targetModel != toModel {
		return nil, fmt.Errorf("embed-migration: endpoint probe: the migration's to_backend %q arms embed_next with %q, not with %q — "+
			"the probe tests the new model on that row: arm it again (\"embed_next\": {\"model\": %q}), or abort the migration and create it again for the row that carries the arming",
			toBackend, targetModel, toModel, toModel)
	}
	rows := []backends.Backend{*target}
	for _, b := range embedmigration.MigrationVectorRows(snap, toModel) {
		if b.ID != target.ID {
			rows = append(rows, b)
		}
	}
	out := make([]*embedmigration.EndpointProbe, 0, len(rows))
	for i := range rows {
		p, err := h.probeRow(ctx, rows[i], fromModel, toModel)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// probeRow is the probe of one row: the new name and the old name, both on
// the row, bound to the row's identity for the lock-held comparison.
func (h *ManageHandler) probeRow(ctx context.Context, row backends.Backend, fromModel, toModel string) (*embedmigration.EndpointProbe, error) {
	targetModel := row.ModelFor(embedmigration.ModelMapKeyEmbedNext).Model
	refModel := embedmigration.ProbeReferenceModel(&row, fromModel)
	pctx, cancel := context.WithTimeout(ctx, endpointProbeTimeout)
	defer cancel()
	p, err := embedmigration.ProbeEndpoint(pctx, row, targetModel, row, refModel, h.admittedRawEmbed)
	if err != nil {
		return nil, err
	}
	p.TargetID, p.TargetHost, p.TargetProtocol = row.ID, row.Host, string(row.Protocol)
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

// probeRefusal turns the probes into create's refusal: an error of a probe
// itself, or a row that does not answer as the migration expects
// (EndpointProbe.Refuse: two models, or one under sameWeights) — the first
// such row, by the order of endpointProbes.
func probeRefusal(ps []*embedmigration.EndpointProbe, err error, sameWeights bool) error {
	if err != nil {
		return fmt.Errorf("%w: %w", embedmigration.ErrEndpointProbeFailed, err)
	}
	for _, p := range ps {
		if err := p.Refuse(sameWeights); err != nil {
			return err
		}
	}
	return nil
}

// firstProbe is to_backend's probe (endpointProbes puts it first), nil
// without one: the answers keep endpoint_probe beside the list.
func firstProbe(ps []*embedmigration.EndpointProbe) *embedmigration.EndpointProbe {
	if len(ps) == 0 {
		return nil
	}
	return ps[0]
}

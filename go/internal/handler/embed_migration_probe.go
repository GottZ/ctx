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
	"github.com/GottZ/ctx/internal/settings"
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
//
// stored says whether to look for vectors the migration stored already
// (embedmigration.FindAnchor), and whether a row without a stored block it may
// see is held to to_backend on the reference text instead (the confirm, and the
// status of a migration that counted one):
// with a block, every row also embeds the oldest stored one its trust admits,
// as the arm does, and its vector must lie in the stored vector's space
// (EndpointProbe.StoredCosine, harrier wave 1c) — the arm stored what
// earlier configurations answered, and a row that fails this would mix a
// second space in.
//
// ref is the migration's space reference, nil before there is one: every row
// also embeds its text (probeReference, issue #536).
func (h *ManageHandler) endpointProbes(ctx context.Context, toBackend, fromModel, toModel string, stored storedLook, ref *embedmigration.Reference) ([]*embedmigration.EndpointProbe, error) {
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
	var floor func(backends.Sensitivity, string) backends.Sensitivity
	if stored != storedNone {
		f, err := h.migrationFloor(ctx)
		if err != nil {
			return nil, fmt.Errorf("embed-migration: endpoint probe: %w", err)
		}
		floor = f
	}
	out := make([]*embedmigration.EndpointProbe, 0, len(rows))
	for i := range rows {
		p, err := h.probeRow(ctx, rows[i], fromModel, toModel)
		if err != nil {
			return nil, err
		}
		if ref != nil {
			if err := h.probeReference(ctx, p, rows[i], ref); err != nil {
				return nil, err
			}
		}
		if stored != storedNone {
			var target *backends.Backend
			if i > 0 {
				target = &rows[0]
			}
			if err := h.probeStoredSpace(ctx, p, rows[i], target, toModel, stored == storedOrText, floor); err != nil {
				return nil, err
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// migrationFloor is the floor the stored-space probe sends a block's text by
// (issue #750): the floor the migration arm sends it by, the base
// configuration's floor raised by the floor of every row of every tenant
// (settings.OwnerFloorEveryScope; events.migrationFloor is the arm's). The
// anchor can be a block of any scope. A floor that cannot be read is an
// error, and the probe sends no block: create, confirm and status refuse, as
// for a probe that failed. A handler without config wiring (unit tests)
// applies no floor.
func (h *ManageHandler) migrationFloor(ctx context.Context) (func(backends.Sensitivity, string) backends.Sensitivity, error) {
	if h.cfg == nil {
		return nil, nil
	}
	base := h.cfg.SnapshotForTenant(ctx, backends.GlobalScope)
	if base == nil {
		return nil, nil
	}
	f, err := settings.OwnerFloorEveryScope(ctx, h.pool, h.cfg, base.Pool.ScopeSensitivityFloor)
	if err != nil {
		return nil, fmt.Errorf("the sensitivity floor of the stored blocks could not be read: %w", err)
	}
	return f.Apply, nil
}

// storedLook is where endpointProbes looks for stored vectors.
type storedLook int

const (
	storedNone  storedLook = iota // no look (no migration row yet and no reuse)
	storedAny                     // a stored block where there is one the row may see
	storedOrText                  // without one, the reference text beside to_backend
)

// probeStoredSpace embeds the oldest stored block row may see on row, as the
// arm embeds a block, and records the cosine against the stored vector; for
// a row other than to_backend (target) also against to_backend's vector of
// the same block, when to_backend may see it — the stored block may be one
// the row stored itself (harrier wave 1c review). No stored block, or none
// the row's trust admits under the floor the arm sends by (floor), records
// nothing for to_backend and in create's look;
// a row other than to_backend then embeds the reference text beside to_backend
// when orText (the confirm, and the status of a migration that stored):
// unchecked, the confirm would flip it, and after the swap it embeds the
// blocks its trust admits into the serving column (review of #644). The same
// when to_backend may not see the row's stored block (issue #650): that
// vector can be the row's own, and nothing else held the row to to_backend.
// floor is the arm's (migrationFloor): every tenant's rows folded in.
func (h *ManageHandler) probeStoredSpace(ctx context.Context, p *embedmigration.EndpointProbe, row backends.Backend, target *backends.Backend, toModel string, orText bool,
	floor func(backends.Sensitivity, string) backends.Sensitivity) error {
	a, err := embedmigration.FindAnchor(ctx, h.pool, toModel, &row, floor)
	if err != nil {
		return fmt.Errorf("embed-migration: endpoint probe: %w", err)
	}
	b := row
	b.Model = row.ModelFor(embedmigration.ModelMapKeyEmbedNext).Model
	if a == nil {
		if target == nil || !orText {
			return nil
		}
		return h.probeSpaceCheckText(ctx, p, b, *target)
	}
	pctx, cancel := context.WithTimeout(ctx, endpointProbeTimeout)
	defer cancel()
	vec, err := h.admittedDocumentEmbed(pctx, b, a.Text)
	if err != nil {
		return fmt.Errorf("embedmigration: endpoint probe: %s does not embed the stored block %s: %w", row.Name, a.BlockID, err)
	}
	c := embedmigration.SpaceCosine(a, vec)
	p.StoredBlock, p.StoredCosine = a.BlockID, &c
	switch {
	case target == nil:
		return nil
	case target.Trust.Allows(a.Required):
		return h.probeTargetCosine(ctx, p, *target, a.Text, vec, "the stored block "+a.BlockID)
	case !orText:
		return nil
	}
	return h.probeSpaceCheckText(ctx, p, b, *target)
}

// probeReference embeds the text of the migration's space reference on row, as
// the arm embeds a block, and records the cosine against the vector stored with
// it (EndpointProbe.ReferenceCosine). The text is no block's content, so every
// trust admits it.
func (h *ManageHandler) probeReference(ctx context.Context, p *embedmigration.EndpointProbe, row backends.Backend, ref *embedmigration.Reference) error {
	b := row
	b.Model = row.ModelFor(embedmigration.ModelMapKeyEmbedNext).Model
	pctx, cancel := context.WithTimeout(ctx, endpointProbeTimeout)
	defer cancel()
	vec, err := h.admittedDocumentEmbed(pctx, b, ref.Text)
	if err != nil {
		return fmt.Errorf("embedmigration: endpoint probe: %s does not embed the migration's space reference: %w", row.Name, err)
	}
	c := ref.Cosine(vec)
	p.ReferenceCosine = &c
	return nil
}

// probeSpaceCheckText embeds the text of a migration's space reference
// (embedmigration.ReferenceText: no block's content, so every trust admits it)
// on b (the row, its embed_next model set) and on to_backend (target) and
// records the cosine of the two (EndpointProbe.TargetCosine, TargetOnText).
func (h *ManageHandler) probeSpaceCheckText(ctx context.Context, p *embedmigration.EndpointProbe, b, target backends.Backend) error {
	pctx, cancel := context.WithTimeout(ctx, endpointProbeTimeout)
	defer cancel()
	vec, err := h.admittedDocumentEmbed(pctx, b, embedmigration.ReferenceText)
	if err != nil {
		return fmt.Errorf("embedmigration: endpoint probe: %s does not embed the space check text: %w", b.Name, err)
	}
	p.TargetOnText = true
	return h.probeTargetCosine(ctx, p, target, embedmigration.ReferenceText, vec, "the space check text")
}

// referenceEmbed embeds the text of a new migration's space reference on
// to_backend (embedmigration.CreateParams.Reference), on the row probed
// tested: probed is what the insert's lock holds against the database, so a
// row the pool reloaded since does not supply the reference.
func (h *ManageHandler) referenceEmbed(ctx context.Context, toBackend, fromModel string, probed *embedmigration.EndpointProbe, text string) ([]float32, error) {
	row := globalRowNamed(h.backendPool.Snapshot(), toBackend)
	if row == nil {
		return nil, fmt.Errorf("%w (%s is gone)", embedmigration.ErrProbedRowsChanged, toBackend)
	}
	if why := probed.ProbedRowChanged(row, fromModel); why != "" {
		return nil, fmt.Errorf("%w (%s: %s)", embedmigration.ErrProbedRowsChanged, toBackend, why)
	}
	b := *row
	b.Model = row.ModelFor(embedmigration.ModelMapKeyEmbedNext).Model
	rctx, cancel := context.WithTimeout(ctx, endpointProbeTimeout)
	defer cancel()
	vec, err := h.admittedDocumentEmbed(rctx, b, text)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", embedmigration.ErrEndpointProbeFailed, err)
	}
	return vec, nil
}

// probeTargetCosine embeds text on to_backend (target), as the arm embeds a
// block, and records the cosine of its vector against vec, the row's vector
// of the same text (EndpointProbe.TargetCosine).
func (h *ManageHandler) probeTargetCosine(ctx context.Context, p *embedmigration.EndpointProbe, target backends.Backend, text string, vec []float32, what string) error {
	tb := target
	tb.Model = target.ModelFor(embedmigration.ModelMapKeyEmbedNext).Model
	tctx, tcancel := context.WithTimeout(ctx, endpointProbeTimeout)
	defer tcancel()
	tv, err := h.admittedDocumentEmbed(tctx, tb, text)
	if err != nil {
		return fmt.Errorf("embedmigration: endpoint probe: %s does not embed %s: %w", target.Name, what, err)
	}
	tc := embedmigration.SpaceCosine(&embedmigration.Anchor{Vec: tv}, vec)
	p.TargetCosine = &tc
	return nil
}

// admittedDocumentEmbed embeds text as the arm embeds a block — under the
// document prefix of b.Model, cut and normalized (embed.Embed) — under this
// handler's admission.
func (h *ManageHandler) admittedDocumentEmbed(ctx context.Context, b backends.Backend, text string) ([]float32, error) {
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
	vec, _, err := embed.Embed(runCtx, b, text, embed.PrefixDocument)
	return vec, err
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
	p.TargetID, p.TargetHost, p.TargetProtocol, p.TargetKeyRef = row.ID, row.Host, string(row.Protocol), row.APIKeyRef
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

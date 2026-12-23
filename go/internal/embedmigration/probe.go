package embedmigration

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/httpx"
)

// The endpoint probe (review finding H1b). The migration arm sends to_model's
// requests to the base_url of the row that carries embed_next — usually the
// row that serves the old model too. A server that answers every model name
// with the one model it has loaded (measured on 2026-12-16: llama.cpp's
// llama-server with one model answers "no-such-model" with HTTP 200, echoes
// the name and returns its own vectors) would have the arm store old-model
// vectors as to_model's, and no later stage tells the spaces apart: the
// model guard and the verify gate compare model strings, dimensions and
// norms. The probe embeds one fixed text raw — no prefix, the two models'
// prefixes would separate the vectors by themselves — under the new name and
// under the old name, both on the target row (the endpoint the arm uses, and
// the one that serves the row's embed role with the old model; review finding
// M3: a reference on another endpoint answered for the wrong server), and
// refuses when both answers are one vector.

// ProbeSameModelCosine is the cosine from which two answers count as one
// model. The same model answering the same text twice differs by the
// serving's numerical noise only (measured on the live 8B: 0.03223 against
// 0.03241 in one component, a cosine above 0.9999); two quantizations of the
// same weights measure from 0.997 on (backends.EmbedEquivalenceThreshold
// sits below them at 0.995); two different models land far below 0.9. 0.999
// refuses the one model under two names even on noisy serving and lets a
// migration between different models through. A migration between two
// servings that agree to 0.999 changes nothing worth a re-embedding.
const ProbeSameModelCosine = 0.999

// probeText is the probe's input, embedded raw under both names.
const probeText = "ctx re-embed migration endpoint probe: one text under two model names must give two different vectors."

// probeUnknownModel is a model name nobody serves: an endpoint that answers it
// does not route by name, and its answers under any name prove nothing.
const probeUnknownModel = "ctx-probe-model-that-nobody-serves"

// ErrEndpointServesOneModel refuses a migration (create, confirm) whose target
// answers to_model's name with the old model's vector.
var ErrEndpointServesOneModel = errors.New("embedmigration: the endpoint answers the new model's name with the old model's vector — " +
	"it does not route by model name (a server with one loaded model answers every name); the migration would store old-space vectors as the new model's. " +
	"Put a model-routing endpoint in front of both models (docs/operations.md, re-embed migration operator surface); " +
	"if the new model is the old one's weights under other prefixes, create and confirm the migration with same_weights")

// ErrEndpointNotSameWeights refuses a migration declared same_weights (create,
// confirm) whose target does not answer both names with one model: two
// models, or an old name refused, so that nothing shows the declaration holds
// (review finding M4).
var ErrEndpointNotSameWeights = errors.New("embedmigration: the migration is declared same_weights, but the endpoint does not answer both names with one model — " +
	"same_weights is for the old model's weights under a new name (other prefixes); a migration between two models goes without it")

// ErrEndpointNotStoredSpace refuses a migration (create, confirm) one of
// whose rows embeds a block the migration stored at a cosine below
// backends.EmbedEquivalenceThreshold against the stored vector: it answers in
// another space than the vectors already stored — whatever its two names
// show, its vectors and the stored ones are not one space (harrier wave 1c).
var ErrEndpointNotStoredSpace = errors.New("embedmigration: a row that supplies the migration's vectors embeds a block the migration stored in another space than the stored vector — " +
	"it answers to_model with another model, quantization or prefix than the rows that stored the vectors; fix or disarm the row. " +
	"If its vectors are stored already (an instance used it before the check), abort the migration, purge and create it again")

// ErrEndpointOffReference refuses a confirm one of whose rows embeds the text of
// the migration's space reference below backends.EmbedEquivalenceThreshold
// against the vector stored with it (issue #536).
var ErrEndpointOffReference = errors.New("embedmigration: a row that supplies the migration's vectors answers in another space than the migration's space reference, which its stored vectors were held to — " +
	"it answers to_model with another model, quantization or prefix than to_backend did at the create; fix or disarm the row")

// ErrEndpointProbeFailed refuses a create whose endpoint probe could not be
// made (the target does not answer the new name, the reference fails): a
// migration that cannot show its target tells the models apart is not started.
var ErrEndpointProbeFailed = errors.New("embedmigration: the endpoint probe could not be made")

// RawEmbedFunc embeds one text raw (no prefix, no cut) under model on b — an
// admitted wire call supplied by the caller (handler: dispatch lease +
// embed.EmbedRaw).
type RawEmbedFunc func(ctx context.Context, b backends.Backend, model, text string) ([]float32, error)

// EndpointProbe is the probe's answer, shown by create, status and confirm.
type EndpointProbe struct {
	Target         string   `json:"target_backend"`
	TargetModel    string   `json:"target_model"`
	TargetDims     int      `json:"target_dims"`
	Reference      string   `json:"reference_backend"`
	ReferenceModel string   `json:"reference_model"`
	ReferenceDims  int      `json:"reference_dims"`
	Cosine         *float64 `json:"cosine"`
	Distinct       bool     `json:"distinct"`
	Verdict        string   `json:"verdict"`
	// UnknownNameAnswered: the target answered a model name nobody serves —
	// a warning, not a refusal: the probe above is what tells the models
	// apart on such an endpoint.
	UnknownNameAnswered bool   `json:"unknown_name_answered"`
	Warning             string `json:"warning,omitempty"`
	// SameWeights: the probe was judged for a migration declared
	// same_weights (Refuse) — one model under both names is then required.
	SameWeights bool `json:"same_weights,omitempty"`
	// StoredBlock and StoredCosine: the row's vector of a block the
	// migration already stored — its text under to_model's document prefix,
	// as the arm embeds it — against the stored vector (anchor.go): the row
	// answers in the stored vectors' space from
	// backends.EmbedEquivalenceThreshold on (SameSpace). Empty and nil while
	// nothing is stored, or no stored block is one the row may see.
	StoredBlock  string   `json:"stored_block,omitempty"`
	StoredCosine *float64 `json:"stored_cosine,omitempty"`
	// TargetCosine: for a row other than to_backend, its vector of the
	// stored block against to_backend's vector of it — the stored block may
	// be one this row stored itself, and to_backend, which create probed
	// under the operator's declaration, is the reference. A row that may see
	// no stored block (StoredBlock empty, review of #644), or whose stored
	// block to_backend may not see (issue #650), is compared on a fixed text
	// without any block's content instead (TargetOnText), at the confirm and
	// in the status of a migration that stored; nil elsewhere.
	TargetCosine *float64 `json:"target_cosine,omitempty"`
	// ReferenceCosine: the row's vector of the text of the migration's space
	// reference against the vector stored with it (reference.go), at the confirm
	// and in the status. The other two compare with a stored block, which the row
	// has to be allowed to see, or with what to_backend answers today: with no
	// block to see and no second row, nothing held to_backend to the migration's
	// own space. nil for a migration without a reference.
	ReferenceCosine *float64 `json:"reference_cosine,omitempty"`
	// TargetOnText: TargetCosine compares the fixed text, not StoredBlock.
	TargetOnText bool `json:"-"`
	// TargetID, TargetHost, TargetProtocol and TargetKeyRef are the row the
	// probe tested — TargetKeyRef the name of the credential it sent, never
	// the secret, and never in an answer; create under its insert lock and
	// the confirm under its swap lock compare them, with both model names,
	// with the row in the database (ProbedRowChanged).
	TargetID       string `json:"-"`
	TargetHost     string `json:"-"`
	TargetProtocol string `json:"-"`
	TargetKeyRef   string `json:"-"`
}

// ProbeReferenceModel is the old name the probe embeds on target b: the
// model of the first embed role the row carries (embed, else dream-embed —
// the one its endpoint serves today; ModelFor(embed) on a dream-embed-only
// row would fall back to 'default'), fromModel for a row with neither.
func ProbeReferenceModel(b *backends.Backend, fromModel string) string {
	for _, role := range []string{backends.RoleEmbed, backends.RoleDreamEmbed} {
		if b.HasRole(role) {
			if m := b.ModelFor(role).Model; m != "" {
				return m
			}
			break
		}
	}
	return fromModel
}

// ProbedRowChanged reports how row b of the database differs from the row
// the probe tested, "" when it does not: another base_url, protocol or
// credential reference, or another new or old name. The confirm calls it
// under its swap lock (PR #638 review: a host change on another instance, its
// NOTIFY not seen, left the probe on the snapshot's old host, and the swap
// committed for a host nobody had probed). The credential reference is part
// of a configuration's identity as the arm counts it (issue #650): an
// endpoint may answer another key with other vectors. The answer names no
// reference.
func (p *EndpointProbe) ProbedRowChanged(b *backends.Backend, fromModel string) string {
	switch {
	case b.Host != p.TargetHost:
		return "its base_url changed"
	case string(b.Protocol) != p.TargetProtocol:
		return "its protocol changed"
	case b.APIKeyRef != p.TargetKeyRef:
		return "its key reference changed"
	case b.ModelFor(ModelMapKeyEmbedNext).Model != p.TargetModel: // as MigrationVectorRows and the arm resolve it
		return "its embed_next model changed"
	case ProbeReferenceModel(b, fromModel) != p.ReferenceModel:
		return "its embed model changed"
	}
	return ""
}

// Refuse judges the probe for a migration and records what it was judged
// against in SameWeights. Without sameWeights the target must tell the two
// names apart (Distinct). With it the operator has declared that to_model is
// from_model's weights under a new name — a register row for other prefixes
// (review finding M4): the probe then requires one model under both names,
// shown by a vector comparison (a cosine from ProbeSameModelCosine on), and
// two models, or an old name refused, refuse. Either way the declaration is
// checked against the endpoint, never taken on trust; the length check
// against the register holds every embed call as before.
func (p *EndpointProbe) Refuse(sameWeights bool) error {
	p.SameWeights = sameWeights
	if p.StoredCosine != nil && !SameSpace(*p.StoredCosine) {
		return fmt.Errorf("%w (%s: block %s at cosine %.5f)", ErrEndpointNotStoredSpace, p.Target, p.StoredBlock, *p.StoredCosine)
	}
	if p.TargetCosine != nil && !SameSpace(*p.TargetCosine) {
		on := "block " + p.StoredBlock
		switch {
		case p.StoredBlock == "":
			on = "the space check text (it may see no stored block)"
		case p.TargetOnText:
			on = "the space check text (to_backend may not see block " + p.StoredBlock + ")"
		}
		return fmt.Errorf("%w (%s: %s at cosine %.5f against to_backend's vector of it)", ErrEndpointNotStoredSpace, p.Target, on, *p.TargetCosine)
	}
	switch {
	case sameWeights && (p.Cosine == nil || p.Distinct):
		return fmt.Errorf("%w (%s: %s)", ErrEndpointNotSameWeights, p.Target, p.Verdict)
	case !sameWeights && !p.Distinct:
		return fmt.Errorf("%w (%s: %s)", ErrEndpointServesOneModel, p.Target, p.Verdict)
	}
	// Last: an endpoint that answers every name with one model is off the
	// reference too, and the answers above say what is wrong with it.
	if p.ReferenceCosine != nil && !SameSpace(*p.ReferenceCosine) {
		return fmt.Errorf("%w (%s: cosine %.5f)", ErrEndpointOffReference, p.Target, *p.ReferenceCosine)
	}
	return nil
}

// ProbeEndpoint runs the probe: the text under targetModel on target (must
// answer), under refModel on ref, and under a name nobody serves on target
// (the warning). The operator surface passes the target row as ref. A
// refusal of the old name with HTTP 404 or 400 counts as distinct — a
// model-routing endpoint refuses a name it does not serve (llama.cpp's router
// mode answers 400, other servers 404) — only while the target refuses the
// name nobody serves the same way: one that answers that name does not route
// by name, and the refusal proved nothing about what it answers under the new
// one (review finding M3); any other failure of that call leaves it unshown
// and is an error (PR #638 review). An error means the probe could not be
// made; callers refuse on it as on a non-distinct answer.
func ProbeEndpoint(ctx context.Context, target backends.Backend, targetModel string, ref backends.Backend, refModel string, embed RawEmbedFunc) (*EndpointProbe, error) {
	p := &EndpointProbe{Target: target.Name, TargetModel: targetModel, Reference: ref.Name, ReferenceModel: refModel}
	tv, err := embed(ctx, target, targetModel, probeText)
	if err != nil {
		return nil, fmt.Errorf("embedmigration: endpoint probe: %s does not answer %q: %w", target.Name, targetModel, err)
	}
	p.TargetDims = len(tv)
	rv, err := embed(ctx, ref, refModel, probeText)
	refRefused := false
	switch {
	case refusesName(err):
		refRefused = true
		p.Distinct, p.Verdict = true, fmt.Sprintf("%s refuses %q with %d: the endpoint routes by name", ref.Name, refModel, statusCode(err))
	case err != nil:
		return nil, fmt.Errorf("embedmigration: endpoint probe: %s does not answer %q: %w", ref.Name, refModel, err)
	default:
		p.ReferenceDims = len(rv)
		if len(rv) != len(tv) {
			p.Distinct, p.Verdict = true, fmt.Sprintf("the answers have %d and %d components: two models", len(tv), len(rv))
			break
		}
		c := cosine(tv, rv)
		p.Cosine = &c
		p.Distinct = c < ProbeSameModelCosine
		if p.Distinct {
			p.Verdict = fmt.Sprintf("cosine %.5f below %.3f: two models", c, ProbeSameModelCosine)
		} else {
			p.Verdict = fmt.Sprintf("cosine %.5f from %.3f on: one model answers both names", c, ProbeSameModelCosine)
		}
	}
	pv, perr := embed(ctx, target, probeUnknownModel, probeText)
	answered := perr == nil && len(pv) > 0
	if refRefused && !answered && !refusesName(perr) {
		// The old name's refusal says "routes by name" only beside a refusal
		// of the name nobody serves (PR #638 review): any other failure there
		// shows nothing about how the target treats names.
		if perr == nil {
			perr = errors.New("an empty answer")
		}
		return nil, fmt.Errorf("embedmigration: endpoint probe: %s refuses %q, but answers the name nobody serves (%q) neither with a vector nor with a refusal of the name: %w",
			target.Name, refModel, probeUnknownModel, perr)
	}
	if answered {
		p.UnknownNameAnswered = true
		p.Warning = fmt.Sprintf("%s answers the model name %q, which nobody serves: the endpoint does not route by name, so the model field of its answers proves nothing — "+
			"the length check against the register and this probe are what tell the models apart", target.Name, probeUnknownModel)
		if refRefused {
			p.Distinct = false
			p.Verdict = fmt.Sprintf("%s refuses %q but answers a name nobody serves: the refusal shows no routing, and nothing tells what it answers under %q",
				ref.Name, refModel, targetModel)
		}
	}
	return p, nil
}

// refusesName reports whether err is an endpoint's refusal of a model name:
// HTTP 404 (most servers) or 400 (llama.cpp's router mode).
func refusesName(err error) bool {
	return err != nil && (statusCode(err) == http.StatusNotFound || statusCode(err) == http.StatusBadRequest)
}

func statusCode(err error) int {
	var se *httpx.StatusError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}

func cosine(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// MigrationVectorRows are the rows of rows whose vectors the migration arm can
// store for toModel (PR #638 review, review finding M3 (c)): enabled, _global
// or unscoped (the arm's chain is the _global one), carrying an embed or a
// dream-embed role (the arm's chain is one of the two, dream.Router.EmbedChain
// — dream-embed while a row carries it), and resolving the embed_next key to
// toModel — the resolution the arm's per-block check compares, so the arm
// stores whatever such a row answers. Every one of them is probed, not only
// to_backend: the head of the arm's chain is whichever of them has the
// highest priority and is not cooled down. Ordered by name.
func MigrationVectorRows(rows []backends.Backend, toModel string) []backends.Backend {
	var out []backends.Backend
	for i := range rows {
		b := rows[i]
		if !b.Enabled || (b.Scope != "" && b.Scope != backends.GlobalScope) {
			continue
		}
		if !b.HasRole(backends.RoleEmbed) && !b.HasRole(backends.RoleDreamEmbed) {
			continue
		}
		if b.ModelFor(ModelMapKeyEmbedNext).Model != toModel {
			continue
		}
		out = append(out, b)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ReadVectorRows reads the MigrationVectorRows of the database: the caller
// holds LOCK TABLE context_backends IN SHARE ROW EXCLUSIVE MODE (create's
// insert, the confirm's swap), so no backend write changes them until its
// commit. A row whose model_map does not read is returned without one — it
// cannot match a probed row.
func ReadVectorRows(ctx context.Context, q Querier, toModel string) ([]backends.Backend, error) {
	rows, err := q.Query(ctx,
		`SELECT id::text, name, base_url, protocol, COALESCE(api_key_ref, ''), roles, model_map, scope, enabled FROM context_backends
		 WHERE enabled AND (scope = $1 OR scope = '') AND roles && $2::text[] ORDER BY name`,
		backends.GlobalScope, []string{backends.RoleEmbed, backends.RoleDreamEmbed})
	if err != nil {
		return nil, fmt.Errorf("embedmigration: read the rows that supply the migration's vectors: %w", err)
	}
	defer rows.Close()
	var all []backends.Backend
	for rows.Next() {
		var b backends.Backend
		var protocol string
		var raw []byte
		if err := rows.Scan(&b.ID, &b.Name, &b.Host, &protocol, &b.APIKeyRef, &b.Roles, &raw, &b.Scope, &b.Enabled); err != nil {
			return nil, fmt.Errorf("embedmigration: read the rows that supply the migration's vectors: %w", err)
		}
		b.Protocol = backends.Protocol(protocol)
		if mm, err := backends.ReadModelMap(b.Name, raw); err == nil {
			b.ModelMap = mm
		}
		all = append(all, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("embedmigration: read the rows that supply the migration's vectors: %w", err)
	}
	return MigrationVectorRows(all, toModel), nil
}

// ErrProbedRowsChanged refuses a create whose rows that supply the
// migration's vectors changed between the endpoint probes and the insert's
// lock (another set, or a probed row's base_url, protocol, credential
// reference or model names).
var ErrProbedRowsChanged = errors.New("embedmigration: create: the rows that supply the migration's vectors changed since the endpoint probe — create again")

// ProbedRowsChanged reports how current (MigrationVectorRows read under the
// caller's lock on context_backends) differs from the rows the probes tested,
// "" when it does not: a row that supplies the migration's vectors now and
// was not probed (armed or enabled since), or a probed row with another
// base_url, protocol, credential reference or model name (ProbedRowChanged). Every row that can
// supply the migration's vectors must be one the probes tested, in the form
// they tested it; a probed row that supplies none any more (disarmed,
// disabled) is no concern of the binding.
func ProbedRowsChanged(current []backends.Backend, probes []*EndpointProbe, fromModel string) string {
	byID := make(map[string]*EndpointProbe, len(probes))
	var probed []string
	for _, p := range probes {
		byID[p.TargetID] = p
		probed = append(probed, p.Target)
	}
	sort.Strings(probed)
	var now []string
	var why []string
	for i := range current {
		b := &current[i]
		now = append(now, b.Name)
		p, ok := byID[b.ID]
		if !ok {
			why = append(why, b.Name+" was not probed")
			continue
		}
		if w := p.ProbedRowChanged(b, fromModel); w != "" {
			why = append(why, b.Name+": "+w)
		}
	}
	if len(why) == 0 {
		return ""
	}
	return fmt.Sprintf("probed %s, now %s — %s", strings.Join(probed, ","), strings.Join(now, ","), strings.Join(why, "; "))
}

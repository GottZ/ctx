package oai

import (
	"context"
	"net/http"
	"slices"
	"sort"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/modelalias"
)

// Pinned model names (wave 1b of the harrier switch, extending design/02
// E-02-1/L3): besides an alias — the movable id, admin-named, a role behind
// it — a consumer may name the real model a row sends and is then served by
// exactly that model or refused, never by another one behind the same role.
// A pin is carried by one alias: it reaches only what that alias reaches,
// and every rule of the alias holds for it (grant, sensitivity, policy,
// limits, vision, caps, recording, revocation). There is no grant of its
// own and no table.
//
// The rules, in resolution order (ResolveModel):
//
//  1. An alias present in the consumer's scope — enabled or not, valid or
//     not (modelalias.Present) — owns its name: an alias request resolves
//     exactly as before, and a model of the same name is never offered
//     pinned under it (switching the alias back on must not move a pin).
//  2. Otherwise the name is a pin when a row in the lasting reach of an
//     alias offered in the scope (pinView.reaches) sends it for the alias's
//     role (backends.PinSpec: the role's own model or a pin-only entry). Its
//     carrier is the oldest such alias (created_at, then name; carrierOrder)
//     — independent of grants, so the model list and the resolution agree
//     for every consumer of the scope and every name still costs exactly one
//     grant probe (B3), and stable: an alias created later never takes a
//     pin over, the carrier changes only when it is switched off, deleted or
//     loses its reach.
//  3. Released = all_models or a grant on the carrier's id. Anything else is
//     the one 404.
//  4. The carrier's caps and rules hold for the pin; its model facts —
//     embedding.native_dims, embedding.matryoshka_min, context_length —
//     only when the carrier's role serves exactly the pinned model and no
//     other in its lasting reach (they describe the alias's one model): a
//     pin of another model — the old model behind a pin-only entry, a
//     fallback model of a two-model role — takes them as unknown
//     (withModelFacts).

// Resolution is what a model name resolves to for a consumer: an alias, or
// a real model name pinned through the alias that carries it.
type Resolution struct {
	// Alias is the alias; for a pin, its carrier — whose rules apply.
	Alias modelalias.Alias
	// Pin is the pinned model name; "" for an alias.
	Pin string
}

// Name is the name the client sent and every answer, row and record names:
// the alias, or the pinned model.
func (r Resolution) Name() string {
	if r.Pin != "" {
		return r.Pin
	}
	return r.Alias.Name
}

// ResolveModel is the model-name resolution of every gateway endpoint: an
// alias by Resolve, else a pin (the rules above). found=false is the one 404
// for every reason; err a failed grant read. A name that is neither costs
// exactly what Resolve costs it (the grant probe of a name that resolves to
// no alias) — Resolve answers it.
func (d Deps) ResolveModel(ctx context.Context, ca *auth.ConsumerAuth, name string) (Resolution, bool, error) {
	return d.resolveModelIn(ctx, ca, name, d.pinView(ca, d.Aliases.Snapshot()))
}

// resolveModelIn is ResolveModel on the snapshots of v (its alias snapshot
// and its pool rows), for a caller that reads more of them.
func (d Deps) resolveModelIn(ctx context.Context, ca *auth.ConsumerAuth, name string, v pinView) (Resolution, bool, error) {
	if !modelalias.Present(v.snap, name, aliasScope(ca)) {
		if carrier, only, vision, ok := v.carrier(name); ok {
			carrier = pinnedCarrier(carrier, only, vision)
			if ca.AllModels {
				return Resolution{Alias: carrier, Pin: name}, true, nil
			}
			granted, err := d.HasGrant(ctx, ca.ConsumerID, carrier.ID)
			if err != nil || !granted {
				return Resolution{}, false, err
			}
			return Resolution{Alias: carrier, Pin: name}, true, nil
		}
	}
	a, ok, err := d.resolveIn(ctx, ca, name, v.snap)
	return Resolution{Alias: a}, ok, err
}

// lookupModel is ResolveModel without the grant read — the watcher's check
// in memory (a removed carrier, a model gone from the pool, a name that
// became an alias end the request without a database read).
func (d Deps) lookupModel(ca *auth.ConsumerAuth, name string) (Resolution, bool) {
	snap := d.Aliases.Snapshot()
	if !modelalias.Present(snap, name, aliasScope(ca)) {
		if carrier, only, vision, ok := d.pinView(ca, snap).carrier(name); ok {
			return Resolution{Alias: pinnedCarrier(carrier, only, vision), Pin: name}, true
		}
	}
	a, ok := modelalias.Lookup(snap, name, aliasScope(ca))
	return Resolution{Alias: a}, ok
}

// chainOf is the pool chain of a resolution: the role's chain for an alias,
// the pinned chain (rows that send exactly the pinned model) for a pin —
// both through every gate of Pool.Chain, BuildChain's filters after it.
func (d Deps) chainOf(r Resolution) func(role string, required backends.Sensitivity, tenant string) ([]backends.Backend, error) {
	if r.Pin == "" {
		return d.Pool.Chain
	}
	return func(role string, required backends.Sensitivity, tenant string) ([]backends.Backend, error) {
		return d.Pool.PinChain(role, r.Pin, required, tenant)
	}
}

// pinView is one consumer's view of the pins: one alias snapshot and the
// consumer's alias scope (the offers, sorted by name, read only once a row
// names the model), one pool snapshot, its row visibility and the export
// list. Without a pool nothing is pinned.
type pinView struct {
	snap       *modelalias.Snapshot
	scope      string
	rows       []backends.Backend
	tenant     string
	exportable []string
	// capable reports a row's probed image capability (Deps.RowVision, else
	// Pool.RowImageCapable); nil without a pool.
	capable func(*backends.Backend) bool
}

func (d Deps) pinView(ca *auth.ConsumerAuth, snap *modelalias.Snapshot) pinView {
	v := pinView{snap: snap, scope: aliasScope(ca), tenant: ca.TenantScope}
	if d.Pool == nil {
		return v
	}
	v.rows = d.Pool.Snapshot()
	if d.Settings != nil {
		v.exportable = d.Settings().ExportableRoles
	}
	v.capable = d.RowVision
	if v.capable == nil {
		v.capable = d.Pool.RowImageCapable
	}
	return v
}

// offers are the aliases offered in the consumer's scope in carrier order.
func (v pinView) offers() []modelalias.Alias {
	if len(v.rows) == 0 {
		return nil
	}
	return carrierOrder(modelalias.Offers(v.snap, v.scope))
}

// carrierOrder sorts offers (sorted by name) into the order a pin's carrier
// is chosen in: oldest first (created_at), then by name — a new alias never
// takes over a pin an older one carries.
func carrierOrder(offers []modelalias.Alias) []modelalias.Alias {
	sort.SliceStable(offers, func(i, j int) bool { return offers[i].CreatedAt.Before(offers[j].CreatedAt) })
	return offers
}

// withModelFacts is the carrier as a pin sees it: unchanged when the
// carrier's role serves exactly the pinned model and no other in the
// carrier's lasting reach (only — then the alias's facts are that model's),
// else without the policy's model facts — embedding.native_dims,
// embedding.matryoshka_min, context_length describe the alias's model, and a
// role that serves two (harrier preferred, the 8B as fallback during a
// switch) has no one model they describe: the pin learns its dimension from
// the answer, takes no dimensions parameter and names no context length.
// Caps and every other rule stay. Policy is a value; the registry's alias is
// not written.
func withModelFacts(a modelalias.Alias, only bool) modelalias.Alias {
	if !only {
		a.Policy.EmbeddingNativeDims = modelalias.Opt[int]{}
		a.Policy.EmbeddingMatryoshkaMin = modelalias.Opt[int]{}
		a.Policy.ContextLength = modelalias.Opt[int]{}
	}
	return a
}

// pinnedCarrier is the carrier a pinned request runs under: its model facts
// as withModelFacts leaves them, and — unless its policy.vision decides —
// the effective vision of the pin's own rows (vision: a row of the pin in
// the carrier's lasting reach reported vision=true), not of its role's
// chain, which the registry resolved at load: a vision model pinned behind
// a text role takes images, a text model pinned behind a vision role
// refuses them at the door (modelalias.DoorVision reads the two fields).
func pinnedCarrier(a modelalias.Alias, only, vision bool) modelalias.Alias {
	a = withModelFacts(a, only)
	if !a.Policy.Vision.Set {
		a.EffectiveVision, a.VisionSource = false, modelalias.VisionNone
		if vision {
			a.EffectiveVision, a.VisionSource = true, modelalias.VisionBackend
		}
	}
	return a
}

// namesModel reports whether b names model anywhere — the cheap test before
// a row's roles are read, so a name no row names (the 404 of a typo, an
// unknown alias) costs one pass over the snapshot without an allocation.
func namesModel(b *backends.Backend, model string) bool {
	if b.Model == model {
		return true
	}
	for _, spec := range b.ModelMap {
		if spec.Model == model {
			return true
		}
	}
	return false
}

// reaches reports whether row b is in alias a's lasting reach — BuildChain's
// lasting rules, as chatCall.aliasServes reads them: switched on, visible to
// the consumer's tenant, a wire the gateway serves for the alias's kind,
// for a tenant alias not an operator row of a role the server admin did not
// export — and a trust that allows the alias's own sensitivity floor (with
// the _global alias a tenant alias shadows: RequiredSensitivity never goes
// below it, so a row below it is never in a chain of the alias). The other
// terms of the requirement, a disable profile, cooldown and quota change
// between requests: a pin whose rows they take out is offered and answers
// 503, like an alias.
func (v pinView) reaches(a *modelalias.Alias, b *backends.Backend) bool {
	switch {
	case !b.Enabled, !backends.VisibleTo(b.Scope, v.tenant), !gatewayWire(a.Kind, b.Protocol):
		return false
	case tenantAlias(*a) && !slices.Contains(v.exportable, a.Role) && (b.Scope == "" || b.Scope == backends.GlobalScope):
		return false
	}
	floor := a.Sensitivity
	if tenantAlias(*a) {
		if g, ok := v.snap.Shadowed(a.Name); ok {
			floor = backends.MaxSensitivity(floor, g.Sensitivity)
		}
	}
	return b.Trust.Allows(floor)
}

// carrier is the alias a request pinned to model is carried by: the first
// offered alias in carrier order with a row in its lasting reach that sends
// model for its role; only reports that the carrier's role serves model and
// no other model on the rows of its lasting reach (roleModels), vision that
// one of those rows of the pin reported vision=true (on the row as the
// pinned chain sees it, backends.PinnedRow). false when model is no name a
// request can pin or no such alias exists.
func (v pinView) carrier(model string) (carrier modelalias.Alias, only, vision, ok bool) {
	if !backends.ValidPinName(model) {
		return modelalias.Alias{}, false, false, false
	}
	type hit struct {
		row  *backends.Backend
		role string
	}
	var hits []hit
	for i := range v.rows {
		b := &v.rows[i]
		if !b.Enabled || !backends.VisibleTo(b.Scope, v.tenant) || !namesModel(b, model) {
			continue
		}
		for _, role := range b.PinRoles() {
			if _, ok := b.PinSpec(role, model); ok {
				hits = append(hits, hit{b, role})
			}
		}
	}
	if len(hits) == 0 {
		return modelalias.Alias{}, false, false, false
	}
	offers := v.offers()
	for i := range offers {
		a := &offers[i]
		for _, h := range hits {
			if h.role == a.Role && v.reaches(a, h.row) {
				ok = true
				if row, _ := h.row.PinnedRow(a.Role, model); v.capable != nil && v.capable(&row) {
					vision = true
				}
			}
		}
		if ok {
			served := v.roleModels(a)
			return *a, len(served) == 1 && served[0] == model, vision, true
		}
	}
	return modelalias.Alias{}, false, false, false
}

// roleModels are the models alias a's role is served with on the rows of
// its lasting reach, each once; a row whose model is no fixed one (a ctx
// peer's name, an OpenRouter fallback list or auto router) counts as "" —
// an unknown model the alias's facts may not describe, so never the pin's.
func (v pinView) roleModels(a *modelalias.Alias) []string {
	var out []string
	for i := range v.rows {
		b := &v.rows[i]
		if b.HasRole(a.Role) && v.reaches(a, b) {
			if m := b.SentModel(a.Role); !slices.Contains(out, m) {
				out = append(out, m)
			}
		}
	}
	return out
}

// catalog is the pin side of one model list: every pinnable name in the
// scope with its carrier (the first offer in carrier order that reaches it,
// with its model facts as withModelFacts leaves them — the same rule as
// carrier), and per offered
// alias the real models it serves now — its role's models on the rows of its
// lasting reach, in chain order without cooldown (priority descending, then
// row name), each once. A ctx row adds neither: its model is a name of the
// peer.
func (v pinView) catalog() (pins map[string]modelalias.Alias, serves map[string][]string) {
	pins, serves = map[string]modelalias.Alias{}, map[string][]string{}
	byRole := map[string][]*backends.Backend{}
	for i := range v.rows {
		b := &v.rows[i]
		if !b.Enabled || !backends.VisibleTo(b.Scope, v.tenant) {
			continue
		}
		for _, role := range b.PinRoles() {
			byRole[role] = append(byRole[role], b)
		}
	}
	for _, rows := range byRole {
		sort.SliceStable(rows, func(i, j int) bool {
			if rows[i].Priority != rows[j].Priority {
				return rows[i].Priority > rows[j].Priority
			}
			return rows[i].Name < rows[j].Name
		})
	}
	offers := v.offers()
	for i := range offers {
		a := &offers[i]
		for _, b := range byRole[a.Role] {
			if !v.reaches(a, b) {
				continue
			}
			if m := b.RoleModel(a.Role); m != "" && !slices.Contains(serves[a.Name], m) {
				serves[a.Name] = append(serves[a.Name], m)
			}
			for _, m := range b.PinModels(a.Role) {
				if _, taken := pins[m]; !taken {
					pins[m] = *a
				}
			}
		}
	}
	for m, a := range pins {
		served := v.roleModels(&a)
		pins[m] = withModelFacts(a, len(served) == 1 && served[0] == m)
	}
	return pins, serves
}

// HeaderModel names, on a successful non-streamed /v1 answer, the model the
// serving row sent the request to — for an alias the model behind it at
// that moment, for a pin the pinned one. The body's "model" stays the name
// the client sent (an alias answer is byte for byte what it was). A stream
// carries no such header: its status can be committed before the row that
// serves it answers (a failover after the commit). Not set where the row's
// model is no fixed one (a ctx peer's name, an OpenRouter fallback list or
// auto router: backends.SentModel) or lies outside the pin grammar.
const HeaderModel = "Ctx-Model"

// setServedModel sets HeaderModel for the row that served role (a pinned
// chain's row carries the pinned spec under role, backends.PinnedRow).
func setServedModel(h http.Header, served *backends.Backend, role string) {
	if served == nil {
		return
	}
	if m := served.SentModel(role); m != "" {
		h.Set(HeaderModel, m)
	}
}

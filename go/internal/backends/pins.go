package backends

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Pinned model names (/v1, wave 1b of the harrier switch): a consumer may
// name the real model a row sends instead of an alias, and is then served by
// that model or not at all — never by another one behind the same role. The
// gateway resolves and authorizes the name (internal/oai, ResolveModel); this
// file holds the row side: which model a row offers pinned for a role, the
// pinned chain, the pin-only model_map entry and its validation.

// PinKeyPrefix marks a pin-only model_map entry: "pin/<role>" → model offers
// that model pinned to the consumers of the role's aliases, and serves the
// role for nobody — no HasRole, no Chain, no PrimaryModel, no embed cutover
// (which rewrites "embed" and "embed_next" of rows carrying the embed role)
// ever reads it. So a model can stay reachable for the consumers that pinned
// it after its role moved to another model, without ever embedding or
// answering for ctx itself or for the alias. "/" is outside the role grammar
// of an alias (migration 162), so no alias can name the key as its role; a
// release without pins reads the entry as a model_map key of a role nobody
// asks for.
const PinKeyPrefix = "pin/"

// pinNameRE is the grammar of a name a request can pin: the alias grammar
// (migration 162, ck_model_aliases_name). A model whose name lies outside it
// is not offered pinned — the name would not fit the bounds the gateway's
// telemetry keeps for the resolved name (ledger, llmlog, rollup).
var pinNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

// pinRoleRE is the role grammar of an alias (migration 162,
// ck_model_aliases_role): the role a pin-only entry names must be one an
// alias can carry.
var pinRoleRE = regexp.MustCompile(`^[a-z0-9][a-z0-9:_-]{0,63}$`)

// ValidPinName reports whether model is a name a request can pin.
func ValidPinName(model string) bool { return pinNameRE.MatchString(model) }

// FoldModelName is the fold under which an alias name and a model name
// collide: letter case and an Ollama ":latest" tag do not tell two names
// apart for a reader (Ollama answers "x" as "x:latest"), so an alias whose
// name folds to a model name would catch a request a client meant pinned.
// Resolution itself compares bytes; the fold only refuses and marks.
func FoldModelName(name string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ":latest")
}

// openRouterAuto is OpenRouter's auto router: a model id that picks the
// model per request.
const openRouterAuto = "openrouter/auto"

// fixedModel reports whether a request b sends with spec is answered by the
// model spec names and by no other: not on a row of provider class ctx (its
// model is a name of the peer, where it may be an alias), not with an
// OpenRouter model-fallback list ("models", merged into the body from the
// row's extra_body or the entry's params) and not through OpenRouter's auto
// router — there the provider picks the model.
func fixedModel(b *Backend, spec ModelSpec) bool {
	if b.ProviderClass == ProviderCtx || spec.Model == openRouterAuto {
		return false
	}
	if _, ok := b.ExtraBody["models"]; ok {
		return false
	}
	_, ok := spec.Params["models"]
	return !ok
}

// PinSpec returns the model_map entry b sends model with when a request is
// pinned to model under role: the pin-only entry "pin/<role>" when it names
// model (an operator who declared how the pin is served wants that to hold
// across the role's switch), else the role's own entry when b carries the
// role and resolves it to model — each only when it is a fixed model
// (fixedModel).
func (b *Backend) PinSpec(role, model string) (ModelSpec, bool) {
	if model == "" {
		return ModelSpec{}, false
	}
	if spec, ok := b.ModelMap[PinKeyPrefix+role]; ok && spec.Model == model && fixedModel(b, spec) {
		return spec, true
	}
	if b.HasRole(role) {
		if spec := b.ModelFor(role); spec.Model == model && fixedModel(b, spec) {
			return spec, true
		}
	}
	return ModelSpec{}, false
}

// SentModel is the model b sends for role (ModelFor) as a name a request can
// pin: "" when it is no fixed model (fixedModel) or lies outside the pin
// grammar. It does not ask whether b carries the role: a pinned chain's row
// carries the pinned spec under role (PinnedRow) without it.
func (b *Backend) SentModel(role string) string {
	spec := b.ModelFor(role)
	if !fixedModel(b, spec) || !ValidPinName(spec.Model) {
		return ""
	}
	return spec.Model
}

// ChatRoles are the roles whose calls ctx makes as a chat request of its own:
// the pipelines and the web chat (SentChatModel).
var ChatRoles = []string{RoleSynthesis, RoleTranslate, RoleChat, RoleDigest, RoleDream, RoleClassify}

// SentChatModel is the model a pipeline's chat request carries on b for the
// entry spec: on the openai wire the entry's params are merged over the
// request's own fields and the row's extra_body over both
// (llm.mergeJSONFields, llm.applyOpenAIBodyExtras), a model in them included,
// so the server is asked for that one. The anthropic wire refuses the key at
// the write, and the ollama wire (/api/chat) sends neither. A /v1 request
// forwarded to the row keeps the model_map's (llm putFrame writes the frame
// last), and so do SentModel and the pinned names. The web chat's requests
// take another wire: SentStreamModel.
func (b *Backend) SentChatModel(spec ModelSpec) string {
	if b.Protocol != ProtocolOpenAI || spec.Model == "" {
		return spec.Model
	}
	return bodyModel(b.ExtraBody, bodyModel(spec.Params, spec.Model))
}

// SentStreamModel is SentChatModel for the web chat: its stream speaks the
// openai wire to an ollama row as well (llm.ChatStreamBackend) and merges the
// row's extra_body there, but none of the entry's params (chat chatOptions).
func (b *Backend) SentStreamModel(spec ModelSpec) string {
	if b.Protocol == ProtocolAnthropic || spec.Model == "" {
		return spec.Model
	}
	return bodyModel(b.ExtraBody, spec.Model)
}

// bodyModel is the model a carrier merged into a request body sets, else
// model.
func bodyModel(carrier map[string]any, model string) string {
	if m, ok := carrier["model"].(string); ok && m != "" {
		return m
	}
	return model
}

// RoleModel is the model b serves role with as a name a request can pin:
// SentModel for a row that carries the role, else "".
func (b *Backend) RoleModel(role string) string {
	if !b.HasRole(role) {
		return ""
	}
	return b.SentModel(role)
}

// PinModels returns the names b offers pinned under role: the model it
// serves the role with, then the one of its pin-only entry — each once, only
// fixed models a request can name.
func (b *Backend) PinModels(role string) []string {
	var out []string
	if m := b.RoleModel(role); m != "" {
		out = append(out, m)
	}
	if spec, ok := b.ModelMap[PinKeyPrefix+role]; ok && fixedModel(b, spec) && ValidPinName(spec.Model) && !slices.Contains(out, spec.Model) {
		out = append(out, spec.Model)
	}
	return out
}

// OffersRole reports whether b serves role for anybody: it carries the role
// (HasRole — ctx's own calls, the role's aliases) or offers a model pinned
// under it (a pin-only entry "pin/<role>"). The gates that guard what a
// role's answers mean (the rerank score domain) ask this, not HasRole —
// which stays the routing table's membership and never counts a pin.
func (b *Backend) OffersRole(role string) bool {
	if b.HasRole(role) {
		return true
	}
	_, ok := b.ModelMap[PinKeyPrefix+role]
	return ok
}

// PinRoles returns the roles b offers models pinned for: its roles and the
// roles of its pin-only entries, sorted, each once.
func (b *Backend) PinRoles() []string {
	out := slices.Clone(b.Roles)
	for key := range b.ModelMap {
		if role, ok := strings.CutPrefix(key, PinKeyPrefix); ok {
			out = append(out, role)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// ModelNames returns every model name the row names — the F1 model and every
// model_map value, pin-only entries and an embed_next arming included — the
// names an alias may not take (the collision rule of the alias write).
func (b *Backend) ModelNames() []string {
	out := []string{}
	if b.Model != "" {
		out = append(out, b.Model)
	}
	for _, spec := range b.ModelMap {
		if spec.Model != "" {
			out = append(out, spec.Model)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// PinChain is Chain for a request pinned to model under role: the rows that
// send exactly model for role (PinSpec, pin-only entries included), through
// every gate of Chain and in its order. Each row comes back with a model_map
// of its own whose role entry is the spec PinSpec chose, so everything
// downstream that reads ModelFor(role) — the wire's model, thinking levels,
// params, the row's telemetry — sends and names the pinned model; the
// snapshot's map is never written.
func (p *Pool) PinChain(role, model string, required Sensitivity, tenant string) ([]Backend, error) {
	chain, err := p.chainWhere(role, required, tenant, func(b *Backend, role string) bool {
		_, ok := b.PinSpec(role, model)
		return ok
	})
	if err != nil {
		return nil, err
	}
	for i := range chain {
		chain[i], _ = chain[i].PinnedRow(role, model)
	}
	return chain, nil
}

// PinnedRow returns b as a request pinned to model under role sees it: a
// copy whose own model_map carries the spec PinSpec chose under role (the
// snapshot's map is cloned, never written); false when b does not offer
// model pinned for role.
func (b Backend) PinnedRow(role, model string) (Backend, bool) {
	spec, ok := b.PinSpec(role, model)
	if !ok {
		return b, false
	}
	m := maps.Clone(b.ModelMap)
	if m == nil {
		m = map[string]ModelSpec{}
	}
	m[role] = spec
	b.ModelMap = m
	return b, true
}

// validatePins checks every pin-only model_map entry ("pin/<role>"): the
// role an alias can carry (not "default", which is no role), a model name a
// request can pin, no ctx row (a peer's name is no fixed model), and none of
// the roles the anthropic wire cannot serve.
func validatePins(b *Backend) (errs []FieldError) {
	for _, key := range slices.Sorted(maps.Keys(b.ModelMap)) {
		role, ok := strings.CutPrefix(key, PinKeyPrefix)
		if !ok {
			continue
		}
		bad := func(format string, args ...any) {
			errs = append(errs, FieldError{"model_map", fmt.Sprintf("%q: ", key) + fmt.Sprintf(format, args...)})
		}
		switch model := b.ModelMap[key].Model; {
		case role == "default" || !pinRoleRE.MatchString(role):
			bad("a pin-only entry names a pool role after %q (1-64 characters of [a-z0-9:_-], not default) — the role whose aliases offer the model pinned", PinKeyPrefix)
		case !ValidPinName(model):
			bad("the pinned model must be 1-128 characters of [A-Za-z0-9._:/-], starting with a letter or digit — the name a client sends")
		case b.ProviderClass == ProviderCtx:
			bad("a ctx peer's model names are names of the peer, possibly an alias there — a pin through this row would not be fixed")
		case b.Protocol == ProtocolAnthropic && (embedRoles[role] || role == RoleRerank):
			bad("role %q is not served by the anthropic protocol (the Messages API has no embeddings or rerank endpoint)", role)
		}
	}
	return errs
}

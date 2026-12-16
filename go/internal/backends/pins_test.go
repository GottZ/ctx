package backends

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// The row side of pinned model names (pins.go): the pin-only entry serves
// no role, the pinned chain takes exactly the rows that send the model and
// keeps every gate of Chain, and the write path refuses what could never be
// pinned.

const (
	model8B      = "qwen3-embedding-8b"
	modelHarrier = "harrier-oss-v1-0.6b"
)

// harrierSwitch is the pool after the embed role moved to harrier: the 8B
// stays on its own server, offered pinned only; a second 8B row (an
// equivalent fallback) carries the role still in another tenant's scope.
func harrierSwitch() []Backend {
	return []Backend{
		{ID: "h", Name: "spark-harrier", Host: "http://spark:8082", Protocol: ProtocolOpenAI, Trust: TrustFull, Scope: GlobalScope,
			Roles: []string{RoleEmbed}, ModelMap: map[string]ModelSpec{RoleEmbed: {Model: modelHarrier}}, Priority: 200, Enabled: true},
		{ID: "8", Name: "spark-8b", Host: "http://spark:8081", Protocol: ProtocolOpenAI, Trust: TrustFull, Scope: GlobalScope,
			ModelMap: map[string]ModelSpec{PinKeyPrefix + RoleEmbed: {Model: model8B}}, Priority: 100, Enabled: true},
	}
}

// TestPinOnlyEntryServesNoRole is the guard the pin-only entry must never
// pass (wave 1b, requirement 3): a row that offers the 8B under
// "pin/embed" is in no role chain — not ctx's own embedding (Chain, the
// background roles), not the alias's, not PrimaryModel, not the trust
// ceilings, not RoleConfiguredFor — so it can neither embed into ctx's
// vector space nor answer the alias; only the pinned chain reaches it, with
// the pinned model under the role. Red: a membership that reads model_map
// keys as roles (or Chain built on PinSpec) puts the 8B into the embed chain.
func TestPinOnlyEntryServesNoRole(t *testing.T) {
	p := seedPool(harrierSwitch())
	for _, role := range []string{RoleEmbed, RoleDreamEmbed, PinKeyPrefix + RoleEmbed} {
		chain, _ := p.Chain(role, SensCredentials, "")
		for _, b := range chain {
			if b.Name == "spark-8b" {
				t.Errorf("Chain(%q) holds the pin-only row", role)
			}
		}
	}
	if m := p.PrimaryModel(RoleEmbed); m != modelHarrier {
		t.Errorf("PrimaryModel(embed) = %q, want %q", m, modelHarrier)
	}
	if !p.RoleConfiguredFor(RoleEmbed, "") || p.RoleConfiguredFor(RoleDreamEmbed, "") {
		t.Error("RoleConfiguredFor reads the pin-only entry as a role")
	}
	pinned, err := p.PinChain(RoleEmbed, model8B, SensCredentials, "")
	if err != nil || len(pinned) != 1 || pinned[0].Name != "spark-8b" {
		t.Fatalf("PinChain(embed, 8B) = %v, %v, want [spark-8b]", names(pinned), err)
	}
	if got := pinned[0].ModelFor(RoleEmbed).Model; got != model8B {
		t.Errorf("pinned row sends %q under embed, want %q", got, model8B)
	}
	if pinned[0].HasRole(RoleEmbed) {
		t.Error("the pinned copy of a pin-only row carries the role")
	}
	if h, _ := p.PinChain(RoleEmbed, modelHarrier, SensCredentials, ""); len(h) != 1 || h[0].Name != "spark-harrier" {
		t.Errorf("PinChain(embed, harrier) = %v, want [spark-harrier]", names(h))
	}
}

// TestPinChainSendsOnlyThatModel (requirement 1): the pinned chain holds the
// rows that send exactly the model — byte for byte, letter case and tag
// included — and never another row of the role, whatever its priority or
// cooldown; a row in cooldown stays (sorted last, as Chain does). Red: a
// membership by role alone hands the request to harrier.
func TestPinChainSendsOnlyThatModel(t *testing.T) {
	rows := []Backend{
		{ID: "a", Name: "a-8b", Protocol: ProtocolOpenAI, Trust: TrustFull, Roles: []string{RoleEmbed},
			ModelMap: map[string]ModelSpec{RoleEmbed: {Model: model8B}}, Priority: 100, Enabled: true},
		{ID: "b", Name: "b-harrier", Protocol: ProtocolOpenAI, Trust: TrustFull, Roles: []string{RoleEmbed},
			ModelMap: map[string]ModelSpec{RoleEmbed: {Model: modelHarrier}}, Priority: 300, Enabled: true},
		{ID: "c", Name: "c-8b-default", Protocol: ProtocolOpenAI, Trust: TrustFull, Roles: []string{RoleEmbed},
			ModelMap: map[string]ModelSpec{"default": {Model: model8B}}, Priority: 50, Enabled: true},
		{ID: "d", Name: "d-8b-upper", Protocol: ProtocolOpenAI, Trust: TrustFull, Roles: []string{RoleEmbed},
			ModelMap: map[string]ModelSpec{RoleEmbed: {Model: "Qwen3-Embedding-8B"}}, Priority: 400, Enabled: true},
		{ID: "e", Name: "e-8b-tag", Protocol: ProtocolOllama, Trust: TrustFull, Roles: []string{RoleEmbed},
			ModelMap: map[string]ModelSpec{RoleEmbed: {Model: model8B + ":latest"}}, Priority: 400, Enabled: true},
	}
	p := seedPool(rows)
	p.ReportFailure("a", ClassTransport, 0)
	chain, err := p.PinChain(RoleEmbed, model8B, SensCredentials, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(chain), []string{"c-8b-default", "a-8b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("PinChain = %v, want %v (only exact names; cooled a-8b last, not dropped)", got, want)
	}
	for _, b := range chain {
		if m := b.ModelFor(RoleEmbed).Model; m != model8B {
			t.Errorf("%s sends %q", b.Name, m)
		}
	}
	if _, err := p.PinChain(RoleEmbed, "nothing-here", SensCredentials, ""); !errors.As(err, new(*ErrNoEligibleBackend)) {
		t.Errorf("PinChain of an unserved model: %v, want ErrNoEligibleBackend", err)
	}
}

// TestPinChainKeepsChainGates: the pinned chain shares Chain's gates
// (chainWhere) — a foreign tenant's private row is not there, nor a
// disabled one, a profile-disabled one or one whose trust is below the
// requirement — and never writes the snapshot's model_map. Red: a pinned
// chain built beside Chain without its gates.
func TestPinChainKeepsChainGates(t *testing.T) {
	row := func(id, scope string, trust Trust, enabled bool) Backend {
		return Backend{ID: id, Name: "row-" + id, Protocol: ProtocolOpenAI, Trust: trust, Scope: scope, Enabled: enabled,
			ModelMap: map[string]ModelSpec{PinKeyPrefix + RoleChat: {Model: "m"}}}
	}
	rows := []Backend{
		row("own", "acme:main", TrustFull, true),
		row("foreign", "beta:main", TrustFull, true),
		row("off", GlobalScope, TrustFull, false),
		row("parked", GlobalScope, TrustFull, true),
		row("weak", GlobalScope, TrustPublic, true),
		row("shared", GlobalScope, TrustFull, true),
	}
	p := seedPoolWithDisabledBy(rows, map[string]string{"parked": "maintenance"})
	chain, err := p.PinChain(RoleChat, "m", SensPersonal, "acme:main")
	if err != nil {
		t.Fatal(err)
	}
	if got := names(chain); !reflect.DeepEqual(got, []string{"row-own", "row-shared"}) {
		t.Fatalf("PinChain = %v, want [row-own row-shared]", got)
	}
	if _, ok := rows[0].ModelMap[RoleChat]; ok {
		t.Error("PinChain wrote the snapshot's model_map")
	}
	if chain, _ := p.PinChain(RoleChat, "m", SensPersonal, ""); len(chain) != 1 || chain[0].Name != "row-shared" {
		t.Errorf("an unscoped caller reaches %v, want only row-shared", names(chain))
	}
}

// TestPinSpecPrefersThePinEntryAndSkipsPeers: a row that carries the role
// with the model and a pin-only entry of the same model serves the pin with
// the entry's spec (the one that outlives the role's switch); a ctx row
// offers nothing pinned (its model is the peer's name, maybe an alias there).
func TestPinSpecPrefersThePinEntryAndSkipsPeers(t *testing.T) {
	b := Backend{Roles: []string{RoleEmbed}, ModelMap: map[string]ModelSpec{
		RoleEmbed:                {Model: model8B, Params: map[string]any{"role": true}},
		PinKeyPrefix + RoleEmbed: {Model: model8B, Params: map[string]any{"pin": true}},
	}}
	spec, ok := b.PinSpec(RoleEmbed, model8B)
	if !ok || spec.Params["pin"] != true {
		t.Errorf("PinSpec = %+v %v, want the pin entry", spec, ok)
	}
	if got := b.PinModels(RoleEmbed); !reflect.DeepEqual(got, []string{model8B}) {
		t.Errorf("PinModels = %v, want the model once", got)
	}
	peer := Backend{ProviderClass: ProviderCtx, Roles: []string{RoleChat}, ModelMap: map[string]ModelSpec{RoleChat: {Model: "chat"}}}
	if _, ok := peer.PinSpec(RoleChat, "chat"); ok || len(peer.PinModels(RoleChat)) != 0 || peer.RoleModel(RoleChat) != "" {
		t.Error("a ctx row offers its peer's name pinned")
	}
	odd := Backend{Roles: []string{RoleChat}, ModelMap: map[string]ModelSpec{RoleChat: {Model: "has space"}}}
	if len(odd.PinModels(RoleChat)) != 0 {
		t.Error("a name outside the pin grammar is offered")
	}
}

// TestValidatePins: the write path refuses a pin-only entry that could
// never be pinned or would not be fixed (422 at model_map), and takes a
// valid one, also next to the role it pins (the preparation before a
// cutover). Red: ValidateBackend without validatePins.
func TestValidatePins(t *testing.T) {
	base := func(mm map[string]ModelSpec) *Backend {
		return &Backend{Name: "x", Host: "http://10.0.0.1:8081", Protocol: ProtocolOpenAI, ProviderClass: ProviderGeneric, Trust: TrustFull, Locality: LocalityLAN,
			Roles: []string{RoleEmbed}, ModelMap: mm}
	}
	ok := base(map[string]ModelSpec{RoleEmbed: {Model: model8B}, PinKeyPrefix + RoleEmbed: {Model: model8B}})
	if _, errs := ValidateBackend(ok); len(errs) != 0 {
		t.Fatalf("valid pin refused: %+v", errs)
	}
	peer := base(map[string]ModelSpec{RoleEmbed: {Model: model8B}, PinKeyPrefix + RoleChat: {Model: "q"}})
	peer.ProviderClass = ProviderCtx
	anth := base(map[string]ModelSpec{"default": {Model: "claude"}, PinKeyPrefix + RoleEmbed: {Model: "claude"}})
	anth.Protocol, anth.Roles = ProtocolAnthropic, []string{RoleChat}
	cases := map[string]*Backend{
		"default":     base(map[string]ModelSpec{RoleEmbed: {Model: model8B}, PinKeyPrefix + "default": {Model: model8B}}),
		"empty role":  base(map[string]ModelSpec{RoleEmbed: {Model: model8B}, PinKeyPrefix: {Model: model8B}}),
		"role slash":  base(map[string]ModelSpec{RoleEmbed: {Model: model8B}, PinKeyPrefix + "pin/embed": {Model: model8B}}),
		"bad model":   base(map[string]ModelSpec{RoleEmbed: {Model: model8B}, PinKeyPrefix + RoleEmbed: {Model: "a b"}}),
		"empty model": base(map[string]ModelSpec{RoleEmbed: {Model: model8B}, PinKeyPrefix + RoleEmbed: {}}),
		"ctx row":     peer,
		"anthropic":   anth,
	}
	for name, b := range cases {
		_, errs := ValidateBackend(b)
		found := false
		for _, e := range errs {
			if e.Field == "model_map" && strings.Contains(e.Message, PinKeyPrefix) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: no model_map error naming the pin entry: %+v", name, errs)
		}
	}
}

// TestFoldModelName pins the collision fold: letter case and an Ollama
// ":latest" vanish, every other tag stays.
func TestFoldModelName(t *testing.T) {
	for in, want := range map[string]string{
		"Qwen3-Embedding-8B":        "qwen3-embedding-8b",
		"qwen3-embedding:latest":    "qwen3-embedding",
		"qwen3-embedding:8b-ctx2k":  "qwen3-embedding:8b-ctx2k",
		"Qwen/Qwen3.6-27B":          "qwen/qwen3.6-27b",
		" spaced ":                  "spaced",
		"qwen3-embedding:LATEST":    "qwen3-embedding",
		"qwen3-embedding:latest-q8": "qwen3-embedding:latest-q8",
	} {
		if got := FoldModelName(in); got != want {
			t.Errorf("FoldModelName(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestPinSpecRefusesWhereTheProviderPicks (fresh review B6): an OpenRouter
// model-fallback list — in the row's extra_body or the entry's params — and
// OpenRouter's auto router let the provider answer with another model, so
// such an entry is no pin and names no served model; a provider order (the
// same model on another host) stays a pin. Red: PinSpec by name alone.
func TestPinSpecRefusesWhereTheProviderPicks(t *testing.T) {
	or := func(mm map[string]ModelSpec, extra map[string]any) Backend {
		return Backend{ProviderClass: ProviderOpenRouter, Roles: []string{RoleChat}, ModelMap: mm, ExtraBody: extra}
	}
	for name, tc := range map[string]struct {
		b     Backend
		model string
	}{
		"extra_body models": {or(map[string]ModelSpec{RoleChat: {Model: "qwen/q"}}, map[string]any{"models": []any{"qwen/q", "x/y"}}), "qwen/q"},
		"params models":     {or(map[string]ModelSpec{RoleChat: {Model: "qwen/q", Params: map[string]any{"models": []any{"x/y"}}}}, nil), "qwen/q"},
		"auto":              {or(map[string]ModelSpec{RoleChat: {Model: "openrouter/auto"}}, nil), "openrouter/auto"},
		"pin entry params":  {or(map[string]ModelSpec{PinKeyPrefix + RoleChat: {Model: "qwen/q", Params: map[string]any{"models": []any{"x/y"}}}}, nil), "qwen/q"},
	} {
		if _, ok := tc.b.PinSpec(RoleChat, tc.model); ok || len(tc.b.PinModels(RoleChat)) != 0 || tc.b.SentModel(RoleChat) != "" {
			t.Errorf("%s: offered pinned (%v) or named as served (%q)", name, tc.b.PinModels(RoleChat), tc.b.SentModel(RoleChat))
		}
	}
	fixed := or(map[string]ModelSpec{RoleChat: {Model: "qwen/q"}}, map[string]any{"provider": map[string]any{"order": []any{"a"}}})
	if _, ok := fixed.PinSpec(RoleChat, "qwen/q"); !ok || fixed.SentModel(RoleChat) != "qwen/q" {
		t.Error("a provider order (same model, other host) refused")
	}
}

// TestCapModelsCountPinOnlyEntries (Copilot on PR #634, finding 1 sweep):
// the vision probe of an OpenRouter row looks up every model the row sends
// (capModels); a pin-only entry is one of them, so a row that offers a
// model only pinned is probed for it instead of reading "no_model" (and the
// row's capability fingerprint moves when the pinned model does). Red:
// capModels over the roles alone.
func TestCapModelsCountPinOnlyEntries(t *testing.T) {
	b := Backend{ProviderClass: ProviderOpenRouter, Roles: []string{RoleChat}, ModelMap: map[string]ModelSpec{
		RoleChat: {Model: "text/model"}, PinKeyPrefix + RoleChat: {Model: "vision/model"},
	}}
	if got := capModels(&b); !reflect.DeepEqual(got, []string{"text/model", "vision/model"}) {
		t.Errorf("capModels = %v, want the role's model and the pin-only entry's", got)
	}
	only := Backend{ProviderClass: ProviderOpenRouter, ModelMap: map[string]ModelSpec{PinKeyPrefix + RoleChat: {Model: "vision/model"}}}
	if got := capModels(&only); !reflect.DeepEqual(got, []string{"vision/model"}) {
		t.Errorf("capModels of a pin-only row = %v, want [vision/model]", got)
	}
	moved := only
	moved.ModelMap = map[string]ModelSpec{PinKeyPrefix + RoleChat: {Model: "other/model"}}
	if capFingerprint(&only) == capFingerprint(&moved) {
		t.Error("the fingerprint does not move with the pinned model")
	}
	if pinned, _ := only.PinnedRow(RoleChat, "vision/model"); capFingerprint(&pinned) != capFingerprint(&only) {
		t.Error("the row as the pinned chain sees it has another fingerprint than the probed row")
	}
}

package config

import (
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/GottZ/ctx/internal/backends"
)

// entry is one registry row: the single source of truth binding a canonical
// settings key to its env var, type, default, mutability, secret class and
// parse strictness. F2 validates settings-writes against exactly this table.
type entry struct {
	Key    string // canonical settings key, e.g. "rerank.blend_weight"
	EnvVar string // env var name; "-" = no env source (settings-only from F2)
	Mut    string // hot | restart | coupled | coupled:embed-cache
	Secret string // "" | "fp" | "presence"
	// Strict carries the whole parse class, and the class has exactly two
	// states: no parse tag = tolerant (a malformed value WARNs and keeps the
	// default), parse:"strict" = the malformed value aborts the boot. There is
	// no third value — buildEntry rejects anything else, because entry has
	// nowhere to put it (parsetag_test.go pins both halves).
	Strict  bool   // parse:"strict" — malformed value is a boot abort
	Guard   string // "" | "sensitivity-downgrade" — lowering needs a confirm flag (F3 §3.5) | "federation-ingress" (bool) — turning it on needs the registered federation ingress (F-W8) | "toward-off" (bool) — a tenant may only switch it off past the _global value (#677)
	Tenancy string // tenant-overridable | global-only — MT3-W2: may a tenant override this key on top of _global?
	Scale   string // "" | "cosine": the value is a cosine (or cosine distance) of the serving embedding model's space (migration 202, cosine.go)
	Merge   string // "" | MergeMax: a tenant row raises the _global value (per entry for a floor) instead of replacing it (MergesByMax, issue #750)

	defRaw string       // raw default tag value
	defVal any          // default parsed through the same typed parser
	path   []int        // field index chain into Config
	typ    reflect.Type // leaf field type (drives the parser dispatch)
}

var (
	typString      = reflect.TypeOf("")
	typInt         = reflect.TypeOf(int(0))
	typFloat       = reflect.TypeOf(float64(0))
	typBool        = reflect.TypeOf(false)
	typProtocol    = reflect.TypeOf(backends.Protocol(""))
	typThink       = reflect.TypeOf(backends.ThinkMode(""))
	typDuration    = reflect.TypeOf(time.Duration(0))
	typHours       = reflect.TypeOf(Hours(0))
	typLocation    = reflect.TypeOf((*time.Location)(nil))
	typScopes      = reflect.TypeOf([]string(nil))
	typRoles       = reflect.TypeOf(RoleList(nil))
	typSensitivity = reflect.TypeOf(backends.Sensitivity(""))
	typScopeFloor  = reflect.TypeOf(ScopeFloor(nil))
)

var validMut = map[string]bool{
	"hot": true, "restart": true, "coupled": true, "coupled:embed-cache": true,
}

// Tenancy classes (MT3-W2): may a tenant override a key on top of _global, or
// does it live in _global only? The tag is MANDATORY — a missing or unknown
// value is a boot panic (registry() at :54), so no config key can escape the
// classification. The fail-closed posture is global-only: a key becomes
// tenant-writable only through an explicit, deliberate tenant-overridable tag,
// never by omission. Per-tenant resolution (W3) and the global-only gate
// (settings.toOverrides) consume this via IsGlobalOnly.
const (
	TenancyOverridable = "tenant-overridable"
	TenancyGlobalOnly  = "global-only"
)

var validTenancy = map[string]bool{
	TenancyOverridable: true, TenancyGlobalOnly: true,
}

// registry returns the parsed registry, built once. A malformed struct tag is
// a programmer error and panics at first use (covered by the registry tests).
var registry = sync.OnceValue(func() []entry {
	entries, err := buildRegistry(reflect.TypeOf(Config{}))
	if err != nil {
		panic(fmt.Sprintf("config: invalid registry: %v", err))
	}
	return entries
})

// EnvVars returns every env var the registry reads, in registry order. Test
// surface (golden-test env hygiene) and F2 contract (key ↔ env mapping).
func EnvVars() []string {
	out := make([]string, 0, len(registry()))
	for _, e := range registry() {
		if e.EnvVar != "-" {
			out = append(out, e.EnvVar)
		}
	}
	return out
}

// envVarByKey maps canonical key -> env var name ("" for env:"-" fields).
var envVarByKey = sync.OnceValue(func() map[string]string {
	m := make(map[string]string, len(registry()))
	for _, e := range registry() {
		if e.EnvVar == "-" {
			m[e.Key] = ""
			continue
		}
		m[e.Key] = e.EnvVar
	}
	return m
})

// buildRegistry walks the tagged config struct. Every exported leaf field
// must carry key + env + default + mut tags — an untagged field is an error,
// so no config field can exist outside the F2 settings contract.
func buildRegistry(root reflect.Type) ([]entry, error) {
	var out []entry
	seenKey := map[string]bool{}
	seenEnv := map[string]bool{}

	var visit func(t reflect.Type, base []int) error
	visit = func(t reflect.Type, base []int) error {
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() {
				continue // sources map — loader-internal, not a config field
			}
			path := append(append([]int{}, base...), i)
			key, hasKey := f.Tag.Lookup("key")
			if !hasKey {
				if f.Type.Kind() == reflect.Struct {
					if err := visit(f.Type, path); err != nil {
						return err
					}
					continue
				}
				return fmt.Errorf("field %s.%s has no key tag and is not a group struct", t.Name(), f.Name)
			}
			e, err := buildEntry(t.Name(), f, key, path)
			if err != nil {
				return err
			}
			if seenKey[e.Key] {
				return fmt.Errorf("duplicate key %q", e.Key)
			}
			seenKey[e.Key] = true
			if e.EnvVar != "-" {
				if seenEnv[e.EnvVar] {
					return fmt.Errorf("duplicate env var %q", e.EnvVar)
				}
				seenEnv[e.EnvVar] = true
			}
			out = append(out, e)
		}
		return nil
	}
	if err := visit(root, nil); err != nil {
		return nil, err
	}
	return out, nil
}

// shippedDefaultTag is the default tag of mcp.instructions: its default is not
// a literal but the newest wording of the shipped history
// (shippedMCPInstructions), so the wording lives in exactly one place and the
// registry default, every surface that renders it and the history agree by
// construction. No other key may carry it.
const shippedDefaultTag = "@shipped"

// GuardFederationIngress is the guard of a bool key that switches the model
// API on (gateway.enabled; wave F-W8, design/04 §4.6, §7.2 no. 1): a
// settings write that would make it true — PUT true, or a DELETE that falls
// back to a true env value — is a 409 while the router's federation ingress
// is not registered (handler/settings.go), and the boot refuses an effective
// true without it (cmd/ctxd gatewayIngressAssert).
const GuardFederationIngress = "federation-ingress"

// GuardTowardOff is the guard of a tenant-overridable bool key that switches
// something OFF when true (archive.opt_out, issue #677): a tenant-scope
// write may set it to true; false only while the key's _global value is
// false — a tenant-admin cannot undo the server-admin's "off" for every
// tenant (handler/settings.go: 403).
const GuardTowardOff = "toward-off"

// guardNeedsBool lists the valid guard tags ("" for none) and whether the
// guard needs a bool field.
var guardNeedsBool = map[string]bool{
	"":                      false,
	"sensitivity-downgrade": false,
	GuardFederationIngress:  true,
	GuardTowardOff:          true,
}

func buildEntry(owner string, f reflect.StructField, key string, path []int) (entry, error) {
	loc := fmt.Sprintf("%s.%s (%s)", owner, f.Name, key)

	env, hasEnv := f.Tag.Lookup("env")
	if !hasEnv || env == "" {
		return entry{}, fmt.Errorf("%s: missing env tag (use env:\"-\" for settings-only fields)", loc)
	}
	def, hasDef := f.Tag.Lookup("default")
	if !hasDef {
		return entry{}, fmt.Errorf("%s: missing default tag", loc)
	}
	if def == shippedDefaultTag {
		if key != "mcp.instructions" || f.Type != typString {
			return entry{}, fmt.Errorf("%s: default %q belongs to mcp.instructions alone", loc, def)
		}
		def = shippedMCPInstructions[len(shippedMCPInstructions)-1].Text
	}
	mut := f.Tag.Get("mut")
	if !validMut[mut] {
		return entry{}, fmt.Errorf("%s: invalid mut tag %q", loc, mut)
	}
	tenancy := f.Tag.Get("tenancy")
	if !validTenancy[tenancy] {
		return entry{}, fmt.Errorf("%s: invalid or missing tenancy tag %q (use %q | %q)",
			loc, tenancy, TenancyOverridable, TenancyGlobalOnly)
	}
	secret := f.Tag.Get("secret")
	if secret != "" && secret != "fp" && secret != "presence" {
		return entry{}, fmt.Errorf("%s: invalid secret tag %q", loc, secret)
	}
	parse := f.Tag.Get("parse")
	if parse != "" && parse != "strict" {
		return entry{}, fmt.Errorf("%s: invalid parse tag %q", loc, parse)
	}
	guard := f.Tag.Get("guard")
	if _, ok := guardNeedsBool[guard]; !ok {
		return entry{}, fmt.Errorf("%s: invalid guard tag %q", loc, guard)
	}
	if guardNeedsBool[guard] && f.Type != typBool {
		return entry{}, fmt.Errorf("%s: guard %q needs a bool field, not %s", loc, guard, f.Type)
	}
	scale := f.Tag.Get("scale")
	if scale != "" && (scale != ScaleCosine || f.Type != typFloat) {
		return entry{}, fmt.Errorf("%s: invalid scale tag %q (only %q, on a float field)", loc, scale, ScaleCosine)
	}
	merge, err := mergeTag(loc, f, tenancy)
	if err != nil {
		return entry{}, err
	}

	e := entry{
		Key:     key,
		EnvVar:  env,
		Mut:     mut,
		Secret:  secret,
		Strict:  parse == "strict",
		Guard:   guard,
		Tenancy: tenancy,
		Scale:   scale,
		Merge:   merge,
		defRaw:  def,
		path:    path,
		typ:     f.Type,
	}
	if parserFor(e.typ) == nil {
		return entry{}, fmt.Errorf("%s: unsupported field type %s", loc, e.typ)
	}
	defVal, err := parserFor(e.typ)(def, nil)
	if err != nil {
		return entry{}, fmt.Errorf("%s: malformed default %q: %w", loc, def, err)
	}
	e.defVal = defVal
	return e, nil
}

// mergeTag is the merge tag of f: "" or MergeMax, on a tenant-overridable
// scope floor or sensitivity field only (the compositions config.Build
// applies exist for those types).
func mergeTag(loc string, f reflect.StructField, tenancy string) (string, error) {
	merge := f.Tag.Get("merge")
	if merge != "" && (merge != MergeMax || (f.Type != typScopeFloor && f.Type != typSensitivity) || tenancy != TenancyOverridable) {
		return "", fmt.Errorf("%s: invalid merge tag %q (only %q, on a tenant-overridable scope floor or sensitivity field)", loc, merge, MergeMax)
	}
	return merge, nil
}

// MergeMax is the merge tag of a tenant-overridable key whose _global value
// is a lower bound for every tenant (issue #750; the owner's decision of
// 2026-12-19: _global is a compliance bound, it ensures that no backend of a
// lower classification than the operator's value is used; a tenant can make
// itself stricter, never looser). Its carriers are the four sensitivity keys
// of PoolConfig: pool.scope_sensitivity_floor, pool.llm_audit_min_sensitivity,
// pool.default_query_sensitivity and pool.default_block_sensitivity.
//
// A generation built from rows at several scopes (a tenant generation:
// _global and the tenant's scope) does not take the highest scope's row in
// place of the others for such a key: a tenant row raises the value before it
// — the _global row's, else the environment's or the default — to the higher
// level, per entry for a floor (config.Build, settings.toOverrides). A tenant
// row that sets a lower level, or for a floor leaves a scope out, lowers
// nothing. The rule lives in the generation, so every reader of a tenant
// generation gets it: the request generation of a key, the configuration the
// background resolves for a tenant, the owner fold (settings.OwnerFloor,
// settings.OwnerAuditMin) and every caller that reads one of the four fields
// of a generation directly.
//
// A row on such a key that does not take effect leaves the value unknown:
// Build records the key (Config.RowRefused), and sets a sensitivity field to
// credentials, the level no operator value is above (withRefused).
const MergeMax = "max"

// MergesByMax reports whether key's tenant rows raise its _global value
// instead of replacing it (MergeMax). Unknown keys do not.
func MergesByMax(key string) bool {
	return entryByKey()[key].Merge == MergeMax
}

// MergeMaxKeys lists the MergeMax keys in registry order: the keys whose
// _global value bounds the sensitivity at which content leaves the instance.
func MergeMaxKeys() []string {
	var out []string
	for _, e := range registry() {
		if e.Merge == MergeMax {
			out = append(out, e.Key)
		}
	}
	return out
}

// IsGlobalOnly reports whether a registry key is server-global — never
// tenant-overridable. Unknown keys are global-only by fail-closed default: a
// key the registry does not know cannot be proven tenant-safe. The F2 reload
// (settings.toOverrides) uses this to drop tenant-scope overrides on global-only
// keys before they reach config.Build — MT3-W2 §4.6: a tenant override on an
// embed-cache-coupled key would otherwise flush the process-wide shared embed
// cache across all tenants (R-SCALE6).
func IsGlobalOnly(key string) bool {
	e, ok := entryByKey()[key]
	if !ok {
		return true // unknown key: fail-closed
	}
	return e.Tenancy != TenancyOverridable
}

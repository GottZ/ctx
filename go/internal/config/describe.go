package config

import (
	"fmt"
	"maps"
	"reflect"
	"sync"
)

// KeyInfo is the exported registry metadata for one settings key — the F2
// GET /api/settings contract (and later the F4 settings UI's widget source).
// It carries everything the registry knows about a key EXCEPT live values:
// rendering an effective value goes through RenderValue, which applies the
// SurfaceAPI redaction rules.
type KeyInfo struct {
	Key        string // canonical settings key ("rerank.blend_weight")
	EnvVar     string // env var name; "" = no env source (settings-only)
	Type       string // typeName() — drives the UI widget choice
	Mutability string // hot | restart | coupled | coupled:embed-cache
	Sensitive  bool   // secret-class field: values are masked everywhere
	Guard      string // "" | "sensitivity-downgrade": lowering needs a confirm flag (F3 §3.5) | GuardFederationIngress: turning it on needs the registered federation ingress (F-W8)
	Tenancy    string // tenant-overridable | global-only (MT3-W2): the settings UI hides per-tenant editing on global-only keys
	Default    any    // registry default, rendered like RenderValue
	Desc       string // one-line operator description (keyDescriptions) — UI hint + search corpus
}

// typeNames maps the registry leaf types to their wire names. The names are
// API contract (settings UI widget dispatch) — change them only with the
// consumers.
var typeNames = map[reflect.Type]string{
	typString:      "string",
	typInt:         "int",
	typFloat:       "float",
	typBool:        "bool",
	typProtocol:    "protocol",
	typThink:       "think",
	typDuration:    "seconds",
	typHours:       "hours",
	typLocation:    "timezone",
	typScopes:      "scopes",
	typRoles:       "roles",
	typSensitivity: "sensitivity",
	typScopeFloor:  "scope_floor",
}

// keyInfos builds the exported view once. Registry order == struct order, the
// stable order GET /api/settings renders.
var keyInfos = sync.OnceValue(func() []KeyInfo {
	out := make([]KeyInfo, 0, len(registry()))
	for _, e := range registry() {
		desc, ok := keyDescriptions[e.Key]
		if !ok || desc == "" {
			// Same fail-loud posture as a malformed registry tag: a key
			// without a description is a programmer error, caught by any
			// test touching the registry — never a silent blank UI row.
			panic("config: key " + e.Key + " has no entry in keyDescriptions")
		}
		out = append(out, KeyInfo{
			Key:        e.Key,
			EnvVar:     envVarByKey()[e.Key],
			Type:       typeNames[e.typ],
			Mutability: e.Mut,
			Sensitive:  e.Secret != "",
			Guard:      e.Guard,
			Tenancy:    e.Tenancy,
			Default:    renderField(e, reflect.ValueOf(e.defVal), SurfaceAPI),
			Desc:       desc,
		})
	}
	return out
})

// Keys returns the registry metadata for every settings key, in registry
// order. The slice is shared — callers must not mutate it.
func Keys() []KeyInfo {
	return keyInfos()
}

// KeyByName returns the metadata for one canonical key.
func KeyByName(key string) (KeyInfo, bool) {
	for _, k := range keyInfos() {
		if k.Key == key {
			return k, true
		}
	}
	return KeyInfo{}, false
}

// ParseValue is the typed value of raw, one stored or written scalar
// (settings.ScalarValue), under the parser of key: the one Build applies to a
// settings row. An error names the reason; a key the registry does not know
// is one.
func ParseValue(key, raw string) (any, error) {
	e, ok := entryByKey()[key]
	if !ok {
		return nil, fmt.Errorf("unknown settings key %q", key)
	}
	return parserFor(e.typ)(raw, e.defVal)
}

// RenderValue renders the effective value of one key from this snapshot under
// the SurfaceAPI redaction rules: secret-class values are presence-only
// ("set"/""), .host URLs are userinfo-redacted, durations/hours/timezones
// render as their string forms. ok=false for unknown keys.
//
// Note for the settings API: for sensitive keys this is only the fail-safe
// floor — the handler applies the §3.4 masking rule on top ("(set via env)" /
// secret_ref name), because a DB-sourced sensitive value in the snapshot is
// the RESOLVED plaintext and must never be rendered from here.
func RenderValue(c *Config, key string) (any, bool) {
	e, ok := entryByKey()[key]
	if !ok {
		return nil, false
	}
	rv := reflect.ValueOf(c).Elem()
	return renderField(e, rv.FieldByIndex(e.path), SurfaceAPI), true
}

// WithValue is c with the registry key key at value from source, for a reader
// that shows what holds in place of the scope's own value (the settings API,
// settings.TenantWide). value is of the field's type. A copy: c is a published
// generation, which its readers share.
func (c *Config) WithValue(key string, value any, source string) *Config {
	next := *c
	reflect.ValueOf(&next).Elem().FieldByIndex(entryByKey()[key].path).Set(reflect.ValueOf(value))
	next.sources = maps.Clone(c.sources)
	next.sources[key] = source
	return &next
}

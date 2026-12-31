package config

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/GottZ/ctx/internal/backends"
)

// Severity classifies an Issue. Any SeverityError aborts startup (after all
// issues are logged) and rejects a Store.Replace.
type Severity int

// Severity levels.
const (
	SeverityWarn Severity = iota
	SeverityError
)

// String renders the severity for the boot dump / F2 API responses.
func (s Severity) String() string {
	if s == SeverityError {
		return "error"
	}
	return "warn"
}

// Issue is one parse or validation finding, addressed by canonical registry
// key. Msg is human-readable and goes 1:1 into the F2 API response.
// Convention: URLs are embedded ONLY via (*url.URL).Redacted() — never raw.
// On url.Parse FAILURES no *url.URL exists to redact and (*url.Error).Error()
// embeds the RAW input (`parse "<raw>": …`) — Msg must then carry only the
// field name and a generic reason, never the error text (§3.5 userinfo leak).
type Issue struct {
	Field    string
	Severity Severity
	Msg      string
}

// HasErrors reports whether any issue is fatal.
func HasErrors(issues []Issue) bool {
	for _, is := range issues {
		if is.Severity == SeverityError {
			return true
		}
	}
	return false
}

// parser converts one raw source value to the field's typed value. def is the
// entry's parsed default (only the scopes parser falls back to it). A non-nil
// error means "value unusable" — the caller substitutes the default and emits
// an Issue with the entry's strictness as severity.
type parser func(raw string, def any) (any, error)

func parserFor(t reflect.Type) parser {
	switch t {
	case typString:
		return func(raw string, _ any) (any, error) { return raw, nil }
	case typInt:
		return parseIntValue
	case typFloat:
		return parseFloatValue
	case typBool:
		// Deliberately exact-match like the legacy `getEnv(...) == "true"`:
		// "1", "TRUE", "yes" are all false. Equivalence over convenience.
		return func(raw string, _ any) (any, error) { return raw == "true", nil }
	case typProtocol:
		return func(raw string, _ any) (any, error) { return backends.Protocol(raw), nil }
	case typThink:
		return func(raw string, _ any) (any, error) { return backends.ThinkMode(raw), nil }
	case typDuration:
		return parseDurationSeconds
	case typHours:
		return parseHoursValue
	case typLocation:
		return parseLocationValue
	case typScopes:
		return parseScopesValue
	case typRoles:
		return parseRoleListValue
	case typSensitivity:
		return parseSensitivityValue
	case typScopeFloor:
		return parseScopeFloorValue
	}
	return nil
}

// parseSensitivityValue admits exactly the four defined levels — the value
// feeds a numeric rank comparison in the trust gate, so an unknown level is a
// broken gate, not a "new tenant value" (F3 §2.3a).
func parseSensitivityValue(raw string, _ any) (any, error) {
	s := backends.Sensitivity(raw)
	if !backends.ValidSensitivity(s) {
		return nil, fmt.Errorf("invalid sensitivity %q (credentials|personal|internal|public)", raw)
	}
	return s, nil
}

// parseScopeFloorValue parses the scope→min-sensitivity JSON map (F3 §2.3d).
// The value travels as a JSON STRING through the scalar settings layer
// (consistent with scopes/timezone — the registry is string-sourced). Scope
// keys are free-form (scope is the generalized VARCHAR); levels are hard.
// JSON null is no map (issue #750, B7 of the check of #762): it decoded to an
// empty floor and counted as "no floor"; it is refused like any other value
// that is not an object, so a write gets a 422 and a stored row stops the
// sends on the floor (Config.RowRefused). "No floor" is written {}.
func parseScopeFloorValue(raw string, _ any) (any, error) {
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil || m == nil {
		return nil, fmt.Errorf("invalid scope floor (want JSON object {\"scope\":\"sensitivity\"})")
	}
	out := make(ScopeFloor, len(m))
	for scope, v := range m {
		s := backends.Sensitivity(v)
		if !backends.ValidSensitivity(s) {
			return nil, fmt.Errorf("scope floor %q: invalid sensitivity %q", scope, v)
		}
		out[scope] = s
	}
	return out, nil
}

func parseIntValue(raw string, _ any) (any, error) {
	n, err := strconv.Atoi(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid integer %q", raw)
	}
	return n, nil
}

func parseFloatValue(raw string, _ any) (any, error) {
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid number %q", raw)
	}
	return f, nil
}

// maxDurationSeconds is the largest whole second a time.Duration can hold —
// beyond it the `n * time.Second` multiply below wraps.
const maxDurationSeconds = int64(math.MaxInt64) / int64(time.Second)

// parseDurationSeconds keeps the legacy bare-int-seconds form of
// CTX_DREAM_IDLE_WAIT and every other time.Duration key.
//
// The range check is the parser's own class of statement — "unrepresentable
// as this type", the same class as "abc" — and it can live NOWHERE else: the
// wrap produces a PLAUSIBLE SMALL POSITIVE duration (9223372036854 s renders
// as -775.808ms, 9223372036855 s as 224.192ms), so no downstream range check
// can tell it from a configured value. Symmetric on purpose — a large
// negative input wraps into the positive range just as invisibly.
//
// The SIGN is deliberately NOT checked here: -30 is representable, and
// rejecting it in the parser would degrade 33 of the 37 seconds keys to
// WARN + registry default (only the four parse:"strict" dispatch.* keys
// abort). Negatives are V17's job in Validate, which is fatal for every key.
func parseDurationSeconds(raw string, _ any) (any, error) {
	n, err := strconv.Atoi(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid seconds value %q", raw)
	}
	if int64(n) > maxDurationSeconds || int64(n) < -maxDurationSeconds {
		return nil, fmt.Errorf("seconds value %q out of range (max ±%d s)", raw, maxDurationSeconds)
	}
	return time.Duration(n) * time.Second, nil
}

func parseHoursValue(raw string, _ any) (any, error) {
	h, ok := parseCooldownHours(raw)
	if !ok {
		return nil, fmt.Errorf("invalid duration %q (want h|d|w|m|y suffix or bare hours)", raw)
	}
	return Hours(h), nil
}

func parseLocationValue(raw string, _ any) (any, error) {
	if raw == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(raw)
	if err != nil {
		return nil, fmt.Errorf("unknown timezone %q", raw)
	}
	return loc, nil
}

// parseScopesValue keeps the legacy parseScopes semantics: comma-split, trim,
// drop empty parts; an input with no usable part falls back to the default
// (now with a WARN instead of silently).
func parseScopesValue(raw string, def any) (any, error) {
	parts := strings.Split(raw, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	if len(result) == 0 {
		return def, fmt.Errorf("no non-empty scope in %q", raw)
	}
	return result, nil
}

// roleNameRE is the pool-role rule of the model aliases: the CHECK
// ck_model_aliases_role of migration 162, which handler/model_alias_manage.go
// mirrors as modelAliasRoleRE. A role list names alias roles, so a part this
// rule refuses could never match one. config cannot import the handler (the
// handler imports config); TestRoleNameRuleIsTheAliasRoleCheck pins the
// pattern to the migration instead.
var roleNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9:_-]{0,63}$`)

// parseRoleListValue parses a RoleList. The empty list is a value: "" (or
// only blanks and commas) yields an empty, non-nil list — the difference to
// parseScopesValue. Parts are comma-split and trimmed, empty parts drop out
// (the scopes rule), a repeated role keeps its first position: the list is a
// set, and refusing a harmless repeat would cost a tolerant key its whole
// value (WARN + default). Every part must pass roleNameRE; one invalid part
// refuses the whole value.
func parseRoleListValue(raw string, _ any) (any, error) {
	parts := strings.Split(raw, ",")
	out := make(RoleList, 0, len(parts))
	for _, p := range parts {
		role := strings.TrimSpace(p)
		if role == "" || slices.Contains(out, role) {
			continue
		}
		if !roleNameRE.MatchString(role) {
			return nil, fmt.Errorf("invalid role %q (want a pool role: 1-64 characters of [a-z0-9:_-], starting with a letter or digit)", role)
		}
		out = append(out, role)
	}
	return out, nil
}

// cooldownUnitHours maps the domain duration suffixes to hours. Deliberately
// NOT Go's time.ParseDuration: that uses m=minutes / s=seconds (meaningless
// for re-dream intervals, and m=minutes is a months trap). Here the units are
// the ones that make sense for cooldowns — h/d/w/m/y — with m = month (30d).
var cooldownUnitHours = map[byte]float64{
	'h': 1,
	'd': 24,
	'w': 24 * 7,
	'm': 24 * 30,
	'y': 24 * 365,
}

// parseCooldownHours parses a cooldown duration to hours. Accepts a unit
// suffix h|d|w|m|y (e.g. "12h", "45d", "1w", "1m", "1y") or a bare number
// (interpreted as hours). Returns (hours, true) on success; (0, false) on a
// malformed value so callers fall back to their default.
func parseCooldownHours(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	last := s[len(s)-1]
	if mult, ok := cooldownUnitHours[last|0x20]; ok { // |0x20 lowercases ASCII letter
		n, err := strconv.ParseFloat(strings.TrimSpace(s[:len(s)-1]), 64)
		if err != nil || n < 0 {
			return 0, false
		}
		return n * mult, true
	}
	// No recognized suffix → bare number is hours.
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// fromSources builds a Config from a lookup keyed by CANONICAL REGISTRY KEY
// (not env var) — F2 stacks its settings lookup in front of the env lookup
// without a signature break; fields without an env var (scheduler.home_scope)
// need no special path. lookup returns (value, true) when the source provides
// the key; empty/absent values return false (legacy getEnv semantics: empty
// env == unset).
func fromSources(lookup func(key string) (string, bool)) (*Config, []Issue) {
	entries := registry()
	c := &Config{sources: make(map[string]string, len(entries))}
	rv := reflect.ValueOf(c).Elem()
	var issues []Issue

	for _, e := range entries {
		val := e.defVal
		src := "default"
		if raw, ok := lookup(e.Key); ok {
			parsed, err := parserFor(e.typ)(raw, e.defVal)
			switch {
			case err == nil:
				val = parsed
				src = "env"
			case e.Strict:
				// Today's fatal-parse paths (getEnvInt + timezone): the value
				// stays default, the SeverityError aborts boot after logging.
				issues = append(issues, Issue{Field: e.Key, Severity: SeverityError, Msg: err.Error()})
			default:
				// Today's silent getEnv*Safe fallbacks — same default, now
				// visible (Delta 3).
				issues = append(issues, Issue{Field: e.Key, Severity: SeverityWarn,
					Msg: fmt.Sprintf("%s — using default %q", err.Error(), e.defRaw)})
			}
		}
		if s, isSlice := val.([]string); isSlice {
			// Fresh slice per config generation — snapshots never share
			// mutable backing arrays (immutability convention).
			val = slices.Clone(s)
		}
		if r, isRoles := val.(RoleList); isRoles {
			val = slices.Clone(r) // same rule for the role lists
		}
		rv.FieldByIndex(e.path).Set(reflect.ValueOf(val))
		c.sources[e.Key] = src
	}
	return c, issues
}

// Defaults builds a Config from the registry defaults alone — no env, no
// settings: what an installation on which nobody set anything runs on.
//
// It was introduced (A02-W5) as the comparison base of the conditional env
// backend seed; β1 removed that seed, so no production code calls it. It is
// kept because it is the only exported form of "the registry defaults as a
// Config", and 11 call sites across 9 test files rest on it (internal/events
// 4 files, internal/handler 4, internal/config 1) — deleting it would make
// each of them build that base by hand. The earlier note here tied the
// function to the Achse-01 key retirement; that retirement has landed.
//
// No Issues can arise — the default path never parses a raw value — so the
// slice is dropped rather than pushed onto every caller.
func Defaults() *Config {
	c, _ := fromSources(func(string) (string, bool) { return "", false })
	return c
}

// FromEnv parses the environment into a Config: fromSources with an env
// lookup (registry maps key → env var; env:"-" fields skip the env source),
// then the installation's defaults on the keys the environment left at their
// built-in default (applyInstallDefaults). Callers run Validate afterwards
// and abort on HasErrors.
func FromEnv() (*Config, []Issue) {
	byKey := envVarByKey()
	c, issues := fromSources(func(key string) (string, bool) {
		envVar := byKey[key]
		if envVar == "" {
			return "", false
		}
		v := os.Getenv(envVar)
		if v == "" {
			return "", false
		}
		return v, true
	})
	applyInstallDefaults(c)
	return c, issues
}

// SourceInstall is the sources label of a key that carries the installation's
// default instead of the built-in one: the database decided it when it was
// installed (migrations 192 and 218, issues #492 and #342), and neither the
// environment nor a settings row set the key.
// The settings API passes it through as "install".
const SourceInstall = "install"

// dreamInstallDefault is this process's installation default of
// dream.enabled: true when the database recorded at its first migration run
// that it is a new installation (context_install.dream_default). Set once at
// boot, after the migrations and before the first config generation that
// serves (cmd/ctxd); every later FromEnv — the boot's, each reload's and each
// tenant overlay's candidate build (config.Build) — reads it, so no generation
// can fall back to the built-in false while the dream workers run.
var dreamInstallDefault atomic.Bool

// SetDreamInstallDefault records the installation's default of dream.enabled
// (see dreamInstallDefault).
func SetDreamInstallDefault(on bool) { dreamInstallDefault.Store(on) }

// searchInstallDefault is this process's installation default of
// search.leave_out_never_ranked: true when the first migration run of the
// database had migration 218 (context_install.leave_out_never_ranked_default,
// issue #342). Set and read like dreamInstallDefault. The key is hot and
// tenant-overridable, so settings rows are laid over it (Build).
var searchInstallDefault atomic.Bool

// SetSearchInstallDefault records the installation's default of
// search.leave_out_never_ranked (see searchInstallDefault).
func SetSearchInstallDefault(on bool) { searchInstallDefault.Store(on) }

// applyInstallDefaults puts the installation's defaults on c. Only a key the
// environment left unset takes one ("default" in the sources map): an
// explicit CTX_DREAM_ENABLED or CTX_SEARCH_LEAVE_OUT_NEVER_RANKED decides in
// both directions, and since booleans match "true" exactly, any other value it
// carries is an explicit false.
func applyInstallDefaults(c *Config) {
	apply := func(key string, on bool, field *bool) {
		if on && c.sources[key] == "default" {
			*field = true
			c.sources[key] = SourceInstall
		}
	}
	apply("dream.enabled", dreamInstallDefault.Load(), &c.Dream.Enabled)
	apply("search.leave_out_never_ranked", searchInstallDefault.Load(), &c.Search.LeaveOutNeverRanked)
}

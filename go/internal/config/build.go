package config

import (
	"fmt"
	"reflect"
	"slices"
	"sync"

	"github.com/GottZ/ctx/internal/backends"
)

// Source labels recorded in the sources map for an admitted override. Build
// stamps SourceSettings by default; the per-tenant overlay (06-C2) stamps
// SourceTenant on the keys a tenant-scope row won, so Source(key) and the boot
// dump attribute a tenant override instead of showing the generic operator
// label. (The env/default origins are stamped elsewhere, by FromEnv.)
const (
	SourceSettings = "settings"
	SourceTenant   = "tenant"
)

// Override is one context_settings row addressed to this build: the canonical
// registry key plus the raw scalar string form of its JSONB value (the
// settings package unwraps JSON strings/numbers/booleans before calling Build,
// so both sources — env and DB — share one typed parser per field). Source is
// the sources-map label to record for this override; the zero value defaults to
// SourceSettings, the per-tenant overlay sets SourceTenant for tenant-won keys
// (06-C2). It does not affect the effective value, only its attribution.
//
// Several overrides of one key are applied in order: the last one wins, and
// on a MergeMax key each one after the first raises the value (per entry for
// a floor) instead (the caller passes them lowest precedence first). Raise
// marks an override of a MergeMax key that raises the value before it even
// as the first: a tenant row (settings.toOverrides), whose lower bound is the
// _global value — the _global row's, else the environment's or the default
// (issue #750). Refused marks a row the caller could not read a value from
// (settings: a value that is not a JSON scalar; the caller has said why):
// Build applies nothing for it and records the key as refused
// (Config.RowRefused), as it does for an override it refuses itself. A tenant
// row refused that way carries Raise too: the _global value stays known beside
// it (Config.GlobalSensitivity).
type Override struct {
	Key     string
	Value   string
	Source  string
	Raise   bool
	Refused bool
}

// SecretResolver resolves a secret_ref value (the NAME of a context_secrets
// row) to its plaintext. Implementations must keep error messages free of the
// ref value and of any plaintext: until the F2 write-gate (W6) enforces the
// ref format on settings writes, a provider key mistakenly stored AS the ref
// value would otherwise leak into WARN logs through the error path.
type SecretResolver func(name string) (string, error)

// entryByKey indexes the registry by canonical key, built once.
var entryByKey = sync.OnceValue(func() map[string]entry {
	m := make(map[string]entry, len(registry()))
	for _, e := range registry() {
		m[e.Key] = e
	}
	return m
})

// admittedOverride is one override that passed admission: its registry entry,
// the parsed (or secret-resolved) typed value, and the sources-map label to
// record (carried through from Override.Source).
type admittedOverride struct {
	e      entry
	val    any
	source string
	raise  bool
}

// Build constructs the effective runtime config: env base overlaid with
// context_settings overrides (precedence DB override > env > default; the
// sources map records "settings" for overlaid keys). Secret-class values are
// secret_refs and resolve to plaintext via resolve — in-memory only, no issue
// message ever carries a resolved value (§3.3 log invariant, pinned by the
// leak-scan test).
//
// Boot tolerance (W17): nothing in the override layer is ever fatal. Every
// unusable override — unknown key, non-hot mutability, parse failure (even on
// parse:"strict" fields: strictness is an env-input contract, a DB row must
// never gain boot-abort power), failed secret resolution, validation error —
// degrades to a WARN naming field and reason while the env/default value
// stays active. SeverityError in the returned issues can therefore only
// originate from the env base itself, which the boot already fail-fasted on.
//
// Every key on which an override was refused, at admission, by a validation
// drop or by the withdrawal of all overrides, or marked Refused by the
// caller, is recorded in the generation (RowRefused, issue #758): tolerance
// keeps the boot alive, and a caller that applies the key as a floor learns
// that the value is not the one the settings hold.
func Build(overrides []Override, resolve SecretResolver) (*Config, []Issue) {
	var issues []Issue
	refused := refusals{}
	adm := make([]admittedOverride, 0, len(overrides))
	for _, o := range overrides {
		if o.Refused {
			refused.add(o.Key, o.Raise)
			continue
		}
		a, warn := admitOverride(o, resolve)
		if warn != nil {
			issues = append(issues, *warn)
			refused.add(o.Key, o.Raise)
			continue
		}
		adm = append(adm, a)
	}

	// Validate-with-individual-drop: build a fresh candidate per iteration
	// (Validate normalizes in place, so every pass restarts from the env
	// base), then drop exactly the overrides whose fields carry a
	// SeverityError (of several such keys, the ones that fail alone, all of
	// them when none does: dropOffenders). An error not attributable to any
	// override (env-level, or cross-field through an env value) withdraws ALL
	// overrides — the final pass returns the pure env build: degraded, loud,
	// never fatal.
	for {
		candidate, runIssues := buildCandidate(adm)
		if !HasErrors(runIssues) {
			return withRefused(candidate, refused), append(issues, runIssues...)
		}

		keep, dropWarns := dropOffenders(adm, runIssues)
		if len(dropWarns) > 0 {
			issues = append(issues, dropWarns...)
			for _, w := range dropWarns {
				refused.add(w.Field, false) // one WARN per dropped override, Field is its key
			}
			adm = keep
			continue
		}
		if len(adm) > 0 {
			issues = append(issues, Issue{Field: "settings", Severity: SeverityWarn,
				Msg: fmt.Sprintf("validation failed on non-overridden fields — withdrawing all %d DB overrides for this generation", len(adm))})
			for _, a := range adm {
				refused.add(a.e.Key, a.raise)
			}
			adm = nil
			continue
		}
		// Pure env build still carries errors: surface them unchanged (the
		// boot path has already exited on env errors before any Build call).
		return withRefused(candidate, refused), append(issues, runIssues...)
	}
}

// refusals are the keys on which an override did not take effect. The value is
// true where one of them was not a tenant row (Override.Raise): the value at
// _global is then not known either.
type refusals map[string]bool

func (r refusals) add(key string, tenantRow bool) {
	r[key] = r[key] || !tenantRow
}

// withRefused records refused in c (Config.RowRefused). An empty set leaves
// the field nil, so a build without refusals equals the env build it starts
// from.
//
// A refused MergeMax sensitivity key is set to credentials (issue #750): its
// value bounds the level at which content leaves the instance, and the row
// that did not take effect may have set it higher than what the generation
// holds; credentials is above every level an operator can set, so no reader
// of the field sends below the operator's value. A floor has no such value
// (it names scopes); its readers check RowRefused and send nothing. The value
// at _global (Config.GlobalSensitivity) is credentials the same way, except
// where every refused row is the tenant's: then it is the one it was.
func withRefused(c *Config, refused refusals) *Config {
	if len(refused) == 0 {
		return c
	}
	c.refused = make(map[string]bool, len(refused))
	rv := reflect.ValueOf(c).Elem()
	for key, atGlobal := range refused {
		c.refused[key] = true
		if e, ok := entryByKey()[key]; ok && e.Merge == MergeMax && e.typ == typSensitivity {
			global := backends.SensCredentials
			if !atGlobal {
				global = c.GlobalSensitivity(key)
			}
			c.setGlobalSens(key, global)
			rv.FieldByIndex(e.path).Set(reflect.ValueOf(backends.SensCredentials))
		}
	}
	return c
}

// setGlobalSens records level as key's value at _global (GlobalSensitivity).
func (c *Config) setGlobalSens(key string, level backends.Sensitivity) {
	if c.globalSens == nil {
		c.globalSens = map[string]backends.Sensitivity{}
	}
	c.globalSens[key] = level
}

// admitOverride gates one override against the registry: key known, mutability
// hot, value parseable (or secret_ref resolvable). Returns the typed value or
// the WARN explaining why the override is ignored.
func admitOverride(o Override, resolve SecretResolver) (admittedOverride, *Issue) {
	warn := func(msg string) *Issue {
		return &Issue{Field: o.Key, Severity: SeverityWarn, Msg: msg}
	}
	e, ok := entryByKey()[o.Key]
	if !ok {
		// Risk 7 (code downgrade): a row written by a newer binary stays
		// dormant until the binary catches up — visible, never fatal.
		return admittedOverride{}, warn("unknown settings key — override ignored")
	}
	if e.Mut != "hot" && e.Mut != "coupled:embed-cache" {
		// restart keys take effect only at process start (§7.3: no pending
		// state in F2), coupled keys need a re-embed migration no override can
		// deliver, and the server.* DSN group must stay env-only — the pool
		// that LOADED the override is bound to the env DSN (circular).
		// coupled:embed-cache is admitted here and has been UNOCCUPIED since
		// β7 cut the embed tuple (its last carriers were embed host+protocol;
		// the dream_embed pair left in β5). The admission was granted in G16
		// because the settings write path flushed context_embed_cache on an
		// effective change (X2) — that flush went with the tuple, so a NEW key
		// taking this tag would be admitted WITHOUT one. Whoever adds the next
		// carrier owes it a flush obligation, on the pool side (α5,
		// events/listener.go) or here.
		return admittedOverride{}, warn(fmt.Sprintf("key is not runtime-overridable (mutability %q) — override ignored", e.Mut))
	}
	if e.Secret != "" {
		if e.typ != typString {
			return admittedOverride{}, warn("secret-class field is not string-typed — override ignored")
		}
		if resolve == nil {
			return admittedOverride{}, warn("secret_ref set but no secret resolver available — override ignored, env/default value stays")
		}
		plaintext, err := resolve(o.Value)
		if err != nil {
			// err comes from the SecretResolver contract: name-free,
			// value-free — safe to embed.
			return admittedOverride{}, warn(fmt.Sprintf("secret_ref resolution failed (%v) — override ignored, env/default value stays", err))
		}
		return admittedOverride{e: e, val: plaintext, source: o.Source}, nil
	}
	val, err := parserFor(e.typ)(o.Value, e.defVal)
	if err != nil {
		// WARN even on parse:"strict" fields — boot tolerance (W17): the env
		// path keeps its SeverityError, the DB path never aborts a boot.
		return admittedOverride{}, warn(fmt.Sprintf("%v — override ignored, env/default value stays", err))
	}
	return admittedOverride{e: e, val: val, source: o.Source, raise: o.Raise}, nil
}

// buildCandidate assembles env base + admitted overrides and validates. The
// env base is re-parsed per call: Validate normalizes in place, and snapshots
// must never share mutable state across generations.
func buildCandidate(adm []admittedOverride) (*Config, []Issue) {
	c, issues := FromEnv()
	rv := reflect.ValueOf(c).Elem()
	set := map[string]bool{}
	for _, a := range adm {
		val := a.val
		if s, isSlice := val.([]string); isSlice {
			// Same immutability rule as fromSources: fresh backing array per
			// generation.
			val = slices.Clone(s)
		}
		if r, isRoles := val.(RoleList); isRoles {
			val = slices.Clone(r)
		}
		if a.e.Merge == MergeMax && (set[a.e.Key] || a.raise) {
			// A later row of a MergeMax key, and a tenant row, raises what is
			// there — the earlier rows, else the env/default value — per scope
			// for a floor; it does not replace it (issue #750).
			switch v := val.(type) {
			case ScopeFloor:
				val = raiseFloor(rv.FieldByIndex(a.e.path).Interface().(ScopeFloor), v)
			case backends.Sensitivity:
				if _, known := c.globalSens[a.e.Key]; a.raise && !known {
					c.setGlobalSens(a.e.Key, c.GlobalSensitivity(a.e.Key)) // before the first tenant row
				}
				val = backends.MaxSensitivity(rv.FieldByIndex(a.e.path).Interface().(backends.Sensitivity), v)
			}
		}
		set[a.e.Key] = true
		rv.FieldByIndex(a.e.path).Set(reflect.ValueOf(val))
		src := a.source
		if src == "" {
			src = SourceSettings
		}
		c.sources[a.e.Key] = src
	}
	issues = append(issues, Validate(c)...)
	return c, issues
}

// raiseFloor returns a fresh floor holding, per scope, the higher level of
// below and above: a scope only one of them names keeps that one's level.
func raiseFloor(below, above ScopeFloor) ScopeFloor {
	out := make(ScopeFloor, len(below)+len(above))
	for s, l := range below {
		out[s] = l
	}
	for s, l := range above {
		out[s] = out.Apply(l, s)
	}
	return out
}

// dropOffenders removes every admitted override whose field carries a
// SeverityError in issues, emitting one WARN per drop that names field and
// reason. keep aliases nothing from adm's backing array growth path; the
// returned warns are empty when no error was attributable to an override.
//
// A rule over several keys puts its issue on each of them (V24), so an error
// on more than one overridden key may come from their combination. Those keys
// are then tried one at a time (failsAlone) and only the ones that fail alone
// are withdrawn; when each holds alone, the combination is the offence and
// all of them go (#733).
func dropOffenders(adm []admittedOverride, issues []Issue) (keep []admittedOverride, warns []Issue) {
	reason := map[string]string{}
	for _, is := range issues {
		if is.Severity == SeverityError {
			if _, seen := reason[is.Field]; !seen {
				reason[is.Field] = is.Msg
			}
		}
	}
	if alone := failsAlone(adm, reason); len(alone) > 0 {
		reason = alone
	}
	for _, a := range adm {
		msg, offending := reason[a.e.Key]
		if !offending {
			keep = append(keep, a)
			continue
		}
		warns = append(warns, Issue{Field: a.e.Key, Severity: SeverityWarn,
			Msg: fmt.Sprintf("settings override dropped: %s — keeping env/default value", msg)})
	}
	return keep, warns
}

// failsAlone returns, of the overridden keys reason names, the ones that fail
// on their own, each with the reason of that build: every key is built on the
// overrides that carry no error plus its own rows, and fails alone when that
// build puts an error on it again. nil with fewer than two such keys (there is
// nothing to tell apart) and when none fails alone.
func failsAlone(adm []admittedOverride, reason map[string]string) map[string]string {
	var base []admittedOverride
	var offending []string
	for _, a := range adm {
		if _, bad := reason[a.e.Key]; !bad {
			base = append(base, a)
		} else if !slices.Contains(offending, a.e.Key) {
			offending = append(offending, a.e.Key)
		}
	}
	if len(offending) < 2 {
		return nil
	}
	alone := map[string]string{}
	for _, key := range offending {
		try := slices.Clone(base)
		for _, a := range adm {
			if a.e.Key == key {
				try = append(try, a)
			}
		}
		_, issues := buildCandidate(try)
		for _, is := range issues {
			if is.Severity == SeverityError && is.Field == key {
				alone[key] = is.Msg
				break
			}
		}
	}
	if len(alone) == 0 {
		return nil
	}
	return alone
}

// Package settings owns the F2 reload pipeline: it loads the
// context_settings override layer from the DB, resolves secret_ref values
// through the sealbox, builds the effective config via config.Build and
// publishes it — at boot into the initial snapshot (Bootstrap), at runtime
// through config.Store.Replace (Reload, called by the W5/W6 handlers and the
// G16 NOTIFY listener).
//
// Boot tolerance (W17) is the package invariant: NOTHING in this layer is
// ever fatal. Kill switch, unreachable DB, missing table (pre-051 schema),
// corrupt values, missing or wrong master key — each degrades to a WARN (or
// one Info line for the kill switch) while the env/default config stays
// active. Where the value of a key bounds the sensitivity at which content
// leaves the instance, degrading means sending nothing on it (issue #750):
// a row that cannot be read, and a start whose rows were not read, mark the
// key refused (Config.RowRefused, RefusedRow).
//
// Logging invariant (§3.3): log lines name KEYS and SOURCES, never resolved
// sensitive values — resolved secret_ref plaintexts exist only inside the
// in-memory snapshot. Pinned by the leak-scan test.
package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/sealbox"
	"github.com/GottZ/ctx/internal/store"
)

// BackendSecretResolver builds the api_key_ref resolver for the backend
// pool (F3-P1). The sealbox is constructed per call so a master-key rotation
// (§3.6 sweep) needs no resolver rebuild; errors stay name- and value-free
// by the store.ResolveSecret contract. Backends with unresolvable refs stay
// keyless in the snapshot until a reload resolves them: the one a write
// starts, or the one the row's next refusal starts (backends.ReloadForKey).
// An error that answers that there is no key wraps backends.ErrNoKey; a read
// the database refused does not.
//
// Resolution is bound to the ROW's scope and host (store.BackendSecretScopes):
// a _global row reads _global; a tenant row reads its own tenant scope and —
// only behind that tenant's allow_shared_secrets opt-in, and only when a
// _global row carrying the same api_key_ref points at the row's origin —
// _global. Before 2026-10-31 every row resolved _global regardless of its
// scope, so a tenant-admin could point a row with a base_url it controls at an
// operator secret by name and receive the operator's provider key on the next
// chain call (GHSA §1); the opt-in alone still let it pick that base_url (§B).
// The host check runs at every reload, so an operator re-hosting or deleting
// its row leaves a tenant row that leaned on it keyless. A server-managed name
// (a project's forge token or webhook key, an OAuth client secret) resolves
// for no row (store.ResolveRefSecret): a row that names one, written before
// backend-create refused it, stays keyless.
func BackendSecretResolver(pool *pgxpool.Pool) backends.SecretResolver {
	return func(ctx context.Context, name, scope, host string) (string, error) {
		if strings.TrimSpace(os.Getenv(sealbox.EnvKey)) == "" {
			return "", fmt.Errorf("%w: secrets master key not configured", backends.ErrNoKey)
		}
		box, err := sealbox.FromEnv()
		if err != nil {
			return "", fmt.Errorf("%w: secrets master key unusable", backends.ErrNoKey)
		}
		scopes, err := store.BackendSecretScopes(ctx, pool, scope, name, host)
		if err != nil {
			return "", err
		}
		var last error
		for i, s := range scopes {
			plaintext, rerr := store.ResolveRefSecret(ctx, pool, box, name, s)
			if rerr == nil {
				if i > 0 {
					slog.Info("backends: tenant row fell back to shared _global secret",
						"scope", scope, "api_key_ref", name)
				}
				return string(plaintext), nil
			}
			if errors.Is(rerr, store.ErrSecretNotRead) {
				// No answer about this scope's secret. The next scope is not
				// asked: the row would go out with the operator's key although
				// the tenant may hold one of its own.
				return "", rerr
			}
			last = rerr
		}
		return "", fmt.Errorf("%w: %w", backends.ErrNoKey, last)
	}
}

// EnvDisable is the kill switch: CTX_SETTINGS_DISABLE=1 ignores the whole
// override layer (boot AND reload). Env-only by design — the switch that
// turns off DB overrides cannot itself be a DB override.
const EnvDisable = "CTX_SETTINGS_DISABLE"

// Disabled reports whether the settings override layer is switched off.
func Disabled() bool {
	return os.Getenv(EnvDisable) == "1"
}

// Bootstrap is the boot entry (§2.1 steps 4–6): load overrides, build the
// effective config on top of the validated env config. envCfg/envIssues are
// the env-only build the boot already fail-fasted on; they are returned
// unchanged whenever the override layer contributes nothing (kill switch,
// zero rows) — the no-override boot is then BYTE-identical to the pre-F2 boot
// by construction, not by re-derivation.
//
// A load failure is not "contributes nothing" (issue #750): the rows were not
// read, so the environment's values of the sensitivity bound keys
// (unreadBoundKeys) may be below what the operator set at _global. The boot
// goes on with the env config, those keys marked as refused
// (unreadSettingsConfig): every reader that applies one as a floor sends
// nothing on it (RefusedRow), as for a row it cannot read, until a reload
// reads the settings. The settings listener reloads on its first connect and
// retries a failed reload in the background. The kill switch is the
// operator's own decision to run without the override layer and stays
// env-only without that mark.
func Bootstrap(ctx context.Context, pool *pgxpool.Pool, envCfg *config.Config, envIssues []config.Issue) (*config.Config, []config.Issue) {
	warnCosineEnv()
	if Disabled() {
		slog.Info("settings: override layer disabled (" + EnvDisable + "=1) — using env/default config only")
		return envCfg, envIssues
	}

	rows, err := loadOverrideRows(ctx, pool)
	if err != nil {
		// Missing table (pre-051 DB), DB hiccup, anything: WARN, env-only, no
		// send on the two floors, and the two default sensitivities at
		// credentials (Build), until a reload reads the rows.
		slog.Warn("settings: loading overrides failed — continuing with env-only config; nothing is sent on the scope floor or the audit floor, and the default sensitivities hold credentials, until a reload reads the settings",
			"error", err, "keys", unreadBoundKeys())
		cfg, issues := unreadSettingsConfig()
		logIssues(diffIssues(issues, envIssues))
		unreadStart.Store(cfg)
		return cfg, issues
	}
	if len(rows) == 0 {
		return envCfg, envIssues
	}

	cfg, issues := BuildFromRows(ctx, pool, rows, []string{store.GlobalScope})

	// Log only what the override layer CHANGED: issues already present in the
	// env-only pass were logged by the boot loop before the pool existed.
	logIssues(diffIssues(issues, envIssues))
	logApplied(cfg, rows)
	return cfg, issues
}

// unreadBoundKeys are the keys whose value bounds the sensitivity at which
// content leaves the instance and that a settings row at _global may set
// stricter than the environment knows: the MergeMax keys (the scope floor,
// the floor of the audit verdict and the two default sensitivities, issue
// #750). A generation built without reading the rows cannot know their
// values.
func unreadBoundKeys() []string {
	return config.MergeMaxKeys()
}

// unreadStart is the generation Bootstrap built after a failed read of the
// rows. A reload replaces it in config.Store, and a reader then holds another
// generation, so SettingsUnread compares by identity.
var unreadStart atomic.Pointer[config.Config]

// SettingsUnread reports whether c is the generation of a start that did not
// read the settings (Bootstrap): its sensitivity bound keys are refused
// without a row, until a reload reads the rows. For what the operator sees
// (GET /api/settings, /health, /api/status, issue #750).
func SettingsUnread(c *config.Config) bool {
	return c != nil && unreadStart.Load() == c
}

// unreadSettingsConfig is the env config of a start whose settings read
// failed (Bootstrap): config.Build over no rows, with every key of
// unreadBoundKeys marked refused (config.Override.Refused), so the
// generation reports Config.RowRefused for them and every reader that
// checks RefusedRow sends nothing on them; Build sets the default
// sensitivities to credentials. A reload that reads the rows replaces it.
func unreadSettingsConfig() (*config.Config, []config.Issue) {
	keys := unreadBoundKeys()
	overrides := make([]config.Override, 0, len(keys))
	for _, k := range keys {
		overrides = append(overrides, config.Override{Key: k, Refused: true})
	}
	return config.Build(overrides, nil)
}

// Reload is the F2 contract function (§2.4): LoadOverrides → Build (with
// secret_ref resolution) → Validate → store.Replace. Callers are the
// settings/secrets handlers (W5/W6) and the NOTIFY listener (G16). On any
// error the previous snapshot stays active — the WARN names what failed;
// a ctx that ended before the replace is such an error.
//
// X2 (G16) ended here in β7. Reload used to flush context_embed_cache after a
// swap that moved the effective embed host or protocol; both values left the
// registry with the embed tuple, so no settings row can reach the embed
// topology any more — a row on one of the five cut keys is dropped as unknown
// (build.go admitOverride) and changes nothing to flush over. The obligation
// itself did not disappear, it moved to where an embed backend is now chosen:
// the pool write path fingerprints (host, protocol) over the serving-eligible
// embed rows and flushes on change (α5, events/listener.go coupledSet).
func Reload(ctx context.Context, pool *pgxpool.Pool, st *config.Store) error {
	// One reload of st at a time, from the read of the rows to the publish
	// (config.Store.LockReload, issue #651 point 13): the HTTP handlers' and
	// the listener's reloads otherwise publish in an order of their own. The
	// wait for another reload ends with ctx (issue #660, point 5).
	unlock, err := st.LockReload(ctx)
	if err != nil {
		slog.Warn("settings: reload context ended while it waited for another reload — keeping the active snapshot", "error", err)
		return fmt.Errorf("settings: reload: %w", err)
	}
	defer unlock()
	var rows []store.SettingOverride
	if Disabled() {
		slog.Info("settings: reload with override layer disabled (" + EnvDisable + "=1) — rebuilding env-only snapshot")
	} else {
		rows, err = loadOverrideRows(ctx, pool)
		if err != nil {
			slog.Warn("settings: reload failed to load overrides — keeping the active snapshot", "error", err)
			return fmt.Errorf("settings: reload: %w", err)
		}
	}

	if reloadAfterLoadHook != nil {
		reloadAfterLoadHook()
	}
	cfg, issues := BuildFromRows(ctx, pool, rows, []string{store.GlobalScope})
	logIssues(issues)

	// The build resolved every secret_ref on ctx; one that ended meanwhile
	// cut those resolutions short, and config.Build kept the env/default
	// value for each (a WARN apiece). Such a snapshot may lack secrets the
	// rows name, so the active one stays (issue #483).
	if err := ctx.Err(); err != nil {
		slog.Warn("settings: reload context ended before the snapshot was replaced — keeping the active snapshot", "error", err)
		return fmt.Errorf("settings: reload: %w", err)
	}
	if err := st.Replace(cfg); err != nil {
		// Replace re-validates; errors here mean an env-level invariant broke
		// (unreachable while env is immutable per process, but never silent).
		slog.Warn("settings: reload rejected by validation — keeping the active snapshot", "error", err)
		return fmt.Errorf("settings: reload: %w", err)
	}
	logApplied(cfg, rows)
	return nil
}

// reloadAfterLoadHook runs in Reload between the read of the override rows
// and the build — a test seam for a reload that a swap overtakes there
// (issue #651, point 13); nil in production.
var reloadAfterLoadHook func()

// loadOverrideRows reads the global-scope override rows.
//
// This is the boot/reload half and stays scope='_global' exclusively — the
// server-wide config. The per-tenant half is loadTenantOverrideRows below: it
// reads {_global, tenant} in one query for the request path (TenantOverlay),
// and the precedence tenant > global > env > default is materialized there,
// not here. The 051 scope column carries the dimension both of them use.
//
// The rows of the cosine-scale keys are bound to the serving embedding model
// here (bindCosineRows, migration 202), for the boot, the reload and the
// tenant overlay alike.
func loadOverrideRows(ctx context.Context, pool *pgxpool.Pool) ([]store.SettingOverride, error) {
	rows, err := store.LoadSettingOverrides(ctx, pool, store.GlobalScope)
	if err != nil {
		return nil, err
	}
	return bindCosineRows(ctx, pool, rows)
}

// loadTenantOverrideRows reads the caller's tenant-scope overrides ON TOP of
// _global in ONE query — exactly the two scopes {_global, tenant}. The Go merge
// (toOverrides) materializes the precedence tenant > _global; the ORDER BY in
// LoadSettingOverridesMulti is only the defensive safeguard. Additive next to
// loadOverrideRows (the boot-time _global path stays). Its consumer is the
// config.Store overlay — TenantOverlay in overlay.go; Bootstrap/Reload stay
// _global-only here.
func loadTenantOverrideRows(ctx context.Context, pool *pgxpool.Pool, tenant string) ([]store.SettingOverride, error) {
	rows, err := store.LoadSettingOverridesMulti(ctx, pool, []string{store.GlobalScope, tenant})
	if err != nil {
		return nil, err
	}
	return bindCosineRows(ctx, pool, rows)
}

// BuildFromRows is the pool-bound build: rows + a sealbox-backed resolver
// into config.Build. Split from the row conversion so the precedence/
// tolerance/leak gates run without a DB (buildWith). Exported for the W5
// settings handler: a PUT validates by building the candidate config from
// the would-be row set through EXACTLY this path — no second validation
// logic that could drift from what the reload actually applies.
// scopePriority orders the scopes from lowest to highest precedence: a scope's
// position in the slice is its priority, the last entry wins per key. The
// boot/reload path passes the single-scope {_global} (no merge); the W4/W5
// tenant consumer passes {_global, tenant} (tenant wins). MT3-W3 §4.2/§7.
func BuildFromRows(ctx context.Context, pool *pgxpool.Pool, rows []store.SettingOverride, scopePriority []string) (*config.Config, []config.Issue) {
	// _global secret resolution (poolResolver) — the boot/reload/operator path.
	return BuildFromRowsScoped(ctx, pool, rows, scopePriority, store.GlobalScope, false)
}

// BuildFromRowsScoped is BuildFromRows with an explicit SECRET-resolution scope
// (MT3-W5 §4.3): secretScope is the scope a secret_ref resolves AT, allowShared
// gates the _global fallback for a tenant secretScope. The tenant overlay (06-C2)
// and the W5 tenant PUT candidate build pass the caller's tenant scope, so a
// secret_ref over a tenant key resolves the TENANT's secret (with the gated
// _global fallback), never the operator's _global key by accident. A _global (or
// empty) secretScope keeps the historical poolResolver — boot/reload/operator
// byte-identical. The secret resolver is chosen from secretScope, NOT from the
// highest scopePriority entry: an operator's readScopes may carry their own
// home_scope, but their writes resolve at _global.
func BuildFromRowsScoped(ctx context.Context, pool *pgxpool.Pool, rows []store.SettingOverride, scopePriority []string, secretScope string, allowShared bool) (*config.Config, []config.Issue) {
	resolve, keyIssue := secretResolverForScope(ctx, pool, secretScope, allowShared)
	cfg, issues := buildWith(rows, resolve, scopePriority)
	if keyIssue != nil {
		issues = append([]config.Issue{*keyIssue}, issues...)
	}
	return cfg, issues
}

// secretResolverForScope picks the secret_ref resolver for a build pass: the
// historical _global poolResolver for a _global/empty secretScope, the
// tenant-scoped resolver (with gated _global fallback) for a real tenant scope.
func secretResolverForScope(ctx context.Context, pool *pgxpool.Pool, secretScope string, allowShared bool) (config.SecretResolver, *config.Issue) {
	if secretScope == "" || secretScope == store.GlobalScope {
		return poolResolver(ctx, pool)
	}
	return tenantSecretResolver(ctx, pool, secretScope, allowShared)
}

// tenantSecretResolver resolves a secret_ref at the TENANT scope first, then —
// ONLY when allowSharedFallback is set (the per-tenant tenant.allow_shared_secrets
// opt-in, default false = strict isolation) — at _global (MT3-W5 §4.3 / D2).
// Without the opt-in a tenant miss returns the (name-free) error, so no tenant
// silently inherits the operator's _global provider credential (cross-tenant
// egress leak). The fallback path is telemetried (slog.Info) so a typo'd or
// deleted own secret that silently falls back to the shared key is diagnosable
// (D2 silent-fallback-on-typo). Defense-in-depth: the AAD binds name+scope, so
// even a wrong scope yields a crypto auth error, never a foreign plaintext.
func tenantSecretResolver(ctx context.Context, pool *pgxpool.Pool, tenant string, allowSharedFallback bool) (config.SecretResolver, *config.Issue) {
	if strings.TrimSpace(os.Getenv(sealbox.EnvKey)) == "" {
		return nil, nil
	}
	box, err := sealbox.FromEnv()
	if err != nil {
		return nil, &config.Issue{Field: "settings", Severity: config.SeverityWarn,
			Msg: fmt.Sprintf("master key unusable (%v) — secret_ref overrides will be ignored", err)}
	}
	return func(name string) (string, error) {
		plaintext, err := store.ResolveRefSecret(ctx, pool, box, name, tenant)
		if err == nil {
			return string(plaintext), nil
		}
		if !allowSharedFallback {
			return "", err // strict isolation: no silent inheritance of operator credentials
		}
		shared, gerr := store.ResolveRefSecret(ctx, pool, box, name, store.GlobalScope)
		if gerr != nil {
			return "", gerr // name-free by the store.ResolveSecret contract
		}
		slog.Info("secrets: tenant fell back to shared _global secret",
			"tenant", tenant, "secret_ref", name)
		return string(shared), nil
	}, nil
}

// buildWith converts rows to typed overrides (merging the scopes by
// scopePriority) and builds the effective config. Pure except for config.Build's
// env read — fully unit-testable.
func buildWith(rows []store.SettingOverride, resolve config.SecretResolver, scopePriority []string) (*config.Config, []config.Issue) {
	overrides, convIssues := toOverrides(rows, scopePriority)
	cfg, issues := config.Build(overrides, resolve)
	return cfg, append(convIssues, issues...)
}

// poolResolver builds the secret_ref resolver for one build pass. A missing
// master key is NOT an issue by itself (secrets are optional; installs
// without CTX_SECRETS_KEY get the per-field WARN from config.Build only if a
// secret_ref override actually exists). A SET but malformed key is a config
// error worth one WARN — the sealbox error names the env var, never a value.
func poolResolver(ctx context.Context, pool *pgxpool.Pool) (config.SecretResolver, *config.Issue) {
	if strings.TrimSpace(os.Getenv(sealbox.EnvKey)) == "" {
		return nil, nil
	}
	box, err := sealbox.FromEnv()
	if err != nil {
		return nil, &config.Issue{Field: "settings", Severity: config.SeverityWarn,
			Msg: fmt.Sprintf("master key unusable (%v) — secret_ref overrides will be ignored", err)}
	}
	return func(name string) (string, error) {
		plaintext, err := store.ResolveRefSecret(ctx, pool, box, name, store.GlobalScope)
		if err != nil {
			return "", err // name-free by the store.ResolveSecret contract
		}
		return string(plaintext), nil
	}, nil
}

// toOverrides resolves the multi-scope row set into the typed override list
// config.Build's parsers consume, in three ordered passes (MT3-W3 §4.2/§7):
//
//  1. global-only gate, PER ROW, FIRST: a non-_global (tenant-scope) override on
//     a global-only key is DROPPED with a WARN before the merge sees it. This
//     ordering is load-bearing — running the gate AFTER the merge would let a
//     higher-priority tenant row win the precedence merge and then get dropped,
//     so the key would lose its legitimate _global value (a regression). Gating
//     first leaves only the _global row on a global-only key, which wins
//     correctly. Fail-closed against a tenant flipping a server-wide switch —
//     the class the R-SCALE6 example was written around (the embed-cache-coupled
//     keys, whose flush nuked the process-wide shared cache for ALL tenants)
//     left the registry in β7, but the gate is key-agnostic and keeps every
//     NAMED global-only key, gaming.active among them, out of tenant reach.
//  2. precedence merge of the survivors, deduped BY KEY, Go-materialized: per
//     key the row with the highest scopePriority position wins, INDEPENDENT of
//     row order (a scope absent from the slice ranks lowest, defensively). The
//     ORDER BY in LoadSettingOverridesMulti is only the defensive safeguard.
//  3. first-valid-in-priority-order ScalarValue: precedence "tenant > _global >
//     env > default" means an INVALID higher-priority row falls back to the next
//     DB tier (the next scope's row of the same key), not straight to env. Per
//     key the candidates are tried in priority DESCENDING; the first whose
//     ScalarValue succeeds wins; a ScalarValue failure on a higher-priority row
//     emits a (value-free) WARN and falls through to the next candidate. None
//     valid ⇒ no override (env/default stays). A row read and not used is
//     passed on as a Refused override (config.Override), so the generation
//     records that its value on the key is not the row's (Config.RowRefused,
//     issue #758).
//
// A MergeMax key (config.MergesByMax: the four sensitivity keys, issue #750)
// takes no winner: every row of the key becomes an override, lowest
// precedence first, and config.Build raises the value by each tenant row (per
// entry for a floor), so a tenant row cannot go below the _global row's level,
// nor, without a _global row, below the env/default value. A row whose value
// is not a scalar is a WARN and a Refused override, and the others still
// count.
//
// Messages never embed the raw value — a corrupt value on a sensitive key could
// BE a mistakenly-pasted plaintext secret. Output (overrides and issues) is in
// stable key order for reproducibility.
//
// Byte-identical for the boot path: with scopePriority={_global} and rows from
// one scope there is no key conflict, so the merge is the identity — exactly the
// pre-W3 one-override-per-key result, same issues.
func toOverrides(rows []store.SettingOverride, scopePriority []string) ([]config.Override, []config.Issue) {
	winners, issues := mergeOverrideRows(rows, scopePriority)

	keys := make([]string, 0, len(winners))
	for k := range winners {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	overrides := make([]config.Override, 0, len(keys))
	for _, key := range keys {
		if config.MergesByMax(key) {
			// Every row of the key counts (issue #750): lowest precedence
			// first, config.Build raises each value by the next.
			group := winners[key]
			for i := len(group) - 1; i >= 0; i-- {
				o, convIssues := readOverride(key, group[i])
				issues = append(issues, convIssues...)
				overrides = append(overrides, o)
			}
			continue
		}
		raw, winScope, refused, convIssues, ok := firstValidValue(key, winners[key])
		issues = append(issues, convIssues...)
		if len(refused) > 0 {
			overrides = append(overrides, config.Override{Key: key, Refused: true})
		}
		if ok {
			overrides = append(overrides, config.Override{Key: key, Value: raw, Source: sourceOf(winScope)})
		}
	}
	return overrides, issues
}

// sourceOf attributes a key won at scope: a tenant-won key to the tenant; a
// _global-won key keeps the default SourceSettings (config.Build stamps it on
// an empty Source), so the boot/reload _global path stays byte-identical.
func sourceOf(scope string) string {
	if scope != store.GlobalScope {
		return config.SourceTenant
	}
	return ""
}

// readOverride is the override of one row of a MergeMax key: its scalar
// value, raising the value before it when the row is a tenant's (its lower
// bound is the _global value, issue #750), or a Refused override with a
// (value-free) WARN when the value is not a scalar.
func readOverride(key string, row store.SettingOverride) (config.Override, []config.Issue) {
	val, err := ScalarValue(row.Value)
	if err != nil {
		return config.Override{Key: key, Refused: true}, []config.Issue{{Field: key, Severity: config.SeverityWarn,
			Msg: fmt.Sprintf("%v — override ignored, env/default value stays", err)}}
	}
	return config.Override{Key: key, Value: val, Source: sourceOf(row.Scope), Raise: row.Scope != store.GlobalScope}, nil
}

// mergeOverrideRows runs the global-only gate then groups the surviving rows by
// key, each group sorted by scopePriority DESCENDING (highest precedence first).
// gateIssues holds the WARNs for tenant rows dropped on global-only keys, in
// stable key order.
func mergeOverrideRows(rows []store.SettingOverride, scopePriority []string) (map[string][]store.SettingOverride, []config.Issue) {
	byKey := make(map[string][]store.SettingOverride, len(rows))
	type gate struct {
		key, scope string
	}
	var gated []gate
	for _, row := range rows {
		if row.Scope != store.GlobalScope && config.IsGlobalOnly(row.Key) {
			gated = append(gated, gate{row.Key, row.Scope})
			continue
		}
		byKey[row.Key] = append(byKey[row.Key], row)
	}

	prio := func(scope string) int { return slices.Index(scopePriority, scope) }
	for key := range byKey {
		group := byKey[key]
		sort.SliceStable(group, func(i, j int) bool {
			return prio(group[i].Scope) > prio(group[j].Scope)
		})
		byKey[key] = group
	}

	sort.Slice(gated, func(i, j int) bool { return gated[i].key < gated[j].key })
	var issues []config.Issue
	for _, g := range gated {
		issues = append(issues, config.Issue{Field: g.key, Severity: config.SeverityWarn,
			Msg: fmt.Sprintf("tenant override on global-only key ignored (scope %q)", g.scope)})
	}
	return byKey, issues
}

// firstValidValue picks the first candidate (already sorted priority-descending)
// whose ScalarValue succeeds; each higher-priority failure emits a value-free
// WARN and falls through to the next DB tier. It returns the winning row's scope
// so the caller can attribute the override (06-C2), and the scopes of the rows
// it read and could not use (refused: config.Build records the key as
// refused, issue #758). ok=false ⇒ no override survives.
func firstValidValue(key string, candidates []store.SettingOverride) (raw, scope string, refused []string, issues []config.Issue, ok bool) {
	for _, row := range candidates {
		val, err := ScalarValue(row.Value)
		if err != nil {
			issues = append(issues, config.Issue{Field: key, Severity: config.SeverityWarn,
				Msg: fmt.Sprintf("%v — override ignored, env/default value stays", err)})
			refused = append(refused, row.Scope)
			continue
		}
		return val, row.Scope, refused, issues, true
	}
	return "", "", refused, issues, false
}

// ScalarValue unwraps one JSONB scalar: strings unquote, numbers and booleans
// keep their literal text (the registry parser owns the typing — no float
// round-trip drift). Arrays, objects and null are not override values.
// Exported for the W5 handler, which unwraps PUT bodies through the same
// rules the reload applies to persisted rows.
func ScalarValue(raw json.RawMessage) (string, error) {
	t := strings.TrimSpace(string(raw))
	if t == "" {
		return "", fmt.Errorf("empty value")
	}
	switch t[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", fmt.Errorf("malformed JSON string value")
		}
		return s, nil
	case '{', '[':
		return "", fmt.Errorf("value must be a JSON scalar (string, number or boolean)")
	}
	if t == "null" {
		return "", fmt.Errorf("null is not a value — DELETE the override instead")
	}
	return t, nil
}

// diffIssues returns the issues in got that are not already in baseline —
// the boot logs the env-only findings before the pool exists; Bootstrap then
// logs only the override layer's delta instead of repeating them.
func diffIssues(got, baseline []config.Issue) []config.Issue {
	seen := make(map[config.Issue]bool, len(baseline))
	for _, is := range baseline {
		seen[is] = true
	}
	var out []config.Issue
	for _, is := range got {
		if !seen[is] {
			out = append(out, is)
		}
	}
	return out
}

// logIssues writes one line per finding at its severity. Issue messages obey
// the §3.3 convention (no resolved secrets, no raw URLs) by construction.
func logIssues(issues []config.Issue) {
	for _, is := range issues {
		if is.Severity == config.SeverityError {
			slog.Error("settings: override error", "field", is.Field, "msg", is.Msg)
			continue
		}
		slog.Warn("settings: override issue", "field", is.Field, "msg", is.Msg)
	}
}

// logApplied makes the takeover visible (W4 gate b): which keys are active
// from the DB layer in this generation. Keys and counts only — never values.
func logApplied(cfg *config.Config, rows []store.SettingOverride) {
	applied := make([]string, 0, len(rows))
	for _, row := range rows {
		if cfg.Source(row.Key) == "settings" {
			applied = append(applied, row.Key)
		}
	}
	slog.Info("settings: overrides active",
		"applied", len(applied), "loaded", len(rows), "keys", applied)
}

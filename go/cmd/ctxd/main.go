// Package main — ctxd, the ctx daemon: it boots config, pgx pool and
// migrations, then runs three things — the event scheduler, the SSE project
// hub and the HTTP server carrying the REST, MCP and SPA routes.
package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/failover"
	"github.com/GottZ/ctx/internal/fedhop"
	"github.com/GottZ/ctx/internal/handler"
	"github.com/GottZ/ctx/internal/instances"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/provenance"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/toolboot"
	"github.com/GottZ/ctx/migrations"
	"github.com/jackc/pgx/v5/pgxpool"
)

// advisePoolEmptyBoot logs the A02-W4 empty-pool advisory (design/02 §4.1c).
// Now that the seed path has left the boot (β1), an empty context_backends is
// the ordinary state of a fresh install until someone seeds it — no chain
// serves, every query dies on the embed call, and nothing in the boot log
// says why. This names the reason at the one moment the operator is watching,
// and names it the SAME way the admin status surface does
// (backends.AdvisorySubjectPool/AdvisoryStateEmpty → `backend_pool: empty`),
// so a log line and a status frame describe one state with one vocabulary.
//
// Fires on EVERY boot, not just the first: a pool emptied later is the same
// state as one never seeded. Deliberately NOT folded into the neighbouring
// reload error — a failed Reload keeps the previous snapshot (pool.go), so a
// genuinely empty pool only ever arrives on the success path.
func advisePoolEmptyBoot(p *backends.Pool) {
	if len(p.Snapshot()) != 0 {
		return
	}
	slog.Warn("backends: pool is empty — no LLM roles will serve; seed via 'ctx backends seed' or the web UI (docs/operations.md#backends)",
		"advisory", backends.AdvisorySubjectPool, "state", backends.AdvisoryStateEmpty)
}

// bootLoadBackendPool is the boot seam around the initial pool read: the load
// itself, and the two steps that are only MEANINGFUL on a pool that was
// actually read — the empty-pool advisory and the embed-cache coupled
// fingerprint reconcile. Both run on the SUCCESS path only.
//
// A failed reload keeps the snapshot the pool had (pool.go) — at boot that is
// the empty NewPool snapshot, which is a state nobody observed rather than a
// state anybody configured. Running the two steps on it anyway told the
// operator "pool is empty" about a pool that was merely unreadable, and — the
// expensive half — handed the reconcile the EMPTY coupled set, a perfectly
// legitimate fingerprint value: mismatch against the stand on record, full
// context_embed_cache flush, and the empty set stamped as the new truth. The
// next healthy boot then mismatches against THAT stamp and flushes a second
// time. Two cold-cache spikes out of a read that never happened.
//
// The listener guards exactly this (listener.go: a failed reload leaves
// coupledPrev untouched, so no diff is taken); the boot path now does too. The
// failure stays non-fatal and unstamped, so the next boot — or the next
// coupled NOTIFY — retries against an un-advanced stand.
//
// reload and reconcile are parameters so the seam is testable without a
// database: the interesting states are "reload failed" and "reload succeeded",
// and both are unreachable through a live pgxpool in a unit test.
func bootLoadBackendPool(ctx context.Context, p *backends.Pool, reload, reconcile func(context.Context) error) {
	if err := reload(ctx); err != nil {
		slog.Error("backends: initial reload failed — pool starts empty", "error", err)
		return
	}
	// A02-W4 (design/02 §4.1c): name the empty pool in the boot log.
	advisePoolEmptyBoot(p)
	if err := reconcile(ctx); err != nil {
		slog.Error("backends: embed-cache coupled fingerprint reconcile failed — stale vectors may serve until the next boot or coupled write", "error", err)
	}
}

// Deprecation labels of the A06-A1 boot sweep, in the vocabulary A02-W5 opened
// at the dying seed path (`deprecation=env_backend_seed`): one attribute names
// WHICH deprecated surface a line is about, so an operator can grep the whole
// deprecation window out of a JSON boot log with a single key.
//
// The _v2 pair belongs to the SECOND retirement vintage (config/retired.go,
// retiredKeysWithoutSuccessor). Own values rather than a reuse of the first
// pair, because the attribute exists to name WHICH surface a line is about and
// the two vintages are two surfaces: different release, no successor to point
// at, and a different delete migration. An operator asking "how many rows of
// the vintage my upgrade is about are still there" gets an answer from the
// label; with one shared value he would get the sum of two windows.
//
// The _v3 pair follows the _v2 pair for the same reason it exists at all
// (config/retired.go, retiredKeysWithoutSuccessorV3): another release, another
// delete migration, another remedy window. An operator counting the rows of
// HIS upgrade must not get the sum of two windows back.
const (
	deprecationRetiredEnv   = "retired_env"
	deprecationRetiredRow   = "retired_settings_row"
	deprecationRetiredEnvV2 = "retired_env_v2"
	deprecationRetiredRowV2 = "retired_settings_row_v2"
	deprecationRetiredEnvV3 = "retired_env_v3"
	deprecationRetiredRowV3 = "retired_settings_row_v3"
)

// retiredEnvTripwireSuffixes selects the VALUE-BEARING half of the 29 retired
// env names: the 6 `_HOST`, the 6 `_API_KEY` and the 5 `_MODEL` vars (design/01
// §4 W9, "Liste geschnitten auf wert-tragende Keys").
//
// The other twelve — protocols, the fallback timeout, num_ctx, think — carry no
// topology. Their compose scaffold defaults are hard-wired non-empty
// (`${CTX_CHAT_PROTOCOL:-ollama}` and friends), so a sweep over them would warn
// about every unmodified v4 compose file on the installed base while telling
// nobody anything: "your protocol is still ollama" is not a lost configuration.
// Alert fatigue on twelve certain false positives would bury the seventeen that
// can actually mean a dead host or an ignored provider key.
//
// Suffix matching rather than a second transcript of seventeen names: the names
// come from config.RetiredEnvNames() and the suffix is what the CLASS is made
// of, so a key added to or dropped from the retirement moves this list with it.
// retiredsources_test.go pins the resulting partition (6/6/5 = 17 of 29) so a
// suffix that ever started matching something else shows up as a count.
var retiredEnvTripwireSuffixes = []string{"_HOST", "_API_KEY", "_MODEL"}

// retiredEnvScaffoldDefaults are the two values the tripwire must stay silent
// about (design/01 §4 W9, "Scaffold-Default-Ausnahmen").
//
// These two vars were the only members of the value-bearing seventeen whose
// compose scaffold shipped a non-empty default (`${CTX_RERANK_HOST:-http://ctx-rerank:8082}`),
// so on an unmodified v4 compose file they arrive set, non-empty, and identical
// on every installation that never touched rerank. Warning about them would be
// a guaranteed false positive on exactly the cohort this sweep exists for. A
// DIFFERENT value is a real operator choice and still warns — the exemption is
// value-scoped, not name-scoped.
var retiredEnvScaffoldDefaults = map[string]string{
	"CTX_RERANK_HOST":  "http://ctx-rerank:8082",
	"CTX_RERANK_MODEL": "bge-reranker-v2-m3",
}

// retiredEnvTripwireNames returns the env names the boot tripwire sweeps: the
// value-bearing subset of config.RetiredEnvNames(), in that list's sorted order.
func retiredEnvTripwireNames() []string {
	all := config.RetiredEnvNames()
	out := make([]string, 0, len(all))
	for _, name := range all {
		for _, suffix := range retiredEnvTripwireSuffixes {
			if strings.HasSuffix(name, suffix) {
				out = append(out, name)
				break
			}
		}
	}
	return out
}

// warnRetiredEnvVarsBoot is the K4 tombstone tripwire: the ENV half of the boot
// sweep, rebuilt on a static name list after the registry cut took the old one
// away (design/01 §4 W9, design/06 §3.5; TODO(beta13-tombstone) discharged).
//
// The gap it closes: fromSources is registry-driven, and from this release on
// the registry has never heard of chat.host. A deployment that still exports
// CTX_CHAT_HOST therefore boots in perfect silence — the loader does not ignore
// the var with a complaint, it does not see it at all. design/06 §5.1 names that
// silent-ignore as the first break path of the cut, and a boot log is the only
// one of the project's three communication channels that reaches a CONCRETE
// deployment without anybody reading anything first (§6.1).
//
// Its predecessor read each key's wording from c.sources (live env var vs.
// shadowing settings row) and could only speak about keys the loader still knew;
// it died with its subject in β8. This one asks the environment directly, which
// is the X1 carve-out the design grants twice (§3.4, §3.5): the read feeds the
// WARNING and never a config value, so "no raw env as a configuration source"
// stands. The emptiness test mirrors FromEnv byte for byte (load.go:296, empty
// env == unset) — a TrimSpace here would describe a different installation than
// the loader sees.
//
// Three filters, each of them the difference between a signal and noise:
//
//   - VALUE FILTER. A v4-era compose file materialises all 29 as `${VAR:-}`, so
//     every one of them is SET and empty on the whole compose cohort. An
//     existence scan would have printed up to 29 lines per boot there.
//   - VALUE-BEARING SUBSET (retiredEnvTripwireSuffixes).
//   - SCAFFOLD DEFAULTS (retiredEnvScaffoldDefaults).
//
// NAME-ONLY, never values: six of the seventeen names are api_key vars, and a
// boot log travels into log aggregators and support bundles. The line carries
// the var NAME and the way out; the value stays where it is. retiredsources_test.go
// probes that negatively with a needle.
//
// The text does not say "remove it now" on purpose. Runbook order is: boot v5,
// verify the pool, THEN strip .env and the compose declarations (design/05 §9
// sentence 4, design/06 §3.3 steps 3+5) — the vars are the safety net of a
// binary rollback until v5 is verified, and this is also why the WARN is the
// runbook's built-in progress signal: expected in step 3, gone after step 5.
func warnRetiredEnvVarsBoot() {
	for _, name := range retiredEnvTripwireNames() {
		val, set := os.LookupEnv(name)
		if !set || val == "" {
			continue
		}
		if def, exempt := retiredEnvScaffoldDefaults[name]; exempt && val == def {
			continue
		}
		slog.Warn("settings: retired env var "+name+" is set — ignored since "+retiredMajor+
			"; the backend pool owns this value now (inspect it with 'ctx backends list'), and the"+
			" upgrade runbook removes the var after v5 is verified (docs/operations.md)",
			"deprecation", deprecationRetiredEnv, "env", name)
	}
}

// retiredMajor is the release the 29 backend tuple keys disappear in (E1:
// v5.0.0). Spelled once — it is the anchor the whole runbook is written around
// ("before v5 / from v5 on", design/06 §8 E1d), and a boot line that named a
// different version than the docs would send operators looking for a release
// that does not exist.
const retiredMajor = "v5.0.0"

// retiredV2Release is the release the SECOND retirement vintage's keys
// disappear in. Deliberately not retiredMajor: v5.0.0 is the anchor of the
// backend-tuple runbook, and a line of this vintage naming it would send an
// operator to a section about a pool, a tuple and Migration 133 that have
// nothing to do with his key. Spelled once, for the same reason its sibling is.
const retiredV2Release = "v5.16.0"

// retiredV2EnvScaffoldDefaults is the value-scoped silence list of the V2 env
// sweep, in the shape of retiredEnvScaffoldDefaults and for the same reason: a
// var that arrives set and non-empty from an unmodified compose scaffold is a
// guaranteed false positive on the whole cohort the sweep exists for, while a
// DIFFERENT value on the same name is a real operator choice and still warns.
//
// CTX_ROOT_MAP_LABEL_BUDGET is the entry the channel was built for. Every
// v5 compose file from v5.0.0 up to and including v5.14.0 declares it as
// `${CTX_ROOT_MAP_LABEL_BUDGET:-0}`, so the whole deployed cohort exports the
// name with the value "0" without anybody having chosen it — the exact false
// positive this map exists against. The tracked file stopped shipping a
// default with the `${NAME:-}` rewrite, but a file already on disk is the one
// that boots, and it keeps delivering the 0 until its operator pulls the new
// one. A DIFFERENT value on the same name is an operator's choice and still
// warns, which is why the exemption is on the value and not on the name.
//
// The other key of this vintage (distill.local_only) has no entry: it was
// never declared in the tracked docker-compose.yml, so no installation
// receives it from a scaffold at all.
var retiredV2EnvScaffoldDefaults = map[string]string{
	"CTX_ROOT_MAP_LABEL_BUDGET": "0",
}

// warnRetiredV2EnvVarsBoot is the ENV half of the SECOND retirement vintage's
// boot sweep — the same gap as its V1 sibling closes, for a list whose keys
// left the registry without a successor: the loader is registry-driven, so a
// deployment that still exports the var boots in perfect silence, and the boot
// log is the one channel that reaches a concrete deployment without anybody
// reading anything first.
//
// Three differences from warnRetiredEnvVarsBoot, each a property of this
// vintage rather than a preference:
//
//   - NO SUFFIX FILTER. V1's _HOST/_API_KEY/_MODEL partition selects the
//     value-bearing half of a topology tuple whose other twelve names arrive
//     scaffolded non-empty on a whole cohort. That is a statement about the
//     backend tuple and says nothing here: every name of this vintage carries
//     an operator's value, so a suffix rule would only be able to hide one.
//   - OWN RELEASE (retiredV2Release) and own wording. There is no pool to
//     inspect and nothing to move the value to — the honest line says the key
//     is gone and the variable can go with it.
//   - OWN SCAFFOLD LIST, value-scoped like V1's.
//
// The VALUE FILTER stays byte for byte: empty env is unset for FromEnv
// (load.go), so a compose file that materialises the name as `${VAR:-}` must
// not produce a line here either. NAME-ONLY, like the whole sweep — the line
// carries the var name and the way out, never what was in it.
func warnRetiredV2EnvVarsBoot() {
	for _, name := range config.RetiredV2EnvNames() {
		val, set := os.LookupEnv(name)
		if !set || val == "" {
			continue
		}
		if def, exempt := retiredV2EnvScaffoldDefaults[name]; exempt && val == def {
			continue
		}
		slog.Warn("settings: retired env var "+name+" is set — ignored since "+retiredV2Release+
			"; the key was retired WITHOUT a successor, so there is nothing to move the value to and"+
			" the variable can be dropped from .env and from the compose file (docs/operations.md)",
			"deprecation", deprecationRetiredEnvV2, "env", name)
	}
}

// retiredV3Release is the release the THIRD retirement vintage's keys
// disappear in. Its own constant for the reason retiredV2Release is not
// retiredMajor: each vintage is a different window with a different remedy,
// and a line naming the wrong release sends an operator to a runbook section
// about keys he never had.
const retiredV3Release = "v5.17.0"

// warnRetiredV3EnvVarsBoot is the ENV half of the THIRD retirement vintage's
// boot sweep — the twin of warnRetiredV2EnvVarsBoot, closing the same gap for
// the same reason: the loader is registry-driven, so a deployment that still
// exports one of these variables boots in perfect silence, and the boot log is
// the one channel that reaches a concrete deployment without anybody reading
// anything first.
//
// The REASON in the text is sharper than V2's. There the key had no successor
// because its value had stopped being read; here the SUBJECT is gone — the
// reader of the foreign agent state file and its distillsource adapter fell in
// v5.17.0, so the source these variables configured does not exist any more.
// That distinction is what keeps an operator from looking for a replacement
// key: there is no source left to point one at.
//
// NO SCAFFOLD LIST, and that is a measured absence rather than an omission.
// V1 and V2 each carry one because a name declared in the tracked compose file
// arrives set and NON-EMPTY on a whole cohort that never chose it. These three
// names never had such a declaration on any release: they entered the tracked
// compose file only with the `${NAME:-}` rewrite (T05-5, v5.16.0) and were
// absent from every file before it. So the value filter below already covers
// every untouched installation, and an exemption map would have no entry to
// hold — a name that arrives non-empty here is an operator's own line.
//
// The VALUE FILTER stays byte for byte: empty env is unset for FromEnv
// (load.go), so a compose file that materialises the name as `${VAR:-}` must
// not produce a line here either. NAME-ONLY, like the whole sweep — the line
// carries the var name and the way out, never what was in it.
func warnRetiredV3EnvVarsBoot() {
	for _, name := range config.RetiredV3EnvNames() {
		val, set := os.LookupEnv(name)
		if !set || val == "" {
			continue
		}
		slog.Warn("settings: retired env var "+name+" is set — ignored since "+retiredV3Release+
			"; the source it configured was removed with the key, so there is nothing to move the"+
			" value to and the variable can be dropped from .env and from the compose file"+
			" (docs/operations.md)",
			"deprecation", deprecationRetiredEnvV3, "env", name)
	}
}

// warnRetiredSettingRowsBoot names every context_settings row that still sits
// on one of the 29 retired keys, in EVERY scope (A06-A1, design/06 §3.4 #2).
//
// These rows are the half of the problem an env sweep cannot see. They live in
// the database, they survive an .env cleanup, and their runtime effect is
// either dead already (the coupled model keys are not admitted, build.go) or
// merely a duplicate of what the backend pool serves — so nothing in normal
// operation makes them visible.
//
// The instruction it carries is SQL, not an API call. This binary IS the cut
// (E13): the 29 keys left the registry with it, so DELETE /api/settings/<key>
// answers 404 in every scope — including for the tenant admins whose own
// api_key rows these are (design/06 §3.3 step 2a, §5.3). Migration 133 sweeps
// the rows that existed at upgrade time; a row this sweep still finds was
// written around the API afterwards, and the same way is the only way out of
// it. Naming the closed route instead would send an operator to a 404 and
// leave the row where it is — an advisory whose remedy does not execute is
// worse than none, because it also reads as a remedy already attempted.
// The precedent is the migration-132 embed-cache advisory
// (internal/events/coupled_fingerprint.go), which names its DELETE the same
// way.
//
// The embed-cache hint rode along on the coupled:embed-cache keys until β7,
// because the recommended DELETE had a price: it changed the effective value
// and flushed the process-wide, scope-less embed cache for ALL tenants. That
// price is gone with the settings-side flush — a row on one of the five cut
// embed keys reaches no config field any more, so its DELETE changes nothing
// and costs nothing. Keeping the hint would have made this WARN quote a cost
// that no longer exists, which is the same failure as hiding one.
//
// Never fatal, like every other boot advisory: a failed sweep degrades to one
// line saying the sweep failed. A deprecation notice must not be the thing that
// stops a daemon that served queries yesterday.
func warnRetiredSettingRowsBoot(ctx context.Context, pool *pgxpool.Pool) {
	refs, err := store.SettingRowsForKeys(ctx, pool, config.RetiredKeyNames())
	if err != nil {
		slog.Warn("settings: retired-key row sweep failed — retired settings rows cannot be reported this boot",
			"deprecation", deprecationRetiredRow, "error", err)
		return
	}
	for _, ref := range refs {
		// name-only, like the whole sweep: key and scope are identifiers the
		// operator needs to act, the row's VALUE never appears (six of the 29
		// are api_key keys, and a boot log travels into aggregators).
		msg := "settings: a settings row still holds retired key " + ref.Key + " — retired in " + retiredMajor +
			"; the settings API answers 404 for it in every scope, so remove the row in the database: " +
			"DELETE FROM context_settings WHERE key = '" + ref.Key + "' AND scope = '" + ref.Scope + "' " +
			"(docs/operations.md, Migration 133)"
		slog.Warn(msg,
			"deprecation", deprecationRetiredRow,
			"key", ref.Key, "scope", ref.Scope)
	}
}

// warnRetiredV2SettingRowsBoot is the ROW half of the second vintage: every
// context_settings row still sitting on one of its keys, in EVERY scope. It is
// the only channel through which a FOREIGN installation learns that such a row
// is there, because nothing else makes it visible — after the registry cut the
// row is neither served by the registry-driven GET /api/settings nor admitted
// by the settings build (it becomes an "unknown settings key" Issue on the
// override, config/build.go), and a tenant-scoped one is not even read at boot.
// The delete migration of the vintage sweeps what existed at upgrade time; a
// row this sweep still finds was written around the API afterwards.
//
// Two references of the V1 text are FALSE for this vintage and are therefore
// absent: v5.0.0 and Migration 133. So is the third, quietly — there is no
// "the pool owns this value now", because nothing owns it.
//
// The length guard is not defensive dressing. store.SettingRowsForKeys refuses
// an EMPTY key list with an error rather than an empty result (settings.go),
// because `key = ANY('{}')` would report a clean installation for a reason
// that has nothing to do with the data. As long as the vintage carries a key
// the call is made; on a vintage with none the sweep is silent by construction
// instead of logging a sweep failure every boot.
//
// Never fatal, like every boot advisory: a failed sweep degrades to one line
// saying the sweep failed.
func warnRetiredV2SettingRowsBoot(ctx context.Context, pool *pgxpool.Pool) {
	keys := config.RetiredV2KeyNames()
	if len(keys) == 0 {
		return
	}
	refs, err := store.SettingRowsForKeys(ctx, pool, keys)
	if err != nil {
		slog.Warn("settings: retired-key row sweep (second vintage) failed — retired settings rows cannot be reported this boot",
			"deprecation", deprecationRetiredRowV2, "error", err)
		return
	}
	for _, ref := range refs {
		// name-only, like its sibling: key and scope are what the operator
		// needs to act, the row's VALUE never appears in a boot log.
		msg := "settings: a settings row still holds retired key " + ref.Key + " — retired in " + retiredV2Release +
			" with no successor; the settings API answers 404 for it in every scope, so remove the row in the " +
			"database: DELETE FROM context_settings WHERE key = '" + ref.Key + "' AND scope = '" + ref.Scope + "' " +
			"(docs/operations.md)"
		slog.Warn(msg,
			"deprecation", deprecationRetiredRowV2,
			"key", ref.Key, "scope", ref.Scope)
	}
}

// warnRetiredV3SettingRowsBoot is the ROW half of the third vintage: every
// context_settings row still sitting on one of its keys, in EVERY scope. Twin
// of warnRetiredV2SettingRowsBoot, and its only channel to a foreign
// installation for the same reason — after the registry cut the row is neither
// served by the registry-driven GET /api/settings nor admitted by the settings
// build (it becomes an "unknown settings key" Issue on the OVERRIDE,
// config/build.go), and a tenant-scoped one is not read at boot at all. The
// delete migration of this vintage sweeps what exists at upgrade time; a row
// this sweep still finds was written around the API afterwards.
//
// Three references of the V1 text are FALSE here and are therefore absent:
// v5.0.0, Migration 133, and "the pool owns this value now". So is V2's
// release — this vintage has its own.
//
// The remedy is EXECUTABLE SQL with the scope in it, like both siblings: this
// binary IS the cut, so DELETE /api/settings/<key> answers 404 in every scope,
// and naming the closed route would send the operator to a 404 while leaving
// the row where it is.
//
// The length guard is not defensive dressing. store.SettingRowsForKeys refuses
// an EMPTY key list with an error rather than an empty result (settings.go),
// because `key = ANY('{}')` would report a clean installation for a reason
// that has nothing to do with the data. As long as the vintage carries a key
// the call is made; on a vintage with none the sweep is silent by construction
// instead of logging a sweep failure every boot.
//
// Never fatal, like every boot advisory: a failed sweep degrades to one line
// saying the sweep failed.
func warnRetiredV3SettingRowsBoot(ctx context.Context, pool *pgxpool.Pool) {
	keys := config.RetiredV3KeyNames()
	if len(keys) == 0 {
		return
	}
	refs, err := store.SettingRowsForKeys(ctx, pool, keys)
	if err != nil {
		slog.Warn("settings: retired-key row sweep (third vintage) failed — retired settings rows cannot be reported this boot",
			"deprecation", deprecationRetiredRowV3, "error", err)
		return
	}
	for _, ref := range refs {
		// name-only, like its siblings: key and scope are what the operator
		// needs to act, the row's VALUE never appears in a boot log.
		msg := "settings: a settings row still holds retired key " + ref.Key + " — retired in " + retiredV3Release +
			" with no successor; the source it configured was removed with the key, and the settings API " +
			"answers 404 for it in every scope, so remove the row in the database: " +
			"DELETE FROM context_settings WHERE key = '" + ref.Key + "' AND scope = '" + ref.Scope + "' " +
			"(docs/operations.md)"
		slog.Warn(msg,
			"deprecation", deprecationRetiredRowV3,
			"key", ref.Key, "scope", ref.Scope)
	}
}

// defaultListenAddr mirrors the registry default for server.listen_addr
// (pinned against drift by TestBootDefaults). The -health mode needs it
// WITHOUT the full config load: it must work in a crash-looping container
// where FromEnv could fail, so it reads LISTEN_ADDR raw.
const defaultListenAddr = "127.0.0.1:8080"

// normalizeInterruptedSyncsBoot runs the W11 boot-time sync crash recovery
// (design/03 §3.1): a project left at sync_status='running' by a crash is a lie
// (the in-memory run-state died with the process), so normalise it to
// error:interrupted and close open run rows as interrupted. Idempotent, never
// fatal — a degraded normalisation must not block a boot that served yesterday.
func normalizeInterruptedSyncsBoot(ctx context.Context, pool *pgxpool.Pool) {
	if np, nr, err := store.NormalizeInterruptedSyncs(ctx, pool); err != nil {
		slog.Error("sync normalization failed", "error", err)
	} else if np > 0 || nr > 0 {
		slog.Info("normalized interrupted syncs on boot", "projects", np, "runs", nr)
	}
}

// bootstrapAdminKeyBoot runs the fail-closed first-key bootstrap (design 06
// §3.6, wave PV10a): the e2e live-tier compose stack generates a per-run random
// key and passes it here via CTX_BOOTSTRAP_ADMIN_KEY (plus a run id via
// CTX_BOOTSTRAP_RUN_ID for the label). When the api-key table is EMPTY, ctxd
// mints a single server-admin key with that plaintext's hash under the label
// e2e-bootstrap-<run-id>; on a POPULATED table it mints nothing and only logs —
// the credential is NEVER injected into a real deployment. The env is unset in
// every normal deployment, so this is a no-op there. It also covers the ops
// fresh-DB deploy henhouse-egg gap (same problem, same safe mechanic).
//
// The plaintext is NEVER logged — only the created flag, the label and the
// minted key id (an already-public identity, neither hash nor plaintext).
//
// Both names are env-only by decision; internal/config/envonly.go carries the
// reason and gates the class.
func bootstrapAdminKeyBoot(ctx context.Context, pool *pgxpool.Pool) {
	plaintext := os.Getenv("CTX_BOOTSTRAP_ADMIN_KEY")
	if plaintext == "" {
		return // not an e2e/bootstrap boot — the normal case, no-op
	}
	runID := os.Getenv("CTX_BOOTSTRAP_RUN_ID")
	if runID == "" {
		runID = "unknown"
	}
	label := "e2e-bootstrap-" + runID
	created, keyID, err := store.BootstrapAdminKey(ctx, pool, plaintext, label)
	if err != nil {
		slog.Error("bootstrap admin key failed", "error", err, "label", label)
		return
	}
	if created {
		slog.Info("bootstrap admin key minted (empty api-key table)", "label", label, "api_key_id", keyID)
	} else {
		slog.Info("bootstrap admin key ignored — api-key table already populated (fail-closed)", "label", label)
	}
}

// daemonLogger is the daemon's log handler: JSON lines at INFO. The boot tests
// that re-execute a boot step log through it too, so a leak probe sees the
// production rendering.
func daemonLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

func main() {
	// The command line first (#246, args.go): ctxd boots on an EMPTY command
	// line and on nothing else. Every argument selects a mode that ends the
	// process (-health, -secret-decrypt, the hidden overview worker,
	// --version, --help) or is a usage error that ends it — before the logger,
	// the signal handler, the config or the pool below exist.
	dispatchArgs(os.Args[1:])

	slog.SetDefault(daemonLogger(os.Stderr))

	// Root context cancelled on SIGINT/SIGTERM. Derived before the boot so the
	// pool's connect retries answer to the same two signals the rest of the
	// daemon does; nothing between here and the pool writes a line.
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Parse + validate + open the pool (internal/toolboot, contract G14): log
	// EVERY issue, then fail fast on any SeverityError — a misconfigured boot
	// dies with field + reason for each finding, never with just the first
	// one. config.Config is the only config type since F1-W7 (the cmd/ctxd
	// bridge struct died). The DSN comes from the env-layer config: the
	// settings overlay below needs this pool to even load, and the
	// CONTEXT_DB_* group is restart-only — the effective snapshot can never
	// carry a different DSN than the one we boot with. That overlay also wants
	// the env issues, and the report callback is where they pass by.
	//
	// The sessions get their name first: another instance's confirm or naming
	// reads from it what this process is (issue #651, points 5 and 7).
	instances.NameSessions(migrations.Latest(), config.CosineEnvOverrides(), config.EnvSets("archive.cold_dir"))
	var issues []config.Issue
	sess, ok := toolboot.Open(ctx, func(found []config.Issue, aborting bool) {
		issues = found
		for _, is := range found {
			if is.Severity == config.SeverityError {
				slog.Error("config: invalid", "field", is.Field, "msg", is.Msg)
			} else {
				slog.Warn("config: issue", "field", is.Field, "msg", is.Msg)
			}
		}
		if aborting {
			slog.Error("config: refusing to start — fix the fields above in .env and restart")
		}
	}, func(err error) {
		slog.Error("failed to create database pool", "error", err)
	})
	if !ok {
		os.Exit(1)
	}
	defer sess.Stop()
	cc, pool := sess.Cfg, sess.Pool

	slog.Info("database pool created", "host", cc.Server.DBHost, "db", cc.Server.DB)

	// Run database migrations
	if err := store.RunMigrations(ctx, pool); err != nil {
		slog.Error("migrations failed", "error", err)
		os.Exit(1)
	}

	// F-W2 (design/04 §4.2): the instance identity, or no boot at all — read
	// right after the migrations that create it, before any other boot step
	// writes (TestMainLoadsIdentityRightAfterMigrations pins the place). The
	// default serves the detached scheduler contexts, installed long before
	// they spawn (boot happens-before, as SetPrincipalHook below); NewRouter
	// puts it into every request as its first middleware.
	fedhop.SetDefaultIdentity(bootInstanceIdentity(ctx, pool))

	// W03-1 (Achse 03 Contract/Observability, migration 108): stamp the
	// _migrations checksum column for rows still NULL (pre-108 applies and
	// M031+ self-record rows). Non-fatal in the boot sequence's established
	// idiom (see normalizeInterruptedSyncsBoot/bootstrapAdminKeyBoot below) —
	// a missing checksum degrades a future audit, not today's serving.
	if err := store.BackfillChecksums(ctx, pool); err != nil {
		slog.Error("migration checksum backfill failed", "error", err)
	}

	// W11 (design/03 §3.1): normalise crash-orphaned sync run-state (running ⇒
	// interrupted) before the router serves — the in-memory state does not survive
	// a restart. Extracted to keep main() under the cyclop budget.
	normalizeInterruptedSyncsBoot(ctx, pool)

	// PV10a (design 06 §3.6): fail-closed first-key bootstrap for the e2e
	// live-tier (and ops fresh-DB deploys). No-op unless CTX_BOOTSTRAP_ADMIN_KEY
	// is set AND context_api_keys is empty — never injects a key into a
	// populated table. Runs after migrations (the table must exist) and before
	// the router serves.
	bootstrapAdminKeyBoot(ctx, pool)

	// WF T3 (design 01 §4.3): block-type registry — starts on the compiled-in
	// builtin set, then loads the context_block_types rows with the error-class
	// split (42P01 pre-072 ⇒ WARN + builtin; corrupt row ⇒ ERROR + /health
	// blocktype_registry=builtin-fallback + retry loop until healed). Never
	// fatal, but degradation is LOUD: the builtin fallback would silently
	// revert operator visibility narrowings otherwise. Wired before scheduler
	// and router so both see the registry from the first request/NOTIFY on.
	blocktypeReg := blocktype.NewRegistry()
	blocktypeReg.Boot(ctx, pool)

	// §3.6 master-key rotation: while CTX_SECRETS_KEY_PREV is set, re-seal
	// every prev-key secret with the current key (no-op otherwise, never
	// fatal). Boot-only — the NOTIFY reload path stays read-only by contract.
	settings.ReencryptSweep(ctx, pool)

	// Issues #492 and #342: the installation's defaults (migrations 192 and
	// 218) — read after the migrations that record them and before the first
	// config generation that serves. A database installed with one of them on
	// re-parses the env layer, so its key reports the source "install" from
	// here on.
	cc, issues = bootInstallDefaults(ctx, pool, cc, issues)

	// F2-W4, §2.1 steps 4–7: overlay the context_settings overrides (DB >
	// env > default; secret_refs resolve in-memory via the sealbox) onto the
	// validated env config and publish the EFFECTIVE generation as the
	// initial snapshot. Never fatal — kill switch, missing table, corrupt
	// values and missing/wrong master key all degrade to WARN + env-only
	// (the env layer above already fail-fasted on real config errors).
	// Every consumer reads this store per operation (F1-W4–W7).
	effCfg, effIssues := settings.Bootstrap(ctx, pool, cc, issues)
	cfgStore := config.NewStore(effCfg)
	slog.Info("config: effective", config.BootDumpArgs(cfgStore.Snapshot(), effIssues)...) //nolint:forbidigo // MT 06 BLIND: boot-time effective-config dump — the _global generation, no tenant exists at boot.
	logDreamInstallDefault(effCfg)
	logSearchDefaultUnchosen(effCfg)

	// A06-A1 / K4 (design/06 §3.4 + §3.5): the retirement's own boot channel,
	// both halves side by side — env vars the loader no longer sees, and
	// settings rows on keys the registry no longer knows.
	//
	// The site is inherited rather than chosen: the pair lived here through the
	// deprecation window because the env half then read Source(key) and needed
	// the effective generation to exist. The tombstone rebuild dropped that
	// dependency (static list, os.LookupEnv), so the env sweep could now run at
	// any point of the boot — it stays next to its sibling because an operator
	// greps `deprecation=` for ONE block, and two halves of one message split
	// across the log would read as two unrelated problems.
	//
	// Both halves are advisory only: nothing here changes a value, and a boot
	// with every retired source set behaves exactly as one with none.
	//
	// The later vintages' halves run in the same block and for the same reason
	// — one `deprecation=` grep, one place in the log. They carry their own
	// labels because each is a different window with a different remedy
	// (config/retired.go, retiredKeysWithoutSuccessor and
	// retiredKeysWithoutSuccessorV3), not because they are a different kind of
	// message.
	warnRetiredEnvVarsBoot()
	warnRetiredSettingRowsBoot(ctx, pool)
	warnRetiredV2EnvVarsBoot()
	warnRetiredV2SettingRowsBoot(ctx, pool)
	warnRetiredV3EnvVarsBoot()
	warnRetiredV3SettingRowsBoot(ctx, pool)

	// Evokoa-Clean-Room Achse 03 (design/03 §4.5, wave W03-3): the
	// schema-contract check. AFTER settings.Bootstrap — the effective
	// contract.mode's DB layer must exist for the §4.4 special precedence
	// to resolve correctly — and BEFORE the overlay/scheduler/router: an
	// enforce+breaking boot must exit before the process accepts a request
	// or starts a background arm on a schema it does not trust. Also
	// starts the periodic re-check ticker (never enforces; stop-semantics
	// stay boot-exclusive).
	schemaContractBoot(ctx, pool, cfgStore)

	// MT 06-C3: install the per-tenant config overlay so SnapshotForTenant /
	// SnapshotForRequest can resolve a tenant's context_settings rows on top of
	// the _global base (the overlay needs the pool + secret resolver, hence the
	// settings layer supplies it). Set here at boot, before the scheduler and
	// HTTP server start, so the happens-before holds and the field needs no
	// synchronization. Both consumers are wired: SnapshotForRequest gets its
	// scope from the C5 hook (config.SetRequestScopeHook, server.go:48), and
	// config.Store.SnapshotForTenant has nine non-test callers, among them
	// events/scheduler.go:921. A single-tenant deployment inherits the base.
	cfgStore.SetOverlay(settings.TenantOverlay(pool))

	// F3-P1: backend pool. context_backends is the ONLY source of backend
	// topology — there is no boot-time seed any more (A02-W6/β1, design/02
	// §4.2): a fresh install boots with an empty pool and the W4 advisory
	// below, and gets its rows from `ctx backends seed`, the `ctx init`
	// wizard or the web UI. Loading stays non-fatal — a degraded pool must
	// not block a boot that served queries yesterday.
	backendPool := backends.NewPool(pool, settings.BackendSecretResolver(pool))
	// F-W4 (design/04 §4.4): the pool is the observer of every wire answer —
	// a row that answers as a ctx instance shows as a status hint. Installed
	// right after the pool exists, before any wire call: the scheduler's
	// detached contexts carry no observer of their own (boot happens-before,
	// as SetDefaultIdentity; TestMainInstallsPoolObserverBeforeScheduler).
	fedhop.SetDefaultObserver(backendPool)
	// F-W10: the busy rule of every chain walk reads federation.busy_failover
	// from the hot snapshot, installed before any wire call like the
	// observer (failover.CurrentPolicy is ctx, the narrowest, without it).
	failover.SetPolicySource(busyFailoverPolicy(cfgStore))
	// #677: the call archive's tap, before any wire call (as the observer).
	startCallArchive(ctx, pool, cfgStore)
	// A04-W4 (design/04 §3.2b): the reconcile below is the boot half of the
	// embed-cache coupled diff. The listener's diff rides the NOTIFY funnel and
	// therefore only sees edits made while this process runs; a pool row or
	// disable profile edited by psql with ctxd stopped leaves no notification
	// behind, and the listener baseline is then taken FROM that edited pool. It
	// compares the loaded pool against the fingerprint on record (migration 132)
	// and flushes context_embed_cache if they differ. Runs here — after the
	// reload, before the scheduler builds the listener — so stamp and in-memory
	// baseline describe one topology. Non-fatal like the load above;
	// nothing is stamped on a failing path, so the next boot retries.
	bootLoadBackendPool(ctx, backendPool, backendPool.Reload, func(ctx context.Context) error {
		return events.ReconcileCoupledFingerprint(ctx, pool, backendPool)
	})

	// Vorhaben E (wave MW2, carrying the W1 construction leftover — design/01
	// §7 W1: "Konstruktion in cmd/ctxd/main.go, Reload-Anbindung"): the ONE
	// process-wide dispatch admission layer (I-D1). Settings map from the
	// effective snapshot, the per-origin policy derives from the backend pool;
	// both stay hot via the NOTIFY reload owner (events.SettingsWriteHandler).
	// Since MW3 every non-stream chat call site acquires through it (llm
	// chain walk, daily synthesis, backend chat probe); stream/embed/rerank
	// follow with MW5. Empty policy = pass-through (behavior-neutral until
	// the deliberate data activation MW13).
	dispatcher := dispatch.New(nil, events.DispatchSettings(cfgStore.Snapshot().Dispatch)) //nolint:forbidigo // MT 06 BLIND: boot-time read; dispatch.* keys are global-only (design/01 §3.1), no tenant dimension exists for them.
	dispatcher.UpdatePolicy(dispatch.DerivePolicy(events.DispatchBackendRows(backendPool.Snapshot()), nil))
	defer dispatcher.Close()

	// MW4 (design/03 §4.1.1): class authorization is ctx-bound — the
	// dispatcher derives the admission principal exclusively from the request
	// context via this hook; Request carries no principal parameter. Wired
	// HERE, not in buildRouter next to the request-scope hooks: Acquire also
	// runs on the scheduler's detached contexts, which spawn below — the
	// unsynchronized write must ride the boot happens-before ahead of them.
	dispatch.SetPrincipalHook(handler.RequestPrincipal)

	// Backfill temporal dimensions for blocks missing from context_temporal.
	if n, err := store.BackfillTemporal(ctx, pool); err != nil {
		slog.Error("temporal backfill failed", "error", err, "blocks_processed", n)
	} else if n > 0 {
		slog.Info("temporal backfill complete", "blocks_processed", n)
	}

	// Scheduler for background guard + digest + dream. Everything hot —
	// scopes, dream/embed backend tuples, idle wait, back-off policy — comes
	// from the cfgStore snapshot per cycle/run (F1-W6; the old events.Config
	// boot copy died here). StartupConfig carries only the restart-only
	// parameters: DSN from the SAME value the pool was built from (listener
	// and pool must point at one database), DreamEnabled and
	// DreamParallelism from the effective snapshot (validated + clamped;
	// both fix the worker-goroutine set once in Run). ReconnectDelay keeps
	// its zero value = pgxlisten 5s default.
	scheduler := events.NewScheduler(pool, cfgStore, backendPool, events.StartupConfig{
		DSN:              cc.DSN(),
		DreamEnabled:     effCfg.Dream.Enabled,
		DreamParallelism: effCfg.Dream.Parallelism,
	})
	// Boot happens-before (SetOverlay pattern): installed before Run starts
	// the listener goroutine, so the unsynchronized field write is safe.
	scheduler.SetBlocktypeRegistry(blocktypeReg)
	// W02-03: the /v1 model namespace, loaded before Run builds the listener
	// that keeps it hot (same boot happens-before). W02-04: with the ceiling
	// getter the reload clamps tenant aliases to gateway.tenant_alias_ceiling.*.
	aliasRegistry := bootModelAliases(ctx, pool, modelAliasCeilings(cfgStore))
	scheduler.SetModelAliasRegistry(aliasRegistry)
	// FOLGE-Z: the capability probe (first round now, after the pool's boot
	// load) and the alias registry's effective vision over its answers.
	bootCapabilityProbe(ctx, backendPool, aliasRegistry, cfgStore)
	// W06-15: the limits rows of the meter (migration 168), loaded before Run
	// builds the listener that keeps them hot (same boot happens-before).
	scheduler.SetGatewayLimitsRegistry(bootGatewayLimits(ctx, pool))
	// W9: the SSE domain-event hub. Its flush loop is bound to ctx (server
	// lifecycle); the scheduler's listener forwards ctx_project_write (081) to it.
	// Installed before Run for the same boot happens-before contract.
	projectHub := events.NewProjectHub(ctx, pool, cfgStore)
	scheduler.SetProjectHub(projectHub)
	// E-A: wire the overview worker argv (the own binary's hidden subcommand)
	// under the same boot happens-before as SetBlocktypeRegistry.
	wireOverviewWorkerArgv(scheduler)
	// MW2/A5-W0: the dispatcher is the demand-herald target AND the signal the
	// scheduler's arms read (interactiveDemand → dispatcher.InteractiveDemand).
	// Installed before Run (the listener's SettingsWriteHandler reads it) and
	// before the HTTP server serves (the WithScheduler mounts inject the
	// dispatcher directly — InteractiveArrived per request).
	scheduler.SetDispatcher(dispatcher)
	go scheduler.Run(ctx)

	// HTTP server. ListenAddr is restart-only, read once from the effective
	// snapshot (== env value; the settings overlay rejects restart-only keys).
	listenAddr := cfgStore.Snapshot().Server.ListenAddr //nolint:forbidigo // MT 06 BLIND: restart-only server.listen_addr is a process-global env value (the overlay rejects restart-only keys), read once at boot.
	router, ingress, gateway := newRouter(ctx, pool, cfgStore, scheduler, backendPool, blocktypeReg, projectHub, dispatcher)
	// F-W8 (design/04 §4.6, §7.2 no. 1): no /v1 without its ingress
	// protection — gateway.enabled effectively true on a router that mounts no
	// model group with its LoopGuard is no boot (TestMainAssertsGatewayIngressRightAfterRouter pins the place).
	if err := gatewayIngressAssert(cfgStore.Snapshot(), ingress); err != nil { //nolint:forbidigo // MT 06 BLIND: gateway.enabled is global-only, read once at boot before the server serves.
		slog.Error("gateway: refusing to start", "error", err)
		os.Exit(1)
	}
	srv := newHTTPServer(listenAddr, router)
	// W02-05: the model gateway's loops (batched last_used_at, the access
	// log's rejection window) on a context of their own — shutdownSequence
	// ends them after the HTTP drain, so the drained requests' stamps make
	// the final flush (W01-3 F-7).
	stopGateway := startModelGateway(gateway)

	// Start HTTP server in background
	errCh := make(chan error, 1)
	go func() {
		slog.Info("starting HTTP server", "addr", listenAddr, "version", provenance.BuildVersion())
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	// Wait for shutdown signal or server error
	select {
	case <-ctx.Done():
		slog.Info("shutdown signal received")
	case err := <-errCh:
		if err != nil {
			slog.Error("HTTP server error", "error", err)
			cancel()
		}
	}

	// Graceful shutdown: HTTP Stop -> refusal ledger flush -> gateway flush
	// alongside llmlog Settle -> Background Cancel -> Listener Stop -> llmlog
	// Settle -> Pool Close (the pool closes via the sess.Stop defer above).
	shutdownSequence(srv, scheduler, pool, gateway.forceSettle, gateway.flushRejections, stopGateway)
	slog.Info("shutdown complete")
}

// Shutdown budget after SIGTERM (W06-1). docker-compose.yml gives the ctx
// service a stop_grace_period that must cover shutdownHTTPTimeout +
// forceSettleTimeout + rejectionFlushTimeout + max(gatewayStopTimeout,
// llmlogSettleTimeout) + llmlogSettleTimeout — the meter's forced settle
// (W06-13) and the ledger flush (W06-12) are steps of their own, the gateway
// stop runs alongside the first settle (W02-05) — or Docker SIGKILLs the
// daemon mid-teardown (compose default: 10 s); internal/config
// TestComposeCtxStopGracePeriod pins it at no less than that sum (15 + 1 +
// 5 + 5 + 5 = 31 s). scheduler.Wait between the two settles is unbounded for
// the running dream cycle and the migration arm, and that part lives in the
// margin above it (5 s at the shipped 36 s); for the scheduler's other arms it
// ends with shutdownHTTPTimeout, counted from the start of the shutdown like
// the drain's, so it adds nothing to the sum. A new shutdown step
// (K-06-29) adds its budget here, in that test and in the compose file — or
// runs alongside an existing one and says so.
//
// The pool closes behind these steps and waits for whoever has a connection.
// The count of the erasure orders behind a deletion (record.OrdersGiven) is
// one of them: it begins with the end of its deletion and has
// callarchive.InsertTimeout, so behind one that ends within the HTTP drain it is
// over within the sum (15 + 5 s). A purge or a tenant delete runs on past the
// drain, and the pool waits for its statement as well. Only a
// database that has gone silent makes closing take longer, whoever had the
// connection: pgx gives one whose statement was cut off up to 15 s, which are
// 15 + 5 + 15 = 35 s for that count.
const (
	// shutdownHTTPTimeout bounds srv.Shutdown: in-flight requests finish, new
	// ones are refused. The scheduler's arms, cancelled with the signal, have
	// the same time to end (events.Scheduler.Wait).
	shutdownHTTPTimeout = 15 * time.Second
	// gatewayStopTimeout bounds the model gateway's stop (W02-05): the final
	// last_used_at flush, itself bounded by the store's own window
	// (store.ModelKeyUsageFinalFlushTimeout, 4 s) and kept shorter so the
	// step sees it return and can count the stamps it left (#124), and the
	// access log's last rejection lines. It runs alongside the first llmlog
	// settle, so it adds nothing to the sum while it stays <= that settle.
	gatewayStopTimeout = 5 * time.Second
	// llmlogSettleTimeout bounds EACH of the two llmlog.Settle calls: queued
	// and running context_llm_log inserts land before the teardown moves on.
	// Rows still pending after the second one are lost when the pool closes.
	// It also bounds the read record's settle (store.SettleBlockReads), which
	// runs alongside the first one.
	llmlogSettleTimeout = 5 * time.Second
	// rejectionFlushTimeout bounds the refusal ledger's flush (W06-12,
	// design/06 §4.2 Shutdown-Reihenfolge step 3): its own step after
	// srv.Shutdown — every drained request's refusal is noted by then — and
	// before the first settle; also the bound of each periodic flush.
	rejectionFlushTimeout = 5 * time.Second
	// forceSettleTimeout bounds the meter's forced settle (W06-13, design/06
	// §4.2 Shutdown-Reihenfolge step 2): every reservation still open after
	// srv.Shutdown ends with its estimate and its route's row writer queues
	// the row — in memory, O(open reservations), the writers only enqueue
	// (llmlog.Record never blocks); one second bounds it with room to spare.
	// A step of its own before the ledger flush and the first settle, which
	// lands the rows it queued.
	forceSettleTimeout = time.Second
)

// drainer is the scheduler step shutdownSequence orders — *events.Scheduler
// in production, a stand-in in the W06-1 shutdown probes.
type drainer interface {
	Wait(ctx context.Context)
}

// shutdownSequence is the daemon's teardown after the serve loop ended and the
// root context was cancelled; the caller closes the pool afterwards.
//
// forceSettle (modelGateway.forceSettle) runs right after srv.Shutdown
// (W06-13, design/06 §4.2 step 2, B-06-9): every meter reservation the HTTP
// drain left open — a handler past the 15 s — ends with its estimate, and its
// route's writer queues the request's one row, so the first settle lands it
// and the next boot's seed counts it. flushRejections
// (modelGateway.flushRejections) follows as a step of its own (W06-12,
// step 3): no request can be refused any more, so the refusal ledger's final
// flush holds every refusal of the drained requests.
//
// stopGateway (startModelGateway) runs after it, alongside
// the first settle: no request can stamp a model key any more, so the final
// usage flush carries every accepted request's last_used_at (W01-3 F-7). The
// two touch different tables and are bounded on their own (5 s each), so
// running them side by side keeps the bounded part at 15 + 5 + 5 s instead
// of adding a step (Fremd-Review 1 L-2, RC-C-INDEX Q-06-9).
//
// The llmlog queue is settled TWICE. First right after srv.Shutdown: no request
// can Record any more, so the rows of the HTTP side land before the teardown
// enters scheduler.Wait. That wait has no bound here — a running dream cycle does not
// stop on SIGTERM, it runs on its own context up to dream.cycle_timeout (700 s
// by default) — and when it outlasts the stop grace period, Docker's SIGKILL
// takes whatever is still queued; settling only after Wait would hand the HTTP
// rows to that same fate. Second after Wait returns: the dream workers and the
// other scheduler arms have written their last rows by then. Wait joins the
// arms until shutdownCtx ends, the time the HTTP drain had as well: one that is
// still running then is named in the log and left behind (issue #369).
func shutdownSequence(srv *http.Server, sched drainer, pool *pgxpool.Pool, forceSettle, flushRejections, stopGateway func()) {
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownHTTPTimeout)
	defer shutdownCancel()

	slog.Info("shutting down HTTP server")
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("HTTP server shutdown error", "error", err)
	}
	forceSettle()
	flushRejections()
	gatewayStopped := make(chan struct{})
	go func() {
		defer close(gatewayStopped)
		stopGateway()
	}()
	// The read record (issue #345) is written by request paths only, so after
	// srv.Shutdown nothing adds to it: one settle, alongside the first llmlog
	// settle and bounded by the same timeout, so it adds nothing to the sum.
	readsSettled := make(chan struct{})
	go func() {
		defer close(readsSettled)
		settleBlockReads(pool, llmlogSettleTimeout)
	}()
	settleLLMLog(pool, llmlogSettleTimeout, "http")
	<-gatewayStopped
	<-readsSettled

	// Wait for scheduler to finish (drains active dream cycle before pool
	// closes, and its arms within what is left of shutdownCtx).
	slog.Info("waiting for scheduler shutdown")
	sched.Wait(shutdownCtx)

	// The call archive's queue (#677) is written by model calls of both
	// sides; it settles once, alongside the second llmlog settle and bounded
	// by the same timeout, so it adds nothing to the sum.
	archiveSettled := make(chan struct{})
	go func() {
		defer close(archiveSettled)
		settleCallArchive(record.Installed(), llmlogSettleTimeout)
	}()
	settleLLMLog(pool, llmlogSettleTimeout, "scheduler")
	<-archiveSettled
}

// settleLLMLog waits up to timeout for the pool's pending llmlog inserts and
// logs the outcome with the process-wide loss totals. after names the shutdown
// step the settle follows ("http" or "scheduler").
func settleLLMLog(pool *pgxpool.Pool, timeout time.Duration, after string) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	begin := time.Now()
	if err := llmlog.Settle(ctx, pool); err != nil {
		slog.Warn("llmlog: settle at shutdown incomplete, pending rows are lost",
			"after", after, "error", err, "timeout", timeout,
			"insert_failures_total", llmlog.InsertFailures(),
			"insert_dropped_total", llmlog.InsertDropped())
		return
	}
	slog.Info("llmlog: settled at shutdown",
		"after", after, "elapsed", time.Since(begin).Round(time.Millisecond),
		"insert_failures_total", llmlog.InsertFailures(),
		"insert_dropped_total", llmlog.InsertDropped())
}

// settleBlockReads waits up to timeout for the pool's queued read-record rows
// (store.RecordBlockReads) and logs the outcome with the loss totals.
func settleBlockReads(pool *pgxpool.Pool, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := store.SettleBlockReads(ctx, pool); err != nil {
		failed, dropped, skipped := store.BlockReadsLost()
		slog.Warn("access log: settle at shutdown incomplete, pending read records are lost",
			"error", err, "timeout", timeout, "rows_failed_total", failed, "rows_dropped_total", dropped, "rows_skipped_total", skipped)
	}
}

// maxHeaderValueCount is the per-request cap on header VALUES that ctxd will
// parse. Go 1.27 introduced the knob and gave it a default of 500
// (net/http.DefaultMaxHeaderValueCount); before that a request was bounded
// only by MaxHeaderBytes, so ~1 MB of four-byte headers all got parsed.
//
// 100 instead of the default for two reasons. First, the number should be a
// decision in this file, not a stdlib constant that moves under us on a Go
// release — the same reasoning that pins golangci-lint and deadcode in CI.
// Second, ctxd answers from the open internet (REST, MCP, OAuth, SPA) and
// none of its clients come near 100 header values: a browser request behind a
// reverse proxy carries roughly 25, an MCP client fewer, curl a handful. The
// headroom is 4x over the loudest real caller and 5x below the stdlib default.
//
// Over the cap the server answers 431 before the handler runs. Note the
// stdlib's counting rule: comma-separated values inside ONE header line count
// once, the same header sent as N lines counts N times.
const maxHeaderValueCount = 100

// newHTTPServer builds the daemon's HTTP server. It is a function rather than
// a literal in main so the transport policy — timeouts and header caps — has a
// witness that needs neither a database nor a boot.
func newHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:                addr,
		Handler:             h,
		ReadHeaderTimeout:   10 * time.Second,
		ReadTimeout:         30 * time.Second,
		WriteTimeout:        120 * time.Second,
		IdleTimeout:         60 * time.Second,
		MaxHeaderValueCount: maxHeaderValueCount,
	}
}

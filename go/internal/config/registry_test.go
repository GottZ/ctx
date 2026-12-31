package config

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// TestRegistryCoversEveryField is the registry-completeness gate: every
// exported leaf field of Config is reachable through exactly one registry
// entry — no config field can exist outside the F2 settings contract. The
// walker here counts leaves independently of buildRegistry.
func TestRegistryCoversEveryField(t *testing.T) {
	covered := map[string]bool{}
	for _, e := range registry() {
		covered[strings.Join(fieldPath(reflect.TypeOf(Config{}), e.path), ".")] = true
	}

	var leaves []string
	var walk func(rt reflect.Type, prefix string)
	walk = func(rt reflect.Type, prefix string) {
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			if !f.IsExported() {
				continue
			}
			name := f.Name
			if prefix != "" {
				name = prefix + "." + name
			}
			if _, tagged := f.Tag.Lookup("key"); !tagged && f.Type.Kind() == reflect.Struct {
				walk(f.Type, name)
				continue
			}
			leaves = append(leaves, name)
		}
	}
	walk(reflect.TypeOf(Config{}), "")

	if len(leaves) != len(registry()) {
		t.Errorf("registry has %d entries, struct has %d leaf fields", len(registry()), len(leaves))
	}
	for _, leaf := range leaves {
		if !covered[leaf] {
			t.Errorf("field %s has no registry entry", leaf)
		}
	}
}

func fieldPath(rt reflect.Type, path []int) []string {
	var names []string
	for _, i := range path {
		f := rt.Field(i)
		names = append(names, f.Name)
		rt = f.Type
	}
	return names
}

// TestRegistryStrictSet pins the parse:"strict" classification to EXACTLY
// the pre-F1 fatal-parse paths (§3.3: 7 getEnvInt vars + timezone; the
// eighth, CTX_EMBED_DIMS, retired with the cmd/ctxd bridge in wave 7 —
// Delta 4, pinned by TestEmbedDimsRetired). A field joining or leaving this
// set changes boot semantics and must fail here first.
//
// dream.num_ctx left the set with its tuple in β6, embed.num_ctx with its own
// in β7 and chat.num_ctx with the last one in β8 — not reclassifications but
// removals, so the fatal-parse semantics of the survivors are unchanged. The
// class stays richly occupied (server.db_port is the boot-fatal exemplar
// cmd/ctxd's TestBootFatalSemantics runs on); the three num_ctx keys were never
// more than three of its members.
func TestRegistryStrictSet(t *testing.T) {
	want := map[string]bool{
		"server.db_port":         true,
		"query.rate_limit_write": true,
		"query.rate_limit_read":  true,
		"query.timezone":         true,
		// #694: read as its default, a typo would run as "not set" and leave
		// the search at the depth the operator was raising.
		"query.ef_search": true,

		// #625: a mistyped gate, or the confidence it is held against, ran at
		// the default and wrote links the operator meant to keep out.
		"dream.link_floor_confidence":            true,
		"dream.min_confidence_topical":           true,
		"dream.min_confidence_factual":           true,
		"dream.min_confidence_causal":            true,
		"dream.min_confidence_supersedes":        true,
		"dream.min_confidence_recurrent":         true,
		"dream.decide_min_confidence_link":       true,
		"dream.decide_min_confidence_supersedes": true,
		"dream.decide_min_confidence_recurrent":  true,

		"scheduler.llmlog_retention_days": true,
		// F4-W6 (G33) read cap: a malformed limit is an operator typo worth
		// surfacing loudly, same as its telemetry sibling above.
		"llmlog.max_limit": true,
		// W06-7 audit read cap: the same class as llmlog.max_limit (one bounded
		// page of a read endpoint), same loud-abort treatment.
		"audit.max_limit": true,
		// F4-W7 (G34) SSE connection cap: an int ceiling like llmlog.max_limit,
		// so it shares the loud-abort treatment — a typo'd cap that silently
		// falls back to the default would hide the intended ceiling. The events.*
		// DURATIONS (tick/queue_stats/ping) stay non-strict (bad value falls
		// back to default; a stream cadence is not a security ceiling).
		"events.max_connections": true,
		// F6-C4 (G37) per-scope turn semaphore: a per-tenant fairness ceiling
		// like events.max_connections — a typo'd cap silently falling back to
		// the default would hide the intended limit on the single llama.cpp
		// slot (R1). The other webchat.* budgets stay non-strict (engine
		// withDefaults() is their net).
		"webchat.concurrent_turns": true,
		// W11 (design/03 §4.4) project sync ceilings: per-project starts/h and the
		// process-global concurrency cap — int ceilings like events.max_connections,
		// a typo'd cap silently falling back to the default would hide the intended
		// GitHub-token protection, so both abort loudly.
		"project.sync.rate_limit":     true,
		"project.sync.max_concurrent": true,
		// W9 (design/03 §4.5/§6.2) project SSE hub caps: per-tenant connection
		// ceiling + per-project-per-tick coalesce threshold — int ceilings like
		// events.max_connections; a typo'd cap silently defaulting would hide the
		// intended fan-out limit, so both abort loudly. The DURATIONS
		// (flush_interval, ping_interval) stay non-strict (a stream cadence is not
		// a security ceiling).
		"project.events.max_connections":    true,
		"project.events.coalesce_threshold": true,
		// S0 telemetry SSE hub: the per-tick coalesce threshold of /api/events,
		// mirroring its project.events sibling one line up — same doctrine, same
		// loud abort on a typo'd degradation point.
		"events.llmcall_coalesce_threshold": true,
		// B-W1 overview liveness cap: the load-bearing guard against the
		// Louvain convergence wall — an int ceiling like the caps above; a
		// typo'd cap silently falling back to the default would hide the
		// intended liveness bound, so it aborts loudly. rebuild_timeout (a
		// DURATION) stays non-strict like the other cadences.
		"graph_overview.max_nodes": true,
		// S6+S7 (Achse 04): the ctx-engine emergency stop, same class as
		// max_nodes one line up — the ENGINE picks which of the two keys
		// applies, so a typo'd cap silently defaulting would hide the intended
		// bound for exactly the engine that is supposed to scale.
		"graph_overview.max_nodes_ctx": true,
		// S6+S7: the engine name is strict for a different reason than the caps
		// — not a ceiling but an IDENTITY. An unknown value must abort at boot
		// rather than fall back to gonum: switching the engine is a one-time
		// global partition break, and someone who writes engine=leiden and gets
		// a gonum partition would have no way to notice.
		"graph_overview.engine": true,
		// W02-02 (design/02 §3.3, §4.2.1, B9) gateway ceilings: the request
		// body cap, the process-wide in-flight budget, the response and frame
		// read caps, the embedding float ceiling, the hard output-token
		// ceiling and the five tenant-alias ceilings — int caps like
		// events.max_connections; a typo'd cap silently falling back to the
		// default would hide the intended memory or policy bound, so each
		// aborts loudly. The gateway DURATIONS (commit grace, keepalive,
		// write window, timeouts) stay non-strict like the other cadences, and
		// gateway.default_max_tokens is a fallback value, not a ceiling.
		"gateway.max_request_bytes":                         true,
		"gateway.inflight_budget":                           true,
		"gateway.max_response_bytes":                        true,
		"gateway.max_stream_frame_bytes":                    true,
		"gateway.embedding_max_floats":                      true,
		"gateway.max_output_tokens_ceiling":                 true,
		"gateway.tenant_alias_ceiling.max_output_tokens":    true,
		"gateway.tenant_alias_ceiling.max_n":                true,
		"gateway.tenant_alias_ceiling.embedding_max_inputs": true,
		"gateway.tenant_alias_ceiling.rerank_max_documents": true,
		"gateway.tenant_alias_ceiling.tools_max_count":      true,
		// W01-6 (design/01 §4.9, A-E2) the model-key door's limits: the
		// failure lock (count and window), the probe rate and the DB
		// semaphore — security ceilings of an unauthenticated path; a typo'd
		// value silently falling back to the default would hide the intended
		// bound, so each aborts loudly. The window is a duration and strict
		// all the same: it is a lock length, not a cadence.
		"gateway.auth_failure_limit":  true,
		"gateway.auth_failure_window": true,
		"gateway.auth_probe_rate":     true,
		"gateway.auth_db_concurrency": true,
		// W01-5 (design/01 §4.6, design/05 §3.2): the page ceilings of the
		// consumer administration bound one read of the consumer, key and
		// audit tables — a typo'd value silently defaulting would hide the
		// ceiling the operator meant to set (precedent audit.max_limit).
		"gateway.consumer_list_max_limit":  true,
		"gateway.consumer_chain_max":       true,
		"gateway.consumer_audit_trail_max": true,
		// W06-10 (design/06 §4.2, §4.11, A-E2): the per-consumer meter's
		// limits and its two reservation knobs — enforcement ceilings like the
		// door's limits above; a typo'd limit silently falling back to the
		// default would hide the bound the operator meant to set, so each
		// aborts loudly. The ratio is a float and strict all the same: it is
		// the urgent lane's guaranteed share, not a cadence.
		"gateway.chat_rpm_default":    true,
		"gateway.chat_tpm_default":    true,
		"gateway.embed_rpm_default":   true,
		"gateway.embed_tpm_default":   true,
		"gateway.rerank_rpm_default":  true,
		"gateway.rerank_tpm_default":  true,
		"gateway.tpm_reserve_default": true,
		"gateway.xu_reserve_ratio":    true,
		// W06-11: the meter's L1 — a typo'd concurrency limit must not fall back
		// to the default silently either.
		"gateway.consumer_concurrency_default": true,
		// W06-13: the day and month budgets and the envelope factors — a
		// typo'd budget falling back to its default would change what a
		// consumer may use per day without anybody noticing.
		"gateway.chat_daily_tokens_default":       true,
		"gateway.embed_daily_tokens_default":      true,
		"gateway.rerank_daily_tokens_default":     true,
		"gateway.consumer_monthly_tokens_default": true,
		"gateway.consumer_daily_requests_default": true,
		"gateway.tenant_envelope_factor":          true,
		"gateway.instance_envelope_factor":        true,
		// W06-14: a typo'd cost budget falling back to 1.0 would change what
		// a consumer may spend without anybody noticing.
		"gateway.consumer_monthly_cost_usd_default": true,
		// A03-W10 (design/03 §4.10 no. 1, A-E2 no. 2): the stream relay's
		// buffer is a memory bound per stream (it joins the V39 floor), the
		// drain rate and its window cut a client that drains too slowly — a
		// typo'd value silently falling back to the default would hide the
		// bound the operator meant to set. The window is a duration and
		// strict all the same: it is a cut-off, not a cadence.
		"gateway.stream_relay_buffer_bytes": true,
		"gateway.stream_min_drain_rate":     true,
		"gateway.scan_max_request_bytes":    true,
		"gateway.soft_ratio":                true,
		"gateway.stream_min_drain_window":   true,
		// W01-8 (design/01 §4.2): the in-flight sweep period is the clock of
		// the revocation backstop — the longest a revoked key whose
		// notification was lost keeps its running requests. A security clock
		// like the dispatch.* reaper clocks below, not a stream cadence: a
		// typo'd value silently defaulting to 30 s would hide the bound the
		// operator meant to set, so it aborts loudly.
		"gateway.inflight_sweep_interval": true,
		// W13 (design/03 §3.4/§4.4) webhook inbound per-project rate ceiling — an
		// int cap like events.max_connections; a typo'd cap silently defaulting
		// would hide the intended Denial-of-Sync protection, so it aborts loudly.
		// webhook.retention is a Duration (Hours), non-strict (a janitor horizon is
		// not a security ceiling).
		"webhook.rate_limit": true,
		// Vorhaben E MW1 (design/01 §3.1 + design/03 §3.1): dispatcher
		// capacity caps and reaper clocks are fairness/security ceilings on
		// the process-shared inference targets — a typo'd value silently
		// falling back to the default would hide the intended ceiling (same
		// rationale as webchat.concurrent_turns). dispatch.enabled is the
		// deliberate exception: the exact-match bool parser cannot malform,
		// so a strict tag would be an unreachable classification here.
		"dispatch.background_queue_max":            true,
		"dispatch.interactive_queue_per_principal": true,
		"dispatch.interactive_queue_per_tenant":    true,
		"dispatch.interactive_queue_max":           true,
		"dispatch.lease_reap_grace":                true,
		"dispatch.lease_max_age":                   true,
		// MW18: the preempt watchdog fence is a security clock like the reaper
		// clocks above — a typo'd value silently defaulting would move the
		// force-release fence unnoticed, so it aborts loudly.
		"dispatch.preempt_release_timeout": true,
		// MW25: the aging escape is a deliberate, capped weakening of the
		// herald term (design/04 §4.6) — a typo'd value silently defaulting
		// to 0 would hide an intended activation, a malformed one must never
		// guess a weakening window, so it aborts loudly.
		"dispatch.background_aging_after": true,
		// A03-W3 (design/03 §3.3, A-E2 no. 2): the external cap ladder and the
		// external lease ceiling are ceilings and a reaper clock like their
		// interactive siblings above — a typo'd value silently defaulting
		// would hide the intended bound on the shared GPU. dispatch.
		// external_order is NOT here: a string enum cannot malform at parse
		// time, V42 refuses an unknown name instead.
		"dispatch.external_queue_per_consumer": true,
		"dispatch.external_queue_per_tenant":   true,
		"dispatch.external_queue_max":          true,
		"dispatch.external_lease_max":          true,
		// A03-W5: the one external wait budget bounds every external wait —
		// a typo'd value silently defaulting to 20 s would hide the intended
		// bound (and 0 is a switch, "external never waits").
		"dispatch.external_max_wait": true,
		// F-W8 (design/04 §3.1): the federation depth limit bounds how many
		// instances one request may pass — a typo'd value silently defaulting
		// to 3 would present as the operator's limit while the guard enforced
		// another, so it aborts loudly.
		"federation.max_depth": true,
		// #381: the guard's search window is a measured trade of recall
		// against buffer reads per check — a typo'd value silently falling
		// back to 800 would present as the operator's window while the guard
		// searched another.
		"guard.ef_search": true,
		// #381: the exact-check limit is the same class — a declared resource
		// limit whose typo silently falling back to the default would move
		// checks between the exact path and the index unseen.
		"guard.exact_max_candidates": true,
		// The two bounds of the LLM verdict pass are its cost per pass and
		// per written block — a typo silently falling back to the default
		// would present as the operator's budget while another one ran.
		"guard.verdict_batch":      true,
		"guard.verdict_candidates": true,
		// B2: the blob write budget is a CEILING like its rate-limit siblings —
		// a typo'd value silently defaulting to 10 would hide the intended cap
		// on the one write surface that costs disk per request.
		"pool.blob_rate_limit_write": true,
		// W02-8: the staged-payload cap bounds a SERVER-HELD buffer, and its 0
		// is a switch ("no blob staging"), not a default. A typo'd value
		// silently falling back to 1 MiB would present as the operator's number
		// while the runtime held a different one — on the key that decides how
		// much unconfirmed payload may sit in context_pending_writes.
		"pool.blob_stage_max_bytes": true,
		// W02-9: the scan cap decides how much of a payload the credentials
		// detector reads, and its 0 is a switch ("scan nothing") too. A typo'd
		// value silently defaulting to 16 MiB would present as a tightened
		// operator limit while the runtime scanned far more — or, read the
		// other way, hide that the net was never narrowed at all.
		"pool.blob_scan_max_bytes": true,
		// #211: the batch cap bounds how long one transaction holds the
		// supersedes lock of its scopes, and its 0 is a switch ("no batches").
		// A typo'd value silently falling back to 100 would present as the
		// operator's number while the runtime admitted another.
		"writes.batch_max_items": true,
		// #569: the two bounds of a block decide which writes are refused, and
		// their 0 is a switch ("no bound"). A typo'd value silently falling
		// back to the default would present as the operator's number while the
		// runtime held another.
		"writes.block_tags_max_bytes":     true,
		"writes.block_metadata_max_bytes": true,
		// #277: the write-log horizon decides which audit rows the janitor
		// deletes, and its 0 is a switch ("keep every row"). A typo'd value
		// silently falling back to 0 would present as a configured horizon
		// while nothing was ever deleted — the llmlog sibling's reason.
		"scheduler.writelog_retention_days": true,
		// H12: the context-window fallback is the ONE key that decides whether a
		// prompt carrying foreign text may be built for a chain member without a
		// declared window. A typo'd value silently defaulting to 0 would flip the
		// pass from "operator declared a floor" to "refuse" (or, read the other
		// way, hide that no floor was ever declared) — it aborts loudly.
		"pool.external_num_ctx_fallback": true,
		// E10-W2: the discovery TTL decides whether AUTO windows exist at all
		// (0 = off → back to the H12 refusal path). A typo'd value silently
		// defaulting to 3600 would present as "discovery running" while the
		// operator meant to turn it off — it aborts loudly.
		"pool.openrouter_window_ttl": true,
		// W-D: the two SIZE ceilings of the root map. budget_bytes bounds a
		// PERSISTED artefact against the 50 KB public write cap, super_max_nodes
		// bounds the γ-search of the meta level — a typo'd value silently
		// defaulting would widen a ceiling nobody asked to widen, on an object
		// that then travels through backups and exports.
		"root_map.budget_bytes":    true,
		"root_map.super_max_nodes": true,
		// W6 (Cluster-Topic-Map): the three label-pipeline integer bounds are
		// declared RESOURCE ceilings — the per-tick LLM-call cap, the corpus
		// complexity threshold that decides whether any labelling happens at
		// all, and the prompt token budget. A typo'd value silently falling
		// back to its default would hide exactly the limit the operator meant
		// to set, on the one arm of this axis that spends inference.
		// graph_overview.label_enabled / label_credentials_fallback_only stay
		// non-strict for the documented bool reason (dispatch.enabled).
		"graph_overview.label_batch":             true,
		"graph_overview.label_min_topics":        true,
		"graph_overview.label_prompt_max_titles": true,
	}
	got := map[string]bool{}
	for _, e := range registry() {
		if e.Strict {
			got[e.Key] = true
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("strict set drifted:\ngot  %v\nwant %v", got, want)
	}
}

// TestRegistrySecretSet pins the masking classes: machine-generated keys are
// "fp" (fingerprint-eligible in the boot dump), the human-chosen db password
// is "presence" (never fingerprinted — offline dictionary oracle).
//
// The fp class is EMPTY since β8. Its six carriers were the provider api_keys of
// the backend tuples, and chat.api_key was the last; a provider credential is a
// context_backends.api_key_ref now, resolved at the pool. The class itself stays
// valid registry vocabulary and is deliberately still asserted here — this map
// is what refuses a new key sliding into either class, or the db password
// sliding out of "presence" into the fingerprintable one. What the empty class
// costs in coverage is paid on the injected-registry vehicle
// (synthreg_test.go): the resolver strecke and the fingerprint masking run
// there on a synthetic fp key over the production code path.
func TestRegistrySecretSet(t *testing.T) {
	want := map[string]string{
		"server.db_password": "presence",
	}
	got := map[string]string{}
	for _, e := range registry() {
		if e.Secret != "" {
			got[e.Key] = e.Secret
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("secret set drifted:\ngot  %v\nwant %v", got, want)
	}
}

// TestRegistrySupersededSet died with its subject in β9 (E11). It pinned the
// `superseded` lifetime marker group by group as the cut train emptied it
// (rerank β3, chat_fallback β4, dream_embed β5, dream β6, embed β7, chat β8),
// ending as the single statement "no registry key carries the marker". The
// entry field, the KeyInfo field, the PUT 409, the CLI hint and the FE legacy
// card are gone with this wave, so nothing is left to pin — and the marker can
// no longer be the thing that keeps a retired NAME out of the registry. That
// job was never really its own: it belongs to retired_test.go's collision pin,
// which reads the registry directly.
//
// TestRegistryEnvNamespace pins the env-var naming: every env-sourced key
// maps to a CTX_*/CONTEXT_*/LISTEN_ADDR var and the mapping is unique
// (buildRegistry rejects duplicates; this guards the convention).
func TestRegistryEnvNamespace(t *testing.T) {
	// Settings-only keys (env:"-"): born in F2's context_settings, never
	// migrated from env vars. scheduler.home_scope (F1) + the F3-P3 trust-
	// gating policy surface.
	//
	// gaming.active / gaming.disabled_backends left this list in β9 (α15
	// finding): the F3-P6 toggle keys were unregistered in U01-W5, so the loop
	// below — which walks registry() — could not reach them any more. An
	// allowlist entry for a key that is not in the registry pins nothing and
	// reads as if the key were still live. That they stay OUT of the registry
	// is retired_test.go's TestGamingKeysStayOutOfTheRetiredList.
	settingsOnly := map[string]bool{
		"scheduler.home_scope":                  true,
		"pool.default_query_sensitivity":        true,
		"pool.default_block_sensitivity":        true,
		"pool.scope_sensitivity_floor":          true,
		"pool.llm_audit_min_sensitivity":        true, // D4 §4.5-c: G41 audit verdict floor, born in settings like its pool siblings
		"pool.blob_rate_limit_write":            true, // B2: blob write budget, born in settings like its pool siblings
		"pool.blob_stage_max_bytes":             true, // W02-8: staged blob payload cap, born in settings like its pool siblings
		"pool.blob_scan_max_bytes":              true, // W02-9: blob payload scan cap, born in settings like its pool siblings
		"pool.external_num_ctx_fallback":        true, // H12: prompt-budget window floor, born in settings like its pool siblings
		"pool.openrouter_window_ttl":            true, // E10-W2: AUTO-window discovery TTL, born in settings like its pool siblings
		"tenant.allow_shared_secrets":           true, // MT3-W5: operator-set per-tenant opt-in flag (global-only)
		"tenant.allow_cross_tenant_block_grant": true, // MT T43 (07-W6): operator-set per-tenant cross-tenant block-grant opt-in (global-only)
		"federation.max_depth":                  true, // F-W8: federation topology is settings-only (design/04 §3.1), like every federation.* key
		"federation.require_peer_hop":           true, // F-W12: the pathless-peer switch, settings-only like every federation.* key (design/04 §3.1)
		"federation.busy_failover":              true, // F-W10: where a request goes after a busy peer, settings-only like every federation.* key (design/04 §3.1)
		"tenant.devmode":                        true, // C6-C: developer-transparency umbrella; settings-only ON PURPOSE — an env would let the privacy default fall without an audit row
		"mcp.instructions_enabled":              true, // #315: settings-only like its text — one surface for what every connecting agent is told
		"mcp.instructions":                      true, // #315: settings-only ON PURPOSE — only the settings PUT records the shipped wording a custom text was based on, and the audit row
		"embed_backfill.sync_disabled":          true, // #221: a per-tenant switch; the global value is a settings row like the tenants' own
		// #677: the call archive is settings-only ON PURPOSE — an env would
		// switch recording on or widen it without an audit row.
		"archive.record":          true,
		"archive.tenants":         true,
		"archive.opt_out":         true,
		"archive.pipelines":       true,
		"archive.retention_days":  true,
		"archive.max_bytes":       true,
		"archive.pipeline_share":  true,
		"archive.rows_per_minute": true,
		"archive.max_sensitivity": true,
		"archive.headers":         true, // #697: which headers a row keeps — settings-only like every archive.* key
		// Packs: settings-only on purpose, like the trust levels of pool.* —
		// raising what an export admits leaves an audit row.
		"pack.export_ceiling": true,
	}
	seen := map[string]string{}
	for _, e := range registry() {
		if e.EnvVar == "-" {
			if !settingsOnly[e.Key] {
				t.Errorf("unexpected env-less field %s (settings-only keys are pinned here)", e.Key)
			}
			continue
		}
		if !strings.HasPrefix(e.EnvVar, "CTX_") && !strings.HasPrefix(e.EnvVar, "CONTEXT_") &&
			e.EnvVar != "LISTEN_ADDR" {
			t.Errorf("%s: env var %q outside the CTX_/CONTEXT_ namespace", e.Key, e.EnvVar)
		}
		if prev, dup := seen[e.EnvVar]; dup {
			t.Errorf("env var %s mapped twice: %s and %s", e.EnvVar, prev, e.Key)
		}
		seen[e.EnvVar] = e.Key
	}
	if len(EnvVars()) != len(seen) {
		t.Errorf("EnvVars() returned %d vars, registry has %d", len(EnvVars()), len(seen))
	}
}

// TestRegistryTenancySet pins the tenant-overridable allowlist (MT3-W2): EXACTLY
// these keys may a tenant override on top of _global; every other registry key
// is global-only. This is the security contract — a key silently joining the
// tenant-writable surface (or one of the five NAMED global-only keys silently
// leaving it) fails here first. Classification rationale lives in config.go's
// tag-doc block; §3.3 lists a representative subset, this is the normative set.
func TestRegistryTenancySet(t *testing.T) {
	overridable := map[string]bool{
		// The six provider api_key secret_refs were the archetype of this class
		// (TENANT-DECISION: per-tenant credentials) and all six have left it:
		// rerank.api_key with the β3 tuple cut, chat_fallback.api_key with β4,
		// dream_embed.api_key with β5, dream.api_key with β6, embed.api_key with
		// β7 and chat.api_key with β8. A tenant still brings its own provider
		// credential — through the pool row's api_key_ref, resolved at the
		// tenant's own scope (settings.BuildFromRowsScoped), not through a
		// config key. Nothing about the class changed, only its membership.
		//
		// the re-dream back-off curve (atomic per-tenant unit)
		"dream.backoff_mode": true, "dream.backoff_factor": true, "dream.backoff_grace": true,
		"dream.backoff_cap": true, "dream.backoff_min": true, "dream.backoff_inert_offset": true,
		// rerank query-time tuning — since β3 the whole surviving group (the
		// topology half went with the tuple cut)
		"rerank.enabled": true, "rerank.max_docs": true, "rerank.blend_weight": true,
		// #223: the deadline of the tenant's OWN cross-encoder call; it can only
		// shorten the time a call holds the shared sidecar (capped at rerank.Timeout).
		"rerank.timeout": true,
		// the label threshold of the tenant's OWN reranked answers (like the
		// query.* thresholds: it decides only how its answers are labelled and cut)
		"rerank.confident_threshold": true, "rerank.confident_model": true,
		// graph query-time expansion tuning (all knobs)
		"graph.enabled": true, "graph.directed": true, "graph.hop_depth": true,
		"graph.seed_count": true, "graph.seed_score_floor": true, "graph.per_seed_cap": true,
		"graph.max_injected": true, "graph.min_confidence": true, "graph.min_confidence_recurrent": true,
		"graph.boost_weight": true, "graph.hub_damping": true, "graph.weight_topical": true,
		"graph.weight_factual": true, "graph.weight_causal": true, "graph.weight_recurrent": true,
		"graph.new_placement_frac": true,
		// C0: cluster-consumption RANKING knobs — same class as the graph.*
		// expansion knobs above (query-time augmentation of the tenant's OWN
		// queries). The cluster.* WIRE and OPS knobs (ego_annotate*, facet/
		// route_enabled, max_staleness, centroid_build/timeout/batch/work_mem/
		// ann_threshold/ef_search) are deliberately ABSENT: a per-tenant
		// response shape is a shape no client can rely on, and the centroid
		// build is one process-wide job over a SHARED artefact.
		"cluster.enabled": true, "cluster.seed_count": true, "cluster.top_clusters": true,
		"cluster.min_share": true, "cluster.boost_weight": true, "cluster.size_damping": true,
		"cluster.centroid_enabled": true, "cluster.centroid_weight": true,
		"cluster.centroid_top_k": true, "cluster.inject_max": true,
		// query-path tuning
		"query.score_threshold": true, "query.confident_threshold": true, "query.prompt_version": true,
		"query.timezone": true, "query.rate_limit_write": true, "query.rate_limit_read": true,
		// E-M6: same class as the two thresholds above — the semantic floor
		// decides whether a tenant's OWN query is worth a synthesis call, and
		// the separating value is a property of that tenant's corpus.
		"query.semantic_floor": true,
		// #226: the consequence of the two thresholds above — how many of the
		// tenant's OWN sources a low_confidence answer is synthesized from.
		"query.low_confidence_max_sources": true,
		// #208: the per-source window of the tenant's OWN synthesis prompts,
		// bounded by the same worst case every tenant reaches with limit = 20.
		"query.max_source_runes": true,
		// #210: whether the tenant's OWN questions are translated before
		// retrieval — the right answer is a property of that tenant's corpus.
		"query.translate": true,
		// #342: same class as the query thresholds — it decides which rows the
		// tenant's OWN full-text searches answer, not their shape, and the
		// clients that still need the old answer are per installation.
		"search.leave_out_never_ranked": true,
		// Packs: the default ceiling of exports of the tenant's OWN scopes; an
		// admin of the tenant can name any level for one export anyway.
		"pack.export_ceiling": true,
		// per-tenant scope resolution (consumer MUST intersect with entitlements — T38)
		"scheduler.read_scopes": true, "scheduler.home_scope": true,
		// per-tenant trust policy
		"pool.default_query_sensitivity": true, "pool.default_block_sensitivity": true,
		"pool.scope_sensitivity_floor": true,
		// D4 §4.5-c G41 audit verdict floor — same class as the scope floor
		// above: it can only make the OWN tenant stricter (MaxSensitivity is
		// monotone), and the audit reads it from the per-tenant snapshot.
		"pool.llm_audit_min_sensitivity": true,
		// B2 per-tenant blob write budget — same class as the block budget it
		// falls back to (query.rate_limit_write, above)
		"pool.blob_rate_limit_write": true,
		// W02-8 per-tenant staged-blob cap — same class as the blob budget
		// above: it bounds only the OWN tenant's server-held stage payloads,
		// and a tenant that stages larger evidence pays for it in its own rows
		"pool.blob_stage_max_bytes": true,
		// W02-9 per-tenant blob scan cap — same class again: it decides how
		// deeply the tenant's OWN payloads are read, and a tenant storing
		// larger evidence pays the scan cost in its own writes
		"pool.blob_scan_max_bytes": true,
		// H12 per-tenant prompt-budget window floor — it only ever bounds the
		// tenant's OWN prompts, so a tenant on a stricter provider tier may
		// declare its own
		"pool.external_num_ctx_fallback": true,
		// E10-W2 per-tenant AUTO-window discovery TTL — it only changes how
		// often the tenant's OWN requests re-read a public metadata route
		"pool.openrouter_window_ttl": true,
		// per-tenant SSE cap
		"events.max_connections": true,
		// W11 per-project sync rate (max_concurrent is a PROCESS-global semaphore →
		// global-only, so it is deliberately absent here)
		"project.sync.rate_limit": true,
		// W9 per-tenant SSE domain-event connection cap (flush/ping cadences +
		// coalesce_threshold are process-global → deliberately absent here)
		"project.events.max_connections": true,
		// W13 per-project webhook inbound rate (retention is a process-global
		// janitor horizon → global-only, deliberately absent here)
		"webhook.rate_limit": true,
		// per-tenant web-chat surface
		"webchat.enabled": true, "webchat.max_iterations": true, "webchat.max_tokens": true,
		"webchat.completion_budget": true, "webchat.tool_result_max_chars": true,
		"webchat.history_budget_chars": true, "webchat.llm_timeout": true,
		"webchat.concurrent_turns": true, "webchat.session_retention": true,
		// C6-C developer-transparency umbrella. It is the ONLY tenant.* key in
		// this list, and deliberately so: its two allow_* siblings GRANT reach
		// outside the tenant (a shared secret, a foreign reader) and must stay
		// operator-set, while devmode only decides how much of its OWN machinery
		// a tenant sees. The llmlog read gate is api_key_id-based and this key
		// appears nowhere in it, so switching it on cannot widen the tenant
		// boundary by a single row.
		"tenant.devmode": true,
		// The off switch of the query path's own embed backfill step (#221):
		// switching it off only lowers what a tenant's queries take from the
		// shared embed pool. Its siblings sync_cap and sync_budget stay
		// global-only, since their 0 is unbounded.
		"embed_backfill.sync_disabled": true,
		// The call archive's opt-out (#677): a tenant can only switch its own
		// recording OFF (guard toward-off); what is recorded at all, for
		// which tenants, is global-only (archive.record, archive.tenants).
		"archive.opt_out": true,
	}
	for _, e := range registry() {
		gotOverridable := e.Tenancy == TenancyOverridable
		if gotOverridable != overridable[e.Key] {
			t.Errorf("%s: tenancy %q (overridable=%v), want overridable=%v",
				e.Key, e.Tenancy, gotOverridable, overridable[e.Key])
		}
		if !gotOverridable && e.Tenancy != TenancyGlobalOnly {
			t.Errorf("%s: non-overridable key must be %q, got %q", e.Key, TenancyGlobalOnly, e.Tenancy)
		}
	}
	if got := len(overridable); got != 77 {
		t.Errorf("tenant-overridable allowlist has %d keys, expected 77 (change it with intent)", got)
	}
	// The NAMED global-only keys (design 03 §3.3) — the R-SCALE6 invariant: a
	// tenant override here would flush the process-wide embed cache / flip the
	// server GPU switch. Four of the five were the embed-cache-coupled pairs:
	// dream_embed.host/protocol left the registry in β5, embed.host/protocol in
	// β7. An unregistered name says nothing about this invariant any more —
	// IsGlobalOnly answers true for every unknown key, so keeping them would
	// have turned real assertions into extra copies of the fail-closed case
	// below. Their absence is retired_test.go's ratchet. gaming.active is the
	// one NAMED global-only key that survives the cut train, and it carries the
	// positive half of the statement alone from here on.
	for _, k := range []string{"gaming.active", "nonexistent.key"} {
		if !IsGlobalOnly(k) {
			t.Errorf("%s must be global-only", k)
		}
	}
	// W03-3 (Evokoa-Clean-Room design/03 §4.4/§4.5): contract.mode joins the
	// N12-class kill-switch keys — a tenant override would let a
	// non-server-admin actor silence the process-wide schema-integrity
	// check. contract.recheck_interval has no such threat model on its own
	// (it is a cadence, not a switch) but the check itself is process-wide
	// (one shared schema, no per-tenant dimension), so both stay
	// global-only. Named here explicitly (not just covered by the
	// fail-closed default) per the wave brief: a deliberate, visible
	// registry extension, not a silent gate-loosening.
	for _, k := range []string{"contract.mode", "contract.recheck_interval"} {
		if !IsGlobalOnly(k) {
			t.Errorf("%s must be global-only", k)
		}
	}
}

// TestBuildRegistryRejectsMalformedStructs proves a broken tag is a
// programmer error caught at first use, not a silently skipped field.
func TestBuildRegistryRejectsMalformedStructs(t *testing.T) {
	type untaggedLeaf struct {
		X string
	}
	type missingDefault struct {
		X string `key:"a.x" env:"A_X" mut:"hot"`
	}
	type badMut struct {
		X string `key:"a.x" env:"A_X" default:"" mut:"warm"`
	}
	type missingTenancy struct {
		// every mandatory tag present EXCEPT tenancy — proves the tenancy
		// classification is enforced at boot, so no key escapes it (MT3-W2).
		X string `key:"a.x" env:"A_X" default:"" mut:"hot"`
	}
	type badTenancy struct {
		X string `key:"a.x" env:"A_X" default:"" mut:"hot" tenancy:"sometimes"`
	}
	type badDefault struct {
		X int `key:"a.x" env:"A_X" default:"abc" mut:"hot" tenancy:"global-only"`
	}
	type dupKey struct {
		X string `key:"a.x" env:"A_X" default:"" mut:"hot" tenancy:"global-only"`
		Y string `key:"a.x" env:"A_Y" default:"" mut:"hot" tenancy:"global-only"`
	}
	type dupEnv struct {
		X string `key:"a.x" env:"A_X" default:"" mut:"hot" tenancy:"global-only"`
		Y string `key:"a.y" env:"A_X" default:"" mut:"hot" tenancy:"global-only"`
	}
	type unsupportedType struct {
		X map[string]string `key:"a.x" env:"A_X" default:"" mut:"hot" tenancy:"global-only"`
	}
	for name, rt := range map[string]reflect.Type{
		"untagged leaf":    reflect.TypeOf(untaggedLeaf{}),
		"missing default":  reflect.TypeOf(missingDefault{}),
		"bad mut":          reflect.TypeOf(badMut{}),
		"missing tenancy":  reflect.TypeOf(missingTenancy{}),
		"bad tenancy":      reflect.TypeOf(badTenancy{}),
		"bad default":      reflect.TypeOf(badDefault{}),
		"duplicate key":    reflect.TypeOf(dupKey{}),
		"duplicate env":    reflect.TypeOf(dupEnv{}),
		"unsupported type": reflect.TypeOf(unsupportedType{}),
	} {
		if _, err := buildRegistry(rt); err == nil {
			t.Errorf("%s: buildRegistry must reject, got nil error", name)
		}
	}
}

// TestLLMCallCoalesceThresholdMirrorsProjectHub pins the S0 telemetry-coalescing
// knob to the SAME registry contract its ProjectHub sibling carries: ONE
// coalescing doctrine, two SSE hubs. A drift here would let /api/events and
// /api/project/events degrade their bursts by different rules.
func TestLLMCallCoalesceThresholdMirrorsProjectHub(t *testing.T) {
	sibling, ok := KeyByName("project.events.coalesce_threshold")
	if !ok {
		t.Fatal("project.events.coalesce_threshold missing — the coalescing doctrine has no reference")
	}
	got, ok := KeyByName("events.llmcall_coalesce_threshold")
	if !ok {
		t.Fatal("events.llmcall_coalesce_threshold is not registered")
	}
	if got.Type != sibling.Type || got.Mutability != sibling.Mutability || got.Tenancy != sibling.Tenancy {
		t.Errorf("contract drift: got type=%s mut=%s tenancy=%s, want %s/%s/%s (like %s)",
			got.Type, got.Mutability, got.Tenancy,
			sibling.Type, sibling.Mutability, sibling.Tenancy, sibling.Key)
	}
	if fmt.Sprint(got.Default) != "20" {
		t.Errorf("default = %v, want 20", got.Default)
	}
	if got.EnvVar != "CTX_EVENTS_LLMCALL_COALESCE_THRESHOLD" {
		t.Errorf("env var = %q, want CTX_EVENTS_LLMCALL_COALESCE_THRESHOLD", got.EnvVar)
	}
}

package events

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/embedmigration"
	"github.com/GottZ/ctx/internal/llmlog"
)

// A re-embed cutover moves the model behind the embed roles, and the model
// API serves those roles to other callers: an alias of kind embedding names a
// role, its chain resolves the model through the same model_map rows the
// confirm flips. A consumer that stores the vectors it gets — another ctx
// embedding through this gateway is one — receives vectors of the new space
// under the same alias name after the confirm: the same dimension, no error,
// its corpus mixed without a sign (the body's `model` field names the alias;
// only the Ctx-Model header of a non-streamed answer names the model, and a
// client that does not compare it sees nothing). The confirm therefore names those aliases with their
// consumers and refuses while one was called in the last 30 days, unless the
// operator confirms that the consumers know.

// gatewayAliasWindowDays is how far back a consumer's calls count as use of
// an alias: the usage rollup's window the status surfaces read as well.
const gatewayAliasWindowDays = 30

// GatewayEmbedAlias is one embedding alias whose role a cutover moves, with
// the consumers that called it through the model API within the window —
// label and count only, never a request.
type GatewayEmbedAlias struct {
	Scope     string                 `json:"scope"`
	Alias     string                 `json:"alias"`
	Role      string                 `json:"role"`
	Enabled   bool                   `json:"enabled"`
	Calls30d  int64                  `json:"calls_30d"`
	// LastCallAt is the start of the latest hour in which a consumer called
	// the alias (the usage rollup counts by hour), nil without a call in
	// the window: a consumer moved to the pinned name shows here when its
	// calls of the alias stopped.
	LastCallAt *time.Time              `json:"last_call_at"`
	Consumers  []GatewayEmbedConsumer `json:"consumers"`
}

// GatewayEmbedConsumer is one consumer's calls of an alias within the window.
type GatewayEmbedConsumer struct {
	Label    string `json:"label"`
	Calls30d int64  `json:"calls_30d"`
	// LastCallAt is the start of the consumer's latest hour with a call of
	// the alias.
	LastCallAt time.Time `json:"last_call_at"`
}

// Active reports whether the alias is enabled and was called within the
// window — a consumer that will meet the new space under the old name.
func (a GatewayEmbedAlias) Active() bool { return a.Enabled && a.Calls30d > 0 }

// gatewayEmbedAliasesSQL reads every embedding alias of a moved role and, per
// alias, the calls of each consumer in the window from the hourly usage
// rollup (159). The rollup records the alias by name, without its scope; a
// consumer's calls of a name count for the alias the name resolves to for
// that consumer, as the gateway resolves it (modelalias.Present, oai
// aliasScope): its tenant scope's alias of the name when one is present —
// enabled or not — else the _global one; a ctx peer and a consumer without a
// tenant scope see the _global one only (review of #644: by name alone, a
// _global alias showed a tenant alias's consumers). The consumer's scope is
// read as it is now, which is the alias its calls go to from now on. A
// deleted consumer's calls count for every alias of the name. The rollup
// keeps the first 100 characters of the name (an alias name has up to 128),
// so the alias is matched as the rollup holds it — aliases that share their
// first 100 characters share their counts (review of #644). Both tables are
// small beside the corpus (aliases, consumers × hours).
const gatewayEmbedAliasesSQL = `
SELECT a.scope, a.name, a.role, a.enabled, c.label, u.calls, u.last_call
  FROM context_model_aliases a
  LEFT JOIN LATERAL (
       SELECT h.consumer_id, sum(h.calls)::bigint AS calls, max(h.bucket_start) AS last_call
         FROM context_llm_usage_hourly h
         LEFT JOIN context_model_consumers mc ON mc.id = h.consumer_id
        WHERE h.model_alias = left(a.name, 100) AND h.pipeline = $2 AND h.consumer_id IS NOT NULL
          AND h.bucket_start > now() - make_interval(days => $3)
          AND (mc.id IS NULL OR CASE
               WHEN a.scope = '_global' THEN mc.kind = 'ctx-peer' OR mc.tenant_scope IS NULL
                    OR NOT EXISTS (SELECT 1 FROM context_model_aliases t WHERE t.scope = mc.tenant_scope AND t.name = a.name)
               ELSE mc.kind <> 'ctx-peer' AND mc.tenant_scope = a.scope END)
        GROUP BY h.consumer_id) u ON true
  LEFT JOIN context_model_consumers c ON c.id = u.consumer_id
 WHERE a.kind = 'embedding' AND a.role = ANY($1)
 ORDER BY a.scope, a.name, u.calls DESC NULLS LAST, c.label`

// GatewayEmbedAliases lists the embedding aliases a cutover moves (their role
// is embed or dream-embed) with their consumers' calls in the last 30 days.
func GatewayEmbedAliases(ctx context.Context, q embedmigration.Querier) ([]GatewayEmbedAlias, error) {
	rows, err := q.Query(ctx, gatewayEmbedAliasesSQL, cutoverEmbedRoles, llmlog.PipelineGatewayEmbeddings, gatewayAliasWindowDays)
	if err != nil {
		return nil, fmt.Errorf("embed-cutover: gateway alias scan: %w", err)
	}
	defer rows.Close()
	out := []GatewayEmbedAlias{}
	for rows.Next() {
		var scope, name, role string
		var enabled bool
		var label *string
		var calls *int64
		var last *time.Time
		if err := rows.Scan(&scope, &name, &role, &enabled, &label, &calls, &last); err != nil {
			return nil, fmt.Errorf("embed-cutover: gateway alias row: %w", err)
		}
		if n := len(out); n == 0 || out[n-1].Scope != scope || out[n-1].Alias != name {
			out = append(out, GatewayEmbedAlias{Scope: scope, Alias: name, Role: role, Enabled: enabled, Consumers: []GatewayEmbedConsumer{}})
		}
		if calls == nil {
			continue
		}
		l := "(deleted consumer)"
		if label != nil {
			l = *label
		}
		a := &out[len(out)-1]
		c := GatewayEmbedConsumer{Label: l, Calls30d: *calls}
		if last != nil {
			c.LastCallAt = last.UTC()
			if a.LastCallAt == nil || c.LastCallAt.After(*a.LastCallAt) {
				t := c.LastCallAt
				a.LastCallAt = &t
			}
		}
		a.Consumers = append(a.Consumers, c)
		a.Calls30d += *calls
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("embed-cutover: gateway alias iterate: %w", err)
	}
	return out, nil
}

// describeActiveGatewayAliases renders the active aliases for a refusal:
// "embed (_global, role embed): damien 5505, last 2026-12-16T13:00Z".
func describeActiveGatewayAliases(aliases []GatewayEmbedAlias) string {
	var parts []string
	for _, a := range aliases {
		if !a.Active() {
			continue
		}
		var cs []string
		for _, c := range a.Consumers {
			cs = append(cs, fmt.Sprintf("%s %d, last %s", c.Label, c.Calls30d, c.LastCallAt.Format("2006-01-02T15:04Z")))
		}
		parts = append(parts, fmt.Sprintf("%s (%s, role %s): %s", a.Alias, a.Scope, a.Role, strings.Join(cs, ", ")))
	}
	return strings.Join(parts, "; ")
}

// gatewayAliasesUnchanged reads the gateway aliases again inside the swap
// transaction, under its lock on context_backends, like the tenant rows
// (tenantEmbedRowsUnchanged; review of #644): a consumer that called an
// alias between the confirm's first read and the swap is seen. Without the
// operator's statement an active alias refuses (ErrConfirmGatewayConsumers);
// with it the consumers of the active aliases must be the ones the first
// read named — the statement covered those, not a consumer that came since
// (ErrConfirmTargetsChanged, confirm again and see the new list). It returns
// what it read, which the result reports.
//
// What a read cannot see stays open, and the operator surface says so
// (docs/operations.md): a consumer's first call after this read and before
// the instances reloaded their pools after the commit, and a call whose
// request-log row is not written yet (the log is written asynchronously, and
// a full queue drops rows) — the read counts the usage rollup, not the
// gateway's admissions.
func gatewayAliasesUnchanged(ctx context.Context, tx embedmigration.Querier, named []GatewayEmbedAlias, confirmed bool) ([]GatewayEmbedAlias, error) {
	again, err := GatewayEmbedAliases(ctx, tx)
	if err != nil {
		return nil, err
	}
	if !confirmed {
		if active := describeActiveGatewayAliases(again); active != "" {
			return nil, fmt.Errorf("%w: %s", ErrConfirmGatewayConsumers, active)
		}
		return again, nil
	}
	if was, now := activeGatewayConsumers(named), activeGatewayConsumers(again); !slices.Equal(was, now) {
		return nil, fmt.Errorf("%w (gateway consumers: confirmed %s, now %s)", ErrConfirmTargetsChanged, orNone(was), orNone(now))
	}
	return again, nil
}

// activeGatewayConsumers names each consumer of an active alias, as
// "alias (scope, role): label", sorted — what the operator's statement
// covers (counts move with every call and are left out).
func activeGatewayConsumers(aliases []GatewayEmbedAlias) []string {
	var out []string
	for _, a := range aliases {
		if !a.Active() {
			continue
		}
		for _, c := range a.Consumers {
			out = append(out, fmt.Sprintf("%s (%s, role %s): %s", a.Alias, a.Scope, a.Role, c.Label))
		}
	}
	sort.Strings(out)
	return out
}

// ErrConfirmGatewayConsumers: an enabled embedding alias of the model API
// points at a role the cutover moves and was called in the last 30 days.
var ErrConfirmGatewayConsumers = errors.New("embed-cutover: confirm: embedding aliases of the model API point at a role this cutover moves and were called in the last 30 days — " +
	"their consumers would get vectors of the new space under the same alias name, without an error. Offer the old model under its real name " +
	"(a pin/<role> entry, e.g. pin/embed, docs/operations.md \"Pinned model names\"), move the consumers that store vectors to that name, " +
	"and confirm with confirm_gateway_consumers once their calls of the alias have stopped (last call per consumer below) or they accept the switch " +
	"(per consumer: calls in 30 days, start of the hour of the last call)")

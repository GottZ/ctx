// The equivalence proof of a backend row, read as a statement about two model
// names: which labels beside from_model's own are vectors of its space.
package embedmigration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/embed"
)

// ProvenEquivalentTo reports whether b carries the equivalence probe's proof
// that its model m embeds like serving — under the prefixes both models have
// now (digests: model → PrefixDigest of its register row, read in the caller's
// transaction). The proof names the digest of each side's effective prefixes
// at the probe (ref_prefixes, prefixes); a proof without them was made before
// migration 200, when every model embedded under ctx's built-in pair, and
// counts as made under it (PR #638 review: a model registered with other
// prefixes after the probe was never compared under them).
func ProvenEquivalentTo(b *backends.Backend, m, serving string, digests map[string]string) bool {
	if ok, _ := b.Metadata["embed_equivalence_verified"].(bool); !ok {
		return false
	}
	proof, _ := b.Metadata["embed_equivalence_proof"].(map[string]any)
	ref, _ := proof["ref_model"].(string)
	model, _ := proof["model"].(string)
	if ref != serving || model != m {
		return false
	}
	builtin := PrefixDigest(backends.EmbedProfile{})
	refDigest, ok := proof["ref_prefixes"].(string)
	if !ok {
		refDigest = builtin
	}
	modelDigest, ok := proof["prefixes"].(string)
	if !ok {
		modelDigest = builtin
	}
	return refDigest == digests[serving] && modelDigest == digests[m]
}

// PrefixDigest identifies the prefixes a register row makes a model embed
// under: sha256 over the effective query and document prefix (NULL = the
// built-in one), which an equivalence proof records for both of its sides.
func PrefixDigest(prof backends.EmbedProfile) string {
	sum := sha256.Sum256([]byte(embed.PrefixQuery.For(prof) + "\x00" + embed.PrefixDocument.For(prof)))
	return hex.EncodeToString(sum[:])
}

// RegisterPrefixDigests reads the register rows of models in the caller's
// transaction: model → PrefixDigest, the built-in pair's for a model without
// a row.
func RegisterPrefixDigests(ctx context.Context, q Querier, models []string) (map[string]string, error) {
	out := make(map[string]string, len(models))
	for _, m := range models {
		out[m] = PrefixDigest(backends.EmbedProfile{})
	}
	rows, err := q.Query(ctx, `SELECT model_key, query_prefix, document_prefix FROM context_embed_models WHERE model_key = ANY($1)`, models)
	if err != nil {
		return nil, fmt.Errorf("embed space: register prefixes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var prof backends.EmbedProfile
		if err := rows.Scan(&key, &prof.QueryPrefix, &prof.DocumentPrefix); err != nil {
			return nil, fmt.Errorf("embed space: register prefixes: %w", err)
		}
		out[key] = PrefixDigest(prof)
	}
	return out, rows.Err()
}

// embedRow is one backend row as a witness of what its vectors are labelled
// with: the model of each embed role, and the model its equivalence proof
// measured.
type embedRow struct {
	backends.Backend
	modelMap []byte // unread: only the reader of a role's model needs it to read
	measured string // the proof's model, "" without a verified proof
}

// readEmbedRows reads the rows that carry an embed role or a proof, enabled or
// not: a proof is a statement about two model names, whatever the row does
// today.
func readEmbedRows(ctx context.Context, q Querier) ([]embedRow, error) {
	rows, err := q.Query(ctx, `SELECT name, scope, enabled, roles, model_map, metadata FROM context_backends
		 WHERE roles && $1::text[] OR metadata ? 'embed_equivalence_proof' ORDER BY scope, name`,
		[]string{backends.RoleEmbed, backends.RoleDreamEmbed})
	if err != nil {
		return nil, fmt.Errorf("embedmigration: read the embed rows: %w", err)
	}
	defer rows.Close()
	var out []embedRow
	for rows.Next() {
		var r embedRow
		var meta []byte
		if err := rows.Scan(&r.Name, &r.Scope, &r.Enabled, &r.Roles, &r.modelMap, &meta); err != nil {
			return nil, fmt.Errorf("embedmigration: read the embed rows: %w", err)
		}
		if len(meta) > 0 {
			if err := json.Unmarshal(meta, &r.Metadata); err != nil {
				return nil, fmt.Errorf("embedmigration: metadata of the row %q: %w", r.Name, err)
			}
		}
		if proof, _ := r.Metadata["embed_equivalence_proof"].(map[string]any); proof != nil {
			r.measured, _ = proof["model"].(string)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// provenLabels is, per scope of rows, the labels a proof on one of its rows
// measured to be fromModel under another name (ProvenEquivalentTo, the rule
// the create and every backend write hold such a row to). A _global row's
// proof holds for the vectors of every scope, a tenant's for its own.
func provenLabels(ctx context.Context, q Querier, rows []embedRow, fromModel string) (map[string]map[string]bool, error) {
	models := []string{fromModel}
	for i := range rows {
		if rows[i].measured != "" {
			models = append(models, rows[i].measured)
		}
	}
	digests, err := RegisterPrefixDigests(ctx, q, models)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]bool{}
	for i := range rows {
		r := &rows[i]
		if r.measured == "" || !ProvenEquivalentTo(&r.Backend, r.measured, fromModel, digests) {
			continue
		}
		if out[r.Scope] == nil {
			out[r.Scope] = map[string]bool{}
		}
		out[r.Scope][r.measured] = true
	}
	return out, nil
}

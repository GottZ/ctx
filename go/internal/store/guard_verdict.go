package store

import (
	"context"
	"fmt"

	"github.com/GottZ/ctx/internal/pgxdb"
)

// guardVerdictKeys are the keys of a guard verdict that name or describe the
// block the duplicate guard matched (guard.applyDecision): which block, how
// similar, whether it lies in another scope. The guard matches across the
// scopes of one tenant, so the matched block can lie in a scope the caller
// does not read; every answer that returns a block's metadata drops the three
// keys together then (guardRedactedMetadataSQL on the read paths,
// RedactGuardVerdicts on the write answers). The block's own guard_status
// stays: it is the state of the caller's block, not of the match. No reader
// of block metadata needs the two describing keys for a match it cannot read
// — the review UI reads the guard list, which carries similarity in a field
// of its own (GuardList). guard_verdict (the LLM verdict, guard.ApplyVerdict)
// names the same block (its candidate is guard_matched_id, the verdict writes
// both) and says how it relates — same, update, conflict — so it goes with
// them (review H4 of #635).
var guardVerdictKeys = []string{"guard_matched_id", "guard_similarity", "guard_is_cross_scope", "guard_verdict"}

// guardVerdictKeysSQL is guardVerdictKeys as a text[] literal for `metadata - …`.
const guardVerdictKeysSQL = `'{guard_matched_id,guard_similarity,guard_is_cross_scope,guard_verdict}'::text[]`

// guardMatchReadableSQL is the one predicate of the redaction: the block the
// guard_matched_id key of the metadata expression names lies in one of the
// scopes scopesParam (a code-owned text[] expression). A malformed or absent
// value names no block and is not readable (guardMatchedIDSQL). The matched
// block's own state does not matter, as on the guard list: an archived match
// in a readable scope stays named.
func guardMatchReadableSQL(metadata, scopesParam string) string {
	return `EXISTS (SELECT 1 FROM context_blocks mb
			WHERE mb.id = ` + guardMatchedIDSQL(metadata) + `
			  AND mb.scope = ANY(` + scopesParam + `::text[]))`
}

// RedactGuardVerdicts applies the read paths' guard redaction to blocks a
// write path answers with: a block whose metadata carries guard_matched_id
// loses the verdict keys unless the matched block lies in readScopes — the
// request's read scopes, under a narrowing the named ones. An upsert answers
// with the row as its RETURNING read it, and an overwrite keeps the stored
// verdict (keptGuardKeysSQL), so without this the answer named a block in a
// scope the caller cannot read. One statement for all blocks, with the
// predicate of guardRedactedMetadataSQL. Blocks without the key, and nil
// entries, are left alone.
//
// Fail-closed: when the statement fails, every block that carries the key
// loses the verdict keys, and the error is returned for the log — the write
// itself has committed, so the caller answers it anyway.
func RedactGuardVerdicts(ctx context.Context, q pgxdb.Querier, readScopes []string, blocks ...*Block) error {
	var idx []int
	var matched []*string
	for i, b := range blocks {
		if b == nil || b.Metadata == nil {
			continue
		}
		v, ok := b.Metadata["guard_matched_id"]
		if !ok {
			continue
		}
		idx = append(idx, i)
		if v == nil {
			matched = append(matched, nil)
			continue
		}
		s, isString := v.(string)
		if !isString {
			s = fmt.Sprint(v)
		}
		matched = append(matched, &s)
	}
	if len(idx) == 0 {
		return nil
	}
	readable := make([]bool, len(idx))
	rows, err := q.Query(ctx,
		`SELECT t.n::int, `+guardMatchReadableSQL(`jsonb_build_object('guard_matched_id', t.m)`, "$2")+`
		   FROM unnest($1::text[]) WITH ORDINALITY AS t(m, n)`,
		matched, readScopes)
	if err == nil {
		for rows.Next() {
			var n int
			var ok bool
			if err = rows.Scan(&n, &ok); err != nil {
				break
			}
			if n >= 1 && n <= len(readable) {
				readable[n-1] = ok
			}
		}
		rows.Close()
		if err == nil {
			err = rows.Err()
		}
	}
	if err != nil {
		readable = make([]bool, len(idx)) // fail-closed: nothing counts as readable
	}
	for j, i := range idx {
		if readable[j] {
			continue
		}
		md := make(map[string]any, len(blocks[i].Metadata))
		for k, v := range blocks[i].Metadata {
			md[k] = v
		}
		for _, k := range guardVerdictKeys {
			delete(md, k)
		}
		blocks[i].Metadata = md
	}
	if err != nil {
		return fmt.Errorf("store: redact guard verdicts: %w", err)
	}
	return nil
}

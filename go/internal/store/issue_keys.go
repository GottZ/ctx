// issue_keys.go — the metadata keys of an issue or a comment that ctx alone
// writes: the next number of a scope or a thread is counted from the numbers
// given (nextLocalSeq), and the push decides from the pull's notes what it may
// send (truncated, truncated_fields) and which state the issue has
// (forge_state).
package store

import (
	"maps"
	"slices"
	"strings"
)

const (
	localSeqKey       = "local_seq"
	forgeCommentIDKey = "forge_comment_id"
)

// issueCtxKeys are these keys: the number, and what the pull writes
// (forgeMetadataKeys) but the labels and the assignees, which are local as
// much as the forge's (the push sends them), and the milestone, whose change
// is refused instead (ErrIssueMilestone). On a block of any other type they
// are the caller's as every key.
//
// A client write neither sets, changes nor removes one, as with the guard's
// keys (stripGuardKeys) and for the same callers: they are dropped from what
// it sends, not refused, and the row keeps those it holds (keptIssueKeysSQL),
// so a document read can be sent back, and one that replaces the metadata
// need not carry them.
var issueCtxKeys = append([]string{localSeqKey, forgeCommentIDKey},
	slices.DeleteFunc(slices.Clone(forgeMetadataKeys), func(k string) bool {
		return k == "labels" || k == "assignees" || k == "milestone"
	})...)

var issueCtxKeysSQL = `'{` + strings.Join(issueCtxKeys, ",") + `}'::text[]`

func isIssueDomain(typeName string) bool {
	return typeName == IssueTypeName || typeName == CommentTypeName
}

// stripIssueKeys returns m without issueCtxKeys, m itself when it holds none.
func stripIssueKeys(m map[string]any) map[string]any {
	if !slices.ContainsFunc(issueCtxKeys, func(k string) bool { _, ok := m[k]; return ok }) {
		return m
	}
	out := maps.Clone(m)
	for _, k := range issueCtxKeys {
		delete(out, k)
	}
	return out
}

// keptIssueKeys is keptIssueKeysSQL in Go, for a check ahead of the statement.
func keptIssueKeys(stored *Block, doc map[string]any, typeName string) map[string]any {
	is := isIssueDomain(stored.TypeName)
	if !is && !isIssueDomain(typeName) {
		return doc
	}
	out := maps.Clone(stripIssueKeys(doc))
	for _, k := range issueCtxKeys {
		if !is {
			break
		}
		if v, ok := stored.Metadata[k]; ok {
			out[k] = v
		}
	}
	return out
}

// keptIssueKeysSQL is what a client write stores for the metadata document doc
// over a row of context_blocks: doc, with issueCtxKeys as the row holds them
// when it is an issue or a comment. typeName is the type the write gives the
// row, "" for none: one that becomes a comment brings no such key along, its
// caller wrote it. doc is code-owned SQL text over the row. For a row of any
// other type both operators hand doc on as it is.
func keptIssueKeysSQL(doc, typeName string) string {
	const issueRow = `context_blocks.type_name IN ('` + IssueTypeName + `', '` + CommentTypeName + `')`
	drop := `CASE WHEN ` + issueRow + ` THEN ` + issueCtxKeysSQL + ` ELSE '{}' END`
	if isIssueDomain(typeName) {
		drop = issueCtxKeysSQL
	}
	return `((` + doc + `) - ` + drop + ` || CASE WHEN ` + issueRow + ` AND jsonb_typeof(context_blocks.metadata) = 'object'
		THEN COALESCE((SELECT jsonb_object_agg(i.key, i.value) FROM jsonb_each(context_blocks.metadata) AS i
		                WHERE i.key = ANY(` + issueCtxKeysSQL + `)), '{}'::jsonb)
		ELSE '{}'::jsonb END)`
}

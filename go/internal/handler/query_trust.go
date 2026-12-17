package handler

import (
	"context"
	"log/slog"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/rrf"
	"github.com/GottZ/ctx/internal/store"
)

// sourceUntrusted is the ONE rule for the synthesis framing flag. A source
// is foreign text when its
// registry type carries retrieval.untrusted (W02-4) OR the block bears the
// server-owned pack mark (metadata.pack_name). Two independent anchors:
// a lost type factor (an unregistered type on an instance without migration
// 204, an operator re-type) cannot un-frame a pack block. Every source builder
// of the query path calls this one predicate.
func sourceUntrusted(set *blocktype.Set, typeName string, packMarked bool) bool {
	return packMarked || set.IsUntrusted(typeName)
}

// packMarkedIDs reports which of the results carry the server-owned pack mark
// (metadata.pack_name) — one primary-key read over the result ids,
// whatever arm a row came through (ctx_rrf, graph expansion, the cluster
// injection, the aggregate fold). The store's exported key spelling is the
// only place the literal lives.
//
// Fail-CLOSED, unlike sourceOrigins: the mark is a framing anchor, not
// an annotation — a read fault logs and marks every id, so a pack block is
// framed rather than silently losing the second anchor.
func (h *QueryHandler) packMarkedIDs(ctx context.Context, results []rrf.SearchResult, requestID string) map[string]bool {
	ids := make([]string, 0, len(results))
	for _, r := range results {
		ids = append(ids, r.ID)
	}
	marked := make(map[string]bool, len(ids))
	if len(ids) == 0 {
		return marked
	}
	frameAll := func(err error) map[string]bool {
		slog.Warn("query: pack mark lookup failed, framing all sources",
			"error", err, "request_id", requestID)
		all := make(map[string]bool, len(ids))
		for _, id := range ids {
			all[id] = true
		}
		return all
	}
	rows, err := h.pool.Query(ctx,
		`SELECT id::text FROM context_blocks
		  WHERE id = ANY($1::uuid[]) AND metadata ? '`+store.PackNameKey+`'`, ids)
	if err != nil {
		return frameAll(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return frameAll(err)
		}
		marked[id] = true
	}
	if err := rows.Err(); err != nil {
		return frameAll(err)
	}
	return marked
}

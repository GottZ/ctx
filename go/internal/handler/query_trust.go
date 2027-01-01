package handler

import (
	"context"
	"log/slog"

	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/rrf"
	"github.com/GottZ/ctx/internal/store"
)

// sourceUntrusted is the one rule for the framing flag of a query's source:
// the source is foreign text when its registry type carries
// retrieval.untrusted, or when an import holds the block as untrusted
// (migration 219). Two anchors, because the first depends on a row of the
// registry: where the row named `pack` is not the shipped one, the type of a
// held block says nothing, and its mark still does. A block of a pack imported
// as trusted is framed by its type alone, as any block is.
func sourceUntrusted(set *blocktype.Set, typeName string, packHeld bool) bool {
	return packHeld || set.IsUntrusted(typeName)
}

// sourcesHeld reports which of the results an import holds as untrusted: one
// primary-key read over the ids the sources are built from, whatever arm a row
// came through (store.PackHeldIDs).
//
// Fail-closed, unlike sourceOrigins beside it: the origin record annotates a
// citation, this decides the framing. A failed read logs and answers that
// every source is held, so the synthesis frames all of them and none loses its
// frame to a read fault.
func (h *QueryHandler) sourcesHeld(ctx context.Context, results []rrf.SearchResult, requestID string) map[string]bool {
	ids := make([]string, len(results))
	for i, r := range results {
		ids[i] = r.ID
	}
	held, err := store.PackHeldIDs(ctx, h.pool, ids)
	if err != nil {
		slog.Warn("query: pack mark lookup failed, framing every source as untrusted", "error", err, "request_id", requestID)
		held = make(map[string]bool, len(ids))
		for _, id := range ids {
			held[id] = true
		}
	}
	return held
}

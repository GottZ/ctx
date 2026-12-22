package handler

import (
	"context"
	"fmt"
	"net/http"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/settings"
	"github.com/GottZ/ctx/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// requestWriteLimit is the write budget of the request's key: writes per 60 s,
// 0 = no limit. It is the strictest value of the tenant the key is bound to
// and of the key's own configuration (settings.ReadWriteBudget), read from
// the settings rows on every call, and the one place the write surfaces and
// whoami get it from: Query.RateLimitWrite of a snapshot is the value of one
// scope (TestWriteLimitHasOneReader). A failed read is an error, on which the
// caller refuses the write as it does on a failed count: the limit is then
// not known, and no other value stands in for it. A nil cfg is a test wiring
// without a configuration and has no limit.
func requestWriteLimit(ctx context.Context, pool *pgxpool.Pool, cfg ConfigStore, ar *auth.AuthResult) (int, error) {
	if cfg == nil {
		return 0, nil
	}
	b, err := writeBudgetOf(ctx, pool, cfg, ar.TenantID, ar.HomeScope)
	return b.Limit, err
}

// writeLimitReject refuses a write whose budget could not be read
// (requestWriteLimit), as a write whose count could not be.
func writeLimitReject(ctx context.Context, err error, reqID string) *writeReject {
	logRequestError(ctx, "write budget read error", "error", err, "request_id", reqID)
	return classInternal.reject("Internal server error")
}

// writeBudgetOf is settings.ReadWriteBudget of a key of tenant tenantID homed
// at scope, over the _global configuration.
func writeBudgetOf(ctx context.Context, pool *pgxpool.Pool, cfg ConfigStore, tenantID, scope string) (settings.WriteBudget, error) {
	base := cfg.Snapshot() //nolint:forbidigo // MT 06 OWNER: the budget reads the tenant's rows itself, the base gives the environment's value and the default below them.
	return settings.ReadWriteBudget(ctx, pool, base, tenantID, scope)
}

// requestBlobWriteLimit is the blob write budget of the request's key:
// pool.blob_rate_limit_write of its snapshot when it is set, else the VALUE of
// the key's write budget as a fallback ceiling (B2/E1-A, see the field doc of
// config.PoolConfig.BlobRateLimitWrite). 0 means no limit, reachable only when
// both are 0. Resolution lives here, so the fallback cannot drift between the
// gate that refuses a request and any later reader of the budget.
func requestBlobWriteLimit(ctx context.Context, pool *pgxpool.Pool, cfg ConfigStore, ar *auth.AuthResult) (int, error) {
	if cfg == nil {
		return 0, nil
	}
	if own := cfg.SnapshotForRequest(ctx).Pool.BlobRateLimitWrite; own > 0 {
		return own, nil
	}
	return requestWriteLimit(ctx, pool, cfg, ar)
}

// rateLimitBlocked is the ONE rate-limit preamble of the read surfaces: count
// this key's rows in the action bucket, fail closed on a store error, refuse
// with 429 once the count has reached the limit. It answers on w and reports
// whether it did, so a caller's whole job is `if rateLimitBlocked(…) { return }`.
//
// limit is a VALUE, not a config lookup inside: six callers budget against
// Query.RateLimitRead, POST /api/digest against the key's write budget
// (requestWriteLimit; it rebuilds a corpus-wide artefact). Reading the field here would move digest
// onto the read budget silently. limit <= 0 is "disabled" and never touches the
// store — the same convention the seven inline preambles spelled out.
//
// bucket is the action argument, noun the 429 sentence ("reads" / "graph reads"
// / "digest runs"), logMsg the slog sentence. The surfaces differ in exactly
// those three and agree on everything else. The request id comes from ctx,
// which is where every caller read it.
//
// NOT a caller: meterBlobWrite (blob_core.go) books the ActionBlobWrite WRITE
// bucket and answers through *writeReject instead of w.
func rateLimitBlocked(w http.ResponseWriter, ctx context.Context, pool *pgxpool.Pool,
	apiKeyID, bucket, logMsg, noun string, limit int,
) bool {
	if limit <= 0 {
		return false
	}
	count, err := store.CheckRateLimitByAction(ctx, pool, apiKeyID, bucket)
	if err != nil {
		logRequestError(ctx, logMsg, "error", err, "request_id", RequestIDFromContext(ctx))
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": "Internal server error"})
		return true
	}
	if count >= limit {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"success": false,
			"error":   fmt.Sprintf("Rate limit exceeded: max %d %s per 60 seconds", limit, noun),
		})
		return true
	}
	return false
}

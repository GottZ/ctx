package handler

import (
	"slices"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/config"
)

// A synthesis chain with a member that declares no context window refuses
// the question it is walked for (promptguard.ErrUndeclaredWindow, decision
// E10), and /health said `chat: ok` over it, because the base URLs answer
// (issue #708 point 8). The state is named where a row is written or tested;
// a row written before those checks, on an instance where nobody runs them,
// stayed unnamed.
//
// /health carries it as chat_window ("ok" | "undeclared"), name-free like
// sensitivity_floor, and folds "undeclared" into degraded: it is the state
// degraded stands for when the chat is down (queries broken, store works).
// `chat` itself stays what it is, the reachability of the role. The container
// healthcheck reads services.database alone, so degraded restarts nothing.

// Public /health values of chat_window.
const (
	chatWindowOK         = "ok"
	chatWindowUndeclared = "undeclared"
)

// windowResolved reports whether a question finds a context window for b: its
// num_ctx, its class's per request (openrouter while
// pool.openrouter_window_ttl is on), or the operator's fallback
// (pool.external_num_ctx_fallback). The one rule of /health and of the
// warning at create and update (windowlessSynthesisWarning).
func windowResolved(b *backends.Backend, openRouterAuto bool, fallback int) bool {
	return b.NumCtx > 0 || fallback > 0 || (b.ProviderClass == backends.ProviderOpenRouter && openRouterAuto)
}

// chatWindowHealthValue is the public /health value for the base generation
// and the operator's rows: those of the synthesis chain a caller without a
// tenant walks for public content, the widest there is. It reads the pool in
// memory and sends nothing, so an openrouter row whose providers name no
// window counts as resolved here; backend-test says so.
func chatWindowHealthValue(base *config.Config, pool *backends.Pool) string {
	if base == nil || pool == nil {
		return chatWindowOK
	}
	rows := pool.ChainRows(backends.RoleSynthesis, backends.SensPublic, "")
	if slices.ContainsFunc(rows, func(b backends.Backend) bool {
		return !windowResolved(&b, base.Pool.OpenRouterWindowTTL > 0, base.Pool.ExternalNumCtxFallback)
	}) {
		return chatWindowUndeclared
	}
	return chatWindowOK
}

// foldChatWindowStatus folds chat_window into an already computed health
// aggregate: "undeclared" makes it at least degraded and never lowers an
// existing "unhealthy" (foldSchemaContractStatus's rule).
func foldChatWindowStatus(status, window string) string {
	if status == "unhealthy" || window != chatWindowUndeclared {
		return status
	}
	return "degraded"
}

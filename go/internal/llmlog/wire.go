package llmlog

// WireAttempt is one tried backend of a chained wire call — the full
// provenance that lands in the row's metadata.chain (the row's backend_name
// alone only names the winner). Since MW10 it also carries the per-attempt
// lease wait (WaitMs) and — for dispatcher-aborted attempts — the abort kind
// ("preempted"/"reaped") as Class instead of the generic "canceled"
// (design/05 §3.2): the Σ view over ALL attempts (incl. waits on failover
// predecessors) lives here as single-case forensics; the row columns carry
// only the row-defining attempt.
//
// It lives in llmlog because metadata.chain is ONE persisted JSON vocabulary
// across pipeline families — the chat chain walk and the embed sequence
// write the same keys into the same column, and a per-package copy of this
// struct is exactly how those keys drift apart.
type WireAttempt struct {
	Backend string `json:"backend"`
	Class   string `json:"err_class"`
	Ms      int64  `json:"ms"`
	WaitMs  int64  `json:"wait_ms"`
	// PromptTokens is the embed backend's reported prompt-token usage of a
	// SUCCESSFUL attempt (0 otherwise). It is the D1(a) embed-token metric
	// substrate: LogEmbedWire copies the serving attempt's count onto the
	// llmlog row (prompt_tokens), so the status page can aggregate embed
	// tokens per target/window from llmlog — the SAME column the chat path
	// already fills. Distinct from the dispatcher usage window (C1/MW22),
	// which the lease.ReportUsage call feeds independently. The chat walk
	// never sets it; omitempty keeps it out of metadata.chain either way.
	PromptTokens int `json:"prompt_tokens,omitempty"`
	// PromptVariant is the variant of the call's prompt this attempt sent
	// (prompts.RegisterVariant; the attempt's row picked it in its model_map
	// entry's prompts) — "" for the body itself, which omitempty keeps out of
	// metadata.chain, so a walk without a variant persists the keys it always
	// had. With it a fallback reads off the chain: the first row got its
	// variant, the next one the body.
	PromptVariant string `json:"prompt_variant,omitempty"`
	// Sent and Status are for the caller of a chat walk that has to know which
	// attempts a model can have read (ChainCall.OnWalk); metadata.chain does not
	// carry them. Sent: the attempt's last request was written whole — not where
	// nobody listens, or where the client refuses the server's certificate.
	// Status is that of the answer the attempt failed with, 0 for any other end.
	// Dropped: an earlier request of the attempt was written whole and got no
	// answer, so httpx.DoRetryOnce asked once more; Sent and Status say nothing
	// of that one.
	Sent    bool `json:"-"`
	Dropped bool `json:"-"`
	Status  int  `json:"-"`
}

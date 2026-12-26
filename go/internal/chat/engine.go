// Package chat — the server-side harness loop (design 06 §3.6).
//
// RunTurn drives the tool loop headless: it claims the session turn, persists
// the user message, then iterates model call → tool execution → next call,
// raising the session sensitivity HWM in lock-step so every backend pick is
// gated on max(request, history) sensitivity (§2.3). Events flow out through the
// Sink interface — the loop knows nothing about HTTP, so a later headless agent
// runner can drive it with a log/collector sink (Workflow-Engine line, §2.2).
package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/auth"
	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/llm"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/pgxdb"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/store"
)

// ErrTurnBusy is returned by RunTurn when the session already has an active
// turn (busy_until in the future). No sink event is emitted before it, so the
// handler can still answer a clean 409 if it has not started the stream.
var ErrTurnBusy = errors.New("chat: session has an active turn")

// Sink receives the turn's events. The HTTP handler adapts an SSE writer onto
// it; tests use a collector. An Event error (client gone) aborts the turn.
type Sink interface {
	Event(typ string, data any) error
}

// BackendProvider is the engine's narrow view of the F3 pool: the trust-ordered
// chain of chat backends that may receive content of the given sensitivity,
// best first. An empty chain is *backends.ErrNoEligibleBackend (never a silent
// escalation). PoolProvider wraps *backends.Pool; tests inject a fake.
type BackendProvider interface {
	// tenant is the session OWNER's scope (sess.Scope, NOT sess.ReadScopes —
	// routing by readability would expose a foreign tenant's private backends).
	// It bounds the chat chain to the tenant's visible backends (04-W2/T34).
	ChatChain(ctx context.Context, required backends.Sensitivity, tenant string) ([]backends.Backend, error)
}

// BusyHinter is the optional part of a BackendProvider that takes a ctx
// peer's busy answer (design/04 §4.4, F-W10): the row carries the busy hint
// for the answer's Retry-After (backends.Pool.ReportFailure with ClassBusy),
// so the choice of the next turns passes it over while an equal row is free.
// Besides it the chat walk reports only a row's missing key (KeyHinter) to
// the pool. A provider without it (a test fake) takes no hint.
type BusyHinter interface {
	HintBusy(backendID string, retryAfter time.Duration)
}

// KeyHinter is the optional part of a BackendProvider that learns of a row
// refused for want of its key (backends.ClassKeyUnresolved, issue #785): the
// pool reloads, and the turns after it carry the key. No health report: the
// row gets no cooldown from the chat walk, as for every other failure.
type KeyHinter interface {
	HintKeyUnresolved(backendID string)
}

// Config carries the web-chat knobs (filled from the F1 snapshot by the handler;
// tests fill it directly). The engine is config-package agnostic.
type Config struct {
	MaxIterations      int
	MaxTokens          int
	CompletionBudget   int
	ToolResultMaxChars int
	HistoryBudgetChars int
	LLMTimeout         time.Duration
	BusyTTL            time.Duration
	Timezone           string
	// WindowFallback is pool.external_num_ctx_fallback: the window a row that
	// declares none counts with (windowBudget). 0 = such a row bounds no
	// prompt.
	WindowFallback int
}

func (c Config) withDefaults() Config {
	if c.MaxIterations <= 0 {
		c.MaxIterations = 6
	}
	if c.MaxTokens <= 0 {
		c.MaxTokens = 2048
	}
	if c.CompletionBudget <= 0 {
		c.CompletionBudget = 8192
	}
	if c.HistoryBudgetChars <= 0 {
		c.HistoryBudgetChars = 60000
	}
	if c.LLMTimeout <= 0 {
		c.LLMTimeout = 900 * time.Second
	}
	if c.BusyTTL <= 0 {
		c.BusyTTL = 15 * time.Minute
	}
	if c.Timezone == "" {
		c.Timezone = "UTC"
	}
	return c
}

// Engine runs chat turns against a session store, a backend provider and the
// tool executor.
type Engine struct {
	pool     *pgxpool.Pool
	provider BackendProvider
	exec     *Executor
	cfg      Config
	now      func() time.Time
	// admitter is the ONE process-wide dispatch admission layer (MW5, I-D1);
	// every stream wire call of the turn loop acquires through it. nil is
	// tolerated for tests that never reach a stream attempt — the acquire
	// then fails loudly (no unadmitted wire call), never silently passes.
	admitter dispatch.Admitter
}

// NewEngine builds the harness. exec carries the tool registry + executor.
// admitter is the dispatch admission layer (MW5, design/01 §4.6 N2) — a
// mandatory positional parameter like the query handler's (a call site
// without an admitter does not compile).
func NewEngine(pool *pgxpool.Pool, provider BackendProvider, exec *Executor, cfg Config, admitter dispatch.Admitter) *Engine {
	return &Engine{pool: pool, provider: provider, exec: exec, cfg: cfg.withDefaults(), now: time.Now, admitter: admitter}
}

// admission binds the turn's dispatch class (design/01 §4.6 N2): a web-chat
// turn is interactive — a human waits on the stream. The principal is NOT
// bound here (MW4, design/03 §4.1.1): the dispatcher derives it from the
// request ctx that flows into the acquire; a ctx without an AuthResult
// yields the empty principal, which downgrades fail-closed to background (B8).
func (e *Engine) admission() llm.Admission {
	return llm.Admission{Admitter: e.admitter, Class: dispatch.ClassInteractive}
}

// RunTurn drives one user turn to completion, emitting events through sink.
// toolsEnabled is the request's tool toggle (the per-backend trust gate applies
// on top). It returns ErrTurnBusy when the session is busy; all other terminal
// conditions are reported via the sink (error / done events) and RunTurn
// returns nil — or the Sink's error if the client vanished.
func (e *Engine) RunTurn(ctx context.Context, ar *auth.AuthResult, sess *store.ChatSession, userMsg string, reqSens backends.Sensitivity, toolsEnabled bool, sink Sink) error {
	// E6 session-suspend-cut (T05c): re-check the session OWNER's tenant status
	// every turn, BEFORE any work. sess.ReadScopes is frozen at session start
	// (store/chat.go), so a tenant suspended mid-session would otherwise keep
	// running tools under that snapshot (R-LEAK6) — the auth-time ctx_auth gate
	// (060) never re-fires for an already-open session. A non-active owner ⇒ the
	// turn is rejected outright: no claim, no persisted message, no tool, no
	// corpus hit ("suspended = fully silent", addendum §6.4).
	active, ownerTenant, serr := e.ownerActive(ctx, sess)
	if serr != nil {
		return fmt.Errorf("chat: owner tenant status: %w", serr)
	} else if !active {
		return sink.Event("error", map[string]any{"code": "tenant_suspended", "retryable": false})
	}

	claimed, err := store.ClaimTurn(ctx, e.pool, sess.ID, e.cfg.BusyTTL)
	if err != nil {
		return fmt.Errorf("chat: claim turn: %w", err)
	}
	if !claimed {
		return ErrTurnBusy
	}
	// Release over a cancel-immune context: after a client abort r.Context() is
	// already canceled and the reset would be lost (the query-path trap, §3.6).
	defer func() {
		rc, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := store.ReleaseTurn(rc, e.pool, sess.ID); err != nil {
			slog.Warn("chat: release turn", "session", sess.ID, "error", err)
		}
	}()

	apiKeyID := ""
	if ar != nil {
		apiKeyID = ar.ApiKeyID
	}
	start := e.now()
	reqSens = normalizeSens(reqSens)
	turnMax := reqSens

	// Persist the user message; the HWM rises in the same TX (store layer).
	userMsg = strings.TrimSpace(userMsg)
	userRow, sessHWM, err := store.AppendMessage(ctx, e.pool, sess.ID, store.NewMessage{Role: "user", Content: userMsg, Sensitivity: reqSens})
	if err != nil {
		return fmt.Errorf("chat: persist user message: %w", err)
	}
	if userRow.Seq == 1 {
		_ = store.SetTitleIfDefault(ctx, e.pool, sess.ID, store.DeriveTitle(userMsg))
	}
	if err := sink.Event("session", map[string]any{"session_id": sess.ID, "user_seq": userRow.Seq, "max_sensitivity": sessHWM}); err != nil {
		return err
	}

	history, err := store.ListMessages(ctx, e.pool, sess.ID, 0, 0)
	if err != nil {
		return fmt.Errorf("chat: load history: %w", err)
	}
	asked := reqSens
	ctx, reqSens = e.historyFloor(ctx, sess, history, apiKeyID, reqSens, sessHWM)
	clock := e.now()
	staged := e.exec.HasStage()
	window, from, condensed := e.historyWindow(history)
	msgs := append([]llm.ChatMsg{{Role: "system", Content: systemPromptFor(clock, e.cfg.Timezone, staged)}}, window...)
	// The call archive (#680 layer 2): the turn's stream runs act for the
	// session's owner — its scope and the tenant read above, before the
	// history — and keep the builder's inputs (chatInputs). Set whether the
	// archive records now or not: archive.record is hot. Off, this is the
	// one small value per turn; the inputs are built only for a recorded
	// call.
	ctx = withTurnArchive(ctx, &turnArchive{
		pool: e.pool, owner: callarchive.Owner{Tenant: ownerTenant, HomeScope: sess.Scope}, apiKeyID: apiKeyID,
		history: history, histWire: len(window), group: sess.ID,
		base: chatInputs{
			Clock: clock, Timezone: e.cfg.Timezone, ToolsStaged: staged, HistoryBudgetChars: e.cfg.HistoryBudgetChars,
			Condensed: condensed, Dropped: from,
		},
	})

	budgetLeft := e.cfg.CompletionBudget
	finalReason := "tool_limit"
	adm := e.admission()

	for iter := 1; iter <= e.cfg.MaxIterations; iter++ {
		required := backends.MaxSensitivity(reqSens, sessHWM)
		chain, cerr := e.provider.ChatChain(ctx, required, sess.Scope)
		if cerr != nil || len(chain) == 0 {
			return emitChainError(sink, cerr)
		}

		so := e.runStream(ctx, chain, msgs, toolsEnabled, false, budgetLeft, iter, sess.ID, apiKeyID, required, adm, sink)
		if !so.served {
			return e.finishUnserved(ctx, sess, so, turnMax, start, iter, sink)
		}
		res := so.result
		budgetLeft -= res.CompletionTokens + so.spent
		if res.FinishReason != "tool_calls" {
			return e.finishServed(ctx, sess, so, turnMax, start, iter, iter, doneReason(res.FinishReason), sink)
		}
		if serr := sink.Event("usage", usageEvent(iter, so)); serr != nil {
			return serr
		}

		// tool_calls: persist the assistant call, run each tool, append results.
		if _, _, perr := store.AppendMessage(ctx, e.pool, sess.ID, store.NewMessage{
			Role: "assistant", Content: res.Content, ToolCalls: marshalToolCalls(res.ToolCalls), Sensitivity: turnMax,
			Backend: so.backend.Name, Model: so.model,
			PromptTokens: intPtr(res.PromptTokens), CompletionTokens: intPtr(res.CompletionTokens), DurationMs: intPtr(int(so.durationMs)),
			Metadata: windowMeta(so.backend),
		}); perr != nil {
			return fmt.Errorf("chat: persist assistant tool_calls: %w", perr)
		}
		// ProviderBlocks ride along in memory for the next iteration of THIS
		// turn: the anthropic wire replays the turn in the API's block order,
		// thinking blocks included. They are not persisted — a replayed
		// thinking block is accepted only while the system prompt, the tools
		// and every earlier message are unchanged, and the next turn's
		// history is neither (the system prompt carries the date,
		// historyWindow condenses and drops turns past its budget), so a
		// persisted block would turn into a 400 on enforced accounts.
		msgs = append(msgs, llm.ChatMsg{Role: "assistant", Content: res.Content, ToolCalls: res.ToolCalls, ProviderBlocks: res.ProviderBlocks})

		for _, call := range res.ToolCalls {
			if serr := sink.Event("tool_call", map[string]any{
				"iteration": iter, "id": call.ID, "name": call.Function.Name,
				"arguments": json.RawMessage(call.Function.Arguments),
			}); serr != nil {
				return serr
			}
			outcome := e.exec.At(required, backends.MaxSensitivity(asked, sessHWM), sess.ID).Run(ctx, sess.Scope, sess.ReadScopes, apiKeyID, call)
			toolRow, hwm, perr := store.AppendMessage(ctx, e.pool, sess.ID, store.NewMessage{
				Role: "tool", Content: outcome.Content, Sensitivity: outcome.Sensitivity,
				ToolCallID: call.ID, ToolName: call.Function.Name,
				DurationMs: intPtr(int(outcome.DurationMs)),
			})
			if perr != nil {
				return fmt.Errorf("chat: persist tool result: %w", perr)
			}
			sessHWM = hwm
			turnMax = backends.MaxSensitivity(turnMax, outcome.Sensitivity)
			msgs = append(msgs, llm.ChatMsg{Role: "tool", Content: outcome.Content, ToolCallID: call.ID})
			_ = toolRow
			if serr := sink.Event("tool_result", map[string]any{
				"iteration": iter, "id": call.ID, "name": call.Function.Name,
				"ok": outcome.OK, "duration_ms": outcome.DurationMs, "chars": outcome.Chars,
				"truncated": outcome.Truncated, "summary": outcome.Summary, "blocks": outcome.Blocks,
				// staged is the D-W6b ConfirmCard payload (nil → null for every
				// read tool; the SPA treats null as "no card").
				"staged": outcome.Staged,
				// The session's level with this result: the card of a write
				// staged before it shows the level its confirm stores at (#750).
				"max_sensitivity": hwm,
			}); serr != nil {
				return serr
			}
		}

		e.extendClaim(ctx, sess.ID)

		if budgetLeft <= 0 {
			finalReason = "budget"
			break
		}
	}

	// Iteration cap or budget reached: ONE closing call that runs no tool —
	// WITHOUT a tools array on the openai/ollama wire (E4: never
	// tool_choice:"none" there — it emits tool syntax as plain text), with the
	// loop's tools array plus tool_choice none on the anthropic wire (toolsFor).
	return e.finalCall(ctx, sess, msgs, toolsEnabled, reqSens, sessHWM, turnMax, start, apiKeyID, finalReason, adm, sink)
}

// historyFloor runs the floor check of a turn's history (issue #750,
// CheckFloor) over the whole history, as the call archive reads it: an
// answer the window keeps can carry what a result it dropped showed, at
// that result's level. The turn sends the results as stored (the owner's
// decision of 2026-12-21: a warning, no block); when the check is not ok it
// logs one WARN line and its llmlog rows are marked (withHistoryFloor). A
// floor that cannot be read is the rule of every reader: in doubt nothing
// goes below it, so the turn routes at credentials (the returned request
// level; the messages it stored keep theirs).
func (e *Engine) historyFloor(ctx context.Context, sess *store.ChatSession, history []store.ChatMessage, apiKeyID string, reqSens, sessHWM backends.Sensitivity) (context.Context, backends.Sensitivity) {
	fc := e.exec.CheckFloor(ctx, history, sess.ReadScopes, backends.MaxSensitivity(reqSens, sessHWM))
	if fc.State == FloorOK {
		return ctx, reqSens
	}
	slog.Warn("chat: a turn sends stored tool results below today's floor of their scopes, or that floor cannot be read",
		"session", sess.ID, "api_key_id", apiKeyID, "state", fc.State, "results", fc.Results,
		"floor", fc.Floor, "route", fc.Route, "scopes", fc.Scopes)
	if fc.State == FloorUnreadable {
		reqSens = backends.SensCredentials
	}
	return withHistoryFloor(ctx, &fc), reqSens
}

// ownerActive resolves the session owner's tenant status fresh (the E6 per-turn
// suspend-cut, T05c). The owner is sess.Scope — the home_scope of the creating
// key (store/chat.go) — which Modell C maps to exactly one tenant. A scope with
// no tenant mapping (single-tenant transition) has nothing to suspend ⇒ active.
//
// TENANT-DECISION(session-suspend-cut): per-turn owner-status (re-)check at the
// engine turn entry via sess.Scope → context_tenant_scopes → context_tenants
// (addendum §6.4). Alternative A: gate only at session start (frozen
// sess.ReadScopes would keep running = R-LEAK6). Alternative B: re-auth via
// ctx_auth (gates the CALLER's tenant, not the session OWNER's). Umentscheidbar
// weil ein Status-Lookup pro Turn — eine Naht, keine Architektur-Änderung. The
// fail-closed scope-intersection hardening (design/01 §5.2-a) + RequireScopes
// wiring (§5.4) are T07's defense-in-depth behind this primary cut, not T05c.
//
// tenant is the owning tenant's id ("" for a scope without one): the call
// archive names it as the owner of the turn's stream calls (#680 layer 2),
// read here before the turn reads the session's messages.
func (e *Engine) ownerActive(ctx context.Context, sess *store.ChatSession) (active bool, tenant string, err error) {
	tenant, status, found, err := store.TenantOfScope(ctx, e.pool, sess.Scope)
	if err != nil {
		return false, "", err
	}
	if !found {
		return true, "", nil
	}
	return status == "active", tenant, nil
}

// streamOutcome is one iteration's stream result plus failover bookkeeping.
type streamOutcome struct {
	result     *llm.StreamResult
	backend    backends.Backend
	model      string
	served     bool
	partial    string
	durationMs int64
	err        error
	canceled   bool
	// spent are the completion tokens of an attempt whose answer was cut in
	// the thinking and rerun (runStream): booked against the turn's budget,
	// not against the answer the rerun gave.
	spent int
}

// errEmptyAnswer ends a step that thought and gave no answer (noAnswer) when
// its rerun without thinking gave none either, or the turn's budget left none
// for a rerun: an error event, never a silent empty assistant message.
var errEmptyAnswer = errors.New("chat: the model gave no answer (cut in the thinking; no answer without thinking either, or no budget left for that rerun)")

// thoughtOnly reports a served stream that carries no answer: no text but
// white space, no tool call. Thinking, that is a cut in the thinking (content
// empty, finish_reason length) or a trace without an answer.
func thoughtOnly(res *llm.StreamResult) bool {
	return strings.TrimSpace(res.Content) == "" && len(res.ToolCalls) == 0
}

// noAnswer reports a served stream that gives the step nothing to keep:
// thoughtOnly, or a cut at the limit (finish_reason length) with no text but
// white space — a tool call the cut left unfinished is no answer either
// (RunTurn would store an empty assistant message and send done: length is
// no tool_calls). A step that thought is rerun on it (runStream).
func noAnswer(res *llm.StreamResult) bool {
	return thoughtOnly(res) || (res.FinishReason == "length" && strings.TrimSpace(res.Content) == "")
}

// runStream runs the chain for one iteration: it tries each trust-eligible
// backend, failing over to the next ONLY before the first emitted byte and only
// on a Next()-class error (F3 doctrine). After the first token a dead stream is
// terminal — no silent re-run / double tool execution.
//
// queuedEventInterval is the "queued" SSE keepalive cadence while a stream
// acquire waits in the dispatcher queue (design/03 §4.4 V2b / C6). Well under
// 30 s so it clears a typical ~60 s reverse-proxy idle timeout with margin;
// a package var so tests can shrink it.
var queuedEventInterval = 20 * time.Second

// acquireQueued wraps the blocking stream acquire with a periodic "queued"
// keepalive event (Muster S8): without a byte during a long queue wait the
// turn dies silently in the proxy (C6 — at target scale the HÄUFIGE case, one
// foreign stream lease holds the 1-slot target while the proxy idle-kills the
// waiting turn). The acquire runs on the caller ctx, so a client disconnect
// cancels it and vacates the wait slot exactly as before (design/01 §4.2); the
// goroutine always terminates when Acquire returns. The event is generic — no
// target, no depth, no wait estimate (same C2/B6 doctrine as the rejection
// body). Only the select loop touches the sink (the acquire goroutine never
// does), so there is no concurrent sink access. An immediate admission (slot
// free) emits NO event — the first tick is one interval away.
func (e *Engine) acquireQueued(ctx context.Context, adm llm.Admission, b *backends.Backend, iter int, sink Sink) (*dispatch.Lease, context.Context, error) {
	return e.queued(iter, sink, func() (*dispatch.Lease, context.Context, error) {
		return adm.Acquire(ctx, b, "chat", e.cfg.LLMTimeout)
	})
}

// acquireQueuedAt is acquireQueued for step i of the chain when chain[i]
// has equal peers (balance.md): the dispatcher picks the member, which then
// stands at chain[i] (llm.Admission.AcquireAt). Only the goroutine that runs
// the acquire touches chain until it returns.
func (e *Engine) acquireQueuedAt(ctx context.Context, adm llm.Admission, chain []backends.Backend, i, iter int, sink Sink) (*dispatch.Lease, context.Context, error) {
	return e.queued(iter, sink, func() (*dispatch.Lease, context.Context, error) {
		return adm.AcquireAt(ctx, chain, i, "chat", hasChatModel,
			func(*backends.Backend) time.Duration { return e.cfg.LLMTimeout })
	})
}

// stepLease takes the first lease of step i when chain[i] has equal peers
// (backends.Balanced): the dispatcher picks the row, which then stands at
// chain[i]. A row without peers gets an empty hold — its run loop acquires
// as before. A failed acquire comes back as the turn's outcome.
func (e *Engine) stepLease(ctx context.Context, adm llm.Admission, chain []backends.Backend, i, iter int, sink Sink, spent int) (*stepHold, *streamOutcome) {
	if members, _ := backends.Balanced(chain, i, "chat", hasChatModel, backends.AffinityFrom(ctx)); len(members) == 1 && members[0] == i {
		return &stepHold{}, nil
	}
	l, rc, admErr := e.acquireQueuedAt(ctx, adm, chain, i, iter, sink)
	if admErr != nil {
		b := chain[i]
		return &stepHold{}, &streamOutcome{backend: b, model: chatModel(&b), err: admErr, canceled: ctx.Err() != nil, spent: spent}
	}
	return &stepHold{lease: l, runCtx: rc}, nil
}

// stepHold is the lease stepLease took for a step's first run, if any.
type stepHold struct {
	lease  *dispatch.Lease
	runCtx context.Context
}

// take hands the held lease out once; without one (or after) it runs acquire.
func (h *stepHold) take(acquire func() (*dispatch.Lease, context.Context, error)) (*dispatch.Lease, context.Context, error) {
	if h.lease == nil {
		return acquire()
	}
	l, rc := h.lease, h.runCtx
	h.lease, h.runCtx = nil, nil
	return l, rc, nil
}

// drop releases a lease that was never used (the step ended before its run).
func (h *stepHold) drop() {
	if h.lease != nil {
		h.lease.Release()
		h.lease = nil
	}
}

// withSessionAffinity makes a chat session the prompt-cache affinity of its
// turns (balance.md §2.4) unless ctx carries one already.
func withSessionAffinity(ctx context.Context, sessID string) context.Context {
	if sessID == "" || backends.AffinityFrom(ctx) != "" {
		return ctx
	}
	return backends.WithAffinity(ctx, "chat-session:"+sessID)
}

// hasChatModel is the walk's rule for a row it attempts at all.
func hasChatModel(b *backends.Backend) bool { return b.ModelFor("chat").Model != "" }

// chatModel is the model a turn's request to b carries, what its frames, the
// stored message and the llmlog row name (backends.SentStreamModel).
func chatModel(b *backends.Backend) string { return b.SentStreamModel(b.ModelFor("chat")) }

// queued runs a blocking acquire with the "queued" keepalive of
// acquireQueued.
func (e *Engine) queued(iter int, sink Sink, acquire func() (*dispatch.Lease, context.Context, error)) (*dispatch.Lease, context.Context, error) {
	type acqResult struct {
		lease  *dispatch.Lease
		runCtx context.Context
		err    error
	}
	done := make(chan acqResult, 1)
	go func() {
		lease, runCtx, err := acquire()
		done <- acqResult{lease, runCtx, err}
	}()
	t := time.NewTicker(queuedEventInterval)
	defer t.Stop()
	for {
		select {
		case r := <-done:
			return r.lease, r.runCtx, r.err
		case <-t.C:
			// Keepalive only — a dead sink surfaces at the next real event, and
			// the acquire goroutine owns termination via ctx cancel.
			_ = sink.Event("queued", map[string]any{"iteration": iter})
		}
	}
}

// MW5 admission (design/01 §4.6 N2): each attempt's wire call runs under its
// own lease on the attempt's origin, held over the WHOLE stream (ChatStream
// consumes the SSE body before returning — the longest GPU occupancy case)
// and released at stream end, error included. The stream-end usage charges at
// Release (C1: stream usage only exists at the end); an aborted/preempted
// stream without a result stays uncharged. A failed acquire is TERMINAL
// (doctrine §4.3): no wire contact, no Classify, no health signal, no llmlog
// row (recordLLM is skipped), no failover onto the next chain link.
//
// closing marks the turn's closing call (finalCall): no tool may run. On the
// openai/ollama wire it sends no tools array (E4); on the anthropic wire a
// full-trust row keeps the loop's tools array and adds tool_choice none
// (toolsFor).
func (e *Engine) runStream(ctx context.Context, chain []backends.Backend, msgs []llm.ChatMsg, toolsEnabled, closing bool, budgetLeft, iter int, sessID, apiKeyID string, required backends.Sensitivity, adm llm.Admission, sink Sink) streamOutcome {
	var lastErr error
	var lastBackend backends.Backend
	// spent are the completion tokens of a run cut in the thinking (below),
	// for the whole call: a failover after its rerun keeps them, and the next
	// row gets what the budget has left.
	spent := 0
	// The walk may move a row forward (equal-priority balance): it walks its
	// own copy. A session is the affinity of its turns — they share the
	// conversation prefix in the server's prompt cache (balance.md §2.4).
	chain = slices.Clone(chain)
	ctx = withSessionAffinity(ctx, sessID)
	// How the walk goes on after a failed attempt (backends.Onward, F-W10):
	// the rest can shrink after a busy answer, so the loop reads len(chain).
	onward := backends.NewOnward("chat", adm.Class)
	// The call archive (#680 layer 2): each run is one call of the turn
	// (archive_call.go); none outside a turn. What the archive reads for
	// the runs, it reads before the first lease.
	arch := turnArchiveFrom(ctx).forStream(msgs, required)
	arch.ready(ctx)
	own := ownMessage(ctx, msgs)
chainLoop:
	for i := 0; i < len(chain); i++ {
		if !hasChatModel(&chain[i]) {
			lastBackend = chain[i]
			lastErr = fmt.Errorf("backend %q has no chat model", chain[i].Name)
			continue
		}
		// Among equal rows the first lease of this step comes before the
		// backend event: the dispatcher picks the row (acquireQueuedAt). A
		// row without peers keeps the order of before — the event, then the
		// acquire inside the run loop.
		// A turn whose budget is spent ends before any lease (it would wait in
		// the queue only to give the lease back unused): asked on chain[i],
		// whose model every row of its group shares.
		if _, left := e.budgetFor(chain[i], budgetLeft, spent); !left {
			return streamOutcome{backend: chain[i], model: chatModel(&chain[i]), err: errEmptyAnswer, spent: spent}
		}
		pre, failed := e.stepLease(ctx, adm, chain, i, iter, sink, spent)
		if failed != nil {
			return *failed
		}
		b := chain[i]
		lastBackend = b
		model := chatModel(&b)
		tools, toolsActive, choiceNone := e.toolsFor(&b, toolsEnabled, closing)
		ev := map[string]any{
			"backend": b.Name, "model": model, "trust": string(b.Trust),
			"tools_active": toolsActive, "fallback": i > 0,
		}
		maps.Copy(ev, windowMeta(b))
		if serr := sink.Event("backend", ev); serr != nil {
			pre.drop()
			return streamOutcome{err: serr}
		}

		var partial strings.Builder
		started := false
		limit, left := e.budgetFor(b, budgetLeft, spent)
		if !left {
			pre.drop()
			return streamOutcome{backend: b, model: model, err: errEmptyAnswer, spent: spent}
		}
		opts := e.chatOptions(b, limit)
		opts.OutputCeiling = e.outputCeiling(budgetLeft, spent)
		opts.ToolChoiceNone = choiceNone
		// The messages as this row's window holds them, whole while a healthy
		// row behind it holds them all (window.go).
		held := e.heldBehind(chain[i+1:], msgs, toolsEnabled, closing, budgetLeft, spent)
		fitted, rep := e.fitRow(&b, held, msgs, own, opts, tools, sessID, iter)

		// At most two runs on this row: the step, and — when it thought by the
		// row's stage and gave no answer (noAnswer: cut in the thinking, or cut
		// at the limit inside a tool call) — the step once more without
		// thinking, within what the turn's budget has left. Of the first run
		// the client saw at most white space: its trace is never relayed, and
		// it sent no other text and no tool call (a tool_call_start event at
		// most, which the SPA ignores); so the rerun may still fail over, and
		// the next row is bounded by
		// the budget the cut run left. Why not the same stage with a higher
		// limit:
		// a cut at the harness limit is a run past every measured step (Qwen4
		// low, 14 steps: thinking 104 tokens on average, 536 at most), and a
		// run that thinks on past the limit is not saved by a larger one (one
		// draw thought 8192 tokens without an answer); without thinking the
		// same row answered every measured step.
		for rerun := false; ; rerun = true {
			// Acquire immediately before the wire call; the resolved LLMTimeout
			// doubles as the admission-anchored deadline hint (ChatStream applies
			// the same value as its wire deadline — rule V1). The acquire can BLOCK
			// in the dispatcher queue behind a foreign stream lease (up to 900 s at
			// the 1-slot GPU target) while a reverse-proxy idle timeout is ~60 s —
			// so we emit a periodic "queued" keepalive event during the wait (C6).
			// The step's first run takes the lease the choice above holds
			// (stepHold.take); every other run acquires on its row.
			lease, runCtx, admErr := pre.take(func() (*dispatch.Lease, context.Context, error) {
				return e.acquireQueued(ctx, adm, &b, iter, sink)
			})
			if admErr != nil {
				if ctx.Err() != nil {
					// Client disconnect while queued: the wait slot is vacated,
					// the turn ends as a regular cancel (partial persist + done).
					return streamOutcome{backend: b, model: model, err: admErr, canceled: true, spent: spent}
				}
				return streamOutcome{backend: b, model: model, err: admErr, spent: spent}
			}

			// Lease wait of THIS attempt (admitted − enqueued, the single
			// queue_wait_ms source — design/05 §3.2, MW11). st below starts
			// AFTER admission, so elapsed is wait-free by construction (§4.4a)
			// and the wait travels as its own column.
			waitMs := lease.WaitDur().Milliseconds()

			// The run's call context while the archive records (a fresh call
			// id per run, its attempt on this row), and its id for the llmlog
			// row's metadata.call_id.
			callCtx, callID := archiveCall(runCtx, &arch, b, i, model, opts, rep)

			st := e.now()
			res, err := func() (*llm.StreamResult, error) {
				// defer is the only allowed release form (B1: panic-safe) — it
				// fires after ChatStream drained the stream, so the lease spans
				// first byte to stream end.
				defer lease.Release()
				res, err := llm.ChatStreamBackend(callCtx, b, model, fitted, tools, opts, e.cfg.LLMTimeout,
					func(ev llm.StreamEvent) error {
						started = true
						if ev.ContentDelta != "" {
							partial.WriteString(ev.ContentDelta)
							return sink.Event("delta", map[string]any{"text": ev.ContentDelta})
						}
						if ev.ToolCallName != "" {
							return sink.Event("tool_call_start", map[string]any{"iteration": iter, "name": ev.ToolCallName})
						}
						return nil
					})
				if res != nil {
					// MW22 meter feed: the stream-end usage, booked into the
					// fairness window at Release (C1). No result ⇒ uncharged.
					lease.ReportUsage(dispatch.Usage{PromptTokens: res.PromptTokens, CompletionTokens: res.CompletionTokens})
				}
				return res, err
			}()
			elapsed := e.now().Sub(st)
			dur := elapsed.Milliseconds()
			e.recordLLM(sessID, apiKeyID, callID, required, b, model, i+1, iter, elapsed, waitMs, adm.Class, res, err, rerun, historyFloorFrom(ctx), rep)
			if err == nil && noAnswer(res) && opts.ThinkingOn() && !rerun {
				slog.Warn("chat: a step that thought gave no answer — rerunning it without thinking",
					"backend", b.Name, "iteration", iter, "finish_reason", res.FinishReason,
					"completion_tokens", res.CompletionTokens)
				spent += res.CompletionTokens
				limit, left := e.budgetFor(b, budgetLeft, spent)
				if !left {
					return streamOutcome{backend: b, model: model, durationMs: dur, err: errEmptyAnswer, spent: spent}
				}
				opts.NumPredict = limit
				opts.OutputCeiling = e.outputCeiling(budgetLeft, spent)
				opts.ThinkingOff(b.ModelFor("chat"))
				// Of the cut run the client saw white space at most, and a
				// tool_call_start the SPA ignores (noAnswer): the rerun may
				// still fail over.
				started = false
				// A second run of the step, with its own queue wait: the
				// turn's claim on the session is extended first.
				e.extendClaim(ctx, sessID)
				continue
			}
			if err == nil && rerun && noAnswer(res) {
				return streamOutcome{backend: b, model: model, durationMs: dur, err: errEmptyAnswer, spent: spent + res.CompletionTokens}
			}
			if err == nil {
				return streamOutcome{result: res, backend: b, model: model, served: true, partial: partial.String(), durationMs: dur, spent: spent}
			}
			if ctx.Err() != nil {
				return streamOutcome{backend: b, model: model, partial: partial.String(), durationMs: dur, err: err, canceled: true, spent: spent}
			}
			lastErr = err
			class := b.Classify(err)
			slog.Warn("chat: stream attempt failed", "backend", b.Name, "iteration", iter,
				"class", class.String(), "error", err)
			e.hintPool(b.ID, class, err)
			if !started {
				// Failover only before the first byte reached the client: the
				// class's Next, after a busy answer the rest the busy rule
				// keeps (backends.Onward; nothing kept: the walk runs out,
				// Exhausted below).
				var stop error
				if chain, stop = onward.After(chain, i, class, err); stop == nil {
					continue chainLoop
				}
				err = stop
			}
			return streamOutcome{backend: b, model: model, partial: partial.String(), durationMs: dur, err: err, spent: spent}
		}
	}
	// Chain exhausted (every backend failed a Next()-class error before its
	// first byte): keep the LAST attempted backend so the error event still
	// carries its name (§3.5 — code + backend name, never the raw URL) — or
	// the peer-busy refusal when only busy peers answered (F-W10).
	return streamOutcome{backend: lastBackend, err: onward.Exhausted(lastErr), spent: spent}
}

// hintPool hands a failed attempt of row id to the provider's pool when it
// was a busy answer (class busy; BusyHinter), with the answer's Retry-After,
// or a refusal for want of the row's key (KeyHinter).
func (e *Engine) hintPool(id string, class backends.ErrClass, err error) {
	switch class {
	case backends.ClassBusy:
		if h, ok := e.provider.(BusyHinter); ok {
			h.HintBusy(id, backends.RetryAfterOf(err))
		}
	case backends.ClassKeyUnresolved:
		if h, ok := e.provider.(KeyHinter); ok {
			h.HintKeyUnresolved(id)
		}
	}
}

// toolsFor decides the tool definitions one attempt sends. Tools run only on
// a full-trust backend (§2.3) and only while the turn's toggle is on
// (active). The closing call runs none — but on the anthropic wire a
// full-trust row still SENDS the loop's tools array, with tool_choice none
// (choiceNone): a thinking block the loop carries in memory is accepted only
// while the system prompt, the tools and the earlier messages it was
// produced under are unchanged
// (platform.claude.com/docs/en/api/errors#thinking-block-no-longer-matches-the-conversation,
// a 400 for accounts created on or after 2026-08-31), tool_choice is outside
// that check (build-with-claude/preserved-thinking), and {"type":"none"} is
// accepted on Claude Opus 5.5 (errors#forced-tool-use-not-supported). The
// openai/ollama closing call keeps sending NO tools array (E4: there
// tool_choice:"none" made the model emit tool syntax as plain text). A row
// below full trust never receives the definitions; the anthropic wire then
// renders the tool history as text (llm.anthropicTextMessages).
func (e *Engine) toolsFor(b *backends.Backend, toolsEnabled, closing bool) (tools []llm.ToolDef, active, choiceNone bool) {
	active = toolsEnabled && b.Trust == backends.TrustFull
	if closing {
		choiceNone = active && b.Protocol == backends.ProtocolAnthropic
		active = false
	}
	if active || choiceNone {
		tools = e.exec.Defs()
	}
	return tools, active, choiceNone
}

// answerGrace is how long an answer may still take to be stored once its client
// has left (storeAnswer), inside the HTTP drain of a shutdown. A COMMIT that is
// on its way when it ends gets up to 5 s more (pgxdb.WithAwaitedCommit, on every
// request). A package var so tests can shrink it.
var answerGrace = 10 * time.Second

// storeAnswer appends m, the answer a turn ends with. The client may be gone by
// now, and the request's context with it: the answer is stored all the same,
// for at most answerGrace after that context ended, and the wait for a COMMIT
// already sent. While the client is there the store has no bound of its own.
func (e *Engine) storeAnswer(ctx context.Context, sessID string, m store.NewMessage) (*store.ChatMessage, error) {
	sctx, stop := pgxdb.Outlive(ctx, answerGrace)
	defer stop()
	row, _, err := store.AppendMessage(sctx, e.pool, sessID, m)
	return row, err
}

// finishServed ends the turn with the answer of its n-th model call. It is
// stored before the usage and done events, and also when its client left
// meanwhile (storeAnswer): the answer is whole and paid for, and those events
// are for a client that is still there. iterations and reason are the done
// event's.
func (e *Engine) finishServed(ctx context.Context, sess *store.ChatSession, so streamOutcome, turnMax backends.Sensitivity, start time.Time, n, iterations int, reason string, sink Sink) error {
	arow, err := e.storeAnswer(ctx, sess.ID, store.NewMessage{
		Role: "assistant", Content: so.result.Content, Sensitivity: turnMax,
		Backend: so.backend.Name, Model: so.model,
		PromptTokens: intPtr(so.result.PromptTokens), CompletionTokens: intPtr(so.result.CompletionTokens),
		DurationMs: intPtr(int(so.durationMs)), Metadata: windowMeta(so.backend),
	})
	if err != nil {
		return fmt.Errorf("chat: persist assistant: %w", err)
	}
	if err := sink.Event("usage", usageEvent(n, so)); err != nil {
		return err
	}
	return sink.Event("done", map[string]any{
		"finish_reason": reason, "assistant_seq": arow.Seq,
		"iterations": iterations, "total_ms": e.now().Sub(start).Milliseconds(),
	})
}

// usageEvent is the usage event of the turn's n-th model call.
func usageEvent(n int, so streamOutcome) map[string]any {
	return map[string]any{
		"iteration": n, "prompt_tokens": so.result.PromptTokens,
		"completion_tokens": so.result.CompletionTokens, "draft_accept": so.result.DraftAccept,
		"duration_ms": so.durationMs,
	}
}

// finishUnserved handles an iteration that produced no usable result: a client
// cancel persists the partial answer with a canceled marker (storeAnswer) and
// ends with a canceled done; any other error is laundered into an
// error event (class + backend name only — never the raw URL-bearing error).
func (e *Engine) finishUnserved(ctx context.Context, sess *store.ChatSession, so streamOutcome, turnMax backends.Sensitivity, start time.Time, iter int, sink Sink) error {
	if llm.IsAdmissionError(so.err) && !so.canceled {
		// Dispatch rejection (§4.3): not an attempt — launderError's Classify
		// would mislabel the sentinel. Generic saturation event, retryable:true
		// (distinguishes it from the terminal retryable:false no_eligible_backend
		// — design/03 §4.5.2 webchat row). MW8 (D3-W4): the backend NAME is
		// DROPPED here — for a saturation event it is a C2 topology signal
		// (which target is busy = foreign-load oracle), unlike a regular error
		// event where §3.5 permits the name. Body carries neither target nor
		// depth (B6/§3.3).
		return sink.Event("error", map[string]any{"code": "saturated", "retryable": true})
	}
	if errors.Is(so.err, errEmptyAnswer) {
		// No answer, not even after the rerun without thinking (runStream):
		// nothing is persisted for the step; the client may send it again.
		return sink.Event("error", map[string]any{"code": "empty_answer", "backend": so.backend.Name, "retryable": true})
	}
	if so.canceled {
		arow, perr := e.storeAnswer(ctx, sess.ID, store.NewMessage{
			Role: "assistant", Content: so.partial, Sensitivity: turnMax,
			Backend: so.backend.Name, Model: so.model,
			Metadata: map[string]any{"canceled": true, "iteration": iter},
		})
		if perr != nil {
			slog.Warn("chat: persist canceled partial", "session", sess.ID, "error", perr)
		}
		seq := 0
		if arow != nil {
			seq = arow.Seq
		}
		return sink.Event("done", map[string]any{
			"finish_reason": "canceled", "assistant_seq": seq,
			"iterations": iter, "total_ms": e.now().Sub(start).Milliseconds(),
		})
	}
	return sink.Event("error", launderError(so.err, so.backend))
}

// finalCall is the closing answer after the tool budget/iteration cap: a single
// model call that runs no tool, prompted to answer from the gathered material.
// toolsEnabled is the turn's toggle: it decides, with the row's trust and
// protocol, whether the anthropic wire keeps the loop's tools array next to
// tool_choice none (toolsFor); the openai/ollama wire sends no tools array.
func (e *Engine) finalCall(ctx context.Context, sess *store.ChatSession, msgs []llm.ChatMsg, toolsEnabled bool, reqSens, sessHWM, turnMax backends.Sensitivity, start time.Time, apiKeyID, reason string, adm llm.Admission, sink Sink) error {
	msgs = append(msgs, llm.ChatMsg{Role: "user", Content: "Tool budget exhausted — answer now directly from the material gathered so far."})
	required := backends.MaxSensitivity(reqSens, sessHWM)
	chain, cerr := e.provider.ChatChain(ctx, required, sess.Scope)
	if cerr != nil || len(chain) == 0 {
		return emitChainError(sink, cerr)
	}
	// budgetLeft 0: the closing call has no turn budget — its limit is
	// tokenClamp's (cfg.MaxTokens and the row's cap, as before), and a run cut
	// in the thinking leaves its rerun the same (budgetFor).
	so := e.runStream(ctx, chain, msgs, toolsEnabled, true, 0, e.cfg.MaxIterations+1, sess.ID, apiKeyID, required, adm, sink)
	if !so.served {
		return e.finishUnserved(ctx, sess, so, turnMax, start, e.cfg.MaxIterations, sink)
	}
	return e.finishServed(ctx, sess, so, turnMax, start, e.cfg.MaxIterations+1, e.cfg.MaxIterations, reason, sink)
}

// emitChainError ends a turn whose chain did not resolve. A tenant over its
// quota (call budget, or cost budget under on_exceed=block) gets the generic
// quota_exceeded code — the same signal the query path answers with a 429; the
// budget kind stays server-side. Every other failure, including a chain the
// external_off degrade emptied, is the terminal no_eligible_backend.
func emitChainError(sink Sink, err error) error {
	var qe *backends.ErrQuotaExceeded
	if errors.As(err, &qe) {
		slog.Info("chat: quota exceeded", "scope", qe.Scope, "reason", qe.Reason)
		return sink.Event("error", map[string]any{"code": "quota_exceeded", "retryable": false})
	}
	return emitNoEligible(sink)
}

func emitNoEligible(sink Sink) error {
	return sink.Event("error", map[string]any{"code": "no_eligible_backend", "retryable": false})
}

// launderError builds the error event: class code + backend NAME only. The raw
// error (it carries the backend URL) never reaches the client (§3.5). A row
// refused for want of its key reads auth here: that its api_key_ref did not
// resolve is the operator's to know (the row's status hint, the log).
func launderError(err error, b backends.Backend) map[string]any {
	class := backends.Classify(err, b.ProviderClass)
	return map[string]any{"code": class.String(), "backend": b.Name, "retryable": class.Next()}
}

// refreshTurn is the claim-extension seam (store.RefreshTurn; a nil pool —
// the unit tests — is a no-op), so a test sees the refresh without a
// database.
var refreshTurn = func(ctx context.Context, pool *pgxpool.Pool, id string, ttl time.Duration) error {
	if pool == nil {
		return nil
	}
	return store.RefreshTurn(ctx, pool, id, ttl)
}

// extendClaim extends the turn's claim on its session (busy_until by
// busy_ttl) — between iterations (RunTurn) and before the rerun of a step
// (runStream): each run may wait in the dispatcher queue (up to 900 s on a
// 1-slot target) and then run up to llm_timeout. Over a cancel-immune
// context with its own deadline; best effort, as every refresh.
func (e *Engine) extendClaim(ctx context.Context, sessID string) {
	rc, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = refreshTurn(rc, e.pool, sessID, e.cfg.BusyTTL)
}

// recordEntry is the llmlog write seam (pattern: the dream chatJSON seam) —
// the MW11 stream telemetry probe captures the entry to assert the wait-free
// duration/queue_wait split without a DB. Production value: llmlog.Record.
var recordEntry = llmlog.Record

// recordLLM logs one physical model call to context_llm_log, METADATA-ONLY:
// RequestSystem/RequestUser/ResponseContent stay EMPTY by construction (§3.6/R9).
// Every chat call carries the WHOLE msgs history, and context_llm_log is
// un-scoped + has no retention + lives outside the session CASCADE — full bodies
// would lay whole conversations there N-fold, breaking the DELETE promise (§3.3).
// One row per physical attempt (failover provenance: Host = the backend that
// actually answered). Fire-and-forget; a nil pool (unit tests) is a no-op.
// MW11 (design/05 §4.4b stream row): waitMs is the attempt's lease wait —
// persisted via pointer, 0 is a real measurement (pass-through admission,
// B-R4) — and class is the caller-bound admission class (constant
// interactive on this engine). No dispatch_abort here by the class
// invariant: the dispatcher never cancels interactive leases (I-D1).
//
// rerun marks the run without thinking that repeats a step cut in the
// thinking (runStream): metadata.thinking_rerun, so the two rows of such a
// step can be told apart. callID is the run's call archive id (none: ""),
// stamped as metadata.call_id.
//
// hf is the turn's FloorCheck when it was not ok (withHistoryFloor): the
// row carries it as metadata.history_floor when row b does not take that
// floor, or when the floor could not be read.
//
// rep is what the row's window took out of the messages (fitRow), counted as
// metadata.promptguard_dropped like every other pass's.
func (e *Engine) recordLLM(sessID, apiKeyID, callID string, required backends.Sensitivity, b backends.Backend, model string, attempt, iter int, elapsed time.Duration, waitMs int64, class dispatch.Class, res *llm.StreamResult, err error, rerun bool, hf *FloorCheck, rep promptguard.Report) {
	entry := llmlog.Entry{
		Pipeline:            "web-chat",
		Model:               model,
		Host:                b.Host,
		Duration:            elapsed,
		Err:                 err,
		BackendName:         b.Name,
		BackendTrust:        string(b.Trust),
		BackendLocality:     b.Locality,
		RequiredSensitivity: string(required),
		Attempt:             attempt,
		APIKeyID:            apiKeyID,
		QueueWaitMs:         &waitMs,
		DispatchClass:       class.String(),
		Metadata:            map[string]any{"session_id": sessID, "iteration": iter},
	}
	if rerun {
		entry.Metadata["thinking_rerun"] = true
	}
	llm.StampBudget(&entry, rep)
	// The bridge from the run's call archive row (#680 layer 2).
	if callID != "" {
		entry.Metadata["call_id"] = callID
	}
	if hf != nil && (hf.State == FloorUnreadable || !b.Trust.Allows(hf.Floor)) {
		entry.Metadata["history_floor"] = hf
	}
	if res != nil {
		entry.PromptTokens = res.PromptTokens
		entry.CompletionTokens = res.CompletionTokens
		entry.Metadata["tool_calls"] = len(res.ToolCalls)
		// The non-streaming funnel's provenance, row for row: cost_usd and the
		// served model (openrouter-class only — the tenant cost budget sums
		// this column, so a chat turn on OpenRouter counts against it like
		// any synthesis call), provider_request_id, and the anthropic wire's
		// prompt-cache counters.
		llm.ApplyStreamTelemetry(&entry, res)
	}
	recordEntry(e.pool, entry)
}

// budgetFor is a run's output limit on row b once a run cut in the
// thinking spent tokens of the turn (runStream): tokenClamp of what the
// turn's budget has left; false when nothing is left. A call without a
// budget (budgetLeft ≤ 0: the closing call) keeps tokenClamp's limit.
func (e *Engine) budgetFor(b backends.Backend, budgetLeft, spent int) (int, bool) {
	if spent == 0 || budgetLeft <= 0 {
		return e.tokenClamp(b, budgetLeft), true
	}
	if budgetLeft-spent <= 0 {
		return 0, false
	}
	return e.tokenClamp(b, budgetLeft-spent), true
}

// outputCeiling is the bound over an output cap the row pins in its
// extra_body, which replaces budgetFor's limit on the wire (issue #631,
// llm.Options.OutputCeiling): what the turn's budget has left once a part of
// it is spent, by the iterations before or by a run cut in the thinking. 0,
// no bound: nothing of the budget is spent yet, or the call has none (the
// closing call) — the row's pin then goes out as written, also above
// cfg.MaxTokens.
func (e *Engine) outputCeiling(budgetLeft, spent int) int {
	left := budgetLeft - spent
	if budgetLeft <= 0 || left >= e.cfg.CompletionBudget {
		return 0
	}
	return left
}

func (e *Engine) tokenClamp(b backends.Backend, budgetLeft int) int {
	v := e.cfg.MaxTokens
	if bm := b.ChatMaxTokens(); bm > 0 && bm < v {
		v = bm
	}
	if budgetLeft > 0 && budgetLeft < v {
		v = budgetLeft
	}
	if v < 1 {
		v = 1
	}
	return v
}

// chatOptions builds the stream call's Options from the chat role's
// model_map params. Deliberately NOT applyModelParams: the harness owns
// NumPredict (tokenClamp) and the think toggle (buildStreamBody's
// reasoning-off doctrine), so only the keys the stream wires read are
// honoured — temperature/top_p for the openai wire, effort for the anthropic
// wire (resolveAnthropicEffort reads Options.Extra["effort"], the same slot
// applyModelParams fills on the non-stream path, so a row's params.effort
// means the same thing on both paths).
//
// The thinking stage is the row's for the caller web-chat (thinking.callers,
// Options.ApplyThinking) — not the chat role's: the /v1 gateway and the
// recording translation share the role and keep their own.
func (e *Engine) chatOptions(b backends.Backend, numPredict int) llm.Options {
	opts := llm.Options{Temperature: 0.7, NumPredict: numPredict, Caller: "web-chat"} // the pipeline recordLLM logs under
	opts.ApplyThinking(b.ModelFor("chat"))
	if spec := b.ModelFor("chat"); spec.Params != nil {
		if t, ok := spec.Params["temperature"].(float64); ok {
			opts.Temperature = t
		}
		if tp, ok := spec.Params["top_p"].(float64); ok {
			opts.TopP = tp
		}
		if eff, ok := spec.Params["effort"].(string); ok && eff != "" {
			opts.Extra = map[string]any{"effort": eff}
		}
	}
	return opts
}

// historyWindow converts stored messages to wire form within the char
// budget: older tool contents condense to 400 chars, then oldest messages
// drop, and any orphaned leading tool/assistant message is trimmed so the
// first history turn starts on a user message (the Qwen template tolerates
// the tail, not the head). It also returns what the call archive keeps of it
// (#680 layer 2): the index of the first stored message the window keeps
// (the ones before it are left out) and whether it condensed. The window is
// decided on the contents' lengths and rendered by renderHistory from the
// messages it keeps and that flag, which is all a later render needs: the
// condensing cuts every tool message but the last one of the whole history
// (the last one kept), and the drops only take messages from the front.
func (e *Engine) historyWindow(msgs []store.ChatMessage) (wire []llm.ChatMsg, from int, condensed bool) {
	budget := e.cfg.HistoryBudgetChars
	total := 0
	for _, m := range msgs {
		total += len(m.Content)
	}
	if budget <= 0 || total <= budget {
		return renderHistory(msgs, false), 0, false
	}
	size := make([]int, len(msgs))
	total = 0
	for i, m := range msgs {
		size[i] = len(m.Content)
		if i < len(msgs)-1 && m.Role == "tool" {
			size[i] = len(condense(m.Content))
		}
		total += size[i]
	}
	for len(msgs)-from > 1 && total > budget {
		total -= size[from]
		from++
	}
	for len(msgs)-from > 1 && msgs[from].Role != "user" {
		from++
	}
	return renderHistory(msgs[from:], true), from, true
}

// condense cuts a tool content to 400 runes and marks the cut.
func condense(content string) string {
	if r := []rune(content); len(r) > 400 {
		return string(r[:400]) + "…"
	}
	return content
}

// renderHistory renders the history window from the stored messages it kept
// and whether it condensed (historyWindow): every tool message but the last
// one cut by condense.
func renderHistory(kept []store.ChatMessage, condensed bool) []llm.ChatMsg {
	wire := make([]llm.ChatMsg, len(kept))
	for i, m := range kept {
		wire[i] = toWire(m)
		if condensed && i < len(kept)-1 && m.Role == "tool" {
			wire[i].Content = condense(m.Content)
		}
	}
	return wire
}

// systemPromptFor is the system prompt of a turn whose clock read clock, in
// the zone named timezone (UTC when the name does not load), with the
// staging tools or without: a pure function of its inputs, so the call
// archive's inputs render it again (#680 layer 2).
func systemPromptFor(clock time.Time, timezone string, staged bool) string {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		loc = time.UTC
	}
	today := clock.In(loc).Format("2006-01-02")
	storeLine := ""
	access := "read-only tool access"
	if staged {
		access = "tool access"
		storeLine = "\n- ctx_store: save a NEW knowledge block. The write is STAGED, never immediate: the user must approve a confirmation card in the UI. After staging, ask the user to confirm or dismiss the card; never call ctx_store twice for the same content." +
			"\n- ctx_update: change an EXISTING block (partial: only passed fields change). Also STAGED behind a confirmation card; if the block changes before the user confirms, the confirmation is rejected — re-stage then. Never call ctx_update twice for the same change."
	}
	return fmt.Sprintf(`You are the ctx assistant with %s to the user's knowledge store.
Today is %s (%s). Answer in the user's language.
- ctx_query: hybrid retrieval for content questions — returns ranked blocks with snippets.
- ctx_search: browse/list by keywords, category or tags (titles + previews).
- ctx_get: read one full block by id (or unique id prefix).
- ctx_recent: list recently saved/updated blocks.%s
Cite used blocks inline as [title](ctx:<id>). If retrieval finds nothing relevant, say so instead of guessing. Never invent block ids.`, access, today, timezone, storeLine)
}

func toWire(m store.ChatMessage) llm.ChatMsg {
	w := llm.ChatMsg{Role: m.Role, Content: m.Content, ToolCallID: m.ToolCallID}
	if len(m.ToolCalls) > 0 {
		var tcs []llm.ToolCall
		if err := json.Unmarshal(m.ToolCalls, &tcs); err == nil {
			w.ToolCalls = tcs
		}
	}
	return w
}

func marshalToolCalls(tcs []llm.ToolCall) []byte {
	if len(tcs) == 0 {
		return nil
	}
	b, err := json.Marshal(tcs)
	if err != nil {
		return nil
	}
	return b
}

func normalizeSens(s backends.Sensitivity) backends.Sensitivity {
	if !backends.ValidSensitivity(s) {
		return backends.SensCredentials
	}
	return s
}

func doneReason(finish string) string {
	if finish == "" {
		return "stop"
	}
	return finish
}

func intPtr(v int) *int { return &v }

// windowMeta is the window of row b, the num_ctx it declares, as the
// metadata "window" of the backend event and of a stored answer: the
// status line of the web chat reads the prompt's tokens against it. nil
// for a row that declares none.
func windowMeta(b backends.Backend) map[string]any {
	if b.NumCtx <= 0 {
		return nil
	}
	return map[string]any{"window": b.NumCtx}
}

// PoolProvider is the production BackendProvider over the F3 pool.
type PoolProvider struct {
	pool  *backends.Pool
	quota *backends.QuotaAccountant
}

// NewPoolProvider wraps the pool and the process-wide quota accountant.
// Chain-time exclusion is the eject disable-profile (092), applied inside
// Pool.Chain — no provider-level input. A nil quota (tests) skips the gate.
func NewPoolProvider(pool *backends.Pool, quota *backends.QuotaAccountant) *PoolProvider {
	return &PoolProvider{pool: pool, quota: quota}
}

// ChatChain returns the trust-ordered chat chain for the required sensitivity,
// bounded to the caller tenant's visible backends (04-W2/T34) and gated by the
// tenant's quota exactly like the synthesis path (T36; GHSA 2026-10-31 §4 —
// the chat path used to skip the gate, so any member key could keep spending
// past its tenant's budget): the call budget and a cost budget under block
// return *ErrQuotaExceeded, external_off drops external backends, and a chain
// that degrade leaves empty is *ErrNoEligibleBackend. The gate runs per chain
// resolution, i.e. per model call of a turn, against the cached spend.
func (p *PoolProvider) ChatChain(_ context.Context, required backends.Sensitivity, tenant string) ([]backends.Backend, error) {
	chain, err := p.pool.Chain(backends.RoleChat, required, tenant)
	if err != nil || p.quota == nil {
		return chain, err
	}
	gated, qerr := p.quota.Gate(tenant, chain)
	if qerr != nil {
		return nil, qerr
	}
	if len(gated) == 0 {
		return nil, &backends.ErrNoEligibleBackend{
			Role: backends.RoleChat, Required: required,
			Excluded: []backends.ExclusionReason{{Backend: "*", Reason: "quota: external budget exhausted, no local backend"}},
		}
	}
	return gated, nil
}

var _ BusyHinter = (*PoolProvider)(nil)

// HintBusy is the BusyHinter of the production provider: the busy hint on
// the pool's row (a busy answer is no failure — no streak, no cooldown).
func (p *PoolProvider) HintBusy(backendID string, retryAfter time.Duration) {
	p.pool.ReportFailure(backendID, backends.ClassBusy, retryAfter)
}

var _ KeyHinter = (*PoolProvider)(nil)

// HintKeyUnresolved is the KeyHinter of the production provider: the pool
// reloads for the row's key (one reload at a time, backends.ReloadForKey).
func (p *PoolProvider) HintKeyUnresolved(backendID string) {
	p.pool.ReloadForKey(backendID)
}

package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptrace"
	"slices"
	"sync"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/llmlog"
	"github.com/GottZ/ctx/internal/promptguard"
	"github.com/GottZ/ctx/internal/prompts"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Admission is the chat chain walk's name for dispatch.Admission — see there
// for the class/principal doctrine (MW3/MW4). It is a defined type, not an
// alias, because Acquire below belongs to the chat walk: it carries the
// admission-anchored deadline hint the embed walk deliberately omits, and it
// names llm in the nil-admitter error. Go allows methods only in the package
// that defines the type; the struct shape itself lives in dispatch and is
// therefore identical to the embed sequence's Admission by construction, not
// by two declarations kept in step by hand.
type Admission dispatch.Admission

// Acquire leases one attempt on the backend's physical origin (per attempt,
// after chain resolution — I-D1). The deadline hint travels admission-
// anchored (Request.DeadlineIn, rule V1: the wire deadline is
// admission+timeout — an enqueue-anchored absolute hint would underestimate
// the reap reference by the wait time). Exported since MW5: the stream
// engine (chat.runStream, N2) and the cross-encoder rerank
// (rrf.RerankCrossEncoder, N4) share the exact acquire form of the
// non-stream chain walk instead of growing drift copies. It is AcquireWith
// without options — the in-house form.
func (a Admission) Acquire(ctx context.Context, b *backends.Backend, role string, timeout time.Duration) (*dispatch.Lease, context.Context, error) {
	return a.admit(ctx, b, role, timeout, AdmitOptions{}, doorBlocking)
}

// AdmitOptions are the per-request admission inputs of the external doors
// (masterplan K21, wave A03-W17): the caller's own wait budget (MaxWait,
// Ctx-Max-Wait-Ms), the serve-by time (ServeBy) and the engine parallelism
// of the request (Weight — chat n, embedding inputs of the sub-block, rerank
// documents). The /v1 planner sets them (A03-W8); the dispatcher reads them
// for the external class only (MaxWait/ServeBy can only shorten
// dispatch.external_max_wait, a continuation reads neither) — see
// dispatch.Request. The zero value is "not set" everywhere. Stream marks a
// streamed request (A03-W10): the dispatcher picks the abort_settle_ms field
// of a settle by it (dispatch.Request.Stream).
type AdmitOptions struct {
	MaxWait time.Duration
	ServeBy time.Time
	Weight  int
	Stream  bool
}

// ErrNoTryAdmitter is TryAcquire's answer when the admitter has no
// non-blocking door (dispatch.TryAdmitter) — a wiring defect, refused before
// any acquire and wrapped in AdmissionError (terminal for the walk). Never a
// silent fallback onto the blocking Acquire: that would add a second wait
// point to a request whose one wait point already passed (design/02 §4.11.1
// L5).
var ErrNoTryAdmitter = errors.New("llm: dispatch admitter without a non-blocking door")

// AcquireWith is Acquire with the request's AdmitOptions — the ONE blocking
// wait point of a /v1 request (the walk's First, design/02 §4.11.1: the wait
// budget lives in the dispatcher).
func (a Admission) AcquireWith(ctx context.Context, b *backends.Backend, role string, timeout time.Duration, opts AdmitOptions) (*dispatch.Lease, context.Context, error) {
	return a.admit(ctx, b, role, timeout, opts, doorBlocking)
}

// TryAcquire is the non-blocking door (the walk's Next, attempt ≥ 2 after a
// failover — design/02 §4.11.1): admitted at once or dispatch.ErrWouldBlock
// at once (no rejection — the 429 mapping is the planner's), never a wait.
// The admitter must offer dispatch.TryAdmitter; without it the answer is
// ErrNoTryAdmitter and no acquire happens.
func (a Admission) TryAcquire(ctx context.Context, b *backends.Backend, role string, timeout time.Duration, opts AdmitOptions) (*dispatch.Lease, context.Context, error) {
	return a.admit(ctx, b, role, timeout, opts, doorTry)
}

// Continue is the continuation door (masterplan K21): the next sub-block of
// the same attempt after its earlier sub-block's lease was released — a
// blocking acquire with Request.Continuation, which the dispatcher serves at
// the head of the external class without cap ladder or wait budget. Only
// after a First lease of the same request (the planner's census, A03-W8).
func (a Admission) Continue(ctx context.Context, b *backends.Backend, role string, timeout time.Duration, opts AdmitOptions) (*dispatch.Lease, context.Context, error) {
	return a.admit(ctx, b, role, timeout, opts, doorContinue)
}

// admitDoor selects the dispatcher door of one admit call.
type admitDoor uint8

const (
	doorBlocking admitDoor = iota
	doorTry
	doorContinue
)

// admit is the one body of the four doors: the same Request form and the
// same AdmissionError hull with the K9 telemetry payload.
func (a Admission) admit(ctx context.Context, b *backends.Backend, role string, timeout time.Duration, opts AdmitOptions, door admitDoor) (*dispatch.Lease, context.Context, error) {
	if a.Admitter == nil {
		return nil, nil, &AdmissionError{Err: fmt.Errorf("llm: %s call site without dispatch admitter (I-D1)", role)}
	}
	var try dispatch.TryAdmitter
	if door == doorTry {
		var ok bool
		if try, ok = a.Admitter.(dispatch.TryAdmitter); !ok {
			return nil, nil, &AdmissionError{Err: fmt.Errorf("%w: %T (role %s)", ErrNoTryAdmitter, a.Admitter, role)}
		}
	}
	req := dispatch.Request{
		Target:       dispatch.Target{Origin: b.Host}, // Acquire normalizes defensively (design/01 §4.3)
		Class:        a.Class,
		Role:         role,
		DeadlineIn:   timeout,
		Weight:       opts.Weight,
		MaxWait:      opts.MaxWait,
		ServeBy:      opts.ServeBy,
		Continuation: door == doorContinue,
		Stream:       opts.Stream,
	}
	enqueued := time.Now()
	var (
		lease  *dispatch.Lease
		runCtx context.Context
		err    error
	)
	if try != nil {
		lease, runCtx, err = try.TryAcquire(ctx, req)
	} else {
		lease, runCtx, err = a.Admitter.Acquire(ctx, req)
	}
	if err != nil {
		// K9 telemetry payload (MW10): the rejected target and the futile
		// wait travel with the error so the rejection line can attribute
		// them (design/05 §3.2 — backend_name = target of the failed
		// acquire, queue_wait_ms = time wasted waiting).
		return nil, nil, &AdmissionError{
			Err:     err,
			Backend: b.Name,
			Host:    b.Host,
			WaitMs:  time.Since(enqueued).Milliseconds(),
		}
	}
	return lease, runCtx, nil
}

// AcquireAt leases step i of a chain walk (balance.md): the members of
// chain[i]'s group (backends.Balanced — same priority, model under role and
// scope, rows that sit out left aside, ranked by the affinity key ctx
// carries) are the candidates of one dispatch.AcquireAmong, each with its
// own admission-anchored deadline timeoutOf(row); the admitted member is
// moved to chain[i] (backends.MoveTo). A group of one is Acquire itself.
// chain must be the walk's own copy; usable is the walk's rule for a row it
// would attempt at all.
func (a Admission) AcquireAt(ctx context.Context, chain []backends.Backend, i int, role string,
	usable func(*backends.Backend) bool, timeoutOf func(*backends.Backend) time.Duration,
) (*dispatch.Lease, context.Context, error) {
	return a.admitAt(ctx, chain, i, role, usable, func(b *backends.Backend) (time.Duration, AdmitOptions) {
		return timeoutOf(b), AdmitOptions{}
	}, doorBlocking)
}

// AcquireWithAt is AcquireAt with per-row AdmitOptions (the /v1 First door:
// a row's weight plan depends on its target's capacity).
func (a Admission) AcquireWithAt(ctx context.Context, chain []backends.Backend, i int, role string,
	usable func(*backends.Backend) bool, termsOf func(*backends.Backend) (time.Duration, AdmitOptions),
) (*dispatch.Lease, context.Context, error) {
	return a.admitAt(ctx, chain, i, role, usable, termsOf, doorBlocking)
}

// TryAcquireAt is the non-blocking AcquireWithAt (the /v1 Next door):
// admitted on a member with a free unit at once, else ErrWouldBlock.
func (a Admission) TryAcquireAt(ctx context.Context, chain []backends.Backend, i int, role string,
	usable func(*backends.Backend) bool, termsOf func(*backends.Backend) (time.Duration, AdmitOptions),
) (*dispatch.Lease, context.Context, error) {
	return a.admitAt(ctx, chain, i, role, usable, termsOf, doorTry)
}

// admitAt is the one body of the three step doors above.
func (a Admission) admitAt(ctx context.Context, chain []backends.Backend, i int, role string,
	usable func(*backends.Backend) bool, termsOf func(*backends.Backend) (time.Duration, AdmitOptions), door admitDoor,
) (*dispatch.Lease, context.Context, error) {
	members, stages := backends.Balanced(chain, i, role, usable, backends.AffinityFrom(ctx))
	if len(members) == 1 && members[0] == i {
		timeout, opts := termsOf(&chain[i])
		return a.admit(ctx, &chain[i], role, timeout, opts, door)
	}
	if a.Admitter == nil {
		return nil, nil, &AdmissionError{Err: fmt.Errorf("llm: %s call site without dispatch admitter (I-D1)", role)}
	}
	cands := make([]dispatch.Candidate, len(members))
	for k, j := range members {
		timeout, opts := termsOf(&chain[j])
		cands[k] = dispatch.Candidate{Stage: stages[k], Request: dispatch.Request{
			Target:     dispatch.Target{Origin: chain[j].Host},
			Class:      a.Class,
			Role:       role,
			DeadlineIn: timeout,
			Weight:     opts.Weight,
			MaxWait:    opts.MaxWait,
			ServeBy:    opts.ServeBy,
			Stream:     opts.Stream,
		}}
	}
	enqueued := time.Now()
	var (
		k      int
		lease  *dispatch.Lease
		runCtx context.Context
		err    error
	)
	if door == doorTry {
		try, ok := a.Admitter.(dispatch.TryAdmitter)
		if !ok {
			return nil, nil, &AdmissionError{Err: fmt.Errorf("%w: %T (role %s)", ErrNoTryAdmitter, a.Admitter, role)}
		}
		k, lease, runCtx, err = dispatch.TryAcquireAmong(ctx, try, cands)
	} else {
		k, lease, runCtx, err = dispatch.AcquireAmong(ctx, a.Admitter, cands)
	}
	if err != nil {
		b := &chain[members[max(k, 0)]]
		return nil, nil, &AdmissionError{Err: err, Backend: b.Name, Host: b.Host, WaitMs: time.Since(enqueued).Milliseconds()}
	}
	backends.MoveTo(chain, members[k], i)
	return lease, runCtx, nil
}

// AdmissionError marks a chain walk ended by a failed Acquire — see
// dispatch.AdmissionError for the acquire-error doctrine (design/01 §4.3)
// and the K9 telemetry payload. The embed sequence raises the SAME type, so
// the rejection line needs one extraction branch, not one per family.
type AdmissionError = dispatch.AdmissionError

// IsAdmissionError reports whether err is a chain walk ended by a failed
// acquire (no wire contact of its own) — the ONE check point for the
// telemetry sites honoring the no-llmlog-line doctrine.
func IsAdmissionError(err error) bool { return dispatch.IsAdmissionError(err) }

// ChainAttempt is the chat walk's name for llmlog.WireAttempt — one tried
// backend in the row's metadata.chain. The embed sequence names the same
// type, which is what keeps the persisted chain vocabulary single.
type ChainAttempt = llmlog.WireAttempt

// ReportFunc feeds attempt outcomes back into the pool's health state — see
// backends.ReportFunc. llm stays free of pool state and takes it as a
// parameter.
type ReportFunc = backends.ReportFunc

// ChatFunc is the wire call one chain attempt makes. The backend arrives
// fully resolved for the role: Model from ModelFor, Think/Options merged from
// ModelSpec.Params, NumCtx from the row. ChatChainVia callers inject their
// own transport (the dream package routes through its chatJSON test seam);
// ChatChain binds the production chatWithFormat path.
type ChatFunc func(ctx context.Context, b backends.Backend, systemPrompt, userPrompt string, opts Options, timeout time.Duration) (*ChatResponse, error)

// ChatChain tries the chain in order: per attempt its own role timeout
// (httpx.DoRetryOnce stays INSIDE the attempt — transport blip on the same
// connection), Classify decides continuation, the parent context aborts
// immediately. Returns the ANSWERING backend for llmlog provenance plus all
// attempts for metadata.chain.
//
// Per backend, the request derives from the row: ModelFor(role) names the
// model, ModelSpec.Params merge field-wise over the role's code-default
// options (think included), NumCtx comes from the row. defTimeout is the
// role's code default when the row carries no timeouts entry (synthesis 60s,
// translate/temporal 15s — the P2 hardcoded ChatTimeout generalized in P3).
func ChatChain(ctx context.Context, chain []backends.Backend, role string,
	systemPrompt, userPrompt string, baseOpts Options, format string,
	defTimeout time.Duration, report ReportFunc, adm Admission,
) (*ChatResponse, *backends.Backend, []ChainAttempt, error) {
	return ChatChainVia(ctx, func(ctx context.Context, b backends.Backend, sys, usr string, opts Options, timeout time.Duration) (*ChatResponse, error) {
		return chatWithFormat(ctx, b, sys, usr, opts, format, timeout)
	}, chain, role, systemPrompt, userPrompt, baseOpts, defTimeout, report, adm)
}

// ChatChainVia is ChatChain with an injected wire call (G28: the dream
// package walks its chains through the chatJSON test seam). The attempt loop
// — model resolution, params merge, Classify-driven continuation, health
// reporting — lives ONLY here so the failover error doctrine has one home.
func ChatChainVia(ctx context.Context, call ChatFunc, chain []backends.Backend, role string,
	systemPrompt, userPrompt string, baseOpts Options,
	defTimeout time.Duration, report ReportFunc, adm Admission,
) (*ChatResponse, *backends.Backend, []ChainAttempt, error) {
	if len(chain) == 0 {
		return nil, nil, nil, fmt.Errorf("llm: chain for role %q is empty", role)
	}
	if defTimeout <= 0 {
		defTimeout = ChatTimeout
	}

	var attempts []ChainAttempt
	var lastErr error
	// The walk may move a row forward (equal-priority balance, AcquireAt):
	// it walks its own copy, never the caller's slice.
	chain = slices.Clone(chain)
	usable := func(b *backends.Backend) bool { return b.ModelFor(role).Model != "" }
	timeoutOf := func(b *backends.Backend) time.Duration { return b.TimeoutFor(role, defTimeout) }
	// How the walk goes on after a failed attempt — the class's Next, and
	// after a busy answer the busy rule over the rest (backends.Onward,
	// F-W10). The rest can shrink: the loop reads len(chain) every step.
	onward := backends.NewOnward(role, adm.Class)
	for i := 0; i < len(chain); i++ {
		if !usable(&chain[i]) {
			// Validation guarantees coverage; a row edited via psql can
			// still miss it. Skip — a model-less attempt cannot succeed.
			slog.Error("llm: chain backend has no model for role — skipping",
				"backend", chain[i].Name, "role", role)
			attempts = append(attempts, ChainAttempt{Backend: chain[i].Name, Class: "no_model"})
			continue
		}

		// MW3 admission: one lease per attempt on the attempt's physical
		// origin, acquired immediately before the wire call (design/01 §4.6
		// N1); the resolved timeout doubles as the admission-anchored
		// deadline hint. Among equal rows the dispatcher picks the member,
		// which then stands at chain[i] (AcquireAt, balance.md). A failed
		// acquire ends the walk terminally per the AdmissionError doctrine —
		// the continue/Classify machinery below never sees it.
		lease, runCtx, admErr := adm.AcquireAt(ctx, chain, i, role, usable, timeoutOf)
		if admErr != nil {
			return nil, nil, attempts, admErr
		}
		b := &chain[i]
		spec := b.ModelFor(role)

		resolved := *b // copy: never mutate the pool snapshot
		opts, think := applyModelParams(baseOpts, spec.Params, &resolved)
		resolved.Model = b.SentChatModel(spec)
		resolved.Think = thinkModeOf(think)
		// The caller's thinking stage on THIS row (its thinking.callers):
		// rows of one chain write a stage differently, or not at all.
		opts.ApplyThinking(spec)
		// The prompt THIS row gets: the variant its entry picks for the
		// call's body (opts.Variants), else the call's own — a fallback to a
		// row without a pick sends that row the body, not the variant.
		system, user, variant := opts.Variants.pick(spec, systemPrompt, userPrompt)
		timeout := timeoutOf(b)

		// Lease wait of THIS attempt (admitted − enqueued, the single
		// queue_wait_ms source — design/05 §3.2). Captured before the wire
		// call; the pass-through state yields a real 0.
		waitMs := lease.WaitDur().Milliseconds()

		// The call archive (#677): a call whose site set a call context
		// gets the attempt's row and decode options next to it — what the
		// recorder at httpx.DoRetryOnce stores with the wire, and what an
		// answer needs to be decoded again the same way.
		callCtx := runCtx
		if callarchive.CallFrom(ctx) != nil {
			att := &callarchive.Attempt{
				Backend: b.Name, Index: i, ProviderClass: b.ProviderClass,
				Model: resolved.Model, Decode: opts.archiveDecode(variant),
			}
			// The variant this row sends is the attempt's prompt identity in
			// the archive, with the variant's own version — as
			// StampSentVariant makes it the llmlog row's; a row without a
			// pick sends the body and its row carries the call's identity.
			if variant != "" {
				att.PromptID, att.PromptVariant = opts.Variants.ID, variant
				if ident, ok := prompts.LookupVariant(opts.Variants.ID, variant); ok {
					att.PromptID, att.PromptVersion, att.PromptVariant = ident.ID, ident.Version, ident.Variant
				}
			}
			callCtx = callarchive.WithAttempt(runCtx, att)
		}
		var asked askTrace
		callCtx = httptrace.WithClientTrace(callCtx, asked.trace())

		start := time.Now()
		resp, err := func() (*ChatResponse, error) {
			// defer is the only allowed release form (B1: panic-safe).
			defer lease.Release()
			resp, err := call(callCtx, resolved, system, user, opts, timeout)
			if resp != nil {
				// MW22 meter feed: backend-reported usage in the llmlog
				// dimensions, booked into the fairness window at Release.
				lease.ReportUsage(dispatch.Usage{PromptTokens: resp.PromptTokens, CompletionTokens: resp.EvalCount})
			}
			return resp, err
		}()
		elapsed := time.Since(start)
		attempt := ChainAttempt{
			Backend: b.Name, Class: "ok", Ms: elapsed.Milliseconds(), WaitMs: waitMs, PromptVariant: variant,
			Status: statusOf(err),
		}
		attempt.Sent, attempt.Dropped = asked.read()

		if err == nil {
			attempts = append(attempts, attempt)
			if resp != nil {
				resp.PromptVariant = variant
				resp.OutputCap = outputCap(opts, &resolved)
			}
			if report != nil {
				report(b.ID, backends.ClassOK, 0)
			}
			if i > 0 {
				slog.Info("llm: chain served by non-primary backend",
					"role", role, "backend", b.Name, "attempt", i+1,
					"duration", elapsed.Round(time.Millisecond))
			}
			return resp, b, attempts, nil
		}

		// §4.4c abort rule (MW10, design/05 — BEFORE the generic Classify):
		// a dispatcher-canceled attempt (cause ErrPreempted/ErrReaped on the
		// lease's runCtx) is TERMINAL — no class.Next() failover onto
		// following links (a preempted background prompt must never spill
		// toward openrouter through a scheduling decision) and no report()
		// (the pool health state is shared with interactive; a preempt/reap
		// must not cooldown the target, B-R9). The attempt carries the abort
		// kind instead of the generic "canceled". Classify's own
		// context.Canceled match would only cover an UNwrapped cause — this
		// rule is errors.Is over context.Cause and therefore wrap-safe.
		if abort := llmlog.AbortClass(runCtx); abort != "" {
			attempt.Class = abort
			attempts = append(attempts, attempt)
			slog.Warn("llm: chain attempt aborted by dispatcher", "role", role,
				"backend", b.Name, "attempt", i+1, "abort", abort, "error", err)
			return nil, nil, attempts, err
		}

		class := b.Classify(err)
		attempt.Class = class.String()
		attempts = append(attempts, attempt)
		lastErr = err
		if report != nil && class.Reports() {
			report(b.ID, class, retryAfterOf(err))
		}
		// Full error (URLs, provider bodies) goes to slog only.
		slog.Warn("llm: chain attempt failed", "role", role, "backend", b.Name,
			"attempt", i+1, "class", class.String(), "error", err)

		if ctx.Err() != nil {
			// Request canceled / parent deadline: stop immediately
			// (today's semantics — the caller's time budget is spent).
			return nil, nil, attempts, lastErr
		}
		// STOP classes: 500 (the server RAN the request — often
		// deterministic per prompt, the doctrine anchor) and the attempt
		// timeout (slow-but-alive is not down); after busy the rest the
		// busy rule keeps (nothing kept: the walk runs out, and Exhausted
		// below ends it with the peer-busy refusal).
		var stop error
		if chain, stop = onward.After(chain, i, class, err); stop != nil {
			return nil, nil, attempts, stop
		}
	}
	return nil, nil, attempts, onward.Exhausted(fmt.Errorf("llm: chain exhausted for role %q: %w", role, lastErr))
}

// applyDispatchTelemetry derives the MW10 telemetry columns of one llmlog
// row from a chain walk's attempts (design/05 §3.2/§4.4a/§4.4b, shared by
// ChainCall.Do and Synthesize — one derivation, no duplicate code). The
// row-defining attempt is the LAST wire attempt: the answering one on
// success (the walk returns immediately), the last tried on full failure —
// consistent with the row's backend_name attribution. Entry.Duration becomes
// that attempt's wire elapsed (§4.4a duration fix: the old chain-walk span
// contained every lease wait of every attempt and would double-count
// queue_wait_ms under enforcement — exactly in the state the telemetry is
// meant to measure). QueueWaitMs keeps 0 as a real measurement (B-R4).
// "no_model" pseudo-attempts (no lease, no wire) never define the row; a
// walk with ONLY those leaves QueueWaitMs nil and Duration zero.
func applyDispatchTelemetry(entry *llmlog.Entry, attempts []ChainAttempt, class dispatch.Class) {
	entry.DispatchClass = class.String()
	for i := len(attempts) - 1; i >= 0; i-- {
		a := attempts[i]
		if a.Class == "no_model" {
			continue
		}
		entry.Duration = time.Duration(a.Ms) * time.Millisecond
		w := a.WaitMs
		entry.QueueWaitMs = &w
		if a.Class == llmlog.AbortPreempted || a.Class == llmlog.AbortReaped {
			entry.DispatchAbort = a.Class
		}
		return
	}
}

// rejectionEntry builds the ONE K9 rejection telemetry line (MW10,
// design/05 §3.2 — the narrow exception to the acquire-error doctrine of
// design/01 §4.3): a never-admitted BACKGROUND acquire that expired while
// waiting (acquire_expired) or bounced off the full background queue
// (queue_full) persists its futile wait. Without it, starvation under
// permanent interactive demand would produce exactly zero rows and every
// p95 would measure survivors only (survivorship bias, design/05 §6).
// Everything else stays doctrine: no attempt, no Classify, no health
// report, terminal. ok==false for every case that writes nothing:
// interactive rejections (cap ladder — the error goes to the caller, the
// class invariant keeps scheduler traces out of tenant-visible rows) and
// parent cancels (shutdown/dream-off are lifecycle, not admission verdicts).
// Since MW11 the embed walk's rejections are recognized too — both families
// raise dispatch.AdmissionError, so the K9 line has ONE shape regardless of
// which pipeline family was rejected and needs ONE extraction branch.
func rejectionEntry(pipeline string, err error, class dispatch.Class) (llmlog.Entry, bool) {
	if class != dispatch.ClassBackground {
		return llmlog.Entry{}, false
	}
	var abort string
	switch {
	case errors.Is(err, dispatch.ErrQueueFull):
		abort = llmlog.AbortQueueFull
	case errors.Is(err, context.DeadlineExceeded):
		abort = llmlog.AbortAcquireExpired
	default:
		return llmlog.Entry{}, false
	}
	// A rejection without acquire provenance carries no target and no futile
	// wait — nothing worth attributing, so it writes nothing (the branch the
	// bare-sentinel cases in TestRejectionEntry pin).
	var ae *AdmissionError
	if !errors.As(err, &ae) {
		return llmlog.Entry{}, false
	}
	host, backend, w := ae.Host, ae.Backend, ae.WaitMs
	return llmlog.Entry{
		Pipeline:      pipeline,
		Host:          host,
		BackendName:   backend,
		Err:           err,
		QueueWaitMs:   &w,
		DispatchClass: class.String(),
		DispatchAbort: abort,
		NoWireCall:    true, // no physical call — duration_ms stays NULL
	}, true
}

// RecordRejection persists the K9 rejection line (async, fire-and-forget
// like every llmlog write). Safe on every acquire-failure path — the
// non-line cases are filtered inside rejectionEntry. Exported since MW11:
// the background embed call sites (scheduler backfill, dream keyword
// embeds) hook their never-admitted acquires here — EmbedChain's wired
// flag stays false on that path, so their regular llmlog gate writes
// nothing and starvation would otherwise be invisible.
func RecordRejection(db *pgxpool.Pool, pipeline string, err error, class dispatch.Class) {
	if entry, ok := rejectionEntry(pipeline, err, class); ok {
		llmlog.Record(db, entry)
	}
}

// ApplyDispatchOutcome is the dispatch-outcome funnel for SELF-LOGGING
// pipelines — call sites that build and defer-Record their own llmlog entry
// (the five dream chat pipelines via dream's applyChainTelemetry, design/05
// §4.4b: ONE place, five pipelines). Two halves:
//
//   - Walk reached the wire (or failed without an admission error): the
//     MW10 column derivation from the row-defining attempt, identical to
//     ChainCall.Do (applyDispatchTelemetry).
//   - Walk ended by a NEVER-ADMITTED acquire (no wire contact): the entry
//     must not persist as a wire-shaped error row (acquire-error doctrine
//     design/01 §4.3 — closes the MW3 gap where the sites' deferred Record
//     fired anyway). A background queue_full/acquire_expired rejection
//     REPLACES the entry with the uniform K9 line (bodies dropped, duration
//     NULL); every other admission failure (interactive rejection, parent
//     cancel, nil admitter) BLANKS it — llmlog.Record skips an entry
//     without a pipeline, so the deferred Record becomes a no-op.
func ApplyDispatchOutcome(entry *llmlog.Entry, attempts []ChainAttempt, err error, class dispatch.Class) {
	if err != nil && len(attempts) == 0 && IsAdmissionError(err) {
		if rej, ok := rejectionEntry(entry.Pipeline, err, class); ok {
			*entry = rej
		} else {
			*entry = llmlog.Entry{}
		}
		return
	}
	applyDispatchTelemetry(entry, attempts, class)
}

// StampServed writes the provenance of the backend that ACTUALLY answered onto
// the llmlog row: the role-resolved model, host, name, trust and locality. The
// model is resolved per ROLE (ModelFor), never taken from Backend.Model — a
// fallback tuple inherits the primary's model there, which would log a name the
// caller never reached.
//
// A nil backend leaves the row untouched: no wire contact means no provenance,
// and the columns stay NULL exactly as the hand-written blocks left them.
// Caller policy (ChainCall.OnServed, synthesize's returned model name) stays
// OUTSIDE — this stamps the row and nothing else.
func StampServed(entry *llmlog.Entry, role string, served *backends.Backend) {
	if served == nil {
		return
	}
	entry.Model = served.ModelFor(role).Model
	entry.Host = served.Host
	entry.BackendName = served.Name
	entry.BackendTrust = string(served.Trust)
	entry.BackendLocality = served.Locality
}

// StampServedChat is StampServed for a chat of ctx's own: the model is the one
// the request carried (backends.SentChatModel), which the row's extra_body or
// the entry's params can set. Its cost and its quality belong to that name; the model_map's was one
// its server never saw (#708). A /v1 request the gateway forwards keeps the
// model_map's on the wire, and StampServed.
func StampServedChat(entry *llmlog.Entry, role string, served *backends.Backend) {
	StampServed(entry, role, served)
	if served != nil {
		entry.Model = served.SentChatModel(served.ModelFor(role))
	}
}

// newChainEntry builds the slim llmlog row the three chained call sites share:
// pipeline, walk error, block ids, required class, attempt count and caller
// attribution (T35a/b — background backfill and dream pass "", which nullUUID
// drops to NULL). metadata.chain stays with the CALLER on purpose: the embed
// row writes the key only for a non-empty walk, the two chat rows write it
// unconditionally, so an empty walk persists metadata {} on one path and
// {"chain": null} on the other — a difference in stored JSONB, not in style.
func newChainEntry(pipeline string, err error, blockIDs []string,
	required backends.Sensitivity, attempts []ChainAttempt, apiKeyID string,
) llmlog.Entry {
	return llmlog.Entry{
		Pipeline:            pipeline,
		Err:                 err,
		BlockIDs:            blockIDs,
		RequiredSensitivity: string(required),
		Attempt:             len(attempts),
		APIKeyID:            apiKeyID,
	}
}

// applyModelParams merges ModelSpec.Params field-wise over the code-default
// options and resolves the think toggle (params.think wins over the row's
// legacy Think field). NumCtx always comes from the row.
//
// Options.NumPredictScale is applied LAST, on the merged result: a caller that
// wants a wider output cap for one attempt (dream's bounded cap-hit retry)
// means the cap this attempt will actually send, and that is only known here —
// after a model_map num_predict/max_tokens param has overwritten the caller's
// value. Scaling on the caller side instead would be a no-op on exactly the
// rows that set such a param. resolveMaxOut (autowindow) walks this same
// function, so the window math sees the scaled cap too.
func applyModelParams(base Options, params map[string]any, b *backends.Backend) (Options, *bool) {
	think := b.Think.Ptr()
	if b.NumCtx > 0 {
		base.NumCtx = b.NumCtx
	}
	for k, v := range params {
		switch k {
		case "temperature":
			base.Temperature = toFloat(v, base.Temperature)
		case "top_p":
			base.TopP = toFloat(v, base.TopP)
		case "top_k":
			base.TopK = int(toFloat(v, float64(base.TopK)))
		case "min_p":
			base.MinP = toFloat(v, base.MinP)
		case "repeat_penalty":
			base.RepeatPenalty = toFloat(v, base.RepeatPenalty)
		case "presence_penalty":
			base.PresencePenalty = toFloat(v, base.PresencePenalty)
		case "num_predict", "max_tokens":
			// CapLocked phases (dream keyword extraction) keep their hard
			// budget: a serving row's generous cap for another phase of the
			// same role (dream eval 1200) must not inflate an extraction
			// phase whose degenerate output then burns tokens to the cap and
			// truncates its JSON (prod: BRADES block, 9× "too few (1)").
			// A row that carries both names means max_tokens: the map's order
			// is random, and the cap must not change from call to call.
			if _, both := params["max_tokens"]; both && k == "num_predict" {
				continue
			}
			if !base.CapLocked {
				base.NumPredict = int(toFloat(v, float64(base.NumPredict)))
			}
		case "think":
			if tv, ok := v.(bool); ok {
				t := tv
				think = &t
			}
		case "chat_template_kwargs":
			// Pass-through to the wire (OpenAI protocol): vLLM/LiteLLM-served
			// models (Nemotron 3.5 Lightning) expose the thinking toggle only
			// through chat_template_kwargs.enable_thinking; the OpenRouter-only
			// `reasoning` field chatOpenAI derives from think=false is ignored
			// by them, so without this passthrough the model keeps thinking and
			// structured JSON answers hit the token cap truncated.
			// Ollama protocol: intentionally NOT forwarded — /api/chat options
			// must stay free of unknown keys (the Ollama wire path never reads
			// Options.Extra).
			if base.Extra == nil {
				base.Extra = make(map[string]any)
			}
			base.Extra[k] = v
		default:
			// Pass-through for any other model_map param without a dedicated
			// Options field (provider-specific knobs). The documented contract
			// — "model_map params override the code default at dispatch"
			// (dream/evaluate.go DreamOptions comment) — previously only
			// honoured the fixed Options keys; unknown keys were silently
			// dropped. Only meaningful on the OpenAI wire path; Ollama's
			// options block is never fed from Extra.
			if base.Extra == nil {
				base.Extra = make(map[string]any)
			}
			base.Extra[k] = v
		}
	}
	if base.NumPredictScale > 1 && base.NumPredict > 0 {
		base.NumPredict = int(float64(base.NumPredict) * base.NumPredictScale)
	}
	return base, think
}

func toFloat(v any, def float64) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	default:
		return def
	}
}

// thinkModeOf folds the merged think toggle back into the Backend field so a
// resolved backend carries it through ChatFunc (the wire form *bool and the
// row form ThinkMode are losslessly interchangeable).
func thinkModeOf(think *bool) backends.ThinkMode {
	switch {
	case think == nil:
		return ""
	case *think:
		return "true"
	default:
		return "false"
	}
}

// LogEmbedWire records one slim llmlog row for an embed wire-call sequence:
// full backend/trust/locality/required/attempt telemetry + block_ids, NO
// bodies (§2.7.3 — embeds carry no prompt worth storing). Callers gate on
// EmbedChain's wired flag — cache hits contact no backend and log nothing.
// MW11 (design/05 §4.4a/§4.4b): the row derives its telemetry columns from
// the walk's attempts — duration_ms is the row-defining attempt's WAIT-FREE
// wire span (the old caller-measured sequence span contained every lease
// wait and would double-count queue_wait_ms under enforcement), the full
// per-attempt slice lands in metadata.chain, and class travels from the
// caller's admission binding. callID is the call archive's id of the call
// (callarchive.WithSite, #680 layer 3), stamped as metadata.call_id — the
// bridge from an archive row to this one; "" stamps none.
func LogEmbedWire(db *pgxpool.Pool, pipeline, role string, required backends.Sensitivity,
	served *backends.Backend, attempts []llmlog.WireAttempt, blockIDs []string, err error,
	apiKeyID string, class dispatch.Class, callID string,
) {
	entry := embedWireEntry(pipeline, role, required, served, attempts, blockIDs, err, apiKeyID, class)
	stampCallID(&entry, callID)
	llmlog.Record(db, entry)
}

// embedWireEntry builds the embed row (split from LogEmbedWire so the column
// derivation is probe-able without a DB — Record is fire-and-forget).
func embedWireEntry(pipeline, role string, required backends.Sensitivity,
	served *backends.Backend, attempts []llmlog.WireAttempt, blockIDs []string, err error,
	apiKeyID string, class dispatch.Class,
) llmlog.Entry {
	// Copied field by field ON PURPOSE — never `chain := attempts`. The embed
	// sequence sets PromptTokens on its serving attempt, but metadata.chain is
	// a persisted JSON contract carrying the four walk keys only: the embed
	// token count belongs to the ROW column (D1(a), set below), and a shared
	// backing slice would start emitting prompt_tokens inside the chain.
	chain := make([]ChainAttempt, len(attempts))
	var promptTokens int
	for i, a := range attempts {
		chain[i] = ChainAttempt{Backend: a.Backend, Class: a.Class, Ms: a.Ms, WaitMs: a.WaitMs}
		// D1(a): the serving attempt carries the embed prompt-token count; a
		// sequence has at most one "ok" attempt (it returns on success), so the
		// running max is exactly the served count without double-counting.
		if a.PromptTokens > promptTokens {
			promptTokens = a.PromptTokens
		}
	}
	entry := newChainEntry(pipeline, err, blockIDs, required, attempts, apiKeyID)
	if promptTokens > 0 {
		entry.PromptTokens = promptTokens
	}
	if len(chain) > 0 {
		entry.Metadata = map[string]any{"chain": chain}
	}
	StampServed(&entry, role, served)
	applyDispatchTelemetry(&entry, chain, class)
	return entry
}

// askTrace follows the requests of one attempt: httpx.DoRetryOnce makes a
// second one where the first ended without an answer.
type askTrace struct {
	mu                         sync.Mutex // the write loop of a connection reports from its own goroutine
	written, answered, dropped bool
}

func (a *askTrace) trace() *httptrace.ClientTrace {
	with := func(f func()) {
		a.mu.Lock()
		defer a.mu.Unlock()
		f()
	}
	return &httptrace.ClientTrace{
		// The next request begins.
		GetConn: func(string) {
			with(func() { a.written, a.answered, a.dropped = false, false, a.dropped || a.written && !a.answered })
		},
		WroteRequest:         func(w httptrace.WroteRequestInfo) { with(func() { a.written = a.written || w.Err == nil }) },
		GotFirstResponseByte: func() { with(func() { a.answered = true }) },
	}
}

// read is what the attempt's record says of them (llmlog.WireAttempt).
func (a *askTrace) read() (sent, dropped bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.written, a.dropped
}

// statusOf is the HTTP status err stands for, 0 for an error that is none.
func statusOf(err error) int {
	var se *httpx.StatusError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}

// retryAfterOf extracts the parsed Retry-After of a 429 (zero otherwise).
func retryAfterOf(err error) time.Duration {
	var se *httpx.StatusError
	if errors.As(err, &se) {
		return se.RetryAfter
	}
	return 0
}

// dropExternal removes external-locality backends from a resolved chain.
// Slog (not a client error) — the row passed the trust gate, the locality
// border is an additional constraint of THIS call class.
func dropExternal(chain []backends.Backend, role string) []backends.Backend {
	kept := chain[:0:0]
	for i := range chain {
		if chain[i].Locality == backends.LocalityExternal {
			slog.Warn("llm: local-only call dropped external backend",
				"role", role, "backend", chain[i].Name)
			continue
		}
		kept = append(kept, chain[i])
	}
	return kept
}

// instanceOwn keeps the rows of chain that are this instance's own (see
// ChainCall.InstanceOnly), in order, in a fresh slice.
func instanceOwn(chain []backends.Backend) []backends.Backend {
	kept := chain[:0:0]
	for i := range chain {
		b := &chain[i]
		if (b.Locality == backends.LocalityLocal || b.Locality == backends.LocalityLAN) && b.ProviderClass != backends.ProviderCtx {
			kept = append(kept, *b)
		}
	}
	return kept
}

// PoolReporter wires ChatChain attempt outcomes back into the pool's health
// state (the same closure every chained call site needs — extracted in P3).
func PoolReporter(bpool *backends.Pool) ReportFunc {
	return func(id string, class backends.ErrClass, ra time.Duration) {
		if class == backends.ClassOK {
			bpool.ReportSuccess(id)
		} else {
			bpool.ReportFailure(id, class, ra)
		}
	}
}

// ChainCall is one chained Q-only chat operation (translate, temporal) with
// its llmlog SLIM row: full backend/trust/locality/required/attempt telemetry
// + optional block_ids, NO prompt bodies — closes the llm.md §5 coverage gap
// (translate/temporal/rerank/embed were unlogged) at ~0 storage cost. One row
// per WIRE-call sequence; an empty chain writes nothing (no wire contact).
type ChainCall struct {
	Pool *backends.Pool
	Role string
	// Tenant bounds Chain() to the caller's visible backends (04-W2/T34).
	// TENANT-DECISION(chaincall-tenant): the translate/temporal/rerank/classify
	// callers leave it "" — they are NOT in 04-W2's 5-site request-path scope,
	// so they see only shared '_global' backends (behavior-identical today, all
	// backends are '_global'; fail-closed — never a foreign tenant-private one).
	// Threading ar.HomeScope here is a later refinement if those Q-only roles
	// should reach a tenant's own private backend.
	Tenant     string
	Required   backends.Sensitivity
	Pipeline   string // llmlog pipeline name, e.g. "query-translate"
	// Prompt is the identity of the body in System (E04-5): it lands in the
	// row as metadata.prompt_id/prompt_version, so a month of context_llm_log
	// can be read back by prompt generation. Every non-test call site sets it
	// — the AST gate in internal/prompts fails a literal that does not — and
	// the field is deliberately the IDENTITY, not the version string alone: a
	// caller cannot stamp a version that belongs to another body.
	Prompt     prompts.Identity
	System     string
	User       string
	Opts       Options
	Format     string // "" | "json"
	DefTimeout time.Duration
	BlockIDs   []string
	// LocalOnly drops external backends AFTER the trust gate (G41 classify:
	// audit prompts carry unclassified block content — the locality border
	// holds even against a full-trust external row a psql edit smuggled past
	// the 422 validation).
	LocalOnly bool
	// InstanceOnly keeps this instance's own backends only, after the trust
	// gate and LocalOnly: a row whose locality is local or lan (an allowlist,
	// not "not external") and that is no ctx peer — a ProviderCtx row is
	// another ctx instance, which serves what it gets under its own policy
	// (issue #575: a recording's chunk carries credentials in clear text).
	InstanceOnly bool
	// SealErrors keeps every byte of a backend's answer out of the call's
	// errors: a failed attempt's error is reduced to its failover class and
	// HTTP status (sealedError) before the walk logs or returns it, and the
	// llmlog row's error column holds llmlog.RedactedErr's "<class> <status>
	// sealed". For a call whose prompt carries content no log may hold
	// (issue #575: a recording's chunk) — a backend's error answer can quote
	// the prompt (httpx.StatusError carries up to 1 KiB of it).
	SealErrors bool
	// APIKeyID is the caller attribution for the slim llmlog row (04-W3/T35b,
	// design/04 §4.3). Foreground callers (query translate/temporal/rerank)
	// pass ar.ApiKeyID; background callers (sensitivity-audit classify) leave
	// it "" — nullUUID (llmlog.go:168) drops an empty key to NULL, keeping the
	// background invariant (Dream/Scheduler carry no caller).
	APIKeyID string
	// OnServed, when set, reports WHICH backend produced the response — the
	// provenance the *ChatResponse alone cannot carry (ServedModel is filled by
	// OpenRouter only; a local backend leaves it empty). Purely additive and
	// purely observational: it fires once, after the walk, only when a backend
	// answered, and no existing call site sets it.
	//
	// Added for the cluster-label pipeline (Cluster-Topic-Map W6), which
	// persists label_model per topic as label PROVENANCE — "which model named
	// this" has to be the model that actually answered, not the one the pool
	// would have picked.
	OnServed func(backend, model string)
	// OnWalk, when set, gets the attempts of the walk once it ended, whatever
	// its outcome. A call that ends before the walk (no
	// eligible backend, no window, the quota) does not reach it, and an
	// admission that refused the call has none.
	OnWalk func(attempts []ChainAttempt)
	// Quota, when set, gates the resolved chain by the tenant quota of
	// QuotaScope exactly like the synthesis path (T36; GHSA 2026-10-31 §4):
	// *ErrQuotaExceeded or a degrade-emptied chain return before any wire
	// call, the call site keeps its fail-open/fail-hard semantics. QuotaScope
	// is the caller's home scope — distinct from Tenant, which bounds backend
	// visibility and stays "" for the Q-only callers. Background callers
	// leave Quota nil (operator cost, never gated).
	Quota      *backends.QuotaAccountant
	QuotaScope string
	// Archive is what the call archive keeps of the call beyond its wire
	// (issue #680): the builder's inputs, the nonces and the scopes of the
	// blocks the prompt shows. Every non-test ChainCall sets it or stands
	// as an exemption with its reason in the call-site census
	// (internal/callarchive); nil records nothing.
	Archive *Archive
	// Budget is the verdict of the prompt budget pass that built System and
	// User (promptguard.Fit, #733), stamped onto the row as
	// metadata.promptguard_dropped when it cut or left out anything; the
	// zero value stamps nothing.
	Budget promptguard.Report
	// WindowFallback is pool.external_num_ctx_fallback of the caller's
	// configuration, the window a row counts with that declares none: Do
	// leaves the rows out of the walk whose window does not hold the prompt
	// (HoldingRows, #745).
	WindowFallback int
}

// GateQuota applies the tenant quota of scope to a resolved chain (T36; GHSA
// 2026-10-31 §4): the call budget and a cost budget under block return
// *backends.ErrQuotaExceeded, external_off drops external backends, and a
// chain that degrade leaves empty is *backends.ErrNoEligibleBackend. A nil
// accountant passes the chain through. Shared by ChainCall and the query
// handler's embed/rerank chains so every foreground gate maps alike.
func GateQuota(quota *backends.QuotaAccountant, scope string, chain []backends.Backend, role string, required backends.Sensitivity) ([]backends.Backend, error) {
	if quota == nil {
		return chain, nil
	}
	gated, err := quota.Gate(scope, chain)
	if err != nil {
		return nil, err
	}
	if len(gated) == 0 {
		return nil, &backends.ErrNoEligibleBackend{
			Role: role, Required: required,
			Excluded: []backends.ExclusionReason{{Backend: "*", Reason: "quota: external budget exhausted, no local backend"}},
		}
	}
	return gated, nil
}

// Do resolves the chain (the trust gate: an excluded backend does not exist
// for this call), walks it via ChatChain and records the slim llmlog row.
// An empty chain returns *backends.ErrNoEligibleBackend — the call site
// decides its role's fail-open/fail-hard semantics (design 03 §2.4). A row
// whose window does not hold the prompt is left out, and with none left there
// is no call: a WindowError over ErrPromptOverWindow (HoldingRows, #745).
// adm is the caller-bound dispatch admission (MW3): a walk that ends by
// acquire failure WITHOUT any wire contact writes no regular llmlog row
// (doctrine §4.3) — only the K9 rejection line where it applies (MW10).
func (c ChainCall) Do(ctx context.Context, db *pgxpool.Pool, adm Admission) (*ChatResponse, error) {
	chain, err := c.Pool.Chain(c.Role, c.Required, c.Tenant)
	if err != nil {
		return nil, err
	}
	if c.LocalOnly {
		chain = dropExternal(chain, c.Role)
		if len(chain) == 0 {
			return nil, &backends.ErrNoEligibleBackend{
				Role: c.Role, Required: c.Required,
				Excluded: []backends.ExclusionReason{{Backend: "*", Reason: "local-only call, all eligible backends external"}},
			}
		}
	}
	if c.InstanceOnly {
		chain = instanceOwn(chain)
		if len(chain) == 0 {
			return nil, &backends.ErrNoEligibleBackend{
				Role: c.Role, Required: c.Required,
				Excluded: []backends.ExclusionReason{{Backend: "*", Reason: "instance-only call, no local or lan backend of this instance"}},
			}
		}
	}
	if c.Quota != nil {
		if chain, err = GateQuota(c.Quota, c.QuotaScope, chain, c.Role, c.Required); err != nil {
			return nil, err
		}
	}
	if chain, err = HoldingRows(chain, c.Role, c.WindowFallback, c.System, c.User, c.Opts.Variants); err != nil {
		return nil, err
	}

	opts := c.Opts
	opts.Caller = c.Pipeline // the identity a row's thinking.callers keys on
	// The call archive (#680): the call context over every rendering's
	// blocks, after every gate above (a call refused before the wire sent
	// nothing to record).
	var callID string
	if c.Archive != nil && callarchive.Enabled() {
		ctx, callID = archiveCall(ctx, c.Archive, c.Pipeline, c.Prompt,
			variantBlockIDs(c.BlockIDs, c.Opts.Variants), c.Required, c.APIKeyID)
	}
	resp, served, attempts, err := ChatChainVia(ctx, c.chatFunc(), chain, c.Role,
		c.System, c.User, opts, c.DefTimeout, PoolReporter(c.Pool), adm)
	if c.OnWalk != nil {
		c.OnWalk(attempts)
	}

	if err != nil && len(attempts) == 0 && IsAdmissionError(err) {
		// Never admitted, no wire contact: no regular llmlog row
		// (acquire-error doctrine §4.3) — only the K9 rejection line for
		// background acquire_expired/queue_full (MW10, design/05 §3.2).
		RecordRejection(db, c.Pipeline, err, adm.Class)
		return nil, err
	}

	// The ids of the renderings the walk sent, where a variant carries its own.
	entry := newChainEntry(c.Pipeline, err, walkBlockIDs(c.BlockIDs, c.Opts.Variants, attempts), c.Required, attempts, c.APIKeyID)
	if c.SealErrors {
		entry.Err = sealedRowError(err)
	}
	entry.Metadata = map[string]any{"chain": attempts}
	stampCallID(&entry, callID)
	// AFTER the never-admitted early return above: a call that never reached
	// the wire sent no prompt, and the K9 rejection line must not claim one.
	entry.StampPrompt(c.Prompt)
	// The variant the row-defining attempt sent, if its row picked one.
	StampSentVariant(&entry, c.Opts.Variants, attempts)
	StampServedChat(&entry, c.Role, served)
	applyBudgetTelemetry(&entry, c.Budget)
	// Caller policy, not provenance: fires once, after the walk, only when a
	// backend answered — and reads the model back off the stamped row.
	if served != nil && c.OnServed != nil {
		c.OnServed(served.Name, entry.Model)
	}
	if resp != nil {
		entry.CompletionTokens = resp.EvalCount
		entry.PromptTokens = resp.PromptTokens
		ApplyProviderTelemetry(&entry, resp)
	}
	// MW10: queue_wait_ms/class/abort plus the wait-free Duration from the
	// row-defining attempt (§4.4a — replaces the old chain-walk span).
	applyDispatchTelemetry(&entry, attempts, adm.Class)
	llmlog.Record(db, entry)

	return resp, err
}

// chatFunc is the walk's wire call: ChatChain's chatWithFormat, its error
// sealed when the call asks for it (SealErrors).
func (c ChainCall) chatFunc() ChatFunc {
	format := c.Format
	call := func(ctx context.Context, b backends.Backend, sys, usr string, opts Options, timeout time.Duration) (*ChatResponse, error) {
		return chatWithFormat(ctx, b, sys, usr, opts, format, timeout)
	}
	if !c.SealErrors {
		return call
	}
	return SealedChatFunc(call)
}

// SealedChatFunc wraps a walk's wire call so that a failed attempt's error is
// sealed (sealedError): its failover class and HTTP status, nothing of the
// backend's answer — for a walk outside ChainCall (ChatChainVia) whose
// prompt carries content no log may hold. The walk then logs and returns the
// sealed error, and the caller's llmlog row holds it.
func SealedChatFunc(call ChatFunc) ChatFunc {
	return func(ctx context.Context, b backends.Backend, sys, usr string, opts Options, timeout time.Duration) (*ChatResponse, error) {
		resp, err := call(ctx, b, sys, usr, opts, timeout)
		if err != nil {
			return resp, sealWireError(err, &b)
		}
		return resp, nil
	}
}

// sealedErrorCode is the code of a sealed error (llmlog.RedactedErr): the
// backend's own text was withheld on purpose.
const sealedErrorCode = "sealed"

// sealedError is a failed wire attempt of a ChainCall with SealErrors: the
// failover class the original error got and its HTTP status — nothing of
// the backend's answer, whose text (an error body, a malformed status line,
// a decoder's quoted byte) can quote the prompt. Classify takes the class it
// carries (FailoverClass), so the walk fails over exactly as on the original;
// Unwrap reaches only body-free parts: a context error, or a StatusError
// without its body (its Retry-After feeds the cooldown).
type sealedError struct {
	class  backends.ErrClass
	status int
	cause  error
}

func (e *sealedError) Error() string { return e.redacted().Error() }

func (e *sealedError) Unwrap() error { return e.cause }

// FailoverClass is the class backends.Classify takes for the error.
func (e *sealedError) FailoverClass() backends.ErrClass { return e.class }

func (e *sealedError) redacted() *llmlog.RedactedErr {
	return &llmlog.RedactedErr{Class: e.class.String(), Status: e.status, Code: sealedErrorCode}
}

// sealWireError seals the error of an attempt on b (see sealedError).
func sealWireError(err error, b *backends.Backend) error {
	s := &sealedError{class: b.Classify(err)}
	var se *httpx.StatusError
	switch {
	case errors.Is(err, context.Canceled):
		s.cause = context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		s.cause = context.DeadlineExceeded
	case errors.As(err, &se):
		s.status = se.Code
		s.cause = &httpx.StatusError{Code: se.Code, RetryAfter: se.RetryAfter}
	}
	return s
}

// sealedRowError is the llmlog error of a sealed call: a wire failure as
// "<class> <status> sealed" alone (the walk's own prefix dropped, as the
// gateway's rows hold it); an error of ctx's own (an admission refusal) is
// kept — it carries no backend text.
func sealedRowError(err error) error {
	var s *sealedError
	if errors.As(err, &s) {
		return s.redacted()
	}
	return err
}

// ApplyProviderTelemetry copies the OpenRouter provenance of a response into
// the llmlog row (G29, design 03 §2.7.4): cost_usd from usage.cost, the model
// column overwritten with the model that ACTUALLY answered (models-fallback),
// response.id as metadata.provider_request_id for async audit. Local backends
// carry zero values — the entry stays untouched.
//
// A nil response leaves the row untouched, exactly as StampServed does for a
// nil backend: the callers that stamp UNCONDITIONALLY (dream's telemetry
// funnel, one call per pipeline, also on the timeout/wire-error path) need the
// guard here, not around every call site.
func ApplyProviderTelemetry(entry *llmlog.Entry, resp *ChatResponse) {
	if resp == nil {
		return
	}
	applyProviderTelemetry(entry, resp.CostUSD, resp.ServedModel, resp.ProviderRequestID,
		resp.CacheReadTokens, resp.CacheCreationTokens)
}

// ApplyStreamTelemetry is ApplyProviderTelemetry for the stream path (the
// web-chat row, chat/engine.go recordLLM), which assembles its llmlog row from
// a StreamResult: the same cost_usd, served-model and provider_request_id
// stamping plus the prompt-cache counters. Without it a streamed OpenRouter
// answer would book no cost, and the tenant cost budget — which sums cost_usd
// — would not see web-chat spend. A nil result leaves the row untouched.
func ApplyStreamTelemetry(entry *llmlog.Entry, res *StreamResult) {
	if res == nil {
		return
	}
	applyProviderTelemetry(entry, res.CostUSD, res.ServedModel, res.ProviderRequestID,
		res.CacheReadTokens, res.CacheCreationTokens)
}

// applyProviderTelemetry is the one body behind both exported funnels, so the
// streamed and the non-streamed row of the same backend carry the same
// provenance columns.
func applyProviderTelemetry(entry *llmlog.Entry, cost *float64, servedModel, requestID string, cacheRead, cacheCreate int) {
	entry.CostUSD = cost
	if servedModel != "" {
		entry.Model = servedModel
	}
	if requestID != "" {
		if entry.Metadata == nil {
			entry.Metadata = map[string]any{}
		}
		entry.Metadata["provider_request_id"] = requestID
	}
	// Prompt-cache counters (anthropic wire): recorded only when non-zero so
	// the other wires' rows stay byte-identical. prompt_tokens already holds
	// the total; these make the hit rate readable per row.
	applyCacheTelemetry(entry, cacheRead, cacheCreate)
}

// applyCacheTelemetry writes the prompt-cache counters into the llmlog
// metadata.
func applyCacheTelemetry(entry *llmlog.Entry, cacheRead, cacheCreate int) {
	if cacheRead == 0 && cacheCreate == 0 {
		return
	}
	if entry.Metadata == nil {
		entry.Metadata = map[string]any{}
	}
	if cacheRead > 0 {
		entry.Metadata["cache_read_input_tokens"] = cacheRead
	}
	if cacheCreate > 0 {
		entry.Metadata["cache_creation_input_tokens"] = cacheCreate
	}
}

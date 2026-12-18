package dispatch

import (
	"context"
	"errors"
	"time"
)

// ErrWouldBlock is TryAcquire's immediate answer when the request is not
// eligible right now (slot busy, waiters ahead, or the herald term gating a
// background acquire). It is deliberately NOT part of IsRejection: a
// would-block is defer semantics for consumers that must not wait (Q-I3,
// design/03 §4.4 — no blocking acquire under a held DB transaction). For the
// in-house classes it is the bare sentinel and never a client-facing 429; an
// EXTERNAL would-block (the /v1 failover attempt, design/02 §4.11.1) comes
// wrapped in a RejectionError carrying the Retry-After of its own position
// (A03-W8 lead decision O1: one contract for every external refusal), which
// the /v1 mapping answers as 429 server_busy — errors.Is still sees the
// sentinel and IsRejection stays false. Like every admission error it is
// terminal for a chain walk (doctrine §4.3: not an attempt — no Classify, no
// health report, no llmlog row).
var ErrWouldBlock = errors.New("dispatch: target busy, would block")

// TryAcquire is the non-blocking Acquire variant (Q-I3, design/03 §4.4,
// built for D3-W5's tx-holding backfill): an eligible-now request is
// admitted through the exact same predicate and lease bookkeeping as
// Acquire; every other outcome returns ErrWouldBlock immediately (for an
// external request inside a RejectionError with the Retry-After of its own
// position, the resolver of Acquire's refusals, A03-W8 O1) — no
// waiter is enqueued, no wait slot taken, no preempt opened (preemption is
// reserved for WAITING interactive acquires, design/02 §4.2.1). No-barging
// holds by construction: eligibleNowLocked admits only when no same-or-
// higher-class waiter is ahead, so a try can never overtake the queue.
// Pass-through targets (disabled / no declared policy) admit in-house
// classes unconditionally, exactly like Acquire — behavior neutrality with
// empty policy; an external request is never pass-through (A03-W3: refused
// with ErrExternalNotOffered where the target does not offer it, the
// llm.Admission try path for /v1 is A03-W17: llm.Admission.TryAcquire over
// the TryAdmitter door). A continuation try (Request.Continuation, external)
// shares Acquire's immediate half too: admitted when it would be the class
// head, else ErrWouldBlock — never queued. Same door check order as
// Acquire: ctx.Err(), then the class
// (ErrInvalidClass outside the class table, A03-W1), then the principal gate
// (ErrPrincipalConflict, ErrClassUnauthorized — I-K10, W01-7), then B8.
func (d *Dispatcher) TryAcquire(ctx context.Context, req Request) (*Lease, context.Context, error) {
	_, l, runCtx, err := d.tryAcquire(ctx, []Candidate{{Request: req}}, 0)
	return l, runCtx, err
}

// tryAcquire is TryAcquire over one or more candidates (TryAcquireAny,
// any.go): the same choice as acquire (chooseLocked), the admission of the
// chosen one, else the would-block answer of the target the waiter would
// have waited on — for an external request with the Retry-After of its own
// position there. idx names the candidate the answer is about. spare > 0
// admits only when that many slot units of the chosen target stay unheld
// after the admission (TryAcquireSpare, units.go), in the same mutex section.
func (d *Dispatcher) tryAcquire(ctx context.Context, cands []Candidate, spare int) (int, *Lease, context.Context, error) {
	req := cands[0].Request
	if err := ctx.Err(); err != nil {
		return 0, nil, nil, err // canceled ctx never admits
	}
	if !req.Class.valid() {
		return 0, nil, nil, d.refuseInvalidClass("try-acquire", req.Class, req.Target.Origin, req.Role)
	}
	principal := principalFromContext(ctx)
	if err := d.refusePrincipal("try-acquire", principal, req); err != nil {
		return 0, nil, nil, err
	}
	class := req.Class
	if class == ClassInteractive && principal.ApiKeyID == "" {
		// Same B8 class authorization as Acquire (design/03 §4.1.1): every
		// admission door downgrades an unprincipaled interactive request
		// fail-closed toward the protected good.
		class = ClassBackground
		d.classDowngrades.Add(1)
		d.logger.Error("dispatch: interactive try-acquire without ctx-bound principal downgraded to background",
			"target", req.Target.Origin, "role", req.Role)
	}
	now := time.Now()
	runCtx, cancel := context.WithCancelCause(ctx)

	d.mu.Lock()
	opStart := time.Now()
	ch := d.chooseLocked(ctx, cands, class, principal, now)
	idx, st, w := ch.idx, ch.sts[ch.idx], ch.ws[ch.idx]
	w.runCtx, w.cancel = runCtx, cancel
	// Same immediate half as Acquire (admitNowLocked): pass-through for the
	// in-house classes on a target without slots, ErrExternalNotOffered for
	// an external request on a target that does not offer it.
	var l *Lease
	var err error
	if d.leavesSpareLocked(st, w, spare) {
		l, err = d.admitNowLocked(st, w, now)
	}
	if l == nil && err == nil && w.class.External() {
		// O1 (A03-W8): the Retry-After of an external would-block is the
		// own position's, read in this mutex section — never the class-wide
		// RetryAfterHint (it leaks the class depth, A03-W6).
		err = d.externalRejectLocked(st, w, ErrWouldBlock, 0)
	}
	if l == nil {
		// A would-block never wakes — except for an aged background head
		// the escape admits now (A03-W9 review 1 F-1): the newcomer was
		// refused because of it, the unit must not idle until the next
		// release or reaper tick.
		d.yieldToEscapeLocked(st)
	}
	d.opDone(opStart)
	d.mu.Unlock()
	if l != nil {
		return idx, l, runCtx, nil
	}
	cancel(context.Canceled)
	if err != nil {
		return idx, nil, nil, err
	}
	return idx, nil, nil, ErrWouldBlock
}

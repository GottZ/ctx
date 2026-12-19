package embedcache

import (
	"context"
	"fmt"
	"time"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/embed"
	"github.com/GottZ/ctx/internal/llmlog"
)

// EmbedBatchOn embeds texts on the one row b in ONE wire call (embed.EmbedBatch)
// under units the caller already holds on b's target: leases[i] and its run
// context runCtxs[i] are the unit of texts[i] — on a target that counts
// slots an in-house lease is one engine sequence (dispatch.SlotReporter), and
// the engine runs every text of a list as a sequence of its own, so a list of
// k texts holds k units. The call neither takes nor releases a lease: the
// batch round that took them ends them, and a text whose list failed can be
// sent again under its own unit (the round's singles).
//
// The call runs in a context that ends as soon as ANY unit's run context does,
// with that context's cause: a preempt or a reap of one unit ends the request
// the text is part of. Such an abort is terminal and reports nothing to the
// pool (the §4.4c abort rule of EmbedChain); every other outcome reports the
// row's health like an EmbedChain attempt. The backend-reported prompt tokens
// are charged to the first unit (embeds charge their prompt side, C1). No
// cache: documents never enter it.
func EmbedBatchOn(ctx context.Context, b *backends.Backend, role string, texts []string, prefix embed.Prefix, report ReportFunc, leases []*dispatch.Lease, runCtxs []context.Context) (vecs [][]float32, attempt WireAttempt, err error) {
	if len(texts) == 0 || len(leases) != len(texts) || len(runCtxs) != len(texts) {
		return nil, WireAttempt{}, fmt.Errorf("embedcache: batch of %d texts under %d units (%d run contexts) — one unit per text", len(texts), len(leases), len(runCtxs))
	}
	run, stop := unitsContext(ctx, runCtxs)
	defer stop()

	bb := *b // copy: the model resolves per role without mutating the snapshot
	bb.Model = bb.ModelFor(role).Model
	waitMs := leases[0].WaitDur().Milliseconds()
	start := time.Now()
	vecs, ptoks, werr := embed.EmbedBatch(archiveAttempt(ctx, run, &bb, 0, prefix), bb, texts, prefix)
	elapsed := time.Since(start).Milliseconds()
	if werr == nil {
		if ptoks > 0 {
			leases[0].ReportUsage(dispatch.Usage{PromptTokens: ptoks})
		}
		if report != nil {
			report(bb.ID, backends.ClassOK, 0)
		}
		return vecs, WireAttempt{Backend: bb.Name, Class: "ok", Ms: elapsed, WaitMs: waitMs, PromptTokens: ptoks}, nil
	}
	if abort := llmlog.AbortClass(run); abort != "" {
		return nil, WireAttempt{Backend: bb.Name, Class: abort, Ms: elapsed, WaitMs: waitMs}, werr
	}
	class := backends.Classify(werr, bb.ProviderClass)
	if report != nil && class.Reports() {
		// As on the walks (F-W10): a 429's Retry-After sets the cooldown, a
		// busy peer's busy hint is a mark, not a failure.
		report(bb.ID, class, backends.RetryAfterOf(werr))
	}
	return nil, WireAttempt{Backend: bb.Name, Class: class.String(), Ms: elapsed, WaitMs: waitMs}, werr
}

// unitsContext is the context a list runs in: ctx's values, canceled when ctx
// or any unit's run context ends, with that context's cause (a unit's cause is
// the dispatcher's ErrPreempted or ErrReaped, which llmlog.AbortClass reads).
// stop releases the watchers.
func unitsContext(ctx context.Context, runCtxs []context.Context) (context.Context, func()) {
	run, cancel := context.WithCancelCause(runCtxs[0])
	stops := make([]func() bool, 0, len(runCtxs))
	for _, rc := range runCtxs[1:] {
		stops = append(stops, context.AfterFunc(rc, func() { cancel(context.Cause(rc)) }))
	}
	stops = append(stops, context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) }))
	return run, func() {
		for _, s := range stops {
			s()
		}
		cancel(nil)
	}
}
